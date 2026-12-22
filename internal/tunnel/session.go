package tunnel

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

var yamuxConfig = func() *yamux.Config {
	c := yamux.DefaultConfig()
	// Keeps NAT mappings and the NLB's 350 s idle timeout open (T5).
	c.KeepAliveInterval = 30 * time.Second
	c.LogOutput = io.Discard
	return c
}()

// ServerSession runs the accepting (hub) side of a yamux session over conn.
func ServerSession(conn net.Conn) (*yamux.Session, error) {
	return yamux.Server(conn, yamuxConfig)
}

// ClientSession runs the dialling (edge or peer) side of a yamux session over conn.
func ClientSession(conn net.Conn) (*yamux.Session, error) {
	return yamux.Client(conn, yamuxConfig)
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
