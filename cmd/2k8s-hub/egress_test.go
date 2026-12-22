package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// connect sends a CONNECT on c and returns the reply's status line.
func connect(t *testing.T, c net.Conn, target string) string {
	t.Helper()
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n", target)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp.Status
}

func TestEgress(t *testing.T) {
	c := newCore(t)
	sock, proxy := tunneltest.SocketPath(t), tunneltest.FreeAddr(t)
	c.args = append(c.args, "-egress-socket", sock, "-kubelet-proxy-listen", proxy, "-kubelet-proxy-user", "metrics-server")
	c.api.Put(edgeNode("edge-1"))
	core := &corev1.Node{}
	core.Name = "core-a"
	core.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}}
	kubelet := tunneltest.EchoServer(t)
	core.Status.DaemonEndpoints.KubeletEndpoint.Port = int32(netip.MustParseAddrPort(kubelet).Port())
	c.api.Put(core)

	old, err := listenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	oldFile, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	c.start()
	tunneltest.Eventually(t, func() bool { // a hub is ready before it has its socket
		fi, err := os.Stat(sock)
		return err == nil && !os.SameFile(fi, oldFile) && fi.Mode().Perm() == 0o600
	})
	old.Close() // late, and leaves the new hub's socket alone
	s := c.tunnel("edge-1", "")
	go func() {
		_ = tunnel.Serve(s, tunnel.ToLocal(kubelet))
	}()
	tunneltest.Eventually(t, func() bool {
		_, body := c.get("/metrics")
		return strings.Contains(body, `edge_hub_node_tunnel_up{node="edge-1"} 1`)
	})

	_, port, _ := net.SplitHostPort(kubelet)
	for _, target := range []string{"edge-1:10250", "core-a:" + port} {
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		if got := connect(t, conn, target); !strings.HasPrefix(got, "200 ") {
			t.Fatalf("%s: %s", target, got)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		b := make([]byte, 5)
		if _, err := io.WriteString(conn, "hello"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(conn, b); err != nil || string(b) != "hello" {
			t.Fatalf("%s: %q, %v", target, b, err)
		}
		conn.Close()
	}
	conn, err := tls.Dial("tcp", proxy, &tls.Config{RootCAs: c.hubCA.Pool(),
		Certificates: []tls.Certificate{c.clusterCA.Issue(t, tunneltest.Leaf{CN: "metrics-server"}).TLS}})
	if err != nil {
		t.Fatal(err)
	}
	if got := connect(t, conn, "edge-1:10250"); !strings.HasPrefix(got, "200 ") {
		t.Fatalf("metrics-server: %s", got)
	}
}

func TestEgressListenErrors(t *testing.T) {
	for _, f := range []string{"-egress-socket", "-kubelet-proxy-listen"} {
		c := newCore(t)
		c.args = append(c.args, f, filepath.Join(t.TempDir(), "none", "x"))
		if f == "-kubelet-proxy-listen" {
			c.args = append(c.args, "-kubelet-proxy-user", "metrics-server")
		}
		if err := run(context.Background(), c.args); err == nil {
			t.Errorf("%s to nowhere accepted", f)
		}
	}
	// Only a socket is replaced.
	path := tunneltest.SocketPath(t)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(path); err == nil {
		t.Error("a file replaced")
	}
}
