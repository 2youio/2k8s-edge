package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestKubelets(t *testing.T) {
	c := newCore(t)
	proxy := tunneltest.FreeAddr(t)
	c.args = append(c.args, "-kubelet-proxy-listen", proxy, "-kubelet-proxy-user", "metrics-server")
	c.api.Put(edgeNode("edge-1"))
	c.start()
	s := c.tunnel("edge-1", "")
	kubelet := tunneltest.EchoServer(t)
	go func() {
		_ = tunnel.Serve(s, tunnel.ToLocal(func() (string, error) { return kubelet, nil }))
	}()
	tunneltest.Eventually(t, func() bool {
		_, body := c.get("/metrics")
		return strings.Contains(body, `edge_hub_node_tunnel_up{node="edge-1"} 1`)
	})

	conn, err := tls.Dial("tcp", proxy, &tls.Config{RootCAs: c.hubCA.Pool(),
		Certificates: []tls.Certificate{c.clusterCA.Issue(t, tunneltest.Leaf{CN: "metrics-server"}).TLS}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprint(conn, "CONNECT edge-1:10250 HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
	if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics-server: %+v, %v", resp, err)
	}
	b := make([]byte, 5)
	if _, err := io.WriteString(conn, "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, b); err != nil || string(b) != "hello" {
		t.Fatalf("%q, %v", b, err)
	}

	// A process of the host gets nothing by going past the rule.
	direct, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", c.redirectPort))
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	_ = direct.SetDeadline(time.Now().Add(10 * time.Second))
	if b, err := io.ReadAll(direct); len(b) > 0 || err != nil {
		t.Errorf("a direct connection: %q, %v", b, err)
	}
}

func TestListenErrors(t *testing.T) {
	c := newCore(t)
	if err := run(context.Background(), append(c.args, "-kubelet-proxy-listen", "none", "-kubelet-proxy-user", "metrics-server")); err == nil {
		t.Error("a proxy on nowhere accepted")
	}
	c = newCore(t)
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", c.redirectPort))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := run(context.Background(), c.args); err == nil || !strings.Contains(err.Error(), c.redirectPort) {
		t.Errorf("a taken port: %v", err)
	}
}

// Without the redirect the hub goes on, and says that it does not get the connections to pods.
func TestPodRanges(t *testing.T) {
	if err := run(context.Background(), append(newCore(t).args, "-pod-ranges", "10.112.0.1/12")); err == nil || !strings.Contains(err.Error(), "--pod-ranges") {
		t.Errorf("no range: %v", err)
	}
	if err := runRedirect(context.Background(), []string{"-pod-ranges", "x"}); err == nil || !strings.Contains(err.Error(), "--pod-ranges") {
		t.Errorf("no range for the redirect: %v", err)
	}
	c := newCore(t)
	t.Setenv("POD_RANGES", "10.112.0.0/12")
	t.Setenv("POD_NAME", "hub")
	c.api.Put(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "2k8s-edge", Name: "hub"}})
	c.args = append(c.args, "-pod-socket", filepath.Join(t.TempDir(), "none"))
	c.start()
	tunneltest.Eventually(t, func() bool {
		_, body := c.get("/metrics")
		return strings.Contains(body, `edge_hub_cluster_check{check="edge.2you.io/PodAccess"} 0`)
	})
}
