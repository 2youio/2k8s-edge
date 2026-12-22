package redirect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// tableName is the nftables table that holds the rule. nft takes no name that starts with a digit.
const tableName = "edge-hub"

// Run keeps the redirect in this network namespace until ctx ends. ready is called once it is there,
// and told whether for IPv6 too. It needs NET_ADMIN. The kernel removes the rules with this process.
func Run(ctx context.Context, c Config, ready func(ipv6 bool)) (err error) {
	nl, err := nftables.New(nftables.AsLasting()) // the tables' owner is this connection
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, nl.CloseLasting()) }()
	families := []nftables.TableFamily{nftables.TableFamilyIPv4}
	if err := installFamily(nl, c, families[0]); err != nil {
		return fmt.Errorf("nftables: %w", err)
	}
	if len(Loopbacks()) > 1 {
		if err := installFamily(nl, c, nftables.TableFamilyIPv6); err != nil {
			slog.Error("no redirect for IPv6: edge nodes with an IPv6 InternalIP cannot be reached", "err", err)
		} else {
			families = append(families, nftables.TableFamilyIPv6)
		}
	}
	ready(len(families) > 1)
	<-ctx.Done()
	for _, f := range families {
		nl.DelTable(table(f, 0)) // before Linux 5.12 nobody else does
	}
	return nl.Flush()
}

func table(family nftables.TableFamily, flags nftables.TableFlags) *nftables.Table {
	return &nftables.Table{Name: tableName, Family: family, Flags: flags}
}

func installFamily(nl *nftables.Conn, c Config, family nftables.TableFamily) error {
	err := install(nl, c, family, nftables.TableFlagOwner)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) { // the flag is unknown before Linux 5.12
		err = install(nl, c, family, 0)
	}
	return err
}

// install replaces the table, in one transaction.
func install(nl *nftables.Conn, c Config, family nftables.TableFamily, flags nftables.TableFlags) error {
	nl.AddTable(table(family, 0)) // there may be none to delete
	nl.DelTable(table(family, 0))
	t := nl.AddTable(table(family, flags))
	// Only output: a redirect of forwarded packets would let pods in. After kube-proxy and the CNIs,
	// so that a Service with this port still leads to its pods.
	chain := nl.AddChain(&nftables.Chain{Name: "output", Table: t, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityRef(*nftables.ChainPriorityNATDest + 10)})
	eq := func(data []byte) expr.Any { return &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data} }
	nl.AddRule(&nftables.Rule{Table: t, Chain: chain, Exprs: []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		eq([]byte{unix.IPPROTO_TCP}),
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2}, // dport
		eq(binaryutil.BigEndian.PutUint16(c.Port)),
		&expr.Counter{},
		&expr.Immediate{Register: 1, Data: binaryutil.BigEndian.PutUint16(c.To)},
		&expr.Redir{RegisterProtoMin: 1},
	}})
	return nl.Flush()
}

// ip6OriginalDst is IP6T_SO_ORIGINAL_DST of linux/netfilter_ipv6/ip6_tables.h.
const ip6OriginalDst = 80

// OriginalDst returns the address that the client of a redirected connection dialled. It fails
// for a connection that was not redirected, or gives the listener's own address.
func OriginalDst(c net.Conn) (netip.AddrPort, error) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("%T is not a TCP connection", c)
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, err
	}
	var dst netip.AddrPort
	var serr error
	get := originalDst4
	if tc.LocalAddr().(*net.TCPAddr).IP.To4() == nil {
		get = originalDst6
	}
	if err := rc.Control(func(fd uintptr) { dst, serr = get(int(fd)) }); err != nil {
		return netip.AddrPort{}, err
	}
	if serr != nil {
		return netip.AddrPort{}, fmt.Errorf("SO_ORIGINAL_DST: %w", serr)
	}
	return dst, nil
}

// The two calls below are the ones of x/sys/unix that return enough bytes for the sockaddr.

func originalDst4(fd int) (netip.AddrPort, error) {
	m, err := unix.GetsockoptIPv6Mreq(fd, unix.SOL_IP, unix.SO_ORIGINAL_DST)
	if err != nil {
		return netip.AddrPort{}, err
	}
	b := m.Multiaddr // a sockaddr_in: family, port, address
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[4:8])), binary.BigEndian.Uint16(b[2:4])), nil
}

func originalDst6(fd int) (netip.AddrPort, error) {
	m, err := unix.GetsockoptIPv6MTUInfo(fd, unix.SOL_IPV6, ip6OriginalDst)
	if err != nil {
		return netip.AddrPort{}, err
	}
	port := binary.NativeEndian.AppendUint16(nil, m.Addr.Port)
	return netip.AddrPortFrom(netip.AddrFrom16(m.Addr.Addr), binary.BigEndian.Uint16(port)), nil
}
