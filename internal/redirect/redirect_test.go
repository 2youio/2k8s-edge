package redirect

import (
	"net/netip"
	"testing"
)

func TestRange(t *testing.T) {
	for s, ok := range map[string]bool{
		"198.18.0.0/16": true, "10.0.0.0/8": true, "10.0.0.0/30": true,
		"198.18.0.1/16": false, "10.0.0.0/31": false, "0.0.0.0/0": false, "fd00::/64": false, "": false, "x": false,
	} {
		if _, err := ParseRange(s); (err == nil) != ok {
			t.Errorf("%q: %v", s, err)
		}
	}
	if p := Probe(netip.MustParsePrefix("198.18.0.0/16")); p.String() != "198.18.0.0" {
		t.Errorf("probe %s", p)
	}
}
