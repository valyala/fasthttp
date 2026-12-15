package http2

import "math"

// recvWindow is one direction's receive accounting: the credit the peer may
// still spend, and the consumed bytes not yet announced back to it.
type recvWindow struct {
	window  int64
	pending int64
}

// debit reports whether the peer stayed inside the window. An empty frame
// spends nothing, so it passes a window a SETTINGS reduction left negative.
func (w *recvWindow) debit(length int64) bool {
	if length == 0 {
		return true
	}
	w.window -= length
	return w.window >= 0
}

func (w *recvWindow) restore(amount int64) {
	w.window += amount
}

// consume returns the WINDOW_UPDATE increment the owner must send, or 0. It
// holds credit back only while the peer has more left than is held. The
// window grows by grant once the increment is on its way to the peer.
func (w *recvWindow) consume(amount, windowSize int64) int64 {
	w.pending += amount
	if w.pending < windowSize/2 {
		return w.starved()
	}
	increment := w.pending
	w.pending = 0
	return increment
}

// starved returns the credit held back once the peer has no more left than
// that, or 0. A window needs it after a debit as well: consume decides when
// bytes are read. The streams nobody reads can spend the rest of a
// connection's window afterwards, which leaves the held credit as all that
// a stream somebody does read can be sent with; and a stream whose reader
// writes first, as a tunnel's may, has its window spent by a peer that
// waits for the held part of it.
func (w *recvWindow) starved() int64 {
	if w.pending == 0 || w.pending < w.window {
		return 0
	}
	increment := w.pending
	w.pending = 0
	return increment
}

// grant extends the window by an increment the peer has been told about.
func (w *recvWindow) grant(increment int64) {
	w.window += increment
}

// sendWindow is the credit this side may still spend.
type sendWindow struct {
	window int64
}

// credit adds increment and reports whether the window stays within RFC
// 9113's 2^31-1 bound.
func (w *sendWindow) credit(increment uint32) bool {
	if w.window+int64(increment) > math.MaxInt32 {
		return false
	}
	w.window += int64(increment)
	return true
}

// connFlowState is the flow-control and peer-settings accounting shared by the
// server and client connections. The owner synchronizes it and writes frames.
type connFlowState struct {
	recv recvWindow
	send sendWindow

	peerInitialStreamWindow  int64
	peerMaxFrameSize         int
	peerMaxHeaderListSize    uint64
	peerMaxConcurrentStreams uint32
	receivedSettings         bool
}

// newConnFlowState seeds the RFC 9113 defaults that apply before the peer's
// SETTINGS arrive.
func newConnFlowState(receiveWindow int64) connFlowState {
	return connFlowState{
		recv:                     recvWindow{window: receiveWindow},
		send:                     sendWindow{window: defaultInitialWindowSize},
		peerInitialStreamWindow:  defaultInitialWindowSize,
		peerMaxFrameSize:         defaultMaxFrameSize,
		peerMaxHeaderListSize:    math.MaxUint32,
		peerMaxConcurrentStreams: math.MaxUint32,
	}
}

// reserveDataChunk debits both send windows for the amount it returns. Zero
// with pending data means flow control blocks the stream.
func (f *connFlowState) reserveDataChunk(stream *streamFlowState, dataLen int) int {
	blocked := dataLen == 0 || f.send.window <= 0 || stream.send.window <= 0
	if blocked {
		return 0
	}
	amount := min(dataLen, f.peerMaxFrameSize, int(f.send.window), int(stream.send.window))
	f.send.window -= int64(amount)
	stream.send.window -= int64(amount)
	return amount
}

// streamFlowState is the per-stream window accounting, synchronized like
// connFlowState.
type streamFlowState struct {
	recv recvWindow
	send sendWindow
}

// initialWindowChange is what the SETTINGS_INITIAL_WINDOW_SIZE entries of one
// frame come to for the streams' send windows. Each entry moves every window
// by its difference from the entry before it, so the differences telescope
// from the value at the start of the frame: the largest one finds an
// overflow, and only the last one stays. A frame can repeat the setting
// thousands of times; the streams are visited twice whatever it holds.
type initialWindowChange struct {
	value    uint32
	maxDelta int64
	set      bool
}

// add records an entry; initial is the value at the start of the frame.
func (w *initialWindowChange) add(initial int64, value uint32) {
	if delta := int64(value) - initial; !w.set || delta > w.maxDelta {
		w.maxDelta = delta
	}
	w.value, w.set = value, true
}
