package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// VirtualLink is the link's name; CNIs that pick a node's address by link leave out dummy ones.
const VirtualLink = "dummy-2k8s-edge"

// Link is a network link of the host with nothing behind it. A kubelet reports only an address
// that its host has.
type Link interface {
	// Set gives the link these addresses and no others. Without any there is no link.
	Set(ctx context.Context, ips []netip.Addr) error
}

// applyNode applies the kubelet's config with the Node's virtual address on the host. An address
// is there before the kubelet is told of it, and goes after the kubelet has let go of it.
func (a *Agent) applyNode(ctx context.Context, n *corev1.Node, st *state) error {
	ip, ok := nodes.VirtualIP(n)
	if ok && !slices.Contains(st.VirtualIPs, ip) {
		st.VirtualIPs = append(st.VirtualIPs, ip)
		if err := a.saveState(st); err != nil {
			return err
		}
	}
	if len(st.VirtualIPs) > 0 {
		if err := a.Link.Set(ctx, st.VirtualIPs); err != nil {
			return fmt.Errorf("virtual address: %w", err)
		}
	}
	if err := a.applyConfig(ctx, n, st); err != nil || len(st.VirtualIPs) == 0 {
		return err
	}
	// A config that was refused or rolled back leaves the kubelet with the old one.
	env, err := os.ReadFile(filepath.Join(a.linkPath(KubeletConfig), envFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	unused := func(old netip.Addr) bool { return old != ip && string(env) != string(kubeletArgs(old.String())) }
	if !slices.ContainsFunc(st.VirtualIPs, unused) {
		return nil
	}
	keep := slices.DeleteFunc(slices.Clone(st.VirtualIPs), unused)
	if err := a.Link.Set(ctx, keep); err != nil {
		return err
	}
	st.VirtualIPs = keep
	return a.saveState(st)
}

// restoreVirtualIPs puts the addresses back after a reboot, also without the core.
func (a *Agent) restoreVirtualIPs(ctx context.Context) error {
	st, err := a.loadState()
	if err != nil || len(st.VirtualIPs) == 0 {
		return err
	}
	return a.Link.Set(ctx, st.VirtualIPs)
}

// DummyLink is VirtualLink as a Link of the kernel's kind dummy, made with ip(8).
type DummyLink struct{ Run runner }

// Set implements Link.
func (l DummyLink) Set(ctx context.Context, ips []netip.Addr) error {
	have, err := l.addresses(ctx)
	exists := err == nil
	if len(ips) == 0 {
		if exists {
			_, err = l.Run.run(ctx, "ip", "link", "del", VirtualLink)
			return err
		}
		return nil
	}
	if !exists {
		if _, err := l.Run.run(ctx, "ip", "link", "add", VirtualLink, "type", "dummy"); err != nil {
			return err
		}
	}
	var want []string
	for _, ip := range ips {
		addr := ip.String() + "/32"
		want = append(want, addr)
		if slices.Contains(have, addr) {
			continue
		}
		if _, err := l.Run.run(ctx, "ip", "addr", "add", addr, "dev", VirtualLink); err != nil {
			return err
		}
	}
	for _, addr := range have {
		if !slices.Contains(want, addr) {
			if _, err := l.Run.run(ctx, "ip", "addr", "del", addr, "dev", VirtualLink); err != nil {
				return err
			}
		}
	}
	_, err = l.Run.run(ctx, "ip", "link", "set", VirtualLink, "up")
	return err
}

// addresses returns the link's IPv4 addresses with their prefix lengths; an error means that
// there is no link.
func (l DummyLink) addresses(ctx context.Context) ([]string, error) {
	out, err := l.Run.run(ctx, "ip", "-4", "-o", "addr", "show", "dev", VirtualLink)
	if err != nil {
		return nil, err
	}
	var addrs []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line) // 5: name inet 198.18.0.1/32 scope global name ...
		if len(f) > 3 && f[2] == "inet" {
			addrs = append(addrs, f[3])
		}
	}
	return addrs, nil
}
