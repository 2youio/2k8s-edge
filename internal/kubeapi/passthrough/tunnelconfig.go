package passthrough

import (
	"crypto/tls"
	"errors"
	"io/fs"
	"os"
	"strings"

	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// TunnelTLS trusts the hub CA and presents the kubelet's client certificate
// (certFile, keyFile; reread when rotated) once it exists, none before.
func TunnelTLS(hubCAFile, certFile, keyFile string) (*tls.Config, error) {
	pool, err := certutil.NewPool(hubCAFile)
	if err != nil {
		return nil, err
	}
	load := tunnel.KeyPairLoader(certFile, keyFile)
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c, err := load()
			if errors.Is(err, fs.ErrNotExist) {
				return &tls.Certificate{}, nil
			}
			return c, err
		},
	}, nil
}

// BootstrapToken returns a Token func for tunnel.ClientConfig: the token in
// tokenFile while certFile does not exist yet, then none.
func BootstrapToken(tokenFile, certFile string) func() (string, error) {
	return func() (string, error) {
		if _, err := os.Stat(certFile); err == nil {
			return "", nil
		}
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
}
