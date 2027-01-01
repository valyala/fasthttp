package reuseport

import (
	"errors"
	"net"
)

// Listen always returns ErrNoReusePort, since Plan 9 doesn't support
// SO_REUSEPORT.
func Listen(network, addr string) (net.Listener, error) {
	return nil, &ErrNoReusePort{err: errors.New("SO_REUSEPORT is not available on plan9")}
}
