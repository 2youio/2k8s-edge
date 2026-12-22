// Command 2k8s-kube-api is the edge's caching API proxy on 127.0.0.1:10550, which reaches
// the kube-apiserver through the hub tunnel, and the node's agent.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/discovery"
	"github.com/2youio/2k8s-edge/internal/kubeapi/sitelocal"
	"github.com/2youio/2k8s-edge/internal/kubeapi/upstream"
	"github.com/2youio/2k8s-edge/internal/logs"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

const (
	kubeletCert = "/var/lib/kubelet/pki/kubelet-client-current.pem"
	// requestGrace is how long requests may go on once the process has to stop.
	requestGrace = 2 * time.Second
	// offlineAfter leaves requests waiting through a start or a quick reconnect.
	offlineAfter = 3 * time.Second
)

// version is the build's, as in the binary's file name: -ldflags "-X main.version=...".
var version = "dev"

func main() {
	logs.Setup()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("2k8s-kube-api", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == agent.RollbackCommand {
		return rollback(ctx, args[1:])
	}
	return serve(ctx, args)
}

// serve runs the proxy and the agent until ctx ends.
func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("2k8s-kube-api", flag.ContinueOnError)
	var (
		hubURL        = fs.String("hub-url", "", "tunnel URL, wss://<nlb>:<port>"+tunnel.Path)
		hubCA         = fs.String("hub-ca", "/etc/2k8s-kube-api/hub-ca.crt", "CA of the hub's serving certificate")
		cert          = fs.String("cert", kubeletCert, "the kubelet's client certificate; need not exist yet")
		key           = fs.String("key", kubeletCert, "the kubelet's client key")
		tokenFile     = fs.String("bootstrap-token-file", "", "bootstrap token, used while there is no valid --cert")
		listen        = fs.String("listen", "127.0.0.1:10550", "local listener")
		tlsCert       = fs.String("tls-cert", "/etc/2k8s-kube-api/tls.crt", "serving certificate of the local listener")
		tlsKey        = fs.String("tls-key", "/etc/2k8s-kube-api/tls.key", "serving key of the local listener")
		clientCA      = fs.String("client-ca", "/etc/2k8s-kube-api/cluster-ca.crt", "cluster CA, which signs the kubelet's client certificate")
		apiserverCA   = fs.String("apiserver-ca", "/etc/2k8s-kube-api/cluster-ca.crt", "CA of the apiserver's serving certificate")
		apiserverName = fs.String("apiserver-name", "kubernetes.default.svc", "a name in the apiserver's serving certificate")
		storePath     = fs.String("store", "/var/lib/2k8s-kube-api/cache.db", "cache file")
		agentDir      = agentDirFlag(fs)
		kubeletAddr   = fs.String("kubelet-address", "127.0.0.1:10250", "the kubelet's API, for the core's exec, logs, port-forward and metrics")
		kubeletHealth = fs.String("kubelet-health-url", "http://127.0.0.1:10248/healthz", "the kubelet's health endpoint")
		releasesURL   = fs.String("releases-url", agent.ReleasesURL, "https:// URL of the releases' files or a mirror, with <tag>/<file> below it")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *hubURL == "" {
		return errors.New("--hub-url is required")
	}
	releases, err := agent.ParseReleasesURL(*releasesURL)
	if err != nil {
		return fmt.Errorf("--releases-url: %w", err)
	}

	kubelet := tunnel.KeyPairLoader(*cert, *key)
	nodeCert := upstream.UsableCert(kubelet)
	tunnelTLS, err := upstream.TunnelTLS(*hubCA, nodeCert)
	if err != nil {
		return err
	}
	servingCert := tunnel.KeyPairLoader(*tlsCert, *tlsKey)
	if _, err := servingCert(); err != nil {
		return err
	}
	servingTLS, err := tunnel.ServerTLS(servingCert, *clientCA)
	if err != nil {
		return err
	}
	apiserverPool, err := certutil.NewPool(*apiserverCA)
	if err != nil {
		return err
	}
	cfg := tunnel.ClientConfig{
		Dial: tunnel.DialOptions{URL: *hubURL, TLSConfig: tunnelTLS, Proxy: http.ProxyFromEnvironment},
		// TLS is the apiserver's with the kubelet; only bytes are copied here.
		Handlers: map[string]tunnel.StreamHandler{tunnel.TargetKubelet: tunnel.ToLocal(*kubeletAddr)},
	}
	if *tokenFile != "" {
		cfg.Token = upstream.BootstrapToken(*tokenFile, nodeCert)
	}
	tun := tunnel.NewClient(cfg)

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	// The tunnel outlives ctx: the last requests still need it.
	tunnelCtx, stopTunnel := context.WithCancel(context.WithoutCancel(ctx))
	defer stopTunnel()
	go tun.Run(tunnelCtx)

	store, err := cache.OpenStore(*storePath)
	if err != nil {
		return err
	}
	defer store.Close()
	apiserver := &url.URL{Scheme: "https", Host: *apiserverName}
	transport := upstream.Transport(tun, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: apiserverPool, ServerName: *apiserverName})
	kubeletTransport := cache.KubeletTransport(kubelet, transport)
	docs := discovery.New(discovery.Config{Store: store, Tunnel: tun.State})
	c, err := cache.New(cache.Config{
		Server:           apiserver,
		Transport:        transport,
		KubeletTransport: kubeletTransport,
		KubeletName:      cache.CommonName(kubelet),
		Store:            store,
		Offline:          func() bool { return tun.DownFor() > offlineAfter },
		NonResource:      docs.Serve,
		View:             sitelocal.View{}, // no endpoints, until the node is known
	})
	if err != nil {
		return err
	}
	defer c.Close()
	node, err := nodeName(kubelet)
	restored := err == nil
	if restored {
		restoreSite(c, node)
	}

	agentCtx, stopAgent := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		runAgent(agentCtx, agentConfig{
			dir: *agentDir, apiserver: apiserver, transport: kubeletTransport, cert: kubelet,
			health: healthChecks(*kubeletHealth, ln.Addr().String(), kubelet), releases: releases,
		})
	})
	wg.Go(func() { docs.Run(agentCtx, c) })
	wg.Go(func() { watchSite(agentCtx, c, ln.Addr().String(), kubelet, restored) })
	defer wg.Wait()
	defer stopAgent()
	srv := &http.Server{Handler: withHealth(c, store, tun, kubelet), TLSConfig: servingTLS, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	srv.RegisterOnShutdown(c.EndWatches)
	return serveHTTP(ctx, ln, srv)
}

// serveHTTP serves TLS on ln until ctx ends. It returns once no handler runs any more:
// those left after requestGrace are cancelled.
func serveHTTP(ctx context.Context, ln net.Listener, srv *http.Server) error {
	requests, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	srv.BaseContext = func(net.Listener) context.Context { return requests }
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	defer time.AfterFunc(requestGrace, cancel).Stop()
	sctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*requestGrace)
	defer stop()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("requests still running: %w", err)
	}
	return nil
}
