package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/podway"
	"github.com/2youio/2k8s-edge/internal/redirect"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// redirectFlags are the flags that the hub and its redirect must have alike.
func redirectFlags(f *flag.FlagSet, c *redirect.Config) {
	portFlag(f, "kubelet-port", "port of the kubelets of all edge nodes, as in their config, and of nothing else that the control plane's hosts dial", &c.Port, edgev1.KubeletPort)
	portFlag(f, "redirect-port", "port on this host's loopback where 2k8s-hub gets the host's connections to --kubelet-port", &c.To, 10446)
}

// podOptions are the flags about pods of edge nodes that the hub and its redirect must have alike.
type podOptions struct {
	ranges *string
	podway.Config
}

func podFlags(f *flag.FlagSet) *podOptions {
	o := &podOptions{ranges: f.String("pod-ranges", os.Getenv("POD_RANGES"), "comma-separated IPv4 ranges with the podCIDRs of edge nodes: "+
		"what this host's processes, such as kube-apiserver, dial at pods there goes through 2k8s-hub; empty for not at all")}
	f.StringVar(&o.Socket, "pod-socket", "/run/2k8s-edge/pods.sock", "where 2k8s-hub gets the connections to pods of edge nodes from its redirect")
	portFlag(f, "pod-port", "port on this host's loopback for the connections to pods of edge nodes", &o.Port, 10447)
	return o
}

// check reads the ranges; there are none when it is turned off.
func (o *podOptions) check() (err error) {
	if o.Ranges, err = podway.ParseRanges(*o.ranges); err != nil {
		return fmt.Errorf("--pod-ranges: %w", err)
	}
	return nil
}

func portFlag(f *flag.FlagSet, name, usage string, p *uint16, value uint16) {
	*p = value
	f.Func(name, fmt.Sprintf("%s (default %d)", usage, value), func(s string) error {
		v, err := strconv.ParseUint(s, 10, 16)
		if *p = uint16(v); err == nil && v == 0 {
			err = errors.New("not a port")
		}
		return err
	})
}

// runRedirect keeps the ways from this host's processes to 2k8s-hub until ctx ends: for the kubelets, by
// their port, and for pods. It is a container of its own, so that 2k8s-hub, which edges talk to, needs
// no rights on the host.
func runRedirect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("2k8s-hub redirect", flag.ContinueOnError)
	var c redirect.Config
	redirectFlags(fs, &c)
	pods := podFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := errors.Join(c.Validate(), pods.check()); err != nil {
		return err
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if len(pods.Ranges) > 0 {
		wg.Go(func() { // what is wrong with it does not take the kubelets away
			tunnel.Retry(ctx, tunnel.Backoff{Min: time.Second, Max: 30 * time.Second}, func(ctx context.Context, up func()) error {
				return podway.Run(ctx, pods.Config, func() { up(); slog.Info("leading to pods of edge nodes", "ranges", pods.Ranges) })
			}, func(err error, d time.Duration) {
				slog.Error("pods of edge nodes cannot be reached from this host", "err", err, "retry_in", d)
			})
		})
	}
	return redirect.Run(ctx, c, func(ipv6 bool) { slog.Info("redirecting", "port", c.Port, "to", c.To, "ipv6", ipv6) })
}
