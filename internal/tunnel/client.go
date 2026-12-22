package tunnel

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// StreamHandler serves a stream the hub opened, after its header was read.
// It owns conn and must Admit or Refuse it.
type StreamHandler func(h Header, conn net.Conn)

// ClientConfig configures an edge's tunnel Client.
type ClientConfig struct {
	Dial DialOptions
	// Token, if set, returns Dial.Token for each dial; "" sends none.
	Token func() (string, error)
	// Handlers serve hub-opened streams by target; others are refused.
	Handlers map[string]StreamHandler
	// MinBackoff and MaxBackoff bound reconnect delays; defaults 1 s and 30 s.
	MinBackoff, MaxBackoff time.Duration
	Logger                 *slog.Logger
}

// Client keeps one tunnel to a hub up and opens streams over it.
type Client struct {
	cfg     ClientConfig
	mu      sync.Mutex
	sess    *yamux.Session
	changed chan struct{} // closed and replaced on every session change
}

// NewClient returns a Client; call Run to connect.
func NewClient(cfg ClientConfig) *Client {
	cfg.MinBackoff = cmp.Or(cfg.MinBackoff, time.Second)
	cfg.MaxBackoff = cmp.Or(cfg.MaxBackoff, 30*time.Second)
	cfg.Logger = cmp.Or(cfg.Logger, slog.Default())
	return &Client{cfg: cfg, changed: make(chan struct{})}
}

// Run keeps the tunnel up until ctx ends, reconnecting with jittered backoff.
func (c *Client) Run(ctx context.Context) {
	Retry(ctx, Backoff{Min: c.cfg.MinBackoff, Max: c.cfg.MaxBackoff}, c.connectAndServe,
		func(err error, d time.Duration) { c.cfg.Logger.Warn("tunnel down", "err", err, "retry_in", d) })
}

func (c *Client) connectAndServe(ctx context.Context) error {
	opts := c.cfg.Dial
	if c.cfg.Token != nil {
		var err error
		if opts.Token, err = c.cfg.Token(); err != nil {
			return err
		}
	}
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	conn, err := DialWebSocket(dctx, opts)
	cancel()
	if err != nil {
		return err
	}
	sess, err := ClientSession(conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer sess.Close()
	defer context.AfterFunc(ctx, func() { _ = sess.Close() })()
	c.setSession(sess)
	defer c.setSession(nil)
	c.cfg.Logger.Info("tunnel up", "hub", opts.URL)
	return Serve(sess, func(h Header, st net.Conn) {
		if fn, ok := c.cfg.Handlers[h.Target]; ok {
			fn(h, st)
			return
		}
		Refuse(st, "unknown target "+h.Target)
	})
}

func (c *Client) setSession(s *yamux.Session) {
	c.mu.Lock()
	c.sess = s
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

// Open opens a stream to target, waiting for the tunnel until ctx ends.
func (c *Client) Open(ctx context.Context, target string) (net.Conn, error) {
	for {
		c.mu.Lock()
		s, ch := c.sess, c.changed
		c.mu.Unlock()
		if s != nil && !s.IsClosed() {
			conn, err := Open(ctx, s, Header{Target: target})
			if err == nil || errors.Is(err, ErrRefused) || ctx.Err() != nil || !s.IsClosed() {
				return conn, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		}
	}
}
