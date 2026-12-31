package fasthttp

import (
	"bufio"
	"errors"
	"io"
	"sync"
)

const (
	smallCopyBufSize = 4 * 1024
	largeCopyBufSize = 32 * 1024

	// A large buffer has room for the framing around a chunk of its data:
	// the size in hex digits with a CRLF in front, and a CRLF behind.
	chunkHeadSize = len("8000\r\n")
	chunkTailSize = len("\r\n")
)

// copyBuf is the pooled buffer that a stream is copied through.
//
// It is a small one at first. A stream that fills it has more to give than
// fits, so what follows is read into a large one, which saves most of the
// system calls of a long stream. A read that doesn't fill the large one brings
// the small one back: the stream may wait for its source in the next Read, and
// many such streams at a time shouldn't hold a large buffer each.
type copyBuf struct {
	b     []byte // To read into.
	fixed bool   // Don't change the size.

	pooled any // The buffer as its pool holds it, so that Put doesn't allocate.
	pool   *sync.Pool
}

var (
	smallCopyBufPool = &sync.Pool{New: func() any {
		return make([]byte, smallCopyBufSize)
	}}
	largeCopyBufPool = &sync.Pool{New: func() any {
		return make([]byte, chunkHeadSize+largeCopyBufSize+chunkTailSize)
	}}
)

// acquire takes a buffer from pool.
func (c *copyBuf) acquire(pool *sync.Pool) {
	c.pool, c.pooled = pool, pool.Get()
	c.b = c.pooled.([]byte) //nolint:forcetypeassert
	if pool == largeCopyBufPool {
		c.b = c.b[chunkHeadSize : len(c.b)-chunkTailSize]
	}
}

// release puts the buffer back. It isn't deferred by the callers: after a
// panic the stream may still write to the buffer.
func (c *copyBuf) release() {
	c.pool.Put(c.pooled)
	c.b, c.pooled = nil, nil
}

// resize picks the buffer for the next read. The last one returned n bytes.
func (c *copyBuf) resize(n int) {
	if c.fixed {
		return
	}
	pool := smallCopyBufPool
	if n == len(c.b) {
		pool = largeCopyBufPool
	}
	if pool != c.pool {
		c.release()
		c.acquire(pool)
	}
}

// writeChunk writes the first n bytes that were read as a chunk. It frames a
// large one in place, so that w can pass it on in one piece without copying it.
func (c *copyBuf) writeChunk(w *bufio.Writer, n int) error {
	if c.pool != largeCopyBufPool {
		return writeChunkNoFlush(w, c.b[:n])
	}
	b := c.pooled.([]byte) //nolint:forcetypeassert
	start := chunkHeadSize - len(strCRLF)
	copy(b[start:], strCRLF)
	for size := n; size > 0; size >>= 4 {
		start--
		b[start] = lowerhex[size&0xf]
	}
	end := chunkHeadSize + n
	end += copy(b[end:], strCRLF)
	_, err := w.Write(b[start:end])
	return err
}

// copyChunked copies r to w in chunks, up to and including the last one. It
// flushes each chunk, except for the last bytes of the body if r returns them
// along with io.EOF: the end of the body follows them right away.
func (c *copyBuf) copyChunked(w *bufio.Writer, r io.Reader) error {
	for {
		n, err := r.Read(c.b)
		if n > 0 {
			if writeErr := c.writeChunk(w, n); writeErr != nil {
				return writeErr
			}
			if err != io.EOF {
				if flushErr := w.Flush(); flushErr != nil {
					return flushErr
				}
			}
		}
		if err == io.EOF {
			return writeChunkNoFlush(w, nil)
		}
		if err != nil {
			return err
		}
		c.resize(n)
	}
}

// copyReader is an io.LimitedReader for net.TCPConn.ReadFrom, which would copy
// from any other reader through a buffer that it allocates for this one copy.
type copyReader io.LimitedReader

func (r *copyReader) Read(p []byte) (int, error) {
	return (*io.LimitedReader)(r).Read(p)
}

func (r *copyReader) WriteTo(w io.Writer) (int64, error) {
	// The size is known, so there is no need to find out.
	pool := smallCopyBufPool
	if r.N > smallCopyBufSize {
		pool = largeCopyBufPool
	}
	buf := copyBuf{fixed: true}
	buf.acquire(pool)
	n, err := copyBuffer(w, (*io.LimitedReader)(r), &buf)
	buf.release()
	return n, err
}

// copyPooled copies src to dst through a pooled buffer.
func copyPooled(dst io.Writer, src io.Reader) (int64, error) {
	var buf copyBuf
	buf.acquire(smallCopyBufPool)
	n, err := copyBuffer(dst, src, &buf)
	buf.release()
	return n, err
}

// copyBuffer is rewritten from io.copyBuffer. We do not check if src has a
// WriteTo method, if dst has a ReadFrom method, or if buf is empty.
func copyBuffer(dst io.Writer, src io.Reader, buf *copyBuf) (written int64, err error) {
	for {
		nr, er := src.Read(buf.b)
		if nr > 0 {
			nw, ew := dst.Write(buf.b[0:nr])
			if nw < 0 || nr < nw {
				nw = 0
				if ew == nil {
					ew = errors.New("invalid write result")
				}
			}
			written += int64(nw)
			if ew != nil {
				err = ew
				break
			}
			if nr != nw {
				err = io.ErrShortWrite
				break
			}
		}
		if er != nil {
			if er != io.EOF {
				err = er
			}
			break
		}
		buf.resize(nr)
	}
	return written, err
}
