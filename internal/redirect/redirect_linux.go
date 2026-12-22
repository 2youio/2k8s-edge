package redirect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// tableName is the nftables table that holds the rule. nft takes no name that starts with a digit.
const tableName = "edge-hub"

// Run keeps the redirect in this network namespace until ctx ends; ready is called once it is
// there. It needs NET_ADMIN. The kernel removes the rule with this process, however that ends.
func Run(ctx context.Context, c Config, ready func()) (err error) {
	nl, err := nftables.New(nftables.AsLasting()) // the table's owner is this connection
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, nl.CloseLasting()) }()
	err = install(nl, c, nftables.TableFlagOwner)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) { // the flag is unknown before Linux 5.12
		err = install(nl, c, 0)
	}
	if err != nil {
		return fmt.Errorf("nftables: %w", err)
	}
	ready()
	<-ctx.Done()
	nl.DelTable(table(0)) // before Linux 5.12 nobody else does
	return nl.Flush()
}

func table(flags nftables.TableFlags) *nftables.Table {
	return &nftables.Table{Name: tableName, Family: nftables.TableFamilyIPv4, Flags: flags}
}

// install replaces the table, in one transaction.
func install(nl *nftables.Conn, c Config, flags nftables.TableFlags) error {
	nl.AddTable(table(0)) // there may be none to delete
	nl.DelTable(table(0))
	t := nl.AddTable(table(flags))
	// Only output: a redirect of forwarded packets would let pods in.
	chain := nl.AddChain(&nftables.Chain{Name: "output", Table: t, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityRef(*nftables.ChainPriorityNATDest - 1)}) // before kube-proxy and the CNIs
	addr := c.Range.Addr().As4()
	mask := net.CIDRMask(c.Range.Bits(), 32)
	eq := func(data []byte) expr.Any { return &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data} }
	nl.AddRule(&nftables.Rule{Table: t, Chain: chain, Exprs: []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4}, // daddr
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: make([]byte, 4)},
		eq(addr[:]),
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
	// A sockaddr_in: family, port, address. This call is the one that returns that many bytes.
	var m *unix.IPv6Mreq
	var serr error
	if err := rc.Control(func(fd uintptr) {
		m, serr = unix.GetsockoptIPv6Mreq(int(fd), unix.SOL_IP, unix.SO_ORIGINAL_DST)
	}); err != nil {
		return netip.AddrPort{}, err
	}
	if serr != nil {
		return netip.AddrPort{}, fmt.Errorf("SO_ORIGINAL_DST: %w", serr)
	}
	b := m.Multiaddr
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[4:8])), binary.BigEndian.Uint16(b[2:4])), nil
}
