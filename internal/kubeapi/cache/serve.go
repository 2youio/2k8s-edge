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
	present := c.viewed.Load()
	covered := !sel.Get && c.view(cl.id, req.gvr) != nil
	if covered && present.rv.Load() == 0 {
		present.consistent(q)
	}
	var before selMeta
	if q.Get("resourceVersion") == "" {
		m, err := c.cfg.Store.meta(string(cl.id), sel.key())
		if err != nil {
			c.cfg.Logf("cache: reading %s of %s: %v", sel.path(), cl.id, err)
		}
		before = m
	}
	req.flight = c.local.begin(sel)
	defer c.local.end(req.flight)
	answer, err := c.fetchOf(r.Context(), req.flight, cl, sel, q, false)
	if isOffline(err) {
		if err = c.vouch(cl); err == nil {
			answer, err = c.storedAnswer(req)
		}
	} else {
		if err == nil {
			if before.Missing || !c.outdatedGet(cl.id, sel, answer) {
				_ = c.storeRead(cl.id, sel, answer, before.RV) // the answer is good without
			}
			if covered && q.Get("resourceVersion") == "" {
				present.listed(answer)
			}
		}
		if answer, err = c.local.get(req, answer, err); err == nil {
			answer, err = c.answer(req, answer)
		}
	}
	if err == nil || apierrors.IsNotFound(err) {
		c.touch(cl.id, sel)
	}
	if err == nil {
		err = writeEncoded(w, req.target, http.StatusOK, answer)
	}
	if err != nil {
		writeStatus(w, r, err)
	}
}

// outdatedGet reports whether obj, the answer to the get sel, is older than a mark that the object is gone: one made
// meanwhile, or if the get may be answered from an older state.
func (c *Cache) outdatedGet(id Identity, sel selector, obj runtime.Object) bool {
	if !sel.Get {
		return false
	}
	m, err := c.cfg.Store.meta(string(id), sel.key())
	rv, rerr := objectRV(obj)
	return err == nil && rerr == nil && m.Missing && rv <= m.Since
}

// storedAnswer answers a read from the store.
func (c *Cache) storedAnswer(req *request) (runtime.Object, error) {
	if req.verb == verbGet {
		return c.storedGet(req)
	}
	return c.storedList(req)
}

// touch keeps sel from being pruned.
func (c *Cache) touch(id Identity, sel selector) {
	if err := c.cfg.Store.touch(string(id), sel.key(), c.usedNow(), c.cfg.Retention/10); err != nil {
		c.cfg.Logf("cache: %s of %s: %v", sel.path(), id, err)
	}
}

// storeRead stores an online answer under the client's identity (see
// supersededBy for base). It logs failures to write.
func (c *Cache) storeRead(id Identity, sel selector, obj runtime.Object, base uint64) error {
	if sel.Get {
		return c.storeGet(id, sel, obj, base, false)
	}
	rv, err := objectRV(obj)
	if err != nil {
		return err
	}
	s, err := c.selection(id, sel)
	if err != nil {
		return err
	}
	return c.storeList(s, obj, rv, base)
}

// storeGet stores obj as storeRead does; see selMeta.Written.
func (c *Cache) storeGet(id Identity, sel selector, obj runtime.Object, base uint64, written bool) error {
	rv, err := objectRV(obj)
	if err != nil {
		return err
	}
	if !written {
		if err := c.cfg.Store.asked(string(id), sel.key()); err != nil {
			return err
		}
	}
	if rv == base {
		return nil
	}
	o, err := toStored(obj)
	if err != nil {
		return err
	}
	m := newMeta(sel, obj.GetObjectKind().GroupVersionKind(), rv)
	m.Written = written
	if acc, err := meta.Accessor(obj); err == nil {
		m.Deleting = acc.GetDeletionTimestamp() != nil
	}
	r, err := c.cfg.Store.replace(string(id), sel.key(), m, []storedObject{o}, base, c.usedNow())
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
func (c *Cache) storedList(req *request) (runtime.Object, error) {
	served := false // as anything but a list's mark tells
	cands, err := c.candidates(req.id, func(m selMeta) bool {
		served = served || (m.Selector.gvr() == req.gvr && (m.stored() || m.Selector.Get))
		return covers(m, req)
	})
	if err != nil {
		return nil, err
	}
	if len(cands) == 0 || (cands[0].Missing && served) {
		return nil, c.unavailable()
	}
	m := cands[0]
	if m.Missing {
		return nil, apierrors.NewGenericServerResponse(http.StatusNotFound, verbList, req.gvr.GroupResource(), "", "", 0, false)
	}
	objs, err := c.cfg.Store.decoded(string(req.id), m.Selector.key())
	if err != nil {
		return nil, err
	}
	items := make([]runtime.Object, 0, len(objs))
	for _, obj := range objs {
		if matches(obj, req) {
			items = append(items, obj)
		}
	}
	if sel := req.selector(); sel.key() != m.Selector.key() {
		// The client's watch goes on from here: without a set as new it would get 410 and list again.
		if list, err := newList(m.gvk(), items, strconv.FormatUint(m.RV, 10)); err == nil {
			_ = c.storeRead(req.id, sel, list, 0)
		}
	}
	if items, err = c.local.list(req, items, true, true); err != nil {
		return nil, err
	}
	return c.listAnswer(req, m.gvk(), items, strconv.FormatUint(m.RV, 10))
}

// Stored is the newest object stored for id, as clients see it, or an error if there is none.
func (c *Cache) Stored(id Identity, gvr schema.GroupVersionResource, namespace, name string) (runtime.Object, error) {
	return c.storedGet(&request{id: id, verb: verbGet, gvr: gvr, namespace: namespace, name: name, labels: labels.Everything()})
}

// storedGet answers a get from the store.
func (c *Cache) storedGet(req *request) (runtime.Object, error) {
	obj, err := c.storedOrKept(req.id, req.selector())
	if err != nil {
		return nil, err
	}
	return c.objectAnswer(req, obj)
}

// byName is the list that has just the object of the get sel.
func byName(sel selector) *request {
	return &request{gvr: sel.gvr(), namespace: sel.Namespace, labels: labels.Everything(),
		fields: fields.OneTermEqualSelector("metadata.name", sel.Name)}
}

// storedObject is the object of a get as the apiserver sent it, from the newest stored selection
// that can tell: one holding it, or one that would hold it if it existed (404). A get that found
// no object can if there is none, or if the one that is stored is older.
func (c *Cache) storedObject(id Identity, get selector) (runtime.Object, error) {
	key, gvr := get.key(), get.gvr()
	named := byName(get)
	object := get
	object.Subresource = ""
	markKey := object.key()
	var mark selMeta
	cands, err := c.candidates(id, func(m selMeta) bool {
		s := m.Selector
		if m.Missing && s.key() == markKey {
			mark = m
		}
		return s.key() == key || (!s.Get && !m.Missing && s.gvr() == gvr && (s.Namespace == "" || s.Namespace == get.Namespace))
	})
	if err != nil {
		return nil, err
	}
	notFound := apierrors.NewNotFound(gvr.GroupResource(), get.Name)
	exists := false
	for _, m := range cands {
		data, err := c.cfg.Store.object(string(id), m.Selector.key(), objectKey(get.Namespace, get.Name))
		if err != nil {
			return nil, err
		}
		if data != nil {
			if mark.hides(data) {
				return nil, notFound
			}
			obj, err := decode(data)
			if err == nil && get.Subresource != "" && m.Selector.key() != key && !hasStatus(obj) {
				exists = true // but the apiserver may have no such path
				continue
			}
			return obj, err
		}
		if !exists && (m.Missing || covers(m, named)) {
			return nil, notFound
		}
	}
	return nil, c.unavailable()
}

// answer is the apiserver's obj, which may be a list or a page of one, in the form the client
// asked for.
func (c *Cache) answer(req *request, obj runtime.Object) (runtime.Object, error) {
	if req.verb == verbGet { // a custom resource may look like a list
		return c.objectAnswer(req, obj)
	}
	items, rv, err := listItems(obj)
	if err != nil {
		return nil, err
	}
	from, err := meta.ListAccessor(obj)
	if err != nil {
		return nil, err
	}
	if items, err = c.local.list(req, items, false, from.GetContinue() == ""); err != nil {
		return nil, err
	}
	list, err := c.listAnswer(req, obj.GetObjectKind().GroupVersionKind(), items, rv)
	if err != nil {
		return nil, err
	}
	to, err := meta.ListAccessor(list)
	if err != nil {
		return nil, err
	}
	to.SetContinue(from.GetContinue())
	to.SetRemainingItemCount(from.GetRemainingItemCount())
	return list, nil
}

// objectAnswer is obj in the form the client asked for.
func (c *Cache) objectAnswer(req *request, obj runtime.Object) (runtime.Object, error) {
	return req.target.form(filtered(c.view(req.id, req.gvr), obj))
}

// form is obj, or its metadata if t asks for that.
func (t target) form(obj runtime.Object) (runtime.Object, error) {
	if t.metaGV != nil {
		return partial(obj, *t.metaGV)
	}
	return obj, nil
}

// listAnswer is a list of items in the form the client asked for.
func (c *Cache) listAnswer(req *request, gvk schema.GroupVersionKind, items []runtime.Object, rv string) (runtime.Object, error) {
	v := c.view(req.id, req.gvr)
	for i, it := range items {
		items[i] = filtered(v, it)
	}
	if gv := req.target.metaGV; gv != nil {
		return partialList(items, rv, *gv)
	}
	return newList(gvk, items, rv)
}

// writeEncoded answers obj, or returns an error having written nothing.
func writeEncoded(w http.ResponseWriter, t target, code int, obj runtime.Object) error {
	data, err := encode(obj, t.mediaType)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", t.mediaType) // the apiserver does not repeat the as= either
	w.WriteHeader(code)
	_, _ = w.Write(data)
	return nil
}

// answerTarget is the client's encoding for an object made here, JSON if it has none for it.
func answerTarget(r *http.Request) target {
	t, ok := negotiate(r.Header.Get("Accept"), verbGet, true)
	if !ok || t.metaGV != nil {
		return target{mediaType: mediaJSON}
	}
	return t
}

// writeStatus answers err as a Status in the client's encoding.
func writeStatus(w http.ResponseWriter, r *http.Request, err error) {
	if secs, ok := apierrors.SuggestsClientDelay(err); ok {
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	st := statusObject(err)
	_ = writeEncoded(w, answerTarget(r), cmp.Or(int(st.Code), http.StatusInternalServerError), st)
}

// unavailable is the 503 for an unreachable apiserver and no cached answer.
func (c *Cache) unavailable() error {
	return c.unavailableAs("the apiserver is unreachable and the cache cannot answer")
}

func (c *Cache) unavailableAs(msg string) error {
	err := apierrors.NewServiceUnavailable(msg)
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
		case apierrors.IsResourceExpired(err):
			req.target.endWatch(w, err)
		default:
			writeStatus(w, r, err)
		}
		return
	}
	defer s.unsubscribe(wch)
	c.touch(cl.id, s.sel)
	write, flush := req.target.startWatch(w)
	send := func(events []event) error {
		for _, ev := range events {
			obj, err := req.target.watchObject(wch.kind, ev)
			if err != nil {
				return err
			}
			if err := write(ev.typ, obj); err != nil {
				return err
			}
		}
		return flush()
	}
	if send(first) != nil {
		return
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
		case events, ok := <-wch.ch:
			if !ok {
				return
			}
			if err := send(events); err != nil {
				if r.Context().Err() == nil {
					c.cfg.Logf("cache: watch event to %s: %v", cl.id, err)
				}
				return
			}
		}
	}
}

// startWatch begins the answer to a watch, and returns how to write events and to flush them.
func (t target) startWatch(w http.ResponseWriter) (write func(watch.EventType, runtime.Object) error, flush func() error) {
	info, _ := serializerFor(t.mediaType)
	fw := info.StreamSerializer.Framer.NewFrameWriter(w)
	flush = http.NewResponseController(w).Flush
	w.Header().Set("Content-Type", t.watchContentType())
	w.WriteHeader(http.StatusOK)
	_ = flush()
	return func(typ watch.EventType, obj runtime.Object) error {
		raw, err := encode(obj, t.mediaType)
		if err != nil {
			return err
		}
		return info.StreamSerializer.Serializer.Encode(&metav1.WatchEvent{Type: string(typ), Object: runtime.RawExtension{Raw: raw}}, fw)
	}, flush
}

// endWatch answers a watch that cannot begin with err as its only event, as the apiserver does.
func (t target) endWatch(w http.ResponseWriter, err error) {
	write, flush := t.startWatch(w)
	_ = write(watch.Error, statusObject(err))
	_ = flush()
}

// watchTimeout is the client's limit, else the apiserver's own default: the
// client is authorized again when it comes back.
func watchTimeout(req *request) time.Duration {
	return cmp.Or(req.timeout, wait.Jitter(30*time.Minute, 1))
}

// openWatch authorizes req, fills its selection and subscribes to it.
func (c *Cache) openWatch(r *http.Request, cl *client, req *request) (*selection, *watcher, []event, error) {
	sel := req.selector()
	m, live, err := c.state(cl.id, sel)
	if err != nil {
		return nil, nil, nil, err
	}
	// The client is authorized by the answer it needs, before anything is kept
	// for it. Without a resourceVersion it wants the most recent set.
	loaded := c.loaded(cl.id, sel)
	behind := loaded != nil && loaded.mustList()
	mustList := !m.stored() || behind || req.from > m.RV || (!live && !req.versioned)
	var current uint64 // the apiserver's resourceVersion, if it has answered
	if !mustList && (cl.standing != accepted || !live) {
		current, err = c.authorize(r.Context(), cl, sel, false)
		mustList = err == nil && current > 0 && current < m.RV // the apiserver went back
	}
	if mustList {
		current = 0
		var list runtime.Object
		present := c.viewed.Load()
		if list, err = c.fetch(r.Context(), cl, sel, sel.query(), false); err == nil {
			if c.view(cl.id, req.gvr) != nil {
				present.listed(list)
			}
			current, _ = objectRV(list)
			err = c.storeRead(cl.id, sel, list, m.RV)
		}
	}
	if isOffline(err) {
		if verr := c.vouch(cl); verr != nil || m.stored() {
			err = verr
		}
	}
	if err != nil {
		return nil, nil, nil, err
	}
	s, err := c.selection(cl.id, sel)
	if err != nil {
		return nil, nil, nil, err
	}
	wch, first, err := s.subscribe(req.from, current, req.bookmarks, req.initial)
	return s, wch, first, err
}

// watchObject is the object of a local watch event in the client's form.
func (t target) watchObject(itemKind schema.GroupVersionKind, ev event) (runtime.Object, error) {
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
		return t.form(obj)
	}
	return t.form(ev.obj)
}
