package podaccess

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// routesFile is the kernel's main routing table for IPv4.
const routesFile = "/proc/net/route"

// refusedLogPeriod is the least time between two log lines about strangers.
const refusedLogPeriod = time.Minute

// listener closes connections that are not from this node's pods or the host itself, before a
// byte is read: a neighbour in the site's network can send to any address of the host.
type listener struct {
	net.Listener
	allowed func(netip.Addr) bool
	logged  time.Time
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		peer, err := netip.ParseAddrPort(c.RemoteAddr().String())
		if err == nil && l.allowed(peer.Addr().Unmap()) {
			return c, nil
		}
		_ = c.Close()
		if time.Since(l.logged) > refusedLogPeriod {
			l.logged = time.Now()
			slog.Warn("refused a connection to the pods' API address: not from a pod of this node", "from", c.RemoteAddr())
		}
	}
}

// peers tells who may connect.
type peers struct {
	facts func() facts
	// own are the host's addresses, that hostNetwork pods come from; routes is the routing table.
	own    func() ([]net.Addr, error)
	routes func() (io.ReadCloser, error)
	// ethernet reports whether a link is one, as veth pairs are and most VPNs' links are not.
	ethernet func(name string) bool
}

func hostPeers(f func() facts) peers {
	return peers{facts: f, own: net.InterfaceAddrs, routes: func() (io.ReadCloser, error) { return os.Open(routesFile) }, ethernet: ethernet}
}

// allowed reports whether p is a pod's address or the host's. A CNI that does not use the node's
// podCIDR is known by its routes.
func (s peers) allowed(p netip.Addr) bool {
	if p.IsLoopback() || slices.ContainsFunc(s.facts().podCIDRs, func(c netip.Prefix) bool { return c.Contains(p) }) {
		return true
	}
	if own, err := s.own(); err == nil && slices.ContainsFunc(own, func(a net.Addr) bool { return hostAddr(a) == p }) {
		return true
	}
	f, err := s.routes()
	if err != nil {
		return false
	}
	defer f.Close()
	device := ownRoute(f, p)
	return device != "" && s.ethernet(device)
}

func ethernet(name string) bool {
	l, err := net.InterfaceByName(name)
	return err == nil && len(l.HardwareAddr) > 0 && l.Flags&net.FlagPointToPoint == 0
}

// ownRoute returns the link of p's route of its own, if that link leads to nothing but single
// addresses, as a pod's end of a veth pair does. The site's network has a subnet or a gateway.
func ownRoute(table io.Reader, p netip.Addr) string {
	var device string
	wider := map[string]bool{} // links with other routes
	lines := bufio.NewScanner(table)
	for lines.Scan() {
		// Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT
		f := strings.Fields(lines.Text())
		if len(f) < 8 || f[0] == "Iface" {
			continue
		}
		dst, ok := hexAddr(f[1])
		if !ok {
			continue
		}
		if f[7] != "FFFFFFFF" || f[2] != "00000000" {
			wider[f[0]] = true
		} else if dst == p && up(f[3]) {
			device = f[0]
		}
	}
	if lines.Err() != nil || wider[device] {
		return ""
	}
	return device
}

// hexAddr reads an address as /proc/net/route has it: the number that the host has in memory.
func hexAddr(s string) (netip.Addr, bool) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 4 {
		return netip.Addr{}, false
	}
	var a [4]byte
	binary.NativeEndian.PutUint32(a[:], binary.BigEndian.Uint32(b))
	return netip.AddrFrom4(a), true
}

// up reports whether a route can be used, and is not one that rejects.
func up(flags string) bool {
	const rtfUp, rtfReject = 0x1, 0x200
	n, err := strconv.ParseUint(flags, 16, 32)
	return err == nil && n&rtfUp != 0 && n&rtfReject == 0
}
