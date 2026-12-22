package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"strconv"

	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

// virtualFlags are the flags that the hub and its redirect must have alike.
func virtualFlags(f *flag.FlagSet, c *redirect.Config) {
	f.Func("virtual-node-cidr", "IPv4 range, used nowhere else, of addresses by which the control plane's hosts reach the kubelets of edge nodes, for an apiserver without egress selector; none when empty", func(s string) (err error) {
		if s != "" {
			c.Range, err = redirect.ParseRange(s)
		}
		return err
	})
	c.Port, c.To = hub.KubeletPort, 10446
	f.Func("virtual-port", "port on 127.0.0.1 where 2k8s-hub gets the connections to --virtual-node-cidr (default 10446)", func(s string) error {
		p, err := strconv.ParseUint(s, 10, 16)
		if c.To = uint16(p); err == nil && p == 0 {
			err = errors.New("not a port")
		}
		return err
	})
}

// runRedirect keeps the redirect of --virtual-node-cidr on this host until ctx ends. It is a
// container of its own, so that 2k8s-hub, which edges talk to, needs no rights on the host.
func runRedirect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("2k8s-hub redirect", flag.ContinueOnError)
	var c redirect.Config
	virtualFlags(fs, &c)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !c.Range.IsValid() {
		return errors.New("--virtual-node-cidr is required")
	}
	return redirect.Run(ctx, c, func() {
		slog.Info("redirecting", "range", c.Range, "port", c.Port, "to", c.To)
	})
}
