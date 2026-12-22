package passthrough

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

var quiet = slog.New(slog.DiscardHandler)

type world struct {
	apiserver *httptest.Server // TLS, as the kube-apiserver
	hubURL    string
	hubCAFile string
	certFile  string // the node's client cert and key in one file
	dir       string
	clusterCA *tunneltest.CA
}

// newWorld starts a fake apiserver and a 2k8s-hub in front of it.
func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{dir: t.TempDir()}
	hubCA := tunneltest.NewCA(t, "hub-ca")
	w.clusterCA = tunneltest.NewCA(t, "cluster-ca")
	w.apiserver = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.TLS == nil { // TLS must reach the apiserver end to end
			http.Error(rw, "plaintext", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(rw, "nodes for "+r.Header.Get("Authorization"))
	}))
	t.Cleanup(w.apiserver.Close)

	srvCert := hubCA.Issue(t, tunneltest.Localhost("hub"))
	tlsCfg, err := hub.TunnelTLS(tunneltest.Write(t, w.dir, "hub.crt", srvCert.CertPEM),
		tunneltest.Write(t, w.dir, "hub.key", srvCert.KeyPEM), tunneltest.Write(t, w.dir, "cluster-ca.crt", w.clusterCA.PEM))
	if err != nil {
		t.Fatal(err)
	}
	var d net.Dialer
	h := hub.New(hub.Config{
		Name: "core-a",
		Auth: &hub.Authenticator{Client: fake.NewClientset()},
		DialAPIServer: func(ctx context.Context) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", w.apiserver.Listener.Addr().String())
		},
		Logger: quiet,
	})
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = tls.NewListener(srv.Listener, tlsCfg)
	srv.Start()
	t.Cleanup(func() { h.Close(); srv.Close() })
	w.hubURL = "wss://" + srv.Listener.Addr().String() + tunnel.Path
	w.hubCAFile = tunneltest.Write(t, w.dir, "hub-ca.crt", hubCA.PEM)
	w.certFile = filepath.Join(w.dir, "kubelet-client-current.pem")
	return w
}

func (w *world) writeNodeCert(t *testing.T, node string) {
	c := w.clusterCA.Issue(t, tunneltest.Leaf{CN: "system:node:" + node, Orgs: []string{"system:nodes"}})
	tunneltest.Write(t, w.dir, "kubelet-client-current.pem", append(c.CertPEM, c.KeyPEM...))
}

// edge runs a tunnel client and the pass-through listener; it returns the listener's address.
func (w *world) edge(t *testing.T) (string, *Upstream) {
	t.Helper()
	tlsCfg, err := TunnelTLS(w.hubCAFile, w.certFile, w.certFile)
	if err != nil {
		t.Fatal(err)
	}
	tc := tunnel.NewClient(tunnel.ClientConfig{
		Dial:       tunnel.DialOptions{URL: w.hubURL, TLSConfig: tlsCfg},
		MinBackoff: 5 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		Logger: quiet,
	})
	ctx, cancel := context.WithCancel(context.Background())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up := &Upstream{Tunnel: tc}
	done := make(chan struct{}, 2)
	go func() { _ = tc.Run(ctx); done <- struct{}{} }()
	go func() { _ = Serve(ctx, ln, up, quiet); done <- struct{}{} }()
	t.Cleanup(func() { cancel(); <-done; <-done })
	return ln.Addr().String(), up
}

func (w *world) apiserverTLS() *tls.Config {
	return w.apiserver.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
}

func get(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s", resp.Status, b)
	}
	return string(b)
}

func TestKubectlThroughLocalListener(t *testing.T) {
	w := newWorld(t)
	w.writeNodeCert(t, "edge-0001")
	addr, _ := w.edge(t)
	// A local client speaks TLS to the apiserver through 127.0.0.1:port.
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: w.apiserverTLS()}, Timeout: 10 * time.Second}
	if got := get(t, c, "https://"+addr+"/api/v1/nodes"); got != "nodes for Bearer sa-token" {
		t.Fatalf("got %q", got)
	}
}

func TestUpstreamTransport(t *testing.T) {
	w := newWorld(t)
	w.writeNodeCert(t, "edge-0001")
	_, up := w.edge(t)
	c := &http.Client{Transport: up.Transport(w.apiserverTLS()), Timeout: 10 * time.Second}
	// The URL's host is only the TLS name: every connection goes through the tunnel.
	if got := get(t, c, "https://127.0.0.1/api"); got != "nodes for Bearer sa-token" {
		t.Fatalf("got %q", got)
	}
}

func TestBootstrapTokenUntilCertExists(t *testing.T) {
	w := newWorld(t)
	tok := tunneltest.Write(t, w.dir, "token", []byte("abcdef.0123456789abcdef\n"))
	f := BootstrapToken(tok, w.certFile)
	if got, err := f(); err != nil || got != "abcdef.0123456789abcdef" {
		t.Fatalf("token %q %v", got, err)
	}
	w.writeNodeCert(t, "edge-0001")
	if got, err := f(); err != nil || got != "" {
		t.Fatalf("token sent with a cert: %q %v", got, err)
	}
	if _, err := BootstrapToken(filepath.Join(w.dir, "none"), filepath.Join(w.dir, "nocert"))(); err == nil {
		t.Fatal("missing token file not reported")
	}
}

func TestTunnelTLSWithoutCert(t *testing.T) {
	w := newWorld(t)
	cfg, err := TunnelTLS(w.hubCAFile, w.certFile, w.certFile)
	if err != nil {
		t.Fatal(err)
	}
	c, err := cfg.GetClientCertificate(nil)
	if err != nil || len(c.Certificate) != 0 {
		t.Fatalf("missing cert: %v %v", c, err)
	}
	tunneltest.Write(t, w.dir, "kubelet-client-current.pem", []byte("junk"))
	if _, err := cfg.GetClientCertificate(nil); err == nil {
		t.Fatal("junk cert accepted")
	}
	w.writeNodeCert(t, "edge-1")
	if _, err := TunnelTLS(filepath.Join(w.dir, "none"), w.certFile, w.certFile); err == nil {
		t.Fatal("missing CA accepted")
	}
}

type failingOpener struct{}

func (failingOpener) Open(context.Context, string) (net.Conn, error) {
	return nil, errors.New("no tunnel")
}

func TestLocalConnectionDroppedWithoutTunnel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, &Upstream{Tunnel: failingOpener{}}, nil) }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection kept without a tunnel")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve: %v", err)
	}
}

func TestServeListenerClosed(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ln.Close()
	if err := Serve(context.Background(), ln, &Upstream{Tunnel: failingOpener{}}, nil); err != nil {
		t.Fatalf("closed listener: %v", err)
	}
}
