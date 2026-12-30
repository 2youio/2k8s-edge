// Package podcidr gives 2k8s-edge nodes their podCIDR from their Site's range, or from
// the default edge range for a node in no site.
package podcidr

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// Next returns the first block of mask bits in rng that overlaps no used prefix.
func Next(rng netip.Prefix, mask int, used []netip.Prefix) (netip.Prefix, bool) {
	if !fits(rng, mask) {
		return netip.Prefix{}, false
	}
	used = slices.DeleteFunc(slices.Clone(used), func(u netip.Prefix) bool { return !u.Overlaps(rng) })
	slices.SortFunc(used, func(a, b netip.Prefix) int { return a.Masked().Addr().Compare(b.Masked().Addr()) })
	size := uint64(1) << (32 - mask)
	at, end := bounds(rng)
	for _, u := range used {
		first, last := bounds(u)
		if first >= at+size {
			break
		}
		at = max(at, (last+size-1)/size*size)
	}
	if at >= end {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(fromUint(uint32(at)), mask), true
}

// Free counts the blocks of mask bits in rng that overlap no used prefix.
func Free(rng netip.Prefix, mask int, used []netip.Prefix) int64 {
	if !fits(rng, mask) {
		return 0
	}
	return int64(1)<<(mask-rng.Bits()) - int64(len(taken(rng, mask, used)))
}

// fits reports whether rng is IPv4 and holds blocks of mask bits.
func fits(rng netip.Prefix, mask int) bool {
	return rng.IsValid() && rng.Addr().Is4() && rng.Bits() <= mask && mask <= 32
}

// taken returns the first addresses of the blocks in rng that overlap a used prefix.
func taken(rng netip.Prefix, mask int, used []netip.Prefix) map[uint64]bool {
	start, end := bounds(rng)
	out := map[uint64]bool{}
	for _, u := range used {
		if !u.Overlaps(rng) {
			continue
		}
		first, last := bounds(netip.PrefixFrom(u.Addr(), min(u.Bits(), mask)))
		for a := max(first, start); a < min(last, end); a += 1 << (32 - mask) {
			out[a] = true
		}
	}
	return out
}

// bounds returns the first address of an IPv4 prefix and the one after its last.
func bounds(p netip.Prefix) (start, end uint64) {
	b := p.Masked().Addr().As4()
	start = uint64(binary.BigEndian.Uint32(b[:]))
	return start, start + 1<<(32-p.Bits())
}

func fromUint(u uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], u)
	return netip.AddrFrom4(b)
}

// Used returns the IPv4 podCIDRs of nodes.
func Used(list []corev1.Node) []netip.Prefix {
	var out []netip.Prefix
	for i := range list {
		if p, ok := NodeCIDR(&list[i]); ok {
			out = append(out, p)
		}
	}
	return out
}

// NodeCIDR returns a node's IPv4 podCIDR.
func NodeCIDR(n *corev1.Node) (netip.Prefix, bool) {
	for _, s := range append([]string{n.Spec.PodCIDR}, n.Spec.PodCIDRs...) {
		if p, ok := ParseIPv4(s); ok {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// SiteRange returns a Site's IPv4 range, when it has a valid one.
func SiteRange(s *edgev1.Site) (netip.Prefix, bool) {
	return ParseIPv4(s.Spec.PodCIDR)
}

// HasPool reports whether Calico gives out the addresses of a Site's range. A Site keeps its pool
// when pools are turned off.
func HasPool(s *edgev1.Site) bool {
	return s.Status.IPPool != ""
}

// ParseRange parses a default edge range: IPv4, with room for a node's block.
func ParseRange(s string) (netip.Prefix, error) {
	p, ok := ParseIPv4(s)
	if !ok || !fits(p, int(edgev1.DefaultNodeCIDRMaskSize)) {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 range of /%d or more", s, edgev1.DefaultNodeCIDRMaskSize)
	}
	return p, nil
}

// ParseIPv4 parses an IPv4 range; bits of a host in it are dropped.
func ParseIPv4(s string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(s)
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
		if or, ok := SiteRange(o); ok && or.Overlaps(rng) && nodes.Older(o, s) {
			return fmt.Sprintf("%s overlaps %s of the older Site %s", rng, or, o.Name)
		}
	}
	return ""
}

// SetNodeCIDR gives a node a podCIDR, or none if cidr is the zero Prefix.
func SetNodeCIDR(n *corev1.Node, cidr netip.Prefix) {
	n.Spec.PodCIDR, n.Spec.PodCIDRs = "", nil
	if cidr.IsValid() {
		n.Spec.PodCIDR, n.Spec.PodCIDRs = cidr.String(), []string{cidr.String()}
	}
}
