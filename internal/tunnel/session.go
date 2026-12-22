package tunnel

import (
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

// KeepAlive keeps NAT mappings and the NLB's 350 s idle timeout open (T5).
const KeepAlive = 30 * time.Second

func yamuxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.KeepAliveInterval = KeepAlive
	c.ConnectionWriteTimeout = 10 * time.Second
	c.LogOutput = io.Discard
	return c
}

// ServerSession runs the accepting (hub) side of a yamux session over conn.
func ServerSession(conn net.Conn) (*yamux.Session, error) {
	return yamux.Server(conn, yamuxConfig())
}

// ClientSession runs the dialling (edge or peer) side of a yamux session over conn.
func ClientSession(conn net.Conn) (*yamux.Session, error) {
	return yamux.Client(conn, yamuxConfig())
}
