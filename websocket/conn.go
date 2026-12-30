package websocket

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// DefaultMaxMessageSize is the message size limit used when MaxMessageSize is zero.
const DefaultMaxMessageSize = 4 << 20

const (
	opContinuation byte = 0
	opText         byte = 1
	opBinary       byte = 2
	opClose        byte = 8
	opPing         byte = 9
	opPong         byte = 10

	maxControlPayload = 125
	maxFrameHeader    = 14
	readChunkSize     = 64 << 10
	writerBufSize     = 1 << minBufBits // A Writer's buffer fills a pool class.
	writeChunkSize    = writerBufSize - maxFrameHeader
	closeTimeout      = 5 * time.Second
	lingerTimeout     = time.Second // How long a peer may be silent after a violation.
)

var (
	errBadMessageType   = errors.New("websocket: invalid message type")
	errBadCloseCode     = errors.New("websocket: invalid close code or reason")
	errWriterClosed     = errors.New("websocket: writer is closed")
	errReaderStale      = errors.New("websocket: reader invalidated by a later Read or Reader")
	errCallbackPanicked = fmt.Errorf("websocket: a ping or pong callback panicked or exited: %w", net.ErrClosed)

	aLongTimeAgo = time.Unix(1, 0)
)

// buffer is a pooled byte slice; the pointer keeps Put from allocating.
type buffer struct{ b []byte }

const (
	minBufBits = 12 // 4 KiB.
	bufClasses = 15 // Up to 64 MiB.
	maxPooled  = 1 << (minBufBits + bufClasses - 1)
)

// bufPools holds buffers in power-of-two size classes.
var bufPools [bufClasses]sync.Pool

// bufClass returns the class whose buffers hold n bytes; bufClasses means n
// is too large to pool.
func bufClass(n int) int {
	if n <= 1<<minBufBits {
		return 0
	}
	return bits.Len(uint(n-1)) - minBufBits // #nosec G115
}

// getBuf returns an empty buffer with room for n bytes.
func getBuf(n int) *buffer {
	i := bufClass(n)
	if i >= bufClasses {
		return &buffer{b: make([]byte, 0, n)}
	}
	if b, ok := bufPools[i].Get().(*buffer); ok {
		return b
	}
	return &buffer{b: make([]byte, 0, 1<<(minBufBits+i))}
}

// putBuf returns b to its class; buffers of other sizes are dropped.
func putBuf(b *buffer) {
	n := cap(b.b)
	if i := bufClass(n); i < bufClasses && n == 1<<(minBufBits+i) {
		b.b = b.b[:0]
		bufPools[i].Put(b)
	}
}

type connConfig struct {
	onPing         func(ctx context.Context, payload []byte)
	onPong         func(ctx context.Context, payload []byte)
	maxMessageSize int
	readTimeout    time.Duration
	writeTimeout   time.Duration
	deflate        deflateConfig
}

// Conn is a WebSocket connection.
//
// Read, Reader and CloseRead must not be called concurrently with each other,
// and a reader from Reader or a writer from Writer is not safe for concurrent
// use; all other methods may be called concurrently. See the package
// documentation for the errors a closed connection reports.
type Conn struct {
	ctx    context.Context //nolint:containedctx // Exposed through Context.
	cancel context.CancelCauseFunc

	r  io.Reader
	nc net.Conn
	vw net.Conn // The TCP or Unix socket under an accepted nc, or nil: written with writev.

	readBuf *buffer
	iov     net.Buffers // Over iovBuf; WriteTo consumes it.
	iovBuf  [2][]byte

	pongCh chan struct{}

	subprotocol string

	rdWatch ctxWatch
	wrWatch ctxWatch

	mr  msgReader
	def deflater
	inf inflater

	cfg connConfig

	pieceSize int // How much of a data frame its first write takes, or 0 for all of it.

	rd frameReader

	readMu  lock
	msgMu   lock
	frameMu lock
	pingMu  lock

	closeMu sync.Mutex
	pongMu  sync.Mutex
	closing sync.WaitGroup // The transport's Close, while it is in progress.

	tlsClosed chan struct{} // Closed once a TLS transport is; nil before hangUp and without TLS. Set under closeMu.

	ctrlBuf [maxFrameHeader + maxControlPayload]byte
	ctrlIn  [maxControlPayload]byte
	hdr     [8]byte
	wh      [maxFrameHeader]byte // Header of a vectored write.

	pingPayload [8]byte

	closeStarted atomic.Bool // Set under frameMu before the Close frame is written; no data frame follows.
	closeSent    atomic.Bool // Set once the Close frame is written.

	reason   atomic.Pointer[CloseError] // The peer's violation or Close frame, set before our answer; closeWith prefers it.
	ncClosed bool                       // The transport was closed; under closeMu. ctx can end before that.

	client  bool
	wrapped bool // The accepted nc is of a type of the caller's: its Close can take its time.
}

func newConn(nc net.Conn, r io.Reader, client bool, subprotocol string, cfg connConfig) *Conn {
	c := &Conn{
		r:           r,
		nc:          nc,
		pongCh:      make(chan struct{}, 1),
		subprotocol: subprotocol,
		readMu:      newLock(),
		msgMu:       newLock(),
		frameMu:     newLock(),
		pingMu:      newLock(),
		cfg:         cfg,
		client:      client,
	}
	if c.cfg.maxMessageSize <= 0 {
		c.cfg.maxMessageSize = DefaultMaxMessageSize
	}
	c.ctx, c.cancel = context.WithCancelCause(context.Background())
	c.rdWatch.c = c
	c.wrWatch.c = c
	c.wrWatch.write = true
	if !client {
		c.vw = vectorWriter(nc)
	}
	c.pieceSize = pieceSize(nc, client)
	return c
}

// unwrapHijacked returns the connection under fasthttp's hijacked conn.
func unwrapHijacked(nc net.Conn) net.Conn {
	if u, ok := nc.(interface{ UnsafeConn() net.Conn }); ok {
		return u.UnsafeConn()
	}
	return nc
}

// rawConn returns the connection under fasthttp's hijacked conn, without the
// server's wrapper for MaxConnsPerIP, which only overrides Close. Nothing else
// is unwrapped: a connection of the caller's keeps its methods.
func rawConn(nc net.Conn) net.Conn {
	if u, ok := nc.(interface{ UnsafeRawConn() net.Conn }); ok {
		return u.UnsafeRawConn()
	}
	return nc
}

// vectorWriter returns the TCP or Unix socket under nc, whose writev sends a
// header and payload at once, or nil.
func vectorWriter(nc net.Conn) net.Conn {
	raw := rawConn(nc)
	switch raw.(type) {
	case *net.TCPConn, *net.UnixConn:
		return raw
	}
	return nil
}

// pieceSize returns how much of a data frame to give nc with the first write, or
// 0 for all of it. Only sockets and TLS, which take a write apart anyway, get a
// large frame in pieces: another transport may hold a few writes of any size, as
// the pipes of fasthttputil do.
func pieceSize(nc net.Conn, client bool) int {
	switch rawConn(nc).(type) {
	case *net.TCPConn, *net.UnixConn, *tls.Conn:
		if client {
			return clientWriteBuf
		}
		return serverWriteBuf
	}
	return 0
}

// Context returns a context that is cancelled when the connection is closed, or
// once the peer was told of a violation. [context.Cause] reports the error that
// closed it.
func (c *Conn) Context() context.Context {
	return c.ctx
}

// Subprotocol returns the negotiated subprotocol, or "" if none was.
func (c *Conn) Subprotocol() string {
	return c.subprotocol
}

func (c *Conn) isClosed() bool {
	return c.closedErr() != nil
}

func (c *Conn) closedErr() error {
	return context.Cause(c.ctx)
}

// reasonErr returns the violation or Close frame of the peer that is ending the
// connection, or nil.
func (c *Conn) reasonErr() error {
	if ce := c.reason.Load(); ce != nil {
		return *ce
	}
	return nil
}

// closeWith ends the connection because of err, or of the peer's violation or
// Close frame if there was one, which explains whatever failed after it, and
// closes the transport. Once our Close frame is out too, that is left to the
// read that got the reason. After a violation it gives the peer time to read
// why: the application learns of the end before that is over, and cleans up.
func (c *Conn) closeWith(err error) {
	reason := c.reasonErr()
	c.cancel(cmp.Or(reason, err))
	if reason == nil || !c.closeSent.Load() {
		c.hangUp()
	}
}

// hangUp closes the transport once, under TLS in the background: awaitClosed waits
// for that.
func (c *Conn) hangUp() {
	c.closeMu.Lock()
	if c.ncClosed {
		c.closeMu.Unlock()
		return
	}
	c.ncClosed = true
	c.closing.Add(1)
	if _, ok := unwrapHijacked(c.nc).(interface{ NetConn() net.Conn }); ok && !c.wrapped {
		c.tlsClosed = make(chan struct{})
	}
	c.closeMu.Unlock()
	c.rdWatch.close()
	c.wrWatch.close()
	_ = c.nc.SetDeadline(aLongTimeAgo) // Ends the calls in progress, should Close take its time.
	if c.wrapped || c.tlsClosed != nil {
		// Saying goodbye to a peer that does not read takes a TLS connection up to
		// closeNotifyTimeout, and five seconds if it is hidden in a wrapped one. Only
		// shutdown waits for the latter.
		go c.closeNC()
	} else {
		c.closeNC()
	}
}

func (c *Conn) closeNC() {
	defer c.closing.Done()
	closeTransport(c.nc)
	if c.tlsClosed != nil {
		close(c.tlsClosed)
	}
}

// awaitClosed waits for a TLS transport that hangUp is closing: close_notify is
// lost if the application exits before it is out. The wait ends when done is
// closed or deadline, if any, has passed, and after closeNotifyTimeout.
func (c *Conn) awaitClosed(done <-chan struct{}, deadline time.Time) {
	c.closeMu.Lock()
	closed := c.tlsClosed
	c.closeMu.Unlock()
	if closed == nil {
		return
	}
	t := time.NewTimer(time.Until(earliest(deadline, time.Now().Add(closeNotifyTimeout))))
	defer t.Stop()
	select {
	case <-closed:
	case <-done:
	case <-t.C:
	}
}

// closeNotifyTimeout only matters to a peer that does not read: a socket with
// room in its buffer takes the alert at once.
const closeNotifyTimeout = 100 * time.Millisecond

// closeTransport closes nc. Under TLS it sends close_notify, as RFC 8446 section
// 6.1 requires, and closes the socket before nc itself: a hijacked nc may stay
// open until the handler returns. tls.Conn gives the alert five seconds, whatever
// deadline is set, so the socket is closed under it if a peer that no longer
// reads holds it up.
func closeTransport(nc net.Conn) {
	inner := unwrapHijacked(nc)
	if tc, ok := inner.(interface{ NetConn() net.Conn }); ok {
		raw := tc.NetConn()
		if cw, ok := inner.(interface{ CloseWrite() error }); ok {
			t := time.AfterFunc(closeNotifyTimeout, func() { _ = raw.Close() })
			// A write that failed has used up a sequence number, so the alert would look
			// forged. tls.Conn then refuses every write, also an empty one. The first
			// one waits for a write the expired deadline cut off. A write that starts
			// only now must not fail on that deadline after the check, so it is lifted
			// and the check repeated; the timer still bounds such a write.
			_, err := inner.Write(nil)
			if err == nil {
				_ = inner.SetWriteDeadline(time.Time{})
				_, err = inner.Write(nil)
			}
			if err == nil {
				_ = cw.CloseWrite()
			}
			t.Stop()
		}
		_ = raw.Close()
	}
	_ = nc.Close()
}

// shutdown closes the connection and waits until no goroutine of this package
// still uses the transport, after which fasthttp may recycle it.
func (c *Conn) shutdown() {
	c.closeWith(net.ErrClosed)
	c.readMu.wait() // Also for the time a read gives the peer after a violation.
	c.frameMu.wait()
	c.closing.Wait()
	// Reads fail before they get to the decompressor from here on.
	c.inf.releaseDecoder()
	c.inf.releaseWindow()
}

// fatal closes the connection after a failed read or write and returns the
// error callers see: ctx's error, a timeout, or StatusAbnormalClosure.
func (c *Conn) fatal(ctx context.Context, err error) error {
	if cerr := ctxErr(ctx); cerr != nil {
		err = cerr
	} else if !isTimeout(err) {
		err = CloseError{Code: StatusAbnormalClosure, Reason: err.Error()}
	}
	c.closeWith(err)
	return c.closedErr()
}

// ctxErr returns ctx's error, or DeadlineExceeded once its deadline passed.
func ctxErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
		return context.DeadlineExceeded
	}
	return nil
}

func isTimeout(err error) bool {
	te, ok := errors.AsType[interface {
		error
		Timeout() bool
	}](err)
	return ok && te.Timeout()
}

// after returns the absolute deadline for timeout, or zero for no bound.
func after(timeout time.Duration) time.Time {
	if timeout <= 0 {
		return time.Time{}
	}
	return time.Now().Add(timeout)
}

// earliest returns the earliest non-zero deadline.
func earliest(deadlines ...time.Time) time.Time {
	var d time.Time
	for _, t := range deadlines {
		if !t.IsZero() && (d.IsZero() || t.Before(d)) {
			d = t
		}
	}
	return d
}

// CloseNow closes the connection without a closing handshake. Once the peer was
// told of a violation, it leaves the transport to the read that found it, which
// closes it when the peer had time to read why; see the package documentation.
func (c *Conn) CloseNow() error {
	c.closeWith(net.ErrClosed)
	c.awaitClosed(nil, time.Time{})
	return nil
}

// Close performs the closing handshake: it sends a Close frame carrying code
// and reason, waits for the peer's Close frame and closes the connection. The
// wait ends at the ctx deadline; without one it lasts at most ReadTimeout, or
// five seconds when that is zero too, and a ping or pong callback running then
// is waited for. Close returns an error only for an invalid code or reason, or
// when the Close frame could not be sent and the connection is still usable.
// Otherwise it returns nil once the connection is closed, whether or not the
// peer answered; context.Cause(c.Context()) tells why.
func (c *Conn) Close(ctx context.Context, code StatusCode, reason string) error {
	if !validCloseCode(code) || len(reason) > maxControlPayload-2 || !utf8.ValidString(reason) {
		return errBadCloseCode
	}
	if !c.closeSent.Load() {
		var buf [maxControlPayload]byte
		sctx, cancel := context.WithTimeout(ctx, closeTimeout)
		err := c.writeControl(sctx, opClose, appendClosePayload(buf[:0], code, reason))
		cancel()
		// Another Close may have sent the frame meanwhile.
		if err != nil && !c.closeSent.Load() && !c.isClosed() {
			return err
		}
	}
	if _, ok := ctx.Deadline(); !ok {
		timeout := c.cfg.readTimeout
		if timeout <= 0 {
			timeout = closeTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	c.readUntilClose(ctx, true)
	c.awaitClosed(ctx.Done(), time.Time{})
	return nil
}

// CloseRead starts a goroutine that reads and handles control frames, so a
// connection used only for writing still answers pings and sees the peer's
// Close frame. It runs until the connection is closed, which cancelling ctx
// does; ReadTimeout does not apply to it. A data message closes the connection
// with [StatusPolicyViolation]. [Conn.Read] and [Conn.Reader] must not be
// called afterwards; use [Conn.Context] to learn when the connection is closed.
func (c *Conn) CloseRead(ctx context.Context) {
	go c.readUntilClose(ctx, false)
}

// readUntilClose handles control frames until the connection ends, discarding
// or refusing data messages, and closes the connection with the result while
// it holds the read lock, so that a waiting Close handles no frame before that.
func (c *Conn) readUntilClose(ctx context.Context, discard bool) {
	err := c.acquire(ctx, c.readMu, time.Time{})
	if err == nil {
		defer c.readMu.release()
		err = c.startRead(ctx, time.Time{})
		defer c.rdWatch.end()
		for err == nil {
			if _, err = c.beginMessage(ctx); err == nil && !discard {
				err = c.fail(ctx, StatusPolicyViolation, "unexpected data message")
			}
		}
	} else if c.reasonErr() != nil {
		select { // Another read found it, and may still wait for the peer.
		case c.readMu <- struct{}{}:
			c.readMu.release()
		case <-ctx.Done():
		}
	}
	_ = c.fatal(ctx, err)
}

// Ping sends a ping and waits for the matching pong. Pongs are only seen while
// another goroutine is in [Conn.Read] or [Conn.Reader], or after
// [Conn.CloseRead]. Only one Ping is in flight at a time.
func (c *Conn) Ping(ctx context.Context) error {
	if err := c.acquire(ctx, c.pingMu, time.Time{}); err != nil {
		return err
	}
	defer c.pingMu.release()
	c.pongMu.Lock()
	binary.BigEndian.PutUint64(c.pingPayload[:], binary.BigEndian.Uint64(c.pingPayload[:])+1)
	select {
	case <-c.pongCh:
	default:
	}
	c.pongMu.Unlock()
	if err := c.writeControl(ctx, opPing, c.pingPayload[:]); err != nil {
		return err
	}
	select {
	case <-c.pongCh:
		return nil
	case <-ctx.Done():
		return c.waitErr(ctx)
	case <-c.ctx.Done():
		return c.closedErr()
	}
}

// waitErr reports why a wait on ctx ended; a closed connection's reason wins.
func (c *Conn) waitErr(ctx context.Context) error {
	return cmp.Or(c.closedErr(), ctx.Err())
}

func (c *Conn) gotPong(p []byte) {
	c.pongMu.Lock()
	if bytes.Equal(p, c.pingPayload[:]) {
		select {
		case c.pongCh <- struct{}{}:
		default:
		}
	}
	c.pongMu.Unlock()
}

// ctxWatch applies a call's deadline to one direction of the transport and
// aborts the call when its context is cancelled. The AfterFunc is kept for the
// next call, which may share the Done channel. Once two channels in a row have
// served one call each, it is stopped with the call instead: cancelling the
// context of a finished call would start a goroutine for it.
type ctxWatch struct {
	c      *Conn
	done   <-chan struct{}
	stop   func() bool
	last   time.Time // The deadline set last, once set is true.
	mu     sync.Mutex
	gen    uint64
	active bool // A call that cancellations may abort is in progress.
	closed bool
	write  bool
	set    bool
	needed bool // The end of done has to abort a call.
	reused bool // More than one call had done.
	single bool // done is new, and the one before it had one call.
}

// setDeadline sets the deadline of its direction, unless it is set already.
func (w *ctxWatch) setDeadline(t time.Time) error {
	if w.set && t.Equal(w.last) {
		return nil
	}
	w.last, w.set = t, true
	if w.write {
		return w.c.nc.SetWriteDeadline(t)
	}
	return w.c.nc.SetReadDeadline(t)
}

// begin arms the watch for a call bounded by ctx and deadline and returns the
// deadline it set; it fails on a closed connection or a done ctx.
func (w *ctxWatch) begin(ctx context.Context, deadline time.Time) (time.Time, error) {
	ctxDeadline, _ := ctx.Deadline()
	deadline = earliest(deadline, ctxDeadline)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return deadline, net.ErrClosed
	}
	if done := ctx.Done(); done == w.done {
		w.reused, w.single = true, false
	} else {
		w.unwatch()
		w.single = w.done != nil && !w.reused
		w.done, w.reused = done, false
		// Only the connection's end ends its own context, and that ends the call
		// by itself. Asking that context for its channel would allocate it.
		w.needed = done != nil && ctx != w.c.ctx
	}
	if w.needed && w.stop == nil {
		gen := w.gen
		w.stop = context.AfterFunc(ctx, func() { w.abort(gen, ctx.Err()) })
	}
	if err := ctx.Err(); err != nil {
		return deadline, err
	}
	w.active = true
	return deadline, w.setDeadline(deadline)
}

// detach leaves the call in progress to deadline t alone: its context does not
// abort it anymore, and if it just did, that is undone.
func (w *ctxWatch) detach(t time.Time) {
	w.mu.Lock()
	if !w.closed {
		w.unwatch()
		_ = w.setDeadline(t)
	}
	w.mu.Unlock()
}

// abort interrupts the call in progress through its deadline; a transport
// that refuses it loses the connection, closed with err.
func (w *ctxWatch) abort(gen uint64, err error) {
	w.mu.Lock()
	refused := w.active && gen == w.gen && w.setDeadline(aLongTimeAgo) != nil
	w.mu.Unlock()
	if refused {
		w.c.closeWith(err)
	}
}

func (w *ctxWatch) end() {
	w.mu.Lock()
	w.active = false
	if w.single {
		w.unwatch()
	}
	w.mu.Unlock()
}

// close ends the watch for good: later calls fail.
func (w *ctxWatch) close() {
	w.mu.Lock()
	w.unwatch()
	w.closed = true
	w.mu.Unlock()
}

// unwatch stops the AfterFunc and makes one that is running stale.
func (w *ctxWatch) unwatch() {
	if w.stop != nil {
		w.stop()
		w.stop = nil
	}
	w.gen++
}

// lock is a mutex whose acquisition can be abandoned when a context ends or
// the connection closes.
type lock chan struct{}

func newLock() lock {
	return make(lock, 1)
}

// acquire takes l, giving up when the connection is closed, ctx ends or
// deadline passes.
func (c *Conn) acquire(ctx context.Context, l lock, deadline time.Time) error {
	if err := c.closedErr(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
		return nil
	default:
	}
	var expired <-chan time.Time
	if !deadline.IsZero() {
		wait := time.Until(deadline)
		if wait <= 0 {
			return os.ErrDeadlineExceeded
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		expired = t.C
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return c.waitErr(ctx)
	case <-c.ctx.Done():
		return c.closedErr()
	case <-expired:
		return os.ErrDeadlineExceeded
	}
}

func (l lock) release() {
	<-l
}

// wait blocks until the holder, if any, releases l.
func (l lock) wait() {
	l <- struct{}{}
	<-l
}
