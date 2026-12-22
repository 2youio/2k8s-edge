// Package passthrough is 2k8s-kube-api's pass-through mode: it forwards local
// connections to the kube-apiserver through the tunnel, bytes only.
package passthrough

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// DefaultListen is where 2k8s-kube-api serves, MetaServer's address (D11).
const DefaultListen = "127.0.0.1:10550"

// Opener opens a stream to a target through the tunnel; *tunnel.Client is one.
type Opener interface {
	Open(ctx context.Context, target string) (net.Conn, error)
}

// Upstream reaches the kube-apiserver through the tunnel. The caching proxy
// (S4) sits on its DialContext or Transport.
type Upstream struct {
	Tunnel Opener
}

// DialContext opens a raw TCP stream to the apiserver; network and addr are ignored.
func (u *Upstream) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	return u.Tunnel.Open(ctx, tunnel.TargetAPIServer)
}

// Transport returns an HTTP transport whose connections go to the apiserver
// through the tunnel. TLS, set by tlsConfig, runs end to end with the apiserver.
func (u *Upstream) Transport(tlsConfig *tls.Config) *http.Transport {
	return &http.Transport{
		DialContext:         u.DialContext,
		TLSClientConfig:     tlsConfig,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
}

// Serve forwards every connection accepted on ln to the apiserver until ln is
// closed or ctx ends.
func Serve(ctx context.Context, ln net.Listener, up *Upstream, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return ctx.Err()
			}
			return err
		}
		go forward(ctx, c, up, log)
	}
}

// openTimeout bounds waiting for the tunnel before a local connection is dropped.
const openTimeout = 30 * time.Second

func forward(ctx context.Context, c net.Conn, up *Upstream, log *slog.Logger) {
	octx, cancel := context.WithTimeout(ctx, openTimeout)
	s, err := up.DialContext(octx, "tcp", "")
	cancel()
	if err != nil {
		log.Warn("apiserver stream not opened", "client", c.RemoteAddr(), "err", err)
		_ = c.Close()
		return
	}
	tunnel.Splice(c, s, nil, nil)
}
