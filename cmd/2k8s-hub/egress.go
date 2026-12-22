package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"io/fs"
	"net"
	"os"

	"k8s.io/client-go/kubernetes"

	"github.com/2youio/2k8s-edge/internal/hub"
)

// egressFlags are the ways from the core to the kubelets.
type egressFlags struct {
	socket, proxyListen, proxyUser *string
}

func addEgressFlags(f *flag.FlagSet) *egressFlags {
	return &egressFlags{
		socket:      f.String("egress-socket", "", "Unix socket for kube-apiserver's egress selector; none when empty. The directory must let in only the apiserver"),
		proxyListen: f.String("kubelet-proxy-listen", "", "listener of the HTTPS proxy through which metrics-server reaches kubelets by node name, with --tls-cert; none when empty"),
		proxyUser:   f.String("kubelet-proxy-user", "", "common name of the one client certificate, signed by --client-ca, that --kubelet-proxy-listen lets in"),
	}
}

func (f *egressFlags) validate() error {
	if (*f.proxyListen == "") != (*f.proxyUser == "") {
		return errors.New("--kubelet-proxy-listen and --kubelet-proxy-user go together")
	}
	return nil
}

// serve starts the listeners asked for; they stop with h. The Nodes are watched until ctx ends.
func (f *egressFlags) serve(ctx context.Context, h *hub.Hub, client kubernetes.Interface, serving *tls.Config, errc chan<- error) error {
	if *f.socket == "" && *f.proxyListen == "" {
		return nil
	}
	nodes := hub.WatchNodes(ctx, client)
	if *f.socket != "" {
		ln, err := listenUnix(*f.socket)
		if err != nil {
			return err
		}
		go func() { errc <- h.ServeEgress(ln, nodes) }()
	}
	if *f.proxyListen != "" {
		ln, err := net.Listen("tcp", *f.proxyListen)
		if err != nil {
			return err
		}
		go func() { errc <- h.ServeKubeletProxy(ln, serving, nodes, *f.proxyUser) }()
	}
	return nil
}

// listenUnix listens on path for this user and root, in place of the socket of an earlier hub.
func listenUnix(path string) (net.Listener, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode().Type() == fs.ModeSocket {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false) // it could be the next hub's by then
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}
