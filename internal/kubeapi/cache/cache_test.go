package cache

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	toolscache "k8s.io/client-go/tools/cache"
	clocktesting "k8s.io/utils/clock/testing"
)

const (
	acceptMetaList = "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1"
)

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestListJSONAndProtobufOnlineAndOffline(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", map[string]string{"k": "v"}))
	e.api.put(configMap("kube-system", "two", nil))
	cs := e.clientset(tok)

	check := func(phase string) {
		l, err := cs.CoreV1().ConfigMaps("kube-system").List(ctx(t), metav1.ListOptions{})
		if err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		if len(l.Items) != 2 || l.Items[0].Name != "one" || l.Items[0].Data["k"] != "v" {
			t.Fatalf("%s: protobuf list = %+v", phase, l.Items)
		}
		resp, body := e.get(tok, "/api/v1/namespaces/kube-system/configmaps", storageAccept)
		if ct := resp.Header.Get("Content-Type"); ct != mediaProto {
			t.Fatalf("%s: content type %q", phase, ct)
		}
		if !bytes.HasPrefix(body, protoMagic) {
			t.Fatalf("%s: not protobuf", phase)
		}
		resp, body = e.get(tok, "/api/v1/namespaces/kube-system/configmaps", mediaJSON)
		var jl corev1.ConfigMapList
		if err := json.Unmarshal(body, &jl); err != nil || resp.Header.Get("Content-Type") != mediaJSON {
			t.Fatalf("%s: JSON list: %v %q", phase, err, resp.Header.Get("Content-Type"))
		}
		if jl.Kind != "ConfigMapList" || len(jl.Items) != 2 || jl.Items[1].Name != "two" {
			t.Fatalf("%s: JSON list = %+v", phase, jl)
		}
		cm, err := cs.CoreV1().ConfigMaps("kube-system").Get(ctx(t), "one", metav1.GetOptions{})
		if err != nil || cm.Data["k"] != "v" {
			t.Fatalf("%s: get: %v %+v", phase, err, cm)
		}
	}
	check("online")
	e.tun.set(true)
	check("offline")
}

func TestEndpointSlicesProtobufFromCache(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:kube-proxy-edge")
	port := int32(53)
	e.api.put(&discoveryv1.EndpointSlice{
		TypeMeta:    metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSlice"},
		ObjectMeta:  metav1.ObjectMeta{Namespace: "kube-system", Name: "dns-abc"},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}}},
		Ports:       []discoveryv1.EndpointPort{{Port: &port}},
	})
	cs := e.clientset(tok)
	for _, phase := range []string{"online", "offline"} {
		l, err := cs.DiscoveryV1().EndpointSlices("").List(ctx(t), metav1.ListOptions{})
		if err != nil || len(l.Items) != 1 || l.Items[0].Endpoints[0].Addresses[0] != "10.0.0.1" {
			t.Fatalf("%s: %v %+v", phase, err, l)
		}
		e.tun.set(true)
	}
	if got := e.api.requests(http.MethodGet, "/apis/discovery.k8s.io/v1/endpointslices"); got[0].accept != storageAccept {
		t.Fatalf("upstream Accept %q", got[0].accept)
	}
}

func TestCustomResourceJSON(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:calico-node-edge")
	pool := unstructuredObj("crd.projectcalico.org/v1", "IPPool", "", "site-a")
	pool.Object["spec"] = map[string]any{"cidr": "10.1.0.0/16"}
	e.api.put(pool)
	for _, phase := range []string{"online", "offline"} {
		resp, body := e.get(tok, "/apis/crd.projectcalico.org/v1/ippools", storageAccept)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != mediaJSON {
			t.Fatalf("%s: %d %q %s", phase, resp.StatusCode, resp.Header.Get("Content-Type"), body)
		}
		var l struct {
			Kind  string
			Items []struct {
				Spec struct{ CIDR string }
			}
		}
		if err := json.Unmarshal(body, &l); err != nil || l.Kind != "IPPoolList" || len(l.Items) != 1 || l.Items[0].Spec.CIDR != "10.1.0.0/16" {
			t.Fatalf("%s: %v %s", phase, err, body)
		}
		// The apiserver refuses protobuf-only requests for custom resources.
		want := map[string]int{"online": http.StatusNotAcceptable, "offline": http.StatusServiceUnavailable}[phase]
		if resp, _ := e.get(tok, "/apis/crd.projectcalico.org/v1/ippools", mediaProto); resp.StatusCode != want {
			t.Fatalf("%s: protobuf-only Accept got %d", phase, resp.StatusCode)
		}
		e.tun.set(true)
	}
}

func TestPartialObjectMetadata(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(pod("default", "p1", "edge-0001", map[string]string{"app": "x"}))
	e.api.put(pod("default", "p2", "edge-0002", nil))
	full, _ := e.get(tok, "/api/v1/namespaces/default/pods", mediaJSON)
	if full.StatusCode != http.StatusOK {
		t.Fatal(full.Status)
	}
	for _, phase := range []string{"online", "offline"} {
		resp, body := e.get(tok, "/api/v1/namespaces/default/pods", acceptMetaList)
		var l metav1.PartialObjectMetadataList
		if err := json.Unmarshal(body, &l); err != nil {
			t.Fatal(err)
		}
		if l.Kind != "PartialObjectMetadataList" || len(l.Items) != 2 || l.Items[0].Name != "p1" || l.Items[0].Labels["app"] != "x" {
			t.Fatalf("%s: %s", phase, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != mediaJSON {
			t.Fatalf("%s: content type %q", phase, ct)
		}
		if l.Items[0].Kind != "PartialObjectMetadata" {
			t.Fatalf("%s: the items have no kind: %s", phase, body)
		}
		resp, body = e.get(tok, "/api/v1/namespaces/default/pods",
			mediaProto+";as=PartialObjectMetadataList;g=meta.k8s.io;v=v1")
		obj, err := decode(body)
		if err != nil {
			t.Fatal(err)
		}
		if pl, ok := obj.(*metav1.PartialObjectMetadataList); !ok || len(pl.Items) != 2 {
			t.Fatalf("%s: protobuf metadata list %T %v", phase, obj, resp.Header)
		}
		e.tun.set(true)
	}
	e.tun.set(false)
	_, body := e.get(tok, "/api/v1/namespaces/default/pods/p1", "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1")
	var p metav1.PartialObjectMetadata
	if err := json.Unmarshal(body, &p); err != nil || p.Kind != "PartialObjectMetadata" || p.Name != "p1" {
		t.Fatalf("metadata get: %v %s", err, body)
	}
	// A Table is not the cache's: online it passes through.
	resp, body := e.get(tok, "/api/v1/namespaces/default/pods", "application/json;as=Table;v=v1;g=meta.k8s.io")
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"Table"`)) {
		t.Fatalf("table: %d %s", resp.StatusCode, body)
	}
}

// TestItemsOfLists: as from the apiserver, those of built-in types do not repeat their kind.
func TestItemsOfLists(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "a", nil))
	for _, phase := range []string{"online", "offline"} {
		_, body := e.get(tok, configMaps, mediaJSON)
		var l corev1.ConfigMapList
		if err := json.Unmarshal(body, &l); err != nil || l.Kind != "ConfigMapList" || len(l.Items) != 1 || l.Items[0].Kind != "" {
			t.Fatalf("%s: %v %s", phase, err, body)
		}
		// Alone it has one.
		if _, body = e.get(tok, configMaps+"/a", mediaJSON); !bytes.Contains(body, []byte(`"kind":"ConfigMap"`)) {
			t.Fatalf("%s: %s", phase, body)
		}
		e.tun.set(true)
	}
}

// TestStatusOffline answers the path of a status from a stored list only for kinds that have one.
func TestStatusOffline(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "a", nil))
	e.api.put(pod("kube-system", "p", "edge-0001", nil))
	e.expect(http.StatusOK, tok, configMaps)
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/kube-system/pods")
	e.tun.set(true)
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/kube-system/pods/p/status")
	e.expect(http.StatusServiceUnavailable, tok, configMaps+"/a/status")
}

// TestStatusOfACustomResourceOffline: an older list without the object does not make it a 404.
func TestStatusOfACustomResourceOffline(t *testing.T) {
	const pools = "/apis/crd.projectcalico.org/v1/ippools"
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.expect(http.StatusOK, tok, pools)
	x := unstructuredObj("crd.projectcalico.org/v1", "IPPool", "", "x")
	x.SetLabels(map[string]string{"l": "1"})
	e.api.put(x)
	e.expect(http.StatusOK, tok, pools+"?labelSelector=l%3D1")
	e.tun.set(true)
	e.expect(http.StatusOK, tok, pools+"/x")
	e.expect(http.StatusServiceUnavailable, tok, pools+"/x/status")
}

func TestTableOfflineIs503(t *testing.T) {
	e := newEnv(t)
	tok := e.token("default:kubectl")
	e.api.put(pod("default", "p1", "edge-0001", nil))
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/default/pods")
	e.tun.set(true)
	resp, _ := e.get(tok, "/api/v1/namespaces/default/pods", "application/json;as=Table;v=v1;g=meta.k8s.io,application/json")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("table offline: %d %v", resp.StatusCode, resp.Header)
	}
	resp, body := e.get(tok, "/api/v1/namespaces/default/pods", mediaJSON)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"p1"`)) {
		t.Fatalf("json offline: %d %s", resp.StatusCode, body)
	}
	// Unsupported field selectors and non-resource paths pass through too.
	for _, p := range []string{"/api/v1/pods?fieldSelector=status.phase%3DRunning", "/version", "/api/v1/namespaces/default/pods/p1/log"} {
		e.expect(http.StatusServiceUnavailable, tok, p)
	}
}

func TestIdentitiesNeverShare(t *testing.T) {
	e := newEnv(t)
	a, b := e.token("kube-system:a"), e.token("kube-system:b")
	e.api.denyFor("system:serviceaccount:kube-system:b", "list", "/v1/configmaps")
	e.api.denyFor("system:serviceaccount:kube-system:b", "watch", "/v1/configmaps")
	e.api.put(configMap("kube-system", "secret-ish", nil))
	path := configMaps
	e.expect(http.StatusOK, a, path)
	resp, _ := e.get(b, path, mediaJSON)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("B online: %d", resp.StatusCode)
	}
	if w := e.watch(b, path+"?watch=1"); w.resp.StatusCode != http.StatusForbidden {
		t.Fatalf("B watch: %d", w.resp.StatusCode)
	}
	if m, _ := e.store.metas("system:serviceaccount:kube-system:b"); len(m) != 0 {
		t.Fatalf("cached for B: %+v", m)
	}
	e.tun.set(true)
	resp, body := e.get(b, path, mediaJSON)
	if resp.StatusCode != http.StatusServiceUnavailable || bytes.Contains(body, []byte("secret-ish")) {
		t.Fatalf("B offline: %d %s", resp.StatusCode, body)
	}
	// A token claiming A's identity, never accepted upstream, gets nothing.
	forged := jwt(map[string]any{"sub": "system:serviceaccount:kube-system:a", "exp": time.Now().Add(time.Hour).Unix()})
	e.expect(http.StatusServiceUnavailable, forged, path)
	e.expect(http.StatusOK, a, path)
	// A rotated token of A, accepted online once, shares A's entries offline.
	e.tun.set(false)
	a2 := e.token("kube-system:a")
	e.expect(http.StatusOK, a2, "/api/v1/namespaces/kube-system/configmaps/secret-ish")
	e.tun.set(true)
	e.expect(http.StatusOK, a2, path)
}

func TestRotatedTokenWatchesWithoutRelist(t *testing.T) {
	e := newEnv(t)
	path := configMaps
	e.api.put(configMap("kube-system", "one", nil))
	e.watch(e.token("kube-system:a"), path+"?watch=1").next()
	// Another token of the same ServiceAccount.
	tok := jwt(map[string]any{"sub": "system:serviceaccount:kube-system:a", "jti": "2"})
	e.accept(tok, userA)
	e.watch(tok, path+"?watch=1").next()
	full := 0
	for _, r := range e.api.requests(http.MethodGet, path) {
		if r.query == "" {
			full++
		}
	}
	if full != 1 {
		t.Fatalf("%d full lists", full)
	}
}

func TestRestartWhileOffline(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	path := configMaps
	e.expect(http.StatusOK, tok, path)
	w := e.watch(tok, path+"?watch=1&resourceVersion=0")
	w.next()
	e.tun.set(true)
	e.restart()
	resp, body := e.get(tok, path, mediaJSON)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"one"`)) {
		t.Fatalf("after restart: %d %s", resp.StatusCode, body)
	}
	w = e.watch(tok, path+"?watch=1")
	if ev := w.next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != "one" {
		t.Fatalf("watch after restart: %+v", ev)
	}
}

func TestExpiredTokenNotServedOffline(t *testing.T) {
	now := time.Now()
	e := newEnv(t, func(c *Config) { c.Now = func() time.Time { return now } })
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/kube-system/configmaps")
	e.tun.set(true)
	now = now.Add(2 * time.Hour)
	e.expect(http.StatusUnauthorized, tok, "/api/v1/namespaces/kube-system/configmaps")
}

func TestUnauthenticated(t *testing.T) {
	e := newEnv(t)
	resp, body := e.get("", "/api/v1/pods", mediaJSON)
	if resp.StatusCode != http.StatusUnauthorized || !bytes.Contains(body, []byte("Unauthorized")) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	// A token the apiserver refuses is passed its 401.
	resp, _ = e.get("not-a-token", "/api/v1/pods", mediaJSON)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
}

func kubeletRequest(cn, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: cn}}
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
	return r
}

func TestKubeletByClientCertificate(t *testing.T) {
	e := newEnv(t)
	e.api.put(pod("default", "p1", "edge-0001", nil))
	e.api.put(pod("default", "p2", "edge-0002", nil))
	rec := httptest.NewRecorder()
	e.cache.ServeHTTP(rec, kubeletRequest(kubeletUser, "/api/v1/pods?fieldSelector=spec.nodeName%3Dedge-0001"))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"p1"`)) || bytes.Contains(rec.Body.Bytes(), []byte(`"p2"`)) {
		t.Fatalf("kubelet list: %d %s", rec.Code, rec.Body)
	}
	got := e.api.requests(http.MethodGet, "/api/v1/pods")
	if got[len(got)-1].user != kubeletUser {
		t.Fatalf("upstream user %q", got[len(got)-1].user)
	}
	rec = httptest.NewRecorder()
	e.cache.ServeHTTP(rec, kubeletRequest("system:node:edge-0002", "/api/v1/pods"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("other node's certificate: %d", rec.Code)
	}
	// Offline, the kubelet's list with an added label selector is filtered from the cache.
	e.tun.set(true)
	rec = httptest.NewRecorder()
	e.cache.ServeHTTP(rec, kubeletRequest(kubeletUser, "/api/v1/pods?fieldSelector=spec.nodeName%3Dedge-0001,metadata.namespace%3Ddefault"))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"p1"`)) {
		t.Fatalf("kubelet offline: %d %s", rec.Code, rec.Body)
	}
}

func TestWritesPassThrough(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:calico-node-edge")
	node := &corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}, ObjectMeta: metav1.ObjectMeta{Name: "edge-0001"}}
	e.api.put(node)
	cs := e.clientset(tok)
	before, err := cs.CoreV1().Nodes().Get(ctx(t), "edge-0001", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	patch := []byte(`{"metadata":{"labels":{"a":"b"}}}`)
	if _, err := cs.CoreV1().Nodes().Patch(ctx(t), "edge-0001", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	pb := []byte("\x6b\x38\x73\x00protobuf-body")
	resp, _ := e.do(http.MethodPatch, tok, "/api/v1/nodes/edge-0001", mediaJSON, bytes.NewReader(pb), "Content-Type", mediaProto)
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	writes := e.api.requests(http.MethodPatch, "/api/v1/nodes/edge-0001")
	if len(writes) != 2 || !bytes.Equal(writes[0].body, patch) || !bytes.Equal(writes[1].body, pb) || writes[1].contentType != mediaProto {
		t.Fatalf("writes upstream: %+v", writes)
	}
	// A failed write changes nothing in the cache.
	e.api.writeStatus = http.StatusUnprocessableEntity
	_, err = cs.CoreV1().Nodes().Patch(ctx(t), "edge-0001", types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	if !apierrors.IsInvalid(err) {
		t.Fatalf("failed write: %v", err)
	}
	e.tun.set(true)
	after, err := cs.CoreV1().Nodes().Get(ctx(t), "edge-0001", metav1.GetOptions{})
	if err != nil || after.ResourceVersion != before.ResourceVersion || after.UID == "" {
		t.Fatalf("cached node after failed write: %v %+v", err, after)
	}
	// Offline, writes get 503 with Retry-After.
	resp, _ = e.do(http.MethodPatch, tok, "/api/v1/nodes/edge-0001", mediaJSON, bytes.NewReader(patch), "Content-Type", string(types.MergePatchType))
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("offline write: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestTenWatchersOneUpstreamWatch(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:kube-proxy-edge")
	e.api.put(&corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "s0"}})
	var ws []*localWatch
	for range 10 {
		w := e.watch(tok, "/api/v1/services?watch=1")
		if ev := w.next(); ev.Type != "ADDED" {
			t.Fatalf("initial: %+v", ev)
		}
		ws = append(ws, w)
	}
	e.waitWatches(1)
	for k, n := range e.api.openWatches() {
		if n != 1 {
			t.Fatalf("%s: %d upstream watches", k, n)
		}
	}
	start := time.Now()
	e.api.put(&corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "s1"}})
	for _, w := range ws {
		if ev := w.next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != "s1" {
			t.Fatalf("event: %+v", ev)
		}
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("latency %v", d)
	}
	if n := e.api.watchTotal.Load(); n != 1 {
		t.Fatalf("%d upstream watches made", n)
	}
	// With every watcher gone, the upstream watch ends after Linger.
	for _, w := range ws {
		w.resp.Body.Close()
	}
	e.waitWatches(0)
}

func TestShortOutageResumesWithoutList(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	path := configMaps
	e.api.put(configMap("kube-system", "one", nil))
	w := e.watch(tok, path+"?watch=1")
	w.next()
	e.waitWatches(1)
	lists := e.api.lists(path)
	e.tun.set(true)
	e.api.put(configMap("kube-system", "one", map[string]string{"changed": "yes"}))
	e.api.put(configMap("kube-system", "two", nil))
	w.expectNone(100 * time.Millisecond)
	e.tun.set(false)
	if ev := w.next(); ev.Type != "MODIFIED" || eventMeta(t, ev).Name != "one" {
		t.Fatalf("missed modify: %+v", ev)
	}
	if ev := w.next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != "two" {
		t.Fatalf("missed add: %+v", ev)
	}
	if n := e.api.lists(path); n != lists {
		t.Fatalf("re-listed: %d lists, had %d", n, lists)
	}
}

func testDeleteWhileOffline(t *testing.T, goneAsEvent bool) {
	e := newEnv(t)
	e.api.goneAsEvent = goneAsEvent
	tok := e.token("kube-system:a")
	path := "/api/v1/namespaces/default/pods"
	gone := e.api.put(pod("default", "gone", "edge-0001", nil))
	e.api.put(pod("default", "stays", "edge-0001", nil))
	e.expect(http.StatusOK, tok, path+"/gone")
	w := e.watch(tok, path+"?watch=1")
	w.next()
	w.next()
	e.waitWatches(1)
	e.tun.set(true)
	e.api.remove(gone)
	e.api.compact()
	e.tun.set(false)
	ev := w.next()
	if ev.Type != "DELETED" || eventMeta(t, ev).Name != "gone" {
		t.Fatalf("want DELETED gone, got %+v", ev)
	}
	e.waitWatches(1)
	e.tun.set(true)
	resp, body := e.get(tok, path, mediaJSON)
	if resp.StatusCode != http.StatusOK || bytes.Contains(body, []byte(`"gone"`)) || !bytes.Contains(body, []byte(`"stays"`)) {
		t.Fatalf("list after delete: %d %s", resp.StatusCode, body)
	}
	e.expect(http.StatusNotFound, tok, path+"/gone")
}

func TestDeleteWhileOfflineHTTPGone(t *testing.T)   { testDeleteWhileOffline(t, false) }
func TestDeleteWhileOfflineErrorEvent(t *testing.T) { testDeleteWhileOffline(t, true) }

func TestLocalWatchFromOldResourceVersionIsGone(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.History = 2 })
	tok := e.token("kube-system:a")
	path := configMaps
	e.api.put(configMap("kube-system", "c", nil))
	resp, body := e.get(tok, path, mediaJSON)
	var l corev1.ConfigMapList
	if err := json.Unmarshal(body, &l); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatal(err, resp.Status)
	}
	w := e.watch(tok, path+"?watch=1&resourceVersion="+l.ResourceVersion)
	for i := range 4 {
		e.api.put(configMap("kube-system", "c", map[string]string{"i": strconv.Itoa(i)}))
		w.next()
	}
	// Within the history: resumes.
	recent := strconv.Itoa(mustAtoi(t, l.ResourceVersion) + 3)
	w2 := e.watch(tok, path+"?watch=1&resourceVersion="+recent)
	if ev := w2.next(); ev.Type != "MODIFIED" {
		t.Fatalf("resume: %+v", ev)
	}
	old := e.watch(tok, path+"?watch=1&resourceVersion="+l.ResourceVersion)
	if ev := old.next(); old.resp.StatusCode != http.StatusOK || !isGone(ev) {
		t.Fatalf("old resourceVersion: %d %s %s", old.resp.StatusCode, ev.Type, ev.Object.Raw)
	}
	// A client-go informer re-lists on that 410 and carries on.
	cs := e.clientset(tok)
	f := informers.NewSharedInformerFactoryWithOptions(cs, 0, informers.WithNamespace("kube-system"))
	inf := f.Core().V1().ConfigMaps().Informer()
	added := make(chan string, 10)
	_, _ = inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(o any) { added <- o.(*corev1.ConfigMap).Name },
		UpdateFunc: func(_, o any) { added <- o.(*corev1.ConfigMap).Name + "~" },
	})
	stop := make(chan struct{})
	defer close(stop)
	f.Start(stop)
	if !toolscache.WaitForCacheSync(stop, inf.HasSynced) {
		t.Fatal("informer did not sync")
	}
	if got := <-added; got != "c" {
		t.Fatalf("informer add %q", got)
	}
	e.api.put(configMap("kube-system", "d", nil))
	select {
	case got := <-added:
		if got != "d" {
			t.Fatalf("informer event %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("informer got no event")
	}
}

func mustAtoi(t *testing.T, s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBookmarksAndInitialEvents(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	path := configMaps
	e.api.put(configMap("kube-system", "a", nil))
	e.api.put(configMap("kube-system", "b", nil))
	w := e.watch(tok, path+"?watch=1&allowWatchBookmarks=true&sendInitialEvents=true&resourceVersionMatch=NotOlderThan")
	for _, name := range []string{"a", "b"} {
		if ev := w.next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != name {
			t.Fatalf("initial %s: %+v", name, ev)
		}
	}
	ev := w.next()
	if m := eventMeta(t, ev); ev.Type != "BOOKMARK" || m.Annotations[metav1.InitialEventsAnnotationKey] != "true" {
		t.Fatalf("initial-events-end: %+v", ev)
	}
	e.waitWatches(1)
	plain := e.watch(tok, path+"?watch=1&resourceVersion="+eventMeta(t, ev).ResourceVersion)
	e.api.bookmark()
	ev = w.next()
	if ev.Type != "BOOKMARK" || !bytes.Contains(ev.Object.Raw, []byte(`"kind":"ConfigMap"`)) {
		t.Fatalf("bookmark: %+v %s", ev, ev.Object.Raw)
	}
	plain.expectNone(100 * time.Millisecond)
}

func TestProtobufWatchStream(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "a", nil))
	cs := e.clientset(tok)
	wi, err := cs.CoreV1().ConfigMaps("kube-system").Watch(ctx(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer wi.Stop()
	ev := <-wi.ResultChan()
	if cm, ok := ev.Object.(*corev1.ConfigMap); !ok || cm.Name != "a" {
		t.Fatalf("protobuf watch: %+v", ev)
	}
	req, _ := http.NewRequest(http.MethodGet, e.local.URL+"/api/v1/namespaces/kube-system/configmaps?watch=1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", storageAccept)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != mediaProto+";stream=watch" {
		t.Fatalf("content type %q", ct)
	}
	// Metadata-only watches get PartialObjectMetadata events.
	req.Header.Set("Accept", "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1")
	mresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer mresp.Body.Close()
	var mev struct {
		Type   string
		Object metav1.PartialObjectMetadata
	}
	if err := json.NewDecoder(mresp.Body).Decode(&mev); err != nil || mev.Object.Kind != "PartialObjectMetadata" || mev.Object.Name != "a" {
		t.Fatalf("metadata watch: %v %+v", err, mev)
	}
}

func TestWatchEndsWhenAuthorizationRevoked(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	path := configMaps
	e.api.put(configMap("kube-system", "a", nil))
	w := e.watch(tok, path+"?watch=1")
	w.next()
	e.waitWatches(1)
	e.api.denyFor("system:serviceaccount:kube-system:a", "watch", "/v1/configmaps")
	e.api.compact()
	e.tun.set(true)
	e.tun.set(false)
	e.api.denyFor("system:serviceaccount:kube-system:a", "list", "/v1/configmaps")
	ev := w.next()
	if ev.Type != "ERROR" || !bytes.Contains(ev.Object.Raw, []byte(`"code":403`)) {
		t.Fatalf("want 403 ERROR, got %s %s", ev.Type, ev.Object.Raw)
	}
}

func TestWatchNewerThanCacheRelists(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	path := configMaps
	e.api.put(configMap("kube-system", "a", nil))
	w := e.watch(tok, path+"?watch=1")
	w.next()
	// The apiserver's RV moves on through another resource; a client that saw it watches from there.
	last := e.api.put(pod("default", "p", "edge-0001", nil))
	rv := last.(*corev1.Pod).ResourceVersion
	w2 := e.watch(tok, path+"?watch=1&resourceVersion="+rv)
	if w2.resp.StatusCode != http.StatusOK {
		t.Fatalf("newer resourceVersion: %d", w2.resp.StatusCode)
	}
	e.api.put(configMap("kube-system", "b", nil))
	if ev := w2.next(); eventMeta(t, ev).Name != "b" {
		t.Fatalf("event: %+v", ev)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
	e := newEnv(t)
	cfg := e.cache.cfg
	cfg.KubeletName = nil
	if _, err := New(cfg); err == nil {
		t.Fatal("KubeletTransport without KubeletName accepted")
	}
}

func TestNonResourceSeam(t *testing.T) {
	var got Caller
	e := newEnv(t, func(c *Config) {
		c.NonResource = func(w http.ResponseWriter, r *http.Request, cl Caller) {
			got = cl
			switch r.URL.Path {
			case "/forbidden":
				cl.Fail(w, r, apierrors.NewForbidden(schema.GroupResource{}, "", nil))
			case "/failed":
				cl.Fail(w, r, io.ErrUnexpectedEOF)
			}
		}
	})
	tok := e.token("kube-system:a")
	send := func(cl Caller) (*http.Response, error) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, configMaps+"?limit=0", nil)
		r.Header.Set("Accept", mediaJSON)
		return cl.Send(r, false)
	}
	e.expect(http.StatusOK, tok, "/apis")
	if got == nil || got.Identity() != userA || !apierrors.IsServiceUnavailable(got.Vouch()) {
		t.Fatalf("caller %+v", got)
	}
	e.expect(http.StatusForbidden, tok, "/forbidden")
	e.expect(http.StatusServiceUnavailable, tok, "/failed")
	if e.cache.Caller(userA) != nil {
		t.Error("credentials the apiserver has not accepted yet")
	}
	resp, err := send(got)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	if reqs := e.api.requests(http.MethodGet, configMaps); len(reqs) != 1 || reqs[0].user != userA || reqs[0].query != "limit=0" {
		t.Errorf("sent %+v", reqs)
	}
	resp, err = got.Send(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/apis/a%252Fb", nil), false)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if reqs := e.api.requests(http.MethodGet, "/apis/a%2Fb"); len(reqs) != 1 {
		t.Errorf("escaped path: sent %+v", reqs)
	}
	if cl := e.cache.Caller(userA); got.Vouch() != nil || cl == nil || cl.Vouch() != nil {
		t.Error("accepted, but not known")
	}

	got = nil
	e.do(http.MethodGet, tok, "/apis", mediaJSON, nil, "Impersonate-User", "b")
	if got != nil {
		t.Error("NonResource got an impersonated request")
	}
	e.tun.set(true)
	cl := e.cache.Caller(userA)
	if _, err := send(cl); !isOffline(err) {
		t.Errorf("tunnel down: %v", err)
	}
	cl.Refused()
	if e.cache.Caller(userA) != nil {
		t.Error("refused, but still there")
	}
}

func TestGetOfDeletedObjectLeavesNoEntry(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	p := e.api.put(pod("default", "p", "edge-0001", nil))
	path := "/api/v1/namespaces/default/pods/p"
	e.expect(http.StatusOK, tok, path)
	e.api.remove(p)
	e.expect(http.StatusNotFound, tok, path)
	e.tun.set(true)
	resp, body := e.get(tok, path, mediaJSON)
	if resp.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte(`"uid"`)) {
		t.Fatalf("offline get of deleted: %d %s", resp.StatusCode, body)
	}
	// A selection never listed online cannot be answered offline.
	e.expect(http.StatusServiceUnavailable, tok, "/api/v1/namespaces/default/pods?labelSelector=x%3Dy")
	if w := e.watch(tok, "/api/v1/namespaces/default/pods?watch=1"); w.resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unseen watch offline: %d", w.resp.StatusCode)
	}
}

func TestOfflineGetFromListedSelections(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(pod("default", "p", "edge-0001", map[string]string{"app": "x"}))
	for _, q := range []string{"?labelSelector=app%3Dx", "?fieldSelector=spec.nodeName%3Dedge-0001"} {
		e.expect(http.StatusOK, tok, "/api/v1/namespaces/default/pods"+q)
	}
	e.tun.set(true)
	resp, body := e.get(tok, "/api/v1/namespaces/default/pods/p", mediaJSON)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"p"`)) {
		t.Fatalf("get from a filtered list: %d %s", resp.StatusCode, body)
	}
	// Filtered lists cannot prove absence.
	e.expect(http.StatusServiceUnavailable, tok, "/api/v1/namespaces/default/pods/q")
}

func TestOfflineSignal(t *testing.T) {
	var offline atomic.Bool
	e := newEnv(t, func(c *Config) { c.Offline = offline.Load })
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	path := configMaps
	e.expect(http.StatusOK, tok, path)
	offline.Store(true)
	n := len(e.api.requests(http.MethodGet, "/api/"))
	e.expect(http.StatusOK, tok, path)
	if resp, _ := e.do(http.MethodDelete, tok, path+"/one", mediaJSON, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("offline delete: %d", resp.StatusCode)
	}
	if got := len(e.api.requests(http.MethodGet, "/api/")) + len(e.api.requests(http.MethodDelete, "/")); got != n {
		t.Fatal("went upstream while offline")
	}
}

func TestAggregatedAPIAsksJSON(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.get(tok, "/apis/metrics.k8s.io/v1beta1/nodes", mediaJSON)
	got := e.api.requests(http.MethodGet, "/apis/metrics.k8s.io")
	if len(got) != 1 || got[0].accept != mediaJSON {
		t.Fatalf("upstream requests %+v", got)
	}
}

func TestBlockedTunnelIsOffline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var blocked atomic.Bool
		e := newPipeEnv(t, func(c *Config) {
			c.UpstreamTimeout = 50 * time.Millisecond
			next := c.Transport
			c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if blocked.Load() {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return next.RoundTrip(r)
			})
		})
		defer e.stop()
		tok := e.token("kube-system:a")
		e.api.put(configMap("kube-system", "one", nil))
		path := configMaps
		e.expect(http.StatusOK, tok, path)
		// The limit is on the answer's start, not on a watch's life.
		w := e.watch(tok, path+"?watch=1")
		w.next()
		time.Sleep(100 * time.Millisecond)
		e.api.put(configMap("kube-system", "two", nil))
		w.next()
		if n := e.api.watchTotal.Load(); n != 1 {
			t.Fatalf("%d upstream watches", n)
		}
		blocked.Store(true)
		e.expect(http.StatusOK, tok, path)
	})
}

func TestInitialEventsFromResourceVersion(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	path := configMaps
	var l corev1.ConfigMapList
	if err := json.Unmarshal(e.expect(http.StatusOK, tok, path), &l); err != nil {
		t.Fatal(err)
	}
	q := "?watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan&resourceVersion=" + l.ResourceVersion
	w := e.watch(tok, path+q+"&allowWatchBookmarks=true")
	if ev := w.next(); ev.Type != "ADDED" {
		t.Fatalf("initial: %+v", ev)
	}
	if ev := w.next(); eventMeta(t, ev).Annotations[metav1.InitialEventsAnnotationKey] != "true" {
		t.Fatalf("initial events end: %+v", ev)
	}
	w = e.watch(tok, path+q)
	w.next()
	w.expectNone(100 * time.Millisecond)
}

func TestRevokedAccess(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	path := configMaps
	e.expect(http.StatusOK, tok, path)
	e.expect(http.StatusOK, tok, path+"/one")
	for _, verb := range []string{"get", "list", "watch"} {
		e.api.denyFor(userA, verb, "/v1/configmaps")
	}
	// The set is stored, but no upstream watch vouches for it.
	if w := e.watch(tok, path+"?watch=1"); w.resp.StatusCode != http.StatusForbidden {
		t.Fatalf("watch: %d", w.resp.StatusCode)
	}
	e.expect(http.StatusForbidden, tok, path)
	e.expect(http.StatusForbidden, tok, path+"/one")
	e.tun.set(true)
	e.expect(http.StatusServiceUnavailable, tok, path)
	e.expect(http.StatusServiceUnavailable, tok, path+"/one")
}

func TestRefusedTokenIsForgotten(t *testing.T) {
	for name, deadAsks := range map[string]bool{"by the upstream watch": false, "by its own request": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			live := e.token("kube-system:a")
			// A second pod's token, used last.
			dead := jwt(map[string]any{"sub": userA, "exp": time.Now().Add(2 * time.Hour).Unix()})
			e.accept(dead, userA)
			e.api.put(configMap("kube-system", "one", nil))
			w := e.watch(live, configMaps+"?watch=1")
			w.next()
			e.waitWatches(1)
			e.expect(http.StatusOK, dead, configMaps)
			e.accept(dead, "") // its pod is deleted
			if deadAsks {
				e.expect(http.StatusUnauthorized, dead, configMaps)
			}
			e.tun.set(true)
			e.tun.set(false)
			// The live pod's token takes over; its watch goes on.
			e.waitWatches(1)
			e.api.put(configMap("kube-system", "two", nil))
			if ev := w.next(); eventMeta(t, ev).Name != "two" {
				t.Fatalf("event: %+v", ev)
			}
			// With no token left the local watches end.
			e.accept(live, "")
			e.tun.set(true)
			e.tun.set(false)
			if ev := w.next(); ev.Type != "ERROR" || !bytes.Contains(ev.Object.Raw, []byte(`"code":401`)) {
				t.Fatalf("want 401 ERROR, got %s %s", ev.Type, ev.Object.Raw)
			}
			e.tun.set(true)
			e.expect(http.StatusUnauthorized, dead, configMaps)
			e.expect(http.StatusUnauthorized, live, configMaps)
		})
	}
}

func TestRestoredClusterReplacesNewerSet(t *testing.T) {
	for name, watching := range map[string]bool{"seen by the upstream watch": true, "seen by reads": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tok := e.token("kube-system:a")
			for i := range 5 {
				e.api.put(configMap("kube-system", "lost", map[string]string{"i": strconv.Itoa(i)}))
				e.api.put(configMap("kube-system", "kept", map[string]string{"i": strconv.Itoa(i)}))
			}
			e.expect(http.StatusOK, tok, configMaps)
			e.expect(http.StatusOK, tok, configMaps+"/kept")
			var w *localWatch
			if watching {
				w = e.watch(tok, configMaps+"?watch=1")
				w.next()
				w.next()
				e.waitWatches(1)
			}
			e.tun.set(true)
			e.api.restore(50)
			e.api.put(configMap("kube-system", "kept", map[string]string{"i": "restored"}))
			e.tun.set(false)
			if watching {
				if ev := w.next(); !isGone(ev) {
					t.Fatalf("want 410 ERROR, got %s %s", ev.Type, ev.Object.Raw)
				}
			} else {
				e.expect(http.StatusOK, tok, configMaps)
			}
			e.expect(http.StatusOK, tok, configMaps+"/kept")
			e.tun.set(true)
			list := e.expect(http.StatusOK, tok, configMaps)
			if bytes.Contains(list, []byte("lost")) || !bytes.Contains(list, []byte("restored")) {
				t.Fatalf("offline list: %s", list)
			}
			if get := e.expect(http.StatusOK, tok, configMaps+"/kept"); !bytes.Contains(get, []byte("restored")) {
				t.Fatalf("offline get: %s", get)
			}
		})
	}
}

// passOnline lets d pass with the tunnel up.
func (e *env) passOnline(clk *clocktesting.FakePassiveClock, d time.Duration) {
	e.t.Helper()
	for end := clk.Now().Add(d); clk.Now().Before(end); {
		clk.SetTime(clk.Now().Add(pruneEvery))
		if err := e.store.SeenOnline(clk.Now()); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestPrune(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, func(c *Config) { c.Retention, c.Now = 10*time.Hour, clk.Now })
	tok := jwt(map[string]any{"sub": userA})
	e.accept(tok, userA)
	for _, n := range []string{"one", "two"} {
		e.api.put(configMap("kube-system", n, nil))
		e.expect(http.StatusOK, tok, configMaps+"/"+n)
	}
	e.expect(http.StatusOK, tok, configMaps)
	e.expect(http.StatusOK, tok, "/api/v1/namespaces/default/pods")
	e.expect(http.StatusOK, e.token("kube-system:b"), configMaps)
	w := e.watch(tok, "/api/v1/namespaces/default/pods?watch=1")

	e.passOnline(clk, 6*time.Hour)
	e.expect(http.StatusOK, tok, configMaps+"/two") // renewed
	e.cache.prune(e.cache.ctx)
	if ms, _ := e.store.metas(userA); len(ms) != 4 {
		t.Fatalf("pruned early: %+v", ms)
	}
	e.passOnline(clk, 6*time.Hour)
	e.cache.prune(e.cache.ctx)
	var left []string
	ms, err := e.store.metas(userA)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		left = append(left, m.Selector.path())
	}
	// The gets are asked again, as long as there is a token to ask with.
	if want := []string{configMaps + "/one", configMaps + "/two", "/api/v1/namespaces/default/pods"}; !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
	if ms, _ := e.store.metas("system:serviceaccount:kube-system:b"); len(ms) != 0 {
		t.Fatalf("left of b: %+v", ms)
	}
	// A pruned selection fills again.
	e.watch(tok, configMaps+"?watch=1").next()
	e.api.put(pod("default", "p", "n", nil))
	w.next()
}

func TestTimedOutReadSparesTheNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var blocked atomic.Bool
		var tries atomic.Int64
		e := newPipeEnv(t, func(c *Config) {
			c.UpstreamTimeout = 400 * time.Millisecond
			next := c.Transport
			c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if blocked.Load() {
					tries.Add(1)
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return next.RoundTrip(r)
			})
		})
		defer e.stop()
		tok := e.token("kube-system:a")
		e.api.put(configMap("kube-system", "one", nil))
		e.expect(http.StatusOK, tok, configMaps)
		blocked.Store(true)
		e.expect(http.StatusOK, tok, configMaps)
		e.expect(http.StatusOK, tok, configMaps)
		if n := tries.Load(); n != 1 {
			t.Fatalf("%d tries", n)
		}
		blocked.Store(false)
		lists := e.api.lists(configMaps)
		time.Sleep(250 * time.Millisecond)
		e.expect(http.StatusOK, tok, configMaps)
		if e.api.lists(configMaps) != lists+1 {
			t.Fatal("not tried again")
		}
	})
}

func TestStalledBodyIsOffline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stall atomic.Bool
		e := newPipeEnv(t, func(c *Config) {
			c.UpstreamTimeout = 50 * time.Millisecond
			next := c.Transport
			c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := next.RoundTrip(r)
				if err == nil && stall.Load() {
					resp.Body = &stalledBody{resp.Body, r.Context()}
				}
				return resp, err
			})
		})
		defer e.stop()
		tok := e.token("kube-system:a")
		e.expect(http.StatusOK, tok, configMaps)
		stall.Store(true)
		e.expect(http.StatusOK, tok, configMaps)
	})
}

type stalledBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b *stalledBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func TestWatchOfMostRecentRelists(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	gone := e.api.put(configMap("kube-system", "gone", nil))
	e.expect(http.StatusOK, tok, configMaps)
	e.api.remove(gone)
	e.api.put(configMap("kube-system", "new", nil))
	w := e.watch(tok, configMaps+"?watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan&allowWatchBookmarks=true")
	if ev := w.next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != "new" {
		t.Fatalf("initial: %+v", ev)
	}
	if ev := w.next(); ev.Type != "BOOKMARK" {
		t.Fatalf("initial events end: %+v", ev)
	}
}

func TestWatchForbiddenListAllowed(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	e.api.denyFor(userA, "watch", "/v1/configmaps")
	e.expect(http.StatusOK, tok, configMaps)
	w := e.watch(tok, configMaps+"?watch=1&resourceVersion=0")
	w.next()
	if ev := w.next(); ev.Type != "ERROR" || !bytes.Contains(ev.Object.Raw, []byte(`"code":403`)) {
		t.Fatalf("want 403 ERROR, got %s %s", ev.Type, ev.Object.Raw)
	}
	e.tun.set(true)
	e.expect(http.StatusOK, tok, configMaps)
}

func TestBackend401KeepsToken(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		next := c.Transport
		c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/proxy/") {
				return answer(r, http.StatusUnauthorized, http.NoBody), nil
			}
			return next.RoundTrip(r)
		})
	})
	tok := e.token("kube-system:a")
	e.expect(http.StatusOK, tok, configMaps)
	e.expect(http.StatusUnauthorized, tok, "/api/v1/namespaces/x/services/y/proxy/")
	e.tun.set(true)
	e.expect(http.StatusOK, tok, configMaps)
}

func TestRefusedClientsLeaveNothing(t *testing.T) {
	e := newEnv(t)
	for i := range 5 {
		tok := jwt(map[string]any{"sub": "system:serviceaccount:x:" + strconv.Itoa(i)})
		if w := e.watch(tok, configMaps+"?watch=1"); w.resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("watch: %d", w.resp.StatusCode)
		}
		e.expect(http.StatusUnauthorized, tok, configMaps)
	}
	e.api.denyFor(userA, "list", "/v1/configmaps")
	e.expect(http.StatusForbidden, e.token("kube-system:a"), configMaps)
	if n := e.selections(); n != 0 {
		t.Fatalf("%d selections left", n)
	}
}

func TestExpiredOpaqueTokenTakesItsData(t *testing.T) {
	start := time.Now()
	clk := clocktesting.NewFakePassiveClock(start)
	e := newEnv(t, func(c *Config) { c.Now = clk.Now })
	tok := jwt(map[string]any{"iss": "oidc", "sub": "joe", "exp": time.Now().Add(time.Hour).Unix()})
	e.accept(tok, "joe")
	sa := jwt(map[string]any{"sub": userA, "exp": time.Now().Add(time.Hour).Unix()})
	e.accept(sa, userA)
	e.expect(http.StatusOK, tok, configMaps)
	e.expect(http.StatusOK, sa, configMaps)
	clk.SetTime(start.Add(2 * time.Hour))
	e.cache.prune(e.cache.ctx)
	left, err := e.store.unused(time.Now().Add(100 * time.Hour))
	if err != nil || len(left) != 1 || left[0].id != userA {
		t.Fatalf("left %v %+v", err, left)
	}
	if n := e.selections(); n != 1 {
		t.Fatalf("%d selections in memory", n)
	}
}

func TestWatchAllowedListForbidden(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.denyFor(userA, "list", "/v1/configmaps")
	rv := e.api.put(configMap("kube-system", "one", nil)).(*corev1.ConfigMap).ResourceVersion
	w := e.watch(tok, configMaps+"?watch=1&resourceVersion="+rv)
	e.api.put(configMap("kube-system", "two", nil))
	if ev := w.next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != "two" {
		t.Fatalf("event: %+v", ev)
	}
}

func TestRestoreDropsOlderHistoryElsewhere(t *testing.T) {
	e := newEnv(t)
	tok, other := e.token("kube-system:a"), e.token("kube-system:b")
	for range 5 {
		e.api.put(configMap("kube-system", "lost", nil))
	}
	const all = "/api/v1/configmaps"
	e.expect(http.StatusOK, tok, configMaps)
	e.expect(http.StatusOK, tok, all)
	e.expect(http.StatusOK, tok, configMaps+"/lost")
	e.expect(http.StatusOK, other, all)
	e.expect(http.StatusOK, other, "/api/v1/namespaces/default/pods")
	e.api.restore(50)
	e.expect(http.StatusOK, tok, configMaps)
	e.tun.set(true)
	if list := e.expect(http.StatusOK, tok, configMaps); bytes.Contains(list, []byte("lost")) {
		t.Fatalf("from before the restore: %s", list)
	}
	e.expect(http.StatusNotFound, tok, configMaps+"/lost")
	e.expect(http.StatusServiceUnavailable, tok, all)
	e.expect(http.StatusServiceUnavailable, other, all)
	e.expect(http.StatusOK, other, "/api/v1/namespaces/default/pods")
}

// answer is an upstream answer made up by a test's transport.
func answer(r *http.Request, code int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {mediaJSON}}, Body: body, Request: r}
}

func TestSilentUpstreamWatchIsRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var watches atomic.Int64
		e := newPipeEnv(t, func(c *Config) {
			c.WatchTimeout, c.UpstreamTimeout = 20*time.Millisecond, 20*time.Millisecond
			next := c.Transport
			c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("watch") == "" {
					return next.RoundTrip(r)
				}
				watches.Add(1)
				return answer(r, http.StatusOK, &stalledBody{http.NoBody, r.Context()}), nil
			})
		})
		defer e.stop()
		e.watch(e.token("kube-system:a"), configMaps+"?watch=1")
		waitFor(t, 10*time.Second, "another watch", func() bool { return watches.Load() > 1 })
	})
}

func TestRepeatedRelistsBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, func(c *Config) {
			c.MaxBackoff = 10 * time.Second
			next := c.Transport
			c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("watch") == "" {
					time.Sleep(20 * time.Millisecond) // longer than MinBackoff
				}
				return next.RoundTrip(r)
			})
		})
		defer e.stop()
		e.api.mu.Lock()
		e.api.compacted = 1 << 40
		e.api.mu.Unlock()
		e.watch(e.token("kube-system:a"), configMaps+"?watch=1")
		time.Sleep(600 * time.Millisecond)
		if n := e.api.lists(configMaps); n < 2 || n > 10 {
			t.Fatalf("%d lists", n)
		}
	})
}

func TestOfflineRetriesLogOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logged atomic.Int64
		var down atomic.Bool
		e := newPipeEnv(t, func(c *Config) {
			c.Offline = down.Load
			c.Logf = func(format string, _ ...any) {
				if strings.HasPrefix(format, "cache: watch ") {
					logged.Add(1)
				}
			}
		})
		defer e.stop()
		e.watch(e.token("kube-system:a"), configMaps+"?watch=1")
		e.waitWatches(1)
		synctest.Wait() // for the answer: without it the request would be sent again, and nothing logged
		down.Store(true)
		e.up.CloseClientConnections()
		time.Sleep(500 * time.Millisecond)
		if n := logged.Load(); n < 1 || n > 3 {
			t.Fatalf("%d lines", n)
		}
	})
}

func TestWatchResumesWithTheTunnel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		e := newPipeEnv(t, func(c *Config) { c.Offline, c.MaxBackoff = down.Load, time.Minute })
		defer e.stop()
		w := e.watch(e.token("kube-system:a"), configMaps+"?watch=1&resourceVersion=100")
		e.waitWatches(1)
		down.Store(true)
		e.up.CloseClientConnections()
		time.Sleep(time.Second) // enough for the backoff to grow
		e.api.put(configMap("kube-system", "one", nil))
		down.Store(false)
		back := time.Now()
		if ev := w.next(); ev.Type != "ADDED" || time.Since(back) > 300*time.Millisecond {
			t.Fatalf("event after %s: %+v", time.Since(back), ev)
		}
	})
}

func TestClockAheadOfToken(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Now = func() time.Time { return time.Now().Add(2 * time.Hour) } })
	tok := e.token("kube-system:a")
	e.expect(http.StatusOK, tok, configMaps)
	w := e.watch(tok, configMaps+"?watch=1&resourceVersion=100")
	e.api.put(configMap("kube-system", "one", nil))
	if ev := w.next(); ev.Type != "ADDED" {
		t.Fatalf("event: %+v", ev)
	}
}

func TestListWithoutUsableVersion(t *testing.T) {
	for _, version := range []string{"", `"resourceVersion":"opaque"`} {
		var logged atomic.Int64
		e := newEnv(t, func(c *Config) {
			c.Logf = func(string, ...any) { logged.Add(1) }
			c.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("watch") != "" {
					return answer(r, http.StatusMethodNotAllowed, io.NopCloser(strings.NewReader("{}"))), nil
				}
				return answer(r, http.StatusOK, io.NopCloser(strings.NewReader(
					`{"kind":"PodMetricsList","apiVersion":"metrics.k8s.io/v1beta1","metadata":{`+version+`},"items":[]}`))), nil
			})
		})
		tok := e.token("kube-system:a")
		e.expect(http.StatusOK, tok, "/apis/metrics.k8s.io/v1beta1/pods")
		e.expect(http.StatusMethodNotAllowed, tok, "/apis/metrics.k8s.io/v1beta1/pods?watch=1")
		if logged.Load() != 0 {
			t.Fatal("logged")
		}
	}
}

func TestPruneFreesSelectionsInMemory(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, func(c *Config) { c.Retention, c.Now = 10*time.Hour, clk.Now })
	tok := jwt(map[string]any{"sub": userA})
	e.accept(tok, userA)
	e.expect(http.StatusOK, tok, configMaps)
	e.cache.prune(e.cache.ctx)
	if e.selections() != 1 {
		t.Fatal("selection in use freed")
	}
	e.passOnline(clk, 12*time.Hour)
	e.cache.prune(e.cache.ctx)
	if e.selections() != 0 {
		t.Fatal("dropped selection kept in memory")
	}
}

func TestUpgradeOverHTTP1(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			w.WriteHeader(http.StatusHTTPVersionNotSupported)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+
			r.Header.Get("Upgrade")+"\r\n\r\n")
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	defer up.Close()
	e := newEnv(t, func(c *Config) {
		c.Server, _ = url.Parse(up.URL)
		c.Transport = up.Client().Transport
	})
	const exec = "/api/v1/namespaces/a/pods/p/exec"
	if resp, _ := e.do(http.MethodPost, "t", exec, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatal(resp.Status) // now there is an HTTP/2 connection
	}
	for path, proto := range map[string]string{exec: "SPDY/3.1", "/api/v1/pods?watch=1": "websocket"} {
		resp, _ := e.do(http.MethodGet, "t", path, "", nil, "Connection", "Upgrade", "Upgrade", proto)
		if resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("%s: %s", proto, resp.Status)
		}
	}
}

func TestStoreCannotBeWritten(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	w := e.watch(tok, configMaps+"?watch=1")
	e.waitWatches(1)
	e.store.db.Close()
	e.api.put(configMap("kube-system", "one", nil))
	if ev := w.next(); ev.Type != "ERROR" {
		t.Fatalf("%s %s, want the watch ended", ev.Type, ev.Object.Raw)
	}
	// The apiserver still answers: reads and watches pass through.
	e.expect(http.StatusOK, tok, configMaps)
	e.expect(http.StatusOK, tok, configMaps+"/one")
	w = e.watch(tok, configMaps+"?watch=1&resourceVersion=0")
	e.api.put(configMap("kube-system", "two", nil))
	for eventMeta(t, w.next()).Name != "two" {
	}
}

func TestOfflineWatchAfterFailedWrite(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, tok, configMaps)
	s := e.cache.loaded(userA, selector{Version: "v1", Resource: "configmaps", Namespace: "kube-system"})
	s.mu.Lock()
	_ = s.unstored(io.ErrShortWrite)
	s.mu.Unlock()
	e.tun.set(true)
	if ev := e.watch(tok, configMaps+"?watch=1").next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != "one" {
		t.Fatalf("event: %+v", ev)
	}
}

func TestEventsWithoutVersion(t *testing.T) {
	e := newEnv(t)
	e.api.unversioned = true
	w := e.watch(e.token("kube-system:a"), "/apis/crd.projectcalico.org/v1/ippools?watch=1")
	e.waitWatches(1)
	for _, name := range []string{"one", "two"} {
		e.api.put(unstructuredObj("crd.projectcalico.org/v1", "IPPool", "", name))
		if ev := w.next(); ev.Type != "ADDED" || eventMeta(t, ev).Name != name {
			t.Fatalf("event: %s %s", ev.Type, ev.Object.Raw)
		}
	}
}
