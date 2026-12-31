// Package fasthttpadaptor provides helper functions for converting net/http
// request handlers to fasthttp request handlers.
package fasthttpadaptor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/bodybuffer"
	"github.com/valyala/fasthttp/internal/hijack"
	"github.com/valyala/fasthttp/internal/trailer"
)

const (
	// bufferSize is the size of the buffers of bufferPool.
	bufferSize = 32 << 10

	// largeBodySize is the size of a body above which a response takes a
	// buffer from a pool of large ones.
	largeBodySize = 64 << 10
)

// smallBufferSize is the size of those of smallBufferPool, with which the
// server reads a stream.
const smallBufferSize = 4 << 10

// NewFastHTTPHandlerFunc wraps net/http handler func to fasthttp
// request handler, so it can be passed to fasthttp server.
//
// While this function may be used for easy switching from net/http to fasthttp,
// it has the following drawbacks comparing to using manually written fasthttp
// request handler:
//
//   - A lot of useful functionality provided by fasthttp is missing
//     from net/http handler.
//   - net/http -> fasthttp handler conversion has some overhead,
//     so the returned handler will be always slower than manually written
//     fasthttp handler.
//   - Request bodies are fully buffered via ctx.PostBody() before invoking the
//     adapted handler, even when StreamRequestBody is enabled. As a result,
//     http.ResponseController.SetReadDeadline cannot control upload read timeouts.
//   - Hijack after Flush returns http.ErrNotSupported because the server
//     has already taken over the response stream.
//
// So it is advisable using this function only for quick net/http -> fasthttp
// switching. Then manually convert net/http handlers to fasthttp handlers
// according to https://github.com/valyala/fasthttp#switching-from-nethttp-to-fasthttp .
func NewFastHTTPHandlerFunc(h http.HandlerFunc) fasthttp.RequestHandler {
	return NewFastHTTPHandler(h)
}

// NewFastHTTPHandler wraps net/http handler to fasthttp request handler,
// so it can be passed to fasthttp server.
//
// While this function may be used for easy switching from net/http to fasthttp,
// it has the following drawbacks comparing to using manually written fasthttp
// request handler:
//
//   - A lot of useful functionality provided by fasthttp is missing
//     from net/http handler.
//   - net/http -> fasthttp handler conversion has some overhead,
//     so the returned handler will be always slower than manually written
//     fasthttp handler.
//   - Request bodies are fully buffered via ctx.PostBody() before invoking the
//     adapted handler, even when StreamRequestBody is enabled. As a result,
//     http.ResponseController.SetReadDeadline cannot control upload read timeouts.
//   - Hijack after Flush returns http.ErrNotSupported because the server
//     has already taken over the response stream.
//
// The request's Context wraps the RequestCtx rather than being it: a type
// assertion to *fasthttp.RequestCtx fails, while Value reads the user values
// set on the RequestCtx. See RequestCtxKey for the lifetime of the RequestCtx
// itself. The context is canceled when the server shuts down or ServeHTTP
// returns. For a flushed response without a body (such as HEAD, 204 or 304),
// it is also canceled when the server closes the response stream.
// After Flush on a HEAD request, Write discards the data without an error
// unless the status code itself forbids a body. A streaming handler must
// watch r.Context().Done() to know when to stop.
//
// After Hijack, the adapted handler keeps the request's current context values.
// Ownership of values implementing io.Closer moves to ServeHTTP. They are
// removed from the fasthttp request and closed when ServeHTTP returns.
//
// A handler can keep running after Flush or Hijack while the server is done
// with the RequestCtx and reuses it: a flushed response whose client went away
// isn't read to its end. So after Flush the rest of the request body is a
// copy. After a flushed response without a body, as to a HEAD request, the
// server waits for ServeHTTP to return, like net/http. After Hijack the body
// mustn't be read, as http.Hijacker says. Reading it fails with
// http.ErrBodyReadAfterClose, except for the http.NoBody of a request without
// a body or trailers, which returns io.EOF.
//
// After Flush, Value answers for the user values the RequestCtx had then:
//
//   - a []byte value that is a part of the request, see Request.HoldsBytes, is
//     a copy, as it is after Hijack. Any other value is the one that was set,
//     and what it refers to is the application's to keep valid, a part of the
//     request in a struct included;
//   - a value that implements io.Closer stays the RequestCtx's, which closes
//     it with the request or when its user values are reset. Value returns
//     what the RequestCtx has under its key until the server is done with the
//     response, and nil after that;
//   - RequestCtxKey returns the RequestCtx until the server is done with the
//     response, and nil after that.
//
// What a handler leaves running when ServeHTTP returns, as http.TimeoutHandler
// does after a timeout, can't read the request that the RequestCtx serves
// next either. From then on the body is as after Hijack, as in net/http.
// Without a Flush or Hijack, Value keeps answering for the user values set by
// then, as described above, but returns nil for those that implement io.Closer
// and for RequestCtxKey.
//
// So it is advisable using this function only for quick net/http -> fasthttp
// switching. Then manually convert net/http handlers to fasthttp handlers
// according to https://github.com/valyala/fasthttp#switching-from-nethttp-to-fasthttp .
func NewFastHTTPHandler(h http.Handler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		w := acquireWriter(ctx)
		var r http.Request
		if err := convertRequest(ctx, &r, true, &w.body); err != nil {
			ctx.Logger().Printf("cannot parse requestURI %q: %v", r.RequestURI, err)
			ctx.Error("Internal Server Error", fasthttp.StatusInternalServerError)
			return
		}

		req := r.WithContext(&w.requestContext)
		// Serve the net/http handler concurrently so we can react to Flush/Hijack.
		go func() {
			defer func() {
				w.requestContext.cancel()
				w.mu.Lock()
				w.returned = true
				w.keepStatus()
				w.mu.Unlock()
				// The server may reuse the RequestCtx once it is told that
				// ServeHTTP returned, but the handler can have left something
				// running that uses the request.
				w.body.end()
				w.requestContext.end(ctx)
				// Like net/http, remove temporary uploads when ServeHTTP returns.
				if req.MultipartForm != nil {
					_ = req.MultipartForm.RemoveAll()
				}
				if rec := recover(); rec != nil {
					// An invalid upstream status can reach WriteHeader via ReverseProxy.
					mode := modePanicked
					_, invalidStatus := rec.(invalidStatusCode)
					if rec == http.ErrAbortHandler || invalidStatus {
						mode = modeAborted
					}
					if w.pw != nil {
						// The stream is the server's now: the exit is recorded
						// while the request is still ours, then the pipe error
						// cuts the connection. The server may still be setting
						// it up for a Flush on another goroutine.
						w.streamReady.Wait()
						w.stream.fail(ctx, rec)
						_ = w.pw.CloseWithError(io.ErrUnexpectedEOF)
					} else if rec == http.ErrAbortHandler {
						// An abort is quiet.
					} else if values := w.requestContext.detachedValues(); values != nil {
						// The RequestCtx may be another request's since the Hijack.
						values.logPanic(req, rec)
					} else {
						ctx.Logger().Printf("panic in net/http handler: %v", rec)
					}

					select {
					case w.requestContext.modeCh <- mode:
					default:
					}
				} else {
					// Signal completion if no other mode was selected yet.
					select {
					case w.requestContext.modeCh <- modeDone:
					default:
					}
				}

				_ = w.Close()
				if w.hijacked.Load() {
					w.requestContext.closeDetached()
				}
			}()

			h.ServeHTTP(w, req)
		}()

		// Decide mode by first event.
		mode := w.requestContext.nextMode()
		if mode == modeDone || mode == modeFlushed {
			ctx.SetStatusCode(w.status())
		}
		switch mode {
		case modeDone:
			// Buffered, no Flush() nor Hijack().
			// The framing is the one committed with the header, or the final
			// header map's when the handler never committed one.
			f := w.frame
			if !w.committed {
				f = frameOf(w.Header())
			}
			carry := carriesTrailers(ctx, f)
			announced := f.announce(ctx, carry)
			haveContentType := f.suppressContentType(ctx)
			for k, vv := range w.Header() {
				if k == fasthttp.HeaderContentType {
					if f.noType {
						continue
					}
					haveContentType = !noContentType(vv)
				}
				if isTrailerField(k, announced) {
					continue
				}

				for _, v := range vv {
					ctx.Response.Header.Add(k, v)
				}
			}

			if !haveContentType {
				// From net/http.ResponseWriter.Write:
				// If the Header does not contain a Content-Type line, Write adds a Content-Type set
				// to the result of passing the initial 512 bytes of written data to DetectContentType.
				// An encoded body is not sniffed there, and gets no Content-Type.
				l := min(len(w.responseBody), 512)
				if f.encoded {
					ctx.Response.Header.SetNoDefaultContentType(true)
				} else if l > 0 {
					ctx.Response.Header.Set(fasthttp.HeaderContentType, http.DetectContentType(w.responseBody[:l]))
				}
			}
			// An announcement or a TrailerPrefix field committed with the
			// header makes the body chunked to carry the trailers, as does a
			// body net/http's buffer cannot hold or a chunked
			// Transfer-Encoding; a prefix field added late to a smaller body
			// is dropped.
			late := f.chunked || !w.committed || len(w.responseBody) > bufferBeforeChunkingSize
			if carry && (announced != nil || f.prefix || (late && hasTrailerPrefix(w.Header()))) {
				// The trailers register once the header block is written, as
				// for a flushed response.
				w.stream = &streamBody{pre: w.consumePreflush(), w: w, announced: announced, trailers: true}
				ctx.Response.SetBodyStream(w.stream, -1)
				return
			}
			switch {
			case w.tail != nil:
				w.joinInResponse()
			case len(w.responseBody) == 0:
				// The body the response has, if any, stays.
			case w.bufPool != nil && cap(w.responseBody) <= bufferSize:
				ctx.Response.SetBody(w.responseBody)
			default:
				// The buffer is the response's own, or the body has outgrown
				// one of the pool and its buffer replaces the response's.
				ctx.Response.SetBody(nil)
				w.giveBuffer()
			}
			releaseWriter(w)

		case modeFlushed:
			// Streaming: send the headers now and hand the body to SetBodyStream.
			f := w.frame
			if !w.committed {
				f = frameOf(w.Header())
			}
			carry := carriesTrailers(ctx, f)
			announced := f.announce(ctx, carry)
			haveContentType := f.suppressContentType(ctx)
			for k, vv := range w.Header() {
				// No Content-Length when streaming.
				if k == fasthttp.HeaderContentLength {
					continue
				}
				if k == fasthttp.HeaderContentType {
					if f.noType {
						continue
					}
					haveContentType = !noContentType(vv)
				}
				if isTrailerField(k, announced) {
					continue
				}
				for _, v := range vv {
					ctx.Response.Header.Add(k, v)
				}
			}
			if !haveContentType {
				w.mu.Lock()
				// Flush commits the headers. Without any bytes to sniff,
				// net/http sends no Content-Type, even if a Write follows.
				if f.encoded || len(w.responseBody) == 0 {
					ctx.Response.Header.SetNoDefaultContentType(true)
				} else {
					l := min(len(w.responseBody), 512)
					ctx.Response.Header.Set(fasthttp.HeaderContentType, http.DetectContentType(w.responseBody[:l]))
				}
				w.mu.Unlock()
			}

			w.stream = &streamBody{w: w, announced: announced, trailers: carry, bodiless: bodySkipped(ctx)}

			// The server has the response from here on, and can be done
			// with it and with the RequestCtx before ServeHTTP returns: a
			// response whose client is gone isn't read to its end. What the
			// handler still reads of the request is made its own first. The
			// stream starts after that: a copy of the body to the response,
			// which detach waits for, must not wait for the server in turn.
			w.body.detach()
			w.requestContext.snapshot(ctx, w.stream)

			// The pipe feeds fasthttp's chunked writer directly, so the
			// server truncates the response and drops the connection when a
			// handler exit closes the pipe with an error.
			w.stream.pre = w.consumePreflush()
			ctx.Response.SetBodyStream(w.stream, -1)
			// Pre-flush bytes carry the headers out. Without any, or with a
			// body the server skips, flush them alone.
			ctx.Response.ImmediateHeaderFlush = len(w.stream.pre) == 0 || w.stream.bodiless

			// Signal the writer that streaming is ready so Flush() can return.
			w.streamReady.Done()

		case modeHijacked:
			releaseWriter(w)
			return

		case modeAborted:
			releaseWriter(w)
			// Hijacking skips the response write and leaves teardown to the
			// server; the callback's Close only acts under KeepHijackedConns,
			// and on a connection counted for MaxConnsPerIP, which it closes
			// and whose place under that limit it gives back.
			ctx.HijackSetNoResponse(true)
			ctx.Hijack(func(c net.Conn) { _ = c.Close() })

		case modePanicked:
			panic("net/http handler panicked")
		}
	}
}

// noContentType reports whether a Content-Type entry of the handler's header
// map is nil or empty.
func noContentType(vv []string) bool {
	return len(vv) == 0 || vv[0] == ""
}

// streamBody feeds a flushed response, or a buffered one that carries
// trailers, through fasthttp's chunked writer. It registers the handler's
// trailers when the stream ends cleanly and recycles the writer once the
// server is done with it.
type streamBody struct {
	mu        sync.Mutex
	pre       []byte // pre-flush bytes, possibly backed by the writer's first buffer until they are read
	w         *writer
	announced map[string]bool
	// kept is for the handler's context after the Flush. It is here for the
	// Flush not to allocate for it.
	kept      keptValues
	trailers  bool // register the trailers at EOF
	trailered bool
	failed    bool // the handler didn't return
	closed    bool
	// bodiless is set for a flushed response whose body the server skips. Its
	// Close waits for the handler, once.
	bodiless bool
	wait     sync.Once
}

func (b *streamBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if len(b.pre) > 0 {
		n := copy(p, b.pre)
		b.pre = b.pre[n:]
		if len(b.pre) == 0 {
			// The stream can idle from here on.
			b.pre = nil
			b.w.mu.Lock()
			b.w.releaseBuffers()
			b.w.mu.Unlock()
		}
		b.mu.Unlock()
		return n, nil
	}
	b.mu.Unlock()
	// The pipe is read without the lock, so Close and fail never wait on it.
	// A buffered body has no pipe: nothing follows the pre-flush bytes.
	n, err := 0, io.EOF
	if b.w.pr != nil {
		n, err = b.w.pr.Read(p)
		b.w.pw.unread.Add(int64(-n))
	}
	if err == io.EOF {
		// The handler has returned, so its trailer values are final; a stream
		// the server closed may belong to a response already reset.
		b.mu.Lock()
		if b.trailers && !b.closed && !b.trailered {
			b.trailered = true
			writeTrailers(b.w.ctx, b.w.Header(), b.announced)
		}
		b.mu.Unlock()
	}
	return n, err
}

// SupportsBodyWriteTo has the server use WriteTo, which sends what Read reads.
func (b *streamBody) SupportsBodyWriteTo() bool { return true }

// WriteTo reads up to bufferSize at once. The server would do that only once a
// read has filled 4 KiB, and could keep a buffer that large while the stream
// idles, as it doesn't know how much there is to read.
func (b *streamBody) WriteTo(dst io.Writer) (int64, error) {
	var written int64
	pool := &smallBufferPool
	buf := pool.Get().(*buffer) //nolint:forcetypeassert
	defer func() { pool.Put(buf) }()
	for {
		next := &smallBufferPool
		if b.ready() > smallBufferSize {
			next = &bufferPool
		}
		if next != pool {
			pool.Put(buf)
			pool, buf = next, next.Get().(*buffer) //nolint:forcetypeassert
		}
		n, readErr := b.Read(buf.data[:cap(buf.data)])
		if n > 0 {
			nw, err := dst.Write(buf.data[:n])
			written += int64(nw)
			if err != nil {
				return written, err
			}
			if nw < n {
				return written, io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return written, nil
		}
		if readErr != nil {
			return written, readErr
		}
	}
}

// ready returns how much there is to read without waiting for the handler.
func (b *streamBody) ready() int {
	b.mu.Lock()
	n := len(b.pre)
	b.mu.Unlock()
	if n == 0 && b.w.pw != nil {
		n = int(b.w.pw.unread.Load())
	}
	return n
}

// fail records a handler exit while the server still owns the request; a
// closed stream may belong to a request already released or reused.
func (b *streamBody) fail(ctx *fasthttp.RequestCtx, rec any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.failed = true
	if rec != http.ErrAbortHandler {
		ctx.Logger().Printf("panic in net/http handler: %v", rec)
	}
}

// Close fails further reads before the pre-flush buffer is recycled, since a
// discarded body may still be read by a compression goroutine, and reports
// a handler exit the server has not read.
//
// The server closes a response without a body as soon as it has sent the
// header, and could go on to the next request while the handler is running.
// A client could pile up handlers that way, past the server's limits on
// connections. So Close waits for the handler, as net/http does.
func (b *streamBody) Close() error {
	if b.w.pr != nil {
		_ = b.w.pr.Close()
	}
	if b.bodiless {
		b.wait.Do(func() {
			b.w.requestContext.cancel()
			// The mode after the Flush's is how ServeHTTP ended.
			b.w.requestContext.nextMode()
		})
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		// The server is done with the response, and the RequestCtx may be
		// another request's from here on.
		b.w.requestContext.release()
		releaseWriter(b.w)
	}
	if b.failed {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// CloseWithError reports the handler's exit when CompressHandler's goroutine,
// not the server, closes the stream.
func (b *streamBody) CloseWithError(error) error {
	return b.Close()
}

// A buffer holds one chunk of a request or of a response. Only one of a
// buffered response can have more buffers following it.
type buffer struct {
	data []byte
	next *buffer
}

var bufferPool = sync.Pool{
	New: func() any { return &buffer{data: make([]byte, 0, bufferSize)} },
}

var smallBufferPool = sync.Pool{
	New: func() any { return &buffer{data: make([]byte, 0, smallBufferSize)} },
}

func acquireBuffer() *buffer {
	return bufferPool.Get().(*buffer) //nolint:forcetypeassert
}

const (
	modeDone = iota + 1
	modeWatchShutdown
	modeFlushed
	modeHijacked
	modePanicked
	modeAborted
)

// RequestCtxKey is a context key. It can be used in net/http handlers adapted
// by NewFastHTTPHandler with Context.Value to access the *fasthttp.RequestCtx
// the request is served on, until the request is hijacked. The server may
// reuse the RequestCtx from then on, so Value returns nil instead. It may
// also reuse it once it is done with a response the handler flushed, which
// can be before the handler returns: Value returns nil from then on too.
var RequestCtxKey = &contextKey{"fasthttp-request-ctx"}

// contextKey is a value for use with context.WithValue. It's used as
// a pointer so it fits in an interface{} without allocation.
type contextKey struct {
	name string
}

func (k *contextKey) String() string { return "fasthttpadaptor context value " + k.name }

// Keep contexts derived before Hijack pointing at the same set of values.
type handlerContext struct {
	context.Context //nolint:containedctx // Delegate Deadline and Value to the RequestCtx.

	mu sync.RWMutex
	// detached has the user values after Hijack.
	detached *detachedValues
	// kept has them after Flush, or once ServeHTTP has returned.
	kept *keptValues
	// returned is kept's if ServeHTTP returned without a Flush, and buf has
	// the first of its values, for that not to allocate.
	returned keptValues
	buf      [4]contextValue

	// Room for the first Done, a Flush or Hijack and the end of ServeHTTP.
	modeCh   chan int
	shutdown <-chan struct{}
	done     chan struct{}
	canceled bool
}

// Only select on the shared shutdown channel when a handler needs it.
// Done can race with Flush, so Close also skips the notification.
func (c *handlerContext) nextMode() int {
	mode := <-c.modeCh
	if mode != modeWatchShutdown {
		return mode
	}
	select {
	case mode = <-c.modeCh:
		return mode
	case <-c.shutdown:
		c.cancel()
		return <-c.modeCh
	}
}

// Done can be called before the handler selects a status that skips the body.
// Keep the same channel across Flush so Close can wake that handler.
func (c *handlerContext) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done == nil {
		c.done = make(chan struct{})
		switch {
		case c.canceled:
			close(c.done)
		case c.kept != nil || c.detached != nil:
			c.watchShutdown()
		case c.shutdown != nil:
			c.modeCh <- modeWatchShutdown
		}
	}
	return c.done
}

func (c *handlerContext) Err() error {
	select {
	case <-c.shutdown:
		c.cancel()
		return context.Canceled
	default:
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.canceled {
		return context.Canceled
	}
	return nil
}

func (c *handlerContext) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.canceled {
		c.canceled = true
		if c.done != nil {
			close(c.done)
		}
	}
}

// After Flush or Hijack the adaptor no longer waits for shutdown. Only
// handlers using Done need a goroutine to keep watching for it.
func (c *handlerContext) watchShutdown() {
	if c.done != nil && c.shutdown != nil && !c.canceled {
		go func() {
			select {
			case <-c.shutdown:
				c.cancel()
			case <-c.done:
			}
		}()
	}
}

// keptValues is what the context of a handler keeps of the user values of a
// RequestCtx that the server may reuse. The context's lock guards it.
type keptValues struct {
	values []contextValue
	// released is set once the server may reuse the RequestCtx, and has
	// closed what the request owned, or is about to.
	released bool
}

// detachedValues is what a handler keeps of the RequestCtx after Hijack.
type detachedValues struct {
	fasthttp.RequestCtx // only for its user values

	logger fasthttp.Logger // the server's, for a panic
}

// logPanic logs a panic of the handler of r, whose strings are copies. It
// isn't inlined: a larger stack frame in the deferred function that calls it
// slows down handlers that don't panic.
//
//go:noinline
func (v *detachedValues) logPanic(r *http.Request, rec any) {
	v.logger.Printf("%s - %s %s - panic in net/http handler: %v", r.RemoteAddr, r.Method, r.RequestURI, rec)
}

// contextValue is a user value as a handler's context keeps it.
type contextValue struct {
	key, value any
}

// closerValue is kept in place of a value that implements io.Closer: the
// RequestCtx owns it and closes it with the request, or when its user values
// are reset. Value reads it from the RequestCtx.
type closerValue struct{}

func (c *handlerContext) Value(key any) any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s := c.kept
	if key == RequestCtxKey {
		if c.detached != nil || (s != nil && s.released) {
			return nil
		}
		// The RequestCtx the writer was acquired with.
		return c.Context
	}
	if c.detached != nil {
		return c.detached.Value(key)
	}
	if s == nil {
		return c.Context.Value(key)
	}
	// As the RequestCtx looks a key up: a []byte is the string of its bytes.
	bytesKey, isBytes := key.([]byte)
	for i := range s.values {
		v := &s.values[i]
		if isBytes {
			if stored, ok := v.key.(string); !ok || stored != string(bytesKey) {
				continue
			}
		} else if v.key != key {
			continue
		}
		if _, closer := v.value.(closerValue); !closer {
			return v.value
		}
		if s.released {
			return nil
		}
		// The RequestCtx is still the request's, and the value is its own:
		// it is returned for as long as the RequestCtx has it. A middleware
		// that resets the user values behind the handler has closed it.
		return c.Context.Value(key)
	}
	return nil
}

// detachedValues returns what the handler kept with a Hijack, or nil if the
// RequestCtx is still the request's.
func (c *handlerContext) detachedValues() *detachedValues {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.detached
}

// closeDetached closes the values that went to the handler with a Hijack. A
// Close can look at the context, so the lock isn't held for it.
func (c *handlerContext) closeDetached() {
	if values := c.detachedValues(); values != nil {
		values.ResetUserValues()
	}
}

// snapshot keeps the user values of ctx in b for a handler that flushed its
// response. The server may reuse ctx before the handler returns, and a
// lookup in it would then find the values of another request.
func (c *handlerContext) snapshot(ctx *fasthttp.RequestCtx, b *streamBody) {
	b.kept.values = appendUserValues(nil, ctx)
	c.mu.Lock()
	c.kept = &b.kept
	c.watchShutdown()
	c.mu.Unlock()
}

// end keeps the user values of ctx for what a handler left running when it
// returned, unless a Flush or a Hijack has done so. The server may reuse ctx
// next.
func (c *handlerContext) end(ctx *fasthttp.RequestCtx) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.detached != nil || c.kept != nil {
		return
	}
	c.returned = keptValues{values: appendUserValues(c.buf[:0], ctx), released: true}
	c.kept = &c.returned
}

// appendUserValues appends the user values of ctx to dst. A []byte that is a
// part of the request goes with ctx, and is copied. No other is read: the
// application may be writing to it.
func appendUserValues(dst []contextValue, ctx *fasthttp.RequestCtx) []contextValue {
	n := 0
	ctx.VisitUserValuesAll(func(any, any) { n++ })
	if n == 0 {
		return nil
	}
	if n > cap(dst) {
		dst = make([]contextValue, 0, n)
	}
	ctx.VisitUserValuesAll(func(key, value any) {
		if _, ok := value.(io.Closer); ok {
			value = closerValue{}
		} else if v, ok := value.([]byte); ok && ctx.Request.HoldsBytes(v) {
			value = bytes.Clone(v)
		}
		dst = append(dst, contextValue{key: key, value: value})
	})
	return dst
}

// release records that the server is done with the response, and so with
// the RequestCtx as this request's.
func (c *handlerContext) release() {
	c.mu.Lock()
	// A buffered response with trailers is a stream without a Flush.
	if c.kept != nil {
		c.kept.released = true
	}
	c.mu.Unlock()
}

func (c *handlerContext) detach(ctx *fasthttp.RequestCtx) {
	c.mu.Lock()
	defer c.mu.Unlock()

	values := new(detachedValues)
	values.logger = ctx.Logger().(interface{ Unwrap() fasthttp.Logger }).Unwrap() //nolint:forcetypeassert
	ctx.VisitUserValuesAll(func(key, value any) {
		// As in snapshot.
		if b, ok := value.([]byte); ok && ctx.Request.HoldsBytes(b) {
			value = bytes.Clone(b)
		}
		values.SetUserValue(key, value)
	})
	// Remove from the original only after visiting it: removal reorders entries.
	values.VisitUserValuesAll(func(key, value any) {
		if _, ok := value.(io.Closer); ok {
			ctx.RemoveUserValue(key)
		}
	})
	c.detached = values
	c.watchShutdown()
}

// requestBody is the body an adapted handler reads. It starts out as the
// bytes the RequestCtx holds, which the server reuses for the next request
// once it is done with this one. After Flush that can be while ServeHTTP is
// still running, so what is left to read is copied then. After Hijack there
// is nothing left to read: net/http's Hijacker forbids it. Nor is there once
// ServeHTTP has returned, when net/http closes the body.
type requestBody struct {
	mu   sync.Mutex
	data []byte
	// own is set once data is a copy, and no longer the RequestCtx's.
	own bool
	// ended is set once the connection is the handler's, or ServeHTTP has
	// returned.
	ended bool

	// copying says WriteTo is passing the body through a pooled buffer.
	// The destination may wrap the response writer. See writer.Write.
	copying atomic.Bool
}

func (b *requestBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ended {
		return 0, http.ErrBodyReadAfterClose
	}
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

// WriteTo is what io.Copy calls in place of Read, which would have it
// allocate a buffer of its own for every body. Like bytes.Reader's, it leaves
// unread what a Write didn't take.
//
// Bytes that are still the RequestCtx's pass through a pooled buffer, where
// a bytes.Reader would write them from where they are: w can be what flushes
// the response, and the RequestCtx may be another request's before a Write
// that began with its bytes has returned. For the same reason no such Write
// is made with the lock held, which detach takes at that Flush. A copy is
// written as it is, and so is all of it to a destination that can't flush
// the response, see writesDirectly.
func (b *requestBody) WriteTo(w io.Writer) (int64, error) {
	if b.writesDirectly(w) {
		if n, done, err := b.writeDirectly(w); done {
			return n, err
		}
	}
	var buf *buffer
	defer func() {
		if buf != nil {
			b.copying.Store(false)
			bufferPool.Put(buf)
		}
	}()
	var written int64
	for {
		b.mu.Lock()
		if b.ended {
			b.mu.Unlock()
			return written, http.ErrBodyReadAfterClose
		}
		chunk := b.data
		if !b.own && len(chunk) != 0 {
			if buf == nil {
				buf = acquireBuffer()
				b.copying.Store(true)
			}
			data := buf.data[:cap(buf.data)]
			chunk = data[:copy(data, chunk)]
		}
		last := len(chunk) == len(b.data)
		b.mu.Unlock()
		if len(chunk) == 0 {
			return written, nil
		}
		n, err := w.Write(chunk)
		if n < 0 || n > len(chunk) {
			// Not a count of what was written: nothing is taken as
			// written, and the copy fails as io.Copy has it fail.
			n = 0
			if err == nil {
				err = errInvalidWrite
			}
		}
		written += int64(n)
		b.mu.Lock()
		// A Flush in that Write has replaced data with a copy of it, and a
		// Hijack has dropped it.
		b.data = b.data[min(n, len(b.data)):]
		b.mu.Unlock()
		if err != nil {
			return written, err
		}
		if n != len(chunk) {
			return written, io.ErrShortWrite
		}
		if last {
			// All of it is written, whatever that Write did to the body:
			// the copy of a destination that hijacks the connection as it
			// takes the last of the body has succeeded.
			return written, nil
		}
	}
}

// errInvalidWrite is returned for a Write that returned an impossible count.
var errInvalidWrite = errors.New("invalid write result")

// writesDirectly reports whether w is written the bytes that are still the
// RequestCtx's from where they are: the response writer of their request,
// and what keeps the bytes it is given in memory or drops them. Such a
// Write copies them at most, and neither flushes the response nor waits
// for anything. Any other destination may, one that wraps one of these
// included, and is written a copy.
func (b *requestBody) writesDirectly(w io.Writer) bool {
	switch dst := w.(type) {
	case *writer:
		return &dst.body == b
	case *bytes.Buffer, *strings.Builder:
		return true
	default:
		return w == io.Discard
	}
}

// writeDirectly writes the bytes that are still the RequestCtx's to dst from
// where they are and in one Write, so that a buffer they are written to
// grows once, the response's or the handler's, and nothing is copied to be
// discarded. A Flush on another goroutine waits in detach until that Write
// has returned. done is false if the bytes aren't the RequestCtx's any more.
func (b *requestBody) writeDirectly(dst io.Writer) (written int64, done bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.own || b.ended {
		return 0, false, nil
	}
	if len(b.data) == 0 {
		// No Write: one of nothing commits the response's header.
		return 0, true, nil
	}
	n, err := dst.Write(b.data)
	b.data = b.data[n:]
	return int64(n), true, err
}

func (b *requestBody) Close() error {
	return nil
}

// detach stops the body from referring to the RequestCtx. A Read that is in
// progress finishes first.
func (b *requestBody) detach() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.own {
		return
	}
	b.own = true
	if len(b.data) == 0 {
		b.data = nil
		return
	}
	b.data = bytes.Clone(b.data)
}

// end stops the body from referring to the RequestCtx without a copy of what
// is left of it: a handler mustn't read the body after Hijack or once it has
// returned, and one that does gets http.ErrBodyReadAfterClose.
func (b *requestBody) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.own, b.ended, b.data = true, true, nil
}

// Writer implements http.ResponseWriter + http.Flusher + http.Hijacker +
// FlushError/SetReadDeadline/SetWriteDeadline (for http.ResponseController) for
// the adaptor.
type writer struct {
	requestContext handlerContext
	body           requestBody
	ctx            *fasthttp.RequestCtx
	h              http.Header
	statusCode     atomic.Int64

	mu sync.Mutex
	// returned is set once ServeHTTP has: the response is the server's then.
	returned bool
	// lent is set while responseBody is in the buffer of the response.
	lent bool
	// The prefix stays contiguous for content sniffing and framing. It
	// starts in the buffer of the response, see startBody, or in bufPool, but
	// may have grown out of it before a body copy.
	responseBody []byte
	bufPool      *buffer
	tail         *buffer // last buffer after the prefix, nil until the first overflow

	pr     *io.PipeReader
	stream *streamBody
	pw     *pipeWriter

	// frame is the framing committed with the header, at WriteHeader or the
	// first Write, when net/http fixes it.
	committed bool
	frame     framing

	hijacked atomic.Bool

	// Wait for the first Flush without allocating a channel per request.
	streamReady sync.WaitGroup
	streaming   atomic.Bool

	flushOnce sync.Once
	closeOnce sync.Once
}

func acquireWriter(ctx *fasthttp.RequestCtx) *writer {
	w := &writer{
		requestContext: handlerContext{Context: ctx, modeCh: make(chan int, 3)},
		ctx:            ctx,
		h:              make(http.Header),
	}
	// A zero-value RequestCtx has no server.
	if ctx.Conn() != nil {
		w.requestContext.shutdown = ctx.Done()
	}
	return w
}

func releaseWriter(w *writer) {
	_ = w.Close()
	w.mu.Lock()
	w.returnBuffer()
	w.ctx = nil
	w.releaseBuffers()
	w.mu.Unlock()
}

func (w *writer) releaseBuffers() {
	w.responseBody = nil
	w.tail = nil
	for w.bufPool != nil {
		b := w.bufPool
		w.bufPool = b.next
		b.next = nil
		b.data = b.data[:0]
		bufferPool.Put(b)
	}
}

func (w *writer) Header() http.Header {
	return w.h
}

type invalidStatusCode int

func (code invalidStatusCode) Error() string {
	return fmt.Sprintf("invalid WriteHeader code %d", int(code))
}

func (w *writer) WriteHeader(code int) {
	// As in net/http, the first Write commits the header with the implied
	// status, so a later status is ignored, even an invalid one.
	if w.committed {
		return
	}
	// Allow the same codes as net/http.
	if code < 100 || code > 999 {
		panic(invalidStatusCode(code))
	}
	// As in net/http, a 1xx other than 101 is interim and doesn't set the
	// final status. It isn't sent, which RFC 9110 section 15.2 allows.
	if code < 200 && code != http.StatusSwitchingProtocols {
		return
	}
	if w.statusCode.CompareAndSwap(0, int64(code)) {
		w.commit()
	}
}

func (w *writer) commit() {
	if !w.committed {
		w.committed = true
		w.frame = frameOf(w.h)
	}
}

func (w *writer) Write(p []byte) (int, error) {
	if w.streaming.Load() {
		if w.hijacked.Load() {
			return len(p), nil
		}
		return w.writeStream(p)
	}

	w.mu.Lock()
	if w.hijacked.Load() {
		w.mu.Unlock()
		return len(p), nil
	}
	if w.returned {
		w.mu.Unlock()
		return w.discard(p)
	}
	if w.streaming.Load() {
		w.mu.Unlock()
		return w.writeStream(p)
	}
	defer w.mu.Unlock()

	if w.responseBody == nil {
		w.commit()
		if statusForbidsBody(w.status()) {
			return writeWithoutBody(p)
		}
		w.startBody()
	}
	// A large body goes on in the response.
	if w.tail == nil && len(p) > cap(w.responseBody)-len(w.responseBody) &&
		len(w.responseBody)+len(p) > largeBodySize && !w.body.copying.Load() && w.growInResponse(p) {
		return len(p), nil
	}
	// If the buffer of the response is too small, the body goes on in one of
	// the pool. It stays if blocks follow it, but there has to be enough in
	// front of them for sniffing and framing.
	if w.lent && w.tail == nil && len(p) > cap(w.responseBody)-len(w.responseBody) &&
		(cap(w.responseBody) < bufferSize || !w.body.copying.Load()) {
		w.leaveBuffer()
	}
	// A wrapper may buffer, shorten or stop the copy. Keep the bytes it
	// actually writes in blocks instead of growing the prefix for every
	// chunk. Once started, keep using the blocks even after WriteTo returns:
	// a bufio.Writer can still have its last chunk to flush.
	if w.tail != nil || (len(p) > cap(w.responseBody)-len(w.responseBody) && w.body.copying.Load()) {
		w.writeBlocks(p)
	} else {
		w.responseBody = append(w.responseBody, p...)
	}
	return len(p), nil
}

func (w *writer) writeStream(p []byte) (int, error) {
	// The server never reads the pipe when it skips the body. As in
	// net/http, a HEAD handler can still write as if serving a GET.
	if w.stream != nil && w.stream.bodiless {
		return w.discard(p)
	}
	return w.pw.Write(p)
}

// discard is a Write that sends nothing.
func (w *writer) discard(p []byte) (int, error) {
	if statusForbidsBody(int(w.statusCode.Load())) {
		return writeWithoutBody(p)
	}
	return len(p), nil
}

func writeWithoutBody(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return 0, http.ErrBodyNotAllowed
}

// startBody sets responseBody to the buffer for what the handler writes before
// the first Flush. That is the buffer of the response itself, which sends the
// body without a copy then, unless it already has a body: that one stays until
// the handler's replaces it.
func (w *writer) startBody() {
	resp := &w.ctx.Response
	if !resp.IsBodyStream() && len(resp.Body()) == 0 {
		w.lent = true
		w.responseBody = resp.SwapBody(nil)[:0]
		return
	}
	w.bufPool = acquireBuffer()
	w.responseBody = w.bufPool.data
}

// growInResponse has the response append p to the body, as it gets a large
// buffer from a pool of those, and takes the buffer again. It reports whether it
// could: the response may have another body by now, or keep its own buffer for
// the caller.
func (w *writer) growInResponse(p []byte) bool {
	resp := &w.ctx.Response
	if resp.KeepBodyBuffer || resp.IsBodyStream() || len(resp.Body()) > 0 {
		return false
	}
	if w.bufPool != nil && cap(w.responseBody) <= bufferSize {
		// AppendBody copies a raw body to a buffer that has room for p as well.
		resp.SetBodyRaw(w.responseBody)
	} else {
		w.giveBuffer()
	}
	resp.AppendBody(p)
	w.releaseBuffers()
	w.lent, w.responseBody = true, resp.SwapBody(nil)
	return true
}

// giveBuffer makes the buffer of the body that of the response, which loses its
// own if it still has one. That has to be gone first: a response that gets a
// large buffer for a small one returns a large one from its pool.
func (w *writer) giveBuffer() {
	resp := &w.ctx.Response
	if !w.lent {
		resp.SwapBody(nil)
	}
	resp.SwapBody(w.responseBody)
}

// leaveBuffer moves the body out of the buffer of the response, to one of the
// pool, which it can outgrow.
func (w *writer) leaveBuffer() {
	body := w.responseBody
	w.returnBuffer()
	w.bufPool = acquireBuffer()
	w.responseBody = w.bufPool.data
	w.responseBody = append(w.responseBody, body...)
}

// returnBuffer gives the response its buffer back, for the next body on the
// RequestCtx, unless the response has another one by now.
func (w *writer) returnBuffer() {
	if !w.lent {
		return
	}
	w.lent = false
	if resp := &w.ctx.Response; !resp.IsBodyStream() && len(resp.Body()) == 0 {
		resp.SwapBody(w.responseBody[:0])
	}
}

func (w *writer) writeBlocks(p []byte) {
	if w.bufPool == nil {
		// Only for the others to follow.
		w.bufPool = acquireBuffer()
	}
	if w.tail == nil {
		n := cap(w.responseBody) - len(w.responseBody)
		w.responseBody = append(w.responseBody, p[:n]...)
		p = p[n:]
		w.tail = w.bufPool
	}
	for len(p) > 0 {
		if w.tail == w.bufPool || len(w.tail.data) == cap(w.tail.data) {
			w.tail.next = acquireBuffer()
			w.tail = w.tail.next
		}
		n := min(len(p), cap(w.tail.data)-len(w.tail.data))
		w.tail.data = append(w.tail.data, p[:n]...)
		p = p[n:]
	}
}

// joinInResponse makes the prefix and its following blocks the body of the
// response, which has room for all of them before the first copy.
func (w *writer) joinInResponse() {
	resp := &w.ctx.Response
	// SwapBody would read a previous stream. Discard it first, keeping the
	// buffer of the response.
	resp.SetBody(nil)
	if w.lent {
		w.lent = false
		resp.SwapBody(w.responseBody)
		bodybuffer.Reserve(resp, w.bodySize())
	} else {
		bodybuffer.Reserve(resp, w.bodySize())
		resp.SetBody(w.responseBody)
	}
	for b := w.bufPool.next; b != nil; b = b.next {
		resp.AppendBody(b.data)
	}
	w.releaseBuffers()
}

// bodySize returns the size of the prefix and its following blocks.
func (w *writer) bodySize() int {
	n := len(w.responseBody)
	for b := w.bufPool.next; b != nil; b = b.next {
		n += len(b.data)
	}
	return n
}

// joinBody returns a copy of the prefix and its following blocks. Only the
// fixed-size buffers go back to the pool.
func (w *writer) joinBody() []byte {
	dst := append(make([]byte, 0, w.bodySize()), w.responseBody...)
	for b := w.bufPool.next; b != nil; b = b.next {
		dst = append(dst, b.data...)
	}
	w.releaseBuffers()
	return dst
}

func (w *writer) Flush() {
	_ = w.FlushError()
}

// FlushError is what http.ResponseController calls for its Flush. It fails once
// the server has given up the stream, as it does when the client is gone.
func (w *writer) FlushError() error {
	if w.hijacked.Load() {
		return nil
	}
	w.flushOnce.Do(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.returned {
			return
		}
		// As in net/http, this commits the header if nothing has yet. A Write
		// that runs meanwhile does so no more while the server reads it.
		w.commit()
		w.keepStatus()
		w.streamReady.Add(1)
		w.pr, w.pw = newPipe()
		select {
		case w.requestContext.modeCh <- modeFlushed:
		default:
		}
	})
	w.streamReady.Wait()
	if w.pw == nil {
		return nil
	}
	return w.pw.Flush()
}

type wrappedConn struct {
	net.Conn

	wg   sync.WaitGroup
	once sync.Once
}

func (c *wrappedConn) Close() (err error) {
	c.once.Do(func() {
		err = c.Conn.Close()
		c.wg.Done()
	})
	return err
}

func (w *writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	// After Flush the server may already be writing the response or
	// recycling the RequestCtx. Leave the stream and the context alone, as
	// once ServeHTTP has returned.
	w.mu.Lock()
	taken := w.pw != nil || w.returned
	w.mu.Unlock()
	if taken {
		return nil, nil, http.ErrNotSupported
	}
	if !w.hijacked.CompareAndSwap(false, true) {
		return nil, nil, http.ErrHijacked
	}

	// Tell fasthttp not to send any HTTP response before hijacking.
	w.ctx.HijackSetNoResponse(true)

	conn := &wrappedConn{Conn: w.ctx.Conn()}
	conn.wg.Add(1)
	w.ctx.Hijack(func(net.Conn) {
		conn.wg.Wait()
	})

	// As in net/http, the deadlines are the handler's from here on. The server
	// must not clear them later, when the handler may have set its own.
	if err := hijack.TakeDeadlines(w.ctx); err != nil {
		if err == hijack.ErrTimedOut {
			// The connection is still the server's.
			return nil, nil, http.ErrHandlerTimeout
		}
		_ = conn.Close()
		return nil, nil, err
	}

	// As in net/http, the reader starts with what the client sent after the
	// request and the server has already read.
	early := hijack.Buffered(w.ctx)
	var r io.Reader = conn
	if len(early) > 0 {
		r = io.MultiReader(bytes.NewReader(early), conn)
	}
	bufR := bufio.NewReaderSize(r, max(len(early), 4096))
	// Have Buffered report them.
	_, _ = bufR.Peek(len(early))

	bufW := bufio.NewWriter(conn)

	// Write any unflushed body to the hijacked connection buffer.
	unflushedBody := w.consumePreflush()
	if len(unflushedBody) > 0 {
		if _, err := bufW.Write(unflushedBody); err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
	}

	w.body.end()
	w.requestContext.detach(w.ctx)
	select {
	case w.requestContext.modeCh <- modeHijacked:
	default:
	}

	return conn, &bufio.ReadWriter{Reader: bufR, Writer: bufW}, nil
}

func (w *writer) Close() error {
	w.closeOnce.Do(func() {
		if w.pw != nil {
			_ = w.pw.Close()
		}
	})
	return nil
}

// status returns the effective status code (defaults to 200).
func (w *writer) status() int {
	if code := int(w.statusCode.Load()); code != 0 {
		return code
	}
	// The caller may have set a status before NewFastHTTPHandler ran.
	if w.ctx != nil {
		return w.ctx.Response.StatusCode()
	}
	// An aborted handler can leave no status and no RequestCtx.
	return http.StatusOK
}

// keepStatus keeps the effective status for writes after Flush or after
// ServeHTTP returns, when the RequestCtx may have been released. It runs
// before the server takes the response over, which sets the status there.
func (w *writer) keepStatus() {
	w.statusCode.CompareAndSwap(0, int64(w.status()))
}

// consumePreflush returns pre-flush bytes and clears the buffer. What the
// handler writes after a Flush goes to the pipe from then on.
func (w *writer) consumePreflush() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.streaming.Store(w.pw != nil)
	switch {
	case w.tail != nil:
		w.returnBuffer()
		return w.joinBody()
	case len(w.responseBody) == 0:
		w.returnBuffer()
		w.responseBody = nil
		return nil
	case w.lent:
		w.leaveBuffer()
	}
	out := w.responseBody
	w.responseBody = nil
	return out
}

// bodySkipped reports whether the server will write no body for ctx.
func bodySkipped(ctx *fasthttp.RequestCtx) bool {
	return ctx.IsHead() || ctx.Response.SkipBody || statusForbidsBody(ctx.Response.StatusCode())
}

func statusForbidsBody(status int) bool {
	return status < 200 || status == http.StatusNoContent || status == http.StatusNotModified
}

// bufferBeforeChunkingSize is net/http's: a body it cannot hold is sent
// chunked, and TrailerPrefix fields added late still follow it.
const bufferBeforeChunkingSize = 2048

// framing is what the handler's headers decide about the body when net/http
// commits them: fixed is a valid Content-Length or an identity
// Transfer-Encoding, which carry no trailers; chunked is any other
// Transfer-Encoding, which overrides a Content-Length, or a Content-Length
// that is no length, which net/http chunks around; prefix is a TrailerPrefix
// field; encoded is a Content-Encoding, which keeps the body from being
// sniffed for a Content-Type; trailer is the announcement and values what
// the announced names held then.
//
// noType is a Content-Type set to nil or to an empty value, which is how
// net/http handlers turn the header off (see http.ResponseWriter.Header and
// http.ServeContent): no type is sniffed and none is sent. net/http sends an
// explicitly empty value as one empty Content-Type field; fasthttp cannot
// write an empty Content-Type, so the adaptor sends none for it too.
type framing struct {
	fixed, chunked, prefix, encoded bool
	noType                          bool
	trailer                         []string
	values                          map[string][]string
}

func frameOf(h http.Header) framing {
	var (
		f          framing
		te, length string
		hasLength  bool
	)
	// One pass over the map, which holds few names, instead of a lookup for
	// each of these.
	for k, vv := range h {
		switch k {
		case fasthttp.HeaderTransferEncoding:
			te = firstValue(vv)
		case fasthttp.HeaderContentEncoding:
			f.encoded = firstValue(vv) != ""
		case fasthttp.HeaderContentType:
			f.noType = noContentType(vv)
		case fasthttp.HeaderContentLength:
			hasLength, length = true, firstValue(vv)
		case fasthttp.HeaderTrailer:
			f.trailer = slices.Clone(vv)
		default:
			if strings.HasPrefix(k, http.TrailerPrefix) {
				f.prefix = true
			}
		}
	}
	f.fixed = te == "identity"
	f.chunked = te != "" && te != "identity"
	if hasLength && !f.fixed && !f.chunked {
		if n, err := strconv.ParseInt(length, 10, 64); err == nil && n >= 0 {
			f.fixed = true
		} else {
			f.chunked = true
		}
	}
	for _, list := range f.trailer {
		for name := range strings.SplitSeq(list, ",") {
			name = http.CanonicalHeaderKey(strings.TrimSpace(name))
			if vv := h[name]; len(vv) > 0 {
				if f.values == nil {
					f.values = make(map[string][]string)
				}
				f.values[name] = slices.Clone(vv)
			}
		}
	}
	return f
}

// firstValue returns the first value of a header map entry, as Header.Get
// does.
func firstValue(vv []string) string {
	if len(vv) == 0 {
		return ""
	}
	return vv[0]
}

// suppressContentType keeps the sniffed and fasthttp's default Content-Type
// off a response whose handler turned the header off before committing it,
// and reports whether it did. Turning it off later is too late, as in
// net/http: the entry is skipped and the body is sniffed.
func (f framing) suppressContentType(ctx *fasthttp.RequestCtx) bool {
	if f.noType {
		ctx.Response.Header.SetNoDefaultContentType(true)
	}
	return f.noType
}

// hasTrailerPrefix reports whether h carries a TrailerPrefix field.
func hasTrailerPrefix(h http.Header) bool {
	for k := range h {
		if strings.HasPrefix(k, http.TrailerPrefix) {
			return true
		}
	}
	return false
}

// carriesTrailers reports whether the response can have a trailer section:
// not with a fixed framing, not for an HTTP/1.0 client, and not without a
// body.
func carriesTrailers(ctx *fasthttp.RequestCtx, f framing) bool {
	return !f.fixed && string(ctx.Request.Header.Protocol()) != "HTTP/1.0" && !bodySkipped(ctx)
}

// announce registers the committed announcement on the response and returns
// the announced names. As in net/http's header block, the names keep the
// values committed with the header, and those a middleware set, as headers.
// With a trailer section, writeTrailers sends such a name's final values
// there as well.
func (f framing) announce(ctx *fasthttp.RequestCtx, carry bool) map[string]bool {
	h := &ctx.Response.Header
	if !carry {
		h.Del(fasthttp.HeaderTrailer)
	}
	var names map[string]bool
	for _, name := range h.PeekTrailerKeys() {
		if names == nil {
			names = make(map[string]bool)
		}
		names[http.CanonicalHeaderKey(string(name))] = true
	}
	var index trailer.Index
	for _, list := range f.trailer {
		for name := range strings.SplitSeq(list, ",") {
			name = http.CanonicalHeaderKey(strings.TrimSpace(name))
			if names[name] {
				continue
			}
			// Delay registration if further Add calls must still write headers.
			var target *fasthttp.ResponseHeader
			if carry && len(f.values[name]) == 0 && len(h.PeekAll(name)) == 0 {
				target = h
			}
			var ok bool
			index, ok = trailer.Register(target, name, index)
			if !ok {
				continue
			}
			if names == nil {
				names = make(map[string]bool)
			}
			names[name] = true
			for _, v := range f.values[name] {
				h.Add(name, v)
			}
		}
	}
	return names
}

// isTrailerField reports whether a header map entry stays out of the header
// block: a trailer, or the announcement already registered.
func isTrailerField(key string, announced map[string]bool) bool {
	return key == fasthttp.HeaderTrailer || strings.HasPrefix(key, http.TrailerPrefix) || announced[key]
}

// writeTrailers registers the handler's trailers on the response, prefix
// fields before announced names as net/http orders them. Middleware may
// read the body before the server writes the headers, so registering a
// trailer must leave any committed header values in place.
func writeTrailers(ctx *fasthttp.RequestCtx, h http.Header, announced map[string]bool) {
	var index trailer.Index
	add := func(name string, values []string) {
		var ok bool
		index, ok = trailer.Register(&ctx.Response.Header, name, index)
		if !ok {
			return
		}
		for _, v := range values {
			ctx.Response.Header.Add(name, v)
		}
	}
	for key, values := range h {
		if name, ok := strings.CutPrefix(key, http.TrailerPrefix); ok {
			add(http.CanonicalHeaderKey(name), values)
		}
	}
	for key, values := range h {
		if announced[key] {
			add(key, values)
		}
	}
}

// SetReadDeadline sets the read deadline on the underlying connection.
// This enables support for http.ResponseController.SetReadDeadline.
//
// Note: Because ConvertRequest reads the full request body via ctx.PostBody()
// before invoking the adapted net/http handler, the body has already been
// read by the time the handler runs (even if StreamRequestBody is enabled).
// SetReadDeadline allows handlers to satisfy http.ResponseController calls
// without returning an unsupported method error, but it cannot be used to
// control the upload timeout of the incoming request body.
func (w *writer) SetReadDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx == nil {
		return fasthttp.ErrNilConnection
	}
	err := w.ctx.SetReadDeadline(deadline)
	if err == fasthttp.ErrNilConnection {
		return http.ErrNotSupported
	}
	return err
}

// SetWriteDeadline sets the write deadline on the underlying connection.
// This enables support for http.ResponseController.SetWriteDeadline.
func (w *writer) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx == nil {
		return fasthttp.ErrNilConnection
	}
	err := w.ctx.SetWriteDeadline(deadline)
	if err == fasthttp.ErrNilConnection {
		return http.ErrNotSupported
	}
	return err
}
