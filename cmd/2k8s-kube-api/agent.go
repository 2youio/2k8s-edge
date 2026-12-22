package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"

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
	transport http.RoundTripper // to the apiserver, as the node
	cert      certLoader        // the kubelet's
	health    agent.Health
	releases  *url.URL
}

// newAgent returns an Agent without what only a running one needs.
func newAgent(dir string) *agent.Agent {
	return &agent.Agent{Version: version, Dir: dir, Systemd: agent.Systemctl{}, Clock: clock.RealClock{},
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

// runAgent runs the node agent until ctx ends, once the kubelet has a certificate.
func runAgent(ctx context.Context, cfg agentConfig) {
	node, err := awaitNode(ctx, cfg.cert)
	if err != nil {
		return // ctx ended
	}
	a := newAgent(cfg.dir)
	a.NodeName, a.Health = node, cfg.health
	rc := &rest.Config{Host: cfg.apiserver.String(), Transport: cfg.transport, UserAgent: "2k8s-kube-api-agent"}
	rc.ContentType = runtime.ContentTypeProtobuf
	watcher, err := kubernetes.NewForConfig(rc)
	if err == nil {
		rc.Timeout = agentRequestTimeout // not for the watches
		a.Client, err = agent.NewClient(rc)
	}
	if err != nil {
		slog.Error("node agent not started", "err", err)
		return
	}
	a.Fetcher = agent.NewReleases(a.Client, cfg.releases)
	wake := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() { agent.Watch(ctx, watcher, node, wake) })
	_ = a.Run(ctx, wake)
	wg.Wait()
}

// awaitNode returns the node's name, the subject of the kubelet's certificate, as soon as
// there is one: a node that joins has none yet.
func awaitNode(ctx context.Context, cert certLoader) (node string, err error) {
	subject := cache.CommonName(cert)
	logged := false
	err = wait.PollUntilContextCancel(ctx, certPoll, true, func(context.Context) (bool, error) {
		cn, err := subject()
		if err == nil {
			var ok bool
			if node, ok = strings.CutPrefix(cn, "system:node:"); ok && node != "" {
				return true, nil
			}
			err = fmt.Errorf("its subject %q is not a node", cn)
		}
		if !logged {
			slog.Info("node agent waits for the kubelet's certificate", "err", err)
		}
		logged = true
		return false, nil
	})
	return node, err
}

// healthChecks tells the agent how the kubelet and this process are: for the latter, whether
// a request of the kubelet's gets through to the apiserver and back, and is not answered here.
func healthChecks(kubeletURL, listen string, cert certLoader) agent.Health {
	return agent.HTTPHealth{
		Client: &http.Client{Transport: noCache{&http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // it is this process, on loopback
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return cert()
				},
			},
		}}},
		URLs: map[agent.Component]string{
			agent.Kubelet: kubeletURL,
			agent.KubeAPI: "https://" + listen + "/version",
		},
	}
}
