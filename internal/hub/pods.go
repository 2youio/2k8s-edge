package hub

import (
	"cmp"
	"context"
	"io"
	"maps"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/podway"
	"github.com/2youio/2k8s-edge/internal/redirect"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// podCIDRsSettle is how long changes of Nodes are collected before the host is told.
const podCIDRsSettle = 200 * time.Millisecond

// podCIDRs are the edge nodes by their podCIDRs.
type podCIDRs map[netip.Prefix]string

// node returns the edge node whose podCIDR has ip, "" if there is none.
func (p podCIDRs) node(ip netip.Addr) string {
	for bits := ip.BitLen(); bits >= 0; bits-- {
		cidr, _ := ip.Prefix(bits)
		if n, ok := p[cidr]; ok {
			return n
		}
	}
	return ""
}

// podCIDRsOf returns the podCIDRs of edge nodes within c's ranges. Of Nodes whose podCIDRs overlap the
// oldest counts: a node can write its own when it is made, to get what is another's.
func podCIDRsOf(all []*corev1.Node, c podway.Config) podCIDRs {
	all = slices.SortedFunc(slices.Values(all), func(a, b *corev1.Node) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	out := podCIDRs{}
	var taken []netip.Prefix // sorted, without overlaps
	for _, n := range all {
		for _, s := range n.Spec.PodCIDRs {
			p, err := netip.ParsePrefix(s)
			if err != nil || !p.Addr().Is4() || p != p.Masked() {
				continue
			}
			// Only its neighbours can overlap it.
			i, _ := slices.BinarySearchFunc(taken, p, netip.Prefix.Compare)
			if i > 0 && taken[i-1].Overlaps(p) || i < len(taken) && taken[i].Overlaps(p) {
				continue
			}
			taken = slices.Insert(taken, i, p)
			if nodes.IsEdge(n) && c.Holds(p) {
				out[p] = n.Name
			}
		}
	}
	return out
}

// pods takes the connections that the host's processes, such as kube-apiserver, open to pods of edge nodes.
type pods struct {
	h     *Hub
	probe netip.AddrPort
	cidrs atomic.Pointer[podCIDRs]
}

// AskForPods has the connections of this host's processes to pods of edge nodes led here, and carries
// them, until ctx ends or the hub is closed. It asks once it knows the Nodes: until then the other side
// ends them, those of the podCIDRs that an earlier hub has told.
func (h *Hub) AskForPods(ctx context.Context, watch *NodeWatch, c podway.Config) {
	if watch.wait(ctx) == nil {
		c.Ask(ctx, h.log, func(ctx context.Context, ln net.Listener, tell func([]netip.Prefix) error) error {
			return h.servePods(ctx, ln, watch, c, tell)
		})
	}
}

// servePods carries the connections to pods of edge nodes that c leads to ln, until ctx ends or the
// hub is closed. tell has the podCIDRs that they are to come for.
func (h *Hub) servePods(ctx context.Context, ln net.Listener, watch *NodeWatch, c podway.Config, tell func([]netip.Prefix) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()
	changed := make(chan struct{}, 1)
	wake := func(any) {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	reg, err := watch.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: wake, DeleteFunc: wake, UpdateFunc: func(before, after any) {
		b, a := before.(*corev1.Node), after.(*corev1.Node)
		if b.UID != a.UID || nodes.IsEdge(b) != nodes.IsEdge(a) || !slices.Equal(b.Spec.PodCIDRs, a.Spec.PodCIDRs) {
			wake(nil)
		}
	}})
	if err != nil {
		return err
	}
	defer func() { _ = watch.informer.RemoveEventHandler(reg) }()
	p := &pods{h: h, probe: c.Probe()}
	p.cidrs.Store(&podCIDRs{})
	go func() {
		_ = tunnel.AcceptAll(ctx, ln, func(conn net.Conn) { p.serveConn(ctx, conn) })
		cancel()
	}()
	for first := true; ; first = false {
		var all []*corev1.Node
		for _, o := range watch.informer.GetStore().List() {
			all = append(all, o.(*corev1.Node))
		}
		if cidrs := podCIDRsOf(all, c); first || !maps.Equal(cidrs, *p.cidrs.Load()) {
			p.cidrs.Store(&cidrs)
			if err := tell(slices.SortedFunc(maps.Keys(cidrs), netip.Prefix.Compare)); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
			time.Sleep(podCIDRsSettle)
		}
	}
}

func (p *pods) serveConn(ctx context.Context, c net.Conn) {
	defer tunnel.Reset(c)
	defer context.AfterFunc(ctx, func() { tunnel.Reset(c) })()
	to, err := netip.ParseAddrPort(c.LocalAddr().String())
	if err == nil && to == p.probe {
		_ = c.SetWriteDeadline(time.Now().Add(tunnel.HandshakeTimeout))
		_, _ = io.WriteString(c, redirect.Banner)
		_ = c.Close()
		return
	}
	hd := tunnel.Header{Target: tunnel.TargetPod, Addr: to.String()}
	if err == nil {
		if hd.Node = p.cidrs.Load().node(to.Addr()); hd.Node == "" {
			err = refusedHere("%s is in no podCIDR of an edge node", to.Addr())
		}
	}
	if err == nil {
		err = p.h.carryToPod(ctx, c, hd)
	}
	if err != nil { // there is no way to tell the client why
		p.h.m.PodConnects.WithLabelValues(asConnectError(err).result).Inc()
		p.h.log.Info("pod not reached", "address", to, "node", hd.Node, "err", err)
	}
}

// carryToPod connects c with a pod until either breaks, both have ended, or ctx has. It returns an
// error if that did not come about.
func (h *Hub) carryToPod(ctx context.Context, c net.Conn, hd tunnel.Header) error {
	defer h.hold(&h.kubeletStreams)()
	remote, err := h.dialEdge(hd)
	if err != nil {
		return err
	}
	defer remote.Close()
	defer context.AfterFunc(ctx, func() { tunnel.Reset(remote) })()
	h.m.PodConnects.WithLabelValues(resultOK).Inc()
	h.m.PodOpen.Inc()
	defer h.m.PodOpen.Dec()
	h.spliceToEdge(hd, remote, c)
	return nil
}
