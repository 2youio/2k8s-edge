// Command 2k8s-hub terminates edge tunnels on a core node and, on one of them, runs the
// controllers of Sites, podCIDRs, certificates and pod autonomy.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"log/slog"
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
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/apiservers"
	"github.com/2youio/2k8s-edge/internal/clustercheck"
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
	args, cmd := os.Args[1:], run
	if len(args) > 0 && args[0] == "redirect" {
		args, cmd = args[1:], runRedirect
	}
	if err := cmd(ctx, args); err != nil {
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
		clientCA    = fs.String("client-ca", "", "CA of the nodes' client certificates; when empty, those that kube-apiserver publishes in kube-system/extension-apiserver-authentication")
		peerListen  = fs.String("peer-listen", ":10444", "peer listener")
		peerPort    = fs.Int("peer-port", 10444, "peers' listener port")
		namespace   = fs.String("namespace", edgev1.Namespace, "namespace of the peer Service, the CAs and the controllers' Lease; edges look for the hubs' CA in "+edgev1.Namespace+" only")
		peerService = fs.String("peer-service", "edge-hub-peers", "headless Service of the hubs")
		apiserver   = fs.String("apiserver", "", "address, host:port, of the kube-apiserver for edge streams; when empty, those in the EndpointSlice default/kubernetes, this host's own first")
		health      = fs.String("health-listen", ":10445", "readiness and metrics listener")
		kubeconfig  = fs.String("kubeconfig", "", "kubeconfig; in-cluster config when empty")
		drain       = fs.Duration("drain", 60*time.Second, "spread of tunnel closes on stop, and the time open streams have to end")
		debounce    = fs.Duration("debounce", 30*time.Second, "time a tunnel state must hold before EdgeConnected is written")
		settle      = fs.Duration("controllers-delay", 45*time.Second, "time for the edges to be back before this hub may lead the controllers")
		lease       = fs.Duration("leader-elect-lease-duration", 15*time.Second, "time after which the controllers of a dead leader move to another hub")
		kubelets    = addKubeletFlags(fs)

		defaultRange netip.Prefix
		noPodCIDRs   bool
	)
	certs := certFlags(fs)
	pods := podFlags(fs)
	fs.Func("default-pod-cidr", "IPv4 range of the podCIDRs of edge nodes without a Site's range; they get none when empty", func(s string) (err error) {
		if s != "" {
			defaultRange, err = podcidr.ParseRange(s)
		}
		return err
	})
	fs.Func("pod-cidrs", "who gives edge nodes podCIDRs: hub, or none if their CNI needs none, as Calico's IPAM; then the ranges of Sites are not used (default hub)", func(s string) error {
		if s != "hub" && s != "none" {
			return errors.New("neither hub nor none")
		}
		noPodCIDRs = s == "none"
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("--name or NODE_NAME is required")
	}
	if noPodCIDRs && defaultRange.IsValid() {
		return errors.New("--pod-cidrs=none and --default-pod-cidr exclude each other")
	}
	if *lease < time.Second { // a Lease holds whole seconds
		return errors.New("--leader-elect-lease-duration must be 1s or more")
	}
	if err := kubelets.validate(); err != nil {
		return err
	}
	if err := errors.Join(certs.check(), pods.check()); err != nil {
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
	hubCerts := certs.hub(client, *namespace)
	nodeCAs, err := clientCAs(ctx, client, *clientCA)
	if err != nil {
		return err
	}
	tunnelTLS := tunnel.ServerTLS(hubCerts.Tunnel, nodeCAs)

	reg := prometheus.NewRegistry() // the Go and process metrics are in controller-runtime's
	// These go on through the drain.
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	apiserverAt := apiservers.Fixed(*apiserver)
	if *apiserver == "" {
		apiserverAt = apiservers.Watch(watchCtx, client)
	}
	nodes := hub.WatchNodes(watchCtx, client, *name)
	h := hub.New(hub.Config{
		Name:          *name,
		Auth:          &hub.Authenticator{Client: authClient},
		DialAPIServer: apiserverAt.Dial,
		DialPeer:      hubCerts.DialPeer,
		Nodes:         nodes,
		Conditions:    &hub.ConditionWriter{Client: client, Debounce: *debounce},
		Registerer:    reg,
		Logger:        log,
	})
	defer h.Close()
	go hubCerts.Run(watchCtx, log)

	errc := make(chan error, 6)

	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !h.Ready() || !hubCerts.Ready() || !nodes.Synced() || !apiserverAt.Synced() {
			http.Error(w, "stopping, or without a certificate, the Nodes or the apiserver's address yet", http.StatusServiceUnavailable)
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

	pln, err := tls.Listen("tcp", *peerListen, hubCerts.PeerServer())
	if err != nil {
		return err
	}
	go func() { errc <- h.ServePeers(pln) }()
	go func() { errc <- hub.WatchPeers(watchCtx, client, *namespace, *peerService, *peerPort, h.SetPeers) }()

	if err := kubelets.serve(h, nodes, tunnelTLS, errc); err != nil {
		return err
	}

	if len(pods.Ranges) > 0 {
		go h.AskForPods(watchCtx, nodes, pods.Config)
	}

	if pod := os.Getenv("POD_NAME"); pod != "" { // its checks of the cluster report on it
		var roots *x509.CertPool // in a pod the CA in kube-root-ca.crt
		if c, err := rest.TLSConfigFor(rc); err != nil {
			return err
		} else if c != nil {
			roots = c.RootCAs
		}
		checks := &clustercheck.Reporter{Client: client, Namespace: *namespace, Pod: pod, Registerer: reg, Logger: log,
			Checks: []clustercheck.Check{clustercheck.Redirect(kubelets.redirect.Port), clustercheck.Pods(pods.Config), clustercheck.Signer(client), clustercheck.PodSigner(client, *certs.podSigner, roots), clustercheck.Authorized(client)}}
		go checks.Run(watchCtx)
	}

	// They stop as soon as this hub does, for another to lead during the drain.
	leadCtx, stopLeading := context.WithCancel(ctx)
	var controllers sync.WaitGroup
	defer controllers.Wait()
	defer stopLeading()
	controllers.Go(func() {
		leader.Run(leadCtx, leader.Config{REST: rc, Namespace: *namespace, Tunnels: h,
			CANamespaces: certs.caNamespaces, PodSigner: *certs.podSigner, APIServer: func(ctx context.Context) (*x509.Certificate, error) { return apiserverCert(ctx, apiserverAt.Dial) },
			DefaultRange: defaultRange, NoPodCIDRs: noPodCIDRs, KubeletPort: int(kubelets.redirect.Port), Settle: *settle, LeaseDuration: *lease, Logger: log})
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
