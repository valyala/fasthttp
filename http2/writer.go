package http2

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
)

const (
	defaultWriteQueueBatches = 16
	initialBatchCapacity     = 4 << 10
)

// flushWriter is a client connection's output: the Framer writes frames to it
// and the connection flushes them. Tests wrap it.
type flushWriter interface {
	io.Writer
	Flush() error
}

type frameWriteFailure struct {
	err error
}

type frameWriteBatch struct {
	buffer  *frameWriteBuffer
	barrier chan error
}

type frameWriteBuffer struct {
	data []byte
}

// asyncFrameWriter separates connection-state ownership from socket writes: one
// producer batches ordered frame bytes, one goroutine owns net.Conn.Write. It
// knows nothing about streams, flow control, or HPACK.
type asyncFrameWriter struct {
	conn         net.Conn
	batchSize    int
	writeTimeout time.Duration
	queue        chan frameWriteBatch
	space        chan struct{}
	available    chan *frameWriteBuffer
	stop         chan struct{}
	done         chan struct{}
	stopOnce     sync.Once
	failure      atomic.Pointer[frameWriteFailure]
	closing      atomic.Bool

	// sendMu makes queue shutdown atomic with respect to batch transfer. A
	// producer waiting for space never holds it, and physical I/O never uses it.
	sendMu sync.Mutex
	active *frameWriteBuffer // owned exclusively by the producer

	// coalesced joins small batches that queued up during the previous write
	// syscall into the next one. Owned by writeLoop.
	coalesced []byte

	// deadline bounds how long the current producer waits for queue space. Like
	// active it is owned exclusively by whichever goroutine holds the
	// connection's write slot, so it needs no synchronization.
	deadline time.Time
}

func newAsyncFrameWriter(conn net.Conn, batchSize, queueBatches int, writeTimeout time.Duration) *asyncFrameWriter {
	w := &asyncFrameWriter{
		conn:         conn,
		batchSize:    batchSize,
		writeTimeout: writeTimeout,
		queue:        make(chan frameWriteBatch, queueBatches),
		space:        make(chan struct{}, 1),
		available:    make(chan *frameWriteBuffer, queueBatches+2),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	w.active = w.acquireBuffer()
	go w.writeLoop()
	return w
}

// setDeadline records the deadline of the goroutine that currently owns the
// write slot. A zero value waits indefinitely.
func (w *asyncFrameWriter) setDeadline(deadline time.Time) {
	w.deadline = deadline
}

func (w *asyncFrameWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, w.err()
	}
	if err := w.err(); err != nil {
		return 0, err
	}
	if w.closing.Load() {
		return 0, net.ErrClosed
	}

	written := 0
	for len(p) != 0 {
		if w.active == nil {
			w.active = w.acquireBuffer()
		}
		available := w.batchSize - len(w.active.data)
		if available == 0 {
			if err := w.enqueueActive(); err != nil {
				return written, err
			}
			continue
		}
		amount := min(len(p), available)
		if cap(w.active.data)-len(w.active.data) < amount {
			// One jump to the batch limit: letting append double would copy
			// the batch again at every step up to batchSize.
			grown := make([]byte, len(w.active.data), w.batchSize)
			copy(grown, w.active.data)
			w.active.data = grown
		}
		w.active.data = append(w.active.data, p[:amount]...)
		p = p[amount:]
		written += amount
		if len(w.active.data) == w.batchSize {
			if err := w.enqueueActive(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *asyncFrameWriter) Flush() error {
	if err := w.err(); err != nil {
		return err
	}
	if w.closing.Load() {
		return net.ErrClosed
	}
	return w.enqueueActive()
}

func (w *asyncFrameWriter) enqueueActive() error {
	if w.active == nil || len(w.active.data) == 0 {
		return w.err()
	}

	batch := frameWriteBatch{buffer: w.active}
	if err := w.enqueue(batch); err != nil {
		return err
	}
	w.active = nil
	return nil
}

func (w *asyncFrameWriter) enqueue(batch frameWriteBatch) error {
	for {
		w.sendMu.Lock()
		if w.closing.Load() {
			w.sendMu.Unlock()
			if err := w.err(); err != nil {
				return err
			}
			return net.ErrClosed
		}
		select {
		case w.queue <- batch:
			w.sendMu.Unlock()
			return nil
		default:
			w.sendMu.Unlock()
		}
		if err := w.waitSpace(); err != nil {
			return err
		}
	}
}

// waitSpace blocks the producer of a full queue until the write loop takes a
// batch, for at most what is left of the producer's deadline.
func (w *asyncFrameWriter) waitSpace() error {
	var expired <-chan time.Time
	if !w.deadline.IsZero() {
		timer := fasthttp.AcquireTimer(time.Until(w.deadline))
		defer fasthttp.ReleaseTimer(timer)
		expired = timer.C
	}
	select {
	case <-w.space:
		return nil
	case <-w.stop:
		if err := w.err(); err != nil {
			return err
		}
		return net.ErrClosed
	case <-expired:
		// A partly queued frame can't be resumed: the connection dies
		// with it.
		w.fail(errWriteTimeout)
		return errWriteTimeout
	}
}

// closeAndWait transfers the producer's final batch and waits for all accepted
// bytes to reach the connection. timeout is what the whole of that may take,
// each of its waits getting what the ones before it left; zero waits
// indefinitely. The write loop's exit, once everything is written or the
// connection is closed under it, has a timeout of its own.
func (w *asyncFrameWriter) closeAndWait(timeout time.Duration) error {
	// The zero deadline is the wait without a bound.
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		// It bounds Flush's wait for queue space too.
		w.setDeadline(deadline)
		defer w.setDeadline(time.Time{})
	}
	if err := w.Flush(); err != nil && !errors.Is(err, net.ErrClosed) {
		w.abort(err)
		return err
	}

	barrier := make(chan error, 1)
	w.sendMu.Lock()
	if w.closing.Swap(true) {
		w.sendMu.Unlock()
		return w.waitDone(deadline)
	}
	w.sendMu.Unlock()
	if !w.sendWriteBarrier(barrier, deadline) {
		w.recordFailure(errWriteTimeout)
		w.stopOnce.Do(func() { close(w.stop) })
		_ = w.conn.Close()
		// Not a part of the drain, which is over: the write loop's exit
		// from a connection that is closed.
		_ = w.waitDone(deadlineAfter(timeout))
		return w.err()
	}

	if err := w.waitWriteBarrier(barrier, deadline); err != nil {
		w.abort(err)
		return err
	}
	// Everything is written: what is left is the write loop's exit.
	w.stopOnce.Do(func() { close(w.stop) })
	return w.waitDone(deadlineAfter(timeout))
}

// deadlineAfter is the deadline of a wait of at most timeout that starts now;
// the zero one, which is no bound, for a timeout that isn't positive.
func deadlineAfter(timeout time.Duration) time.Time {
	if timeout <= 0 {
		return time.Time{}
	}
	return time.Now().Add(timeout)
}

// sendWriteBarrier queues barrier behind the accepted batches and reports
// whether the queue took it.
func (w *asyncFrameWriter) sendWriteBarrier(barrier chan error, deadline time.Time) bool {
	var expired <-chan time.Time
	if !deadline.IsZero() {
		timer := fasthttp.AcquireTimer(time.Until(deadline))
		defer fasthttp.ReleaseTimer(timer)
		expired = timer.C
	}
	select {
	case w.queue <- frameWriteBatch{barrier: barrier}:
		return true
	case <-w.stop:
		return false
	case <-expired:
		return false
	}
}

// waitWriteBarrier waits for the write loop to reach the barrier, or to exit.
// discardQueued answers the barriers it drains, but one can land in the queue
// after its final pass, and then only done ever fires.
func (w *asyncFrameWriter) waitWriteBarrier(barrier <-chan error, deadline time.Time) error {
	var expired <-chan time.Time
	if !deadline.IsZero() {
		timer := fasthttp.AcquireTimer(time.Until(deadline))
		defer fasthttp.ReleaseTimer(timer)
		expired = timer.C
	}
	select {
	case err := <-barrier:
		return err
	case <-w.done:
		return w.err()
	case <-expired:
		return errWriteTimeout
	}
}

func (w *asyncFrameWriter) waitDone(deadline time.Time) error {
	var expired <-chan time.Time
	if !deadline.IsZero() {
		timer := fasthttp.AcquireTimer(time.Until(deadline))
		defer fasthttp.ReleaseTimer(timer)
		expired = timer.C
	}
	select {
	case <-w.done:
		return w.err()
	case <-expired:
		return errWriteTimeout
	}
}

func (w *asyncFrameWriter) abort(cause error) {
	w.fail(cause)
	<-w.done
}

func (w *asyncFrameWriter) fail(cause error) {
	w.sendMu.Lock()
	w.recordFailure(cause)
	w.closing.Store(true)
	w.stopOnce.Do(func() { close(w.stop) })
	w.sendMu.Unlock()
	_ = w.conn.Close()
}

func (w *asyncFrameWriter) writeLoop() {
	defer func() {
		w.discardQueued()
		close(w.done)
	}()
	var pending []*frameWriteBuffer
	for {
		select {
		case <-w.stop:
			return
		default:
		}
		var batch frameWriteBatch
		select {
		case <-w.stop:
			return
		case batch = <-w.queue:
		}
		// Batches that queued while the previous syscall was in flight go out
		// in one write with this one.
		pending = pending[:0]
		total := 0
		var barrier chan error
	coalesce:
		for {
			select {
			case w.space <- struct{}{}:
			default:
			}
			if batch.barrier != nil {
				barrier = batch.barrier
				break
			}
			pending = append(pending, batch.buffer)
			total += len(batch.buffer.data)
			if total >= w.batchSize {
				break
			}
			select {
			case batch = <-w.queue:
			default:
				break coalesce
			}
		}
		if err := w.writePending(pending); err != nil {
			w.fail(err)
			if barrier != nil {
				barrier <- w.err()
			}
			return
		}
		if barrier != nil {
			barrier <- w.err()
		}
	}
}

func (w *asyncFrameWriter) writePending(pending []*frameWriteBuffer) error {
	defer func() {
		for _, buffer := range pending {
			w.releaseBuffer(buffer)
		}
	}()
	switch len(pending) {
	case 0:
		return nil
	case 1:
		return w.writeAll(pending[0].data)
	}
	// One buffer per write costs a syscall each; under TLS, a record each.
	w.coalesced = w.coalesced[:0]
	for _, buffer := range pending {
		w.coalesced = append(w.coalesced, buffer.data...)
	}
	return w.writeAll(w.coalesced)
}

// writeAll arms the write deadline per attempt and leaves it armed: the next
// write re-arms before touching the connection, and an armed deadline on an
// idle connection does nothing.
func (w *asyncFrameWriter) writeAll(data []byte) error {
	_, err := writeAllTimeout(w.conn, data, w.writeTimeout)
	if err != nil && isTimeout(err) {
		// The stall ends the connection; a deadline error would promise a
		// usable one.
		return errWriteTimeout
	}
	return err
}

func (w *asyncFrameWriter) discardQueued() {
	for {
		select {
		case batch := <-w.queue:
			if batch.buffer != nil {
				w.releaseBuffer(batch.buffer)
			}
			if batch.barrier != nil {
				batch.barrier <- w.err()
			}
		default:
			return
		}
	}
}

func (w *asyncFrameWriter) recordFailure(err error) {
	w.failure.CompareAndSwap(nil, &frameWriteFailure{err: err})
}

func (w *asyncFrameWriter) err() error {
	failure := w.failure.Load()
	if failure == nil {
		return nil
	}
	return failure.err
}

func (w *asyncFrameWriter) acquireBuffer() *frameWriteBuffer {
	select {
	case buffer := <-w.available:
		buffer.data = buffer.data[:0]
		return buffer
	default:
		// A batch holds one burst of frames, often far below batchSize. A
		// recycled buffer keeps what it grew to.
		return &frameWriteBuffer{data: make([]byte, 0, min(w.batchSize, initialBatchCapacity))}
	}
}

func (w *asyncFrameWriter) releaseBuffer(buffer *frameWriteBuffer) {
	buffer.data = buffer.data[:0]
	select {
	case w.available <- buffer:
	default:
	}
}

func writeAllTimeout(conn net.Conn, data []byte, writeTimeout time.Duration) (int, error) {
	written := 0
	for written < len(data) {
		if writeTimeout > 0 {
			if err := conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
				return written, err
			}
		}
		n, err := conn.Write(data[written:])
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrNoProgress
		}
	}
	return written, nil
}

// directFrameWriter writes to the connection before the async writer exists:
// the h2c upgrade response and SETTINGS, and the GOAWAY for inadequate TLS.
type directFrameWriter struct {
	conn    net.Conn
	timeout time.Duration
}

func (w directFrameWriter) Write(data []byte) (int, error) {
	return writeAllTimeout(w.conn, data, w.timeout)
}
