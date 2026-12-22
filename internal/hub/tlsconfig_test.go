package hub

import (
	"path/filepath"
	"testing"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestTLSConfigErrors(t *testing.T) {
	p := newPKI(t)
	dir := t.TempDir()
	leaf := p.hubCA.Issue(t, tunneltest.Leaf{CN: "x"})
	cert := tunneltest.Write(t, dir, "c", leaf.CertPEM)
	key := tunneltest.Write(t, dir, "k", leaf.KeyPEM)
	ca := tunneltest.Write(t, dir, "ca", p.hubCA.PEM)
	missing := filepath.Join(dir, "missing")
	if _, err := TunnelTLS(cert, key, missing); err == nil {
		t.Error("TunnelTLS without CA")
	}
	if _, err := TunnelTLS(missing, key, ca); err == nil {
		t.Error("TunnelTLS without cert")
	}
	if _, _, err := PeerTLS(cert, key, missing); err == nil {
		t.Error("PeerTLS without CA")
	}
	if _, _, err := PeerTLS(cert, missing, ca); err == nil {
		t.Error("PeerTLS without key")
	}
	if _, err := TunnelTLS(cert, key, ca); err != nil {
		t.Error(err)
	}
}
