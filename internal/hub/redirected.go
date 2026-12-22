package hub

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/redirect"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// redirected takes the connections that the host's processes, such as kube-apiserver, open to the
// kubelets of edge nodes by address.
type redirected struct {
	h     *Hub
	nodes *NodeWatch
	port  uint16
	dst   func(net.Conn) (netip.AddrPort, error)

	mu   sync.Mutex // also held from a lookup until open has its result
	open map[net.Conn]dialled
}

type dialled struct {
	ip   netip.Addr
	node string
}

// ServeRedirected carries the connections to port of edge nodes that something in front of lns
// sends there, until the hub is closed; dst tells what a client dialled. The kubelet checks who is
// asking, as on any node.
func (h *Hub) ServeRedirected(lns []net.Listener, watch *NodeWatch, port uint16, dst func(net.Conn) (netip.AddrPort, error)) error {
	r := &redirected{h: h, nodes: watch, port: port, dst: dst, open: map[net.Conn]dialled{}}
	watch.onAddress(r.taken)
	errc := make(chan error, len(lns))
	for _, ln := range lns {
		go func() { errc <- tunnel.AcceptAll(h.ctx, ln, r.serveConn) }()
	}
	return <-errc
}

func (r *redirected) serveConn(c net.Conn) {
	defer c.Close()
	defer context.AfterFunc(r.h.ctx, func() { _ = c.Close() })()
	addr, err := r.dst(c)
	if err == nil && addr.Port() != r.port {
		err = refusedHere("not redirected")
	}
	ip := nodes.PlainAddr(addr.Addr())
	if err == nil && ip.IsLoopback() {
		_ = c.SetWriteDeadline(time.Now().Add(tunnel.HandshakeTimeout))
		_, _ = io.WriteString(c, redirect.Banner)
		return
	}
	var to kubelet
	if err == nil {
		to, err = r.find(c, ip)
		defer r.forget(c)
	}
	if err == nil {
		err = r.h.carry(c, to, func() error { return nil })
	}
	if err != nil { // there is no way to tell the client why
		r.h.failed(addr.String(), to, err)
	}
}

func refusedHere(format string, a ...any) error {
	return &connectError{result: resultRefused, msg: fmt.Sprintf(format, a...)}
}

// find returns the edge node at ip, as the apiserver knows it, and notes that c goes there.
func (r *redirected) find(c net.Conn, ip netip.Addr) (kubelet, error) {
	ctx, cancel := context.WithTimeout(r.h.ctx, tunnel.HandshakeTimeout)
	defer cancel()
	if err := r.nodes.wait(ctx); err != nil {
		return kubelet{}, err
	}
	// metrics-server tries every edge at every scrape: those that are away must not cost a write.
	if n, err := r.nodes.at(ip); err == nil && n != nil && !r.h.HasTunnel(n.Name) {
		return kubelet{node: n.Name}, noTunnel(n.Name)
	}
	if err := r.nodes.catchUp(ctx); err != nil {
		return kubelet{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n, err := r.nodes.at(ip)
	if err != nil {
		return kubelet{}, err
	}
	if n == nil {
		return kubelet{}, refusedHere("no edge node has the InternalIP %s", ip)
	}
	r.open[c] = dialled{ip, n.Name}
	return kubelet{node: n.Name}, nil
}

func (r *redirected) forget(c net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.open, c)
}

// taken closes the connections to ip that go to another node than the one that has it now: the
// apiserver would use them again for that one.
func (r *redirected) taken(node string, ip netip.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for c, d := range r.open {
		if d.ip == ip && d.node != node {
			r.h.log.Warn("connection closed: another edge node has the address now", "address", ip, "from", d.node, "to", node)
			_ = c.Close()
		}
	}
}
