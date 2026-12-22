package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"net"

	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

// kubeletFlags are the ways from the core to the kubelets.
type kubeletFlags struct {
	redirect               redirect.Config
	proxyListen, proxyUser *string
}

func addKubeletFlags(f *flag.FlagSet) *kubeletFlags {
	o := &kubeletFlags{
		proxyListen: f.String("kubelet-proxy-listen", "", "listener of the HTTPS proxy through which metrics-server reaches kubelets by node name, with the tunnel's certificate; none when empty"),
		proxyUser:   f.String("kubelet-proxy-user", "", "common name of the one client certificate, signed by --client-ca, that --kubelet-proxy-listen lets in"),
	}
	redirectFlags(f, &o.redirect)
	return o
}

func (f *kubeletFlags) validate() error {
	if (*f.proxyListen == "") != (*f.proxyUser == "") {
		return errors.New("--kubelet-proxy-listen and --kubelet-proxy-user go together")
	}
	return f.redirect.Validate()
}

// serve starts the listeners; they stop with h.
func (f *kubeletFlags) serve(h *hub.Hub, nodes *hub.NodeWatch, serving *tls.Config, errc chan<- error) error {
	lns, err := redirect.Listen(f.redirect.To)
	if err != nil {
		return err
	}
	go func() { errc <- h.ServeRedirected(lns, nodes, f.redirect.Port, redirect.OriginalDst) }()
	if *f.proxyListen != "" {
		ln, err := net.Listen("tcp", *f.proxyListen)
		if err != nil {
			return err
		}
		go func() { errc <- h.ServeKubeletProxy(ln, serving, nodes, *f.proxyUser) }()
	}
	return nil
}
