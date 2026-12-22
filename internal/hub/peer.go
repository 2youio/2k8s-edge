package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// peerMsg is one registry message on a control stream. The first names the
// sending hub; the others give its claim on Node, or its release if Since is zero.
type peerMsg struct {
	Hub   string    `json:"hub,omitempty"`
	Node  string    `json:"node,omitempty"`
	Since time.Time `json:"since,omitzero"`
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
		if want[name] != pc.addr {
			pc.cancel()
			delete(h.peers, name)
		}
	}
	for name, addr := range want {
		if h.peers[name] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(h.ctx)
		pc := &peerClient{h: h, addr: addr, cancel: cancel, wake: make(chan struct{}, 1)}
		h.peers[name] = pc
		log := h.log.With("peer", name, "addr", addr)
		go tunnel.Retry(ctx, tunnel.Backoff{Min: 500 * time.Millisecond, Max: 10 * time.Second}, pc.connect,
			func(err error, d time.Duration) { log.Warn("peer connection down", "err", err, "retry_in", d) })
	}
}

// peerClient keeps this hub's outbound connection to one peer: it sends our
// claims there and carries streams we forward to the peer's tunnels.
type peerClient struct {
	h      *Hub
	addr   string
	cancel context.CancelFunc
	wake   chan struct{}

	// Guarded by h.mu; set while connected.
	sess  *yamux.Session
	dirty map[string]struct{} // nodes whose claim the peer has yet to be told
}

// tellPeersLocked has every peer told this hub's claim on node; h.mu must be held.
func (h *Hub) tellPeersLocked(node string) {
	for _, pc := range h.peers {
		if pc.sess != nil {
			pc.dirty[node] = struct{}{}
			pc.wakeUp()
		}
	}
}

func (pc *peerClient) wakeUp() {
	select {
	case pc.wake <- struct{}{}:
	default:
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
	defer context.AfterFunc(ctx, func() { _ = sess.Close() })()
	ctl, err := tunnel.Open(ctx, sess, tunnel.Header{Target: tunnel.TargetControl})
	if err != nil {
		return err
	}
	w := bufio.NewWriter(ctl)
	enc := json.NewEncoder(w)
	if err := enc.Encode(peerMsg{Hub: h.cfg.Name}); err != nil {
		return err
	}

	h.mu.Lock()
	pc.sess, pc.dirty = sess, map[string]struct{}{}
	for node := range h.byNode {
		pc.dirty[node] = struct{}{}
	}
	h.mu.Unlock()
	pc.wakeUp()
	defer func() {
		h.mu.Lock()
		pc.sess, pc.dirty = nil, nil
		h.mu.Unlock()
	}()
	for {
		select {
		case <-sess.CloseChan():
			return errors.New("session closed")
		case <-pc.wake:
		}
		h.mu.Lock()
		nodes := pc.dirty
		pc.dirty = map[string]struct{}{}
		h.mu.Unlock()
		for node := range nodes {
			if err := enc.Encode(peerMsg{Node: node, Since: h.reg.Local(node)}); err != nil {
				return err
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
}

// ServePeers accepts peer hubs' connections on ln until the hub is closed.
func (h *Hub) ServePeers(ln net.Listener) error {
	defer context.AfterFunc(h.ctx, func() { _ = ln.Close() })()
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
	defer sess.Close()
	defer context.AfterFunc(h.ctx, func() { _ = sess.Close() })()
	_ = tunnel.Serve(sess, func(hd tunnel.Header, st net.Conn) {
		if hd.Target == tunnel.TargetControl {
			h.serveControl(st)
			return
		}
		h.forwardToEdge(hd, st)
	})
}

// serveControl applies a peer's registry messages until its control stream ends,
// then forgets that peer's claims.
func (h *Hub) serveControl(st net.Conn) {
	defer st.Close()
	if tunnel.Admit(st) != nil {
		return
	}
	dec := json.NewDecoder(st)
	var hello peerMsg
	if err := dec.Decode(&hello); err != nil || hello.Hub == "" || hello.Hub == h.cfg.Name {
		h.log.Warn("bad peer hello", "err", err, "peer", hello.Hub)
		return
	}
	rh, old := h.reg.Join(hello.Hub)
	h.settle(old...)
	h.log.Info("peer joined", "peer", hello.Hub)
	defer func() {
		nodes := h.reg.Leave(rh)
		h.log.Info("peer left", "peer", hello.Hub, "claims", len(nodes))
		h.settle(nodes...)
	}()
	for {
		var m peerMsg
		if dec.Decode(&m) != nil {
			return
		}
		h.reg.SetRemote(rh, m.Node, m.Since)
		h.settle(m.Node)
	}
}

// forwardToEdge carries a peer's stream to the edge whose tunnel this hub holds.
func (h *Hub) forwardToEdge(hd tunnel.Header, st net.Conn) {
	edge, err := tunnel.Relay(h.ctx, st, func(ctx context.Context) (net.Conn, error) {
		return h.dialLocal(ctx, hd.Node, hd.Target)
	})
	if err != nil {
		return
	}
	h.m.PeerForwards.WithLabelValues("in").Inc()
	h.splice("core_to_edge", edge, st)
}
