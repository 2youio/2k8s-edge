package cache

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

const ofA = "?labelSelector=of%3Da"

// refreshEnv refreshes the lists of widgets, not of gadgets. onList, if set, comes between the core and the answer to a list.
type refreshEnv struct {
	*localEnv
	onList atomic.Pointer[func(*http.Request, *http.Response) (*http.Response, error)]
}

func newRefreshEnv(t *testing.T) *refreshEnv {
	e := &refreshEnv{}
	e.localEnv = newLocalEnv(t, func(c *Config) {
		c.OfflineWrites = offlinewrites.Preset{RefreshLists: []string{"widgets.example.com"}}
		c.UpstreamTimeout = time.Second
		tr := c.Transport
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := tr.RoundTrip(r)
			f := e.onList.Load()
			if f == nil || err != nil || r.Method != http.MethodGet || r.URL.Path != widgets || r.URL.Query().Has("watch") {
				return resp, err
			}
			return (*f)(r, resp)
		})
	})
	e.api.put(labelled("w1"))
	return e
}

func labelled(name string) *unstructured.Unstructured {
	w := widget(name, mine)
	w.SetLabels(map[string]string{"of": "a"})
	return w
}

// names are those in the answer to a list, with what each has in use.
func (e *refreshEnv) names(tok, path string) string {
	e.t.Helper()
	resp, data := e.do(http.MethodGet, tok, path, mediaJSON, nil)
	obj, err := decode(data)
	if resp.StatusCode != 200 || err != nil {
		e.t.Fatalf("%s: %d %v %s", path, resp.StatusCode, err, data)
	}
	items, _, err := listItems(obj)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, it := range items {
		u := it.(*unstructured.Unstructured)
		names = append(names, u.GetName()+":"+used(u))
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

func (e *refreshEnv) has(path, want string) {
	e.t.Helper()
	if got := e.names(e.tok, path); got != want {
		e.t.Errorf("%s has %q, want %q", path, got, want)
	}
}

// An outage right after each write: the lists have it, and so has a get.
func TestRefreshLists(t *testing.T) {
	e := newRefreshEnv(t)
	offline := func(want string) {
		t.Helper()
		e.tun.set(true)
		defer e.tun.set(false)
		e.has(widgets+ofA, want)
		e.has(widgets, want)
	}
	e.read(404, widgets+"/w2")
	e.has(widgets+ofA, "w1:")
	e.has(widgets, "w1:")
	e.send(201, e.tok, http.MethodPost, widgets, labelled("w2"))
	offline("w1: w2:")
	w := e.read(200, widgets+"/w2")
	w = e.send(200, e.tok, http.MethodPut, widgets+"/w2", use(w, "1"))
	offline("w1: w2:1")
	e.tun.set(true)
	if got := e.read(200, widgets+"/w2"); got.GetResourceVersion() != w.GetResourceVersion() {
		t.Error("the get is older than the list")
	}
	e.send(503, e.tok, http.MethodPut, widgets+"/w2", use(w, "2"))
	e.tun.set(false)
	e.send(200, e.tok, http.MethodPatch, widgets+"/w2", use(w, "3"), "Content-Type", "application/merge-patch+json")
	offline("w1: w2:13")
	e.send(200, e.tok, http.MethodDelete, widgets+"/w2", nil)
	offline("w1:")
	e.tun.set(true)
	e.read(404, widgets+"/w2")
}

// Only lists that the writer has, of the resources named, after a write that was done.
func TestRefreshListsOnly(t *testing.T) {
	e := newRefreshEnv(t)
	other := e.token("kube-system:b")
	e.has(widgets+ofA, "w1:")
	e.names(other, widgets)
	e.names(e.tok, gadgets)
	lists := func() int { return e.api.lists(widgets) + e.api.lists(gadgets) }
	before := lists()
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g1"))
	e.send(409, e.tok, http.MethodPost, widgets, labelled("w1"))
	e.send(201, e.tok, http.MethodPost, widgets+"?dryRun=All", labelled("w8"))
	if n := lists() - before; n != 0 {
		t.Error("lists read:", n)
	}
	e.send(201, e.tok, http.MethodPost, widgets, labelled("w2"))
	reqs := e.api.requests(http.MethodGet, widgets)
	if last := reqs[len(reqs)-1]; lists()-before != 1 || last.user != "system:serviceaccount:kube-system:a" || !strings.Contains(last.query, "labelSelector=of") {
		t.Errorf("%d lists read, the last %+v", lists()-before, last)
	}
}

// The answer to the write comes all the same, whole, and the old list stays.
func TestRefreshListsFails(t *testing.T) {
	for name, f := range map[string]func(e *refreshEnv, r *http.Request, resp *http.Response) (*http.Response, error){
		"error": func(_ *refreshEnv, _ *http.Request, resp *http.Response) (*http.Response, error) {
			resp.Body.Close()
			return nil, errors.New("broken")
		},
		"server error": func(_ *refreshEnv, _ *http.Request, resp *http.Response) (*http.Response, error) {
			resp.StatusCode = 500
			return resp, nil
		},
		"timeout": func(_ *refreshEnv, r *http.Request, resp *http.Response) (*http.Response, error) {
			resp.Body.Close()
			<-r.Context().Done()
			return nil, r.Context().Err()
		},
		"outage": func(e *refreshEnv, r *http.Request, resp *http.Response) (*http.Response, error) {
			e.tun.set(true)
			return resp, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRefreshEnv(t)
			e.has(widgets+ofA, "w1:")
			on := func(r *http.Request, resp *http.Response) (*http.Response, error) { return f(e, r, resp) }
			e.onList.Store(&on)
			start := time.Now()
			if w := e.send(201, e.tok, http.MethodPost, widgets, labelled("w2")); w.GetName() != "w2" {
				t.Errorf("%+v", w)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Error("took", d)
			}
			e.onList.Store(nil)
			e.tun.set(true)
			e.has(widgets+ofA, "w1:")
			e.tun.set(false)
			e.has(widgets+ofA, "w1: w2:")
		})
	}
}

// A watch brings a newer state while the list is on its way.
func TestRefreshListsBesideWatch(t *testing.T) {
	e := newRefreshEnv(t)
	e.has(widgets, "w1:")
	s := e.cache.loaded("system:serviceaccount:kube-system:a", selector{Group: "example.com", Version: "v1", Resource: "widgets"})
	m, _ := s.state()
	e.watch(e.tok, widgets+"?watch=true&resourceVersion="+strconv.FormatUint(m.RV, 10))
	e.waitWatches(1)
	on := func(_ *http.Request, resp *http.Response) (*http.Response, error) {
		newer := e.api.put(labelled("w3"))
		rv, _ := objectRV(newer)
		waitFor(t, 5*time.Second, "the watch", func() bool { m, _ := s.state(); return m.RV >= rv })
		return resp, nil
	}
	e.onList.Store(&on)
	e.send(201, e.tok, http.MethodPost, widgets, labelled("w2"))
	e.tun.set(true)
	e.has(widgets, "w1: w2: w3:")
}
