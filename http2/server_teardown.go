// Stream resets, finalization and connection shutdown.
// Only the connection's owner goroutine touches the connection's state.

package http2

import (
	"errors"
	"math"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// rstAvoidanceDelay bounds the input drain before Close, as in net/http.
const rstAvoidanceDelay = 500 * time.Millisecond

// drainBeforeClose ends a connection whose final GOAWAY went out over a
// working transport: it stops the read loop, half-closes when the connection
// offers it, and reads the peer's remaining input for a bounded time. A
// close with unread input sends RST on Linux, which drops the response bytes
// still queued.
func (c *serverConn) drainBeforeClose() {
	if c.readDone == nil {
		return
	}
	// The read loop blocks in readFrame; its event send no longer blocks
	// with the context canceled.
	c.interruptReader()
	<-c.readDone
	if closeWriter, ok := c.conn.(interface{ CloseWrite() error }); ok {
		if err := closeWriter.CloseWrite(); err != nil {
			return
		}
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(rstAvoidanceDelay)); err != nil {
		return
	}
	discard := make([]byte, 4<<10)
	for {
		if _, err := c.conn.Read(discard); err != nil {
			return
		}
	}
}

// failPendingStreams unblocks every goroutine waiting on a stream once the
// event loop has stopped. Closing ownerDone afterwards tells StreamConn writers
// that a command still queued will never run.
func (c *serverConn) failPendingStreams(cause error) {
	for _, stream := range c.streams {
		stream.cancel(cause)
		c.cancelResponsePump(stream)
		if stream.body != nil {
			stream.body.fail(cause)
		}
		if stream.pendingAck != nil {
			stream.pendingAck <- cause
			stream.pendingAck = nil
		}
		if stream.pendingWrite != nil {
			stream.pendingWrite.complete(cause)
			stream.pendingWrite = nil
		}
	}
	close(c.ownerDone)
}

func (c *serverConn) processRST(event *incomingFrame) error {
	stream := c.streams[event.streamID]
	if stream == nil {
		if c.streamIsIdle(event.streamID) {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: reset on idle stream")}
		}
		if c.closedClientStreams[event.streamID] {
			return nil
		}
		return c.recordRapidReset()
	}
	if stream.resetSent {
		return nil
	}
	if err := c.recordRapidReset(); err != nil {
		return err
	}
	c.teardownStream(stream, peerResetError{code: event.errCode})
	return nil
}

// peerResetError is a stream's cause after the peer's RST_STREAM; it unwraps
// to ErrStreamClosed.
type peerResetError struct {
	code xhttp2.ErrCode
}

func (e peerResetError) Error() string {
	return "http2: peer reset stream: " + e.code.String()
}

func (peerResetError) Unwrap() error {
	return ErrStreamClosed
}

// teardownStream moves stream to its terminal state and unblocks every caller
// waiting on it with the stream's terminal cause, which later reads and
// writes report too. The wire-side RST_STREAM, if any, is the caller's
// business.
func (c *serverConn) teardownStream(stream *serverStream, cause error) {
	stream.resetResponse()
	stream.remoteClosed = true
	c.closeOnWire(stream)
	c.dequeueJob(stream)
	stream.cancel(cause)
	terminal := stream.closedError()
	c.cancelResponsePump(stream)
	if stream.body != nil {
		stream.body.discardWithError(terminal)
	}
	c.restoreUnconsumedFlow(stream)
	if stream.pendingAck != nil {
		stream.pendingAck <- terminal
		stream.pendingAck = nil
	}
	if stream.pendingWrite != nil {
		stream.pendingWrite.complete(terminal)
		stream.pendingWrite = nil
	}
	c.stopResponseWriteTimeout(stream)
	stream.pendingData = nil
	if !stream.handlerStarted || stream.handlerDone {
		c.maybeFinalizeStream(stream)
	}
}

func (c *serverConn) recordRapidReset() error {
	if c.config.maxRapidResetsPerSecond == 0 {
		return nil
	}
	now := time.Now()
	if c.rapidResetWindowStart.IsZero() || now.Sub(c.rapidResetWindowStart) >= time.Second {
		c.rapidResetWindowStart = now
		c.rapidResetCount = 0
	}
	c.rapidResetCount++
	if c.rapidResetCount > c.config.maxRapidResetsPerSecond {
		return &serverError{code: xhttp2.ErrCodeEnhanceYourCalm, err: errors.New("http2: rapid reset limit exceeded")}
	}
	return nil
}

// closeOnWire records that a client stream is closed in both directions on
// the wire, which frees its SETTINGS_MAX_CONCURRENT_STREAMS slot whatever
// still runs for it.
func (c *serverConn) closeOnWire(stream *serverStream) {
	if stream.wireClosed {
		return
	}
	stream.wireClosed = true
	if stream.isPush {
		c.activePushes--
		return
	}
	c.openStreams--
}

// closeOwnRequestBody takes the connection's body stream off the request of
// a context that is about to be released. What the request still has then
// is a stream the handler put in its place, and the Close of that one is the
// application's code: the Server releases such a context off the event
// loop. A handler that timed out may still be setting its request, which
// isn't looked at.
func (s *serverStream) closeOwnRequestBody() {
	if s.request.LastTimeoutErrorResponse() == nil {
		s.closeOwnRequestBodyOf(s.request)
	}
}

func (s *serverStream) closeOwnRequestBodyOf(requestCtx *fasthttp.RequestCtx) {
	if _, own := requestCtx.Request.BodyStream().(*requestBody); own {
		_ = requestCtx.Request.CloseBodyStream()
	}
}

// hasUnpumpedBody reports whether the stream's response has a body stream
// nothing read: the stream ended before its response started. A handler that
// timed out may still be setting the response of the context it runs with,
// and no replacement took its place when the connection ends before that
// handler's wrapper is heard of. That response isn't looked at: the context
// is released by its last user.
func (s *serverStream) hasUnpumpedBody() bool {
	return s.pumpState == pumpIdle && s.request != nil && s.request.LastTimeoutErrorResponse() == nil &&
		s.request.Response.IsBodyStream()
}

// maybeFinalizeStream ends a stream that is closed or reset once nothing of
// the connection's runs for it, and reports whether it did.
func (c *serverConn) maybeFinalizeStream(stream *serverStream) bool {
	// A finalized stream has left the map: finalization runs once.
	if c.streams[stream.id] != stream {
		return false
	}
	if stream.handlerStarted && !stream.handlerDone {
		return false
	}
	if stream.pumpState.active() {
		return false
	}
	if !stream.sendClosed() || !stream.remoteClosed {
		return false
	}
	if stream.bodyClosing != 0 {
		return false
	}
	if stream.hasUnpumpedBody() {
		// Closed first, off the event loop, and the stream ends when that
		// is done. A connection that is over has closed it already.
		c.closeBodyOffLoop(stream, stream.request, false)
		return false
	}
	c.stopRequestReadTimeout(stream)
	c.stopResponseWriteTimeout(stream)
	if stream.pendingAck != nil {
		stream.pendingAck <- ErrStreamClosed
		stream.pendingAck = nil
	}
	if stream.pendingWrite != nil {
		stream.pendingWrite.complete(ErrStreamClosed)
		stream.pendingWrite = nil
	}
	stream.pendingData = nil
	if stream.body != nil {
		stream.body.discardWithError(ErrStreamClosed)
	}
	c.restoreUnconsumedFlow(stream)
	c.closeOnWire(stream)
	delete(c.streams, stream.id)
	if len(c.streams) == 0 {
		c.idleSince = time.Now()
		c.idleRearm = true
	}
	if stream.id&1 == 1 {
		c.trackClosedClientStream(stream.id, stream.resetSent)
	}
	stream.cancel(ErrStreamClosed)
	// What becomes of the context is for the Server to say, by who may
	// still use it. A body stream the server cut short has no user left once
	// its pump has returned, unless it is a SetBodyStreamWriter writer's.
	release := fasthttp.RequestCtxPooled
	if stream.request != nil {
		stream.closeOwnRequestBody()
		release = c.protocolContext.ReleaseRequestCtx(stream.request, c.contextReleased)
		stream.request = nil
	}
	if release == fasthttp.RequestCtxReleasing {
		// A body writer still runs with it, or the application's code is
		// called to let go of what it holds: a user value or a body stream
		// of the handler's is closed, a completion callback runs. Or a
		// handler that timed out goes on. The request stays charged until
		// c.contextReleased hears the end of that.
		c.deferCharges(stream)
	} else {
		c.returnCharges(stream)
	}
	// A RequestCtx left in use keeps referencing the stream.
	if release == fasthttp.RequestCtxPooled && !stream.hasAbandonedRequest && !stream.hasStreamConn && !stream.hasDeferred {
		releaseServerStream(stream)
	}
	return true
}

// A request is charged against its connection's bounds for a slot of the job
// bound, or for a push's work, and for the bytes of its buffered body. It
// takes each once and gives them back once, when its RequestCtx has been
// released by whatever used it last. That is the stream's end for most
// requests, returnCharges. A context that outlives the stream's use of it,
// one ReleaseRequestCtx reports as releasing, takes the charges along,
// deferCharges, and returnDeferredCharges gives them back when the Server
// reports its release. Nothing is given up in between and taken again: the
// bound would be exceeded by whatever got in meanwhile.
//
// So a handler that returned keeps its slot while its response waits for the
// peer's credit, and a request after it can wait for that slot with streams
// to spare on the wire. That is the bound doing its work: what holds the
// slot is still the connection's to finish.

// returnCharges gives back what stream's request is charged for and starts
// the jobs that waited for it.
func (c *serverConn) returnCharges(stream *serverStream) {
	c.releaseJobSlot(stream)
	if stream.holdsPushWork {
		stream.holdsPushWork = false
		c.pushWork--
	}
	c.refundBufferedBytes(stream.bufferedBytes)
	stream.bufferedBytes = 0
	c.dispatchQueuedJobs()
}

// deferCharges leaves what stream's request is charged for with a RequestCtx
// that is released later. The stream itself holds nothing from here on.
func (c *serverConn) deferCharges(stream *serverStream) {
	if stream.hasDeferred {
		panic("BUG: HTTP/2 stream has two request contexts to be released")
	}
	stream.hasDeferred = true
	stream.deferred = requestCharges{
		job:           stream.holdsJobSlot,
		pushWork:      stream.holdsPushWork,
		bufferedBytes: stream.bufferedBytes,
	}
	stream.holdsJobSlot, stream.holdsPushWork, stream.bufferedBytes = false, false, 0
}

// returnDeferredCharges gives back what deferCharges left with a RequestCtx,
// now that the Server reports it released.
func (c *serverConn) returnDeferredCharges(stream *serverStream) {
	if !stream.hasDeferred {
		return
	}
	charges := stream.deferred
	stream.deferred, stream.hasDeferred = requestCharges{}, false
	if charges.job {
		c.runningJobs--
	}
	if charges.pushWork {
		c.pushWork--
	}
	c.refundBufferedBytes(charges.bufferedBytes)
	c.dispatchQueuedJobs()
}

func (c *serverConn) refundBufferedBytes(amount int64) {
	c.bufferedRequestBytes -= amount
	if c.bufferedRequestBytes < 0 {
		panic("BUG: HTTP/2 buffered request body accounting underflow")
	}
}

// reportContextReleased tells the event loop that a RequestCtx which was in
// use when stream was done with it has been released. It runs on the
// goroutine that released it; the stream wasn't pooled, with a context that
// refers to it.
func (c *serverConn) reportContextReleased(stream fasthttp.ProtocolStream) {
	// The stream this package bound the context to.
	command := serverCommand{kind: serverCommandContextReleased, stream: stream.(*serverStream)} //nolint:forcetypeassert
	select {
	case c.commands <- command:
	case <-c.ctx.Done():
	}
}

// resetClosedStream answers a frame on a closed stream with STREAM_CLOSED.
// Later frames on it are then ignored, so it is reset at most once.
func (c *serverConn) resetClosedStream(streamID uint32) error {
	if err := c.recordRapidReset(); err != nil {
		return err
	}
	if _, tracked := c.closedClientStreams[streamID]; tracked {
		c.closedClientStreams[streamID] = true
	} else {
		c.trackClosedClientStream(streamID, true)
	}
	return c.framer.WriteRSTStream(streamID, xhttp2.ErrCodeStreamClosed)
}

// trackClosedClientStream records a closed client stream. Stream IDs are never
// reused, so an ID is tracked at most once.
func (c *serverConn) trackClosedClientStream(streamID uint32, resetSent bool) {
	c.closedClientStreams[streamID] = resetSent
	limit := int(c.config.maxConcurrentStreams) * 4
	if len(c.closedClientStreamOrder) < limit {
		c.closedClientStreamOrder = append(c.closedClientStreamOrder, streamID)
		return
	}
	oldest := c.closedClientStreamOrder[c.closedClientStreamCursor]
	delete(c.closedClientStreams, oldest)
	c.closedClientStreamOrder[c.closedClientStreamCursor] = streamID
	c.closedClientStreamCursor++
	if c.closedClientStreamCursor == limit {
		c.closedClientStreamCursor = 0
	}
}

// releaseAllStreams ends the streams of a connection that is over, each
// when its own work is back and in the order that happens in: what runs for
// one stream, a compressor in a Read of the application's, may wait for
// something that another stream's end releases, a user value that is closed
// with its request. No work starts after failPendingStreams. A waiter per
// stream closes the body a handler left unsent, which may wait for a
// compressor too, and hands the stream to this goroutine, which alone has
// the stream table and the requests' charges.
func (c *serverConn) releaseAllStreams() {
	clear(c.jobQueue)
	c.jobQueue = nil
	c.jobQueueHead = 0
	if len(c.streams) == 0 {
		return
	}
	ready := make(chan *serverStream, len(c.streams))
	for _, stream := range c.streams {
		go func() {
			stream.work.Wait()
			if stream.hasUnpumpedBody() {
				_ = c.closeBodyStream(stream.request)
			}
			ready <- stream
		}()
	}
	for range len(c.streams) {
		stream := <-ready
		stream.resetResponse()
		stream.remoteClosed = true
		stream.handlerDone = true
		if stream.pumpState.active() {
			stream.pumpState = pumpDone
		}
		stream.bodyClosing = 0
		stream.cancel(ErrStreamClosed)
		c.maybeFinalizeStream(stream)
	}
}

func (c *serverConn) cancelStream(streamID uint32, cause error) {
	select {
	case c.commands <- serverCommand{
		kind:     serverCommandCancelStream,
		streamID: streamID,
		err:      cause,
	}:
	case <-c.ctx.Done():
	}
}

// resetStream resets a stream over invalid peer input, which counts toward
// MaxRapidResetsPerSecond.
func (c *serverConn) resetStream(streamID uint32, code xhttp2.ErrCode, cause error) error {
	return c.writeReset(streamID, code, cause, true)
}

// abortStream resets a stream for a local reason, which doesn't count.
func (c *serverConn) abortStream(streamID uint32, code xhttp2.ErrCode, cause error) error {
	return c.writeReset(streamID, code, cause, false)
}

func (c *serverConn) writeReset(streamID uint32, code xhttp2.ErrCode, cause error, peerInduced bool) error {
	stream := c.streams[streamID]
	if stream != nil && (stream.isReset() || stream.resetSent) {
		return nil
	}
	if peerInduced {
		if err := c.recordRapidReset(); err != nil {
			return err
		}
	}
	if err := c.framer.WriteRSTStream(streamID, code); err != nil {
		return err
	}
	if stream == nil {
		if _, tracked := c.closedClientStreams[streamID]; tracked {
			c.closedClientStreams[streamID] = true
		}
		return nil
	}
	stream.resetSent = true
	c.teardownStream(stream, cause)
	return nil
}

// beginDrain starts the graceful close: GOAWAY(2^31-1) and the PING whose
// ACK fixes the last stream ID; a peer that withholds the ACK gets the final
// GOAWAY at pingTimeout. Streams keep running to completion either way.
func (c *serverConn) beginDrain() error {
	if err := c.startGracefulShutdown(); err != nil {
		return err
	}
	if c.shutdownTimer == nil {
		c.shutdownTimer = time.NewTimer(c.config.pingTimeout)
	}
	return nil
}

func (c *serverConn) startGracefulShutdown() error {
	if c.isDraining || c.isGoingAway {
		return nil
	}
	c.isDraining = true
	if err := c.framer.WriteGoAway(math.MaxInt32, xhttp2.ErrCodeNo, nil); err != nil {
		return err
	}
	return c.framer.WritePing(false, shutdownPingData)
}

func (c *serverConn) finishGracefulShutdown() error {
	if c.isGoingAway {
		return nil
	}
	c.isGoingAway = true
	c.goAwaySent = true
	return c.framer.WriteGoAway(c.lastProcessedID, xhttp2.ErrCodeNo, nil)
}

func (c *serverConn) failConnection(code xhttp2.ErrCode, cause error) error {
	// A peer told to calm down gets no drain: its input is the problem.
	c.goAwaySent = code != xhttp2.ErrCodeEnhanceYourCalm
	_ = c.framer.WriteGoAway(c.lastProcessedID, code, nil)
	_ = c.writer.Flush()
	return cause
}
