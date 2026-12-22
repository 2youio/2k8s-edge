package hub

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestNodeTunnelReachesAPIServer(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	s := nodeEdge(t, p, a, "edge-0001")

	c, err := tunnel.Open(context.Background(), s, tunnel.Header{Target: tunnel.TargetAPIServer})
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "GET /api HTTP/1.1")
	if got := metric(a.m.StreamsOpen.WithLabelValues("edge_to_core")); got != 1 {
		t.Fatalf("open streams %v", got)
	}
	c.Close()
	eventually(t, func() bool { return metric(a.m.StreamsOpen.WithLabelValues("edge_to_core")) == 0 })
	if up := metric(a.m.Bytes.WithLabelValues("up")); up != 17 {
		t.Fatalf("bytes up %v", up)
	}
	if down := metric(a.m.Bytes.WithLabelValues("down")); down != 17 {
		t.Fatalf("bytes down %v", down)
	}
	if metric(a.m.Tunnels.WithLabelValues("node")) != 1 || metric(a.m.Connects.WithLabelValues("node")) != 1 {
		t.Fatal("tunnel metrics")
	}
	if a.nodeUp(t) != "edge-0001=1" {
		t.Fatal("node up metric")
	}
}

func TestOtherTargetsRefused(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	s := nodeEdge(t, p, a, "edge-0001")
	ctx := context.Background()
	for target, label := range map[string]string{tunnel.TargetKubelet: "kubelet", "10.0.0.1:22": "other", tunnel.TargetControl: "control"} {
		if _, err := tunnel.Open(ctx, s, tunnel.Header{Target: target}); !errors.Is(err, tunnel.ErrRefused) {
			t.Fatalf("%s: %v", target, err)
		}
		if metric(a.m.StreamsRefused.WithLabelValues(label)) != 1 {
			t.Fatalf("%s not counted as %s", target, label)
		}
	}
	raw, _ := s.OpenStream() // no header: dropped
	_, _ = raw.Write([]byte{0xff, 0xff})
	buf := make([]byte, 1)
	_ = raw.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := raw.Read(buf); err == nil {
		t.Fatal("headerless stream served")
	}
}

func TestAPIServerUnreachable(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{apiserver: "127.0.0.1:1"})
	s := nodeEdge(t, p, a, "edge-0001")
	_, err := tunnel.Open(context.Background(), s, tunnel.Header{Target: tunnel.TargetAPIServer})
	if !errors.Is(err, tunnel.ErrRefused) || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("got %v", err)
	}
}

func TestTunnelAuthentication(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	foreign := tunneltest.NewCA(t, "foreign").Issue(t, tunneltest.NodeLeaf("edge-x")).TLS
	old := tunneltest.NodeLeaf("edge-x")
	old.NotAfter = time.Now().Add(-time.Hour)
	expired := p.clusterCA.Issue(t, old).TLS
	notNode := p.clusterCA.Issue(t, tunneltest.Leaf{CN: "admin", Orgs: []string{"system:masters"}}).TLS

	cases := []struct {
		name  string
		cert  *tls.Certificate
		token string
		want  string
	}{
		{"no credentials", nil, "", "401"},
		{"foreign CA", &foreign, "", ""},
		{"expired", &expired, "", ""},
		{"not a node", &notNode, "", "401"},
		{"bad token", nil, "bad", "401"},
		{"service account token", nil, "sa", "401"},
	}
	for _, c := range cases {
		_, err := dialEdge(t, p, a, c.cert, c.token)
		if err == nil {
			t.Fatalf("%s: tunnel accepted", c.name)
		}
		if c.want != "" && !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	if got := metric(a.m.AuthFailures); got != 4 {
		t.Fatalf("auth failures %v", got)
	}
	if n := len(a.reg.local); n != 0 {
		t.Fatalf("claims %d", n)
	}
}

func TestBootstrapTunnel(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	s, err := dialEdge(t, p, a, nil, "good")
	if err != nil {
		t.Fatal(err)
	}
	go serveKubeletEcho(s)
	c, err := tunnel.Open(context.Background(), s, tunnel.Header{Target: tunnel.TargetAPIServer})
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "csr")
	if metric(a.m.Tunnels.WithLabelValues("bootstrap")) != 1 {
		t.Fatal("bootstrap tunnel not counted")
	}
	if n := len(a.reg.local); n != 0 {
		t.Fatalf("bootstrap tunnel registered: %d claims", n)
	}
	if _, err := a.DialNode(context.Background(), "system:bootstrap:abcdef", tunnel.TargetKubelet); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("bootstrap tunnel reachable by name: %v", err)
	}
}

func TestDialNodeLocal(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	nodeEdge(t, p, a, "edge-0001")
	c, err := a.DialNode(context.Background(), "edge-0001", tunnel.TargetKubelet)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "exec")
	if _, err := a.DialNode(context.Background(), "edge-0002", tunnel.TargetKubelet); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("unknown node: %v", err)
	}
}

func TestSameNodeAgainReplacesOldTunnel(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	old := nodeEdge(t, p, a, "edge-0001")
	since := a.reg.Local("edge-0001")
	nodeEdge(t, p, a, "edge-0001")
	eventually(t, func() bool { return old.IsClosed() })
	eventually(t, func() bool { return metric(a.m.Disconnects.WithLabelValues(reasonReplaced)) == 1 })
	holder, ok := a.reg.Holder("edge-0001")
	if now := a.reg.Local("edge-0001"); !ok || holder != "core-a" || !now.After(since) {
		t.Fatalf("holder %s %v %v", holder, now, ok)
	}
	if a.nodeUp(t) != "edge-0001=1" {
		t.Fatal("node shown down after replacement")
	}
}

func TestDisconnectReleasesClaim(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	s := nodeEdge(t, p, a, "edge-0001")
	s.Close()
	eventually(t, func() bool { return !a.HasTunnel("edge-0001") })
	eventually(t, func() bool { return metric(a.m.Disconnects.WithLabelValues(reasonClosed)) == 1 })
	if a.nodeUp(t) != "" {
		t.Fatal("node still shown up")
	}
	if metric(a.m.Tunnels.WithLabelValues("node")) != 0 {
		t.Fatal("tunnel still counted")
	}
}

func TestNotFoundPath(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	c := p.nodeCert(t, "edge-0001")
	_, err := tunnel.DialWebSocket(context.Background(), tunnel.DialOptions{
		URL:       strings.TrimSuffix(a.url(), tunnel.Path) + "/other",
		TLSConfig: tlsClient(p, &c),
	}, "")
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("got %v", err)
	}
}

func TestDrain(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	var sessions []*yamux.Session
	for _, n := range []string{"edge-1", "edge-2", "edge-3", "edge-4"} {
		sessions = append(sessions, nodeEdge(t, p, a, n))
	}
	start := time.Now()
	closedAt := make([]time.Duration, len(sessions))
	var wg sync.WaitGroup
	for i, s := range sessions {
		wg.Go(func() { <-s.CloseChan(); closedAt[i] = time.Since(start) })
	}
	done := make(chan struct{})
	go func() { a.Drain(context.Background(), 400*time.Millisecond); close(done) }()
	eventually(t, func() bool { return !a.Ready() })

	c := p.nodeCert(t, "edge-5")
	if _, err := dialEdge(t, p, a, &c, ""); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("draining hub took a tunnel: %v", err)
	}
	wg.Wait()
	<-done
	slices.Sort(closedAt)
	if closedAt[0] > 150*time.Millisecond {
		t.Fatalf("first close late: %v", closedAt)
	}
	if closedAt[3] < 250*time.Millisecond {
		t.Fatalf("closes not spread: %v", closedAt)
	}
	eventually(t, func() bool { return metric(a.m.Disconnects.WithLabelValues(reasonDrain)) == 4 })
}

func TestDrainContextEndsClosesRest(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	s1 := nodeEdge(t, p, a, "edge-1")
	s2 := nodeEdge(t, p, a, "edge-2")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.Drain(ctx, time.Hour)
	eventually(t, func() bool { return s1.IsClosed() && s2.IsClosed() })
}

func TestDrainEmpty(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	a.Drain(context.Background(), time.Hour)
	if a.Ready() {
		t.Fatal("ready after drain")
	}
}

func TestCloseEndsTunnels(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	s := nodeEdge(t, p, a, "edge-1")
	a.Close()
	eventually(t, func() bool { return s.IsClosed() })
	eventually(t, func() bool { return metric(a.m.Disconnects.WithLabelValues(reasonShutdown)) == 1 })
}

// deadConn is a connection whose Close hangs, as one to a vanished edge may.
type deadConn struct {
	net.Conn
	gone chan struct{}
}

func (c deadConn) Close() error {
	<-c.gone
	return c.Conn.Close()
}

func TestDeadTunnelDoesNotHoldUpItsReplacement(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	near, far := net.Pipe()
	defer far.Close()
	gone := make(chan struct{})
	defer close(gone)
	sess := tunnel.ServerSession(deadConn{near, gone})
	go a.serveTunnel(&tunnelConn{id: Identity{Name: "edge-1"}, sess: sess})
	eventually(t, func() bool { return a.HasTunnel("edge-1") })

	s := nodeEdge(t, p, a, "edge-1")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := tunnel.Open(ctx, s, tunnel.Header{Target: tunnel.TargetAPIServer})
	if err != nil {
		t.Fatalf("new tunnel held up: %v", err)
	}
	c.Close()
	eventually(t, func() bool { return metric(a.m.Disconnects.WithLabelValues(reasonReplaced)) == 1 })
}

func TestTunnelMissedByDrainNotTaken(t *testing.T) {
	p := newPKI(t)
	a := startHub(t, p, "core-a", hubOpts{})
	a.Drain(context.Background(), 0)
	near, far := net.Pipe()
	defer far.Close()
	sess := tunnel.ServerSession(near) // authenticated before the drain began
	a.serveTunnel(&tunnelConn{id: Identity{Name: "edge-1"}, sess: sess})
	if !sess.IsClosed() || a.HasTunnel("edge-1") || metric(a.m.Connects.WithLabelValues("node")) != 0 {
		t.Fatal("tunnel taken while draining")
	}
}
