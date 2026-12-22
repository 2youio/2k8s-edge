package hub

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

var virtualRange = netip.MustParsePrefix("198.18.0.0/16")

func virtualNode(name, virtual, real string) *corev1.Node {
	n := edgeNode(name)
	n.Labels[edgev1.LabelVirtualIP] = virtual
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: real}}
	return n
}

// redirected stands in for the host's rule: every dial arrives at one listener, which can
// ask for the address dialled.
type redirected struct {
	net.Listener
	mu     sync.Mutex
	dialed map[string]netip.AddrPort // by the client's address
}

func (r *redirected) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	r.mu.Lock() // the listener must not ask before the address is known
	defer r.mu.Unlock()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", r.Addr().String())
	if err == nil {
		r.dialed[c.LocalAddr().String()], err = netip.ParseAddrPort(addr)
	}
	return c, err
}

func (r *redirected) dst(c net.Conn) (netip.AddrPort, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.dialed[c.RemoteAddr().String()]
	if !ok {
		return a, errors.New("not redirected")
	}
	return a, nil
}

func startVirtual(t *testing.T, th *testHub, nodes ...runtime.Object) *redirected {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &redirected{Listener: ln, dialed: map[string]netip.AddrPort{}}
	watch := watchNodes(t, nodes...)
	go func() { _ = th.ServeVirtual(ln, watch, r.dst) }()
	return r
}

// Two nodes behind different NATs have the same address; an apiserver with no flags dials
// their virtual ones, and checks the kubelets' certificates for them.
func TestVirtualAddresses(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	r := startVirtual(t, a, virtualNode("edge-1", "198.18.0.1", "192.168.1.10"), virtualNode("edge-2", "198.18.0.2", "192.168.1.10"))
	api := startAPIServer(t, p, r.dial)
	joinEdge(t, p, a, "edge-1", fakeKubelet(t, p, "edge-1", net.IPv4(198, 18, 0, 1)))
	joinEdge(t, p, b, "edge-2", fakeKubelet(t, p, "edge-2", net.IPv4(198, 18, 0, 2)))
	eventually(t, holderIs(a, "edge-2", "core-b"))
	eventually(t, func() bool { return a.peerSession("core-b") != nil })

	for ip, node := range map[string]string{"198.18.0.1": "edge-1", "198.18.0.2": "edge-2"} {
		if code, body := api.get(t, ip+":10250/metrics/resource"); code != http.StatusOK || body != "node "+node+"\n" {
			t.Errorf("%s: %d %q", ip, code, body)
		}
		s := api.exec(t, ip, true)
		s.say(t, "hello\n")
		s.end(t)
	}
	readLines(t, api.logs(t, "198.18.0.2"), 50)
	if metric(a.m.EgressConnects.WithLabelValues(targetEdge, resultOK)) < 2 {
		t.Error("streams not counted")
	}
}

func TestVirtualRefusals(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	core := virtualNode("core-b", "198.18.0.5", "127.0.0.1")
	delete(core.Labels, edgev1.LabelEdgeAgent)
	// What a node says of itself does not count: edge-9 claims the address of edge-1.
	r := startVirtual(t, a, virtualNode("edge-1", "198.18.0.1", "10.0.0.1"), virtualNode("edge-2", "198.18.0.2", "10.0.0.1"),
		virtualNode("edge-3", "198.18.0.3", "10.0.0.1"), virtualNode("edge-4", "198.18.0.3", "10.0.0.1"),
		virtualNode("edge-9", "", "198.18.0.1"), core)
	for _, n := range []string{"edge-1", "edge-3", "edge-4", "edge-9"} {
		nodeEdge(t, p, a, n)
	}
	for addr, want := range map[string]struct{ class, result string }{
		"198.18.0.1:22":      {targetEdge, resultRefused},
		"198.18.0.2:10250":   {targetEdge, resultNoTunnel},
		"198.18.0.3:10250":   {targetNone, resultFailed}, // two have it
		"198.18.0.5:10250":   {targetNone, resultRefused},
		"198.18.0.77:10250":  {targetNone, resultRefused},
		"192.168.1.10:10250": {targetNone, resultRefused},
	} {
		m := a.m.EgressConnects.WithLabelValues(want.class, want.result)
		before := metric(m)
		c, err := r.dial(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if b, err := io.ReadAll(c); len(b) > 0 || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("%s: %q, %v", addr, b, err)
		}
		c.Close()
		if metric(m) != before+1 {
			t.Errorf("%s not counted as %v", addr, want)
		}
	}
	direct, err := net.Dial("tcp", r.Addr().String()) // by a process of the host, past the rule
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(direct); len(b) > 0 {
		t.Errorf("a direct connection got %q", b)
	}
	c, err := r.dial(t.Context(), "tcp", "198.18.0.1:10250")
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "hello")
}

func TestVirtualProbe(t *testing.T) {
	p := newPKI(t)
	r := startVirtual(t, startHub(t, p, "core-a", hubOpts{}))
	c, err := r.dial(t.Context(), "tcp", netip.AddrPortFrom(redirect.Probe(virtualRange), 10250).String())
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(c); err != nil || string(b) != redirect.Banner {
		t.Fatalf("%q, %v", b, err)
	}
}
