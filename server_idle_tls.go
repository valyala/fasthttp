package fasthttp

import (
	"bufio"
	"net"
)

// tlsIdleReader lets the server wait for the next request on a TLS connection
// without holding the connection's read buffer, write buffer and RequestCtx,
// as idleWaiter does for connections whose descriptor it can read.
//
// The bytes of a TLS connection have to come from its Read, which needs a
// buffer when it is called. But it reads and decrypts a record as a whole, and
// keeps what doesn't fit into that buffer for the next Read. So the server
// waits with room for a single byte, and gets the rest of the record without
// another system call once it has taken a read buffer from the pool again.
//
// tlsIdleReader is also the io.Reader that the connection's bufio.Reader reads
// from, as it has the first byte of the request.
type tlsIdleReader struct {
	c net.Conn

	// first is the byte that ended the last wait, until Read has returned it
	// along with err, which the connection returned with it.
	first    [1]byte
	hasFirst bool
	err      error
}

// wait returns once br holds the first byte of the next request, or with the
// error that kept it from arriving, which is the one that Read on the
// connection has returned.
//
// br may be nil, but must not hold any bytes. wait releases ctx, br and bw, so
// use the returned ones in their place. The returned ctx is never nil. The
// returned br is nil if wait failed.
func (r *tlsIdleReader) wait(
	ctx *RequestCtx, br *bufio.Reader, bw *bufio.Writer,
) (*RequestCtx, *bufio.Reader, *bufio.Writer, error) {
	s := ctx.s
	if br != nil {
		releaseReader(s, br)
	}
	if bw != nil && bw.Buffered() == 0 {
		releaseWriter(s, bw)
		bw = nil
	}
	s.releaseIdleCtx(ctx)

	n, err := r.c.Read(r.first[:])

	ctx = s.acquireCtx(r.c)
	if n == 0 && err != nil {
		return ctx, nil, bw, err
	}
	r.hasFirst, r.err = n > 0, err
	br = s.acquireReaderFrom(r)
	if _, err = br.Peek(1); err != nil {
		releaseReader(s, br)
		return ctx, nil, bw, err
	}
	return ctx, br, bw, nil
}

// Read implements io.Reader for the connection's bufio.Reader.
func (r *tlsIdleReader) Read(p []byte) (int, error) {
	if !r.hasFirst || len(p) == 0 {
		return r.c.Read(p)
	}
	// Don't read on for the rest of p: if the record had only this byte, that
	// would wait for the next one with the deadline of the idle connection.
	p[0] = r.first[0]
	err := r.err
	r.hasFirst, r.err = false, nil
	return 1, err
}
