package hub

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// mesh connects every hub to every other.
func mesh(hubs ...*testHub) {
	var peers []Peer
	for _, h := range hubs {
		peers = append(peers, h.peer())
	}
	for _, h := range hubs {
		h.SetPeers(peers)
	}
}

func holderIs(h *testHub, node, want string) func() bool {
	return func() bool {
		got, _, ok := h.reg_().Holder(node)
		return ok && got == want
	}
}

func TestEveryHubKnowsTheHolder(t *testing.T) {
	p := newPKI(t)
	a, b, c := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{}), startHub(t, p, "core-c", hubOpts{})
	nodeEdge(t, p, a, "edge-early") // before the mesh: sent in the full sync
	mesh(a, b, c)
	nodeEdge(t, p, b, "edge-late") // after: sent as a claim
	for _, h := range []*testHub{a, b, c} {
		eventually(t, holderIs(h, "edge-early", "core-a"))
		eventually(t, holderIs(h, "edge-late", "core-b"))
		eventually(t, func() bool { return metric(h.m.Peers) == 2 })
	}
}

func TestStreamThroughPeer(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	eventually(t, func() bool { return b.peers["core-a"] != nil && b.peers["core-a"].session() != nil })

	c, err := b.DialNode(context.Background(), "edge-0001", tunnel.TargetKubelet)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "logs")
	if metric(b.m.PeerForwards.WithLabelValues("out")) != 1 || metric(a.m.PeerForwards.WithLabelValues("in")) != 1 {
		t.Fatal("forwards not counted")
	}
	c.Close()
}

func TestForwardToUnheldNodeRefused(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	eventually(t, func() bool { return b.peers["core-a"] != nil && b.peers["core-a"].session() != nil })
	_, err := tunnel.Open(context.Background(), b.peers["core-a"].session(),
		tunnel.Header{Target: tunnel.TargetKubelet, Node: "edge-9"})
	if err == nil {
		t.Fatal("forward to an unheld node admitted")
	}
	// The edge refuses the target: the forward is refused too.
	nodeEdge(t, p, a, "edge-1")
	if _, err := tunnel.Open(context.Background(), b.peers["core-a"].session(),
		tunnel.Header{Target: "shell", Node: "edge-1"}); err == nil {
		t.Fatal("refused edge target admitted")
	}
}

func TestDialNodeWithoutPeerConnection(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	a.SetPeers([]Peer{b.peer()}) // a→b only: b knows a's claims, but cannot reach a
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	if _, err := b.DialNode(context.Background(), "edge-0001", tunnel.TargetKubelet); err == nil {
		t.Fatal("dialled without a peer connection")
	}
}

func TestTwoClaimsLaterConnectWins(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	old := nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	nodeEdge(t, p, b, "edge-0001") // reconnected to b before a noticed

	eventually(t, func() bool { return closed(old) })
	for _, h := range []*testHub{a, b} {
		eventually(t, holderIs(h, "edge-0001", "core-b"))
	}
	eventually(t, func() bool { return metric(a.m.Disconnects.WithLabelValues(reasonSuperseded)) == 1 })
	eventually(t, func() bool { return a.reg_().Conflicts() == 0 && b.reg_().Conflicts() == 0 })
	if got := testutilCount(a, "edge-0001"); got != 0 {
		t.Fatalf("loser still reports the node: %d series", got)
	}
	if metric(b.m.NodeTunnelUp.WithLabelValues("edge-0001")) != 1 {
		t.Fatal("holder does not report the node")
	}
}

func TestPeerLeavingTakesItsClaims(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	a.Close()
	eventually(t, func() bool { return !b.held("edge-0001") })
	eventually(t, func() bool { return metric(b.m.Peers) == 0 })
	if !b.responsible() {
		t.Fatal("last hub not responsible")
	}
}

func TestSetPeersDropsRemoved(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	a.SetPeers(nil)
	eventually(t, func() bool { return !b.held("edge-0001") })
	a.SetPeers([]Peer{b.peer(), a.peer()}) // itself is ignored
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	if len(a.peers) != 1 {
		t.Fatalf("peers %v", a.peers)
	}
	a.SetPeers([]Peer{{Name: "core-b", Addr: "127.0.0.1:1"}}) // moved: reconnect to the new address
	eventually(t, func() bool { return !b.held("edge-0001") })
}

func TestReleaseReachesPeers(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	s := nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	s.Close()
	eventually(t, func() bool { return !b.held("edge-0001") })
}

func TestSlowPeerResyncs(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	eventually(t, func() bool { return metric(b.m.Peers) == 1 })
	// Overflow a's queue to b: the subscription is closed and a resyncs.
	a.mu.Lock()
	for i := 0; i < 100*subQueue && len(a.subs) > 0; i++ {
		a.broadcastLocked(peerMsg{Type: msgRelease, Node: "x"})
	}
	n := len(a.subs)
	a.mu.Unlock()
	if n != 0 {
		t.Fatalf("subscription kept: %d", n)
	}
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
}

func TestBadPeerHello(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	conn, err := net.Dial("tcp", a.peerAddr)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := tunnel.ClientSession(conn)
	defer s.Close()
	for _, hello := range []peerMsg{{Type: msgClaim, Hub: "x"}, {Type: msgSync}, {Type: msgSync, Hub: "core-a"}} {
		c, err := tunnel.Open(context.Background(), s, tunnel.Header{Target: tunnel.TargetControl})
		if err != nil {
			t.Fatal(err)
		}
		_ = jsonEncode(c, hello)
		buf := make([]byte, 1)
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(buf); err == nil {
			t.Fatalf("hello %+v kept open", hello)
		}
	}
	if metric(a.m.Peers) != 0 {
		t.Fatal("bad hello counted as peer")
	}
}

func TestUnknownPeerMessageIgnored(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	conn, _ := net.Dial("tcp", a.peerAddr)
	s, _ := tunnel.ClientSession(conn)
	defer s.Close()
	c, err := tunnel.Open(context.Background(), s, tunnel.Header{Target: tunnel.TargetControl})
	if err != nil {
		t.Fatal(err)
	}
	since := time.Now()
	_ = jsonEncode(c, peerMsg{Type: msgSync, Hub: "core-z"})
	_ = jsonEncode(c, peerMsg{Type: "gossip"})
	_ = jsonEncode(c, peerMsg{Type: msgClaim, Node: "edge-1", Since: since})
	eventually(t, holderIs(a, "edge-1", "core-z"))
	_ = jsonEncode(c, peerMsg{Type: msgRelease, Node: "edge-1", Since: since})
	eventually(t, func() bool { return !a.held("edge-1") })
}

func TestServePeersStopsOnClose(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	done := make(chan error, 1)
	go func() { done <- a.ServePeers(ln) }()
	a.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServePeers did not return")
	}
	a.SetPeers([]Peer{{Name: "core-b", Addr: "127.0.0.1:1"}}) // ignored after Close
	if len(a.peers) != 0 {
		t.Fatal("peer started after Close")
	}
}

func TestServePeersListenerError(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ln.Close()
	if err := a.ServePeers(ln); err == nil {
		t.Fatal("closed listener served")
	}
}

func TestPeerMutualTLS(t *testing.T) {
	p := newPKI(t)
	dir := t.TempDir()
	peer := p.hubCA.Issue(t, tunneltest.Leaf{CN: PeerServerName, DNS: []string{PeerServerName}})
	srvCfg, cliCfg, err := PeerTLS(tunneltest.Write(t, dir, "p.crt", peer.CertPEM),
		tunneltest.Write(t, dir, "p.key", peer.KeyPEM), tunneltest.Write(t, dir, "ca.crt", p.hubCA.PEM))
	if err != nil {
		t.Fatal(err)
	}
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvCfg)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = b.ServePeers(ln) }()
	dialer := &tls.Dialer{Config: cliCfg}
	a.cfg.DialPeer = func(ctx context.Context, addr string) (net.Conn, error) { return dialer.DialContext(ctx, "tcp", addr) }
	a.SetPeers([]Peer{{Name: "core-b", Addr: ln.Addr().String()}})
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))

	// Without a client certificate the peer listener refuses.
	noCert := &tls.Dialer{Config: &tls.Config{RootCAs: p.hubCA.Pool(), ServerName: PeerServerName}}
	c, err := noCert.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err == nil {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err = c.Read(make([]byte, 1)); err == nil {
			t.Fatal("peer without certificate accepted")
		}
	}
}
