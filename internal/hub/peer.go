package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// Registry messages a hub sends its peers on the control stream.
const (
	msgSync    = "sync"    // first message: the sender's name and all its claims
	msgClaim   = "claim"   // the sender holds Node since Since
	msgRelease = "release" // the sender no longer holds Node's tunnel from Since
)

type peerMsg struct {
	Type   string               `json:"type"`
	Hub    string               `json:"hub,omitempty"`
	Claims map[string]time.Time `json:"claims,omitempty"`
	Node   string               `json:"node,omitempty"`
	Since  time.Time            `json:"since,omitzero"`
}

// subQueue bounds the messages waiting for a slow peer; past it the peer resyncs.
const subQueue = 16384

type subscription struct{ ch chan peerMsg }

// broadcastLocked queues m for every peer; h.mu must be held.
func (h *Hub) broadcastLocked(m peerMsg) {
	for s := range h.subs {
		select {
		case s.ch <- m:
		default:
			close(s.ch)
			delete(h.subs, s)
		}
	}
}

// Peer is another hub, as discovered.
type Peer struct {
	Name string
	Addr string // host:port of its peer listener
}

// SetPeers connects to every peer in the list and drops the others.
func (h *Hub) SetPeers(peers []Peer) {
	want := map[string]string{}
	for _, p := range peers {
		if p.Name != h.cfg.Name {
			want[p.Name] = p.Addr
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return
	}
	for name, pc := range h.peers {
		if addr, ok := want[name]; !ok || addr != pc.addr {
			pc.cancel()
			delete(h.peers, name)
		}
	}
	for name, addr := range want {
		if _, ok := h.peers[name]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(h.ctx)
		pc := &peerClient{h: h, name: name, addr: addr, cancel: cancel}
		h.peers[name] = pc
		go pc.run(ctx)
	}
}

// peerClient keeps this hub's outbound connection to one peer: it sends our
// claims there and carries streams we forward to the peer's tunnels.
type peerClient struct {
	h      *Hub
	name   string
	addr   string
	cancel context.CancelFunc
	mu     sync.Mutex
	sess   *yamux.Session
}

func (pc *peerClient) session() *yamux.Session {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.sess
}

func (pc *peerClient) run(ctx context.Context) {
	bo := tunnel.Backoff{Min: 500 * time.Millisecond, Max: 10 * time.Second}
	for ctx.Err() == nil {
		start := time.Now()
		err := pc.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > 30*time.Second {
			bo.Reset()
		}
		pc.h.log.Warn("peer connection down", "peer", pc.name, "addr", pc.addr, "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(bo.Next()):
		}
	}
}

func (pc *peerClient) connect(ctx context.Context) error {
	h := pc.h
	dctx, cancel := context.WithTimeout(ctx, tunnel.HandshakeTimeout)
	conn, err := h.cfg.DialPeer(dctx, pc.addr)
	cancel()
	if err != nil {
		return err
	}
	sess, err := tunnel.ClientSession(conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer sess.Close()
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()
	ctl, err := tunnel.Open(ctx, sess, tunnel.Header{Target: tunnel.TargetControl})
	if err != nil {
		return err
	}
	sub := &subscription{ch: make(chan peerMsg, subQueue)}
	h.mu.Lock()
	claims := h.reg.LocalClaims()
	h.subs[sub] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.subs, sub)
		h.mu.Unlock()
	}()
	enc := json.NewEncoder(ctl)
	if err := enc.Encode(peerMsg{Type: msgSync, Hub: h.cfg.Name, Claims: claims}); err != nil {
		return err
	}
	pc.mu.Lock()
	pc.sess = sess
	pc.mu.Unlock()
	defer func() {
		pc.mu.Lock()
		pc.sess = nil
		pc.mu.Unlock()
	}()
	h.log.Info("peer connected", "peer", pc.name)
	for {
		select {
		case <-sess.CloseChan():
			return errors.New("session closed")
		case m, ok := <-sub.ch:
			if !ok {
				return errors.New("peer too slow, resyncing")
			}
			if err := enc.Encode(m); err != nil {
				return err
			}
		}
	}
}

// ServePeers accepts peer hubs' connections on ln until it is closed.
func (h *Hub) ServePeers(ln net.Listener) error {
	stop := context.AfterFunc(h.ctx, func() { _ = ln.Close() })
	defer stop()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if h.ctx.Err() != nil {
				return nil
			}
			return err
		}
		go h.servePeerConn(conn)
	}
}

func (h *Hub) servePeerConn(conn net.Conn) {
	sess, err := tunnel.ServerSession(conn)
	if err != nil {
		_ = conn.Close()
		return
	}
	stop := context.AfterFunc(h.ctx, func() { _ = sess.Close() })
	defer stop()
	defer sess.Close()
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		go h.servePeerStream(st)
	}
}

func (h *Hub) servePeerStream(st net.Conn) {
	hd, err := tunnel.ReadHeader(st)
	if err != nil {
		_ = st.Close()
		return
	}
	if hd.Target == tunnel.TargetControl {
		h.serveControl(st)
		return
	}
	h.forwardToEdge(st, hd)
}

// serveControl applies a peer's registry messages until its control stream ends,
// then forgets that peer's claims.
func (h *Hub) serveControl(st net.Conn) {
	defer st.Close()
	if tunnel.Admit(st) != nil {
		return
	}
	dec := json.NewDecoder(st)
	var m peerMsg
	if err := dec.Decode(&m); err != nil || m.Type != msgSync || m.Hub == "" || m.Hub == h.cfg.Name {
		h.log.Warn("bad peer hello", "err", err, "hub", m.Hub)
		return
	}
	peer, gen := m.Hub, h.gen.Add(1)
	h.reg.SyncRemote(peer, gen, m.Claims)
	h.m.Peers.Inc()
	h.log.Info("peer joined", "peer", peer, "claims", len(m.Claims))
	for node := range m.Claims {
		h.resolve(node)
	}
	defer func() {
		h.m.Peers.Dec()
		nodes := h.reg.DropRemote(peer, gen)
		h.log.Info("peer left", "peer", peer, "claims", len(nodes))
		for _, n := range nodes {
			h.conditionChanged(n)
		}
	}()
	for {
		m = peerMsg{}
		if err := dec.Decode(&m); err != nil {
			return
		}
		switch m.Type {
		case msgClaim:
			if h.reg.ClaimRemote(peer, gen, m.Node, m.Since) {
				h.resolve(m.Node)
			}
		case msgRelease:
			if h.reg.ReleaseRemote(peer, gen, m.Node, m.Since) {
				h.conditionChanged(m.Node)
			}
		default:
			h.log.Warn("unknown peer message", "peer", peer, "type", m.Type)
		}
	}
}

// forwardToEdge carries a peer's stream to the edge whose tunnel this hub holds.
func (h *Hub) forwardToEdge(st net.Conn, hd tunnel.Header) {
	h.mu.Lock()
	t := h.byNode[hd.Node]
	h.mu.Unlock()
	if t == nil {
		tunnel.Refuse(st, fmt.Sprintf("node %q not held by %s", hd.Node, h.cfg.Name))
		return
	}
	ctx, cancel := context.WithTimeout(h.ctx, tunnel.HandshakeTimeout)
	edge, err := tunnel.Open(ctx, t.sess, tunnel.Header{Target: hd.Target})
	cancel()
	if err != nil {
		tunnel.Refuse(st, err.Error())
		return
	}
	if tunnel.Admit(st) != nil {
		_ = st.Close()
		_ = edge.Close()
		return
	}
	h.m.PeerForwards.WithLabelValues("in").Inc()
	h.splice("core_to_edge", edge, st)
}
