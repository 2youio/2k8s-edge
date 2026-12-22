package hub

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/2youio/2k8s-edge/internal/podway"
	"github.com/2youio/2k8s-edge/internal/redirect"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

var ranges = podway.Config{Ranges: []netip.Prefix{netip.MustParsePrefix("10.112.0.0/12")}, Port: 10447}

func podNode(name string, age time.Duration, cidrs ...string) *corev1.Node {
	n := edgeNode(name)
	n.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
	n.Spec.PodCIDRs = cidrs
	return n
}

func TestPodCIDRs(t *testing.T) {
	core, unlabelled := podNode("core", 2*time.Hour, "10.112.9.0/24"), podNode("no-edge-it-says", time.Second, "10.112.0.0/12")
	core.Labels, unlabelled.Labels = nil, nil
	got := podCIDRsOf([]*corev1.Node{
		podNode("thief", time.Second, "10.112.1.0/26"),      // a node's that was there before
		podNode("greedy", time.Second, "10.112.0.0/12"),     // everybody's
		podNode("inside", time.Second, "10.112.1.16/28"),    // a part of one
		podNode("on-core", time.Hour, "10.112.9.128/26"),    // a core node's
		podNode("services", time.Hour, "10.96.0.0/24"),      // not in the ranges
		podNode("bad", time.Hour, "x", "10.112.8.1/26", ""), // none
		podNode("dual", time.Hour, "fd00::/64", "10.113.0.0/24"),
		podNode("edge-1", time.Hour, "10.112.1.0/26"),
		podNode("edge-2", time.Hour, "10.112.1.64/26"),
		core, unlabelled,
	}, ranges)
	want := podCIDRs{netip.MustParsePrefix("10.112.1.0/26"): "edge-1", netip.MustParsePrefix("10.112.1.64/26"): "edge-2", netip.MustParsePrefix("10.113.0.0/24"): "dual"}
	if !maps.Equal(got, want) {
		t.Errorf("got %v", got)
	}
	for ip, node := range map[string]string{"10.112.1.63": "edge-1", "10.112.1.64": "edge-2", "10.113.0.200": "dual", "10.112.9.130": "", "10.112.2.1": ""} {
		if n := got.node(netip.MustParseAddr(ip)); n != node {
			t.Errorf("%s: %q", ip, n)
		}
	}
}

// logBuffer is a log that can be read while it is written.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// wayIn stands in for the host's routing: connections come with the address dialled as their own.
type wayIn struct {
	net.Listener
	mu     sync.Mutex
	dialed map[string]net.Addr
	told   chan []netip.Prefix
}

type toPod struct {
	*net.TCPConn
	at net.Addr
}

func (c toPod) LocalAddr() net.Addr { return c.at }

func (w *wayIn) Accept() (net.Conn, error) {
	c, err := w.Listener.Accept()
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return toPod{c.(*net.TCPConn), w.dialed[c.RemoteAddr().String()]}, nil
}

func (w *wayIn) dial(_ context.Context, _, addr string) (net.Conn, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, err := net.Dial("tcp", w.Addr().String())
	if err == nil {
		w.dialed[c.LocalAddr().String()] = net.TCPAddrFromAddrPort(netip.MustParseAddrPort(addr))
	}
	return c, err
}

func (w *wayIn) get(addr string) string {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: w.dial, DisableKeepAlives: true}}
	resp, err := client.Get("http://" + addr)
	if err != nil {
		return "ERR " + err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func openWay(t *testing.T, th *testHub, watch *NodeWatch) (w *wayIn, gone func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w = &wayIn{Listener: ln, dialed: map[string]net.Addr{}, told: make(chan []netip.Prefix, 10)}
	gone = tunneltest.Run(t, func(ctx context.Context) error {
		_ = watch.wait(ctx)
		_ = th.servePods(ctx, w, watch, ranges, func(p []netip.Prefix) error { w.told <- p; return nil })
		return nil
	})
	return w, gone
}

// joinPods connects a node, whose pod answers with the address it was asked for.
func joinPods(t *testing.T, p *pki, th *testHub, node string) {
	t.Helper()
	cert := p.nodeCert(t, node)
	s, err := dialEdge(t, p, th, &cert, "")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = tunnel.Serve(s, func(h tunnel.Header, st net.Conn) {
			if h.Target != tunnel.TargetPod || strings.HasSuffix(h.Addr, ":22") {
				tunnel.Refuse(st, "no pod of this node has the address "+h.Addr)
				return
			}
			if tunnel.Admit(st) != nil {
				return
			}
			if strings.HasSuffix(h.Addr, ":1") { // never answers
				<-s.CloseChan()
				return
			}
			b := make([]byte, 4<<10)
			_, _ = st.Read(b)
			body := node + " " + h.Addr
			_, _ = io.WriteString(st, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+body)
			_ = st.Close()
		})
	}()
	eventually(t, func() bool { return th.role(node) == roleHolder })
}

func TestPods(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	logged := &logBuffer{}
	a.log = slog.New(slog.NewTextHandler(logged, nil))
	mesh(a, b)
	client := fake.NewClientset(podNode("edge-1", time.Hour, "10.112.1.0/26"), podNode("edge-2", time.Hour, "10.112.1.64/26"), podNode("away", time.Hour, "10.112.2.0/26"))
	watch := WatchNodes(t.Context(), client, "core-a")
	w, gone := openWay(t, a, watch)
	if got := <-w.told; len(got) != 3 || !slices.IsSortedFunc(got, netip.Prefix.Compare) {
		t.Fatalf("told %v", got)
	}
	joinPods(t, p, a, "edge-1")
	joinPods(t, p, b, "edge-2")
	eventually(t, holderIs(a, "edge-2", "core-b"))
	eventually(t, func() bool { return a.peerSession("core-b") != nil })
	for addr, want := range map[string]string{"10.112.1.5:8080": "edge-1 10.112.1.5:8080", "10.112.1.70:443": "edge-2 10.112.1.70:443"} {
		if got := w.get(addr); got != want {
			t.Errorf("%s: %q", addr, got)
		}
	}

	// All of these end at once, with an error.
	for name, c := range map[string]struct{ addr, result string }{
		"node without a tunnel": {"10.112.2.5:80", resultNoTunnel},
		"no edge's address":     {"10.112.7.5:80", resultRefused},
		"past the way":          {"127.0.0.1:80", resultRefused},
		"refused by the node":   {"10.112.1.5:22", resultFailed},
	} {
		before, began := metric(a.m.PodConnects.WithLabelValues(c.result)), time.Now()
		if got := w.get(c.addr); !strings.HasPrefix(got, "ERR") || time.Since(began) > 3*time.Second {
			t.Errorf("%s: %q after %s", name, got, time.Since(began))
		}
		if c.result == resultNoTunnel && !strings.Contains(logged.String(), "edge node away has no tunnel") {
			t.Errorf("the log does not name the node: %s", logged)
		}
		if metric(a.m.PodConnects.WithLabelValues(c.result)) != before+1 {
			t.Errorf("%s is not counted as %s", name, c.result)
		}
	}
	c, err := w.dial(t.Context(), "", ranges.Probe().String())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(c); err != nil || string(got) != redirect.Banner {
		t.Errorf("the probe: %q %v", got, err)
	}

	// A node that comes later, and one that goes.
	if _, err := client.CoreV1().Nodes().Create(t.Context(), podNode("late", 0, "10.112.3.0/26"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := <-w.told; len(got) != 4 {
		t.Errorf("told %v", got)
	}
	if err := client.CoreV1().Nodes().Delete(t.Context(), "edge-1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := <-w.told; len(got) != 3 {
		t.Errorf("told %v", got)
	}
	if got := w.get("10.112.1.5:8080"); !strings.HasPrefix(got, "ERR") {
		t.Errorf("a pod of a deleted node: %q", got)
	}

	// With the way through the host the connections end, also those that wait for an answer.
	if c, err = w.dial(t.Context(), "", "10.112.1.70:1"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return metric(a.m.PodOpen) == 1 })
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	gone()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := c.Read(make([]byte, 1)); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("%d %v", n, err)
	}
	eventually(t, func() bool { return metric(a.m.PodOpen) == 0 })
}
