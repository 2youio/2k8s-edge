package podaccess

import (
	"crypto/tls"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/2youio/2k8s-edge/internal/pki"
)

// caFile is the CA that only this node's pods trust, in the directory of the node's certificates.
// Its key never leaves the node.
const caFile = "pods-ca.crt"

// certs makes the certificate of kubernetes.default as it is needed, and keeps its key in memory only.
type certs struct {
	ca    *pki.CA
	facts func() facts

	mu   sync.Mutex
	cur  *tls.Certificate
	made facts // that cur is for
}

// get returns the certificate to serve.
func (c *certs) get() (*tls.Certificate, error) {
	f := c.facts()
	c.mu.Lock()
	defer c.mu.Unlock()
	same := f.domain == c.made.domain && slices.EqualFunc(f.serviceIPs, c.made.serviceIPs, net.IP.Equal)
	// The host may have started with a wrong clock.
	if c.cur != nil && same && !time.Now().Before(c.cur.Leaf.NotBefore) && !pki.Due(c.cur.Leaf) {
		return c.cur, nil
	}
	cert, err := c.ca.NewLeaf(pki.Leaf{CommonName: service, DNSNames: names(f.domain), IPs: f.serviceIPs}, pki.LeafTTL)
	if err != nil {
		return nil, err
	}
	c.cur, c.made = cert, f
	return cert, nil
}

// names are the Service's in DNS.
func names(domain string) []string {
	out := []string{service, service + ".default", service + ".default.svc"}
	if domain != "" {
		out = append(out, service+".default.svc."+domain)
	}
	return out
}
