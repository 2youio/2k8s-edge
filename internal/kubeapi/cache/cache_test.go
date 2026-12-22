package cache

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	toolscache "k8s.io/client-go/tools/cache"
)

const (
	acceptClientGo = mediaProto + ", " + mediaJSON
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
		resp, body := e.get(tok, "/api/v1/namespaces/kube-system/configmaps", acceptClientGo)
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
		resp, body := e.get(tok, "/apis/crd.projectcalico.org/v1/ippools", acceptClientGo)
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
		if resp, _ := e.get(tok, "/apis/crd.projectcalico.org/v1/ippools", mediaProto); resp.StatusCode != http.StatusNotAcceptable {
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
		if ct := resp.Header.Get("Content-Type"); ct != acceptMetaList {
			t.Fatalf("%s: content type %q", phase, ct)
		}
		resp, body = e.get(tok, "/api/v1/namespaces/default/pods",
			mediaProto+";as=PartialObjectMetadataList;g=meta.k8s.io;v=v1")
		obj, err := decode(body, mediaProto)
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

func TestTableOfflineIs503(t *testing.T) {
	e := newEnv(t)
	tok := e.token("default:kubectl")
	e.api.put(pod("default", "p1", "edge-0001", nil))
	if resp, _ := e.get(tok, "/api/v1/namespaces/default/pods", mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	e.tun.set(true)
	resp, _ := e.get(tok, "/api/v1/namespaces/default/pods", "application/json;as=Table;v=v1;g=meta.k8s.io")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("table offline: %d %v", resp.StatusCode, resp.Header)
	}
	resp, body := e.get(tok, "/api/v1/namespaces/default/pods", mediaJSON)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"p1"`)) {
		t.Fatalf("json offline: %d %s", resp.StatusCode, body)
	}
	// Unsupported field selectors and non-resource paths pass through too.
	for _, p := range []string{"/api/v1/pods?fieldSelector=status.phase%3DRunning", "/version", "/api/v1/namespaces/default/pods/p1/log"} {
		if resp, _ := e.get(tok, p, mediaJSON); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s offline: %d", p, resp.StatusCode)
		}
	}
}

func TestIdentitiesNeverShare(t *testing.T) {
	e := newEnv(t)
	a, b := e.token("kube-system:a"), e.token("kube-system:b")
	e.api.deny["system:serviceaccount:kube-system:b|list|/v1/configmaps"] = true
	e.api.deny["system:serviceaccount:kube-system:b|watch|/v1/configmaps"] = true
	e.api.put(configMap("kube-system", "secret-ish", nil))
	path := "/api/v1/namespaces/kube-system/configmaps"
	if resp, _ := e.get(a, path, mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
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
	if resp, _ := e.get(forged, path, mediaJSON); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("forged offline: %d", resp.StatusCode)
	}
	if resp, _ := e.get(a, path, mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatalf("A offline: %d", resp.StatusCode)
	}
	// A rotated token of A, accepted online once, shares A's entries offline.
	e.tun.set(false)
	a2 := e.token("kube-system:a")
	if resp, _ := e.get(a2, "/api/v1/namespaces/kube-system/configmaps/secret-ish", mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	e.tun.set(true)
	if resp, _ := e.get(a2, path, mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatalf("rotated A offline: %d", resp.StatusCode)
	}
}

func TestRestartWhileOffline(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	path := "/api/v1/namespaces/kube-system/configmaps"
	if resp, _ := e.get(tok, path, mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	w := e.watch(tok, path+"?watch=1&resourceVersion=0")
	w.next(2 * time.Second)
	e.tun.set(true)
	e.restart()
	resp, body := e.get(tok, path, mediaJSON)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"one"`)) {
		t.Fatalf("after restart: %d %s", resp.StatusCode, body)
	}
	w = e.watch(tok, path+"?watch=1")
	if ev := w.next(2 * time.Second); ev.Type != "ADDED" || eventMeta(t, ev).Name != "one" {
		t.Fatalf("watch after restart: %+v", ev)
	}
}

func TestExpiredTokenNotServedOffline(t *testing.T) {
	now := time.Now()
	e := newEnv(t, func(c *Config) { c.Now = func() time.Time { return now } })
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	if resp, _ := e.get(tok, "/api/v1/namespaces/kube-system/configmaps", mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	e.tun.set(true)
	now = now.Add(2 * time.Hour)
	if resp, _ := e.get(tok, "/api/v1/namespaces/kube-system/configmaps", mediaJSON); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expired token: %d", resp.StatusCode)
	}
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
		if ev := w.next(2 * time.Second); ev.Type != "ADDED" {
			t.Fatalf("initial: %+v", ev)
		}
		ws = append(ws, w)
	}
	waitFor(t, 2*time.Second, "one upstream watch", func() bool { return len(e.api.openWatches()) == 1 })
	for k, n := range e.api.openWatches() {
		if n != 1 {
			t.Fatalf("%s: %d upstream watches", k, n)
		}
	}
	start := time.Now()
	e.api.put(&corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "s1"}})
	for _, w := range ws {
		if ev := w.next(2 * time.Second); ev.Type != "ADDED" || eventMeta(t, ev).Name != "s1" {
			t.Fatalf("event: %+v", ev)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("latency %v", d)
	}
	if n := e.api.watchTotal.Load(); n != 1 {
		t.Fatalf("%d upstream watches made", n)
	}
	// With every watcher gone, the upstream watch ends after Linger.
	for _, w := range ws {
		w.resp.Body.Close()
	}
	waitFor(t, 2*time.Second, "upstream watch to end", func() bool { return len(e.api.openWatches()) == 0 })
}

func TestShortOutageResumesWithoutList(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	path := "/api/v1/namespaces/kube-system/configmaps"
	e.api.put(configMap("kube-system", "one", nil))
	w := e.watch(tok, path+"?watch=1")
	w.next(2 * time.Second)
	waitFor(t, 2*time.Second, "upstream watch", func() bool { return len(e.api.openWatches()) == 1 })
	lists := e.api.lists(path)
	e.tun.set(true)
	e.api.put(configMap("kube-system", "one", map[string]string{"changed": "yes"}))
	e.api.put(configMap("kube-system", "two", nil))
	w.expectNone(100 * time.Millisecond)
	e.tun.set(false)
	if ev := w.next(2 * time.Second); ev.Type != "MODIFIED" || eventMeta(t, ev).Name != "one" {
		t.Fatalf("missed modify: %+v", ev)
	}
	if ev := w.next(2 * time.Second); ev.Type != "ADDED" || eventMeta(t, ev).Name != "two" {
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
	if resp, _ := e.get(tok, path+"/gone", mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	w := e.watch(tok, path+"?watch=1")
	w.next(2 * time.Second)
	w.next(2 * time.Second)
	waitFor(t, 2*time.Second, "upstream watch", func() bool { return len(e.api.openWatches()) == 1 })
	e.tun.set(true)
	e.api.remove(gone)
	e.api.compact()
	e.tun.set(false)
	ev := w.next(2 * time.Second)
	if ev.Type != "DELETED" || eventMeta(t, ev).Name != "gone" {
		t.Fatalf("want DELETED gone, got %+v", ev)
	}
	waitFor(t, 2*time.Second, "watch after re-list", func() bool { return len(e.api.openWatches()) == 1 })
	e.tun.set(true)
	resp, body := e.get(tok, path, mediaJSON)
	if resp.StatusCode != http.StatusOK || bytes.Contains(body, []byte(`"gone"`)) || !bytes.Contains(body, []byte(`"stays"`)) {
		t.Fatalf("list after delete: %d %s", resp.StatusCode, body)
	}
	if resp, _ := e.get(tok, path+"/gone", mediaJSON); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get after delete: %d", resp.StatusCode)
	}
}

func TestDeleteWhileOfflineHTTPGone(t *testing.T)   { testDeleteWhileOffline(t, false) }
func TestDeleteWhileOfflineErrorEvent(t *testing.T) { testDeleteWhileOffline(t, true) }

func TestLocalWatchFromOldResourceVersionIsGone(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.History = 2 })
	tok := e.token("kube-system:a")
	path := "/api/v1/namespaces/kube-system/configmaps"
	e.api.put(configMap("kube-system", "c", nil))
	resp, body := e.get(tok, path, mediaJSON)
	var l corev1.ConfigMapList
	if err := json.Unmarshal(body, &l); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatal(err, resp.Status)
	}
	w := e.watch(tok, path+"?watch=1&resourceVersion="+l.ResourceVersion)
	for i := range 4 {
		e.api.put(configMap("kube-system", "c", map[string]string{"i": strconv.Itoa(i)}))
		w.next(2 * time.Second)
	}
	// Within the history: resumes.
	recent := strconv.Itoa(mustAtoi(t, l.ResourceVersion) + 3)
	w2 := e.watch(tok, path+"?watch=1&resourceVersion="+recent)
	if ev := w2.next(2 * time.Second); ev.Type != "MODIFIED" {
		t.Fatalf("resume: %+v", ev)
	}
	old := e.watch(tok, path+"?watch=1&resourceVersion="+l.ResourceVersion)
	if old.resp.StatusCode != http.StatusGone {
		t.Fatalf("old resourceVersion: %d", old.resp.StatusCode)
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
	case <-time.After(2 * time.Second):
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
	path := "/api/v1/namespaces/kube-system/configmaps"
	e.api.put(configMap("kube-system", "a", nil))
	e.api.put(configMap("kube-system", "b", nil))
	w := e.watch(tok, path+"?watch=1&allowWatchBookmarks=true&sendInitialEvents=true&resourceVersionMatch=NotOlderThan")
	for _, name := range []string{"a", "b"} {
		if ev := w.next(2 * time.Second); ev.Type != "ADDED" || eventMeta(t, ev).Name != name {
			t.Fatalf("initial %s: %+v", name, ev)
		}
	}
	ev := w.next(2 * time.Second)
	if m := eventMeta(t, ev); ev.Type != "BOOKMARK" || m.Annotations[initialEventsAnnotation] != "true" {
		t.Fatalf("initial-events-end: %+v", ev)
	}
	waitFor(t, 2*time.Second, "upstream watch", func() bool { return len(e.api.openWatches()) == 1 })
	plain := e.watch(tok, path+"?watch=1&resourceVersion="+eventMeta(t, ev).ResourceVersion)
	e.api.bookmark()
	ev = w.next(2 * time.Second)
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
	req.Header.Set("Accept", acceptClientGo)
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
	path := "/api/v1/namespaces/kube-system/configmaps"
	e.api.put(configMap("kube-system", "a", nil))
	w := e.watch(tok, path+"?watch=1")
	w.next(2 * time.Second)
	waitFor(t, 2*time.Second, "upstream watch", func() bool { return len(e.api.openWatches()) == 1 })
	e.api.mu.Lock()
	e.api.deny["system:serviceaccount:kube-system:a|watch|/v1/configmaps"] = true
	e.api.mu.Unlock()
	e.api.compact()
	e.tun.set(true)
	e.tun.set(false)
	e.api.mu.Lock()
	e.api.deny["system:serviceaccount:kube-system:a|list|/v1/configmaps"] = true
	e.api.mu.Unlock()
	ev := w.next(3 * time.Second)
	if ev.Type != "ERROR" || !bytes.Contains(ev.Object.Raw, []byte(`"code":403`)) {
		t.Fatalf("want 403 ERROR, got %s %s", ev.Type, ev.Object.Raw)
	}
}

func TestWatchNewerThanCacheRelists(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	path := "/api/v1/namespaces/kube-system/configmaps"
	e.api.put(configMap("kube-system", "a", nil))
	w := e.watch(tok, path+"?watch=1")
	w.next(2 * time.Second)
	// The apiserver's RV moves on through another resource; a client that saw it watches from there.
	last := e.api.put(pod("default", "p", "edge-0001", nil))
	rv := last.(*corev1.Pod).ResourceVersion
	w2 := e.watch(tok, path+"?watch=1&resourceVersion="+rv)
	if w2.resp.StatusCode != http.StatusOK {
		t.Fatalf("newer resourceVersion: %d", w2.resp.StatusCode)
	}
	e.api.put(configMap("kube-system", "b", nil))
	if ev := w2.next(2 * time.Second); eventMeta(t, ev).Name != "b" {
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
	called := false
	e := newEnv(t, func(c *Config) {
		c.NonResource = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true })
	})
	tok := e.token("kube-system:a")
	e.get(tok, "/apis", mediaJSON)
	if !called {
		t.Fatal("NonResource not called for /apis")
	}
}

func TestFilterSeam(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.Filter = func(_ Identity, _ schema.GroupVersionResource, obj runtime.Object) (runtime.Object, bool) {
			return obj, obj.(*corev1.ConfigMap).Name != "hidden"
		}
	})
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "shown", nil))
	e.api.put(configMap("kube-system", "hidden", nil))
	_, body := e.get(tok, "/api/v1/namespaces/kube-system/configmaps", mediaJSON)
	if bytes.Contains(body, []byte("hidden")) || !bytes.Contains(body, []byte("shown")) {
		t.Fatalf("filter: %s", body)
	}
	if resp, _ := e.get(tok, "/api/v1/namespaces/kube-system/configmaps/hidden", mediaJSON); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("filtered get: %d", resp.StatusCode)
	}
	w := e.watch(tok, "/api/v1/namespaces/kube-system/configmaps?watch=1")
	if ev := w.next(2 * time.Second); eventMeta(t, ev).Name != "shown" {
		t.Fatalf("filtered watch: %+v", ev)
	}
	w.expectNone(100 * time.Millisecond)
}

func TestGetOfDeletedObjectLeavesNoEntry(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	p := e.api.put(pod("default", "p", "edge-0001", nil))
	path := "/api/v1/namespaces/default/pods/p"
	if resp, _ := e.get(tok, path, mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	e.api.remove(p)
	if resp, _ := e.get(tok, path, mediaJSON); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("online get of deleted: %d", resp.StatusCode)
	}
	e.tun.set(true)
	resp, body := e.get(tok, path, mediaJSON)
	if resp.StatusCode != http.StatusServiceUnavailable || bytes.Contains(body, []byte(`"uid"`)) {
		t.Fatalf("offline get of deleted: %d %s", resp.StatusCode, body)
	}
	// A selection never listed online cannot be answered offline.
	if resp, _ := e.get(tok, "/api/v1/namespaces/default/pods?labelSelector=x%3Dy", mediaJSON); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unseen selection offline: %d", resp.StatusCode)
	}
	if w := e.watch(tok, "/api/v1/namespaces/default/pods?watch=1"); w.resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unseen watch offline: %d", w.resp.StatusCode)
	}
}

func TestOfflineGetFromListedSelections(t *testing.T) {
	e := newEnv(t)
	tok := e.token("kube-system:a")
	e.api.put(pod("default", "p", "edge-0001", map[string]string{"app": "x"}))
	for _, q := range []string{"?labelSelector=app%3Dx", "?fieldSelector=spec.nodeName%3Dedge-0001"} {
		if resp, _ := e.get(tok, "/api/v1/namespaces/default/pods"+q, mediaJSON); resp.StatusCode != http.StatusOK {
			t.Fatal(resp.Status)
		}
	}
	e.tun.set(true)
	resp, body := e.get(tok, "/api/v1/namespaces/default/pods/p", mediaJSON)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"p"`)) {
		t.Fatalf("get from a filtered list: %d %s", resp.StatusCode, body)
	}
	// Filtered lists cannot prove absence.
	if resp, _ := e.get(tok, "/api/v1/namespaces/default/pods/q", mediaJSON); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("absent from filtered lists: %d", resp.StatusCode)
	}
}

func TestOfflineSignal(t *testing.T) {
	var offline bool
	e := newEnv(t, func(c *Config) { c.Offline = func() bool { return offline } })
	tok := e.token("kube-system:a")
	e.api.put(configMap("kube-system", "one", nil))
	path := "/api/v1/namespaces/kube-system/configmaps"
	if resp, _ := e.get(tok, path, mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	offline = true
	n := len(e.api.requests(http.MethodGet, "/"))
	if resp, _ := e.get(tok, path, mediaJSON); resp.StatusCode != http.StatusOK {
		t.Fatalf("offline list: %d", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodDelete, tok, path+"/one", mediaJSON, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("offline delete: %d", resp.StatusCode)
	}
	if got := len(e.api.requests(http.MethodGet, "/")) + len(e.api.requests(http.MethodDelete, "/")); got != n {
		t.Fatal("went upstream while offline")
	}
}
