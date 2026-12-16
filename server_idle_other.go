//go:build !unix

package fasthttp

import (
	"bufio"
	"net"
)

// idleWaiter waits for a request without holding the buffers of its
// connection where the connection's descriptor can be read without
// blocking, which it can't be here. See server_idle_unix.go.
type idleWaiter struct{}

// newIdleWaiter returns nil: no connection can be waited for that way here.
func newIdleWaiter(*Server, net.Conn) *idleWaiter { return nil }

func (*idleWaiter) wait(
	*RequestCtx, *bufio.Reader, *bufio.Writer,
) (*RequestCtx, *bufio.Reader, *bufio.Writer, error) {
	panic("BUG: there is no idleWaiter on this platform")
}
