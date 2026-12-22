// Package tunnel holds the wire protocol shared by 2k8s-hub and 2k8s-kube-api:
// WebSocket over TLS carrying a yamux session, whose streams start with a header frame.
package tunnel

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

// Stream targets.
const (
	TargetAPIServer = "apiserver" // edge→core: the kube-apiserver
	TargetKubelet   = "kubelet"   // core→edge: the node's kubelet
	TargetPod       = "pod"       // core→edge: a pod of the node, at Header.Addr
	TargetControl   = "control"   // hub→hub: registry messages
)

// HandshakeTimeout bounds opening a stream, each frame of its handshake, and
// connecting to a peer hub.
const HandshakeTimeout = 10 * time.Second

// relayTimeout bounds a hop's dial to the next one; it is shorter than
// HandshakeTimeout so that the opener hears why its stream failed.
const relayTimeout = HandshakeTimeout / 2

const maxFrame = 4 << 10

// Header is the first frame of every stream.
type Header struct {
	Target string `json:"target"`
	// Node names the edge a hub→hub stream is forwarded to.
	Node string `json:"node,omitempty"`
	// Addr is the address and port of a pod.
	Addr string `json:"addr,omitempty"`
	// Expendable streams, such as metrics scrapes, are not waited for by a hub that stops.
	Expendable bool `json:"expendable,omitempty"`
}

// Reply answers a Header; an empty Error admits the stream.
type Reply struct {
	Error string `json:"error,omitempty"`
}

// ErrRefused wraps the reason a peer gave for refusing a stream.
var ErrRefused = errors.New("stream refused")

// WriteFrame writes v as JSON behind a 2-byte big-endian length.
func WriteFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return fmt.Errorf("frame of %d bytes exceeds %d", len(b), maxFrame)
	}
	buf := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(buf, uint16(len(b)))
	copy(buf[2:], b)
	_, err = w.Write(buf)
	return err
}

// ReadFrame reads a frame written by WriteFrame into v.
func ReadFrame(r io.Reader, v any) error {
	var l [2]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint16(l[:])
	if n > maxFrame {
		return fmt.Errorf("frame of %d bytes exceeds %d", n, maxFrame)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// ReadHeader reads a stream's header within HandshakeTimeout.
func ReadHeader(c net.Conn) (Header, error) {
	var h Header
	_ = c.SetReadDeadline(time.Now().Add(HandshakeTimeout))
	err := ReadFrame(c, &h)
	_ = c.SetReadDeadline(time.Time{})
	return h, err
}

// Admit tells the opener the stream is accepted.
func Admit(c net.Conn) error {
	return reply(c, Reply{})
}

func reply(c net.Conn, r Reply) error {
	_ = c.SetWriteDeadline(time.Now().Add(HandshakeTimeout))
	err := WriteFrame(c, r)
	_ = c.SetWriteDeadline(time.Time{})
	return err
}

// Refuse tells the opener why the stream is refused and closes it.
func Refuse(c net.Conn, reason string) {
	_ = reply(c, Reply{Error: reason[:min(len(reason), maxFrame/8)]})
	_ = c.Close()
}

// Open opens a stream on s, sends h and waits for the reply, at most
// HandshakeTimeout.
func Open(ctx context.Context, s *yamux.Session, h Header) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancel()
	st, err := openStream(ctx, s)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { abort(st) })
	var rep Reply
	if err = WriteFrame(st, h); err == nil {
		err = ReadFrame(st, &rep)
	}
	if !stop() { // aborted: the stream is of no use even if the reply came
		return nil, ctx.Err()
	}
	if err == nil && rep.Error != "" {
		err = fmt.Errorf("%w: %s", ErrRefused, rep.Error)
	}
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}

// openStream is s.OpenStream, which can block on a stalled link, until ctx
// ends. A stream opened too late is closed.
func openStream(ctx context.Context, s *yamux.Session) (*yamux.Stream, error) {
	type result struct {
		st  *yamux.Stream
		err error
	}
	opened := make(chan result)
	go func() {
		st, err := s.OpenStream()
		select {
		case opened <- result{st, err}:
		case <-ctx.Done():
			if err == nil {
				_ = st.Close()
			}
		}
	}()
	select {
	case r := <-opened:
		return r.st, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
