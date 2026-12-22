package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func TestRunRequiresHubURL(t *testing.T) {
	if err := run(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "hub-url") {
		t.Fatalf("got %v", err)
	}
	if err := run(context.Background(), []string{"-bogus"}); err == nil {
		t.Fatal("unknown flag accepted")
	}
	if err := run(context.Background(), []string{"-hub-url", "wss://127.0.0.1:1/tunnel", "-hub-ca", t.TempDir() + "/none"}); err == nil {
		t.Fatal("missing hub CA accepted")
	}
}

func TestRunListensAndStops(t *testing.T) {
	dir := t.TempDir()
	ca := tunneltest.Write(t, dir, "ca.crt", tunneltest.NewCA(t, "hub-ca").PEM)
	tok := tunneltest.Write(t, dir, "token", []byte("a.b"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	args := []string{"-hub-url", "wss://127.0.0.1:1/tunnel", "-hub-ca", ca, "-cert", dir + "/none", "-key", dir + "/none",
		"-bootstrap-token-file", tok, "-listen", addr}
	if err := run(context.Background(), args); err == nil {
		t.Fatal("listened on a taken address")
	}
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, args) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not listening")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop")
	}
}
