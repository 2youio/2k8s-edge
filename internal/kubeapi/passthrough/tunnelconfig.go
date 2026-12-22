package passthrough

import (
	"crypto/tls"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"

	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// NodeCert returns the node's client certificate, nil while it has no usable
// one and must join with a bootstrap token.
type NodeCert func() (*tls.Certificate, error)

// LoadNodeCert reads the kubelet's client certificate from certFile and
// keyFile, again when they are rotated. It is nil if missing or expired.
func LoadNodeCert(certFile, keyFile string) NodeCert {
	load := tunnel.KeyPairLoader(certFile, keyFile)
	return func() (*tls.Certificate, error) {
		c, err := load()
		if errors.Is(err, fs.ErrNotExist) || err == nil && time.Now().After(c.Leaf.NotAfter) {
			return nil, nil
		}
		return c, err
	}
}

// TunnelTLS trusts the hub CA and presents cert, if there is one.
func TunnelTLS(hubCAFile string, cert NodeCert) (*tls.Config, error) {
	pool, err := certutil.NewPool(hubCAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c, err := cert()
			if c == nil && err == nil {
				c = &tls.Certificate{} // none
			}
			return c, err
		},
	}, nil
}

// BootstrapToken returns a Token func for tunnel.ClientConfig: the token in
// tokenFile while there is no cert, else none.
func BootstrapToken(tokenFile string, cert NodeCert) func() (string, error) {
	return func() (string, error) {
		if c, err := cert(); c != nil || err != nil {
			return "", err
		}
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
}
