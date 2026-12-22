// Command 2k8s-kube-api is the edge's caching API proxy on 127.0.0.1:10550, which reaches
// the kube-apiserver through the hub tunnel, and the node's agent.
package main

import (
	"context"
	"crypto/tls"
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

	"k8s.io/client-go/kubernetes"
	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/kubeapi/discovery"
	"github.com/2youio/2k8s-edge/internal/kubeapi/serving"
	"github.com/2youio/2k8s-edge/internal/kubeapi/sitelocal"
	"github.com/2youio/2k8s-edge/internal/kubeapi/upstream"
	"github.com/2youio/2k8s-edge/internal/logs"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

const (
	kubeletCert = "/var/lib/kubelet/pki/kubelet-client-current.pem"

	// deploy/node/join.sh writes these files.
	defaultHubCA       = "/etc/2k8s-kube-api/hub-ca.crt"
	defaultClientCA    = "/etc/2k8s-kube-api/client-ca.crt"
	defaultAPIServerCA = "/etc/2k8s-kube-api/cluster-ca.crt"
	defaultPKIDir      = "/var/lib/2k8s-kube-api/pki"
	defaultListen      = "127.0.0.1:10550"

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
	if len(args) > 0 {
		switch args[0] {
		case agent.RollbackCommand:
			return rollback(ctx, args[1:])
		case checkCommand:
			return check(ctx, args[1:])
		case "version":
			fmt.Println(version)
			return nil
		}
	}
	return serve(ctx, args)
}

// serve runs the proxy and the agent until ctx ends.
func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("2k8s-kube-api", flag.ContinueOnError)
	tf := addTunnelFlags(fs)
	var (
		listen        = fs.String("listen", defaultListen, "local listener")
		pkiDir        = fs.String("pki-dir", defaultPKIDir, "directory of the local listener's certificates, and of "+serving.LocalCAFile+", which the kubelet trusts")
		clientCA      = fs.String("client-ca", defaultClientCA, "CA that signs the cluster's client certificates, the kubelet's too")
		apiserverCA   = fs.String("apiserver-ca", defaultAPIServerCA, "CA of the apiserver's serving certificate")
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
	releases, err := agent.ParseReleasesURL(*releasesURL)
	if err != nil {
		return fmt.Errorf("--releases-url: %w", err)
	}
	kubelet := tf.kubelet()
	tunnelConfig, err := tf.config()
	if err != nil {
		return err
	}
	apiserverPool, err := certutil.NewPool(*apiserverCA)
	if err != nil {
		return err
	}
	// TLS is the apiserver's with the kubelet; only bytes are copied here.
	tunnelConfig.Handlers = map[string]tunnel.StreamHandler{tunnel.TargetKubelet: tunnel.ToLocal(*kubeletAddr)}
	tun := tunnel.NewClient(tunnelConfig)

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

	nodeClient, err := kubernetes.NewForConfig(nodeConfig(apiserver, kubeletTransport))
	if err != nil {
		return err
	}
	certs, err := serving.New(*pkiDir, nodeClient)
	if err != nil {
		return err
	}
	clientCAs, err := certutil.NewPool(*clientCA)
	if err != nil {
		return err
	}
	// Whoever can connect finds local-ca.crt written.
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	agentCtx, stopAgent := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		node, err := awaitNode(agentCtx, "node agent", kubelet)
		if err != nil {
			return // agentCtx ended
		}
		wg.Go(func() { certs.Run(agentCtx, node) })
		wg.Go(func() { refreshHubCA(agentCtx, nodeClient, tf.hubCA) })
		runAgent(agentCtx, agentConfig{
			dir: *agentDir, apiserver: apiserver, transport: kubeletTransport, watcher: nodeClient, node: node,
			health: healthChecks(*kubeletHealth, ln.Addr().String(), kubelet), releases: releases,
		})
	})
	wg.Go(func() { docs.Run(agentCtx, c) })
	wg.Go(func() { watchSite(agentCtx, c, ln.Addr().String(), kubelet, restored) })
	defer wg.Wait()
	defer stopAgent()
	srv := &http.Server{Handler: withHealth(c, store, tun, kubelet), TLSConfig: tunnel.ServerTLS(certs.Get, clientCAs), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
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
