package podway

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"syscall"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

const (
	tableName = "edge-pods"
	// mark is the bit of a packet's mark that picks the route: not one of kube-proxy or Calico.
	mark = 0x1000
	// routeTable is the number of our own routing table and the priority of the rule that leads there.
	routeTable = 10447
	// chunk is how many podCIDRs one transaction changes: its size is limited.
	chunk = 200
)

// listen opens a listener that also takes connections to addresses which this host does not have.
func listen(ctx context.Context, port uint16) (*net.TCPListener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) (err error) {
		cerr := c.Control(func(fd uintptr) { err = unix.SetsockoptInt(int(fd), unix.SOL_IP, unix.IP_TRANSPARENT, 1) })
		return errors.Join(cerr, err)
	}}
	ln, err := lc.Listen(ctx, "tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	return ln.(*net.TCPListener), nil
}

// linuxHost marks what the host's processes send to the podCIDRs, after kube-proxy. The mark picks a
// route to loopback, where the packets are given to the listener. Without the nftables table, which
// ends with this process, nothing is marked and the route is not used.
type linuxHost struct {
	nl    *nftables.Conn
	set4  *nftables.Set
	cidrs []netip.Prefix
	c     Config
}

func openHost(c Config) (_ host, err error) {
	if err := routes(c, true); err != nil {
		return nil, fmt.Errorf("routes: %w", err)
	}
	nl, err := nftables.New(nftables.AsLasting()) // the table's owner is this connection
	if err != nil {
		return nil, err
	}
	h := &linuxHost{nl: nl, c: c}
	err = h.install(nftables.TableFlagOwner)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) { // the flag is unknown before Linux 5.12
		err = h.install(0)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("nftables: %w", err), nl.CloseLasting(), routes(c, false))
	}
	return h, nil
}

func table(flags nftables.TableFlags) *nftables.Table {
	return &nftables.Table{Name: tableName, Family: nftables.TableFamilyIPv4, Flags: flags}
}

func (h *linuxHost) install(flags nftables.TableFlags) error {
	nl := h.nl
	nl.AddTable(table(0)) // there may be none to delete
	nl.DelTable(table(0))
	t := nl.AddTable(table(flags))
	h.set4 = &nftables.Set{Table: t, Name: "podcidrs", KeyType: nftables.TypeIPAddr, Interval: true}
	if err := nl.AddSet(h.set4, nil); err != nil {
		return err
	}
	out := nl.AddChain(&nftables.Chain{Name: "output", Table: t, Type: nftables.ChainTypeRoute,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityRef(*nftables.ChainPriorityNATDest + 20)})
	in := nl.AddChain(&nftables.Chain{Name: "prerouting", Table: t, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityMangle})
	probe := h.c.Probe().Addr().As4()
	for _, to := range [][]expr.Any{
		{&expr.Lookup{SourceRegister: 1, SetName: h.set4.Name, SetID: h.set4.ID}},
		{eq(probe[:])},
	} {
		tcp := append([]expr.Any{
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4}, // daddr
		}, to...)
		tcp = append(tcp, &expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1}, eq([]byte{unix.IPPROTO_TCP}), &expr.Counter{})
		nl.AddRule(&nftables.Rule{Table: t, Chain: out, Exprs: append(slices.Clone(tcp),
			&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binaryutil.NativeEndian.PutUint32(^uint32(mark)), Xor: binaryutil.NativeEndian.PutUint32(mark)},
			&expr.Meta{Key: expr.MetaKeyMARK, SourceRegister: true, Register: 1},
		)})
		nl.AddRule(&nftables.Rule{Table: t, Chain: in, Exprs: append(append([]expr.Any{
			&expr.Meta{Key: expr.MetaKeyIIFTYPE, Register: 1}, eq(binaryutil.NativeEndian.PutUint16(unix.ARPHRD_LOOPBACK)),
			&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binaryutil.NativeEndian.PutUint32(mark), Xor: make([]byte, 4)},
			eq(binaryutil.NativeEndian.PutUint32(mark)),
		}, tcp...),
			&expr.Immediate{Register: 1, Data: []byte{127, 0, 0, 1}},
			&expr.Immediate{Register: 2, Data: binaryutil.BigEndian.PutUint16(h.c.Port)},
			&expr.TProxy{Family: byte(nftables.TableFamilyIPv4), TableFamily: byte(nftables.TableFamilyIPv4), RegAddr: 1, RegPort: 2},
			&expr.Verdict{Kind: expr.VerdictAccept},
		)})
	}
	return nl.Flush()
}

func eq(data []byte) expr.Any { return &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data} }

func (h *linuxHost) set(cidrs []netip.Prefix) error {
	for _, step := range []struct {
		change func(*nftables.Set, []nftables.SetElement) error
		cidrs  []netip.Prefix
	}{{h.nl.SetDeleteElements, without(h.cidrs, cidrs)}, {h.nl.SetAddElements, without(cidrs, h.cidrs)}} {
		for part := range slices.Chunk(step.cidrs, chunk) {
			var es []nftables.SetElement
			for _, p := range part {
				es = append(es, interval(p)...)
			}
			if err := errors.Join(step.change(h.set4, es), h.nl.Flush()); err != nil {
				return err
			}
		}
	}
	h.cidrs = slices.Clone(cidrs)
	return nil
}

func without(a, b []netip.Prefix) []netip.Prefix {
	in := make(map[netip.Prefix]bool, len(b))
	for _, p := range b {
		in[p] = true
	}
	return slices.DeleteFunc(slices.Clone(a), func(p netip.Prefix) bool { return in[p] })
}

func interval(p netip.Prefix) []nftables.SetElement {
	from := p.Masked().Addr().As4()
	to := binary.BigEndian.AppendUint32(nil, binary.BigEndian.Uint32(from[:])+1<<(32-p.Bits()))
	return []nftables.SetElement{{Key: from[:]}, {Key: to, IntervalEnd: true}}
}

func (h *linuxHost) close() error {
	h.nl.DelTable(table(0)) // before Linux 5.12 nobody else does
	return errors.Join(h.nl.Flush(), h.nl.CloseLasting(), routes(h.c, false))
}

// routes makes or deletes the rule for marked packets and the routes it leads to.
func routes(c Config, on bool) error {
	conn, err := netlink.Dial(unix.NETLINK_ROUTE, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	send := func(typ, flags uint16, header []byte, attrs func(*netlink.AttributeEncoder)) error {
		ae := netlink.NewAttributeEncoder()
		attrs(ae)
		b, err := ae.Encode()
		if err != nil {
			return err
		}
		_, err = conn.Execute(netlink.Message{Header: netlink.Header{Type: netlink.HeaderType(typ), Flags: netlink.Request | netlink.Acknowledge | netlink.HeaderFlags(flags)},
			Data: append(header, b...)})
		return err
	}
	rule := func(typ, flags uint16) error {
		// A fib_rule_hdr: family, lengths and TOS, table, reserved, action, flags.
		return send(typ, flags, []byte{unix.AF_INET, 0, 0, 0, unix.RT_TABLE_UNSPEC, 0, 0, unix.FR_ACT_TO_TBL, 0, 0, 0, 0}, func(ae *netlink.AttributeEncoder) {
			ae.Uint32(unix.FRA_PRIORITY, routeTable)
			ae.Uint32(unix.FRA_FWMARK, mark)
			ae.Uint32(unix.FRA_FWMASK, mark)
			ae.Uint32(unix.FRA_TABLE, routeTable)
			ae.Uint8(unix.FRA_IP_PROTO, unix.IPPROTO_TCP)
		})
	}
	for err = nil; err == nil; { // what earlier processes left
		err = rule(unix.RTM_DELRULE, 0)
	}
	if !errors.Is(err, unix.ENOENT) {
		return err
	}
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		return err
	}
	route := func(typ, flags uint16, p netip.Prefix) error {
		// A rtmsg: family, lengths and TOS, table, protocol, scope, type, flags.
		return send(typ, flags, []byte{unix.AF_INET, byte(p.Bits()), 0, 0, unix.RT_TABLE_UNSPEC, unix.RTPROT_STATIC, unix.RT_SCOPE_HOST, unix.RTN_LOCAL, 0, 0, 0, 0}, func(ae *netlink.AttributeEncoder) {
			ae.Bytes(unix.RTA_DST, p.Addr().AsSlice())
			ae.Uint32(unix.RTA_TABLE, routeTable)
			ae.Uint32(unix.RTA_OIF, uint32(lo.Index))
		})
	}
	for _, p := range append(slices.Clone(c.Ranges), netip.PrefixFrom(c.Probe().Addr(), 32)) {
		if on {
			err = route(unix.RTM_NEWROUTE, uint16(netlink.Create|netlink.Replace), p)
		} else if err = route(unix.RTM_DELROUTE, 0, p); errors.Is(err, unix.ESRCH) {
			err = nil
		}
		if err != nil {
			return err
		}
	}
	if on {
		return rule(unix.RTM_NEWRULE, uint16(netlink.Create|netlink.Excl))
	}
	return nil
}
