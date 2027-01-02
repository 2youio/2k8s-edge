package cache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

// event is a change applied to a selection, or a bookmark.
type event struct {
	typ watch.EventType
	obj runtime.Object // nil for bookmarks
	rv  uint64         // 0 if it is not of the upstream watch
	// status is set on watch.Error events.
	status *metav1.Status
	// initialEnd marks the bookmark ending sendInitialEvents.
	initialEnd bool
}

// watcher is one local watch of a selection.
type watcher struct {
	ch        chan []event
	bookmarks bool
	kind      schema.GroupVersionKind // of the items
	// at is the resourceVersion up to which it has been sent changes. If that is before the set's, it waits
	// for events of the upstream watch.
	at uint64
	// aged is set if the watcher began with the set itself, or has outlived an upstream watch or a time offline:
	// then it goes on with the differences to a list when events are lost.
	aged bool
}

// selection is one identity's selection in memory: the event history local
// watches resume from, the local watchers, and the upstream watch feeding them.
type selection struct {
	c   *Cache
	id  Identity
	sel selector
	key string

	mu   sync.Mutex
	meta selMeta // of the stored set, zero when there is none
	// behind is set when a write failed: online, the set is listed again first.
	behind bool
	// ring holds the upstream watch's events in (floor, fed], oldest first. A list may put the set ahead of
	// fed: it tells only differences, and the upstream watch still brings the events from fed on.
	ring       []event
	floor, fed uint64
	// began is the oldest resourceVersion that the upstream watch may begin at again.
	began uint64
	// lost is set when the apiserver no longer has the events after fed, until the set is listed again or the
	// next upstream watch begins. Only then do watchers get the differences to a list, which may hide events.
	lost     bool
	watchers map[*watcher]struct{}
	// view is the one events are sent in; nil when it does not cover them.
	view View
	// viewRV is the highest resourceVersion a client may hold of this set with objects of an
	// earlier view, 0 if there was none.
	viewRV uint64
	// cancel stops the upstream watch; nil when none runs.
	cancel context.CancelFunc
	linger *time.Timer
}

// errHistoryReplaced ends watches when the apiserver's store went back.
var errHistoryReplaced = apierrors.NewResourceExpired("the apiserver's history was replaced")

// errJumped ends watches from before a list when the events up to it cannot be had.
var errJumped = apierrors.NewResourceExpired("too old resource version: the set was listed again since")

type selKey struct {
	id  Identity
	key string
}

// selection returns id's list selection for s, loading its meta from the store.
func (c *Cache) selection(id Identity, s selector) (*selection, error) {
	k := selKey{id, s.key()}
	c.mu.Lock()
	defer c.mu.Unlock()
	if sel, ok := c.sels[k]; ok {
		return sel, nil
	}
	m, err := c.cfg.Store.meta(string(id), k.key)
	if err != nil {
		return nil, err
	}
	sel := &selection{c: c, id: id, sel: s, key: k.key, meta: m, watchers: map[*watcher]struct{}{}}
	sel.restart(m.RV)
	if sel.view = c.view(id, s.gvr()); sel.view != nil || mayBeReported(id, s.gvr()) {
		sel.viewRV = m.RV // the view may be another since the last start
	}
	c.sels[k] = sel
	return sel, nil
}

// loaded is id's selection for s if it is in memory, else nil.
func (c *Cache) loaded(id Identity, s selector) *selection {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sels[selKey{id, s.key()}]
}

// state is id's selection for s as selection.state, creating nothing.
func (c *Cache) state(id Identity, s selector) (m selMeta, live bool, err error) {
	if sel := c.loaded(id, s); sel != nil {
		m, live = sel.state()
		return m, live, nil
	}
	m, err = c.cfg.Store.meta(string(id), s.key())
	return m, false, err
}

func parseRV(s string) (uint64, error) {
	return strconv.ParseUint(s, 10, 64)
}

// objectRV is the resourceVersion of an object or list as a number. An
// aggregated API's may have none.
func objectRV(obj runtime.Object) (uint64, error) {
	acc, err := meta.CommonAccessor(obj)
	if err != nil {
		return 0, err
	}
	rv, err := parseRV(acc.GetResourceVersion())
	if err != nil {
		return 0, fmt.Errorf("resourceVersion: %w", err)
	}
	return rv, nil
}

func objectKey(namespace, name string) string {
	return types.NamespacedName{Namespace: namespace, Name: name}.String()
}

func toStored(obj runtime.Object) (storedObject, error) {
	acc, err := meta.Accessor(obj)
	if err != nil {
		return storedObject{}, err
	}
	data, err := encodeStored(obj)
	if err != nil {
		return storedObject{}, err
	}
	return storedObject{Key: objectKey(acc.GetNamespace(), acc.GetName()), Data: data}, nil
}

// replace makes items, current at rv, the selection's set and sends the watchers
// of toTell the differences (see supersededBy for base). It returns the selections that
// Store.replace dropped, for Cache.outdate once s.mu is free.
func (s *selection) replace(gvk schema.GroupVersionKind, items []runtime.Object, rv, base uint64) ([]storedSelection, error) {
	objs := make([]storedObject, 0, len(items))
	for _, it := range items {
		o, err := toStored(it)
		if err != nil {
			return nil, err
		}
		objs = append(objs, o)
	}
	m := newMeta(s.sel, gvk, rv)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.c.cfg.Store.replace(string(s.id), s.key, m, objs, base, s.c.usedNow())
	if err != nil {
		return nil, s.unstored(err)
	}
	prev := s.meta
	s.meta, s.behind = r.meta, false
	if prev.stored() && s.meta.RV == prev.RV {
		return nil, nil
	}
	var events []event
	history := prev.stored() && s.meta.RV > prev.RV // else the one of the set before does not lead to this one
	told := s.toTell(prev.RV)
	if history && len(told) > 0 {
		events, err = changeEvents(r.changes, prev.RV, s.view)
	}
	if !history || err != nil {
		s.restart(s.meta.RV)
		s.viewRV = min(s.viewRV, s.meta.RV)
		s.endWatches(errHistoryReplaced)
		return r.stale, err
	}
	if s.cancel == nil {
		s.skipTo(s.meta.RV)
	}
	s.tell(told, events)
	return nil, nil
}

// toTell are the watchers that get the differences between the set at rv and a later list. s.mu is held.
func (s *selection) toTell(rv uint64) []*watcher {
	if !s.lost {
		return nil
	}
	var told []*watcher
	for w := range s.watchers {
		if w.aged && w.at >= rv {
			told = append(told, w)
		}
	}
	return told
}

// tell sends ws events, which lead to the set, with a bookmark to those that asked. s.mu is held.
func (s *selection) tell(ws []*watcher, events []event) {
	marked := append(slices.Clip(events), event{typ: watch.Bookmark, rv: s.meta.RV})
	for _, w := range ws {
		w.at = s.meta.RV
		if w.bookmarks {
			s.send(w, marked...)
		} else if len(events) > 0 {
			s.send(w, events...)
		}
	}
}

// skipTo begins the history at rv. s.mu is held.
func (s *selection) skipTo(rv uint64) { s.ring, s.floor, s.fed, s.lost = nil, rv, rv, false }

// restart is skipTo for another history: the upstream watch cannot begin before rv. s.mu is held.
func (s *selection) restart(rv uint64) {
	s.skipTo(rv)
	s.began = rv
}

// beginFor chooses where the next upstream watch begins for a client at rv: there, if that is before the history
// and the client has the present view. The apiserver is at current, 0 if it has not said so just now: it
// may have gone back then, which only a watch from the set shows. s.mu is held.
func (s *selection) beginFor(rv, current uint64) {
	switch {
	case s.fed < s.meta.RV && (rv >= s.meta.RV || current == 0):
		s.skipTo(s.meta.RV) // the client does not need the events before, or cannot have them
	case current > 0 && rv < s.floor && rv >= s.began && rv > s.viewRV:
		s.skipTo(rv)
	}
}

// endLate ends the watches that wait for the history with err. s.mu is held.
func (s *selection) endLate(err error) {
	for w := range s.watchers {
		if w.at < s.meta.RV {
			s.endWatch(w, err)
		}
	}
}

// giveUp gives up the events that a list has jumped over, and reports whether there were any: the next upstream
// watch begins at the set. s.mu is held.
func (s *selection) giveUp() bool {
	s.lost = false
	if s.fed >= s.meta.RV {
		return false
	}
	s.skipTo(s.meta.RV)
	s.endLate(errJumped)
	return true
}

// ended is for the end of the upstream watch that runs until ctx ends. With lost, no events can be had from where
// it was: it is giveUp, or if the set is there, the aged watches go on with the next list and the others end as
// at the apiserver. With outage, the watch had been open or the tunnel is down, which ages them.
func (s *selection) ended(ctx context.Context, lost, outage bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	jumped := lost && s.giveUp()
	s.lost = lost && !jumped
	for w := range s.watchers {
		if s.lost && !w.aged {
			s.endWatch(w, errJumped)
		}
		w.aged = w.aged || (outage && !lost)
	}
	return jumped
}

// ahead is the set's resourceVersion if a list has put it ahead of the events, else 0.
func (s *selection) ahead() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fed < s.meta.RV {
		return s.meta.RV
	}
	return 0
}

// abandon is giveUp for the upstream watch that runs until ctx ends.
func (s *selection) abandon(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() == nil {
		s.giveUp()
	}
}

// changeEvents are the events of the changes that clients see from the set at prev to a later one.
// A client cut half way resumes from its last object's resourceVersion, so
// they ascend, deletes at prev.
func changeEvents(changes []change, prev uint64, view View) ([]event, error) {
	events := make([]event, 0, len(changes))
	for _, ch := range changes {
		// Not the list's own object: that would keep the whole list in memory.
		obj, err := decode(ch.Obj.Data)
		if err != nil {
			return nil, err
		}
		if ch.Type == watch.Deleted {
			acc, err := meta.Accessor(obj)
			if err != nil {
				return nil, err
			}
			acc.SetResourceVersion(strconv.FormatUint(prev, 10))
		}
		obj, seen := seen(view, ch, obj)
		if !seen {
			continue
		}
		events = append(events, event{typ: ch.Type, obj: obj})
	}
	sortByRV(events)
	return events, nil
}

func sortByRV(events []event) {
	slices.SortStableFunc(events, func(a, b event) int {
		x, _ := objectRV(a.obj)
		y, _ := objectRV(b.obj)
		return cmp.Compare(x, y)
	})
}

// apply takes one event of the upstream watch that runs until ctx ends: it stores it if it is newer than
// the set, and sends it to the watchers that lack it.
func (s *selection) apply(ctx context.Context, typ watch.EventType, obj runtime.Object) error {
	rv, err := objectRV(obj)
	if err != nil {
		return unusable(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || !s.meta.stored() || rv <= s.fed {
		return nil
	}
	ch := []change{{Type: typ}}
	if rv > s.meta.RV {
		if ch[0].Obj, err = toStored(obj); err != nil {
			return unusable(err)
		}
	}
	if err := s.advance(rv, ch...); err != nil {
		return err
	}
	obj, seen := seen(s.view, ch[0], obj)
	ev := event{typ: typ, obj: obj, rv: rv}
	if seen {
		s.record(ev)
	}
	for w := range s.watchers {
		if !w.reach(rv) {
			continue
		}
		if seen {
			s.send(w, ev)
		}
	}
	return nil
}

// advance moves the history to rv, and the set with changes if it is not there yet. s.mu is held.
func (s *selection) advance(rv uint64, changes ...change) error {
	if rv > s.meta.RV {
		m := s.meta
		m.RV = rv
		if err := s.c.cfg.Store.apply(string(s.id), s.key, m, changes...); err != nil {
			return s.unstored(err)
		}
		s.meta = m
	}
	s.fed = rv
	return nil
}

// reach moves w to rv, and reports whether it was not there yet. The selection's mu is held.
func (w *watcher) reach(rv uint64) bool {
	if w.at >= rv {
		return false
	}
	w.at = rv
	return true
}

// bookmark is apply for a bookmark, sent to the watchers that asked.
func (s *selection) bookmark(ctx context.Context, rv uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || !s.meta.stored() || rv <= s.fed {
		return nil
	}
	if err := s.advance(rv); err != nil {
		return err
	}
	for w := range s.watchers {
		if !w.reach(rv) {
			continue
		}
		if w.bookmarks {
			s.send(w, event{typ: watch.Bookmark, rv: rv})
		}
	}
	return nil
}

// record appends ev to the history. s.mu is held.
func (s *selection) record(ev event) {
	s.ring = append(s.ring, ev)
	if n := len(s.ring) - s.c.cfg.History; n > 0 {
		s.floor = s.ring[n-1].rv
		clear(s.ring[:n])
		s.ring = s.ring[n:]
	}
}

// send queues events for w, dropping a watcher too slow to keep up: it resumes
// from its last resourceVersion. s.mu is held.
func (s *selection) send(w *watcher, events ...event) {
	select {
	case w.ch <- events:
	default:
		s.remove(w)
	}
}

func (s *selection) remove(w *watcher) {
	if _, ok := s.watchers[w]; !ok {
		return
	}
	close(w.ch)
	delete(s.watchers, w)
	if len(s.watchers) == 0 && s.cancel != nil && s.linger == nil {
		s.linger = time.AfterFunc(s.c.cfg.Linger, s.stopIfIdle)
	}
}

func (s *selection) stopIfIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linger = nil
	if len(s.watchers) == 0 {
		s.stopUpstream()
	}
}

// stopUpstream stops the upstream watch. s.mu is held.
func (s *selection) stopUpstream() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

// subscribe adds a watcher from resourceVersion from and returns the events it
// must get before live ones: the whole set for 0 or with initial. See beginFor for current.
func (s *selection) subscribe(from, current uint64, bookmarks, initial bool) (*watcher, []event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := s.meta.RV
	if s.cancel == nil {
		has := from
		if from == 0 || initial {
			has = at
		}
		s.beginFor(has, current)
	}
	var first []event
	switch {
	case !s.meta.stored():
		return nil, nil, errSetGone
	case from > s.meta.RV:
		return nil, nil, apierrors.NewResourceExpired(fmt.Sprintf("resourceVersion %d is newer than the cache's %d", from, s.meta.RV))
	case from == 0 || initial:
		var err error
		if first, err = s.whole(watch.Added); err != nil {
			return nil, nil, err
		}
		if initial && bookmarks {
			first = append(first, event{typ: watch.Bookmark, rv: s.meta.RV, initialEnd: true})
		}
	case from < s.floor:
		return nil, nil, apierrors.NewResourceExpired(fmt.Sprintf("too old resource version: %d (%d)", from, s.floor))
	case from <= s.viewRV && from < s.meta.RV && s.fed < s.meta.RV: // resend would miss the deletes still to come
		return nil, nil, errViewChanged
	default:
		at = max(from, s.fed)
		for _, ev := range s.ring {
			if ev.rv > from {
				first = append(first, ev)
			}
		}
		if from <= s.viewRV {
			var err error
			if first, err = s.resend(bookmarks, first); err != nil {
				return nil, nil, err
			}
		}
	}
	w := &watcher{ch: make(chan []event, s.c.cfg.WatcherBuffer), bookmarks: bookmarks, kind: itemGVK(s.meta.gvk()), at: at,
		aged: from == 0 || initial}
	s.watchers[w] = struct{}{}
	if s.linger != nil {
		s.linger.Stop()
		s.linger = nil
	}
	if s.cancel == nil {
		ctx, cancel := context.WithCancel(s.c.ctx)
		s.cancel = cancel
		s.c.wg.Go(func() { s.c.reflect(ctx, s) })
	}
	return w, first, nil
}

// whole is the set as clients see it, as events of type typ.
func (s *selection) whole(typ watch.EventType) ([]event, error) {
	objs, err := s.c.cfg.Store.decoded(string(s.id), s.key)
	if err != nil {
		return nil, err
	}
	events := make([]event, 0, len(objs))
	for _, obj := range objs {
		events = append(events, event{typ: typ, obj: filtered(s.view, obj)})
	}
	return events, nil
}

// resend is the set for a client that has it in another view, with the deletes of the missed
// events. It is by resourceVersion: a client cut half way resumes from before viewRV, and gets
// it again, or from after all that viewRV is about.
func (s *selection) resend(bookmark bool, missed []event) ([]event, error) {
	set, err := s.whole(watch.Modified)
	if err != nil {
		return nil, err
	}
	var events []event
	for _, ev := range missed {
		if ev.typ == watch.Deleted {
			events = append(events, ev)
		}
	}
	events = append(events, set...)
	sortByRV(events)
	if bookmark {
		events = append(events, event{typ: watch.Bookmark, rv: s.meta.RV})
	}
	return events, nil
}

// changeView sends the watchers what looks different in the cache's present view.
func (s *selection) changeView() {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, v := s.view, s.c.view(s.id, s.sel.gvr())
	if v == old {
		return
	}
	s.view = v
	if !s.meta.stored() || len(s.watchers) == 0 {
		s.viewRV = s.meta.RV
		return
	}
	events, err := s.differences(old, v)
	if err == nil && len(events) == 0 {
		return
	}
	s.viewRV = s.meta.RV
	if err != nil {
		s.c.cfg.Logf("cache: sending %s of %s again: %v", s.sel.path(), s.id, err)
		s.endWatches(errViewChanged)
		return
	}
	s.endLate(errViewChanged)
	s.tell(slices.Collect(maps.Keys(s.watchers)), events)
}

// differences are the objects of the set that look different in view v than in old, as modified.
func (s *selection) differences(old, v View) ([]event, error) {
	objs, err := s.c.cfg.Store.decoded(string(s.id), s.key)
	if err != nil {
		return nil, err
	}
	same := v
	if v == nil {
		same = old
	}
	var events []event
	for _, obj := range objs {
		if now := filtered(v, obj); !same.Same(filtered(old, obj), now) {
			events = append(events, event{typ: watch.Modified, obj: now})
		}
	}
	sortByRV(events)
	return events, nil
}

func (s *selection) unsubscribe(w *watcher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(w)
}

// endWatches ends every local watch with err. s.mu is held.
func (s *selection) endWatches(err error) {
	for w := range s.watchers {
		s.endWatch(w, err)
	}
}

func (s *selection) endWatch(w *watcher, err error) {
	s.send(w, event{typ: watch.Error, status: statusObject(err)})
	s.remove(w)
}

// refuse ends the upstream watch that runs until ctx ends, and the local ones
// with err. It does nothing if another has taken its place.
func (s *selection) refuse(ctx context.Context, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	s.stopUpstream()
	s.endWatches(err)
}

// discard is refuse for a set that may not be served any more: it goes too.
func (s *selection) discard(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forget(err)
	return s.c.cfg.Store.drop(string(s.id), s.key)
}

// outdate is refuse for a set the store dropped, unless there is a new one.
func (s *selection) outdate() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.c.cfg.Store.meta(string(s.id), s.key)
	if err == nil && !m.stored() {
		s.forget(errHistoryReplaced)
	}
	return err
}

// end is forget for a set that nothing leads to any more.
func (s *selection) end(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forget(err)
}

// forget ends what uses the set in memory, and it. s.mu is held.
func (s *selection) forget(err error) {
	s.stopUpstream()
	s.endWatches(err)
	s.reset()
}

// unstored ends the watches of a set that could not be written, as with a full
// disk: they would miss changes. s.mu is held.
func (s *selection) unstored(err error) error {
	s.c.cfg.Logf("cache: storing %s for %s: %v", s.sel.path(), s.id, err)
	if errors.Is(err, errSetGone) {
		s.forget(err)
		return err
	}
	s.behind = true
	s.stopUpstream()
	s.endWatches(err)
	return err
}

// mustList reports whether a write of the set has failed since it was listed.
func (s *selection) mustList() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behind
}

// dropUnused drops the set if it was not used since cutoff.
func (s *selection) dropUnused(cutoff time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return nil
	}
	dropped, err := s.c.cfg.Store.dropUnused(string(s.id), s.key, cutoff)
	if dropped {
		s.reset()
	}
	return err
}

// reset forgets the set in memory. s.mu is held.
func (s *selection) reset() {
	s.meta, s.behind = selMeta{}, false
	s.restart(0)
}

// idle reports whether nothing is lost with s. It does not wait: one in use is not.
func (s *selection) idle() bool {
	if !s.mu.TryLock() {
		return false
	}
	defer s.mu.Unlock()
	return !s.meta.stored() && s.cancel == nil
}

// forgetIdle frees the selections in memory that hold nothing.
func (c *Cache) forgetIdle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.sels, func(_ selKey, s *selection) bool { return s.idle() })
}

// resume is where the next upstream watch begins, which may yet bring the events after it.
func (s *selection) resume() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lost = false
	return s.fed
}

// state returns the set's meta and whether an upstream watch keeps it current.
func (s *selection) state() (m selMeta, live bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta, s.cancel != nil
}
