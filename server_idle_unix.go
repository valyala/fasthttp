//go:build unix

package fasthttp

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
)

// errWouldBlock is what idleWaiter.Read returns to its bufio.Reader when the
// connection has nothing to read yet. The reader hands it on to idleWaiter.try
// and nobody else gets to see it.
var errWouldBlock = errors.New("fasthttp: read would block")

// idleWaiter waits for the next request on a connection without holding the
// read buffer, the write buffer and the RequestCtx the connection is served
// with while nothing has arrived.
//
// A blocking Read takes its destination when it is called, so a connection
// that waits for its next request in bufio.Reader.Peek keeps a read buffer
// for as long as it is idle, and with it the write buffer and the RequestCtx
// its goroutine holds. On a server with many keep-alive connections that is
// most of its memory, and since every connection then parses its requests
// in buffers of its own, it is also memory the CPU caches hold little of.
//
// idleWaiter reads the connection's descriptor itself instead, through
// syscall.RawConn. The first attempt goes straight into the read buffer, as
// the one Peek makes does. Only if the kernel reports that nothing is there
// are the buffers and the RequestCtx returned to their pools, and the
// goroutine then parks in the network poller holding none of them. Once the
// descriptor is readable they are taken from the pools again and the read is
// repeated. A request that is already there costs the one read it always
// did, and one that has to be waited for the same two.
//
// A server waits this way once it has idleReleaseMinConns connections, and
// with ReduceMemoryUsage whatever their number.
//
// idleWaiter is also the io.Reader the connection's bufio.Reader reads from.
// Outside of wait it passes reads on to the connection.
type idleWaiter struct {
	s  *Server
	c  net.Conn
	rc syscall.RawConn

	// tryRead is the method value w.try, bound once so that wait doesn't
	// allocate a closure for every request.
	tryRead func(fd uintptr) bool

	// What the serving goroutine holds for the connection. wait takes them
	// over and hands them back, possibly as other instances.
	ctx *RequestCtx
	br  *bufio.Reader
	bw  *bufio.Writer

	// err is what the attempt that ended wait returned.
	err error

	// fd is the connection's descriptor while a callback of rc.Read runs.
	// nonblock tells Read to read it directly, once, and wouldBlock is
	// what Read found if nothing was there.
	fd         int
	nonblock   bool
	wouldBlock bool
}

// newIdleWaiter returns an idleWaiter for c, or nil if c isn't a connection
// whose descriptor can be read directly.
//
// Only the stream connections of package net qualify, by their exact type.
// A type that embeds one of them has a SyscallConn method as well, but may
// read through a Read of its own, which reading the descriptor would skip.
func newIdleWaiter(s *Server, c net.Conn) *idleWaiter {
	raw := c
	if pic, ok := c.(*perIPConn); ok {
		// The server's own wrapper only counts the connection.
		raw = pic.Conn
	}
	var sc syscall.Conn
	switch v := raw.(type) {
	case *net.TCPConn:
		sc = v
	case *net.UnixConn:
		// A read of zero bytes means end of file on a stream only.
		if addr, ok := v.LocalAddr().(*net.UnixAddr); !ok || addr == nil || addr.Net != "unix" {
			return nil
		}
		sc = v
	default:
		return nil
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return nil
	}
	w := &idleWaiter{s: s, c: c, rc: rc}
	w.tryRead = w.try
	return w
}

// wait returns once br holds the first byte of the next request, or with the
// error that kept it from arriving: io.EOF if the client closed the
// connection, and what Read on the connection would have returned otherwise.
//
// br may be nil. ctx, br and bw are released while the connection has
// nothing to read, and the returned ones replace them. The returned ctx is
// never nil. The returned br is nil if wait failed while it held none.
func (w *idleWaiter) wait(
	ctx *RequestCtx, br *bufio.Reader, bw *bufio.Writer,
) (*RequestCtx, *bufio.Reader, *bufio.Writer, error) {
	if br != nil {
		if br.Buffered() > 0 {
			return ctx, br, bw, nil
		}
		// br is empty, so this only makes it read through w, whatever
		// it read from before.
		br.Reset(w)
	}
	w.ctx, w.br, w.bw, w.err = ctx, br, bw, nil
	err := w.rc.Read(w.tryRead)
	ctx, br, bw = w.ctx, w.br, w.bw
	w.ctx, w.br, w.bw = nil, nil, nil
	if err == nil {
		err = w.err
	} else if oe, ok := err.(*net.OpError); ok && oe.Op == "raw-read" {
		// The poller gave up: the deadline passed or the connection was
		// closed. Report it as Read on the connection would have.
		oe.Op = "read"
	}
	w.err = nil
	if ctx == nil {
		ctx = w.s.acquireCtx(w.c)
	}
	return ctx, br, bw, err
}

// try is the callback of rc.Read. It makes one attempt at reading the
// descriptor and reports whether the wait is over. When it is not, the
// caller parks the goroutine until the descriptor is readable and calls try
// again.
func (w *idleWaiter) try(fd uintptr) bool {
	if w.ctx == nil {
		w.ctx = w.s.acquireCtx(w.c)
	}
	if w.br == nil {
		w.br = w.s.acquireReaderFrom(w)
	}

	w.fd = int(fd) // #nosec G115
	w.nonblock = true
	w.wouldBlock = false
	_, err := w.br.Peek(1)
	w.nonblock = false
	if !w.wouldBlock {
		w.err = err
		return true
	}

	// Nothing to read. Leave the buffers and the context to the connections
	// that have something to do for as long as this one waits.
	releaseReader(w.s, w.br)
	w.br = nil
	if w.bw != nil && w.bw.Buffered() == 0 {
		releaseWriter(w.s, w.bw)
		w.bw = nil
	}
	w.s.releaseIdleCtx(w.ctx)
	w.ctx = nil
	return false
}

// releaseIdleCtx is releaseCtx for a context the serve loop holds between
// two requests: one it has just acquired, or one whose request and response
// it has reset after serving a request with them. Resetting those a second
// time is most of what releaseCtx costs, and a connection that waits for a
// request releases its context for every one of them.
func (s *Server) releaseIdleCtx(ctx *RequestCtx) {
	if ctx.timeoutResponse != nil {
		// developer sanity-check
		panic("BUG: cannot release timed out RequestCtx")
	}

	ctx.resetConn()
	s.ctxPool.Put(ctx)
}

// Read implements io.Reader for the connection's bufio.Reader.
func (w *idleWaiter) Read(p []byte) (int, error) {
	if !w.nonblock {
		return w.c.Read(p)
	}
	// One attempt for every call of try: the poller has to be asked before
	// the next one.
	w.nonblock = false
	for {
		n, err := syscall.Read(w.fd, p)
		switch err {
		case nil:
			if n == 0 {
				return 0, io.EOF
			}
			return n, nil
		case syscall.EINTR:
			continue
		case syscall.EAGAIN:
			w.wouldBlock = true
			return 0, errWouldBlock
		default:
			// What Read on the connection returns for it.
			oe := &net.OpError{
				Op:     "read",
				Source: w.c.LocalAddr(),
				Addr:   w.c.RemoteAddr(),
				Err:    os.NewSyscallError("read", err),
			}
			if oe.Source != nil {
				oe.Net = oe.Source.Network()
			}
			return 0, oe
		}
	}
}
