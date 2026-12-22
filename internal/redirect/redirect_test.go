package redirect

import (
	"net/netip"
	"testing"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestListen(t *testing.T) {
	port := netip.MustParseAddrPort(tunneltest.FreeAddr(t)).Port()
	lns, err := Listen(port)
	if err != nil {
		t.Fatal(err)
	}
	if want := Loopbacks(); len(lns) != len(want) {
		t.Errorf("%d listeners for %v", len(lns), want)
	}
	if _, err := Listen(port); err == nil {
		t.Error("the same port twice")
	}
	for _, ln := range lns {
		ln.Close()
	}
}
