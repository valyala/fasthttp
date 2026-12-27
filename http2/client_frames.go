package http2

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

var (
	errDataOnInvalidStream          = errors.New("http2: data on an invalid response stream")
	errResponseStreamWindowExceeded = errors.New("http2: response stream flow-control window exceeded")
	errResponseBodyNotPermitted     = errors.New("http2: response body isn't permitted")
	errResponseBodyTooLong          = errors.New("http2: response body exceeds content-length")
	errResponseBodyTooShort         = fmt.Errorf("http2: response body shorter than content-length: %w", io.ErrUnexpectedEOF)
)

type decodedClientHeaders struct {
	streamID  uint32
	endStream bool
	truncated bool
	fields    []hpack.HeaderField
}

// healthCheckPing is the payload of the ReadIdleTimeout PING.
var healthCheckPing = [8]byte{'f', 'a', 's', 't', 'h', '2', 0, 2}

type clientProbe struct {
	timer *time.Timer
	ping  [8]byte
	sent  bool
}

// probeAfterTimeoutLocked queues one PING behind the reset if the
// connection has been silent since this request went out.
func (c *clientConn) probeAfterTimeoutLocked(stream *clientStream) {
	if stream.remoteClosed || stream.isOpenStream || stream.pushState != pushNone {
		return
	}
	if c.goAway || c.expired || c.probing != nil || c.probeBlocked || stream.id < c.readBeforeStreamID {
		return
	}
	// The stream ID distinguishes this ACK from earlier ones. Bound
	// the wait for the writer separately from the wait for the ACK.
	probe := &clientProbe{ping: [8]byte{'f', 'h', '2', 'r'}}
	binary.BigEndian.PutUint32(probe.ping[4:], stream.id)
	c.probing = probe
	probe.timer = time.AfterFunc(c.config.writeByteTimeout, func() {
		c.failIfProbing(errPingTimeout, probe)
	})
	c.queueControlLocked(controlFrame{kind: controlProbe, ping: probe.ping})
}

func (c *clientConn) ackProbe(ping [8]byte) {
	// Serialize with a pool scan that found c unavailable and is
	// deciding whether to wait for the probe at MaxConns.
	c.pool.mu.Lock()
	c.mu.Lock()
	probe := c.probing
	matched := probe != nil && probe.sent && probe.ping == ping
	if matched {
		probe.timer.Stop()
		c.probing = nil
		c.probeBlocked = true
	}
	c.mu.Unlock()
	c.pool.mu.Unlock()
	if matched {
		c.pool.capacityChanged()
	}
}

func (c *clientConn) readLoop() {
	go c.sendControl()
	healthCheck := c.config.readIdleTimeout > 0
	if healthCheck {
		c.mu.Lock()
		if !c.closed {
			c.healthTimer = time.AfterFunc(c.config.readIdleTimeout, c.checkHealth)
		}
		c.mu.Unlock()
	}
	awaitingFirstFrame := true
	for {
		frame, err := c.frames.readFrame()
		if healthCheck {
			c.lastFrameAt.Store(int64(time.Since(c.created)))
		}
		if err != nil {
			if streamErr, ok := errors.AsType[xhttp2.StreamError](err); ok && !awaitingFirstFrame {
				// The framer read the whole frame, so only its stream fails.
				if err := c.processFramerStreamError(streamErr); err != nil {
					c.fail(err)
					return
				}
				continue
			}
			// A failed writer closes the socket; its cause is the connection's.
			if writerErr := c.writer.err(); writerErr != nil {
				err = writerErr
			}
			c.fail(err)
			return
		}
		if awaitingFirstFrame {
			settings, ok := frame.(*xhttp2.SettingsFrame)
			if !ok || settings.IsAck() {
				c.fail(peerError(xhttp2.ErrCodeProtocol, "http2: server's first frame isn't settings"))
				return
			}
			awaitingFirstFrame = false
		}
		if headers, ok := frame.(*headersFrame); ok {
			if err := c.processDecodedResponseHeaders(headers); err != nil {
				c.fail(err)
				return
			}
			continue
		}
		if err := c.processFrame(frame.(xhttp2.Frame)); err != nil { //nolint:forcetypeassert
			c.fail(err)
			return
		}
	}
}

// checkHealth runs on a timer, not a read deadline, so it never cuts a frame
// short. An idle connection is PINGed and fails if no frame follows in time.
func (c *clientConn) checkHealth() {
	now := time.Since(c.created)
	lastFrame := time.Duration(c.lastFrameAt.Load())
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if c.pingOutstanding {
		waited := now - c.pingSentAt
		switch {
		case lastFrame >= c.pingSentAt:
			c.pingOutstanding = false
		case waited < c.config.pingTimeout:
			c.healthTimer.Reset(c.config.pingTimeout - waited)
			c.mu.Unlock()
			return
		default:
			c.mu.Unlock()
			c.fail(errPingTimeout)
			return
		}
	}
	if idle := now - lastFrame; idle < c.config.readIdleTimeout {
		c.healthTimer.Reset(c.config.readIdleTimeout - idle)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	// Timed from the queuing, after the wait for the write slot, and recorded
	// before the PING can be answered.
	err := c.writeControl(func() error {
		c.mu.Lock()
		c.pingOutstanding = true
		c.pingSentAt = time.Since(c.created)
		c.mu.Unlock()
		return c.framer.WritePing(false, healthCheckPing)
	})
	if err != nil {
		return
	}
	c.mu.Lock()
	if !c.closed {
		c.healthTimer.Reset(c.config.pingTimeout)
	}
	c.mu.Unlock()
}

// processFramerStreamError handles a frame the framer rejected as a stream
// error (RFC 9113, Section 5.4.2).
func (c *clientConn) processFramerStreamError(streamErr xhttp2.StreamError) error {
	c.mu.Lock()
	c.readBeforeStreamID = c.nextStreamID
	stream, idle := c.streamStateLocked(streamErr.StreamID)
	if stream == nil {
		c.mu.Unlock()
		if idle {
			return &peerConnectionError{code: xhttp2.ErrCodeProtocol, err: streamErr}
		}
		return nil
	}
	c.cancelStreamAndUnlock(stream, streamErr.Code, streamErr, failurePeer)
	return nil
}

func (c *clientConn) processFrame(frame xhttp2.Frame) error {
	// HEADERS and DATA record the read under the lock they take to
	// look up the stream. Control frames also show the peer is alive.
	if data, ok := frame.(*xhttp2.DataFrame); ok {
		return c.processResponseData(data)
	}
	c.mu.Lock()
	c.readBeforeStreamID = c.nextStreamID
	c.mu.Unlock()
	switch frame := frame.(type) {
	case *xhttp2.SettingsFrame:
		return c.processSettings(frame)
	case *xhttp2.RSTStreamFrame:
		c.mu.Lock()
		stream, idle := c.streamStateLocked(frame.StreamID)
		if stream == nil {
			c.mu.Unlock()
			if idle {
				return peerError(xhttp2.ErrCodeProtocol, "http2: reset on idle stream")
			}
			return nil
		}
		// StreamError unwraps REFUSED_STREAM to ErrRefusedStream: the peer
		// didn't process the request (RFC 9113, Section 8.7).
		kind := failurePeer
		if frame.ErrCode == xhttp2.ErrCodeRefusedStream {
			kind = failureUnprocessed
		}
		c.failStreamLocked(stream, &StreamError{
			StreamID: frame.StreamID,
			ErrCode:  uint32(frame.ErrCode),
		}, kind)
		c.mu.Unlock()
		return nil
	case *xhttp2.WindowUpdateFrame:
		return c.processWindowUpdate(frame)
	case *xhttp2.PingFrame:
		if !frame.IsAck() {
			c.queueControl(controlFrame{kind: controlPingAck, ping: frame.Data})
		} else if frame.Data != healthCheckPing {
			c.ackProbe(frame.Data)
		}
		return nil
	case *xhttp2.GoAwayFrame:
		return c.processGoAway(frame)
	case *xhttp2.PushPromiseFrame:
		return c.processPushPromise(frame)
	case *xhttp2.PriorityFrame:
		if frame.StreamID == frame.StreamDep {
			c.resetStream(frame.StreamID, xhttp2.ErrCodeProtocol, errors.New("http2: stream depends on itself"), failurePeer)
		}
		return nil
	case *xhttp2.PriorityUpdateFrame:
		return xhttp2.ConnectionError(xhttp2.ErrCodeProtocol)
	default:
		return nil
	}
}

func (c *clientConn) processDecodedResponseHeaders(frame *headersFrame) error {
	streamID := frame.streamID
	endStream := frame.StreamEnded()
	selfDependent := frame.hasPriority && frame.streamDep == streamID
	fieldStorage := acquireIncomingHeaderFields()
	decoded, truncated, invalid, err := c.headerDecoder.decode(
		c.framer,
		streamID,
		frame,
		fieldStorage.fields,
	)
	header := decodedClientHeaders{
		streamID:  streamID,
		endStream: endStream,
		truncated: truncated,
		fields:    decoded,
	}
	event := incomingFrame{fields: decoded, fieldStorage: fieldStorage}
	defer releaseIncomingFrame(&event)
	if err != nil {
		return err
	}
	if invalid != nil {
		return c.rejectHeaderBlock(streamID, xhttp2.ErrCodeProtocol, invalid)
	}
	if selfDependent {
		return c.rejectHeaderBlock(streamID, xhttp2.ErrCodeProtocol, errors.New("http2: stream depends on itself"))
	}
	return c.processResponseHeaders(&header)
}

func (c *clientConn) processSettings(frame *xhttp2.SettingsFrame) error {
	if frame.IsAck() {
		if !c.settingsAcked {
			c.settingsAcked = true
			c.applyDecoderTableSize()
		}
		return nil
	}
	var encoderTableSize, minEncoderTableSize uint32
	var updateEncoderTable, streamLimitChanged bool
	var window initialWindowChange
	c.mu.Lock()
	noRFC7540Priorities := c.peerNoRFC7540Priorities
	for i := range frame.NumSettings() {
		setting := frame.Setting(i)
		if err := setting.Valid(); err != nil {
			c.mu.Unlock()
			return err
		}
		switch setting.ID {
		case xhttp2.SettingHeaderTableSize:
			encoderTableSize = min(setting.Val, c.config.maxEncoderTableSize)
			if !updateEncoderTable || encoderTableSize < minEncoderTableSize {
				minEncoderTableSize = encoderTableSize
			}
			updateEncoderTable = true
		case xhttp2.SettingMaxConcurrentStreams:
			c.peerMaxConcurrentStreams = setting.Val
			streamLimitChanged = true
		case xhttp2.SettingInitialWindowSize:
			window.add(c.peerInitialStreamWindow, setting.Val)
		case xhttp2.SettingMaxFrameSize:
			c.peerMaxFrameSize = int(setting.Val)
		case xhttp2.SettingMaxHeaderListSize:
			c.peerMaxHeaderListSize = uint64(setting.Val)
		case xhttp2.SettingEnableConnectProtocol:
			// RFC 8441, Section 3: not withdrawn once it was sent.
			if c.peerExtendedConnect && setting.Val == 0 {
				c.mu.Unlock()
				return peerError(xhttp2.ErrCodeProtocol, "http2: server withdrew SETTINGS_ENABLE_CONNECT_PROTOCOL")
			}
			c.peerExtendedConnect = setting.Val == 1
		case xhttp2.SettingEnablePush:
			if setting.Val != 0 {
				c.mu.Unlock()
				return peerError(xhttp2.ErrCodeProtocol, "http2: server enabled push")
			}
		case xhttp2.SettingNoRFC7540Priorities:
			if setting.Val > 1 {
				c.mu.Unlock()
				return peerError(xhttp2.ErrCodeProtocol, "http2: invalid SETTINGS_NO_RFC7540_PRIORITIES")
			}
			// RFC 9218, Section 2.1: every entry after the first frame, one
			// that a later entry of the same frame takes back as well.
			if c.receivedSettings && setting.Val != c.peerNoRFC7540Priorities {
				c.mu.Unlock()
				return peerError(xhttp2.ErrCodeProtocol, "http2: SETTINGS_NO_RFC7540_PRIORITIES changed")
			}
			noRFC7540Priorities = setting.Val
		}
	}
	// The value of the first SETTINGS frame, zero when it has none, is the
	// server's for the connection.
	c.peerNoRFC7540Priorities = noRFC7540Priorities
	if window.set {
		// RFC 9113, Section 6.9.2: the windows of the streams a request is
		// still sent on. One that is done sending stays registered while
		// its response is read, with a window nothing will be sent in.
		for _, stream := range c.streams {
			if !stream.localClosed && stream.send.window+window.maxDelta > math.MaxInt32 {
				c.mu.Unlock()
				return peerError(xhttp2.ErrCodeFlowControl, "http2: stream send window overflow")
			}
		}
		delta := int64(window.value) - c.peerInitialStreamWindow
		for _, stream := range c.streams {
			if !stream.localClosed {
				stream.send.window += delta
			}
		}
		c.peerInitialStreamWindow = int64(window.value)
	}
	if !c.receivedSettings && !streamLimitChanged {
		// The assumption made for the time before the server's SETTINGS
		// ends with them: a first frame without the setting leaves it at
		// its initial value, which is no limit (RFC 9113, Section 6.5.2).
		// The configured MaxConcurrentStreams still bounds the streams.
		c.peerMaxConcurrentStreams = math.MaxUint32
		streamLimitChanged = true
	}
	c.receivedSettings = true
	c.signalLocked()
	if streamLimitChanged {
		c.pool.capacityChanged()
	}
	// The encoder's table size changes under the write slot, right before
	// the ACK, so the next block encoded after the ACK carries the update.
	c.queueControlLocked(controlFrame{
		kind:               controlSettingsAck,
		updateEncoderTable: updateEncoderTable,
		minTableSize:       minEncoderTableSize,
		tableSize:          encoderTableSize,
	})
	c.mu.Unlock()
	return nil
}

// applyDecoderTableSize enforces the advertised HPACK table size once the
// peer acknowledges it.
func (c *clientConn) applyDecoderTableSize() {
	c.headerDecoder.setMaxTableSize(c.config.maxDecoderTableSize)
}

func (c *clientConn) waitForExtendedConnect(deadline time.Time) (bool, error) {
	for {
		c.mu.Lock()
		if c.closed {
			err := c.err
			if err == nil {
				err = errClientConnClosed
			}
			c.mu.Unlock()
			return false, err
		}
		if c.receivedSettings {
			enabled := c.peerExtendedConnect
			c.mu.Unlock()
			return enabled, nil
		}
		notify := c.notify
		c.waiters++
		c.mu.Unlock()
		err := waitForStreamEvent(notify, deadline, nil)
		c.mu.Lock()
		c.waiters--
		c.mu.Unlock()
		if err != nil {
			return false, err
		}
	}
}

// Even a late frame on a reset stream counts as a response frame.
func (c *clientConn) receivedHeaderOrDataLocked() {
	c.readBeforeStreamID = c.nextStreamID
	c.probeBlocked = false
}

func (c *clientConn) processResponseHeaders(frame *decodedClientHeaders) error {
	if frame.truncated {
		return c.rejectHeaderBlock(frame.streamID, xhttp2.ErrCodeEnhanceYourCalm, errInvalidResponseHeaders)
	}
	c.mu.Lock()
	c.receivedHeaderOrDataLocked()
	stream := c.streams[frame.streamID]
	if stream == nil {
		_, idle := c.streamStateLocked(frame.streamID)
		c.mu.Unlock()
		if idle {
			return peerError(xhttp2.ErrCodeProtocol, "http2: response headers on idle stream")
		}
		// Closed: the block is decoded, which keeps HPACK in sync, and
		// otherwise ignored (RFC 9113, Section 5.1).
		return nil
	}
	if stream.pushState == pushReserved {
		stream.pushState = pushResponding
	}
	reject := func(cause error) error {
		c.mu.Unlock()
		c.resetStream(frame.streamID, xhttp2.ErrCodeProtocol, cause, failurePeer)
		return nil
	}
	if stream.responseHeader {
		if stream.remoteClosed || !frame.endStream {
			return reject(errors.New("http2: invalid response trailers"))
		}
		if stream.responseBody == nil {
			// Do reports the rejection, so a partial trailer set on resp is
			// covered by its errors-leave-resp-undefined contract.
			if err := populateResponseTrailers(stream.resp, frame.fields); err != nil {
				return reject(err)
			}
		} else {
			// A streaming body applies trailers only when its reader drains,
			// too late to reject the frame.
			if err := populateResponseTrailers(nil, frame.fields); err != nil {
				return reject(err)
			}
			trailers := append([]hpack.HeaderField(nil), frame.fields...)
			response := stream.resp
			stream.responseBody.setEOFCommit(func() error {
				return populateResponseTrailers(response, trailers)
			})
		}
		c.endResponseLocked(stream, nil)
		c.mu.Unlock()
		return nil
	}
	status, err := responseStatus(frame.fields)
	if err != nil {
		return reject(err)
	}
	if status >= 100 && status < 200 {
		if status == 101 || frame.endStream {
			return reject(errors.New("http2: invalid informational response"))
		}
		stream.informationalResponses++
		if stream.informationalResponses > 16 {
			return reject(errors.New("http2: too many informational responses"))
		}
		c.mu.Unlock()
		return nil
	}
	contentLength, err := populateResponse(
		stream.resp,
		frame.fields,
		status,
		c.hc.DisableHeaderNamesNormalizing,
	)
	if err != nil {
		return reject(err)
	}
	stream.statusCode = status
	// A content-length on a response defined to have no content (RFC 9113,
	// Section 8.1.1) or on a 2xx CONNECT response (RFC 9110, Section 9.3.6)
	// says nothing about the DATA that follows.
	if responseHasNoBody(stream) || stream.isTunnel() {
		contentLength = -1
	}
	stream.expectedResponseBytes = contentLength
	stream.responseHeader = true
	stream.resp.ParseNetConn(c.conn)
	if !stream.discardResponseBody && stream.maxResponseBodySize > 0 &&
		contentLength > int64(stream.maxResponseBodySize) {
		c.mu.Unlock()
		c.resetStream(frame.streamID, xhttp2.ErrCodeCancel, fasthttp.ErrBodyTooLarge, failurePeer)
		return nil
	}
	// A 204 or 304 has no body to stream: the response completes at END_STREAM
	// as a buffered one does, with no body stream for the caller to close, as
	// over HTTP/1.
	if stream.isStreaming && !stream.isOpenStream && !stream.isHead && responseHasNoBody(stream) {
		stream.isStreaming = false
	}
	if stream.isStreaming {
		body := newResponseBody(c, stream.id)
		stream.responseBody = body
		if !stream.isOpenStream {
			bodySize := -1
			if contentLength >= 0 {
				bodySize = int(contentLength)
			}
			stream.resp.SetBodyStream(body, bodySize)
		}
	}
	var rejectOpenStream error
	endOpenStream := false
	if stream.isOpenStream {
		if status < 200 || status >= 300 {
			err := fmt.Errorf("http2: extended CONNECT failed with status %d", status)
			stream.err = err
			stream.bodyDone = true
			stream.responseBody.fail(err)
			c.sendResultLocked(stream, clientResult{err: err})
			if frame.endStream {
				// The peer closed its side; END_STREAM closes this one.
				endOpenStream = true
			} else {
				rejectOpenStream = err
			}
		} else {
			if stream.timer != nil {
				stream.timer.Stop()
				stream.timer = nil
			}
			c.sendResultLocked(stream, clientResult{streamConn: newClientStreamConn(c.conn, stream)})
		}
	} else if stream.isStreaming {
		c.maybeSendResponseLocked(stream)
	}
	if frame.endStream {
		c.endResponseLocked(stream, nil)
	}
	c.mu.Unlock()
	if rejectOpenStream != nil {
		c.resetStream(frame.streamID, xhttp2.ErrCodeCancel, rejectOpenStream, failurePeer)
	}
	if endOpenStream {
		c.mu.Lock()
		c.queueControlLocked(controlFrame{kind: controlEndStream, streamID: frame.streamID})
		stream.localClosed = true
		c.maybeFinalizeStreamLocked(stream)
		c.mu.Unlock()
	}
	return nil
}

func (c *clientConn) rejectHeaderBlock(streamID uint32, code xhttp2.ErrCode, cause error) error {
	c.mu.Lock()
	c.receivedHeaderOrDataLocked()
	stream, idle := c.streamStateLocked(streamID)
	c.mu.Unlock()
	if stream != nil {
		c.resetStream(streamID, code, cause, failurePeer)
		return nil
	}
	if idle {
		return &peerConnectionError{
			code: xhttp2.ErrCodeProtocol,
			err:  fmt.Errorf("http2: invalid header block on idle stream: %w", cause),
		}
	}
	return nil
}

// responseHasNoBody reports whether the response is defined to have no
// content. A tunnel's 204 isn't: any 2xx to a CONNECT opens the tunnel (RFC
// 9110, Section 9.3.6), and the DATA that follows is the tunnel's.
func responseHasNoBody(stream *clientStream) bool {
	return stream.isHead || stream.statusCode == 304 || stream.statusCode == 204 && !stream.isTunnel()
}

// isTunnel reports whether s is a successful CONNECT, whose bytes carry no
// length.
func (s *clientStream) isTunnel() bool {
	return s.isConnect && s.statusCode >= 200 && s.statusCode < 300
}

func (c *clientConn) processResponseData(frame *xhttp2.DataFrame) error {
	flowLength := int64(frame.Header().Length)
	data := frame.Data()
	c.mu.Lock()
	c.receivedHeaderOrDataLocked()
	stream := c.streams[frame.StreamID]
	if stream == nil {
		_, idle := c.streamStateLocked(frame.StreamID)
		if idle {
			c.mu.Unlock()
			return peerError(xhttp2.ErrCodeProtocol, "http2: data on idle response stream")
		}
		if !c.recv.debit(flowLength) {
			c.mu.Unlock()
			return errConnectionWindowExceeded()
		}
		c.mu.Unlock()
		// Closed: the frame is ignored (RFC 9113, Section 5.1), but its flow
		// still counts against the connection window.
		c.restoreConnectionWindow(flowLength)
		return nil
	}
	if stream.pushState == pushReserved {
		c.mu.Unlock()
		return peerError(xhttp2.ErrCodeProtocol, "http2: data on reserved push stream")
	}
	if !c.recv.debit(flowLength) {
		c.mu.Unlock()
		return errConnectionWindowExceeded()
	}
	c.recordCreditLocked(0, c.recv.starved(), 0)
	// rejectData returns the frame's flow to the connection and resets the
	// stream; it takes over the lock the caller still holds.
	rejectData := func(code xhttp2.ErrCode, cause error) error {
		c.mu.Unlock()
		c.restoreConnectionWindow(flowLength)
		c.resetStream(frame.StreamID, code, cause, failurePeer)
		return nil
	}
	if !stream.responseHeader || stream.remoteClosed {
		return rejectData(xhttp2.ErrCodeProtocol, errDataOnInvalidStream)
	}
	if !stream.recv.debit(flowLength) {
		return rejectData(xhttp2.ErrCodeFlowControl, errResponseStreamWindowExceeded)
	}
	// What is held back of the stream's own credit is due as well once the
	// peer has no more than that left: a peer that writes before it reads,
	// as this side may be doing too, gets no other.
	if !frame.StreamEnded() {
		c.recordCreditLocked(frame.StreamID, 0, stream.recv.starved())
	}
	if responseHasNoBody(stream) && len(data) != 0 {
		return rejectData(xhttp2.ErrCodeProtocol, errResponseBodyNotPermitted)
	}
	stream.responseBytes += int64(len(data))
	if stream.expectedResponseBytes >= 0 && stream.responseBytes > stream.expectedResponseBytes {
		return rejectData(xhttp2.ErrCodeProtocol, errResponseBodyTooLong)
	}
	// A tunnel's bytes aren't a response body.
	if !stream.discardResponseBody && !stream.isOpenStream && stream.maxResponseBodySize > 0 &&
		stream.responseBytes > int64(stream.maxResponseBodySize) {
		return rejectData(xhttp2.ErrCodeCancel, fasthttp.ErrBodyTooLarge)
	}
	if stream.callerClosed && len(data) != 0 {
		return rejectData(xhttp2.ErrCodeCancel, errClientStreamClosed)
	}
	body := stream.responseBody
	discardBody := stream.discardResponseBody
	isOpenStream := stream.isOpenStream
	if body == nil && !discardBody {
		stream.resp.AppendBody(data)
	}
	ended := frame.StreamEnded()
	c.mu.Unlock()

	switch {
	case discardBody && len(data) != 0:
		c.consumeResponseBytes(frame.StreamID, len(data))
	case body != nil && len(data) != 0:
		if err := body.write(data); err != nil {
			// The reader closed its side meanwhile. A stream that isn't
			// reset for it, an OpenStream one or one this frame ends, still
			// has its padding and END_STREAM accounted for.
			switch {
			case isOpenStream:
				c.closeResponseBody(frame.StreamID, len(data))
			case ended:
				c.consumeResponseBytes(frame.StreamID, len(data))
			default:
				c.closeResponseBody(frame.StreamID, len(data))
				padding := int(flowLength) - len(data)
				if padding > 0 {
					c.restoreConnectionWindow(int64(padding))
				}
				return nil
			}
		}
	case len(data) != 0:
		c.consumeResponseBytes(frame.StreamID, len(data))
	}
	padding := int(flowLength) - len(data)
	if padding > 0 {
		c.consumeResponseBytes(frame.StreamID, padding)
	}
	if ended {
		c.mu.Lock()
		if current := c.streams[frame.StreamID]; current == stream {
			c.endResponseLocked(stream, nil)
		}
		c.mu.Unlock()
	}
	return nil
}

func errConnectionWindowExceeded() error {
	return peerError(xhttp2.ErrCodeFlowControl, "http2: response connection flow-control window exceeded")
}

func (c *clientConn) restoreConnectionWindow(amount int64) {
	if amount <= 0 {
		return
	}
	c.mu.Lock()
	c.recordCreditLocked(0, amount, 0)
	c.mu.Unlock()
}

// recordCreditLocked queues WINDOW_UPDATE increments for sendControl, which
// grants them as it commits them: until then the peer may not spend them.
func (c *clientConn) recordCreditLocked(streamID uint32, connIncrement, streamIncrement int64) {
	if connIncrement == 0 && streamIncrement == 0 {
		return
	}
	c.creditConn += connIncrement
	if streamIncrement != 0 {
		if c.creditStreams == nil {
			c.creditStreams = make(map[uint32]int64)
		}
		c.creditStreams[streamID] += streamIncrement
	}
	c.signalSenderLocked()
}

func (c *clientConn) signalSenderLocked() {
	select {
	case c.senderSignal <- struct{}{}:
	default:
	}
}

type streamCredit struct {
	id        uint32
	increment int64
}

type controlKind uint8

const (
	controlPingAck controlKind = iota
	controlProbe
	controlSettingsAck
	controlReset
	controlEndStream
)

// controlFrame is a frame owed to the peer, written in queue order.
type controlFrame struct {
	kind     controlKind
	streamID uint32
	code     xhttp2.ErrCode
	ping     [8]byte
	// A SETTINGS ACK carries the encoder table size change it acknowledges.
	updateEncoderTable bool
	minTableSize       uint32
	tableSize          uint32
}

// maxQueuedControlFrames bounds the control queue including the batch
// held by the writer (x/net's server constant).
const maxQueuedControlFrames = 10000

// queueControlLocked queues frame for sendControl; c.mu must be held. Past the
// bound, reached when the transport is stalled and the peer keeps sending,
// the frame is dropped and the connection fails with ENHANCE_YOUR_CALM;
// nothing more is queued after that.
func (c *clientConn) queueControlLocked(frame controlFrame) {
	if c.controlOverflow {
		return
	}
	limit := maxQueuedControlFrames
	if c.maxControls != 0 {
		limit = c.maxControls
	}
	if len(c.controls)+c.controlsInFlight >= limit {
		c.controlOverflow = true
		// Not under c.mu, and not from sendControl, which fail waits on.
		go c.fail(errTooManyControlFrames)
		return
	}
	c.controls = append(c.controls, frame)
	c.signalSenderLocked()
}

func (c *clientConn) queueControl(frame controlFrame) {
	c.mu.Lock()
	c.queueControlLocked(frame)
	c.mu.Unlock()
}

func (c *clientConn) queueReset(streamID uint32, code xhttp2.ErrCode) {
	c.queueControl(controlFrame{kind: controlReset, streamID: streamID, code: code})
}

// takeControlsLocked detaches one batch under mu and the write slot.
// Swap both arrays here: while the slot's holder writes the batch, the
// read loop can append to the other array. unlockWrite ends the charge.
func (c *clientConn) takeControlsLocked() []controlFrame {
	batch := c.controls
	if len(batch) != 0 {
		c.controls, c.controlBuf = c.controlBuf, batch[:0]
		c.controlsInFlight = len(batch)
	}
	return batch
}

func (c *clientConn) writeControls(batch []controlFrame) error {
	for i := range batch {
		if err := c.writeControlFrame(&batch[i]); err != nil {
			return err
		}
	}
	return nil
}

func (c *clientConn) writeControlFrame(frame *controlFrame) error {
	switch frame.kind {
	case controlPingAck:
		return c.framer.WritePing(true, frame.ping)
	case controlProbe:
		c.mu.Lock()
		probe := c.probing
		if probe == nil || !probe.timer.Stop() {
			// Closed, or the wait for the write slot already timed out.
			c.mu.Unlock()
			return nil
		}
		// The ACK can arrive before the flush returns.
		probe.sent = true
		probe.timer.Reset(c.config.probeTimeout)
		c.mu.Unlock()
		return c.framer.WritePing(false, frame.ping)
	case controlSettingsAck:
		if frame.updateEncoderTable {
			// The encoder signals the smallest size as well as the last one
			// (RFC 7541, Section 4.2).
			c.encoder.SetMaxDynamicTableSize(frame.minTableSize)
			c.encoder.SetMaxDynamicTableSize(frame.tableSize)
		}
		return c.framer.WriteSettingsAck()
	case controlReset:
		return c.framer.WriteRSTStream(frame.streamID, frame.code)
	case controlEndStream:
		return c.framer.WriteData(frame.streamID, true, nil)
	}
	return nil
}

// sendControl writes the recorded credit and the queued control frames from
// its own goroutine, so the read loop never waits for the write slot. Credit
// is granted under c.mu as it is committed; a stream's increment is dropped
// once the stream is gone or the peer ended its side (RFC 9113, Section 6.9).
// A write failure fails the connection. On its way out it writes the GOAWAY a
// failure recorded.
func (c *clientConn) sendControl() {
	defer close(c.senderDone)
	defer c.writeGoAwayOnExit()
	var pending []streamCredit
	for {
		select {
		case <-c.senderSignal:
		case <-c.done:
			return
		}
		if err := c.lockWrite(time.Time{}, c.done); err != nil {
			return
		}
		c.mu.Lock()
		connIncrement := c.creditConn
		c.creditConn = 0
		c.recv.grant(connIncrement)
		pending = pending[:0]
		for streamID, increment := range c.creditStreams {
			if stream := c.streams[streamID]; stream != nil && !stream.remoteClosed {
				stream.recv.grant(increment)
				pending = append(pending, streamCredit{id: streamID, increment: increment})
			}
		}
		clear(c.creditStreams)
		controls := c.takeControlsLocked()
		c.mu.Unlock()
		var err error
		if connIncrement != 0 {
			err = c.framer.WriteWindowUpdate(0, uint32(connIncrement)) // #nosec G115
		}
		for i := range pending {
			if err != nil {
				break
			}
			err = c.framer.WriteWindowUpdate(pending[i].id, uint32(pending[i].increment)) // #nosec G115
		}
		if err == nil {
			err = c.writeControls(controls)
		}
		if err == nil && (connIncrement != 0 || len(pending) != 0 || len(controls) != 0) {
			err = c.bufferedWriter.Flush()
		}
		transportErr := err
		if err = c.unlockWrite(err); err != nil {
			// fail waits for this goroutine to return.
			go c.fail(transportErr)
			return
		}
	}
}

func (c *clientConn) writeGoAwayOnExit() {
	c.mu.Lock()
	goAway := c.goAwayOnExit
	c.mu.Unlock()
	if goAway != nil {
		c.writeGoAway(goAway.lastStreamID, goAway.code)
	}
}

func (c *clientConn) endResponseLocked(stream *clientStream, responseErr error) {
	if stream.expectedResponseBytes >= 0 && stream.responseBytes != stream.expectedResponseBytes {
		responseErr = errResponseBodyTooShort
	}
	stream.remoteClosed = true
	// A request body still waiting for flow control stops here, and one
	// waiting for its reader where that can be ended.
	c.signalLocked()
	c.interruptRequestBodyLocked(stream)
	if stream.responseBody != nil {
		if responseErr != nil {
			stream.responseBody.fail(responseErr)
		} else {
			stream.responseBody.complete()
		}
	}
	switch {
	case responseErr != nil:
		stream.err = responseErr
		if stream.pushState == pushNone {
			c.sendResultLocked(stream, clientResult{retry: stream.retryClass(failurePeer, responseErr), err: responseErr})
		}
	case stream.pushState != pushNone:
		stream.pushState = pushComplete
	case !stream.isStreaming:
		c.maybeSendResponseLocked(stream)
	}
	c.maybeFinalizeStreamLocked(stream)
}

// maybeSendResponseLocked publishes Do's success once both sides are ready:
// the sender has settled, and the response has headers (streamed) or ended
// (buffered). Either side may get there first; failures needn't wait.
func (c *clientConn) maybeSendResponseLocked(stream *clientStream) {
	if stream.uploadPending || stream.err != nil {
		return
	}
	if stream.remoteClosed || stream.isStreaming && stream.responseHeader {
		c.sendResultLocked(stream, clientResult{})
	}
}

func (c *clientConn) consumeResponseBytes(streamID uint32, amount int) {
	c.mu.Lock()
	connectionIncrement := c.recv.consume(int64(amount), int64(c.config.connectionWindowSize))
	streamIncrement := int64(0)
	if stream := c.streams[streamID]; stream != nil && !stream.remoteClosed {
		streamIncrement = stream.recv.consume(int64(amount), int64(c.config.streamWindowSize))
	}
	c.recordCreditLocked(streamID, connectionIncrement, streamIncrement)
	c.mu.Unlock()
}

func (c *clientConn) closeResponseBody(streamID uint32, discarded int) {
	if discarded > 0 {
		c.consumeResponseBytes(streamID, discarded)
	}
	c.mu.Lock()
	stream := c.streams[streamID]
	remoteOpen := stream != nil && !stream.remoteClosed
	if stream != nil && stream.isOpenStream {
		stream.discardResponseBody = true
		remoteOpen = false
	}
	c.mu.Unlock()
	if remoteOpen {
		c.resetStream(streamID, xhttp2.ErrCodeCancel, errClientStreamClosed, failureLocal)
	}
}

func (c *clientConn) responseBodyDone(streamID uint32) {
	c.mu.Lock()
	if stream := c.streams[streamID]; stream != nil {
		stream.bodyDone = true
		c.maybeFinalizeStreamLocked(stream)
	}
	c.mu.Unlock()
}

func (c *clientConn) processWindowUpdate(frame *xhttp2.WindowUpdateFrame) error {
	c.mu.Lock()
	if frame.StreamID == 0 {
		defer c.mu.Unlock()
		if !c.send.credit(frame.Increment) {
			return &peerConnectionError{code: xhttp2.ErrCodeFlowControl, err: fmt.Errorf(
				"http2: client connection send window overflow: current=%d increment=%d",
				c.send.window,
				frame.Increment,
			)}
		}
		c.signalLocked()
		return nil
	}
	if stream := c.streams[frame.StreamID]; stream != nil {
		if stream.pushState == pushReserved {
			c.mu.Unlock()
			return peerError(xhttp2.ErrCodeProtocol, "http2: window update on reserved push stream")
		}
		if !stream.send.credit(frame.Increment) {
			// RFC 9113, Section 6.9.1: a stream error for a stream's window.
			c.cancelStreamAndUnlock(stream, xhttp2.ErrCodeFlowControl,
				errors.New("http2: stream send window overflow"), failurePeer)
			return nil
		}
		c.signalLocked()
		c.mu.Unlock()
		return nil
	}
	_, idle := c.streamStateLocked(frame.StreamID)
	c.mu.Unlock()
	if idle {
		return peerError(xhttp2.ErrCodeProtocol, "http2: window update on idle stream")
	}
	return nil
}

func (c *clientConn) streamStateLocked(streamID uint32) (stream *clientStream, idle bool) {
	if stream = c.streams[streamID]; stream != nil {
		return stream, false
	}
	if streamID&1 == 1 {
		return nil, streamID >= c.nextStreamID
	}
	return nil, streamID > c.lastPromisedStreamID
}

func (c *clientConn) processGoAway(frame *xhttp2.GoAwayFrame) error {
	c.mu.Lock()
	if c.goAway && frame.LastStreamID > c.goAwayLastStreamID {
		c.mu.Unlock()
		return xhttp2.ConnectionError(xhttp2.ErrCodeProtocol)
	}
	c.goAway = true
	c.goAwayLastStreamID = frame.LastStreamID
	goAwayErr := &GoAwayError{
		LastStreamID: frame.LastStreamID,
		ErrCode:      uint32(frame.ErrCode),
	}
	for _, stream := range c.streams {
		// LastStreamID covers client-initiated streams only, not pushes.
		if stream.pushState == pushNone && stream.id > frame.LastStreamID && !stream.responseHeader {
			c.failStreamLocked(stream, goAwayErr, failureUnprocessed)
		}
	}
	c.signalLocked()
	closeNow := c.activeStreams == 0
	c.mu.Unlock()
	c.pool.capacityChanged()
	if closeNow {
		c.closeIfIdle()
	}
	return nil
}

func (c *clientConn) processPushPromise(frame *xhttp2.PushPromiseFrame) error {
	fieldStorage := acquireIncomingHeaderFields()
	allowIllegalReads := c.framer.AllowIllegalReads
	c.framer.AllowIllegalReads = true
	decoded, truncated, invalid, err := c.headerDecoder.decode(
		c.framer,
		frame.StreamID,
		frame,
		fieldStorage.fields,
	)
	c.framer.AllowIllegalReads = allowIllegalReads
	event := incomingFrame{fields: decoded, fieldStorage: fieldStorage}
	defer releaseIncomingFrame(&event)
	if err != nil {
		return err
	}

	if frame.StreamID&1 == 0 {
		// RFC 9113, Section 6.6: a promise rides a client-initiated stream, so
		// a pushed stream cannot promise another.
		return xhttp2.ConnectionError(xhttp2.ErrCodeProtocol)
	}
	c.mu.Lock()
	parent, idle := c.streamStateLocked(frame.StreamID)
	validID := frame.PromiseID != 0 && frame.PromiseID&1 == 0 && frame.PromiseID > c.lastPromisedStreamID
	if !validID {
		c.mu.Unlock()
		return peerError(xhttp2.ErrCodeProtocol, "http2: invalid promised stream id")
	}
	if idle {
		// RFC 9113, Section 6.6: the parent must be open or half-closed
		// (local).
		c.mu.Unlock()
		return peerError(xhttp2.ErrCodeProtocol, "http2: push promise on idle stream")
	}
	if parent != nil && parent.err == nil && parent.remoteClosed {
		c.mu.Unlock()
		return peerError(xhttp2.ErrCodeProtocol, "http2: push promise on a stream the peer ended")
	}
	c.lastPromisedStreamID = frame.PromiseID
	pushDisabled := c.config.pushHandler == nil
	reject := parent == nil || c.pushesAtLimitLocked()
	c.mu.Unlock()
	if pushDisabled {
		return xhttp2.ConnectionError(xhttp2.ErrCodeProtocol)
	}
	if reject {
		c.queueReset(frame.PromiseID, xhttp2.ErrCodeCancel)
		return nil
	}
	c.finishPushPromise(frame.StreamID, frame.PromiseID, decoded, truncated, invalid)
	return nil
}

// pushesAtLimitLocked reports whether the connection has as many pushes as it
// takes: those still arriving and those whose handler hasn't returned.
func (c *clientConn) pushesAtLimitLocked() bool {
	return c.activePushStreams+c.pushCallbacks >= c.config.maxConcurrentStreams
}

func (c *clientConn) finishPushPromise(
	parentID uint32,
	promisedID uint32,
	decoded []hpack.HeaderField,
	truncated bool,
	invalid error,
) {
	if truncated {
		c.queueReset(promisedID, xhttp2.ErrCodeEnhanceYourCalm)
		return
	}
	if invalid != nil {
		c.queueReset(promisedID, xhttp2.ErrCodeProtocol)
		return
	}

	promised := fasthttp.AcquireRequest()
	if err := populatePromisedRequest(promised, decoded); err != nil {
		fasthttp.ReleaseRequest(promised)
		c.queueReset(promisedID, xhttp2.ErrCodeProtocol)
		return
	}
	c.mu.Lock()
	parent := c.streams[parentID]
	if parent == nil {
		c.mu.Unlock()
		fasthttp.ReleaseRequest(promised)
		c.queueReset(promisedID, xhttp2.ErrCodeCancel)
		return
	}
	if parent.parentRequest == nil || !sameOrigin(parent.parentRequest, promised) {
		// RFC 9113, Section 8.4: the server is only known to be authoritative
		// for the origin the request went to.
		c.mu.Unlock()
		fasthttp.ReleaseRequest(promised)
		c.queueReset(promisedID, xhttp2.ErrCodeProtocol)
		return
	}
	parentCopy := fasthttp.AcquireRequest()
	parent.parentRequest.CopyTo(parentCopy)
	c.mu.Unlock()
	accepted := c.config.pushHandler.Accept(parentCopy, promised)
	fasthttp.ReleaseRequest(parentCopy)
	if !accepted {
		fasthttp.ReleaseRequest(promised)
		c.queueReset(promisedID, xhttp2.ErrCodeCancel)
		return
	}

	response := fasthttp.AcquireResponse()
	c.mu.Lock()
	if c.closed || c.pushesAtLimitLocked() {
		c.mu.Unlock()
		fasthttp.ReleaseRequest(promised)
		fasthttp.ReleaseResponse(response)
		c.queueReset(promisedID, xhttp2.ErrCodeCancel)
		return
	}
	stream := acquireClientStream()
	isHead := promised.Header.IsHead()
	*stream = clientStream{
		id:                  promisedID,
		conn:                c,
		req:                 promised,
		resp:                response,
		requestStarted:      true,
		localClosed:         true,
		bodyDone:            true,
		isHead:              isHead,
		discardResponseBody: isHead,
		streamFlowState: streamFlowState{
			send: sendWindow{window: c.peerInitialStreamWindow},
			recv: recvWindow{window: int64(c.config.streamWindowSize)},
		},
		expectedResponseBytes: -1,
		maxResponseBodySize:   c.responseBodyLimit(false),
		pushState:             pushReserved,
		promisedRequest:       promised,
		callerDone:            true,
		poolable:              true,
	}
	c.streams[stream.id] = stream
	c.activeStreams++
	c.activePushStreams++
	c.idleSeq = 0
	// HostClient.ReadTimeout bounds the promised response as it bounds a
	// requested one; without it the push waits until CloseIdleConnections.
	if readTimeout := c.hc.ReadTimeout; readTimeout > 0 {
		stream.readTimer = time.AfterFunc(readTimeout, func() {
			c.resetStream(promisedID, xhttp2.ErrCodeCancel, fasthttp.ErrTimeout, failureReadTimeout)
		})
	}
	c.mu.Unlock()
}

// cancelUnansweredPushes fails pushes the peer promised but never answered
// when nothing else runs on c, so that it can be closed as idle. The close
// follows at once, so no RST_STREAM is owed and no write slot is waited for.
func (c *clientConn) cancelUnansweredPushes() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.activeStreams == 0 || c.activeStreams != c.activePushStreams {
		return
	}
	for _, stream := range c.streams {
		if stream.responseHeader {
			return
		}
	}
	for _, stream := range c.streams {
		c.failStreamLocked(stream, errClientConnClosed, failureConnection)
	}
}
