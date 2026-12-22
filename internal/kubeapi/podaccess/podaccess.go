package podaccess

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

// DefaultListen is where pods reach the API on every node.
const DefaultListen = edgev1.PodAPIAddress + ":10550"

const (
	// linkPeriod is how often the address is looked for, retry how soon again after a failure.
	linkPeriod = time.Minute
	retry      = 5 * time.Second
)

// Config is for New.
type Config struct {
	// Listen is where pods reach the node's API; empty turns it off.
	Listen string
	// PKIDir is the directory of the node's certificates.
	PKIDir string
	// Signer signs the certificate for kubernetes.default, Roots is what pods trust.
	Signer string
	Roots  *x509.CertPool
	// KubeletConfig is the kubelet's config file, which has the cluster's domain.
	KubeletConfig string
	// Node returns the node's name, once it is known.
	Node func() (string, error)
}

// Access is how the pods of the node reach its API.
type Access struct {
	listen netip.AddrPort // invalid when it is turned off
	link   link
	source *source
	certs  *certs
	client kubernetes.Interface // from Run on
}

// New loads the certificate issued last. An error may pass with the next start.
func New(cfg Config) (*Access, error) {
	a := &Access{link: hostLink()}
	if cfg.Listen == "" {
		return a, nil
	}
	listen, err := netip.ParseAddrPort(cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("the pods' API address: %w", err)
	}
	if ip := listen.Addr(); !ip.Is4() || !ip.IsLinkLocalUnicast() && !ip.IsLoopback() || listen.Port() == 0 {
		return nil, fmt.Errorf("the pods' API address: %s is not a link-local IPv4 address with a port", cfg.Listen)
	}
	if err := os.MkdirAll(cfg.PKIDir, 0o700); err != nil {
		return nil, err
	}
	a.source = &source{node: cfg.Node, kubeletConfig: cfg.KubeletConfig}
	a.certs, err = newCerts(cfg, listen.Addr(), a.source.get, func(*tls.Certificate) (kubernetes.Interface, error) { return a.client, nil })
	if err != nil {
		return nil, fmt.Errorf("the pods' API certificate: %w", err)
	}
	a.listen = listen
	return a, nil
}

// On reports whether it is turned on.
func (a *Access) On() bool { return a.listen.IsValid() }

// Certificate returns the certificate issued last, also if it has expired.
func (a *Access) Certificate() (*tls.Certificate, error) { return a.certs.latest() }

// View is how the node's clients see objects that base has a view of.
func (a *Access) View(base cache.View) cache.View {
	if !a.On() {
		return base
	}
	return View{View: base, Endpoint: a.listen}
}

// Stored is cache.Cache's.
type Stored func(id cache.Identity, gvr schema.GroupVersionResource, namespace, name string) (runtime.Object, error)

// Serve serves srv on a listener with TLS, and returns when its context ends.
type Serve func(context.Context, net.Listener, *http.Server) error

// Run serves the pods until ctx ends, with what is stored for the kubelet, and requests certificates
// with client. On a host where the address cannot be had it tries again.
func (a *Access) Run(ctx context.Context, stored Stored, client kubernetes.Interface, handler http.Handler, serve Serve) {
	if !a.On() || a.listen.Addr().IsLoopback() {
		a.link.remove(ctx) // of an earlier start
	}
	if !a.On() {
		return
	}
	a.source.stored, a.client = stored, client
	a.certs.manager.Start()
	defer a.certs.manager.Stop()
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		err := a.serve(ctx, hostPeers(a.source.get), localKeys(handler), serve)
		if err != nil || ctx.Err() == nil {
			slog.Error("pods cannot reach the API as kubernetes.default", "err", err, "stopping", ctx.Err() != nil)
		}
	}, retry)
}

func (a *Access) serve(ctx context.Context, p peers, handler http.Handler, serve Serve) error {
	if err := a.link.ensure(ctx, a.listen.Addr()); err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", a.listen.String())
	if err != nil {
		return err
	}
	defer ln.Close()
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	go wait.UntilWithContext(watchCtx, a.keepLink, linkPeriod)
	return serve(ctx, &listener{Listener: ln, allowed: p.allowed}, &http.Server{
		Handler: handler,
		// No client certificates: whoever comes this way is a pod, never the kubelet.
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return a.certs.get() }},
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	})
}

// keepLink puts the address back if someone took it away.
func (a *Access) keepLink(ctx context.Context) {
	if err := a.link.ensure(ctx, a.listen.Addr()); err != nil && ctx.Err() == nil {
		slog.Error("the pods' API address", "err", err)
	}
}
