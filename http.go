package fasthttp

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp/internal/reqbody"
)

// SetBodySizePoolLimit sets the maximum capacity of request and response body
// buffers returned to their pools. A negative limit disables the corresponding check.
func SetBodySizePoolLimit(reqBodyLimit, respBodyLimit int) {
	atomic.StoreInt64(&requestBodyPool.limit, int64(reqBodyLimit))
	atomic.StoreInt64(&responseBodyPool.limit, int64(respBodyLimit))
}

// Request represents HTTP request.
//
// It is forbidden copying Request instances. Create new instances
// and use CopyTo instead.
//
// Request instance MUST NOT be used from concurrently running goroutines.
type Request struct {
	noCopy noCopy

	bodyStream       io.Reader
	bodyStreamWriter *fixedSizeBodyWriter
	w                requestBodyWriter
	body             *bytebufferpool.ByteBuffer

	// serverStream is the request stream the server drains and releases
	// after the handler returns. Its prefetched bytes live in body, so body
	// must stay out of the pool until then, whether or not the stream is
	// still installed as bodyStream.
	serverStream *requestStream

	multipartForm         *multipart.Form
	multipartFormBoundary string
	preParsedFormSize     int // Original body size when preReadMultipartForm parsed the form.

	postArgs     Args
	postArgsUsed int // Bytes parsed, copied or written since the postArgs buffers were last checked.
	userValues   userData

	bodyRaw []byte

	logger Logger

	uri URI

	// Request header.
	//
	// Copying Header by value is forbidden. Use pointer to Header instead.
	Header RequestHeader

	// Request timeout. Usually set by DoDeadline or DoTimeout
	// if <= 0, means not set
	timeout time.Duration

	// Keep the four flags cleared by resetSkipHeader together so the compiler
	// can reset them with a single store.
	parsedURI      bool
	parsedPostArgs bool
	bodyExposed    bool // Body may have returned a slice backed by body.

	// Used by Server to indicate the request was received on a HTTPS endpoint.
	// Client/HostClient shouldn't use this field but should depend on the uri.scheme instead.
	isTLS bool

	secureErrorLogMessage bool

	// KeepBodyBuffer controls whether the request body buffer is kept
	// across Reset() and ResetBody() calls instead of returning it to requestBodyPool.
	//
	// It is false by default. Set it to true if you want to reuse the same
	// Request instance across multiple requests, reusing the existing body
	// buffer when its capacity is sufficient (growing the body beyond capacity
	// can still allocate).
	//
	// KeepBodyBuffer adheres to the following contract:
	//   - Reset and ResetBody clear the contents but preserve the buffer and the flag.
	//   - KeepBodyBuffer bypasses SetBodySizePoolLimit, so a large buffer can stay attached
	//     until explicitly released (e.g. via ReleaseBody or ReleaseRequest).
	//   - CopyTo leaves the destination's KeepBodyBuffer setting unchanged.
	//   - ReleaseRequest clears the setting and releases the buffer to the pool.
	//   - Server contexts clear the public setting between requests.
	//   - PipelineClient.DoTimeout and DoDeadline may copy the body to keep
	//     the buffer attached to the request across timeouts.
	KeepBodyBuffer bool
	keepBodyBuffer bool

	// Used by byte-returning client helpers so body limits and retries remain
	// inside the normal buffered request path. This is deliberately not copied
	// by Request.CopyTo; it is scoped to the helper's synchronous Do call.
	forceResponseBodyBuffering bool

	// Use Host header (request.Header.SetHost) instead of the host from SetRequestURI, SetHost, or URI().SetHost
	UseHostHeader bool

	// DisableRedirectPathNormalizing disables redirect path normalization when used with DoRedirects.
	//
	// By default redirect path values are normalized, i.e.
	// extra slashes are removed, special characters are encoded.
	DisableRedirectPathNormalizing bool
}

// Response represents HTTP response.
//
// It is forbidden copying Response instances. Create new instances
// and use CopyTo instead.
//
// Response instance MUST NOT be used from concurrently running goroutines.
type Response struct {
	noCopy noCopy

	bodyStream       io.Reader
	bodyStreamWriter *fixedSizeBodyWriter

	// Remote TCPAddr from concurrently net.Conn.
	raddr net.Addr
	// Local TCPAddr from concurrently net.Conn.
	laddr net.Addr
	w     responseBodyWriter
	body  *bytebufferpool.ByteBuffer

	bodyRaw []byte

	// completionCallback is called by Reset, see SetCompletionCallback.
	completionCallback func()

	// vec backs the header and body pair handed to writev, inline so that
	// forming it costs no allocation; bufs is the slice WriteTo consumes.
	vec  [2][]byte
	bufs net.Buffers

	// Response header.
	//
	// Copying Header by value is forbidden. Use pointer to Header instead.
	Header ResponseHeader

	// Flush headers as soon as possible without waiting for first body bytes.
	// Relevant for bodyStream only.
	ImmediateHeaderFlush bool

	// StreamBody enables response body streaming while reading a response.
	// Body read errors are returned by BodyStream reads or BodyWriteTo after
	// Read or a client Do method has returned. Errors that occur after a client
	// Do method returns aren't handled by that client's retry callbacks.
	// Use SetBodyStream to set the body stream when writing a response.
	StreamBody bool

	// StreamBodyIf limits StreamBody to the responses it returns true for.
	//
	// When streaming is enabled, by StreamBody or by the client's
	// StreamResponseBody, and StreamBodyIf is set, it is called after the
	// response header has been read and before the body is. If it returns
	// true the body is streamed. If it returns false the body is read into
	// memory as if streaming were disabled: maxBodySize and the client's
	// MaxResponseBodySize apply, and the response has no body stream.
	//
	// header.ContentLength() is -1 for a chunked body and -2 for a body that
	// ends when the connection is closed. header is only valid until
	// StreamBodyIf returns.
	//
	// Read, ReadLimitBody and the client methods don't call StreamBodyIf for
	// a 1xx, 204 or 304 response, nor for any response when SkipBody is set.
	// Only the client methods know the request method, so only they also
	// skip it for a response to a HEAD request and for a 2xx response to
	// CONNECT: Read and ReadLimitBody call StreamBodyIf for these unless
	// SkipBody is set. ReadBody checks none of this, so calling it directly
	// calls StreamBodyIf for all of them. PipelineClient never calls it,
	// because it buffers every body.
	//
	// Reset clears StreamBodyIf and CopyTo doesn't copy it. The clients keep
	// it across the retries and redirects of one call.
	StreamBodyIf func(header *ResponseHeader) bool

	// Response.Read() skips reading body if set to true.
	// Use it for reading HEAD responses.
	//
	// Response.Write() skips writing body if set to true.
	// Use it for writing HEAD responses.
	SkipBody bool

	// KeepBodyBuffer controls whether the response body buffer is kept
	// across Reset() and ResetBody() calls instead of returning it to responseBodyPool.
	//
	// It is false by default. Set it to true if you want to reuse the same
	// Response instance across multiple requests, reusing the existing body
	// buffer when its capacity is sufficient (growing the body beyond capacity
	// can still allocate).
	//
	// KeepBodyBuffer adheres to the following contract:
	//   - Reset and ResetBody clear the contents but preserve the buffer and the flag.
	//   - KeepBodyBuffer bypasses SetBodySizePoolLimit, so a large buffer can stay attached
	//     until explicitly released (e.g. via ReleaseBody or ReleaseResponse).
	//   - CopyTo leaves the destination's KeepBodyBuffer setting unchanged.
	//   - ReleaseResponse clears the setting and releases the buffer to the pool.
	//   - Server contexts clear the public setting between requests.
	//   - PipelineClient.DoTimeout and DoDeadline may copy body data to preserve
	//     caller ownership across timeouts, so enabling this isn't necessarily
	//     faster for those methods.
	KeepBodyBuffer bool
	keepBodyBuffer bool

	preserveBodyBuffer    bool
	secureErrorLogMessage bool

	// headResponse and connectResponse are set by the clients when the
	// response answers a HEAD or CONNECT request. Unlike SkipBody they are
	// cleared by Reset, Read and ReadLimitBody, so they don't leak into the
	// next response read into the same Response.
	headResponse    bool
	connectResponse bool
}

// SetHost sets host for the request.
func (req *Request) SetHost(host string) {
	req.URI().SetHost(host)
}

// SetHostBytes sets host for the request.
func (req *Request) SetHostBytes(host []byte) {
	req.URI().SetHostBytes(host)
}

// Host returns the host for the given request.
func (req *Request) Host() []byte {
	return req.URI().Host()
}

// SetRequestURI sets RequestURI.
func (req *Request) SetRequestURI(requestURI string) {
	req.Header.SetRequestURI(requestURI)
	req.parsedURI = false
}

// SetRequestURIBytes sets RequestURI.
func (req *Request) SetRequestURIBytes(requestURI []byte) {
	req.Header.SetRequestURIBytes(requestURI)
	req.parsedURI = false
}

// RequestURI returns request's URI.
//
// If the request URI is absolute and contains a host, calling RequestURI after
// Host or URI may reset the parsed URI state and make a subsequent Host call
// return an empty value. Use req.URI().RequestURI() when the parsed URI and its
// host must remain available.
func (req *Request) RequestURI() []byte {
	if req.parsedURI && req.parseURI() == nil {
		requestURI := req.requestURIFromURI()
		req.SetRequestURIBytes(requestURI)
	}
	return req.Header.RequestURI()
}

// requestURIFromURI returns the request target rebuilt from the parsed URI.
//
// The target of a CONNECT request names the authority to tunnel to rather
// than a path (RFC 9112, Section 3.2.3), so it is rebuilt without path
// normalization, which would turn the authority-form "example.com:443" into
// the origin-form "/example.com:443".
//
// The asterisk-form "*" of a server-wide OPTIONS request (RFC 9112,
// Section 3.2.4) isn't a path either. It's kept as is, like net/http does,
// instead of becoming "/%2A". Only when there's no query to write though,
// since "*?x=1" isn't a valid target.
func (req *Request) requestURIFromURI() []byte {
	if req.uri.DisablePathNormalizing {
		return req.uri.requestURIBytes(true)
	}
	switch string(req.Header.Method()) {
	case MethodConnect:
		return req.uri.requestURIBytes(true)
	case MethodOptions:
		if string(req.uri.PathOriginal()) == "*" {
			if target := req.uri.requestURIBytes(true); string(target) == "*" {
				return target
			}
		}
	}
	return req.uri.requestURIBytes(false)
}

// StatusCode returns response status code.
func (resp *Response) StatusCode() int {
	return resp.Header.StatusCode()
}

// SetStatusCode sets response status code.
func (resp *Response) SetStatusCode(statusCode int) {
	resp.Header.SetStatusCode(statusCode)
}

// ConnectionClose returns true if 'Connection: close' header is set.
func (resp *Response) ConnectionClose() bool {
	return resp.Header.ConnectionClose()
}

// SetConnectionClose sets 'Connection: close' header.
func (resp *Response) SetConnectionClose() {
	resp.Header.SetConnectionClose()
}

// ConnectionClose returns true if 'Connection: close' header is set.
func (req *Request) ConnectionClose() bool {
	return req.Header.ConnectionClose()
}

// SetConnectionClose sets 'Connection: close' header.
func (req *Request) SetConnectionClose() {
	req.Header.SetConnectionClose()
}

// GetTimeOut retrieves the timeout duration set for the Request.
//
// This method returns a time.Duration that determines how long the request
// can wait before it times out. In the default use case, the timeout applies
// to the entire request lifecycle, including both receiving the response
// headers and the response body.
func (req *Request) GetTimeOut() time.Duration {
	return req.timeout
}

// SendFile registers file on the given path to be used as response body
// when Write is called.
//
// Note that SendFile doesn't set Content-Type, so set it yourself
// with Header.SetContentType.
func (resp *Response) SendFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	fileInfo, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	size64 := fileInfo.Size()
	size := int(size64)
	if int64(size) != size64 {
		size = -1
	}

	resp.Header.SetLastModified(fileInfo.ModTime())
	resp.SetBodyStream(f, size)
	return nil
}

// SetBodyStream sets request body stream and, optionally body size.
//
// If bodySize is >= 0, then the bodyStream must provide exactly bodySize bytes
// before returning io.EOF.
//
// If bodySize < 0, then bodyStream is read until io.EOF.
//
// When bodySize < 0 (chunked transfer encoding), fasthttp may frame the body
// using WriteTo instead of Read for *bytes.Reader, *bytes.Buffer, and streams
// implementing BodyWriterTo that return true from SupportsBodyWriteTo.
//
// See BodyWriterTo for controlling whether fasthttp may use WriteTo instead of
// Read when consuming bodyStream.
//
// bodyStream.Close() is called after finishing reading all body data
// if it implements io.Closer.
//
// Note that GET and HEAD requests cannot have body.
//
// See also SetBodyStreamWriter.
func (req *Request) SetBodyStream(bodyStream io.Reader, bodySize int) {
	req.ResetBody()
	req.bodyStream = bodyStream
	req.Header.SetContentLength(bodySize)
}

// SetBodyStream sets response body stream and, optionally body size.
//
// If bodySize is >= 0, then the bodyStream must provide exactly bodySize bytes
// before returning io.EOF.
//
// If bodySize < 0, then bodyStream is read until io.EOF.
//
// When bodySize < 0 (chunked transfer encoding), fasthttp may frame the body
// using WriteTo instead of Read for *bytes.Reader, *bytes.Buffer, and streams
// implementing BodyWriterTo that return true from SupportsBodyWriteTo.
//
// See BodyWriterTo for controlling whether fasthttp may use WriteTo instead of
// Read when consuming bodyStream.
//
// bodyStream.Close() is called after finishing reading all body data
// if it implements io.Closer.
//
// See also SetBodyStreamWriter.
func (resp *Response) SetBodyStream(bodyStream io.Reader, bodySize int) {
	resp.ResetBody()
	resp.bodyStream = bodyStream
	resp.Header.SetContentLength(bodySize)
}

// IsBodyStream returns true if body is set via SetBodyStream*.
func (req *Request) IsBodyStream() bool {
	return req.bodyStream != nil
}

// IsBodyStream returns true if body is set via SetBodyStream*.
func (resp *Response) IsBodyStream() bool {
	return resp.bodyStream != nil
}

// SetBodyStreamWriter registers the given sw for populating request body.
//
// This function may be used in the following cases:
//
//   - if request body is too big (more than 10MB).
//   - if request body is streamed from slow external sources.
//   - if request body must be streamed to the server in chunks
//     (aka `http client push` or `chunked transfer-encoding`).
//
// Note that GET and HEAD requests cannot have body.
//
// See also SetBodyStream.
func (req *Request) SetBodyStreamWriter(sw StreamWriter) {
	sr := NewStreamReader(sw)
	req.SetBodyStream(sr, -1)
}

// SetBodyStreamWriter registers the given sw for populating response body.
//
// This function may be used in the following cases:
//
//   - if response body is too big (more than 10MB).
//   - if response body is streamed from slow external sources.
//   - if response body must be streamed to the client in chunks
//     (aka `http server push` or `chunked transfer-encoding`).
//
// See also SetBodyStream.
func (resp *Response) SetBodyStreamWriter(sw StreamWriter) {
	sr := NewStreamReader(sw)
	resp.SetBodyStream(sr, -1)
}

// BodyWriter returns writer for populating response body.
//
// If used inside RequestHandler, the returned writer must not be used
// after returning from RequestHandler. Use RequestCtx.Write
// or SetBodyStreamWriter in this case.
func (resp *Response) BodyWriter() io.Writer {
	resp.w.r = resp
	return &resp.w
}

// BodyStream returns io.Reader.
//
// You must CloseBodyStream or ReleaseRequest after you use it.
func (req *Request) BodyStream() io.Reader {
	return req.bodyStream
}

func (req *Request) CloseBodyStream() error {
	return req.closeBodyStream()
}

// BodyStream returns the response body stream.
//
// When response streaming is enabled, the caller must close the stream with
// [Response.CloseBodyStream] after reading it.
//
// Streamed response bodies returned by [Client.Do] and [HostClient.Do] implement
// [ReadCloserWithError]. For these streams, report why a read stopped before EOF
// by asserting the returned reader to [ReadCloserWithError] and calling
// CloseWithError. See the example for retaining only a bounded body prefix.
func (resp *Response) BodyStream() io.Reader {
	return resp.bodyStream
}

func (resp *Response) CloseBodyStream() error {
	return resp.closeBodyStream(nil)
}

// ReadCloserWithError is a body stream that can be closed with the error that
// caused the caller to stop reading. Streamed response bodies returned by
// [Client.Do] and [HostClient.Do] implement this interface.
type ReadCloserWithError interface {
	io.Reader
	CloseWithError(err error) error
}

type closeReader struct {
	io.Reader

	closeFunc func(err error) error
}

func newCloseReaderWithError(r io.Reader, closeFunc func(err error) error) ReadCloserWithError {
	if r == nil {
		panic(`BUG: reader is nil`)
	}
	return &closeReader{Reader: r, closeFunc: closeFunc}
}

func (c *closeReader) CloseWithError(err error) error {
	if c.closeFunc == nil {
		return nil
	}
	return c.closeFunc(err)
}

// BodyWriter returns writer for populating request body.
func (req *Request) BodyWriter() io.Writer {
	req.w.r = req
	return &req.w
}

type responseBodyWriter struct {
	r *Response
}

func (w *responseBodyWriter) Write(p []byte) (int, error) {
	w.r.AppendBody(p)
	return len(p), nil
}

func (w *responseBodyWriter) WriteString(s string) (int, error) {
	w.r.AppendBodyString(s)
	return len(s), nil
}

type requestBodyWriter struct {
	r *Request
}

func (w *requestBodyWriter) Write(p []byte) (int, error) {
	w.r.AppendBody(p)
	return len(p), nil
}

func (w *requestBodyWriter) WriteString(s string) (int, error) {
	w.r.AppendBodyString(s)
	return len(s), nil
}

func (resp *Response) ParseNetConn(conn net.Conn) {
	resp.raddr = conn.RemoteAddr()
	resp.laddr = conn.LocalAddr()
}

// RemoteAddr returns the remote network address. The Addr returned is shared
// by all invocations of RemoteAddr, so do not modify it.
func (resp *Response) RemoteAddr() net.Addr {
	return resp.raddr
}

// LocalAddr returns the local network address. The Addr returned is shared
// by all invocations of LocalAddr, so do not modify it.
func (resp *Response) LocalAddr() net.Addr {
	return resp.laddr
}

// Body returns response body.
//
// The returned value is valid until the response is released,
// either though ReleaseResponse or your request handler returning.
// Do not store references to returned value. Make copies instead.
//
// If the body is backed by a stream, Body reads the entire stream into memory.
// Use BodyStream to read it incrementally.
// If reading the stream fails, Body returns the error message as the body.
// Use BodyStream or BodyWriteTo when the read error must be handled separately.
func (resp *Response) Body() []byte {
	if resp.bodyStream != nil {
		resp.bufferBodyStream(0) //nolint:errcheck
	}
	return resp.bodyBytes()
}

type limitedBodyWriter struct {
	dst       *bytebufferpool.ByteBuffer
	remaining int
}

func (w *limitedBodyWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		w.remaining = -1
		return 0, ErrBodyTooLarge
	}
	w.remaining -= len(p)
	return w.dst.Write(p)
}

func (w *limitedBodyWriter) WriteString(s string) (int, error) {
	return w.Write(s2b(s))
}

var limitedBodyWriterPool = sync.Pool{
	New: func() any { return new(limitedBodyWriter) },
}

func readBodyStreamInto(dst *bytebufferpool.ByteBuffer, r io.Reader, maxBodySize int) error {
	dst.Reset()
	if maxBodySize <= 0 {
		_, err := copyBodyStream(dst, r)
		return err
	}

	// Like copyBodyStream, let WriterTo supply the body in one write when
	// possible. Limit the bytes written instead of trusting a length hint.
	switch v := r.(type) {
	case *os.File, *net.TCPConn:
		// Use the read loop as in copyZeroAlloc to avoid io.Copy's buffer.
	case io.WriterTo:
		if bwt, ok := v.(BodyWriterTo); ok && !bwt.SupportsBodyWriteTo() {
			break
		}
		w := limitedBodyWriterPool.Get().(*limitedBodyWriter) //nolint:forcetypeassert
		w.dst = dst
		w.remaining = maxBodySize
		_, err := v.WriteTo(w)
		if w.remaining < 0 {
			err = ErrBodyTooLarge
		}
		w.dst = nil
		limitedBodyWriterPool.Put(w)
		return err
	}

	for {
		buf := dst.B[len(dst.B):cap(dst.B)]
		var vbuf any
		if len(buf) == 0 {
			// Don't double a full buffer just to check for EOF.
			vbuf = copyBufPool.Get()
			buf = vbuf.([]byte) //nolint:forcetypeassert
		}
		// Read at most one byte past the limit without overflowing MaxInt.
		remaining := maxBodySize - len(dst.B)
		if remaining < len(buf) {
			buf = buf[:remaining+1]
		}
		n, err := r.Read(buf)
		if n > remaining {
			n, err = 0, ErrBodyTooLarge
		}
		if vbuf != nil {
			if n > 0 {
				// At least double the buffer, up to the limit.
				size := max(n, len(dst.B))
				dst.B = append(slices.Grow(dst.B, min(size, remaining)), buf[:n]...)
			}
			copyBufPool.Put(vbuf)
		} else {
			dst.B = dst.B[:len(dst.B)+n]
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// bufferBodyStream replaces the body stream with what it holds, or with the
// text of the error it returns: ErrBodyTooLarge for more than maxBodySize
// bytes, if that is positive.
func (resp *Response) bufferBodyStream(maxBodySize int) error {
	bodyBuf := resp.bodyBuffer()
	err := readBodyStreamInto(bodyBuf, resp.bodyStream, maxBodySize)
	resp.closeBodyStream(err) //nolint:errcheck
	if err != nil {
		bodyBuf.SetString(err.Error())
	}
	return err
}

func (resp *Response) bodyBytes() []byte {
	if resp.bodyRaw != nil {
		return resp.bodyRaw
	}
	if resp.body == nil {
		return nil
	}
	return resp.body.B
}

func (req *Request) bodyBytes() []byte {
	if req.bodyRaw != nil {
		return req.bodyRaw
	}
	if req.bodyStream != nil {
		req.bufferBodyStream(0) //nolint:errcheck
	}
	if req.body == nil {
		return nil
	}
	return req.body.B
}

// bufferBodyStream is Response.bufferBodyStream for a request.
func (req *Request) bufferBodyStream(maxBodySize int) error {
	bodyBuf := req.bodyBuffer()
	stream := req.bodyStream
	err := readBodyStreamInto(bodyBuf, stream, maxBodySize)
	req.closeBodyStream() //nolint:errcheck
	if err != nil {
		// Body and SwapBody cannot return an error. Keep the bytes
		// received before a premature EOF on a fixed-length request.
		if rs, ok := stream.(*requestStream); !ok || rs.releaseOnClose || !rs.truncated() {
			bodyBuf.SetString(err.Error())
		}
	}
	return err
}

func (resp *Response) bodyBuffer() *bytebufferpool.ByteBuffer {
	if resp.body == nil {
		resp.body = responseBodyPool.Get()
	}
	resp.bodyRaw = nil
	return resp.body
}

func (req *Request) bodyBuffer() *bytebufferpool.ByteBuffer {
	if req.body == nil {
		req.body = requestBodyPool.Get()
	}
	req.bodyRaw = nil
	return req.body
}

// bufferBodyRaw copies the body set with SetBodyRaw into the body buffer,
// reserving space for extra bytes to be appended so the buffer does not
// immediately grow and copy bodyRaw a second time.
func (resp *Response) bufferBodyRaw(extra int) {
	bodyRaw := resp.bodyRaw
	copyBodyRaw(resp.bodyBuffer(), bodyRaw, extra)
}

// bufferBodyRaw copies the body set with SetBodyRaw into the body buffer,
// reserving space for extra bytes to be appended so the buffer does not
// immediately grow and copy bodyRaw a second time.
func (req *Request) bufferBodyRaw(extra int) {
	bodyRaw := req.bodyRaw
	copyBodyRaw(req.bodyBuffer(), bodyRaw, extra)
}

func copyBodyRaw(bb *bytebufferpool.ByteBuffer, bodyRaw []byte, extra int) {
	n := len(bodyRaw) + extra
	if cap(bb.B) < n {
		bb.B = make([]byte, len(bodyRaw), n)
		copy(bb.B, bodyRaw)
		return
	}
	bb.B = append(bb.B[:0], bodyRaw...)
}

var (
	responseBodyPool = bodyPool{limit: -1}
	requestBodyPool  = bodyPool{limit: -1}
)

// Check the limit on return. Compression can replace a response body without
// resetting the response, and a request stream can outlive the request.
type bodyPool struct {
	// Keep the 64-bit atomic aligned on 32-bit platforms.
	limit int64
	pool  bytebufferpool.Pool
}

func (p *bodyPool) Get() *bytebufferpool.ByteBuffer {
	return p.pool.Get()
}

func (p *bodyPool) accepts(b *bytebufferpool.ByteBuffer) bool {
	// A negative limit converted to unsigned is larger than any capacity.
	return uint64(cap(b.B)) <= uint64(atomic.LoadInt64(&p.limit)) // #nosec G115
}

func (p *bodyPool) Put(b *bytebufferpool.ByteBuffer) {
	if p.accepts(b) {
		p.pool.Put(b)
	}
}

// keep applies the same limit when the server reuses a buffer on the
// message instead of returning it to the shared pool.
func (p *bodyPool) keep(b *bytebufferpool.ByteBuffer) *bytebufferpool.ByteBuffer {
	if !p.accepts(b) {
		return nil
	}
	b.Reset()
	return b
}

// BodyGunzip returns un-gzipped body data.
//
// This method may be used if the request header contains
// 'Content-Encoding: gzip' for reading un-gzipped body.
// Use Body for reading gzipped request body.
func (req *Request) BodyGunzip() ([]byte, error) {
	return req.BodyGunzipWithLimit(0)
}

// BodyGunzipWithLimit returns un-gzipped body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (req *Request) BodyGunzipWithLimit(maxBodySize int) ([]byte, error) {
	body, err := req.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return gunzipData(body, maxBodySize)
}

// BodyGunzip returns un-gzipped body data.
//
// This method may be used if the response header contains
// 'Content-Encoding: gzip' for reading un-gzipped body.
// Use Body for reading gzipped response body.
func (resp *Response) BodyGunzip() ([]byte, error) {
	return resp.BodyGunzipWithLimit(0)
}

// BodyGunzipWithLimit returns un-gzipped body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (resp *Response) BodyGunzipWithLimit(maxBodySize int) ([]byte, error) {
	body, err := resp.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return gunzipData(body, maxBodySize)
}

// maxCompressedBodySize returns how many bytes of a compressed body stream are
// buffered to decompress at most maxBodySize bytes. Compressed data can be
// larger, such as when the compressor is flushed after every small write.
func maxCompressedBodySize(maxBodySize int) int {
	const extra = 64 << 10
	if maxBodySize > (math.MaxInt-extra)/2 {
		return math.MaxInt
	}
	return 2*maxBodySize + extra
}

// compressedBody is Body with an error for a body stream of more bytes than
// are buffered for maxBodySize bytes of uncompressed data, if that is positive.
func (req *Request) compressedBody(maxBodySize int) ([]byte, error) {
	if maxBodySize > 0 && req.bodyRaw == nil && req.bodyStream != nil {
		if err := req.bufferBodyStream(maxCompressedBodySize(maxBodySize)); errors.Is(err, ErrBodyTooLarge) {
			return nil, err
		}
	}
	return req.Body(), nil
}

// compressedBody is Request.compressedBody for a response.
func (resp *Response) compressedBody(maxBodySize int) ([]byte, error) {
	if maxBodySize > 0 && resp.bodyStream != nil {
		if err := resp.bufferBodyStream(maxCompressedBodySize(maxBodySize)); errors.Is(err, ErrBodyTooLarge) {
			return nil, err
		}
	}
	return resp.Body(), nil
}

func gunzipData(p []byte, maxBodySize int) ([]byte, error) {
	var bb bytebufferpool.ByteBuffer
	_, err := writeGunzip(&bb, p, maxBodySize)
	if err != nil {
		return nil, err
	}
	return bb.B, nil
}

// BodyUnbrotli returns un-brotlied body data.
//
// This method may be used if the request header contains
// 'Content-Encoding: br' for reading un-brotlied body.
// Use Body for reading brotlied request body.
func (req *Request) BodyUnbrotli() ([]byte, error) {
	return req.BodyUnbrotliWithLimit(0)
}

// BodyUnbrotliWithLimit returns un-brotlied body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (req *Request) BodyUnbrotliWithLimit(maxBodySize int) ([]byte, error) {
	body, err := req.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return unBrotliData(body, maxBodySize)
}

// BodyUnbrotli returns un-brotlied body data.
//
// This method may be used if the response header contains
// 'Content-Encoding: br' for reading un-brotlied body.
// Use Body for reading brotlied response body.
func (resp *Response) BodyUnbrotli() ([]byte, error) {
	return resp.BodyUnbrotliWithLimit(0)
}

// BodyUnbrotliWithLimit returns un-brotlied body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (resp *Response) BodyUnbrotliWithLimit(maxBodySize int) ([]byte, error) {
	body, err := resp.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return unBrotliData(body, maxBodySize)
}

func unBrotliData(p []byte, maxBodySize int) ([]byte, error) {
	var bb bytebufferpool.ByteBuffer
	_, err := writeUnbrotli(&bb, p, maxBodySize)
	if err != nil {
		return nil, err
	}
	return bb.B, nil
}

// BodyInflate returns inflated body data.
//
// This method may be used if the response header contains
// 'Content-Encoding: deflate' for reading inflated request body.
// Use Body for reading deflated request body.
func (req *Request) BodyInflate() ([]byte, error) {
	return req.BodyInflateWithLimit(0)
}

// BodyInflateWithLimit returns inflated body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (req *Request) BodyInflateWithLimit(maxBodySize int) ([]byte, error) {
	body, err := req.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return inflateData(body, maxBodySize)
}

// BodyInflate returns inflated body data.
//
// This method may be used if the response header contains
// 'Content-Encoding: deflate' for reading inflated response body.
// Use Body for reading deflated response body.
func (resp *Response) BodyInflate() ([]byte, error) {
	return resp.BodyInflateWithLimit(0)
}

// BodyInflateWithLimit returns inflated body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (resp *Response) BodyInflateWithLimit(maxBodySize int) ([]byte, error) {
	body, err := resp.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return inflateData(body, maxBodySize)
}

func (ctx *RequestCtx) RequestBodyStream() io.Reader {
	return ctx.Request.bodyStream
}

func (req *Request) BodyUnzstd() ([]byte, error) {
	return req.BodyUnzstdWithLimit(0)
}

// BodyUnzstdWithLimit returns un-zstd body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// The limit also caps the zstd decoder window, in steps of 8 MiB: the cap is
// maxBodySize rounded up to a multiple of 8 MiB, and the 1 KiB minimum window
// of the format is rounded up in the same way, so it is never below 8 MiB. The
// zstd decoder has its own window limit of 512 MiB, which the cap doesn't
// raise. With maxBodySize > 0, a valid frame that requires a window larger
// than the cap or than 512 MiB returns ErrBodyTooLarge. Without a limit, a
// frame that requires a window larger than 512 MiB returns the decoder's own
// error, zstd.ErrWindowSizeExceeded or zstd.ErrDecoderSizeExceeded, which is
// no ErrBodyTooLarge.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (req *Request) BodyUnzstdWithLimit(maxBodySize int) ([]byte, error) {
	body, err := req.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return unzstdData(body, maxBodySize)
}

func (resp *Response) BodyUnzstd() ([]byte, error) {
	return resp.BodyUnzstdWithLimit(0)
}

// BodyUnzstdWithLimit returns un-zstd body data and limits the size
// of uncompressed body data to maxBodySize bytes.
//
// The limit also caps the zstd decoder window, in steps of 8 MiB: the cap is
// maxBodySize rounded up to a multiple of 8 MiB, and the 1 KiB minimum window
// of the format is rounded up in the same way, so it is never below 8 MiB. The
// zstd decoder has its own window limit of 512 MiB, which the cap doesn't
// raise. With maxBodySize > 0, a valid frame that requires a window larger
// than the cap or than 512 MiB returns ErrBodyTooLarge. Without a limit, a
// frame that requires a window larger than 512 MiB returns the decoder's own
// error, zstd.ErrWindowSizeExceeded or zstd.ErrDecoderSizeExceeded, which is
// no ErrBodyTooLarge.
//
// If the compressed data of a body stream exceeds twice maxBodySize plus 64 KiB,
// the stream is closed and ErrBodyTooLarge returned.
//
// If maxBodySize <= 0, then no limit is applied.
func (resp *Response) BodyUnzstdWithLimit(maxBodySize int) ([]byte, error) {
	body, err := resp.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	return unzstdData(body, maxBodySize)
}

func unzstdData(p []byte, maxBodySize int) ([]byte, error) {
	var bb bytebufferpool.ByteBuffer
	_, err := writeUnzstd(&bb, p, maxBodySize)
	if err != nil {
		return nil, err
	}
	return bb.B, nil
}

func inflateData(p []byte, maxBodySize int) ([]byte, error) {
	var bb bytebufferpool.ByteBuffer
	_, err := writeInflate(&bb, p, maxBodySize)
	if err != nil {
		return nil, err
	}
	return bb.B, nil
}

var ErrContentEncodingUnsupported = errors.New("fasthttp: unsupported content-encoding")

// BodyUncompressed returns body data and if needed decompresses it from gzip,
// deflate, brotli or zstd.
//
// This method may be used if the response header contains
// 'Content-Encoding' for reading uncompressed request body.
// Use Body for reading the raw request body.
func (req *Request) BodyUncompressed() ([]byte, error) {
	return req.BodyUncompressedWithLimit(0)
}

// BodyUncompressedWithLimit returns body data and if needed decompresses it from gzip,
// deflate, brotli or zstd. The size of uncompressed data is limited to maxBodySize bytes.
//
// For zstd bodies, the limit also caps the decoder window, in steps of 8 MiB:
// the cap is maxBodySize rounded up to a multiple of 8 MiB, and the 1 KiB
// minimum window of the format is rounded up in the same way, so it is never
// below 8 MiB. The zstd decoder has its own window limit of 512 MiB, which the
// cap doesn't raise. With maxBodySize > 0, a valid frame that requires a window
// larger than the cap or than 512 MiB returns ErrBodyTooLarge. Without a limit,
// a frame that requires a window larger than 512 MiB returns the decoder's own
// error, zstd.ErrWindowSizeExceeded or zstd.ErrDecoderSizeExceeded, which is no
// ErrBodyTooLarge.
//
// For a body stream without a Content-Encoding, at most maxBodySize bytes
// are buffered when the limit is positive. A stream implementing io.WriterTo
// may read ahead. With a Content-Encoding, at most twice maxBodySize plus 64 KiB
// of compressed data are buffered. If the stream exceeds what may be buffered,
// it is closed and the buffered data is discarded. If only the uncompressed data
// exceeds maxBodySize, the compressed body is kept, so the call can be repeated
// with a larger limit.
//
// If maxBodySize <= 0, then no limit is applied.
func (req *Request) BodyUncompressedWithLimit(maxBodySize int) ([]byte, error) {
	// Content codings are case-insensitive, see RFC 9110, section 8.4.1.
	ce := req.Header.ContentEncoding()
	var decode func(int) ([]byte, error)
	switch {
	case len(ce) == 0:
		return req.bodyWithLimit(maxBodySize)
	case caseInsensitiveCompare(ce, strDeflate):
		decode = req.BodyInflateWithLimit
	case caseInsensitiveCompare(ce, strGzip) || caseInsensitiveCompare(ce, strXGzip):
		decode = req.BodyGunzipWithLimit
	case caseInsensitiveCompare(ce, strBr):
		decode = req.BodyUnbrotliWithLimit
	case caseInsensitiveCompare(ce, strZstd):
		decode = req.BodyUnzstdWithLimit
	default:
		return nil, ErrContentEncodingUnsupported
	}
	body, err := req.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		// An empty body has nothing to decode.
		return body, nil
	}
	return decode(maxBodySize)
}

// bodyWithLimit is Body with an error for a body of more than maxBodySize
// bytes, if that is positive. As in Body, any other error of a body stream is
// the body.
func (req *Request) bodyWithLimit(maxBodySize int) ([]byte, error) {
	if maxBodySize <= 0 {
		return req.Body(), nil
	}
	if req.bodyRaw == nil && req.bodyStream != nil {
		if err := req.bufferBodyStream(maxBodySize); errors.Is(err, ErrBodyTooLarge) {
			return nil, err
		}
	}
	body := req.Body()
	if len(body) > maxBodySize {
		return nil, ErrBodyTooLarge
	}
	return body, nil
}

// BodyUncompressed returns body data and if needed decompresses it from gzip,
// deflate, brotli or zstd.
//
// This method may be used if the response header contains
// 'Content-Encoding' for reading uncompressed response body.
// Use Body for reading the raw response body.
func (resp *Response) BodyUncompressed() ([]byte, error) {
	return resp.BodyUncompressedWithLimit(0)
}

// BodyUncompressedWithLimit returns body data and if needed decompresses it from gzip,
// deflate, brotli or zstd. The size of uncompressed data is limited to maxBodySize bytes.
//
// For zstd bodies, the limit also caps the decoder window, in steps of 8 MiB:
// the cap is maxBodySize rounded up to a multiple of 8 MiB, and the 1 KiB
// minimum window of the format is rounded up in the same way, so it is never
// below 8 MiB. The zstd decoder has its own window limit of 512 MiB, which the
// cap doesn't raise. With maxBodySize > 0, a valid frame that requires a window
// larger than the cap or than 512 MiB returns ErrBodyTooLarge. Without a limit,
// a frame that requires a window larger than 512 MiB returns the decoder's own
// error, zstd.ErrWindowSizeExceeded or zstd.ErrDecoderSizeExceeded, which is no
// ErrBodyTooLarge.
//
// For a body stream without a Content-Encoding, at most maxBodySize bytes
// are buffered when the limit is positive. A stream implementing io.WriterTo
// may read ahead. With a Content-Encoding, at most twice maxBodySize plus 64 KiB
// of compressed data are buffered. If the stream exceeds what may be buffered,
// it is closed and the buffered data is discarded. If only the uncompressed data
// exceeds maxBodySize, the compressed body is kept, so the call can be repeated
// with a larger limit.
//
// If maxBodySize <= 0, then no limit is applied.
func (resp *Response) BodyUncompressedWithLimit(maxBodySize int) ([]byte, error) {
	// Content codings are case-insensitive, see RFC 9110, section 8.4.1.
	ce := resp.Header.ContentEncoding()
	var decode func(int) ([]byte, error)
	switch {
	case len(ce) == 0:
		return resp.bodyWithLimit(maxBodySize)
	case caseInsensitiveCompare(ce, strDeflate):
		decode = resp.BodyInflateWithLimit
	case caseInsensitiveCompare(ce, strGzip) || caseInsensitiveCompare(ce, strXGzip):
		decode = resp.BodyGunzipWithLimit
	case caseInsensitiveCompare(ce, strBr):
		decode = resp.BodyUnbrotliWithLimit
	case caseInsensitiveCompare(ce, strZstd):
		decode = resp.BodyUnzstdWithLimit
	default:
		return nil, ErrContentEncodingUnsupported
	}
	body, err := resp.compressedBody(maxBodySize)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		// An empty body has nothing to decode. The response to a HEAD
		// request carries the Content-Encoding of a GET but no body.
		return body, nil
	}
	return decode(maxBodySize)
}

// bodyWithLimit is Body with an error for a body of more than maxBodySize
// bytes, if that is positive. As in Body, any other error of a body stream is
// the body.
func (resp *Response) bodyWithLimit(maxBodySize int) ([]byte, error) {
	if maxBodySize <= 0 {
		return resp.Body(), nil
	}
	if resp.bodyStream != nil {
		if err := resp.bufferBodyStream(maxBodySize); errors.Is(err, ErrBodyTooLarge) {
			return nil, err
		}
	}
	body := resp.Body()
	if len(body) > maxBodySize {
		return nil, ErrBodyTooLarge
	}
	return body, nil
}

// BodyWriteTo writes request body to w.
func (req *Request) BodyWriteTo(w io.Writer) error {
	if req.bodyStream != nil {
		_, err := copyBodyStream(w, req.bodyStream)
		req.closeBodyStream() //nolint:errcheck
		return err
	}
	if req.onlyMultipartForm() {
		return WriteMultipartForm(w, req.multipartForm, req.multipartFormBoundary)
	}
	_, err := w.Write(req.bodyBytes())
	return err
}

// BodyWriteTo writes response body to w.
func (resp *Response) BodyWriteTo(w io.Writer) error {
	if resp.bodyStream != nil {
		compressed := asCompressedBodyStream(resp.bodyStream)
		_, err := copyBodyStream(w, resp.bodyStream)
		resp.closeBodyStream(err) //nolint:errcheck
		if err == nil && compressed != nil {
			// A Close error doesn't fail the write. A panic the compressor's
			// goroutine recovered from the stream's Close does: it would
			// have reached this caller from a body that isn't compressed.
			if panicErr := compressed.recoveredClosePanic(); panicErr != nil {
				err = panicErr
			}
		}
		return err
	}
	_, err := w.Write(resp.bodyBytes())
	return err
}

// AppendBody appends p to response body.
//
// It is safe re-using p after the function returns.
func (resp *Response) AppendBody(p []byte) {
	if resp.bodyRaw != nil {
		resp.bufferBodyRaw(len(p))
	}
	resp.closeBodyStream(nil)  //nolint:errcheck
	resp.bodyBuffer().Write(p) //nolint:errcheck
}

// AppendBodyString appends s to response body.
func (resp *Response) AppendBodyString(s string) {
	if resp.bodyRaw != nil {
		resp.bufferBodyRaw(len(s))
	}
	resp.closeBodyStream(nil)        //nolint:errcheck
	resp.bodyBuffer().WriteString(s) //nolint:errcheck
}

// SetBody sets response body.
//
// It is safe re-using body argument after the function returns.
func (resp *Response) SetBody(body []byte) {
	resp.closeBodyStream(nil) //nolint:errcheck
	bodyBuf := resp.bodyBuffer()
	bodyBuf.Reset()
	bodyBuf.Write(body) //nolint:errcheck
}

// SetBodyString sets response body.
func (resp *Response) SetBodyString(body string) {
	resp.closeBodyStream(nil) //nolint:errcheck
	bodyBuf := resp.bodyBuffer()
	bodyBuf.Reset()
	bodyBuf.WriteString(body) //nolint:errcheck
}

// ResetBody resets response body.
func (resp *Response) ResetBody() {
	resp.bodyRaw = nil
	if resp.bodyStream != nil {
		resp.closeBodyStream(nil) //nolint:errcheck
	}
	if b := resp.body; b != nil {
		switch {
		case resp.KeepBodyBuffer || resp.preserveBodyBuffer:
			b.Reset()
		case resp.keepBodyBuffer:
			resp.body = responseBodyPool.keep(b)
		default:
			responseBodyPool.Put(b)
			resp.body = nil
		}
	}
}

// SetBodyRaw sets response body, but without copying it.
//
// From this point onward the body argument must not be changed.
func (resp *Response) SetBodyRaw(body []byte) {
	resp.ResetBody()
	resp.bodyRaw = body
}

// SetBodyRaw sets the request body without copying it.
//
// From this point onward the body argument must not be changed.
func (req *Request) SetBodyRaw(body []byte) {
	req.ResetBody()
	req.bodyRaw = body
}

// ReleaseBody retires the response body if it is greater than "size" bytes.
//
// This permits GC to reclaim the large buffer.  If used, must be before
// ReleaseResponse.
//
// Use this method only if you really understand how it works.
// The majority of workloads don't need this method.
func (resp *Response) ReleaseBody(size int) {
	resp.bodyRaw = nil
	if resp.body == nil {
		return
	}
	if cap(resp.body.B) > size {
		resp.closeBodyStream(nil) //nolint:errcheck
		resp.body = nil
	}
}

// ReleaseBody retires the request body if it is greater than "size" bytes.
//
// This permits GC to reclaim the large buffer.  If used, must be before
// ReleaseRequest.
//
// Use this method only if you really understand how it works.
// The majority of workloads don't need this method.
func (req *Request) ReleaseBody(size int) {
	releaseBuffer := req.body != nil && cap(req.body.B) > size
	// Don't let Write resend discarded bytes through its PostArgs fallback.
	// Releasing an empty buffer must keep manually supplied arguments.
	if len(req.bodyRaw) > 0 || (releaseBuffer && len(req.body.B) > 0) {
		req.resetPostArgs()
	}
	req.bodyRaw = nil
	if releaseBuffer {
		req.closeBodyStream() //nolint:errcheck
		req.body = nil
		req.bodyExposed = false
	}
}

// SwapBody swaps response body with the given body and returns
// the previous response body.
//
// It is forbidden to use the body passed to SwapBody after
// the function returns.
func (resp *Response) SwapBody(body []byte) []byte {
	if resp.bodyRaw != nil {
		resp.bufferBodyRaw(0)
	}
	bb := resp.bodyBuffer()

	if resp.bodyStream != nil {
		bb.Reset()
		_, err := copyBodyStream(bb, resp.bodyStream)
		resp.closeBodyStream(err) //nolint:errcheck
		if err != nil {
			bb.Reset()
			bb.SetString(err.Error())
		}
	}

	resp.bodyRaw = nil

	oldBody := bb.B
	bb.B = body
	return oldBody
}

// SwapBody swaps request body with the given body and returns
// the previous request body.
//
// It is forbidden to use the body passed to SwapBody after
// the function returns.
func (req *Request) SwapBody(body []byte) []byte {
	req.resetPostArgs()
	if req.bodyRaw != nil {
		req.bufferBodyRaw(0)
	}
	if req.bodyStream != nil {
		req.bodyBytes()
	}

	bb := req.bodyBuffer()
	if req.onlyMultipartForm() {
		// A pre-parsed form has no body bytes of its own.
		if err := WriteMultipartForm(bb, req.multipartForm, req.multipartFormBoundary); err != nil {
			bb.SetString(err.Error())
		}
	}
	// The form belongs to the old body.
	req.RemoveMultipartFormFiles()
	oldBody := bb.B
	bb.B = body
	req.bodyExposed = false
	return oldBody
}

// Body returns request body.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Do not store references to returned value. Make copies instead.
//
// If the body is backed by a stream, Body reads the entire stream into memory.
// Use BodyStream to read it incrementally.
func (req *Request) Body() []byte {
	if req.bodyStream != nil && req.logger != nil {
		req.warnBodyStream()
	}
	if req.bodyRaw != nil {
		return req.bodyRaw
	} else if req.onlyMultipartForm() {
		body, err := marshalMultipartForm(req.multipartForm, req.multipartFormBoundary)
		if err != nil {
			return []byte(err.Error())
		}
		return body
	}
	body := req.bodyBytes()
	req.bodyExposed = body != nil
	return body
}

func (req *Request) warnBodyStream() {
	req.logger.Printf("WARNING: Request.Body() reads the entire stream into memory. " +
		"Use Request.BodyStream() or Request.BodyWriteTo() instead to avoid out-of-memory errors.")
}

func init() { //nolint:gochecknoinits // fasthttpadaptor needs the hook
	reqbody.Buffer = func(r any) ([]byte, error) {
		req := r.(*Request) //nolint:forcetypeassert
		if req.bodyRaw != nil || req.bodyStream == nil {
			return req.Body(), nil
		}
		if req.logger != nil {
			req.warnBodyStream()
		}
		rs, ok := req.bodyStream.(*requestStream)
		err := req.bufferBodyStream(0)
		if err != nil && (!ok || rs.releaseOnClose || !rs.truncated()) {
			// The buffer holds the text of the error.
			return nil, err
		}
		return req.Body(), err
	}
}

// A previous multipart lookup may have retained a boundary even if parsing failed.
func (req *Request) hasStreamOrForm() bool {
	return req.bodyStream != nil || req.multipartForm != nil || req.multipartFormBoundary != ""
}

// prepareBodyAppend preserves the raw bytes before writing into the buffer.
// An empty append keeps manually supplied PostArgs, but still retires the
// old multipart form and closes the stream.
func (req *Request) prepareBodyAppend(n int) *bytebufferpool.ByteBuffer {
	if n > 0 {
		req.resetPostArgs()
	}
	if req.bodyRaw != nil || req.hasStreamOrForm() {
		req.RemoveMultipartFormFiles()
		if req.bodyRaw != nil {
			req.bufferBodyRaw(n)
		}
		req.closeBodyStream() //nolint:errcheck
	}
	return req.bodyBuffer()
}

// AppendBody appends p to request body.
//
// It is safe re-using p after the function returns.
func (req *Request) AppendBody(p []byte) {
	req.prepareBodyAppend(len(p)).Write(p) //nolint:errcheck
}

// AppendBodyString appends s to request body.
func (req *Request) AppendBodyString(s string) {
	req.prepareBodyAppend(len(s)).WriteString(s) //nolint:errcheck
}

// Replacing the body invalidates both forms even when the new body is empty.
func (req *Request) prepareBodySet() *bytebufferpool.ByteBuffer {
	req.resetPostArgs()
	if req.hasStreamOrForm() {
		req.RemoveMultipartFormFiles()
		req.closeBodyStream() //nolint:errcheck
	}
	return req.bodyBuffer()
}

// SetBody sets request body.
//
// It is safe re-using body argument after the function returns.
func (req *Request) SetBody(body []byte) {
	req.prepareBodySet().Set(body)
}

// SetBodyString sets request body.
func (req *Request) SetBodyString(body string) {
	req.prepareBodySet().SetString(body)
}

// ResetBody resets request body.
func (req *Request) ResetBody() {
	req.resetPostArgs()
	req.bodyExposed = false
	req.resetBody()
}

// resetBody leaves bodyExposed for the caller to clear with the other flags.
func (req *Request) resetBody() {
	req.bodyRaw = nil
	if req.hasStreamOrForm() {
		req.RemoveMultipartFormFiles()
		req.closeBodyStream() //nolint:errcheck
	}
	// Not req.bodyStream: the handler may have closed the stream already,
	// which takes it off the request while the server still drains it.
	rs := req.serverStream
	if rs != nil {
		req.serverStream = nil
	}
	if b := req.body; b != nil {
		switch {
		case req.KeepBodyBuffer:
			b.Reset()
		case req.keepBodyBuffer:
			req.body = requestBodyPool.keep(b)
		case rs != nil:
			// The server still reads the prefetched bytes from this buffer.
			// Check its capacity when the stream releases it.
			rs.body = b
			req.body = nil
		default:
			requestBodyPool.Put(b)
			req.body = nil
		}
	}
}

// CopyTo copies req contents to dst except of body stream.
//
// A multipart/form-data body that was parsed as it was read, as the server
// does by default, is held as a form and has no bytes of its own. dst gets
// it as the form marshaled again, which is what Body returns, and parses its
// own form on the first call to MultipartForm. dst has no body if the form
// can't be marshaled, e.g. when the temporary file of one of its parts is gone.
func (req *Request) CopyTo(dst *Request) {
	req.copyToSkipBody(dst)
	switch {
	case req.bodyRaw != nil:
		dst.bodyRaw = append(dst.bodyRaw[:0], req.bodyRaw...)
		if dst.body != nil {
			dst.body.Reset()
		}
	case req.onlyMultipartForm():
		buf := dst.bodyBuffer()
		if err := WriteMultipartForm(buf, req.multipartForm, req.multipartFormBoundary); err != nil {
			buf.Reset()
		}
	case req.body != nil:
		dst.bodyBuffer().Set(req.body.B)
	case dst.body != nil:
		dst.body.Reset()
	}
}

func (req *Request) copyToSkipBody(dst *Request) {
	dst.Reset()
	req.Header.CopyTo(&dst.Header)

	req.uri.CopyTo(&dst.uri)
	dst.parsedURI = req.parsedURI

	var size int
	dst.postArgs.args, size = copyArgsSize(dst.postArgs.args, req.postArgs.args)
	dst.postArgsUsed += size
	dst.parsedPostArgs = req.parsedPostArgs
	dst.isTLS = req.isTLS
	dst.timeout = req.timeout

	dst.UseHostHeader = req.UseHostHeader
	dst.DisableRedirectPathNormalizing = req.DisableRedirectPathNormalizing
	dst.logger = req.logger

	// do not copy multipartForm - it will be automatically
	// re-created on the first call to MultipartForm.
}

// CopyTo copies resp contents to dst except of body stream.
// If the body is streamed, call Body before CopyTo to read and copy it.
func (resp *Response) CopyTo(dst *Response) {
	resp.copyToSkipBody(dst)
	switch {
	case resp.bodyRaw != nil:
		dst.bodyRaw = append(dst.bodyRaw, resp.bodyRaw...)
		if dst.body != nil {
			dst.body.Reset()
		}
	case resp.body != nil:
		dst.bodyBuffer().Set(resp.body.B)
	case dst.body != nil:
		dst.body.Reset()
	}
}

func (resp *Response) copyToSkipBody(dst *Response) {
	dst.Reset()
	resp.Header.CopyTo(&dst.Header)
	dst.SkipBody = resp.SkipBody
	dst.headResponse = resp.headResponse
	dst.connectResponse = resp.connectResponse
	dst.raddr = resp.raddr
	dst.laddr = resp.laddr
}

func swapRequestBody(a, b *Request) {
	a.body, b.body = b.body, a.body
	a.bodyRaw, b.bodyRaw = b.bodyRaw, a.bodyRaw
	a.bodyStream, b.bodyStream = b.bodyStream, a.bodyStream

	// This code assumes that if a requestStream was swapped the headers are also swapped or copied.
	if rs, ok := a.bodyStream.(*requestStream); ok {
		rs.header = &a.Header
	}
	if rs, ok := b.bodyStream.(*requestStream); ok {
		rs.header = &b.Header
	}
}

func swapResponseBody(a, b *Response) {
	a.body, b.body = b.body, a.body
	a.bodyRaw, b.bodyRaw = b.bodyRaw, a.bodyRaw
	a.bodyStream, b.bodyStream = b.bodyStream, a.bodyStream
}

// URI returns request URI.
//
// If the request URI or the Host header can't be parsed, Write and the clients
// return the parse error until the URI is replaced, for example with
// SetRequestURI or URI().Parse. If only the host is invalid, replacing it with
// URI().SetHost is enough.
func (req *Request) URI() *URI {
	req.parseURI() //nolint:errcheck
	return &req.uri
}

// SetURI initializes request URI.
// Use this method if a single URI may be reused across multiple requests.
// Otherwise, you can just use SetRequestURI() and it will be parsed as new URI.
// The URI is copied and can be safely modified later.
//
// A URI that failed to parse is as unusable in the request: see URI.
func (req *Request) SetURI(newURI *URI) {
	if newURI != nil {
		newURI.CopyTo(&req.uri)
		req.parsedURI = true
		return
	}
	req.uri.Reset()
	req.parsedURI = false
}

func (req *Request) parseURI() error {
	if !req.parsedURI {
		req.parsedURI = true
		req.uri.parseErr = req.uri.parse(req.Header.Host(), req.Header.RequestURI(), req.isTLS)
	}
	// The uri holds the error: a caller that replaces the uri through URI()
	// clears it, and SetURI and CopyTo copy it along with the uri.
	return req.uri.parseErr
}

// PostArgs returns POST arguments.
func (req *Request) PostArgs() *Args {
	req.parsePostArgs()
	return &req.postArgs
}

func (req *Request) resetPostArgs() {
	req.postArgs.Reset()
	req.parsedPostArgs = false
}

func (req *Request) parsePostArgs() {
	if req.parsedPostArgs {
		return
	}
	req.parsedPostArgs = true

	if !hasMediaType(req.Header.ContentType(), strPostArgsContentType) {
		return
	}
	body := req.bodyBytes()
	req.postArgsUsed += len(body)
	req.postArgs.ParseBytes(body)
}

// maxRetainedPostArgsBytes is the size of the post args buffers Reset keeps.
const maxRetainedPostArgsBytes = 1 << 20

// releaseLargePostArgs drops the post args buffers if they are too large to
// keep for the next request. Unlike the header and the URI they aren't bounded
// by the read buffer size.
//
// Unused args still own their buffers, so all of them have to be checked. That
// is only done once enough was used for them to be over the limit. Values set
// through Args are only counted when this request is written or was filled by
// CopyTo. Other calls to QueryString only count by the size of its buffer.
func (req *Request) releaseLargePostArgs() {
	a := &req.postArgs
	retained := cap(a.buf) + cap(a.args)*int(unsafe.Sizeof(argsKV{}))
	if retained <= maxRetainedPostArgsBytes {
		if req.postArgsUsed <= maxRetainedPostArgsBytes {
			return
		}
		req.postArgsUsed = 0
		for _, kv := range a.args[:cap(a.args)] {
			retained += cap(kv.key) + cap(kv.value)
		}
		if retained <= maxRetainedPostArgsBytes {
			return
		}
	}
	req.postArgsUsed = 0
	a.args = nil
	a.buf = nil
}

// ErrNoMultipartForm means that the request's Content-Type
// isn't 'multipart/form-data'.
var ErrNoMultipartForm = errors.New("fasthttp: request content-type has bad boundary or is not multipart/form-data")

// MultipartForm returns request's multipart form.
//
// Returns ErrNoMultipartForm if request's Content-Type
// isn't 'multipart/form-data'.
//
// This method is equivalent to MultipartFormWithLimit(0), i.e. no body size
// limit is applied during multipart parsing.
//
// RemoveMultipartFormFiles must be called after returned multipart form
// is processed.
func (req *Request) MultipartForm() (*multipart.Form, error) {
	return req.MultipartFormWithLimit(0)
}

// MultipartFormWithLimit returns request's multipart form and limits the
// read multipart body size to maxBodySize bytes.
//
// If the server already parsed the form, the limit applies to the original
// body size. Set Server.DisablePreParseMultipartForm to enforce the limit
// during parsing. If maxBodySize <= 0, then no limit is applied.
//
// A form that is read from a body stream uses the stream up. The request has
// no body stream and no Content-Encoding afterwards, and is written from the
// form.
//
// Returns ErrNoMultipartForm if request's Content-Type
// isn't 'multipart/form-data'.
//
// RemoveMultipartFormFiles must be called after returned multipart form
// is processed.
func (req *Request) MultipartFormWithLimit(maxBodySize int) (*multipart.Form, error) {
	if req.multipartForm != nil {
		if maxBodySize > 0 && req.preParsedFormSize > maxBodySize {
			return nil, fmt.Errorf("cannot read multipart/form-data body: %w", ErrBodyTooLarge)
		}
		return req.multipartForm, nil
	}

	// Every declared body byte of a multipart request has to come off
	// req.bodyStream before we return, on the error paths as much as the
	// success one: ReadForm stops at the closing boundary, so without the
	// drain the leftover bytes are read back as the start of the next request
	// on a keep-alive connection. Draining req.bodyStream directly also avoids
	// comparing reader interface values, which panics for an uncomparable
	// dynamic type set through SetBodyStream.
	//
	// The drain only arms once the headers check out and the size limiter is
	// installed. The early validation errors (missing boundary, unsupported
	// content-encoding, bad gzip header) return before a limiter exists, so
	// draining there could read an entire unbounded upload just to reject it.
	// Those bodies are left to the server's drain, bounded by
	// maxUnreadStreamBodySize, which closes the connection when more than that
	// is left. A body rejected on any later error path is left unread the same
	// way, see below: ReadForm or the limited drain can give up with most of the
	// declared body unread (a corrupt compressed block aborts them before the
	// limiter reaches zero), and reading the rest just to fail it is the thing
	// we are avoiding. A body whose media type isn't multipart/form-data at all
	// is left unread too: the caller only finds that out from ErrNoMultipartForm
	// and may still want to read it.
	//
	// The drain error isn't recorded here. A failed read leaves the connection
	// mid-body, and the server's stream records that itself, see
	// requestStream.failed, where Request.Reset can't clear it.
	var drainBodyStream bool
	if req.bodyStream != nil && hasMediaType(req.Header.ContentType(), strMultipartFormData) {
		defer func() {
			if !drainBodyStream {
				return
			}
			copyBodyStream(io.Discard, req.bodyStream) //nolint:errcheck

			// The stream is used up, and the form is what is left of the
			// body. Take the stream off the request, with the bytes read
			// ahead of it and the encoding the form doesn't have, so that
			// the request is written from the form, as it is when the form
			// is read along with the request.
			req.closeBodyStream() //nolint:errcheck
			if req.body != nil {
				req.body.Reset()
			}
			req.Header.delBytesCaseInsensitive(strContentEncoding)
		}()
	}

	req.multipartFormBoundary = string(req.Header.MultipartFormBoundary())
	if req.multipartFormBoundary == "" {
		return nil, ErrNoMultipartForm
	}

	var err error
	ce := req.Header.ContentEncoding()

	if req.bodyStream != nil {
		bodyStream := req.bodyStream
		var lr *io.LimitedReader
		if caseInsensitiveCompare(ce, strGzip) || caseInsensitiveCompare(ce, strXGzip) {
			if bodyStream, err = gzip.NewReader(bodyStream); err != nil {
				return nil, fmt.Errorf("cannot gunzip request body: %w", err)
			}
		} else if len(ce) > 0 {
			return nil, fmt.Errorf("unsupported content-encoding: %q", ce)
		}
		if maxBodySize > 0 {
			lr = &io.LimitedReader{
				R: bodyStream,
				N: int64(maxBodySize) + 1,
			}
			bodyStream = lr
		}
		drainBodyStream = true

		mr := multipart.NewReader(bodyStream, req.multipartFormBoundary)
		req.multipartForm, err = mr.ReadForm(8 * 1024)

		// Drain the rest of the declared body through bodyStream so the
		// leftover keeps counting towards maxBodySize; the deferred drain then
		// clears whatever remains on the raw stream so the connection stays
		// framed. Once ReadForm has failed, the form is rejected no matter
		// what follows, so the remainder is left to the server's bounded
		// drain rather than read just to reject it.
		if err == nil {
			if _, drainErr := copyBodyStream(io.Discard, bodyStream); drainErr != nil {
				err = drainErr
			}
		}
		if lr != nil && lr.N <= 0 {
			err = ErrBodyTooLarge
		}
		if err != nil {
			// Something went wrong while reading the body: ReadForm or the
			// limited drain failed, the body was truncated, or it exceeded
			// maxBodySize. Don't read the rest of the upload just to reject it,
			// which a corrupt compressed block would otherwise force, since it
			// aborts the drain with the raw body still on the wire. The server's
			// drain takes it from here, bounded by maxUnreadStreamBodySize, and
			// closes the connection when more than that is left.
			drainBodyStream = false
			req.RemoveMultipartFormFiles()
			return nil, fmt.Errorf("cannot read multipart/form-data body: %w", err)
		}
	} else {
		body := req.bodyBytes()
		if caseInsensitiveCompare(ce, strGzip) || caseInsensitiveCompare(ce, strXGzip) {
			if body, err = gunzipData(body, maxBodySize); err != nil {
				return nil, fmt.Errorf("cannot gunzip request body: %w", err)
			}
		} else if len(ce) > 0 {
			return nil, fmt.Errorf("unsupported content-encoding: %q", ce)
		}
		if maxBodySize > 0 && len(body) > maxBodySize {
			return nil, fmt.Errorf("cannot read multipart/form-data body: %w", ErrBodyTooLarge)
		}

		req.multipartForm, err = readMultipartForm(bytes.NewReader(body), req.multipartFormBoundary, len(body), len(body))
		if err != nil {
			return nil, err
		}
	}

	return req.multipartForm, nil
}

// hasMediaType matches the media type in Content-Type, ignoring parameters.
func hasMediaType(contentType, mediaType []byte) bool {
	if !caseInsensitiveHasPrefix(contentType, mediaType) {
		return false
	}
	rest := contentType[len(mediaType):]
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
		rest = rest[1:]
	}
	return len(rest) == 0 || rest[0] == ';'
}

func marshalMultipartForm(f *multipart.Form, boundary string) ([]byte, error) {
	var buf bytebufferpool.ByteBuffer
	if err := WriteMultipartForm(&buf, f, boundary); err != nil {
		return nil, err
	}
	return buf.B, nil
}

var errMultipartBoundaryInContent = errors.New("multipart boundary in part content")

// multipartFileWriter checks for delimiter lines, including delimiters split
// across writes. matched is -1 between the start of a line and the next LF
// once the delimiter can no longer match.
type multipartFileWriter struct {
	w         io.Writer
	delimiter []byte
	matched   int
}

func (w *multipartFileWriter) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		if w.matched >= 0 {
			n := min(len(rest), len(w.delimiter)-w.matched)
			if bytes.Equal(rest[:n], w.delimiter[w.matched:w.matched+n]) {
				w.matched += n
				if w.matched == len(w.delimiter) {
					return 0, errMultipartBoundaryInContent
				}
				break
			}
			w.matched = -1
		}
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			break
		}
		w.matched = 0
		rest = rest[i+1:]
	}
	return w.w.Write(p)
}

// multipartFormBoundaryWritable reports whether WriteMultipartForm accepts the
// boundary, which is to say whether mime/multipart does: 1 to 70 bytes of the
// characters RFC 2046, section 5.1.1 allows, and no space at the end.
//
// A form that is parsed as the request is read is marshaled again when the
// request is written, and the Content-Type of a request can have a boundary
// that doesn't qualify although net/http reads it, such as "foo;bar" or one
// with a quote or a backslash in it. Writing such a request would fail, and
// Body would return the error text as the body, so the body of such a request
// is kept as it is instead, and written as it came. MultipartForm still parses
// it from the body when it is asked for.
func multipartFormBoundaryWritable(boundary string) bool {
	// SetBoundary only checks the boundary and stores it. A Writer from
	// NewWriter would also pick a random boundary first, from crypto/rand.
	var mw multipart.Writer
	return mw.SetBoundary(boundary) == nil
}

// A multipart/form-data type also needs a boundary parameter.
// Skip the full boundary lookup for unrelated media types.
func mayHaveMultipartBoundary(contentType []byte) bool {
	return len(contentType) > len(strMultipartFormData) && contentType[0]|0x20 == 'm'
}

// preReadMultipartForm reads the body of a multipart/form-data request of known
// length as a form, and reports whether it did. This way we limit memory usage
// for large file uploads, since their contents is streamed into temporary files
// if file size exceeds defaultMaxInMemoryFileSize.
//
// The body is left unread, to be kept as it is, when the request has no
// boundary, has a Content-Encoding, or has a boundary that mime/multipart can't
// write again, since the form is marshaled again with it when the request is
// written.
//
// The boundary is copied, since Write replaces the Content-Type it is read from.
func (req *Request) preReadMultipartForm(r *bufio.Reader, contentLength int) (read bool, err error) {
	req.multipartFormBoundary = string(req.Header.MultipartFormBoundary())

	// The cheap conditions come first: asking SetBoundary about the empty
	// boundary of a body that isn't multipart allocates an error each time.
	if req.multipartFormBoundary == "" || len(req.Header.ContentEncoding()) != 0 ||
		!multipartFormBoundaryWritable(req.multipartFormBoundary) {
		return false, nil
	}

	req.multipartForm, err = readMultipartForm(r, req.multipartFormBoundary, contentLength, defaultMaxInMemoryFileSize)
	req.bodyRaw = nil
	if err != nil {
		req.resetFailedBody()
	} else {
		if req.body != nil {
			req.body.Reset()
		}
		req.preParsedFormSize = contentLength
		// Write must now use the form. The reader may wrap the previous
		// stream, so close it only after reading the entire form.
		req.closeBodyStream() //nolint:errcheck
	}
	return true, err
}

// WriteMultipartForm writes the given multipart form f with the given
// boundary to w. It returns an error if a line in a field or file starts
// with the boundary delimiter. Control bytes in the header of a file are
// replaced with spaces, as the setters of RequestHeader do.
func WriteMultipartForm(w io.Writer, f *multipart.Form, boundary string) error {
	// Do not care about memory allocations here, since multipart
	// form processing is slow.
	if boundary == "" {
		return errors.New("form boundary cannot be empty")
	}

	mw := multipart.NewWriter(w)
	if err := mw.SetBoundary(boundary); err != nil {
		return fmt.Errorf("cannot use form boundary %q: %w", boundary, err)
	}

	delimiter := "--" + boundary
	lineDelimiter := "\n" + delimiter

	// marshal values
	for k, vv := range f.Value {
		for _, v := range vv {
			if strings.HasPrefix(v, delimiter) || strings.Contains(v, lineDelimiter) {
				return fmt.Errorf("cannot write form field %q: %w", k, errMultipartBoundaryInContent)
			}
			if err := mw.WriteField(k, v); err != nil {
				return fmt.Errorf("cannot write form field %q value %q: %w", k, v, err)
			}
		}
	}

	// marshal files
	for k, fvv := range f.File {
		for _, fv := range fvv {
			vw, err := mw.CreatePart(safePartHeader(fv.Header))
			if err != nil {
				return fmt.Errorf("cannot create form file %q (%q): %w", k, fv.Filename, err)
			}
			fh, err := fv.Open()
			if err != nil {
				return fmt.Errorf("cannot open form file %q (%q): %w", k, fv.Filename, err)
			}
			fw := multipartFileWriter{w: vw, delimiter: []byte(delimiter)}
			if _, err = copyZeroAlloc(&fw, fh); err != nil {
				_ = fh.Close()
				return fmt.Errorf("error when copying form file %q (%q): %w", k, fv.Filename, err)
			}
			if err = fh.Close(); err != nil {
				return fmt.Errorf("cannot close form file %q (%q): %w", k, fv.Filename, err)
			}
		}
	}

	if err := mw.Close(); err != nil {
		return fmt.Errorf("error when closing multipart form writer: %w", err)
	}

	return nil
}

// safePartHeader returns h with the bytes that cannot appear in a header field
// replaced with spaces. mime/multipart writes the names and values as they are,
// so a line break in one of them, such as from a decoded FileHeader.Filename,
// would add header fields, end the header or start another part.
//
// The caller's header is left unchanged, and only copied if it needs a change.
func safePartHeader(h textproto.MIMEHeader) textproto.MIMEHeader {
	clean := true
	for k, vv := range h {
		if hasInvalidHeaderByte(k) || slices.ContainsFunc(vv, hasInvalidHeaderByte) {
			clean = false
			break
		}
	}
	if clean {
		return h
	}
	safe := make(textproto.MIMEHeader, len(h))
	for k, vv := range h {
		k = string(removeNewLines([]byte(k)))
		for _, v := range vv {
			safe[k] = append(safe[k], string(removeNewLines([]byte(v))))
		}
	}
	return safe
}

// hasInvalidHeaderByte reports whether s has a byte removeNewLines replaces.
func hasInvalidHeaderByte(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return (r < ' ' && r != '\t') || r == 0x7f })
}

func readMultipartForm(r io.Reader, boundary string, size, maxInMemoryFileSize int) (*multipart.Form, error) {
	// Do not care about memory allocations here, since they are tiny
	// compared to multipart data (aka multi-MB files) usually sent
	// in multipart/form-data requests.

	if size <= 0 {
		return nil, fmt.Errorf("form size must be greater than 0: given %d", size)
	}
	lr := &io.LimitedReader{R: r, N: int64(size)}
	mr := multipart.NewReader(lr, boundary)
	f, err := mr.ReadForm(int64(maxInMemoryFileSize))
	if err != nil {
		return nil, fmt.Errorf("cannot read multipart/form-data body: %w", err)
	}
	if lr.N == 0 {
		return f, nil
	}
	// ReadForm stops at the closing boundary, so anything the sender placed
	// between it and Content-Length is still unread on r. Discard it, since
	// on a keep-alive connection those bytes are otherwise read back as the
	// beginning of the next request.
	if _, err = copyZeroAlloc(io.Discard, lr); err == nil && lr.N > 0 {
		// r ended before the declared body size was reached.
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		f.RemoveAll() //nolint:errcheck
		return nil, fmt.Errorf("cannot read multipart/form-data body: %w", err)
	}
	return f, nil
}

// Reset clears request contents.
func (req *Request) Reset() {
	req.userValues.Reset() // it should be at the top, since some values might implement io.Closer interface
	req.Header.Reset()
	req.resetSkipHeader()
	req.timeout = 0
	req.logger = nil
	req.forceResponseBodyBuffering = false
	req.UseHostHeader = false
	req.DisableRedirectPathNormalizing = false
}

// resetFailedBody keeps the header, so that the server's ErrorHandler can tell
// which request failed.
func (req *Request) resetFailedBody() {
	req.ResetBody()
}

func (req *Request) resetSkipHeader() {
	req.resetBody()
	req.uri.Reset()
	req.postArgs.Reset()
	req.releaseLargePostArgs()
	req.parsedURI = false
	req.parsedPostArgs = false
	req.bodyExposed = false
	req.isTLS = false
}

// RemoveMultipartFormFiles removes multipart/form-data temporary files
// associated with the request.
func (req *Request) RemoveMultipartFormFiles() {
	if req.multipartForm != nil {
		// Do not check for error, since these files may be deleted or moved
		// to new places by user code.
		req.multipartForm.RemoveAll() //nolint:errcheck
		req.multipartForm = nil
		req.preParsedFormSize = 0
	}
	req.multipartFormBoundary = ""
}

// Reset clears response contents.
func (resp *Response) Reset() {
	resp.ResetBody()
	resp.Header.Reset()
	resp.resetOptionsAndAddrs()
	if cb := resp.completionCallback; cb != nil {
		resp.completionCallback = nil
		cb()
	}
}

func (resp *Response) resetOptionsAndAddrs() {
	resp.SkipBody = false
	resp.headResponse = false
	resp.connectResponse = false
	resp.raddr = nil
	resp.laddr = nil
	resp.ImmediateHeaderFlush = false
	resp.StreamBody = false
	resp.StreamBodyIf = nil
}

// SetCompletionCallback sets a function to call once the response is done
// with its body, for example to release a buffer passed to SetBodyRaw.
//
// The callback is called once, by the next Reset of the response, after the
// body has been dropped. Reset is called by ReleaseResponse, by the server
// after it has written the response to the connection, and by methods that
// replace the whole response, such as RequestCtx.Error. The callback isn't
// called if the response is never reset, such as the response of a
// RequestCtx abandoned after TimeoutError. It isn't copied by CopyTo.
//
// With RequestCtx.Hijack, the server resets the response only after the
// hijack handler returns, so a long-running hijack handler keeps the body,
// such as a buffer passed to SetBodyRaw, alive and delays the callback well
// after the client has received the response.
//
// Setting a callback replaces the previous one. Pass nil to remove it.
func (resp *Response) SetCompletionCallback(callback func()) {
	resp.completionCallback = callback
}

// Read reads a request (including the body) from r.
//
// If the request arrives in fragments, supply them through one reader to
// the same call. Each call starts a fresh parse. To read only the request
// header, use [RequestHeader.Read].
//
// Read does not limit the request body size. Use ReadLimitBody with a positive
// maxBodySize when reading requests from untrusted sources.
//
// RemoveMultipartFormFiles or Reset must be called after
// reading multipart/form-data request in order to delete temporarily
// uploaded files.
//
// If MayContinue returns true, the caller must:
//
//   - Either send StatusExpectationFailed response if request headers don't
//     satisfy the caller.
//   - Or send StatusContinue response before reading request body
//     with ContinueReadBody.
//   - Or close the connection.
//
// io.EOF is returned if r is closed before reading the first header byte.
// If the body fails to read, the header is kept.
func (req *Request) Read(r *bufio.Reader) error {
	return req.ReadLimitBody(r, 0)
}

const defaultMaxInMemoryFileSize = 16 * 1024 * 1024

// ErrGetOnly is returned when server expects only GET requests,
// but some other type of request came (Server.GetOnly option is true).
var ErrGetOnly = errors.New("fasthttp: non-get request received")

// ReadLimitBody reads request from the given r, limiting the body size.
//
// If maxBodySize > 0 and the body size exceeds maxBodySize,
// then ErrBodyTooLarge is returned.
// If maxBodySize <= 0, no limit is applied and the request may consume
// unbounded memory.
//
// RemoveMultipartFormFiles or Reset must be called after
// reading multipart/form-data request in order to delete temporarily
// uploaded files.
//
// If MayContinue returns true, the caller must:
//
//   - Either send StatusExpectationFailed response if request headers don't
//     satisfy the caller.
//   - Or send StatusContinue response before reading request body
//     with ContinueReadBody.
//   - Or close the connection.
//
// io.EOF is returned if r is closed before reading the first header byte.
// If the body fails to read, the header is kept.
func (req *Request) ReadLimitBody(r *bufio.Reader, maxBodySize int) error {
	req.resetSkipHeader()
	if err := req.Header.Read(r); err != nil {
		return err
	}

	return req.readLimitBody(r, maxBodySize, false, true)
}

type requestBodyMode uint8

const (
	bufferRequestBody requestBodyMode = iota
	streamRequestBody
	streamServerRequestBody // The server drains the stream after the handler returns.
)

func (req *Request) readLimitBody(r *bufio.Reader, maxBodySize int, getOnly, preParseMultipartForm bool) error {
	return req.readBodyAfterHeader(r, maxBodySize, getOnly, preParseMultipartForm, bufferRequestBody)
}

func (req *Request) readBodyStream(r *bufio.Reader, maxBodySize int, getOnly, preParseMultipartForm bool) error {
	return req.readBodyAfterHeader(r, maxBodySize, getOnly, preParseMultipartForm, streamServerRequestBody)
}

// The caller resets the request before reading the header.
func (req *Request) readBodyAfterHeader(
	r *bufio.Reader, maxBodySize int, getOnly, preParseMultipartForm bool, mode requestBodyMode,
) error {
	h := &req.Header
	if h.contentLength == -2 && !h.disableSpecialHeader && h.ignoreBody() {
		return nil
	}
	if getOnly && !h.ignoreBody() {
		return ErrGetOnly
	}
	if req.MayContinue() {
		// Let the caller decide whether to accept the body.
		return nil
	}
	return req.continueReadBody(r, maxBodySize, preParseMultipartForm, mode)
}

// MayContinue returns true if the request contains
// 'Expect: 100-continue' header.
//
// It always returns false for HTTP/1.0 requests, since a server must ignore
// the expectation in them (RFC 9110, section 10.1.1).
//
// The caller must do one of the following actions if MayContinue returns true:
//
//   - Either send StatusExpectationFailed response if request headers don't
//     satisfy the caller.
//   - Or send StatusContinue response before reading request body
//     with ContinueReadBody.
//   - Or close the connection.
func (req *Request) MayContinue() bool {
	// Expect is an ordinary field. A request with only dedicated fields
	// such as Host has no header or trailer entries to search.
	return (len(req.Header.h) != 0 || len(req.Header.trailerH) != 0) && req.Header.expectsContinue()
}

func (h *RequestHeader) expectsContinue() bool {
	return h.IsHTTP11() && caseInsensitiveCompare(h.peekSections([]byte(HeaderExpect)), str100Continue)
}

// ContinueReadBody reads request body if request header contains
// 'Expect: 100-continue'.
//
// The caller must send StatusContinue response before calling this method.
//
// If maxBodySize > 0 and the body size exceeds maxBodySize,
// then ErrBodyTooLarge is returned.
func (req *Request) ContinueReadBody(r *bufio.Reader, maxBodySize int, preParseMultipartForm ...bool) error {
	return req.continueReadBody(r, maxBodySize, len(preParseMultipartForm) == 0 || preParseMultipartForm[0], bufferRequestBody)
}

func (req *Request) continueReadBody(r *bufio.Reader, maxBodySize int, preParseMultipartForm bool, mode requestBodyMode) error {
	// ExpectHandler may have accessed PostArgs before the body arrived.
	// Invalidate them even if we reject the body or read it as a form.
	req.resetPostArgs()

	contentLength := req.Header.ContentLength()
	if contentLength == -2 {
		// Without Content-Length or Transfer-Encoding a request has no
		// body. Leave the next request in r.
		if !req.Header.ignoreBody() {
			req.Header.SetContentLength(0)
		}
		return nil
	}

	if maxBodySize > 0 && contentLength > maxBodySize {
		if mode == bufferRequestBody {
			return ErrBodyTooLarge
		}
		// A streaming limit only bounds the prefetch. Leave large forms on the stream.
		preParseMultipartForm = false
	}
	return req.readAcceptedBody(r, contentLength, maxBodySize, preParseMultipartForm, mode)
}

func (req *Request) readAcceptedBody(
	r *bufio.Reader, contentLength, maxBodySize int, preParseMultipartForm bool, mode requestBodyMode,
) error {
	// Drop the previous form before pre-parsing can overwrite it.
	req.RemoveMultipartFormFiles()
	if contentLength > 0 && preParseMultipartForm && mayHaveMultipartBoundary(req.Header.ContentType()) {
		if read, err := req.preReadMultipartForm(r, contentLength); read {
			return err
		}
		// Keep a small form with a boundary that mime/multipart can't write
		// again in memory. Larger forms stay on the stream.
		if mode != bufferRequestBody && contentLength <= defaultMaxInMemoryFileSize &&
			req.multipartFormBoundary != "" && len(req.Header.ContentEncoding()) == 0 {
			return req.readBufferedBody(r, contentLength, maxBodySize)
		}
	}

	if mode != bufferRequestBody {
		return req.startBodyStream(r, contentLength, maxBodySize, mode == streamServerRequestBody)
	}
	if err := req.readBufferedBody(r, contentLength, maxBodySize); err != nil {
		return err
	}
	if contentLength == -1 {
		err := req.Header.ReadTrailer(r)
		if err == io.EOF {
			return ErrBrokenChunk{error: io.ErrUnexpectedEOF}
		}
		return err
	}
	return nil
}

// ReadBody reads request body from the given r, limiting the body size.
//
// If maxBodySize > 0 and the body size exceeds maxBodySize,
// then ErrBodyTooLarge is returned.
//
// If reading the body fails, the body is reset and the header is kept.
func (req *Request) ReadBody(r *bufio.Reader, contentLength, maxBodySize int) (err error) {
	req.resetPostArgs()
	req.RemoveMultipartFormFiles()
	return req.readBufferedBody(r, contentLength, maxBodySize)
}

func (req *Request) readBufferedBody(r *bufio.Reader, contentLength, maxBodySize int) (err error) {
	bodyBuf := req.bodyBuffer()
	dst := bodyBuf.B[:0]

	switch {
	case contentLength >= 0:
		bodyBuf.B, err = readBody(r, contentLength, maxBodySize, dst)
	case contentLength == -1:
		bodyBuf.B, err = readBodyChunked(r, maxBodySize, dst)
		if err == nil && len(bodyBuf.B) == 0 {
			req.Header.SetContentLength(0)
		}
	default:
		bodyBuf.B, err = readBodyIdentity(r, maxBodySize, dst)
		if err == nil {
			req.Header.SetContentLength(len(bodyBuf.B))
		}
	}

	if err != nil {
		req.resetFailedBody()
		return err
	}
	return nil
}

// ContinueReadBodyStream reads request body if request header contains
// 'Expect: 100-continue'.
//
// The caller must send StatusContinue response before calling this method.
//
// A body larger than a positive maxBodySize is made available through
// BodyStream, including multipart forms that would otherwise be pre-parsed.
func (req *Request) ContinueReadBodyStream(r *bufio.Reader, maxBodySize int, preParseMultipartForm ...bool) error {
	return req.continueReadBody(r, maxBodySize, len(preParseMultipartForm) == 0 || preParseMultipartForm[0], streamRequestBody)
}

func (req *Request) startBodyStream(r *bufio.Reader, contentLength, maxBodySize int, serverOwned bool) error {
	bodyBuf := req.bodyBuffer()
	bodyBuf.Reset()
	if contentLength >= 0 {
		// Prefetch only from this body, leaving the next request in r (#1816).
		// requestStream reads chunked bodies itself.
		n := min(contentLength, maxBodySize, 8*1024)
		var err error
		bodyBuf.B, err = appendBodyFixedSize(r, bodyBuf.B, n)
		if err != nil {
			req.resetFailedBody()
			return err
		}
		req.Header.SetContentLength(contentLength)
	}

	if serverOwned {
		rs := acquireRequestStream(bodyBuf, r, &req.Header)
		rs.serverOwned = true
		req.bodyStream = rs
	} else {
		// Only the server releases its request streams. A caller-owned stream
		// never returns to the pool, so don't take one from it.
		rs := new(requestStream)
		rs.init(bodyBuf, r, &req.Header, contentLength)
		req.bodyStream = rs
	}
	return nil
}

// Read reads response (including body) from the given r.
//
// Read does not limit the response body size. Use ReadLimitBody with a positive
// maxBodySize when reading responses from untrusted sources.
// If StreamBody is true, the caller must not read from or reuse r until
// BodyStream is fully read or CloseBodyStream is called.
// StreamBodyIf limits this to some responses.
//
// io.EOF is returned if r is closed before reading the first header byte.
func (resp *Response) Read(r *bufio.Reader) error {
	return resp.ReadLimitBody(r, 0)
}

// maxInterimResponses limits the number of consecutive informational responses
// accepted before ReadLimitBody returns errTooManyInterimResponses.
const maxInterimResponses = 100

var errTooManyInterimResponses = errors.New("fasthttp: too many 1xx informational responses received")

// ReadLimitBody reads response headers from the given r,
// then reads the body using the ReadBody function and limiting the body size.
//
// Informational responses other than "101 Switching Protocols" are consumed
// before the final response is read.
//
// If resp.SkipBody is true then it skips reading the response body.
//
// If maxBodySize > 0 and the body size exceeds maxBodySize,
// then ErrBodyTooLarge is returned.
// If maxBodySize <= 0, no limit is applied and the response may consume
// unbounded memory.
// If StreamBody is true, maxBodySize is ignored and the response body is
// exposed through BodyStream without being fully buffered.
// The caller must not read from or reuse r until BodyStream is fully read or
// CloseBodyStream is called.
// StreamBodyIf limits this to some responses; maxBodySize applies to the
// others.
//
// io.EOF is returned if r is closed before reading the first header byte.
func (resp *Response) ReadLimitBody(r *bufio.Reader, maxBodySize int) error {
	return resp.readLimitBody(r, maxBodySize, false, false, false)
}

// readLimitBody is ReadLimitBody for a response whose request may be known.
// head and connect tell whether that request was HEAD or CONNECT; they replace
// whatever the previous request that used resp left behind. knownMethod is
// false when the caller can't tell, as in ReadLimitBody, where SkipBody may
// stand for a HEAD request.
func (resp *Response) readLimitBody(r *bufio.Reader, maxBodySize int, head, connect, knownMethod bool) error {
	resp.headResponse = head
	resp.connectResponse = connect
	resp.ResetBody()
	err := resp.Header.Read(r)
	if err != nil {
		return err
	}

	for n := 0; ; n++ {
		if resp.Header.statusCode < 100 ||
			resp.Header.statusCode > 199 ||
			resp.Header.statusCode == StatusSwitchingProtocols {
			break
		}
		if n >= maxInterimResponses {
			return errTooManyInterimResponses
		}
		if err = resp.Header.Read(r); err != nil {
			return err
		}
	}

	if !resp.mustSkipBody() {
		err = resp.ReadBody(r, maxBodySize)
		if err != nil {
			return err
		}
	} else if knownMethod && resp.Header.ContentLength() == -2 && !resp.headResponse &&
		!resp.isConnectTunnel() && !resp.Header.mustSkipContentLength() {
		// Only SkipBody keeps this body from being read. It still ends at EOF,
		// so the connection can't be reused, as in ReadBody. Without a known
		// method SkipBody may mark a HEAD response, which has no body at all.
		resp.Header.SetConnectionClose()
	}

	// A response without a body can't have trailers, and a body stream reads
	// its own. StreamBodyIf may have left a body buffered under StreamBody.
	if resp.Header.ContentLength() == -1 && resp.bodyStream == nil && !resp.mustSkipBody() {
		err = resp.Header.ReadTrailer(r)
		if err != nil {
			if err == io.EOF {
				return ErrBrokenChunk{error: io.ErrUnexpectedEOF}
			}
			return err
		}
	}
	return nil
}

// ReadBody reads response body from the given r, limiting the body size.
//
// If maxBodySize > 0 and the body size exceeds maxBodySize,
// then ErrBodyTooLarge is returned.
//
// If StreamBody is true, maxBodySize is ignored and the response body is
// exposed through BodyStream without being fully buffered.
// The caller must not read from or reuse r until BodyStream is fully read or
// CloseBodyStream is called.
// StreamBodyIf limits this to some responses; maxBodySize applies to the
// others.
func (resp *Response) ReadBody(r *bufio.Reader, maxBodySize int) (err error) {
	bodyBuf := resp.bodyBuffer()
	bodyBuf.Reset()

	contentLength := resp.Header.ContentLength()
	if contentLength == -2 {
		// The body ends at EOF, so the connection can't be reused. The header
		// parser leaves this out for 'Connection: Upgrade', which may have no body.
		resp.Header.SetConnectionClose()
	}
	if resp.StreamBody && (resp.StreamBodyIf == nil || resp.StreamBodyIf(&resp.Header)) {
		resp.bodyStream = acquireResponseStream(bodyBuf, r, &resp.Header)
		return nil
	}

	switch {
	case contentLength >= 0:
		bodyBuf.B, err = readBody(r, contentLength, maxBodySize, bodyBuf.B)
	case contentLength == -1:
		bodyBuf.B, err = readBodyChunked(r, maxBodySize, bodyBuf.B)
	default:
		bodyBuf.B, err = readBodyIdentity(r, maxBodySize, bodyBuf.B)
		resp.Header.SetContentLength(len(bodyBuf.B))
	}
	return err
}

// discardBody reads the response body that follows resp.Header from r and
// drops it without storing it anywhere, so r is left at the start of the next
// response. It enforces the same framing and maxBodySize rules as ReadBody,
// and reads the trailer of a chunked body.
func (resp *Response) discardBody(r *bufio.Reader, maxBodySize int) error {
	if resp.headResponse || resp.isConnectTunnel() || resp.Header.mustSkipContentLength() {
		return nil
	}
	contentLength := resp.Header.ContentLength()
	switch {
	case contentLength >= 0:
		if maxBodySize > 0 && contentLength > maxBodySize {
			return ErrBodyTooLarge
		}
		return discardFixedSize(r, contentLength)
	case contentLength == -1:
		if err := discardBodyChunked(r, maxBodySize); err != nil {
			return err
		}
		err := resp.Header.ReadTrailer(r)
		if err == io.EOF {
			return ErrBrokenChunk{error: io.ErrUnexpectedEOF}
		}
		return err
	default:
		return discardBodyIdentity(r, maxBodySize)
	}
}

func discardFixedSize(r *bufio.Reader, n int) error {
	// bufio.Reader.Discard reuses the reader's own buffer, so this doesn't
	// allocate no matter how large n is.
	if _, err := r.Discard(n); err != nil {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	return nil
}

func discardBodyChunked(r *bufio.Reader, maxBodySize int) error {
	size := 0
	// One overhead counter for the whole body, as in readBodyChunked, so
	// many small chunks can't hide unbounded extension bytes.
	var excess int
	for {
		chunkSize, err := parseChunkSize(r, &excess)
		if err != nil {
			return err
		}
		if chunkSize == 0 {
			return nil
		}
		size += chunkSize
		if maxBodySize > 0 && size > maxBodySize {
			return ErrBodyTooLarge
		}
		if err = discardFixedSize(r, chunkSize); err != nil {
			return err
		}
		crlf, err := r.Peek(len(strCRLF))
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if !bytes.Equal(crlf, strCRLF) {
			return ErrBrokenChunk{
				error: errors.New("cannot find crlf at the end of chunk"),
			}
		}
		if _, err = r.Discard(len(strCRLF)); err != nil {
			return err
		}
	}
}

func discardBodyIdentity(r *bufio.Reader, maxBodySize int) error {
	size := 0
	for {
		// Discard blocks until it has skipped all requested bytes, so never
		// ask for more than the remaining allowance plus one byte. Otherwise
		// a body that is already over the limit but shorter than the reader
		// buffer would wait for more data (or EOF) instead of failing.
		toDiscard := r.Size()
		if maxBodySize > 0 {
			// Compare before adding one so that a limit of math.MaxInt
			// doesn't overflow.
			if remaining := maxBodySize - size; remaining < toDiscard {
				toDiscard = remaining + 1
			}
		}
		n, err := r.Discard(toDiscard)
		size += n
		if maxBodySize > 0 && size > maxBodySize {
			return ErrBodyTooLarge
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (resp *Response) mustSkipBody() bool {
	return resp.SkipBody || resp.headResponse || resp.isConnectTunnel() || resp.Header.mustSkipContentLength()
}

// isConnectTunnel reports whether resp is a 2xx response to CONNECT. Such a
// response ends at its header: the connection becomes a tunnel afterwards
// (RFC 9110 section 9.3.6).
func (resp *Response) isConnectTunnel() bool {
	return resp.connectResponse && resp.Header.StatusCode() >= 200 && resp.Header.StatusCode() < 300
}

var errRequestHostRequired = errors.New("missing required host header in request")

// WriteTo writes request to w. It implements io.WriterTo.
func (req *Request) WriteTo(w io.Writer) (int64, error) {
	return writeBufio(req, w)
}

// WriteTo writes response to w. It implements io.WriterTo.
func (resp *Response) WriteTo(w io.Writer) (int64, error) {
	return writeBufio(resp, w)
}

func writeBufio(hw httpWriter, w io.Writer) (int64, error) {
	sw := statsWriterPool.Get().(*statsWriter) //nolint:forcetypeassert
	sw.w = w
	err := hw.Write(&sw.bw)
	if flushErr := sw.bw.Flush(); err == nil {
		err = flushErr
	}
	n := sw.bytesWritten

	sw.bw.Reset(sw)
	sw.w = nil
	sw.bytesWritten = 0
	statsWriterPool.Put(sw)
	return n, err
}

// WriteTo always uses the buffered writer and its byte counter together.
type statsWriter struct {
	bw           bufio.Writer
	w            io.Writer
	bytesWritten int64
}

func (w *statsWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.bytesWritten += int64(n)
	return n, err
}

func (w *statsWriter) WriteString(s string) (int, error) {
	n, err := w.w.Write(s2b(s))
	w.bytesWritten += int64(n)
	return n, err
}

var statsWriterPool = sync.Pool{
	New: func() any {
		sw := new(statsWriter)
		sw.bw.Reset(sw)
		return sw
	},
}

// onlyMultipartForm reports whether the parsed multipart form is all the
// request has for a body, so that the body is marshaled from the form.
func (req *Request) onlyMultipartForm() bool {
	return req.multipartForm != nil && req.bodyRaw == nil && (req.body == nil || len(req.body.B) == 0)
}

// Write writes request to w.
//
// Write doesn't flush request to w for performance reasons.
//
// See also WriteTo.
func (req *Request) Write(w *bufio.Writer) error {
	if len(req.Header.Host()) == 0 || req.parsedURI {
		if err := req.parseURI(); err != nil {
			return err
		}
		host := req.uri.Host()
		if len(req.Header.Host()) == 0 {
			if len(host) == 0 {
				return errRequestHostRequired
			}
			req.Header.SetHostBytes(host)
		} else if !req.UseHostHeader {
			req.Header.SetHostBytes(host)
		}
		req.Header.SetRequestURIBytes(req.requestURIFromURI())
	}

	if req.bodyStream != nil {
		return req.writeBodyStream(w)
	}

	body := req.bodyBytes()
	var err error
	if req.onlyMultipartForm() {
		body, err = marshalMultipartForm(req.multipartForm, req.multipartFormBoundary)
		if err != nil {
			return fmt.Errorf("error when marshaling multipart form: %w", err)
		}
		req.Header.SetMultipartFormBoundary(req.multipartFormBoundary)
	}

	if len(body) == 0 && req.postArgs.Len() > 0 {
		body = req.postArgs.QueryString()
		if len(body) > 0 {
			return req.writePostArgs(w, body)
		}
	}
	hasBody := len(body) != 0 || !req.Header.ignoreBody()
	chunked := hasBody && len(req.Header.trailer) > 0 && req.Header.IsHTTP11()
	contentLength := len(body)
	if chunked {
		contentLength = -1
	}
	if !hasBody && !req.Header.needsEmptyBodyFraming() {
		return req.writeHeader(w)
	}
	if err = req.Header.setBufferedBodyFraming(contentLength, hasBody); err != nil {
		return err
	}
	if chunked && len(body) > 0 && !req.Header.noDefaultContentType && len(req.Header.ContentType()) == 0 {
		req.Header.SetContentTypeBytes(strDefaultContentType)
	}
	if err = req.writeHeader(w); err != nil {
		return err
	}
	if chunked {
		return req.writeBufferedBodyWithTrailers(w, body)
	}
	if hasBody {
		_, err = w.Write(body)
	}
	return err
}

func (req *Request) writeBufferedBodyWithTrailers(w *bufio.Writer, body []byte) error {
	if err := writeBufferedBodyChunked(w, body); err != nil {
		return err
	}
	return req.Header.writeTrailer(w)
}

// writePostArgs writes the header and body, the encoded PostArgs. They get the
// form content type by default, as application/octet-stream would keep the server
// from parsing them. The default is not kept on the request, which may get
// another body later.
func (req *Request) writePostArgs(w *bufio.Writer, body []byte) error {
	req.postArgsUsed += len(body)

	h := &req.Header
	chunked := len(h.trailer) > 0 && h.IsHTTP11()
	contentLength := len(body)
	if chunked {
		contentLength = -1
	}
	if err := h.setBufferedBodyFraming(contentLength, true); err != nil {
		return err
	}
	if err := req.writePostArgsHeader(w); err != nil {
		return err
	}
	if chunked {
		return req.writeBufferedBodyWithTrailers(w, body)
	}
	_, err := w.Write(body)
	return err
}

// writePostArgsHeader writes the header with the form content type if none is set.
// The defer also restores the content type when w panics, as reusing the request
// would otherwise overwrite the shared strPostArgsContentType.
func (req *Request) writePostArgsHeader(w *bufio.Writer) error {
	h := &req.Header
	if len(h.contentType) == 0 && !h.noDefaultContentType {
		contentType := h.contentType
		h.contentType = strPostArgsContentType
		defer func() { h.contentType = contentType }()
	}
	return req.writeHeader(w)
}

// writeHeader adds URL credentials only while serializing this request.
func (req *Request) writeHeader(w *bufio.Writer) error {
	if req.parsedURI && len(req.uri.username) > 0 {
		return req.writeHeaderWithBasicAuth(w)
	}
	return req.Header.Write(w)
}

func (req *Request) writeHeaderWithBasicAuth(w *bufio.Writer) error {
	h := &req.Header
	// A field counts whatever the case of its name, which is the caller's
	// when the header doesn't normalize names.
	first, repeated := -1, false
	for i := range h.h {
		if !caseInsensitiveCompare(h.h[i].key, strAuthorization) {
			continue
		}
		if first >= 0 {
			repeated = true
			break
		}
		if len(h.h[i].value) != 0 {
			return h.Write(w)
		}
		first = i
	}

	var kv *argsKV
	switch {
	case first < 0:
		h.h, kv = allocArg(h.h)
		kv.key = append(kv.key[:0], strAuthorization...)
		kv.value = kv.value[:0]
		defer func() { h.h = releaseArg(h.h) }()
	case repeated:
		// Like net/http, the credentials replace every Authorization field
		// when the first one is empty.
		all := h.h
		defer func() { h.h = all }()
		h.h = append(make([]argsKV, 0, len(all)), all[:first+1]...)
		for i := first + 1; i < len(all); i++ {
			if !caseInsensitiveCompare(all[i].key, strAuthorization) {
				h.h = append(h.h, all[i])
			}
		}
		kv = &h.h[first]
	default:
		kv = &h.h[first]
	}
	kv.value = req.basicAuth(kv.value)
	defer func() { kv.value = kv.value[:0] }()
	return h.Write(w)
}

func (req *Request) basicAuth(dst []byte) []byte {
	h := &req.Header
	h.bufV = append(h.bufV[:0], req.uri.username...)
	h.bufV = append(h.bufV, ':')
	h.bufV = append(h.bufV, req.uri.password...)
	dst = append(dst, strBasicSpace...)
	return base64.StdEncoding.AppendEncode(dst, h.bufV)
}

// WriteGzip writes response with gzipped body to w.
//
// The method gzips response body and sets 'Content-Encoding: gzip'
// header before writing response to w.
//
// WriteGzip doesn't flush response to w for performance reasons.
func (resp *Response) WriteGzip(w *bufio.Writer) error {
	return resp.WriteGzipLevel(w, CompressDefaultCompression)
}

// WriteGzipLevel writes response with gzipped body to w.
//
// Level is the desired compression level:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
//
// The method gzips response body and sets 'Content-Encoding: gzip'
// header before writing response to w.
//
// WriteGzipLevel doesn't flush response to w for performance reasons.
func (resp *Response) WriteGzipLevel(w *bufio.Writer, level int) error {
	resp.gzipBody(level)
	return resp.Write(w)
}

// WriteDeflate writes response with deflated body to w.
//
// The method deflates response body and sets 'Content-Encoding: deflate'
// header before writing response to w.
//
// WriteDeflate doesn't flush response to w for performance reasons.
func (resp *Response) WriteDeflate(w *bufio.Writer) error {
	return resp.WriteDeflateLevel(w, CompressDefaultCompression)
}

// WriteDeflateLevel writes response with deflated body to w.
//
// Level is the desired compression level:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
//
// The method deflates response body and sets 'Content-Encoding: deflate'
// header before writing response to w.
//
// WriteDeflateLevel doesn't flush response to w for performance reasons.
func (resp *Response) WriteDeflateLevel(w *bufio.Writer, level int) error {
	resp.deflateBody(level)
	return resp.Write(w)
}

func (resp *Response) brotliBody(level int) {
	resp.brotliBodyInline(level, false)
}

// brotliBodyInline is brotliBody, on the calling goroutine under the
// conditions gzipBodyInline gives.
func (resp *Response) brotliBodyInline(level int, inline bool) {
	if len(resp.Header.ContentEncoding()) > 0 {
		// It looks like the body is already compressed.
		// Do not compress it again.
		return
	}

	if !resp.Header.isCompressibleContentType() {
		// The content-type cannot be compressed.
		return
	}

	if resp.Header.StatusCode() == StatusPartialContent {
		// The body is the range of the uncompressed body that
		// Content-Range gives. Do not compress it, but send the Vary
		// header a 200 response would have (RFC 9110 section 15.3.7).
		resp.Header.addVaryBytes(strAcceptEncoding)
		return
	}

	if resp.bodyStream != nil {
		// Reset Content-Length to -1, since it is impossible
		// to determine body size beforehand of streamed compression.
		// For https://github.com/valyala/fasthttp/issues/176 .
		resp.Header.SetContentLength(-1)

		// Do not care about memory allocations here, since brotli is slow
		// and allocates a lot of memory by itself.
		resp.bodyStream = newCompressedBodyStream(resp.bodyStream, level, compressBrotliBodyStream)
	} else {
		bodyBytes := resp.bodyBytes()
		if len(bodyBytes) < minCompressLen {
			// There is no sense in spending CPU time on small body compression,
			// since there is a very high probability that the compressed
			// body size will be bigger than the original body size.
			return
		}
		w := responseBodyPool.Get()
		w.B = appendBrotliBytesLevel(w.B, bodyBytes, level, inline)

		// Hack: swap resp.body with w.
		if resp.body != nil {
			responseBodyPool.Put(resp.body)
		}
		resp.body = w
		resp.bodyRaw = nil
	}
	resp.Header.SetContentEncodingBytes(strBr)
	resp.Header.addVaryBytes(strAcceptEncoding)
}

func (resp *Response) gzipBody(level int) {
	resp.gzipBodyInline(level, false)
}

// gzipBodyInline is gzipBody, except that with inline set a body that isn't
// streamed is compressed on the calling goroutine while an inline slot is
// free.
func (resp *Response) gzipBodyInline(level int, inline bool) {
	if len(resp.Header.ContentEncoding()) > 0 {
		// It looks like the body is already compressed.
		// Do not compress it again.
		return
	}

	if !resp.Header.isCompressibleContentType() {
		// The content-type cannot be compressed.
		return
	}

	if resp.Header.StatusCode() == StatusPartialContent {
		// The body is the range of the uncompressed body that
		// Content-Range gives. Do not compress it, but send the Vary
		// header a 200 response would have (RFC 9110 section 15.3.7).
		resp.Header.addVaryBytes(strAcceptEncoding)
		return
	}

	if resp.bodyStream != nil {
		// Reset Content-Length to -1, since it is impossible
		// to determine body size beforehand of streamed compression.
		// For https://github.com/valyala/fasthttp/issues/176 .
		resp.Header.SetContentLength(-1)

		// Do not care about memory allocations here, since gzip is slow
		// and allocates a lot of memory by itself.
		resp.bodyStream = newCompressedBodyStream(resp.bodyStream, level, compressGzipBodyStream)
	} else {
		bodyBytes := resp.bodyBytes()
		if len(bodyBytes) < minCompressLen {
			// There is no sense in spending CPU time on small body compression,
			// since there is a very high probability that the compressed
			// body size will be bigger than the original body size.
			return
		}
		w := responseBodyPool.Get()
		w.B = appendGzipBytesLevel(w.B, bodyBytes, level, inline)

		// Hack: swap resp.body with w.
		if resp.body != nil {
			responseBodyPool.Put(resp.body)
		}
		resp.body = w
		resp.bodyRaw = nil
	}
	resp.Header.SetContentEncodingBytes(strGzip)
	resp.Header.addVaryBytes(strAcceptEncoding)
}

func (resp *Response) deflateBody(level int) {
	resp.deflateBodyInline(level, false)
}

// deflateBodyInline is deflateBody, on the calling goroutine under the
// conditions gzipBodyInline gives.
func (resp *Response) deflateBodyInline(level int, inline bool) {
	if len(resp.Header.ContentEncoding()) > 0 {
		// It looks like the body is already compressed.
		// Do not compress it again.
		return
	}

	if !resp.Header.isCompressibleContentType() {
		// The content-type cannot be compressed.
		return
	}

	if resp.Header.StatusCode() == StatusPartialContent {
		// The body is the range of the uncompressed body that
		// Content-Range gives. Do not compress it, but send the Vary
		// header a 200 response would have (RFC 9110 section 15.3.7).
		resp.Header.addVaryBytes(strAcceptEncoding)
		return
	}

	if resp.bodyStream != nil {
		// Reset Content-Length to -1, since it is impossible
		// to determine body size beforehand of streamed compression.
		// For https://github.com/valyala/fasthttp/issues/176 .
		resp.Header.SetContentLength(-1)

		// Do not care about memory allocations here, since flate is slow
		// and allocates a lot of memory by itself.
		resp.bodyStream = newCompressedBodyStream(resp.bodyStream, level, compressDeflateBodyStream)
	} else {
		bodyBytes := resp.bodyBytes()
		if len(bodyBytes) < minCompressLen {
			// There is no sense in spending CPU time on small body compression,
			// since there is a very high probability that the compressed
			// body size will be bigger than the original body size.
			return
		}
		w := responseBodyPool.Get()
		w.B = appendDeflateBytesLevel(w.B, bodyBytes, level, inline)

		// Hack: swap resp.body with w.
		if resp.body != nil {
			responseBodyPool.Put(resp.body)
		}
		resp.body = w
		resp.bodyRaw = nil
	}
	resp.Header.SetContentEncodingBytes(strDeflate)
	resp.Header.addVaryBytes(strAcceptEncoding)
}

func (resp *Response) zstdBody(level int) {
	if len(resp.Header.ContentEncoding()) > 0 {
		return
	}

	if !resp.Header.isCompressibleContentType() {
		return
	}

	if resp.Header.StatusCode() == StatusPartialContent {
		resp.Header.addVaryBytes(strAcceptEncoding)
		return
	}

	if resp.bodyStream != nil {
		// Reset Content-Length to -1, since it is impossible
		// to determine body size beforehand of streamed compression.
		// For
		resp.Header.SetContentLength(-1)

		// Do not care about memory allocations here, since flate is slow
		// and allocates a lot of memory by itself.
		resp.bodyStream = newCompressedBodyStream(resp.bodyStream, level, compressZstdBodyStream)
	} else {
		bodyBytes := resp.bodyBytes()
		if len(bodyBytes) < minCompressLen {
			return
		}
		w := responseBodyPool.Get()
		w.B = AppendZstdBytesLevel(w.B, bodyBytes, level)

		if resp.body != nil {
			responseBodyPool.Put(resp.body)
		}
		resp.body = w
		resp.bodyRaw = nil
	}
	resp.Header.SetContentEncodingBytes(strZstd)
	resp.Header.addVaryBytes(strAcceptEncoding)
}

type compressedBodyStream struct {
	r io.ReadCloser // compressed output, started by the first Read

	bodyStream io.Reader
	level      int
	compress   compressBodyStream

	done        chan struct{}
	compressErr error

	startOnce     sync.Once
	closeReadOnce sync.Once
	closeReadErr  error

	originalLock   sync.Mutex
	originalClosed bool
	closeErr       error
	// closePanic is the panic recovered from the body stream's Close.
	closePanic *ErrBodyStreamWritePanic
}

// Read starts compressing on the first call, so the body stream is read only
// once the server writes the body, after the headers.
func (s *compressedBodyStream) Read(p []byte) (int, error) {
	s.startOnce.Do(func() { s.r = NewStreamReader(s.write) })
	return s.read(p)
}

func (s *compressedBodyStream) read(p []byte) (int, error) {
	if s.r == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := s.r.Read(p)
	if err == io.EOF {
		err = s.terminalError(err)
	}
	return n, err
}

// A concurrent Close can end the pipe before compression finishes.
func (s *compressedBodyStream) terminalError(err error) error {
	select {
	case <-s.done:
		if s.compressErr != nil {
			return s.compressErr
		}
	default:
	}
	return err
}

func (s *compressedBodyStream) Close() error {
	s.closeReadOnce.Do(func() {
		started := true
		s.startOnce.Do(func() { started = false })
		if !started {
			// A body discarded unread, as for HEAD, is closed like an
			// uncompressed one.
			s.closeReadErr = s.closeOriginal(nil)
			return
		}
		s.closeReadErr = s.r.Close()
		if err := s.closeOriginalForDiscard(); s.closeReadErr == nil {
			s.closeReadErr = err
		}
	})
	err := s.closeReadErr
	select {
	case <-s.done:
		if err == nil {
			err = s.closeErr
		}
	default:
	}
	return err
}

func (s *compressedBodyStream) write(sw *bufio.Writer) {
	// done is closed however the compressor ends. A Read or a Close of the
	// body stream that panics is the stream's failure, as it is for a body
	// that isn't compressed: on this goroutine nothing else would recover
	// it.
	defer close(s.done)
	s.compressErr = s.recoverCompress(sw)
	s.closeErr = s.recoverCloseOriginal(s.compressErr)
}

func (s *compressedBodyStream) recoverCompress(sw *bufio.Writer) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = newBodyStreamWritePanic(recovered)
		}
	}()
	return s.compress(sw, s.bodyStream, s.level)
}

func (s *compressedBodyStream) recoverCloseOriginal(wErr error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.closePanic = newBodyStreamWritePanic(recovered)
			err = s.closePanic
		}
	}()
	return s.closeOriginal(wErr)
}

// recoveredClosePanic returns the panic of the body stream's Close that the
// compressor's goroutine recovered, if it has ended and did. An error the
// Close returned isn't one, whatever it wraps.
func (s *compressedBodyStream) recoveredClosePanic() *ErrBodyStreamWritePanic {
	select {
	case <-s.done:
		return s.closePanic
	default:
		return nil
	}
}

// asCompressedBodyStream returns the compressed body bodyStream is, or
// nil.
func asCompressedBodyStream(bodyStream io.Reader) *compressedBodyStream {
	switch bodyStream := bodyStream.(type) {
	case *compressedBodyStream:
		return bodyStream
	case *boundedCompressedBodyStream:
		return &bodyStream.compressedBodyStream
	}
	return nil
}

func (s *compressedBodyStream) closeOriginal(wErr error) error {
	s.originalLock.Lock()
	defer s.originalLock.Unlock()

	var err error
	if !s.originalClosed {
		// Before the call: a Close that panicked isn't tried again.
		s.originalClosed = true
		if bsc, ok := s.bodyStream.(io.Closer); ok {
			err = bsc.Close()
		}
	}
	if bsc, ok := s.bodyStream.(ReadCloserWithError); ok {
		if errc := bsc.CloseWithError(wErr); err == nil {
			err = errc
		}
	}
	if bsr, ok := s.bodyStream.(*requestStream); ok && bsr.releaseOnClose {
		releaseRequestStream(bsr)
	}
	return err
}

func (s *compressedBodyStream) closeOriginalForDiscard() error {
	// FS readers return to their pool on Close. Only the compression
	// goroutine can release them once it has finished reading.
	switch s.bodyStream.(type) {
	case *fsSmallFileReader, *bigFileReader:
		return nil
	}

	s.originalLock.Lock()
	defer s.originalLock.Unlock()

	if s.originalClosed {
		return nil
	}
	bsc, ok := s.bodyStream.(io.Closer)
	if !ok {
		return nil
	}
	s.originalClosed = true
	return bsc.Close()
}

type compressBodyStream func(sw *bufio.Writer, bodyStream io.Reader, level int) error

func newCompressedBodyStream(bodyStream io.Reader, level int, compress compressBodyStream) io.ReadCloser {
	if _, ok := bodyStream.(*streamPipe); ok {
		return newBoundedCompressedBodyStream(bodyStream, level, compress)
	}
	return &compressedBodyStream{
		bodyStream: bodyStream,
		level:      level,
		compress:   compress,
		done:       make(chan struct{}),
	}
}

func compressBrotliBodyStream(sw *bufio.Writer, bodyStream io.Reader, level int) error {
	zw := acquireStacklessBrotliWriter(sw, level)
	fw := &flushWriter{
		wf: zw,
		bw: sw,
	}
	_, wErr := copyBodyStream(fw, bodyStream)
	_ = releaseStacklessBrotliWriter(zw, level)
	return wErr
}

func compressGzipBodyStream(sw *bufio.Writer, bodyStream io.Reader, level int) error {
	zw := acquireStacklessGzipWriter(sw, level)
	fw := &flushWriter{
		wf: zw,
		bw: sw,
	}
	_, wErr := copyBodyStream(fw, bodyStream)
	_ = releaseStacklessGzipWriter(zw, level)
	return wErr
}

func compressDeflateBodyStream(sw *bufio.Writer, bodyStream io.Reader, level int) error {
	zw := acquireStacklessDeflateWriter(sw, level)
	fw := &flushWriter{
		wf: zw,
		bw: sw,
	}
	_, wErr := copyBodyStream(fw, bodyStream)
	_ = releaseStacklessDeflateWriter(zw, level)
	return wErr
}

func compressZstdBodyStream(sw *bufio.Writer, bodyStream io.Reader, level int) error {
	zw := acquireStacklessZstdWriter(sw, level)
	fw := &flushWriter{
		wf: zw,
		bw: sw,
	}
	_, wErr := copyBodyStream(fw, bodyStream)
	_ = releaseStacklessZstdWriter(zw, level)
	return wErr
}

func closeBodyStreamReader(bodyStream io.Reader, wErr error) error {
	var err error
	if bsc, ok := bodyStream.(io.Closer); ok {
		err = bsc.Close()
	}
	if bsc, ok := bodyStream.(ReadCloserWithError); ok {
		if errc := bsc.CloseWithError(wErr); err == nil {
			err = errc
		}
	}
	if bsr, ok := bodyStream.(*requestStream); ok && bsr.releaseOnClose {
		releaseRequestStream(bsr)
	}
	return err
}

// Bodies with sizes smaller than minCompressLen aren't compressed at all.
const minCompressLen = 200

type writeFlusher interface {
	io.Writer
	Flush() error
}

type flushWriter struct {
	wf writeFlusher
	bw *bufio.Writer
}

func (w *flushWriter) Write(p []byte) (int, error) {
	n, err := w.wf.Write(p)
	if err != nil {
		return 0, err
	}
	if err = w.wf.Flush(); err != nil {
		return 0, err
	}
	if err = w.bw.Flush(); err != nil {
		return 0, err
	}
	return n, nil
}

func (w *flushWriter) WriteString(s string) (int, error) {
	return w.Write(s2b(s))
}

// Write writes response to w.
//
// Write doesn't flush response to w for performance reasons.
//
// See also WriteTo.
func (resp *Response) Write(w *bufio.Writer) error {
	return resp.write(nil, w)
}

// write serializes the response into w. conn must be the connection w buffers
// for, or nil.
func (resp *Response) write(conn net.Conn, w *bufio.Writer) error {
	sendBody := !resp.mustSkipBody()

	if resp.bodyStream != nil {
		return resp.writeBodyStream(w, sendBody)
	}

	body := resp.bodyBytes()
	bodyLen := len(body)
	if sendBody || bodyLen > 0 {
		resp.Header.SetContentLength(bodyLen)
	}
	if sendBody && len(resp.Header.trailer) > 0 && resp.Header.IsHTTP11() {
		resp.Header.SetContentLength(-1)
		dateTrailer := resp.Header.allowsDateTrailer()
		if err := resp.Header.Write(w); err != nil {
			return err
		}
		if err := writeBufferedBodyChunked(w, body); err != nil {
			return err
		}
		return resp.Header.writeTrailer(w, dateTrailer)
	}
	header := resp.Header.serialize(w)
	// A response the buffer cannot hold at all costs a partial copy and a
	// second write; writev sends both pieces from where they already are.
	if sendBody && bodyLen > 0 && len(header)+bodyLen > w.Size() {
		if vw := vectorWriter(conn); vw != nil {
			return resp.writeVectored(vw, w, header, body)
		}
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	if sendBody {
		if _, err := w.Write(body); err != nil {
			return err
		}
	}
	return nil
}

// writeVectored sends the header and body to vw as one writev. w buffers for
// vw, so what it still holds has to go out first to keep the order; a header
// built in w's free space stays intact through that flush.
func (resp *Response) writeVectored(vw io.Writer, w *bufio.Writer, header, body []byte) error {
	if w.Buffered() > 0 {
		if err := w.Flush(); err != nil {
			return err
		}
	}
	resp.vec[0], resp.vec[1] = header, body
	resp.bufs = resp.vec[:]
	_, err := resp.bufs.WriteTo(vw)
	// WriteTo consumes the slice, but the array still refers to the body; a
	// pooled response must not hold it.
	resp.bufs = nil
	resp.vec[0], resp.vec[1] = nil, nil
	return err
}

// vectorWriter returns c when net.Buffers writes to it with a single writev,
// and nil otherwise. On anything else, a TLS connection above all, net.Buffers
// falls back to writing the pieces one at a time.
func vectorWriter(c net.Conn) io.Writer {
	switch c := c.(type) {
	case *net.TCPConn:
		return c
	case *net.UnixConn:
		return c
	case *perIPConn:
		// It only overrides Close.
		return vectorWriter(c.Conn)
	}
	return nil
}

func (req *Request) writeBodyStream(w *bufio.Writer) error {
	var err error

	contentLength := req.Header.ContentLength()
	if req.Header.disableSpecialHeader && req.Header.contentLength != -2 {
		// SetBodyStream's size is authoritative for outgoing raw headers.
		// A parsed raw request has no dedicated size, so use its validated
		// framing field when forwarding its body stream.
		contentLength = req.Header.contentLength
	}
	if contentLength < 0 && !req.Header.disableSpecialHeader {
		if size := limitedReaderSize(req.bodyStream); size >= 0 {
			contentLength = size
			req.Header.SetContentLength(contentLength)
		}
	}
	if req.Header.disableSpecialHeader {
		if err = req.Header.setRawBodyFraming(contentLength, true); err != nil {
			_ = req.closeBodyStream()
			return err
		}
	} else if contentLength < 0 {
		req.Header.SetContentLength(-1)
	}
	req.Header.written = true
	if err = req.writeHeader(w); err == nil {
		if contentLength >= 0 {
			err = writeBodyFixedSize(w, req.bodyStream, int64(contentLength), &req.bodyStreamWriter)
		} else if err = writeBodyChunked(w, req.bodyStream); err == nil {
			err = req.Header.writeTrailer(w)
		}
	}
	req.Header.written = false
	errc := req.closeBodyStream()
	if err == nil {
		err = errc
	}
	return err
}

// ErrBodyStreamWritePanic is returned when panic happens during writing body stream.
type ErrBodyStreamWritePanic struct {
	error
}

func newBodyStreamWritePanic(recovered any) *ErrBodyStreamWritePanic {
	return &ErrBodyStreamWritePanic{
		error: fmt.Errorf("panic while writing body stream: %+v", recovered),
	}
}

func (resp *Response) writeBodyStream(w *bufio.Writer, sendBody bool) (err error) {
	resp.Header.written = true
	defer func() {
		resp.Header.written = false
		if r := recover(); r != nil {
			err = newBodyStreamWritePanic(r)
		}
	}()

	contentLength := resp.Header.ContentLength()
	if contentLength < 0 {
		if size := limitedReaderSize(resp.bodyStream); size >= 0 {
			contentLength = size
			resp.Header.SetContentLength(contentLength)
		}
	}
	if contentLength >= 0 {
		if err = resp.Header.Write(w); err == nil {
			if resp.ImmediateHeaderFlush {
				err = w.Flush()
			}
			if err == nil && sendBody {
				err = writeBodyFixedSize(w, resp.bodyStream, int64(contentLength), &resp.bodyStreamWriter)
			}
		}
	} else {
		resp.Header.SetContentLength(-1)
		// Closing the connection ends the body for HTTP/1.0.
		untilClose := !resp.Header.IsHTTP11() && resp.Header.ConnectionClose()
		if untilClose {
			resp.Header.h = delAllArgs(resp.Header.h, HeaderTransferEncoding)
		}
		// Decided with the header section: the stream may set a Date later.
		dateTrailer := resp.Header.allowsDateTrailer()
		if err = resp.Header.Write(w); err == nil {
			if resp.ImmediateHeaderFlush {
				err = w.Flush()
			}
			// Trailers frame the body, so a response without one has none.
			if err == nil && sendBody {
				if untilClose {
					err = writeBodyUnframed(w, resp.bodyStream)
				} else if err = writeBodyChunked(w, resp.bodyStream); err == nil {
					err = resp.Header.writeTrailer(w, dateTrailer)
				}
			}
		}
	}
	errc := resp.closeBodyStream(err)
	if err == nil {
		err = errc
	}
	return err
}

func (req *Request) closeBodyStream() error {
	if req.bodyStream == nil {
		return nil
	}
	var err error
	if bsc, ok := req.bodyStream.(io.Closer); ok {
		err = bsc.Close()
	}
	// A *requestStream reads directly from the connection, so the server loop
	// owns it: it drains any unread body and returns the stream to the pool
	// once the connection can be reused, or drops it when closing. Releasing it
	// here would let a handler abandon an unread body and desync the next
	// request, so leave that to the server.
	req.bodyStream = nil
	return err
}

func (resp *Response) closeBodyStream(wErr error) error {
	if resp.bodyStream == nil {
		return nil
	}
	err := closeBodyStreamReader(resp.bodyStream, wErr)
	resp.bodyStream = nil
	return err
}

// String returns request representation.
//
// Returns error message instead of request representation on error.
//
// Use Write instead of String for performance-critical code.
func (req *Request) String() string {
	return getHTTPString(req)
}

// String returns response representation.
//
// Returns error message instead of response representation on error.
//
// Use Write instead of String for performance-critical code.
func (resp *Response) String() string {
	return getHTTPString(resp)
}

// SetUserValue stores the given value (arbitrary object)
// under the given key in Request.
//
// The value stored in Request may be obtained by UserValue*.
//
// This functionality may be useful for passing arbitrary values between
// functions involved in request processing.
//
// All the values are removed from Request after returning from the top
// RequestHandler. Additionally, Close method is called on each value
// implementing io.Closer before removing the value from Request.
func (req *Request) SetUserValue(key, value any) {
	req.userValues.Set(key, value)
}

// SetUserValueBytes stores the given value (arbitrary object)
// under the given key in Request.
//
// The value stored in Request may be obtained by UserValue*.
//
// This functionality may be useful for passing arbitrary values between
// functions involved in request processing.
//
// All the values stored in Request are deleted after returning from RequestHandler.
func (req *Request) SetUserValueBytes(key []byte, value any) {
	req.userValues.SetBytes(key, value)
}

// UserValue returns the value stored via SetUserValue* under the given key.
func (req *Request) UserValue(key any) any {
	return req.userValues.Get(key)
}

// UserValueBytes returns the value stored via SetUserValue*
// under the given key.
func (req *Request) UserValueBytes(key []byte) any {
	return req.userValues.GetBytes(key)
}

// VisitUserValues calls visitor for each existing userValue with a key that is a string or []byte.
//
// visitor must not retain references to key and value after returning.
// Make key and/or value copies if you need storing them after returning.
func (req *Request) VisitUserValues(visitor func([]byte, any)) {
	for i, n := 0, len(req.userValues.entries); i < n; i++ {
		kv := &req.userValues.entries[i]
		if key, ok := kv.key.(string); ok {
			visitor(s2b(key), kv.value)
		}
	}
}

// VisitUserValuesAll calls visitor for each existing userValue.
//
// visitor must not retain references to key and value after returning.
// Make key and/or value copies if you need storing them after returning.
func (req *Request) VisitUserValuesAll(visitor func(any, any)) {
	for i, n := 0, len(req.userValues.entries); i < n; i++ {
		kv := &req.userValues.entries[i]
		if _, removed := kv.key.(removedUserDataKey); !removed {
			visitor(kv.key, kv.value)
		}
	}
}

// ResetUserValues allows to reset user values from Request Context.
func (req *Request) ResetUserValues() {
	req.userValues.Reset()
}

// RemoveUserValue removes the given key and the value under it in Request.
func (req *Request) RemoveUserValue(key any) {
	req.userValues.Remove(key)
}

// RemoveUserValueBytes removes the given key and the value under it in Request.
func (req *Request) RemoveUserValueBytes(key []byte) {
	req.userValues.RemoveBytes(key)
}

func getHTTPString(hw httpWriter) string {
	w := bytebufferpool.Get()
	defer bytebufferpool.Put(w)

	bw := bufio.NewWriter(w)
	if err := hw.Write(bw); err != nil {
		return err.Error()
	}
	if err := bw.Flush(); err != nil {
		return err.Error()
	}
	s := string(w.B)
	return s
}

type httpWriter interface {
	Write(w *bufio.Writer) error
}

// BodyWriterTo lets a body stream control whether fasthttp may use WriteTo
// instead of Read when consuming the stream.
//
// Returning false from SupportsBodyWriteTo forces fasthttp to use Read.
// Returning true permits fasthttp to use WriteTo. Existing body-copy paths
// retain their historical io.WriterTo behavior for streams that do not
// implement BodyWriterTo, while direct unknown-size chunked framing uses Read
// for unmarked streams.
//
// SupportsBodyWriteTo must return true only when WriteTo can safely replace
// Read, including any pacing, accounting, transformations, or other observable
// side effects Read performs — emitting the same eventual bytes is not enough.
// A bare io.WriterTo check is avoided for direct chunked framing because a
// WriteTo promoted from an embedded reader would opt in by accident and bypass
// an overridden Read; the bool also lets an embedding type opt back out.
type BodyWriterTo interface {
	io.WriterTo
	SupportsBodyWriteTo() bool
}

type chunkedBodyWriter struct {
	w   *bufio.Writer
	err error
}

func (cw *chunkedBodyWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil // an empty chunk marks end-of-stream
	}
	if err := writeChunk(cw.w, p); err != nil {
		cw.err = err
		return 0, err
	}
	return len(p), nil
}

// writeBodyChunked flushes each chunk; the last one stays buffered for the
// trailer section that completes the body.
func writeBodyChunked(w *bufio.Writer, r io.Reader) error {
	// Frame WriteTo output directly, skipping copyBufPool, for bodies whose
	// WriteTo is known to match reading.
	var wt io.WriterTo
	switch v := r.(type) {
	case *bytes.Reader:
		wt = v
	case *bytes.Buffer:
		wt = v
	default:
		if bwt, ok := r.(BodyWriterTo); ok && bwt.SupportsBodyWriteTo() {
			wt = bwt
		}
	}
	if wt != nil {
		cw := chunkedBodyWriter{w: w}
		if _, err := wt.WriteTo(&cw); err != nil {
			return err
		}
		if cw.err != nil {
			return cw.err
		}
		return writeChunkNoFlush(w, nil)
	}

	err := writeBodyReads(w, r, true)
	if err == nil {
		err = writeChunkNoFlush(w, nil)
	}
	return err
}

// writeBodyUnframed writes the body as it is, so the caller must close the
// connection after it.
func writeBodyUnframed(w *bufio.Writer, r io.Reader) error {
	return writeBodyReads(w, r, false)
}

// writeBodyReads writes and flushes what each Read returns until EOF, as a
// chunk if chunked is set.
func writeBodyReads(w *bufio.Writer, r io.Reader, chunked bool) error {
	vbuf := copyBufPool.Get()
	buf := vbuf.([]byte) //nolint:forcetypeassert

	var err error
	var n int
	for {
		n, err = r.Read(buf)
		if n > 0 {
			var writeErr error
			if chunked {
				writeErr = writeChunk(w, buf[:n])
			} else if _, writeErr = w.Write(buf[:n]); writeErr == nil {
				writeErr = w.Flush()
			}
			if writeErr != nil {
				err = writeErr
				break
			}
		}
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			break
		}
	}

	copyBufPool.Put(vbuf)
	return err
}

// hasUnknownBodySize reports whether writeBodyStream can't send a Content-Length.
func (resp *Response) hasUnknownBodySize() bool {
	return resp.bodyStream != nil && resp.Header.ContentLength() < 0 && limitedReaderSize(resp.bodyStream) < 0
}

// limitedReaderSize returns the number of bytes left in an io.LimitedReader.
// It returns a negative size for other readers, and if the size doesn't fit in
// an int.
func limitedReaderSize(r io.Reader) int {
	lr, ok := r.(*io.LimitedReader)
	if !ok {
		return -1
	}
	size := int(lr.N)
	if int64(size) != lr.N {
		return -1
	}
	return size
}

func writeBodyFixedSize(w *bufio.Writer, r io.Reader, size int64, bodyWriter **fixedSizeBodyWriter) error {
	// Keep using a stream's WriterTo when available, but never let it write
	// past the advertised size onto a persistent connection.
	// Reuse the request or response's state to avoid allocating a writer.
	if *bodyWriter == nil {
		*bodyWriter = &fixedSizeBodyWriter{}
	}
	bw := *bodyWriter
	*bw = fixedSizeBodyWriter{w: w, remaining: size}
	defer func() {
		*bw = fixedSizeBodyWriter{}
	}()
	n, err := copyBodyStream(bw, r)
	if bw.overrun && err == nil {
		err = errBodyStreamTooLong
	}

	if n != size && err == nil {
		err = fmt.Errorf("copied %d bytes from body stream instead of %d bytes", n, size)
	}
	return err
}

var errBodyStreamTooLong = errors.New("fasthttp: body stream exceeds content-length")

type fixedSizeBodyWriter struct {
	w             *bufio.Writer
	limitedReader io.LimitedReader
	remaining     int64
	overrunBuf    [1]byte
	overrun       bool
}

func (w *fixedSizeBodyWriter) ReadFrom(r io.Reader) (int64, error) {
	stream := r
	var limited *io.LimitedReader
	if lr, ok := r.(*io.LimitedReader); ok {
		limited = lr
		stream = lr.R
	}
	if _, ok := stream.(*os.File); ok && w.remaining > maxSmallFileSize {
		// An empty output buffer allows ReadFrom to use sendfile for large files.
		if err := w.w.Flush(); err != nil {
			return 0, err
		}
	}
	// Keep a file or socket directly inside one LimitedReader so ReadFrom can
	// use sendfile or splice while bounding the bytes sent to the connection.
	w.limitedReader = io.LimitedReader{R: stream, N: w.remaining}
	if limited != nil {
		w.limitedReader.N = min(w.limitedReader.N, limited.N)
	}
	n, err := w.w.ReadFrom(&w.limitedReader)
	w.remaining -= n
	if limited != nil {
		limited.N -= n
	}
	if err != nil || w.remaining > 0 {
		return n, err
	}
	// A file may have grown since its size was measured. Match SendFile by
	// stopping successfully at the advertised size.
	if _, ok := r.(*os.File); ok {
		return n, nil
	}
	// The bounded copy stops at the body size. Check the original stream for
	// EOF without allowing an extra byte into the output buffer.
	for range 100 {
		nr, readErr := r.Read(w.overrunBuf[:])
		if nr > 0 {
			w.overrun = true
			return n, errBodyStreamTooLong
		}
		if readErr == io.EOF {
			return n, nil
		}
		if readErr != nil {
			return n, readErr
		}
	}
	return n, io.ErrNoProgress
}

func (w *fixedSizeBodyWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		w.overrun = true
		p = p[:int(w.remaining)]
	}
	n, err := w.w.Write(p)
	w.remaining -= int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	// Flush a full buffer before the copy loop reads more of the body,
	// matching bufio.Writer.ReadFrom's streaming behavior.
	if err == nil && w.w.Available() == 0 {
		err = w.w.Flush()
	}
	if w.overrun && err == nil {
		err = errBodyStreamTooLong
	}
	return n, err
}

func (w *fixedSizeBodyWriter) WriteString(s string) (int, error) {
	return w.Write(s2b(s))
}

func copyBodyStream(w io.Writer, r io.Reader) (int64, error) {
	if bwt, ok := r.(BodyWriterTo); ok {
		if bwt.SupportsBodyWriteTo() {
			return bwt.WriteTo(w)
		}

		vbuf := copyBufPool.Get()
		buf := vbuf.([]byte) //nolint:forcetypeassert
		n, err := copyBuffer(w, r, buf)
		copyBufPool.Put(vbuf)
		return n, err
	}

	return copyZeroAlloc(w, r)
}

// copyZeroAlloc optimizes io.Copy by calling ReadFrom or WriteTo only when
// copying between os.File and net.TCPConn. If the reader has a WriteTo
// method, it uses WriteTo for copying; if the writer has a ReadFrom method,
// it uses ReadFrom for copying. If neither method is available, it gets a
// buffer from sync.Pool to perform the copy.
//
// io.CopyBuffer always uses the WriterTo or ReadFrom interface if it's
// available. however, os.File and net.TCPConn unfortunately have a
// fallback in their WriterTo that calls io.Copy if sendfile isn't possible.
//
// See issue: https://github.com/valyala/fasthttp/issues/1889
//
// sendfile can only be triggered when copying between os.File and net.TCPConn.
// Since the function confirming zero-copy is a private function, we use
// ReadFrom only in this specific scenario. For all other cases, we prioritize
// using our own copyBuffer method.
//
// o: our copyBuffer
// r: readFrom
// w: writeTo
//
// write\read *File  *TCPConn  writeTo  other
// *File        o       r         w       o
// *TCPConn    w,r      o         w       o
// readFrom     r       r         w       r
// other        o       o         w       o
//
//nolint:dupword
func copyZeroAlloc(w io.Writer, r io.Reader) (int64, error) {
	var readerIsFile, readerIsConn bool

	switch r := r.(type) {
	case *os.File:
		readerIsFile = true
	case *net.TCPConn:
		readerIsConn = true
	case io.WriterTo:
		return r.WriteTo(w)
	}

	switch w := w.(type) {
	case *os.File:
		if readerIsConn {
			return w.ReadFrom(r)
		}
	case *net.TCPConn:
		if readerIsFile {
			// Benchmark tests show that on Windows, WriteTo performs
			// significantly better than ReadFrom. On Linux, however,
			// ReadFrom slightly outperforms WriteTo. When possible,
			// copyZeroAlloc aims to perform  better than or as well
			// as io.Copy, so we use WriteTo whenever possible for
			// optimal performance.
			if rt, ok := r.(io.WriterTo); ok {
				return rt.WriteTo(w)
			}
			return w.ReadFrom(r)
		}
	case io.ReaderFrom:
		return w.ReadFrom(r)
	}

	vbuf := copyBufPool.Get()
	buf := vbuf.([]byte) //nolint:forcetypeassert
	n, err := copyBuffer(w, r, buf)
	copyBufPool.Put(vbuf)
	return n, err
}

// copyBuffer is rewritten from io.copyBuffer. We do not check if src has a
// WriteTo method, if dst has a ReadFrom method, or if buf is empty.
func copyBuffer(dst io.Writer, src io.Reader, buf []byte) (written int64, err error) {
	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[0:nr])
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
	}
	return written, err
}

var copyBufPool = sync.Pool{
	New: func() any {
		return make([]byte, 4096)
	},
}

func writeChunk(w *bufio.Writer, b []byte) error {
	if err := writeChunkNoFlush(w, b); err != nil {
		return err
	}
	return w.Flush()
}

func writeChunkNoFlush(w *bufio.Writer, b []byte) error {
	n := len(b)
	if err := writeHexInt(w, n); err != nil {
		return err
	}
	if _, err := w.Write(strCRLF); err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	// If is end chunk, write CRLF after writing trailer
	if n > 0 {
		if _, err := w.Write(strCRLF); err != nil {
			return err
		}
	}
	return nil
}

func writeBufferedBodyChunked(w *bufio.Writer, body []byte) error {
	if len(body) > 0 {
		if err := writeChunkNoFlush(w, body); err != nil {
			return err
		}
	}
	return writeChunkNoFlush(w, nil)
}

// ErrBodyTooLarge is returned if either request or response body exceeds
// the given limit.
var ErrBodyTooLarge = errors.New("fasthttp: body size exceeds the given limit")

var limitedReaderPool = sync.Pool{
	New: func() any { return new(io.LimitedReader) },
}

func copyZeroAllocWithLimit(w io.Writer, r io.Reader, maxBodySize int) (int64, error) {
	if maxBodySize <= 0 {
		return copyZeroAlloc(w, r)
	}

	// One byte more than the limit is let through, to tell a body of exactly
	// that size from a larger one. The largest limit is left as it is, since
	// one more would overflow and make every body too large, and no body is
	// that large.
	limit := int64(maxBodySize)
	if limit < math.MaxInt64 {
		limit++
	}
	lr := limitedReaderPool.Get().(*io.LimitedReader) //nolint:forcetypeassert
	lr.R = r
	lr.N = limit
	n, err := copyZeroAlloc(w, lr)
	if err == nil && lr.N <= 0 {
		err = ErrBodyTooLarge
	}
	lr.R = nil
	limitedReaderPool.Put(lr)
	return n, err
}

func readBody(r *bufio.Reader, contentLength, maxBodySize int, dst []byte) ([]byte, error) {
	if maxBodySize > 0 && contentLength > maxBodySize {
		return dst, ErrBodyTooLarge
	}
	return appendBodyFixedSize(r, dst, contentLength)
}

func readBodyIdentity(r *bufio.Reader, maxBodySize int, dst []byte) ([]byte, error) {
	dst = dst[:cap(dst)]
	if len(dst) == 0 {
		dst = make([]byte, 1024)
	}
	offset := 0
	for {
		nn, err := r.Read(dst[offset:])
		if nn <= 0 {
			switch {
			case errors.Is(err, io.EOF):
				return dst[:offset], nil
			case err != nil:
				return dst[:offset], err
			default:
				return dst[:offset], fmt.Errorf("bufio read returned (%d, nil)", nn)
			}
		}
		offset += nn
		if maxBodySize > 0 && offset > maxBodySize {
			return dst[:offset], ErrBodyTooLarge
		}
		if len(dst) == offset {
			n := roundUpForSliceCap(2 * offset)
			if maxBodySize > 0 && n > maxBodySize {
				n = maxBodySize + 1
			}
			b := make([]byte, n)
			copy(b, dst)
			dst = b
		}
	}
}

func appendBodyFixedSize(r *bufio.Reader, dst []byte, n int) ([]byte, error) {
	if n == 0 {
		return dst, nil
	}

	offset := len(dst)
	dstLen := offset + n
	if cap(dst) < dstLen {
		b := make([]byte, roundUpForSliceCap(dstLen))
		copy(b, dst)
		dst = b
	}
	dst = dst[:dstLen]

	for {
		nn, err := r.Read(dst[offset:])
		if nn <= 0 {
			switch {
			case errors.Is(err, io.EOF):
				return dst[:offset], io.ErrUnexpectedEOF
			case err != nil:
				return dst[:offset], err
			default:
				return dst[:offset], fmt.Errorf("bufio read returned (%d, nil)", nn)
			}
		}
		offset += nn
		if offset == dstLen {
			return dst, nil
		}
	}
}

// ErrBrokenChunk is returned when server receives a broken chunked body (Transfer-Encoding: chunked).
type ErrBrokenChunk struct {
	error
}

func readBodyChunked(r *bufio.Reader, maxBodySize int, dst []byte) ([]byte, error) {
	if len(dst) > 0 {
		// data integrity might be in danger. No idea what we received,
		// but nothing we should write to.
		panic("BUG: expected zero-length buffer")
	}

	strCRLFLen := len(strCRLF)
	var excess int
	for {
		chunkSize, err := parseChunkSize(r, &excess)
		if err != nil {
			return dst, err
		}
		if chunkSize == 0 {
			return dst, err
		}
		if maxBodySize > 0 && len(dst)+chunkSize > maxBodySize {
			return dst, ErrBodyTooLarge
		}
		if size := len(dst) + chunkSize + strCRLFLen; len(dst) > 100*1024*1024 && cap(dst) < size {
			// roundUpForSliceCap doesn't round up above 100MB. Grow by a quarter,
			// so that not every further chunk copies the whole body.
			n := len(dst) + len(dst)/4
			if maxBodySize > 0 {
				n = min(n-strCRLFLen, maxBodySize) + strCRLFLen
			}
			if n > size {
				dst = append(make([]byte, 0, n), dst...)
			}
		}
		dst, err = appendBodyFixedSize(r, dst, chunkSize+strCRLFLen)
		if err != nil {
			return dst, err
		}
		if !bytes.Equal(dst[len(dst)-strCRLFLen:], strCRLF) {
			return dst, ErrBrokenChunk{
				error: errors.New("cannot find crlf at the end of chunk"),
			}
		}
		dst = dst[:len(dst)-strCRLFLen]
	}
}

// Limit both a single unterminated chunk extension and the cumulative overhead
// of many small chunks. As in net/http, allow 16 bytes per chunk plus twice
// the chunk size before charging the body-wide allowance.
const maxChunkOverhead = 16 * 1024

func parseChunkSize(r *bufio.Reader, excess *int) (int, error) {
	n, err := readHexInt(r)
	if err != nil {
		return -1, err
	}
	if b, _ := r.Peek(min(2, r.Buffered())); len(b) == 2 && b[0] == '\r' && b[1] == '\n' {
		_, _ = r.Discard(2)
		*excess = max(0, *excess-16-2*n)
		return n, nil
	}
	inExt := false
	afterSizeOWS := false
	extra := 0
	for {
		c, err := r.ReadByte()
		if err != nil {
			return -1, ErrBrokenChunk{
				error: fmt.Errorf("cannot read '\\r' char at the end of chunk size: %w", err),
			}
		}
		if c == '\r' {
			if err := r.UnreadByte(); err != nil {
				return -1, ErrBrokenChunk{
					error: fmt.Errorf("cannot unread '\\r' char at the end of chunk size: %w", err),
				}
			}
			break
		}
		// Security: Don't allow newlines in chunk extensions.
		// This can lead to request smuggling issues with some reverse proxies.
		if c == '\n' {
			return -1, ErrBrokenChunk{
				error: errors.New("invalid character '\\n' after chunk size"),
			}
		}
		extra++
		if extra > maxChunkOverhead {
			return -1, ErrBrokenChunk{error: errors.New("chunk size line too long")}
		}
		if inExt {
			continue
		}
		switch c {
		case ' ', '\t':
			afterSizeOWS = true
			continue
		case ';':
			if afterSizeOWS {
				return -1, ErrBrokenChunk{
					error: fmt.Errorf("invalid character %q after chunk size", c),
				}
			}
			inExt = true
			continue
		default:
			return -1, ErrBrokenChunk{
				error: fmt.Errorf("invalid character %q after chunk size", c),
			}
		}
	}
	err = readCrLf(r)
	if err != nil {
		return -1, err
	}
	*excess = max(0, *excess+extra-16-2*n)
	if *excess > maxChunkOverhead {
		return -1, ErrBrokenChunk{error: errors.New("too much chunk extension overhead")}
	}
	return n, nil
}

func readCrLf(r *bufio.Reader) error {
	for _, exp := range []byte{'\r', '\n'} {
		c, err := r.ReadByte()
		if err != nil {
			return ErrBrokenChunk{
				error: fmt.Errorf("cannot read %q char at the end of chunk size: %w", exp, err),
			}
		}
		if c != exp {
			return ErrBrokenChunk{
				error: fmt.Errorf("unexpected char %q at the end of chunk size: expected %q", c, exp),
			}
		}
	}
	return nil
}

// SetTimeout sets timeout for the request.
//
// If the client has ReadTimeout or WriteTimeout set, the shorter timeout applies.
//
// The following code:
//
//	req.SetTimeout(t)
//	c.Do(&req, &resp)
//
// is equivalent to
//
//	c.DoTimeout(&req, &resp, t)
func (req *Request) SetTimeout(t time.Duration) {
	req.timeout = t
}
