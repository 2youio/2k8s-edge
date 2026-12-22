package podway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

func prefixes(s ...string) (out []netip.Prefix) {
	for _, p := range s {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}

func TestParseRanges(t *testing.T) {
	if got, err := ParseRanges("10.112.0.0/12, 10.244.0.0/16"); err != nil || !slices.Equal(got, prefixes("10.112.0.0/12", "10.244.0.0/16")) {
		t.Errorf("%v %v", got, err)
	}
	if got, err := ParseRanges(""); err != nil || got != nil {
		t.Errorf("none: %v %v", got, err)
	}
	for _, bad := range []string{"x", "10.0.0.0", "10.1.0.0/12", "10.0.0.0/8,10.1.0.0/16", "fd00::/64", "0.0.0.0/0", "8.0.0.0/7", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/8"} {
		if got, err := ParseRanges(bad); err == nil {
			t.Errorf("%s: %v", bad, got)
		}
	}
	c := Config{Ranges: prefixes("10.112.0.0/12", "10.244.0.0/16"), Port: 1}
	if c.Probe().String() != "192.0.0.8:1" || !c.Holds(netip.MustParsePrefix("10.244.3.0/24")) || c.Holds(netip.MustParsePrefix("10.0.0.0/8")) || c.Holds(netip.MustParsePrefix("10.96.0.0/24")) {
		t.Errorf("%+v", c)
	}
}

// fakeHost is a host without a network.
type fakeHost struct {
	mu    sync.Mutex
	cidrs []netip.Prefix
	fail  error
}

func (h *fakeHost) set(cidrs []netip.Prefix) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fail == nil {
		h.cidrs = cidrs
	}
	return h.fail
}

func (h *fakeHost) get() []netip.Prefix {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cidrs
}

func (*fakeHost) close() error { return nil }

func serving(t *testing.T, h host) (Config, *net.TCPListener) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	c := Config{Ranges: prefixes("10.112.0.0/12"), Socket: filepath.Join(t.TempDir(), "s")}
	ready := make(chan struct{})
	tunneltest.Run(t, func(ctx context.Context) error {
		return c.serve(ctx, ln.(*net.TCPListener), h, func() { close(ready) })
	})
	<-ready
	return c, ln.(*net.TCPListener)
}

// greet answers "hub" until ctx ends.
func greet(ctx context.Context, ln net.Listener) {
	defer context.AfterFunc(ctx, func() { ln.Close() })()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "hub")
		c.Close()
	}
}

func dial(addr string) string {
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return err.Error()
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	b, err := io.ReadAll(c)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// The hub comes and goes; while it is away connections end at once.
func TestHubGetsTheListener(t *testing.T) {
	h := &fakeHost{}
	c, ln := serving(t, h)
	at := ln.Addr().String()
	refused := func() bool { return strings.Contains(dial(at), "reset") }
	tunneltest.Eventually(t, refused)
	for range 2 {
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.Ask(ctx, slog.New(slog.DiscardHandler), func(ctx context.Context, ln net.Listener, tell func([]netip.Prefix) error) error {
				if err := tell(prefixes("10.112.0.0/26", "10.112.1.0/26")); err != nil {
					return err
				}
				greet(ctx, ln)
				return nil
			})
		}()
		tunneltest.Eventually(t, func() bool { return dial(at) == "hub" })
		if got := h.get(); len(got) != 2 {
			t.Errorf("told %v", got)
		}
		stop()
		<-done
		tunneltest.Eventually(t, refused)
	}
}

func TestHubDoesNotGetMore(t *testing.T) {
	h := &fakeHost{}
	c, _ := serving(t, h)
	var log strings.Builder
	tell := func(cidrs ...string) error {
		var got error
		_ = c.ask(t.Context(), slog.New(slog.NewTextHandler(&log, nil)), func() {}, func(_ context.Context, _ net.Listener, tell func([]netip.Prefix) error) error {
			got = tell(prefixes(cidrs...))
			return got
		})
		return got
	}
	if err := tell("10.112.0.0/26", "10.96.0.0/16", "10.0.0.0/8"); err != nil || !slices.Equal(h.get(), prefixes("10.112.0.0/26")) {
		t.Errorf("addresses of no edge: %v, %v", err, h.get())
	}
	if !strings.Contains(log.String(), "another --pod-ranges") || !strings.Contains(log.String(), "nodes=2") {
		t.Errorf("the hub does not say so: %s", log.String())
	}
}

// What a host has after a change that failed is not known: all is made anew.
func TestFailedChange(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c := Config{Ranges: prefixes("10.112.0.0/12"), Socket: filepath.Join(t.TempDir(), "s")}
	ended := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		ended <- c.serve(t.Context(), ln.(*net.TCPListener), &fakeHost{fail: errors.New("no")}, func() { close(ready) })
	}()
	<-ready
	var log strings.Builder
	_ = c.ask(t.Context(), slog.New(slog.NewTextHandler(&log, nil)), func() {}, func(_ context.Context, _ net.Listener, tell func([]netip.Prefix) error) error {
		if err := tell(prefixes("10.112.1.0/26")); err == nil {
			t.Error("a change that failed is no error")
		}
		return nil
	})
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "nftables: no") {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("goes on")
	}
}
