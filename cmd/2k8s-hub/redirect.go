package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strconv"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

// redirectFlags are the flags that the hub and its redirect must have alike.
func redirectFlags(f *flag.FlagSet, c *redirect.Config) {
	c.Port, c.To = edgev1.KubeletPort, 10446
	port := func(name, usage string, p *uint16) {
		f.Func(name, fmt.Sprintf("%s (default %d)", usage, *p), func(s string) error {
			v, err := strconv.ParseUint(s, 10, 16)
			if *p = uint16(v); err == nil && v == 0 {
				err = errors.New("not a port")
			}
			return err
		})
	}
	port("kubelet-port", "port of the kubelets of all edge nodes, as in their config, and of nothing else that the control plane's hosts dial", &c.Port)
	port("redirect-port", "port on this host's loopback where 2k8s-hub gets the host's connections to --kubelet-port", &c.To)
}

// runRedirect keeps the redirect of --kubelet-port on this host until ctx ends. It is a container
// of its own, so that 2k8s-hub, which edges talk to, needs no rights on the host.
func runRedirect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("2k8s-hub redirect", flag.ContinueOnError)
	var c redirect.Config
	redirectFlags(fs, &c)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	return redirect.Run(ctx, c, func(ipv6 bool) { slog.Info("redirecting", "port", c.Port, "to", c.To, "ipv6", ipv6) })
}
