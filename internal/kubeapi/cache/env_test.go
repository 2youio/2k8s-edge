package cache

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	kubeletUser = "system:node:edge-0001"
	userA       = "system:serviceaccount:kube-system:a"
	configMaps  = "/api/v1/namespaces/kube-system/configmaps"
)

// env is a fake apiserver behind a cuttable tunnel, and a Cache in front of it.
type env struct {
	t     *testing.T
	api   *fakeAPI
	up    *httptest.Server
	tun   *tunnel
	dir   string
	store *Store
	cache *Cache
	local *httptest.Server
	cfg   func(*Config)
}

func newEnv(t *testing.T, cfg ...func(*Config)) *env {
	t.Helper()
	e := &env{t: t, api: newFakeAPI(), dir: t.TempDir()}
	e.cfg = func(*Config) {}
	if len(cfg) > 0 {
		e.cfg = cfg[0]
	}
	e.up = httptest.NewServer(e.api)
	t.Cleanup(e.up.Close)
	e.tun = newTunnel(http.DefaultTransport)
	e.start()
	t.Cleanup(e.stop)
	return e
}

func (e *env) start() {
	e.t.Helper()
	var err error
	if e.store, err = OpenStore(filepath.Join(e.dir, "cache.db")); err != nil {
		e.t.Fatal(err)
	}
	u, _ := url.Parse(e.up.URL)
	cfg := Config{
		Server: u, Transport: e.tun, Store: e.store,
		KubeletTransport: e.tun.with(http.Header{"X-Fake-Cert": {kubeletUser}}),
		KubeletName:      func() (string, error) { return kubeletUser, nil },
		MinBackoff:       10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		Linger: 50 * time.Millisecond, Logf: e.t.Logf,
	}
	e.cfg(&cfg)
	if e.cache, err = New(cfg); err != nil {
		e.t.Fatal(err)
	}
	e.local = httptest.NewServer(e.cache)
}

func (e *env) stop() {
	if e.local == nil {
		return
	}
	e.local.CloseClientConnections()
	e.local.Close()
	e.cache.Close()
	e.store.Close()
	e.local = nil
}

// restart stops and starts the cache on the same store file.
func (e *env) restart() {
	e.stop()
	e.start()
}

// selections counts the cache's selections in memory.
func (e *env) selections() int {
	e.cache.mu.Lock()
	defer e.cache.mu.Unlock()
	return len(e.cache.sels)
}

// clock is a Config.Now that runs ahead of the real one.
type clock struct{ ahead atomic.Int64 }

func (c *clock) now() time.Time          { return time.Now().Add(time.Duration(c.ahead.Load())) }
func (c *clock) set(ahead time.Duration) { c.ahead.Store(int64(ahead)) }

// token returns a ServiceAccount token the fake apiserver accepts.
func (e *env) token(sa string) string {
	tok := jwt(map[string]any{"iss": "https://kubernetes.default.svc", "sub": "system:serviceaccount:" + sa,
		"exp": time.Now().Add(time.Hour).Unix()})
	e.accept(tok, "system:serviceaccount:"+sa)
	return tok
}

// accept makes tok a token of user at the fake apiserver, "" to refuse it.
func (e *env) accept(tok, user string) {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	e.api.users[tok] = user
}

func jwt(claims map[string]any) string {
	enc := base64.RawURLEncoding
	payload, _ := json.Marshal(claims)
	return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString(payload) + ".sig"
}

// clientset is a client-go client of the cache asking protobuf first.
func (e *env) clientset(token string) *kubernetes.Clientset {
	cfg := &rest.Config{Host: e.local.URL, BearerToken: token,
		ContentConfig: rest.ContentConfig{
			AcceptContentTypes: storageAccept,
			ContentType:        mediaProto,
		}}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	return cs
}

// do sends a request to the cache and returns the answer and its body.
func (e *env) do(method, token, path, accept string, body io.Reader, header ...string) (*http.Response, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.local.URL+path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func (e *env) get(token, path, accept string) (*http.Response, []byte) {
	e.t.Helper()
	return e.do(http.MethodGet, token, path, accept, nil)
}

// expect sends a JSON GET, checks its status code and returns the body.
func (e *env) expect(code int, token, path string) []byte {
	e.t.Helper()
	resp, body := e.get(token, path, mediaJSON)
	if resp.StatusCode != code {
		e.t.Fatalf("%s: %d, want %d: %s", path, resp.StatusCode, code, body)
	}
	return body
}

// waitWatches waits until n upstream watches are open.
func (e *env) waitWatches(n int) {
	e.t.Helper()
	waitFor(e.t, 2*time.Second, "upstream watches", func() bool { return len(e.api.openWatches()) == n })
}

// localWatch is a JSON watch stream from the cache.
type localWatch struct {
	t      *testing.T
	resp   *http.Response
	events chan metav1.WatchEvent
}

func (e *env) watch(token, path string) *localWatch {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.local.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	w := &localWatch{t: e.t, resp: resp, events: make(chan metav1.WatchEvent, 100)}
	e.t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		close(w.events)
		w.t.Logf("watch %s: %d %s", path, resp.StatusCode, data)
		return w
	}
	go func() {
		defer close(w.events)
		dec := json.NewDecoder(resp.Body)
		for {
			var ev metav1.WatchEvent
			if dec.Decode(&ev) != nil {
				return
			}
			w.events <- ev
		}
	}()
	return w
}

// next returns the next event.
func (w *localWatch) next() metav1.WatchEvent {
	w.t.Helper()
	select {
	case ev, ok := <-w.events:
		if !ok {
			w.t.Fatal("watch ended")
		}
		return ev
	case <-time.After(3 * time.Second):
		w.t.Fatal("no watch event")
	}
	return metav1.WatchEvent{}
}

// expectNone fails if an event arrives within d.
func (w *localWatch) expectNone(d time.Duration) {
	w.t.Helper()
	select {
	case ev, ok := <-w.events:
		if ok {
			w.t.Fatalf("unexpected event %s %s", ev.Type, ev.Object.Raw)
		}
	case <-time.After(d):
	}
}

// eventMeta decodes the name and resourceVersion of a JSON watch event's object.
func eventMeta(t *testing.T, ev metav1.WatchEvent) metav1.ObjectMeta {
	t.Helper()
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(ev.Object.Raw, &obj); err != nil {
		t.Fatal(err)
	}
	return obj.Metadata
}

func configMap(ns, name string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Data: data}
}

func pod(ns, name, node string, lbls map[string]string) *corev1.Pod {
	return &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: lbls},
		Spec:       corev1.PodSpec{NodeName: node}}
}

// waitFor polls cond until it holds or fails after timeout.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
