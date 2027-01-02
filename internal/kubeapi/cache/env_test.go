package cache

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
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
	tun   *fakeTunnel
	dir   string
	store *Store
	cache *Cache
	local *httptest.Server
	cfg   func(*Config)
	// pipes has the connections in memory, for tests with a fake clock.
	pipes  bool
	client *http.Client // of the local server
}

func newEnv(t *testing.T, cfg ...func(*Config)) *env {
	t.Helper()
	return startEnv(&env{t: t, api: newFakeAPI(t), dir: t.TempDir()}, cfg...)
}

// newPipeEnv returns an env that can live in a synctest bubble.
func newPipeEnv(t *testing.T, cfg ...func(*Config)) *env {
	t.Helper()
	return startEnv(&env{t: t, api: newFakeAPI(t), dir: t.TempDir(), pipes: true}, cfg...)
}

func startEnv(e *env, cfg ...func(*Config)) *env {
	t := e.t
	t.Helper()
	e.cfg = func(c *Config) {
		for _, fn := range cfg {
			fn(c)
		}
	}
	var upstream *http.Transport
	e.up, upstream = e.serve(e.api)
	t.Cleanup(e.up.Close)
	e.tun = newTunnel(upstream)
	e.start()
	t.Cleanup(e.stop)
	return e
}

// serve starts a server, and returns it with a transport to it.
func (e *env) serve(h http.Handler) (*httptest.Server, *http.Transport) {
	srv := httptest.NewUnstartedServer(h)
	tr := &http.Transport{}
	if e.pipes {
		srv.Listener.Close()
		l := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
		srv.Listener, tr.DialContext = l, l.dial
	}
	srv.Start()
	e.t.Cleanup(tr.CloseIdleConnections)
	return srv, tr
}

// pipeListener accepts the connections that dial makes.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	here, there := net.Pipe()
	select {
	case l.conns <- there:
		return here, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }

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
	var local *http.Transport
	e.local, local = e.serve(e.cache)
	e.client = &http.Client{Transport: local}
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
	return e.clientsetOf(token, storageAccept, mediaProto)
}

func (e *env) clientsetOf(token, accept, contentType string) *kubernetes.Clientset {
	e.t.Helper()
	cfg := &rest.Config{Host: e.local.URL, BearerToken: token,
		ContentConfig: rest.ContentConfig{
			AcceptContentTypes: accept,
			ContentType:        contentType,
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
	resp, err := e.client.Do(req)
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
	waitFor(e.t, 10*time.Second, "upstream watches", func() bool { return len(e.api.openWatches()) == n })
}

// onlyWatch waits for an upstream watch, and fails if there is another.
func (e *env) onlyWatch() {
	e.t.Helper()
	e.waitWatches(1)
	for k, n := range e.api.openWatches() {
		if n != 1 {
			e.t.Fatalf("%s: %d upstream watches", k, n)
		}
	}
}

// localWatch is a JSON watch stream from the cache.
type localWatch struct {
	t      *testing.T
	resp   *http.Response
	stop   func()
	events chan metav1.WatchEvent
}

func (e *env) watch(token, path string) *localWatch {
	e.t.Helper()
	// Cancelled, not closed: a Close would wait for the reader below, unseen by synctest.
	ctx, stop := context.WithCancel(context.Background())
	e.t.Cleanup(stop)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.local.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	w := &localWatch{t: e.t, resp: resp, stop: stop, events: make(chan metav1.WatchEvent, 100)}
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
	case <-time.After(10 * time.Second):
		w.t.Fatal("no watch event")
	}
	return metav1.WatchEvent{}
}

// expect fails unless the next events are want, as "TYPE name", "BOOKMARK" or "GONE".
func (w *localWatch) expect(want ...string) {
	w.t.Helper()
	for _, want := range want {
		ev := w.next()
		got := ev.Type
		if isGone(ev) {
			got = "GONE"
		} else if ev.Type != "BOOKMARK" && ev.Type != "ERROR" {
			got += " " + eventMeta(w.t, ev).Name
		}
		if got != want {
			w.t.Fatalf("got %s %s, want %s", got, ev.Object.Raw, want)
		}
	}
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

// isGone reports whether ev tells a client to list again.
func isGone(ev metav1.WatchEvent) bool {
	return ev.Type == "ERROR" && strings.Contains(string(ev.Object.Raw), `"code":410`)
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
