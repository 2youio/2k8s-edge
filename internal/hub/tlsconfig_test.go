package hub

import (
	"path/filepath"
	"testing"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestPeerTLSErrors(t *testing.T) {
	p := newPKI(t)
	dir := t.TempDir()
	cert, key := p.hubCA.Issue(t, tunneltest.Leaf{CN: "x"}).Write(t, dir, "x")
	ca := tunneltest.Write(t, dir, "ca", p.hubCA.PEM)
	missing := filepath.Join(dir, "missing")
	if _, _, err := PeerTLS(cert, key, missing); err == nil {
		t.Error("PeerTLS without CA")
	}
	if _, _, err := PeerTLS(cert, missing, ca); err == nil {
		t.Error("PeerTLS without key")
	}
	if _, _, err := PeerTLS(cert, key, ca); err != nil {
		t.Error(err)
	}
}
