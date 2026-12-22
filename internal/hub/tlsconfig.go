package hub

import (
	"crypto/tls"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// PeerServerName is the name the shared peer certificate is issued for.
const PeerServerName = "2k8s-hub-peer"

// PeerTLS is mutual TLS between hubs: both sides present the peer certificate,
// issued for PeerServerName by the hub CA.
func PeerTLS(certFile, keyFile, caFile string) (server, client *tls.Config, err error) {
	cert := tunnel.KeyPairLoader(certFile, keyFile)
	if _, err := cert(); err != nil {
		return nil, nil, err
	}
	server, err = tunnel.ServerTLS(cert, caFile)
	if err != nil {
		return nil, nil, err
	}
	server.MinVersion = tls.VersionTLS13
	server.ClientAuth = tls.RequireAndVerifyClientCert
	client = &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    server.ClientCAs,
		ServerName: PeerServerName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return server.GetCertificate(nil)
		},
	}
	return server, client, nil
}
