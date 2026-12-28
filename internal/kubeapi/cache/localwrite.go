package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

// localWrite is a client's write of an object of which something may be kept.
type localWrite struct {
	*http.Request
	id   Identity
	rule offlinewrites.LocalWrite
	sel  selector
	sub  string // the subresource
	body []byte
}

// of returns the write that r is, if its resource is one of l.
func (l *localWrites) of(r *http.Request, cl *client) (*localWrite, bool) {
	if l == nil || cl.kubelet() || !slices.Contains([]string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}, r.Method) {
		return nil, false
	}
	gv, parts, ok := splitPath(r.URL.Path)
	if !ok || !plainPath(r.URL.Path) {
		return nil, false
	}
	w := &localWrite{Request: r, id: cl.id, sel: selector{Get: true, Group: gv.Group, Version: gv.Version}}
	w.sel.Namespace, parts = splitNamespace(parts)
	w.sel.Resource = parts[0]
	if len(parts) > 1 {
		w.sel.Name = parts[1]
	}
	w.sub = strings.Join(parts[min(2, len(parts)):], "/")
	w.rule, ok = l.rules[w.sel.gvr().GroupResource()] // which does not change
	return w, ok
}

// serveLocalWrite passes a write on, or keeps it if the node's version of the object counts.
func (c *Cache) serveLocalWrite(w http.ResponseWriter, r *http.Request, cl *client, lw *localWrite) {
	if r.Method == http.MethodPost && lw.sel.Name == "" { // the name is only in the body
		body, err := readBody(w, r, maxWrite)
		if err != nil {
			writeStatus(w, r, err)
			return
		}
		lw.body, r.Body = body, io.NopCloser(bytes.NewReader(body))
		if obj, err := decode(body); err == nil {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				lw.sel.Name = u.GetName()
			}
		}
	}
	if f := c.local.passes(lw); f != nil {
		defer c.local.end(f)
		r = r.WithContext(context.WithValue(r.Context(), flightKey{}, f))
		r.Header.Del("Accept-Encoding") // the answer is read here
		c.passthrough(w, r, cl)
		return
	}
	err := c.vouch(cl)
	if err == nil && lw.body == nil {
		lw.body, err = readBody(w, r, maxWrite)
	}
	var answer runtime.Object
	code := http.StatusOK
	if err == nil {
		answer, err = c.local.write(lw)
	}
	if err == nil {
		if r.Method == http.MethodPost {
			code = http.StatusCreated
		}
		err = writeEncoded(w, target{mediaType: mediaJSON}, code, answer)
	}
	if err != nil {
		writeStatus(w, r, err)
	}
}

// passes returns the flight of a write that is the apiserver's to answer, else nil.
func (l *localWrites) passes(w *localWrite) *flight {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.offline() {
		return nil
	}
	if k := l.kept[keptKey(w.sel.gvr().GroupResource(), w.sel.Namespace, w.sel.Name)]; k != nil && k.local() {
		return nil
	}
	return l.beginLocked(w.sel)
}

// keptParams are the query parameters of writes that change nothing in what is done here.
var keptParams = map[string]bool{"fieldManager": true, "fieldValidation": true, "timeout": true, "pretty": true}

// write carries w out as the apiserver would, on what is kept, and returns the answer.
func (l *localWrites) write(w *localWrite) (runtime.Object, error) {
	verb := map[string]string{http.MethodPost: offlinewrites.VerbCreate, http.MethodPut: offlinewrites.VerbUpdate,
		http.MethodPatch: offlinewrites.VerbUpdate, http.MethodDelete: offlinewrites.VerbDelete}[w.Method]
	l.mu.Lock()
	defer l.mu.Unlock()
	switch gr := w.sel.gvr().GroupResource(); {
	case !slices.Contains(w.rule.Verbs, verb):
		return nil, l.refused("no preset names its verb")
	case w.sub != "" || w.sel.Name == "":
		return nil, l.refused("it is not of one whole object")
	case !l.writers[writerKey(gr, w.id)]:
		l.asking[gr] = w.id
		return nil, l.refused("the apiserver has not yet accepted one of this client")
	case otherParams(w.URL.Query()):
		return nil, l.refused("it has parameters that only the apiserver can heed")
	}
	for _, a := range l.aside {
		if a.All {
			return nil, l.refused("the node has lost earlier ones")
		}
	}
	k := l.kept[keptKey(w.sel.gvr().GroupResource(), w.sel.Namespace, w.sel.Name)]
	if k == nil && verb != offlinewrites.VerbCreate || k != nil && k.unknown {
		return nil, l.refused("the node has no present version of the object")
	}
	if k != nil && k.obj != nil && (k.Version != w.sel.Version || k.obj.GetDeletionTimestamp() != nil || !l.owned(w.rule, k.obj)) {
		return nil, l.refused("the object is of another version, being deleted or not this node's")
	}
	switch verb {
	case offlinewrites.VerbCreate:
		return l.create(w, k)
	case offlinewrites.VerbDelete:
		return l.delete(w, k)
	}
	return l.update(w, k)
}

func otherParams(q url.Values) bool {
	for p := range q {
		if !keptParams[p] {
			return true
		}
	}
	return false
}

// object is the object in a body.
func (w *localWrite) object(body []byte) (*unstructured.Unstructured, error) {
	obj, err := decode(body)
	u, ok := obj.(*unstructured.Unstructured)
	if err != nil || !ok {
		return nil, apierrors.NewBadRequest("the body is not an object in JSON")
	}
	if u.GetNamespace() == "" {
		u.SetNamespace(w.sel.Namespace)
	}
	if gvk := u.GroupVersionKind(); gvk.Group != w.sel.Group || gvk.Version != w.sel.Version ||
		u.GetNamespace() != w.sel.Namespace || u.GetName() != w.sel.Name {
		return nil, apierrors.NewBadRequest("the object is not the one that the request names")
	}
	return u, nil
}

func (l *localWrites) create(w *localWrite, k *kept) (runtime.Object, error) {
	gr := w.sel.gvr().GroupResource()
	obj, err := w.object(w.body)
	if err != nil {
		return nil, err
	}
	if len(validation.IsDNS1123Subdomain(obj.GetName())) > 0 || obj.GetResourceVersion() != "" {
		return nil, l.refused("the apiserver would not take it")
	}
	if k != nil && k.obj != nil {
		return nil, apierrors.NewAlreadyExists(gr, k.Name)
	}
	if k == nil {
		switch _, err := l.c.storedObject(w.id, w.sel); {
		case err == nil:
			return nil, apierrors.NewAlreadyExists(gr, w.sel.Name)
		case !w.rule.Owned.CreatedHere && !apierrors.IsNotFound(err):
			return nil, l.refused("the node cannot tell whether the object exists")
		}
		k = &kept{Resource: gr, Namespace: w.sel.Namespace, Name: w.sel.Name}
	}
	obj.SetUID(uuid.NewUUID())
	obj.SetCreationTimestamp(metav1.Time{Time: l.c.now()})
	obj.SetGeneration(1)
	obj.SetManagedFields(nil)
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)
	n := *k
	n.Creator = w.id
	return l.made(w, &n, obj)
}

func (l *localWrites) update(w *localWrite, k *kept) (runtime.Object, error) {
	gr := k.Resource
	if k.obj == nil {
		return nil, apierrors.NewNotFound(gr, k.Name)
	}
	body := w.body
	if w.Method == http.MethodPatch {
		var err error
		if body, err = l.patched(w, k); err != nil {
			return nil, err
		}
	}
	obj, err := w.object(body)
	if err != nil {
		return nil, err
	}
	switch rv := obj.GetResourceVersion(); {
	case rv == "" && w.Method == http.MethodPut:
		return nil, apierrors.NewInvalid(schema.GroupKind{Group: gr.Group, Kind: obj.GetKind()}, k.Name,
			field.ErrorList{field.Invalid(field.NewPath("metadata", "resourceVersion"), 0, "must be specified for an update")})
	case rv != "" && rv != k.obj.GetResourceVersion():
		return nil, apierrors.NewConflict(gr, k.Name, errors.New("the object has been modified; please apply your changes to the latest version and try again"))
	case obj.GetUID() != "" && obj.GetUID() != k.obj.GetUID():
		return nil, apierrors.NewConflict(gr, k.Name, errors.New("the object has another UID: it was created anew"))
	}
	// As the apiserver, which does not let a client change these.
	obj.SetResourceVersion(k.obj.GetResourceVersion())
	obj.SetUID(k.obj.GetUID())
	obj.SetGeneration(k.obj.GetGeneration())
	obj.SetManagedFields(k.obj.GetManagedFields())
	for _, f := range []string{"creationTimestamp", "deletionTimestamp", "deletionGracePeriodSeconds"} {
		unstructured.RemoveNestedField(obj.Object, "metadata", f)
		if v, ok, _ := unstructured.NestedFieldNoCopy(k.obj.Object, "metadata", f); ok {
			_ = unstructured.SetNestedField(obj.Object, v, "metadata", f)
		}
	}
	if equality.Semantic.DeepEqual(obj.Object, k.obj.Object) {
		return obj, nil
	}
	if !equality.Semantic.DeepEqual(withoutMeta(obj), withoutMeta(k.obj)) {
		obj.SetGeneration(obj.GetGeneration() + 1)
	}
	n := *k
	return l.made(w, &n, obj)
}

func withoutMeta(u *unstructured.Unstructured) map[string]any {
	out := make(map[string]any, len(u.Object))
	for k, v := range u.Object {
		if k != "metadata" {
			out[k] = v
		}
	}
	return out
}

// patched is the JSON of what w's patch makes of k.
func (l *localWrites) patched(w *localWrite, k *kept) ([]byte, error) {
	mediaType, _, _ := mime.ParseMediaType(w.Header.Get("Content-Type"))
	var out []byte
	var err error
	switch types.PatchType(mediaType) {
	case types.MergePatchType:
		out, err = jsonpatch.MergePatch(k.Object, w.body)
	case types.JSONPatchType:
		var p jsonpatch.Patch
		if p, err = jsonpatch.DecodePatch(w.body); err != nil {
			break
		}
		if slices.ContainsFunc(p, func(op jsonpatch.Operation) bool { return op.Kind() == "copy" }) {
			return nil, l.refused("a copy can make a small patch large")
		}
		out, err = p.Apply(k.Object)
	default:
		return nil, l.refused("the node does not know this kind of patch")
	}
	if err != nil {
		return nil, apierrors.NewGenericServerResponse(http.StatusUnprocessableEntity, "patch", k.Resource, k.Name, err.Error(), 0, false)
	}
	return out, nil
}

// made stores obj as what w makes of k, which is a copy, and returns the answer.
func (l *localWrites) made(w *localWrite, k *kept, obj *unstructured.Unstructured) (runtime.Object, error) {
	if !l.owned(w.rule, obj) {
		return nil, l.refused("the object would not be this node's")
	}
	obj.SetResourceVersion(strconv.FormatUint(l.nextRV(), 10))
	if err := k.hold(obj); err != nil {
		return nil, err
	}
	if err := l.keep(w, k); err != nil {
		return nil, err
	}
	return obj.DeepCopy(), nil
}

// keep stores k, a changed copy, on disk.
func (l *localWrites) keep(w *localWrite, k *kept) error {
	l.lastSeq++
	k.Writer, k.Dirty, k.Seq = w.id, true, l.lastSeq
	if err := l.commit(nil, k, true); err != nil {
		l.c.cfg.Logf("cache: local writes: storing %s: %v", k, err)
		return l.refused("it could not be stored")
	}
	return nil
}

// nextRV is higher than any before, also after a loss of the file.
func (l *localWrites) nextRV() uint64 {
	l.lastRV = max(l.lastRV+1, localRV+uint64(max(l.c.now().UnixMicro(), 0)))
	return l.lastRV
}

func (l *localWrites) delete(w *localWrite, k *kept) (runtime.Object, error) {
	if k.obj == nil {
		return nil, apierrors.NewNotFound(k.Resource, k.Name)
	}
	var opts metav1.DeleteOptions
	if len(bytes.TrimSpace(w.body)) > 0 {
		if err := decodeKnown(w.body, &opts); err != nil {
			return nil, l.refused("the node does not know these options")
		}
	}
	if p := opts.PropagationPolicy; len(opts.DryRun) > 0 || (p != nil && *p != metav1.DeletePropagationBackground) || len(k.obj.GetFinalizers()) > 0 {
		return nil, l.refused("it is more than a plain deletion")
	}
	uid := k.obj.GetUID()
	if p := opts.Preconditions; p != nil && (p.UID != nil && *p.UID != uid || p.ResourceVersion != nil && *p.ResourceVersion != k.obj.GetResourceVersion()) {
		return nil, apierrors.NewConflict(k.Resource, k.Name, errors.New("the precondition failed: the object has another UID or version"))
	}
	n := *k
	n.Object, n.obj = nil, nil
	var err error
	if n.CoreUID == "" && n.Sent == "" { // the core has never heard of it
		if err = l.commit(k, nil, true); err != nil {
			l.c.cfg.Logf("cache: local writes: dropping %s: %v", k, err)
			err = l.refused("it could not be stored")
		}
	} else {
		err = l.keep(w, &n)
	}
	if err != nil {
		return nil, err
	}
	return &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusSuccess,
		Details: &metav1.StatusDetails{Name: k.Name, Group: k.Resource.Group, Kind: k.Resource.Resource, UID: uid}}, nil
}

// nodeName is the node that the cache runs on, "" if it is not known.
func (c *Cache) nodeName() string {
	if c.cfg.KubeletName == nil {
		return ""
	}
	id, err := c.cfg.KubeletName()
	if err != nil {
		return ""
	}
	node, _ := Identity(id).node()
	return node
}
