//go:build !linux

package podway

import (
	"context"
	"errors"
	"net"
)

func listen(context.Context, uint16) (*net.TCPListener, error) { return nil, errors.ErrUnsupported }

func openHost(Config) (host, error) { return nil, errors.ErrUnsupported }
