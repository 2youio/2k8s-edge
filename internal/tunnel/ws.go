package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"

	"github.com/coder/websocket"
)

// Path is the tunnel's HTTP path; Subprotocol its WebSocket subprotocol.
const (
	Path        = "/tunnel"
	Subprotocol = "2k8s-tunnel.v1"
)

// ErrUnauthorized is a hub's refusal of the credentials.
var ErrUnauthorized = errors.New("the hub refuses the credentials (401)")

// Upgrade turns an HTTP request into the tunnel's byte stream.
func Upgrade(w http.ResponseWriter, r *http.Request) (net.Conn, error) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{Subprotocol}})
	if err != nil {
		return nil, err
	}
	if c.Subprotocol() != Subprotocol {
		_ = c.Close(websocket.StatusPolicyViolation, "subprotocol "+Subprotocol+" required")
		return nil, fmt.Errorf("client did not offer subprotocol %s", Subprotocol)
	}
	return websocket.NetConn(context.Background(), c, websocket.MessageBinary), nil
}

// DialOptions configures DialWebSocket.
type DialOptions struct {
	URL       string // wss://host:port/tunnel
	TLSConfig *tls.Config
	// Proxy picks an HTTP proxy, as http.Transport.Proxy; nil means none.
	Proxy func(*http.Request) (*url.URL, error)
}

// DialWebSocket opens the tunnel's byte stream to a hub, sending the bearer
// token unless it is empty.
func DialWebSocket(ctx context.Context, o DialOptions, token string) (net.Conn, error) {
	tr := &http.Transport{TLSClientConfig: o.TLSConfig, Proxy: o.Proxy}
	defer tr.CloseIdleConnections()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	c, resp, err := websocket.Dial(ctx, o.URL, &websocket.DialOptions{
		HTTPClient:   &http.Client{Transport: tr},
		HTTPHeader:   hdr,
		Subprotocols: []string{Subprotocol},
	})
	if err != nil {
		if resp != nil {
			if resp.StatusCode == http.StatusUnauthorized {
				return nil, fmt.Errorf("dial %s: %w", o.URL, ErrUnauthorized)
			}
			return nil, fmt.Errorf("dial %s: %s: %w", o.URL, resp.Status, err)
		}
		return nil, fmt.Errorf("dial %s: %w", o.URL, err)
	}
	if c.Subprotocol() != Subprotocol {
		_ = c.CloseNow()
		return nil, fmt.Errorf("hub did not accept subprotocol %s", Subprotocol)
	}
	// The net.Conn outlives ctx, which only bounds the handshake.
	return websocket.NetConn(context.Background(), c, websocket.MessageBinary), nil
}
