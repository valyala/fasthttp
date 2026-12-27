package fasthttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/valyala/fasthttp/fasthttputil"
)

var (
	// ErrProtocolNotSupported is returned when the protocol serving a request
	// doesn't implement an optional operation such as server push or a
	// bidirectional request stream.
	ErrProtocolNotSupported = errors.New("fasthttp: protocol operation not supported")
	// ErrHijackNotSupported is returned when connection hijacking is attempted
	// from a multiplexed protocol request.
	ErrHijackNotSupported = errors.New("fasthttp: connection hijacking isn't supported by this protocol")
	// ErrPushDisabled is returned when either endpoint disabled server push.
	ErrPushDisabled = errors.New("fasthttp: server push is disabled")
	// ErrPushLimit is returned when a protocol's promised-stream limit is full.
	ErrPushLimit = errors.New("fasthttp: server push limit reached")
	// ErrPushNotAllowed is returned when Push is called after the parent stream
	// can no longer initiate a promised request.
	ErrPushNotAllowed = errors.New("fasthttp: server push isn't allowed in this stream state")
)

// ProtocolHandler serves a connection selected by ALPN or a cleartext
// connection preface.
//
// Server.Shutdown waits for ServeConn to return without closing the
// connection, idle or not, so ServeConn must wind it down once
// ProtocolServerContext.Done is closed. ShutdownWithContext closes it when its
// context expires.
type ProtocolHandler interface {
	ServeConn(ctx *ProtocolServerContext, c net.Conn) error
}

// ProtocolRegistration describes a connection-oriented HTTP protocol that a
// Server can dispatch before its HTTP/1 parser runs.
//
// ALPN and CleartextPreface are copied by RegisterProtocol. At least one must
// be set. CleartextPreface is matched only on non-TLS connections.
//
// FallbackALPN names protocols offered after ALPN in TLSConfig.NextProtos,
// such as "http/1.1". MinTLSVersion, when set, raises TLSConfig.MinVersion.
//
// CleartextUpgradeToken additionally offers the protocol through the HTTP/1.1
// Upgrade handshake: a non-TLS HTTP/1 request whose Upgrade header equals the
// token is handed to the Handler, which must implement ProtocolUpgrader.
type ProtocolRegistration struct {
	ALPN                  []string
	FallbackALPN          []string
	CleartextPreface      []byte
	CleartextUpgradeToken string
	MinTLSVersion         uint16
	Handler               ProtocolHandler
}

// ProtocolUpgrader accepts HTTP/1.1 Upgrade handshakes for a registered
// protocol. UpgradeConn reports whether it took over the connection; when
// false the request is served as ordinary HTTP/1, so it must be left as it
// is. upgraded is valid only for the duration of the call. A protocol that
// takes the connection over serves the request itself and may release its
// body once it has a copy: the request stays with the server until the
// connection ends. config is what HeaderReceived returned for it (zero when
// HeaderReceived is nil).
type ProtocolUpgrader interface {
	UpgradeConn(ctx *ProtocolServerContext, c net.Conn, upgraded *Request, config RequestConfig) (bool, error)
}

type registeredProtocol struct {
	alpn             []string
	cleartextPreface []byte
	upgradeToken     []byte
	handler          ProtocolHandler
}

// InformationalResponseWriter is implemented by protocols that can write an
// informational response without completing the request.
type InformationalResponseWriter interface {
	WriteInformational(statusCode int, header *ResponseHeader) error
}

// Pusher is implemented by protocols that support server push.
type Pusher interface {
	Push(target string, opts *PushOptions) error
}

// StreamAccepter is implemented by protocols that support accepting a
// bidirectional stream associated with a request.
type StreamAccepter interface {
	AcceptStream(handler StreamHandler) error
}

// HijackRejectionNotifier is implemented by protocol streams that want to be
// told a handler attempted connection hijacking, which multiplexed protocols
// cannot support. RequestCtx.Hijack notifies through it because that legacy
// API cannot return an error; TryHijack returns ErrHijackNotSupported directly.
// noResponse is the HijackSetNoResponse setting: the handler meant to take
// the connection without answering.
type HijackRejectionNotifier interface {
	HijackRejected(noResponse bool)
}

// ProtocolStream is the protocol stream behind a RequestCtx. Its context
// reports the stream's own lifetime to the protocol; RequestCtx's context
// methods stay server-scoped, as for HTTP/1.
//
// Implementations may additionally implement InformationalResponseWriter,
// Pusher, StreamAccepter, and HijackRejectionNotifier.
type ProtocolStream interface {
	context.Context
}

// PushOptions configures a server push request. Method defaults to GET. Header
// is copied before Push returns.
type PushOptions struct {
	Method string
	Header *RequestHeader
}

// StreamConn is a request-scoped, bidirectional stream. Closing or applying a
// deadline to a StreamConn must not affect other streams on the same physical
// connection.
type StreamConn interface {
	net.Conn
	CloseRead() error
	CloseWrite() error
}

// StreamHandler processes a bidirectional request stream.
type StreamHandler func(StreamConn)

// protocolEarlyHints is EarlyHints for a request a protocol stream serves.
// The hints are the Link fields of the header section: one that is announced
// as a trailer and filed there goes out with the trailers, not ahead of the
// response.
func (ctx *RequestCtx) protocolEarlyHints() error {
	// The Link fields of the header section, in whichever case their names
	// are spelled when names aren't normalized.
	var links [][]byte
	for i := range ctx.Response.Header.h {
		if field := &ctx.Response.Header.h[i]; caseInsensitiveCompare(field.key, strLink) {
			links = append(links, field.value)
		}
	}
	if len(links) == 0 {
		return nil
	}
	writer, ok := ctx.protocolStream.(InformationalResponseWriter)
	if !ok {
		return ErrProtocolNotSupported
	}
	// HTTP/1 writes only the links; the final response header would leak
	// unrelated fields, Set-Cookie included, into the 103.
	var hints ResponseHeader
	hints.SetNoDefaultContentType(true)
	for _, link := range links {
		if len(link) != 0 {
			hints.AddBytesV(HeaderLink, link)
		}
	}
	return writer.WriteInformational(StatusEarlyHints, &hints)
}

// Push starts a server push of target associated with ctx's request. It
// returns ErrProtocolNotSupported when the protocol serving ctx has no server
// push, as HTTP/1, and ErrPushDisabled, ErrPushLimit or ErrPushNotAllowed
// when the push can't start.
func (ctx *RequestCtx) Push(target string, opts *PushOptions) error {
	pusher, ok := ctx.protocolStream.(Pusher)
	if !ok {
		return ErrProtocolNotSupported
	}
	return pusher.Push(target, opts)
}

// AcceptStream accepts a bidirectional request stream. The request handler
// returns before handler runs; the stream is closed when handler returns. It
// does not change the connection-oriented semantics of Hijack. It returns
// ErrProtocolNotSupported when the protocol serving ctx has no request
// streams, as HTTP/1.
func (ctx *RequestCtx) AcceptStream(handler StreamHandler) error {
	if handler == nil {
		return errors.New("fasthttp: stream handler is nil")
	}
	accepter, ok := ctx.protocolStream.(StreamAccepter)
	if !ok {
		return ErrProtocolNotSupported
	}
	return accepter.AcceptStream(handler)
}

// ProtocolServerContext connects a ProtocolHandler to one Server. A context is
// valid only for the duration of ProtocolHandler.ServeConn.
type ProtocolServerContext struct {
	server       *Server
	conn         net.Conn
	done         <-chan struct{}
	idleConnTime *atomic.Int64
	connTime     time.Time
	connID       uint64
	requestCount atomic.Uint64
	isTLS        bool
	prefaceRead  bool
	// stateMu orders the active count with the idle time and ConnState it
	// implies; a protocol may acquire and release from several goroutines.
	stateMu        sync.Mutex
	active         int32
	activeReported bool
	// finished is set once ServeConn returned: the connection's idle time
	// and state belong to nobody then, but a late release still balances.
	finished     bool
	requestMu    sync.Mutex
	requestCache []cachedRequestCtx
	requestBytes int
	cacheClosed  bool
}

type cachedRequestCtx struct {
	ctx           *RequestCtx
	retainedBytes int
}

const (
	maxProtocolRequestCtxCache             = 256
	defaultMaxProtocolRequestCtxCacheBytes = 128 << 20
)

// sharedConn returns what RequestCtx.Conn has for a request of ctx's
// connection. Neither kind is allocated: both are ctx under another type.
func (ctx *ProtocolServerContext) sharedConn() net.Conn {
	conn := (*protocolSharedConn)(ctx)
	if ctx.isTLS {
		return protocolSharedTLSConn{conn}
	}
	return conn
}

// protocolSharedConn is a connection as one of the requests it carries sees
// it. A request may ask where the connection comes from. Reading, writing,
// closing or timing it would do that to every request on it, and isn't one
// request's to do.
type protocolSharedConn ProtocolServerContext

func (c *protocolSharedConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *protocolSharedConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

func (*protocolSharedConn) Read([]byte) (int, error)         { return 0, ErrProtocolNotSupported }
func (*protocolSharedConn) Write([]byte) (int, error)        { return 0, ErrProtocolNotSupported }
func (*protocolSharedConn) Close() error                     { return ErrProtocolNotSupported }
func (*protocolSharedConn) SetDeadline(time.Time) error      { return ErrProtocolNotSupported }
func (*protocolSharedConn) SetReadDeadline(time.Time) error  { return ErrProtocolNotSupported }
func (*protocolSharedConn) SetWriteDeadline(time.Time) error { return ErrProtocolNotSupported }

// protocolSharedTLSConn is protocolSharedConn for a TLS connection, whose
// state a request may ask for as well.
type protocolSharedTLSConn struct {
	*protocolSharedConn
}

func (c protocolSharedTLSConn) ConnectionState() tls.ConnectionState {
	conn := c.conn
	// perIPConn wraps the net.Conn in the Conn field.
	if pic, ok := conn.(*perIPConn); ok {
		conn = pic.Conn
	}
	if tc, ok := conn.(tlsConn); ok {
		return tc.ConnectionState()
	}
	return tls.ConnectionState{}
}

// ServeProtocolConn serves c directly with handler while applying Server's
// connection limits, lifecycle accounting, and ConnState callbacks. It is
// intended for protocol packages that expose a dedicated prior-knowledge
// listener.
//
// ServeProtocolConn closes c before returning.
func (s *Server) ServeProtocolConn(c net.Conn, handler ProtocolHandler) error {
	if isNilOrTypedNil(handler) {
		_ = c.Close()
		return errors.New("fasthttp: protocol handler is nil")
	}
	if s.MaxConnsPerIP > 0 {
		pic := wrapPerIPConn(s, c)
		if pic == nil {
			return ErrPerIPConnLimit
		}
		c = pic
	}
	if !s.tryAcquireConcurrency() {
		s.rejectConn(c, StatusServiceUnavailable, "The connection cannot be served because Server.Concurrency limit exceeded")
		return ErrConcurrencyLimit
	}
	defer s.releaseConcurrency()

	s.open.Add(1)
	defer s.open.Add(-1)
	err := s.serveProtocolConn(c, &registeredProtocol{handler: handler}, protocolConnStart{})
	closeErr := c.Close()
	s.setState(c, StateClosed)
	if err != nil {
		return err
	}
	if errors.Is(closeErr, net.ErrClosed) {
		return nil
	}
	return closeErr
}

// Server returns the Server that dispatched this protocol connection.
func (ctx *ProtocolServerContext) Server() *Server {
	return ctx.server
}

// Done is closed when the Server starts shutting down.
func (ctx *ProtocolServerContext) Done() <-chan struct{} {
	return ctx.done
}

// HeaderTooLargeError returns the error HTTP/1 reports for a request header
// the server won't read in full, wrapping cause, so a protocol's oversized
// request reaches Server.ErrorHandler as the same *ErrSmallBuffer (default
// response 431).
func (ctx *ProtocolServerContext) HeaderTooLargeError(cause error) error {
	return &ErrSmallBuffer{error: cause}
}

// BodyStreamPanicError returns the error HTTP/1 reports for a response body
// stream whose Read or Close panicked, so a protocol's recovered panic reaches
// logs as the same *ErrBodyStreamWritePanic.
func (ctx *ProtocolServerContext) BodyStreamPanicError(recovered any) error {
	return newBodyStreamWritePanic(recovered)
}

// ParseTrailer records the names of a received Trailer field as the HTTP/1
// request parser does: names accumulate over repeated fields, values already
// in the header section stay there, and a forbidden or invalid name returns
// ErrBadTrailer while the valid names are still recorded.
func (ctx *ProtocolServerContext) ParseTrailer(h *RequestHeader, trailer []byte) error {
	var set trailerSet
	return h.addParsedTrailers(trailer, &set)
}

// AddReceivedTrailer records a trailer field the peer sent as the HTTP/1
// request parser does: in the trailer section, where the header getters skip
// it and PeekTrailer and PeekAllTrailer return it. A field that went in with
// RequestHeader.Add would read as one the application set, and so stand in
// for a header the request doesn't have. ParseTrailer records the field's
// name, and refuses a forbidden one.
func (ctx *ProtocolServerContext) AddReceivedTrailer(h *RequestHeader, key, value []byte) {
	h.trailerH = appendArgNormalized(h.trailerH, key, value, h.disableNormalizing)
	h.trailerH[len(h.trailerH)-1].receivedTrailer = true
}

// ResponseBodyReader returns resp's body stream bounded to its declared
// Content-Length with Response.Write's rules: a shorter stream fails, bytes
// left over fail (a bare *os.File may have grown and stops at the length),
// and an error returned with the last bytes follows them. Without a declared
// length the stream itself is returned. The caller still closes the body
// stream; the returned reader never does.
func (ctx *ProtocolServerContext) ResponseBodyReader(resp *Response) io.Reader {
	return sizedBodyStream(resp.bodyStream, resp.Header.ContentLength())
}

// HasContentType reports whether h has a Content-Type of its own, where
// ResponseHeader.ContentType returns the default in the place of one that is
// missing. A protocol that leaves the default out of a response without a
// body asks here, and reads nothing else of the header for it: a body
// writer that already runs may be setting a trailer.
func (ctx *ProtocolServerContext) HasContentType(h *ResponseHeader) bool {
	return len(h.contentType) != 0
}

// ResponseHeaderWritten tells resp that its header block is out and its
// streamed body follows, as Response.Write has it while it writes one. A
// trailer that the body's producer announces from then on follows the body
// with the values it is given; the fields of that name which the header
// section has went out with the block, and stay there. The protocol calls
// it before it starts to read the body.
func (ctx *ProtocolServerContext) ResponseHeaderWritten(resp *Response) {
	resp.Header.written = true
}

// StartUserValueCleanup lets user values unblock a response body the
// protocol has stopped reading. Call it after the handler has returned,
// before waiting for a pump, writer or Close of a discarded body. Never
// call it on the original context of a timeout, whose handler may still
// be running. ReleaseRequestCtx waits for the cleanup before pooling the
// context, after starting any deferred body writers it might depend on.
func (ctx *ProtocolServerContext) StartUserValueCleanup(requestCtx *RequestCtx) {
	if requestCtx.userValuesDone != nil || !requestCtx.Request.userValues.hasCloser() {
		return
	}
	done := make(chan struct{})
	requestCtx.userValuesDone = done
	go func() {
		requestCtx.ResetUserValues()
		close(done)
	}()
}

// TakeResponseBodyStream takes resp's body stream from it and returns the
// function that closes the stream, nil when resp has no stream. It is for a
// stream no Read of the caller's is in progress on, read to its end or not at
// all. The close is the caller's from then on: resp won't close the stream
// when it is reset, whether the function has run or not, failed or panicked.
//
// Run the function off the connection loop. It waits for any compressor
// and any body writer already using the response. When dropping a body,
// call StartUserValueCleanup first so either can depend on a user value.
func (ctx *ProtocolServerContext) TakeResponseBodyStream(resp *Response) func() error {
	bodyStream := resp.bodyStream
	if bodyStream == nil {
		return nil
	}
	resp.bodyStream = nil
	return func() error { return discardBodyStream(bodyStream) }
}

// InterruptResponseBodyStream takes resp's stream if it permits Close
// during Read. Otherwise it returns false and leaves the stream for the
// reader to close. StartUserValueCleanup must be able to run independently
// of both the reader and the returned function. Call the latter off the
// connection loop, without holding any lock the reader needs.
//
// For a compressed body, interrupt closes the output pipe and interrupts
// the original Read where possible. It waits for the compressor to finish
// using the source, including any WriteTo and CloseWithError, and reports
// recovered panics as *ErrBodyStreamWritePanic. No Close can guarantee
// that arbitrary application code will return.
func (ctx *ProtocolServerContext) InterruptResponseBodyStream(resp *Response) (interrupt func() error, ok bool) {
	switch bodyStream := resp.bodyStream.(type) {
	case *compressedBodyStream:
		resp.bodyStream = nil
		return bodyStream.interrupt, true
	case *boundedCompressedBodyStream:
		resp.bodyStream = nil
		return bodyStream.interrupt, true
	}
	if !closesDuringRead(resp.bodyStream) {
		return nil, false
	}
	bodyStream := resp.bodyStream
	resp.bodyStream = nil
	return func() error { return closeBodyStreamReader(bodyStream, nil) }, true
}

// closesDuringRead reports whether bodyStream's Close may be called while a
// Read of it is in progress to interrupt that Read. A net.Conn, as
// SetBodyStreamWriter's pipe is, an io.PipeReader, and the reader
// NewBoundedStreamReader returns allow this. It says nothing about WriteTo
// or how long Close itself takes. For other readers io.Closer alone gives
// no such guarantee.
func closesDuringRead(bodyStream io.Reader) bool {
	switch bodyStream.(type) {
	case net.Conn, *io.PipeReader, *streamPipe:
		return true
	}
	return false
}

// PreParseMultipartForm parses the multipart form of requestCtx's request
// before its handler runs, as the server's HTTP/1 body read does: unless
// Server.DisablePreParseMultipartForm is set, for a body of known positive
// length with a boundary mime/multipart can write again and without a
// Content-Encoding. Any other body is left as it is, and the handler parses
// it when it asks for the form. The form's size is recorded, so that
// MultipartFormWithLimit applies its limit to a form that was parsed here.
//
// The protocol calls it with the request's header in place and its body in
// the request or on its body stream, and not for a body larger than the
// request's limit, which HTTP/1 doesn't parse ahead either. On an error the
// request's body is reset and its header kept, as after a body read that
// failed, and the request is to be answered as one.
func (ctx *ProtocolServerContext) PreParseMultipartForm(requestCtx *RequestCtx) error {
	if ctx.server.DisablePreParseMultipartForm {
		return nil
	}
	return requestCtx.Request.preParseReceivedMultipartForm()
}

// ServerDate returns the Server's cached RFC 1123 Date header value. The
// returned bytes are read-only and remain valid until the next cache refresh.
func (ctx *ProtocolServerContext) ServerDate() []byte {
	serverDateOnce.Do(updateServerDate)
	line := *serverDateLine.Load()
	return line[len(strDate)+len(": ") : len(line)-len(strCRLF)]
}

// CleartextPrefaceConsumed reports whether Server selected this protocol by
// consuming its registered cleartext preface. When true, ServeConn must start
// reading immediately after the preface. ALPN and ServeProtocolConn dispatches
// leave the preface for the protocol handler to read.
func (ctx *ProtocolServerContext) CleartextPrefaceConsumed() bool {
	return ctx.prefaceRead
}

// AcquireRequestCtx obtains a RequestCtx owned by the Server and binds it to a
// protocol stream. The caller must pair every call with ReleaseRequestCtx
// once all response and stream work is complete.
func (ctx *ProtocolServerContext) AcquireRequestCtx(c net.Conn, stream ProtocolStream) *RequestCtx {
	return ctx.acquireStreamRequestCtx(c, stream, ctx.requestCount.Add(1))
}

// ParseRequestURI parses req's URI from its header, as the server does
// before it calls an HTTP/1 request's handler, and returns the error that
// request is answered with through Server.ErrorHandler instead: a host or a
// request target that isn't one. Otherwise the URI is parsed on its first
// use, where the error has nowhere to go.
func (ctx *ProtocolServerContext) ParseRequestURI(req *Request) error {
	return req.parseURI()
}

// StartHandler sets the time RequestCtx.Time reports to now. Call it right
// before requestCtx's handler: a context is acquired when a request's header
// arrives, and a body read into memory or a wait for a free worker can put
// any amount of time between that and the handler. With
// Server.LazyRequestTime the clock is read on the handler's first Time call
// instead, as it is for HTTP/1.
func (ctx *ProtocolServerContext) StartHandler(requestCtx *RequestCtx) {
	requestCtx.time = time.Time{}
	if !ctx.server.LazyRequestTime {
		requestCtx.time = time.Now()
	}
}

// AcquireReplacementRequestCtx obtains a RequestCtx that stands in for
// replaced on stream, as the Server does for a timed-out handler: the same
// connection and request number, counted as the same request. replaced stays
// with whoever still uses it; it is released on its own.
func (ctx *ProtocolServerContext) AcquireReplacementRequestCtx(stream ProtocolStream, replaced *RequestCtx) *RequestCtx {
	return ctx.acquireStreamRequestCtx(replaced.c, stream, replaced.connRequestNum)
}

func (ctx *ProtocolServerContext) acquireStreamRequestCtx(c net.Conn, stream ProtocolStream, connRequestNum uint64) *RequestCtx {
	requestCtx := ctx.acquireRequestCtx(c)
	ctx.applyRequestDefaults(requestCtx)
	requestCtx.connTime = ctx.connTime
	requestCtx.time = time.Time{}
	if !ctx.server.LazyRequestTime {
		requestCtx.time = time.Now()
	}
	requestCtx.connID = ctx.connID
	requestCtx.connRequestNum = connRequestNum
	requestCtx.protocolStream = stream
	requestCtx.protocolOwner = ctx
	requestCtx.Response.protocolStream = true

	ctx.stateMu.Lock()
	ctx.active++
	if ctx.active == 1 && !ctx.finished {
		ctx.idleConnTime.Store(0)
		if !ctx.activeReported {
			ctx.activeReported = true
			ctx.server.setState(ctx.conn, StateActive)
		}
	}
	ctx.stateMu.Unlock()

	return requestCtx
}

// RequestCtxRelease is what became of a context given back with
// ReleaseRequestCtx.
type RequestCtxRelease uint8

const (
	// RequestCtxPooled: the context was reset and pooled. Nothing refers to
	// it or to its stream any longer.
	RequestCtxPooled RequestCtxRelease = iota
	// RequestCtxReleasing: something the server knows of still uses the
	// context and will be done with it: a handler TimeoutHandler gave up
	// on, a SetBodyStreamWriter writer, the closing of its user values. The
	// function ReleaseRequestCtx was given is called once, when that is
	// over and what the context holds has been released.
	RequestCtxReleasing
	// RequestCtxRetained: the application keeps the context, as
	// TimeoutErrorWithResponse lets it. The server never hears that it is
	// done with it, and the function isn't called.
	RequestCtxRetained
)

// ReleaseRequestCtx gives a context acquired with AcquireRequestCtx back to
// the Server, once its handler has returned, and reports what became of it.
// A context that isn't pooled keeps referring to its stream.
//
// A timed-out handler can still be changing its response. The caller
// must leave it alone. The last of the handler and the server starts
// cleanup unless the application kept the context with TimeoutErrorWithResponse.
//
// The server closes each deferred writer's pipe and starts unread writers
// with failing writes. Writers and compressors can outlive user values.
// Cleanup waits for them off the caller's goroutine before reporting
// release or resetting a reusable context and running its callback.
// A producer must not wait for that callback or its own release.
//
// The caller first removes its own request body stream with
// Request.CloseBodyStream. Any stream left on the request or response is
// closed off the connection loop, as are the request's user values.
//
// released, if not nil, is called with the context's stream when a context
// reported as RequestCtxReleasing has been released, on the goroutine that
// did it, which may be before ReleaseRequestCtx returns. A caller that
// bounds what runs for its streams counts the request until then.
func (ctx *ProtocolServerContext) ReleaseRequestCtx(requestCtx *RequestCtx, released func(ProtocolStream)) RequestCtxRelease {
	ctx.detachRequestCtx(requestCtx)
	defer ctx.releaseActive()
	switch {
	case requestCtx.timeoutResponse.Load() != nil:
		// Published before the reference goes: the handler may find itself
		// the last one at once.
		requestCtx.protocolReleased = released
		if requestCtx.timeoutHandlers.Add(-1) != -1 {
			// The handler drops the last reference, and releases the
			// context then.
			return RequestCtxReleasing
		}
		if requestCtx.timeoutRetained.Load() {
			requestCtx.protocolReleased = nil
			return RequestCtxRetained
		}
		// User value closers may be slow, and the caller serves a
		// connection.
		go requestCtx.releaseTimeoutResources()
		return RequestCtxReleasing
	case len(requestCtx.bodyProducers) != 0 && requestCtx.releaseStreamWriters(),
		requestCtx.resetRunsApplicationCode():
		go ctx.recycleAndReport(requestCtx, requestCtx.protocolStream, released)
		return RequestCtxReleasing
	}
	ctx.recycleRequestCtx(requestCtx)
	return RequestCtxPooled
}

// recycleAndReport releases the resources a producer can be waiting for
// before waiting for it. Reset (including the completion callback) and the
// release notification must still follow the last use of the response.
func (ctx *ProtocolServerContext) recycleAndReport(requestCtx *RequestCtx, stream ProtocolStream, released func(ProtocolStream)) {
	requestCtx.releaseProtocolResources()
	ctx.recycleRequestCtx(requestCtx)
	if released != nil {
		released(stream)
	}
}

// releaseProtocolResources runs off the connection loop after every
// deferred writer has been signalled. A user value can unblock the body
// stream, or need that stream closed itself. Start both before waiting for
// either. The context and its charges stay with this goroutine throughout.
func (ctx *RequestCtx) releaseProtocolResources() {
	if ctx.Response.bodyStream != nil {
		ctx.discardResponseBodyAsync()
	}
	if ctx.userValuesDone != nil {
		<-ctx.userValuesDone
		ctx.userValuesDone = nil
	} else {
		ctx.Request.ResetUserValues()
	}
	ctx.Request.RemoveMultipartFormFiles()
	_ = ctx.Request.CloseBodyStream()
	for _, p := range ctx.bodyProducers {
		if p.writer != nil {
			p.writer.wait()
		} else {
			ctx.logBodyStreamPanic(<-p.closed)
		}
	}
	ctx.bodyProducers = nil
}

// resetRunsApplicationCode reports whether resetting ctx calls into the
// application: the Close of a user value, the completion callback of the
// response, or the Close of a body stream that a message still has. A
// protocol takes the request body stream of its own off the request before
// it releases the context: one that is left is the handler's. The reader of
// a body writer is fasthttp's own, and its Close is the closing of a pipe.
func (ctx *RequestCtx) resetRunsApplicationCode() bool {
	if ctx.userValuesDone != nil || ctx.Request.userValues.hasCloser() || ctx.Response.completionCallback != nil {
		return true
	}
	if bodyStream := ctx.Response.bodyStream; bodyStream != nil {
		if _, own := bodyStream.(*lazyStreamReader); !own {
			return true
		}
	}
	_, closes := ctx.Request.bodyStream.(io.Closer)
	return closes
}

func (ctx *ProtocolServerContext) detachRequestCtx(requestCtx *RequestCtx) {
	if requestCtx == nil || requestCtx.s != ctx.server || requestCtx.protocolOwner != ctx {
		panic("BUG: releasing a request context to the wrong protocol server")
	}
	requestCtx.protocolOwner = nil
}

func (ctx *ProtocolServerContext) recycleRequestCtx(requestCtx *RequestCtx) {
	requestCtx.reset()
	requestCtx.Response.protocolStream = false
	retainedBytes := requestCtxRetainedBytes(requestCtx)
	ctx.requestMu.Lock()
	cacheBytes := ctx.requestCtxCacheBytes()
	if !ctx.cacheClosed && len(ctx.requestCache) < maxProtocolRequestCtxCache &&
		retainedBytes <= cacheBytes-ctx.requestBytes {
		ctx.requestCache = append(ctx.requestCache, cachedRequestCtx{requestCtx, retainedBytes})
		ctx.requestBytes += retainedBytes
		requestCtx = nil
	}
	ctx.requestMu.Unlock()
	if requestCtx != nil {
		requestCtx.Request.ReleaseBody(0)
		requestCtx.Response.ReleaseBody(0)
		ctx.server.ctxPool.Put(requestCtx)
	}
}

func (ctx *ProtocolServerContext) releaseActive() {
	ctx.stateMu.Lock()
	defer ctx.stateMu.Unlock()
	ctx.active--
	if ctx.active < 0 {
		panic("BUG: protocol request context released more than once")
	}
	if ctx.active == 0 && !ctx.finished {
		ctx.idleConnTime.Store(time.Now().Unix())
		ctx.activeReported = false
		ctx.server.setState(ctx.conn, StateIdle)
	}
}

// finish marks ServeConn's return; the connection's state and idle time are
// off limits afterwards.
func (ctx *ProtocolServerContext) finish() {
	ctx.stateMu.Lock()
	ctx.finished = true
	ctx.stateMu.Unlock()
}

// applyRequestDefaults mirrors the per-request setup of the HTTP/1 serve loop.
func (ctx *ProtocolServerContext) applyRequestDefaults(requestCtx *RequestCtx) {
	server := ctx.server
	requestCtx.Request.isTLS = ctx.isTLS
	requestCtx.Request.logger = server.logger()
	requestCtx.Response.Header.noDefaultContentType = server.NoDefaultContentType
	requestCtx.Response.Header.noDefaultDate = server.NoDefaultDate
	if line := server.getServerNameLine(server.getServerName()); line != nil {
		requestCtx.Response.Header.setServerDefault(line)
	}
	requestCtx.Request.Header.secureErrorLogMessage = server.SecureErrorLogMessage
	requestCtx.Response.Header.secureErrorLogMessage = server.SecureErrorLogMessage
	requestCtx.Request.secureErrorLogMessage = server.SecureErrorLogMessage
	requestCtx.Response.secureErrorLogMessage = server.SecureErrorLogMessage
	if server.DisableHeaderNamesNormalizing {
		requestCtx.Request.Header.DisableNormalizing()
		requestCtx.Response.Header.DisableNormalizing()
	}
}

func (ctx *ProtocolServerContext) requestCtxCacheBytes() int {
	if limit := ctx.server.MaxProtocolRequestCtxCacheBytes; limit != 0 {
		return limit
	}
	return defaultMaxProtocolRequestCtxCacheBytes
}

func (ctx *ProtocolServerContext) acquireRequestCtx(c net.Conn) *RequestCtx {
	ctx.requestMu.Lock()
	var requestCtx *RequestCtx
	if last := len(ctx.requestCache) - 1; last >= 0 {
		entry := ctx.requestCache[last]
		ctx.requestCache[last] = cachedRequestCtx{}
		ctx.requestCache = ctx.requestCache[:last]
		ctx.requestBytes -= entry.retainedBytes
		requestCtx = entry.ctx
	}
	ctx.requestMu.Unlock()
	if requestCtx == nil {
		return ctx.server.acquireCtx(c)
	}
	requestCtx.c = c
	if ctx.server.FormValueFunc != nil {
		requestCtx.formValueFunc = ctx.server.FormValueFunc
	}
	return requestCtx
}

func (ctx *ProtocolServerContext) releaseCachedRequestCtxs() {
	ctx.requestMu.Lock()
	cache := ctx.requestCache
	ctx.requestCache = nil
	ctx.requestBytes = 0
	ctx.cacheClosed = true
	ctx.requestMu.Unlock()
	for _, entry := range cache {
		entry.ctx.Request.ReleaseBody(0)
		entry.ctx.Response.ReleaseBody(0)
		ctx.server.ctxPool.Put(entry.ctx)
	}
}

func requestCtxRetainedBytes(requestCtx *RequestCtx) int {
	retained := 0
	if requestCtx.Request.body != nil {
		retained = cap(requestCtx.Request.body.B)
	}
	if requestCtx.Response.body != nil {
		retained += cap(requestCtx.Response.body.B)
	}
	retained += requestHeaderRetainedBytes(&requestCtx.Request.Header)
	retained += responseHeaderRetainedBytes(&requestCtx.Response.Header)
	// What a handler parsed stays with the context too: Reset truncates the
	// arguments of a form or a query string and keeps their storage.
	retained += argsRetainedBytes(&requestCtx.Request.postArgs)
	retained += uriRetainedBytes(&requestCtx.Request.uri)
	// And the array of its user values, which Reset empties and keeps.
	retained += cap(requestCtx.Request.userValues.entries) * int(unsafe.Sizeof(userDataKV{}))
	return retained
}

// retainedTooLarge stands for the size of storage that is too large to look
// through, and so too large to cache. The parts of a context that can each
// report it still add up without overflowing.
const retainedTooLarge = math.MaxInt / 8

func argsRetainedBytes(args *Args) int {
	// As for a header's fields: a large array isn't one to keep.
	if cap(args.args) > 256 {
		return retainedTooLarge
	}
	retained := cap(args.args)*int(unsafe.Sizeof(argsKV{})) + cap(args.buf)
	fields := args.args[:cap(args.args)]
	for i := range fields {
		retained += cap(fields[i].key) + cap(fields[i].value)
	}
	return retained
}

func uriRetainedBytes(uri *URI) int {
	return argsRetainedBytes(&uri.queryArgs) +
		cap(uri.pathOriginal) + cap(uri.scheme) + cap(uri.path) + cap(uri.queryString) + cap(uri.hash) +
		cap(uri.host) + cap(uri.fullURI) + cap(uri.requestURI) + cap(uri.username) + cap(uri.password) +
		cap(uri.hostRaw) + cap(uri.hostParsed)
}

func requestHeaderRetainedBytes(header *RequestHeader) int {
	return headerRetainedBytes(&header.header) +
		cap(header.method) + cap(header.requestURI) + cap(header.host) +
		cap(header.userAgent) + cap(header.ConnectProtocol()) + cap(header.rawHeaders)
}

func responseHeaderRetainedBytes(header *ResponseHeader) int {
	return headerRetainedBytes(&header.header) + cap(header.statusMessage) +
		cap(header.contentEncoding) + cap(header.server)
}

func headerRetainedBytes(header *header) int {
	// Large field arrays are expensive to rescan after Reset has truncated
	// their lengths. They are also exactly the arenas a per-connection cache
	// should not retain; return a saturating estimate after O(1) checks.
	if cap(header.h) > 256 || cap(header.cookies) > 256 || cap(header.trailerH) > 256 ||
		cap(header.mulHeader) > 256 || cap(header.trailer) > 256 {
		return retainedTooLarge
	}
	retained := cap(header.h)*int(unsafe.Sizeof(argsKV{})) +
		cap(header.cookies)*int(unsafe.Sizeof(argsKV{})) +
		cap(header.trailerH)*int(unsafe.Sizeof(argsKV{})) +
		cap(header.mulHeader)*int(unsafe.Sizeof([]byte{})) +
		cap(header.trailer)*int(unsafe.Sizeof([]byte{})) +
		cap(header.bufK) + cap(header.bufV) + cap(header.contentLengthBytes) +
		cap(header.contentType) + cap(header.protocol)
	fields := header.h[:cap(header.h)]
	for i := range fields {
		retained += cap(fields[i].key) + cap(fields[i].value)
	}
	cookies := header.cookies[:cap(header.cookies)]
	for i := range cookies {
		retained += cap(cookies[i].key) + cap(cookies[i].value)
	}
	trailerFields := header.trailerH[:cap(header.trailerH)]
	for i := range trailerFields {
		retained += cap(trailerFields[i].key) + cap(trailerFields[i].value)
	}
	multi := header.mulHeader[:cap(header.mulHeader)]
	for i := range multi {
		retained += cap(multi[i])
	}
	trailers := header.trailer[:cap(header.trailer)]
	for i := range trailers {
		retained += cap(trailers[i])
	}
	return retained
}

// RegisterProtocol registers a connection-oriented HTTP protocol. It must be
// called before the Server starts serving.
//
// A registration with ALPN names prepares Server.TLSConfig, created when nil:
// its NextProtos, its MinVersion and the configs its GetConfigForClient
// returns. Set TLSConfig before registering.
//
//nolint:gocritic // registration by value is the public contract
func (s *Server) RegisterProtocol(registration ProtocolRegistration) error {
	if isNilOrTypedNil(registration.Handler) {
		return errors.New("fasthttp: protocol handler is nil")
	}
	if len(registration.ALPN) == 0 && len(registration.CleartextPreface) == 0 {
		return errors.New("fasthttp: protocol registration has no selector")
	}

	if err := validateProtocolALPN(registration.ALPN, registration.FallbackALPN); err != nil {
		return err
	}
	alpn := append([]string(nil), registration.ALPN...)
	fallbackALPN := append([]string(nil), registration.FallbackALPN...)
	preface := bytes.Clone(registration.CleartextPreface)

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ln) != 0 || s.open.Load() != 0 {
		return errors.New("fasthttp: cannot register a protocol after serving starts")
	}

	if registration.CleartextUpgradeToken != "" {
		if _, ok := registration.Handler.(ProtocolUpgrader); !ok {
			return errors.New("fasthttp: protocol upgrade token requires a ProtocolUpgrader handler")
		}
	}

	// The shared nextProtos table covers ALPN clashes with both NextProto
	// handlers and previously registered protocols.
	for _, name := range alpn {
		if _, ok := s.nextProtos[name]; ok {
			return fmt.Errorf("fasthttp: protocol ALPN %q is already registered", name)
		}
	}
	for _, existing := range s.protocols {
		if prefacesConflict(existing.cleartextPreface, preface) {
			return errors.New("fasthttp: protocol cleartext prefaces conflict")
		}
		if registration.CleartextUpgradeToken != "" &&
			upgradeTokenMatches([]byte(registration.CleartextUpgradeToken), existing.upgradeToken) {
			return fmt.Errorf("fasthttp: protocol upgrade token %q is already registered", registration.CleartextUpgradeToken)
		}
	}

	var tlsConfig *tls.Config
	tlsTable := s.protocolTLS
	if len(alpn) != 0 {
		tlsTable.alpn = append(slices.Clone(tlsTable.alpn), alpn...)
		tlsTable.fallback = slices.Clone(tlsTable.fallback)
		for _, name := range fallbackALPN {
			if !slices.Contains(tlsTable.fallback, name) {
				tlsTable.fallback = append(tlsTable.fallback, name)
			}
		}
		tlsTable.minVersion = max(tlsTable.minVersion, registration.MinTLSVersion)
		// With every registration's names, as prepareReturned orders them.
		var err error
		tlsConfig, err = prepareProtocolTLSConfig(
			s.TLSConfig,
			tlsTable.alpn,
			tlsTable.fallback,
			tlsTable.minVersion,
		)
		if err != nil {
			return err
		}
	}

	protocol := &registeredProtocol{
		alpn:             alpn,
		cleartextPreface: preface,
		upgradeToken:     []byte(registration.CleartextUpgradeToken),
		handler:          registration.Handler,
	}
	s.protocols = append(s.protocols, protocol)
	// ALPN dispatch goes through the same table as NextProto handlers; the
	// TLS NextProtos ordering is owned by prepareProtocolTLSConfig above.
	if len(alpn) != 0 && s.nextProtos == nil {
		s.nextProtos = make(map[string]ServeHandler)
	}
	for _, name := range alpn {
		s.nextProtos[name] = func(conn net.Conn) error {
			return s.serveProtocolConn(conn, protocol, protocolConnStart{})
		}
	}
	if tlsConfig != nil {
		// Configs GetConfigForClient returns get the same preparation; the
		// wrapper is rebuilt around the user's callback for every registration.
		if !s.protocolTLSCallbackSet {
			s.protocolTLSCallback = tlsConfig.GetConfigForClient
			s.protocolTLSCallbackSet = true
		}
		if s.protocolTLSCallback != nil {
			tlsConfig.GetConfigForClient = tlsTable.wrap(s.protocolTLSCallback)
		}
		s.protocolTLS = tlsTable
		s.TLSConfig = tlsConfig
	}

	return nil
}

// validateProtocolALPN rejects empty, duplicated, or cross-listed names.
func validateProtocolALPN(alpn, fallbackALPN []string) error {
	seenALPN := make(map[string]struct{}, len(alpn))
	for _, protocol := range alpn {
		if protocol == "" {
			return errors.New("fasthttp: protocol ALPN is empty")
		}
		if _, ok := seenALPN[protocol]; ok {
			return fmt.Errorf("fasthttp: protocol ALPN %q is duplicated", protocol)
		}
		seenALPN[protocol] = struct{}{}
	}
	seenFallback := make(map[string]struct{}, len(fallbackALPN))
	for _, protocol := range fallbackALPN {
		if protocol == "" {
			return errors.New("fasthttp: protocol fallback ALPN is empty")
		}
		if _, ok := seenALPN[protocol]; ok {
			return fmt.Errorf("fasthttp: protocol fallback ALPN %q is also registered", protocol)
		}
		if _, ok := seenFallback[protocol]; ok {
			return fmt.Errorf("fasthttp: protocol fallback ALPN %q is duplicated", protocol)
		}
		seenFallback[protocol] = struct{}{}
	}
	return nil
}

func prefacesConflict(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return bytes.HasPrefix(a, b) || bytes.HasPrefix(b, a)
}

// orderNextProtos places the registered ALPN names before the first
// registered or fallback entry of existing (at the end when there is none),
// drops duplicates of the registered names and appends missing fallbacks.
func orderNextProtos(existing, alpn, fallback []string) []string {
	registered := make(map[string]struct{}, len(alpn))
	for _, protocol := range alpn {
		registered[protocol] = struct{}{}
	}
	fallbackSet := make(map[string]struct{}, len(fallback))
	for _, protocol := range fallback {
		fallbackSet[protocol] = struct{}{}
	}
	ordered := make([]string, 0, len(existing)+len(alpn)+len(fallback))
	inserted := false
	for _, protocol := range existing {
		_, isRegistered := registered[protocol]
		_, isFallback := fallbackSet[protocol]
		if !inserted && (isRegistered || isFallback) {
			ordered = append(ordered, alpn...)
			inserted = true
		}
		if !isRegistered {
			ordered = append(ordered, protocol)
		}
	}
	if !inserted {
		ordered = append(ordered, alpn...)
	}
	for _, protocol := range fallback {
		if !slices.Contains(ordered, protocol) {
			ordered = append(ordered, protocol)
		}
	}
	return ordered
}

// applyProtocolTLSVersion raises MinVersion to the registrations' floor.
func applyProtocolTLSVersion(config *tls.Config, minVersion uint16) error {
	if minVersion == 0 {
		return nil
	}
	if config.MaxVersion != 0 && config.MaxVersion < minVersion {
		return errors.New("fasthttp: protocol TLS maximum version is too low")
	}
	if config.MinVersion < minVersion {
		config.MinVersion = minVersion
	}
	return nil
}

// prepareProtocolTLSConfig readies config, created when nil, in place: a
// tls.Listener may already hold it. A failure leaves it untouched.
func prepareProtocolTLSConfig(
	config *tls.Config,
	alpn []string,
	fallback []string,
	minVersion uint16,
) (*tls.Config, error) {
	if config == nil {
		config = &tls.Config{}
	}
	if err := applyProtocolTLSVersion(config, minVersion); err != nil {
		return nil, err
	}
	config.NextProtos = orderNextProtos(config.NextProtos, alpn, fallback)
	return config, nil
}

// protocolTLSTable is what the registered protocols require of a TLS config.
type protocolTLSTable struct {
	alpn       []string
	fallback   []string
	minVersion uint16
}

func (t protocolTLSTable) prepared(config *tls.Config) bool {
	if t.minVersion != 0 && config.MinVersion < t.minVersion {
		return false
	}
	return slices.Equal(config.NextProtos, orderNextProtos(config.NextProtos, t.alpn, t.fallback))
}

// prepareReturned readies a config GetConfigForClient returned the way
// RegisterProtocol readies Server.TLSConfig: a prepared one is used as is,
// any other is cloned, never mutated.
func (t protocolTLSTable) prepareReturned(returned *tls.Config) (*tls.Config, error) {
	if t.prepared(returned) {
		return returned, nil
	}
	config := returned.Clone()
	config.GetConfigForClient = nil
	if err := applyProtocolTLSVersion(config, t.minVersion); err != nil {
		return nil, err
	}
	config.NextProtos = orderNextProtos(config.NextProtos, t.alpn, t.fallback)
	return config, nil
}

func (t protocolTLSTable) wrap(
	original func(*tls.ClientHelloInfo) (*tls.Config, error),
) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		returned, err := original(hello)
		if err != nil || returned == nil {
			return returned, err
		}
		return t.prepareReturned(returned)
	}
}

func isNilOrTypedNil(v any) bool {
	if v == nil {
		return true
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

// protocolConnStart carries what the dispatcher already did for a
// connection: its idle registration and, after cleartext detection, the first
// byte's StateActive report.
type protocolConnStart struct {
	connTime     time.Time
	idleConnTime *atomic.Int64
	prefaceRead  bool
	active       bool
}

func (s *Server) serveProtocolConn(c net.Conn, protocol *registeredProtocol, start protocolConnStart) error {
	connTime := start.connTime
	if connTime.IsZero() {
		connTime = time.Now()
	}
	idleConnTime := start.idleConnTime
	if idleConnTime == nil {
		idleConnTime = s.registerIdleConn(c, connTime.Add(5*time.Second).Unix())
	}
	defer s.unregisterIdleConn(c, idleConnTime)
	done := s.registerProtocolConn(c)
	defer s.unregisterProtocolConn(c)

	ctx := &ProtocolServerContext{
		server:         s,
		conn:           c,
		done:           done,
		idleConnTime:   idleConnTime,
		connTime:       connTime,
		connID:         nextConnID(),
		isTLS:          isTLSConn(c),
		prefaceRead:    start.prefaceRead,
		activeReported: start.active,
	}
	defer ctx.releaseCachedRequestCtxs()
	defer ctx.finish()
	return protocolServeError(protocol.handler.ServeConn(ctx, c))
}

// protocolServeError maps the error of a connection the server closed itself,
// as Shutdown's deadline does, to nil, as the HTTP/1 path does.
func protocolServeError(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// protocolForALPN is the registered protocol serving the negotiated ALPN
// protocol; nil for a NextProto handler.
func (s *Server) protocolForALPN(proto string) *registeredProtocol {
	for _, candidate := range s.protocols {
		if slices.Contains(candidate.alpn, proto) {
			return candidate
		}
	}
	return nil
}

func (s *Server) matchProtocolUpgrade(ctx *RequestCtx, br *bufio.Reader, bw *bufio.Writer) *registeredProtocol {
	// RFC 9110, Section 7.8: an Upgrade field in an HTTP/1.0 request must be
	// ignored.
	if !ctx.Request.Header.IsHTTP11() {
		return nil
	}
	if ctx.IsTLS() || ctx.Request.IsBodyStream() {
		return nil
	}
	// Buffered bytes would be invisible to the protocol, which reads the
	// connection directly.
	if (br != nil && br.Buffered() != 0) || (bw != nil && bw.Buffered() != 0) {
		return nil
	}
	if !ctx.Request.Header.ConnectionUpgrade() {
		return nil
	}
	token := ctx.Request.Header.Peek(HeaderUpgrade)
	if len(token) == 0 {
		return nil
	}
	return s.protocolForUpgradeToken(token)
}

// protocolForUpgradeToken matches the Upgrade field's protocol list.
func (s *Server) protocolForUpgradeToken(upgrade []byte) *registeredProtocol {
	var values headerValueScanner
	values.b = upgrade
	for values.next() {
		for _, candidate := range s.protocols {
			if len(candidate.upgradeToken) != 0 && upgradeTokenMatches(values.value, candidate.upgradeToken) {
				return candidate
			}
		}
	}
	return nil
}

// upgradeTokenMatches compares protocol names case-insensitively and
// versions, when present, exactly (RFC 9110, Sections 7.8 and 16.7).
func upgradeTokenMatches(token, registered []byte) bool {
	tokenName, tokenVersion, _ := bytes.Cut(token, []byte{'/'})
	registeredName, registeredVersion, _ := bytes.Cut(registered, []byte{'/'})
	return caseInsensitiveCompare(tokenName, registeredName) && bytes.Equal(tokenVersion, registeredVersion)
}

func (s *Server) serveUpgradedProtocolConn(
	c net.Conn,
	protocol *registeredProtocol,
	requestCtx *RequestCtx,
	idleConnTime *atomic.Int64,
	config RequestConfig,
) (bool, error) {
	done := s.registerProtocolConn(c)
	defer s.unregisterProtocolConn(c)
	ctx := &ProtocolServerContext{
		server:         s,
		conn:           c,
		done:           done,
		idleConnTime:   idleConnTime,
		connTime:       requestCtx.connTime,
		connID:         requestCtx.connID,
		isTLS:          isTLSConn(c),
		activeReported: true,
	}
	// The Upgrade request becomes the protocol's first stream and keeps its
	// number; later streams continue the connection's numbering.
	ctx.requestCount.Store(requestCtx.connRequestNum - 1)
	defer ctx.releaseCachedRequestCtxs()
	defer ctx.finish()
	upgrader := protocol.handler.(ProtocolUpgrader) //nolint:forcetypeassert // enforced by RegisterProtocol
	handled, err := upgrader.UpgradeConn(ctx, c, &requestCtx.Request, config)
	return handled, protocolServeError(err)
}

// registerProtocolConn records c and returns the shutdown signal it must
// watch; both happen under protocolMu so a connection that registers while
// Shutdown runs sees a closed channel.
func (s *Server) registerProtocolConn(c net.Conn) <-chan struct{} {
	s.protocolMu.Lock()
	defer s.protocolMu.Unlock()
	s.idleConnsMu.Lock()
	if s.protocolConns == nil {
		s.protocolConns = make(map[net.Conn]struct{})
	}
	s.protocolConns[c] = struct{}{}
	s.idleConnsMu.Unlock()
	return s.protocolDoneLocked()
}

var closedProtocolDone = func() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}()

// protocolDoneLocked returns the shutdown signal for a protocol connection;
// protocolMu must be held.
func (s *Server) protocolDoneLocked() <-chan struct{} {
	if s.protocolStopping {
		return closedProtocolDone
	}
	if s.protocolDone == nil {
		s.protocolDone = make(chan struct{})
	}
	return s.protocolDone
}

// stopProtocolConns closes the shutdown signal. Until resumeProtocolConns a
// connection that registers gets a closed one.
func (s *Server) stopProtocolConns() {
	s.protocolMu.Lock()
	s.protocolStopping = true
	if s.protocolDone != nil {
		close(s.protocolDone)
		s.protocolDone = nil
	}
	s.protocolMu.Unlock()
}

func (s *Server) resumeProtocolConns() {
	s.protocolMu.Lock()
	s.protocolStopping = false
	s.protocolMu.Unlock()
}

func (s *Server) protocolConnCount() int {
	s.idleConnsMu.Lock()
	defer s.idleConnsMu.Unlock()
	return len(s.protocolConns)
}

func (s *Server) unregisterProtocolConn(c net.Conn) {
	s.idleConnsMu.Lock()
	delete(s.protocolConns, c)
	s.idleConnsMu.Unlock()
}

func (s *Server) closeProtocolConns() {
	s.idleConnsMu.Lock()
	conns := make([]net.Conn, 0, len(s.protocolConns))
	for conn := range s.protocolConns {
		conns = append(conns, conn)
	}
	s.idleConnsMu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// shutdownProtocolConns is ShutdownWithContext for a Server without a
// listener: it waits for the protocol connections only. s.mu must be held.
func (s *Server) shutdownProtocolConns(ctx context.Context) error {
	s.stopProtocolConns()
	defer s.resumeProtocolConns()

	ticker := time.NewTicker(time.Millisecond * 100)
	defer ticker.Stop()

	for s.protocolConnCount() != 0 {
		select {
		case <-ctx.Done():
			s.closeProtocolConns()
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

func (s *Server) registerIdleConn(c net.Conn, idleAt int64) *atomic.Int64 {
	s.idleConnsMu.Lock()
	defer s.idleConnsMu.Unlock()
	if s.idleConns == nil {
		s.idleConns = make(map[net.Conn]*atomic.Int64)
	}
	if idleConnTime := s.idleConns[c]; idleConnTime != nil {
		idleConnTime.Store(idleAt)
		return idleConnTime
	}

	value := idleConnTimePool.Get()
	if value == nil {
		value = &atomic.Int64{}
	}
	idleConnTime := value.(*atomic.Int64) //nolint:forcetypeassert
	idleConnTime.Store(idleAt)
	s.idleConns[c] = idleConnTime
	return idleConnTime
}

func (s *Server) unregisterIdleConn(c net.Conn, idleConnTime *atomic.Int64) {
	s.idleConnsMu.Lock()
	delete(s.idleConns, c)
	s.idleConnsMu.Unlock()
	idleConnTimePool.Put(idleConnTime)
}

// isTLSConn answers RequestCtx.IsTLS for a connection without a RequestCtx.
func isTLSConn(c net.Conn) bool {
	if pic, ok := c.(*perIPConn); ok {
		c = pic.Conn
	}
	_, ok := c.(tlsConn)
	return ok
}

type protocolPrefaceReader struct {
	conn   net.Conn
	prefix []byte
	// readPast records a read that went to conn: the parser has had more
	// than the prefix from then on.
	readPast bool
}

func (r *protocolPrefaceReader) Read(p []byte) (int, error) {
	if len(r.prefix) != 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	r.readPast = true
	return r.conn.Read(p)
}

const (
	replayDrainTimeout = 100 * time.Millisecond
	replayDrainLimit   = 64 << 10
)

// drainReplayedInput reads, bounded, what followed a replayed cleartext
// prefix that didn't parse as a request, so the close doesn't discard unread
// input (a reset instead of a clean close). Without a registered protocol
// the reader has the whole segment before it parses.
func drainReplayedInput(c net.Conn) {
	if closer, ok := c.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
	}
	if err := c.SetReadDeadline(time.Now().Add(replayDrainTimeout)); err != nil {
		return
	}
	_, _ = io.CopyN(io.Discard, c, replayDrainLimit)
}

// cleartextDetection is what reading a connection's first bytes found: the
// protocol they matched, or the prefix to replay to the HTTP/1 parser.
type cleartextDetection struct {
	protocol *registeredProtocol
	prefix   []byte
	// deadline is the read deadline left armed on the connection.
	deadline time.Time
	// active reports whether the first byte was reported: idle time cleared
	// and StateActive delivered, as the HTTP/1 loop does for a new connection.
	active bool
	// deadlineFailed marks an error from SetReadDeadline, which ends the
	// connection as it does without protocols.
	deadlineFailed bool
	// claimed reports that Shutdown closed the connection, idle or still
	// sending its preface past the accept-time grace; nothing on it is served.
	claimed bool
}

// detectCleartextProtocol reads a new connection's first bytes. It takes
// idleConnTime through the HTTP/1 loop's first-request steps: zero and
// StateActive at the first byte, then -firstRequestDeadline, which leaves the
// connection closable by Shutdown past its grace while it still sends. A
// matched protocol gets it back at zero; the HTTP/1 loop takes it over as is,
// reading the first request's headers.
func (s *Server) detectCleartextProtocol(
	c net.Conn,
	idleConnTime *atomic.Int64,
	firstRequestDeadline int64,
) (cleartextDetection, error) {
	var result cleartextDetection
	if isTLSConn(c) {
		return result, nil
	}

	candidates := make([]*registeredProtocol, 0, len(s.protocols))
	maxPrefaceLen := 0
	for _, protocol := range s.protocols {
		preface := protocol.cleartextPreface
		if len(preface) == 0 {
			continue
		}
		candidates = append(candidates, protocol)
		if len(preface) > maxPrefaceLen {
			maxPrefaceLen = len(preface)
		}
	}
	if len(candidates) == 0 {
		return result, nil
	}

	if s.ReadTimeout > 0 {
		result.deadline = time.Now().Add(s.ReadTimeout)
		if err := c.SetReadDeadline(result.deadline); err != nil {
			result.deadlineFailed = true
			return result, err
		}
	}

	// Never read past the next candidate boundary: a mismatch must replay only
	// the compared prefix to the HTTP/1 parser.
	prefix := make([]byte, 0, maxPrefaceLen)
	emptyReads := 0
	for {
		nextLen := maxPrefaceLen
		for _, candidate := range candidates {
			if length := len(candidate.cleartextPreface); length < nextLen {
				nextLen = length
			}
		}
		oldLen := len(prefix)
		n, err := c.Read(prefix[oldLen:nextLen])
		prefix = prefix[:oldLen+n]
		result.prefix = prefix
		if n == 0 && err == nil {
			emptyReads++
			if emptyReads >= 100 {
				return result, io.ErrNoProgress
			}
			continue
		}
		if n > 0 {
			emptyReads = 0
			if !result.active {
				if !idleConnTime.CompareAndSwap(firstRequestDeadline, 0) {
					result.claimed = true
					return result, nil
				}
				result.active = true
				s.setState(c, StateActive)
				idleConnTime.Store(-firstRequestDeadline)
				// ReadTimeout restarts at the first byte, as the byte
				// reader's read does without protocols.
				if s.ReduceMemoryUsage && s.ReadTimeout > 0 {
					result.deadline = time.Now().Add(s.ReadTimeout)
					if err := c.SetReadDeadline(result.deadline); err != nil {
						result.deadlineFailed = true
						return result, err
					}
				}
			}
			matched, remaining := narrowPrefaceCandidates(candidates, prefix)
			if matched != nil {
				if !idleConnTime.CompareAndSwap(-firstRequestDeadline, 0) {
					result.claimed = true
					return result, nil
				}
				result.protocol = matched
				return result, nil
			}
			candidates = remaining
			if len(candidates) == 0 {
				return result, nil
			}
		}
		if err != nil {
			return result, err
		}
	}
}

// narrowPrefaceCandidates drops the candidates prefix has ruled out and
// returns the one it matched exactly, if any. It reuses candidates' storage.
func narrowPrefaceCandidates(
	candidates []*registeredProtocol,
	prefix []byte,
) (*registeredProtocol, []*registeredProtocol) {
	remaining := candidates[:0]
	for _, candidate := range candidates {
		preface := candidate.cleartextPreface
		if bytes.Equal(prefix, preface) {
			return candidate, remaining
		}
		if len(prefix) < len(preface) && bytes.Equal(prefix, preface[:len(prefix)]) {
			remaining = append(remaining, candidate)
		}
	}
	return nil, remaining
}

// ConnectProtocol returns the extended CONNECT protocol, the :protocol
// pseudo-header of RFC 8441. It is empty for a regular request; HTTP/1
// doesn't carry it.
func (h *RequestHeader) ConnectProtocol() []byte {
	if h.connectProtocol == nil {
		return nil
	}
	return *h.connectProtocol
}

// SetConnectProtocol sets the extended CONNECT protocol.
func (h *RequestHeader) SetConnectProtocol(protocol string) {
	h.setConnectProtocol(s2b(protocol))
}

func (h *RequestHeader) setConnectProtocol(protocol []byte) {
	if h.connectProtocol == nil {
		if len(protocol) == 0 {
			return
		}
		h.connectProtocol = new([]byte)
	}
	*h.connectProtocol = initHeaderValueBytes(*h.connectProtocol, protocol)
}

// isMultiplexedProtocol reports whether p names a protocol with no HTTP/1
// wire form: what the http2 package stores, and HTTP/3.
func isMultiplexedProtocol(p []byte) bool {
	return bytes.Equal(p, strHTTP2) || bytes.Equal(p, strHTTP3)
}

// wireProtocol is the version an HTTP/1 serialization writes: a message a
// multiplexed protocol filled in serializes as HTTP/1.1; any other stored
// value is written as set.
func (h *header) wireProtocol() []byte {
	if len(h.protocol) == 0 || isMultiplexedProtocol(h.protocol) {
		return strHTTP11
	}
	return h.protocol
}

// wireIsHTTP11 reports whether an HTTP/1 serialization may use HTTP/1.1
// framing; a multiplexed protocol's message may, a stored HTTP/1.0 may not.
func (h *header) wireIsHTTP11() bool {
	return !h.noHTTP11 || isMultiplexedProtocol(h.protocol)
}

// chunksStreamForTrailers reports whether an HTTP/1 serialization chunks the
// message's body stream although its length is known. A message of a
// multiplexed protocol can have a declared length and trailers both, and
// HTTP/1 has a trailer section after a chunked body only: written with its
// length, the message would announce trailers and leave them out. A message
// that HTTP/1 read or the application made is written with its length.
func (h *header) chunksStreamForTrailers() bool {
	return len(h.trailer) > 0 && isMultiplexedProtocol(h.protocol)
}

// lazyStreamReader is NewStreamReader for a protocol stream's response body:
// sw starts on the first Read, or at release if the body is never read.
// A handler that reads its own response starts sw itself. The server
// starts it only after the handler and header encoding are done.
// It stays a net.Conn so Close can end a blocked Read.
type lazyStreamReader struct {
	net.Conn

	pw   net.Conn
	sw   StreamWriter
	once sync.Once
	// Published by start, closed before the reader sees EOF.
	done chan struct{}
}

func newLazyStreamReader(sw StreamWriter) *lazyStreamReader {
	pc := fasthttputil.NewPipeConns()
	return &lazyStreamReader{Conn: pc.Conn2(), pw: pc.Conn1(), sw: sw}
}

func (r *lazyStreamReader) Read(p []byte) (int, error) {
	r.once.Do(r.start)
	return r.Conn.Read(p)
}

func (r *lazyStreamReader) start() {
	r.done = make(chan struct{})
	go func() {
		var bw *bufio.Writer
		v := streamWriterBufPool.Get()
		if v == nil {
			bw = bufio.NewWriter(r.pw)
		} else {
			bw = v.(*bufio.Writer) //nolint:forcetypeassert
			bw.Reset(r.pw)
		}

		r.sw(bw)
		bw.Flush()
		close(r.done)
		r.pw.Close()
		streamWriterBufPool.Put(bw)
	}()
}

// stop closes the reader and waits for sw to return if it runs: it finds
// its writes failing, and may still use the response until it has returned,
// to set a trailer for one. A writer that hasn't started isn't started; it
// runs when its context is released.
func (r *lazyStreamReader) stop() error {
	err := r.Close()
	r.wait()
	return err
}

// wait is called when nothing can start a Read any more. A writer that
// hasn't started yet runs only when the context is released.
func (r *lazyStreamReader) wait() {
	if r.done != nil {
		<-r.done
	}
}

// A protocol response can have several producers if the handler replaces
// its body. Each entry is either a writer that may still need starting
// or the result of an asynchronous body close. The request owns them, also
// the ones of a response that the handler replaces before it returns, and
// its RequestCtx has them: a Response has no room for them in the size it
// is allocated in.
type bodyProducer struct {
	writer *lazyStreamReader
	closed <-chan error
}

// protocolRequestCtx returns the RequestCtx that resp is the Response of.
// Only the response of a context that was acquired for a protocol stream
// has protocolStream set, which a copy of it doesn't get.
func (resp *Response) protocolRequestCtx() *RequestCtx {
	return (*RequestCtx)(unsafe.Add(unsafe.Pointer(resp), -int(unsafe.Offsetof(RequestCtx{}.Response)))) // #nosec G103
}

// interruptActiveCompressor hands off the close of a compressed body the
// handler started reading. Even acquiring the original stream's lock can
// wait for CloseWithError, which may need the handler to return or its
// user values to be closed. Keep the result until the request is released.
func (resp *Response) interruptActiveCompressor() bool {
	s := asCompressedBodyStream(resp.bodyStream)
	if s == nil || s.r == nil {
		return false
	}
	select {
	case <-s.done:
		return false
	default:
	}
	resp.protocolRequestCtx().discardResponseBodyAsync()
	return true
}

// discardResponseBodyAsync detaches the stream before calling application
// code. The buffered result lets the closer finish even if cleanup hasn't
// begun.
func (ctx *RequestCtx) discardResponseBodyAsync() {
	resp := &ctx.Response
	body := resp.bodyStream
	resp.bodyStream = nil
	result := make(chan error, 1)
	ctx.bodyProducers = append(ctx.bodyProducers, bodyProducer{closed: result})
	go func() {
		defer func() {
			if r := recover(); r != nil {
				result <- newBodyStreamWritePanic(r)
			}
		}()
		result <- discardBodyStream(body)
	}()
}

// releaseStreamWriters closes every pipe and starts even the writers whose
// bodies were never read. Don't wait here. A writer can need another pipe
// closed, a user value released, or the response body itself closed.
func (ctx *RequestCtx) releaseStreamWriters() (running bool) {
	for _, p := range ctx.bodyProducers {
		r := p.writer
		if r == nil {
			running = true
			continue
		}
		r.Close()
		r.once.Do(r.start)
		select {
		case <-r.done:
		default:
			running = true
		}
	}
	if !running {
		ctx.bodyProducers = nil
	}
	return running
}

// sizedBodyStream bounds r to its declared length with writeBodyFixedSize's
// rules; without a declared length r is returned as is.
func sizedBodyStream(r io.Reader, contentLength int) io.Reader {
	if r == nil || contentLength < 0 {
		return r
	}
	return &sizedBodyReader{r: r, remaining: int64(contentLength), size: int64(contentLength)}
}

// sizedBodyReader yields exactly size bytes of r with writeBodyFixedSize's
// rules: a shorter stream fails, bytes left over fail (a bare *os.File may
// have grown and stops at size), an error returned with the last bytes is
// reported on the next Read, and empty reads are bounded.
type sizedBodyReader struct {
	r          io.Reader
	remaining  int64
	size       int64
	pending    error
	emptyReads int
	probe      [1]byte
}

func (s *sizedBodyReader) Read(p []byte) (int, error) {
	if s.pending != nil {
		err := s.pending
		s.pending = nil
		return 0, err
	}
	if s.remaining == 0 {
		if _, ok := s.r.(*os.File); ok {
			return 0, io.EOF
		}
		// One probe a call: a Read that returns nothing goes back to the
		// caller, which looks at its stream and its deadline before it
		// asks again.
		n, err := s.r.Read(s.probe[:])
		if n > 0 {
			return 0, errBodyStreamTooLong
		}
		if err != nil {
			return 0, err
		}
		s.emptyReads++
		if s.emptyReads >= 100 {
			return 0, io.ErrNoProgress
		}
		return 0, nil
	}
	if int64(len(p)) > s.remaining {
		p = p[:s.remaining]
	}
	n, err := s.r.Read(p)
	s.remaining -= int64(n)
	if n == 0 && err == nil {
		s.emptyReads++
		if s.emptyReads >= 100 {
			return 0, io.ErrNoProgress
		}
		return 0, nil
	}
	s.emptyReads = 0
	switch {
	case err == io.EOF:
		if s.remaining > 0 {
			err = fmt.Errorf("copied %d bytes from body stream instead of %d bytes", s.size-s.remaining, s.size)
			if n > 0 {
				s.pending, err = err, nil
			}
		} else {
			err = nil
		}
	case err != nil && n > 0:
		// The chunked writer drops an error returned with data.
		s.pending, err = err, nil
	}
	return n, err
}
