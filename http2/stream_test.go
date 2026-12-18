package http2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

func TestRequestBodyCompactsTinyChunksWithoutLosingData(t *testing.T) {
	body := newRequestBody(nil, 0)
	want := make([]byte, 64<<10)
	for i := range want {
		want[i] = byte(i)
		if err := body.writeOwned([]byte{want[i]}, nil); err != nil {
			t.Fatalf("writeOwned(%d) error: %v", i, err)
		}
	}
	body.complete()
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("ReadAll() error: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("compacted body differs: got %d bytes, want %d", len(got), len(want))
	}
}

func TestRequestBodyDiscardWaitsForTrailerCommit(t *testing.T) {
	// Finalization discards the body before releasing the request the commit
	// writes into.
	body := newRequestBody(nil, 0)
	committing := make(chan struct{})
	finish := make(chan struct{})
	body.setEOFCommit(func() error {
		close(committing)
		<-finish
		return nil
	})
	body.complete()
	readErr := make(chan error, 1)
	go func() {
		_, err := body.Read(make([]byte, 1))
		readErr <- err
	}()
	<-committing
	discarded := make(chan struct{})
	go func() {
		body.discardWithError(ErrStreamClosed)
		close(discarded)
	}()
	select {
	case <-discarded:
		t.Fatal("discardWithError returned during the trailer commit")
	case <-time.After(20 * time.Millisecond):
	}
	close(finish)
	<-discarded
	if err := <-readErr; !errors.Is(err, io.EOF) {
		t.Fatalf("Read() error = %v, want EOF", err)
	}
}

// A stream is the context of its work, and a context's Done returns the same
// channel on every call: the one a caller has from before the stream ended is
// the one it has afterwards. A stream that ended before anybody asked shares
// the closed one.
func TestStreamDoneKeepsItsChannel(t *testing.T) {
	conn := &serverConn{ctx: context.Background()}
	stream := &serverStream{conn: conn}
	before := stream.Done()
	select {
	case <-before:
		t.Fatal("Done is closed before the stream ended")
	default:
	}
	stream.cancel(context.Canceled)
	if after := stream.Done(); after != before {
		t.Fatal("Done returned another channel once the stream had ended")
	}
	select {
	case <-before:
	default:
		t.Fatal("Done isn't closed after the stream ended")
	}
	if err := stream.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Err() = %v, want context.Canceled", err)
	}

	ended := &serverStream{conn: conn}
	ended.cancel(context.Canceled)
	if first, second := ended.Done(), ended.Done(); first != second {
		t.Fatal("Done of a stream that had ended returned two channels")
	}
	select {
	case <-ended.Done():
	default:
		t.Fatal("Done of a stream that had ended isn't closed")
	}
}

// A result the owner posted before it stopped is reported as on the normal
// path: the stream's terminal cause for a stream that is gone.
func TestStreamConnAbandonedWriteReportsTerminalCause(t *testing.T) {
	cause := errors.New("cause")
	conn := &streamConn{stream: &serverStream{cancelCause: cause}}
	write := &streamWrite{result: make(chan streamWriteResult, 1)}
	write.result <- streamWriteResult{n: 1, err: ErrStreamClosed}
	if n, err := conn.abandonedWriteResult(write); n != 1 || !errors.Is(err, cause) {
		t.Fatalf("abandonedWriteResult() = %d, %v; want 1, %v", n, err, cause)
	}
}

func TestStreamConnExpiredWriteDeadlineDoesNotQueueData(t *testing.T) {
	conn := &streamConn{stream: &serverStream{}}
	conn.init(nil)
	if err := conn.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline() error: %v", err)
	}
	if n, err := conn.Write([]byte("data")); n != 0 || !isTimeout(err) {
		t.Fatalf("Write() = %d, %v; want 0, timeout", n, err)
	}
}

func newTestReadState(body *requestBody) *streamConnState {
	state := &streamConnState{}
	state.init(nil)
	state.wakeRead = body.wake
	return state
}

func TestReadUnderDeadlineExpiredKeepsTheStream(t *testing.T) {
	body := newRequestBody(nil, 0)
	state := newTestReadState(body)
	_ = state.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
	buf := make([]byte, 1)
	n, err := state.readUnderDeadline(body, buf)
	if n != 0 || !isTimeout(err) || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("readUnderDeadline() = %d, %v; want 0 and a deadline error", n, err)
	}
	if err := body.writeOwned([]byte("x"), nil); err != nil {
		t.Fatalf("writeOwned() error: %v", err)
	}
	if _, err := state.readUnderDeadline(body, buf); !isTimeout(err) {
		t.Fatalf("readUnderDeadline() past the deadline = %v, want timeout", err)
	}
	_ = state.SetReadDeadline(time.Time{})
	if n, err := state.readUnderDeadline(body, buf); n != 1 || err != nil || buf[0] != 'x' {
		t.Fatalf("readUnderDeadline() after clearing the deadline = %d, %v, %q; want the buffered byte", n, err, buf[:n])
	}
}

// A deadline set while a read is already blocked must still end it.
func TestReadUnderDeadlineSetWhileBlocked(t *testing.T) {
	body := newRequestBody(nil, 0)
	state := newTestReadState(body)
	done := make(chan error, 1)
	go func() {
		_, err := state.readUnderDeadline(body, make([]byte, 1))
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	_ = state.SetReadDeadline(time.Now())
	select {
	case err := <-done:
		if !isTimeout(err) {
			t.Fatalf("readUnderDeadline() error = %v, want timeout", err)
		}
	case <-time.After(2 * time.Second):
		body.complete()
		t.Fatal("a deadline set during the read didn't end it")
	}
}

// A deadline timer that fires before the deadline, as when the wall clock
// steps back under a deadline without a monotonic reading, is armed again.
func TestReadUnderDeadlineTimerFiringEarly(t *testing.T) {
	body := newRequestBody(nil, 0)
	state := newTestReadState(body)
	_ = state.SetReadDeadline(time.Now().Add(time.Hour))
	done := make(chan error, 1)
	go func() {
		_, err := state.readUnderDeadline(body, make([]byte, 1))
		done <- err
	}()
	waitUntil(t, "the read is blocked", func() bool {
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.readDeadline.pending != 0
	})
	// The timer's callback runs in the timer's place, ahead of the deadline.
	state.mu.Lock()
	state.readDeadline.timer.Stop()
	state.mu.Unlock()
	state.expire(&state.readDeadline)
	state.mu.Lock()
	armed := state.readDeadline.timer.Stop()
	state.mu.Unlock()
	if !armed {
		t.Fatal("expire() ahead of the deadline left the timer stopped")
	}
	body.complete()
	if err := <-done; !errors.Is(err, io.EOF) {
		t.Fatalf("readUnderDeadline() error = %v, want io.EOF", err)
	}
}

func TestReadUnderDeadlinePassedDeadline(t *testing.T) {
	body := newRequestBody(nil, 0)
	if err := body.writeOwned([]byte("x"), nil); err != nil {
		t.Fatalf("writeOwned() error: %v", err)
	}
	state := newTestReadState(body)
	_ = state.SetReadDeadline(time.Now().Add(-time.Second))
	if _, err := state.readUnderDeadline(body, make([]byte, 1)); !isTimeout(err) {
		t.Fatalf("readUnderDeadline() error = %v, want timeout", err)
	}
	body.mu.Lock()
	buffered := body.buffered
	body.mu.Unlock()
	if buffered != 1 {
		t.Fatal("a read past its deadline consumed data")
	}
}

// Data arriving as the deadline fires is either read or left for the next read,
// never lost.
func TestReadUnderDeadlineRace(t *testing.T) {
	for range 500 {
		body := newRequestBody(nil, 0)
		state := newTestReadState(body)
		deadline := time.Now().Add(200 * time.Microsecond)
		_ = state.SetReadDeadline(deadline)
		go func() {
			time.Sleep(time.Until(deadline))
			_ = body.writeOwned([]byte("x"), nil)
		}()
		buf := make([]byte, 1)
		n, err := state.readUnderDeadline(body, buf)
		if err != nil {
			if !isTimeout(err) {
				t.Fatalf("readUnderDeadline() error = %v, want timeout", err)
			}
			_ = state.SetReadDeadline(time.Time{})
			n, err = state.readUnderDeadline(body, buf)
		}
		if n != 1 || err != nil || buf[0] != 'x' {
			t.Fatalf("readUnderDeadline() = %d, %v; want the byte", n, err)
		}
	}
}

// timerTestConn is a connection that only takes its streams' timer commands.
func timerTestConn(t *testing.T) *serverConn {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(context.Canceled) })
	return &serverConn{ctx: ctx, commands: make(chan serverCommand, 4)}
}

// A request's read deadline and its response's write deadline allocate
// nothing: the timers stay with the pooled stream.
func TestStreamDeadlinesDoNotAllocate(t *testing.T) {
	conn := timerTestConn(t)
	stream := &serverStream{}
	streamID := uint32(1)
	serve := func() {
		stream.reset(conn, streamID)
		streamID += 2
		stream.readTimeout, stream.writeTimeout = time.Hour, time.Hour
		conn.armRequestReadTimeout(stream)
		conn.armResponseWriteTimeout(stream)
		conn.stopRequestReadTimeout(stream)
		conn.stopResponseWriteTimeout(stream)
	}
	serve() // The stream has its timers from here on.
	if allocs := testing.AllocsPerRun(100, serve); allocs != 0 {
		t.Fatalf("a request's deadlines cost %v allocations, want none", allocs)
	}
}

// A stopped timer serves the stream's next deadline, for the stream it is by
// then. One that fired is not armed again: its function may still be posting
// its command.
func TestStreamTimerReuse(t *testing.T) {
	conn := timerTestConn(t)
	stream := &serverStream{}
	timeoutOf := func(streamID uint32) {
		t.Helper()
		select {
		case command := <-conn.commands:
			if command.kind != serverCommandRequestReadTimeout || command.streamID != streamID {
				t.Fatalf("command %d for stream %d, want the read timeout of stream %d",
					command.kind, command.streamID, streamID)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the timer didn't fire")
		}
	}

	stream.reset(conn, 1)
	stream.readTimeout = time.Hour
	conn.armRequestReadTimeout(stream)
	stopped := stream.readTimer
	conn.stopRequestReadTimeout(stream)

	stream.reset(conn, 3)
	stream.readTimeout = time.Millisecond
	conn.armRequestReadTimeout(stream)
	if stream.readTimer != stopped {
		t.Fatal("the stopped timer wasn't armed again")
	}
	timeoutOf(3)
	fired := stream.readTimer
	conn.stopRequestReadTimeout(stream)

	stream.reset(conn, 5)
	stream.readTimeout = time.Millisecond
	conn.armRequestReadTimeout(stream)
	if stream.readTimer == fired {
		t.Fatal("a timer that fired was armed again")
	}
	timeoutOf(5)
	conn.stopRequestReadTimeout(stream)
}
