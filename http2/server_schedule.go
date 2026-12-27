// Handler jobs, priorities and scheduling pending output.
// Only the connection's owner goroutine touches the connection's state.

package http2

import (
	"errors"
	"slices"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/protocol"
	xhttp2 "golang.org/x/net/http2"
)

// markJobReturned records when the job that made the stream's response
// returned, which is where the response's deadline counts from. The job's
// goroutine calls it; the command that follows hands the time to the event
// loop.
func (s *serverStream) markJobReturned() {
	if s.writeTimeout > 0 {
		s.jobReturned = time.Now()
	}
}

// markAbandonedIfTimedOut keeps a stream whose job set a timeout response out
// of the pool: the job's goroutine may keep using its RequestCtx, which still
// points at the stream. Marked by the job rather than the event loop, which
// may never process the completion.
func (c *serverConn) markAbandonedIfTimedOut(stream *serverStream) {
	if stream.request.LastTimeoutErrorResponse() == nil {
		return
	}
	stream.acceptMu.Lock()
	stream.hasAbandonedRequest = true
	stream.acceptMu.Unlock()
}

func (c *serverConn) processPriorityUpdate(event *incomingFrame) error {
	if event.streamID == 0 {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: priority update targets stream zero")}
	}
	updated, err := parsePriority(event.priority)
	if err != nil {
		// RFC 9218, Section 7.1: an unparsable priority signal is treated as if
		// it were absent rather than as a protocol violation.
		return nil //nolint:nilerr
	}
	if stream := c.streams[event.streamID]; stream != nil {
		stream.priority = updated
		return nil
	}
	if event.streamID&1 == 0 {
		// RFC 9218, Section 7.1: a closed push stream's signal is discarded;
		// only an idle one is an error.
		if c.streamIsIdle(event.streamID) {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: priority update targets an invalid future stream")}
		}
		return nil
	}
	if event.streamID > c.lastClientStreamID {
		// RFC 9218, Section 7.1: prioritized idle streams plus open streams may
		// not exceed SETTINGS_MAX_CONCURRENT_STREAMS; a signal that would is a
		// connection error.
		c.prunePriorityUpdates()
		added := 1
		if _, exists := c.priorityUpdates[event.streamID]; exists {
			added = 0
		}
		if c.prioritizedStreamsExceed(added) {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errTooManyPrioritizedStreams}
		}
		c.priorityUpdates[event.streamID] = updated
	}
	return nil
}

// prioritizedStreamsExceed reports whether the hints held for idle streams,
// the open client streams and added more streams exceed the limit.
func (c *serverConn) prioritizedStreamsExceed(added int) bool {
	return len(c.priorityUpdates)+int(c.openStreams)+added > int(c.config.maxConcurrentStreams)
}

// prunePriorityUpdates drops the hints of streams that are no longer idle. A
// hint is stored only for an ID above lastClientStreamID, so there is
// nothing to drop until that moves.
func (c *serverConn) prunePriorityUpdates() {
	if c.priorityPrunedThroughID == c.lastClientStreamID {
		return
	}
	c.priorityPrunedThroughID = c.lastClientStreamID
	for streamID := range c.priorityUpdates {
		if streamID <= c.lastClientStreamID {
			delete(c.priorityUpdates, streamID)
		}
	}
}

// writeOffPendingHandlers stops the flush from waiting for the handlers that
// haven't reported back. They proved slow, or a response is going out without
// them: either way their own responses go out as they complete.
func (c *serverConn) writeOffPendingHandlers() {
	if c.pendingHandlers == 0 {
		return
	}
	c.pendingHandlers = 0
	c.handlerGen++
}

// streamedOutput records output a stream produces apart from its handler's
// return: a chunk or the end of a streamed body, an informational response.
// The flush waits for the batch that stream's handler started in, and for no
// later one.
func (c *serverConn) streamedOutput(stream *serverStream) {
	if stream.handlerGen != c.handlerGen {
		c.flushSoon = true
	}
}

func (c *serverConn) runHandler(stream *serverStream) {
	requestCtx := stream.request
	if err := c.preParseMultipartForm(stream); err != nil {
		// As HTTP/1's body read: ErrorHandler sees the request's header
		// without the body that failed, and the handler never runs.
		c.writeErrorResponse(requestCtx, err)
	} else {
		c.protocolContext.StartHandler(requestCtx)
		c.server.Handler(requestCtx)
	}
	stream.markJobReturned()
	c.markAbandonedIfTimedOut(stream)
	c.finishStreamWork(stream, &serverCommand{
		kind:       serverCommandHandlerDone,
		streamID:   stream.id,
		generation: stream.handlerGen,
		requestCtx: requestCtx,
	})
}

func (c *serverConn) handleHandlerDone(stream *serverStream, requestCtx *fasthttp.RequestCtx) error {
	stream.handlerDone = true
	if stream.request != requestCtx {
		return errors.New("http2: handler returned an unexpected request context")
	}
	if timeoutResponse := requestCtx.LastTimeoutErrorResponse(); timeoutResponse != nil {
		// The same request: its number and connection, not a new count.
		replacement := c.protocolContext.AcquireReplacementRequestCtx(stream, requestCtx)
		timeoutResponse.CopyTo(&replacement.Response)
		// The timed-out handler keeps the original; AcceptStream stops
		// reading stream.request once runHandler marked the stream abandoned.
		stream.request = replacement
		// And it keeps what the request is charged for, its slot and its
		// body, until it returns: the stream goes on without them, with a
		// timeout response to send.
		if c.protocolContext.ReleaseRequestCtx(requestCtx, c.contextReleased) == protocol.Releasing {
			c.deferCharges(stream)
		}
		requestCtx = replacement
	}
	if stream.isReset() {
		c.maybeFinalizeStream(stream)
		return nil
	}
	// Connection-close intent ends the connection's use for requests, as
	// it does over HTTP/1: the response goes out, then the drain starts. The
	// field itself never reaches the wire.
	closeAfterResponse := c.server.DisableKeepalive || requestCtx.Response.ConnectionClose()
	if !stream.hasAbandonedRequest && c.protocolContext.HijackRejected(requestCtx) {
		if requestCtx.HijackNoResponse() {
			// The handler gave the exchange up without answering, as the
			// adaptor's abort does; HTTP/1 closes the connection on it.
			if err := c.abortStream(stream.id, xhttp2.ErrCodeInternal, errHijackWithoutResponse); err != nil {
				return err
			}
			if closeAfterResponse {
				return c.beginDrain()
			}
			return nil
		}
		requestCtx = c.replaceRejectedHijack(stream, requestCtx)
	}
	if err := c.sendResponse(stream, requestCtx); err != nil {
		return err
	}
	if closeAfterResponse {
		return c.beginDrain()
	}
	return nil
}

// replaceRejectedHijack answers a handler that hijacked its connection with
// a 501, which HTTP/2 has no way to do, and returns the context that carries
// it. That is a context of its own, as a timeout's response has one: the
// handler's response isn't sent, and its context is released as a whole,
// with what the application's code is still to do for it: a body writer that
// runs or was never started, the Close of its body stream, its completion
// callback. None of that is the 501's to wait for, or to fail with. The
// request's charges stay with the handler's context until it is released.
func (c *serverConn) replaceRejectedHijack(stream *serverStream, requestCtx *fasthttp.RequestCtx) *fasthttp.RequestCtx {
	replacement := c.protocolContext.AcquireReplacementRequestCtx(stream, requestCtx)
	replacement.Response.SetStatusCode(fasthttp.StatusNotImplemented)
	replacement.Response.SetBodyString("connection hijacking isn't supported for HTTP/2 requests")
	stream.request = replacement
	stream.closeOwnRequestBodyOf(requestCtx)
	if c.protocolContext.ReleaseRequestCtx(requestCtx, c.contextReleased) == protocol.Releasing {
		c.deferCharges(stream)
	}
	return replacement
}

func (c *serverConn) startStreamHandler(stream *serverStream, handler fasthttp.StreamHandler) {
	stream.handlerDone = false
	stream.hasStreamConn = true
	// The stream handler counts toward the job bound like the handler did.
	c.reserveJobSlot(stream)
	stream.work.Add(1)
	c.workers.Go(func() {
		streamConn := newStreamConn(c, stream)
		handler(streamConn)
		_ = streamConn.Close()
		c.finishStreamWork(stream, &serverCommand{kind: serverCommandStreamHandlerDone, streamID: stream.id})
	})
}

// queueFlush marks a stream as owing output. Entries are stream IDs kept in
// ascending order; a connection never reuses an ID, so a stale entry resolves
// to nil and drops. IDs mostly rise, making the sorted insert an append.
func (c *serverConn) queueFlush(stream *serverStream) {
	if stream.flushQueued {
		return
	}
	stream.flushQueued = true
	if n := len(c.flushQueue); n == 0 || c.flushQueue[n-1] < stream.id {
		c.flushQueue = append(c.flushQueue, stream.id)
		return
	}
	at, _ := slices.BinarySearch(c.flushQueue, stream.id)
	c.flushQueue = slices.Insert(c.flushQueue, at, stream.id)
}

func (c *serverConn) flushResponses() error {
	if len(c.flushQueue) == 0 {
		return nil
	}
	defer c.compactFlushQueue()
	for urgency := range c.flushBuckets {
		c.flushBuckets[urgency] = c.flushBuckets[urgency][:0]
	}
	for _, streamID := range c.flushQueue {
		if stream := c.streams[streamID]; stream != nil {
			urgency := min(stream.priority.urgency, uint8(len(c.flushBuckets)-1))
			c.flushBuckets[urgency] = append(c.flushBuckets[urgency], streamID)
		}
	}
	// The queue ascends by stream ID, so non-incremental responses drain in
	// stream order while incremental ones share their urgency round-robin
	// (RFC 9218, Section 10). A level is done before the next one starts.
	for urgency := range c.flushBuckets {
		// The round-robin goes on where the flush before left it: with
		// credit for one frame at a time, starting over each time would
		// give every frame to the lowest stream.
		cursor := &c.incrementalCursor[urgency]
		if !c.hasIncrementalAfter(c.flushBuckets[urgency], *cursor) {
			*cursor = 0
		}
		first := true
		for another := true; another; first = false {
			another = false
			for _, streamID := range c.flushBuckets[urgency] {
				stream := c.streams[streamID]
				if stream == nil {
					continue
				}
				incremental := stream.priority.incremental
				if incremental && first && streamID <= *cursor {
					// Its turn comes after the streams behind it.
					another = true
					continue
				}
				pending := len(stream.pendingData)
				more, err := c.flushStream(stream, !incremental)
				if err != nil {
					return err
				}
				if incremental && c.streams[streamID] == stream && len(stream.pendingData) != pending {
					*cursor = streamID
				}
				another = another || more
			}
		}
	}
	return nil
}

// hasIncrementalAfter reports whether an incremental response of bucket is
// on a stream past cursor, the one that sent last.
func (c *serverConn) hasIncrementalAfter(bucket []uint32, cursor uint32) bool {
	for _, streamID := range bucket {
		if streamID > cursor {
			if stream := c.streams[streamID]; stream != nil && stream.priority.incremental {
				return true
			}
		}
	}
	return false
}

func (c *serverConn) compactFlushQueue() {
	remaining := c.flushQueue[:0]
	for _, streamID := range c.flushQueue {
		stream := c.streams[streamID]
		if stream == nil {
			continue
		}
		if !stream.sendClosed() && (len(stream.pendingData) != 0 || stream.responseState == responseEnding) {
			remaining = append(remaining, streamID)
			continue
		}
		stream.flushQueued = false
	}
	c.flushQueue = remaining
}
