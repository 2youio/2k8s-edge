package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken/satokentest"
)

// fakeResource is a resource the fake apiserver serves.
type fakeResource struct {
	gvk        schema.GroupVersionKind
	namespaced bool
}

var fakeResources = map[string]fakeResource{
	"/v1/pods":                            {schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, true},
	"/v1/configmaps":                      {schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, true},
	"/v1/secrets":                         {schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, true},
	"/v1/services":                        {schema.GroupVersionKind{Version: "v1", Kind: "Service"}, true},
	"/v1/nodes":                           {schema.GroupVersionKind{Version: "v1", Kind: "Node"}, false},
	"/v1/persistentvolumeclaims":          {schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, true},
	"/v1/persistentvolumes":               {schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}, false},
	"node.k8s.io/v1/runtimeclasses":       {schema.GroupVersionKind{Group: "node.k8s.io", Version: "v1", Kind: "RuntimeClass"}, false},
	"storage.k8s.io/v1/csidrivers":        {schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "CSIDriver"}, false},
	"storage.k8s.io/v1/csinodes":          {schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "CSINode"}, false},
	"storage.k8s.io/v1/volumeattachments": {schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "VolumeAttachment"}, false},
	"coordination.k8s.io/v1/leases":       {schema.GroupVersionKind{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"}, true},
	"discovery.k8s.io/v1/endpointslices":  {schema.GroupVersionKind{Group: "discovery.k8s.io", Version: "v1", Kind: "EndpointSlice"}, true},
	"crd.projectcalico.org/v1/ippools":    {schema.GroupVersionKind{Group: "crd.projectcalico.org", Version: "v1", Kind: "IPPool"}, false},
	"crd.projectcalico.org/v1/tiers":      {schema.GroupVersionKind{Group: "crd.projectcalico.org", Version: "v1", Kind: "Tier"}, false},
	"example.com/v1/widgets":              {schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}, false},
	"example.com/v1/gadgets":              {schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Gadget"}, false},
	"example.com/v1/things":               {schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Thing"}, true},
	"/v1/endpoints":                       {schema.GroupVersionKind{Version: "v1", Kind: "Endpoints"}, true},
}

type fakeEvent struct {
	res string
	typ watch.EventType
	obj runtime.Object
	old runtime.Object // of a modified one
	rv  uint64
}

// as is ev as a watch with these selectors has it: an object may come to match, or cease to.
func (ev fakeEvent) as(fp fakePath, ls labels.Selector, fs fields.Selector) (watch.EventType, runtime.Object, bool) {
	is := selects(ev.obj, fp, ls, fs)
	if ev.old == nil {
		return ev.typ, ev.obj, is
	}
	switch was := selects(ev.old, fp, ls, fs); {
	case is && !was:
		return watch.Added, ev.obj, true
	case was && !is:
		obj := ev.old.DeepCopyObject()
		acc, _ := meta.Accessor(obj)
		acc.SetResourceVersion(strconv.FormatUint(ev.rv, 10))
		return watch.Deleted, obj, true
	}
	return ev.typ, ev.obj, is
}

type fakeReq struct {
	user, method, path, query, accept, contentType string
	body                                           []byte
}

// fakeAPI is an in-memory apiserver: tokens, deny rules, list, get, watch with
// a compactable event log, and recorded writes.
type fakeAPI struct {
	mu        sync.Mutex
	rv        uint64
	objs      map[string]map[string]runtime.Object
	log       []fakeEvent
	compacted uint64
	// goneAsEvent answers an expired watch with an ERROR event, else HTTP 410.
	goneAsEvent bool
	staleRV     uint64 // of lists that do not ask for the present objects, if set
	unversioned bool   // watch events have no resourceVersion
	users       map[string]string
	deny        map[string]bool // user|verb|resource
	unaudited   atomic.Bool     // answers are those of a proxy on the way
	unserved    map[string]bool // resources without their CRD
	writeStatus int
	reqs        []fakeReq
	changed     chan struct{}
	activeWatch map[string]int // user|path|query → open watches
	watchTotal  atomic.Int64
	issuer      *satokentest.Issuer
	// lifetime is how long issued tokens are good for; their status says expirationSeconds.
	lifetime time.Duration
}

func newFakeAPI(t testing.TB) *fakeAPI {
	return &fakeAPI{
		objs: map[string]map[string]runtime.Object{}, users: map[string]string{},
		deny: map[string]bool{}, unserved: map[string]bool{}, changed: make(chan struct{}), activeWatch: map[string]int{},
		rv: 100, issuer: satokentest.New(t), lifetime: 365 * 24 * time.Hour,
	}
}

func (f *fakeAPI) notify() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func resKey(obj runtime.Object) string {
	gvk := obj.GetObjectKind().GroupVersionKind()
	for k, r := range fakeResources {
		if r.gvk == gvk {
			return k
		}
	}
	panic("unknown kind " + gvk.String())
}

// put creates or updates obj, which must carry its kind.
func (f *fakeAPI) put(obj runtime.Object) runtime.Object {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj = obj.DeepCopyObject()
	res := resKey(obj)
	acc, _ := meta.Accessor(obj)
	f.rv++
	acc.SetResourceVersion(strconv.FormatUint(f.rv, 10))
	if acc.GetUID() == "" {
		acc.SetUID(types.UID("uid-" + acc.GetName()))
	}
	key := objectKey(acc.GetNamespace(), acc.GetName())
	if f.objs[res] == nil {
		f.objs[res] = map[string]runtime.Object{}
	}
	typ := watch.Added
	old, ok := f.objs[res][key]
	if ok {
		typ = watch.Modified
	}
	f.objs[res][key] = obj
	f.log = append(f.log, fakeEvent{res: res, typ: typ, obj: obj.DeepCopyObject(), old: old, rv: f.rv})
	f.notify()
	return obj.DeepCopyObject()
}

func (f *fakeAPI) remove(obj runtime.Object) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := resKey(obj)
	acc, _ := meta.Accessor(obj)
	key := objectKey(acc.GetNamespace(), acc.GetName())
	old, ok := f.objs[res][key]
	if !ok {
		return
	}
	delete(f.objs[res], key)
	f.rv++
	old = old.DeepCopyObject()
	oacc, _ := meta.Accessor(old)
	oacc.SetResourceVersion(strconv.FormatUint(f.rv, 10))
	f.log = append(f.log, fakeEvent{res: res, typ: watch.Deleted, obj: old, rv: f.rv})
	f.notify()
}

// denyFor refuses user verb on res from now on.
func (f *fakeAPI) denyFor(user, verb, res string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deny[user+"|"+verb+"|"+res] = true
}

// unserve takes a resource out of the API, or brings it back.
func (f *fakeAPI) unserve(res string, gone bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unserved[res] = gone
}

// compact makes every watch from before the current resourceVersion get 410.
func (f *fakeAPI) compact() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compacted = f.rv
}

// restore empties the cluster and takes it back to resourceVersion rv.
func (f *fakeAPI) restore(rv uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rv, f.compacted, f.log = rv, 0, nil
	f.objs = map[string]map[string]runtime.Object{}
}

// bookmark sends a bookmark at the current resourceVersion to watches that allow them.
func (f *fakeAPI) bookmark() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rv++
	f.log = append(f.log, fakeEvent{typ: watch.Bookmark, rv: f.rv})
	f.notify()
}

func (f *fakeAPI) requests(method, pathPrefix string) []fakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeReq
	for _, r := range f.reqs {
		if r.method == method && strings.HasPrefix(r.path, pathPrefix) {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeAPI) lists(path string) int {
	n := 0
	for _, r := range f.requests(http.MethodGet, path) {
		if r.path == path && !strings.Contains(r.query, "watch=") {
			n++
		}
	}
	return n
}

func (f *fakeAPI) openWatches() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for k, v := range f.activeWatch {
		if v > 0 {
			out[k] = v
		}
	}
	return out
}

type fakePath struct {
	res, namespace, name, sub string
}

func parseFakePath(p string) (fakePath, bool) {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	var fp fakePath
	var gv string
	switch {
	case len(parts) >= 3 && parts[0] == "api":
		gv, parts = "/"+parts[1], parts[2:]
	case len(parts) >= 4 && parts[0] == "apis":
		gv, parts = parts[1]+"/"+parts[2], parts[3:]
	default:
		return fp, false
	}
	if parts[0] == "watch" {
		parts = parts[1:]
	}
	if len(parts) >= 3 && parts[0] == "namespaces" {
		fp.namespace, parts = parts[1], parts[2:]
	}
	fp.res = gv + "/" + parts[0]
	if len(parts) > 1 {
		fp.name = parts[1]
	}
	if len(parts) > 2 {
		fp.sub = parts[2]
	}
	_, ok := fakeResources[fp.res]
	return fp, ok
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	user := f.users[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	f.mu.Unlock()
	if c := r.Header.Get("X-Fake-Cert"); c != "" {
		user = c
	}
	if !f.unaudited.Load() {
		w.Header().Set("Audit-Id", "x")
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, fakeReq{user: user, method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
		accept: r.Header.Get("Accept"), contentType: r.Header.Get("Content-Type"), body: body})
	f.mu.Unlock()
	if user == "" {
		f.status(w, r, apierrors.NewUnauthorized("Unauthorized"))
		return
	}
	switch r.URL.Path {
	case satoken.ConfigPath, satoken.KeysPath:
		f.issuer.ServeHTTP(w, r)
		return
	}
	if sa, ok := tokenRequestPath(r); ok {
		f.issueToken(w, r, sa, body)
		return
	}
	fp, ok := parseFakePath(r.URL.Path)
	f.mu.Lock()
	ok = ok && !f.unserved[fp.res]
	f.mu.Unlock()
	if !ok {
		http.Error(w, "404 page not found", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	verb := map[string]string{http.MethodPost: "create", http.MethodPut: "update", http.MethodPatch: "patch", http.MethodDelete: "delete"}[r.Method]
	switch {
	case verb != "":
	case strings.Contains(r.URL.Path, "/watch/"):
		verb = "watch"
	case fp.name != "":
		verb = "get"
	case q.Get("watch") == "true" || q.Get("watch") == "1":
		verb = "watch"
	default:
		verb = "list"
	}
	f.mu.Lock()
	denied := f.deny[user+"|"+verb+"|"+fp.res]
	f.mu.Unlock()
	if denied {
		gr := schema.GroupResource{Resource: fp.res}
		f.status(w, r, apierrors.NewForbidden(gr, fp.name, errors.New("denied")))
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "as=Table") {
		w.Header().Set("Content-Type", mediaJSON)
		_, _ = w.Write([]byte(`{"kind":"Table","apiVersion":"meta.k8s.io/v1","rows":[]}`))
		return
	}
	if r.Header.Get("Accept") == mediaProto && !builtin(fakeResources[fp.res].gvk) {
		f.status(w, r, apierrors.NewGenericServerResponse(http.StatusNotAcceptable, verb, schema.GroupResource{}, "", "", 0, false))
		return
	}
	switch verb {
	case "get":
		f.serveGet(w, r, fp)
	case "list":
		f.serveList(w, r, fp)
	case "watch":
		f.serveWatch(w, r, fp, user)
	default:
		f.serveWrite(w, r, fp, body)
	}
}

func (f *fakeAPI) encoding(r *http.Request, gvk schema.GroupVersionKind) string {
	if strings.Contains(r.Header.Get("Accept"), mediaProto) && builtin(gvk) {
		return mediaProto
	}
	return mediaJSON
}

func (f *fakeAPI) write(w http.ResponseWriter, r *http.Request, code int, obj runtime.Object) {
	mt := f.encoding(r, obj.GetObjectKind().GroupVersionKind())
	data, err := encode(obj, mt)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", mt)
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func (f *fakeAPI) status(w http.ResponseWriter, r *http.Request, err error) {
	st := statusObject(err)
	f.write(w, r, int(st.Code), st)
}

func (f *fakeAPI) serveGet(w http.ResponseWriter, r *http.Request, fp fakePath) {
	f.mu.Lock()
	obj, ok := f.objs[fp.res][fp.namespace+"/"+fp.name]
	if ok {
		obj = obj.DeepCopyObject()
	}
	f.mu.Unlock()
	if !ok {
		res := strings.Split(fp.res, "/")
		f.status(w, r, apierrors.NewNotFound(schema.GroupResource{Group: res[0], Resource: res[2]}, fp.name))
		return
	}
	f.write(w, r, http.StatusOK, obj)
}

func selects(obj runtime.Object, fp fakePath, ls labels.Selector, fs fields.Selector) bool {
	acc, _ := meta.Accessor(obj)
	if fp.namespace != "" && acc.GetNamespace() != fp.namespace {
		return false
	}
	return ls.Matches(labels.Set(acc.GetLabels())) && fs.Matches(fieldSet(acc))
}

func (f *fakeAPI) serveList(w http.ResponseWriter, r *http.Request, fp fakePath) {
	ls, _ := labels.Parse(r.URL.Query().Get("labelSelector"))
	fs, _ := fields.ParseSelector(r.URL.Query().Get("fieldSelector"))
	f.mu.Lock()
	var items []runtime.Object
	keys := make([]string, 0, len(f.objs[fp.res]))
	for k := range f.objs[fp.res] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if obj := f.objs[fp.res][k]; selects(obj, fp, ls, fs) {
			items = append(items, obj.DeepCopyObject())
		}
	}
	rv := strconv.FormatUint(f.rv, 10)
	if f.staleRV != 0 && r.URL.Query().Get("resourceVersion") != "" {
		rv = strconv.FormatUint(f.staleRV, 10)
	}
	f.mu.Unlock()
	// A continue token is how many items came before.
	from, _ := strconv.Atoi(r.URL.Query().Get("continue"))
	items = items[min(from, len(items)):]
	next := ""
	if n, _ := strconv.Atoi(r.URL.Query().Get("limit")); n > 0 && n < len(items) {
		items, next = items[:n], strconv.Itoa(from+n)
	}
	gvk := fakeResources[fp.res].gvk
	gvk.Kind += "List"
	list, err := newList(gvk, items, rv)
	if err != nil {
		panic(err)
	}
	lm, _ := meta.ListAccessor(list)
	lm.SetContinue(next)
	f.write(w, r, http.StatusOK, list)
}

func (f *fakeAPI) serveWrite(w http.ResponseWriter, r *http.Request, fp fakePath, body []byte) {
	f.mu.Lock()
	code := f.writeStatus
	obj, ok := f.objs[fp.res][fp.namespace+"/"+fp.name]
	if fp.name == "" { // a create: any will do
		for _, obj = range f.objs[fp.res] {
			ok = true
		}
	}
	f.mu.Unlock()
	if code == 0 && strings.HasPrefix(fp.res, "example.com/") {
		f.writeCustom(w, r, fp, body)
		return
	}
	if code != 0 {
		f.status(w, r, &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: int32(code), Reason: metav1.StatusReasonInvalid, Message: "write refused"}})
		return
	}
	if !ok {
		f.status(w, r, apierrors.NewNotFound(schema.GroupResource{Resource: fp.res}, fp.name))
		return
	}
	if p, isPod := obj.(*corev1.Pod); isPod && r.Method == http.MethodPatch && fp.sub == "status" {
		next, err := patchPod(p, body)
		if err != nil {
			panic(err)
		}
		obj = f.put(next)
	}
	f.write(w, r, http.StatusOK, obj.DeepCopyObject())
}

// writeCustom writes as the apiserver does.
func (f *fakeAPI) writeCustom(w http.ResponseWriter, r *http.Request, fp fakePath, body []byte) {
	gr := schema.GroupResource{Group: "example.com", Resource: strings.TrimPrefix(fp.res, "example.com/v1/")}
	now := &unstructured.Unstructured{}
	if r.Method != http.MethodDelete || len(body) > 0 {
		if err := utiljson.Unmarshal(body, &now.Object); err != nil {
			panic(err)
		}
	}
	if r.Method == http.MethodDelete && fp.name == "" {
		f.mu.Lock()
		all := slices.Collect(maps.Values(f.objs[fp.res]))
		f.mu.Unlock()
		sel, err := labels.Parse(r.URL.Query().Get("labelSelector"))
		if err != nil {
			panic(err)
		}
		for _, obj := range all {
			if dry, _, _ := unstructured.NestedStringSlice(now.Object, "dryRun"); len(dry) == 0 &&
				sel.Matches(labels.Set(obj.(*unstructured.Unstructured).GetLabels())) {
				f.remove(obj)
			}
		}
		f.write(w, r, http.StatusOK, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusSuccess})
		return
	}
	name := fp.name
	if name == "" {
		name = now.GetName()
	}
	f.mu.Lock()
	have, ok := f.objs[fp.res][objectKey(fp.namespace, name)].(*unstructured.Unstructured)
	f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && ok:
		f.status(w, r, apierrors.NewAlreadyExists(gr, name))
		return
	case r.Method != http.MethodPost && !ok:
		f.status(w, r, apierrors.NewNotFound(gr, name))
		return
	case r.Method == http.MethodDelete:
		uid, _, _ := unstructured.NestedString(now.Object, "preconditions", "uid")
		rv, _, _ := unstructured.NestedString(now.Object, "preconditions", "resourceVersion")
		if (uid != "" && uid != string(have.GetUID())) || (rv != "" && rv != have.GetResourceVersion()) {
			f.status(w, r, apierrors.NewConflict(gr, name, errors.New("precondition")))
			return
		}
		if len(have.GetFinalizers()) > 0 {
			now := metav1.Now()
			have = have.DeepCopy()
			have.SetDeletionTimestamp(&now)
			have.SetDeletionGracePeriodSeconds(new(int64))
			f.write(w, r, http.StatusOK, f.put(have))
			return
		}
		if dry, _, _ := unstructured.NestedStringSlice(now.Object, "dryRun"); len(dry) == 0 {
			f.remove(have)
		}
		f.write(w, r, http.StatusOK, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusSuccess,
			Details: &metav1.StatusDetails{Name: name, Group: gr.Group, Kind: gr.Resource, UID: have.GetUID()}})
		return
	case r.Method == http.MethodPut:
		if now.GetResourceVersion() != have.GetResourceVersion() || (now.GetUID() != "" && now.GetUID() != have.GetUID()) {
			f.status(w, r, apierrors.NewConflict(gr, name, errors.New("modified")))
			return
		}
		now.SetUID(have.GetUID())
		if have.GetDeletionTimestamp() != nil {
			now.SetDeletionTimestamp(have.GetDeletionTimestamp())
			now.SetDeletionGracePeriodSeconds(have.GetDeletionGracePeriodSeconds())
			if len(now.GetFinalizers()) == 0 {
				f.remove(have)
				f.write(w, r, http.StatusOK, now)
				return
			}
		}
	case r.Method == http.MethodPost:
		now.SetUID(uuid.NewUUID())
	}
	code := http.StatusOK
	if r.Method == http.MethodPost {
		code = http.StatusCreated
	}
	f.write(w, r, code, f.put(now))
}

func patchPod(p *corev1.Pod, patch []byte) (*corev1.Pod, error) {
	old, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	data, err := strategicpatch.StrategicMergePatch(old, patch, corev1.Pod{})
	if err != nil {
		return nil, err
	}
	next := &corev1.Pod{}
	return next, json.Unmarshal(data, next)
}

// issueToken answers a TokenRequest as the apiserver does, and accepts the token.
func (f *fakeAPI) issueToken(w http.ResponseWriter, r *http.Request, sa Identity, body []byte) {
	obj, err := decode(body)
	if err != nil {
		f.status(w, r, apierrors.NewBadRequest(err.Error()))
		return
	}
	tr := obj.(*authnv1.TokenRequest)
	f.mu.Lock()
	code := f.writeStatus
	f.mu.Unlock()
	if code != 0 {
		f.status(w, r, apierrors.NewGenericServerResponse(code, "create", schema.GroupResource{}, "", "", 0, false))
		return
	}
	if len(tr.Spec.Audiences) == 0 {
		tr.Spec.Audiences = []string{satokentest.URL}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tr.Status.Token = f.issuer.Token(string(sa), time.Now().Add(f.lifetime), tr.Spec.Audiences...)
	tr.Status.ExpirationTimestamp = metav1.NewTime(time.Now().Add(time.Duration(*tr.Spec.ExpirationSeconds) * time.Second))
	f.users[tr.Status.Token] = string(sa)
	f.write(w, r, http.StatusCreated, tr)
}

func (f *fakeAPI) serveWatch(w http.ResponseWriter, r *http.Request, fp fakePath, user string) {
	q := r.URL.Query()
	initial := q.Get("sendInitialEvents") == "true"
	from, err := strconv.ParseUint(q.Get("resourceVersion"), 10, 64)
	if err != nil && !initial {
		f.status(w, r, apierrors.NewBadRequest("fake watches need a resourceVersion"))
		return
	}
	ls, _ := labels.Parse(q.Get("labelSelector"))
	fs, _ := fields.ParseSelector(q.Get("fieldSelector"))
	bookmarks := q.Get("allowWatchBookmarks") == "true"
	f.mu.Lock()
	expired, tooLarge := from < f.compacted && !initial, from > f.rv
	f.mu.Unlock()
	if tooLarge {
		err := apierrors.NewTimeoutError("Too large resource version", 1)
		err.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: metav1.CauseTypeResourceVersionTooLarge}}
		f.status(w, r, err)
		return
	}
	gone := apierrors.NewResourceExpired(fmt.Sprintf("too old resource version: %d", from))
	if expired && !f.goneAsEvent {
		f.status(w, r, gone)
		return
	}
	key := user + "|" + r.URL.Path + "|" + ls.String() + "|" + fs.String()
	f.mu.Lock()
	f.activeWatch[key]++
	f.mu.Unlock()
	f.watchTotal.Add(1)
	defer func() {
		f.mu.Lock()
		f.activeWatch[key]--
		f.mu.Unlock()
	}()
	gvk := fakeResources[fp.res].gvk
	mt := f.encoding(r, gvk)
	info, _ := serializerFor(mt)
	w.Header().Set("Content-Type", target{mediaType: mt}.watchContentType())
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	fw := info.StreamSerializer.Framer.NewFrameWriter(w)
	send := func(typ watch.EventType, obj runtime.Object) bool {
		if f.unversioned {
			obj = obj.DeepCopyObject()
			acc, _ := meta.Accessor(obj)
			acc.SetResourceVersion("")
		}
		raw, err := encode(obj, mt)
		if err != nil {
			panic(err)
		}
		err = info.StreamSerializer.Serializer.Encode(&metav1.WatchEvent{Type: string(typ), Object: runtime.RawExtension{Raw: raw}}, fw)
		w.(http.Flusher).Flush()
		return err == nil
	}
	if expired {
		send(watch.Error, statusObject(gone))
		return
	}
	ctx := r.Context()
	if s := q.Get("timeoutSeconds"); s != "" {
		n, _ := strconv.Atoi(s)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(n)*time.Second)
		defer cancel()
	}
	pos := from
	if initial {
		f.mu.Lock()
		pos = f.rv
		objs := slices.Collect(maps.Values(f.objs[fp.res]))
		f.mu.Unlock()
		for _, obj := range objs {
			if selects(obj, fp, ls, fs) && !send(watch.Added, obj) {
				return
			}
		}
		end := newObject(gvk)
		acc, _ := meta.Accessor(end)
		acc.SetResourceVersion(strconv.FormatUint(pos, 10))
		acc.SetAnnotations(map[string]string{metav1.InitialEventsAnnotationKey: "true"})
		if !send(watch.Bookmark, end) {
			return
		}
	}
	for {
		f.mu.Lock()
		var pending []fakeEvent
		for _, ev := range f.log {
			if ev.rv > pos {
				pending = append(pending, ev)
			}
		}
		changed := f.changed
		f.mu.Unlock()
		for _, ev := range pending {
			pos = ev.rv
			switch {
			case ev.typ == watch.Bookmark && bookmarks:
				obj := newObject(gvk)
				acc, _ := meta.Accessor(obj)
				acc.SetResourceVersion(strconv.FormatUint(ev.rv, 10))
				if !send(watch.Bookmark, obj) {
					return
				}
			case ev.typ != watch.Bookmark && ev.res == fp.res:
				if typ, obj, ok := ev.as(fp, ls, fs); ok && !send(typ, obj) {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

// fakeTunnel is the upstream RoundTripper with a switch to cut it, which also
// breaks every response in flight.
type fakeTunnel struct {
	base http.RoundTripper
	down atomic.Bool
	mu   sync.Mutex
	open map[*context.CancelFunc]struct{}
}

func newTunnel(base http.RoundTripper) *fakeTunnel {
	return &fakeTunnel{base: base, open: map[*context.CancelFunc]struct{}{}}
}

func (t *fakeTunnel) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.down.Load() {
		return nil, errors.New("tunnel down")
	}
	ctx, cancel := context.WithCancel(r.Context())
	r = r.Clone(ctx)
	t.mu.Lock()
	t.open[&cancel] = struct{}{}
	t.mu.Unlock()
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		t.forget(&cancel)
		return nil, err
	}
	resp.Body = &tunnelBody{ReadCloser: resp.Body, ctx: ctx, done: func() { t.forget(&cancel) }}
	return resp, nil
}

func (t *fakeTunnel) forget(cancel *context.CancelFunc) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.open[cancel]; ok {
		delete(t.open, cancel)
		(*cancel)()
	}
}

// set cuts (true) or restores the tunnel.
func (t *fakeTunnel) set(down bool) {
	t.down.Store(down)
	if !down {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for c := range t.open {
		(*c)()
		delete(t.open, c)
	}
}

// with returns a tunnel sharing t's switch but adding header.
func (t *fakeTunnel) with(header http.Header) http.RoundTripper {
	return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		for k, v := range header {
			r.Header[k] = v
		}
		return t.RoundTrip(r)
	})
}

type tunnelBody struct {
	io.ReadCloser
	ctx  context.Context
	done func()
}

// Read delivers nothing once the tunnel is cut, whatever is still in flight.
func (b *tunnelBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.ctx.Err() != nil {
		return 0, b.ctx.Err()
	}
	return n, err
}

func (b *tunnelBody) Close() error {
	b.done()
	return b.ReadCloser.Close()
}

func unstructuredObj(apiVersion, kind, ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}
