package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken"
	"github.com/2youio/2k8s-edge/internal/kubeapi/satoken/satokentest"
)

const (
	kubeletPods = "/api/v1/pods?fieldSelector=spec.nodeName%3Dedge-0001"
	tokenOfA    = "/api/v1/namespaces/kube-system/serviceaccounts/a/token"
)

// kubelet sends a request as the kubelet and returns the answer.
func (e *env) kubelet(method, path, accept string, body io.Reader) *httptest.ResponseRecorder {
	r := kubeletRequest(kubeletUser, path)
	r.Method = method
	if body != nil {
		r.Body, r.ContentLength = io.NopCloser(body), -1
	}
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	e.cache.ServeHTTP(rec, r)
	return rec
}

// kubeletWatch watches as the kubelet, again and again, until the returned func ends it.
func (e *env) kubeletWatch(path string) (stop func()) {
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for cache := e.cache; ctx.Err() == nil; time.Sleep(time.Second) {
			cache.ServeHTTP(httptest.NewRecorder(), kubeletRequest(kubeletUser, path).WithContext(ctx))
		}
	}()
	return func() { cancel(); <-done }
}

// knowsOffline tells the cache when the tunnel is down.
func knowsOffline(c *Config) {
	c.Offline = c.Transport.(*fakeTunnel).down.Load
	c.MinBackoff, c.MaxBackoff = 10*time.Second, time.Minute // for days to pass quickly
}

func podTokenRequest(uid string, seconds int64, audiences ...string) *authnv1.TokenRequest {
	return &authnv1.TokenRequest{TypeMeta: metav1.TypeMeta{APIVersion: "authentication.k8s.io/v1", Kind: "TokenRequest"},
		Spec: authnv1.TokenRequestSpec{Audiences: audiences, ExpirationSeconds: ptr.To(seconds),
			BoundObjectRef: &authnv1.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: "p", UID: types.UID(uid)}}}
}

// requestToken asks for a token as the kubelet, in protobuf, and returns the answer's code and content.
func (e *env) requestToken(path string, tr *authnv1.TokenRequest) (int, *authnv1.TokenRequest) {
	e.t.Helper()
	body, err := encode(tr, mediaProto)
	if err != nil {
		e.t.Fatal(err)
	}
	rec := e.kubelet(http.MethodPost, path, storageAccept, bytes.NewReader(body))
	obj, err := decode(rec.Body.Bytes())
	if err != nil {
		e.t.Fatalf("%d: %v", rec.Code, err)
	}
	if rec.Code == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
		e.t.Fatal("503 without Retry-After")
	}
	out, _ := obj.(*authnv1.TokenRequest)
	return rec.Code, out
}

// mustToken is requestToken that must be answered with a token.
func (e *env) mustToken(tr *authnv1.TokenRequest) *authnv1.TokenRequest {
	e.t.Helper()
	code, out := e.requestToken(tokenOfA, tr)
	if code != http.StatusCreated || out == nil || out.Status.Token == "" {
		e.t.Fatalf("TokenRequest: %d %+v", code, out)
	}
	return out
}

func (e *env) waitKeys() {
	e.t.Helper()
	waitFor(e.t, 5*time.Second, "the cluster's keys", func() bool {
		e.cache.keys.mu.Lock()
		defer e.cache.keys.mu.Unlock()
		return e.cache.keys.keys != nil
	})
}

func TestTokenNeverSeenOffline(t *testing.T) {
	e := newEnv(t)
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, e.token("kube-system:a"), configMaps)
	e.waitKeys()
	e.tun.set(true)
	exp := time.Now().Add(time.Hour)
	fresh := e.api.issuer.Token(userA, exp)
	ofB := e.api.issuer.Token("system:serviceaccount:kube-system:b", exp)
	expired := e.api.issuer.Token(userA, time.Now().Add(-time.Second))
	e.api.issuer.Rotate()
	for _, tc := range []struct {
		name, token string
		want        int
	}{
		{"valid", fresh, http.StatusOK},
		{"another ServiceAccount's cache", ofB, http.StatusServiceUnavailable},
		{"expired", expired, http.StatusUnauthorized},
		{"foreign cluster", satokentest.New(t).Token(userA, exp), http.StatusUnauthorized},
		{"key newer than the cached ones", e.api.issuer.Token(userA, exp), http.StatusServiceUnavailable},
		{"opaque", "abcdef.0123456789abcdef", http.StatusServiceUnavailable},
	} {
		for range 2 {
			e.expect(tc.want, tc.token, configMaps)
		}
		if w := e.watch(tc.token, configMaps+"?watch=1"); w.resp.StatusCode != tc.want {
			t.Errorf("%s: watch %d, want %d", tc.name, w.resp.StatusCode, tc.want)
		}
	}
	e.restart()
	e.expect(http.StatusOK, fresh, configMaps)

	if rec, _ := e.store.token(e.cache.credential(userA).tokenHash); rec.Identity != "" {
		t.Error("stored as accepted by the apiserver")
	}
	// Back online its token keeps the watch going, though the apiserver was never asked about it.
	e.accept(fresh, userA)
	w := e.watch(fresh, configMaps+"?watch=1")
	w.next()
	e.tun.set(false)
	e.api.put(configMap("kube-system", "two", nil))
	if ev := w.next(); eventMeta(t, ev).Name != "two" {
		t.Fatalf("event %+v", ev)
	}
}

func TestAudiencesAreLearned(t *testing.T) {
	e := newEnv(t)
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, e.token("kube-system:a"), configMaps)
	e.waitKeys()
	other := func() string { return e.api.issuer.Token(userA, time.Now().Add(time.Hour), "k8s") }
	e.cache.noteAudiences([]string{"api", "k8s"})
	e.tun.set(true)
	e.expect(http.StatusOK, other(), configMaps)
	e.expect(http.StatusUnauthorized, e.api.issuer.Token(userA, time.Now().Add(time.Hour)), configMaps)
	e.restart()
	e.expect(http.StatusOK, other(), configMaps)
	e.stop()
	e.cache.noteAudiences([]string{"new"}) // the store is closed
	if got := e.cache.keys.audiences; slices.Contains(got, "new") {
		t.Fatalf("%q taken for stored", got)
	}
}

func TestRefusedTokenIsNoGoodOffline(t *testing.T) {
	e := newEnv(t)
	e.api.put(configMap("kube-system", "one", nil))
	e.expect(http.StatusOK, e.token("kube-system:a"), configMaps)
	e.waitKeys()
	tok := e.api.issuer.Token(userA, time.Now().Add(time.Hour))
	e.expect(http.StatusUnauthorized, tok, configMaps) // its pod is gone
	e.restart()
	e.tun.set(true)
	e.expect(http.StatusUnauthorized, tok, configMaps)
	e.tun.set(false)
	e.accept(tok, userA)
	e.expect(http.StatusOK, tok, configMaps)
	e.tun.set(true)
	e.expect(http.StatusOK, tok, configMaps)
}

func TestKeysFollowARotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t)
		defer e.stop()
		time.Sleep(time.Minute)
		reads := func() int { return len(e.api.requests(http.MethodGet, satoken.KeysPath)) }
		if n := reads(); n != 1 {
			t.Fatalf("keys read %d times", n)
		}
		e.api.issuer.Rotate()
		e.token("kube-system:a") // an unsigned one says nothing of a key
		tok := e.api.issuer.Token(userA, time.Now().Add(time.Hour))
		e.accept(tok, userA)
		e.expect(http.StatusOK, tok, configMaps)
		synctest.Wait()
		if n := reads(); n != 2 {
			t.Fatalf("keys read %d times after a token of a new key", n)
		}
		e.tun.set(true)
		e.expect(http.StatusOK, e.api.issuer.Token(userA, time.Now().Add(time.Hour)), configMaps)
		e.tun.set(false)

		n := reads()
		time.Sleep(10 * time.Hour)
		if got := reads() - n; got < 7 || got > 12 {
			t.Fatalf("keys read %d times in 10 hours", got)
		}
	})
}

func TestTokenReplay(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, func(c *Config) { c.Now = clk.Now })
	def := podTokenRequest("uid-1", 3607)
	e.api.lifetime = 30 * time.Hour
	online := e.mustToken(def)
	e.api.lifetime = 10 * time.Hour
	if got := e.mustToken(podTokenRequest("uid-1", 600, "vault", "x")); got.Status.Token == online.Status.Token {
		t.Fatal("same token for other audiences")
	}
	// Shorter-lived for the same audiences: the longer-lived one stays.
	e.mustToken(podTokenRequest("uid-1", 600))

	e.tun.set(true)
	clk.SetTime(clk.Now().Add(28 * time.Hour)) // long past the status' expiry
	e.restart()
	got := e.mustToken(def)
	if got.Status.Token != online.Status.Token {
		t.Fatal("not the token issued last")
	}
	if d := got.Status.ExpirationTimestamp.Sub(clk.Now()); d < 3606*time.Second || d > 3607*time.Second {
		t.Fatalf("reported to expire in %s", d)
	}
	if got.Spec.BoundObjectRef.UID != "uid-1" || *got.Spec.ExpirationSeconds != 3607 {
		t.Fatalf("spec %+v", got.Spec)
	}
	// Never past the token's own end.
	long := e.mustToken(podTokenRequest("uid-1", 48*3600))
	if d := long.Status.ExpirationTimestamp.Sub(clk.Now()); d > 2*time.Hour+time.Second {
		t.Fatalf("reported to expire in %s", d)
	}
	for name, req := range map[string]struct {
		path string
		tr   *authnv1.TokenRequest
	}{
		"another pod":            {tokenOfA, podTokenRequest("uid-2", 3607)},
		"another ServiceAccount": {strings.Replace(tokenOfA, "/a/", "/b/", 1), def},
		"another audience":       {tokenOfA, podTokenRequest("uid-1", 3607, "other")},
		"one of two audiences":   {tokenOfA, podTokenRequest("uid-1", 3607, "vault")},
	} {
		if code, out := e.requestToken(req.path, req.tr); code != http.StatusServiceUnavailable || out != nil {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _ := e.requestToken(tokenOfA, podTokenRequest("uid-1", 600, "x", "vault")); code != http.StatusServiceUnavailable {
		t.Errorf("a token expired by now: %d", code)
	}
	clk.SetTime(clk.Now().Add(time.Hour + time.Minute))
	if code, _ := e.requestToken(tokenOfA, def); code != http.StatusServiceUnavailable {
		t.Errorf("a token with under an hour left: %d", code)
	}
}

func TestOnlyTheKubeletGetsIssuedTokens(t *testing.T) {
	e := newEnv(t)
	tr := podTokenRequest("uid-1", 3607)
	issued := e.mustToken(tr).Status.Token
	body, _ := json.Marshal(tr)
	e.tun.set(true)
	for _, tok := range []string{issued, "", "opaque"} {
		resp, got := e.do(http.MethodPost, tok, tokenOfA, mediaJSON, bytes.NewReader(body), "Content-Type", mediaJSON)
		if resp.StatusCode/100 == 2 || bytes.Contains(got, []byte(issued)) {
			t.Fatalf("%q got %d %s", tok, resp.StatusCode, got)
		}
	}
	rec := httptest.NewRecorder()
	other := kubeletRequest("system:node:edge-0002", tokenOfA)
	other.Method, other.Body = http.MethodPost, io.NopCloser(bytes.NewReader(body))
	if e.cache.ServeHTTP(rec, other); rec.Code != http.StatusUnauthorized {
		t.Fatalf("another node: %d", rec.Code)
	}
	st, err := os.Stat(filepath.Join(e.dir, "cache.db"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", st.Mode(), err)
	}
}

func TestRefusedTokenRequestIsPassedOn(t *testing.T) {
	e := newEnv(t)
	tr := podTokenRequest("uid-1", 3607)
	e.mustToken(tr)
	for _, code := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		e.api.writeStatus = code
		if got, _ := e.requestToken(tokenOfA, tr); got != code {
			t.Errorf("%d for the apiserver's %d", got, code)
		}
	}
	e.api.writeStatus = 0
	// Not for a pod, or unreadable: the apiserver's to answer, and nothing to keep.
	for body, want := range map[string]int{
		`{"kind":"TokenRequest","apiVersion":"authentication.k8s.io/v1","spec":{"expirationSeconds":600}}`: http.StatusCreated,
		"x": http.StatusBadRequest,
	} {
		rec := e.kubelet(http.MethodPost, tokenOfA, mediaJSON, strings.NewReader(body))
		if rec.Code != want {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
	if rec := e.kubelet(http.MethodPost, tokenOfA, mediaJSON, bytes.NewReader(make([]byte, maxTokenRequest+1))); rec.Code != http.StatusBadRequest {
		t.Errorf("too large: %d", rec.Code)
	}
	if tokens, _ := records[string, issuedToken](e.store, bucketIssued); len(tokens) != 1 {
		t.Errorf("kept %d tokens", len(tokens))
	}
}

func TestTokensGoWithTheirPod(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, func(c *Config) { c.Now = clk.Now })
	kept := func() (uids string) {
		e.cache.dropGoneTokens(t.Context())
		tokens, err := records[string, issuedToken](e.store, bucketIssued)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range slices.Sorted(maps.Keys(tokens)) {
			uids += string(tokens[k].Pod) + " "
		}
		return uids
	}
	e.mustToken(podTokenRequest("uid-p1", 3607))
	e.mustToken(podTokenRequest("uid-p2", 3607))
	if got := kept(); got != "uid-p1 uid-p2 " {
		t.Fatalf("with no set of pods: %s", got)
	}
	p1, p2 := pod("default", "p1", "edge-0001", nil), pod("default", "p2", "edge-0001", nil)
	e.api.put(p1)
	e.api.put(p2)
	defer e.kubeletWatch(kubeletPods + "&watch=1")()
	e.waitWatches(1)
	if got := kept(); got != "uid-p1 uid-p2 " {
		t.Fatalf("both pods are there: %s", got)
	}
	e.api.remove(p1)
	waitFor(t, 10*time.Second, "p1's token to go", func() bool { return kept() == "uid-p2 " })
	clk.SetTime(clk.Now().Add(366 * 24 * time.Hour))
	e.cache.prune(e.cache.ctx)
	if got := kept(); got != "" {
		t.Fatalf("expired: %s", got)
	}
	e.stop()
	if pods, err := e.cache.kubeletPods(); err == nil || pods != nil {
		t.Fatalf("from a store that fails: %v %v", pods, err)
	}
}

func object(apiVersion, kind, ns, name string, obj runtime.Object) runtime.Object {
	obj.(interface{ SetNamespace(string) }).SetNamespace(ns)
	obj.(interface{ SetName(string) }).SetName(name)
	obj.GetObjectKind().SetGroupVersionKind(schema.FromAPIVersionAndKind(apiVersion, kind))
	return obj
}

// kubeletReads are the reads of a kubelet of v1.37 from its start until its pods run, but for
// features off by default and SelfSubjectAccessReviews. Lists stand for informers.
var kubeletReads = []struct {
	path string
	list bool
	want string // a name in the answer
}{
	{"/api/v1/nodes?fieldSelector=metadata.name%3Dedge-0001", true, "edge-0001"}, // the pod source waits for it
	{kubeletPods, true, "p1"},
	{"/api/v1/services?fieldSelector=spec.clusterIP%21%3DNone", true, "svc"}, // no container starts without
	{"/apis/node.k8s.io/v1/runtimeclasses?", true, "gvisor"},
	{"/apis/storage.k8s.io/v1/csidrivers?", true, "csi.example"},
	{"/api/v1/namespaces/default/configmaps?fieldSelector=metadata.name%3Dkube-root-ca.crt", true, "kube-root-ca.crt"},
	{"/api/v1/namespaces/default/secrets?fieldSelector=metadata.name%3Dpull", true, "pull"},
	{"/apis/storage.k8s.io/v1/csinodes/edge-0001?resourceVersion=0", false, "edge-0001"},
	{"/apis/storage.k8s.io/v1/csinodes/edge-0001", false, "edge-0001"},
	{"/api/v1/nodes/edge-0001?resourceVersion=0", false, "edge-0001"},
	{"/api/v1/nodes/edge-0001", false, "edge-0001"},
	{"/api/v1/namespaces/default/pods/p1", false, "p1"}, // the status manager
	{"/api/v1/namespaces/default/persistentvolumeclaims/data", false, "data"},
	{"/api/v1/persistentvolumes/pv-1", false, "pv-1"},
	{"/apis/storage.k8s.io/v1/volumeattachments/csi-1", false, "csi-1"},
	{"/apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/edge-0001", false, "edge-0001"},
}

func putKubeletObjects(e *env) {
	e.api.put(&corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}, ObjectMeta: metav1.ObjectMeta{Name: "edge-0001"}})
	e.api.put(pod("default", "p1", "edge-0001", nil))
	svc := object("v1", "Service", "default", "svc", &corev1.Service{Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.1"}})
	e.api.put(svc)
	e.api.put(object("v1", "Service", "default", "headless", &corev1.Service{Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone}}))
	e.api.put(object("node.k8s.io/v1", "RuntimeClass", "", "gvisor", &nodev1.RuntimeClass{Handler: "runsc"}))
	e.api.put(object("storage.k8s.io/v1", "CSIDriver", "", "csi.example", &storagev1.CSIDriver{}))
	e.api.put(object("storage.k8s.io/v1", "CSINode", "", "edge-0001", &storagev1.CSINode{}))
	e.api.put(object("storage.k8s.io/v1", "VolumeAttachment", "", "csi-1", &storagev1.VolumeAttachment{}))
	e.api.put(configMap("default", "kube-root-ca.crt", map[string]string{"ca.crt": "x"}))
	e.api.put(object("v1", "Secret", "default", "pull", &corev1.Secret{}))
	e.api.put(object("v1", "PersistentVolumeClaim", "default", "data", &corev1.PersistentVolumeClaim{}))
	e.api.put(object("v1", "PersistentVolume", "", "pv-1", &corev1.PersistentVolume{}))
	e.api.put(object("coordination.k8s.io/v1", "Lease", "kube-node-lease", "edge-0001", &coordinationv1.Lease{}))
}

// kubeletStarts makes a kubelet's reads, its informers with a list and with a watch of all.
func kubeletStarts(e *env) {
	e.t.Helper()
	for _, r := range kubeletReads {
		path := r.path
		if r.list {
			path += "&limit=500&resourceVersion=0"
		}
		rec := e.kubelet(http.MethodGet, path, storageAccept, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != mediaProto || !bytes.Contains(rec.Body.Bytes(), []byte(r.want)) {
			e.t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
		if bytes.Contains(rec.Body.Bytes(), []byte("headless")) {
			e.t.Errorf("%s: a headless Service", path)
		}
		if !r.list {
			continue
		}
		path = r.path + "&watch=true&allowWatchBookmarks=true&sendInitialEvents=true&resourceVersionMatch=NotOlderThan&timeoutSeconds=1"
		rec = e.kubelet(http.MethodGet, path, storageAccept+";stream=watch", nil)
		if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(r.want)) ||
			!bytes.Contains(rec.Body.Bytes(), []byte(metav1.InitialEventsAnnotationKey)) {
			e.t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestKubeletStartsOffline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, knowsOffline)
		defer e.stop()
		putKubeletObjects(e)
		kubeletStarts(e)
		tr := podTokenRequest("uid-p1", 3607)
		issued := e.mustToken(tr)
		e.tun.set(true)
		e.restart()
		kubeletStarts(e)
		if got := e.mustToken(tr); got.Status.Token != issued.Status.Token {
			t.Error("another token")
		}
		for _, w := range [][2]string{
			{http.MethodPost, "/api/v1/nodes"},
			{http.MethodPatch, "/api/v1/nodes/edge-0001/status?fieldManager=kubelet"},
			{http.MethodPatch, "/api/v1/namespaces/default/pods/p1/status"},
			{http.MethodPut, "/apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/edge-0001"},
			{http.MethodPost, "/api/v1/namespaces/default/events"},
			{http.MethodPost, "/apis/authentication.k8s.io/v1/tokenreviews"},
			{http.MethodDelete, "/api/v1/namespaces/default/pods/p1"},
		} {
			rec := e.kubelet(w[0], w[1], storageAccept, strings.NewReader("{}"))
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" {
				t.Errorf("%s %s: %d %v", w[0], w[1], rec.Code, rec.Header())
			}
		}
		n := len(e.api.requests(http.MethodPatch, "/"))
		e.tun.set(false)
		time.Sleep(time.Hour)
		if got := len(e.api.requests(http.MethodPatch, "/")) - n; got != 0 {
			t.Errorf("%d writes replayed", got)
		}
	})
}

func TestCSINodeIsKeptAsWritten(t *testing.T) {
	const path = "/apis/storage.k8s.io/v1/csinodes"
	e := newEnv(t)
	put := func(plugins string) {
		e.api.put(object("storage.k8s.io/v1", "CSINode", "", "edge-0001",
			&storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"plugins": plugins}}}))
	}
	offline := func(want int, plugins string) {
		t.Helper()
		e.tun.set(true)
		defer e.tun.set(false)
		rec := e.kubelet(http.MethodGet, path+"/edge-0001", mediaJSON, nil)
		if rec.Code != want || !strings.Contains(rec.Body.String(), plugins) {
			t.Fatalf("offline: %d %s, want %q", rec.Code, rec.Body, plugins)
		}
	}
	if rec := e.kubelet(http.MethodGet, path+"/edge-0001", mediaProto, nil); rec.Code != http.StatusNotFound {
		t.Fatal(rec.Code)
	}
	for _, w := range [][2]string{{http.MethodPost, path}, {http.MethodPut, path + "/edge-0001"}, {http.MethodPut, path + "/edge-0001/status"}} {
		put(w[0] + w[1]) // the fake answers a write with what is there
		rec := e.kubelet(w[0], w[1], mediaProto, strings.NewReader("{}"))
		if rec.Code/100 != 2 || !strings.Contains(rec.Body.String(), w[0]+w[1]) {
			t.Fatalf("%v: %d %s", w, rec.Code, rec.Body)
		}
		offline(http.StatusOK, w[0]+w[1])
	}
	e.api.restore(1)
	put("restored")
	if rec := e.kubelet(http.MethodPut, path+"/edge-0001", mediaProto, strings.NewReader("{}")); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	offline(http.StatusOK, "restored")
	if rec := e.kubelet(http.MethodDelete, path+"/edge-0001", mediaProto, nil); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	offline(http.StatusServiceUnavailable, "")
}

func TestPruneKeepsWhatTheKubeletMayStillRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := clocktesting.NewFakePassiveClock(time.Now())
		e := newPipeEnv(t, func(c *Config) {
			c.Retention, c.Now, c.Offline = 10*time.Hour, clk.Now, c.Transport.(*fakeTunnel).down.Load
		})
		defer e.stop()
		putKubeletObjects(e)
		kubeletStarts(e)
		e.api.denyFor(kubeletUser, "get", "/v1/persistentvolumes")
		e.api.remove(object("v1", "PersistentVolumeClaim", "default", "data", &corev1.PersistentVolumeClaim{}))
		e.api.remove(object("v1", "Secret", "default", "pull", &corev1.Secret{}))
		time.Sleep(time.Minute) // the watches end
		e.passOnline(clk, 12*time.Hour)

		prune := func() string {
			e.cache.prune(e.cache.ctx)
			ms, err := e.store.metas(kubeletUser)
			if err != nil {
				t.Fatal(err)
			}
			var paths []string
			for _, m := range ms {
				paths = append(paths, m.Selector.path())
			}
			return strings.Join(paths, "\n")
		}
		e.tun.set(true)
		all := prune()
		e.tun.set(false)
		got := prune()
		for path, want := range map[string]bool{
			"/persistentvolumes/pv-1": false, "/persistentvolumeclaims/data": false, "/secrets": false,
			"/csinodes/edge-0001": true, "/volumeattachments/csi-1": true, "/api/v1/services": true, "/namespaces/default/configmaps": true,
		} {
			if !strings.Contains(all, path) {
				t.Errorf("%s dropped offline", path)
			}
			if strings.Contains(got, path) != want {
				t.Errorf("%s kept: %v", path, !want)
			}
		}
	})
}

func TestStoreIsMadePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if s, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

// Two months without the core with reboots, and then until the tokens expire.
func TestLongOffline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const day = 24 * time.Hour
		e := newPipeEnv(t, func(c *Config) {
			knowsOffline(c)
			c.MaxBackoff = 6 * time.Hour
		})
		defer e.stop()
		putKubeletObjects(e)
		for _, name := range []string{"stays", "goes"} {
			e.api.put(configMap("kube-system", name, nil))
		}
		running, gone := podTokenRequest("uid-p1", 3607), podTokenRequest("uid-gone", 3607)
		goner := pod("default", "gone", "edge-0001", nil)
		e.api.put(goner)
		foreign := satokentest.New(t).Token(userA, time.Now().Add(1000*day))
		short := e.api.issuer.Token(userA, time.Now().Add(6*time.Hour))
		e.accept(short, userA)
		const userB = "system:serviceaccount:kube-system:b"
		once := e.api.issuer.Token(userB, time.Now().Add(1000*day)) // reads but once
		e.accept(once, userB)
		e.expect(http.StatusOK, once, configMaps)

		// The kubelet runs, and a pod with a default token watches ConfigMaps.
		stopKubelet := e.kubeletWatch(kubeletPods + "&watch=1")
		kubeletStarts(e)
		mounted := e.mustToken(running).Status.Token
		e.mustToken(gone)
		e.expect(http.StatusOK, short, configMaps)
		e.expect(http.StatusOK, mounted, configMaps)
		w := e.watch(mounted, configMaps+"?watch=1&resourceVersion=0")
		w.next()
		w.next()
		time.Sleep(time.Minute)
		unseen := e.api.issuer.Token(userA, time.Now().Add(1000*day))

		start := time.Now()
		e.tun.set(true)
		// What happens in the cluster meanwhile.
		e.api.remove(configMap("kube-system", "goes", nil))
		e.api.remove(goner)
		e.api.put(configMap("kube-system", "new", nil))
		e.api.compact()

		check := func(at time.Duration) {
			t.Helper()
			time.Sleep(time.Until(start.Add(at)))
			kubeletStarts(e)
			restarted := e.mustToken(running).Status.Token // a pod restarted now mounts it
			if restarted != mounted {
				t.Fatalf("after %s: another token", at)
			}
			for _, tok := range []string{restarted, unseen} {
				if body := e.expect(http.StatusOK, tok, configMaps); !bytes.Contains(body, []byte(`"goes"`)) || bytes.Contains(body, []byte(`"new"`)) {
					t.Fatalf("after %s: %s", at, body)
				}
				late := e.watch(tok, configMaps+"?watch=1")
				late.next()
				late.next()
				late.stop()
			}
			e.expect(http.StatusUnauthorized, foreign, configMaps)
			want := http.StatusOK
			if at > 6*time.Hour {
				want = http.StatusUnauthorized
			}
			e.expect(want, short, configMaps)
			resp, _ := e.do(http.MethodPatch, mounted, configMaps+"/stays", mediaJSON, strings.NewReader("{}"))
			if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
				t.Fatalf("after %s: write %d", at, resp.StatusCode)
			}
		}
		check(time.Hour)
		check(day)
		off := func(until time.Duration) { // for the most of it, or the test takes minutes
			t.Helper()
			stopKubelet()
			e.stop()
			time.Sleep(time.Until(start.Add(until)))
			e.start()
			stopKubelet = e.kubeletWatch(kubeletPods + "&watch=1")
		}
		off(29 * day)
		check(29*day + 5*time.Minute)
		check(31 * day)
		off(60 * day)
		check(60*day + 5*time.Minute)
		if n := len(e.api.requests(http.MethodPatch, "/")); n != 0 {
			t.Fatalf("%d writes got through", n)
		}

		w = e.watch(mounted, configMaps+"?watch=1&resourceVersion=0")
		w.next()
		w.next()
		e.tun.set(false)
		time.Sleep(7 * time.Hour) // more than MaxBackoff, and long enough to drop what is old
		seen := map[string]string{}
		for range 2 {
			ev := w.next()
			seen[eventMeta(t, ev).Name] = ev.Type
		}
		if seen["goes"] != "DELETED" || seen["new"] != "ADDED" {
			t.Fatalf("after the reconnect: %v", seen)
		}
		if body := e.expect(http.StatusOK, mounted, configMaps); bytes.Contains(body, []byte(`"goes"`)) {
			t.Fatalf("deleted meanwhile, but there: %s", body)
		}
		time.Sleep(2 * time.Minute)
		e.tun.set(true)
		e.expect(http.StatusNotFound, mounted, configMaps+"/goes")
		if rec := e.kubelet(http.MethodGet, kubeletPods, mediaJSON, nil); strings.Contains(rec.Body.String(), `"gone"`) {
			t.Fatal("the deleted pod is there")
		}
		e.mustToken(running)
		e.expect(http.StatusOK, once, configMaps)
		if code, _ := e.requestToken(tokenOfA, gone); code != http.StatusServiceUnavailable {
			t.Fatalf("the deleted pod's token: %d", code)
		}

		w.stop()
		off(366 * day)
		e.expect(http.StatusUnauthorized, mounted, configMaps)
		if code, _ := e.requestToken(tokenOfA, running); code != http.StatusServiceUnavailable {
			t.Fatalf("an expired token: %d", code)
		}
		e.expect(http.StatusOK, unseen, configMaps)
		kubeletStarts(e)
		stopKubelet()
	})
}

func TestOnlineTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	open := func() *Store {
		t.Helper()
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	now := time.Now()
	see := func(after time.Duration) {
		t.Helper()
		now = now.Add(after)
		if err := s.SeenOnline(now); err != nil {
			t.Fatal(err)
		}
	}
	see(0)
	start := s.Online(now)
	passed := func(want time.Duration) {
		t.Helper()
		if got := s.Online(now).Sub(start); got != want {
			t.Fatalf("%s online, want %s", got, want)
		}
	}
	see(time.Hour)
	passed(time.Hour)
	now = now.Add(60 * 24 * time.Hour) // offline
	passed(3 * time.Hour)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	passed(3 * time.Hour)
	see(0)
	passed(3 * time.Hour)
	see(2 * time.Hour)
	passed(5 * time.Hour)
	see(-24 * time.Hour) // the clock is set back
	passed(5 * time.Hour)
	see(24 * time.Hour)
	passed(7 * time.Hour)
	s.Close()
}

// What answers a list offline must be a set that the watch after it can go on from.
func TestListFromWiderSetOffline(t *testing.T) {
	const label = "/api/v1/namespaces/kube-system/configmaps?labelSelector=app%3Dx"
	for _, listedBefore := range []bool{false, true} {
		e := newEnv(t, knowsOffline)
		tok := e.token("kube-system:a")
		if listedBefore {
			e.expect(http.StatusOK, tok, label)
		}
		cm := configMap("kube-system", "one", nil)
		cm.Labels = map[string]string{"app": "x"}
		e.api.put(cm)
		e.api.put(configMap("kube-system", "two", nil))
		e.expect(http.StatusOK, tok, configMaps)
		e.tun.set(true)
		for range 2 {
			body := e.expect(http.StatusOK, tok, label)
			if !bytes.Contains(body, []byte(`"one"`)) || bytes.Contains(body, []byte(`"two"`)) {
				t.Fatalf("%s", body)
			}
			var l metav1.PartialObjectMetadataList
			if err := json.Unmarshal(body, &l); err != nil {
				t.Fatal(err)
			}
			w := e.watch(tok, label+"&watch=1&allowWatchBookmarks=true&resourceVersion="+l.ResourceVersion)
			if w.resp.StatusCode != http.StatusOK {
				t.Fatalf("listed before %v: watch from %s: %d", listedBefore, l.ResourceVersion, w.resp.StatusCode)
			}
			w.stop()
			e.restart()
		}
		e.tun.set(false)
		w := e.watch(tok, label+"&watch=1")
		w.next()
		cm.Name = "three"
		e.api.put(cm)
		if ev := w.next(); ev.Type != "ADDED" {
			t.Fatalf("back online: %+v", ev)
		}
	}
}
