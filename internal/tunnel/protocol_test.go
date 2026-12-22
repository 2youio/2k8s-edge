package tunnel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func TestFrameRoundTrip(t *testing.T) {
	var b bytes.Buffer
	if err := WriteFrame(&b, Header{Target: TargetKubelet, Node: "edge-0001"}); err != nil {
		t.Fatal(err)
	}
	var h Header
	if err := ReadFrame(&b, &h); err != nil {
		t.Fatal(err)
	}
	if h != (Header{Target: TargetKubelet, Node: "edge-0001"}) {
		t.Fatalf("got %+v", h)
	}
}

func TestFrameTooLarge(t *testing.T) {
	if err := WriteFrame(io.Discard, Header{Target: strings.Repeat("x", maxFrame)}); err == nil {
		t.Fatal("oversized frame written")
	}
	if err := ReadFrame(bytes.NewReader([]byte{0xff, 0xff}), &Header{}); err == nil {
		t.Fatal("oversized frame read")
	}
	if err := ReadFrame(bytes.NewReader([]byte{0, 5, '{'}), &Header{}); err == nil {
		t.Fatal("short frame read")
	}
}

// sessions returns a connected yamux client and server pair.
func sessions(t *testing.T) (client, server *yamux.Session) {
	t.Helper()
	a, b := net.Pipe()
	client, server = ClientSession(a), ServerSession(b)
	t.Cleanup(func() { client.Close(); server.Close() })
	return client, server
}

// serveEcho admits streams for target "echo" and echoes them; refuses others.
func serveEcho(s *yamux.Session) {
	_ = Serve(s, func(h Header, st net.Conn) {
		defer st.Close()
		if h.Target != "echo" {
			Refuse(st, "no "+h.Target)
			return
		}
		if Admit(st) == nil {
			_, _ = io.Copy(st, st)
		}
	})
}

func TestOpenAdmitAndRefuse(t *testing.T) {
	c, s := sessions(t)
	go serveEcho(s)
	ctx := context.Background()
	conn, err := Open(ctx, c, Header{Target: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo %q %v", buf, err)
	}
	conn.Close()

	_, err = Open(ctx, c, Header{Target: "other"})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no other") {
		t.Fatalf("want refusal, got %v", err)
	}
}

func TestOpenContextEnds(t *testing.T) {
	c, s := sessions(t)
	go func() { // accept but never reply
		for {
			if _, err := s.AcceptStream(); err != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Open(ctx, c, Header{Target: "echo"}); err == nil {
		t.Fatal("open without reply succeeded")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("open did not honour ctx")
	}
}

func TestOpenClosedSession(t *testing.T) {
	c, _ := sessions(t)
	c.Close()
	if _, err := Open(context.Background(), c, Header{Target: "echo"}); err == nil {
		t.Fatal("open on closed session succeeded")
	}
}

func TestReadHeaderBadFrame(t *testing.T) {
	a, b := net.Pipe()
	go func() { _, _ = a.Write([]byte{0, 2, 'x', 'y'}); a.Close() }()
	if _, err := ReadHeader(b); err == nil {
		t.Fatal("bad header accepted")
	}
}

func TestBackoff(t *testing.T) {
	b := Backoff{Min: time.Second, Max: 30 * time.Second}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i, w := range want {
		d := b.Next()
		w *= time.Second
		if d < w/2 || d > w {
			t.Fatalf("try %d: %v not in [%v, %v]", i, d, w/2, w)
		}
	}
	b.Reset()
	if d := b.Next(); d > time.Second {
		t.Fatalf("after reset %v", d)
	}
	huge := Backoff{Min: time.Hour, Max: time.Minute}
	if d := huge.Next(); d > time.Minute {
		t.Fatalf("not capped: %v", d)
	}
}

type count struct{ n float64 }

func (c *count) Add(v float64) { c.n += v }

func TestSplice(t *testing.T) {
	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	var ab, ba count
	done := make(chan struct{})
	go func() { Splice(a2, b1, &ab, &ba); close(done) }()

	go func() { _, _ = a1.Write([]byte("hello")) }()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(b2, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("a→b %q %v", buf, err)
	}
	go func() { _, _ = b2.Write([]byte("hi")) }()
	buf = make([]byte, 2)
	if _, err := io.ReadFull(a1, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("b→a %q %v", buf, err)
	}
	a1.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("splice did not end")
	}
	if _, err := b2.Read(buf); err == nil {
		t.Fatal("far side not closed")
	}
	if ab.n != 5 || ba.n != 2 {
		t.Fatalf("counted %v and %v", ab.n, ba.n)
	}
}

func TestSpliceNilCounters(t *testing.T) {
	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	go Splice(a2, b1, nil, nil)
	go func() { _, _ = a1.Write([]byte("x")); a1.Close() }()
	buf := make([]byte, 1)
	if _, err := io.ReadFull(b2, buf); err != nil {
		t.Fatal(err)
	}
}

func TestSpliceEndsBlockedStream(t *testing.T) {
	c, s := sessions(t)
	go func() { // admits, then neither sends nor closes
		_ = Serve(s, func(_ Header, st net.Conn) { _ = Admit(st) })
	}()
	st, err := Open(context.Background(), c, Header{Target: "x"})
	if err != nil {
		t.Fatal(err)
	}
	local, far := net.Pipe()
	done := make(chan struct{})
	go func() { Splice(far, st, nil, nil); close(done) }()
	local.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("splice waits for a stream its other side ended")
	}
}

func TestOpenCancelled(t *testing.T) {
	c, s := sessions(t)
	go func() { _ = Serve(s, func(Header, net.Conn) {}) }() // never replies
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	start := time.Now()
	if _, err := Open(ctx, c, Header{Target: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("cancel not honoured")
	}
}

func TestRefuseLongReason(t *testing.T) {
	c, s := sessions(t)
	go func() { _ = Serve(s, func(_ Header, st net.Conn) { Refuse(st, strings.Repeat("\x00", 2*maxFrame)) }) }()
	if _, err := Open(context.Background(), c, Header{Target: "x"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("got %v", err)
	}
}

func TestRelay(t *testing.T) {
	ctx := context.Background()
	c, s := sessions(t)
	near, far := net.Pipe()
	defer far.Close()
	go func() {
		_ = Serve(s, func(h Header, st net.Conn) {
			_, _ = Relay(ctx, st, func(ctx context.Context) (net.Conn, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Error("dial not bounded")
				}
				if h.Target == "bad" {
					return nil, errors.New("next hop down")
				}
				return near, nil
			})
		})
	}()
	if _, err := Open(ctx, c, Header{Target: "bad"}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "next hop down") {
		t.Fatalf("got %v", err)
	}
	if _, err := Open(ctx, c, Header{Target: "good"}); err != nil {
		t.Fatal(err)
	}
}

func TestRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tries, downs := 0, 0
	Retry(ctx, Backoff{Min: time.Millisecond, Max: 2 * time.Millisecond}, func(context.Context) error {
		if tries++; tries == 4 {
			cancel()
		}
		return errors.New("down")
	}, func(err error, d time.Duration) {
		if downs++; err == nil || d > 2*time.Millisecond {
			t.Errorf("down told %v, %v", err, d)
		}
	})
	if tries != 4 || downs != 3 {
		t.Fatalf("%d tries, %d downs", tries, downs)
	}
}

func TestOpenBoundedOnStalledLink(t *testing.T) {
	a, b := net.Pipe() // nobody reads b: every write stalls
	defer b.Close()
	s := ClientSession(a)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Open(ctx, s, Header{Target: "echo"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("returned after %v", d)
	}
}
