package tunnel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
	expect(t, conn, "ping")
	conn.Close()

	_, err = Open(ctx, c, Header{Target: "other"})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no other") {
		t.Fatalf("want refusal, got %v", err)
	}
}

// expect fails t unless want is what comes next on c.
func expect(t *testing.T, c net.Conn, want string) {
	t.Helper()
	buf := make([]byte, len(want))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != want {
		t.Fatalf("got %.40q, want %.40q: %v", buf, want, err)
	}
}

func TestOpenContextEnds(t *testing.T) {
	c, s := sessions(t)
	go func() { _ = Serve(s, func(Header, net.Conn) {}) }() // never replies
	for want, timeout := range map[error]time.Duration{context.DeadlineExceeded: 20 * time.Millisecond, context.Canceled: time.Hour} {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if want == context.Canceled {
			time.AfterFunc(20*time.Millisecond, cancel)
		}
		start := time.Now()
		if _, err := Open(ctx, c, Header{Target: "x"}); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("%v not honoured", want)
		}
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
	expect(t, b2, "hello")
	go func() { _, _ = b2.Write([]byte("hi")) }()
	expect(t, a1, "hi")
	a1.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("splice did not end")
	}
	if _, err := b2.Read(make([]byte, 1)); err == nil {
		t.Fatal("far side not closed")
	}
	if ab.n != 5 || ba.n != 2 {
		t.Fatalf("counted %v and %v", ab.n, ba.n)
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
	go func() { Splice(far, st, new(count), new(count)); close(done) }()
	local.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("splice waits for a stream its other side ended")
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
	Retry(ctx, Backoff{Min: time.Millisecond, Max: 2 * time.Millisecond}, func(context.Context, func()) error {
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

// Only the time connected counts as stable, not a slow dial.
func TestRetryResetsAfterStableConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var delays []time.Duration
		try := 0
		connect := func(_ context.Context, up func()) error {
			if try++; try == 4 {
				up()
			}
			time.Sleep(stableAfter)
			return errors.New("lost")
		}
		Retry(ctx, Backoff{Min: time.Second, Max: time.Minute}, connect, func(_ error, d time.Duration) {
			if delays = append(delays, d); len(delays) == 4 {
				cancel()
			}
		})
		if delays[2] < 2*time.Second || delays[3] > time.Second {
			t.Fatalf("delays %v", delays)
		}
	})
}

// slowConn is one on which the first data takes longer than yamux's own timeout of 10 s.
type slowConn struct {
	net.Conn
	once sync.Once
}

func (c *slowConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.once.Do(func() { time.Sleep(11 * time.Second) })
	return n, err
}

// On a slow link a ping's answer waits behind the data of bulk transfers.
func TestPingBehindBulk(t *testing.T) {
	t.Parallel()
	a, b := net.Pipe()
	client, server := ClientSession(&slowConn{Conn: a}), ServerSession(b)
	t.Cleanup(func() { client.Close(); server.Close() })
	if d, err := client.Ping(); err != nil || d < 10*time.Second {
		t.Fatalf("%v, %v", d, err)
	}
}
