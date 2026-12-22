package hub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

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
		got, ok := h.reg.Holder(node)
		return ok && got == want
	}
}

func TestEveryHubKnowsTheHolder(t *testing.T) {
	p := newPKI(t)
	a, b, c := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{}), startHub(t, p, "core-c", hubOpts{})
	nodeEdge(t, p, a, "edge-early") // before the mesh: told on connecting
	mesh(a, b, c)
	nodeEdge(t, p, b, "edge-late") // after: told on the change
	for _, h := range []*testHub{a, b, c} {
		eventually(t, holderIs(h, "edge-early", "core-a"))
		eventually(t, holderIs(h, "edge-late", "core-b"))
		eventually(t, func() bool { return h.peerCount(t) == 2 })
	}
}

func TestStreamThroughPeer(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	eventually(t, func() bool { return b.peerSession("core-a") != nil })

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
	eventually(t, func() bool { return b.peerSession("core-a") != nil })
	_, err := tunnel.Open(context.Background(), b.peerSession("core-a"),
		tunnel.Header{Target: tunnel.TargetKubelet, Node: "edge-9"})
	if err == nil {
		t.Fatal("forward to an unheld node admitted")
	}
	// The edge refuses the target: the forward is refused too.
	nodeEdge(t, p, a, "edge-1")
	if _, err := tunnel.Open(context.Background(), b.peerSession("core-a"),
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

	eventually(t, func() bool { return old.IsClosed() })
	for _, h := range []*testHub{a, b} {
		eventually(t, holderIs(h, "edge-0001", "core-b"))
	}
	eventually(t, func() bool { return metric(a.m.Disconnects.WithLabelValues(reasonSuperseded)) == 1 })
	eventually(t, func() bool { return a.reg.Conflicts() == 0 && b.reg.Conflicts() == 0 })
	if got := a.nodeUp(t); got != "" {
		t.Fatalf("loser still reports the node: %s", got)
	}
	if b.nodeUp(t) != "edge-0001=1" {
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
	eventually(t, func() bool { return !b.HasTunnel("edge-0001") })
	eventually(t, func() bool { return b.peerCount(t) == 0 })
	if !b.lowest() {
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
	eventually(t, func() bool { return !b.HasTunnel("edge-0001") })
	a.SetPeers([]Peer{b.peer(), a.peer()}) // itself is ignored
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	if len(a.peers) != 1 {
		t.Fatalf("peers %v", a.peers)
	}
	a.SetPeers([]Peer{{Name: "core-b", Addr: "127.0.0.1:1"}}) // moved: reconnect to the new address
	eventually(t, func() bool { return !b.HasTunnel("edge-0001") })
}

func TestReleaseReachesPeers(t *testing.T) {
	p := newPKI(t)
	a, b := startHub(t, p, "core-a", hubOpts{}), startHub(t, p, "core-b", hubOpts{})
	mesh(a, b)
	s := nodeEdge(t, p, a, "edge-0001")
	eventually(t, holderIs(b, "edge-0001", "core-a"))
	s.Close()
	eventually(t, func() bool { return !b.HasTunnel("edge-0001") })
}

// rawPeer opens a control stream to h as a hand-driven peer.
func rawPeer(t *testing.T, h *testHub) (*json.Encoder, net.Conn) {
	t.Helper()
	conn, err := net.Dial("tcp", h.peerAddr)
	if err != nil {
		t.Fatal(err)
	}
	s := tunnel.ClientSession(conn)
	t.Cleanup(func() { s.Close() })
	c, err := tunnel.Open(context.Background(), s, tunnel.Header{Target: tunnel.TargetControl})
	if err != nil {
		t.Fatal(err)
	}
	return json.NewEncoder(c), c
}

func TestBadPeerHello(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	for _, hello := range []peerMsg{{Node: "x", Since: time.Now()}, {Hub: "core-a"}} {
		enc, c := rawPeer(t, a)
		_ = enc.Encode(hello)
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("hello %+v kept open: %v", hello, err)
		}
	}
	if a.peerCount(t) != 0 {
		t.Fatal("bad hello counted as peer")
	}
}

func TestPeerJoiningAgainReplacesItsClaims(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	old, oldConn := rawPeer(t, a)
	_ = old.Encode(peerMsg{Hub: "core-z"})
	_ = old.Encode(peerMsg{Node: "edge-1", Since: time.Now()})
	eventually(t, holderIs(a, "edge-1", "core-z"))

	again, _ := rawPeer(t, a) // before a noticed that the old connection is dead
	_ = again.Encode(peerMsg{Hub: "core-z"})
	eventually(t, func() bool { return !a.HasTunnel("edge-1") })
	_ = again.Encode(peerMsg{Node: "edge-2", Since: time.Now()})
	eventually(t, holderIs(a, "edge-2", "core-z"))
	oldConn.Close()
	time.Sleep(50 * time.Millisecond)
	if !a.HasTunnel("edge-2") || a.peerCount(t) != 1 {
		t.Fatal("the old connection's end dropped the new one's claims")
	}
	_ = again.Encode(peerMsg{Node: "edge-2"})
	eventually(t, func() bool { return !a.HasTunnel("edge-2") })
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
	cert, key := p.hubCA.Issue(t, tunneltest.Localhost(PeerServerName)).Write(t, dir, "peer")
	srvCfg, cliCfg, err := PeerTLS(cert, key, tunneltest.Write(t, dir, "ca.crt", p.hubCA.PEM))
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

func TestBadPeerMessageEndsTheConnection(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	enc, c := rawPeer(t, a)
	_ = enc.Encode(peerMsg{Hub: "core-z"})
	eventually(t, func() bool { return a.peerCount(t) == 1 })
	_ = enc.Encode("no message")
	eventually(t, c.(*yamux.Stream).Session().IsClosed)
	eventually(t, func() bool { return a.peerCount(t) == 0 })
}
