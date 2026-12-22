package podaccess

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
)

// linkName is a link with nothing behind it; CNIs that pick a node's address by link leave out dummy ones.
const linkName = "dummy-edge-api"

// link puts the pods' address on the host.
type link struct {
	// run runs ip(8), has reports whether the link is up, and with the address.
	run func(ctx context.Context, args ...string) error
	has func(netip.Addr) bool
}

func hostLink() link { return link{run: runIP, has: linkHas} }

func runIP(ctx context.Context, args ...string) error {
	if out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func linkHas(addr netip.Addr) bool {
	l, err := net.InterfaceByName(linkName)
	if err != nil || l.Flags&net.FlagUp == 0 {
		return false
	}
	addrs, err := l.Addrs()
	return err == nil && slices.ContainsFunc(addrs, func(a net.Addr) bool { return hostAddr(a) == addr })
}

func hostAddr(a net.Addr) netip.Addr {
	n, ok := a.(*net.IPNet)
	if !ok {
		return netip.Addr{}
	}
	ip, _ := netip.AddrFromSlice(n.IP)
	return ip.Unmap()
}

// ensure puts addr on the host, and nothing else on the link. The host has loopback addresses already.
func (l link) ensure(ctx context.Context, addr netip.Addr) error {
	if addr.IsLoopback() || l.has(addr) {
		return nil
	}
	l.remove(ctx)
	for _, args := range [][]string{
		{"link", "add", linkName, "type", "dummy"},
		{"addr", "add", addr.String() + "/32", "dev", linkName},
		{"link", "set", linkName, "up"},
	} {
		if err := l.run(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// remove deletes the link, if there is one.
func (l link) remove(ctx context.Context) { _ = l.run(ctx, "link", "del", linkName) }
