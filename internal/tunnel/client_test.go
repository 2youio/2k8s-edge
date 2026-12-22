package tunnel

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// fakeHub accepts tunnels and hands their sessions to the test.
type fakeHub struct {
	srv      *httptest.Server
	sessions chan *yamux.Session
	auth     atomic.Value // last Authorization header
	tlsCfg   *tls.Config  // for clients
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	ca := tunneltest.NewCA(t, "hub-ca")
	h := &fakeHub{sessions: make(chan *yamux.Session, 8)}
	h.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.auth.Store(r.Header.Get("Authorization"))
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		s, err := ServerSession(conn)
		if err != nil {
			return
		}
		h.sessions <- s
		<-s.CloseChan()
	}))
	h.srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.Issue(t, tunneltest.Localhost("hub")).TLS}}
	h.srv.StartTLS()
	t.Cleanup(h.srv.Close)
	h.tlsCfg = &tls.Config{RootCAs: ca.Pool()}
	return h
}

func (h *fakeHub) url() string { return "wss://" + h.srv.Listener.Addr().String() + Path }

func (h *fakeHub) next(t *testing.T) *yamux.Session {
	t.Helper()
	select {
	case s := <-h.sessions:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no tunnel")
		return nil
	}
}

func TestDialWebSocket(t *testing.T) {
	h := newFakeHub(t)
	conn, err := DialWebSocket(context.Background(), DialOptions{URL: h.url(), TLSConfig: h.tlsCfg})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ClientSession(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := h.next(t)
	go serveEcho(s)
	st, err := Open(context.Background(), c, Header{Target: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.Write([]byte("abc"))
	buf := make([]byte, 3)
	if _, err := io.ReadFull(st, buf); err != nil || string(buf) != "abc" {
		t.Fatalf("%q %v", buf, err)
	}
}

func TestDialWebSocketUntrustedHub(t *testing.T) {
	h := newFakeHub(t)
	other := tunneltest.NewCA(t, "other")
	_, err := DialWebSocket(context.Background(), DialOptions{URL: h.url(), TLSConfig: &tls.Config{RootCAs: other.Pool()}})
	if err == nil {
		t.Fatal("dialled a hub of an untrusted CA")
	}
}

func TestDialWebSocketHTTPError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := DialWebSocket(context.Background(), DialOptions{
		URL:       "wss://" + srv.Listener.Addr().String() + Path,
		TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
	})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want 401, got %v", err)
	}
}

func TestUpgradeRequiresSubprotocol(t *testing.T) {
	h := newFakeHub(t)
	tr := &http.Transport{TLSClientConfig: h.tlsCfg}
	c, _, err := websocket.Dial(context.Background(), h.url(), &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr}})
	if err == nil {
		_, _, err = c.Read(context.Background())
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("want policy violation, got %v", err)
		}
	}
	select {
	case <-h.sessions:
		t.Fatal("tunnel without subprotocol accepted")
	default:
	}
}

// connectProxy is an HTTP proxy that serves CONNECT only.
func connectProxy(t *testing.T, used *atomic.Bool) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		used.Store(true)
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			up.Close()
			return
		}
		if n := rw.Reader.Buffered(); n > 0 {
			b, _ := rw.Reader.Peek(n)
			_, _ = up.Write(b)
		}
		Splice(c, up, nil, nil)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u
}

func TestDialThroughHTTPProxy(t *testing.T) {
	h := newFakeHub(t)
	var used atomic.Bool
	proxy := connectProxy(t, &used)
	conn, err := DialWebSocket(context.Background(), DialOptions{URL: h.url(), TLSConfig: h.tlsCfg, Proxy: http.ProxyURL(proxy)})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if !used.Load() {
		t.Fatal("proxy not used")
	}
}

func newTestClient(t *testing.T, h *fakeHub, cfg ClientConfig) (*Client, context.CancelFunc) {
	t.Helper()
	cfg.Dial = DialOptions{URL: h.url(), TLSConfig: h.tlsCfg}
	cfg.MinBackoff, cfg.MaxBackoff = 5*time.Millisecond, 20*time.Millisecond
	c := NewClient(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return c, cancel
}

func TestClientOpenAndReconnect(t *testing.T) {
	h := newFakeHub(t)
	c, _ := newTestClient(t, h, ClientConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	opened := make(chan error, 1)
	go func() { // Open waits for the tunnel
		st, err := c.Open(ctx, "echo")
		if err == nil {
			st.Close()
		}
		opened <- err
	}()
	s := h.next(t)
	go serveEcho(s)
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	if !c.Connected() {
		t.Fatal("not connected")
	}
	if _, err := c.Open(ctx, "nope"); !errors.Is(err, ErrRefused) {
		t.Fatalf("want refusal, got %v", err)
	}

	s.Close() // the hub goes away; the client must come back
	s2 := h.next(t)
	go serveEcho(s2)
	st, err := c.Open(ctx, "echo")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}

func TestClientOpenContextEnds(t *testing.T) {
	c := NewClient(ClientConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Open(ctx, "echo"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if c.Connected() {
		t.Fatal("connected without Run")
	}
}

func TestClientServesHubStreams(t *testing.T) {
	h := newFakeHub(t)
	newTestClient(t, h, ClientConfig{Handlers: map[string]StreamHandler{
		TargetKubelet: func(_ Header, conn net.Conn) {
			if Admit(conn) == nil {
				_, _ = io.Copy(conn, conn)
			}
			conn.Close()
		},
	}})
	s := h.next(t)
	ctx := context.Background()
	st, err := Open(ctx, s, Header{Target: TargetKubelet})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.Write([]byte("k"))
	buf := make([]byte, 1)
	if _, err := io.ReadFull(st, buf); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, s, Header{Target: "shell"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("unknown target: %v", err)
	}
	raw, _ := s.OpenStream() // a stream without a header is dropped
	_, _ = raw.Write([]byte{0xff, 0xff})
	if _, err := bufio.NewReader(raw).ReadByte(); err == nil {
		t.Fatal("headerless stream served")
	}
}

func TestClientSendsToken(t *testing.T) {
	h := newFakeHub(t)
	newTestClient(t, h, ClientConfig{Token: func() (string, error) { return "abc.def", nil }})
	h.next(t)
	if got := h.auth.Load(); got != "Bearer abc.def" {
		t.Fatalf("Authorization %q", got)
	}
}

func TestClientNoTokenHeaderWhenEmpty(t *testing.T) {
	h := newFakeHub(t)
	newTestClient(t, h, ClientConfig{Token: func() (string, error) { return "", nil }})
	h.next(t)
	if got := h.auth.Load(); got != "" {
		t.Fatalf("Authorization %q", got)
	}
}

func TestClientTokenErrorRetries(t *testing.T) {
	h := newFakeHub(t)
	var calls atomic.Int32
	newTestClient(t, h, ClientConfig{Token: func() (string, error) {
		if calls.Add(1) < 3 {
			return "", errors.New("not yet")
		}
		return "t", nil
	}})
	h.next(t)
	if calls.Load() < 3 {
		t.Fatalf("calls %d", calls.Load())
	}
}

func TestKeyPairLoaderReloads(t *testing.T) {
	ca := tunneltest.NewCA(t, "ca")
	dir := t.TempDir()
	a := ca.Issue(t, tunneltest.Leaf{CN: "a"})
	cert := tunneltest.Write(t, dir, "c.pem", a.CertPEM)
	key := tunneltest.Write(t, dir, "k.pem", a.KeyPEM)
	load := KeyPairLoader(cert, key)
	c1, err := load()
	if err != nil {
		t.Fatal(err)
	}
	if c2, _ := load(); c2 != c1 {
		t.Fatal("reloaded without change")
	}
	b := ca.Issue(t, tunneltest.Leaf{CN: "b"})
	tunneltest.Write(t, dir, "c.pem", b.CertPEM)
	tunneltest.Write(t, dir, "k.pem", b.KeyPEM)
	later := time.Now().Add(time.Minute)
	_ = os.Chtimes(cert, later, later)
	c3, err := load()
	if err != nil {
		t.Fatal(err)
	}
	if string(c3.Certificate[0]) == string(c1.Certificate[0]) {
		t.Fatal("rotated certificate not picked up")
	}
	if _, err := KeyPairLoader(filepath.Join(dir, "missing"), key)(); err == nil {
		t.Fatal("missing cert loaded")
	}
	if _, err := KeyPairLoader(cert, filepath.Join(dir, "missing"))(); err == nil {
		t.Fatal("missing key loaded")
	}
	bad := tunneltest.Write(t, dir, "bad.pem", []byte("junk"))
	if _, err := KeyPairLoader(bad, bad)(); err == nil {
		t.Fatal("junk loaded")
	}
}

func TestLoadCAPool(t *testing.T) {
	dir := t.TempDir()
	ca := tunneltest.NewCA(t, "ca")
	if _, err := LoadCAPool(tunneltest.Write(t, dir, "ca.pem", ca.PEM)); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCAPool(tunneltest.Write(t, dir, "bad.pem", []byte("x"))); err == nil {
		t.Fatal("junk accepted")
	}
	if _, err := LoadCAPool(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing accepted")
	}
}
