// Package upstream is 2k8s-kube-api's way to the kube-apiserver: a transport through
// the tunnel, and the credentials the node opens the tunnel with.
package upstream

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// openTimeout bounds waiting for the tunnel: net/http goes on with a dial after its
// request has ended, so without a bound they would pile up while the tunnel is down.
const openTimeout = 30 * time.Second

// Opener opens a stream to a target through the tunnel; *tunnel.Client is one.
type Opener interface {
	Open(ctx context.Context, target string) (net.Conn, error)
}

// Transport returns an HTTP transport whose connections all go to the apiserver
// through the tunnel. TLS, set by tlsConfig, runs end to end with the apiserver.
func Transport(tun Opener, tlsConfig *tls.Config) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, openTimeout)
			defer cancel()
			return tun.Open(ctx, tunnel.TargetAPIServer)
		},
		TLSClientConfig:     tlsConfig,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
}
