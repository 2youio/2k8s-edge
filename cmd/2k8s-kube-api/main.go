// Command 2k8s-kube-api is the edge's API proxy; in pass-through mode (S1) it
// forwards 127.0.0.1:10550 to the kube-apiserver through the hub tunnel.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/2youio/2k8s-edge/internal/kubeapi/passthrough"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

const kubeletCert = "/var/lib/kubelet/pki/kubelet-client-current.pem"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("2k8s-kube-api", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("2k8s-kube-api", flag.ContinueOnError)
	var (
		hubURL    = fs.String("hub-url", "", "tunnel URL, wss://<nlb>:<port>"+tunnel.Path)
		hubCA     = fs.String("hub-ca", "/etc/2k8s-kube-api/hub-ca.crt", "CA of the hub's serving certificate")
		cert      = fs.String("cert", kubeletCert, "node client certificate")
		key       = fs.String("key", kubeletCert, "node client key")
		tokenFile = fs.String("bootstrap-token-file", "", "bootstrap token, used while --cert does not exist")
		listen    = fs.String("listen", passthrough.DefaultListen, "local listener")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *hubURL == "" {
		return errors.New("--hub-url is required")
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)

	tlsCfg, err := passthrough.TunnelTLS(*hubCA, *cert, *key)
	if err != nil {
		return err
	}
	cfg := tunnel.ClientConfig{
		Dial:   tunnel.DialOptions{URL: *hubURL, TLSConfig: tlsCfg, Proxy: http.ProxyFromEnvironment},
		Logger: log,
	}
	if *tokenFile != "" {
		cfg.Token = passthrough.BootstrapToken(*tokenFile, *cert)
	}
	tc := tunnel.NewClient(cfg)

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	go func() { _ = tc.Run(ctx) }()
	err = passthrough.Serve(ctx, ln, &passthrough.Upstream{Tunnel: tc}, log)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
