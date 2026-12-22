// Package podcidr gives 2k8s-edge nodes their podCIDR from their Site's range, or from
// the default edge range for a node in no site.
package podcidr

import (
	"encoding/binary"
	"fmt"
	"net/netip"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Next returns the first block of mask bits in rng that overlaps no used prefix.
func Next(rng netip.Prefix, mask int, used []netip.Prefix) (netip.Prefix, bool) {
	if !rng.IsValid() || !rng.Addr().Is4() || mask < rng.Bits() || mask > 32 {
		return netip.Prefix{}, false
	}
	exact := map[netip.Prefix]bool{}
	var wide []netip.Prefix
	for _, u := range used {
		switch {
		case !u.Overlaps(rng):
		case u.Bits() >= mask:
			exact[netip.PrefixFrom(u.Addr(), mask).Masked()] = true
		default:
			wide = append(wide, u)
		}
	}
	size := uint64(1) << (32 - mask)
	end := uint64(toUint(rng.Masked().Addr())) + uint64(1)<<(32-rng.Bits())
	for a := uint64(toUint(rng.Masked().Addr())); a < end; {
		b := netip.PrefixFrom(fromUint(uint32(a)), mask)
		if exact[b] {
			a += size
			continue
		}
		if w, ok := overlapping(b, wide); ok {
			a = uint64(toUint(w.Masked().Addr())) + uint64(1)<<(32-w.Bits())
			continue
		}
		return b, true
	}
	return netip.Prefix{}, false
}

// Free counts the blocks of mask bits in rng that overlap no used prefix.
func Free(rng netip.Prefix, mask int, used []netip.Prefix) int64 {
	if !rng.IsValid() || !rng.Addr().Is4() || mask < rng.Bits() || mask > 32 {
		return 0
	}
	taken := map[netip.Prefix]bool{}
	for _, u := range used {
		if !u.Overlaps(rng) {
			continue
		}
		first := netip.PrefixFrom(u.Addr(), mask).Masked()
		if u.Bits() >= mask {
			taken[first] = true
			continue
		}
		a := uint64(toUint(first.Addr()))
		for i := uint64(0); i < uint64(1)<<(mask-u.Bits()); i++ {
			b := netip.PrefixFrom(fromUint(uint32(a)), mask)
			if b.Overlaps(rng) {
				taken[b] = true
			}
			a += uint64(1) << (32 - mask)
		}
	}
	return int64(1)<<(mask-rng.Bits()) - int64(len(taken))
}

func overlapping(b netip.Prefix, list []netip.Prefix) (netip.Prefix, bool) {
	for _, u := range list {
		if u.Overlaps(b) {
			return u, true
		}
	}
	return netip.Prefix{}, false
}

func toUint(a netip.Addr) uint32 {
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

func fromUint(u uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], u)
	return netip.AddrFrom4(b)
}

// Used returns the IPv4 podCIDRs of nodes.
func Used(nodes []corev1.Node) []netip.Prefix {
	var out []netip.Prefix
	for i := range nodes {
		if p, ok := NodeCIDR(&nodes[i]); ok {
			out = append(out, p)
		}
	}
	return out
}

// NodeCIDR returns a node's IPv4 podCIDR.
func NodeCIDR(n *corev1.Node) (netip.Prefix, bool) {
	for _, s := range append([]string{n.Spec.PodCIDR}, n.Spec.PodCIDRs...) {
		if p, err := netip.ParsePrefix(s); err == nil && p.Addr().Is4() {
			return p.Masked(), true
		}
	}
	return netip.Prefix{}, false
}

// SiteRange returns a Site's IPv4 range, when it has a valid one.
func SiteRange(s *edgev1.Site) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(s.Spec.PodCIDR)
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, false
	}
	return p.Masked(), true
}

// Conflict explains why a Site's range cannot be used: it overlaps a reserved range or
// the range of an older Site. It returns "" when there is no conflict.
func Conflict(s *edgev1.Site, sites []edgev1.Site, reserved []netip.Prefix) string {
	rng, ok := SiteRange(s)
	if !ok {
		return ""
	}
	for _, r := range reserved {
		if r.Overlaps(rng) {
			return fmt.Sprintf("%s overlaps the reserved range %s", rng, r)
		}
	}
	for i := range sites {
		o := &sites[i]
		if o.Name == s.Name {
			continue
		}
		if or, ok := SiteRange(o); ok && or.Overlaps(rng) && olderSite(o, s) {
			return fmt.Sprintf("%s overlaps %s of the older Site %s", rng, or, o.Name)
		}
	}
	return ""
}

func olderSite(a, b *edgev1.Site) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}
