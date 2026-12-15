package http2

import (
	"errors"
	"io"
	"math"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// writeRequest sends stream's request: the header block, then body (the
// buffered body PrepareRequest selected) or reader (the body stream, bounded
// by RequestBodyReader), then the trailers. keepOpen leaves the request side
// open, for OpenStream. The body stream is closed once the send ends.
func (c *clientConn) writeRequest(
	stream *clientStream,
	body []byte,
	wire wireOnlyFields,
	reader io.Reader,
	keepOpen bool,
	deadline time.Time,
) error {
	req := stream.req
	if len(req.Header.ConnectProtocol()) != 0 {
		enabled, err := c.waitForExtendedConnect(deadline)
		if err != nil {
			if !errors.Is(err, fasthttp.ErrTimeout) {
				// The connection failed before the request reached it.
				c.cancelStream(stream, err, failureConnection)
			}
			return err
		}
		if !enabled {
			return fasthttp.ErrProtocolNotSupported
		}
	}
	hasBody := reader != nil || len(body) != 0
	// Declared trailers keep the last DATA from ending the stream; the
	// trailer section ends it, an empty DATA frame when it turns out empty.
	hasTrailers := !keepOpen && len(req.Header.PeekTrailerKeys()) != 0
	endStream := !keepOpen && !hasBody && !hasTrailers
	if err := c.writeRequestHeaders(stream, endStream, req, wire, deadline); err != nil {
		return err
	}
	// A request that its HEADERS end was closed on this side as they were
	// committed, under the lock that registered the stream: the end of
	// its response finalizes it.
	if keepOpen || endStream {
		return nil
	}
	var err error
	switch {
	case reader != nil:
		err = c.sendRequestStream(stream, reader, !hasTrailers, deadline)
	case hasBody:
		_, err = c.sendData(stream, body, !hasTrailers, deadline, nil)
	}
	if err == nil && hasTrailers {
		err = c.writeRequestTrailers(stream, req, deadline)
	}
	return err
}

// writeRequestTrailers ends the request with its trailer section. An encoded
// block reaches the writer or the connection dies, to keep HPACK in sync.
func (c *clientConn) writeRequestTrailers(stream *clientStream, req *fasthttp.Request, deadline time.Time) error {
	if err := c.lockWrite(deadline, nil); err != nil {
		return err
	}
	c.mu.Lock()
	if err := stream.err; err != nil {
		c.mu.Unlock()
		_ = c.unlockWrite(nil)
		return err
	}
	if stream.remoteClosed {
		c.mu.Unlock()
		_ = c.unlockWrite(nil)
		return errResponseComplete
	}
	maxHeaderListSize := c.peerMaxHeaderListSize
	maxFrameSize := c.peerMaxFrameSize
	c.mu.Unlock()
	block, err := c.encodeRequestTrailers(&req.Header, maxHeaderListSize)
	if err != nil {
		_ = c.unlockWrite(nil)
		return err
	}
	c.mu.Lock()
	stream.localClosed = true
	c.mu.Unlock()
	streamID := stream.id
	if len(block) == 0 {
		// None of the announced trailers has a value. A header block without
		// a field has no room for the table size update the encoder may owe
		// the peer at the start of its next block.
		err = c.framer.WriteData(streamID, true, nil)
	} else {
		err = writeHeaderFrames(c.framer, streamID, block, true, maxFrameSize)
	}
	if err == nil {
		err = c.bufferedWriter.Flush()
	}
	if err = c.finishWrite(err); err != nil {
		return err
	}
	c.mu.Lock()
	c.maybeFinalizeStreamLocked(stream)
	c.mu.Unlock()
	return nil
}

// abandonRequestBodyAndUnlock stops an upload its complete response beat.
// A reset, unlike an early END_STREAM, cannot pass for a shorter body.
func (c *clientConn) abandonRequestBodyAndUnlock(stream *clientStream) {
	if stream.localClosed {
		c.mu.Unlock()
		return
	}
	sendReset := c.resetAllowedLocked(stream)
	stream.localClosed = true
	if sendReset {
		// Queued, as every other reset is: the write slot may be held by
		// another stream's upload for as long as the peer takes to read it,
		// and the caller, whose response is complete, isn't made to wait
		// for it.
		c.queueControlLocked(controlFrame{kind: controlReset, streamID: stream.id, code: xhttp2.ErrCodeCancel})
	}
	c.maybeFinalizeStreamLocked(stream)
	c.mu.Unlock()
}

func (c *clientConn) writeRequestHeaders(
	stream *clientStream,
	endStream bool,
	req *fasthttp.Request,
	wire wireOnlyFields,
	deadline time.Time,
) error {
	if err := c.lockWrite(deadline, nil); err != nil {
		return err
	}
	c.mu.Lock()
	if err := c.refuseHeadersLocked(stream); err != nil {
		c.mu.Unlock()
		_ = c.unlockWrite(nil)
		return err
	}
	maxHeaderListSize := c.peerMaxHeaderListSize
	// A frame that closes a stream on the wire, a queued reset or
	// END_STREAM, goes out before the frame that opens another: the stream
	// it closes gave this one its place among the peer's concurrent
	// streams, and the peer counts it until that frame has arrived. The
	// queue is written in its order, under the slot the control sender
	// writes it under, and before the block is encoded, as a SETTINGS ACK
	// that changes the encoder's table has to be.
	var controls []controlFrame
	if len(c.controls) != 0 {
		controls, c.controls = c.controls, c.openingControls[:0]
		c.controlsInFlight += len(controls)
	}
	c.mu.Unlock()
	// The batch stays counted until it is flushed or the connection has
	// failed, as the control sender's is; settle ends that on every way out.
	settle := func() {
		if len(controls) != 0 {
			c.mu.Lock()
			c.controlsInFlight -= len(controls)
			c.openingControls = controls[:0]
			c.mu.Unlock()
		}
	}
	// giveUp leaves without the request: the controls that were written go
	// out all the same, since nothing else would flush them.
	giveUp := func(cause error) error {
		var flushErr error
		if len(controls) != 0 {
			flushErr = c.bufferedWriter.Flush()
		}
		settle()
		_ = c.finishWrite(flushErr)
		return cause
	}
	if len(controls) != 0 {
		var err error
		for i := 0; i < len(controls) && err == nil; i++ {
			err = c.writeControlFrame(&controls[i])
		}
		if err != nil {
			settle()
			// The connection fails with the write, and the request, which
			// has sent nothing and isn't registered yet, with the
			// connection: it may go to another.
			c.mu.Lock()
			c.failStreamLocked(stream, err, failureConnection)
			c.mu.Unlock()
			return c.finishWrite(err)
		}
		// The writes may have waited for the peer. What has changed since
		// is looked at again before the encoder sees the request: nothing
		// of it is owed to the peer yet.
		c.mu.Lock()
		err = c.refuseHeadersLocked(stream)
		c.mu.Unlock()
		if err == nil && !deadline.IsZero() && !time.Now().Before(deadline) {
			err = fasthttp.ErrTimeout
		}
		if err != nil {
			return giveUp(err)
		}
	}

	// Encoding fails only before it changes the encoder's state.
	block, err := c.encodeRequestHeaders(
		req,
		wire,
		maxHeaderListSize,
		c.config.enableExtendedConnect,
	)
	if err != nil {
		_ = giveUp(err)
		c.mu.Lock()
		c.failStreamLocked(stream, err, failureLocal)
		c.mu.Unlock()
		return err
	}
	err = c.commitRequestHeaders(stream, endStream, block)
	settle()
	return err
}

// commitRequestHeaders writes block and releases the write slot. An encoded
// block reaches the writer or the connection dies, to keep HPACK in sync; IDs
// assigned under the write slot keep wire order equal to ID order.
func (c *clientConn) commitRequestHeaders(stream *clientStream, endStream bool, block []byte) error {
	c.mu.Lock()
	if c.closed {
		// The encoder goes with the connection: the block can be dropped.
		err := c.refuseHeadersLocked(stream)
		c.mu.Unlock()
		_ = c.unlockWrite(nil)
		return err
	}
	if c.goAway && stream.err == nil && c.nextStreamID > c.goAwayLastStreamID {
		// The peer won't process a stream past the one its GOAWAY names, so
		// the request can go to another connection. The streams the GOAWAY
		// let through still encode trailers, so the block goes out like a
		// canceled stream's. A stream within the GOAWAY's range is one the
		// peer may process, with its END_STREAM before any reset, as during
		// a graceful shutdown that names every stream first: it is committed
		// like any other, and how it ends is what the peer says of it.
		c.failStreamLocked(stream, ErrConnectionDraining, failureConnection)
	}
	streamID := c.nextStreamID
	c.nextStreamID += 2
	if c.nextStreamID > math.MaxInt32 {
		c.expired = true
	}
	// A stream that failed during encoding is already finalized without a
	// reset; its HEADERS still go out, followed by RST_STREAM.
	canceled := stream.err != nil
	if !canceled {
		stream.id = streamID
		c.streams[streamID] = stream
		// After registration, not at reservation: the SETTINGS sweep applying
		// INITIAL_WINDOW_SIZE deltas only visits registered streams.
		stream.send.window = c.peerInitialStreamWindow
		stream.requestStarted = true
		stream.localClosed = endStream
		stream.uploadPending = !endStream && !stream.isOpenStream
	}
	maxFrameSize := c.peerMaxFrameSize
	c.mu.Unlock()

	err := writeHeaderFrames(c.framer, streamID, block, endStream, maxFrameSize)
	if err == nil && canceled {
		err = c.framer.WriteRSTStream(streamID, xhttp2.ErrCodeCancel)
	}
	if err == nil {
		err = c.bufferedWriter.Flush()
	}
	if err = c.finishWrite(err); err != nil {
		return err
	}
	if canceled {
		c.mu.Lock()
		err = stream.err
		c.mu.Unlock()
	}
	return err
}

// refuseHeadersLocked fails stream and returns the error when its HEADERS
// can't be sent on c.
func (c *clientConn) refuseHeadersLocked(stream *clientStream) error {
	switch {
	case stream.err != nil:
		return stream.err
	case c.closed:
		c.failStreamLocked(stream, errClientConnClosed, failureConnection)
		return errClientConnClosed
	case c.goAway || c.nextStreamID > math.MaxInt32:
		// Retried on a fresh connection, like the streams a GOAWAY refuses.
		if !c.goAway {
			c.expired = true
		}
		c.failStreamLocked(stream, ErrConnectionDraining, failureConnection)
		return ErrConnectionDraining
	}
	// A limit the peer lowered since the reservation still holds (RFC 9113,
	// Section 5.1.2): the stream is refused here instead of by the peer.
	limit := min(c.config.maxConcurrentStreams, c.peerMaxConcurrentStreams)
	if c.activeStreams-c.activePushStreams > limit && c.openRequestStreamsLocked() >= limit {
		c.failStreamLocked(stream, ErrRefusedStream, failurePeer)
		return ErrRefusedStream
	}
	return nil
}

// openRequestStreamsLocked counts the request streams open on the wire.
func (c *clientConn) openRequestStreamsLocked() uint32 {
	open := uint32(0)
	for _, stream := range c.streams {
		if stream.pushState == pushNone && (!stream.localClosed || !stream.remoteClosed) {
			open++
		}
	}
	return open
}

// requestStreamBuffer is the pooled read buffer for streamed request bodies;
// sendData copies each chunk before returning.
type requestStreamBuffer struct {
	data []byte
}

var requestStreamBufferPool sync.Pool

func acquireRequestStreamBuffer() *requestStreamBuffer {
	if value := requestStreamBufferPool.Get(); value != nil {
		return value.(*requestStreamBuffer) //nolint:forcetypeassert
	}
	return &requestStreamBuffer{data: make([]byte, defaultMaxFrameSize)}
}

func releaseRequestStreamBuffer(buffer *requestStreamBuffer) {
	requestStreamBufferPool.Put(buffer)
}

// expireUploadRead interrupts only a producer Read. A late callback looks up
// the stream by ID, never through a pointer its sender may have given back.
func (c *clientConn) expireUploadRead(streamID uint32) {
	c.mu.Lock()
	stream := c.streams[streamID]
	if stream == nil || !stream.readingBody {
		c.mu.Unlock()
		return
	}
	c.cancelStreamAndUnlock(stream, xhttp2.ErrCodeCancel, fasthttp.ErrTimeout, failureWriteTimeout)
}

// sendRequestStream sends reader as the request body; endStream reports
// whether its end also ends the stream. Only a bare io.EOF completes the body;
// any other error, one wrapping io.EOF included, is the reader's failure.
func (c *clientConn) sendRequestStream(
	stream *clientStream,
	reader io.Reader,
	endStream bool,
	deadline time.Time,
) error {
	bufferOwner := acquireRequestStreamBuffer()
	defer releaseRequestStreamBuffer(bufferOwner)
	buffer := bufferOwner.data
	interruptible := stream.bodyClosesDuringRead
	if interruptible && !stream.callerWriteDeadline {
		streamID := stream.id
		timer := time.AfterFunc(time.Until(deadline), func() { c.expireUploadRead(streamID) })
		defer timer.Stop()
	}
	for {
		c.mu.Lock()
		if err := stream.err; err != nil {
			c.mu.Unlock()
			return err
		}
		if stream.remoteClosed {
			c.mu.Unlock()
			return errResponseComplete
		}
		// No Read is started past the deadline, whether or not one that is
		// in progress can be ended: a Read that returned nothing has sent
		// nothing that would have found the deadline passed.
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			c.mu.Unlock()
			return fasthttp.ErrTimeout
		}
		stream.readingBody = interruptible
		c.mu.Unlock()
		n, readErr := reader.Read(buffer)
		if interruptible {
			c.mu.Lock()
			stream.readingBody = false
			c.mu.Unlock()
		}
		if n > 0 {
			end := readErr == io.EOF
			if _, err := c.sendData(stream, buffer[:n], end && endStream, deadline, nil); err != nil {
				return err
			}
			if end {
				return nil
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			if !endStream {
				return nil
			}
			_, err := c.sendData(stream, nil, true, deadline, nil)
			return err
		}
	}
}

// sendData frames data and reports the bytes whose frames reached the
// connection. A closed cut interrupts it between frames, which a StreamConn
// uses for its deadline and Close; the stream stays usable.
func (c *clientConn) sendData(
	stream *clientStream,
	data []byte,
	endStream bool,
	deadline time.Time,
	cut <-chan struct{},
) (int, error) {
	sent := 0
	for len(data) != 0 || endStream {
		if isClosedChan(cut) {
			return sent, errInterrupted
		}
		if err := c.waitForSendWindow(stream, data, deadline, cut); err != nil {
			return sent, err
		}

		if err := c.lockWrite(deadline, cut); err != nil {
			return sent, err
		}
		framesWritten := 0
		batched := 0
		finished := false
		var streamErr error
		var writeErr error
		for framesWritten < 16 && (len(data) != 0 || endStream) {
			if isClosedChan(cut) {
				streamErr = errInterrupted
				break
			}
			c.mu.Lock()
			if stream.err != nil {
				streamErr = stream.err
				c.mu.Unlock()
				break
			}
			if stream.remoteClosed && !stream.isOpenStream {
				streamErr = errResponseComplete
				c.mu.Unlock()
				break
			}
			if stream.localClosed {
				streamErr = errClientStreamClosed
				c.mu.Unlock()
				break
			}
			amount := c.reserveDataChunk(&stream.streamFlowState, len(data))
			if len(data) != 0 && amount == 0 {
				c.mu.Unlock()
				break
			}
			last := amount == len(data) && endStream
			if last {
				stream.localClosed = true
			}
			c.mu.Unlock()

			writeErr = c.framer.WriteData(stream.id, last, data[:amount])
			if writeErr != nil {
				break
			}
			data = data[amount:]
			batched += amount
			framesWritten++
			if last {
				finished = true
				break
			}
		}
		if framesWritten != 0 && writeErr == nil {
			writeErr = c.bufferedWriter.Flush()
		}
		transportErr := writeErr
		if writeErr = c.finishWrite(writeErr); writeErr != nil {
			if stream.isOpenStream {
				// A StreamConn reports the transport's error, not the
				// request mapping.
				return sent, transportErr
			}
			return sent, writeErr
		}
		sent += batched
		if streamErr != nil {
			return sent, streamErr
		}
		if finished {
			c.mu.Lock()
			c.maybeFinalizeStreamLocked(stream)
			c.mu.Unlock()
			return sent, nil
		}
	}
	return sent, nil
}

func (c *clientConn) waitForSendWindow(stream *clientStream, data []byte, deadline time.Time, cut <-chan struct{}) error {
	for {
		c.mu.Lock()
		if stream.err != nil {
			err := stream.err
			c.mu.Unlock()
			return err
		}
		if stream.localClosed {
			c.mu.Unlock()
			return errClientStreamClosed
		}
		if stream.remoteClosed && !stream.isOpenStream {
			c.mu.Unlock()
			return errResponseComplete
		}
		if len(data) == 0 || c.send.window > 0 && stream.send.window > 0 {
			c.mu.Unlock()
			return nil
		}
		if isClosedChan(cut) {
			c.mu.Unlock()
			return errInterrupted
		}
		notify := c.notify
		c.waiters++
		c.mu.Unlock()
		err := waitForStreamEvent(notify, deadline, cut)
		c.mu.Lock()
		c.waiters--
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

func (c *clientConn) writeControl(write func() error) error {
	// Without a deadline or a cut the wait for the slot can't fail.
	_ = c.lockWrite(time.Time{}, nil)
	err := write()
	if err == nil {
		err = c.bufferedWriter.Flush()
	}
	return c.finishWrite(err)
}

// acquireWrite takes the connection's single write slot. A zero deadline waits
// indefinitely; otherwise the wait is abandoned once the deadline passes so a
// stalled peer cannot make an unrelated stream's timeout ineffective. A closed
// cut abandons it too.
func (c *clientConn) acquireWrite(deadline time.Time, cut <-chan struct{}) error {
	if isClosedChan(cut) {
		return errInterrupted
	}
	var wait time.Duration
	if !deadline.IsZero() {
		if wait = time.Until(deadline); wait <= 0 {
			return fasthttp.ErrTimeout
		}
	}
	slot := c.writeSem
	select {
	case slot <- struct{}{}:
		return nil
	default:
	}
	if deadline.IsZero() {
		select {
		case slot <- struct{}{}:
			return nil
		case <-cut:
			return errInterrupted
		}
	}
	timer := fasthttp.AcquireTimer(wait)
	defer fasthttp.ReleaseTimer(timer)
	select {
	case slot <- struct{}{}:
		return nil
	case <-timer.C:
		return fasthttp.ErrTimeout
	case <-cut:
		return errInterrupted
	}
}

func (c *clientConn) releaseWrite() {
	<-c.writeSem
}

func (c *clientConn) lockWrite(requestDeadline time.Time, cut <-chan struct{}) error {
	if err := c.acquireWrite(requestDeadline, cut); err != nil {
		return err
	}
	// A producer parked on a full queue cannot see its stream die, so it
	// needs a floor; a request deadline is not one, since abandoning a
	// partly queued frame fails the whole connection.
	var producerDeadline time.Time
	if c.config.writeByteTimeout > 0 {
		producerDeadline = time.Now().Add(c.config.writeByteTimeout)
	}
	c.writer.setDeadline(producerDeadline)
	return nil
}

func (c *clientConn) unlockWrite(writeErr error) error {
	c.writer.setDeadline(time.Time{})
	c.releaseWrite()
	if writeErr != nil && isTimeout(writeErr) {
		return fasthttp.ErrTimeout
	}
	return writeErr
}

// finishWrite releases the write slot. A failed write fails c with writeErr,
// the transport's error, and returns it as unlockWrite maps it.
func (c *clientConn) finishWrite(writeErr error) error {
	err := c.unlockWrite(writeErr)
	if err != nil {
		c.fail(writeErr)
	}
	return err
}

func waitForStreamEvent(notify <-chan struct{}, deadline time.Time, cut <-chan struct{}) error {
	if deadline.IsZero() {
		select {
		case <-notify:
			return nil
		case <-cut:
			return errInterrupted
		}
	}
	timer := fasthttp.AcquireTimer(time.Until(deadline))
	defer fasthttp.ReleaseTimer(timer)
	select {
	case <-notify:
		return nil
	case <-timer.C:
		return fasthttp.ErrTimeout
	case <-cut:
		return errInterrupted
	}
}
