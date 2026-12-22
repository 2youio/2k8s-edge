// Package hubtest runs a hub for the tests of what connects to one.
package hubtest

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http/httptest"
	"sync"
	"testing"

	"k8s.io/client-go/kubernetes"

	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

// Start runs a hub in front of the apiserver at an address, until the test or stop ends it.
// client reviews the bootstrap tokens and has the Nodes; clusterCA signs the nodes' certificates.
func Start(t testing.TB, hubCA, clusterCA *tunneltest.CA, client kubernetes.Interface, apiserver string) (url string, stop func()) {
	t.Helper()
	tlsConfig, err := tunnel.ServerTLS(hubCA.Issue(t, tunneltest.Localhost("hub")).Get, tunneltest.Write(t, t.TempDir(), "cluster-ca.crt", clusterCA.PEM))
	if err != nil {
		t.Fatal(err)
	}
	_, url, stop = Serve(t, tlsConfig, client, apiserver)
	return url, stop
}

// Serve runs a hub like Start, with its tunnel listener's TLS given.
func Serve(t testing.TB, tlsConfig *tls.Config, client kubernetes.Interface, apiserver string) (h *hub.Hub, url string, stop func()) {
	t.Helper()
	var d net.Dialer
	h = hub.New(hub.Config{
		Name:          "core-a",
		Auth:          &hub.Authenticator{Client: client},
		DialAPIServer: func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, "tcp", apiserver) },
		Nodes:         hub.WatchNodes(t.Context(), client),
		Logger:        slog.New(slog.DiscardHandler),
	})
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = tls.NewListener(srv.Listener, tlsConfig)
	srv.Start()
	stop = sync.OnceFunc(func() { h.Close(); srv.Close() })
	t.Cleanup(stop)
	return h, "wss://" + srv.Listener.Addr().String() + tunnel.Path, stop
}
