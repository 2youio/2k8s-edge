// Package pki makes the certificates of 2k8s-edge: its CAs, and what they sign.
package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"net"
	"time"

	certutil "k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/keyutil"
)

const (
	// CATTL and LeafTTL are how long certificates last.
	CATTL   = 30 * 365 * 24 * time.Hour
	LeafTTL = 90 * 24 * time.Hour
	// LoopbackTTL is for servers on 127.0.0.1 alone. A node may go offline just before the renewal,
	// with a tenth of it left: a year. A CA always has more than this left.
	LoopbackTTL = CATTL / 3
	// backdate allows for clocks that are behind.
	backdate = 5 * time.Minute
)

// caNotBefore is when a CA begins, at the latest: one that a host makes while its clock is ahead
// is good once the clock is right.
var caNotBefore = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

// Loopback is the only address the local listener of 2k8s-kube-api has.
var Loopback = net.IPv4(127, 0, 0, 1).To4()

// CA is a certificate authority.
type CA struct {
	Cert *x509.Certificate
	Key  crypto.Signer
}

// Constraint limits what a CA can sign for.
type Constraint int

const (
	// AnyName is no limit.
	AnyName Constraint = iota
	// LoopbackOnly allows 127.0.0.0/8 and localhost: such a CA vouches for no other host.
	LoopbackOnly
)

// NewCA returns a new self-signed CA.
func NewCA(name string, c Constraint) (*CA, error) {
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		Subject:               pkix.Name{CommonName: name},
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	if c == LoopbackOnly {
		tmpl.PermittedDNSDomainsCritical = true
		tmpl.PermittedDNSDomains = []string{"localhost"}
		tmpl.PermittedIPRanges = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)}}
	}
	return selfSigned(tmpl, key)
}

func selfSigned(tmpl *x509.Certificate, key crypto.Signer) (*CA, error) {
	cert, err := sign(tmpl, tmpl, key.Public(), key, CATTL)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, Key: key}, nil
}

// Renew returns ca, or, in the last third of its life, a CA with the same key and name and a
// new life: certificates and trust in either are good for both.
func (ca *CA) Renew() (*CA, bool, error) {
	if time.Until(ca.Cert.NotAfter) >= CATTL/3 {
		return ca, false, nil
	}
	tmpl := *ca.Cert
	next, err := selfSigned(&tmpl, ca.Key)
	return next, err == nil, err
}

// Due reports whether a certificate is in the last third of its life.
func Due(c *x509.Certificate) bool {
	return time.Until(c.NotAfter) < c.NotAfter.Sub(c.NotBefore)/3
}

// Leaf is what a certificate is for: a server and, if Client is set, also a client.
type Leaf struct {
	CommonName string
	DNSNames   []string
	IPs        []net.IP
	Client     bool
}

// Issue signs a certificate for the holder of pub.
func (ca *CA) Issue(l Leaf, pub crypto.PublicKey, ttl time.Duration) (*x509.Certificate, error) {
	usages := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	if l.Client {
		usages = append(usages, x509.ExtKeyUsageClientAuth)
	}
	return sign(&x509.Certificate{
		Subject:               pkix.Name{CommonName: l.CommonName},
		DNSNames:              l.DNSNames,
		IPAddresses:           l.IPs,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           usages,
		BasicConstraintsValid: true,
	}, ca.Cert, pub, ca.Key, ttl)
}

// NewLeaf signs a certificate for a new key.
func (ca *CA) NewLeaf(l Leaf, ttl time.Duration) (*tls.Certificate, error) {
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	cert, err := ca.Issue(l, key.Public(), ttl)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}, nil
}

// CrossSign vouches for another CA: who trusts ca then trusts what other has signed.
func (ca *CA) CrossSign(other *x509.Certificate) (*x509.Certificate, error) {
	if !other.IsCA {
		return nil, errors.New("not a CA certificate")
	}
	tmpl := *other
	return sign(&tmpl, ca.Cert, other.PublicKey, ca.Key, time.Until(other.NotAfter))
}

// sign signs tmpl, whose life it sets: at most ttl and at most the signer's own.
func sign(tmpl, parent *x509.Certificate, pub crypto.PublicKey, key crypto.Signer, ttl time.Duration) (*x509.Certificate, error) {
	now := time.Now()
	tmpl.SerialNumber = nil // a random one
	tmpl.SignatureAlgorithm = x509.UnknownSignatureAlgorithm
	tmpl.NotBefore, tmpl.NotAfter = now.Add(-backdate), now.Add(ttl)
	if tmpl.IsCA && caNotBefore.Before(tmpl.NotBefore) {
		tmpl.NotBefore = caNotBefore
	}
	if tmpl.NotAfter.After(parent.NotAfter) {
		tmpl.NotAfter = parent.NotAfter
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

func newKey() (crypto.Signer, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

// Pool returns a pool with only ca.
func (ca *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.Cert)
	return p
}

// Trusted returns an error if a server's certificate, with those that came behind it, does not lead to
// roots. It does not look at the server's names and at whether it has expired.
func Trusted(roots *x509.CertPool, chain ...*x509.Certificate) error {
	between := x509.NewCertPool()
	for _, ca := range chain[1:] {
		between.AddCert(ca)
	}
	life := chain[0].NotAfter.Sub(chain[0].NotBefore) // it may begin before its CA
	_, err := chain[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: between, CurrentTime: chain[0].NotBefore.Add(life / 2)})
	return err
}

// EncodeCerts returns certificates in PEM.
func EncodeCerts(certs ...*x509.Certificate) []byte {
	b, _ := certutil.EncodeCertificates(certs...) // only a writer can fail
	return b
}

// ParseRequest reads a certificate request in PEM. It does not check the signature.
func ParseRequest(b []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("the request is not PEM")
	}
	return x509.ParseCertificateRequest(block.Bytes)
}

// Encode returns a CA's certificate and key in PEM.
func (ca *CA) Encode() (cert, key []byte, err error) {
	key, err = keyutil.MarshalPrivateKeyToPEM(ca.Key)
	return EncodeCerts(ca.Cert), key, err
}

// ParseCA reads what Encode returned.
func ParseCA(cert, key []byte) (*CA, error) {
	pair, err := tls.X509KeyPair(cert, key) // checks that they belong together
	if err != nil {
		return nil, err
	}
	if !pair.Leaf.IsCA {
		return nil, errors.New("not a CA certificate")
	}
	return &CA{Cert: pair.Leaf, Key: pair.PrivateKey.(crypto.Signer)}, nil
}
