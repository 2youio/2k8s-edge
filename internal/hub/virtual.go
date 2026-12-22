package hub

import (
	"context"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/2youio/2k8s-edge/internal/redirect"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// ServeVirtual carries the connections to virtual node addresses that something in front of ln
// sends there to the kubelets, until the hub is closed; dst tells what a client dialled. It is for
// apiservers without an egress selector. The kubelet checks who is asking, as on any node.
func (h *Hub) ServeVirtual(ln net.Listener, nodes *NodeWatch, dst func(net.Conn) (netip.AddrPort, error)) error {
	e := &egress{h: h, nodes: nodes, kubeletsOnly: true}
	return tunnel.AcceptAll(h.ctx, ln, func(c net.Conn) { e.serveVirtualConn(c, dst) })
}

func (e *egress) serveVirtualConn(c net.Conn, dst func(net.Conn) (netip.AddrPort, error)) {
	defer c.Close()
	defer context.AfterFunc(e.h.ctx, func() { _ = c.Close() })()
	addr, err := dst(c)
	if err != nil || !e.nodes.virtual.Contains(addr.Addr()) {
		e.h.log.Info("connection to no virtual address", "remote", c.RemoteAddr(), "address", addr, "err", err)
		e.h.m.EgressConnects.WithLabelValues(targetNone, resultRefused).Inc()
		return
	}
	if addr.Addr() == redirect.Probe(e.nodes.virtual) {
		_ = c.SetWriteDeadline(time.Now().Add(tunnel.HandshakeTimeout))
		_, _ = io.WriteString(c, redirect.Banner)
		return
	}
	// There is no way to tell the client why it fails.
	e.carry(c, addr.String(), func(int, string) error { return nil })
}
