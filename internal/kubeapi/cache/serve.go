package cache

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

// serveRead answers a get or list: online from the apiserver's answer, which
// it stores, offline from the store.
func (c *Cache) serveRead(w http.ResponseWriter, r *http.Request, cl *client, req *request) {
	sel := req.selector()
	q := sel.query()
	for _, k := range []string{"resourceVersion", "resourceVersionMatch"} {
		if v := r.URL.Query().Get(k); v != "" {
			q.Set(k, v)
		}
	}
	obj, err := c.fetch(r.Context(), cl, sel.path(), q)
	switch {
	case err == nil:
		c.storeRead(cl, sel, obj)
		if req.verb == verbGet {
			c.writeObject(w, r, cl, req, obj)
			return
		}
		items, rv, err := listItems(obj)
		if err != nil {
			writeStatus(w, r, err)
			return
		}
		c.writeList(w, r, cl, req, obj.GetObjectKind().GroupVersionKind(), items, rv)
		return
	case !isOffline(err):
		if req.verb == verbGet && apierrors.IsNotFound(err) && cl.known {
			if derr := c.dropSelection(cl.id, sel); derr != nil {
				c.cfg.Logf("cache: dropping %s: %v", sel.key(), derr)
			}
		}
		writeStatus(w, r, err)
		return
	}
	if !cl.known {
		c.unavailable(w, r)
		return
	}
	if req.verb == verbGet {
		c.serveStoredGet(w, r, cl, req)
	} else {
		c.serveStoredList(w, r, cl, req)
	}
}

// storeRead stores an online answer under the client's identity.
func (c *Cache) storeRead(cl *client, sel selector, obj runtime.Object) {
	s, err := c.selection(cl.id, sel)
	if err == nil {
		if sel.Get {
			var rv uint64
			_, rvs, kerr := objectKey(obj)
			if rv, err = parseRV(rvs); kerr == nil && err == nil {
				err = s.replace(typeMeta(obj), []runtime.Object{obj}, rv)
			}
		} else {
			err = c.storeList(s, obj)
		}
	}
	if err != nil {
		c.cfg.Logf("cache: storing %s for %s: %v", sel.key(), cl.id, err)
	}
}

func (c *Cache) dropSelection(id Identity, sel selector) error {
	s, err := c.selection(id, sel)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stored, s.meta = false, selMeta{Selector: sel}
	return c.store.drop(string(id), sel.key())
}

// covers reports whether stored list selection m holds every object of req,
// so req is m's set filtered by req's namespace, labels and fields.
func covers(m selMeta, req *request) bool {
	if m.Selector.Get || m.Selector.gvr() != req.gvr || m.Selector.Labels != "" {
		return false
	}
	if m.Selector.Namespace != "" && m.Selector.Namespace != req.namespace {
		return false
	}
	have, err := fields.ParseSelector(m.Selector.Fields)
	if err != nil {
		return false
	}
	var want []fields.Requirement
	if req.fields != nil {
		want = req.fields.Requirements()
	}
	for _, h := range have.Requirements() {
		if !slices.Contains(want, h) {
			return false
		}
	}
	return true
}

// candidates are id's stored selections that keep, newest first.
func (c *Cache) candidates(id Identity, keep func(selMeta) bool) ([]selMeta, error) {
	metas, err := c.store.metas(string(id))
	if err != nil {
		return nil, err
	}
	var out []selMeta
	for _, m := range metas {
		if keep(m) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b selMeta) int { return compareRV(b.RV, a.RV) })
	return out, nil
}

func compareRV(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (c *Cache) serveStoredList(w http.ResponseWriter, r *http.Request, cl *client, req *request) {
	sel := req.selector()
	m, found, err := c.store.meta(string(cl.id), sel.key())
	if err != nil {
		writeStatus(w, r, err)
		return
	}
	filter := false
	if !found {
		cands, err := c.candidates(cl.id, func(m selMeta) bool { return covers(m, req) })
		if err != nil {
			writeStatus(w, r, err)
			return
		}
		if len(cands) == 0 {
			c.unavailable(w, r)
			return
		}
		m, filter = cands[0], true
	}
	objs, err := c.store.objects(string(cl.id), m.Selector.key())
	if err != nil {
		writeStatus(w, r, err)
		return
	}
	items := make([]runtime.Object, 0, len(objs))
	for _, o := range objs {
		obj, err := fromStored(o)
		if err != nil {
			writeStatus(w, r, err)
			return
		}
		if !filter || matches(obj, req) {
			items = append(items, obj)
		}
	}
	c.writeList(w, r, cl, req, m.gvk(), items, strconv.FormatUint(m.RV, 10))
}

// matches applies req's namespace, label and field selectors to obj.
func matches(obj runtime.Object, req *request) bool {
	acc, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	if req.namespace != "" && acc.GetNamespace() != req.namespace {
		return false
	}
	return req.labels.Matches(labels.Set(acc.GetLabels())) && req.fields.Matches(fields.Set(fieldSet(obj)))
}

// serveStoredGet answers from the newest stored selection that can tell: one
// holding the object, or an unfiltered one without it (404).
func (c *Cache) serveStoredGet(w http.ResponseWriter, r *http.Request, cl *client, req *request) {
	key := req.selector().key()
	cands, err := c.candidates(cl.id, func(m selMeta) bool {
		ms := m.Selector
		if ms.Get {
			return ms.key() == key
		}
		return ms.gvr() == req.gvr && (ms.Namespace == "" || ms.Namespace == req.namespace)
	})
	if err != nil {
		writeStatus(w, r, err)
		return
	}
	objKey := req.namespace + "/" + req.name
	for _, m := range cands {
		o, found, err := c.store.object(string(cl.id), m.Selector.key(), objKey)
		if err != nil {
			writeStatus(w, r, err)
			return
		}
		if found {
			obj, err := fromStored(o)
			if err != nil {
				writeStatus(w, r, err)
				return
			}
			c.writeObject(w, r, cl, req, obj)
			return
		}
		if m.Selector.Labels == "" && m.Selector.Fields == "" {
			gr := schema.GroupResource{Group: req.gvr.Group, Resource: req.gvr.Resource}
			writeStatus(w, r, apierrors.NewNotFound(gr, req.name))
			return
		}
	}
	c.unavailable(w, r)
}

// filtered applies Config.Filter.
func (c *Cache) filtered(id Identity, gvr schema.GroupVersionResource, obj runtime.Object) (runtime.Object, bool) {
	if c.cfg.Filter == nil {
		return obj, true
	}
	return c.cfg.Filter(id, gvr, obj)
}

func (c *Cache) writeObject(w http.ResponseWriter, r *http.Request, cl *client, req *request, obj runtime.Object) {
	obj, ok := c.filtered(cl.id, req.gvr, obj)
	if !ok {
		gr := schema.GroupResource{Group: req.gvr.Group, Resource: req.gvr.Resource}
		writeStatus(w, r, apierrors.NewNotFound(gr, req.name))
		return
	}
	t, ok := negotiate(r.Header.Get("Accept"), req.verb, builtin(obj.GetObjectKind().GroupVersionKind()))
	if !ok {
		writeStatus(w, r, notAcceptable())
		return
	}
	if t.metaGV != nil {
		p, err := partial(obj, *t.metaGV)
		if err != nil {
			writeStatus(w, r, err)
			return
		}
		obj = p
	}
	writeEncoded(w, r, t, req.verb, http.StatusOK, obj)
}

func (c *Cache) writeList(w http.ResponseWriter, r *http.Request, cl *client, req *request, gvk schema.GroupVersionKind, items []runtime.Object, rv string) {
	out := items[:0:0]
	for _, it := range items {
		if it, ok := c.filtered(cl.id, req.gvr, it); ok {
			out = append(out, it)
		}
	}
	t, ok := negotiate(r.Header.Get("Accept"), req.verb, builtin(gvk))
	if !ok {
		writeStatus(w, r, notAcceptable())
		return
	}
	var list runtime.Object
	var err error
	if t.metaGV != nil {
		list, err = partialList(out, rv, *t.metaGV)
	} else {
		list, err = newList(gvk, out, rv)
	}
	if err != nil {
		writeStatus(w, r, err)
		return
	}
	writeEncoded(w, r, t, req.verb, http.StatusOK, list)
}

func writeEncoded(w http.ResponseWriter, r *http.Request, t target, verb string, code int, obj runtime.Object) {
	data, err := encode(obj, t.mediaType)
	if err != nil {
		if code == http.StatusOK {
			writeStatus(w, r, err)
		}
		return
	}
	w.Header().Set("Content-Type", t.contentType(verb))
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

// writeStatus answers err as a Status in the client's encoding.
func writeStatus(w http.ResponseWriter, r *http.Request, err error) {
	var st apierrors.APIStatus
	if !errors.As(err, &st) {
		st = apierrors.NewInternalError(err)
	}
	status := st.Status()
	status.SetGroupVersionKind(metav1.SchemeGroupVersion.WithKind("Status"))
	status.APIVersion = "v1"
	t, ok := negotiate(r.Header.Get("Accept"), verbGet, true)
	if !ok || t.metaGV != nil {
		t = target{mediaType: mediaJSON}
	}
	code := int(status.Code)
	if code == 0 {
		code = http.StatusInternalServerError
	}
	writeEncoded(w, r, t, verbGet, code, &status)
}

func unauthorized() error { return apierrors.NewUnauthorized("Unauthorized") }

func notAcceptable() error {
	return apierrors.NewGenericServerResponse(http.StatusNotAcceptable, "get", schema.GroupResource{}, "", "no acceptable encoding", 0, false)
}

// unavailable answers 503: the apiserver is unreachable and the cache cannot answer.
func (c *Cache) unavailable(w http.ResponseWriter, r *http.Request) {
	secs := int(c.cfg.RetryAfter / time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeStatus(w, r, apierrors.NewServiceUnavailable("the apiserver is unreachable and the cache cannot answer"))
}

// serveWatch serves a local watch from the selection's set and history, fed
// by the selection's upstream watch.
func (c *Cache) serveWatch(w http.ResponseWriter, r *http.Request, cl *client, req *request) {
	sel := req.selector()
	s, err := c.selection(cl.id, sel)
	if err != nil {
		writeStatus(w, r, err)
		return
	}
	if _, stored := s.snapshot(); !stored || !cl.known {
		// First sight of this client or selection: the apiserver authorizes it.
		if err := c.relist(r.Context(), cl, s); err != nil {
			if isOffline(err) {
				c.unavailable(w, r)
			} else {
				writeStatus(w, r, err)
			}
			return
		}
	}
	c.remember(cl)
	wch, first, err := s.subscribe(req.rv, req.bookmarks, req.initial)
	var tooNew errTooNew
	if errors.As(err, &tooNew) {
		if rerr := c.relist(r.Context(), cl, s); rerr == nil {
			wch, first, err = s.subscribe(req.rv, req.bookmarks, req.initial)
		}
	}
	if err != nil {
		var expired errExpired
		if errors.As(err, &expired) || errors.As(err, &tooNew) {
			err = apierrors.NewResourceExpired(err.Error())
		}
		writeStatus(w, r, err)
		return
	}
	defer s.unsubscribe(wch)
	m, _ := s.snapshot()
	itemKind := itemGVK(m.gvk())
	t, ok := negotiate(r.Header.Get("Accept"), verbWatch, builtin(itemKind))
	if !ok {
		writeStatus(w, r, notAcceptable())
		return
	}
	info, _ := serializerFor(t.mediaType)
	enc := info.StreamSerializer.Serializer
	fw := info.StreamSerializer.Framer.NewFrameWriter(w)
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", t.contentType(verbWatch))
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	send := func(ev event) bool {
		obj, ok := c.watchObject(cl, req, t, itemKind, ev)
		if !ok {
			return true
		}
		raw, err := encode(obj, t.mediaType)
		if err != nil {
			c.cfg.Logf("cache: encoding watch event: %v", err)
			return false
		}
		we := &metav1.WatchEvent{Type: string(ev.typ), Object: runtime.RawExtension{Raw: raw}}
		if err := enc.Encode(we, fw); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	for _, ev := range first {
		if !send(ev) {
			return
		}
	}
	var timeout <-chan time.Time
	if req.timeout > 0 {
		timer := time.NewTimer(req.timeout)
		defer timer.Stop()
		timeout = timer.C
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-timeout:
			return
		case ev, ok := <-wch.ch:
			if !ok || !send(ev) || ev.typ == watch.Error {
				return
			}
		}
	}
}

// initialEventsAnnotation marks the bookmark that ends sendInitialEvents.
const initialEventsAnnotation = "k8s.io/initial-events-end"

// watchObject is the object of a local watch event in the client's form.
func (c *Cache) watchObject(cl *client, req *request, t target, itemKind schema.GroupVersionKind, ev event) (runtime.Object, bool) {
	switch ev.typ {
	case watch.Error:
		st := *ev.status
		st.APIVersion, st.Kind = "v1", "Status"
		return &st, true
	case watch.Bookmark:
		var obj runtime.Object
		if t.metaGV != nil {
			obj = &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: t.metaGV.String(), Kind: "PartialObjectMetadata"}}
		} else {
			obj = newObject(itemKind)
		}
		acc, err := meta.Accessor(obj)
		if err != nil {
			return nil, false
		}
		acc.SetResourceVersion(strconv.FormatUint(ev.rv, 10))
		if ev.initialEnd {
			acc.SetAnnotations(map[string]string{initialEventsAnnotation: "true"})
		}
		return obj, true
	}
	obj, ok := c.filtered(cl.id, req.gvr, ev.obj)
	if !ok {
		return nil, false
	}
	if t.metaGV != nil {
		p, err := partial(obj, *t.metaGV)
		if err != nil {
			c.cfg.Logf("cache: metadata of watch event: %v", err)
			return nil, false
		}
		return p, true
	}
	return obj, true
}
