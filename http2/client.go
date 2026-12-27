package http2

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/protocol"
	xhttp2 "golang.org/x/net/http2"
)

var (
	// ErrHTTP2Required is returned when RequireHTTP2 is configured and TLS
	// negotiation doesn't select h2.
	ErrHTTP2Required = errors.New("http2: server didn't negotiate h2")
	// ErrRefusedStream matches a StreamError carrying REFUSED_STREAM. The
	// default policy retries a buffered request refused before a response.
	ErrRefusedStream = errors.New("http2: stream refused")
	// ErrConnectionDraining matches a request a draining connection didn't
	// process: one that received GOAWAY or ran out of stream IDs.
	// A buffered request can be retried on a new connection.
	ErrConnectionDraining = errors.New("http2: connection is draining")
)

var (
	errClientConnClosed   = errors.New("http2: client connection closed")
	errPingTimeout        = errors.New("http2: health check PING timed out")
	errClientStreamClosed = errors.New("http2: client stream closed")
	// errTooManyControlFrames fails a connection whose peer keeps sending
	// frames that need answers while the transport is stalled.
	errTooManyControlFrames = errors.New("http2: too many queued control frames")
	errResponseComplete     = errors.New("http2: response completed before the request body")
	errUnsupportedProtocol  = errors.New("http2: server negotiated a protocol other than h2 or http/1.1")
	errOpenStreamWithBody   = errors.New("http2: OpenStream request must not have a body")
)

// gracefulWriterDrainTimeout bounds a closing connection's last writes, its
// GOAWAY included; short, so that a stalled peer doesn't hold up the close.
const gracefulWriterDrainTimeout = 250 * time.Millisecond

// openStreamCloseGrace is how long a closed OpenStream stream waits for the
// peer's END_STREAM before it is reset.
const openStreamCloseGrace = time.Second

// StreamError reports a peer-generated RST_STREAM. ErrCode is the HTTP/2
// error code encoded on the wire.
type StreamError struct {
	StreamID uint32
	ErrCode  uint32
}

func (e *StreamError) Error() string {
	return fmt.Sprintf("http2: peer reset stream %d: %s", e.StreamID, xhttp2.ErrCode(e.ErrCode))
}

func (e *StreamError) Unwrap() error {
	if xhttp2.ErrCode(e.ErrCode) == xhttp2.ErrCodeRefusedStream {
		return ErrRefusedStream
	}
	return nil
}

// Is reports a reset stream as a closed one, as the server's StreamConn
// reports the peer's reset.
func (e *StreamError) Is(target error) bool {
	return target == ErrStreamClosed
}

// GoAwayError reports that a stream was above the last stream ID accepted by
// a peer. ErrCode is the HTTP/2 error code encoded on the wire.
type GoAwayError struct {
	LastStreamID uint32
	ErrCode      uint32
}

func (e *GoAwayError) Error() string {
	return fmt.Sprintf(
		"http2: peer is draining after stream %d: %s",
		e.LastStreamID,
		xhttp2.ErrCode(e.ErrCode),
	)
}

func (e *GoAwayError) Unwrap() error { return ErrConnectionDraining }

// peerConnectionError is a connection error the peer caused; GOAWAY carries
// its code.
type peerConnectionError struct {
	code xhttp2.ErrCode
	err  error
}

func (e *peerConnectionError) Error() string { return e.err.Error() }
func (e *peerConnectionError) Unwrap() error { return e.err }

func peerError(code xhttp2.ErrCode, message string) error {
	return &peerConnectionError{code: code, err: errors.New(message)}
}

// goAwayCode reports whether err is a connection error the peer caused, and
// the code to report it with.
func goAwayCode(err error) (xhttp2.ErrCode, bool) {
	if peerErr, ok := errors.AsType[*peerConnectionError](err); ok {
		return peerErr.code, true
	}
	if errors.Is(err, errTooManyControlFrames) {
		return xhttp2.ErrCodeEnhanceYourCalm, true
	}
	if errors.Is(err, xhttp2.ErrFrameTooLarge) {
		return xhttp2.ErrCodeFrameSize, true
	}
	if connectionError, ok := errors.AsType[xhttp2.ConnectionError](err); ok {
		return xhttp2.ErrCode(connectionError), true
	}
	if streamError, ok := errors.AsType[xhttp2.StreamError](err); ok {
		return streamError.Code, true
	}
	return 0, false
}

var (
	clientResultChannelPool sync.Pool
	clientStreamPool        sync.Pool
)

func acquireClientResultChannel() chan clientResult {
	if value := clientResultChannelPool.Get(); value != nil {
		return value.(chan clientResult) //nolint:forcetypeassert
	}
	return make(chan clientResult, 1)
}

func releaseClientResultChannel(resultChannel chan clientResult) {
	clientResultChannelPool.Put(resultChannel)
}

func acquireClientStream() *clientStream {
	if value := clientStreamPool.Get(); value != nil {
		return value.(*clientStream) //nolint:forcetypeassert
	}
	return &clientStream{}
}

func releaseClientStream(stream *clientStream) {
	*stream = clientStream{}
	clientStreamPool.Put(stream)
}

type clientResult struct {
	streamConn fasthttp.StreamConn
	retry      protocol.Retry
	err        error
}

// failureKind records where a stream failure originated. It determines
// whether to probe the connection and whether HostClient may retry.
type failureKind uint8

const (
	// failureLocal is the caller's: a cancellation, a closed body or
	// StreamConn, a request that can't be prepared or encoded.
	failureLocal failureKind = iota
	// A caller deadline can warrant a probe but leaves no time to retry.
	failureRequestDeadline
	// failureWriteTimeout is a write deadline passed waiting for the write
	// slot, the peer's window or an interruptible request body.
	failureWriteTimeout
	// failureReadTimeout is a read deadline passed before the response, or
	// the rest of it, arrived.
	failureReadTimeout
	// failurePeer is a reset, or a response the client rejects.
	failurePeer
	// failureConnection is a failed, draining or closed connection.
	failureConnection
	// failureUnprocessed is a refusal before committing the request or
	// the peer's assurance that it didn't process it (RFC 9113, Section 8.7).
	failureUnprocessed
)

// clientPushState follows an accepted promise until its response is
// ready for PushHandler.Handle. A failed push never reaches pushComplete.
type clientPushState uint8

const (
	pushNone clientPushState = iota
	// Reserved (remote) until the first HEADERS, even an informational
	// response (RFC 9113, Section 5.1).
	pushReserved
	pushResponding
	pushComplete
)

type clientStream struct {
	streamFlowState

	// id is assigned in writeRequestHeaders under the connection write slot,
	// which makes wire order of request HEADERS equal ID order.
	id   uint32
	conn *clientConn
	req  *fasthttp.Request
	resp *fasthttp.Response

	result     chan clientResult
	resultSent bool
	timer      *time.Timer
	readTimer  *time.Timer
	// closeTimer resets a closed OpenStream stream the peer doesn't end.
	closeTimer *time.Timer

	requestStarted         bool
	localClosed            bool
	remoteClosed           bool
	responseHeader         bool
	informationalResponses uint8
	bodyDone               bool
	isOpenStream           bool
	// uploadPending lasts through the sender's Close, past localClosed.
	// bodyClosesDuringRead is fasthttp's word on the request body stream:
	// its Close may run under a Read, and ends it. Only a Read of such a
	// stream sets readingBody. Taking it over leaves bodyCloseDone for the
	// sender to join before giving req back.
	uploadPending        bool
	bodyClosesDuringRead bool
	readingBody          bool
	bodyCloseDone        chan struct{}
	callerWriteDeadline  bool
	// callerClosed marks an OpenStream stream its caller closed: data the
	// peer still sends resets it.
	callerClosed bool
	isStreaming  bool
	// Snapshots: with a streaming response body Do can return after the
	// upload and response headers, when the caller owns req again.
	isHead        bool
	isConnect     bool
	hasBodyStream bool
	parentRequest *fasthttp.Request

	statusCode            int
	expectedResponseBytes int64
	responseBytes         int64
	maxResponseBodySize   int
	responseBody          *responseBody
	discardResponseBody   bool
	err                   error
	pushState             clientPushState
	promisedRequest       *fasthttp.Request
	lifecycleReleased     bool
	callerDone            bool
	poolable              bool
}

// retryClass keeps a stream's first failure under the caller's policy.
// A response, even an informational one, contradicts a later refusal.
func (s *clientStream) retryClass(kind failureKind, cause error) protocol.Retry {
	if kind == failureLocal || kind == failureRequestDeadline || s.hasBodyStream || s.isOpenStream ||
		errors.Is(cause, fasthttp.ErrBodyTooLarge) {
		return protocol.NoRetry
	}
	if kind == failureUnprocessed && !s.responseHeader && s.informationalResponses == 0 {
		return protocol.RetryUnprocessed
	}
	return protocol.RetryByPolicy
}

type clientConn struct {
	connFlowState
	headerEncoder

	pool          *clientPool
	hc            *fasthttp.HostClient
	config        clientConfig
	lease         clientLease
	conn          net.Conn
	framer        *xhttp2.Framer
	frames        *frameReader
	headerDecoder *headerCodec

	// writeSem is a channel, not a Mutex, so a waiter can abandon it at its
	// deadline: the holder may be parked in asyncFrameWriter.enqueue.
	writeSem       chan struct{}
	bufferedWriter flushWriter
	writer         *asyncFrameWriter

	mu                sync.Mutex
	streams           map[uint32]*clientStream
	nextStreamID      uint32
	activeStreams     uint32
	activePushStreams uint32
	// pushCallbacks counts PushHandler.Handle calls that haven't returned.
	// Each holds a response as a push stream does, so they count with those
	// toward the limit on pushes.
	pushCallbacks uint32

	peerExtendedConnect bool
	// peerNoRFC7540Priorities is the server's SETTINGS_NO_RFC7540_PRIORITIES,
	// which its first SETTINGS frame settles.
	peerNoRFC7540Priorities uint32
	goAway                  bool
	goAwayLastStreamID      uint32
	expired                 bool // takes no new streams; closes once idle
	// drainOnRetire has the retirement send GOAWAY(NO_ERROR) first: the
	// connection expired by Connection: close intent or MaxConnDuration.
	drainOnRetire bool
	// idleSeq orders idle connections for ConnPoolStrategy: the pool counter's
	// value when the last stream ended, 0 while streams are active.
	idleSeq              uint64
	closed               bool
	err                  error
	notify               chan struct{}
	waiters              int
	created              time.Time
	idleTimer            *time.Timer
	lastPromisedStreamID uint32

	// ReadIdleTimeout health check. Times are offsets from created.
	healthTimer     *time.Timer
	lastFrameAt     atomic.Int64
	pingSentAt      time.Duration
	pingOutstanding bool

	// A probe takes the connection out of service until the peer
	// acknowledges this particular PING.
	probing *clientProbe
	// Requests with lower IDs have seen a frame on the connection
	// since committing their HEADERS.
	readBeforeStreamID uint32
	// gRPC limits PINGs between response frames. After the peer
	// answers a probe, wait for HEADERS or DATA before sending another.
	probeBlocked bool

	// settingsAcked is set once the peer acknowledged this client's SETTINGS;
	// only then does a smaller HPACK table apply (RFC 9113, Section 6.5.3).
	settingsAcked bool

	// The read loop queues frames and credit under mu without waiting
	// for the write slot. Either sendControl or an opening request can
	// take the control queue. Only sendControl grants credit.
	creditConn    int64
	creditStreams map[uint32]int64
	controls      []controlFrame
	// Only the write slot's holder changes controlsInFlight, under mu
	// so queueControlLocked can count the batch until its flush ends.
	controlsInFlight int
	controlBuf       []controlFrame // the write slot's spare queue
	controlOverflow  bool
	// maxControls and closeGrace replace maxQueuedControlFrames and
	// openStreamCloseGrace when nonzero.
	maxControls  int
	closeGrace   time.Duration
	senderSignal chan struct{}
	// goAwayOnExit is the GOAWAY sendControl writes when done closes.
	goAwayOnExit *goAwayFrame
	// done is closed once the connection fails or retires; senderDone once
	// sendControl returned.
	done       chan struct{}
	senderDone chan struct{}
}

type goAwayFrame struct {
	lastStreamID uint32
	code         xhttp2.ErrCode
}

// A new connection can carry this many requests before its first SETTINGS.
const provisionalStreams = 100

func newClientConn(pool *clientPool, lease clientLease) (*clientConn, error) {
	if err := validateTLSConnection(lease.Conn()); err != nil {
		return nil, err
	}
	conn := &clientConn{
		pool:          pool,
		hc:            pool.hc,
		config:        pool.config,
		lease:         lease,
		conn:          lease.Conn(),
		streams:       make(map[uint32]*clientStream),
		nextStreamID:  1,
		connFlowState: newConnFlowState(int64(pool.config.connectionWindowSize)),
		notify:        make(chan struct{}),
		writeSem:      make(chan struct{}, 1),
		senderSignal:  make(chan struct{}, 1),
		done:          make(chan struct{}),
		senderDone:    make(chan struct{}),
		created:       time.Now(),
		idleSeq:       pool.idleSeq.Add(1),
	}
	// x/net's pre-SETTINGS assumption for new client connections.
	conn.peerMaxConcurrentStreams = provisionalStreams
	writeBufferSize := pool.hc.WriteBufferSize
	if writeBufferSize <= 0 {
		writeBufferSize = defaultWriteBufferSize
	}
	conn.writer = newAsyncFrameWriter(
		conn.conn,
		writeBufferSize,
		defaultWriteQueueBatches,
		conn.config.writeByteTimeout,
	)
	conn.bufferedWriter = conn.writer
	readBufferSize := pool.hc.ReadBufferSize
	if readBufferSize <= 0 {
		readBufferSize = defaultReadBufferSize
	}
	reader := bufio.NewReaderSize(conn.conn, readBufferSize)
	conn.framer = xhttp2.NewFramer(conn.bufferedWriter, reader)
	conn.frames = newFrameReader(conn.framer, reader)
	conn.framer.SetReuseFrames()
	// A smaller table applies once the peer acknowledges SETTINGS.
	conn.headerDecoder = newHeaderCodec(
		max(pool.config.maxDecoderTableSize, defaultHeaderTableSize),
		pool.config.maxHeaderListSize,
	)
	conn.framer.SetMaxReadFrameSize(pool.config.maxReadFrameSize)
	conn.initHeaderEncoder(pool.config.maxEncoderTableSize)
	if err := conn.writePrefaceAndSettings(); err != nil {
		return nil, err
	}
	return conn, nil
}

func (c *clientConn) writePrefaceAndSettings() (err error) {
	// Without a deadline or a cut the wait for the slot can't fail.
	_ = c.lockWrite(time.Time{}, nil)
	defer func() { err = c.unlockWrite(err) }()
	if _, err := io.WriteString(c.bufferedWriter, clientPreface); err != nil {
		return err
	}
	enablePush := uint32(0)
	if c.config.pushHandler != nil {
		enablePush = 1
	}
	settings := []xhttp2.Setting{
		{ID: xhttp2.SettingEnablePush, Val: enablePush},
		{ID: xhttp2.SettingMaxConcurrentStreams, Val: c.config.maxConcurrentStreams},
		{ID: xhttp2.SettingInitialWindowSize, Val: uint32(c.config.streamWindowSize)}, // #nosec G115
		{ID: xhttp2.SettingMaxFrameSize, Val: c.config.maxReadFrameSize},
		{ID: xhttp2.SettingMaxHeaderListSize, Val: c.config.maxHeaderListSize},
		{ID: xhttp2.SettingHeaderTableSize, Val: c.config.maxDecoderTableSize},
		{ID: xhttp2.SettingNoRFC7540Priorities, Val: 1},
	}
	if c.config.enableExtendedConnect {
		settings = append(settings, xhttp2.Setting{ID: xhttp2.SettingEnableConnectProtocol, Val: 1})
	}
	if err := c.framer.WriteSettings(settings...); err != nil {
		return err
	}
	increment := uint32(c.config.connectionWindowSize - defaultInitialWindowSize) // #nosec G115
	if increment != 0 {
		if err := c.framer.WriteWindowUpdate(0, increment); err != nil {
			return err
		}
	}
	return c.bufferedWriter.Flush()
}

func (c *clientConn) reserveStream(
	req *fasthttp.Request,
	resp *fasthttp.Response,
	isOpenStream bool,
	deadline time.Time,
	now time.Time,
	waiter *poolWaiter,
) *clientStream {
	c.mu.Lock()
	defer c.mu.Unlock()
	// The pool scan may have begun in time and waited here for a
	// connection that only has room after the wait expired.
	if waiter.expired() {
		return nil
	}
	if _, ok := c.reservableLocked(now); !ok {
		return nil
	}
	if c.idleTimer != nil {
		c.idleTimer.Stop()
	}
	stream := acquireClientStream()
	isHead := req.Header.IsHead()
	discardResponseBody := resp.SkipBody || isHead
	isStreaming := isOpenStream || resp.StreamBody && !discardResponseBody
	*stream = clientStream{
		conn:                  c,
		req:                   req,
		resp:                  resp,
		result:                acquireClientResultChannel(),
		isOpenStream:          isOpenStream,
		isHead:                isHead,
		isConnect:             req.Header.IsConnect(),
		hasBodyStream:         req.IsBodyStream(),
		isStreaming:           isStreaming,
		streamFlowState:       streamFlowState{recv: recvWindow{window: int64(c.config.streamWindowSize)}},
		expectedResponseBytes: -1,
		maxResponseBodySize:   c.responseBodyLimit(isStreaming),
		discardResponseBody:   discardResponseBody,
		poolable:              !isOpenStream,
	}
	c.activeStreams++
	c.idleSeq = 0
	// Connection: close retires the connection as HTTP/1 closes it after the
	// response: no further reservations; it closes once its streams end.
	if req.ConnectionClose() {
		c.expired = true
		c.drainOnRetire = true
	}
	// waitResult's pooled timer already covers buffered exchanges; only phases
	// that outlive it need a standing timer.
	if !deadline.IsZero() && (stream.isStreaming || stream.hasBodyStream) {
		// No ID yet, so the timer holds the pointer; maybeFinalizeStreamLocked
		// keeps a late callback off a pooled stream.
		stream.timer = time.AfterFunc(time.Until(deadline), func() {
			c.expireRequestDeadline(stream)
		})
	}
	return stream
}

// reservableLocked reports whether a stream may be reserved on c, and c's
// idle sequence; an over-age or exhausted connection is marked expired, so
// that it frees its MaxConns slot once idle. c.mu must be held.
func (c *clientConn) reservableLocked(now time.Time) (idleSeq uint64, ok bool) {
	if c.closed || c.goAway || c.probing != nil {
		return 0, false
	}
	if c.expired || c.nextStreamID > math.MaxInt32 {
		c.expired = true
		return 0, false
	}
	if c.hc.MaxConnDuration > 0 && now.Sub(c.created) >= c.hc.MaxConnDuration {
		c.expired = true
		c.drainOnRetire = true
		return 0, false
	}
	// Pushes are peer-initiated; neither limit applies to them here.
	streamLimit := min(c.config.maxConcurrentStreams, c.peerMaxConcurrentStreams)
	if c.activeStreams-c.activePushStreams >= streamLimit {
		return 0, false
	}
	return c.idleSeq, true
}

func (c *clientConn) reservable(now time.Time) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reservableLocked(now)
}

// responseBodyLimit is HostClient.MaxResponseBodySize for a buffered
// response; a streamed one is unbounded, as over HTTP/1.
func (c *clientConn) responseBodyLimit(streaming bool) int {
	if streaming {
		return 0
	}
	return c.hc.MaxResponseBodySize
}

func (c *clientConn) roundTrip(
	attempt clientAttempt,
	stream *clientStream,
) (protocol.Retry, error) {
	deadline := attempt.Deadline
	// Read before the stream is registered: processResponseHeaders clears it
	// for a bodyless status.
	streaming := stream.isStreaming
	var writeDeadline time.Time
	writeDeadline, stream.callerWriteDeadline = phaseDeadline(deadline, attempt.WriteTimeout)
	if err := c.sendRequest(stream, writeDeadline); err != nil || stream.uploadPending {
		c.finishRequestSend(stream, err, writeDeadline)
	}
	readDeadline, callerReadDeadline := phaseDeadline(deadline, attempt.ReadTimeout)
	timeoutKind := failureReadTimeout
	if callerReadDeadline {
		timeoutKind = failureRequestDeadline
	}
	if attempt.ReadTimeout > 0 && streaming {
		c.armResponseReadTimeout(stream, readDeadline, timeoutKind)
	}
	result := c.waitResult(stream, readDeadline, timeoutKind)
	return result.retry, result.err
}

// sendRequest settles the request as Request.Write does, keeps a copy for
// push handling, and sends it. It runs on the caller's goroutine.
func (c *clientConn) sendRequest(
	stream *clientStream,
	deadline time.Time,
) error {
	body, defaultContentType, err := requestHooks.Prepare(stream.req)
	if err != nil {
		return err
	}
	wire := wireOnlyFields{contentType: defaultContentType}
	wire.authorization, _ = requestHooks.Authorization(stream.req, nil)
	// Before the write, as HTTP/1 does: RetryIfErrUpstream names the peer
	// for a failure that precedes the response.
	stream.resp.ParseNetConn(c.conn)
	if c.config.pushHandler != nil {
		c.attachParentRequest(stream)
	}
	var reader io.Reader
	if stream.hasBodyStream {
		// Bounded to the declared length with Request.Write's rules; the
		// stream itself is closed by finishRequestSend or its interrupter.
		reader = requestHooks.BodyReader(stream.req)
		stream.bodyClosesDuringRead = requestHooks.BodyClosesDuringRead(stream.req)
	}
	return c.writeRequest(stream, body, wire, reader, false, deadline)
}

// A phase timeout can be retried. The caller's own deadline and local
// errors, including a failure to prepare the request, end the call.
func (s *clientStream) sendFailureKind(err error, deadline time.Time) failureKind {
	if s.isOpenStream || !errors.Is(err, fasthttp.ErrTimeout) {
		return failureLocal
	}
	if !s.callerWriteDeadline {
		return failureWriteTimeout
	}
	// A body reader can return ErrTimeout on its own.
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return failureRequestDeadline
	}
	return failureLocal
}

// finishRequestSend settles a send error before closing the producer. A
// complete response stops an unfinished upload, but a body sent in full
// still has to close successfully before its response can be handed out.
func (c *clientConn) finishRequestSend(stream *clientStream, sendErr error, deadline time.Time) {
	if sendErr != nil {
		c.mu.Lock()
		if stream.remoteClosed && stream.err == nil {
			c.abandonRequestBodyAndUnlock(stream)
		} else {
			c.cancelStreamAndUnlock(stream, xhttp2.ErrCodeCancel, sendErr, stream.sendFailureKind(sendErr, deadline))
		}
	}
	if !stream.uploadPending {
		return
	}
	var closeErr error
	if stream.bodyCloseDone != nil {
		<-stream.bodyCloseDone
	} else if stream.hasBodyStream {
		closeErr = stream.req.CloseBodyStream()
	}
	c.mu.Lock()
	stream.uploadPending = false
	if closeErr != nil && sendErr == nil && stream.err == nil {
		c.cancelStreamAndUnlock(stream, xhttp2.ErrCodeCancel, closeErr, failureLocal)
		return
	}
	c.maybeSendResponseLocked(stream)
	c.mu.Unlock()
}

// attachParentRequest copies the request for PUSH_PROMISE handling, which
// runs on the read loop after the caller may have released it.
func (c *clientConn) attachParentRequest(stream *clientStream) {
	parent := fasthttp.AcquireRequest()
	stream.req.Header.CopyTo(&parent.Header)
	parent.SetRequestURIBytes(stream.req.URI().FullURI())
	c.mu.Lock()
	if stream.lifecycleReleased {
		c.mu.Unlock()
		fasthttp.ReleaseRequest(parent)
		return
	}
	stream.parentRequest = parent
	c.mu.Unlock()
}

func (c *clientConn) expireRequestDeadline(stream *clientStream) {
	c.mu.Lock()
	ignore := stream.lifecycleReleased || stream.err != nil ||
		stream.isOpenStream && stream.responseHeader
	if ignore {
		c.mu.Unlock()
		return
	}
	c.cancelStreamAndUnlock(stream, xhttp2.ErrCodeCancel, fasthttp.ErrTimeout, failureRequestDeadline)
}

// armResponseReadTimeout bounds a streaming response by deadline; kind says
// whose deadline it is.
func (c *clientConn) armResponseReadTimeout(stream *clientStream, deadline time.Time, kind failureKind) {
	streamID := stream.id
	c.mu.Lock()
	if c.streams[streamID] == stream {
		stream.readTimer = time.AfterFunc(time.Until(deadline), func() {
			c.resetStream(streamID, xhttp2.ErrCodeCancel, fasthttp.ErrTimeout, kind)
		})
	}
	c.mu.Unlock()
}

func (c *clientConn) openStream(
	attempt clientAttempt,
	stream *clientStream,
) clientResult {
	deadline := attempt.Deadline
	writeDeadline, _ := phaseDeadline(deadline, attempt.WriteTimeout)
	if len(stream.req.Header.ConnectProtocol()) == 0 || !stream.isConnect {
		c.cancelStream(stream, errors.New("http2: OpenStream requires an extended CONNECT request"), failureLocal)
		return c.waitResult(stream, deadline, failureLocal)
	}
	// Settled as Request.Write settles a request, which is where the Host of
	// the URI and the Authorization of its credentials come from. The
	// Content-Length: 0 that comes with it stays off the wire: a tunnel has
	// no content.
	var body []byte
	err := errOpenStreamWithBody
	if !stream.hasBodyStream {
		if body, _, err = requestHooks.Prepare(stream.req); err == nil && len(body) != 0 {
			err = errOpenStreamWithBody
		}
	}
	if err != nil {
		c.cancelStream(stream, err, failureLocal)
		return c.waitResult(stream, deadline, failureLocal)
	}
	wire := wireOnlyFields{tunnel: true}
	wire.authorization, _ = requestHooks.Authorization(stream.req, nil)
	if err := c.writeRequest(stream, nil, wire, nil, true, writeDeadline); err != nil {
		c.cancelStream(stream, err, failureLocal)
	}
	readDeadline, _ := phaseDeadline(deadline, attempt.ReadTimeout)
	return c.waitResult(stream, readDeadline, failureLocal)
}

// waitResult waits for stream's result until deadline; timeoutKind is the
// failure a passed deadline is: the caller's, or ReadTimeout's.
func (c *clientConn) waitResult(stream *clientStream, deadline time.Time, timeoutKind failureKind) clientResult {
	resultChannel := stream.result
	if deadline.IsZero() {
		return c.takeResult(stream, resultChannel, <-resultChannel)
	}
	timer := fasthttp.AcquireTimer(time.Until(deadline))
	defer fasthttp.ReleaseTimer(timer)
	select {
	case result := <-resultChannel:
		return c.takeResult(stream, resultChannel, result)
	case <-timer.C:
		c.mu.Lock()
		if stream.resultSent {
			// The result won the race; it stands.
			c.mu.Unlock()
		} else {
			c.cancelStreamAndUnlock(stream, xhttp2.ErrCodeCancel, fasthttp.ErrTimeout, timeoutKind)
		}
		return c.takeResult(stream, resultChannel, <-resultChannel)
	}
}

// takeResult ends the wait that received result: the channel returns to its
// pool, and the caller is done with a stream that isn't a StreamConn's.
func (c *clientConn) takeResult(stream *clientStream, resultChannel chan clientResult, result clientResult) clientResult {
	releaseClientResultChannel(resultChannel)
	if !stream.isOpenStream {
		if result.err != nil && stream.responseBody != nil {
			_ = stream.responseBody.Close()
		}
		c.finishClientStreamUse(stream)
	}
	return result
}

func (c *clientConn) resetStream(streamID uint32, code xhttp2.ErrCode, cause error, kind failureKind) {
	c.mu.Lock()
	stream := c.streams[streamID]
	if stream == nil {
		c.mu.Unlock()
		return
	}
	// Under the lookup's lock: once it is released the stream may be
	// finalized and pooled.
	c.cancelStreamAndUnlock(stream, code, cause, kind)
}

// cancelStream fails stream, emitting RST_STREAM only while the stream is
// open on the wire. A stream whose HEADERS weren't committed just abandons
// its ID, which RFC 9113, Section 5.1.1 permits.
func (c *clientConn) cancelStream(stream *clientStream, cause error, kind failureKind) {
	c.mu.Lock()
	c.cancelStreamAndUnlock(stream, xhttp2.ErrCodeCancel, cause, kind)
}

func (c *clientConn) cancelStreamAndUnlock(stream *clientStream, code xhttp2.ErrCode, cause error, kind failureKind) {
	streamID := stream.id
	sendReset := c.resetAllowedLocked(stream)
	if sendReset {
		// Queued, never written here: the read loop is among the callers.
		c.queueControlLocked(controlFrame{kind: controlReset, streamID: streamID, code: code})
		if kind == failureReadTimeout || kind == failureRequestDeadline {
			// Mark c before publishing the result. The next request can
			// start as soon as the caller receives it.
			c.probeAfterTimeoutLocked(stream)
		}
	}
	c.failStreamLocked(stream, cause, kind)
	c.mu.Unlock()
}

// resetAllowedLocked reports whether RST_STREAM may follow the committed
// HEADERS: every path that closes a stream on the wire closes both halves.
func (c *clientConn) resetAllowedLocked(stream *clientStream) bool {
	return stream.requestStarted && !c.closed && (!stream.localClosed || !stream.remoteClosed)
}

// closeOpenStream records that the caller closed an OpenStream stream.
func (c *clientConn) closeOpenStream(stream *clientStream) {
	c.mu.Lock()
	stream.callerClosed = true
	c.mu.Unlock()
}

// armCloseGrace bounds how long a fully closed OpenStream stream, its
// END_STREAM sent, waits for the peer to end its side: a silent peer must
// not pin the stream slot. The timer resolves the stream by ID.
func (c *clientConn) armCloseGrace(stream *clientStream) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stream.lifecycleReleased || stream.err != nil || !stream.localClosed ||
		stream.remoteClosed || stream.closeTimer != nil {
		return
	}
	streamID := stream.id
	grace := openStreamCloseGrace
	if c.closeGrace != 0 {
		grace = c.closeGrace
	}
	stream.closeTimer = time.AfterFunc(grace, func() {
		c.resetStream(streamID, xhttp2.ErrCodeCancel, net.ErrClosed, failureLocal)
	})
}

// failStreamLocked fails stream with cause, a failure of kind.
func (c *clientConn) failStreamLocked(stream *clientStream, cause error, kind failureKind) {
	// A reset after a complete response can stop the upload, not revoke
	// the response (RFC 9113, Section 8.1). Its sender still settles Close.
	if stream.uploadPending && stream.remoteClosed && stream.err == nil {
		stream.localClosed = true
		c.maybeFinalizeStreamLocked(stream)
		return
	}
	// A connection's errors are reported as HTTP/1 reports them: an EOF is
	// the connection closed before the response or the body cut short, and a
	// request reports a transport timeout as ErrTimeout; a StreamConn reports
	// the transport's error. A local or peer error keeps its identity.
	if kind == failureConnection {
		switch {
		case errors.Is(cause, io.EOF) && stream.responseHeader:
			cause = errBodyTruncated
		case errors.Is(cause, io.EOF):
			cause = fasthttp.ErrConnectionClosed
		case !stream.isOpenStream && isTimeout(cause):
			cause = fasthttp.ErrTimeout
		}
	}
	if stream.responseBody != nil {
		stream.responseBody.fail(cause)
	}
	// A stream keeps its first terminal cause.
	if stream.err == nil {
		stream.err = cause
	}
	stream.localClosed = true
	stream.remoteClosed = true
	stream.bodyDone = true
	c.interruptRequestBodyLocked(stream)
	if stream.pushState == pushNone {
		c.sendResultLocked(stream, clientResult{retry: stream.retryClass(kind, cause), err: cause})
	}
	c.maybeFinalizeStreamLocked(stream)
}

// interruptRequestBodyLocked ends a Read of the request's body stream once
// the exchange is over: the upload has nobody left to send to, and the Read
// may be waiting for a producer that is in no hurry. It closes the stream
// from a goroutine of its own, which a net.Conn and an io.PipeReader allow
// during a Read. Any other reader is left to return by itself, as on HTTP/1.
func (c *clientConn) interruptRequestBodyLocked(stream *clientStream) {
	if !stream.readingBody {
		return
	}
	stream.readingBody = false
	done := make(chan struct{})
	stream.bodyCloseDone = done
	req := stream.req
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		_ = req.CloseBodyStream()
	}()
}

func (c *clientConn) sendResultLocked(stream *clientStream, result clientResult) {
	if stream.resultSent {
		return
	}
	stream.resultSent = true
	stream.result <- result
}

func (c *clientConn) maybeFinalizeStreamLocked(stream *clientStream) {
	// lifecycleReleased makes finalization idempotent: a stream that never
	// received an ID has no map entry to guard it, and a registered stream
	// may reach this point from both its writer and a concurrent cancel.
	if stream.lifecycleReleased {
		return
	}
	if stream.id != 0 && c.streams[stream.id] != stream {
		return
	}
	if !stream.localClosed || !stream.remoteClosed {
		return
	}
	if stream.isStreaming && !stream.bodyDone {
		return
	}
	delete(c.streams, stream.id)
	if stream.timer != nil {
		// Stop reports false once the callback has begun; it may be waiting
		// for c.mu. It relies on lifecycleReleased, so the object must keep
		// its state instead of being zeroed by the pool.
		if !stream.timer.Stop() {
			stream.poolable = false
		}
		stream.timer = nil
	}
	if stream.readTimer != nil {
		stream.readTimer.Stop()
		stream.readTimer = nil
	}
	if stream.closeTimer != nil {
		stream.closeTimer.Stop()
		stream.closeTimer = nil
	}
	if stream.parentRequest != nil {
		fasthttp.ReleaseRequest(stream.parentRequest)
		stream.parentRequest = nil
	}
	c.activeStreams--
	if stream.pushState != pushNone {
		c.activePushStreams--
		request := stream.promisedRequest
		response := stream.resp
		if stream.pushState == pushComplete {
			handler := c.config.pushHandler
			c.pushCallbacks++
			go func() {
				handler.Handle(request, response)
				fasthttp.ReleaseRequest(request)
				fasthttp.ReleaseResponse(response)
				c.mu.Lock()
				c.pushCallbacks--
				c.mu.Unlock()
			}()
		} else {
			fasthttp.ReleaseRequest(request)
			fasthttp.ReleaseResponse(response)
		}
		stream.promisedRequest = nil
		stream.req = nil
		stream.resp = nil
	}
	stream.lifecycleReleased = true
	if stream.callerDone && stream.poolable {
		releaseClientStream(stream)
	}
	c.signalLocked()
	// A closed connection is being torn down: no idle timer may retain it.
	if c.activeStreams == 0 && !c.closed {
		c.idleSeq = c.pool.idleSeq.Add(1)
		// A retired connection closes now, freeing its MaxConns slot; an
		// over-age one retires here, as HTTP/1 closes it after its response.
		if !c.expired && c.hc.MaxConnDuration > 0 && time.Since(c.created) >= c.hc.MaxConnDuration {
			c.expired = true
			c.drainOnRetire = true
		}
		if c.goAway || c.expired {
			go c.retireIdle(true)
			return
		}
		idleTimeout := c.hc.MaxIdleConnDuration
		if idleTimeout <= 0 {
			idleTimeout = fasthttp.DefaultMaxIdleConnDuration
		}
		// Re-armed, not replaced: one-at-a-time requests idle after every one.
		if c.idleTimer == nil {
			c.idleTimer = time.AfterFunc(idleTimeout, c.closeIfIdle)
		} else {
			c.idleTimer.Reset(idleTimeout)
		}
	}
	c.pool.streamFreed()
}

func (c *clientConn) finishClientStreamUse(stream *clientStream) {
	c.mu.Lock()
	stream.callerDone = true
	if stream.lifecycleReleased && stream.poolable {
		releaseClientStream(stream)
	}
	c.mu.Unlock()
}

func (c *clientConn) signalLocked() {
	if c.waiters == 0 {
		return
	}
	close(c.notify)
	c.notify = make(chan struct{})
}

// fail closes c with cause. Lock order: pool.mu, then c.mu; the socket is
// closed with neither held, since a TLS close writes.
func (c *clientConn) fail(cause error) {
	c.failIfProbing(cause, nil)
}

// A probe timer can race its ACK, or even a later probe. With a non-nil
// probe, only the connection still waiting for that ACK may be closed.
func (c *clientConn) failIfProbing(cause error, probe *clientProbe) {
	c.pool.mu.Lock()
	c.mu.Lock()
	if c.closed || probe != nil && c.probing != probe {
		c.mu.Unlock()
		c.pool.mu.Unlock()
		return
	}
	sendGoAway := false
	if code, ok := goAwayCode(cause); ok {
		// Written by sendControl on its way out, never by the read loop.
		c.goAwayOnExit = &goAwayFrame{lastStreamID: c.lastPromisedStreamID, code: code}
		sendGoAway = true
	}
	c.closeLocked()
	c.err = cause
	for _, stream := range c.streams {
		c.failStreamLocked(stream, cause, failureConnection)
	}
	c.signalLocked()
	c.mu.Unlock()
	c.pool.retireLocked(c)
	c.pool.mu.Unlock()
	if sendGoAway {
		c.awaitSender(2 * gracefulWriterDrainTimeout)
	}
	// Must not take the write slot: the producer to unblock is holding it.
	// abort synchronizes through the writer's own sendMu.
	c.writer.abort(cause)
	_ = c.lease.Close()
	c.pool.retired()
}

// awaitSender waits, bounded, for sendControl to return: it may be writing
// the GOAWAY. The abort that follows unblocks it in any case.
func (c *clientConn) awaitSender(bound time.Duration) {
	timer := fasthttp.AcquireTimer(bound)
	defer fasthttp.ReleaseTimer(timer)
	select {
	case <-c.senderDone:
	case <-timer.C:
	}
}

// closeLocked marks c closed and stops its timers; c.mu must be held.
func (c *clientConn) closeLocked() {
	c.closed = true
	close(c.done)
	if c.idleTimer != nil {
		c.idleTimer.Stop()
	}
	if c.healthTimer != nil {
		c.healthTimer.Stop()
	}
	if c.probing != nil {
		c.probing.timer.Stop()
		c.probing = nil
	}
}

// writeGoAway reports a connection error to the peer (RFC 9113, Section 5.4.1).
// It is best effort and bounded like a graceful drain; sendControl writes it on
// its way out.
func (c *clientConn) writeGoAway(lastStreamID uint32, code xhttp2.ErrCode) {
	if err := c.acquireWrite(time.Now().Add(gracefulWriterDrainTimeout), nil); err != nil {
		return
	}
	defer c.releaseWrite()
	c.writer.setDeadline(time.Now().Add(gracefulWriterDrainTimeout))
	err := c.framer.WriteGoAway(lastStreamID, code, nil)
	c.writer.setDeadline(time.Time{})
	if err == nil {
		_ = c.writer.closeAndWait(gracefulWriterDrainTimeout)
	}
}

// isIdle reports whether c is open, neither retiring nor draining, with no
// stream in flight.
func (c *clientConn) isIdle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && !c.expired && !c.goAway && c.probing == nil && c.activeStreams == 0
}

// retiredIdle reports whether c is expired or draining with no stream left.
func (c *clientConn) retiredIdle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.expired || c.goAway) && c.activeStreams == 0 && !c.closed
}

// closeIfIdle closes c if no stream is active, without telling the peer: the
// idle timer, CloseIdleConnections and a peer GOAWAY retire this way.
func (c *clientConn) closeIfIdle() {
	c.retireIdle(false)
}

// retireIdle closes c if no stream is active; with allowDrain, a connection
// marked drainOnRetire sends GOAWAY(NO_ERROR) first.
func (c *clientConn) retireIdle(allowDrain bool) {
	c.pool.mu.Lock()
	retired := c.retireIdleLocked(allowDrain)
	c.pool.mu.Unlock()
	if retired {
		c.finishRetire()
	}
}

// retireIdleLocked takes an idle c out of the pool and reports whether it
// did; finishRetire must follow. With allowDrain and drainOnRetire, the
// GOAWAY sendControl writes on its way out is recorded. pool.mu must be held.
func (c *clientConn) retireIdleLocked(allowDrain bool) bool {
	c.mu.Lock()
	if c.closed || c.activeStreams != 0 {
		c.mu.Unlock()
		return false
	}
	if allowDrain && c.drainOnRetire {
		c.goAwayOnExit = &goAwayFrame{lastStreamID: c.lastPromisedStreamID, code: xhttp2.ErrCodeNo}
	}
	c.closeLocked()
	c.mu.Unlock()
	c.pool.retireLocked(c)
	return true
}

// finishRetire closes a retired connection and frees its slot. A recorded
// GOAWAY gets the bounded wait fail gives it; otherwise an idle connection
// has nothing worth draining and the writer is aborted at once.
func (c *clientConn) finishRetire() {
	c.mu.Lock()
	drain := c.goAwayOnExit != nil
	c.mu.Unlock()
	if drain {
		c.awaitSender(2 * gracefulWriterDrainTimeout)
	}
	c.writer.abort(errClientConnClosed)
	_ = c.lease.Close()
	c.pool.retired()
}

// phaseDeadline bounds a phase by timeout within the request's deadline, and
// reports whether the bound is the caller's deadline rather than the phase's
// timeout.
func phaseDeadline(requestDeadline time.Time, timeout time.Duration) (deadline time.Time, fromCaller bool) {
	if timeout <= 0 {
		return requestDeadline, true
	}
	deadline = time.Now().Add(timeout)
	if !requestDeadline.IsZero() && requestDeadline.Before(deadline) {
		return requestDeadline, true
	}
	return deadline, false
}
