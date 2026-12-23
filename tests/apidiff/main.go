// Command apidiff sends the same requests to the kube-apiserver and to a node's 2k8s-kube-api, and
// compares the answers: every difference must be in cases.go, with its reason. For test clusters only.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "apidiff:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 2 && args[0] == "pipe" {
		return pipe(args[1], in, out)
	}
	fs := flag.NewFlagSet("apidiff", flag.ContinueOnError)
	kubeconfig := fs.String("kubeconfig", os.Getenv("KUBECONFIG"), "an admin's, for the apiserver; it makes the namespace "+namespace)
	edgeCA := fs.String("edge-ca", "", "file with the CA of 2k8s-kube-api")
	via := fs.String("via", "", "command whose stdin and stdout are a connection to 2k8s-kube-api, such as\n"+
		"docker exec -i <node> /root/apidiff pipe 127.0.0.1:10550")
	offline := fs.Bool("offline", false, "the node is offline, and this has run while it was online")
	if err := fs.Parse(args); err != nil {
		return err
	}
	command := strings.Fields(*via)
	if *edgeCA == "" || len(command) == 0 || fs.NArg() > 0 {
		return fmt.Errorf("-edge-ca and -via are required, and nothing else but flags")
	}
	core, err := connect(*kubeconfig)
	if err != nil {
		return err
	}
	edge, err := throughCommand(command, *edgeCA)
	if err != nil {
		return err
	}
	return compareAll(ctx, core, edge, *offline, 10*time.Second, out)
}

// pipe copies in to a TCP address, and what it answers to out.
func pipe(address string, in io.Reader, out io.Writer) error {
	conn, err := net.Dial("tcp", address)
	if err != nil {
		return err
	}
	defer conn.Close()
	go func() {
		_, _ = io.Copy(conn, in)
		_ = conn.(*net.TCPConn).CloseWrite()
	}()
	_, err = io.Copy(out, conn)
	return err
}
