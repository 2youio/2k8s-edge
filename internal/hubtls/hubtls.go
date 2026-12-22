// Package hubtls gives a hub its certificates: it signs them itself with the CA that all hubs
// share, and renews them in memory.
package hubtls

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/pki"
)

const refresh = time.Hour

// peerName is the name in the certificates between hubs.
const peerName = "2k8s-hub-peer"

var errNotReady = errors.New("this hub has no certificate yet")

// Certs are a hub's certificates. Run gets them; until then every handshake fails.
type Certs struct {
	// Store holds the CA.
	Store *castore.Store
	// Names are the DNS names and IPs at which the edges and others reach the hubs.
	Names []string

	issued atomic.Pointer[issued]
}

type issued struct {
	ca           *pki.CA
	tunnel, peer *tls.Certificate // of the same age
}

// Run gets the certificates, trying until it can, and keeps them and the published CA
// certificate up to date until ctx ends.
func (c *Certs) Run(ctx context.Context, log *slog.Logger) { c.Store.Keep(ctx, refresh, log, c.issue) }

func (c *Certs) issue(ca *pki.CA) error {
	if i := c.issued.Load(); i != nil && i.ca.Cert.Equal(ca.Cert) && !pki.Due(i.tunnel.Leaf) {
		return nil
	}
	tun, err := ca.NewLeaf(serverLeaf(c.Names), pki.LeafTTL)
	if err != nil {
		return err
	}
	peer, err := ca.NewLeaf(pki.Leaf{CommonName: peerName, DNSNames: []string{peerName}, Client: true}, pki.LeafTTL)
	if err != nil {
		return err
	}
	c.issued.Store(&issued{ca, tun, peer})
	return nil
}

func serverLeaf(names []string) pki.Leaf {
	l := pki.Leaf{CommonName: "2k8s-hub"}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			l.IPs = append(l.IPs, ip)
		} else {
			l.DNSNames = append(l.DNSNames, n)
		}
	}
	return l
}

// Ready reports whether there are certificates.
func (c *Certs) Ready() bool { return c.issued.Load() != nil }

// Tunnel returns the certificate of the tunnel listener.
func (c *Certs) Tunnel() (*tls.Certificate, error) {
	i := c.issued.Load()
	if i == nil {
		return nil, errNotReady
	}
	return i.tunnel, nil
}

// peerConfig is what both ends of a connection between hubs have in common.
func (c *Certs) peerConfig() (*tls.Config, error) {
	i := c.issued.Load()
	if i == nil {
		return nil, errNotReady
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{*i.peer}, RootCAs: i.ca.Pool()}, nil
}

// PeerServer is the TLS config of the peer listener: only hubs get in.
func (c *Certs) PeerServer() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		cfg, err := c.peerConfig()
		if err != nil {
			return nil, err
		}
		cfg.ClientAuth, cfg.ClientCAs = tls.RequireAndVerifyClientCert, cfg.RootCAs
		return cfg, nil
	}}
}

// DialPeer connects to a peer's listener.
func (c *Certs) DialPeer(ctx context.Context, addr string) (net.Conn, error) {
	cfg, err := c.peerConfig()
	if err != nil {
		return nil, err
	}
	cfg.ServerName = peerName
	return (&tls.Dialer{Config: cfg}).DialContext(ctx, "tcp", addr)
}
