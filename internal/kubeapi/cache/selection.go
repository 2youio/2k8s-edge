package cache

import (
	"context"
	"fmt"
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
}

// selection is one identity's selection in memory: the event history local
// watches resume from, the local watchers, and the upstream watch feeding them.
type selection struct {
	c   *Cache
	id  Identity
	sel selector
	key string

	mu   sync.Mutex
	meta selMeta
	// stored is set once the store holds a set for the selection.
	stored bool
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
	m, found, err := c.cfg.Store.meta(string(id), k.key)
	if err != nil {
		return nil, err
	}
	if !found {
		m = selMeta{Selector: s}
	}
	sel := &selection{c: c, id: id, sel: s, key: k.key, meta: m, stored: found, floor: m.RV, watchers: map[*watcher]struct{}{}}
	c.sels[k] = sel
	return sel, nil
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

// replace makes items, current at rv, the selection's set unless the set is
// already as new, and sends watchers the differences.
func (s *selection) replace(gvk schema.GroupVersionKind, items []runtime.Object, rv uint64) error {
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
	changes, replaced, err := s.c.cfg.Store.replace(string(s.id), s.key, m, objs)
	if err != nil || !replaced {
		return err
	}
	s.meta, s.stored = m, true
	for _, ch := range changes {
		obj := byKey[ch.Obj.Key]
		if ch.Type == watch.Deleted {
			if obj, err = decode(ch.Obj.Data); err != nil {
				return err
			}
		}
		s.publish(event{typ: ch.Type, obj: obj, rv: rv})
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
	if rv <= s.meta.RV {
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
	if rv <= s.meta.RV {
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
	if len(s.watchers) == 0 && s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

// errTooNew means a watch asked for a resourceVersion newer than the set.
type errTooNew struct{ want, have uint64 }

func (e errTooNew) Error() string {
	return fmt.Sprintf("resourceVersion %d is newer than the cache's %d", e.want, e.have)
}

// subscribe adds a watcher from resourceVersion rv ("" or "0": the whole set
// first) and returns the events it must get before live ones.
func (s *selection) subscribe(rv string, bookmarks, initialEnd bool) (*watcher, []event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first []event
	if rv == "" || rv == "0" {
		objs, err := s.c.cfg.Store.objects(string(s.id), s.key)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range objs {
			obj, err := decode(o.Data)
			if err != nil {
				return nil, nil, err
			}
			orv, _ := parseRV(o.RV)
			first = append(first, event{typ: watch.Added, obj: obj, rv: orv})
		}
		if initialEnd {
			first = append(first, event{typ: watch.Bookmark, rv: s.meta.RV, initialEnd: true})
		}
	} else {
		from, err := parseRV(rv)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case from > s.meta.RV:
			return nil, nil, errTooNew{want: from, have: s.meta.RV}
		case from < s.floor:
			return nil, nil, apierrors.NewResourceExpired(fmt.Sprintf("too old resource version: %d (%d)", from, s.floor))
		}
		for _, ev := range s.ring {
			if ev.rv > from {
				first = append(first, ev)
			}
		}
	}
	w := &watcher{ch: make(chan event, s.c.cfg.WatcherBuffer), bookmarks: bookmarks}
	s.watchers[w] = struct{}{}
	if s.linger != nil {
		s.linger.Stop()
		s.linger = nil
	}
	if s.cancel == nil {
		ctx, cancel := context.WithCancel(s.c.ctx)
		s.cancel = cancel
		s.c.wg.Add(1)
		go func() {
			defer s.c.wg.Done()
			s.c.reflect(ctx, s)
		}()
	}
	return w, first, nil
}

func (s *selection) unsubscribe(w *watcher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(w)
}

// fail ends every local watch with status, as when upstream refuses the identity.
func (s *selection) fail(status *metav1.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for w := range s.watchers {
		select {
		case w.ch <- event{typ: watch.Error, status: status}:
		default:
		}
		s.remove(w)
	}
}

func (s *selection) snapshot() (selMeta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta, s.stored
}
