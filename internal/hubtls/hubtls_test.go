package hubtls

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

var quiet = slog.New(slog.DiscardHandler)

func newCerts(client kubernetes.Interface) *Certs {
	return &Certs{Store: &castore.Store{Client: client, Namespace: "2k8s-edge", Name: castore.HubCA}, Names: []string{"hub.example.org", "192.0.2.1"}}
}

func start(t *testing.T, c *Certs) {
	tunneltest.Run(t, func(ctx context.Context) error { c.Run(ctx, quiet); return nil })
}

// listen serves TLS connections, to which it sends one byte.
func listen(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		_ = tunnel.AcceptAll(t.Context(), ln, func(c net.Conn) { _, _ = c.Write([]byte("x")); c.Close() })
	}()
	return ln.Addr().String()
}

func hello(c net.Conn, err error) error {
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = io.ReadFull(c, make([]byte, 1)) // a refused client certificate shows here
	return err
}

func TestHubsTrustEachOther(t *testing.T) {
	client := fake.NewClientset()
	a, b := newCerts(client), newCerts(client)
	addr := listen(t, a.PeerServer())
	if err := hello(b.DialPeer(t.Context(), addr)); !errors.Is(err, errNotReady) || b.Ready() {
		t.Fatalf("before Run: %v", err)
	}
	start(t, a)
	start(t, b)
	tunneltest.Eventually(t, func() bool { return a.Ready() && b.Ready() })
	if err := hello(b.DialPeer(t.Context(), addr)); err != nil {
		t.Fatal(err)
	}

	// Whoever has the tunnel's certificate, or none, is no peer.
	tun, _ := b.Tunnel()
	cfg, _ := b.peerConfig()
	cfg.InsecureSkipVerify = true
	for _, certs := range [][]tls.Certificate{nil, {*tun}} {
		cfg.Certificates = certs
		if err := hello((&tls.Dialer{Config: cfg}).DialContext(t.Context(), "tcp", addr)); err == nil {
			t.Errorf("%d certificates accepted", len(certs))
		}
	}
	addr = listen(t, &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return a.Tunnel() }})
	if err := hello(b.DialPeer(t.Context(), addr)); err == nil {
		t.Error("the tunnel listener taken for a peer")
	}
}

func TestTunnelNames(t *testing.T) {
	c := newCerts(fake.NewClientset())
	start(t, c)
	tunneltest.Eventually(t, c.Ready)
	var published []byte
	tunneltest.Eventually(t, func() bool {
		cm, err := c.Store.Client.CoreV1().ConfigMaps("2k8s-edge").Get(t.Context(), castore.HubCA, metav1.GetOptions{})
		if err == nil {
			published = []byte(cm.Data[castore.CertKey])
		}
		return err == nil
	})
	roots, err := certutil.NewPoolFromBytes(published)
	if err != nil {
		t.Fatal(err)
	}
	tun, _ := c.Tunnel()
	for name, ok := range map[string]bool{"hub.example.org": true, "192.0.2.1": true, "example.org": false} {
		if _, err := tun.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); (err == nil) != ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRenews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCerts(fake.NewClientset())
		ctx, cancel := context.WithCancel(t.Context())
		go c.Run(ctx, quiet)
		synctest.Wait()
		first, _ := c.Tunnel()
		time.Sleep(pki.LeafTTL / 2)
		if same, _ := c.Tunnel(); same != first {
			t.Error("renewed too soon")
		}
		time.Sleep(pki.LeafTTL / 4)
		if next, _ := c.Tunnel(); next == first {
			t.Error("not renewed")
		}
		cancel()
		synctest.Wait()
	})
}

func TestWaitsForTheAPIServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewClientset()
		var down atomic.Bool
		down.Store(true)
		client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return down.Load(), &corev1.Secret{}, errors.New("down")
		})
		c := newCerts(client)
		ctx, cancel := context.WithCancel(t.Context())
		go c.Run(ctx, quiet)
		time.Sleep(5 * time.Minute)
		if c.Ready() {
			t.Error("ready without a CA")
		}
		down.Store(false)
		time.Sleep(time.Minute + time.Second)
		if !c.Ready() {
			t.Error("gave up")
		}
		cancel()
		synctest.Wait()
	})
}
