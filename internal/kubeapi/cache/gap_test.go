package cache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
)

// listed is the resourceVersion of a list, and the resourceVersions of its items by name.
func (e *env) listed(tok, path string) (string, map[string]string) {
	e.t.Helper()
	obj, err := decode(e.expect(http.StatusOK, tok, path))
	if err != nil {
		e.t.Fatal(err)
	}
	items, rv, err := listItems(obj)
	if err != nil {
		e.t.Fatal(err)
	}
	set := map[string]string{}
	for _, it := range items {
		o := it.(metav1.Object)
		set[o.GetName()] = o.GetResourceVersion()
	}
	return rv, set
}

func watchPath(path, rv string) string {
	return path + "?watch=true&allowWatchBookmarks=true&resourceVersion=" + rv
}

// A watch goes on from a list, after the same client has listed once more.
func TestWatchFromBeforeALaterList(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "a", nil))
	rv, _ := e.listed(tok, configMaps)
	b := e.api.put(configMap("kube-system", "b", nil))
	e.api.put(configMap("kube-system", "a", map[string]string{"n": "1"}))
	e.api.put(configMap("kube-system", "a", map[string]string{"n": "2"}))
	e.api.remove(b)
	later, _ := e.listed(tok, configMaps)
	lists := e.api.lists(configMaps)

	w := e.watch(tok, watchPath(configMaps, rv))
	w.expect("ADDED b", "MODIFIED a", "MODIFIED a", "DELETED b")
	after := e.watch(tok, watchPath(configMaps, later))
	again := e.watch(tok, watchPath(configMaps, rv))
	again.expect("ADDED b", "MODIFIED a", "MODIFIED a", "DELETED b")
	e.api.put(configMap("kube-system", "c", nil))
	for _, w := range []*localWatch{w, after, again} {
		w.expect("ADDED c")
	}
	e.onlyWatch()
	// The one list authorizes the first watch.
	if n := e.api.lists(configMaps) - lists; n != 1 {
		t.Errorf("%d lists for the watches", n)
	}
}

// The later list is the one after a deletecollection.
func TestWatchFromBeforeRefreshLists(t *testing.T) {
	e := newRefreshEnv(t)
	rv, _ := e.listed(e.tok, gadgets)
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g1"))
	e.send(200, e.tok, http.MethodDelete, gadgets, nil)
	if n := e.api.lists(gadgets); n != 2 {
		t.Fatal("lists:", n)
	}
	e.watch(e.tok, watchPath(gadgets, rv)).expect("ADDED g1", "DELETED g1")
}

// The kubelet's own watch goes on in the same way.
func TestKubeletWatchFromBeforeALaterList(t *testing.T) {
	e := newEnv(t)
	get := func(path string) string {
		rec := e.kubelet(http.MethodGet, path, mediaJSON, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	obj, err := decode([]byte(get(kubeletPods)))
	if err != nil {
		t.Fatal(err)
	}
	_, rv, err := listItems(obj)
	if err != nil {
		t.Fatal(err)
	}
	e.api.remove(e.api.put(pod("default", "p", "edge-0001", nil)))
	get(kubeletPods)
	got := get(kubeletPods + "&watch=true&timeoutSeconds=2&resourceVersion=" + rv)
	added, deleted := strings.Index(got, `"ADDED"`), strings.Index(got, `"DELETED"`)
	if added < 0 || deleted < added {
		t.Fatalf("events: %s", got)
	}
}

// The events up to the later list cannot be had: the client lists once, and goes on.
func TestWatchFromBeforeALaterListIsGone(t *testing.T) {
	for name, cut := range map[string]func(e *env, offline *atomic.Bool){
		"compacted":   func(e *env, _ *atomic.Bool) { e.api.compact() },
		"offline":     func(e *env, offline *atomic.Bool) { offline.Store(true); e.tun.set(true) },
		"unreachable": func(e *env, _ *atomic.Bool) { e.tun.set(true) },
		"restarted":   func(e *env, _ *atomic.Bool) { e.restart() },
		"restarted offline": func(e *env, offline *atomic.Bool) {
			offline.Store(true)
			e.tun.set(true)
			e.restart()
		},
	} {
		t.Run(name, func(t *testing.T) {
			var offline atomic.Bool
			e := newEnv(t, func(c *Config) { c.Offline = offline.Load })
			tok := e.token("kube-system:a")
			rv, _ := e.listed(tok, configMaps)
			e.api.remove(e.api.put(configMap("kube-system", "b", nil)))
			e.api.put(configMap("kube-system", "c", nil))
			e.expect(http.StatusOK, tok, configMaps)
			cut(e, &offline)
			for range 3 {
				e.watch(tok, watchPath(configMaps, rv)).expect("GONE")
			}
			rv, set := e.listed(tok, configMaps)
			if len(set) != 1 {
				t.Fatal(set)
			}
			w := e.watch(tok, watchPath(configMaps, rv))
			w.expectNone(100 * time.Millisecond)
			offline.Store(false)
			e.tun.set(false)
			e.api.put(configMap("kube-system", "d", nil))
			w.expect("ADDED d")
		})
	}
}

// The apiserver went back to before the later list: its events are not the ones the client misses.
func TestWatchFromBeforeALaterListRestored(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	rv, _ := e.listed(tok, configMaps)
	for i := range 5 {
		e.api.put(configMap("kube-system", fmt.Sprint("lost", i), nil))
	}
	e.expect(http.StatusOK, tok, configMaps)
	n, _ := parseRV(rv)
	e.api.restore(n)
	e.api.put(configMap("kube-system", "kept", nil))
	e.watch(tok, watchPath(configMaps, rv)).expect("GONE")
	e.tun.set(true)
	if _, set := e.listed(tok, configMaps); len(set) != 1 || set["kept"] == "" {
		t.Error("the set is not the restored one:", set)
	}
}

// The same, and the list that is to replace the set fails.
func TestWatchFromBeforeALaterListRestoredAndCut(t *testing.T) {
	var cut atomic.Bool
	e := newEnv(t, func(c *Config) {
		tr := c.Transport
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			q := r.URL.Query()
			if cut.Load() && !q.Has("watch") && !q.Has("limit") && cut.Swap(false) {
				return nil, errors.New("cut")
			}
			return tr.RoundTrip(r)
		})
	})
	tok := e.token("kube-system:a")
	rv, _ := e.listed(tok, configMaps)
	for i := range 5 {
		e.api.put(configMap("kube-system", fmt.Sprint("lost", i), nil))
	}
	e.expect(http.StatusOK, tok, configMaps)
	n, _ := parseRV(rv)
	e.api.restore(n)
	e.api.put(configMap("kube-system", "kept", nil))
	cut.Store(true)
	e.watch(tok, watchPath(configMaps, rv)).expect("GONE")
	if cut.Load() {
		t.Error("no list was cut")
	}
}

// The upstream watch breaks while a list is ahead of it: it goes on from where it was, unless the apiserver went back.
func TestUpstreamWatchBreaksBehindAList(t *testing.T) {
	for _, back := range []bool{false, true} {
		t.Run(fmt.Sprint("went back: ", back), func(t *testing.T) {
			e := newEnv(t)
			tok := e.token("kube-system:a")
			rv, _ := e.listed(tok, configMaps)
			w := e.watch(tok, watchPath(configMaps, rv))
			e.waitWatches(1)
			e.api.put(configMap("other", "x", nil)) // no event
			later, _ := e.listed(tok, configMaps)
			if later == rv {
				t.Fatal("the list is not ahead")
			}
			e.tun.set(true)
			if n, _ := parseRV(rv); back {
				e.api.restore(n)
			} else {
				e.api.remove(e.api.put(configMap("kube-system", "z", nil)))
			}
			lists := e.api.lists(configMaps)
			e.tun.set(false)
			if back {
				w.expect("GONE")
				return
			}
			w.expect("ADDED z", "DELETED z")
			if n := e.api.lists(configMaps) - lists; n != 1 { // for one object, to see where the apiserver is
				t.Errorf("%d lists", n)
			}
		})
	}
}

// In a longer outage a client behind a list does not wait for the tunnel: it gets that list from the cache. The
// same if the apiserver answers all but watches.
func TestLongOutageBehindAList(t *testing.T) {
	for _, tunnel := range []bool{true, false} {
		t.Run(fmt.Sprint("tunnel down: ", tunnel), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var refused atomic.Bool
				e := newPipeEnv(t, knowsOffline, func(c *Config) {
					tr := c.Transport
					c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
						if refused.Load() && r.URL.Query().Has("watch") {
							return nil, errors.New("refused")
						}
						return tr.RoundTrip(r)
					})
				})
				defer e.stop()
				tok := e.token("kube-system:a")
				rv, _ := e.listed(tok, configMaps)
				w := e.watch(tok, watchPath(configMaps, rv))
				defer w.stop()
				synctest.Wait()
				refused.Store(true)
				e.tun.set(true)
				time.Sleep(10 * time.Minute) // no list is ahead yet
				s := e.cache.loaded(userA, selector{Version: "v1", Resource: "configmaps", Namespace: "kube-system"})
				x := e.api.put(configMap("kube-system", "x", nil))
				n, _ := parseRV(rv)
				list, _ := objectRV(x)
				s.list(t, n, list, x)
				e.tun.set(tunnel)
				w.expectNone(50 * time.Second)
				select {
				case ev := <-w.events:
					if !isGone(ev) {
						t.Fatalf("got %s %s", ev.Type, ev.Object.Raw)
					}
				case <-time.After(2 * time.Minute):
					t.Fatal("still waits")
				}
				rv, set := e.listed(tok, configMaps)
				if set["x"] == "" {
					t.Error("the list is not in the cache:", set)
				}
				if tunnel {
					return
				}
				// The next list has its own minute, from the next attempt on.
				w = e.watch(tok, watchPath(configMaps, rv))
				defer w.stop()
				e.api.put(configMap("kube-system", "y", nil))
				e.listed(tok, configMaps)
				w.expectNone(65 * time.Second)
			})
		})
	}
}

// After an outage that outlasted the apiserver's history there is one list, not one per watch.
func TestNoListsAfterAnOutage(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "a", nil))
	rv, _ := e.listed(tok, configMaps)
	var ws []*localWatch
	for range 10 {
		ws = append(ws, e.watch(tok, watchPath(configMaps, rv)))
	}
	e.waitWatches(1)
	lists := e.api.lists(configMaps)
	e.tun.set(true)
	e.api.put(configMap("kube-system", "b", nil))
	e.api.put(configMap("other", "x", nil))
	e.api.compact()
	e.tun.set(false)
	for _, w := range ws {
		w.expect("ADDED b")
		ev := w.next()
		if ev.Type != "BOOKMARK" {
			t.Fatalf("got %s", ev.Type)
		}
		rv = eventMeta(t, ev).ResourceVersion
	}
	for _, w := range ws[1:] { // one keeps the upstream watch open
		w.stop()
	}
	again := e.watch(tok, watchPath(configMaps, rv))
	e.api.put(configMap("kube-system", "c", nil))
	again.expect("ADDED c")
	if n := e.api.lists(configMaps) - lists; n != 1 {
		t.Errorf("%d lists", n)
	}
}

// liveSelection is a selection whose upstream watch is the test: set at 100, with the object x.
func liveSelection(t *testing.T) *selection {
	t.Helper()
	s := offlineSelection(newEnv(t))
	s.holdUpstream()
	s.list(t, 0, 100, cm("x", "50"))
	return s
}

func (s *selection) list(t *testing.T, base, rv uint64, objs ...runtime.Object) {
	t.Helper()
	if _, err := s.replace(configMapList, objs, rv, base); err != nil {
		t.Fatal(err)
	}
}

func (s *selection) watchFrom(t *testing.T, from uint64) (*watcher, string) {
	t.Helper()
	w, first, err := s.subscribe(from, 0, true, false)
	if err != nil {
		t.Fatal(err)
	}
	return w, showEvents(first)
}

func showEvents(events []event) string {
	var out []string
	for _, ev := range events {
		switch ev.typ {
		case watch.Bookmark:
			out = append(out, fmt.Sprint("BOOKMARK ", ev.rv))
		case watch.Error:
			out = append(out, fmt.Sprint("ERROR ", ev.status.Code))
		default:
			o := ev.obj.(metav1.Object)
			out = append(out, string(ev.typ)+" "+o.GetName()+" "+o.GetResourceVersion())
		}
	}
	return strings.Join(out, ", ")
}

// queued is what w has been sent, "ended" if it is at an end.
func (w *watcher) queued() string {
	var out []string
	for {
		select {
		case events, ok := <-w.ch:
			if !ok {
				return strings.Join(append(out, "ended"), ", ")
			}
			out = append(out, showEvents(events))
		default:
			return strings.Join(out, ", ")
		}
	}
}

func wantEvents(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

// lose makes the apiserver have no events after the set, after an outage.
func (s *selection) lose(t *testing.T) {
	t.Helper()
	s.ended(t.Context(), false, true)
	s.ended(t.Context(), true, true)
}

// A list is ahead of the upstream watch: every watch gets the events.
func TestListAheadOfTheWatch(t *testing.T) {
	s := liveSelection(t)
	open, _ := s.watchFrom(t, 100)
	s.list(t, 0, 200, cm("x", "50"), cm("y", "150"))
	late, first := s.watchFrom(t, 100)
	wantEvents(t, "late", first, "")
	for _, ev := range []struct {
		typ watch.EventType
		obj runtime.Object
	}{{watch.Added, cm("z", "120")}, {watch.Deleted, cm("z", "130")}, {watch.Added, cm("y", "150")}} {
		if err := s.apply(t.Context(), ev.typ, ev.obj); err != nil {
			t.Fatal(err)
		}
	}
	for what, w := range map[string]*watcher{"open": open, "late": late} {
		wantEvents(t, what, w.queued(), "ADDED z 120, DELETED z 130, ADDED y 150")
	}
	_, first = s.watchFrom(t, 120)
	wantEvents(t, "from the history", first, "DELETED z 130, ADDED y 150")
	s.list(t, 0, 300, cm("x", "250"))
	_ = s.apply(t.Context(), watch.Modified, cm("x", "250"))
	_ = s.apply(t.Context(), watch.Deleted, cm("y", "260"))
	_ = s.bookmark(t.Context(), 300)
	_ = s.apply(t.Context(), watch.Added, cm("n", "310"))
	for what, w := range map[string]*watcher{"open": open, "late": late} {
		wantEvents(t, what+", at the end", w.queued(), "MODIFIED x 250, DELETED y 260, BOOKMARK 300, ADDED n 310")
	}
	if objs, _ := s.c.cfg.Store.objects(string(s.id), s.key); len(objs) != 2 {
		t.Errorf("%d objects stored", len(objs))
	}
}

// The apiserver no longer has the events after the set: watches from before an outage get the differences to the
// next list, whoever asked for it. A watch that has just begun ends, as at the apiserver.
func TestEventsAreLost(t *testing.T) {
	s := liveSelection(t)
	old, _ := s.watchFrom(t, 100)
	s.ended(t.Context(), false, true)
	young, _ := s.watchFrom(t, 100)
	s.ended(t.Context(), false, false)
	s.ended(t.Context(), true, true)
	wantEvents(t, "young", young.queued(), "ERROR 410, ended")
	during, _ := s.watchFrom(t, 100)
	whole, _ := s.watchFrom(t, 0)
	s.list(t, 0, 200, cm("x", "50"), cm("y", "150"))
	s.list(t, 0, 210, cm("y", "150"))
	wantEvents(t, "old", old.queued(), "ADDED y 150, BOOKMARK 200, DELETED x 200, BOOKMARK 210")
	wantEvents(t, "whole", whole.queued(), "ADDED y 150, BOOKMARK 200, DELETED x 200, BOOKMARK 210")
	s.abandon(t.Context())
	wantEvents(t, "during", during.queued(), "ERROR 410, ended")
	s.list(t, 0, 300)
	wantEvents(t, "old, when events come again", old.queued(), "")
	_ = s.apply(t.Context(), watch.Deleted, cm("y", "220"))
	wantEvents(t, "old, later", old.queued(), "DELETED y 220")
}

// The next upstream watch has begun after all, as at another apiserver: a list may hide its events again.
func TestEventsAreNotLostAfterAll(t *testing.T) {
	s := liveSelection(t)
	w, _ := s.watchFrom(t, 100)
	s.lose(t)
	if rv := s.resume(); rv != 100 {
		t.Fatalf("the upstream watch begins at %d", rv)
	}
	s.list(t, 0, 200, cm("x", "50"))
	wantEvents(t, "after the list", w.queued(), "")
	_ = s.apply(t.Context(), watch.Added, cm("z", "110"))
	_ = s.apply(t.Context(), watch.Deleted, cm("z", "120"))
	wantEvents(t, "later", w.queued(), "ADDED z 110, DELETED z 120")
}

// A new watch from the newest set, whose events the apiserver no longer has, ends as it would there.
func TestNewWatchOfACompactedSet(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	rv, _ := e.listed(tok, configMaps)
	e.api.remove(e.api.put(configMap("kube-system", "z", nil)))
	e.api.compact()
	e.watch(tok, watchPath(configMaps, rv)).expect("GONE")
	set := e.cache.loaded(userA, selector{Version: "v1", Resource: "configmaps", Namespace: "kube-system"})
	waitFor(t, 10*time.Second, "the re-list", func() bool { m, _ := set.state(); return m.RV == 102 })
	rv, _ = e.listed(tok, configMaps)
	w := e.watch(tok, watchPath(configMaps, rv))
	e.api.put(configMap("kube-system", "b", nil))
	w.expect("ADDED b")
}

// The same if the first upstream watch does not even open, though the tunnel is up.
func TestNewWatchFailsBeforeEventsAreLost(t *testing.T) {
	e := newHeldWatch(t, 2, false)
	e.api.compact()
	w := e.watch(e.tok, watchPath(configMaps, e.from))
	e.await()
	close(e.release)
	w.expect("GONE")
}

// A watch that began while the tunnel was down goes on with the differences.
func TestOfflineWatchWhenEventsAreLost(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Offline = c.Transport.(*fakeTunnel).down.Load })
	tok := e.token("kube-system:a")
	rv, _ := e.listed(tok, configMaps)
	e.tun.set(true)
	w := e.watch(tok, watchPath(configMaps, rv))
	s := e.cache.loaded(userA, selector{Version: "v1", Resource: "configmaps", Namespace: "kube-system"})
	waitFor(t, 10*time.Second, "a failed upstream watch", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for w := range s.watchers {
			return w.aged
		}
		return false
	})
	e.api.put(configMap("kube-system", "b", nil))
	e.api.compact()
	e.tun.set(false)
	w.expect("ADDED b")
}

// heldWatch is an env whose n-th upstream watch waits for release. Those before fail, and so does it if it is to.
// Until then no request to authorize is answered. A ConfigMap z has come and gone since from, a list of the client tok.
type heldWatch struct {
	*env
	tok, from      string
	begun, release chan struct{}
}

func newHeldWatch(t *testing.T, n int32, fails bool) *heldWatch {
	t.Helper()
	e := &heldWatch{begun: make(chan struct{}), release: make(chan struct{})}
	var count atomic.Int32
	e.env = newEnv(t, func(c *Config) {
		tr := c.Transport
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Query().Has("limit") {
				select {
				case <-e.release:
				default:
					return nil, errors.New("no answer")
				}
			}
			if r.URL.Query().Has("watch") {
				i := count.Add(1)
				if i == n {
					close(e.begun)
					select {
					case <-e.release:
					case <-r.Context().Done():
					}
				}
				if i < n || (i == n && fails) {
					return nil, errors.New("broken")
				}
			}
			return tr.RoundTrip(r)
		})
	})
	e.tok = e.token("kube-system:a")
	e.from, _ = e.listed(e.tok, configMaps)
	e.api.remove(e.api.put(configMap("kube-system", "z", nil)))
	return e
}

// await waits until the upstream watch is held.
func (e *heldWatch) await() {
	e.t.Helper()
	select {
	case <-e.begun:
	case <-time.After(10 * time.Second):
		e.t.Fatal("no upstream watch")
	}
}

// listMeanwhile lists while the upstream watch is held, and lets that go on.
func (e *heldWatch) listMeanwhile() {
	e.t.Helper()
	e.await()
	e.listed(e.tok, configMaps)
	close(e.release)
}

// heldCases are the ways of the upstream watch before and after the list.
var heldCases = []struct {
	name  string
	n     int32
	fails bool
}{{"works", 1, false}, {"fails after", 1, true}, {"fails before", 2, false}, {"fails before and after", 2, true}}

// The apiserver does not answer openWatch, and a list comes before the first events of the upstream watch.
func TestListBeforeTheFirstEvents(t *testing.T) {
	for _, tc := range heldCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newHeldWatch(t, tc.n, tc.fails)
			w := e.watch(e.tok, watchPath(configMaps, e.from))
			e.listMeanwhile()
			w.expect("ADDED z", "DELETED z")
		})
	}
}

// The same when openWatch has asked nobody, as it saw an upstream watch, which has stopped before subscribe.
func TestUpstreamWatchStopsBeforeSubscribe(t *testing.T) {
	for _, tc := range heldCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newHeldWatch(t, tc.n, tc.fails)
			s := e.cache.loaded(userA, selector{Version: "v1", Resource: "configmaps", Namespace: "kube-system"})
			from, _ := parseRV(e.from)
			w, first := s.watchFrom(t, from)
			wantEvents(t, "at once", first, "")
			e.listMeanwhile()
			const want = "ADDED z 101, DELETED z 102"
			var got []event
			for range strings.Split(want, ", ") {
				select {
				case events := <-w.ch:
					got = append(got, events...)
				case <-time.After(10 * time.Second):
					t.Fatal("no event")
				}
			}
			wantEvents(t, "later", showEvents(got), want)
		})
	}
}

// The apiserver lost the events before a later list: only watches that wait for them end.
func TestWatchEndsBehindAList(t *testing.T) {
	s := liveSelection(t)
	open, _ := s.watchFrom(t, 100)
	s.lose(t)
	s.list(t, 0, 200, cm("y", "150"))
	late, _ := s.watchFrom(t, 100)
	stopped, stop := context.WithCancel(t.Context())
	stop()
	_ = s.apply(stopped, watch.Added, cm("z", "190"))
	_ = s.bookmark(stopped, 195)
	if s.ended(stopped, true, true) {
		t.Error("a watch that was stopped ends the history of the next")
	}
	if s.ended(t.Context(), false, true); s.ahead() != 200 {
		t.Error("the history is given up, though the upstream watch may go on")
	}
	if !s.ended(t.Context(), true, true) || s.ended(t.Context(), false, true) {
		t.Error("the history is not given up once")
	}
	wantEvents(t, "late", late.queued(), "ERROR 410, ended")
	wantEvents(t, "open", open.queued(), "DELETED x 100, ADDED y 150, BOOKMARK 200")
	if _, _, err := s.subscribe(199, 0, true, false); err == nil {
		t.Error("a watch from before the list goes on")
	}
	s.watchFrom(t, 200)
	if rv := s.resume(); rv != 200 {
		t.Error("the upstream watch goes on from", rv)
	}
}

// The upstream watch begins where the first client needs it to.
func TestWhereTheUpstreamWatchBegins(t *testing.T) {
	s := offlineSelection(newEnv(t))
	s.list(t, 0, 100, cm("x", "50"))
	s.list(t, 0, 200, cm("x", "150"))
	s.list(t, 0, 300, cm("x", "250"))
	s.mu.Lock()
	defer s.mu.Unlock()
	const now = 400
	s.beginFor(200, now)
	if s.beginFor(250, 0); s.fed != 300 {
		t.Error("goes on before the set, though the apiserver may have gone back")
	}
	if s.beginFor(200, 0); s.fed != 300 {
		t.Error("begins before the set, though the apiserver may have gone back")
	}
	for _, tc := range []struct{ viewRV, from, want uint64 }{
		{0, 99, 300}, // before the first set
		{0, 300, 300},
		{0, 200, 200},
		{0, 250, 200}, // within the history
		{0, 100, 100},
		{0, 300, 300},   // not where the last one stopped
		{200, 200, 300}, // has the set in another view
		{200, 201, 201},
	} {
		s.viewRV = tc.viewRV
		if s.beginFor(tc.from, now); s.fed != tc.want || s.floor != tc.want {
			t.Errorf("from %d, view of %d: begins at %d, want %d", tc.from, tc.viewRV, s.fed, tc.want)
		}
	}
}

// A watch that waits for events has nothing that a new view could be told by.
func TestViewChangesBehindAList(t *testing.T) {
	e := newSiteEnv(t, "a")
	s := offlineSelectionOf(e.env, selector{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"})
	s.holdUpstream()
	slice := func(rv string) runtime.Object {
		o := epSlice("s", "a1", "b1")
		o.ResourceVersion = rv
		return o
	}
	s.list(t, 0, 100, slice("50"))
	open, _ := s.watchFrom(t, 100)
	s.lose(t)
	s.list(t, 0, 200, slice("150"))
	late, _ := s.watchFrom(t, 100)
	open.queued()
	e.move("b")
	wantEvents(t, "late", late.queued(), "ERROR 410, ended")
	wantEvents(t, "open", open.queued(), "MODIFIED s 150, BOOKMARK 200")
	if _, _, err := s.subscribe(100, 0, true, false); err == nil {
		t.Error("a watch of the earlier view waits for events")
	}
	_, first := s.watchFrom(t, 200)
	wantEvents(t, "from the list", first, "MODIFIED s 150, BOOKMARK 200")
}

// Lists, changes, cuts and watches from any earlier list: every client has the set in the end. Only if the
// apiserver has compacted events, as with every other seed, may a watch end instead. One from before the upstream
// watch that runs may be refused at once.
func TestWatchesFromAnyList(t *testing.T) {
	type list struct {
		rv  string
		set map[string]string
	}
	type informer struct {
		w      *localWatch
		from   string
		set    map[string]string
		mayEnd bool
	}
	for seed := range uint64(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 1))
			e := newEnv(t, func(c *Config) { c.Linger = time.Millisecond })
			tok := e.token("kube-system:a")
			compacts := seed%2 == 1
			var lists []list
			var informers []*informer
			for range 150 {
				switch name := fmt.Sprint("o", r.IntN(4)); r.IntN(8) {
				case 0, 1, 2:
					e.api.put(configMap("kube-system", name, map[string]string{"n": strconv.Itoa(r.Int())}))
				case 3:
					e.api.remove(configMap("kube-system", name, nil))
				case 4:
					rv, set := e.listed(tok, configMaps)
					lists = append(lists, list{rv, set})
				case 5:
					if len(lists) > 0 {
						l := lists[len(lists)-1-r.IntN(min(3, len(lists)))]
						informers = append(informers, &informer{e.watch(tok, watchPath(configMaps, l.rv)), l.rv, maps.Clone(l.set), compacts})
					}
				case 6:
					if len(informers) > 0 {
						inf := informers[r.IntN(len(informers))]
						inf.w.stop()
						inf.mayEnd = true
					}
				case 7:
					if compacts && r.IntN(4) == 0 {
						e.api.compact()
					}
					e.tun.set(true)
					e.tun.set(false)
				}
			}
			// Once the upstream watch is past the last cut, if one runs, a new watch lasts.
			mark, _ := objectRV(e.api.put(configMap("kube-system", "mark", nil)))
			if s := e.cache.loaded(userA, selector{Version: "v1", Resource: "configmaps", Namespace: "kube-system"}); s != nil {
				waitFor(t, 10*time.Second, "the upstream watch", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.cancel == nil || s.fed >= mark
				})
			}
			rv, set := e.listed(tok, configMaps)
			informers = append(informers, &informer{e.watch(tok, watchPath(configMaps, rv)), rv, set, false})
			e.api.put(configMap("kube-system", "last", nil))
			_, want := e.listed(tok, configMaps)
			whole := 0
			for i, inf := range informers {
				open, refused := true, false
				for open && !maps.Equal(inf.set, want) {
					select {
					case ev, ok := <-inf.w.events:
						refused = strings.Contains(string(ev.Object.Raw), "too old resource version: "+inf.from+" (")
						if open = ok && !isGone(ev); !open || ev.Type == "BOOKMARK" {
							continue
						}
						m := eventMeta(t, ev)
						if inf.set[m.Name] = m.ResourceVersion; ev.Type == "DELETED" {
							delete(inf.set, m.Name)
						}
					case <-time.After(20 * time.Second):
						t.Fatalf("watch %d has %v, want %v", i, inf.set, want)
					}
				}
				if open {
					whole++
				} else if !inf.mayEnd && (!refused || i == len(informers)-1) {
					t.Errorf("watch %d of %d ended", i, len(informers))
				}
			}
			t.Logf("%d of %d watches to the end", whole, len(informers))
		})
	}
}
