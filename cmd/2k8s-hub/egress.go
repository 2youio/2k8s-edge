package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"

	"k8s.io/client-go/rest"

	"github.com/2youio/2k8s-edge/internal/clustercheck"
	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

// egressFlags are the ways from the core to the kubelets.
type egressFlags struct {
	socket, proxyListen, proxyUser *string

	virtual redirect.Config
}

func addEgressFlags(f *flag.FlagSet) *egressFlags {
	o := &egressFlags{
		socket:      f.String("egress-socket", "", "Unix socket for kube-apiserver's egress selector; none when empty. The directory must let in only the apiserver"),
		proxyListen: f.String("kubelet-proxy-listen", "", "listener of the HTTPS proxy through which metrics-server reaches kubelets by node name, with the tunnel's certificate; none when empty"),
		proxyUser:   f.String("kubelet-proxy-user", "", "common name of the one client certificate, signed by --client-ca, that --kubelet-proxy-listen lets in"),
	}
	virtualFlags(f, &o.virtual)
	return o
}

func (f *egressFlags) validate() error {
	if (*f.proxyListen == "") != (*f.proxyUser == "") {
		return errors.New("--kubelet-proxy-listen and --kubelet-proxy-user go together")
	}
	if f.virtual.Range.IsValid() && *f.socket != "" {
		return errors.New("--egress-socket and --virtual-node-cidr are two ways to the same: set one")
	}
	return nil
}

// check looks whether what the apiserver, at an address, sends to the kubelets arrives at this hub.
func (f *egressFlags) check(h *hub.Hub, rc *rest.Config, apiserver, namespace, pod string) (clustercheck.Check, error) {
	switch {
	case f.virtual.Range.IsValid():
		return clustercheck.Redirect(f.virtual.Range, f.virtual.Port), nil
	case *f.socket != "":
		local, err := localClient(rc, apiserver)
		return clustercheck.Egress(local, namespace, pod, h.OwnKubeletDialled), err
	}
	return clustercheck.NoKubeletAccess(), nil
}

// serve starts the listeners asked for; they stop with h.
func (f *egressFlags) serve(h *hub.Hub, nodes *hub.NodeWatch, serving *tls.Config, errc chan<- error) error {
	if f.virtual.Range.IsValid() {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", f.virtual.To))
		if err != nil {
			return err
		}
		go func() { errc <- h.ServeVirtual(ln, nodes, redirect.OriginalDst) }()
	}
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
