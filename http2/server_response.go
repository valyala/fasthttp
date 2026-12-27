// Response headers, the body pump and framing a response for the wire.
// Only the connection's owner goroutine touches the connection's state.

package http2

import (
	"errors"
	"io"
	"math"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

type responsePumpBuffer struct {
	data []byte
}

type streamWriteResult struct {
	n   int
	err error
}

// streamWrite is owned by the event loop. A StreamConn.Write waits
// on result after its command is accepted, so the owner can report exactly how
// many bytes were framed before a deadline or reset ended the remainder.
type streamWrite struct {
	result  chan streamWriteResult
	cut     <-chan struct{}
	written int
	done    bool
}

func (w *streamWrite) isCut() bool {
	return isClosedChan(w.cut)
}

func (w *streamWrite) complete(err error) {
	if w == nil || w.done {
		return
	}
	w.done = true
	w.result <- streamWriteResult{n: w.written, err: err}
}

// armResponseWriteTimeout starts the response deadline: the whole response
// must be queued to the connection writer within stream.writeTimeout of the
// return of the job that made it, as HTTP/1's write deadline set there has
// it. What the event loop took to get to the response is part of that time.
// Progress neither re-arms nor stops it. Each arming has its own generation
// so a timeout that fires as the response completes cannot reset the stream.
func (c *serverConn) armResponseWriteTimeout(stream *serverStream) {
	if stream.writeTimeout <= 0 || stream.writeTimer != nil {
		return
	}
	start := stream.jobReturned
	if start.IsZero() {
		start = time.Now()
	}
	stream.writeDeadline = start.Add(stream.writeTimeout)
	stream.writeTimeoutGen++
	stream.writeTimer = stream.armTimer(
		c, max(time.Until(stream.writeDeadline), 0), serverCommandResponseWriteTimeout, stream.writeTimeoutGen)
}

func (c *serverConn) stopResponseWriteTimeout(stream *serverStream) {
	stream.writeDeadline = time.Time{}
	if stream.writeTimer != nil {
		stream.stopTimer(stream.writeTimer)
		stream.writeTimer = nil
	}
}

// headerContentLength is the name to ask a response's header for with
// PeekCanonical, which leaves the header's scratch alone, where Peek
// normalizes the name into it: a body writer that already runs, started by a
// Read of the handler's, may be setting a trailer, which uses the scratch.
var headerContentLength = []byte(fasthttp.HeaderContentLength)

// sendResponse frames requestCtx's response for stream: the header block
// now, the body through the flush queue or the pump.
func (c *serverConn) sendResponse(stream *serverStream, requestCtx *fasthttp.RequestCtx) error {
	response := &requestCtx.Response
	statusCode := response.StatusCode()
	if statusCode < 100 || statusCode > 999 {
		// A :status is three digits (RFC 9110, Section 15), and a client
		// takes a response with any other for malformed.
		return c.abortStream(stream.id, xhttp2.ErrCodeInternal, errors.New("http2: response status code isn't three digits"))
	}
	if statusCode < 200 {
		return c.abortStream(stream.id, xhttp2.ErrCodeInternal, errors.New("http2: final response cannot be informational"))
	}
	hasContentLength := len(response.Header.PeekCanonical(headerContentLength)) != 0
	// DATA on an established tunnel is tunnel bytes, not a body to measure.
	establishesTunnel := stream.connectRequest && statusCode >= 200 && statusCode < 300
	if establishesTunnel && hasContentLength {
		return c.abortStream(stream.id, xhttp2.ErrCodeInternal, errors.New("http2: 2xx response to CONNECT cannot have content-length"))
	}

	stream.acceptMu.Lock()
	streamHandler := stream.streamHandler
	if streamHandler != nil && (stream.hasAbandonedRequest || statusCode < 200 || statusCode >= 300) {
		stream.streamHandler = nil
		streamHandler = nil
	}
	stream.acceptMu.Unlock()
	if streamHandler != nil {
		if response.IsBodyStream() || len(response.Body()) != 0 ||
			len(response.Header.PeekTrailerKeys()) != 0 || hasContentLength {
			return c.abortStream(stream.id, xhttp2.ErrCodeInternal, errors.New("http2: accepted stream response cannot have an HTTP body"))
		}
		block, err := c.encodeResponseHeaders(c.server, response, c.peerMaxHeaderListSize, c.protocolContext.ServerDate())
		if err != nil {
			return c.failEncode(stream.id, err)
		}
		if err := c.writeHeaderBlock(stream.id, false, block); err != nil {
			return err
		}
		stream.responseState = responseStreaming
		c.startStreamHandler(stream, streamHandler)
		return nil
	}

	mustNotHaveBody := responseMustNotHaveBody(stream, requestCtx)
	if response.IsBodyStream() && !establishesTunnel && response.Header.ContentLength() < 0 {
		// An *io.LimitedReader declares its length, as Response.writeBodyStream
		// reads it.
		if size, ok := limitedReaderSize(response.BodyStream()); ok {
			response.Header.SetContentLength(size)
			hasContentLength = len(response.Header.PeekCanonical(headerContentLength)) != 0
		}
	}
	if mustNotHaveBody && response.IsBodyStream() {
		// Dropped as HTTP/1 drops it. Its Close is the application's code
		// and runs off the event loop, and the response waits for it:
		// nothing of it is encoded yet, so the Close's failure is the
		// stream's. handleBodyClosed comes back here.
		//
		// That Close waits for a body writer that already runs. The
		// writer may be in a Read of the upload, which closing its output
		// doesn't end and which the peer may not finish before it has the
		// response: the exchange is over for it, and the upload is ended
		// for its reader first.
		if stream.body != nil && !stream.remoteClosed {
			_ = stream.body.Close()
		}
		if !response.ImmediateHeaderFlush {
			c.protocolContext.StartUserValueCleanup(requestCtx)
			stream.discarding = requestCtx
			c.closeBodyOffLoop(stream, requestCtx, false)
			return nil
		}
		// A header that was asked for at once goes out ahead of the Close,
		// as HTTP/1 flushes it: a net/http handler that fasthttpadaptor
		// runs has called Flush and may run on, and the Close of its stream
		// waits for it. The Close is the stream's work from here, with the
		// user values that handler may still read, and what it returns
		// comes too late for the response.
		c.closeBodyOffLoop(stream, requestCtx, false)
	}
	var bufferedBody []byte
	if !response.IsBodyStream() {
		bufferedBody = response.Body()
		// The body's length replaces a declared one, as Response.Write does;
		// the setter is a no-op on a 204 or 304, which keep theirs.
		if !establishesTunnel && (!mustNotHaveBody || len(bufferedBody) != 0) {
			response.Header.SetContentLength(len(bufferedBody))
			hasContentLength = len(response.Header.PeekCanonical(headerContentLength)) != 0
		}
	}
	expectedResponse := int64(-1)
	if hasContentLength {
		expectedResponse = int64(response.Header.ContentLength())
	}
	// A response with a body is under the deadline that counts from its
	// handler's return. One whose deadline is gone before it starts, with
	// the event loop held up, isn't started.
	if !mustNotHaveBody && (response.IsBodyStream() || len(bufferedBody) != 0 || len(response.Header.PeekTrailerKeys()) != 0) &&
		stream.writeTimeout > 0 && !stream.jobReturned.IsZero() && time.Since(stream.jobReturned) >= stream.writeTimeout {
		return c.abortStream(stream.id, xhttp2.ErrCodeInternal, errWriteTimeout)
	}
	// Every check that can abort the stream precedes the HPACK encoder: a
	// block it produced must reach the peer.
	block, err := c.encodeResponseHeaders(c.server, response, c.peerMaxHeaderListSize, c.protocolContext.ServerDate())
	if err != nil {
		return c.failEncode(stream.id, err)
	}
	stream.responseHasTrailers = len(response.Header.PeekTrailerKeys()) != 0
	if mustNotHaveBody {
		if err := c.writeHeaderBlock(stream.id, true, block); err != nil {
			return err
		}
		stream.responseState = responseEnded
		return c.finishResponse(stream)
	}
	if response.IsBodyStream() {
		stream.expectedResponse = expectedResponse
		if err := c.writeHeaderBlock(stream.id, false, block); err != nil {
			return err
		}
		stream.responseState = responseStreaming
		// Before anything reads the body: a trailer its producer announces
		// from here on doesn't take the header section's fields with it,
		// which have gone out.
		c.protocolContext.ResponseHeaderWritten(response)
		c.armResponseWriteTimeout(stream)
		c.startResponsePump(stream, requestCtx)
		return nil
	}

	body := bufferedBody
	stream.expectedResponse = expectedResponse
	stream.responseBytes = int64(len(body))
	endStream := len(body) == 0 && !stream.responseHasTrailers
	if err := c.writeHeaderBlock(stream.id, endStream, block); err != nil {
		return err
	}
	if endStream {
		stream.responseState = responseEnded
		return c.finishResponse(stream)
	}
	c.armResponseWriteTimeout(stream)
	if len(body) != 0 {
		stream.pendingData = body
	}
	stream.responseState = responseEnding
	c.queueFlush(stream)
	return nil
}

// startResponsePump streams requestCtx's response body to the stream. The
// response's declared length was settled before its header block was encoded,
// so the transfer reader applies HTTP/1's sized rules. The stream the
// response holds stays the raw one, which a cancel takes from it to close
// under the pump's Read.
func (c *serverConn) startResponsePump(stream *serverStream, requestCtx *fasthttp.RequestCtx) {
	stream.pumpState = pumpRunning
	// The pump runs in the request's slot, as the handler did. It reads a
	// reader of the application's, which a reset of the stream doesn't
	// always wake. A response that no job made has no slot yet.
	if !stream.isPush {
		c.reserveJobSlot(stream)
	}
	reader := c.protocolContext.ResponseBodyReader(&requestCtx.Response)
	stream.work.Add(1)
	c.workers.Add(1)
	go c.pumpResponse(stream, requestCtx, reader)
}

// pumpResponse copies reader to the stream one acknowledged chunk at a time,
// then closes the body stream. Only a bare io.EOF followed by a nil Close
// completes the response; any other read error, a wrapped io.EOF and a
// recovered panic included, and any Close error, io.EOF itself included, is
// reported through the owner as the stream's failure. A stream that failed
// in Read is closed after that report, whatever its Close returns.
func (c *serverConn) pumpResponse(stream *serverStream, requestCtx *fasthttp.RequestCtx, reader io.Reader) {
	defer c.workers.Done()
	defer c.finishStreamWork(stream, &serverCommand{kind: serverCommandResponsePumpDone, streamID: stream.id})
	buffer := acquireResponsePumpBuffer()
	defer releaseResponsePumpBuffer(buffer)
	// One acknowledgement is outstanding at a time, so one channel serves
	// every chunk and the EOF.
	result := make(chan error, 1)
	for {
		n, readErr := c.readBodyStream(reader, buffer.data)
		if n > 0 {
			command := serverCommand{
				kind:     serverCommandResponseData,
				streamID: stream.id,
				data:     buffer.data[:n],
				result:   result,
			}
			select {
			case c.commands <- command:
			case <-stream.Done():
				_ = stream.closePumpReader(requestCtx)
				return
			}
			select {
			case err := <-result:
				if err != nil {
					_ = stream.closePumpReader(requestCtx)
					return
				}
			case <-stream.Done():
				_ = stream.closePumpReader(requestCtx)
				return
			}
		}
		if readErr == nil {
			if n == 0 {
				// A Read that returned nothing told the owner nothing, so
				// this is where a stream that ended meanwhile is seen:
				// the Read that was in progress is over, and another
				// isn't started for it.
				select {
				case <-stream.Done():
					_ = stream.closePumpReader(requestCtx)
					return
				default:
				}
			}
			continue
		}
		failure := readErr
		if failure == io.EOF {
			// Only a bare io.EOF is the stream's end, and the Close that
			// follows it is part of the response.
			failure = stream.closePumpReader(requestCtx)
		}
		select {
		case c.commands <- serverCommand{
			kind:     serverCommandResponseEOF,
			streamID: stream.id,
			err:      failure,
			result:   result,
		}:
			select {
			case <-result:
			case <-stream.Done():
			}
		case <-stream.Done():
		}
		// A stream that failed in Read is closed once the peer has been told:
		// a sized reader fails at the declared length with the stream it
		// bounds still being written, and that Close waits for the writer.
		_ = stream.closePumpReader(requestCtx)
		return
	}
}

// readBodyStream is reader.Read with HTTP/1's recovery: a panic is the body
// stream's failure, not the process's.
func (c *serverConn) readBodyStream(reader io.Reader, p []byte) (n int, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = c.bodyStreamPanicError(recovered)
		}
	}()
	return reader.Read(p)
}

// closeBodyStream closes requestCtx's response body stream with HTTP/1's
// recovery, for a caller that isn't in a Read of it: the pump, at the body's
// end or where it stops before that. The response gives the stream up first:
// resetting its context doesn't close a second time a stream whose Close
// failed or panicked.
//
// The stream fasthttp compresses a body with has a reader of its own, the
// compressor, which may still be in a Read of the application's stream. It
// is ended as a cancel by the connection ends it, and the call returns only
// when the compressor has let go of that stream. So the pump, which runs in
// the request's slot, keeps the request charged for as long as fasthttp
// reads the application's stream, whichever of the two took the Close.
func (c *serverConn) closeBodyStream(requestCtx *fasthttp.RequestCtx) error {
	closeStream := c.protocolContext.TakeResponseBodyStream(&requestCtx.Response)
	if closeStream == nil {
		return nil
	}
	return c.recoverBodyClose(closeStream)
}

// closeBodyOffLoop closes requestCtx's response body stream on a goroutine of
// its own and reports whether it started one: the stream is one the event
// loop has no further use for, and Close is the application's code. With
// interrupt, a Read of the stream may be in progress, in a pump the
// connection cuts short: only a stream that allows a Close during a Read is
// closed then, which ends that Read; any other is left to the pump.
//
// The Close is work of the stream. bodyClosing keeps the stream from being
// finalized, and so its request's charges in place, until
// serverCommandBodyClosed reports the Close back; for a compressed body that
// is when fasthttp's compressor has let go of the application's stream too.
// When the connection ends nothing takes commands: the stream's end waits
// for its work instead, see releaseAllStreams.
func (c *serverConn) closeBodyOffLoop(stream *serverStream, requestCtx *fasthttp.RequestCtx, interrupt bool) bool {
	var closeStream func() error
	if interrupt {
		var ok bool
		if closeStream, ok = c.protocolContext.InterruptResponseBodyStream(&requestCtx.Response); !ok {
			return false
		}
	} else if closeStream = c.protocolContext.TakeResponseBodyStream(&requestCtx.Response); closeStream == nil {
		return false
	}
	stream.bodyClosing++
	stream.work.Add(1)
	c.workers.Go(func() {
		err := c.recoverBodyClose(closeStream)
		c.finishStreamWork(stream, &serverCommand{kind: serverCommandBodyClosed, stream: stream, err: err})
	})
	return true
}

// recoverBodyClose runs a body stream's Close with HTTP/1's recovery. A
// panic that comes back as the Close's error is logged like one recovered
// here: fasthttp's compressor recovered it, from the application's stream it
// reads on a goroutine of its own, where there is no logger. Every stream is
// closed once, which logs such a panic once, whether a Read of the
// compressed body returned it as well or not.
func (c *serverConn) recoverBodyClose(closeStream func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = c.bodyStreamPanicError(recovered)
		}
	}()
	err = closeStream()
	if _, ok := errors.AsType[*fasthttp.ErrBodyStreamWritePanic](err); ok {
		c.logBodyStreamPanic(err)
	}
	return err
}

// handleBodyClosed takes the return of a Close that closeBodyOffLoop started.
// A response that waited for it, to go out without the body it dropped, is
// sent now, or fails with the Close.
func (c *serverConn) handleBodyClosed(stream *serverStream, closeErr error) error {
	stream.bodyClosing--
	if c.streams[stream.id] != stream {
		return nil
	}
	requestCtx := stream.discarding
	if requestCtx == nil || stream.bodyClosing != 0 {
		c.maybeFinalizeStream(stream)
		return nil
	}
	stream.discarding = nil
	if stream.isReset() || stream.request != requestCtx {
		c.maybeFinalizeStream(stream)
		return nil
	}
	if closeErr != nil {
		return c.abortStream(stream.id, xhttp2.ErrCodeInternal, closeErr)
	}
	return c.sendResponse(stream, requestCtx)
}

// bodyStreamPanicError turns a recovered body stream panic into the
// *ErrBodyStreamWritePanic HTTP/1 reports and logs it: a stream-local
// failure never reaches the connection worker's logger.
func (c *serverConn) bodyStreamPanicError(recovered any) error {
	err := c.protocolContext.BodyStreamPanicError(recovered)
	c.logBodyStreamPanic(err)
	return err
}

func (c *serverConn) logBodyStreamPanic(err error) {
	c.logf("error when serving connection %q<->%q: %v", c.conn.LocalAddr(), c.conn.RemoteAddr(), err)
}

// cancelResponsePump marks a started pump as cut short by the connection and,
// when the body stream's type allows a Close during a Read, closes it from a
// goroutine of its own so that a Read the pump is blocked in returns. The
// Close is the pump's otherwise, and whoever takes it does so under pumpMu.
func (c *serverConn) cancelResponsePump(stream *serverStream) {
	if stream.pumpState != pumpRunning {
		return
	}
	stream.pumpState = pumpStopping
	// Even if the pump has taken the Close already, or its Read can't
	// be interrupted, it may need a user value closed before it returns.
	c.protocolContext.StartUserValueCleanup(stream.request)
	stream.pumpMu.Lock()
	if !stream.pumpClosedReader && c.closeBodyOffLoop(stream, stream.request, true) {
		stream.pumpCloseOwned = true
	}
	stream.pumpMu.Unlock()
}

func acquireResponsePumpBuffer() *responsePumpBuffer {
	if value := responsePumpBufferPool.Get(); value != nil {
		buffer := value.(*responsePumpBuffer) //nolint:forcetypeassert
		if cap(buffer.data) >= defaultMaxFrameSize {
			buffer.data = buffer.data[:defaultMaxFrameSize]
			return buffer
		}
	}
	return &responsePumpBuffer{data: make([]byte, defaultMaxFrameSize)}
}

func releaseResponsePumpBuffer(buffer *responsePumpBuffer) {
	buffer.data = buffer.data[:0]
	responsePumpBufferPool.Put(buffer)
}

// cutPendingWrite ends the pending StreamConn write at the bytes already
// framed; the stream stays open.
func (c *serverConn) cutPendingWrite(stream *serverStream) {
	stream.responseBytes -= int64(len(stream.pendingData))
	stream.pendingData = nil
	stream.pendingWrite.complete(errInterrupted)
	stream.pendingWrite = nil
}

// flushStream writes what the stream may send now; drain keeps going until the
// stream or a window empties. It reports whether the stream yielded with data
// it could still send, which only an incremental stream does.
func (c *serverConn) flushStream(stream *serverStream, drain bool) (bool, error) {
	for {
		if stream.pendingWrite != nil && stream.pendingWrite.isCut() {
			c.cutPendingWrite(stream)
		}
		// The response deadline arrives as a command, which a flush doesn't
		// take: with a peer that reads slowly, the writer can hold one up
		// for as long as there is data to frame. And a deadline that had
		// passed when the response came up has a command still to come.
		if !stream.writeDeadline.IsZero() && !time.Now().Before(stream.writeDeadline) {
			return false, c.abortStream(stream.id, xhttp2.ErrCodeInternal, errWriteTimeout)
		}
		canSendData := len(stream.pendingData) != 0 && !stream.sendClosed()
		if !canSendData {
			break
		}
		// No more than the writer takes at once: a frame a peer allows to
		// be larger would have this loop wait inside it for the writer, past
		// a deadline it only sees between frames.
		amount := c.reserveDataChunk(&stream.streamFlowState, min(len(stream.pendingData), c.maxDataChunk()))
		if amount == 0 {
			// Flow control blocks the stream; the response deadline keeps running.
			return false, nil
		}
		isLast := amount == len(stream.pendingData) && stream.responseState == responseEnding && !stream.responseHasTrailers
		if err := c.framer.WriteData(stream.id, isLast, stream.pendingData[:amount]); err != nil {
			return false, err
		}
		stream.pendingData = stream.pendingData[amount:]
		if stream.pendingWrite != nil {
			stream.pendingWrite.written += amount
		}
		if len(stream.pendingData) == 0 {
			stream.pendingData = nil
			if stream.pendingAck != nil {
				stream.pendingAck <- nil
				stream.pendingAck = nil
			}
			if stream.pendingWrite != nil {
				stream.pendingWrite.complete(nil)
				stream.pendingWrite = nil
			}
		}
		if isLast {
			stream.responseState = responseEnded
			return false, c.finishResponse(stream)
		}
		if !drain {
			return true, nil
		}
	}

	responseComplete := len(stream.pendingData) == 0 && stream.responseState == responseEnding
	if !responseComplete {
		return false, nil
	}
	if !stream.responseHasTrailers {
		if err := c.framer.WriteData(stream.id, true, nil); err != nil {
			return false, err
		}
		stream.responseState = responseEnded
		return false, c.finishResponse(stream)
	}
	encoded, err := c.encodeResponseTrailers(stream)
	if err != nil {
		return false, c.failEncode(stream.id, err)
	}
	if len(encoded) == 0 {
		// None of the announced trailers has a value. The stream ends with
		// an empty DATA frame then: a header block without a field has no
		// room for the table size update the encoder may owe the peer at
		// the start of its next block.
		err = c.framer.WriteData(stream.id, true, nil)
	} else {
		err = c.writeHeaderBlock(stream.id, true, encoded)
	}
	if err != nil {
		return false, err
	}
	stream.responseState = responseEnded
	return false, c.finishResponse(stream)
}

// maxDataChunk is the most a DATA frame of a response carries: what the
// writer takes at once. A connection whose frames go to something else, as a
// test's may, has no such limit.
func (c *serverConn) maxDataChunk() int {
	if c.writer == nil {
		return math.MaxInt
	}
	return c.writer.batchSize
}

func (c *serverConn) encodeResponseTrailers(stream *serverStream) ([]byte, error) {
	return c.encodeTrailerHeaders(&stream.request.Response.Header, c.peerMaxHeaderListSize)
}

// failEncode answers a header encode error: a block the HPACK encoder
// produced must reach the peer, so its failure ends the connection; one
// rejected before it ends the stream.
func (c *serverConn) failEncode(streamID uint32, err error) error {
	if errors.Is(err, errHeaderBlockEncode) {
		return err
	}
	return c.abortStream(streamID, xhttp2.ErrCodeInternal, err)
}

func (c *serverConn) writeHeaderBlock(streamID uint32, endStream bool, block []byte) error {
	return writeHeaderFrames(c.framer, streamID, block, endStream, c.peerMaxFrameSize)
}

func (c *serverConn) finishResponse(stream *serverStream) error {
	c.stopResponseWriteTimeout(stream)
	if stream.pendingAck != nil {
		stream.pendingAck <- nil
		stream.pendingAck = nil
	}
	if stream.pendingWrite != nil {
		stream.pendingWrite.complete(nil)
		stream.pendingWrite = nil
	}
	if stream.streamHandler != nil && !stream.handlerDone {
		if stream.remoteClosed {
			c.closeOnWire(stream)
		}
		return nil
	}
	if !stream.remoteClosed {
		if err := c.framer.WriteRSTStream(stream.id, xhttp2.ErrCodeNo); err != nil {
			return err
		}
		stream.resetSent = true
		stream.remoteClosed = true
		if stream.body != nil {
			stream.body.discardWithError(ErrStreamClosed)
		}
		c.restoreUnconsumedFlow(stream)
	}
	c.closeOnWire(stream)
	c.maybeFinalizeStream(stream)
	return nil
}

// limitedReaderSize is the length an *io.LimitedReader body stream has left,
// when it is non-negative and fits an int.
func limitedReaderSize(reader io.Reader) (int, bool) {
	limited, ok := reader.(*io.LimitedReader)
	if !ok || limited == nil || limited.N < 0 || int64(int(limited.N)) != limited.N {
		return 0, false
	}
	return int(limited.N), true
}

// responseMustNotHaveBody reports whether the response goes out without a
// body: a HEAD request, SkipBody, or a 1xx, 204 or 304 status. The method
// comes from the stream's snapshot, as the request may have been reset for
// the error path or replaced by TimeoutHandler's.
func responseMustNotHaveBody(stream *serverStream, requestCtx *fasthttp.RequestCtx) bool {
	if stream.headRequest || requestCtx.Response.SkipBody {
		return true
	}
	statusCode := requestCtx.Response.StatusCode()
	return statusCode >= 100 && statusCode < 200 || statusCode == 204 || statusCode == 304
}
