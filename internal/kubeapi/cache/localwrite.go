package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

// writeVerbs are the verbs of writes, as in a preset.
var writeVerbs = map[string]string{http.MethodPost: offlinewrites.VerbCreate, http.MethodPut: offlinewrites.VerbUpdate,
	http.MethodPatch: offlinewrites.VerbUpdate, http.MethodDelete: offlinewrites.VerbDelete}

// localWrite is a client's write of an object of which something may be kept.
type localWrite struct {
	*http.Request
	id   Identity
	rule offlinewrites.LocalWrite
	verb string
	sel  selector
	sub  string // the subresource
	body []byte
}

// of returns the write that r is, if its resource is one of l.
func (l *localWrites) of(r *http.Request, cl *client) (*localWrite, bool) {
	verb := writeVerbs[r.Method]
	if l == nil || verb == "" || cl.kubelet() {
		return nil, false
	}
	sel, sub, ok := objectPath(r.URL.Path)
	if !ok {
		return nil, false
	}
	rule, ok := l.rules[sel.gvr().GroupResource()]
	return &localWrite{Request: r, id: cl.id, rule: rule, verb: verb, sel: sel, sub: sub}, ok && plainPath(r.URL.Path)
}

// serveLocalWrite passes a write on, or keeps it if the node's version of the object counts.
func (c *Cache) serveLocalWrite(w http.ResponseWriter, cl *client, lw *localWrite) {
	r := lw.Request
	if lw.verb == offlinewrites.VerbCreate && lw.sel.Name == "" { // the name is only in the body
		var err error
		if lw.body, lw.sel.Name, err = peekName(w, r); err != nil {
			writeStatus(w, r, err)
			return
		}
	}
	f, off := c.local.passes(lw)
	switch {
	case f != nil:
		defer c.local.end(f)
		c.forward(w, r, cl, f)
	case off && !slices.Contains(lw.rule.Verbs, lw.verb):
		c.serveWriteOffline(w, r, cl)
	default:
		answer, err := c.keepWrite(w, cl, lw)
		if err == nil {
			code := http.StatusOK
			if lw.verb == offlinewrites.VerbCreate {
				code = http.StatusCreated
			}
			err = writeEncoded(w, target{mediaType: mediaJSON}, code, answer)
		}
		if err != nil {
			writeStatus(w, r, err)
		}
	}
}

// peekName reads the name of the object in r's body, "" if it has none, and leaves the body to be read again.
func peekName(w http.ResponseWriter, r *http.Request) (body []byte, name string, err error) {
	if body, err = readBody(w, r, maxWrite); err != nil {
		return nil, "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if obj, err := decode(body); err == nil {
		if acc, err := meta.Accessor(obj); err == nil {
			name = acc.GetName()
		}
	}
	return body, name, nil
}

// deletes is what is known of a delete before it is sent.
type deletes struct {
	dryRun bool   // as its body says
	since  uint64 // as selMeta.Since, if the answer is that there is no such object
}

// peekDelete leaves the body of the delete r to be read again. A body for another server it does not read.
func (c *Cache) peekDelete(w http.ResponseWriter, r *http.Request, cl *client) (d deletes, err error) {
	sel, sub, ok := objectPath(r.URL.Path)
	if !ok || sub != "" {
		return d, nil
	}
	body, err := readBody(w, r, maxWrite)
	if err != nil {
		return d, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var options metav1.DeleteOptions
	if bytes.HasPrefix(body, protoMagic) {
		if obj, err := decode(body); err == nil {
			if o, ok := obj.(*metav1.DeleteOptions); ok {
				options = *o
			}
		}
	} else if json.Unmarshal(body, &options) != nil {
		_ = yaml.Unmarshal(body, &options) // what cannot be read the apiserver refuses
	}
	d.dryRun = len(options.DryRun) > 0
	if sel.Name != "" {
		if d.since, _, err = c.cfg.Store.storedCopy(string(cl.id), sel); err != nil {
			c.cfg.Logf("cache: %s of %s: %v", sel.path(), cl.id, err) // the delete is good without
		}
	}
	return d, nil
}

func deleteOf(r *http.Request) deletes {
	d, _ := r.Context().Value(deleteKey{}).(deletes)
	return d
}

// isDryRun reports whether the write r has changed nothing.
func isDryRun(r *http.Request) bool { return deleteOf(r).dryRun || r.URL.Query().Has("dryRun") }

func (c *Cache) keepWrite(w http.ResponseWriter, cl *client, lw *localWrite) (runtime.Object, error) {
	if err := c.vouch(cl); err != nil {
		return nil, err
	}
	if lw.body == nil {
		var err error
		if lw.body, err = readBody(w, lw.Request, maxWrite); err != nil {
			return nil, err
		}
	}
	return c.local.write(lw)
}

// passes returns the flight of a write that is the apiserver's to answer, else nil, and whether that is as the node is offline.
func (l *localWrites) passes(w *localWrite) (f *flight, off bool) {
	l.lock()
	defer l.mu.Unlock()
	if l.outage {
		return nil, true
	}
	if k := l.kept[w.sel.keptKey()]; k != nil && k.local() {
		return nil, false
	}
	f = l.flight(w.sel)
	f.by = w.id
	l.flights[f] = true
	return f, false
}

// keptParams are the query parameters of writes that change nothing in what is done here.
var keptParams = map[string]bool{"fieldManager": true, "fieldValidation": true, "timeout": true, "pretty": true}

// write carries w out as the apiserver would, on what is kept, and returns the answer.
func (l *localWrites) write(w *localWrite) (runtime.Object, error) {
	l.lock()
	defer l.mu.Unlock()
	switch gr := w.sel.gvr().GroupResource(); {
	case !slices.Contains(w.rule.Verbs, w.verb):
		return nil, l.refused("no preset names its verb")
	case w.sub != "" || w.sel.Name == "":
		return nil, l.refused("it is not of one whole object")
	case !l.writers[writerKey(gr, w.id)]:
		l.asking[gr] = w.id
		return nil, l.refused("the apiserver has not accepted the last one of this client")
	case otherParams(w.URL.Query()):
		return nil, l.refused("it has parameters that only the apiserver can heed")
	case slices.ContainsFunc(slices.Collect(maps.Values(l.aside)), SetAside.All):
		return nil, l.refused("the node has lost earlier ones")
	}
	k := l.kept[w.sel.keptKey()]
	if k == nil && w.verb != offlinewrites.VerbCreate || k != nil && k.unknown {
		return nil, l.refused("the node has no present version of the object")
	}
	if k != nil && k.Object != nil && (k.Version != w.sel.Version || k.Object.GetDeletionTimestamp() != nil || !l.owned(w.rule, k.Object)) {
		return nil, l.refused("the object is of another version, being deleted or not this node's")
	}
	switch w.verb {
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
	if k != nil && k.Object != nil {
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
	obj.SetCreationTimestamp(metav1.NewTime(l.c.now()))
	obj.SetGeneration(1)
	obj.SetManagedFields(nil)
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)
	n := *k
	n.Creator = w.id
	return l.made(w, n, obj)
}

func (l *localWrites) update(w *localWrite, k *kept) (runtime.Object, error) {
	gr := k.Resource
	if k.Object == nil {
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
		return nil, apierrors.NewInvalid(obj.GroupVersionKind().GroupKind(), k.Name,
			field.ErrorList{field.Invalid(field.NewPath("metadata", "resourceVersion"), 0, "must be specified for an update")})
	case rv != "" && rv != k.Object.GetResourceVersion():
		return nil, apierrors.NewConflict(gr, k.Name, errors.New("the object has been modified; please apply your changes to the latest version and try again"))
	case obj.GetUID() != "" && obj.GetUID() != k.Object.GetUID():
		return nil, apierrors.NewConflict(gr, k.Name, errors.New("the object has another UID: it was created anew"))
	}
	// As the apiserver, which does not let a client change these.
	obj.SetResourceVersion(k.Object.GetResourceVersion())
	obj.SetUID(k.Object.GetUID())
	obj.SetGeneration(k.Object.GetGeneration())
	obj.SetManagedFields(k.Object.GetManagedFields())
	obj.SetCreationTimestamp(k.Object.GetCreationTimestamp())
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)
	if equality.Semantic.DeepEqual(obj.Object, k.Object.Object) {
		return obj, nil
	}
	if !equality.Semantic.DeepEqual(withoutMeta(obj), withoutMeta(k.Object)) {
		obj.SetGeneration(obj.GetGeneration() + 1)
	}
	return l.made(w, *k, obj)
}

func withoutMeta(u *unstructured.Unstructured) map[string]any {
	out := maps.Clone(u.Object)
	delete(out, "metadata")
	return out
}

// patched is the JSON of what w's patch makes of k.
func (l *localWrites) patched(w *localWrite, k *kept) ([]byte, error) {
	mediaType, _, _ := mime.ParseMediaType(w.Header.Get("Content-Type"))
	old, err := k.Object.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var out []byte
	switch types.PatchType(mediaType) {
	case types.MergePatchType:
		out, err = jsonpatch.MergePatch(old, w.body)
	case types.JSONPatchType:
		var p jsonpatch.Patch
		if p, err = jsonpatch.DecodePatch(w.body); err != nil {
			break
		}
		if slices.ContainsFunc(p, func(op jsonpatch.Operation) bool { return op.Kind() == "copy" }) {
			return nil, l.refused("a copy can make a small patch large")
		}
		out, err = p.Apply(old)
	default:
		return nil, l.refused("the node does not know this kind of patch")
	}
	if err != nil {
		return nil, apierrors.NewGenericServerResponse(http.StatusUnprocessableEntity, "patch", k.Resource, k.Name, err.Error(), 0, false)
	}
	return out, nil
}

// made stores obj as what w makes of k, and returns the answer.
func (l *localWrites) made(w *localWrite, k kept, obj *unstructured.Unstructured) (runtime.Object, error) {
	if !l.owned(w.rule, obj) {
		return nil, l.refused("the object would not be this node's")
	}
	obj.SetResourceVersion(strconv.FormatUint(l.nextRV(), 10))
	k.hold(obj)
	return obj, l.keep(w, k)
}

// keep stores k, as changed by w.
func (l *localWrites) keep(w *localWrite, k kept) error {
	k.Writer, k.Dirty, k.Seq = w.id, true, l.nextRV()
	return l.stored(&k, l.put(&k, true))
}

// stored is what the client hears of an error in storing k.
func (l *localWrites) stored(k *kept, err error) error {
	if err == nil {
		return nil
	}
	l.c.cfg.Logf("cache: local writes: storing %s: %v", k, err)
	return l.refused("it could not be stored")
}

// nextRV is higher than any before, also after a loss of the file.
func (l *localWrites) nextRV() uint64 {
	l.lastRV = max(l.lastRV+1, localRV+uint64(max(l.c.now().UnixMicro(), 0)))
	return l.lastRV
}

func (l *localWrites) delete(w *localWrite, k *kept) (runtime.Object, error) {
	if k.Object == nil {
		return nil, apierrors.NewNotFound(k.Resource, k.Name)
	}
	var opts metav1.DeleteOptions
	if len(bytes.TrimSpace(w.body)) > 0 {
		if err := decodeKnown(w.body, &opts); err != nil {
			return nil, l.refused("the node does not know these options")
		}
	}
	if p := opts.PropagationPolicy; len(opts.DryRun) > 0 || (p != nil && *p != metav1.DeletePropagationBackground) || len(k.Object.GetFinalizers()) > 0 {
		return nil, l.refused("it is more than a plain deletion")
	}
	uid := k.Object.GetUID()
	if p := opts.Preconditions; p != nil && (p.UID != nil && *p.UID != uid || p.ResourceVersion != nil && *p.ResourceVersion != k.Object.GetResourceVersion()) {
		return nil, apierrors.NewConflict(k.Resource, k.Name, errors.New("the precondition failed: the object has another UID or version"))
	}
	n := *k
	n.Object = nil
	var err error
	if n.CoreUID == "" && n.Sent == "" { // the core has never heard of it
		err = l.stored(k, l.drop(k, true))
	} else {
		err = l.keep(w, n)
	}
	if err != nil {
		return nil, err
	}
	return &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusSuccess,
		Details: &metav1.StatusDetails{Name: k.Name, Group: k.Resource.Group, Kind: k.Resource.Resource, UID: uid}}, nil
}
