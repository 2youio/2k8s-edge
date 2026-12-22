package hub

import (
	"crypto/tls"
	"crypto/x509"

	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// PeerServerName is the name the shared peer certificate is issued for.
const PeerServerName = "2k8s-hub-peer"

// TunnelTLS is the tunnel listener's TLS: its serving certificate (T6), and
// node client certificates verified against the cluster CA when given.
func TunnelTLS(certFile, keyFile, clusterCAFile string) (*tls.Config, error) {
	pool, load, err := loadTLS(certFile, keyFile, clusterCAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return load() },
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      pool,
		NextProtos:     []string{"http/1.1"},
	}, nil
}

// PeerTLS is mutual TLS between hubs: both sides present the peer certificate,
// issued for PeerServerName by the hub CA.
func PeerTLS(certFile, keyFile, caFile string) (server, client *tls.Config, err error) {
	pool, load, err := loadTLS(certFile, keyFile, caFile)
	if err != nil {
		return nil, nil, err
	}
	server = &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return load() },
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      pool,
	}
	client = &tls.Config{
		MinVersion:           tls.VersionTLS13,
		RootCAs:              pool,
		ServerName:           PeerServerName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return load() },
	}
	return server, client, nil
}

// loadTLS reads the CA pool once and the key pair again whenever it changes.
func loadTLS(certFile, keyFile, caFile string) (*x509.CertPool, func() (*tls.Certificate, error), error) {
	pool, err := certutil.NewPool(caFile)
	if err != nil {
		return nil, nil, err
	}
	load := tunnel.KeyPairLoader(certFile, keyFile)
	_, err = load()
	return pool, load, err
}
