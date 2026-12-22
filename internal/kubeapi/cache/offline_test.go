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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	if d := long.Status.ExpirationTimestamp.Sub(clk.Now()); d > 2*time.Hour {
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
	if tokens, _ := e.store.issuedTokens(); len(tokens) != 1 {
		t.Errorf("kept %d tokens", len(tokens))
	}
}

func TestTokensGoWithTheirPod(t *testing.T) {
	clk := clocktesting.NewFakePassiveClock(time.Now())
	e := newEnv(t, func(c *Config) { c.Now = clk.Now })
	kept := func() (uids string) {
		e.cache.dropGoneTokens(t.Context())
		tokens, err := e.store.issuedTokens()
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
