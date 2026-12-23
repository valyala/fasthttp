//go:build !unix

package fasthttp

import (
	"bufio"
	"net"
)

// idleWaiter waits for a request without holding its connection's buffers.
// That takes a non-blocking read of the connection's descriptor, which is
// not available here. See server_idle_unix.go.
type idleWaiter struct{}

// newIdleWaiter always returns nil here: no connection supports idleWaiter.
func newIdleWaiter(*Server, net.Conn) *idleWaiter { return nil }

func (*idleWaiter) wait(
	*RequestCtx, *bufio.Reader, *bufio.Writer,
) (*RequestCtx, *bufio.Reader, *bufio.Writer, error) {
	panic("BUG: there is no idleWaiter on this platform")
}

func (*idleWaiter) release() {
	panic("BUG: there is no idleWaiter on this platform")
}
