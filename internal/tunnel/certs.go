package tunnel

import (
	"crypto/tls"
	"log/slog"
	"os"
	"sync"
	"time"

	certutil "k8s.io/client-go/util/cert"
)

// ServerTLS serves the certificate in certFile and verifies client certificates
// against clientCAFile when they are given.
func ServerTLS(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	pool, err := certutil.NewPool(clientCAFile)
	if err != nil {
		return nil, err
	}
	load := KeyPairLoader(certFile, keyFile)
	if _, err := load(); err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return load() },
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      pool,
	}, nil
}

// KeyPairLoader returns a func loading certFile and keyFile (they may be one
// file), again only when either changed, so rotated certificates are picked up.
func KeyPairLoader(certFile, keyFile string) func() (*tls.Certificate, error) {
	var (
		mu     sync.Mutex
		cached *tls.Certificate
		stamp  [2]time.Time
		failed [2]time.Time // stamp of the last failure logged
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
			if cached != nil { // perhaps caught halfway through a rotation
				if now != failed {
					failed = now
					slog.Warn("certificate not reloaded, serving the last good one", "cert", certFile, "err", err)
				}
				return cached, nil
			}
			return nil, err
		}
		cached, stamp = &c, now
		return cached, nil
	}
}
