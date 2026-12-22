package podaccess

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"

	"k8s.io/client-go/util/certificate"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/serving"
	"github.com/2youio/2k8s-edge/internal/pki"
)

// storeName starts the names of the files with the certificates and their keys, which are made on
// the node and never leave it.
const storeName = "pods"

// errNoCertificate fails a pod's connection: no other certificate stands in.
var errNoCertificate = errors.New("the cluster has not signed a certificate for kubernetes.default that pods trust yet, or it has expired")

// certs has the cluster sign the certificate of kubernetes.default.
type certs struct {
	manager certificate.Manager
	good    serving.Good
}

func newCerts(cfg Config, addr netip.Addr, f func() facts, client certificate.ClientsetFunc) (*certs, error) {
	c := &certs{}
	// A cluster may have several CAs.
	c.good.Check = func(cert *tls.Certificate) error {
		chain, err := x509.ParseCertificates(slices.Concat(cert.Certificate...))
		if err == nil {
			err = pki.Trusted(cfg.Roots, chain...)
		}
		if err != nil {
			return fmt.Errorf("the certificate of signer %s for kubernetes.default is not one that pods trust: %w", cfg.Signer, err)
		}
		return nil
	}
	var err error
	c.manager, err = serving.NewManager(cfg.PKIDir, storeName, &c.good, &certificate.Config{
		Name:        "kubernetes.default",
		ClientsetFn: client,
		SignerName:  cfg.Signer,
		GetTemplate: func() *x509.CertificateRequest { return template(cfg.Node, addr, f()) },
	})
	return c, err
}

// latest returns the certificate issued last, also if it has expired.
func (c *certs) latest() (*tls.Certificate, error) {
	if last := c.good.Last(); last != nil {
		return last, nil
	}
	return nil, errNoCertificate
}

// get returns the certificate to serve.
func (c *certs) get() (*tls.Certificate, error) {
	if cur := c.manager.Current(); cur != nil {
		return cur, nil
	}
	return nil, errNoCertificate
}

// template is the request, nil as long as not all is known. The hub approves no other names.
func template(node func() (string, error), addr netip.Addr, f facts) *x509.CertificateRequest {
	name, err := node()
	if err != nil || len(f.serviceIPs) == 0 || !f.configRead {
		return nil
	}
	cr := &x509.CertificateRequest{
		Subject:     pkix.Name{CommonName: edgev1.NodeUserPrefix + name, Organization: []string{edgev1.NodesGroup}},
		DNSNames:    slices.Clone(edgev1.APIServiceNames),
		IPAddresses: slices.Clone(f.serviceIPs),
	}
	if f.domain != "" {
		cr.DNSNames = append(cr.DNSNames, cr.DNSNames[len(cr.DNSNames)-1]+"."+f.domain)
	}
	if addr.String() == edgev1.PodAPIAddress {
		cr.IPAddresses = append(cr.IPAddresses, net.ParseIP(edgev1.PodAPIAddress))
	}
	return cr
}
