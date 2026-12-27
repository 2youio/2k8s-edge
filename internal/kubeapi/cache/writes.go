package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	kjson "sigs.k8s.io/json"
)

// maxWrite bounds the size of a request's body, as the apiserver does.
const maxWrite = 3 << 20

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return nil, apierrors.NewBadRequest("reading the request: " + err.Error())
	}
	return body, nil
}

// serveWriteOffline answers a request that only the apiserver can carry out. Nothing is done, now
// or later, and the client hears so, but for Config.OfflineWrites.
func (c *Cache) serveWriteOffline(w http.ResponseWriter, r *http.Request, cl *client) {
	obj, err := c.writeOffline(w, r, cl)
	if err == nil {
		err = writeEncoded(w, answerTarget(r), http.StatusOK, obj)
	}
	if err != nil {
		writeStatus(w, r, err)
	}
}

func (c *Cache) writeOffline(w http.ResponseWriter, r *http.Request, cl *client) (runtime.Object, error) {
	gv, parts, _ := splitPath(r.URL.Path)
	sel := selector{Get: true, Group: gv.Group, Version: gv.Version}
	sel.Namespace, parts = splitNamespace(parts)
	sel.Resource = parts[0]
	var answer func(*http.Request, *client, selector, []byte) (runtime.Object, error)
	switch whole := len(parts) == 2 || (len(parts) == 3 && parts[2] == "status"); {
	case !plainPath(r.URL.Path):
	case cl.kubelet(): // told that its Node exists, it would not register again if it was deleted meanwhile
	case r.Method == http.MethodPost && len(parts) == 1:
		answer = c.createdBefore
	case whole && (r.Method == http.MethodPut || r.Method == http.MethodPatch) &&
		(sel.gvr() == podsResource || sel.gvr() == nodesResource):
		sel.Name, answer = parts[1], c.annotated
	}
	if answer == nil {
		return nil, c.refusal(cl)
	}
	if err := c.vouch(cl); err != nil {
		return nil, err
	}
	body, err := readBody(w, r, maxWrite)
	if err != nil {
		return nil, err
	}
	return answer(r, cl, sel, body)
}

// createdBefore answers the creation of an object that the client would be shown: as online, it
// exists already. Many a client creates what it needs whenever it starts, and exits if it hears
// anything else.
func (c *Cache) createdBefore(_ *http.Request, cl *client, sel selector, body []byte) (runtime.Object, error) {
	obj, err := decode(body)
	if err != nil {
		return nil, c.unavailable() // the apiserver may know better
	}
	acc, err := meta.Accessor(obj)
	if err != nil || acc.GetName() == "" {
		return nil, c.unavailable()
	}
	sel.Name = acc.GetName()
	if _, err := c.storedObject(cl.id, sel); err != nil {
		return nil, c.unavailable()
	}
	return nil, apierrors.NewAlreadyExists(sel.gvr().GroupResource(), sel.Name)
}

// annotated answers a write that changes nothing but Config.OfflineWrites of this node or a pod of it.
func (c *Cache) annotated(r *http.Request, cl *client, sel selector, body []byte) (runtime.Object, error) {
	have, err := c.Stored(cl.id, sel.gvr(), sel.Namespace, sel.Name)
	if err != nil {
		return nil, c.unavailable()
	}
	var now runtime.Object
	var node string
	var may []string
	switch o := have.(type) {
	case *corev1.Pod:
		now, node, may = &corev1.Pod{}, o.Spec.NodeName, c.cfg.OfflineWrites.PodAnnotations
	case *corev1.Node:
		now, node, may = &corev1.Node{}, o.Name, c.cfg.OfflineWrites.NodeAnnotations
	}
	if len(may) == 0 || !c.thisNode(node) {
		return nil, c.unavailable()
	}
	switch {
	case r.Method == http.MethodPatch:
		if body, err = patched(have, r.Header.Get("Content-Type"), body); err == nil {
			err = decodeKnown(body, now)
		}
	case bytes.HasPrefix(body, protoMagic):
		now, err = decode(body)
	default:
		err = decodeKnown(body, now)
	}
	if err != nil || !sameBut(may, have, now) {
		return nil, c.unavailable()
	}
	return now, nil
}

// decodeKnown refuses a field that this version does not know: it could not tell that it changes.
func decodeKnown(data []byte, into runtime.Object) error {
	strict, err := kjson.UnmarshalStrict(data, into)
	return errors.Join(append(strict, err)...)
}

// patched is the JSON of what a patch makes of have.
func patched(have runtime.Object, contentType string, patch []byte) ([]byte, error) {
	old, err := json.Marshal(have)
	if err != nil {
		return nil, err
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	switch types.PatchType(mediaType) {
	case types.StrategicMergePatchType:
		return strategicpatch.StrategicMergePatch(old, patch, have)
	case types.MergePatchType:
		return jsonpatch.MergePatch(old, patch)
	case types.JSONPatchType:
		p, err := jsonpatch.DecodePatch(patch)
		if err != nil {
			return nil, err
		}
		// No other part, and no copy, which can make a small patch large.
		for _, op := range p {
			path, err := op.Path()
			_, verr := op.ValueInterface()
			known := op.Kind() == "remove" || (verr == nil && (op.Kind() == "add" || op.Kind() == "replace"))
			if err != nil || !known || !strings.HasPrefix(path, "/metadata/annotations") {
				return nil, errors.New("not only of annotations")
			}
		}
		return p.Apply(old)
	}
	return nil, errors.New("no such patch")
}

// sameBut reports whether a client that writes now changes nothing of have but these annotations. A
// resourceVersion and the like that it gives must be those of have.
func sameBut(annotations []string, have, now runtime.Object) bool {
	kind := have.GetObjectKind().GroupVersionKind()
	if k := now.GetObjectKind().GroupVersionKind(); !k.Empty() && k != kind {
		return false
	}
	now.GetObjectKind().SetGroupVersionKind(kind)
	h, err := meta.Accessor(have)
	n, nerr := meta.Accessor(now)
	if err != nil || nerr != nil {
		return false
	}
	if n.GetResourceVersion() == "" {
		n.SetResourceVersion(h.GetResourceVersion())
	}
	if n.GetUID() == "" {
		n.SetUID(h.GetUID())
	}
	if t := n.GetCreationTimestamp(); t.IsZero() {
		n.SetCreationTimestamp(h.GetCreationTimestamp())
	}
	return equality.Semantic.DeepEqual(withoutAnnotations(now, annotations), withoutAnnotations(have, annotations))
}

// withoutAnnotations is obj without the annotations of the given keys, and without managedFields,
// which are the apiserver's.
func withoutAnnotations(obj runtime.Object, keys []string) runtime.Object {
	obj = obj.DeepCopyObject()
	if m, err := meta.Accessor(obj); err == nil {
		m.SetManagedFields(nil)
		a := m.GetAnnotations()
		maps.DeleteFunc(a, func(k, _ string) bool { return slices.Contains(keys, k) })
		m.SetAnnotations(a)
	}
	return obj
}

// thisNode reports whether name is that of the node that the cache runs on.
func (c *Cache) thisNode(name string) bool {
	if c.cfg.KubeletName == nil {
		return false
	}
	id, err := c.cfg.KubeletName()
	node, ok := Identity(id).node()
	return err == nil && ok && node == name
}
