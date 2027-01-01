package tunnel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

var yamuxConfig = func() *yamux.Config {
	c := yamux.DefaultConfig()
	// Keeps NAT mappings and those of load balancers open, which end idle ones after 350 s or less (T5).
	c.KeepAliveInterval = 30 * time.Second
	// Also of a ping's answer, which on a slow link waits behind bulk data. A dead link is noticed in up to 90 s.
	c.ConnectionWriteTimeout = 60 * time.Second
	c.StreamOpenTimeout = 0 // else a stream that waits as long ends the whole session
	c.LogOutput = io.Discard
	return c
}()

// ServerSession runs the accepting (hub) side of a yamux session over conn.
func ServerSession(conn net.Conn) *yamux.Session {
	return must(yamux.Server(conn, yamuxConfig))
}

// ClientSession runs the dialling (edge or peer) side of a yamux session over conn.
func ClientSession(conn net.Conn) *yamux.Session {
	return must(yamux.Client(conn, yamuxConfig))
}

// must panics on err: yamux returns one only for an invalid config, here a constant.
func must(s *yamux.Session, err error) *yamux.Session {
	if err != nil {
		panic(err)
	}
	return s
}

// Serve hands every stream the other side opens on s, its header read, to
// handle in its own goroutine, until s ends. handle owns the stream.
func Serve(s *yamux.Session, handle func(Header, net.Conn)) error {
	for {
		st, err := s.AcceptStream()
		if err != nil {
			return err
		}
		go func() {
			h, err := ReadHeader(st)
			if err != nil {
				_ = st.Close()
				return
			}
			handle(h, st)
		}()
	}
}

// Relay answers st by whether dial reaches its target: it admits st and
// returns the target's conn, or refuses and closes st.
func Relay(ctx context.Context, st net.Conn, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, relayTimeout)
	defer cancel()
	c, err := dial(ctx)
	if err != nil {
		Refuse(st, err.Error())
		return nil, err
	}
	if err := Admit(st); err != nil {
		_ = st.Close()
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// AcceptAll hands every connection accepted on ln to handle in its own
// goroutine. It returns nil once ctx ends, closing ln, or an error if ln is
// closed otherwise; passing failures, such as too many open files, are retried.
func AcceptAll(ctx context.Context, ln net.Listener, handle func(net.Conn)) error {
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	for {
		c, err := ln.Accept()
		switch {
		case err == nil:
			go handle(c)
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, net.ErrClosed):
			return err
		default:
			slog.Warn("accept", "addr", ln.Addr(), "err", err)
			time.Sleep(100 * time.Millisecond)
		}
	}
}
