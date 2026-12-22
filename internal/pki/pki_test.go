package pki

import (
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func newCA(t *testing.T, name string, c Constraint) *CA {
	t.Helper()
	ca, err := NewCA(name, c)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func newLeaf(t *testing.T, ca *CA, l Leaf) *tls.Certificate {
	t.Helper()
	c, err := ca.NewLeaf(l, LeafTTL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func verify(c *tls.Certificate, root *CA, name string, usage x509.ExtKeyUsage, chain ...*x509.Certificate) error {
	pool := x509.NewCertPool()
	for _, i := range chain {
		pool.AddCert(i)
	}
	_, err := c.Leaf.Verify(x509.VerifyOptions{Roots: root.Pool(), Intermediates: pool, DNSName: name, KeyUsages: []x509.ExtKeyUsage{usage}})
	return err
}

func TestLeaf(t *testing.T) {
	ca := newCA(t, "ca", AnyName)
	server := newLeaf(t, ca, Leaf{CommonName: "s", DNSNames: []string{"hub.example.org"}, IPs: []net.IP{Loopback}})
	for _, name := range []string{"hub.example.org", "127.0.0.1"} {
		if err := verify(server, ca, name, x509.ExtKeyUsageServerAuth); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if verify(server, ca, "", x509.ExtKeyUsageClientAuth) == nil {
		t.Error("a server's certificate is good for a client")
	}
	both := newLeaf(t, ca, Leaf{CommonName: "p", Client: true})
	if err := verify(both, ca, "", x509.ExtKeyUsageClientAuth); err != nil {
		t.Error(err)
	}
	if verify(both, newCA(t, "ca", AnyName), "", x509.ExtKeyUsageClientAuth) == nil {
		t.Error("trusted by another CA of the same name")
	}
}

func TestLoopbackOnly(t *testing.T) {
	ca := newCA(t, "ca", LoopbackOnly)
	if err := verify(newLeaf(t, ca, Leaf{IPs: []net.IP{Loopback}}), ca, "127.0.0.1", x509.ExtKeyUsageServerAuth); err != nil {
		t.Error(err)
	}
	for _, l := range []Leaf{
		{DNSNames: []string{"kubernetes.default.svc"}},
		{IPs: []net.IP{net.IPv4(10, 0, 0, 1)}},
		{IPs: []net.IP{Loopback}, DNSNames: []string{"example.org"}},
	} {
		if verify(newLeaf(t, ca, l), ca, "", x509.ExtKeyUsageServerAuth) == nil {
			t.Errorf("good for %+v", l)
		}
	}
}

func TestCrossSign(t *testing.T) {
	local, edge := newCA(t, "local", LoopbackOnly), newCA(t, "edge", LoopbackOnly)
	leaf := newLeaf(t, edge, Leaf{IPs: []net.IP{Loopback}})
	cross, err := local.CrossSign(edge.Cert)
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []*CA{local, edge} {
		if err := verify(leaf, root, "127.0.0.1", x509.ExtKeyUsageServerAuth, cross); err != nil {
			t.Errorf("%s: %v", root.Cert.Subject, err)
		}
	}
	if _, err := local.CrossSign(leaf.Leaf); err == nil {
		t.Error("vouched for a leaf")
	}
}

func TestCAOfAWrongClock(t *testing.T) {
	for _, ahead := range []time.Duration{0, 26 * 365 * 24 * time.Hour} { // the bubble's clock starts in 2000
		synctest.Test(t, func(t *testing.T) {
			time.Sleep(ahead)
			made := newCA(t, "ca", AnyName).Cert
			if want := time.Now().Add(-backdate); made.NotBefore.After(want) || made.NotBefore.After(caNotBefore) {
				t.Errorf("made at %s, begins at %s", time.Now(), made.NotBefore)
			}
		})
	}
}

// Old and new certificates and trust go together after a renewal.
func TestRenew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := newCA(t, "ca", LoopbackOnly)
		if _, renewed, err := old.Renew(); renewed || err != nil {
			t.Fatalf("a new CA renewed: %v", err)
		}
		time.Sleep(CATTL * 7 / 10)
		next, renewed, err := old.Renew()
		if err != nil || !renewed {
			t.Fatalf("not renewed: %v", err)
		}
		if left := time.Until(next.Cert.NotAfter); left < CATTL-time.Hour {
			t.Fatalf("%s left", left)
		}
		if !slices.Equal(next.Cert.PermittedDNSDomains, []string{"localhost"}) {
			t.Error("the constraint is gone")
		}
		for _, signer := range []*CA{old, next} {
			leaf := newLeaf(t, signer, Leaf{IPs: []net.IP{Loopback}})
			for _, root := range []*CA{old, next} {
				if err := verify(leaf, root, "127.0.0.1", x509.ExtKeyUsageServerAuth); err != nil {
					t.Error(err)
				}
			}
		}
	})
}

func TestLeafEndsWithItsCA(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := newCA(t, "ca", AnyName)
		time.Sleep(CATTL - time.Hour)
		if leaf := newLeaf(t, ca, Leaf{}); !leaf.Leaf.NotAfter.Equal(ca.Cert.NotAfter) {
			t.Errorf("ends %s, its CA %s", leaf.Leaf.NotAfter, ca.Cert.NotAfter)
		}
	})
}

func TestEncode(t *testing.T) {
	ca := newCA(t, "ca", AnyName)
	cert, key, err := ca.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseCA(cert, key)
	if err != nil || !got.Cert.Equal(ca.Cert) {
		t.Fatalf("%v", err)
	}
	_, otherKey, _ := newCA(t, "ca", AnyName).Encode()
	if _, err := ParseCA(cert, otherKey); err == nil {
		t.Error("the key of another CA accepted")
	}
	leaf := newLeaf(t, ca, Leaf{})
	cert, key, _ = (&CA{Cert: leaf.Leaf, Key: leaf.PrivateKey.(crypto.Signer)}).Encode()
	if _, err := ParseCA(cert, key); err == nil {
		t.Error("a leaf accepted as a CA")
	}
}
