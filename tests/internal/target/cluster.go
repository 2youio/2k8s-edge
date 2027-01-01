// Package target puts test pods of any kind on chosen nodes of a test cluster, and the cluster back.
package target

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Cluster is the cluster under test.
type Cluster struct {
	Kube kubernetes.Interface
	Dyn  dynamic.Interface
	Log  *log.Logger
	// Flags are what names the cluster on the command line, for messages.
	Flags string
	Timing
}

// Timing is how long a runner waits for things.
type Timing struct {
	Quick  time.Duration // between looks at what should not take long
	Settle time.Duration // how long a taint must stay off before the tests start
	Gone   time.Duration // for pods and namespaces to go away
}

// DefaultTiming is for a real cluster.
var DefaultTiming = Timing{Quick: time.Second, Settle: 20 * time.Second, Gone: 10 * time.Minute}

// Connect uses one context of a kubeconfig, "" for the file that kubectl uses. agent names the runner.
func Connect(kubeconfig, name, agent string, l *log.Logger) (*Cluster, *rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: name}).ClientConfig()
	if err != nil {
		return nil, nil, err
	}
	cfg.QPS, cfg.Burst = 50, 100
	cfg.UserAgent = agent
	cfg.ContentType = runtime.ContentTypeProtobuf
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	flags := "-context " + name
	if kubeconfig != "" {
		flags = "-kubeconfig " + kubeconfig + " " + flags
	}
	return &Cluster{Kube: kube, Dyn: dyn, Log: l, Flags: flags, Timing: DefaultTiming}, cfg, nil
}

var release = regexp.MustCompile(`^v\d+\.\d+\.\d+`)

// Version is the Kubernetes release of the apiserver, without a distribution's suffix.
func (c *Cluster) Version() (string, error) {
	v, err := c.Kube.Discovery().ServerVersion()
	if err != nil {
		return "", err
	}
	r := release.FindString(v.GitVersion)
	if r == "" {
		return "", fmt.Errorf("the apiserver's version %q names no release", v.GitVersion)
	}
	return r, nil
}

// Every calls f until it reports true, fails, or ctx ends.
func Every(ctx context.Context, d time.Duration, f func() (bool, error)) error {
	for {
		if done, err := f(); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(d):
		}
	}
}

// Within waits for something that should not take long.
func (c *Cluster) Within(ctx context.Context, limit time.Duration, what string, f func() (bool, error)) error {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("%s: not after %s", what, limit))
	defer cancel()
	return Every(ctx, c.Quick, f)
}

// Until waits until f has no error. If that takes too long, it returns the last one.
func (c *Cluster) Until(ctx context.Context, limit time.Duration, what string, f func() error) error {
	var last error
	if err := c.Within(ctx, limit, what, func() (bool, error) { last = f(); return last == nil, nil }); err != nil {
		return fmt.Errorf("%w: %w", err, last)
	}
	return nil
}

// NodeList returns the nodes, and fails if there are none.
func (c *Cluster) NodeList(ctx context.Context) ([]corev1.Node, error) {
	l, err := c.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	if len(l.Items) == 0 {
		return nil, errors.New("the cluster has no nodes")
	}
	return l.Items, nil
}
