// Package redirect sends what this host dials at a range of virtual node addresses to a local
// port, by one nftables rule, and tells the listener there which address was dialled.
package redirect

import (
	"fmt"
	"net/netip"
)

// Config is one redirect.
type Config struct {
	// Range, from ParseRange, is dialled by this host's processes; what pods or other hosts send is left alone.
	Range netip.Prefix
	// Port is the one dialled, To the port on 127.0.0.1 that gets the connections instead.
	Port, To uint16
}

// ParseRange parses a range of virtual node addresses.
func ParseRange(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 30 || p != p.Masked() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 range from /8 to /30", s)
	}
	return p, nil
}

// Probe is the address of a range that no node gets: a listener answers it with Banner, so that
// it can be seen whether the redirect works.
func Probe(r netip.Prefix) netip.Addr { return r.Addr() }

// Banner is all that a connection to Probe gets.
const Banner = "2k8s-hub\n"
