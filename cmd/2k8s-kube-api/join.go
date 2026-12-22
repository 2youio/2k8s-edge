package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/atomicfile"
	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/kubeapi/serving"
	"github.com/2youio/2k8s-edge/internal/kubeapi/upstream"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// checkCommand opens the tunnel once: the node's join script runs it before it starts anything.
const checkCommand = "check"

const hubCAPeriod = 12 * time.Hour

// tunnelFlags are what the tunnel is dialled with.
type tunnelFlags struct {
	hubURL, hubCA, cert, key, tokenFile string
}

func addTunnelFlags(fs *flag.FlagSet) *tunnelFlags {
	f := &tunnelFlags{}
	fs.StringVar(&f.hubURL, "hub-url", "", "tunnel URL, wss://<hub or load balancer>:<port>"+tunnel.Path)
	fs.StringVar(&f.hubCA, "hub-ca", defaultHubCA, "CA of the hub's serving certificate; kept up to date")
	fs.StringVar(&f.cert, "cert", kubeletCert, "the kubelet's client certificate; need not exist yet")
	fs.StringVar(&f.key, "key", kubeletCert, "the kubelet's client key")
	fs.StringVar(&f.tokenFile, "bootstrap-token-file", "", "bootstrap token, used while there is no valid --cert")
	return f
}

// kubelet loads the kubelet's certificate.
func (f *tunnelFlags) kubelet() certLoader { return tunnel.KeyPairLoader(f.cert, f.key) }

// config returns how to dial the tunnel.
func (f *tunnelFlags) config() (tunnel.ClientConfig, error) {
	if f.hubURL == "" {
		return tunnel.ClientConfig{}, errors.New("--hub-url is required")
	}
	nodeCert := upstream.UsableCert(f.kubelet())
	tlsConfig, err := upstream.TunnelTLS(f.hubCA, nodeCert)
	if err != nil {
		return tunnel.ClientConfig{}, err
	}
	cfg := tunnel.ClientConfig{Dial: tunnel.DialOptions{URL: f.hubURL, TLSConfig: tlsConfig, Proxy: http.ProxyFromEnvironment}}
	if f.tokenFile != "" {
		cfg.Token = upstream.BootstrapToken(f.tokenFile, nodeCert)
	}
	return cfg, nil
}

// apiserverFlags are how the apiserver is known at the end of the tunnel.
type apiserverFlags struct{ caFile, name string }

func addAPIServerFlags(fs *flag.FlagSet) *apiserverFlags {
	f := &apiserverFlags{}
	fs.StringVar(&f.caFile, "apiserver-ca", defaultAPIServerCA, "CA of the apiserver's serving certificate")
	fs.StringVar(&f.name, "apiserver-name", "kubernetes.default.svc", "a name in the apiserver's serving certificate")
	return f
}

// transport returns the apiserver's URL, and a transport to it that has no identity yet.
func (f *apiserverFlags) transport(tun *tunnel.Client) (*url.URL, *http.Transport, error) {
	pool, err := certutil.NewPool(f.caFile)
	if err != nil {
		return nil, nil, err
	}
	return &url.URL{Scheme: "https", Host: f.name},
		upstream.Transport(tun, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: f.name}), nil
}

func check(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet(checkCommand, flag.ContinueOnError)
	tf := addTunnelFlags(fs)
	timeout := fs.Duration("timeout", time.Minute, "how long to try")
	waitNode := fs.Bool("wait-for-node", false, "only wait until the kubelet has a certificate, and its Node is there through --listen")
	listen := fs.String("listen", defaultListen, "the local listener of 2k8s-kube-api")
	pkiDir := fs.String("pki-dir", defaultPKIDir, "directory of "+serving.LocalCAFile)
	readyAs := fs.String("ready-as", "", "with --wait-for-node, wait until the Node is Ready with a kubelet version that matches this pattern")
	direct := fs.Bool("direct", false, "with --wait-for-node, get the Node through a tunnel of this command, not through --listen")
	af := addAPIServerFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*waitNode && (*readyAs != "" || *direct) {
		return errors.New("--ready-as and --direct need --wait-for-node")
	}
	cfg, err := tf.config()
	if err != nil {
		return err
	}
	usable := upstream.UsableCert(tf.kubelet())
	try := func(ctx context.Context) error {
		cert, _ := usable()
		conn, withToken, err := cfg.Connect(ctx)
		switch {
		case err == nil:
			return conn.Close()
		case !errors.Is(err, tunnel.ErrUnauthorized):
			return fmt.Errorf("the hub cannot be reached: %w", err)
		case withToken:
			return refused("the hub refuses the bootstrap token: it has expired, or is not one for edge nodes")
		case cert != nil:
			return refused("the hub refuses the kubelet's certificate: if the Node was deleted, reset this host first")
		default:
			return refused("the hub refuses the node: it has no certificate and no bootstrap token")
		}
	}
	if *waitNode {
		get := localNode(*listen, filepath.Join(*pkiDir, serving.LocalCAFile))
		if *direct {
			tunnelCtx, stop := context.WithCancel(ctx)
			defer stop()
			if get, err = openDirect(tunnelCtx, cfg, af, tf.kubelet()); err != nil {
				return err
			}
		}
		try = func(ctx context.Context) error {
			cert, err := usable()
			if err != nil {
				return err
			}
			if cert == nil {
				return errors.New("the kubelet has no certificate")
			}
			n, err := get(ctx, cert)
			if err != nil || *readyAs == "" {
				return err
			}
			return checkReady(n, *readyAs)
		}
	}
	var last error
	err = wait.PollUntilContextTimeout(ctx, time.Second, *timeout, true, func(ctx context.Context) (bool, error) {
		err := try(ctx)
		if _, ok := errors.AsType[refused](err); ok || err == nil {
			return err == nil, err
		}
		if last == nil || ctx.Err() == nil { // that the time is up says nothing
			last = err
		}
		return false, nil
	})
	if wait.Interrupted(err) && last != nil {
		return last
	}
	return err
}

// nodeGetter gets the kubelet's own Node with its certificate. A certificate alone does not make
// a node: without its Node the hub soon refuses it.
type nodeGetter func(context.Context, *tls.Certificate) (*corev1.Node, error)

// localNode gets the Node as the kubelet does.
func localNode(listen, caFile string) nodeGetter {
	return func(ctx context.Context, cert *tls.Certificate) (*corev1.Node, error) {
		pool, err := certutil.NewPool(caFile)
		if err != nil {
			return nil, err
		}
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{*cert}}}
		defer tr.CloseIdleConnections()
		return getNode(ctx, "https://"+listen, "2k8s-kube-api", tr, cert)
	}
}

// getNode gets the Node of a kubelet's certificate, through what via names.
func getNode(ctx context.Context, host, via string, tr http.RoundTripper, cert *tls.Certificate) (*corev1.Node, error) {
	name, _ := edgev1.NodeOfUser(cert.Leaf.Subject.CommonName)
	// No rate limit: near the deadline its own error would hide the last answer.
	client, err := kubernetes.NewForConfig(&rest.Config{Host: host, Transport: tr, Timeout: 10 * time.Second, QPS: -1})
	if err != nil {
		return nil, err
	}
	n, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("the Node through %s: %w", via, err)
	}
	return n, nil
}

// refused is an answer that trying again does not change.
type refused string

func (r refused) Error() string { return string(r) }

// refreshHubCA keeps file, the CA of the hubs, as the cluster publishes it. This process goes
// on with what it read at its start: a renewed CA has the same key, and years of overlap.
func refreshHubCA(ctx context.Context, client kubernetes.Interface, file string) {
	tunnel.Retry(ctx, tunnel.Backoff{Min: time.Minute, Max: time.Hour}, func(ctx context.Context, up func()) error {
		for {
			if err := updateHubCA(ctx, client, file); err != nil {
				return err
			}
			up()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait.Jitter(hubCAPeriod, 0.2)):
			}
		}
	}, func(err error, d time.Duration) { slog.Warn("CA of the hubs not refreshed", "err", err, "retry_in", d) })
}

func updateHubCA(ctx context.Context, client kubernetes.Interface, file string) error {
	ctx, cancel := context.WithTimeout(ctx, agentRequestTimeout)
	defer cancel()
	b, err := castore.Published(ctx, client, edgev1.Namespace, castore.HubCA)
	if err != nil {
		return err
	}
	if have, err := os.ReadFile(file); err == nil && bytes.Equal(have, b) {
		return nil
	}
	return atomicfile.Write(file, b, 0o644)
}
