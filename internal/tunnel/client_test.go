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
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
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
		s := ServerSession(conn)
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
	conn, err := DialWebSocket(context.Background(), DialOptions{URL: h.url(), TLSConfig: h.tlsCfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	c := ClientSession(conn)
	defer c.Close()
	s := h.next(t)
	go serveEcho(s)
	st, err := Open(context.Background(), c, Header{Target: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.Write([]byte("abc"))
	expect(t, st, "abc")
}

func TestDialWebSocketUntrustedHub(t *testing.T) {
	h := newFakeHub(t)
	other := tunneltest.NewCA(t, "other")
	_, err := DialWebSocket(context.Background(), DialOptions{URL: h.url(), TLSConfig: &tls.Config{RootCAs: other.Pool()}}, "")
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
	}, "")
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
		Splice(c, up, new(count), new(count))
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u
}

func TestDialThroughHTTPProxy(t *testing.T) {
	h := newFakeHub(t)
	var used atomic.Bool
	proxy := connectProxy(t, &used)
	conn, err := DialWebSocket(context.Background(), DialOptions{URL: h.url(), TLSConfig: h.tlsCfg, Proxy: http.ProxyURL(proxy)}, "")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if !used.Load() {
		t.Fatal("proxy not used")
	}
}

func newTestClient(t *testing.T, h *fakeHub, cfg ClientConfig) *Client {
	t.Helper()
	cfg.Dial = DialOptions{URL: h.url(), TLSConfig: h.tlsCfg}
	cfg.MinBackoff, cfg.MaxBackoff = 5*time.Millisecond, 20*time.Millisecond
	c := NewClient(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return c
}

func TestClientOpenAndReconnect(t *testing.T) {
	h := newFakeHub(t)
	c := newTestClient(t, h, ClientConfig{})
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
	expect(t, st, "k")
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
	cert, key := a.Write(t, dir, "c")
	load := KeyPairLoader(cert, key)
	c1, err := load()
	if err != nil {
		t.Fatal(err)
	}
	if c2, _ := load(); c2 != c1 {
		t.Fatal("reloaded without change")
	}
	b := ca.Issue(t, tunneltest.Leaf{CN: "b"})
	b.Write(t, dir, "c")
	later := time.Now().Add(time.Minute)
	_ = os.Chtimes(cert, later, later)
	c3, err := load()
	if err != nil {
		t.Fatal(err)
	}
	if string(c3.Certificate[0]) == string(c1.Certificate[0]) {
		t.Fatal("rotated certificate not picked up")
	}
	tunneltest.Write(t, dir, "c.key", a.KeyPEM) // half of the next rotation
	_ = os.Chtimes(key, later.Add(time.Minute), later.Add(time.Minute))
	if c4, err := load(); err != nil || c4 != c3 {
		t.Fatalf("last good pair not served during a rotation: %v", err)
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

func TestBootstrapTunnelRedialledAsNode(t *testing.T) {
	h := newFakeHub(t)
	var joined atomic.Bool
	newTestClient(t, h, ClientConfig{tokenCheck: 5 * time.Millisecond, Token: func() (string, error) {
		if joined.Load() {
			return "", nil
		}
		return "boot", nil
	}})
	first := h.next(t)
	time.Sleep(30 * time.Millisecond)
	if first.IsClosed() {
		t.Fatal("bootstrap tunnel closed before the node joined")
	}
	joined.Store(true)
	h.next(t)
	if got := h.auth.Load(); got != "" {
		t.Fatalf("redialled with %q", got)
	}
}

// flakyListener fails its first Accepts as a process out of descriptors does.
type flakyListener struct {
	net.Listener
	fails atomic.Int32
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fails.Add(-1) >= 0 {
		return nil, syscall.EMFILE
	}
	return l.Listener.Accept()
}

func TestAcceptAllRetries(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fl := &flakyListener{Listener: ln}
	fl.fails.Store(2)
	ctx, cancel := context.WithCancel(context.Background())
	done, got := make(chan error, 1), make(chan struct{})
	go func() { done <- AcceptAll(ctx, fl, func(c net.Conn) { c.Close(); close(got) }) }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("not accepted after transient errors")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Splice must see data and the end of a TCP conn that come before and after it idles.
func TestSpliceTCPBothWays(t *testing.T) {
	tcpPair := func() (net.Conn, net.Conn) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		a, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		b, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_ = a.SetDeadline(time.Now().Add(10 * time.Second))
		return a, b
	}
	left, a := tcpPair()
	right, b := tcpPair()
	big := strings.Repeat("0123456789", 10_000)
	_, _ = left.Write([]byte("early"))
	done := make(chan struct{})
	go func() { Splice(a, b, new(count), new(count)); close(done) }()
	expect(t, right, "early")
	for range 3 {
		time.Sleep(10 * time.Millisecond) // both directions idle
		go func() { _, _ = right.Write([]byte(big)) }()
		expect(t, left, big)
	}
	left.Close()
	if _, err := right.Read(make([]byte, 1)); err == nil {
		t.Fatal("other side still open")
	}
	<-done
}

// Idle spliced streams must not keep a copy buffer.
func TestIdleSpliceHoldsNoBuffer(t *testing.T) {
	var taken atomic.Int32
	old := copyBuffers
	copyBuffers = &sync.Pool{New: func() any { taken.Add(1); return old.New() }}
	defer func() { copyBuffers = old }()
	client, server := sessions(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for range 20 {
		tcp, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.OpenStream(); err != nil {
			t.Fatal(err)
		}
		st, err := server.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { Splice(st, tcp, new(count), new(count)); close(done) }()
		defer func() { abort(st); abort(tcp); <-done }()
	}
	time.Sleep(50 * time.Millisecond)
	if n := taken.Load(); n != 0 {
		t.Fatalf("%d buffers held by idle streams", n)
	}
}

func TestServerTLSErrors(t *testing.T) {
	ca := tunneltest.NewCA(t, "ca")
	dir := t.TempDir()
	cert, key := ca.Issue(t, tunneltest.Leaf{CN: "x"}).Write(t, dir, "x")
	caFile := tunneltest.Write(t, dir, "ca", ca.PEM)
	missing := filepath.Join(dir, "missing")
	if _, err := ServerTLS(cert, key, missing); err == nil {
		t.Error("no error without a CA")
	}
	if _, err := ServerTLS(missing, key, caFile); err == nil {
		t.Error("no error without a certificate")
	}
	if _, err := ServerTLS(cert, key, caFile); err != nil {
		t.Error(err)
	}
}

func TestDownForAndState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewClient(ClientConfig{})
		time.Sleep(time.Second)
		if d := c.DownFor(); d != time.Second {
			t.Errorf("%s before the first tunnel", d)
		}
		up, changed := c.State()
		c.setSession(new(yamux.Session))
		<-changed
		if now, _ := c.State(); up || !now {
			t.Errorf("state %t, then %t with a tunnel", up, now)
		}
		if d := c.DownFor(); d != 0 {
			t.Errorf("%s with a tunnel", d)
		}
		time.Sleep(time.Minute)
		c.setSession(nil)
		time.Sleep(time.Second)
		if d := c.DownFor(); d != time.Second {
			t.Errorf("%s after a tunnel", d)
		}
	})
}
