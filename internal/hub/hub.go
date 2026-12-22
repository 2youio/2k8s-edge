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

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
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
	reasonRemoved    = "removed" // the Node was deleted
	reasonExpired    = "expired" // a token's, or without a Node for too long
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
	// Nodes, if set, has the nodes refused whose Node was deleted.
	Nodes *NodeWatch
	// Conditions, if set, keeps EdgeConnected on the Nodes.
	Conditions *ConditionWriter
	Registerer prometheus.Registerer // for the hub's metrics; may be nil
	Logger     *slog.Logger
}

type tunnelConn struct {
	id     Identity
	sess   *yamux.Session
	reason atomic.Pointer[string]
	// streams counts those to the edge that Drain waits for.
	streams atomic.Int64
}

// close ends the tunnel for reason. On a dead connection it can block for seconds.
func (t *tunnelConn) close(reason string) {
	t.setReason(reason)
	_ = t.sess.Close()
}

// setReason records why the tunnel ends; the first reason is the one counted.
func (t *tunnelConn) setReason(reason string) { t.reason.CompareAndSwap(nil, &reason) }

// Hub holds the tunnels of this core node's edges.
type Hub struct {
	cfg     Config
	started time.Time // in whole seconds, as certificates have them
	log     *slog.Logger
	m       *metrics
	reg     *Registry
	ctx     context.Context
	cancel  context.CancelFunc

	draining atomic.Bool // set under mu: no tunnel is added after that

	kubeletStreams atomic.Int64  // those that Drain waits for
	streamEnded    chan struct{} // wakes Drain

	mu      sync.Mutex // also held from a change of claims until the peers' dirty sets have it
	tunnels map[*tunnelConn]struct{}
	byNode  map[string]*tunnelConn
	peers   map[string]*peerClient // outbound, by hub name
	removed map[string]time.Time   // nodes whose Node was deleted, and when
}

// New returns a Hub; Close releases it.
func New(cfg Config) *Hub {
	h := &Hub{
		cfg:     cfg,
		started: time.Now().Truncate(time.Second),
		log:     cmp.Or(cfg.Logger, slog.Default()),
		reg:     NewRegistry(cfg.Name),
		tunnels: map[*tunnelConn]struct{}{},
		byNode:  map[string]*tunnelConn{},
		peers:   map[string]*peerClient{},
		removed: map[string]time.Time{},

		streamEnded: make(chan struct{}, 1),
	}
	h.m = newMetrics(cfg.Registerer, h)
	h.ctx, h.cancel = context.WithCancel(context.Background())
	if cfg.Conditions != nil {
		cfg.Conditions.start(h.role, h.log)
	}
	if cfg.Nodes != nil {
		cfg.Nodes.onChange(h.nodeMade, h.nodeRemoved)
	}
	return h
}

// Ready reports whether the hub takes new tunnels (the health check of a load balancer).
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
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), tunnel.HandshakeTimeout/2)
		err = h.checkNode(ctx, id)
		cancel()
	}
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
	// Not served here: net/http would keep the request and its buffers alive.
	go h.serveTunnel(&tunnelConn{id: id, sess: tunnel.ServerSession(conn)})
}

func (h *Hub) serveTunnel(t *tunnelConn) {
	if !h.addTunnel(t) {
		_ = t.sess.Close()
		return
	}
	defer h.removeTunnel(t)
	defer h.limit(t.id, func() { t.close(reasonExpired) })()
	_ = tunnel.Serve(t.sess, h.serveEdgeStream)
}

// addTunnel registers t, unless the hub is stopping or the node was removed meanwhile.
func (h *Hub) addTunnel(t *tunnelConn) bool {
	h.mu.Lock()
	if h.draining.Load() || h.isRemovedLocked(t.id) {
		h.mu.Unlock()
		return false
	}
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
	if old != nil {
		go old.close(reasonReplaced)
	}
	if !t.id.Bootstrap {
		h.settle(t.id.Name)
	}
	return true
}

func (h *Hub) removeTunnel(t *tunnelConn) {
	t.setReason(reasonClosed)
	go func() { _ = t.sess.Close() }() // the claim must not wait for it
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
	reason := *t.reason.Load()
	h.m.Disconnects.WithLabelValues(reason).Inc()
	h.log.Info("tunnel down", "name", t.id.Name, "reason", reason)
	if held {
		h.settle(t.id.Name)
	}
}

// settle follows up every change of claims on the named nodes: it closes this hub's
// tunnel if a peer's claim wins, and has the condition reconciled.
func (h *Hub) settle(names ...string) {
	for _, node := range names {
		var lost *tunnelConn
		h.mu.Lock()
		if holder, ok := h.reg.Holder(node); ok && holder != h.cfg.Name {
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

var _ nodes.Tunnels = (*Hub)(nil)

// HasTunnel reports whether any hub holds node's tunnel.
func (h *Hub) HasTunnel(node string) bool {
	_, ok := h.reg.Holder(node)
	return ok
}

func (h *Hub) lowest() bool { return slices.Min(h.reg.Hubs()) == h.cfg.Name }

func (h *Hub) serveEdgeStream(hd tunnel.Header, st net.Conn) {
	if hd.Target != tunnel.TargetAPIServer {
		label := hd.Target
		if label != tunnel.TargetKubelet && label != tunnel.TargetPod && label != tunnel.TargetControl {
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
		h.splice("edge_to_core", tunnel.Splice, st, up)
	}
}

// splice copies between an edge-side and a core-side conn, counting both ways.
func (h *Hub) splice(direction string, splice tunnel.Splicer, edge, core net.Conn) {
	g := h.m.StreamsOpen.WithLabelValues(direction)
	g.Inc()
	defer g.Dec()
	splice(edge, core, h.m.Bytes.WithLabelValues("up"), h.m.Bytes.WithLabelValues("down"))
}

// hold has Drain wait for a stream, counted in n, until release is called.
func (h *Hub) hold(n *atomic.Int64) (release func()) {
	n.Add(1)
	return func() {
		n.Add(-1)
		select {
		case h.streamEnded <- struct{}{}:
		default:
		}
	}
}

// dialLocal opens a stream to hd.Node's edge if this hub holds its tunnel.
func (h *Hub) dialLocal(ctx context.Context, hd tunnel.Header) (net.Conn, error) {
	t := h.localTunnel(hd.Node)
	if t == nil {
		return nil, ErrNotConnected
	}
	return tunnel.Open(ctx, t.sess, tunnel.Header{Target: hd.Target, Addr: hd.Addr})
}

// localTunnel returns the node's tunnel, nil if this hub does not hold it.
func (h *Hub) localTunnel(node string) *tunnelConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.byNode[node]
}

// dialNode is dialLocal, or the same through the peer holding the node's tunnel. Its
// streams go to spliceToEdge, which counts them.
func (h *Hub) dialNode(ctx context.Context, hd tunnel.Header) (net.Conn, error) {
	holder, ok := h.reg.Holder(hd.Node)
	if !ok {
		return nil, ErrNotConnected
	}
	if holder == h.cfg.Name {
		return h.dialLocal(ctx, hd)
	}
	sess := h.peerSession(holder)
	if sess == nil {
		return nil, fmt.Errorf("no connection to peer %s, which holds its tunnel", holder)
	}
	c, err := tunnel.Open(ctx, sess, hd)
	if err == nil {
		h.m.PeerForwards.WithLabelValues("out").Inc()
	}
	return c, err
}

// spliceToEdge copies between a stream to hd.Node's edge and its opener. Unless it is
// expendable, Drain leaves the tunnel it runs in for last.
func (h *Hub) spliceToEdge(hd tunnel.Header, edge, core net.Conn) {
	if t := h.localTunnel(hd.Node); t != nil && !hd.Expendable {
		defer h.hold(&t.streams)()
	}
	h.splice("core_to_edge", hd.Splice(), edge, core)
}

// peerSession returns the connection to a peer hub, nil while there is none.
func (h *Hub) peerSession(peer string) *yamux.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pc := h.peers[peer]; pc != nil {
		return pc.sess
	}
	return nil
}

// Drain stops taking tunnels and closes the held ones spread evenly over d (T4), those
// with streams last; then it waits for the rest of d while streams to kubelets and pods are open.
// If ctx ends first, what is left is closed at once.
func (h *Hub) Drain(ctx context.Context, d time.Duration) {
	list := h.stopTaking()
	h.log.Info("draining", "tunnels", len(list), "streams", h.kubeletStreams.Load(), "over", d)
	next := time.Now()
	deadline, step := next.Add(d), d/time.Duration(max(len(list), 1))
	wait := func(until time.Time) (over bool) {
		left := time.Until(until)
		if left <= 0 || ctx.Err() != nil {
			return true
		}
		select {
		case <-time.After(left):
		case <-h.streamEnded:
		case <-ctx.Done():
		}
		return false
	}
	var wg sync.WaitGroup
	for len(list) > 0 {
		// The latest time that still leaves a step before each of the others.
		due := deadline.Add(-step * time.Duration(len(list)-1))
		i := slices.IndexFunc(list, func(t *tunnelConn) bool { return t.streams.Load() == 0 })
		if i < 0 {
			i = 0
		} else if next.Before(due) {
			due = next
		}
		if !wait(due) {
			continue // a stream may have ended or begun
		}
		t := list[i]
		list = slices.Delete(list, i, i+1)
		next = time.Now().Add(step)
		wg.Go(func() { t.close(reasonDrain) }) // a stalled edge must not delay the others
	}
	for h.kubeletStreams.Load() > 0 && !wait(deadline) {
	}
	wg.Wait()
}

func (h *Hub) stopTaking() []*tunnelConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.draining.Store(true)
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
