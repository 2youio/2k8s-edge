package main

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	certutil "k8s.io/client-go/util/cert"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// server is one of the two that are asked.
type server struct {
	url    string
	client *http.Client // without credentials
}

// cluster is the apiserver, and an admin's clients of it.
type cluster struct {
	server
	objects client.Client
	kube    kubernetes.Interface
}

func connect(kubeconfig string) (*cluster, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, err
	}
	return newCluster(cfg)
}

func newCluster(cfg *rest.Config) (*cluster, error) {
	cfg.QPS = -1 // no limit
	objects, err := client.New(cfg, client.Options{})
	if err != nil {
		return nil, err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	rt, err := rest.TransportFor(rest.AnonymousClientConfig(cfg))
	if err != nil {
		return nil, err
	}
	base, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return nil, err
	}
	return &cluster{server: server{url: "https://" + base.Host, client: &http.Client{Transport: rt}}, objects: objects, kube: kube}, nil
}

// throughCommand is 2k8s-kube-api at the other end of a command's stdin and stdout.
func throughCommand(command []string, caFile string) (server, error) {
	pool, err := certutil.NewPool(caFile)
	if err != nil {
		return server{}, err
	}
	return server{url: "https://127.0.0.1:10550", client: &http.Client{Transport: &http.Transport{ // as its certificate says
		DialContext:         func(context.Context, string, string) (net.Conn, error) { return dialCommand(command) },
		MaxIdleConnsPerHost: atOnce,
		// HTTP/1.1, so that a connection that a case breaks is its own.
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
	}}}, nil
}

// dialCommand starts a command, and is a connection to its stdin and stdout.
func dialCommand(command []string) (net.Conn, error) {
	ours, theirs := net.Pipe()
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdout, cmd.Stderr = theirs, os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_, _ = io.Copy(in, theirs)
		_ = in.Close()
	}()
	go func() {
		_ = cmd.Wait() // stderr says why it failed
		_ = theirs.Close()
	}()
	return ours, nil
}
