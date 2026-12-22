package upstream

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/2youio/2k8s-edge/internal/hub/hubtest"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const nodeCertFile = "kubelet-client-current.pem"

// files are a node's.
type files struct {
	dir              string
	hubCA, clusterCA *tunneltest.CA
	hubCAFile        string
	certFile         string // the node's client cert and key in one file
}

func newFiles(t *testing.T) *files {
	f := &files{dir: t.TempDir(), hubCA: tunneltest.NewCA(t, "hub-ca"), clusterCA: tunneltest.NewCA(t, "cluster-ca")}
	f.hubCAFile = tunneltest.Write(t, f.dir, "hub-ca.crt", f.hubCA.PEM)
	f.certFile = filepath.Join(f.dir, nodeCertFile)
	return f
}

func (w *files) writeNodeCert(t *testing.T, l tunneltest.Leaf) {
	w.clusterCA.Issue(t, l).WriteBoth(t, w.dir, nodeCertFile)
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

func TestTransport(t *testing.T) {
	w := newFiles(t)
	w.writeNodeCert(t, tunneltest.NodeLeaf("edge-0001"))
	apiserver := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "nodes for "+r.Header.Get("Authorization"))
	}))
	defer apiserver.Close()
	tunnelTLS, err := TunnelTLS(w.hubCAFile, w.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	hubURL, _ := hubtest.Start(t, w.hubCA, w.clusterCA, fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-0001"}}), apiserver.Listener.Addr().String())
	tun := tunnel.NewClient(tunnel.ClientConfig{Dial: tunnel.DialOptions{URL: hubURL, TLSConfig: tunnelTLS}, Logger: slog.New(slog.DiscardHandler)})
	tunneltest.Run(t, func(ctx context.Context) error { tun.Run(ctx); return nil })

	c := &http.Client{Transport: Transport(tun, apiserver.Client().Transport.(*http.Transport).TLSClientConfig.Clone()), Timeout: 10 * time.Second}
	// The URL's host is only the TLS name: every connection goes through the tunnel.
	if got := get(t, c, "https://127.0.0.1/api"); got != "nodes for Bearer sa-token" {
		t.Fatalf("got %q", got)
	}
}

// opener never gets a stream, as while the tunnel is down.
type opener struct{ ended chan time.Time }

func (o opener) Open(ctx context.Context, _ string) (net.Conn, error) {
	<-ctx.Done()
	o.ended <- time.Now()
	return nil, ctx.Err()
}

func TestDialsEndWithoutTunnel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := opener{make(chan time.Time, 1)}
		start := time.Now()
		c := &http.Client{Transport: Transport(o, nil), Timeout: time.Second}
		if _, err := c.Get("https://apiserver/api"); err == nil {
			t.Fatal("answered without a tunnel")
		}
		if d := (<-o.ended).Sub(start); d > openTimeout {
			t.Fatalf("the dial went on for %s", d)
		}
	})
}

func (w *files) nodeCert() NodeCert { return UsableCert(tunnel.KeyPairLoader(w.certFile, w.certFile)) }

func TestBootstrapTokenUntilCertExists(t *testing.T) {
	w := newFiles(t)
	tok := tunneltest.Write(t, w.dir, "token", []byte("abcdef.0123456789abcdef\n"))
	f := BootstrapToken(tok, w.nodeCert())
	if got, err := f(); err != nil || got != "abcdef.0123456789abcdef" {
		t.Fatalf("token %q %v", got, err)
	}
	tunneltest.Write(t, w.dir, nodeCertFile, []byte("junk"))
	if _, err := f(); err == nil {
		t.Fatal("unreadable cert not reported")
	}
	w.writeNodeCert(t, tunneltest.NodeLeaf("edge-0001"))
	if got, err := f(); err != nil || got != "" {
		t.Fatalf("token sent with a cert: %q %v", got, err)
	}
	if _, err := BootstrapToken(filepath.Join(w.dir, "none"), UsableCert(tunnel.KeyPairLoader(filepath.Join(w.dir, "nocert"), w.certFile)))(); err == nil {
		t.Fatal("missing token file not reported")
	}
}

// A node offline past its certificate's life joins again with a token.
func TestExpiredCertIsNone(t *testing.T) {
	w := newFiles(t)
	leaf := tunneltest.NodeLeaf("edge-0001")
	leaf.NotAfter = time.Now().Add(-time.Minute)
	w.writeNodeCert(t, leaf)
	tok := tunneltest.Write(t, w.dir, "token", []byte("abcdef.0123456789abcdef"))
	if got, err := BootstrapToken(tok, w.nodeCert())(); err != nil || got == "" {
		t.Fatalf("token %q %v", got, err)
	}
	cfg, err := TunnelTLS(w.hubCAFile, w.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	if c, err := cfg.GetClientCertificate(nil); err != nil || len(c.Certificate) != 0 {
		t.Fatalf("expired cert presented: %v", err)
	}
}

func TestTunnelTLSWithoutCert(t *testing.T) {
	w := newFiles(t)
	cfg, err := TunnelTLS(w.hubCAFile, w.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	c, err := cfg.GetClientCertificate(nil)
	if err != nil || len(c.Certificate) != 0 {
		t.Fatalf("missing cert: %v %v", c, err)
	}
	tunneltest.Write(t, w.dir, nodeCertFile, []byte("junk"))
	if _, err := cfg.GetClientCertificate(nil); err == nil {
		t.Fatal("junk cert accepted")
	}
	if _, err := TunnelTLS(filepath.Join(w.dir, "none"), w.nodeCert()); err == nil {
		t.Fatal("missing CA accepted")
	}
}
