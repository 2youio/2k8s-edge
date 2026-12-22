package hub

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestNodeRemoved(t *testing.T) {
	p := newPKI(t)
	made := func(name string, ago time.Duration) *corev1.Node {
		n := edgeNode(name)
		n.CreationTimestamp = metav1.NewTime(time.Now().Add(-ago))
		return n
	}
	client := fake.NewClientset(made("edge-0001", time.Hour), made("edge-0002", time.Hour), made("edge-0003", time.Hour))
	bootstrapReviews(client)
	start := func(name string) *testHub {
		return startHub(t, p, name, hubOpts{client: client, nodes: WatchNodes(t.Context(), client, netip.Prefix{})})
	}
	cert := func(node string, issued time.Time) *Identity { return &Identity{Name: node, issued: issued} }
	dial := func(h *testHub, id *Identity) error {
		leaf := tunneltest.NodeLeaf(id.Name)
		leaf.NotBefore = id.issued.Add(-certBackdate) // as kube-controller-manager does
		c := p.clusterCA.Issue(t, leaf).TLS
		_, err := dialEdge(t, p, h, &c, "")
		return err
	}
	now := time.Now()
	old, renewed := cert("edge-0001", now.Add(-time.Hour)), cert("edge-0001", now.Add(-time.Second))
	a, b := start("core-a"), start("core-b")
	held, other := nodeEdge(t, p, a, "edge-0001"), nodeEdge(t, p, a, "edge-0002")

	nodes := client.CoreV1().Nodes()
	if err := nodes.Delete(t.Context(), "edge-0001", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, held.IsClosed)
	if other.IsClosed() {
		t.Error("another node's tunnel closed")
	}
	for _, h := range []*testHub{a, b} { // b did not hold the tunnel
		eventually(t, func() bool { return dial(h, renewed) != nil })
	}
	c := start("core-c") // it did not see the removal
	for _, id := range []*Identity{old, renewed} {
		if dial(c, id) == nil {
			t.Errorf("a hub that started later takes the certificate of %s", id.issued)
		}
	}

	// It joins again, by a token and with a new certificate.
	again := cert("edge-0001", time.Now().Add(time.Second))
	for _, h := range []*testHub{a, b, c} {
		if _, err := dialEdge(t, p, h, nil, "good"); err != nil {
			t.Errorf("%s: token: %v", h.cfg.Name, err)
		}
		if err := dial(h, again); err != nil {
			t.Errorf("%s: joined again: %v", h.cfg.Name, err)
		}
	}
	if _, err := nodes.Create(t.Context(), made("edge-0001", 0), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	d := start("core-d")
	if dial(d, old) == nil {
		t.Error("the old certificate is taken for the new Node")
	}
	if err := dial(d, again); err != nil {
		t.Errorf("the new Node's: %v", err)
	}
}

// TestRemovalHeardOfLate: a watch that was away hears of a removal after the node joined again.
func TestRemovalHeardOfLate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	node := func(uid types.UID, made time.Time) *corev1.Node {
		n := edgeNode("edge-0001")
		n.UID, n.CreationTimestamp = uid, metav1.NewTime(made)
		return n
	}
	for _, c := range []struct {
		name     string
		made     time.Time // the new Node
		issued   time.Time
		replaced bool // the deletion itself is not seen
		refused  bool
	}{
		{"new certificate", now.Add(-5 * time.Minute), now.Add(-5*time.Minute - time.Second), false, false},
		{"new certificate, only the new Node seen", now.Add(-5 * time.Minute), now.Add(-5*time.Minute - time.Second), true, false},
		{"new certificate, a short gap", now.Add(-5 * time.Second), now.Add(-6 * time.Second), false, false},
		{"new certificate, a short gap, only the new Node seen", now.Add(-5 * time.Second), now.Add(-6 * time.Second), true, false},
		{"old certificate, only the new Node seen", now.Add(-5 * time.Minute), now.Add(-time.Hour), true, true},
		{"made again by the removed node", now.Add(time.Second), now.Add(-time.Second), false, true},
		{"the same, only the new Node seen", now, now.Add(-time.Second), true, true},
	} {
		h := New(Config{Name: "core-a", Logger: quiet})
		if !c.replaced {
			h.nodeRemoved("edge-0001")
		}
		h.nodeMade(node("2", c.made), c.replaced)
		if got := h.isRemovedLocked(Identity{Name: "edge-0001", issued: c.issued}); got != c.refused {
			t.Errorf("%s: refused: %v", c.name, got)
		}
		h.Close()
	}

	client := fake.NewClientset(node("1", now))
	w := WatchNodes(t.Context(), client, netip.Prefix{})
	calls := make(chan bool, 9)
	w.onChange(func(_ *corev1.Node, replaced bool) { calls <- replaced }, func(string) { t.Error("deleted") })
	if <-calls {
		t.Error("the first Node replaces one")
	}
	for _, uid := range []types.UID{"1", "2"} { // the first is only an update
		if _, err := client.CoreV1().Nodes().Update(t.Context(), node(uid, now), metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if !<-calls || len(calls) > 0 {
		t.Error("not one replaced Node")
	}
}

func TestTunnelTakenDuringARemoval(t *testing.T) {
	h := New(Config{Name: "core-a", Logger: quiet})
	defer h.Close()
	h.nodeRemoved("edge-0001")
	if h.addTunnel(&tunnelConn{id: Identity{Name: "edge-0001", issued: time.Now().Add(-time.Hour)}}) {
		t.Fatal("added")
	}
}

// No yamux session in the bubble: its package-wide pool gives the bubble's timers to other tests.
func TestTunnelsThatMustNotLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		client := fake.NewClientset(edgeNode("edge-0001"))
		h := New(Config{Name: "core-a", Logger: quiet, Nodes: WatchNodes(ctx, client, netip.Prefix{})})
		defer func() { h.Close(); cancel(); synctest.Wait() }()
		synctest.Wait()
		const never = 3 * bootstrapLife
		for id, want := range map[Identity]time.Duration{
			{Name: "system:bootstrap:abcdef", Bootstrap: true}: bootstrapLife,
			{Name: "edge-0001"}: never,
			{Name: "edge-0003"}: never, // joins meanwhile
			{Name: "edge-0002"}: joinTime - joinMargin,
		} {
			start := time.Now()
			id.issued = start
			if id.Name == "edge-0003" {
				time.AfterFunc(5*time.Minute, func() { _, _ = client.CoreV1().Nodes().Create(ctx, edgeNode(id.Name), metav1.CreateOptions{}) })
			}
			ended := make(chan struct{})
			stop := h.limit(id, func() { close(ended) })
			select {
			case <-ended:
			case <-time.After(never):
			}
			stop()
			if d := time.Since(start); d != want {
				t.Errorf("%s: ended after %s", id.Name, d)
			}
		}
	})
}

func TestTunnelWithoutANodeEnds(t *testing.T) {
	h := New(Config{Name: "core-a", Logger: quiet, Nodes: WatchNodes(t.Context(), fake.NewClientset(), netip.Prefix{})})
	defer h.Close()
	eventually(t, h.cfg.Nodes.Synced)
	edge, core := net.Pipe()
	s := tunnel.ClientSession(edge)
	defer s.Close()
	c := &tunnelConn{id: Identity{Name: "edge-0001", issued: time.Now().Add(-joinTime)}, sess: tunnel.ServerSession(core)}
	h.serveTunnel(c)
	if r := *c.reason.Load(); r != reasonExpired {
		t.Fatalf("ended: %s", r)
	}
}
