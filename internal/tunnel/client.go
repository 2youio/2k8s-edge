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

// ToLocal returns a handler that splices each stream to the address on this machine that addr
// returns then.
func ToLocal(addr func() (string, error)) StreamHandler {
	return func(_ Header, st net.Conn) {
		c, err := Relay(context.Background(), st, func(ctx context.Context) (net.Conn, error) {
			to, err := addr()
			if err != nil {
				return nil, err
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", to)
		})
		if err == nil {
			Splice(st, c, Uncounted{}, Uncounted{})
		}
	}
}

// ClientConfig configures an edge's tunnel Client.
type ClientConfig struct {
	Dial DialOptions
	// Token, if set, returns the bearer token for each dial, "" for none.
	// Once it returns none, a tunnel dialled with a token is redialled.
	Token func() (string, error)
	// Handlers serve hub-opened streams by target; others are refused.
	Handlers map[string]StreamHandler
	// MinBackoff and MaxBackoff bound reconnect delays; defaults 1 s and 30 s.
	MinBackoff, MaxBackoff time.Duration
	Logger                 *slog.Logger

	tokenCheck time.Duration // how often Token is asked again; tests shorten it
}

// Client keeps one tunnel to a hub up and opens streams over it.
type Client struct {
	cfg     ClientConfig
	mu      sync.Mutex
	sess    *yamux.Session
	changed chan struct{} // closed and replaced on every session change
	since   time.Time     // of the last session change
}

// NewClient returns a Client; call Run to connect.
func NewClient(cfg ClientConfig) *Client {
	cfg.MinBackoff = cmp.Or(cfg.MinBackoff, time.Second)
	cfg.MaxBackoff = cmp.Or(cfg.MaxBackoff, 30*time.Second)
	cfg.tokenCheck = cmp.Or(cfg.tokenCheck, 2*time.Second)
	cfg.Logger = cmp.Or(cfg.Logger, slog.Default())
	return &Client{cfg: cfg, changed: make(chan struct{}), since: time.Now()}
}

// Run keeps the tunnel up until ctx ends, reconnecting with jittered backoff.
func (c *Client) Run(ctx context.Context) {
	Retry(ctx, Backoff{Min: c.cfg.MinBackoff, Max: c.cfg.MaxBackoff}, c.connectAndServe,
		func(err error, d time.Duration) { c.cfg.Logger.Warn("tunnel down", "err", err, "retry_in", d) })
}

// Connect dials the hub once. withToken tells whether it did so with the token.
func (c ClientConfig) Connect(ctx context.Context) (conn net.Conn, withToken bool, err error) {
	var token string
	if c.Token != nil {
		if token, err = c.Token(); err != nil {
			return nil, false, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err = DialWebSocket(ctx, c.Dial, token)
	return conn, token != "", err
}

func (c *Client) connectAndServe(ctx context.Context, up func()) error {
	conn, withToken, err := c.cfg.Connect(ctx)
	if err != nil {
		return err
	}
	sess := ClientSession(conn)
	defer sess.Close()
	defer context.AfterFunc(ctx, func() { _ = sess.Close() })()
	up()
	c.setSession(sess)
	defer c.setSession(nil)
	c.cfg.Logger.Info("tunnel up", "hub", c.cfg.Dial.URL)
	if withToken {
		go c.closeOnceTokenless(sess)
	}
	return Serve(sess, func(h Header, st net.Conn) {
		if fn, ok := c.cfg.Handlers[h.Target]; ok {
			fn(h, st)
			return
		}
		Refuse(st, "unknown target "+h.Target)
	})
}

// closeOnceTokenless ends a bootstrap tunnel when the node has its own
// certificate, so that the next one is the node's.
func (c *Client) closeOnceTokenless(sess *yamux.Session) {
	tick := time.NewTicker(c.cfg.tokenCheck)
	defer tick.Stop()
	for {
		select {
		case <-sess.CloseChan():
			return
		case <-tick.C:
			if tok, err := c.cfg.Token(); err == nil && tok == "" {
				_ = sess.Close()
				return
			}
		}
	}
}

func (c *Client) setSession(s *yamux.Session) {
	c.mu.Lock()
	c.sess, c.since = s, time.Now()
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

// DownFor is how long there has been no tunnel, 0 while there is one.
func (c *Client) DownFor() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess != nil {
		return 0
	}
	return time.Since(c.since)
}

// State reports whether there is a tunnel; changed closes when that may be different.
func (c *Client) State() (up bool, changed <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess != nil, c.changed
}

// Open opens a stream to target, waiting for the tunnel until ctx ends.
func (c *Client) Open(ctx context.Context, target string) (net.Conn, error) {
	for {
		c.mu.Lock()
		s, ch := c.sess, c.changed
		c.mu.Unlock()
		if s != nil {
			conn, err := Open(ctx, s, Header{Target: target})
			if err == nil || errors.Is(err, ErrRefused) || !s.IsClosed() {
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
