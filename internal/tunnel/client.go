package tunnel

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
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
	// Token, if set, returns a bearer (bootstrap) token sent on each dial; "" sends none.
	Token func() (string, error)
	// Handlers serve hub-opened streams by target; others are refused.
	Handlers map[string]StreamHandler
	// MinBackoff and MaxBackoff bound reconnect delays; defaults 1 s and 30 s.
	MinBackoff, MaxBackoff time.Duration
	// StableAfter is how long a session must last to reset the backoff; default 30 s.
	StableAfter time.Duration
	Logger      *slog.Logger
}

// Client keeps one tunnel to a hub up and opens streams over it.
type Client struct {
	cfg     ClientConfig
	log     *slog.Logger
	mu      sync.Mutex
	sess    *yamux.Session
	changed chan struct{} // closed and replaced on every session change
}

// NewClient returns a Client; call Run to connect.
func NewClient(cfg ClientConfig) *Client {
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.StableAfter <= 0 {
		cfg.StableAfter = 30 * time.Second
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Client{cfg: cfg, log: log, changed: make(chan struct{})}
}

// Run keeps the tunnel up until ctx ends, reconnecting with jittered backoff.
func (c *Client) Run(ctx context.Context) error {
	bo := Backoff{Min: c.cfg.MinBackoff, Max: c.cfg.MaxBackoff}
	for {
		start := time.Now()
		err := c.connectAndServe(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(start) >= c.cfg.StableAfter {
			bo.Reset()
		}
		d := bo.Next()
		c.log.Warn("tunnel down", "err", err, "retry_in", d)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
}

func (c *Client) connectAndServe(ctx context.Context) error {
	opts := c.cfg.Dial
	if c.cfg.Token != nil {
		tok, err := c.cfg.Token()
		if err != nil {
			return err
		}
		if tok != "" {
			opts.Header = opts.Header.Clone()
			if opts.Header == nil {
				opts.Header = http.Header{}
			}
			opts.Header.Set("Authorization", "Bearer "+tok)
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
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()
	c.setSession(sess)
	defer c.setSession(nil)
	c.log.Info("tunnel up", "hub", opts.URL)
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			_ = sess.Close()
			return err
		}
		go c.serveStream(st)
	}
}

func (c *Client) serveStream(conn net.Conn) {
	h, err := ReadHeader(conn)
	if err != nil {
		_ = conn.Close()
		return
	}
	fn, ok := c.cfg.Handlers[h.Target]
	if !ok {
		Refuse(conn, "unknown target "+h.Target)
		return
	}
	fn(h, conn)
}

func (c *Client) setSession(s *yamux.Session) {
	c.mu.Lock()
	c.sess = s
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

// Connected reports whether a session is up.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess != nil && !c.sess.IsClosed()
}

// Open opens a stream to target, waiting for the tunnel until ctx ends.
func (c *Client) Open(ctx context.Context, target string) (net.Conn, error) {
	for {
		c.mu.Lock()
		s, ch := c.sess, c.changed
		c.mu.Unlock()
		if s != nil && !s.IsClosed() {
			conn, err := Open(ctx, s, Header{Target: target})
			if err == nil || errors.Is(err, ErrRefused) || ctx.Err() != nil {
				return conn, err
			}
			if !s.IsClosed() {
				return nil, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		}
	}
}
