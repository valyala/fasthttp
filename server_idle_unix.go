//go:build unix

package fasthttp

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
)

// errWouldBlock is what idleWaiter.Read returns to its bufio.Reader when the
// connection has nothing to read yet. The reader passes it on to
// idleWaiter.try, and it goes no further.
var errWouldBlock = errors.New("fasthttp: read would block")

// idleWaiter waits for the next request on a connection without holding the
// connection's read buffer, write buffer and RequestCtx while nothing has
// arrived.
//
// A blocking Read needs its destination buffer when it is called, so a
// connection that waits for its next request in bufio.Reader.Peek keeps its
// read buffer for as long as it is idle, along with the write buffer and the
// RequestCtx its goroutine holds. On a server with many keep-alive
// connections that is most of the server's memory. Every connection also
// parses its requests in buffers of its own, and the CPU caches hold few of
// those.
//
// idleWaiter reads the connection's descriptor itself, through
// syscall.RawConn. Its first attempt reads straight into the read buffer,
// just as Peek's would. Only if the kernel reports that nothing is there
// does it return the buffers and the RequestCtx to their pools, and the
// goroutine then parks in the network poller holding none of them. Once the
// descriptor is readable, idleWaiter takes them from the pools again and
// repeats the read. The number of reads doesn't change: one for a request
// that is already there, two for a request that has to be waited for.
//
// A server waits this way once its count of open connections reaches
// idleReleaseMinConns, or at any number of connections with
// ReduceMemoryUsage.
//
// idleWaiter is also the io.Reader that the connection's bufio.Reader reads
// from. Outside of wait it passes reads through to the connection.
//
// An idleWaiter serves one connection at a time and goes back to
// idleWaiterPool with release once that connection has been served.
type idleWaiter struct {
	s  *Server
	c  net.Conn
	rc syscall.RawConn

	// tryRead is the method value w.try, bound when w is allocated. Neither
	// a request nor a connection that reuses w allocates a closure for it.
	tryRead func(fd uintptr) bool

	// ctx, br and bw are what the serving goroutine holds for the
	// connection. wait takes them over and hands them back, possibly as
	// different instances.
	ctx *RequestCtx
	br  *bufio.Reader
	bw  *bufio.Writer

	// err is the result of the read attempt that ended wait.
	err error

	// fd is the connection's descriptor, valid while a callback of rc.Read
	// runs. nonblock tells Read to read fd directly, once. wouldBlock
	// reports that this read found nothing.
	fd         int
	nonblock   bool
	wouldBlock bool
}

// newIdleWaiter returns an idleWaiter for c, or nil if c isn't a connection
// whose descriptor can be read directly.
//
// Only package net's own stream connections qualify, and only by their
// exact type. A type that embeds one of them also has a SyscallConn method,
// but it may define its own Read, which reading the descriptor would bypass.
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
		// A zero-byte read means end of file only on a stream socket.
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
	w, _ := idleWaiterPool.Get().(*idleWaiter)
	if w == nil {
		w = &idleWaiter{}
		w.tryRead = w.try
	}
	w.s, w.c, w.rc = s, c, rc
	return w
}

// idleWaiterPool holds the idleWaiters of connections that have been served,
// each with its tryRead still bound, for newIdleWaiter to reuse. An
// idleWaiter keeps nothing of the server it was used by, so servers share
// the pool.
var idleWaiterPool sync.Pool

// release returns w to idleWaiterPool for another connection to use.
//
// Nothing may read through w afterwards. A bufio.Reader that wait has
// returned reads through w, so w must not be released while anything other
// than the reader pool still holds that reader: a hijack handler, say, or a
// handler that outlived its request.
func (w *idleWaiter) release() {
	w.s, w.c, w.rc = nil, nil, nil
	w.ctx, w.br, w.bw, w.err = nil, nil, nil, nil
	w.fd, w.nonblock, w.wouldBlock = 0, false, false
	idleWaiterPool.Put(w)
}

// wait returns once br holds the first byte of the next request, or with the
// error that kept it from arriving: io.EOF if the client closed the
// connection, otherwise the error that Read on the connection would have
// returned.
//
// br may be nil. wait releases ctx, br and bw while the connection has
// nothing to read, so use the returned ones in their place. The returned ctx
// is never nil. The returned br is nil if wait failed while it held no
// reader.
func (w *idleWaiter) wait(
	ctx *RequestCtx, br *bufio.Reader, bw *bufio.Writer,
) (*RequestCtx, *bufio.Reader, *bufio.Writer, error) {
	if br != nil {
		if br.Buffered() > 0 {
			return ctx, br, bw, nil
		}
		// br is empty, so Reset only makes it read through w, whatever it
		// read from before.
		br.Reset(w)
	}
	w.ctx, w.br, w.bw, w.err = ctx, br, bw, nil
	err := w.rc.Read(w.tryRead)
	ctx, br, bw = w.ctx, w.br, w.bw
	w.ctx, w.br, w.bw = nil, nil, nil
	if err == nil {
		err = w.err
	} else if oe, ok := err.(*net.OpError); ok && oe.Op == "raw-read" {
		// The poller gave up because the deadline passed or the connection
		// was closed. Report that the way Read on the connection would.
		oe.Op = "read"
	}
	w.err = nil
	if ctx == nil {
		ctx = w.s.acquireCtx(w.c)
	}
	return ctx, br, bw, err
}

// try is the callback passed to rc.Read. It makes one attempt to read the
// descriptor and reports whether the wait is over. If it isn't, rc.Read
// parks the goroutine until the descriptor is readable and calls try again.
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

	// Nothing to read. Release the buffers and the context so that busy
	// connections can use them while this one waits.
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
// two requests. Such a context has either just been acquired or had its
// Request and Response reset after the previous request, so releaseIdleCtx
// doesn't reset them again. That second reset is most of what releaseCtx
// costs, and a waiting connection releases its context once per request.
func (s *Server) releaseIdleCtx(ctx *RequestCtx) {
	if ctx.timeoutResponse.Load() != nil {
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
	// Make only one attempt per call of try: the poller has to be asked
	// before the next one.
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
			// Return the same error that Read on the connection would.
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
