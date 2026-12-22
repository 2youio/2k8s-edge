package tunnel

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sync"
	"time"
)

// KeyPairLoader returns a func loading certFile and keyFile (they may be one
// file), again only when either changed, so rotated certificates are picked up.
func KeyPairLoader(certFile, keyFile string) func() (*tls.Certificate, error) {
	var (
		mu     sync.Mutex
		cached *tls.Certificate
		stamp  [2]time.Time
	)
	return func() (*tls.Certificate, error) {
		ci, err := os.Stat(certFile)
		if err != nil {
			return nil, err
		}
		ki, err := os.Stat(keyFile)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		now := [2]time.Time{ci.ModTime(), ki.ModTime()}
		if cached != nil && now == stamp {
			return cached, nil
		}
		c, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		cached, stamp = &c, now
		return cached, nil
	}
}

// LoadCAPool reads a PEM bundle of CA certificates.
func LoadCAPool(file string) (*x509.CertPool, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("%s: no PEM certificates", file)
	}
	return p, nil
}
