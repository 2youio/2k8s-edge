// Package redirect sends what this host dials at the shared kubelet port of the edge nodes to a
// local port, by an nftables rule, and tells the listener there which address was dialled.
package redirect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// Config is one redirect.
type Config struct {
	// Port is the one dialled, at any address, by this host's processes; what pods or other hosts
	// send is left alone. To is the port on this host's loopback that gets the connections instead.
	Port, To uint16
}

// Banner is all that a connection to a loopback address and Config.Port gets: no node has such an
// address, so it shows whether the redirect works.
const Banner = "2k8s-hub\n"

// Validate reports what is wrong with c.
func (c Config) Validate() error {
	if c.Port == c.To {
		return fmt.Errorf("port %d cannot be redirected to itself", c.Port)
	}
	return nil
}

// Loopbacks returns this host's loopback addresses: 127.0.0.1, and ::1 if it has IPv6.
func Loopbacks() []string {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return []string{"127.0.0.1"}
	}
	_ = ln.Close()
	return []string{"127.0.0.1", "::1"}
}

// Listen returns the listeners for what is redirected, that of IPv6 only if the host has it.
func Listen(port uint16) ([]net.Listener, error) {
	var lns []net.Listener
	for _, host := range Loopbacks() {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, fmt.Sprint(port)))
		if err != nil {
			for _, l := range lns {
				_ = l.Close()
			}
			return nil, err
		}
		lns = append(lns, ln)
	}
	return lns, nil
}

// Probe tells why what this host dials at port does not arrive at the hub, by the IP version of host,
// one of Loopbacks.
func Probe(ctx context.Context, host string, port uint16) error {
	d := net.Dialer{Deadline: time.Now().Add(3 * time.Second)}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		return cause(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(d.Deadline)
	b := make([]byte, len(Banner))
	if _, err := io.ReadFull(c, b); err != nil {
		return cause(err)
	}
	if string(b) != Banner {
		return errors.New("something else answers there")
	}
	return nil
}

// cause is err without the addresses, of which the local one is another each time.
func cause(err error) error {
	if op, ok := errors.AsType[*net.OpError](err); ok {
		return op.Err
	}
	return err
}
