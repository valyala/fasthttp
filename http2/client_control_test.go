package http2

// A request's HEADERS write the control frames that are queued ahead of
// themselves, so that a frame which closes a stream reaches the peer before
// the one that takes its place. These are the ways out of that other than
// sending the request: what was written is flushed, what changed meanwhile
// is looked at again before the encoder sees the request, and a write that
// fails is the connection's failure.

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/protocol"
	xhttp2 "golang.org/x/net/http2"
)

// Pause sendControl at the end of a batch. The next request queues for the
// slot before the sender can take another batch, as in the reset-order test.
func requestBehindPausedControlSender(t *testing.T, hc *fasthttp.HostClient, p *clientPeer, c *clientConn, method string, fail error) <-chan error {
	t.Helper()
	p.sync()
	if err := c.lockWrite(time.Now().Add(time.Second), nil); err != nil {
		t.Fatal(err)
	}
	gate := &pauseAfterFlush{flushWriter: c.bufferedWriter, queued: make(chan struct{}), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	c.bufferedWriter = gate
	_ = c.unlockWrite(nil)
	sendPing := func(n byte) { p.write(func(f *xhttp2.Framer) error { return f.WritePing(false, [8]byte{n}) }) }
	sendPing(41)
	select {
	case <-gate.queued:
	case <-time.After(2 * time.Second):
		t.Fatal("sender did not pause")
	}
	p.until(func(f peerFrame) bool { return f.typ == xhttp2.FramePing && f.ack && f.data[0] == 41 })
	sendPing(42)
	p.write(func(f *xhttp2.Framer) error {
		return f.WriteSettings(xhttp2.Setting{ID: xhttp2.SettingHeaderTableSize, Val: 128})
	})
	waitUntil(t, "PING and SETTINGS ACK queued", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.controls) == 2 })
	next := doAsync(hc, method, "/next", nil, nil)
	waitUntil(t, "request reserved", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.activeStreams == 1 })
	time.Sleep(10 * time.Millisecond)
	if fail != nil {
		c.writer.recordFailure(fail)
	}
	return next
}

// A request that is refused before its header block is encoded, here for its
// method, flushes the acknowledgments it wrote: the control sender has
// nothing left in its queue to flush them for.
func TestRefusedRequestFlushesTheControlsItWrote(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{})
	warm := doAsync(hc, "GET", "/warm", nil, nil)
	p := acceptPeer(t, ln)
	p.writeHeaders(p.nextHeaders().streamID, true, ":status", "200")
	if err := waitResultOf(t, warm); err != nil {
		t.Fatal(err)
	}
	c := poolConns(tr, hc)[0]
	done := requestBehindPausedControlSender(t, hc, p, c, "BAD METHOD", nil)
	if err := waitResultOf(t, done); !errors.Is(err, errInvalidRequestHeaders) {
		t.Fatalf("local error: %v", err)
	}
	select {
	case f := <-p.frames:
		if f.typ != xhttp2.FramePing || !f.ack || f.data[0] != 42 {
			t.Fatalf("unexpected frame %+v", f)
		}
	case <-time.After(250 * time.Millisecond):
		if err := c.lockWrite(time.Now().Add(time.Second), nil); err != nil {
			t.Fatal(err)
		}
		n := 0
		if c.writer.active != nil {
			n = len(c.writer.active.data)
		}
		c.mu.Lock()
		controls, inflight := len(c.controls), c.controlsInFlight
		c.mu.Unlock()
		_ = c.unlockWrite(nil)
		late := p.sync()
		t.Errorf("the peer waited for PING ACK until another write: %d bytes still staged, queue=%d in flight=%d, previous ACKs released by next PING=%d", n, controls, inflight, len(late))
	}
}

// The request has sent nothing of its own when a control frame's write fails
// under it: it fails with the connection, and RetryIfErr hears of it.
func TestControlWriteFailureAheadOfARequestIsTheConnections(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{})
	hc.MaxIdemponentCallAttempts = 2
	var called atomic.Int32
	hc.RetryIfErr = func(*fasthttp.Request, int, error) (bool, bool) { called.Add(1); return false, false }
	warm := doAsync(hc, "GET", "/warm", nil, nil)
	p := acceptPeer(t, ln)
	p.writeHeaders(p.nextHeaders().streamID, true, ":status", "200")
	if err := waitResultOf(t, warm); err != nil {
		t.Fatal(err)
	}
	c := poolConns(tr, hc)[0]
	// Simulate an asynchronous writer failure visible on its next Write.
	failed := errors.New("test transport write failed")
	next := requestBehindPausedControlSender(t, hc, p, c, "GET", failed)
	if err := waitResultOf(t, next); !errors.Is(err, failed) {
		t.Fatalf("unexpected failure: %v", err)
	}
	c.mu.Lock()
	id, flight, closed, active := c.nextStreamID, c.controlsInFlight, c.closed, c.activeStreams
	c.mu.Unlock()
	if !closed || flight != 0 || active != 0 || id != 3 {
		t.Fatalf("closed=%v active=%d next=%d inFlight=%d", closed, active, id, flight)
	}
	if called.Load() == 0 {
		t.Error("transport failure before GET HEADERS did not reach RetryIfErr")
	}
}

// Start in the same state as a request that won the slot ahead of the
// control sender. The normal async writer and the peer use a gated pipe.
func openRequestBehindControls(t *testing.T, c *clientConn, controls int, deadline time.Time) (*clientStream, <-chan error) {
	t.Helper()
	req := new(fasthttp.Request)
	req.Header.SetMethod("POST")
	req.SetRequestURI("http://example.org/task")
	c.mu.Lock()
	c.activeStreams = 1 // as in TestClientCancelAfterHeadersCommitResets, keep idle timer off
	c.controls = make([]controlFrame, controls)
	for i := range c.controls {
		c.controls[i].kind = controlPingAck
	}
	c.mu.Unlock()
	s := c.reserveStream(req, &fasthttp.Response{StreamBody: true}, false, deadline, time.Now(), nil)
	if s == nil {
		t.Fatal("stream not reserved")
	}
	done := make(chan error, 1)
	go func() { done <- c.writeRequestHeaders(s, true, req, wireOnlyFields{}, deadline) }()
	return s, done
}

// The writes of the control frames can wait for the peer past the request's
// deadline. The request has no stream ID and no block encoded then, and none
// of it goes out: a bodyless request's HEADERS are the whole request.
func TestRequestThatExpiresBehindControlsIsNotSent(t *testing.T) {
	c, open, finish := newGatedClientConn(t)
	// Each PING ACK occupies 17 bytes. The last one forces an enqueue
	// against the full queue before the request can touch HPACK.
	count := c.writer.batchSize/17 + 1
	s, done := openRequestBehindControls(t, c, count, time.Now().Add(200*time.Millisecond))
	waitUntil(t, "opening writer blocked on control frame", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.controlsInFlight == count && s.id == 0
	})
	waitUntil(t, "request expired with no ID", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return errors.Is(s.err, fasthttp.ErrTimeout) && s.id == 0
	})
	open()
	if err := waitResultOf(t, done); !errors.Is(err, fasthttp.ErrTimeout) {
		t.Fatal(err)
	}
	frames := finish()
	types := make([]xhttp2.FrameType, 0, len(frames))
	for _, f := range frames {
		types = append(types, f.Header().Type)
	}
	if c.nextStreamID != 1 || len(types) != 0 {
		t.Errorf("POST timed out before HPACK, peer received %v after the controls, nextID=%d, want no HEADERS and nextID=1", types, c.nextStreamID)
	}
}

// The batch counts toward the bound on queued control frames until it is
// flushed, as the control sender's does.
func TestControlsAheadOfARequestStayCountedUntilFlushed(t *testing.T) {
	c, open, finish := newGatedClientConn(t)
	s, done := openRequestBehindControls(t, c, 1, time.Time{})
	waitUntil(t, "HEADERS registered, combined flush blocked", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.streams[1] == s
	})
	c.queueControl(controlFrame{kind: controlPingAck, ping: [8]byte{2}})
	c.mu.Lock()
	pending, inflight := len(c.controls), c.controlsInFlight
	c.mu.Unlock()
	open()
	if err := waitResultOf(t, done); err != nil {
		t.Fatal(err)
	}
	finish()
	if pending != 1 || inflight != 1 {
		t.Errorf("while blocked on Flush: queued=%d in flight=%d, want 1 and 1 as in TestClientDetachedControlBatchIsCounted", pending, inflight)
	}
}

// The graceful GOAWAY still accepts old streams but stops new ones.
// The blocked request hasn't touched HPACK when we process it.
func TestGoAwayBehindControlsRefusesTheRequest(t *testing.T) {
	c, open, finish := newGatedClientConn(t)
	count := c.writer.batchSize/17 + 1
	s, done := openRequestBehindControls(t, c, count, time.Time{})
	waitUntil(t, "opening writer blocked on control frame", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.controlsInFlight == count && s.id == 0
	})
	if err := c.processGoAway(&xhttp2.GoAwayFrame{LastStreamID: 1<<31 - 1}); err != nil {
		t.Fatal(err)
	}
	open()
	err := waitResultOf(t, done)
	frames := finish()
	if result := <-s.result; result.retry != protocol.RetryUnprocessed {
		t.Errorf("retry class %d for HEADERS refused by GOAWAY", result.retry)
	}
	if !errors.Is(err, ErrConnectionDraining) || len(frames) != 0 {
		t.Fatalf("after GOAWAY before HPACK, err=%v, HEADERS/reset frames=%d, nextID=%d", err, len(frames), c.nextStreamID)
	}
}

// A SETTINGS frame can arrive while the writer waits for the controls to
// go out. The request hasn't been encoded yet, so the peer's new limit
// applies to the block it is about to make.
func TestRequestBehindControlsUsesTheNewHeaderListLimit(t *testing.T) {
	c, open, finish := newGatedClientConn(t)
	count := c.writer.batchSize/17 + 1
	s, done := openRequestBehindControls(t, c, count, time.Time{})
	waitUntil(t, "opening writer blocked on control frame", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.controlsInFlight == count && s.id == 0
	})
	var wire bytes.Buffer
	if err := xhttp2.NewFramer(&wire, nil).WriteSettings(xhttp2.Setting{ID: xhttp2.SettingMaxHeaderListSize, Val: 0}); err != nil {
		t.Fatal(err)
	}
	frame, err := xhttp2.NewFramer(nil, &wire).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.processFrame(frame); err != nil {
		t.Fatal(err)
	}
	open()
	err = waitResultOf(t, done)
	frames := finish()
	if err == nil || !strings.Contains(err.Error(), "exceeds peer limit") || len(frames) != 0 || c.nextStreamID != 1 {
		t.Fatalf("request after the limit fell to zero: error %v, frames %v, next ID %d; want a local refusal without an ID", err, frames, c.nextStreamID)
	}
}

// When the combined flush fails, failing the connection may have to wait
// for the pool. The next writer can already take the write slot then. It
// must find the previous batch released, including its reusable storage.
func TestFailedHeaderFlushReleasesControlsBeforeTheWriteSlot(t *testing.T) {
	c, open, _ := newGatedClientConn(t)
	s, done := openRequestBehindControls(t, c, 1, time.Time{})
	waitUntil(t, "the combined flush is blocked", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.streams[1] == s
	})
	c.pool.mu.Lock()
	// As in TestClientDetachedControlBatchIsCounted, the connection is
	// already closed when the blocked writer reports its error.
	c.mu.Lock()
	c.closeLocked()
	c.mu.Unlock()
	failure := errors.New("flush failed")
	c.writer.fail(failure)
	open()
	if err := c.lockWrite(time.Now().Add(time.Second), nil); err != nil {
		c.pool.mu.Unlock()
		t.Fatal(err)
	}
	c.mu.Lock()
	inFlight := c.controlsInFlight
	c.mu.Unlock()
	_ = c.unlockWrite(nil)
	c.pool.mu.Unlock()
	if err := waitResultOf(t, done); !errors.Is(err, failure) {
		t.Fatalf("flush error = %v, want %v", err, failure)
	}
	if inFlight != 0 {
		t.Fatalf("the next writer found %d controls still charged to the previous one", inFlight)
	}
}

// The request has already failed when its writer flushes the controls
// alone. A deadline that expires in that flush mustn't replace the failure.
func TestRequestRefusalStandsThroughControlFlush(t *testing.T) {
	c, open, finish := newGatedClientConn(t)
	open()
	gate := &pauseAfterFlush{flushWriter: c.bufferedWriter, queued: make(chan struct{}), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	c.bufferedWriter = gate
	var req fasthttp.Request
	req.SetRequestURI("http://example.org/")
	req.Header.SetMethod("BAD METHOD")
	c.activeStreams = 1 // keep the test connection from arming its idle timer
	c.controls = []controlFrame{{kind: controlPingAck}}
	s := c.reserveStream(&req, &fasthttp.Response{StreamBody: true}, false, time.Time{}, time.Now(), nil)
	done := make(chan error, 1)
	go func() {
		err := c.writeRequestHeaders(s, true, &req, wireOnlyFields{}, time.Time{})
		c.finishRequestSend(s, err, time.Time{})
		done <- c.waitResult(s, time.Time{}, failureLocal).err
	}()
	select {
	case <-gate.queued:
	case <-time.After(time.Second):
		t.Fatal("control flush didn't start")
	}
	c.expireRequestDeadline(s)
	resume()
	err := waitResultOf(t, done)
	frames := finish()
	if !errors.Is(err, errInvalidRequestHeaders) || len(frames) != 0 {
		t.Fatalf("request failed with %v, frames %v; want the original method error and no HEADERS", err, frames)
	}
}

// A buffered request has no timer of its own. It may take the write slot
// in time and still be waiting for the connection lock at its deadline.
func TestRequestExpiresBeforeHeaderAdmission(t *testing.T) {
	c, open, finish := newGatedClientConn(t)
	open()
	var req fasthttp.Request
	req.SetRequestURI("http://example.org/")
	c.activeStreams = 1
	s := c.reserveStream(&req, &fasthttp.Response{}, false, time.Time{}, time.Now(), nil)
	deadline := time.Now().Add(100 * time.Millisecond)
	c.mu.Lock()
	unlock := sync.OnceFunc(c.mu.Unlock)
	defer unlock()
	done := make(chan error, 1)
	go func() { done <- c.writeRequestHeaders(s, true, &req, wireOnlyFields{}, deadline) }()
	waitUntil(t, "the request took the write slot", func() bool { return len(c.writeSem) == 1 })
	time.Sleep(time.Until(deadline))
	unlock()
	err := waitResultOf(t, done)
	frames := finish()
	if !errors.Is(err, fasthttp.ErrTimeout) || len(frames) != 0 {
		t.Fatalf("deadline before admission: error %v, frames %v; want timeout without HEADERS", err, frames)
	}
}
