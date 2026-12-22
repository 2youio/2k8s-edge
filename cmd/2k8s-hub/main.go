// Command 2k8s-hub terminates edge tunnels on a core node and, on one of them, runs the
// controllers of Sites, podCIDRs, pod autonomy and edge node upgrades.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/2youio/2k8s-edge/internal/controller/leader"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/logs"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

func main() {
	logs.Setup()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("2k8s-hub", "err", err)
		os.Exit(1)
	}
}

// run serves until ctx ends, then drains the tunnels.
func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("2k8s-hub", flag.ContinueOnError)
	var (
		name        = fs.String("name", os.Getenv("NODE_NAME"), "this hub's name: its core node's name")
		listen      = fs.String("listen", ":10443", "tunnel listener")
		tlsCert     = fs.String("tls-cert", "/etc/2k8s-hub/tls/tls.crt", "tunnel serving certificate")
		tlsKey      = fs.String("tls-key", "/etc/2k8s-hub/tls/tls.key", "tunnel serving key")
		clientCA    = fs.String("client-ca", "/etc/2k8s-hub/cluster-ca.crt", "cluster CA for node client certificates")
		peerListen  = fs.String("peer-listen", ":10444", "peer listener")
		peerPort    = fs.Int("peer-port", 10444, "peers' listener port")
		peerCert    = fs.String("peer-cert", "/etc/2k8s-hub/peer/tls.crt", "peer certificate")
		peerKey     = fs.String("peer-key", "/etc/2k8s-hub/peer/tls.key", "peer key")
		peerCA      = fs.String("peer-ca", "/etc/2k8s-hub/peer/ca.crt", "hub CA for peers")
		namespace   = fs.String("namespace", "2k8s-edge", "namespace of the peer Service and the controllers' Lease")
		peerService = fs.String("peer-service", "2k8s-hub-peers", "headless Service of the hubs")
		apiserver   = fs.String("apiserver", "127.0.0.1:16443", "kube-apiserver address for edge streams")
		health      = fs.String("health-listen", ":10445", "readiness and metrics listener")
		kubeconfig  = fs.String("kubeconfig", "", "kubeconfig; in-cluster config when empty")
		drain       = fs.Duration("drain", 60*time.Second, "spread of tunnel closes on stop, and the time open streams have to end")
		debounce    = fs.Duration("debounce", 30*time.Second, "time a tunnel state must hold before EdgeConnected is written")
		settle      = fs.Duration("controllers-delay", 45*time.Second, "time for the edges to be back before this hub may lead the controllers")
		lease       = fs.Duration("leader-elect-lease-duration", 15*time.Second, "time after which the controllers of a dead leader move to another hub")
		egress      = addEgressFlags(fs)

		defaultRange netip.Prefix
	)
	fs.Func("default-pod-cidr", "IPv4 range of the podCIDRs of edge nodes without a Site's range; they get none when empty", func(s string) (err error) {
		if s != "" {
			defaultRange, err = podcidr.ParseRange(s)
		}
		return err
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("--name or NODE_NAME is required")
	}
	if *lease < time.Second { // a Lease holds whole seconds
		return errors.New("--leader-elect-lease-duration must be 1s or more")
	}
	if err := egress.validate(); err != nil {
		return err
	}
	log := slog.With("hub", *name)

	rc, err := clientcmd.BuildConfigFromFlags("", *kubeconfig)
	if err != nil {
		return err
	}
	rc.QPS, rc.Burst = 50, 100 // each reconnect of an edge costs a Node read
	rc.ContentType = runtime.ContentTypeProtobuf
	client, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}
	// Its own rate limit: joins must not wait behind the Node reads.
	authClient, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}
	tunnelCert := tunnel.KeyPairLoader(*tlsCert, *tlsKey)
	if _, err := tunnelCert(); err != nil {
		return err
	}
	tunnelTLS, err := tunnel.ServerTLS(tunnelCert, *clientCA)
	if err != nil {
		return err
	}
	peerServerTLS, peerClientTLS, err := hub.PeerTLS(*peerCert, *peerKey, *peerCA)
	if err != nil {
		return err
	}

	reg := prometheus.NewRegistry() // the Go and process metrics are in controller-runtime's
	var d net.Dialer
	peerDialer := &tls.Dialer{Config: peerClientTLS}
	// These go on through the drain.
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	nodes := hub.WatchNodes(watchCtx, client)
	h := hub.New(hub.Config{
		Name:          *name,
		Auth:          &hub.Authenticator{Client: authClient},
		DialAPIServer: func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, "tcp", *apiserver) },
		DialPeer: func(ctx context.Context, addr string) (net.Conn, error) {
			return peerDialer.DialContext(ctx, "tcp", addr)
		},
		Nodes:      nodes,
		Conditions: &hub.ConditionWriter{Client: client, Debounce: *debounce},
		Registerer: reg,
		Logger:     log,
	})
	defer h.Close()

	errc := make(chan error, 6)

	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !h.Ready() || !nodes.Synced() {
			http.Error(w, "stopping, or without the Nodes yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.Handle("/metrics", promhttp.HandlerFor(prometheus.Gatherers{reg, ctrlmetrics.Registry}, promhttp.HandlerOpts{}))
	healthSrv := &http.Server{Addr: *health, Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() { errc <- healthSrv.ListenAndServe() }()

	var http1 http.Protocols // HTTP/2 cannot upgrade to a WebSocket
	http1.SetHTTP1(true)
	tunnelSrv := &http.Server{Protocols: &http1, Addr: *listen, Handler: h, TLSConfig: tunnelTLS,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 10 * time.Second} // idle: refused, not upgraded
	go func() { errc <- tunnelSrv.ListenAndServeTLS("", "") }()

	pln, err := tls.Listen("tcp", *peerListen, peerServerTLS)
	if err != nil {
		return err
	}
	go func() { errc <- h.ServePeers(pln) }()
	go func() { errc <- hub.WatchPeers(watchCtx, client, *namespace, *peerService, *peerPort, h.SetPeers) }()

	if err := egress.serve(h, nodes, tunnelTLS, errc); err != nil {
		return err
	}

	// They stop as soon as this hub does, for another to lead during the drain.
	leadCtx, stopLeading := context.WithCancel(ctx)
	var controllers sync.WaitGroup
	defer controllers.Wait()
	defer stopLeading()
	controllers.Go(func() {
		leader.Run(leadCtx, leader.Config{REST: rc, Namespace: *namespace, Tunnels: h,
			DefaultRange: defaultRange, Settle: *settle, LeaseDuration: *lease, Logger: log})
	})

	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	log.Info("stopping")
	dctx, cancel := context.WithTimeout(context.Background(), *drain+5*time.Second)
	defer cancel()
	h.Drain(dctx, *drain)
	_ = tunnelSrv.Shutdown(dctx)
	_ = healthSrv.Shutdown(dctx)
	return nil
}
