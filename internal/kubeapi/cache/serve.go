package cache

import (
	"cmp"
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
	"k8s.io/apimachinery/pkg/util/wait"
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
	var base uint64
	if q.Get("resourceVersion") == "" {
		m, err := c.cfg.Store.meta(string(cl.id), sel.key())
		if err != nil {
			c.cfg.Logf("cache: reading %s of %s: %v", sel.path(), cl.id, err)
		}
		base = m.RV
	}
	answer, err := c.fetch(r.Context(), cl, sel, q, false)
	switch {
	case err == nil:
		_ = c.storeRead(cl.id, sel, answer, base) // the answer is good without
		if req.verb == verbList {
			var items []runtime.Object
			var rv string
			if items, rv, err = listItems(answer); err == nil {
				answer, err = c.listAnswer(cl, req, answer.GetObjectKind().GroupVersionKind(), items, rv)
			}
		} else {
			answer, err = c.objectAnswer(cl, req, answer)
		}
	case !isOffline(err):
	case !cl.known:
		err = c.unavailable()
	case sel.Get:
		answer, err = c.storedGet(cl, req)
	default:
		answer, err = c.storedList(cl, req)
	}
	if err == nil {
		c.touch(cl.id, sel)
		err = writeEncoded(w, req.target, req.verb, http.StatusOK, answer)
	}
	if err != nil {
		writeStatus(w, r, err)
	}
}

// touch keeps sel from being pruned.
func (c *Cache) touch(id Identity, sel selector) {
	if err := c.cfg.Store.touch(string(id), sel.key(), c.now(), c.cfg.Retention/10); err != nil {
		c.cfg.Logf("cache: %s of %s: %v", sel.path(), id, err)
	}
}

// storeRead stores an online answer under the client's identity (see
// supersededBy for base). It logs failures to write.
func (c *Cache) storeRead(id Identity, sel selector, obj runtime.Object, base uint64) error {
	rv, err := objectRV(obj)
	if err != nil {
		return err
	}
	if !sel.Get {
		s, err := c.selection(id, sel)
		if err != nil {
			return err
		}
		return c.storeList(s, obj, rv, base)
	}
	if rv == base {
		return nil
	}
	o, err := toStored(obj)
	if err != nil {
		return err
	}
	m := newMeta(sel, obj.GetObjectKind().GroupVersionKind(), rv)
	r, err := c.cfg.Store.replace(string(id), sel.key(), m, []storedObject{o}, base, c.now())
	if err != nil {
		c.cfg.Logf("cache: storing %s for %s: %v", sel.path(), id, err)
	}
	c.outdate(r.stale)
	return err
}

// covers reports whether stored list selection m holds every object req
// selects, so that req is m's set filtered by matches.
func covers(m selMeta, req *request) bool {
	s := m.Selector
	if s.Get || s.gvr() != req.gvr || (s.Labels != "" && s.Labels != req.labels.String()) ||
		(s.Namespace != "" && s.Namespace != req.namespace) {
		return false
	}
	have, err := fields.ParseSelector(s.Fields)
	if err != nil {
		return false
	}
	want := req.fields.Requirements()
	return !slices.ContainsFunc(have.Requirements(), func(h fields.Requirement) bool {
		return !slices.Contains(want, h)
	})
}

// matches applies req's namespace, label and field selectors to obj.
func matches(obj runtime.Object, req *request) bool {
	acc, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	return (req.namespace == "" || acc.GetNamespace() == req.namespace) &&
		req.labels.Matches(labels.Set(acc.GetLabels())) && req.fields.Matches(fieldSet(acc))
}

// candidates are id's stored selections that keep, newest first.
func (c *Cache) candidates(id Identity, keep func(selMeta) bool) ([]selMeta, error) {
	metas, err := c.cfg.Store.metas(string(id))
	if err != nil {
		return nil, err
	}
	metas = slices.DeleteFunc(metas, func(m selMeta) bool { return !keep(m) })
	slices.SortFunc(metas, func(a, b selMeta) int { return cmp.Compare(b.RV, a.RV) })
	return metas, nil
}

// storedList answers a list from the newest stored selection that covers it.
func (c *Cache) storedList(cl *client, req *request) (runtime.Object, error) {
	cands, err := c.candidates(cl.id, func(m selMeta) bool { return covers(m, req) })
	if err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, c.unavailable()
	}
	m := cands[0]
	objs, err := c.cfg.Store.objects(string(cl.id), m.Selector.key())
	if err != nil {
		return nil, err
	}
	items := make([]runtime.Object, 0, len(objs))
	for _, o := range objs {
		obj, err := decode(o.Data)
		if err != nil {
			return nil, err
		}
		if matches(obj, req) {
			items = append(items, obj)
		}
	}
	return c.listAnswer(cl, req, m.gvk(), items, strconv.FormatUint(m.RV, 10))
}

// storedGet answers a get from the newest stored selection that can tell: one
// holding the object, or one that would hold it if it existed (404).
func (c *Cache) storedGet(cl *client, req *request) (runtime.Object, error) {
	key := req.selector().key()
	byName := *req
	byName.fields = fields.OneTermEqualSelector("metadata.name", req.name)
	cands, err := c.candidates(cl.id, func(m selMeta) bool {
		s := m.Selector
		return s.key() == key || (!s.Get && s.gvr() == req.gvr && (s.Namespace == "" || s.Namespace == req.namespace))
	})
	if err != nil {
		return nil, err
	}
	for _, m := range cands {
		data, err := c.cfg.Store.object(string(cl.id), m.Selector.key(), objectKey(req.namespace, req.name))
		if err != nil {
			return nil, err
		}
		if data != nil {
			obj, err := decode(data)
			if err != nil {
				return nil, err
			}
			return c.objectAnswer(cl, req, obj)
		}
		if covers(m, &byName) {
			return nil, apierrors.NewNotFound(req.gvr.GroupResource(), req.name)
		}
	}
	return nil, c.unavailable()
}

// filtered applies Config.Filter.
func (c *Cache) filtered(id Identity, gvr schema.GroupVersionResource, obj runtime.Object) runtime.Object {
	if c.cfg.Filter == nil {
		return obj
	}
	return c.cfg.Filter(id, gvr, obj)
}

// objectAnswer is obj in the form the client asked for.
func (c *Cache) objectAnswer(cl *client, req *request, obj runtime.Object) (runtime.Object, error) {
	obj = c.filtered(cl.id, req.gvr, obj)
	if gv := req.target.metaGV; gv != nil {
		return partial(obj, *gv)
	}
	return obj, nil
}

// listAnswer is a list of items in the form the client asked for.
func (c *Cache) listAnswer(cl *client, req *request, gvk schema.GroupVersionKind, items []runtime.Object, rv string) (runtime.Object, error) {
	for i, it := range items {
		items[i] = c.filtered(cl.id, req.gvr, it)
	}
	if gv := req.target.metaGV; gv != nil {
		return partialList(items, rv, *gv)
	}
	return newList(gvk, items, rv)
}

// writeEncoded answers obj, or returns an error having written nothing.
func writeEncoded(w http.ResponseWriter, t target, verb string, code int, obj runtime.Object) error {
	data, err := encode(obj, t.mediaType)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", t.contentType(verb))
	w.WriteHeader(code)
	_, _ = w.Write(data)
	return nil
}

// writeStatus answers err as a Status in the client's encoding.
func writeStatus(w http.ResponseWriter, r *http.Request, err error) {
	t, ok := negotiate(r.Header.Get("Accept"), verbGet, true)
	if !ok || t.metaGV != nil {
		t = target{mediaType: mediaJSON}
	}
	if secs, ok := apierrors.SuggestsClientDelay(err); ok {
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	st := statusObject(err)
	_ = writeEncoded(w, t, verbGet, cmp.Or(int(st.Code), http.StatusInternalServerError), st)
}

// unavailable is the 503 for an unreachable apiserver and no cached answer.
func (c *Cache) unavailable() error {
	err := apierrors.NewServiceUnavailable("the apiserver is unreachable and the cache cannot answer")
	err.ErrStatus.Details = &metav1.StatusDetails{RetryAfterSeconds: int32(c.cfg.RetryAfter / time.Second)}
	return err
}

// serveWatch serves a local watch from the selection's set and history, fed
// by the selection's upstream watch.
func (c *Cache) serveWatch(w http.ResponseWriter, r *http.Request, cl *client, req *request) {
	s, wch, first, err := c.openWatch(r, cl, req)
	if err != nil {
		switch {
		case isOffline(err):
			writeStatus(w, r, c.unavailable())
		case apierrors.IsForbidden(err), !isStatus(err):
			// No list to watch from, or it cannot be kept; the apiserver may
			// still allow the watch.
			c.passthrough(w, r, cl)
		default:
			writeStatus(w, r, err)
		}
		return
	}
	defer s.unsubscribe(wch)
	c.touch(cl.id, s.sel)
	info, _ := serializerFor(req.target.mediaType)
	fw := info.StreamSerializer.Framer.NewFrameWriter(w)
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", req.target.contentType(verbWatch))
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	send := func(ev event) error {
		obj, err := c.watchObject(cl, req, wch.kind, ev)
		if err != nil {
			return err
		}
		raw, err := encode(obj, req.target.mediaType)
		if err != nil {
			return err
		}
		we := &metav1.WatchEvent{Type: string(ev.typ), Object: runtime.RawExtension{Raw: raw}}
		if err := info.StreamSerializer.Serializer.Encode(we, fw); err != nil {
			return err
		}
		return rc.Flush()
	}
	for _, ev := range first {
		if send(ev) != nil {
			return
		}
	}
	timeout := time.After(watchTimeout(req))
	for {
		select {
		case <-r.Context().Done():
			return
		case <-c.ctx.Done():
			return
		case <-timeout:
			return
		case ev, ok := <-wch.ch:
			if !ok {
				return
			}
			if err := send(ev); err != nil {
				if r.Context().Err() == nil {
					c.cfg.Logf("cache: watch event to %s: %v", cl.id, err)
				}
				return
			}
		}
	}
}

// watchTimeout is the client's limit, else the apiserver's own default: the
// client is authorized again when it comes back.
func watchTimeout(req *request) time.Duration {
	return cmp.Or(req.timeout, wait.Jitter(30*time.Minute, 1))
}

// openWatch authorizes req, fills its selection and subscribes to it.
func (c *Cache) openWatch(r *http.Request, cl *client, req *request) (*selection, *watcher, []event, error) {
	var from uint64
	if req.rv != "" {
		var err error
		if from, err = parseRV(req.rv); err != nil {
			return nil, nil, nil, apierrors.NewBadRequest("invalid resourceVersion: " + err.Error())
		}
	}
	sel := req.selector()
	m, live, err := c.state(cl.id, sel)
	if err != nil {
		return nil, nil, nil, err
	}
	// The client is authorized by the answer it needs, before anything is kept
	// for it. Without a resourceVersion it wants the most recent set.
	loaded := c.loaded(cl.id, sel)
	behind := loaded != nil && loaded.mustList()
	if !m.stored() || behind || from > m.RV || (!live && req.rv == "") {
		var list runtime.Object
		if list, err = c.fetch(r.Context(), cl, sel, sel.query(), false); err == nil {
			err = c.storeRead(cl.id, sel, list, m.RV)
		}
	} else if !cl.known || !live {
		err = c.authorize(r.Context(), cl, sel, false)
	}
	if err != nil && !(isOffline(err) && cl.known && m.stored()) {
		return nil, nil, nil, err
	}
	s, err := c.selection(cl.id, sel)
	if err != nil {
		return nil, nil, nil, err
	}
	wch, first, err := s.subscribe(from, req.bookmarks, req.initial)
	return s, wch, first, err
}

// watchObject is the object of a local watch event in the client's form.
func (c *Cache) watchObject(cl *client, req *request, itemKind schema.GroupVersionKind, ev event) (runtime.Object, error) {
	switch ev.typ {
	case watch.Error:
		return ev.status, nil
	case watch.Bookmark:
		obj := newObject(itemKind)
		acc, err := meta.Accessor(obj)
		if err != nil {
			return nil, err
		}
		acc.SetResourceVersion(strconv.FormatUint(ev.rv, 10))
		if ev.initialEnd {
			acc.SetAnnotations(map[string]string{metav1.InitialEventsAnnotationKey: "true"})
		}
		if gv := req.target.metaGV; gv != nil {
			return partial(obj, *gv)
		}
		return obj, nil
	}
	return c.objectAnswer(cl, req, ev.obj)
}
