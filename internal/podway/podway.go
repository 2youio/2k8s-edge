// Package podway brings what this host's processes, such as kube-apiserver, dial at pods of edge nodes
// to 2k8s-hub on the same host. kube-proxy may have translated a Service's address to the pod's before,
// and a connection is translated only once: so it is not redirected, but routed to a socket here.
package podway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// Config is what the hub and the process with the rights on the host must have alike.
type Config struct {
	// Ranges hold the podCIDRs of edge nodes, and no other addresses but those of core nodes'
	// podCIDRs. Without any all of this is off.
	Ranges []netip.Prefix
	// Port is where the connections arrive, on this host's loopback.
	Port uint16
	// Socket is the path at which the hub asks for them.
	Socket string
}

// ParseRanges reads a comma-separated list of IPv4 ranges.
func ParseRanges(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, err
		}
		if a := p.Addr(); !a.Is4() || p != p.Masked() || p.Bits() < 8 || !a.IsGlobalUnicast() {
			return nil, fmt.Errorf("%s is not an IPv4 range of pods", f)
		}
		if slices.ContainsFunc(out, p.Overlaps) {
			return nil, fmt.Errorf("%s overlaps another range", f)
		}
		out = append(out, p)
	}
	return out, nil
}

// Probe is where the hub answers itself, to show that connections arrive: the IPv4 dummy address of
// RFC 7600, which no machine has.
func (c Config) Probe() netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 0, 8}), c.Port)
}

// Holds reports whether p is within the ranges.
func (c Config) Holds(p netip.Prefix) bool {
	return slices.ContainsFunc(c.Ranges, func(r netip.Prefix) bool { return r.Overlaps(p) && r.Bits() <= p.Bits() })
}

// host is the network of this host. Only the process with the rights has one.
type host interface {
	// set makes these the podCIDRs whose addresses lead here.
	set(cidrs []netip.Prefix) error
	close() error
}

// Run keeps the way open until ctx ends; ready is called once it is. It needs NET_ADMIN. It gives its
// listener to the hub that asks at Socket, and takes the podCIDRs from it, those within Ranges.
// While there is no hub, connections end at once.
func Run(ctx context.Context, c Config, ready func()) error {
	ln, err := listen(ctx, c.Port)
	if err != nil {
		return err
	}
	defer ln.Close()
	h, err := openHost(c)
	if err != nil {
		return err
	}
	defer func() {
		if err := h.close(); err != nil {
			slog.Error("the way to edge pods is not all removed from the host", "err", err)
		}
	}()
	return c.serve(ctx, ln, h, ready)
}

func (c Config) serve(ctx context.Context, ln *net.TCPListener, h host, ready func()) error {
	if err := os.Remove(c.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	us, err := net.Listen("unix", c.Socket)
	if err != nil {
		return err
	}
	defer us.Close()
	// The group is the hub's, by the volume.
	if err := os.Chmod(c.Socket, 0o660); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = us.Close() })()
	refuse := newRefuser(ln)
	defer refuse.stop()
	ready()
	for { // one hub at a time: the last one's end is seen before the next one's start
		conn, err := us.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		refuse.stop()
		err = c.serveHub(ctx, conn.(*net.UnixConn), ln, h)
		slog.Warn("2k8s-hub is gone: edge pods cannot be reached from this host until it is back", "err", err)
		if _, ok := errors.AsType[hostError](err); ok { // to begin anew: what the host has is not known
			return err
		}
		refuse.start()
	}
}

// serveHub gives a hub the listener, and does what it says until it is gone.
func (c Config) serveHub(ctx context.Context, conn *net.UnixConn, ln *net.TCPListener, h host) error {
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	rc, err := ln.SyscallConn()
	if err != nil {
		return err
	}
	var werr error
	if err := errors.Join(rc.Control(func(fd uintptr) { // not File, which would make it blocking
		_, _, werr = conn.WriteMsgUnix([]byte{0}, unix.UnixRights(int(fd)), nil)
	}), werr); err != nil {
		return err
	}
	dec := json.NewDecoder(conn)
	for {
		var cidrs []netip.Prefix
		if err := dec.Decode(&cidrs); err != nil {
			return err
		}
		// The hub talks to edges: it does not get more than the ranges.
		cidrs = slices.DeleteFunc(cidrs, func(p netip.Prefix) bool { return !c.Holds(p) })
		if err := h.set(cidrs); err != nil {
			return hostError{fmt.Errorf("nftables: %w", err)}
		}
		if err := json.NewEncoder(conn).Encode(len(cidrs)); err != nil {
			return err
		}
	}
}

// hostError is a change of the host that failed.
type hostError struct{ error }

// refuser ends the connections that arrive while no hub takes them.
type refuser struct {
	ln   *net.TCPListener
	done chan struct{} // nil while stopped
}

func newRefuser(ln *net.TCPListener) *refuser {
	r := &refuser{ln: ln}
	r.start()
	return r
}

func (r *refuser) start() {
	done := make(chan struct{})
	r.done = done
	_ = r.ln.SetDeadline(time.Time{})
	go func() {
		defer close(done)
		for {
			c, err := r.ln.Accept()
			if err != nil {
				return
			}
			tunnel.Reset(c)
		}
	}()
}

func (r *refuser) stop() {
	if r.done != nil {
		_ = r.ln.SetDeadline(time.Unix(1, 0))
		<-r.done
		r.done = nil
	}
}

// Ask gets the listener at Socket, and calls serve with it and with a func that tells the podCIDRs,
// for one call at a time.
// When the other end is gone it closes the listener, and asks again until ctx ends.
func (c Config) Ask(ctx context.Context, log *slog.Logger, serve func(ctx context.Context, ln net.Listener, tell func([]netip.Prefix) error) error) {
	tunnel.Retry(ctx, tunnel.Backoff{Min: 200 * time.Millisecond, Max: 5 * time.Second}, func(ctx context.Context, up func()) error {
		return c.ask(ctx, log, up, serve)
	}, func(err error, d time.Duration) {
		log.Warn("edge pods cannot be reached from this host: see the container redirect", "err", err, "retry_in", d)
	})
}

func (c Config) ask(ctx context.Context, log *slog.Logger, up func(), serve func(context.Context, net.Listener, func([]netip.Prefix) error) error) error {
	nc, err := (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return err
	}
	conn := nc.(*net.UnixConn)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	ln, err := receiveListener(conn)
	if err != nil {
		return err
	}
	defer ln.Close()
	up()
	type answer struct {
		n   int // of podCIDRs taken
		err error
	}
	answers := make(chan answer, 1)
	go func() {
		defer cancel()
		dec := json.NewDecoder(conn)
		for {
			var a answer
			a.err = dec.Decode(&a.n)
			select {
			case answers <- a:
			case <-ctx.Done():
			}
			if a.err != nil {
				return
			}
		}
	}()
	return serve(ctx, ln, func(cidrs []netip.Prefix) error {
		if err := json.NewEncoder(conn).Encode(cidrs); err != nil {
			return err
		}
		select {
		case a := <-answers:
			if errors.Is(a.err, io.EOF) {
				return errors.New("the container redirect does not take the podCIDRs, or has ended")
			}
			if left := len(cidrs) - a.n; a.err == nil && left > 0 {
				log.Error("pods of some edge nodes cannot be reached: the container redirect has another --pod-ranges", "nodes", left)
			}
			return a.err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func receiveListener(conn *net.UnixConn) (net.Listener, error) {
	b, oob := make([]byte, 1), make([]byte, unix.CmsgSpace(4))
	_ = conn.SetReadDeadline(time.Now().Add(tunnel.HandshakeTimeout))
	_, n, _, _, err := conn.ReadMsgUnix(b, oob)
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Time{})
	msgs, err := unix.ParseSocketControlMessage(oob[:n])
	if err != nil {
		return nil, err
	}
	if len(msgs) != 1 {
		return nil, errors.New("no listener came")
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fds[0]), "edge pods")
	defer f.Close()
	return net.FileListener(f)
}
