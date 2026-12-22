// Package hub is 2k8s-hub: it accepts edge tunnels, splices their streams to the
// apiserver, keeps the tunnel registry with its peers and sets EdgeConnected.
package hub

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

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
	Metrics    *Metrics
	Logger     *slog.Logger
}

type tunnelConn struct {
	id     Identity
	sess   *yamux.Session
	since  time.Time
	reason atomic.Pointer[string]
}

func (t *tunnelConn) close(reason string) {
	t.reason.CompareAndSwap(nil, &reason)
	_ = t.sess.Close()
}

// Hub holds the tunnels of this core node's edges.
type Hub struct {
	cfg    Config
	log    *slog.Logger
	m      *Metrics
	reg    *Registry
	ctx    context.Context
	cancel context.CancelFunc

	draining atomic.Bool
	gen      atomic.Uint64

	mu        sync.Mutex
	tunnels   map[*tunnelConn]struct{}
	byNode    map[string]*tunnelConn
	lastSince time.Time
	peers     map[string]*peerClient     // outbound, by hub name
	subs      map[*subscription]struct{} // outbound control streams
}

// New returns a Hub; Close releases it.
func New(cfg Config) *Hub {
	h := &Hub{
		cfg:     cfg,
		log:     cfg.Logger,
		reg:     NewRegistry(cfg.Name),
		tunnels: map[*tunnelConn]struct{}{},
		byNode:  map[string]*tunnelConn{},
		peers:   map[string]*peerClient{},
		subs:    map[*subscription]struct{}{},
	}
	if h.log == nil {
		h.log = slog.Default()
	}
	h.m = cfg.Metrics
	if h.m == nil {
		h.m = NewMetrics(nil, h.reg.Conflicts)
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	if cfg.Conditions != nil {
		cfg.Conditions.start(h)
	}
	return h
}

// Registry returns the hub's tunnel registry.
func (h *Hub) Registry() *Registry { return h.reg }

// Ready reports whether the hub takes new tunnels (its NLB health check).
func (h *Hub) Ready() bool { return !h.draining.Load() }

// ServeHTTP accepts a tunnel on tunnel.Path and serves it until it ends.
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
		h.m.AuthFailures.Inc()
		h.log.Info("tunnel refused", "remote", r.RemoteAddr, "err", err)
		code := http.StatusUnauthorized
		if !errors.Is(err, ErrUnauthenticated) {
			code = http.StatusServiceUnavailable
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
	t := h.addTunnel(id, sess)
	defer h.removeTunnel(t)
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		go h.serveEdgeStream(st)
	}
}

func kindOf(id Identity) string {
	if id.Bootstrap {
		return "bootstrap"
	}
	return "node"
}

func (h *Hub) addTunnel(id Identity, sess *yamux.Session) *tunnelConn {
	t := &tunnelConn{id: id, sess: sess}
	h.mu.Lock()
	h.tunnels[t] = struct{}{}
	var old *tunnelConn
	if !id.Bootstrap {
		t.since = time.Now()
		if !t.since.After(h.lastSince) {
			t.since = h.lastSince.Add(time.Nanosecond)
		}
		h.lastSince = t.since
		old = h.byNode[id.Name]
		h.byNode[id.Name] = t
		h.reg.SetLocal(id.Name, t.since)
		h.broadcastLocked(peerMsg{Type: msgClaim, Node: id.Name, Since: t.since})
		h.reportLocked(id.Name)
	}
	h.mu.Unlock()
	h.m.Tunnels.WithLabelValues(kindOf(id)).Inc()
	h.m.Connects.WithLabelValues(kindOf(id)).Inc()
	h.log.Info("tunnel up", "name", id.Name, "bootstrap", id.Bootstrap)
	if !id.Bootstrap {
		if old != nil {
			old.close(reasonReplaced)
		}
		h.resolve(id.Name)
		h.conditionChanged(id.Name)
	}
	return t
}

func (h *Hub) removeTunnel(t *tunnelConn) {
	_ = t.sess.Close()
	reason := reasonClosed
	if r := t.reason.Load(); r != nil {
		reason = *r
	}
	h.mu.Lock()
	delete(h.tunnels, t)
	released := false
	if !t.id.Bootstrap && h.byNode[t.id.Name] == t {
		delete(h.byNode, t.id.Name)
		released = h.reg.DeleteLocal(t.id.Name, t.since)
		h.broadcastLocked(peerMsg{Type: msgRelease, Node: t.id.Name, Since: t.since})
		h.reportLocked(t.id.Name)
	}
	h.mu.Unlock()
	h.m.Tunnels.WithLabelValues(kindOf(t.id)).Dec()
	h.m.Disconnects.WithLabelValues(reason).Inc()
	h.log.Info("tunnel down", "name", t.id.Name, "reason", reason)
	if released {
		h.conditionChanged(t.id.Name)
	}
}

// resolve closes this hub's tunnel for node if another hub's claim wins,
// and leaves the node's up metric to the holder.
func (h *Hub) resolve(node string) {
	holder, _, ok := h.reg.Holder(node)
	if !ok || holder == h.cfg.Name {
		return
	}
	h.mu.Lock()
	h.reportLocked(node)
	t := h.byNode[node]
	h.mu.Unlock()
	if t != nil {
		h.log.Info("tunnel superseded", "node", node, "holder", holder)
		t.close(reasonSuperseded)
	}
}

// reportLocked sets node's up metric: 1 if held here, 0 if held nowhere, and
// no series if held by a peer, which reports it. h.mu must be held.
func (h *Hub) reportLocked(node string) {
	switch holder, _, ok := h.reg.Holder(node); {
	case !ok:
		h.m.NodeTunnelUp.WithLabelValues(node).Set(0)
	case holder == h.cfg.Name:
		h.m.NodeTunnelUp.WithLabelValues(node).Set(1)
	default:
		h.m.NodeTunnelUp.DeleteLabelValues(node)
	}
}

// reportUnheld lets the responsible hub report a node whose holder is gone.
func (h *Hub) reportUnheld(node string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reportLocked(node)
}

func (h *Hub) conditionChanged(node string) {
	if h.cfg.Conditions != nil {
		h.cfg.Conditions.changed(node)
	}
}

// holdsLocal, held, responsible and reportUnheld answer the ConditionWriter.
func (h *Hub) holdsLocal(node string) bool {
	holder, _, ok := h.reg.Holder(node)
	return ok && holder == h.cfg.Name
}

func (h *Hub) held(node string) bool {
	_, _, ok := h.reg.Holder(node)
	return ok
}

// responsible reports whether this hub writes for nodes no hub holds: the lowest-named live hub.
func (h *Hub) responsible() bool {
	return slices.Min(h.reg.Hubs()) == h.cfg.Name
}

func (h *Hub) serveEdgeStream(st net.Conn) {
	hd, err := tunnel.ReadHeader(st)
	if err != nil {
		_ = st.Close()
		return
	}
	if hd.Target != tunnel.TargetAPIServer {
		h.refuse(st, hd.Target)
		return
	}
	ctx, cancel := context.WithTimeout(h.ctx, tunnel.HandshakeTimeout)
	up, err := h.cfg.DialAPIServer(ctx)
	cancel()
	if err != nil {
		h.log.Warn("apiserver unreachable", "err", err)
		tunnel.Refuse(st, "apiserver unreachable")
		return
	}
	if tunnel.Admit(st) != nil {
		_ = st.Close()
		_ = up.Close()
		return
	}
	h.splice("edge_to_core", st, up)
}

// splice copies between an edge-side and a core-side conn, counting both ways.
func (h *Hub) splice(direction string, edge, core net.Conn) {
	g := h.m.StreamsOpen.WithLabelValues(direction)
	g.Inc()
	defer g.Dec()
	tunnel.Splice(edge, core, h.m.Bytes.WithLabelValues("up"), h.m.Bytes.WithLabelValues("down"))
}

// refuse refuses a stream for target, counting unknown targets as "other".
func (h *Hub) refuse(st net.Conn, target string) {
	label := target
	switch target {
	case tunnel.TargetAPIServer, tunnel.TargetKubelet, tunnel.TargetControl:
	default:
		label = "other"
	}
	h.m.StreamsRefused.WithLabelValues(label).Inc()
	tunnel.Refuse(st, "target "+target+" not allowed")
}

// DialNode opens a stream to target on node's edge, through the peer holding its tunnel if need be.
func (h *Hub) DialNode(ctx context.Context, node, target string) (net.Conn, error) {
	holder, _, ok := h.reg.Holder(node)
	if !ok {
		return nil, ErrNotConnected
	}
	if holder == h.cfg.Name {
		h.mu.Lock()
		t := h.byNode[node]
		h.mu.Unlock()
		if t == nil {
			return nil, ErrNotConnected
		}
		return tunnel.Open(ctx, t.sess, tunnel.Header{Target: target})
	}
	h.mu.Lock()
	pc := h.peers[holder]
	h.mu.Unlock()
	var sess *yamux.Session
	if pc != nil {
		sess = pc.session()
	}
	if sess == nil {
		return nil, errors.New("no connection to peer " + holder + " holding " + node)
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
	h.draining.Store(true)
	h.mu.Lock()
	list := make([]*tunnelConn, 0, len(h.tunnels))
	for t := range h.tunnels {
		list = append(list, t)
	}
	h.mu.Unlock()
	h.log.Info("draining", "tunnels", len(list), "over", d)
	if len(list) == 0 {
		return
	}
	step := d / time.Duration(len(list))
	tick := time.NewTicker(max(step, time.Nanosecond))
	defer tick.Stop()
	for i, t := range list {
		if i > 0 && ctx.Err() == nil {
			select {
			case <-tick.C:
			case <-ctx.Done():
			}
		}
		t.close(reasonDrain)
	}
}

// Close ends every tunnel and peer connection.
func (h *Hub) Close() {
	h.draining.Store(true)
	h.cancel()
	h.mu.Lock()
	for t := range h.tunnels {
		t.close(reasonShutdown)
	}
	h.mu.Unlock()
	if h.cfg.Conditions != nil {
		h.cfg.Conditions.stop()
	}
}
