package podaccess

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/serving"
	"github.com/2youio/2k8s-edge/internal/pki"
)

// DefaultListen is link-local, so that no router carries it, and the apiserver refuses it in
// Endpoints and EndpointSlices, should a client send back what it has read here.
const DefaultListen = "169.254.20.11:10550"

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
	// KubeletConfig is the kubelet's config file, which has the cluster's domain.
	KubeletConfig string
	// Node returns the node's name, once it is known.
	Node func() (string, error)
}

// Access is how the pods of the node reach its API.
type Access struct {
	cfg    Config
	listen netip.AddrPort
	ca     *pki.CA // nil when it is turned off
	caPEM  string
	link   link
}

// New loads the CA that the node's pods trust, or makes it. An error may pass with the next start.
func New(cfg Config) (*Access, error) {
	a := &Access{cfg: cfg, link: hostLink()}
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
	ca, err := loadCA(cfg.PKIDir)
	if err != nil {
		return nil, fmt.Errorf("the pods' CA: %w", err)
	}
	a.listen, a.ca, a.caPEM = listen, ca, string(pki.EncodeCerts(ca.Cert))
	return a, nil
}

func loadCA(dir string) (*pki.CA, error) {
	load := func() (*pki.CA, error) { return serving.LoadCA(dir, caFile, "2k8s-kube-api pods CA", pki.AnyName) }
	ca, err := load()
	if err == nil {
		return ca, nil
	}
	// Not for a disk's error: running programs trust the old one.
	if _, ok := errors.AsType[*fs.PathError](err); ok && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	slog.Warn("the pods' CA is of no use, making another", "err", err)
	if err := os.Remove(filepath.Join(dir, caFile)); err != nil {
		return nil, err
	}
	return load()
}

// View is how the node's clients see objects that base has a view of.
func (a *Access) View(base cache.View) cache.View {
	if a.ca == nil {
		return base
	}
	return View{View: base, Endpoint: a.listen, CA: a.caPEM}
}

// KeepCA is next, refusing requests that would carry the node's CA to the cluster.
func (a *Access) KeepCA(next http.Handler) http.Handler {
	if a.ca == nil {
		return next
	}
	return keepCA(a.caPEM, next)
}

// Stored is cache.Cache's.
type Stored func(id cache.Identity, gvr schema.GroupVersionResource, namespace, name string) (runtime.Object, error)

// Serve serves srv on a listener with TLS, and returns when its context ends.
type Serve func(context.Context, net.Listener, *http.Server) error

// Run serves the pods until ctx ends. On a host where the address cannot be had it tries again.
func (a *Access) Run(ctx context.Context, stored Stored, handler http.Handler, serve Serve) {
	if a.ca == nil || a.listen.Addr().IsLoopback() {
		a.link.remove(ctx) // of an earlier start
	}
	if a.ca == nil {
		return
	}
	src := &source{stored: stored, node: a.cfg.Node, kubeletConfig: a.cfg.KubeletConfig}
	cs := &certs{ca: a.ca, facts: src.get}
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		err := a.serve(ctx, hostPeers(src.get), cs, localKeys(handler), serve)
		if err != nil || ctx.Err() == nil {
			slog.Error("pods cannot reach the API as kubernetes.default", "err", err, "stopping", ctx.Err() != nil)
		}
	}, retry)
}

func (a *Access) serve(ctx context.Context, p peers, cs *certs, handler http.Handler, serve Serve) error {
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
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cs.get() }},
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	})
}

// keepLink puts the address back if someone took it away.
func (a *Access) keepLink(ctx context.Context) {
	if err := a.link.ensure(ctx, a.listen.Addr()); err != nil && ctx.Err() == nil {
		slog.Error("the pods' API address", "err", err)
	}
}
