package fasthttp

import (
	"bufio"
	"bytes"
	"io"
	"slices"
	"sync"

	"github.com/valyala/bytebufferpool"
)

type bodyStreamHeader interface {
	ContentLength() int
	ReadTrailer(r *bufio.Reader) error
}

type requestStream struct {
	header bodyStreamHeader
	// prefetchedMu guards prefetchedBytes: a handler may replace the request
	// body, which moves them (see clonePrefetchedBytes), while another goroutine
	// reads the stream.
	prefetchedMu    sync.Mutex
	prefetchedBytes bytes.Reader
	// prefetchedRead is set once nothing is left of prefetchedBytes, for the
	// goroutine that reads the stream to go on without the lock.
	prefetchedRead bool
	// prefetchedCloned is set once clonePrefetchedBytes has moved them to
	// prefetchedCopy, which is kept for the next request that the stream serves.
	prefetchedCloned bool
	prefetchedCopy   []byte
	// body is the request body buffer holding prefetchedBytes, once the
	// request has let go of it while the server still has to drain the
	// stream. It goes back to the pool when the stream is released.
	body           *bytebufferpool.ByteBuffer
	reader         *bufio.Reader
	contentLength  int
	totalBytesRead int
	chunkLeft      int
	chunkOverhead  int
	eof            bool
	// The server still drains this stream even if a handler passes it to another request.
	serverOwned bool
	// releaseOnClose is set on a response stream, which is released when the
	// response body is closed. A request stream is instead released by the
	// server loop once it has drained what the handler left unread, so a
	// response body streaming from it must not release it.
	releaseOnClose bool
	// failed is set once a Read returns an error other than io.EOF. The
	// stream is then at an unknown offset in the body, so the connection can't
	// be reused, and a later Read that happens to succeed doesn't change that.
	// The server loop owns the stream, so a handler resetting the request
	// can't clear it.
	failed bool
}

func (rs *requestStream) Read(p []byte) (int, error) {
	n, err := rs.read(p)
	if err == io.EOF && rs.truncated() {
		err = io.ErrUnexpectedEOF
	}
	if err != nil && err != io.EOF {
		rs.failed = true
	}
	return n, err
}

func (rs *requestStream) read(p []byte) (int, error) {
	if rs.reader == nil {
		panic("BUG: reading released body stream")
	}

	// The stream is terminal once the body has ended. Without this, a chunked
	// stream re-enters parseChunkSize on the next Read and blocks waiting for a
	// chunk header that is never coming: a keep-alive connection stays open
	// after the body ends, so nothing wakes the read. Any caller that reads a
	// streamed body to EOF and then reads again - draining before release is the
	// common case - would park a goroutine and never release the connection.
	if rs.eof {
		return 0, io.EOF
	}

	var (
		n   int
		err error
	)
	contentLength := rs.contentLength
	if contentLength == -1 {
		if rs.chunkLeft == 0 {
			chunkSize, err := parseChunkSize(rs.reader, &rs.chunkOverhead)
			if err != nil {
				// The peer closed before the last chunk, so the body is truncated.
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return 0, err
			}
			if chunkSize == 0 {
				err = rs.header.ReadTrailer(rs.reader)
				if err != nil {
					if err == io.EOF {
						return 0, ErrBrokenChunk{error: io.ErrUnexpectedEOF}
					}
					return 0, err
				}
				rs.eof = true
				return 0, io.EOF
			}
			rs.chunkLeft = chunkSize
		}
		bytesToRead := min(rs.chunkLeft, len(p))
		n, err = rs.reader.Read(p[:bytesToRead])
		rs.totalBytesRead += n
		rs.chunkLeft -= n
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if err == nil && rs.chunkLeft == 0 {
			err = readCrLf(rs.reader)
		}
		return n, err
	}
	if rs.totalBytesRead == contentLength {
		rs.eof = true
		return 0, io.EOF
	}
	if n := rs.readPrefetched(p); n > 0 {
		rs.totalBytesRead += n
		if rs.totalBytesRead == contentLength {
			rs.eof = true
			return n, io.EOF
		}
		return n, nil
	}
	left := contentLength - rs.totalBytesRead
	if left > 0 && len(p) > left {
		p = p[:left]
	}
	n, err = rs.reader.Read(p)
	rs.totalBytesRead += n
	if err != nil {
		if err == io.EOF {
			rs.eof = true
		}
		return n, err
	}

	if rs.totalBytesRead == contentLength {
		rs.eof = true
		err = io.EOF
	}
	return n, err
}

// readPrefetched reads from prefetchedBytes, and returns 0 if nothing is left.
func (rs *requestStream) readPrefetched(p []byte) int {
	if rs.prefetchedRead {
		return 0
	}
	rs.prefetchedMu.Lock()
	n, _ := rs.prefetchedBytes.Read(p)
	rs.prefetchedRead = rs.prefetchedBytes.Len() == 0
	rs.prefetchedMu.Unlock()
	return n
}

// truncated reports whether a fixed-length body ended before Content-Length
// bytes of it were read.
func (rs *requestStream) truncated() bool {
	return rs.eof && rs.contentLength >= 0 && rs.totalBytesRead < rs.contentLength
}

// bodyOverflows reports whether more than limit bytes of a known-length body
// are still unread. A chunked body has no declared length, so it always
// returns false and is drained best-effort by discard instead. The framing
// comes from contentLength captured when the stream was created, so a handler
// mutating the request header cannot change the answer.
func (rs *requestStream) bodyOverflows(limit int) bool {
	return rs.contentLength >= 0 && rs.contentLength-rs.totalBytesRead > limit
}

// discard reports whether the unread body fits the server's drain limit
// and has been consumed, leaving the reader at the next request.
func (rs *requestStream) discard() bool {
	if rs.bodyOverflows(maxUnreadStreamBodySize) {
		return false
	}
	if rs.contentLength >= 0 {
		// The connection is already past the prefetched bytes.
		if n := rs.prefetchedBytes.Len(); n != 0 {
			rs.totalBytesRead += n
			rs.prefetchedBytes.Reset(nil)
		}
		if rs.totalBytesRead == rs.contentLength {
			rs.eof = true
			return true
		}
		// Read already stops at the declared length.
		_, err := io.Copy(io.Discard, rs)
		return err == nil
	}
	// A chunked body needs the extra byte to distinguish an exact fit.
	_, err := copyZeroAllocWithLimit(io.Discard, rs, maxUnreadStreamBodySize)
	return err == nil
}

// clonePrefetchedBytes gives the requestStream its own independent copy of what is
// left of prefetchedBytes, so that the request body buffer they are in can be used
// for other bytes, or by another goroutine than the one that reads the stream.
func (rs *requestStream) clonePrefetchedBytes() {
	if rs.prefetchedCloned {
		return
	}
	rs.prefetchedCloned = true
	rs.prefetchedMu.Lock()
	defer rs.prefetchedMu.Unlock()
	if n := rs.prefetchedBytes.Len(); n > 0 {
		rs.prefetchedCopy = slices.Grow(rs.prefetchedCopy[:0], n)[:n]
		_, _ = rs.prefetchedBytes.Read(rs.prefetchedCopy)
		rs.prefetchedBytes.Reset(rs.prefetchedCopy)
	}
}

func acquireRequestStream(b *bytebufferpool.ByteBuffer, r *bufio.Reader, h bodyStreamHeader) *requestStream {
	rs := requestStreamPool.Get().(*requestStream) //nolint:forcetypeassert
	rs.init(b, r, h, h.ContentLength())
	return rs
}

func (rs *requestStream) init(b *bytebufferpool.ByteBuffer, r *bufio.Reader, h bodyStreamHeader, length int) {
	rs.prefetchedBytes.Reset(b.B)
	rs.reader = r
	rs.header = h
	rs.contentLength = length
}

func acquireResponseStream(b *bytebufferpool.ByteBuffer, r *bufio.Reader, h bodyStreamHeader) *requestStream {
	rs := acquireRequestStream(b, r, h)
	rs.releaseOnClose = true
	return rs
}

func releaseRequestStream(rs *requestStream) {
	rs.prefetchedBytes.Reset(nil)
	rs.prefetchedRead = false
	rs.prefetchedCloned = false
	if rs.body != nil {
		requestBodyPool.Put(rs.body)
		rs.body = nil
	}
	rs.totalBytesRead = 0
	rs.chunkLeft = 0
	rs.chunkOverhead = 0
	rs.reader = nil
	rs.failed = false
	rs.header = nil
	rs.contentLength = 0
	rs.eof = false
	rs.serverOwned = false
	rs.releaseOnClose = false
	requestStreamPool.Put(rs)
}

var requestStreamPool = sync.Pool{
	New: func() any {
		return &requestStream{}
	},
}
