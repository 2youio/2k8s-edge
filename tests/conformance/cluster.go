package main

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

// cluster is the cluster under test.
type cluster struct {
	*target.Cluster
	exec execFunc
	timing
}

// execFunc runs a command in the tools container of the suite's pod.
type execFunc func(ctx context.Context, namespace string, command []string, stdout io.Writer) error

// timing is how long the runner waits for the suite.
type timing struct {
	poll  time.Duration // between looks at the suite
	stop  time.Duration // for the suite to end by itself after an interrupt
	start time.Duration // for the suite's pod to start
	lost  time.Duration // without an answer from the apiserver
}

var defaultTiming = timing{poll: 10 * time.Second, stop: 3 * time.Minute, start: 15 * time.Minute, lost: 10 * time.Minute}

func connect(kubeconfig, name string, l *log.Logger) (*cluster, error) {
	c, cfg, err := target.Connect(kubeconfig, name, "2k8s-edge-conformance", l)
	if err != nil {
		return nil, err
	}
	return &cluster{Cluster: c, exec: podExec(cfg, c.Kube), timing: defaultTiming}, nil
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
