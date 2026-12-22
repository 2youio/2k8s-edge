// Package hub is 2k8s-hub: it accepts edge tunnels, splices their streams to the
// apiserver, keeps the tunnel registry with its peers and sets EdgeConnected.
package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// ErrNotConnected is returned when no hub holds the node's tunnel.
var ErrNotConnected = errors.New("node not connected")

// Disconnect reasons.
const (
	reasonClosed     = "closed"
	reasonReplaced   = "replaced"   // the same node connected again to this hub
	reasonSuperseded = "superseded" // a later connect on another hub won
	reasonDrain      = "drain"
	reasonShutdown   = "shutdown"
)

// Config configures a Hub.
type Config struct {
	// Name is this hub's name, its core node's name; peers know it by it.
	Name string
	Auth *Authenticator
	// DialAPIServer connects to the kube-apiserver for edge→core streams.
	DialAPIServer func(ctx context.Context) (net.Conn, error)
	// DialPeer connects to a peer hub's peer port.
	DialPeer func(ctx context.Context, addr string) (net.Conn, error)
	// Conditions, if set, keeps EdgeConnected on the Nodes.
	Conditions *ConditionWriter
	Registerer prometheus.Registerer // for the hub's metrics; may be nil
	Logger     *slog.Logger
}

type tunnelConn struct {
	id     Identity
	sess   *yamux.Session
	reason atomic.Pointer[string]
}

// close ends the tunnel; the first reason given is the one counted. On a dead
// connection it can block for seconds.
func (t *tunnelConn) close(reason string) {
	t.reason.CompareAndSwap(nil, &reason)
	_ = t.sess.Close()
}

// Hub holds the tunnels of this core node's edges.
type Hub struct {
	cfg    Config
	log    *slog.Logger
	m      *metrics
	reg    *Registry
	ctx    context.Context
	cancel context.CancelFunc

	draining atomic.Bool

	mu      sync.Mutex // also orders this hub's claims with what peers are sent
	tunnels map[*tunnelConn]struct{}
	byNode  map[string]*tunnelConn
	peers   map[string]*peerClient // outbound, by hub name
}

// New returns a Hub; Close releases it.
func New(cfg Config) *Hub {
	h := &Hub{
		cfg:     cfg,
		log:     cmp.Or(cfg.Logger, slog.Default()),
		reg:     NewRegistry(cfg.Name),
		tunnels: map[*tunnelConn]struct{}{},
		byNode:  map[string]*tunnelConn{},
		peers:   map[string]*peerClient{},
	}
	h.m = newMetrics(cfg.Registerer, h.reg)
	h.ctx, h.cancel = context.WithCancel(context.Background())
	if cfg.Conditions != nil {
		cfg.Conditions.start(h, h.log)
	}
	return h
}

// Ready reports whether the hub takes new tunnels (its NLB health check).
func (h *Hub) Ready() bool { return !h.draining.Load() }

// ServeHTTP accepts a tunnel on tunnel.Path; it is served in the background.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != tunnel.Path {
		http.NotFound(w, r)
		return
	}
	if h.draining.Load() {
		http.Error(w, "hub is stopping", http.StatusServiceUnavailable)
		return
	}
	id, err := h.cfg.Auth.Authenticate(r.Context(), r)
	if err != nil {
		h.log.Info("tunnel refused", "remote", r.RemoteAddr, "err", err)
		code := http.StatusServiceUnavailable
		if errors.Is(err, ErrUnauthenticated) {
			h.m.AuthFailures.Inc()
			code = http.StatusUnauthorized
		}
		http.Error(w, http.StatusText(code), code)
		return
	}
	conn, err := tunnel.Upgrade(w, r)
	if err != nil {
		return
	}
	sess, err := tunnel.ServerSession(conn)
	if err != nil {
		_ = conn.Close()
		return
	}
	// Not served here: net/http would keep the request and its buffers alive.
	go h.serveTunnel(&tunnelConn{id: id, sess: sess})
}

func (h *Hub) serveTunnel(t *tunnelConn) {
	h.addTunnel(t)
	defer h.removeTunnel(t)
	_ = tunnel.Serve(t.sess, h.serveEdgeStream)
}

func (h *Hub) addTunnel(t *tunnelConn) {
	h.mu.Lock()
	h.tunnels[t] = struct{}{}
	var old *tunnelConn
	if !t.id.Bootstrap {
		old = h.byNode[t.id.Name]
		h.byNode[t.id.Name] = t
		h.reg.Claim(t.id.Name)
		h.tellPeersLocked(t.id.Name)
	}
	h.mu.Unlock()
	h.m.Tunnels.WithLabelValues(t.id.kind()).Inc()
	h.m.Connects.WithLabelValues(t.id.kind()).Inc()
	h.log.Info("tunnel up", "name", t.id.Name, "kind", t.id.kind())
	if h.draining.Load() { // Drain or Close may have missed it
		t.close(reasonDrain)
	}
	if old != nil {
		go old.close(reasonReplaced)
	}
	if !t.id.Bootstrap {
		h.settle(t.id.Name)
	}
}

func (h *Hub) removeTunnel(t *tunnelConn) {
	go t.close(reasonClosed) // its claim must not outlive it meanwhile
	h.mu.Lock()
	delete(h.tunnels, t)
	held := h.byNode[t.id.Name] == t
	if held {
		delete(h.byNode, t.id.Name)
		h.reg.Release(t.id.Name)
		h.tellPeersLocked(t.id.Name)
	}
	h.mu.Unlock()
	h.m.Tunnels.WithLabelValues(t.id.kind()).Dec()
	reason := reasonClosed
	if r := t.reason.Load(); r != nil {
		reason = *r
	}
	h.m.Disconnects.WithLabelValues(reason).Inc()
	h.log.Info("tunnel down", "name", t.id.Name, "reason", reason)
	if held {
		h.settle(t.id.Name)
	}
}

// settle follows up every change of claims on nodes: it reports each one's
// tunnel, closes this hub's tunnel if a peer's claim wins, and has the
// condition reconciled.
func (h *Hub) settle(nodes ...string) {
	for _, node := range nodes {
		var lost *tunnelConn
		h.mu.Lock()
		switch holder, ok := h.reg.Holder(node); {
		case !ok:
			h.m.NodeTunnelUp.WithLabelValues(node).Set(0)
		case holder == h.cfg.Name:
			h.m.NodeTunnelUp.WithLabelValues(node).Set(1)
		default:
			h.m.NodeTunnelUp.DeleteLabelValues(node)
			lost = h.byNode[node]
		}
		h.mu.Unlock()
		if lost != nil {
			go lost.close(reasonSuperseded)
		}
		if h.cfg.Conditions != nil {
			h.cfg.Conditions.changed(node)
		}
	}
}

// role tells the ConditionWriter what this hub is to node: its holder, or
// the one to write for it, the lowest-named live hub, while no hub holds it.
func (h *Hub) role(node string) role {
	holder, ok := h.reg.Holder(node)
	switch {
	case ok && holder == h.cfg.Name:
		return roleHolder
	case !ok && h.lowest():
		return roleUnheld
	}
	return roleNone
}

func (h *Hub) lowest() bool { return slices.Min(h.reg.Hubs()) == h.cfg.Name }

func (h *Hub) serveEdgeStream(hd tunnel.Header, st net.Conn) {
	if hd.Target != tunnel.TargetAPIServer {
		label := hd.Target
		if label != tunnel.TargetKubelet && label != tunnel.TargetControl {
			label = "other" // the edge must not grow the metric
		}
		h.m.StreamsRefused.WithLabelValues(label).Inc()
		tunnel.Refuse(st, fmt.Sprintf("target %.64q not allowed", hd.Target))
		return
	}
	up, err := tunnel.Relay(h.ctx, st, func(ctx context.Context) (net.Conn, error) {
		c, err := h.cfg.DialAPIServer(ctx)
		if err != nil {
			h.log.Warn("apiserver unreachable", "err", err)
			return nil, errors.New("apiserver unreachable")
		}
		return c, nil
	})
	if err == nil {
		h.splice("edge_to_core", st, up)
	}
}

// splice copies between an edge-side and a core-side conn, counting both ways.
func (h *Hub) splice(direction string, edge, core net.Conn) {
	g := h.m.StreamsOpen.WithLabelValues(direction)
	g.Inc()
	defer g.Dec()
	tunnel.Splice(edge, core, h.m.Bytes.WithLabelValues("up"), h.m.Bytes.WithLabelValues("down"))
}

// dialLocal opens a stream to target on node's edge if this hub holds its tunnel.
func (h *Hub) dialLocal(ctx context.Context, node, target string) (net.Conn, error) {
	h.mu.Lock()
	t := h.byNode[node]
	h.mu.Unlock()
	if t == nil {
		return nil, ErrNotConnected
	}
	return tunnel.Open(ctx, t.sess, tunnel.Header{Target: target})
}

// DialNode opens a stream to target on node's edge, through the peer holding its tunnel if need be.
func (h *Hub) DialNode(ctx context.Context, node, target string) (net.Conn, error) {
	holder, ok := h.reg.Holder(node)
	if !ok {
		return nil, ErrNotConnected
	}
	if holder == h.cfg.Name {
		return h.dialLocal(ctx, node, target)
	}
	h.mu.Lock()
	var sess *yamux.Session
	if pc := h.peers[holder]; pc != nil {
		sess = pc.sess
	}
	h.mu.Unlock()
	if sess == nil {
		return nil, fmt.Errorf("no connection to peer %s holding %s", holder, node)
	}
	c, err := tunnel.Open(ctx, sess, tunnel.Header{Target: target, Node: node})
	if err == nil {
		h.m.PeerForwards.WithLabelValues("out").Inc()
	}
	return c, err
}

// Drain stops taking tunnels and closes the held ones spread evenly over d (T4).
// If ctx ends first, the rest are closed at once.
func (h *Hub) Drain(ctx context.Context, d time.Duration) {
	list := h.stopTaking()
	h.log.Info("draining", "tunnels", len(list), "over", d)
	if len(list) == 0 {
		return
	}
	step := time.NewTicker(max(d/time.Duration(len(list)), 1))
	defer step.Stop()
	var wg sync.WaitGroup
	for i, t := range list {
		if i > 0 {
			select {
			case <-step.C:
			case <-ctx.Done():
			}
		}
		wg.Go(func() { t.close(reasonDrain) }) // a stalled edge must not delay the others
	}
	wg.Wait()
}

func (h *Hub) stopTaking() []*tunnelConn {
	h.draining.Store(true)
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Collect(maps.Keys(h.tunnels))
}

// Close ends every tunnel and peer connection.
func (h *Hub) Close() {
	h.cancel()
	var wg sync.WaitGroup
	for _, t := range h.stopTaking() {
		wg.Go(func() { t.close(reasonShutdown) })
	}
	wg.Wait()
	if h.cfg.Conditions != nil {
		h.cfg.Conditions.stop()
	}
}
