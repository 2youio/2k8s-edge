package cache

import (
	"cmp"
	"context"
	"fmt"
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
	rv  uint64
	// status is set on watch.Error events.
	status *metav1.Status
	// initialEnd marks the bookmark ending sendInitialEvents.
	initialEnd bool
}

// watcher is one local watch of a selection.
type watcher struct {
	ch        chan event
	bookmarks bool
	kind      schema.GroupVersionKind // of the items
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
	// ring holds applied events with rv > floor, oldest first.
	ring     []event
	floor    uint64
	watchers map[*watcher]struct{}
	// cancel stops the upstream watch; nil when none runs.
	cancel context.CancelFunc
	linger *time.Timer
}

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
	m, _, err := c.cfg.Store.meta(string(id), k.key)
	if err != nil {
		return nil, err
	}
	sel := &selection{c: c, id: id, sel: s, key: k.key, meta: m, floor: m.RV, watchers: map[*watcher]struct{}{}}
	c.sels[k] = sel
	return sel, nil
}

// state is id's selection for s as selection.state, creating nothing.
func (c *Cache) state(id Identity, s selector) (m selMeta, live bool, err error) {
	c.mu.Lock()
	sel := c.sels[selKey{id, s.key()}]
	c.mu.Unlock()
	if sel != nil {
		m, live = sel.state()
		return m, live, nil
	}
	m, _, err = c.cfg.Store.meta(string(id), s.key())
	return m, false, err
}

func parseRV(s string) (uint64, error) {
	return strconv.ParseUint(s, 10, 64)
}

// objectRV is obj's resourceVersion as a number.
func objectRV(obj runtime.Object) (uint64, error) {
	acc, err := meta.Accessor(obj)
	if err != nil {
		return 0, err
	}
	return parseRV(acc.GetResourceVersion())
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
	return storedObject{Key: objectKey(acc.GetNamespace(), acc.GetName()), RV: acc.GetResourceVersion(), Data: data}, nil
}

// replace makes items, current at rv, the selection's set and sends watchers
// the differences, if rv supersedes the set (see supersededBy for base).
func (s *selection) replace(gvk schema.GroupVersionKind, items []runtime.Object, rv, base uint64) error {
	objs := make([]storedObject, 0, len(items))
	byKey := make(map[string]runtime.Object, len(items))
	for _, it := range items {
		o, err := toStored(it)
		if err != nil {
			return err
		}
		objs = append(objs, o)
		byKey[o.Key] = it
	}
	m := newMeta(s.sel, gvk, rv)
	s.mu.Lock()
	defer s.mu.Unlock()
	changes, replaced, err := s.c.cfg.Store.replace(string(s.id), s.key, m, objs, base, s.c.now())
	if err != nil || !replaced {
		return err
	}
	prev := s.meta
	s.meta = m
	if !prev.stored() || rv < prev.RV {
		// No history leads up to this set.
		s.ring, s.floor = nil, rv
		s.endWatches(apierrors.NewResourceExpired("the apiserver's history was replaced"))
		return nil
	}
	// A client cut half way resumes from its last object's resourceVersion, so
	// they ascend to rv, deletes at the previous set's.
	objRV := func(ch change) uint64 {
		if ch.Type == watch.Deleted {
			return prev.RV
		}
		n, _ := parseRV(ch.Obj.RV)
		return n
	}
	slices.SortStableFunc(changes, func(a, b change) int { return cmp.Compare(objRV(a), objRV(b)) })
	events := make([]event, 0, len(changes))
	for _, ch := range changes {
		ev := event{typ: ch.Type, obj: byKey[ch.Obj.Key], rv: rv}
		if ch.Type == watch.Deleted {
			if ev.obj, err = decode(ch.Obj.Data); err != nil {
				return err
			}
			acc, err := meta.Accessor(ev.obj)
			if err != nil {
				return err
			}
			acc.SetResourceVersion(strconv.FormatUint(prev.RV, 10))
		}
		events = append(events, ev)
	}
	for _, ev := range events {
		s.publish(ev)
	}
	return nil
}

// apply stores one upstream event newer than the set and sends it to watchers.
func (s *selection) apply(typ watch.EventType, obj runtime.Object) error {
	o, err := toStored(obj)
	if err != nil {
		return err
	}
	rv, err := parseRV(o.RV)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.meta.stored() || rv <= s.meta.RV {
		return nil
	}
	m := s.meta
	m.RV = rv
	if err := s.c.cfg.Store.apply(string(s.id), s.key, m, change{Type: typ, Obj: o}); err != nil {
		return err
	}
	s.meta = m
	s.publish(event{typ: typ, obj: obj, rv: rv})
	return nil
}

// bookmark advances the set's resourceVersion and tells watchers that asked.
func (s *selection) bookmark(rv uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.meta.stored() || rv <= s.meta.RV {
		return nil
	}
	m := s.meta
	m.RV = rv
	if err := s.c.cfg.Store.setMeta(string(s.id), s.key, m); err != nil {
		return err
	}
	s.meta = m
	for w := range s.watchers {
		if w.bookmarks {
			s.send(w, event{typ: watch.Bookmark, rv: rv})
		}
	}
	return nil
}

// publish appends ev to the history and sends it to every watcher. s.mu is held.
func (s *selection) publish(ev event) {
	s.ring = append(s.ring, ev)
	if n := len(s.ring) - s.c.cfg.History; n > 0 {
		s.floor = s.ring[n-1].rv
		clear(s.ring[:n])
		s.ring = s.ring[n:]
	}
	for w := range s.watchers {
		s.send(w, ev)
	}
}

// send queues ev for w, dropping a watcher too slow to keep up: it resumes
// from its last resourceVersion. s.mu is held.
func (s *selection) send(w *watcher, ev event) {
	select {
	case w.ch <- ev:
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
// must get before live ones: the whole set for 0 or with initial.
func (s *selection) subscribe(from uint64, bookmarks, initial bool) (*watcher, []event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first []event
	switch {
	case !s.meta.stored():
		return nil, nil, apierrors.NewResourceExpired("the cached set is gone")
	case from > s.meta.RV:
		return nil, nil, apierrors.NewResourceExpired(fmt.Sprintf("resourceVersion %d is newer than the cache's %d", from, s.meta.RV))
	case from == 0 || initial:
		objs, err := s.c.cfg.Store.objects(string(s.id), s.key)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range objs {
			obj, err := decode(o.Data)
			if err != nil {
				return nil, nil, err
			}
			first = append(first, event{typ: watch.Added, obj: obj})
		}
		if initial && bookmarks {
			first = append(first, event{typ: watch.Bookmark, rv: s.meta.RV, initialEnd: true})
		}
	case from < s.floor:
		return nil, nil, apierrors.NewResourceExpired(fmt.Sprintf("too old resource version: %d (%d)", from, s.floor))
	default:
		for _, ev := range s.ring {
			if ev.rv > from {
				first = append(first, ev)
			}
		}
	}
	w := &watcher{ch: make(chan event, s.c.cfg.WatcherBuffer), bookmarks: bookmarks, kind: itemGVK(s.meta.gvk())}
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

func (s *selection) unsubscribe(w *watcher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(w)
}

// endWatches ends every local watch with err. s.mu is held.
func (s *selection) endWatches(err error) {
	for w := range s.watchers {
		s.send(w, event{typ: watch.Error, status: statusObject(err)})
		s.remove(w)
	}
}

// refuse ends the upstream watch and the local ones with err.
func (s *selection) refuse(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopUpstream()
	s.endWatches(err)
}

// forbid is refuse for an identity that may not read the selection any more:
// the stored set goes too.
func (s *selection) forbid(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopUpstream()
	s.endWatches(err)
	s.reset()
	return s.c.cfg.Store.drop(string(s.id), s.key)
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
func (s *selection) reset() { s.meta, s.ring, s.floor = selMeta{}, nil, 0 }

// state returns the set's meta and whether an upstream watch keeps it current.
func (s *selection) state() (m selMeta, live bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta, s.cancel != nil
}
