// SETTINGS, flow control and the return of upload credit.
// Only the connection's owner goroutine touches the connection's state.

package http2

import (
	"errors"
	"fmt"
	"math"

	xhttp2 "golang.org/x/net/http2"
)

// applyDecoderTableSize enforces the advertised HPACK table size once the
// peer acknowledges it. The decoder is readLoop's, and the size applies from
// this point in the frame stream.
func (c *serverConn) applyDecoderTableSize() {
	c.headerDecoder.setMaxTableSize(c.config.maxDecoderTableSize)
}

func (c *serverConn) writeInitialSettings() error {
	settings := []xhttp2.Setting{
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
	windowIncrement := uint32(c.config.connectionWindowSize - defaultInitialWindowSize) // #nosec G115
	if windowIncrement != 0 {
		return c.framer.WriteWindowUpdate(0, windowIncrement)
	}
	return nil
}

func (c *serverConn) processSettings(event *incomingFrame) error {
	if event.ack {
		c.processSettingsAck()
		return nil
	}
	if err := c.applySettings(event.settings); err != nil {
		return err
	}
	return c.framer.WriteSettingsAck()
}

func (c *serverConn) applySettings(settings []xhttp2.Setting) error {
	type finalSettings struct {
		headerTableSize, enablePush, maxConcurrentStreams uint32
		maxFrameSize, maxHeaderListSize                   uint32
		minHeaderTableSize                                uint32
		hasHeaderTableSize, hasEnablePush                 bool
		hasMaxConcurrentStreams                           bool
		hasMaxFrameSize, hasMaxHeaderListSize             bool
	}
	var final finalSettings
	var window initialWindowChange
	noRFC7540Priorities := c.peerNoRFC7540Priorities
	for _, setting := range settings {
		if err := validateSettingValue(setting); err != nil {
			return err
		}
		switch setting.ID {
		case xhttp2.SettingHeaderTableSize:
			if !final.hasHeaderTableSize || setting.Val < final.minHeaderTableSize {
				final.minHeaderTableSize = setting.Val
			}
			final.headerTableSize = setting.Val
			final.hasHeaderTableSize = true
		case xhttp2.SettingEnablePush:
			final.enablePush = setting.Val
			final.hasEnablePush = true
		case xhttp2.SettingMaxConcurrentStreams:
			final.maxConcurrentStreams = setting.Val
			final.hasMaxConcurrentStreams = true
		case xhttp2.SettingInitialWindowSize:
			window.add(c.peerInitialStreamWindow, setting.Val)
		case xhttp2.SettingMaxFrameSize:
			final.maxFrameSize = setting.Val
			final.hasMaxFrameSize = true
		case xhttp2.SettingMaxHeaderListSize:
			final.maxHeaderListSize = setting.Val
			final.hasMaxHeaderListSize = true
		case xhttp2.SettingNoRFC7540Priorities:
			// RFC 9218, Section 2.1: every entry after the first frame, one
			// that a later entry of the same frame takes back as well.
			if c.peerPrioritySettled && setting.Val != c.peerNoRFC7540Priorities {
				return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: SETTINGS_NO_RFC7540_PRIORITIES changed")}
			}
			noRFC7540Priorities = setting.Val
		}
	}
	// The value of the first SETTINGS frame, zero when it has none, is the
	// peer's for the connection.
	c.peerPrioritySettled, c.peerNoRFC7540Priorities = true, noRFC7540Priorities

	if window.set {
		// RFC 9113, Section 6.9.2: the windows of the streams the server
		// may still send on. One it reset or ended is kept while something
		// runs for it, with a window nothing will be sent in.
		for _, stream := range c.streams {
			if !stream.sendClosed() && stream.send.window+window.maxDelta > math.MaxInt32 {
				return &serverError{code: xhttp2.ErrCodeFlowControl, err: errors.New("http2: stream send window overflow")}
			}
		}
		finalDelta := int64(window.value) - c.peerInitialStreamWindow
		for _, stream := range c.streams {
			if !stream.sendClosed() {
				stream.send.window += finalDelta
			}
		}
		c.peerInitialStreamWindow = int64(window.value)
	}
	if final.hasHeaderTableSize {
		// The encoder signals the smallest size as well as the last one
		// (RFC 7541, Section 4.2).
		c.encoder.SetMaxDynamicTableSize(min(final.minHeaderTableSize, c.config.maxEncoderTableSize))
		c.encoder.SetMaxDynamicTableSize(min(final.headerTableSize, c.config.maxEncoderTableSize))
	}
	if final.hasEnablePush {
		c.peerAllowsPush = final.enablePush == 1
	}
	if final.hasMaxConcurrentStreams {
		c.peerMaxConcurrentStreams = final.maxConcurrentStreams
		if err := c.cancelExcessPromises(); err != nil {
			return err
		}
	}
	if final.hasMaxFrameSize {
		c.peerMaxFrameSize = int(final.maxFrameSize)
	}
	if final.hasMaxHeaderListSize {
		c.peerMaxHeaderListSize = uint64(final.maxHeaderListSize)
	}
	// ENABLE_CONNECT_PROTOCOL and NO_RFC7540_PRIORITIES from a client are
	// validated and otherwise ignored.
	return nil
}

// validateSettingValue is the part of a SETTINGS check that depends on the
// value alone; applySettings adds the connection-dependent checks.
func validateSettingValue(setting xhttp2.Setting) error {
	if err := setting.Valid(); err != nil {
		return &serverError{code: errorCode(err), err: err}
	}
	// Valid doesn't check this one.
	if setting.ID == xhttp2.SettingNoRFC7540Priorities && setting.Val > 1 {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: invalid boolean setting")}
	}
	return nil
}

// processSettingsAck enforces the stream window that was relaxed to the
// RFC 9113 default until the peer acknowledged it. readLoop does the same for
// the HPACK table.
func (c *serverConn) processSettingsAck() {
	if c.settingsAcked {
		return
	}
	delta := int64(c.config.streamWindowSize) - c.initialStreamRecvWindow()
	c.settingsAcked = true
	if delta != 0 {
		for _, stream := range c.streams {
			stream.recv.window += delta
		}
	}
}

// initialStreamRecvWindow is the window the peer assumes for a new stream.
func (c *serverConn) initialStreamRecvWindow() int64 {
	window := int64(c.config.streamWindowSize)
	if !c.settingsAcked {
		window = max(window, defaultInitialWindowSize)
	}
	return window
}

// queueCredit adds body to the credit queue; the body's mutex must be held.
func (c *serverConn) queueCredit(body *requestBody) {
	c.creditMu.Lock()
	c.creditQueue = append(c.creditQueue, body)
	c.creditMu.Unlock()
}

// wakeCredit tells the event loop the credit queue has entries; a wake
// already pending covers them.
func (c *serverConn) wakeCredit() {
	select {
	case c.creditWake <- struct{}{}:
	default:
	}
}

// applyQueuedCredit applies every queued body's record. A reader's Close
// drops the rest of the upload and returns all retained credit, as HTTP/1
// drains an unread body; consumed bytes alone return their credit. A record
// for a stream that is gone, reset, already discarded, or that owns another
// body is dropped: the credit was returned when the stream ended.
func (c *serverConn) applyQueuedCredit() error {
	c.creditMu.Lock()
	queue := c.creditQueue
	c.creditQueue = c.creditSpare[:0]
	c.creditMu.Unlock()
	defer func() {
		clear(queue)
		c.creditSpare = queue[:0]
	}()
	for i, body := range queue {
		queue[i] = nil
		consumed, closeRequested := body.takeCredit()
		stream := c.streams[body.streamID]
		if stream == nil || stream.body != body || stream.isReset() {
			continue
		}
		if closeRequested {
			if err := c.discardRequestBody(stream); err != nil {
				return err
			}
			continue
		}
		if stream.requestBodyDiscarded {
			continue
		}
		stream.unconsumedFlow -= int64(consumed)
		if stream.unconsumedFlow < 0 {
			return errors.New("http2: request body flow accounting underflow")
		}
		if err := c.consumeRequestBytes(stream, int64(consumed)); err != nil {
			return err
		}
	}
	return nil
}

// dropQueuedCredit forgets the queued records once the event loop is gone,
// so finished bodies aren't retained.
func (c *serverConn) dropQueuedCredit() {
	c.creditMu.Lock()
	clear(c.creditQueue)
	c.creditQueue = nil
	c.creditMu.Unlock()
	clear(c.creditSpare)
	c.creditSpare = nil
}

func (c *serverConn) consumeRequestBytes(stream *serverStream, amount int64) error {
	if amount <= 0 {
		return nil
	}
	if err := c.consumeConnectionBytes(amount); err != nil {
		return err
	}
	// RFC 9113, Section 5.1: no WINDOW_UPDATE on a stream the peer has closed.
	if stream.remoteClosed {
		return nil
	}
	if increment := stream.recv.consume(amount, int64(c.config.streamWindowSize)); increment != 0 {
		stream.recv.grant(increment)
		return c.framer.WriteWindowUpdate(stream.id, uint32(increment)) // #nosec G115
	}
	return nil
}

func (c *serverConn) consumeConnectionBytes(amount int64) error {
	if amount <= 0 {
		return nil
	}
	if increment := c.recv.consume(amount, int64(c.config.connectionWindowSize)); increment != 0 {
		c.recv.grant(increment)
		return c.framer.WriteWindowUpdate(0, uint32(increment)) // #nosec G115
	}
	return nil
}

func (c *serverConn) restoreConnectionWindow(amount int64) {
	if amount <= 0 {
		return
	}
	c.recv.restore(amount)
	_ = c.framer.WriteWindowUpdate(0, uint32(amount)) // #nosec G115
}

func (c *serverConn) processWindowUpdate(event *incomingFrame) error {
	if event.streamID == 0 {
		if !c.send.credit(event.increment) {
			return &serverError{
				code: xhttp2.ErrCodeFlowControl,
				err:  fmt.Errorf("http2: server connection send window overflow: current=%d increment=%d", c.send.window, event.increment),
			}
		}
		return nil
	}
	stream := c.streams[event.streamID]
	if stream == nil {
		if c.streamIsIdle(event.streamID) {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: window update on idle stream")}
		}
		return nil
	}
	if !stream.resetSent && !stream.send.credit(event.increment) {
		return c.resetStream(stream.id, xhttp2.ErrCodeFlowControl, errors.New("http2: stream send window overflow"))
	}
	return nil
}

func (c *serverConn) restoreUnconsumedFlow(stream *serverStream) {
	stream.requestBodyDiscarded = true
	c.restoreConnectionWindow(stream.unconsumedFlow)
	stream.unconsumedFlow = 0
}
