package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

const (
	widgets = "/apis/example.com/v1/widgets"
	gadgets = "/apis/example.com/v1/gadgets"
	mine    = "node:edge-0001"

	localWritesConfig = `
enabled: [x]
presets:
  x:
    localWrites:
    - {resource: widgets.example.com, verbs: [update], owned: {field: spec.owner, value: "node:{node}"}, ifLost: restart it}
    - {resource: gadgets.example.com, verbs: [create, update, delete], owned: {createdHere: true}}
    - {resource: things.example.com, verbs: [create, delete], owned: {field: spec.owner, value: "node:{node}"}}
`
)

// localEnv is an env whose node keeps widgets with its name and gadgets created on it.
type localEnv struct {
	*env
	tok string
}

func newLocalEnv(t *testing.T, cfg ...func(*Config)) *localEnv {
	t.Helper()
	presets, err := offlinewrites.Parse([]byte(localWritesConfig))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	e := &localEnv{}
	e.env = newEnv(t, append([]func(*Config){func(c *Config) {
		c.OfflineWrites, c.LocalWritesFile = presets, filepath.Join(dir, "local-writes.db")
		c.DeliverEvery = 5 * time.Millisecond
		c.Offline = c.Transport.(*fakeTunnel).down.Load
	}}, cfg...)...)
	e.tok = e.token("kube-system:a")
	return e
}

func (e *localEnv) file() string { return e.cache.cfg.LocalWritesFile }

type jsonObj map[string]any

func custom(kind, name string, spec jsonObj) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "example.com/v1", "kind": kind, "spec": map[string]any(spec)}}
	u.SetName(name)
	return u
}

func widget(name, owner string, used ...any) *unstructured.Unstructured {
	return custom("Widget", name, jsonObj{"owner": owner, "used": used, "big": int64(1798456044776675533)})
}

func gadget(name string) *unstructured.Unstructured { return custom("Gadget", name, jsonObj{"a": "b"}) }

// send sends obj, if there is one, expects a status code and returns the object in the answer.
func (e *localEnv) send(code int, tok, method, path string, obj any, header ...string) *unstructured.Unstructured {
	e.t.Helper()
	var body []byte
	if obj != nil {
		body, _ = json.Marshal(obj)
	}
	resp, data := e.do(method, tok, path, mediaJSON, bytes.NewReader(body), append([]string{"Content-Type", mediaJSON}, header...)...)
	if resp.StatusCode != code {
		e.t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, code, data)
	}
	got, err := decode(data)
	if err != nil {
		e.t.Fatalf("%s %s: %v: %s", method, path, err, data)
	}
	u, _ := got.(*unstructured.Unstructured)
	return u
}

func (e *localEnv) read(code int, path string) *unstructured.Unstructured {
	e.t.Helper()
	return e.send(code, e.tok, http.MethodGet, path, nil)
}

func used(u *unstructured.Unstructured) string {
	l, _, _ := unstructured.NestedSlice(u.Object, "spec", "used")
	return fmt.Sprint(l...)
}

// use takes a in the widget, as a client does that read it.
func use(u *unstructured.Unstructured, a string) *unstructured.Unstructured {
	u = u.DeepCopy()
	l, _, _ := unstructured.NestedSlice(u.Object, "spec", "used")
	_ = unstructured.SetNestedSlice(u.Object, append(l, a), "spec", "used")
	return u
}

// core is the core's object, nil if there is none.
func (e *localEnv) core(res, name string) *unstructured.Unstructured {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	u, _ := e.api.objs["example.com/v1/"+res]["/"+name].(*unstructured.Unstructured)
	return u
}

// settled reports whether the node's version of nothing counts any more.
func (l *localWrites) settled() bool {
	l.lock()
	defer l.mu.Unlock()
	return !slices.ContainsFunc(slices.Collect(maps.Values(l.kept)), (*kept).local)
}

func (e *localEnv) delivered() {
	e.t.Helper()
	waitFor(e.t, 10*time.Second, "the delivery", func() bool {
		return !e.cache.offline() && e.cache.local.settled()
	})
	if _, err := os.Stat(undeliveredFile(e.file())); !errors.Is(err, os.ErrNotExist) {
		e.t.Errorf("%v: %v", undeliveredFile(e.file()), err)
	}
}

// ready has a widget w1 of the node and a gadget g1 written online.
func (e *localEnv) ready() *unstructured.Unstructured {
	e.t.Helper()
	e.api.put(widget("w1", mine))
	w := e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(e.read(200, widgets+"/w1"), "1"))
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g1"))
	return w
}

func (e *localEnv) aside(n int) []SetAside {
	e.t.Helper()
	aside, _ := e.cache.LocalWrites(time.Now())
	if len(aside) != n {
		e.t.Fatalf("set aside: %+v, want %d", aside, n)
	}
	return aside
}

func TestLocalWritesOnline(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	if got := e.core("widgets", "w1"); got.GetResourceVersion() != w.GetResourceVersion() {
		t.Errorf("the client got %s, the core has %s", w.GetResourceVersion(), got.GetResourceVersion())
	}
	e.send(409, e.tok, http.MethodPost, gadgets, gadget("g1"))
	e.tun.set(true) // right after
	if got := e.read(200, widgets+"/w1"); used(got) != "1" || got.GetResourceVersion() != w.GetResourceVersion() {
		t.Errorf("offline: %v", got)
	}
	if v, _, _ := unstructured.NestedInt64(e.read(200, widgets+"/w1").Object, "spec", "big"); v != 1798456044776675533 {
		t.Error("a number was changed: ", v)
	}
}

func TestLocalWritesOffline(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	e.tun.set(true)

	// Two clients read the same version: one is too late.
	w2 := e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
	if rv, _ := parseRV(w2.GetResourceVersion()); rv < localRV || w2.GetUID() != w.GetUID() || w2.GetGeneration() != w.GetGeneration()+1 {
		t.Errorf("%v", w2.Object["metadata"])
	}
	e.send(409, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
	if got := e.send(200, e.tok, http.MethodPut, widgets+"/w1", w2); got.GetResourceVersion() != w2.GetResourceVersion() {
		t.Error("a write of nothing made a version")
	}
	e.send(200, e.tok, http.MethodPatch, widgets+"/w1", jsonObj{"spec": jsonObj{"used": []string{"1", "2", "4"}}}, "Content-Type", "application/merge-patch+json")
	e.send(409, e.tok, http.MethodPatch, widgets+"/w1", jsonObj{"metadata": jsonObj{"resourceVersion": w2.GetResourceVersion()}, "spec": jsonObj{"used": nil}},
		"Content-Type", "application/merge-patch+json")
	w3 := e.send(200, e.tok, http.MethodPatch, widgets+"/w1", []jsonObj{{"op": "add", "path": "/spec/used/-", "value": "5"}}, "Content-Type", "application/json-patch+json")
	e.send(422, e.tok, http.MethodPatch, widgets+"/w1", []jsonObj{{"op": "test", "path": "/spec/used", "value": "5"}}, "Content-Type", "application/json-patch+json")
	if used(w3) != "1245" {
		t.Error(used(w3))
	}

	// A handle: looked for, created, read, deleted by its UID.
	e.read(404, gadgets+"/g2")
	g := e.send(201, e.tok, http.MethodPost, gadgets, gadget("g2"))
	e.send(409, e.tok, http.MethodPost, gadgets, gadget("g2"))
	if got := e.read(200, gadgets+"/g2"); got.GetUID() != g.GetUID() || g.GetUID() == "" || got.GetCreationTimestamp().Time.IsZero() {
		t.Errorf("%v", got)
	}
	wrong := jsonObj{"preconditions": jsonObj{"uid": "x"}}
	e.send(409, e.tok, http.MethodDelete, gadgets+"/g2", wrong)
	e.send(409, e.tok, http.MethodDelete, gadgets+"/g1", wrong)
	e.send(200, e.tok, http.MethodDelete, gadgets+"/g1", metav1.NewPreconditionDeleteOptions(string(e.read(200, gadgets+"/g1").GetUID())))
	e.read(404, gadgets+"/g1")
	e.send(404, e.tok, http.MethodDelete, gadgets+"/g1", nil)
	e.send(404, e.tok, http.MethodPut, gadgets+"/g1", gadget("g1"))

	// All of it is there after a power loss.
	e.restart()
	if got := e.read(200, widgets+"/w1"); got.GetResourceVersion() != w3.GetResourceVersion() {
		t.Error("lost:", got)
	}
	e.read(404, gadgets+"/g1")
	if e.core("gadgets", "g2") != nil || used(e.core("widgets", "w1")) != "1" {
		t.Error("written to the core")
	}

	e.tun.set(false)
	e.read(200, widgets+"/w1") // brings the credentials
	e.delivered()
	if got := e.core("widgets", "w1"); used(got) != used(w3) || got.GetUID() != w.GetUID() {
		t.Errorf("the core has %v", got)
	}
	if e.core("gadgets", "g1") != nil || e.core("gadgets", "g2") == nil {
		t.Error("the gadgets were not delivered")
	}
	// A version from the outage is no good any more; then all is as online.
	e.send(409, e.tok, http.MethodPut, widgets+"/w1", use(w3, "6"))
	now := e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(e.read(200, widgets+"/w1"), "6"))
	if e.core("widgets", "w1").GetResourceVersion() != now.GetResourceVersion() {
		t.Error("not written online")
	}
	e.aside(0)
}

func TestLocalWritesRefused(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	e.api.put(widget("w2", "node:other"))
	e.api.put(widget("w3", mine)) // never read
	other := e.token("kube-system:b")
	e.read(200, widgets+"/w2")
	e.send(200, other, http.MethodGet, widgets+"/w1", nil)
	e.tun.set(true)
	merge := []string{"Content-Type", "application/merge-patch+json"}
	for name, f := range map[string]func(){
		"another node's":   func() { e.send(503, e.tok, http.MethodPut, widgets+"/w2", e.read(200, widgets+"/w2")) },
		"given away":       func() { e.send(503, e.tok, http.MethodPut, widgets+"/w1", widgetAs(w, "node:other")) },
		"never seen":       func() { e.send(503, e.tok, http.MethodPatch, widgets+"/w3", jsonObj{}, merge...) },
		"no such verb":     func() { e.send(503, e.tok, http.MethodDelete, widgets+"/w1", nil) },
		"not accepted yet": func() { e.send(503, other, http.MethodPut, widgets+"/w1", w) },
		"dry run":          func() { e.send(503, e.tok, http.MethodPut, widgets+"/w1?dryRun=All", w) },
		"status":           func() { e.send(503, e.tok, http.MethodPut, widgets+"/w1/status", w) },
		"collection":       func() { e.send(503, e.tok, http.MethodDelete, gadgets, nil) },
		"foreground": func() {
			e.send(503, e.tok, http.MethodDelete, gadgets+"/g1", jsonObj{"propagationPolicy": "Foreground"})
		},
		"no name": func() { e.send(503, e.tok, http.MethodPost, gadgets, gadget("")) },
		"apply": func() {
			e.send(503, e.tok, http.MethodPatch, widgets+"/w1?fieldManager=x", w, "Content-Type", "application/apply-patch+yaml")
		},
		"another name":       func() { e.send(400, e.tok, http.MethodPut, gadgets+"/g1", gadget("g2")) },
		"no version":         func() { e.send(422, e.tok, http.MethodPut, gadgets+"/g1", gadget("g1")) },
		"not known offline":  func() { e.read(503, widgets+"/w9") },
		"no such token":      func() { e.send(503, "nobody", http.MethodPut, widgets+"/w1", w) },
		"another's creation": func() { e.send(503, other, http.MethodGet, gadgets+"/g1", nil) },
	} {
		t.Run(name, func(*testing.T) { f() })
	}
	if got := e.read(200, widgets+"/w1"); got.GetResourceVersion() != w.GetResourceVersion() {
		t.Error("written all the same")
	}
}

// What no preset names is as without localWrites.
func TestLocalWritesOtherVerb(t *testing.T) {
	e := newLocalEnv(t)
	e.ready()
	e.tun.set(true)
	e.send(409, e.tok, http.MethodPost, widgets, widget("w1", mine))
	e.send(503, e.tok, http.MethodPost, widgets, widget("w9", mine))
}

// Objects in a namespace, which a field makes the node's.
func TestLocalWritesNamespaced(t *testing.T) {
	const path = "/apis/example.com/v1/namespaces/ns/things"
	e := newLocalEnv(t)
	thing := func(name, owner string) *unstructured.Unstructured {
		u := custom("Thing", name, jsonObj{"owner": owner})
		u.SetNamespace("ns")
		return u
	}
	e.send(201, e.tok, http.MethodPost, path, thing("t1", mine))
	e.read(404, path+"/t2")
	e.tun.set(true)
	e.send(503, e.tok, http.MethodPost, path, thing("t2", "node:other"))
	e.send(503, e.tok, http.MethodPost, path, thing("t3", mine)) // nobody knows whether it exists
	e.send(400, e.tok, http.MethodPost, "/apis/example.com/v1/namespaces/other/things", thing("t2", mine))
	e.send(201, e.tok, http.MethodPost, path, thing("t2", mine))
	e.send(200, e.tok, http.MethodDelete, path+"/t1", nil)
	e.read(503, "/apis/example.com/v2/namespaces/ns/things/t2") // the node cannot convert
	e.tun.set(false)
	e.read(200, path+"/t2")
	e.delivered()
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	objs := e.api.objs["example.com/v1/things"]
	if objs["ns/t2"] == nil || objs["ns/t1"] != nil {
		t.Errorf("the core has %v", slices.Collect(maps.Keys(objs)))
	}
}

// Writes that would not be kept offline make versions too.
func TestLocalWritesImpersonated(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"), "Impersonate-User", "someone")
	want := e.core("widgets", "w1").GetResourceVersion()
	e.tun.set(true)
	if got := e.read(200, widgets+"/w1"); got.GetResourceVersion() != want {
		t.Errorf("the node has %s, the core %s", got.GetResourceVersion(), want)
	}
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"), "Impersonate-User", "someone")

	// While the node's version waits, theirs does not reach the core.
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(e.read(200, widgets+"/w1"), "4"))
	e.api.denyFor(userA, "update", "example.com/v1/widgets")
	e.tun.set(false)
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(e.core("widgets", "w1"), "5"), "Impersonate-User", "someone")
	if got := e.core("widgets", "w1").GetResourceVersion(); got != want {
		t.Error("written to the core")
	}
}

// An object of the same name appears on the core after it has refused the node's.
func TestLocalWritesRefusedCreate(t *testing.T) {
	var refuse atomic.Bool
	refused := make(chan bool, 1)
	e := newLocalEnv(t, func(c *Config) {
		tr := c.Transport
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && refuse.CompareAndSwap(true, false) {
				rec := httptest.NewRecorder()
				writeStatus(rec, r, apierrors.NewTooManyRequests("later", 1))
				refused <- true
				return rec.Result(), nil
			}
			return tr.RoundTrip(r)
		})
	})
	e.ready()
	e.tun.set(true)
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g2"))
	refuse.Store(true)
	e.tun.set(false)
	<-refused
	other := gadget("g2")
	other.Object["spec"] = map[string]any{"a": "other"}
	other.SetUID("other")
	e.api.put(other)
	e.delivered()
	if a, _, _ := unstructured.NestedString(e.core("gadgets", "g2").Object, "spec", "a"); a != "other" {
		t.Error("overwritten with", a)
	}
	e.aside(1)
}

func widgetAs(w *unstructured.Unstructured, owner string) *unstructured.Unstructured {
	w = w.DeepCopy()
	_ = unstructured.SetNestedField(w.Object, owner, "spec", "owner")
	return w
}

func TestLocalWritesLists(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	names := func(path string) string {
		_, data := e.get(e.tok, path, mediaJSON)
		var l struct{ Items []unstructured.Unstructured }
		if err := json.Unmarshal(data, &l); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, it := range l.Items {
			out = append(out, it.GetName()+used(&it))
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}
	names(widgets)
	names(gadgets)
	e.tun.set(true)
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g2"))
	e.send(200, e.tok, http.MethodDelete, gadgets+"/g1", nil)
	check := func() {
		t.Helper()
		if got := names(widgets); got != "w112" {
			t.Error(got)
		}
		if got := names(gadgets); got != "g2" {
			t.Error(got)
		}
	}
	check()
	if got := names(gadgets + "?fieldSelector=metadata.name%3Dg2"); got != "g2" {
		t.Error(got)
	}
	// So they do online, as long as the core does not have it.
	e.api.denyFor(userA, "update", "example.com/v1/widgets")
	e.api.denyFor(userA, "create", "example.com/v1/gadgets")
	e.api.denyFor(userA, "delete", "example.com/v1/gadgets")
	e.tun.set(false)
	time.Sleep(50 * time.Millisecond)
	check()
	if e.core("gadgets", "g2") != nil {
		t.Error("delivered")
	}
	waitFor(t, 10*time.Second, "what waits", func() bool { _, w := e.cache.LocalWrites(time.Now()); return len(w) == 3 })
	undelivered, _ := e.cache.CountLocalWrites()
	if undelivered["widgets.example.com"] != 1 || undelivered["gadgets.example.com"] != 2 {
		t.Error(undelivered)
	}
	e.aside(0)
}

// The core's object changed while the node did not write.
func TestLocalWritesUnverified(t *testing.T) {
	for _, restart := range []bool{false, true} {
		e := newLocalEnv(t)
		w := e.ready()
		if restart {
			e.stop()
		} else {
			e.tun.set(true)
			waitFor(t, 5*time.Second, "the outage", func() bool {
				e.cache.local.mu.Lock()
				defer e.cache.local.mu.Unlock()
				return e.cache.local.outage
			})
		}
		freed := w.DeepCopy()
		_ = unstructured.SetNestedSlice(freed.Object, nil, "spec", "used")
		e.api.put(freed)
		e.api.remove(gadget("g1")) // nobody's concern
		if restart {
			e.start()
		}
		e.tun.set(false)
		if got := e.read(200, widgets+"/w1"); used(got) != "1" {
			t.Errorf("restart %v: the client sees %v", restart, got)
		}
		e.delivered()
		if got := e.core("widgets", "w1"); used(got) != "1" {
			t.Errorf("restart %v: the core has %v", restart, got)
		}
		e.read(404, gadgets+"/g1")
		e.aside(0)
	}
}

func TestLocalWritesConflicts(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(e *localEnv, w *unstructured.Unstructured)
		why    string
		then   int // the answer to an online get
	}{
		"gone":       {func(e *localEnv, w *unstructured.Unstructured) { e.api.remove(w) }, "gone", 404},
		"given away": {func(e *localEnv, w *unstructured.Unstructured) { e.api.put(widgetAs(w, "node:other")) }, "no longer", 200},
		"another one": {func(e *localEnv, w *unstructured.Unstructured) {
			e.api.remove(w)
			n := widget("w1", mine)
			n.SetUID("new")
			e.api.put(n)
		}, "replaced", 200},
		"refused": {func(e *localEnv, _ *unstructured.Unstructured) {
			e.api.mu.Lock()
			e.api.writeStatus = 422
			e.api.mu.Unlock()
		}, "refused", 200},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLocalEnv(t)
			w := e.ready()
			e.tun.set(true)
			e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
			tc.change(e, w)
			before := e.core("widgets", "w1")
			e.tun.set(false)
			e.delivered()
			if a := e.aside(1)[0]; !strings.Contains(a.Why, tc.why) || a.Name != "w1" || a.IfLost != "restart it" {
				t.Errorf("%+v", a)
			}
			if after := e.core("widgets", "w1"); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("overwritten: %v", after)
			}
			e.read(tc.then, widgets+"/w1")
			e.restart()
			a := e.aside(1)[0]
			if err := errors.Join(e.cache.ClearLocalWrites(a.ID-1), e.cache.ClearLocalWrites(a.ID)); err != nil {
				t.Error(err)
			}
			e.restart()
			e.aside(0)
		})
	}
}

// Each write arrives, but not its answer.
func TestLocalWritesLostAnswers(t *testing.T) {
	var cut func()
	e := newLocalEnv(t, func(c *Config) {
		tr := c.Transport
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := tr.RoundTrip(r)
			if cut != nil && r.Method != http.MethodGet {
				resp.Body.Close()
				cut()
				return nil, errors.New("answer lost")
			}
			return resp, err
		})
	})
	w := e.ready()
	cut = func() { e.tun.down.Store(true) }
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
	w = e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(e.read(200, widgets+"/w1"), "3"))
	g := e.send(201, e.tok, http.MethodPost, gadgets, gadget("g2"))
	for range 2 { // the widget, then the gadget, each with the connection lost
		e.tun.set(false)
		waitFor(t, 5*time.Second, "a delivery", e.tun.down.Load)
	}
	if e.core("gadgets", "g2") == nil || used(e.core("widgets", "w1")) != used(w) {
		t.Fatal("the core has not got them")
	}
	// Written while the node does not know that the core has it.
	_ = unstructured.SetNestedField(g.Object, "c", "spec", "a")
	e.send(200, e.tok, http.MethodPut, gadgets+"/g2", g)
	cut = nil
	e.tun.set(false)
	e.delivered()
	if a, _, _ := unstructured.NestedString(e.core("gadgets", "g2").Object, "spec", "a"); a != "c" {
		t.Error("the core has", a)
	}
	if got := used(e.core("widgets", "w1")); got != used(w) {
		t.Error("the core has", got)
	}
	e.aside(0)
}

// A gadget is deleted and created again offline.
func TestLocalWritesRecreated(t *testing.T) {
	e := newLocalEnv(t)
	e.ready()
	old := e.core("gadgets", "g1").GetUID()
	e.tun.set(true)
	e.send(200, e.tok, http.MethodDelete, gadgets+"/g1", nil)
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g1"))
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g3"))
	e.send(200, e.tok, http.MethodDelete, gadgets+"/g3", nil)
	e.tun.set(false)
	e.delivered()
	if got := e.core("gadgets", "g1"); got == nil || got.GetUID() == old {
		t.Error(got)
	}
	for _, r := range e.api.requests(http.MethodPost, gadgets) {
		if strings.Contains(string(r.body), "g3") {
			t.Error("the core heard of g3")
		}
	}
	e.aside(0)
}

// heldEnv is a localEnv in which the answer to one request can come late.
type heldEnv struct {
	*localEnv
	method        atomic.Value // of the next request to be held
	arrived, goOn chan bool
}

func newHeldEnv(t *testing.T) *heldEnv {
	h := &heldEnv{arrived: make(chan bool), goOn: make(chan bool)}
	h.method.Store("")
	h.localEnv = newLocalEnv(t, func(c *Config) {
		tr := c.Transport
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := tr.RoundTrip(r)
			if h.method.CompareAndSwap(r.Method, "") {
				h.arrived <- true
				<-h.goOn
			}
			return resp, err
		})
	})
	return h
}

// hold sends a request, and returns once the core has done it. answer lets the answer go, and returns its code.
func (h *heldEnv) hold(method, path string, obj any) (answer func() int) {
	body, _ := json.Marshal(obj)
	code := make(chan int)
	h.method.Store(method)
	go func() {
		req, _ := http.NewRequest(method, h.env.local.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+h.tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			code <- 0
			return
		}
		resp.Body.Close()
		code <- resp.StatusCode
	}()
	<-h.arrived
	return func() int { h.goOn <- true; return <-code }
}

// The object is deleted online while another request for it runs.
func TestLocalWritesDeletedMeanwhile(t *testing.T) {
	gone := func(t *testing.T, e *heldEnv, code int) {
		t.Helper()
		e.tun.set(true)
		e.read(code, gadgets+"/g1")
		e.tun.set(false)
		e.delivered()
		e.read(404, gadgets+"/g1")
		e.aside(0)
	}
	t.Run("read since", func(t *testing.T) {
		e := newHeldEnv(t)
		e.ready()
		g := e.core("gadgets", "g1").DeepCopy()
		answer := e.hold(http.MethodDelete, gadgets+"/g1", nil)
		// What an event says of it that was on its way.
		g.SetResourceVersion(g.GetResourceVersion() + "0")
		e.cache.local.event(selector{Group: "example.com", Version: "v1", Resource: "gadgets"}, g, false)
		if c := answer(); c != 200 {
			t.Error(c)
		}
		gone(t, e, 404)
	})
	t.Run("written before", func(t *testing.T) {
		e := newHeldEnv(t)
		e.ready()
		g := e.core("gadgets", "g1").DeepCopy()
		_ = unstructured.SetNestedField(g.Object, "c", "spec", "a")
		answer := e.hold(http.MethodPut, gadgets+"/g1", g)
		e.send(200, e.tok, http.MethodDelete, gadgets+"/g1", nil)
		if c := answer(); c != 200 {
			t.Error(c)
		}
		gone(t, e, 503) // nobody knows
	})
}

// The answer to an online write comes when a later write from the outage was refused by the core.
func TestLocalWritesOvertakenAndSetAside(t *testing.T) {
	e := newHeldEnv(t)
	w := e.ready()
	answer := e.hold(http.MethodPut, widgets+"/w1", use(w, "2"))
	e.tun.down.Store(true) // the connection stays
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
	e.api.mu.Lock()
	e.api.writeStatus = 422
	e.api.mu.Unlock()
	e.tun.set(false)
	e.delivered()
	e.aside(1)
	if c := answer(); c != 409 {
		t.Error("the client got", c)
	}
}

// The answer to an online write comes when the outage has begun.
func TestLocalWritesOvertaken(t *testing.T) {
	for _, tc := range []struct {
		name          string
		written       bool // offline, before the answer
		method, path  string
		code          int
		core, has, no string
	}{
		{"written since", true, http.MethodPut, widgets + "/w1", 409, "widgets/w1", "3", "2"},
		{"not written since", false, http.MethodPut, widgets + "/w1", 409, "widgets/w1", "1", "2"},
		{"created", false, http.MethodPost, gadgets, 201, "gadgets/g9", "b", "changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHeldEnv(t)
			w := e.ready()
			sent := use(w, "2")
			if tc.method == http.MethodPost {
				sent = gadget("g9")
			}
			answer := e.hold(tc.method, tc.path, sent)
			e.tun.down.Store(true) // the connection stays
			if tc.written {
				e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
			}
			if c := answer(); c != tc.code {
				t.Error("the client got", c)
			}
			res, name, _ := strings.Cut(tc.core, "/")
			if res == "gadgets" { // the core changes it in the outage
				g := e.core(res, name).DeepCopy()
				_ = unstructured.SetNestedField(g.Object, "changed", "spec", "a")
				e.api.put(g)
			}
			e.tun.set(false)
			e.delivered()
			spec, _ := json.Marshal(e.core(res, name).Object["spec"])
			if got := string(spec); strings.Contains(got, `"`+tc.no+`"`) || !strings.Contains(got, `"`+tc.has+`"`) {
				t.Error("the core has", got)
			}
			e.aside(0)
		})
	}
}

func TestLocalWritesFileLost(t *testing.T) {
	for name, tc := range map[string]struct {
		lose    func(path string) error
		written bool
	}{
		"missing":              {os.Remove, true},
		"damaged":              {func(p string) error { return os.WriteFile(p, []byte("junk"), 0o600) }, true},
		"cut off":              {func(p string) error { return os.Truncate(p, 5000) }, true},
		"missing, nothing due": {os.Remove, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLocalEnv(t)
			w := e.ready()
			e.tun.set(true)
			if tc.written {
				w = e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
			}
			path := e.file()
			e.stop()
			if err := tc.lose(path); err != nil {
				t.Fatal(err)
			}
			e.start()
			e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
			e.restart()
			if !tc.written {
				e.aside(0)
			} else if a := e.aside(1)[0]; !a.All() {
				t.Errorf("%+v", a)
			}
			e.tun.set(false)
			e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(e.read(200, widgets+"/w1"), "4"))
			e.tun.set(true)
			w = e.read(200, widgets+"/w1")
			if tc.written {
				e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "5"))
				if err := e.cache.ClearLocalWrites(e.aside(1)[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "5"))
		})
	}
}

// olderVersion opens and closes the cache file as versions before localWrites do.
func olderVersion(t *testing.T, path string) {
	db, err := bolt.Open(path, fileMode, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketTokens, bucketIDs, bucketOpen, bucketState, bucketIssued, bucketReports} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

// Whether another version had the cache file in between, with w1 kept and g2 not delivered.
func TestLocalWritesBypassed(t *testing.T) {
	read := func(t *testing.T, path string) []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	damage := func(t *testing.T, path string) { // a page that is not the state's
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.putRecord(bucketTokens, "x", strings.Repeat("y", 100_000)); err != nil {
			t.Fatal(err)
		}
		if err := s.db.Close(); err != nil { // not cleanly
			t.Fatal(err)
		}
		data := read(t, path)
		i := bytes.Index(data, []byte("yyyyyyyy"))
		for at := i &^ 4095; at < i; at++ {
			data[at] = 0xff
		}
		if err := os.WriteFile(path, data, fileMode); err != nil {
			t.Fatal(err)
		}
	}
	movedAside := func(t *testing.T, path string) { // as crash does
		if err := os.Rename(path, path+".damaged"); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		between  func(t *testing.T, path string)
		bypassed bool
	}{
		"stop":  {func(*testing.T, string) {}, false},
		"older": {olderVersion, true},
		"older, then an early stop of this one": {func(t *testing.T, path string) {
			olderVersion(t, path)
			s, err := OpenStore(path)
			if err = errors.Join(err, s.Close()); err != nil {
				t.Fatal(err)
			}
		}, true},
		"lost":                              {func(t *testing.T, path string) { _ = os.Remove(path) }, true},
		"damaged":                           {damage, false},
		"damaged in use":                    {movedAside, false},
		"damaged in use, then an older one": {func(t *testing.T, path string) { movedAside(t, path); olderVersion(t, path) }, true},
		"older, damaged in use":             {func(t *testing.T, path string) { olderVersion(t, path); movedAside(t, path) }, true},
		"older, damaged":                    {func(t *testing.T, path string) { damage(t, path); olderVersion(t, path) }, true},
	} {
		for _, crash := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, crash %t", name, crash), func(t *testing.T) {
				e := newLocalEnv(t)
				w := e.ready()
				e.tun.set(true)
				e.send(201, e.tok, http.MethodPost, gadgets, gadget("g2"))
				path := filepath.Join(e.dir, "cache.db")
				if crash { // the files as they are in use
					cacheFile, localFile := read(t, path), read(t, e.file())
					e.stop()
					if err := errors.Join(os.WriteFile(path, cacheFile, fileMode), os.WriteFile(e.file(), localFile, fileMode)); err != nil {
						t.Fatal(err)
					}
				} else {
					e.stop()
				}
				tc.between(t, path)
				e.start()
				if !tc.bypassed {
					e.aside(0)
					if name == "stop" { // else the cache does not know the client
						e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
					}
					e.tun.set(false)
					e.read(200, widgets+"/w1")
					e.delivered()
					if e.core("gadgets", "g2") == nil {
						t.Error("not delivered")
					}
					return
				}
				e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
				if a := e.aside(1)[0]; a.Name != "g2" {
					t.Errorf("%+v", a)
				}
				e.restart()
				e.aside(1)
			})
		}
	}
}

// A damaged file of long ago says nothing of a cache that is lost later.
func TestLocalWritesOldDamagedFile(t *testing.T) {
	e := newLocalEnv(t)
	e.ready()
	e.tun.set(true)
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g2"))
	path := filepath.Join(e.dir, "cache.db")
	e.stop()
	if err := os.Rename(path, path+".damaged"); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.aside(0)
	e.stop()
	olderVersion(t, path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.aside(1)
}

// A list tells that an object is gone, but not one of a part.
func TestLocalWritesGoneFromList(t *testing.T) {
	e := newLocalEnv(t)
	e.ready()
	e.expect(200, e.tok, widgets+"?labelSelector=no%3Dsuch")
	e.expect(200, e.tok, widgets)
	kept := func() bool {
		e.cache.local.mu.Lock()
		defer e.cache.local.mu.Unlock()
		return e.cache.local.kept[selector{Group: "example.com", Resource: "widgets", Name: "w1"}.keptKey()] != nil
	}
	if !kept() {
		t.Fatal("dropped though it is there")
	}
	e.api.remove(widget("w1", mine))
	e.expect(200, e.tok, widgets)
	if kept() {
		t.Error("kept though a list lacks it")
	}
}

// The writer has lost its right: nobody else's is used in its place.
func TestLocalWritesWriterForbidden(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	other := e.token("kube-system:b")
	w = e.send(200, other, http.MethodPut, widgets+"/w1", use(w, "0"))
	e.tun.set(true)
	w = e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
	e.api.denyFor(userA, "update", "example.com/v1/widgets")
	e.tun.set(false)
	e.send(200, other, http.MethodGet, widgets+"/w1", nil)
	waitFor(t, 5*time.Second, "what waits", func() bool {
		_, waiting := e.cache.LocalWrites(time.Now())
		return len(waiting) == 1 && strings.Contains(waiting[0].Why, "forbidden")
	})
	time.Sleep(100 * time.Millisecond)
	if used(e.core("widgets", "w1")) == used(w) {
		t.Error("delivered with another client's right")
	}
}

// The preset is taken away while something is undelivered.
func TestLocalWritesDisabled(t *testing.T) {
	on := true
	e := newLocalEnv(t, func(c *Config) {
		if !on {
			c.OfflineWrites = offlinewrites.Preset{}
		}
	})
	w := e.ready()
	path := e.file()
	e.tun.set(true)
	w = e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
	on = false
	e.restart()
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
	e.tun.set(false)
	e.read(200, widgets+"/w1")
	e.delivered()
	if got := used(e.core("widgets", "w1")); got != used(w) {
		t.Error("the core has", got)
	}
	e.restart()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || e.cache.local != nil {
		t.Error("the file is still used", err)
	}
}

// Without a preset nothing is opened.
func TestNoLocalWrites(t *testing.T) {
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
	e.api.put(widget("w1", mine))
	w := e.read(200, widgets+"/w1")
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "1"))
	e.tun.set(true)
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", w)
	if _, err := os.Stat(e.file()); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}
}

// Whoever wrote it is gone: another client that may write it delivers it.
func TestLocalWritesOtherWriter(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	e.tun.set(true)
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
	e.restart()
	other := e.token("kube-system:b")
	e.tun.set(false)
	waitFor(t, 5*time.Second, "what waits", func() bool { // the gadget too, though it was not written
		_, waiting := e.cache.LocalWrites(time.Now())
		return len(waiting) == 2
	})
	e.send(200, other, http.MethodGet, widgets+"/w1", nil)
	time.Sleep(50 * time.Millisecond)
	if got := used(e.core("widgets", "w1")); got != "1" {
		t.Error("delivered with", got)
	}
	e.send(503, other, http.MethodPut, widgets+"/w1", w)
	waitFor(t, 10*time.Second, "the delivery", func() bool { return strings.Contains(used(e.core("widgets", "w1")), "2") })
}

// Events and restores of the core's store.
func TestLocalWritesSeen(t *testing.T) {
	e := newLocalEnv(t)
	e.ready()
	var list struct {
		Metadata struct{ ResourceVersion string }
	}
	if err := json.Unmarshal(e.expect(200, e.tok, widgets), &list); err != nil {
		t.Fatal(err)
	}
	e.watch(e.tok, widgets+"?watch=true&resourceVersion="+list.Metadata.ResourceVersion)
	e.waitWatches(1)
	has := func(want string) {
		t.Helper()
		waitFor(t, 5*time.Second, want, func() bool {
			e.cache.local.mu.Lock()
			defer e.cache.local.mu.Unlock()
			k := e.cache.local.kept[selector{Group: "example.com", Resource: "widgets", Name: "w1"}.keptKey()]
			return (k == nil && want == "") || (k != nil && k.Object != nil && used(k.Object) == want)
		})
	}
	e.api.put(use(widget("w1", mine), "7"))
	has("7")
	e.api.remove(widget("w1", mine))
	has("")
	e.api.restore(50)
	e.api.put(use(widget("w1", mine), "8"))
	e.read(200, widgets+"/w1")
	has("8")
	e.api.restore(20)
	e.api.put(use(widget("w1", mine), "9"))
	e.read(200, widgets+"/w1")
	has("9")
}

// The answer to a write does not have the object: the node has no version of it until it reads it.
func TestLocalWritesUnknown(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	table := mediaJSON + ";as=Table;g=meta.k8s.io;v=v1"
	body, _ := json.Marshal(use(w, "2"))
	if resp, data := e.do(http.MethodPut, e.tok, widgets+"/w1", table, bytes.NewReader(body)); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	e.tun.set(true)
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
	e.restart()
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
	e.tun.set(false)
	e.send(200, e.tok, http.MethodGet, widgets+"/w1?resourceVersion=0", nil) // maybe old
	e.tun.set(true)
	e.send(503, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
	e.tun.set(false)
	w = e.read(200, widgets+"/w1")
	e.tun.set(true)
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "3"))
}

// Writes go on while each is delivered.
func TestLocalWritesDuringDelivery(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	for i := range 40 {
		e.tun.set(i%4 == 0)
		name := fmt.Sprintf("n%d", i%3)
		if resp, _ := e.get(e.tok, gadgets+"/"+name, mediaJSON); resp.StatusCode == http.StatusOK {
			e.send(200, e.tok, http.MethodDelete, gadgets+"/"+name, nil)
		} else {
			e.send(201, e.tok, http.MethodPost, gadgets, gadget(name))
		}
		for { // again after 409: it was delivered since it was read
			w = use(e.read(200, widgets+"/w1"), "x")
			body, _ := json.Marshal(w)
			if resp, _ := e.do(http.MethodPut, e.tok, widgets+"/w1", mediaJSON, bytes.NewReader(body)); resp.StatusCode == http.StatusOK {
				break
			}
		}
	}
	e.tun.set(false)
	e.delivered()
	if got := used(e.core("widgets", "w1")); got != used(w) {
		t.Errorf("the core has %s, not %s", got, used(w))
	}
	for i := range 3 {
		name := fmt.Sprintf("n%d", i)
		resp, _ := e.get(e.tok, gadgets+"/"+name, mediaJSON)
		if (resp.StatusCode == http.StatusOK) != (e.core("gadgets", name) != nil) {
			t.Error(name, resp.StatusCode)
		}
	}
	e.aside(0)
}
