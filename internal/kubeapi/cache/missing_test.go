package cache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

const kubeadmConfig = configMaps + "/kubeadm-config"

func TestMissingObjectOffline(t *testing.T) {
	e := newEnv(t)
	a, b := e.token("kube-system:a"), e.token("kube-system:b")
	e.expect(http.StatusNotFound, a, kubeadmConfig)
	e.tun.set(true)
	e.restart()
	_, err := e.clientset(a).CoreV1().ConfigMaps("kube-system").Get(ctx(t), "kubeadm-config", metav1.GetOptions{})
	if !apierrors.IsNotFound(err) || err.Error() != `configmaps "kubeadm-config" not found` {
		t.Fatalf("offline: %v", err)
	}
	e.expect(http.StatusServiceUnavailable, a, configMaps+"/other")
	e.expect(http.StatusServiceUnavailable, a, "/api/v1/namespaces/default/configmaps/kubeadm-config")
	e.expect(http.StatusServiceUnavailable, a, configMaps)
	e.expect(http.StatusServiceUnavailable, b, kubeadmConfig)
}

// The object is created later, and the client learns of it in one way or another.
func TestMissingObjectAppears(t *testing.T) {
	const labelled = configMaps + "?labelSelector=app%3Dx"
	object := configMap("kube-system", "kubeadm-config", nil)
	object.Labels = map[string]string{"app": "x"}
	for name, tc := range map[string]struct {
		learn func(e *env, tok string)
		want  int
	}{
		"get":  {func(e *env, tok string) { e.api.put(object); e.expect(http.StatusOK, tok, kubeadmConfig) }, http.StatusOK},
		"list": {func(e *env, tok string) { e.api.put(object); e.expect(http.StatusOK, tok, labelled) }, http.StatusOK},
		"watch": {func(e *env, tok string) {
			w := e.watch(tok, labelled+"&watch=1")
			e.waitWatches(1)
			e.api.put(object)
			w.next()
		}, http.StatusOK},
		"no longer in the list": {func(e *env, tok string) {
			e.api.put(object)
			e.expect(http.StatusOK, tok, labelled)
			e.api.put(configMap("kube-system", "kubeadm-config", nil))
			e.expect(http.StatusOK, tok, labelled)
		}, http.StatusServiceUnavailable},
		"own create": {func(e *env, tok string) {
			e.api.put(object)
			if resp, body := e.do(http.MethodPost, tok, configMaps, mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("create: %d %s", resp.StatusCode, body)
			}
		}, http.StatusOK},
		"own apply": {func(e *env, tok string) {
			e.api.put(object)
			if resp, body := e.do(http.MethodPatch, tok, kubeadmConfig, mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("apply: %d %s", resp.StatusCode, body)
			}
		}, http.StatusOK},
		"create elsewhere": {func(e *env, tok string) {
			e.api.put(pod("kube-system", "p", "", nil))
			if resp, body := e.do(http.MethodPost, tok, "/api/v1/namespaces/kube-system/pods", mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				e.t.Fatalf("create: %d %s", resp.StatusCode, body)
			}
		}, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tok := e.token("kube-system:a")
			e.expect(http.StatusNotFound, tok, kubeadmConfig)
			tc.learn(e, tok)
			e.tun.set(true)
			e.expect(tc.want, tok, kubeadmConfig)
		})
	}
}

// A client writes an object that none of its lists has, without asking for it before.
func TestWrittenObjectNotInAnOldList(t *testing.T) {
	const path = widgets + "/w1"
	create := func(e *localEnv) { e.send(201, e.tok, http.MethodPost, widgets, widget("w1", mine)) }
	for name, tc := range map[string]struct {
		lists []string
		learn func(e *localEnv)
		want  int
	}{
		"create":              {[]string{widgets}, create, http.StatusOK},
		"create, no list":     {nil, create, http.StatusServiceUnavailable},
		"create, not covered": {[]string{widgets + "?labelSelector=x"}, create, http.StatusServiceUnavailable},
		"create, two lists":   {[]string{widgets, widgets + "?fieldSelector=metadata.name%3Dw1"}, create, http.StatusOK},
		"create, watched another": {[]string{widgets}, func(e *localEnv) {
			e.watch(e.tok, widgets+"?watch=1&labelSelector=x")
			e.waitWatches(1)
			create(e)
		}, http.StatusOK},
		"last finalizer": {[]string{widgets}, func(e *localEnv) {
			w := widget("w1", mine)
			w.SetFinalizers([]string{"example.com/f"})
			w = e.send(201, e.tok, http.MethodPost, widgets, w)
			e.send(200, e.tok, http.MethodDelete, path, nil)
			w = e.core("widgets", "w1")
			w.SetFinalizers(nil)
			e.send(200, e.tok, http.MethodPut, path, w)
		}, http.StatusNotFound},
		"create elsewhere": {[]string{widgets}, func(e *localEnv) { e.api.put(widget("w1", mine)) }, http.StatusNotFound},
		"create and delete": {[]string{widgets}, func(e *localEnv) {
			create(e)
			e.send(200, e.tok, http.MethodDelete, path, nil)
		}, http.StatusNotFound},
		"create, deleted elsewhere": {[]string{widgets}, func(e *localEnv) {
			create(e)
			e.api.remove(widget("w1", mine))
			e.read(200, widgets)
		}, http.StatusNotFound},
		"update": {[]string{widgets}, func(e *localEnv) {
			w := widget("w1", mine)
			w.SetResourceVersion(e.api.put(w).(*unstructured.Unstructured).GetResourceVersion())
			e.send(200, e.tok, http.MethodPut, path, w)
		}, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
			for _, l := range tc.lists {
				e.read(200, l)
			}
			tc.learn(e)
			e.tun.set(true)
			e.restart()
			e.read(tc.want, path)
		})
	}
}

// A client that creates many objects has the last ones, and keeps what it has asked for.
func TestWrittenObjectsAreBounded(t *testing.T) {
	e := newEnv(t)
	sel := func(name string) selector {
		return selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: name}
	}
	start := time.Now()
	store := func(name string, i int, written bool) {
		cm := configMap("ns", name, nil)
		cm.ResourceVersion = strconv.Itoa(i + 1)
		o, err := toStored(cm)
		if err != nil {
			t.Fatal(err)
		}
		m := newMeta(sel(name), cm.GroupVersionKind(), uint64(i+1))
		m.Written = written
		if _, err := e.store.replace(userA, sel(name).key(), m, []storedObject{o}, 0, start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	store("asked", 0, false)
	for i := range maxWritten + 1 {
		store(strconv.Itoa(i), i+1, true)
	}
	for name, want := range map[string]bool{"asked": true, "0": false, "1": true, strconv.Itoa(maxWritten): true} {
		if m, err := e.store.meta(userA, sel(name).key()); err != nil || m.stored() != want {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}
}

// Once the client has asked for what it has written, it is kept like any other get.
func TestWrittenObjectAskedFor(t *testing.T) {
	get := selector{Get: true, Group: "example.com", Version: "v1", Resource: "widgets", Name: "w1"}
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
	written := func(want bool) {
		t.Helper()
		if m, err := e.store.meta(userA, get.key()); err != nil || !m.stored() || m.Written != want {
			t.Fatalf("%+v %v", m, err)
		}
	}
	e.read(200, widgets)
	e.send(201, e.tok, http.MethodPost, widgets, widget("w1", mine))
	written(true)
	e.read(200, widgets+"/w1")
	written(false)
	e.api.remove(widget("w1", mine))
	e.read(200, widgets)
	e.send(201, e.tok, http.MethodPost, widgets, widget("w1", mine))
	written(false)
}

// Lists of other namespaces say nothing of an object, and a dry run creates none.
func TestCreatedObjectInANamespace(t *testing.T) {
	const own = configMaps + "/own"
	for name, tc := range map[string]struct {
		list, query string
		want        int
	}{
		"all namespaces": {"/api/v1/configmaps", "", http.StatusOK},
		"the same one":   {configMaps, "", http.StatusOK},
		"another":        {"/api/v1/namespaces/default/configmaps", "", http.StatusServiceUnavailable},
		"only a dry run": {configMaps, "?dryRun=All", http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, knowsOffline)
			tok := e.token("kube-system:a")
			e.expect(http.StatusOK, tok, tc.list)
			e.api.put(configMap("kube-system", "own", nil)) // the fake one creates nothing itself
			if resp, body := e.do(http.MethodPost, tok, configMaps+tc.query, mediaJSON, strings.NewReader("{}")); resp.StatusCode != http.StatusOK {
				t.Fatalf("create: %d %s", resp.StatusCode, body)
			}
			e.tun.set(true)
			e.expect(tc.want, tok, own)
		})
	}
}

// The answer to a write may have only the object's metadata.
func TestWrittenMetadataIsNotStored(t *testing.T) {
	e := newEnv(t, knowsOffline)
	tok := e.token("kube-system:a")
	e.expect(http.StatusOK, tok, configMaps)
	r := httptest.NewRequest(http.MethodPatch, configMaps+"/own", nil)
	r = r.WithContext(context.WithValue(r.Context(), clientKey{}, &client{id: userA}))
	body := `{"kind":"PartialObjectMetadata","apiVersion":"meta.k8s.io/v1","metadata":{"name":"own","namespace":"kube-system","resourceVersion":"900"}}`
	if err := e.cache.noteWritten(&http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(strings.NewReader(body))}); err != nil {
		t.Fatal(err)
	}
	get := selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "kube-system", Name: "own"}
	if m, err := e.store.meta(userA, get.key()); err != nil || m.stored() {
		t.Errorf("%+v %v", m, err)
	}
}

// A watched list gets the object by itself: no copy of its own is stored.
func TestCreatedObjectInAWatchedList(t *testing.T) {
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
	w := e.watch(e.tok, widgets+"?watch=1")
	e.waitWatches(1)
	e.send(201, e.tok, http.MethodPost, widgets, widget("w1", mine))
	w.next()
	get := selector{Get: true, Group: "example.com", Version: "v1", Resource: "widgets", Name: "w1"}
	if m, err := e.store.meta(userA, get.key()); err != nil || m.stored() {
		t.Errorf("%+v %v", m, err)
	}
	e.tun.set(true)
	e.read(200, widgets+"/w1")
}

// The object is in a list that the client does not watch, and is deleted.
func TestDeletedObjectInAnOldList(t *testing.T) {
	const path = widgets + "/w1"
	for name, tc := range map[string]struct {
		learn func(e *localEnv)
		want  int
	}{
		"not told": {func(e *localEnv) { e.api.remove(widget("w1", mine)) }, http.StatusOK},
		"get":      {func(e *localEnv) { e.api.remove(widget("w1", mine)); e.read(404, path) }, http.StatusNotFound},
		"get from an older state": {func(e *localEnv) {
			e.api.remove(widget("w1", mine))
			e.read(404, path+"?resourceVersion=0")
		}, http.StatusOK},
		"again, later": {func(e *localEnv) {
			e.api.remove(widget("w1", mine))
			e.read(404, path)
			e.api.put(widget("w1", mine))
			e.read(200, widgets+"?labelSelector=!x")
			e.api.remove(widget("w1", mine))
			e.read(404, path)
		}, http.StatusNotFound},
		"created again": {func(e *localEnv) {
			e.api.remove(widget("w1", mine))
			e.read(404, path)
			e.api.put(widget("w1", mine))
			e.read(200, widgets)
		}, http.StatusOK},
		"own delete": {func(e *localEnv) { e.send(200, e.tok, http.MethodDelete, path, nil) }, http.StatusNotFound},
		"own delete, gone before": {func(e *localEnv) {
			e.api.remove(widget("w1", mine))
			e.send(404, e.tok, http.MethodDelete, path, nil)
		}, http.StatusNotFound},
		"get from a lagging server": {func(e *localEnv) {
			e.api.remove(widget("w1", mine))
			e.read(404, path)
			old := widget("w1", mine)
			old.SetResourceVersion("1")
			if !e.cache.outdatedGet(userA, selector{Get: true, Group: "example.com", Version: "v1", Resource: "widgets", Name: "w1"}, old) {
				e.t.Error("it is stored")
			}
		}, http.StatusNotFound},
		"own delete after a get": {func(e *localEnv) {
			e.read(200, path)
			e.send(200, e.tok, http.MethodDelete, path, nil)
		}, http.StatusNotFound},
		"own delete, not done": {func(e *localEnv) {
			e.send(200, e.tok, http.MethodDelete, path, jsonObj{"dryRun": []string{"All"}})
		}, http.StatusOK},
		"offline list": {func(e *localEnv) {
			e.api.remove(widget("w1", mine))
			e.read(404, path)
			e.tun.set(true)
			e.read(200, widgets+"?labelSelector=!x") // stored apart
			e.tun.set(false)
		}, http.StatusNotFound},
		"own delete, without the right to get": {func(e *localEnv) {
			e.api.denyFor(userA, "get", "example.com/v1/widgets")
			e.send(200, e.tok, http.MethodDelete, path, nil)
		}, http.StatusNotFound},
		"own delete of some others": {func(e *localEnv) {
			e.read(200, path)
			e.send(200, e.tok, http.MethodDelete, widgets+ofA, nil)
		}, http.StatusOK},
		"own delete of all": {func(e *localEnv) {
			e.read(200, path)
			e.send(200, e.tok, http.MethodDelete, widgets, nil)
		}, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
			e.api.put(widget("w1", mine))
			e.read(200, widgets)
			tc.learn(e)
			e.tun.set(true)
			e.restart()
			e.read(tc.want, path)
		})
	}
}

// An object that the client has deleted offline is in its list from before. It is gone in the next outage too.
func TestDeliveredDeleteInAnOldList(t *testing.T) {
	e := newLocalEnv(t)
	e.ready()
	e.read(200, gadgets)
	e.tun.set(true)
	e.send(200, e.tok, http.MethodDelete, gadgets+"/g1", nil)
	e.tun.set(false)
	e.delivered()
	e.tun.set(true)
	e.read(404, gadgets+"/g1")
	e.send(201, e.tok, http.MethodPost, gadgets, gadget("g1"))
	e.tun.set(false)
	e.delivered()
	sel := selector{Get: true, Group: "example.com", Version: "v1", Resource: "gadgets", Name: "g1"}
	if m, err := e.cache.cfg.Store.meta(userA, sel.key()); err != nil || m.Missing {
		t.Errorf("created again: %+v %v", m, err)
	}
}

// A delete that has only begun says that the object exists, whatever a get was told before.
func TestDeleteBegunAfterMissing(t *testing.T) {
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
	e.read(404, widgets+"/w1")
	w := widget("w1", mine)
	w.SetFinalizers([]string{"example.com/f"})
	e.api.put(w)
	e.send(200, e.tok, http.MethodDelete, widgets+"/w1", nil)
	e.tun.set(true)
	e.read(503, widgets+"/w1")
}

// An object of the node that was replaced on the core is there for a client that has the old one in a list.
func TestReplacedObjectIsNotMissing(t *testing.T) {
	e := newLocalEnv(t)
	w := e.ready()
	b := e.token("kube-system:b")
	e.send(200, b, http.MethodGet, widgets, nil)
	e.tun.set(true)
	e.send(200, e.tok, http.MethodPut, widgets+"/w1", use(w, "2"))
	e.api.remove(w)
	other := widget("w1", mine)
	other.SetUID("another")
	e.api.put(other)
	e.tun.set(false)
	e.delivered()
	e.tun.set(true)
	e.send(200, b, http.MethodGet, widgets+"/w1", nil)
}

// A mark of a get stays while its client is there, one of a delete only as long as a stored list has the object.
func TestPruneOfMarks(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites, c.Retention, c.Now = offlinewrites.Preset{}, 10*time.Hour, clk.Now })
	tok := jwt(map[string]any{"sub": userA})
	e.accept(tok, userA)
	for _, n := range []string{"got", "deleted"} {
		e.api.put(widget(n, mine))
	}
	e.send(200, tok, http.MethodGet, widgets, nil)
	e.api.remove(widget("got", mine))
	e.send(404, tok, http.MethodGet, widgets+"/got", nil)
	e.send(200, tok, http.MethodDelete, widgets+"/deleted", nil)
	for range 3 {
		e.passOnline(clk, 11*time.Hour)
		e.cache.prune(e.cache.ctx)
	}
	e.tun.set(true)
	e.send(404, tok, http.MethodGet, widgets+"/got", nil)
	e.send(503, tok, http.MethodGet, widgets+"/deleted", nil)
}

// Only what a delete of some has deleted is dropped, by its answer or by its selector.
func TestDeleteOfSomeKeepsOtherGets(t *testing.T) {
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
	e.api.put(widget("w1", mine))
	e.api.put(labelled("w2"))
	e.read(200, widgets+"/w1")
	e.read(200, widgets+"/w2")
	e.send(200, e.tok, http.MethodDelete, widgets+ofA, nil)
	e.tun.set(true)
	e.read(200, widgets+"/w1")
	e.read(503, widgets+"/w2")
}

func TestDeletion(t *testing.T) {
	now, zero, some := metav1.Now(), int64(0), int64(30)
	of := func(grace *int64, finalizers ...string) runtime.Object {
		p := pod("default", "p", "", nil)
		p.UID, p.DeletionGracePeriodSeconds, p.Finalizers = "u", grace, finalizers
		if grace != nil {
			p.DeletionTimestamp = &now
		}
		return p
	}
	for name, tc := range map[string]struct {
		answer runtime.Object
		uid    types.UID
		gone   bool
	}{
		"status":     {&metav1.Status{Details: &metav1.StatusDetails{UID: "u"}}, "u", true},
		"no answer":  {nil, "", true},
		"object":     {of(nil), "u", true},
		"begun":      {of(&some), "u", false},
		"at once":    {of(&zero), "u", true},
		"finalizers": {of(&zero, "f"), "u", false},
	} {
		if uid, gone := deletion(tc.answer); uid != tc.uid || gone != tc.gone {
			t.Errorf("%s: %q %v", name, uid, gone)
		}
	}
}

// The get that is stored is of a later object than the one that is gone.
func TestGoneIsNotALaterObject(t *testing.T) {
	e := newEnv(t)
	get := selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: "x"}
	at := func(uid, rv string) *corev1.ConfigMap {
		cm := configMap("ns", "x", nil)
		cm.UID, cm.ResourceVersion = types.UID(uid), rv
		return cm
	}
	l, err := newList(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, []runtime.Object{at("a", "10")}, "12")
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(e.cache.storeRead(userA, selector{Version: "v1", Resource: "configmaps"}, l, 0),
		e.cache.storeRead(userA, get, at("b", "20"), 0))
	if err != nil {
		t.Fatal(err)
	}
	if done, err := e.cache.noteGone(userA, get, "a", true); done || err != nil {
		t.Error(done, err)
	}
	if obj, err := e.cache.storedObject(userA, get); err != nil || obj.(*corev1.ConfigMap).UID != "b" {
		t.Error(obj, err)
	}
}

// The apiserver keeps an object with finalizers, and says so.
func TestDeleteOnlyBegun(t *testing.T) {
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
	w := widget("w1", mine)
	w.SetFinalizers([]string{"example.com/f"})
	e.api.put(w)
	e.read(200, widgets)
	e.send(200, e.tok, http.MethodDelete, widgets+"/w1", nil)
	e.tun.set(true)
	if e.read(200, widgets+"/w1").GetDeletionTimestamp() == nil {
		t.Error("the object is from before the delete")
	}
}

// A delete that changes nothing takes nothing off, be its options in the query or in the body.
func TestDryRunDeleteKeepsGets(t *testing.T) {
	e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
	e.api.put(widget("w1", mine))
	e.read(200, widgets+"/w1")
	for _, options := range []jsonObj{{"dryRun": []string{"All"}},
		{"apiVersion": "v1", "kind": "DeleteOptions", "dryRun": []string{"All"}},
		{"apiVersion": "example.com/v1", "kind": "DeleteOptions", "dryRun": []string{"All"}}} {
		e.send(200, e.tok, http.MethodDelete, widgets+"/w1", options)
		e.send(200, e.tok, http.MethodDelete, widgets, options)
		e.tun.set(true)
		e.read(200, widgets+"/w1")
		e.tun.set(false)
	}
}

// Without a list, a get of what the client has deleted cannot be answered, nor after a delete of all.
func TestDeletedObjectOnlyGot(t *testing.T) {
	for _, deleted := range []string{widgets + "/w1", widgets} {
		e := newLocalEnv(t, func(c *Config) { c.OfflineWrites = offlinewrites.Preset{} })
		e.api.put(widget("w1", mine))
		e.read(200, widgets+"/w1")
		e.send(200, e.tok, http.MethodDelete, deleted, nil)
		if n := len(e.api.requests(http.MethodGet, widgets)); n != 1 { // the delete's answer is enough
			t.Errorf("%s: %d reads", deleted, n)
		}
		e.tun.set(true)
		e.read(503, widgets+"/w1")
	}
}

// What is stored while a get is under way may be later than its 404, and the apiserver may go back.
func TestMarkIsNotBelievedOfLater(t *testing.T) {
	e := newEnv(t)
	get := selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: "x"}
	list := selector{Version: "v1", Resource: "configmaps", Namespace: "ns"}
	store := func(rv string, base uint64) {
		t.Helper()
		cm := configMap("ns", "x", nil)
		cm.ResourceVersion = "10"
		l, err := newList(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, []runtime.Object{cm}, rv)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.cache.storeRead(userA, list, l, base); err != nil {
			t.Fatal(err)
		}
	}
	mark := func(since uint64) {
		t.Helper()
		if err := e.store.markMissing(userA, get, since, false, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	found := func(want bool) {
		t.Helper()
		if _, err := e.cache.storedObject(userA, get); (err == nil) != want || (!want && !apierrors.IsNotFound(err)) {
			t.Errorf("%v, want it found: %v", err, want)
		}
	}
	store("12", 0)
	mark(9)
	found(true)
	if since, _, err := e.store.storedCopy(userA, get); err != nil || since != 12 {
		t.Errorf("newest copy: %d %v", since, err)
	}
	mark(12)
	found(false)
	mark(9) // of an earlier get
	found(false)
	store("13", 0)
	if err := e.store.markMissing(userA, get, 13, true, time.Now()); err != nil { // by a delete
		t.Fatal(err)
	}
	mark(9)
	if m, err := e.store.meta(userA, get.key()); err != nil || m.Since != 13 || m.Deleted {
		t.Errorf("%+v %v", m, err)
	}
	store("11", 13) // the apiserver went back to where the object was
	found(true)
	mark(11)
	status := get
	status.Subresource = "status"
	cm := configMap("ns", "x", nil)
	cm.ResourceVersion = "13"
	if err := e.cache.storeRead(userA, status, cm, 0); err != nil { // created again
		t.Fatal(err)
	}
	found(true)
}

// Many own deletes do not push out what the client asks for when it starts.
func TestMarksOfDeletedAreApart(t *testing.T) {
	s := openTestStore(t)
	name := func(n string) selector {
		return selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: n}
	}
	start := time.Now()
	if err := s.markMissing("id", name("asked"), 1, false, start); err != nil {
		t.Fatal(err)
	}
	for i := range maxGone + 1 {
		if err := s.markMissing("id", name(strconv.Itoa(i)), 1, true, start.Add(time.Duration(i+1)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for n, want := range map[string]bool{"asked": true, "0": false, "1": true} {
		if m, err := s.meta("id", name(n).key()); err != nil || m.Missing != want {
			t.Errorf("%s: %+v %v", n, m, err)
		}
	}
}

// A get that may be answered from an older state does not tell that there is no object.
func TestMissingInAnOlderState(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.expect(http.StatusNotFound, tok, kubeadmConfig+"?resourceVersion=0")
	e.tun.set(true)
	e.expect(http.StatusServiceUnavailable, tok, kubeadmConfig)
	e.tun.set(false)
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
	e.expect(http.StatusNotFound, tok, kubeadmConfig+"?resourceVersion=0")
	e.tun.set(true)
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
}

func TestMissing(t *testing.T) {
	get := selector{Get: true, Group: "g", Version: "v1", Resource: "things", Namespace: "ns", Name: "one"}
	things := schema.GroupResource{Group: "g", Resource: "things"}
	status := get
	status.Subresource = "status"
	list := selector{Group: "g", Version: "v1", Resource: "things"}
	for name, tc := range map[string]struct {
		sel  selector
		err  error
		want bool
	}{
		"object":           {get, apierrors.NewNotFound(things, "one"), true},
		"another object":   {get, apierrors.NewNotFound(things, "two"), false},
		"another resource": {get, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "one"), false},
		"unknown resource": {get, apierrors.NewGenericServerResponse(http.StatusNotFound, "get", things, "", "", 0, false), false},
		"unknown path":     {get, apierrors.NewGenericServerResponse(http.StatusNotFound, "get", schema.GroupResource{}, "", "404 page not found", 0, true), false},
		"no status path":   {status, apierrors.NewNotFound(things, "one"), false},
		"list":             {list, apierrors.NewNotFound(things, ""), false},
		"forbidden":        {get, apierrors.NewForbidden(things, "one", errors.New("no")), false},
		"offline":          {get, errOffline{errors.New("tunnel down")}, false},
	} {
		if got := missing(tc.sel, tc.err); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestMissingIsBounded(t *testing.T) {
	s := openTestStore(t)
	name := func(i int) selector {
		return selector{Get: true, Version: "v1", Resource: "configmaps", Namespace: "ns", Name: strconv.Itoa(i)}
	}
	start := time.Now()
	for i := range maxMissing + 2 {
		if err := s.markMissing("id", name(i), 0, false, start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if i == maxMissing-1 { // the first is used again
			if err := s.touch("id", name(0).key(), start.Add(time.Hour), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ms, err := s.metas("id"); err != nil || len(ms) != maxMissing {
		t.Fatalf("%d marks, %v", len(ms), err)
	}
	for i, want := range map[int]bool{0: true, 1: false, 2: false, 3: true, maxMissing + 1: true} {
		if m, err := s.meta("id", name(i).key()); err != nil || m.Missing != want {
			t.Errorf("%d: %+v %v", i, m, err)
		}
	}
}

// calico-node asks only when it starts, which may be long before the next reboot.
func TestPruneAsksForTheMissingAgain(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, func(c *Config) { c.Retention, c.Now = 10*time.Hour, clk.Now })
	tok := jwt(map[string]any{"sub": userA})
	e.accept(tok, userA)
	gone := jwt(map[string]any{"sub": "system:serviceaccount:kube-system:gone"})
	e.accept(gone, "system:serviceaccount:kube-system:gone")
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
	e.expect(http.StatusNotFound, tok, configMaps+"/created")
	e.expect(http.StatusNotFound, gone, kubeadmConfig)
	e.restart()
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/default/pods") // the client is still there
	e.api.put(configMap("kube-system", "created", nil))
	for range 3 {
		e.passOnline(clk, 11*time.Hour)
		e.cache.prune(e.cache.ctx)
	}
	e.tun.set(true)
	e.expect(http.StatusNotFound, tok, kubeadmConfig)
	e.expect(http.StatusServiceUnavailable, gone, kubeadmConfig)
	e.expect(http.StatusOK, tok, configMaps+"/created")
}
