package tunnel

import (
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// tcpPair returns both ends of a TCP connection.
func tcpPair(t *testing.T) (a, b *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []net.Conn{c, s} {
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		t.Cleanup(func() { c.Close() })
	}
	return c.(*net.TCPConn), s.(*net.TCPConn)
}

// chain is a client and a pod with a tunnel between them, as the hub and the edge splice it.
func chain(t *testing.T) (client, pod *net.TCPConn, tunnel *yamux.Session) {
	t.Helper()
	near, far := net.Pipe()
	hub, edge := ServerSession(near), ClientSession(far)
	t.Cleanup(func() { hub.Close(); edge.Close() })
	client, in := tcpPair(t)
	out, pod := tcpPair(t)
	st, err := hub.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	est, err := edge.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	_ = in.SetDeadline(time.Time{})
	_ = out.SetDeadline(time.Time{})
	go SpliceHalves(st, in, Uncounted{}, Uncounted{})
	go SpliceHalves(est, out, Uncounted{}, Uncounted{})
	return client, pod, hub
}

func TestSpliceHalves(t *testing.T) {
	client, pod, _ := chain(t)
	// A client that says that it has said all gets its answer all the same.
	if _, err := io.WriteString(client, "request"); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(pod); err != nil || string(b) != "request" {
		t.Fatalf("%q %v", b, err)
	}
	large := make([]byte, 1<<20)
	if _, err := pod.Write(large); err != nil {
		t.Fatal(err)
	}
	pod.Close()
	if b, err := io.ReadAll(client); err != nil || len(b) != len(large) {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
}

// A pod that has answered and closed its side still gets the rest of the request.
func TestSpliceHalvesEarlyAnswer(t *testing.T) {
	client, pod, _ := chain(t)
	if _, err := io.WriteString(pod, "too large"); err != nil {
		t.Fatal(err)
	}
	_ = pod.CloseWrite()
	if b, err := io.ReadAll(client); err != nil || string(b) != "too large" {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := io.WriteString(client, "more"); err != nil {
		t.Fatal(err)
	}
	client.Close()
	if b, err := io.ReadAll(pod); err != nil || string(b) != "more" {
		t.Fatalf("%q %v", b, err)
	}
}

// A tunnel that ends in the middle of an answer is no end of the answer.
func TestSpliceHalvesBroken(t *testing.T) {
	client, pod, tunnel := chain(t)
	if _, err := io.WriteString(pod, "half an ans"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, make([]byte, 11)); err != nil {
		t.Fatal(err)
	}
	tunnel.Close()
	if n, err := client.Read(make([]byte, 1)); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("%d %v", n, err)
	}
}
