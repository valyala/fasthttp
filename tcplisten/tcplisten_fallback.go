//go:build plan9 || (js && wasm)

package tcplisten

import (
	"net"
)

// A dummy implementation for platforms without low-level socket support
// (js/wasm and plan9). All options are ignored and net.Listen is used.
type Config struct {
	ReusePort   bool
	DeferAccept bool
	FastOpen    bool
	Backlog     int
}

func (cfg *Config) NewListener(network, addr string) (net.Listener, error) {
	return net.Listen(network, addr)
}
