package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
)

// cluster is the cluster under test.
type cluster struct {
	kube kubernetes.Interface
	dyn  dynamic.Interface
	log  *log.Logger
	exec execFunc
	// flags are what names the cluster on the command line, for messages.
	flags string
	timing
}

// execFunc runs a command in the tools container of the suite's pod.
type execFunc func(ctx context.Context, namespace string, command []string, stdout io.Writer) error

// timing is how long the runner waits for things.
type timing struct {
	poll   time.Duration // between looks at the suite
	quick  time.Duration // between looks at what should not take long
	settle time.Duration // how long a taint must stay off before the tests start
	stop   time.Duration // for the suite to end by itself after an interrupt
	start  time.Duration // for the suite's pod to start
	gone   time.Duration // for pods and namespaces to go away
	lost   time.Duration // without an answer from the apiserver
}

var defaultTiming = timing{poll: 10 * time.Second, quick: time.Second, settle: 20 * time.Second, stop: 3 * time.Minute,
	start: 15 * time.Minute, gone: 10 * time.Minute, lost: 10 * time.Minute}

func connect(kubeconfig, name string, l *log.Logger) (*cluster, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: name}).ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.QPS, cfg.Burst = 50, 100
	cfg.UserAgent = "2k8s-edge-conformance"
	cfg.ContentType = runtime.ContentTypeProtobuf
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	flags := "-context " + name
	if kubeconfig != "" {
		flags = "-kubeconfig " + kubeconfig + " " + flags
	}
	return &cluster{kube: kube, dyn: dyn, log: l, exec: podExec(cfg, kube), flags: flags, timing: defaultTiming}, nil
}

func podExec(cfg *rest.Config, kube kubernetes.Interface) execFunc {
	return func(ctx context.Context, namespace string, command []string, stdout io.Writer) error {
		req := kube.CoreV1().RESTClient().Post().Namespace(namespace).Resource("pods").Name(suitePod).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{Container: toolsContainer, Command: command, Stdout: true}, scheme.ParameterCodec)
		ws, err := remotecommand.NewWebSocketExecutor(cfg, "GET", req.URL().String())
		if err != nil {
			return err
		}
		return ws.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: stdout})
	}
}

// fetch writes a file of the suite's pod to w. gzip's checksum tells a stream that was cut.
func (c *cluster) fetch(ctx context.Context, namespace, path string, w io.Writer) error {
	r, pw := io.Pipe()
	go func() {
		pw.CloseWithError(c.exec(ctx, namespace, []string{"gzip", "-c", path}, pw))
	}()
	defer r.Close()
	z, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if _, err = io.Copy(w, z); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

var release = regexp.MustCompile(`^v\d+\.\d+\.\d+`)

// version is the Kubernetes release of the apiserver, without a distribution's suffix.
func (c *cluster) version() (string, error) {
	v, err := c.kube.Discovery().ServerVersion()
	if err != nil {
		return "", err
	}
	r := release.FindString(v.GitVersion)
	if r == "" {
		return "", fmt.Errorf("the apiserver's version %q names no release", v.GitVersion)
	}
	return r, nil
}

// every calls f until it reports true, fails, or ctx ends.
func every(ctx context.Context, d time.Duration, f func() (bool, error)) error {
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

// within waits for something that should not take long.
func (c *cluster) within(ctx context.Context, limit time.Duration, what string, f func() (bool, error)) error {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("%s: not after %s", what, limit))
	defer cancel()
	return every(ctx, c.quick, f)
}

func (c *cluster) nodeList(ctx context.Context) ([]corev1.Node, error) {
	l, err := c.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	if len(l.Items) == 0 {
		return nil, errors.New("the cluster has no nodes")
	}
	return l.Items, nil
}
