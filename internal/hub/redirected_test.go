package hub

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/redirect"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// rule stands in for the one on the host: every dial arrives at one listener, which can ask for
// the address dialled.
type rule struct {
	net.Listener
	mu     sync.Mutex
	dialed map[string]netip.AddrPort // by the client's address
}

func (r *rule) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	r.mu.Lock() // the listener must not ask before the address is known
	defer r.mu.Unlock()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", r.Addr().String())
	if err == nil {
		r.dialed[c.LocalAddr().String()], err = netip.ParseAddrPort(addr)
	}
	return c, err
}

func (r *rule) dst(c net.Conn) (netip.AddrPort, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.dialed[c.RemoteAddr().String()]
	if !ok {
		return a, errors.New("not redirected")
	}
	return a, nil
}

// open dials the shared port of an address.
func (r *rule) open(t *testing.T, ip string) net.Conn {
	t.Helper()
	c, err := r.dial(t.Context(), "tcp", sharedPort(ip))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// refuses expects that nothing comes back from an address.
func (r *rule) refuses(t *testing.T, ip string) {
	t.Helper()
	ended(t, r.open(t, ip))
}

// ended expects c to be closed, with nothing sent.
func ended(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if b, err := io.ReadAll(c); len(b) > 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("%q, %v", b, err)
	}
}

func startRule(t *testing.T, th *testHub, watch *NodeWatch) *rule {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &rule{Listener: ln, dialed: map[string]netip.AddrPort{}}
	go func() { _ = th.ServeRedirected([]net.Listener{ln}, watch, edgev1.KubeletPort, r.dst) }()
	return r
}

// startCore starts an apiserver with no flags for the edge, on a host with the rule.
func startCore(t *testing.T, p *pki, th *testHub, nodes ...runtime.Object) *apiserver {
	t.Helper()
	return startAPIServer(t, p, startRule(t, th, watchNodes(t, nodes...)).dial)
}

// setAddresses changes what a node reports.
func setAddresses(t *testing.T, client *fake.Clientset, node string, ips ...string) {
	t.Helper()
	n, err := client.CoreV1().Nodes().Get(t.Context(), node, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n = n.DeepCopy()
	n.Status.Addresses = nil
	for _, ip := range ips {
		n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip})
	}
	if _, err := client.CoreV1().Nodes().Update(t.Context(), n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// The apiserver checks the kubelets' certificates for the addresses it dials.
func TestRedirected(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	const v6 = "2001:db8::2"
	two := edgeNode("edge-2")
	two.Status.Addresses[0].Address = v6
	api := startCore(t, p, a, edgeNode("edge-1"), two)
	joinEdge(t, p, a, "edge-1", fakeKubelet(t, p, "edge-1", net.ParseIP(ipOf("edge-1"))))
	joinEdge(t, p, b, "edge-2", fakeKubelet(t, p, "edge-2", net.ParseIP(v6)))
	eventually(t, holderIs(a, "edge-2", "core-b"))
	eventually(t, func() bool { return a.peerSession("core-b") != nil })
	for ip, node := range map[string]string{ipOf("edge-1"): "edge-1", v6: "edge-2"} {
		at := sharedPort(ip)
		if code, body := api.get(t, at+"/metrics/resource"); code != http.StatusOK || body != "node "+node+"\n" {
			t.Errorf("%s: %d %q", at, code, body)
		}
	}
}

func TestRedirectedRefusals(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	core := edgeNode("edge-5")
	delete(core.Labels, edgev1.LabelEdgeAgent)
	second := edgeNode("edge-6") // a node has only its first address
	second.Status.Addresses = append(second.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ipOf("edge-1")},
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ipOf("edge-7")})
	r := startRule(t, a, watchNodes(t, edgeNode("edge-1"), edgeNode("edge-2"), core, second))
	nodeEdge(t, p, a, "edge-1")
	nodeEdge(t, p, a, "edge-6")
	for addr, want := range map[string]struct{ class, result string }{
		ipOf("edge-1") + ":10250": {targetNone, resultRefused}, // not what the rule redirects
		kubeletAt("edge-2"):       {targetEdge, resultNoTunnel},
		kubeletAt("edge-5"):       {targetNone, resultRefused},
		kubeletAt("edge-7"):       {targetNone, resultRefused},
		"192.0.2.1:10450":         {targetNone, resultRefused},
	} {
		m := a.m.KubeletConnects.WithLabelValues(want.class, want.result)
		before := metric(m)
		c, err := r.dial(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		ended(t, c)
		c.Close()
		eventually(t, func() bool { return metric(m) > before })
		if metric(m) != before+1 {
			t.Errorf("%s not counted as %v", addr, want)
		}
	}
	direct, err := net.Dial("tcp", r.Addr().String()) // by a process of the host, past the rule
	if err != nil {
		t.Fatal(err)
	}
	ended(t, direct)
	roundTrip(t, r.open(t, ipOf("edge-1")), "hello")
	for _, ip := range []string{"127.0.0.1", "::1"} { // the check's probe
		if b, err := io.ReadAll(r.open(t, ip)); err != nil || string(b) != redirect.Banner {
			t.Errorf("%s: %q, %v", ip, b, err)
		}
	}
}

// Two nodes with one address are both refused, and work again once only one has it.
func TestSharedAddress(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	watch, client := watchClient(t, edgeNode("edge-1"), edgeNode("edge-2"))
	r := startRule(t, a, watch)
	nodeEdge(t, p, a, "edge-1")
	nodeEdge(t, p, a, "edge-2")
	old := r.open(t, ipOf("edge-1"))
	roundTrip(t, old, "before")
	other := r.open(t, ipOf("edge-2"))
	roundTrip(t, other, "before")

	setAddresses(t, client, "edge-2", ipOf("edge-1"))
	ended(t, old) // the apiserver would take it for either
	roundTrip(t, other, "after")
	r.refuses(t, ipOf("edge-1"))
	if got := metric(a.m.KubeletConnects.WithLabelValues(targetNone, resultShared)); got != 1 {
		t.Errorf("%v counted", got)
	}
	if _, err := watch.at(netip.MustParseAddr(ipOf("edge-1"))); !tells(err, "edge-1, edge-2") {
		t.Errorf("the error names neither: %v", err)
	}
	if err := client.CoreV1().Nodes().Delete(t.Context(), "edge-2", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, r.open(t, ipOf("edge-1")), "again")
}

// slowWatch holds back the events of the Nodes until the returned func is called.
func slowWatch(t *testing.T, client *fake.Clientset) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	client.PrependWatchReactor("nodes", func(a k8stesting.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(a.GetResource(), a.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		return true, watch.Filter(w, func(e watch.Event) (watch.Event, bool) {
			select {
			case <-gate:
			case <-t.Context().Done():
			}
			return e, true
		}), nil
	})
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	return release
}

// A hub whose watch is behind does not take a connection to the node that had the address before.
func TestWatchBehind(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	client := fake.NewClientset(edgeNode("edge-1"), edgeNode("edge-2"), node(hubsOwn))
	release := slowWatch(t, client)
	watch := WatchNodes(t.Context(), client, hubsOwn)
	r := startRule(t, a, watch)
	nodeEdge(t, p, a, "edge-2")
	cert := p.nodeCert(t, "edge-1")
	one, err := dialEdge(t, p, a, &cert, "")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = tunnel.Serve(one, func(_ tunnel.Header, st net.Conn) {
			t.Error("a connection to the node that had the address before")
			st.Close()
		})
	}()
	eventually(t, func() bool { return a.role("edge-1") == roleHolder && watch.Synced() })
	setAddresses(t, client, "edge-1", "192.0.2.1")
	setAddresses(t, client, "edge-2", ipOf("edge-1"))

	c := r.open(t, ipOf("edge-1"))
	_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("answered before the hub knows: %v", err)
	}
	if n := watch.lookup("edge-2"); n.Status.Addresses[0].Address != ipOf("edge-2") {
		t.Fatal("the watch is not behind")
	}
	release()
	roundTrip(t, c, "to edge-2")
}

func TestWatchTooFarBehind(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	client := fake.NewClientset(edgeNode("edge-1"), node(hubsOwn))
	slowWatch(t, client)
	watch := WatchNodes(t.Context(), client, hubsOwn)
	r := startRule(t, a, watch)
	nodeEdge(t, p, a, "edge-1")
	r.refuses(t, ipOf("edge-1"))
	if err := watch.catchUp(t.Context()); !tells(err, "is behind") {
		t.Errorf("%v", err)
	}
	if err := WatchNodes(t.Context(), client, "none").catchUp(t.Context()); !tells(err, "not found") {
		t.Errorf("a hub without a Node: %v", err)
	}
}

// Connections that come together share a write of the hub's Node.
func TestCatchUpShares(t *testing.T) {
	watch, client := watchClient(t, edgeNode("edge-1"))
	eventually(t, watch.Synced)
	startRule(t, startHub(t, newPKI(t), "core-a", hubOpts{}), watch).refuses(t, ipOf("edge-1")) // away: needs no write
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		time.Sleep(20 * time.Millisecond)
		return false, nil, nil
	})
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if err := watch.catchUp(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	n := 0
	for _, a := range client.Actions() {
		if a.GetVerb() == "patch" {
			n++
			if b := string(a.(k8stesting.PatchAction).GetPatch()); !strings.Contains(b, annotationSeen) {
				t.Errorf("patch %s", b)
			}
		}
	}
	if n == 0 || n > 3 {
		t.Errorf("%d writes", n)
	}
}
