package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/deploy/node"
	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

const (
	// agentRequestTimeout ends the agent's reads and writes when the tunnel is gone.
	agentRequestTimeout = 30 * time.Second
	certPoll            = 5 * time.Second
)

type certLoader = func() (*tls.Certificate, error)

func agentDirFlag(fs *flag.FlagSet) *string {
	return fs.String(agent.DirFlag, "/opt/2k8s-edge", "directory of the installed versions and the agent's state")
}

type agentConfig struct {
	dir       string
	apiserver *url.URL
	transport http.RoundTripper    // to the apiserver, as the node
	watcher   kubernetes.Interface // the same
	node      string
	health    agent.Health
	releases  *url.URL
	try       func(context.Context, agent.Settings) error
	cas       agent.CAFiles
}

// newAgent returns an Agent without what only a running one needs.
func newAgent(dir string) *agent.Agent {
	return &agent.Agent{Version: version, Dir: dir, Files: node.Files, UnitsDir: agent.UnitsDir, Switching: agent.SwitchDir, Runtime: agent.HostContainerd{},
		Systemd: agent.Systemctl{}, Clock: clock.RealClock{},
		HealthTimeout: agent.DefaultHealthTimeout, HealthPoll: agent.DefaultHealthPoll,
		FetchTimeout: agent.DefaultFetchTimeout, Interval: agent.DefaultInterval}
}

// rollback puts the previous 2k8s-kube-api back if the new one is still not healthy.
func rollback(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet(agent.RollbackCommand, flag.ContinueOnError)
	dir := agentDirFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return newAgent(*dir).RollbackSelf(ctx)
}

// nodeConfig is a client config with the node's own identity, which transport gives.
func nodeConfig(apiserver *url.URL, transport http.RoundTripper) *rest.Config {
	rc := &rest.Config{Host: apiserver.String(), Transport: transport, UserAgent: "2k8s-kube-api-agent"}
	rc.ContentType = runtime.ContentTypeProtobuf
	return rc
}

// runAgent runs the node agent until ctx ends.
func runAgent(ctx context.Context, cfg agentConfig) {
	a := newAgent(cfg.dir)
	a.NodeName, a.Health, a.Try, a.CAs = cfg.node, cfg.health, cfg.try, cfg.cas
	rc := nodeConfig(cfg.apiserver, cfg.transport)
	rc.Timeout = agentRequestTimeout // not for the watches
	var err error
	if a.Client, err = agent.NewClient(rc); err != nil {
		slog.Error("node agent not started", "err", err)
		return
	}
	a.Fetcher = agent.NewReleases(a.Client, cfg.releases)
	wake := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() { agent.Watch(ctx, cfg.watcher, cfg.node, wake) })
	_ = a.Run(ctx, wake)
	wg.Wait()
}

// awaitNode returns the node's name as soon as the kubelet has a certificate: a node that joins
// has none yet. who waits is logged.
func awaitNode(ctx context.Context, who string, cert certLoader) (node string, err error) {
	logged := false
	err = wait.PollUntilContextCancel(ctx, certPoll, true, func(context.Context) (bool, error) {
		var err error
		if node, err = nodeName(cert); err == nil {
			return true, nil
		}
		if !logged {
			slog.Info(who+" waits for the kubelet's certificate", "err", err)
		}
		logged = true
		return false, nil
	})
	return node, err
}

// nodeName is the node's name, from the subject of the kubelet's certificate.
func nodeName(cert certLoader) (string, error) {
	cn, err := cache.CommonName(cert)()
	if err != nil {
		return "", err
	}
	node, ok := edgev1.NodeOfUser(cn)
	if !ok {
		return "", fmt.Errorf("its subject %q is not a node", cn)
	}
	return node, nil
}

// healthChecks tells the agent how the kubelet and this process are: for the latter, whether
// a request of the kubelet's gets through to the apiserver and back, and is not answered here.
func healthChecks(kubeletURL, listen string, cert certLoader) agent.Health {
	return agent.HTTPHealth{
		Client: &http.Client{Transport: noCache{loopback(cert, false)}},
		URLs: map[agent.Component]string{
			agent.Kubelet: kubeletURL,
			agent.KubeAPI: "https://" + listen + "/version",
		},
	}
}

// loopback is a transport to the local listener as the kubelet.
func loopback(cert certLoader, keepAlive bool) http.RoundTripper {
	return cache.KubeletTransport(cert, &http.Transport{
		DisableKeepAlives: !keepAlive,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // it is this process
	})
}
