// Request headers, Expect handling, uploads and trailers.
// Only the connection's owner goroutine touches the connection's state.

package http2

import (
	"bytes"
	"errors"
	"net"
	"slices"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

func (c *serverConn) processHeaders(event *incomingFrame) error {
	if existing := c.streams[event.streamID]; existing != nil {
		if existing.resetSent {
			return nil
		}
		// RFC 9113, Section 5.1: reserved (local) until the push response
		// HEADERS go out, half-closed (remote) after.
		if existing.isPush && !existing.responseHeaderSent() {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errFrameOnReservedStream}
		}
		if event.hasPriority && event.streamID == event.dependency {
			return c.resetStream(event.streamID, xhttp2.ErrCodeProtocol, errors.New("http2: stream depends on itself"))
		}
		if event.truncated {
			return c.resetStream(event.streamID, xhttp2.ErrCodeEnhanceYourCalm, errInvalidRequestHeaders)
		}
		return c.processTrailers(existing, event)
	}
	if event.streamID == 0 || event.streamID&1 == 0 {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: invalid client stream id")}
	}
	if event.streamID <= c.lastClientStreamID {
		if resetSent, wasClosed := c.closedClientStreams[event.streamID]; wasClosed {
			if resetSent {
				return nil
			}
			return &serverError{code: xhttp2.ErrCodeStreamClosed, err: errors.New("http2: headers on closed stream")}
		}
		// A request on a lower ID reuses or skips a stream: a connection error
		// (RFC 9113, Section 5.1.1). Trailers name a stream that is closed,
		// implicitly or with its tombstone aged out of the ring.
		if len(event.fields) != 0 && event.fields[0].IsPseudo() {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: reused or skipped client stream id")}
		}
		return c.resetClosedStream(event.streamID)
	}
	c.lastClientStreamID = event.streamID
	if event.hasPriority && event.streamID == event.dependency {
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeProtocol, true)
	}
	if c.isGoingAway {
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeRefusedStream, false)
	}
	// Pushes are server-initiated; SETTINGS_MAX_CONCURRENT_STREAMS limits
	// only the peer's.
	if c.openStreams >= c.config.maxConcurrentStreams {
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeRefusedStream, false)
	}
	// The stream's own hint applies to it; RFC 9218, Section 7.1 bounds the
	// hints left for idle streams plus the open streams, this one included.
	hint, hasHint := c.priorityUpdates[event.streamID]
	c.prunePriorityUpdates()
	if c.prioritizedStreamsExceed(1) {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errTooManyPrioritizedStreams}
	}

	stream := newServerStream(c, event.streamID)
	stream.priority = priority{urgency: defaultUrgency}
	if hasHint {
		stream.priority = hint
	}
	stream.recv.window = c.initialStreamRecvWindow()
	requestCtx := c.protocolContext.AcquireRequestCtx(c.conn, stream)
	stream.request = requestCtx
	if event.truncated {
		return c.refuseOversizedRequest(stream, event)
	}
	parsed, err := populateRequest(requestCtx, event.fields, c.protocolContext, c.config.enableExtendedConnect)
	if err != nil {
		c.protocolContext.ReleaseRequestCtx(requestCtx, nil)
		stream.request = nil
		stream.cancel(err)
		releaseServerStream(stream)
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeProtocol, true)
	}
	expectedBody := parsed.contentLength
	var requestConfig fasthttp.RequestConfig
	if c.server.HeaderReceived != nil {
		requestConfig = c.server.HeaderReceived(&requestCtx.Request.Header)
	}
	// After HeaderReceived, as for HTTP/1; a Trailer declaration's error,
	// which HTTP/1's header parser stops at, comes first.
	if err := parseRequestURI(requestCtx, c.protocolContext, parsed.scheme); err != nil && parsed.refusal == nil {
		parsed.refusal = err
	}
	isTunnel := stream.isTunnelRequest()
	if isTunnel {
		// A CONNECT has no content (RFC 9110, Section 9.3.6): the DATA that
		// follows it is the tunnel's, and a Content-Length the request came
		// with says nothing about how much of it there will be.
		expectedBody = -1
	}
	stream.expectedBody = expectedBody
	c.applyRequestConfig(stream, &requestConfig, isTunnel)
	if parsed.priority != "" && !hasHint {
		if hint, parseErr := parsePriority(parsed.priority); parseErr == nil {
			stream.priority = hint
		}
	}
	c.streams[event.streamID] = stream
	c.openStreams++
	c.lastProcessedID = event.streamID
	// A tunnel has no request read timeout; applyRequestConfig cleared
	// maxBody likewise.
	if !event.endStream && !isTunnel && stream.readTimeout > 0 {
		c.armRequestReadTimeout(stream)
	}
	// Refused as HTTP/1 refuses them: ErrorHandler answers, the upload is
	// dropped. HTTP/1's parser fails on the declaration before GetOnly
	// applies.
	refusal := parsed.refusal
	switch {
	case refusal != nil:
	case c.server.GetOnly && !requestCtx.Request.Header.IsGet() && !requestCtx.Request.Header.IsHead():
		refusal = fasthttp.ErrGetOnly
	case stream.maxBody > 0 && expectedBody > int64(stream.maxBody):
		refusal = fasthttp.ErrBodyTooLarge
	}
	if refusal != nil {
		c.refuseRequest(stream, refusal)
		if event.endStream {
			return c.finishRequestBody(stream)
		}
		return nil
	}
	switch {
	case expectsContinue(&requestCtx.Request.Header):
		// The Expect job answers first, as HTTP/1 consults the callbacks
		// for every request carrying the expectation; the upload is staged
		// in the body until it does. An outstanding job keeps
		// finishRequestBody from starting the handler.
		c.newRequestBodyStream(stream)
		stream.stagedBuffered = !c.server.StreamRequestBody && !isTunnel
		c.startJob(stream, jobExpect)
		if event.endStream {
			return c.finishRequestBody(stream)
		}
	case event.endStream:
		// A declared length means body framing: the stream is empty rather
		// than absent, as HTTP/1's ContinueReadBodyStream has it.
		if (c.server.StreamRequestBody || isTunnel) && expectedBody >= 0 {
			c.newRequestBodyStream(stream)
			c.attachRequestBodyStream(stream)
		}
		return c.finishRequestBody(stream)
	case c.server.StreamRequestBody || isTunnel:
		// A tunnel's handler runs at the headers, as HTTP/1 runs a CONNECT's;
		// the body stream is the tunnel's read side.
		c.newRequestBodyStream(stream)
		c.attachRequestBodyStream(stream)
		c.startJob(stream, jobHandler)
	}
	return nil
}

// applyRequestConfig sets a stream's body limit and timeouts: the Server's
// values, a HeaderReceived override where positive, and no body cap for a
// streamed body or a CONNECT tunnel, as HTTP/1 has it. readTimeout bounds
// the request body from the end of the header block, writeTimeout the
// response from the handler's return.
func (c *serverConn) applyRequestConfig(stream *serverStream, config *fasthttp.RequestConfig, isTunnel bool) {
	stream.maxBody = c.server.MaxRequestBodySize
	if stream.maxBody <= 0 {
		stream.maxBody = fasthttp.DefaultMaxRequestBodySize
	}
	stream.readTimeout = c.server.ReadTimeout
	stream.writeTimeout = c.server.WriteTimeout
	if config.MaxRequestBodySize > 0 {
		stream.maxBody = config.MaxRequestBodySize
	}
	if config.ReadTimeout > 0 {
		stream.readTimeout = config.ReadTimeout
	}
	if config.WriteTimeout > 0 {
		stream.writeTimeout = config.WriteTimeout
	}
	stream.declaredOverLimit = stream.expectedBody > int64(stream.maxBody)
	if isTunnel || c.server.StreamRequestBody {
		stream.maxBody = 0
	}
}

// refuseOversizedRequest registers a stream whose header block exceeded
// MaxHeaderListSize and answers it as HTTP/1 answers a header it won't read
// in full: through Server.ErrorHandler with its *fasthttp.ErrSmallBuffer,
// 431 by default. The request holds the pseudo-headers that decoded;
// HeaderReceived doesn't see the partial header, and the upload is dropped.
func (c *serverConn) refuseOversizedRequest(stream *serverStream, event *incomingFrame) error {
	populateTruncatedRequest(stream.request, event.fields)
	c.applyRequestConfig(stream, &fasthttp.RequestConfig{}, false)
	c.streams[event.streamID] = stream
	c.openStreams++
	c.lastProcessedID = event.streamID
	c.refuseRequest(stream, c.protocolContext.HeaderTooLargeError(errRequestHeaderTooLarge))
	if event.endStream {
		return c.finishRequestBody(stream)
	}
	return nil
}

// refuseRequest answers a request its handler never gets through
// Server.ErrorHandler on a worker, as HTTP/1's error response does. DATA is
// credited and dropped from here on.
func (c *serverConn) refuseRequest(stream *serverStream, cause error) {
	c.stopRequestReadTimeout(stream)
	stream.requestBodyDiscarded = true
	stream.jobErr = cause
	c.startJob(stream, jobError)
}

// handlerPending reports whether no job owns the request yet, so that a
// refusal can still answer in the handler's place.
func (s *serverStream) handlerPending() bool {
	return s.jobState == jobStateNone && !s.handlerStarted || s.jobState == jobStateAwaitingBody
}

// newRequestBodyStream creates the stream's body, whose credit reaches the
// event loop through the credit queue by stream ID: the stream may be back in
// the pool when it is applied.
func (c *serverConn) newRequestBodyStream(stream *serverStream) {
	stream.body = newRequestBody(c, stream.id)
	stream.body.header = &stream.request.Request.Header
}

func (c *serverConn) attachRequestBodyStream(stream *serverStream) {
	bodySize := -1
	if stream.expectedBody >= 0 {
		bodySize = int(stream.expectedBody)
	}
	stream.request.Request.SetBodyStream(stream.body, bodySize)
}

// expectStatus answers Expect: 100-continue as the HTTP/1 serve loop does.
func (c *serverConn) expectStatus(requestCtx *fasthttp.RequestCtx) int {
	switch {
	case c.server.ExpectHandler != nil:
		return c.server.ExpectHandler(requestCtx)
	case c.server.ContinueHandler != nil && !c.server.ContinueHandler(&requestCtx.Request.Header):
		return fasthttp.StatusExpectationFailed
	default:
		return fasthttp.StatusContinue
	}
}

func (c *serverConn) runExpectJob(stream *serverStream) {
	statusCode := c.expectStatus(stream.request)
	if statusCode != fasthttp.StatusContinue {
		// The callback's answer is the response. An accepted expectation
		// leaves it to the handler, and its deadline to the handler's return.
		stream.markJobReturned()
	} else if request := stream.request; request.LastTimeoutErrorResponse() == nil && request.Request.IsBodyStream() {
		// A body stream the callback put on the request gives way to the
		// upload it accepted. Its Close is the application's code, and
		// runs here, not where the event loop puts the upload in its place.
		_ = request.Request.CloseBodyStream()
	}
	c.markAbandonedIfTimedOut(stream)
	c.postJobDone(stream, statusCode)
}

func (c *serverConn) runErrorJob(stream *serverStream) {
	c.writeErrorResponse(stream.request, stream.jobErr)
	stream.markJobReturned()
	c.markAbandonedIfTimedOut(stream)
	c.postJobDone(stream, 0)
}

// writeErrorResponse builds the response of a request answered without its
// handler, as HTTP/1's error path does: Server.ErrorHandler, else 431 for an
// oversized header, 408 for a timeout and 400 for anything else.
func (c *serverConn) writeErrorResponse(requestCtx *fasthttp.RequestCtx, err error) {
	_, headerTooLarge := errors.AsType[*fasthttp.ErrSmallBuffer](err)
	switch {
	case c.server.ErrorHandler != nil:
		c.server.ErrorHandler(requestCtx, err)
	case headerTooLarge:
		requestCtx.Error("Too big request header", fasthttp.StatusRequestHeaderFieldsTooLarge)
	case isTimeout(err):
		requestCtx.Error("Request timeout", fasthttp.StatusRequestTimeout)
	default:
		requestCtx.Error("Error when parsing request", fasthttp.StatusBadRequest)
	}
}

func (c *serverConn) postJobDone(stream *serverStream, statusCode int) {
	c.finishStreamWork(stream, &serverCommand{
		kind:       serverCommandJobDone,
		streamID:   stream.id,
		generation: stream.handlerGen,
		statusCode: statusCode,
	})
}

// handleJobDone continues a stream whose Expect or error job returned. The
// job's worker is free; the request keeps its slot, for the job that follows
// and until its context is released. A reset stream only finalizes.
func (c *serverConn) handleJobDone(stream *serverStream, statusCode int) error {
	kind := stream.job
	stream.job = jobNone
	stream.jobState = jobStateFinished
	stream.handlerDone = true
	if stream.isReset() {
		c.maybeFinalizeStream(stream)
		return nil
	}
	if kind == jobError {
		return c.respondWithoutHandler(stream)
	}
	if stream.refusedDuringJob {
		// Refused while the Expect job ran: ErrorHandler answers instead.
		c.startJob(stream, jobError)
		return nil
	}
	if statusCode != fasthttp.StatusContinue {
		stream.request.Response.SetStatusCode(statusCode)
		return c.respondWithoutHandler(stream)
	}
	// No 100 for a request the peer already completed (RFC 9110,
	// Section 10.1.1).
	if !stream.remoteClosed {
		block, err := c.encodeContinueHeaders()
		if err != nil {
			return err
		}
		if err := c.writeHeaderBlock(stream.id, false, block); err != nil {
			return err
		}
	}
	if c.server.StreamRequestBody || stream.isTunnelRequest() {
		// A request complete without body framing gets what processHeaders
		// gives one without the expectation: an empty stream for a declared
		// length, none otherwise; its trailers, if any, apply at once.
		if !stream.remoteClosed || stream.bodyFramed || stream.expectedBody >= 0 {
			c.attachRequestBodyStream(stream)
		} else {
			commit := stream.body.drain(func([]byte) {})
			stream.body = nil
			if commit != nil {
				if err := commit(); err != nil {
					return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
				}
			}
			reportUndeclaredLength(stream)
		}
		c.startJob(stream, jobHandler)
		return nil
	}
	if err := c.drainStagedBody(stream); err != nil {
		return err
	}
	if stream.remoteClosed {
		reportUndeclaredLength(stream)
		c.startJob(stream, jobHandler)
		return nil
	}
	stream.jobState = jobStateAwaitingBody
	return nil
}

// drainStagedBody moves the upload staged during an Expect job, already
// counted toward the buffered budget, into the buffered request and returns
// its flow credit.
func (c *serverConn) drainStagedBody(stream *serverStream) error {
	body := stream.body
	staged := int64(body.staged())
	request := &stream.request.Request
	commit := body.drain(func(chunk []byte) { request.AppendBody(chunk) })
	stream.body = nil
	stream.stagedBuffered = false
	stream.unconsumedFlow -= staged
	if stream.unconsumedFlow < 0 {
		return errors.New("http2: request body flow accounting underflow")
	}
	if err := c.consumeRequestBytes(stream, staged); err != nil {
		return err
	}
	if commit != nil {
		if err := commit(); err != nil {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
		}
	}
	return nil
}

// respondWithoutHandler sends what stream.request holds as the response of a
// request no handler runs for. The rest of the upload is credited and
// dropped; finishResponse resets a request still open.
func (c *serverConn) respondWithoutHandler(stream *serverStream) error {
	stream.handlerStarted = true
	stream.handlerDone = true
	stream.jobState = jobStateFinished
	if err := c.discardRequestBody(stream); err != nil {
		return err
	}
	return c.handleHandlerDone(stream, stream.request)
}

// discardRequestBody switches the stream to dropping its upload: retained
// chunks are freed and their credit returned, later DATA is credited only.
func (c *serverConn) discardRequestBody(stream *serverStream) error {
	stream.requestBodyDiscarded = true
	if stream.body != nil {
		stream.body.dropChunks()
	}
	amount := stream.unconsumedFlow
	stream.unconsumedFlow = 0
	return c.consumeRequestBytes(stream, amount)
}

func expectsContinue(header *fasthttp.RequestHeader) bool {
	return bytes.EqualFold(header.Peek("expect"), strContinue)
}

// rejectNewStream refuses a stream before it is registered. Only a refusal
// the peer's input forced counts toward MaxRapidResetsPerSecond; one for
// capacity or draining doesn't.
func (c *serverConn) rejectNewStream(streamID uint32, code xhttp2.ErrCode, peerInduced bool) error {
	delete(c.priorityUpdates, streamID)
	c.trackClosedClientStream(streamID, true)
	if peerInduced {
		if err := c.recordRapidReset(); err != nil {
			return err
		}
	}
	return c.framer.WriteRSTStream(streamID, code)
}

func (c *serverConn) processTrailers(stream *serverStream, event *incomingFrame) error {
	if stream.remoteClosed {
		return c.resetStream(stream.id, xhttp2.ErrCodeStreamClosed, errors.New("http2: headers on half-closed remote stream"))
	}
	if !event.endStream {
		return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, errors.New("http2: invalid request trailers"))
	}
	for _, field := range event.fields {
		if field.IsPseudo() || isConnectionSpecificHeader(field.Name) {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, errors.New("http2: invalid trailer field"))
		}
	}
	if stream.requestBodyDiscarded {
		// Validated and dropped: a job may own the request.
		var discarded fasthttp.RequestHeader
		if err := applyRequestTrailers(c.protocolContext, &discarded, event.fields); err != nil {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
		}
		return c.finishRequestBody(stream)
	}
	if stream.body == nil {
		// The request is buffered and no job has it yet. A partial trailer
		// set on error is unobservable: the stream resets and the RequestCtx
		// is recycled first.
		if err := applyRequestTrailers(c.protocolContext, &stream.request.Request.Header, event.fields); err != nil {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
		}
		return c.finishRequestBody(stream)
	}
	// A streaming body applies trailers only when its reader drains, too late
	// to reject the frame. They are the trailers of the request the body
	// belongs to, which stream.request no longer is once its handler timed
	// out.
	var validationHeader fasthttp.RequestHeader
	if err := applyRequestTrailers(c.protocolContext, &validationHeader, event.fields); err != nil {
		return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
	}
	fields := slices.Clone(event.fields)
	requestHeader := stream.body.header
	stream.body.setEOFCommit(func() error {
		return applyRequestTrailers(c.protocolContext, requestHeader, fields)
	})
	return c.finishRequestBody(stream)
}

// rejectData returns the frame's flow to the connection and resets the stream.
func (c *serverConn) rejectData(stream *serverStream, flowLength int64, code xhttp2.ErrCode, cause error) error {
	c.restoreConnectionWindow(flowLength)
	return c.resetStream(stream.id, code, cause)
}

func (c *serverConn) processData(event *incomingFrame) error {
	stream := c.streams[event.streamID]
	if stream == nil && c.streamIsIdle(event.streamID) {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: data on idle stream")}
	}
	flowLength := int64(event.flowLength)
	payloadBytes := int64(len(event.data))
	if !c.recv.debit(flowLength) {
		return &serverError{code: xhttp2.ErrCodeFlowControl, err: errors.New("http2: connection receive window exceeded")}
	}
	if increment := c.recv.starved(); increment != 0 {
		c.recv.grant(increment)
		if err := c.framer.WriteWindowUpdate(0, uint32(increment)); err != nil { // #nosec G115
			return err
		}
	}
	if stream == nil {
		if err := c.consumeConnectionBytes(flowLength); err != nil {
			return err
		}
		if c.closedClientStreams[event.streamID] {
			return nil
		}
		return c.resetClosedStream(event.streamID)
	}
	if stream.resetSent {
		return c.consumeConnectionBytes(flowLength)
	}
	if stream.isPush && !stream.responseHeaderSent() {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errFrameOnReservedStream}
	}
	if stream.remoteClosed {
		return c.rejectData(stream, flowLength, xhttp2.ErrCodeStreamClosed, errDataOnHalfClosedStream)
	}
	if !stream.recv.debit(flowLength) {
		return c.rejectData(stream, flowLength, xhttp2.ErrCodeFlowControl, errStreamRecvWindowExceeded)
	}
	// What is held back of a stream's own credit is due as well once the
	// peer has no more than that left: a peer that writes before it reads,
	// as this side may be doing too, gets no other.
	if !event.endStream {
		if increment := stream.recv.starved(); increment != 0 {
			stream.recv.grant(increment)
			if err := c.framer.WriteWindowUpdate(stream.id, uint32(increment)); err != nil { // #nosec G115
				return err
			}
		}
	}
	stream.bodyBytes += payloadBytes
	if stream.expectedBody >= 0 && stream.bodyBytes > stream.expectedBody {
		return c.rejectData(stream, flowLength, xhttp2.ErrCodeProtocol, errRequestBodyLengthMismatch)
	}
	stream.bodyFramed = true
	if !stream.requestBodyDiscarded && stream.maxBody > 0 && stream.bodyBytes > int64(stream.maxBody) {
		switch {
		case stream.handlerPending():
			c.refuseRequest(stream, fasthttp.ErrBodyTooLarge)
		case stream.job == jobExpect:
			// The refusal follows the Expect job.
			if err := c.discardRequestBody(stream); err != nil {
				return err
			}
			stream.jobErr = fasthttp.ErrBodyTooLarge
			stream.refusedDuringJob = true
			if stream.jobState == jobStateQueued {
				stream.job = jobError
			}
		default:
			// The handler reads the error from its body stream.
			return c.rejectData(stream, flowLength, xhttp2.ErrCodeCancel, errRequestBodyTooLarge)
		}
	}
	if stream.requestBodyDiscarded {
		if err := c.consumeRequestBytes(stream, flowLength); err != nil {
			return err
		}
		if event.endStream {
			return c.finishRequestBody(stream)
		}
		return nil
	}
	if stream.body != nil {
		// A buffered request's upload staged for an Expect job is retained
		// like a buffered body and is bounded by the same budget.
		if stream.stagedBuffered && payloadBytes > int64(c.config.maxBufferedRequestBody)-c.bufferedRequestBytes {
			return c.rejectData(stream, flowLength, xhttp2.ErrCodeEnhanceYourCalm, errBufferedBodyLimit)
		}
		buffer := event.dataBuffer
		event.dataBuffer = nil
		data := event.data
		event.data = nil
		var writeErr error
		if buffer != nil {
			writeErr = stream.body.writeIncoming(buffer)
		} else {
			writeErr = stream.body.writeOwned(data, nil)
		}
		if writeErr != nil {
			// The reader closed the body: the rest of the upload is dropped
			// while the response proceeds, as HTTP/1 drains it. The chunk was
			// released and never counted, so its flow is credited whole.
			if err := c.discardRequestBody(stream); err != nil {
				return err
			}
			if err := c.consumeRequestBytes(stream, flowLength); err != nil {
				return err
			}
			if event.endStream {
				return c.finishRequestBody(stream)
			}
			return nil
		}
		if stream.stagedBuffered {
			stream.bufferedBytes += payloadBytes
			c.bufferedRequestBytes += payloadBytes
		}
		stream.unconsumedFlow += payloadBytes
		padding := flowLength - payloadBytes
		if padding > 0 {
			if err := c.consumeRequestBytes(stream, padding); err != nil {
				return err
			}
		}
	} else {
		limit := int64(c.config.maxBufferedRequestBody)
		if payloadBytes > limit-c.bufferedRequestBytes {
			return c.rejectData(stream, flowLength, xhttp2.ErrCodeEnhanceYourCalm, errBufferedBodyLimit)
		}
		stream.request.Request.AppendBody(event.data)
		stream.bufferedBytes += payloadBytes
		c.bufferedRequestBytes += payloadBytes
		if err := c.consumeRequestBytes(stream, flowLength); err != nil {
			return err
		}
	}
	if event.endStream {
		return c.finishRequestBody(stream)
	}
	return nil
}

func (c *serverConn) finishRequestBody(stream *serverStream) error {
	c.stopRequestReadTimeout(stream)
	if stream.expectedBody >= 0 && stream.bodyBytes != stream.expectedBody {
		return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, errors.New("http2: request body length doesn't match content-length"))
	}
	stream.remoteClosed = true
	if stream.body != nil {
		stream.body.complete()
	}
	if stream.sendClosed() {
		c.closeOnWire(stream)
	}
	if stream.handlerPending() {
		reportUndeclaredLength(stream)
		c.startJob(stream, jobHandler)
	}
	return nil
}

// reportUndeclaredLength settles the length of a completed request without a
// declared one as HTTP/1's reader does: -1 with the Transfer-Encoding entry
// after a framed body with content, as a parsed chunked request has; 0 for an
// empty framed body, as an empty chunked body reads, and for a bodyless
// request whose method doesn't ignore the body; -2 for a GET or HEAD.
func reportUndeclaredLength(stream *serverStream) {
	if stream.expectedBody >= 0 || stream.body != nil {
		return
	}
	header := &stream.request.Request.Header
	switch {
	case stream.bodyFramed:
		// Padding and empty frames aren't content.
		if stream.bufferedBytes == 0 {
			header.SetContentLength(0)
		} else {
			header.SetContentLength(-1)
		}
	case !header.IsGet() && !header.IsHead():
		header.SetContentLength(0)
	}
}

func (c *serverConn) armRequestReadTimeout(stream *serverStream) {
	stream.readTimer = stream.armTimer(c, stream.readTimeout, serverCommandRequestReadTimeout, 0)
}

func (c *serverConn) stopRequestReadTimeout(stream *serverStream) {
	if stream.readTimer != nil {
		stream.stopTimer(stream.readTimer)
		stream.readTimer = nil
	}
}

// requestReadTimedOut answers a request whose body didn't arrive within the
// read timeout as HTTP/1's serve loop does: through the error path, with the
// *net.OpError shape its ErrorHandler sees, when no handler owns the request
// yet; a handler that already reads the body gets the error from its reads.
func (c *serverConn) requestReadTimedOut(stream *serverStream) error {
	timeoutErr := &net.OpError{Op: "read", Err: fasthttp.ErrTimeout}
	switch {
	case stream.handlerPending():
		c.refuseRequest(stream, timeoutErr)
		return nil
	case stream.jobState == jobStateFinished:
		// No job will start again: the response in progress stands.
		return nil
	case stream.job == jobExpect:
		// The Expect job's completion answers; a refusal already recorded
		// stands.
		if stream.refusedDuringJob {
			return nil
		}
		if err := c.discardRequestBody(stream); err != nil {
			return err
		}
		stream.jobErr = timeoutErr
		stream.refusedDuringJob = true
		if stream.jobState == jobStateQueued {
			stream.job = jobError
		}
		return nil
	case stream.job == jobError:
		// The error response in progress stands.
		return nil
	default:
		// The handler owns a streamed body: its reads report the timeout and
		// it answers as it sees fit.
		if stream.body != nil {
			stream.body.fail(timeoutErr)
		}
		return nil
	}
}

// preParseMultipartForm parses the form before the handler where HTTP/1
// does, which the root package decides: a body within the request's limit is
// all that is this package's to say.
func (c *serverConn) preParseMultipartForm(stream *serverStream) error {
	if stream.declaredOverLimit {
		return nil
	}
	return c.protocolContext.PreParseMultipartForm(stream.request)
}
