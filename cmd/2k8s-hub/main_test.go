package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func kubeconfig(t *testing.T, dir, server string) string {
	return tunneltest.Write(t, dir, "kubeconfig", fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: %s}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
users: [{name: u, user: {token: t}}]
current-context: c
`, server))
}

func TestRunRequiresName(t *testing.T) {
	t.Setenv("NODE_NAME", "")
	if err := run(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "name") {
		t.Fatalf("got %v", err)
	}
	if err := run(context.Background(), []string{"-bogus"}); err == nil {
		t.Fatal("unknown flag accepted")
	}
}

func TestRunServesAndDrains(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	dir := t.TempDir()
	kc := kubeconfig(t, dir, api.URL)
	hubCA := tunneltest.NewCA(t, "hub-ca")
	clusterCA := tunneltest.NewCA(t, "cluster-ca")
	srv := hubCA.Issue(t, tunneltest.Localhost("hub"))
	peer := hubCA.Issue(t, tunneltest.Localhost(hub.PeerServerName))
	tunnelAddr, healthAddr := freeAddr(t), freeAddr(t)
	args := []string{
		"-name", "core-a", "-kubeconfig", kc,
		"-listen", tunnelAddr, "-health-listen", healthAddr, "-peer-listen", "127.0.0.1:0",
		"-tls-cert", tunneltest.Write(t, dir, "s.crt", srv.CertPEM), "-tls-key", tunneltest.Write(t, dir, "s.key", srv.KeyPEM),
		"-client-ca", tunneltest.Write(t, dir, "cluster.crt", clusterCA.PEM),
		"-peer-cert", tunneltest.Write(t, dir, "p.crt", peer.CertPEM), "-peer-key", tunneltest.Write(t, dir, "p.key", peer.KeyPEM),
		"-peer-ca", tunneltest.Write(t, dir, "hub.crt", hubCA.PEM),
		"-drain", "100ms",
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, args) }()

	get := func(path string) (int, string) {
		resp, err := http.Get("http://" + healthAddr + path)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	ready := func() bool { code, _ := get("/readyz"); return code == http.StatusOK }
	tunneltest.Eventually(t, ready)
	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Fatal("not healthy")
	}

	node := clusterCA.Issue(t, tunneltest.NodeLeaf("edge-1")).TLS
	conn, err := tunnel.DialWebSocket(context.Background(), tunnel.DialOptions{
		URL: "wss://" + tunnelAddr + tunnel.Path,
		TLSConfig: &tls.Config{RootCAs: hubCA.Pool(),
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &node, nil }},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	s := tunnel.ClientSession(conn)
	defer s.Close()
	tunneltest.Eventually(t, func() bool {
		_, body := get("/metrics")
		return strings.Contains(body, `edge_hub_node_tunnel_up{node="edge-1"} 1`)
	})

	cancel()
	tunneltest.Eventually(t, func() bool { return !ready() })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop")
	}
	<-s.CloseChan()
}

func TestRunBadFiles(t *testing.T) {
	dir := t.TempDir()
	kc := kubeconfig(t, dir, "http://127.0.0.1:1")
	if err := run(context.Background(), []string{"-name", "a", "-kubeconfig", dir + "/missing"}); err == nil {
		t.Fatal("missing kubeconfig accepted")
	}
	if err := run(context.Background(), []string{"-name", "a", "-kubeconfig", kc, "-client-ca", dir + "/missing"}); err == nil {
		t.Fatal("missing CA accepted")
	}
}
