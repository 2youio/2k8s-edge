//go:build !linux

package redirect

import (
	"context"
	"errors"
	"net"
	"net/netip"
)

var errNotLinux = errors.New("only on Linux")

// Run is only for Linux.
func Run(context.Context, Config, func(bool)) error { return errNotLinux }

// OriginalDst is only for Linux.
func OriginalDst(net.Conn) (netip.AddrPort, error) { return netip.AddrPort{}, errNotLinux }
