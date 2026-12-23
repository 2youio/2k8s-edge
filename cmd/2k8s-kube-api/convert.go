package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"time"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// fetchCommand downloads a build's binaries for a node that is converted from KubeEdge.
const fetchCommand = "fetch"

func fetch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet(fetchCommand, flag.ContinueOnError)
	var v edgev1.Versions
	fs.StringVar(&v.Kubelet, "kubelet", "", "version of the kubelet")
	fs.StringVar(&v.KubeAPI, "kube-api", "", "version of 2k8s-kube-api")
	dir := fs.String("dir", "", "directory; the files are bin/<component>-<version> in it")
	sumsFile := fs.String("sums", "", "the build's SHA-256 sums")
	releasesURL := fs.String("releases-url", agent.ReleasesURL, "https:// URL of the releases' files or a mirror")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to try")
	if err := fs.Parse(args); err != nil {
		return err
	}
	for _, name := range []string{"kubelet", "kube-api", "dir", "sums"} {
		if fs.Lookup(name).Value.String() == "" {
			return fmt.Errorf("--%s is required", name)
		}
	}
	base, err := agent.ParseReleasesURL(*releasesURL)
	if err != nil {
		return fmt.Errorf("--releases-url: %w", err)
	}
	sums, err := os.ReadFile(*sumsFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	return agent.Download(ctx, *dir, string(sums), agent.NewReleases(nil, base), v)
}

// checkReady reports whether a Node is Ready with a kubelet version that matches a pattern, and
// node.sh has made it one of that kubelet's side: a switch must not end before.
func checkReady(n *corev1.Node, pattern string) error {
	v := n.Status.NodeInfo.KubeletVersion
	switch ok, err := path.Match(pattern, v); {
	case err != nil:
		return refused("--ready-as: " + err.Error())
	case !ok:
		return fmt.Errorf("the Node still reports the kubelet %s", v)
	case nodes.IsKubeEdge(n) && nodes.IsEdge(n):
		return errors.New("the Node is still one of 2k8s-edge: node.sh kubeedge has not run")
	case !nodes.IsKubeEdge(n) && !nodes.IsEdge(n):
		return errors.New("the Node is not one of 2k8s-edge yet: node.sh 2k8s-edge has not run")
	case !nodes.IsReady(n):
		if c := nodes.Condition(n, corev1.NodeReady); c != nil {
			return fmt.Errorf("the Node is not Ready: %s", c.Message)
		}
		return fmt.Errorf("the Node is not Ready")
	}
	return nil
}

// openDirect gets a kubelet's Node on a host without 2k8s-kube-api, through a tunnel of its own
// that is open until ctx ends.
func openDirect(ctx context.Context, cfg tunnel.ClientConfig, f *apiserverFlags, kubelet certLoader) (nodeGetter, error) {
	tun := tunnel.NewClient(cfg)
	server, base, err := f.transport(tun)
	if err != nil {
		return nil, err
	}
	go tun.Run(ctx)
	tr := cache.KubeletTransport(kubelet, base)
	return func(ctx context.Context, cert *tls.Certificate) (*corev1.Node, error) {
		return getNode(ctx, server.String(), "the tunnel", tr, cert)
	}, nil
}
