package http2

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

type incomingFrameKind uint8

const (
	incomingFrameUnknown incomingFrameKind = iota
	incomingFrameSettings
	incomingFrameHeaders
	incomingFrameData
	incomingFrameRST
	incomingFrameWindowUpdate
	incomingFramePing
	incomingFrameGoAway
	incomingFramePriorityUpdate
	incomingFramePriority
	incomingFrameInvalidPushPromise
	incomingFrameStreamError
)

type incomingFrame struct {
	kind         incomingFrameKind
	streamID     uint32
	endStream    bool
	ack          bool
	truncated    bool
	flowLength   int
	data         []byte
	fields       []hpack.HeaderField
	settings     []xhttp2.Setting
	increment    uint32
	errCode      xhttp2.ErrCode
	lastStreamID uint32
	pingData     [8]byte
	priority     string
	dependency   uint32
	hasPriority  bool
	morePending  bool
	frameType    xhttp2.FrameType
	err          error
	fieldStorage *incomingHeaderFieldStorage
	dataBuffer   *incomingDataBuffer
}

type incomingHeaderFieldStorage struct {
	fields []hpack.HeaderField
}

type incomingDataBuffer struct {
	data []byte
}

type responsePumpBuffer struct {
	data []byte
}

var (
	incomingHeaderFieldsPool sync.Pool
	incomingDataPool         sync.Pool
	responsePumpBufferPool   sync.Pool
)

// initialHeaderFields is the capacity header field storage starts with.
const initialHeaderFields = 8

// Storage that grew past these isn't pooled.
const (
	maxPooledHeaderFields = 128
	maxPooledDataBytes    = 1 << 20
)

var (
	shutdownPingData = [8]byte{'f', 'a', 's', 't', 'h', '2', 'g', 'o'}
	strContinue      = []byte("100-continue")
)

var (
	errDataOnHalfClosedStream    = errors.New("http2: data on half-closed remote stream")
	errStreamRecvWindowExceeded  = errors.New("http2: stream receive window exceeded")
	errRequestBodyLengthMismatch = errors.New("http2: request body exceeds content-length")
	errBufferedBodyLimit         = errors.New("http2: connection buffered request body limit exceeded")
	errShutdownBeforePreface     = errors.New("http2: server shut down before the client preface")
	errPeerClosedBeforePreface   = errors.New("http2: peer closed before the client preface")
	errTooManyPrioritizedStreams = errors.New("http2: prioritized idle streams and open streams exceed the concurrent stream limit")
	errFrameOnReservedStream     = errors.New("http2: client frame on a reserved stream")
	errRequestHeaderTooLarge     = errors.New("http2: request header list exceeds MaxHeaderListSize")
	errHijackWithoutResponse     = errors.New("http2: handler hijacked the request without a response")
	errPromiseOverPeerLimit      = errors.New("http2: the peer lowered its stream limit below the promised stream")
)

type serverCommandKind uint8

const (
	serverCommandUnknown serverCommandKind = iota
	serverCommandHandlerDone
	serverCommandInformational
	serverCommandResponseData
	serverCommandResponseEOF
	serverCommandResponsePumpDone
	serverCommandStreamHandlerDone
	serverCommandPush
	serverCommandCloseRead
	serverCommandRequestReadTimeout
	serverCommandCancelStream
	serverCommandResponseWriteTimeout
	serverCommandInterruptWrite
	serverCommandJobDone
	// serverCommandContextReleased reports that a RequestCtx which was still
	// in use when the stream was done with it has been released.
	serverCommandContextReleased
	// serverCommandBodyClosed reports that the Close of a response body
	// stream, run on a goroutine of its own, has returned.
	serverCommandBodyClosed
	// serverCommandInspect runs inspect on the owner; tests read owner state
	// through it.
	serverCommandInspect
)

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

type serverCommand struct {
	kind       serverCommandKind
	streamID   uint32
	generation uint32
	requestCtx *fasthttp.RequestCtx
	statusCode int
	header     *fasthttp.ResponseHeader
	data       []byte
	write      *streamWrite
	err        error
	result     chan error
	target     string
	pushOpts   *fasthttp.PushOptions
	inspect    func(*serverConn)
	// stream is the stream of a command that outlives its place in the
	// stream table.
	stream *serverStream
}

// fail reports err through whichever completion path the command carries.
func (c *serverCommand) fail(err error) {
	switch {
	case c.write != nil:
		c.write.complete(err)
	case c.result != nil:
		c.result <- err
	}
}

type serverError struct {
	code xhttp2.ErrCode
	err  error
}

func (e *serverError) Error() string {
	return e.err.Error()
}

func (e *serverError) Unwrap() error {
	return e.err
}

type serverConn struct {
	connFlowState
	headerEncoder

	protocolContext *fasthttp.ProtocolServerContext
	server          *fasthttp.Server
	config          serverConfig
	conn            net.Conn
	ctx             context.Context //nolint:containedctx
	cancel          context.CancelCauseFunc
	framer          *xhttp2.Framer
	frames          *frameReader
	idleWorkers     []*streamWorker
	allWorkers      []*streamWorker
	headerDecoder   *headerCodec
	writer          *asyncFrameWriter

	events    chan incomingFrame
	commands  chan serverCommand
	ownerDone chan struct{}
	// creditQueue holds the request bodies with credit the event loop hasn't
	// applied (consumed bytes, a reader's Close); a body is queued once until
	// the loop takes its record. creditWake is sent to without blocking. The
	// loop detaches the queue under creditMu and releases it before any body
	// mutex or the writer; producers take a body's mutex, then creditMu.
	creditMu    sync.Mutex
	creditQueue []*requestBody
	creditSpare []*requestBody
	creditWake  chan struct{}
	// readDone is closed when readLoop exits; readFailed records a read error
	// the event loop acted on, goAwaySent a GOAWAY it wrote. Both decide
	// whether the exit drains the peer's input before Close.
	readDone   chan struct{}
	readFailed bool
	goAwaySent bool
	workers    sync.WaitGroup
	// readDeadlineMu orders the reader's header-block deadline against the
	// serving goroutine's interruption of the reader, which readInterrupted
	// makes final.
	readDeadlineMu  sync.Mutex
	readInterrupted bool

	streams map[uint32]*serverStream
	// openStreams counts client streams open on the wire, the quantity
	// SETTINGS_MAX_CONCURRENT_STREAMS bounds; runningJobs and jobQueue bound
	// what runs for streams, as a stream the peer reset keeps its job: a
	// handler, then the pump of its response body, then what still uses its
	// RequestCtx when the stream is over, a body writer or the closing of
	// its user values.
	openStreams  uint32
	runningJobs  uint32
	jobQueue     []*serverStream
	jobQueueHead int
	// contextReleased is reportContextReleased, held as a value so that
	// handing it out for a stream allocates nothing.
	contextReleased func(fasthttp.ProtocolStream)
	flushQueue      []uint32
	flushBuckets    [maxUrgency + 1][]uint32
	// incrementalCursor is, per urgency, the stream whose incremental
	// response sent a frame last.
	incrementalCursor [maxUrgency + 1]uint32
	// pendingHandlers counts the handlers a flush waits for: those started
	// since the last write-off that haven't reported back. handlerGen tells
	// them from the written-off ones, whose completions set flushSoon: output
	// is buffered that the pending handlers will add nothing to, so the flush
	// stops waiting for them.
	pendingHandlers int
	handlerGen      uint32
	flushSoon       bool
	cycleTime       time.Time
	// idleSince is when the last stream closed; idleRearm asks the event
	// loop to measure the idle timeout from it. lastWorkerReap bounds how
	// often parked workers are reaped on a busy connection; workerReapTimer
	// reaps them on a silent one, armed for the oldest parked worker.
	idleSince          time.Time
	idleRearm          bool
	lastWorkerReap     time.Time
	workerReapTimer    *time.Timer
	workerReapArmed    bool
	lastClientStreamID uint32
	lastProcessedID    uint32
	isGoingAway        bool
	peerGoingAway      bool
	peerGoAwayLastID   uint32
	isDraining         bool
	// shutdownTimer bounds the wait for the drain PING's ACK by pingTimeout.
	shutdownTimer *time.Timer

	peerAllowsPush bool
	// peerNoRFC7540Priorities is the peer's SETTINGS_NO_RFC7540_PRIORITIES,
	// which its first SETTINGS frame settles.
	peerNoRFC7540Priorities uint32
	peerPrioritySettled     bool
	// settingsAcked is set once the peer acknowledged this server's SETTINGS;
	// until then it may still use the defaults (RFC 9113, Section 6.5.3).
	settingsAcked bool

	bufferedRequestBytes int64
	nextPushStreamID     uint32
	activePushes         uint32
	// pushWork counts the pushes whose work isn't over, past the stream's
	// end on the wire: what activePushes counts.
	pushWork                uint32
	priorityUpdates         map[uint32]priority
	priorityPrunedThroughID uint32
	// closedClientStreams records, per recently closed stream, whether this
	// server reset it; later frames on such a stream are ignored (RFC 9113,
	// Section 5.1).
	closedClientStreams      map[uint32]bool
	closedClientStreamOrder  []uint32
	closedClientStreamCursor int
	rapidResetWindowStart    time.Time
	rapidResetCount          uint32
}

// ServeConn serves a connection that speaks HTTP/2 from its first byte.
func (h *serverHandler) ServeConn(ctx *fasthttp.ProtocolServerContext, c net.Conn) error {
	conn := newServerConn(ctx, c, &h.config)
	return conn.serve(nil)
}

func newServerConn(protocolContext *fasthttp.ProtocolServerContext, c net.Conn, config *serverConfig) *serverConn {
	ctx, cancel := context.WithCancelCause(context.Background())
	conn := &serverConn{
		protocolContext:     protocolContext,
		server:              protocolContext.Server(),
		config:              *config,
		conn:                c,
		ctx:                 ctx,
		cancel:              cancel,
		ownerDone:           make(chan struct{}),
		streams:             make(map[uint32]*serverStream),
		connFlowState:       newConnFlowState(int64(config.connectionWindowSize)),
		peerAllowsPush:      true,
		nextPushStreamID:    2,
		priorityUpdates:     make(map[uint32]priority),
		closedClientStreams: make(map[uint32]bool),
	}
	conn.initHeaderEncoder(config.maxEncoderTableSize)
	conn.contextReleased = conn.reportContextReleased
	return conn
}

func (c *serverConn) initQueues() {
	if c.events != nil {
		return
	}
	maxCommands := min(int(c.config.maxConcurrentStreams)*2+32, maxQueuedCommands)
	c.events = make(chan incomingFrame, 64)
	c.commands = make(chan serverCommand, maxCommands)
	c.creditWake = make(chan struct{}, 1)
}

func (c *serverConn) serve(upgrade *serverUpgrade) (retErr error) {
	defer func() {
		c.cancel(retErr)
		c.failPendingStreams(retErr)
		c.stopStreamWorkers()
		c.releaseAllStreams()
		c.workers.Wait()
		c.dropQueuedCredit()
		graceful := c.goAwaySent && !c.readFailed
		if c.writer != nil {
			if err := c.writer.closeAndWait(c.config.pingTimeout); err != nil {
				graceful = false
				if retErr == nil {
					retErr = err
				}
			}
		}
		if graceful {
			c.drainBeforeClose()
		}
		_ = c.conn.Close()
	}()

	var err error
	if upgrade != nil {
		err = c.startUpgraded(upgrade)
	} else {
		err = c.startDirect()
	}
	// Neither is an error of the connection: HTTP/1's ServeConn reports a
	// peer that connects and leaves with nil too.
	if endedBeforePreface(err) {
		return nil
	}
	if err != nil {
		return err
	}

	c.readDone = make(chan struct{})
	go c.readLoop()
	return c.eventLoop()
}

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

// startDirect prepares a connection that speaks HTTP/2 from its first byte.
// A connection parked before its preface is cheap for a peer to create, so
// the framer, buffers and queues are allocated only once it arrived.
func (c *serverConn) startDirect() error {
	if err := validateTLSConnection(c.conn); err != nil {
		// RFC 9113, Section 9.2.2: the close is announced. No framer exists
		// yet, and the write is best effort.
		direct := directFrameWriter{conn: c.conn, timeout: c.config.writeByteTimeout}
		_ = xhttp2.NewFramer(direct, nil).WriteGoAway(0, xhttp2.ErrCodeInadequateSecurity, []byte(err.Error()))
		return err
	}
	if err := c.readClientPreface(true); err != nil {
		if endedBeforePreface(err) {
			return err
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		_, _ = io.CopyN(io.Discard, c.conn, 64<<10)
		return err
	}
	c.installFramer()
	if err := c.writeInitialSettings(); err != nil {
		return fmt.Errorf("http2: writing initial settings: %w", err)
	}
	if err := c.writer.Flush(); err != nil {
		return fmt.Errorf("http2: flushing initial settings: %w", err)
	}
	c.initQueues()
	return nil
}

// startUpgraded answers an h2c upgrade on the raw connection, then joins the
// same post-preface setup. The upgraded request is owed a response, so a
// shutdown doesn't cut the preface read short; the preface timeout bounds it.
func (c *serverConn) startUpgraded(upgrade *serverUpgrade) error {
	direct := directFrameWriter{conn: c.conn, timeout: c.config.writeByteTimeout}
	if _, err := direct.Write(upgradeResponse); err != nil {
		return fmt.Errorf("http2: writing upgrade response: %w", err)
	}
	c.framer = xhttp2.NewFramer(direct, nil)
	if err := c.applySettings(upgrade.settings); err != nil {
		return fmt.Errorf("http2: applying upgrade settings: %w", err)
	}
	// The SETTINGS frame of the preface is the connection's first.
	c.peerPrioritySettled = false
	if err := c.writeInitialSettings(); err != nil {
		return fmt.Errorf("http2: writing initial settings: %w", err)
	}
	if err := c.readClientPreface(false); err != nil {
		return err
	}
	c.installFramer()
	c.initQueues()
	c.bootstrapUpgradedStream(upgrade.request, upgrade.config)
	return nil
}

// installFramer builds the async writer, buffered reader, and framer the
// connection uses once the peer is known to speak HTTP/2.
func (c *serverConn) installFramer() {
	writeBufferSize := c.server.WriteBufferSize
	if writeBufferSize <= 0 {
		writeBufferSize = defaultWriteBufferSize
	}
	c.writer = newAsyncFrameWriter(c.conn, writeBufferSize, defaultWriteQueueBatches, c.config.writeByteTimeout)
	readBufferSize := c.server.ReadBufferSize
	if readBufferSize <= 0 {
		readBufferSize = defaultReadBufferSize
	}
	reader := bufio.NewReaderSize(c.conn, readBufferSize)
	c.framer = xhttp2.NewFramer(c.writer, reader)
	c.framer.SetReuseFrames()
	c.frames = newFrameReader(c.framer, reader)
	if c.server.ReadTimeout > 0 {
		c.frames.headerBlockStarted = c.armHeaderBlockDeadline
	}
	// A smaller table applies once the peer acknowledges SETTINGS.
	c.headerDecoder = newHeaderCodec(max(c.config.maxDecoderTableSize, defaultHeaderTableSize), c.config.maxHeaderListSize)
	c.framer.SetMaxReadFrameSize(c.config.maxReadFrameSize)
}

// maxCoalescedEvents bounds the events, commands and credit wakes one flush
// batches after the one that woke the event loop.
const maxCoalescedEvents = 63

func (c *serverConn) eventLoop() error {
	serverDone := c.protocolContext.Done()
	c.idleSince = time.Now()
	c.lastWorkerReap = c.idleSince
	var idleTimer *time.Timer
	if c.config.idleTimeout > 0 {
		idleTimer = time.NewTimer(c.config.idleTimeout)
		defer idleTimer.Stop()
	}
	idleArmed := idleTimer != nil
	// Not pooled: a 1ms timer released mid-expiry trips the pool's check.
	var coalesceTimer *time.Timer
	coalesceArmed := false
	defer func() {
		if c.shutdownTimer != nil {
			c.shutdownTimer.Stop()
		}
		if coalesceTimer != nil {
			coalesceTimer.Stop()
		}
		if c.workerReapTimer != nil {
			c.workerReapTimer.Stop()
		}
	}()
	c.cycleTime = c.idleSince
	for {
		if c.isGoingAway && len(c.streams) == 0 {
			return nil
		}
		expectMore := false
		// cycleTime is taken at each wakeup: a worker parked after a long
		// silence gets a current timestamp.
		select {
		case event := <-c.events:
			c.cycleTime = time.Now()
			expectMore = event.morePending
			if closeConnection, err := c.handleIncomingEvent(&event); closeConnection {
				return err
			}
		case <-timerChannel(c.workerReapTimer):
			c.cycleTime = time.Now()
			c.workerReapArmed = false
			c.reapIdleStreamWorkers()
			c.armWorkerReap()
		case <-timerChannel(idleTimer):
			c.cycleTime = time.Now()
			c.reapIdleStreamWorkers()
			switch {
			case len(c.streams) != 0:
				idleArmed = false
			case !c.receivedSettings:
				// A peer that never completed the handshake gets the final
				// GOAWAY at once, not a PING round trip it may never answer.
				if err := c.finishGracefulShutdown(); err != nil {
					return err
				}
			default:
				if err := c.beginDrain(); err != nil {
					return err
				}
			}
		case <-timerChannel(c.shutdownTimer):
			if err := c.finishGracefulShutdown(); err != nil {
				return err
			}
		case command := <-c.commands:
			c.cycleTime = time.Now()
			if err := c.processCommand(&command); err != nil {
				return c.failCommand(err)
			}
		case <-c.creditWake:
			c.cycleTime = time.Now()
			if err := c.applyQueuedCredit(); err != nil {
				return c.failCommand(err)
			}
		case <-serverDone:
			serverDone = nil
			if err := c.beginDrain(); err != nil {
				return err
			}
		}
		// One burst becomes one write. Dry channels don't end the batch while
		// frames are buffered or started handlers haven't reported back. That
		// wait is for a burst of fast handlers: it ends at a deadline nothing
		// in the batch moves, and at once when a response is ready that the
		// pending handlers have no part in.
	drain:
		for range maxCoalescedEvents {
			select {
			case event := <-c.events:
				expectMore = event.morePending
				if closeConnection, err := c.handleIncomingEvent(&event); closeConnection {
					return err
				}
				continue
			case command := <-c.commands:
				if err := c.processCommand(&command); err != nil {
					return c.failCommand(err)
				}
				continue
			case <-c.creditWake:
				// Credit joins the batch so its WINDOW_UPDATE goes out with
				// this flush.
				if err := c.applyQueuedCredit(); err != nil {
					return c.failCommand(err)
				}
				continue
			default:
			}
			if !expectMore && (c.pendingHandlers == 0 || c.flushSoon) {
				break
			}
			if !coalesceArmed {
				if coalesceTimer == nil {
					coalesceTimer = time.NewTimer(flushCoalesceTimeout)
				} else {
					coalesceTimer.Reset(flushCoalesceTimeout)
				}
				coalesceArmed = true
			}
			select {
			case event := <-c.events:
				expectMore = event.morePending
				if closeConnection, err := c.handleIncomingEvent(&event); closeConnection {
					return err
				}
			case command := <-c.commands:
				if err := c.processCommand(&command); err != nil {
					return c.failCommand(err)
				}
			case <-c.creditWake:
				if err := c.applyQueuedCredit(); err != nil {
					return c.failCommand(err)
				}
			case <-coalesceTimer.C:
				// The timer bounds the wait, not a silence: what the batch
				// goes on to receive doesn't extend it, or steady traffic
				// would hold a finished response for as long as it lasts.
				coalesceArmed = false
				c.writeOffPendingHandlers()
				break drain
			}
		}
		if coalesceArmed {
			coalesceTimer.Stop()
			coalesceArmed = false
		}
		if c.flushSoon {
			c.flushSoon = false
			c.writeOffPendingHandlers()
		}
		if c.pendingHandlers == 0 {
			// The batch is over, written off or with all of its handlers
			// back. The next handlers are another one: what the streams of
			// this one go on to produce doesn't wait for them.
			c.handlerGen++
		}
		if err := c.flushResponses(); err != nil {
			return err
		}
		if err := c.writer.Flush(); err != nil {
			return err
		}
		if c.cycleTime.Sub(c.lastWorkerReap) >= c.workerIdleLimit() {
			c.lastWorkerReap = c.cycleTime
			c.reapIdleStreamWorkers()
			c.armWorkerReap()
		}
		if idleTimer != nil {
			// The timeout runs from the moment the last stream closed, also
			// when a stream came and went within this round.
			switch {
			case len(c.streams) != 0:
				if idleArmed {
					idleTimer.Stop()
					idleArmed = false
				}
			case !idleArmed || c.idleRearm:
				idleTimer.Reset(max(c.config.idleTimeout-time.Since(c.idleSince), 0))
				idleArmed = true
			}
			c.idleRearm = false
		}
	}
}

func (c *serverConn) handleIncomingEvent(event *incomingFrame) (closeConnection bool, err error) {
	defer releaseIncomingFrame(event)
	if event.err != nil && event.kind != incomingFrameStreamError {
		if !isPeerFrameError(event.err) {
			c.readFailed = true
		}
		if writerErr := c.writer.err(); writerErr != nil {
			return true, writerErr
		}
		if errors.Is(event.err, io.EOF) {
			if len(c.streams) == 0 {
				return true, nil
			}
			// A peer gone with requests in flight reads as HTTP/1's partial
			// request followed by FIN; the worker pool doesn't log it. No
			// GOAWAY, as for the idle peer's EOF.
			return true, io.ErrUnexpectedEOF
		}
		return true, c.failConnection(errorCode(event.err), event.err)
	}
	if err = c.processFrame(event); err != nil {
		return true, c.failCommand(err)
	}
	return false, nil
}

// isPeerFrameError reports whether err is a read error the peer's frames
// caused rather than the transport; the GOAWAY it earns can still be drained
// before Close.
func isPeerFrameError(err error) bool {
	if errors.Is(err, xhttp2.ErrFrameTooLarge) {
		return true
	}
	if _, ok := errors.AsType[xhttp2.ConnectionError](err); ok {
		return true
	}
	_, ok := errors.AsType[xhttp2.StreamError](err)
	return ok
}

func errorCode(err error) xhttp2.ErrCode {
	if errors.Is(err, xhttp2.ErrFrameTooLarge) {
		return xhttp2.ErrCodeFrameSize
	}
	if connectionError, ok := errors.AsType[xhttp2.ConnectionError](err); ok {
		return xhttp2.ErrCode(connectionError)
	}
	return xhttp2.ErrCodeProtocol
}

func (c *serverConn) failCommand(err error) error {
	if protocolErr, ok := errors.AsType[*serverError](err); ok {
		return c.failConnection(protocolErr.code, protocolErr.err)
	}
	return c.failConnection(xhttp2.ErrCodeInternal, err)
}

// readClientPreface reads the connection preface. With interruptOnShutdown a
// server shutdown ends the wait with errShutdownBeforePreface.
func (c *serverConn) readClientPreface(interruptOnShutdown bool) error {
	if c.protocolContext.CleartextPrefaceConsumed() {
		return nil
	}
	prefaceTimeout := c.server.ReadTimeout
	if prefaceTimeout <= 0 {
		prefaceTimeout = c.config.idleTimeout
	}
	if prefaceTimeout <= 0 {
		prefaceTimeout = defaultPrefaceTimeout
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(prefaceTimeout)); err != nil {
		return err
	}
	preface := make([]byte, len(clientPreface))
	stopWatch := func() bool { return false }
	if interruptOnShutdown {
		stopWatch = c.interruptReadOnShutdown()
	}
	_, err := io.ReadFull(c.conn, preface)
	interrupted := stopWatch()
	if err != nil {
		if interrupted {
			return errShutdownBeforePreface
		}
		// io.ReadFull's EOF is zero bytes; a partial preface is
		// io.ErrUnexpectedEOF.
		if errors.Is(err, io.EOF) {
			return errPeerClosedBeforePreface
		}
		return fmt.Errorf("http2: reading client preface: %w", err)
	}
	if string(preface) != clientPreface {
		return errors.New("http2: invalid client preface")
	}
	return c.conn.SetReadDeadline(time.Time{})
}

// endedBeforePreface reports whether err is readClientPreface's shutdown or
// peer close before the preface.
func endedBeforePreface(err error) bool {
	return errors.Is(err, errShutdownBeforePreface) || errors.Is(err, errPeerClosedBeforePreface)
}

// applyDecoderTableSize enforces the advertised HPACK table size once the
// peer acknowledges it. The decoder is readLoop's, and the size applies from
// this point in the frame stream.
func (c *serverConn) applyDecoderTableSize() {
	c.headerDecoder.setMaxTableSize(c.config.maxDecoderTableSize)
}

// interruptReadOnShutdown expires the read deadline once the server starts
// shutting down; until the preface arrives nothing else watches for that.
// stop waits for the watcher and reports whether it fired.
func (c *serverConn) interruptReadOnShutdown() (stop func() bool) {
	done := c.protocolContext.Done()
	if done == nil {
		return func() bool { return false }
	}
	stopped := make(chan struct{})
	fired := make(chan bool, 1)
	go func() {
		select {
		case <-done:
			_ = c.conn.SetReadDeadline(time.Unix(1, 0))
			fired <- true
		case <-stopped:
			fired <- false
		}
	}()
	return func() bool {
		close(stopped)
		return <-fired
	}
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

func (c *serverConn) readLoop() {
	defer close(c.readDone)
	for {
		frame, err := c.frames.readFrame()
		event := incomingFrame{err: err}
		if err != nil {
			if readErr, ok := errors.AsType[*frameReadError](err); ok {
				event.frameType = readErr.frameType
			}
			if streamError, ok := errors.AsType[xhttp2.StreamError](err); ok {
				event.kind = incomingFrameStreamError
				event.streamID = streamError.StreamID
				event.errCode = streamError.Code
			}
		} else {
			if headers, ok := frame.(*headersFrame); ok {
				event = c.decodeIncomingHeaders(headers)
				if c.frames.headerBlockStarted != nil {
					c.clearHeaderBlockDeadline()
				}
			} else {
				event = incomingFrameFromWire(frame.(xhttp2.Frame)) //nolint:forcetypeassert
				if event.kind == incomingFrameSettings && event.ack {
					c.applyDecoderTableSize()
				}
			}
			// decodeIncomingHeaders may consume CONTINUATIONs, so check last.
			event.morePending = c.frames.completeFrameBuffered()
		}
		select {
		case c.events <- event:
		case <-c.ctx.Done():
			return
		}
		if event.err != nil && event.kind != incomingFrameStreamError {
			return
		}
	}
}

// armHeaderBlockDeadline bounds one header block, HEADERS payload and
// CONTINUATIONs, by Server.ReadTimeout, as HTTP/1 bounds its request header
// read; waiting for the next frame header is outside it. Reader goroutine.
func (c *serverConn) armHeaderBlockDeadline() {
	c.setReaderDeadline(time.Now().Add(c.server.ReadTimeout))
}

func (c *serverConn) clearHeaderBlockDeadline() {
	c.setReaderDeadline(time.Time{})
}

func (c *serverConn) setReaderDeadline(deadline time.Time) {
	c.readDeadlineMu.Lock()
	if !c.readInterrupted {
		_ = c.conn.SetReadDeadline(deadline)
	}
	c.readDeadlineMu.Unlock()
}

// interruptReader expires the reader's deadline for good; the reader's own
// arming and clearing never overwrite it.
func (c *serverConn) interruptReader() {
	c.readDeadlineMu.Lock()
	c.readInterrupted = true
	_ = c.conn.SetReadDeadline(time.Unix(1, 0))
	c.readDeadlineMu.Unlock()
}

func (c *serverConn) decodeIncomingHeaders(frame *headersFrame) incomingFrame {
	event := incomingFrame{
		kind:        incomingFrameHeaders,
		streamID:    frame.streamID,
		endStream:   frame.StreamEnded(),
		hasPriority: frame.hasPriority,
	}
	if event.hasPriority {
		event.dependency = frame.streamDep
	}
	fieldStorage := acquireIncomingHeaderFields()
	decoded, truncated, invalid, err := c.headerDecoder.decode(c.framer, frame.streamID, frame, fieldStorage.fields)
	event.fields = decoded
	event.fieldStorage = fieldStorage
	event.truncated = truncated
	switch {
	case err != nil:
		event.err = err
	case invalid != nil:
		event.kind = incomingFrameStreamError
		event.err = invalid
		event.errCode = xhttp2.ErrCodeProtocol
	}
	return event
}

// incomingFrameFromWire copies reused x/net frame slices into pooled event
// storage. HEADERS never arrive here: frameReader decodes them itself.
func incomingFrameFromWire(frame xhttp2.Frame) incomingFrame {
	header := frame.Header()
	event := incomingFrame{streamID: header.StreamID}
	switch frame := frame.(type) {
	case *xhttp2.SettingsFrame:
		event.kind = incomingFrameSettings
		event.ack = frame.IsAck()
		if !event.ack {
			// SETTINGS arrives once or twice per connection; pooling it is noise.
			event.settings = make([]xhttp2.Setting, frame.NumSettings())
			for i := range frame.NumSettings() {
				event.settings[i] = frame.Setting(i)
			}
		}
	case *xhttp2.DataFrame:
		event.kind = incomingFrameData
		event.endStream = frame.StreamEnded()
		event.flowLength = int(header.Length)
		event.dataBuffer = copyIncomingData(frame.Data())
		if event.dataBuffer != nil {
			event.data = event.dataBuffer.data
		}
	case *xhttp2.RSTStreamFrame:
		event.kind = incomingFrameRST
		event.errCode = frame.ErrCode
	case *xhttp2.WindowUpdateFrame:
		event.kind = incomingFrameWindowUpdate
		event.increment = frame.Increment
	case *xhttp2.PingFrame:
		event.kind = incomingFramePing
		event.ack = frame.IsAck()
		event.pingData = frame.Data
	case *xhttp2.GoAwayFrame:
		event.kind = incomingFrameGoAway
		event.lastStreamID = frame.LastStreamID
		event.errCode = frame.ErrCode
	case *xhttp2.PriorityUpdateFrame:
		event.kind = incomingFramePriorityUpdate
		event.streamID = frame.PrioritizedStreamID
		event.priority = strings.Clone(frame.Priority)
	case *xhttp2.PriorityFrame:
		event.kind = incomingFramePriority
		event.dependency = frame.StreamDep
	case *xhttp2.PushPromiseFrame:
		event.kind = incomingFrameInvalidPushPromise
	default:
		event.kind = incomingFrameUnknown
	}
	return event
}

func acquireIncomingHeaderFields() *incomingHeaderFieldStorage {
	if value := incomingHeaderFieldsPool.Get(); value != nil {
		storage := value.(*incomingHeaderFieldStorage) //nolint:forcetypeassert
		if cap(storage.fields) >= initialHeaderFields {
			storage.fields = storage.fields[:0]
			return storage
		}
	}
	return &incomingHeaderFieldStorage{fields: make([]hpack.HeaderField, 0, initialHeaderFields)}
}

func copyIncomingData(source []byte) *incomingDataBuffer {
	if len(source) == 0 {
		return nil
	}
	var buffer *incomingDataBuffer
	if value := incomingDataPool.Get(); value != nil {
		buffer = value.(*incomingDataBuffer) //nolint:forcetypeassert
	} else {
		buffer = &incomingDataBuffer{}
	}
	if cap(buffer.data) < len(source) {
		buffer.data = make([]byte, len(source))
	} else {
		buffer.data = buffer.data[:len(source)]
	}
	copy(buffer.data, source)
	return buffer
}

func releaseIncomingFrame(event *incomingFrame) {
	if event.fieldStorage != nil {
		for i := range event.fields {
			event.fields[i] = hpack.HeaderField{}
		}
		if cap(event.fields) <= maxPooledHeaderFields {
			event.fieldStorage.fields = event.fields[:0]
			incomingHeaderFieldsPool.Put(event.fieldStorage)
		}
	}
	if event.dataBuffer != nil {
		releaseIncomingData(event.dataBuffer)
	}
}

func releaseIncomingData(buffer *incomingDataBuffer) {
	if cap(buffer.data) <= maxPooledDataBytes {
		buffer.data = buffer.data[:0]
		incomingDataPool.Put(buffer)
	}
}

func (c *serverConn) processFrame(event *incomingFrame) error {
	if !c.receivedSettings {
		if event.kind != incomingFrameSettings || event.ack {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: first frame isn't settings")}
		}
		c.receivedSettings = true
	}

	switch event.kind {
	case incomingFrameSettings:
		return c.processSettings(event)
	case incomingFrameHeaders:
		return c.processHeaders(event)
	case incomingFrameData:
		return c.processData(event)
	case incomingFrameRST:
		return c.processRST(event)
	case incomingFrameWindowUpdate:
		return c.processWindowUpdate(event)
	case incomingFramePing:
		if event.ack && c.isDraining && event.pingData == shutdownPingData {
			return c.finishGracefulShutdown()
		}
		if !event.ack {
			return c.framer.WritePing(true, event.pingData)
		}
		return nil
	case incomingFrameGoAway:
		if c.peerGoingAway && event.lastStreamID > c.peerGoAwayLastID {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: peer increased GOAWAY last stream id")}
		}
		c.peerGoingAway = true
		c.peerGoAwayLastID = event.lastStreamID
		return nil
	case incomingFramePriorityUpdate:
		return c.processPriorityUpdate(event)
	case incomingFramePriority:
		if event.streamID == event.dependency && !c.closedClientStreams[event.streamID] {
			return c.resetStream(event.streamID, xhttp2.ErrCodeProtocol, errors.New("http2: stream depends on itself"))
		}
		return nil
	case incomingFrameInvalidPushPromise:
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: client sent push promise")}
	case incomingFrameStreamError:
		return c.processStreamError(event)
	default:
		return nil
	}
}

func (c *serverConn) processStreamError(event *incomingFrame) error {
	if stream := c.streams[event.streamID]; stream != nil {
		return c.resetStream(event.streamID, event.errCode, event.err)
	}
	if c.closedClientStreams[event.streamID] {
		return nil
	}
	if event.frameType == xhttp2.FrameWindowUpdate {
		if c.streamIsIdle(event.streamID) {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: invalid window update on idle stream")}
		}
		// A closed stream: ignored, as a valid WINDOW_UPDATE on it is.
		return nil
	}
	if event.streamID == 0 || event.streamID&1 == 0 || event.streamID <= c.lastClientStreamID {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: malformed frame used an invalid client stream id")}
	}
	c.lastClientStreamID = event.streamID
	delete(c.priorityUpdates, event.streamID)
	c.trackClosedClientStream(event.streamID, true)
	if err := c.recordRapidReset(); err != nil {
		return err
	}
	return c.framer.WriteRSTStream(event.streamID, event.errCode)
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

// cancelExcessPromises resets the promised streams that a lowered
// SETTINGS_MAX_CONCURRENT_STREAMS leaves no place for, the last promised
// first. A promise without HEADERS of its own yet is only reserved, and its
// first, a 103's as much as the response's, would open a stream past the
// limit (RFC 9113, Section 5.1.2). The pushes that are open already
// complete, as that section allows.
func (c *serverConn) cancelExcessPromises() error {
	if c.activePushes <= c.peerMaxConcurrentStreams {
		return nil
	}
	var promised []uint32
	for id, stream := range c.streams {
		reserved := stream.isPush && !stream.responseHeaderSent && !stream.informationalSent && !stream.wireClosed
		if reserved {
			promised = append(promised, id)
		}
	}
	slices.Sort(promised)
	for i := len(promised) - 1; i >= 0 && c.activePushes > c.peerMaxConcurrentStreams; i-- {
		if err := c.abortStream(promised[i], xhttp2.ErrCodeCancel, errPromiseOverPeerLimit); err != nil {
			return err
		}
	}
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

func (c *serverConn) processHeaders(event *incomingFrame) error {
	if existing := c.streams[event.streamID]; existing != nil {
		if existing.resetSent {
			return nil
		}
		// RFC 9113, Section 5.1: reserved (local) until the push response
		// HEADERS go out, half-closed (remote) after.
		if existing.isPush && !existing.responseHeaderSent {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errFrameOnReservedStream}
		}
		if event.hasPriority && event.streamID == event.dependency {
			return c.resetStream(event.streamID, xhttp2.ErrCodeProtocol, errors.New("http2: stream depends on itself"))
		}
		if event.truncated {
			return c.resetStream(event.streamID, xhttp2.ErrCodeEnhanceYourCalm, errInvalidRequestHeaders)
		}
		return c.processTrailers(existing, event)
	}
	if event.streamID == 0 || event.streamID&1 == 0 {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: invalid client stream id")}
	}
	if event.streamID <= c.lastClientStreamID {
		if resetSent, wasClosed := c.closedClientStreams[event.streamID]; wasClosed {
			if resetSent {
				return nil
			}
			return &serverError{code: xhttp2.ErrCodeStreamClosed, err: errors.New("http2: headers on closed stream")}
		}
		// A request on a lower ID reuses or skips a stream: a connection error
		// (RFC 9113, Section 5.1.1). Trailers name a stream that is closed,
		// implicitly or with its tombstone aged out of the ring.
		if len(event.fields) != 0 && event.fields[0].IsPseudo() {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: reused or skipped client stream id")}
		}
		return c.resetClosedStream(event.streamID)
	}
	c.lastClientStreamID = event.streamID
	if event.hasPriority && event.streamID == event.dependency {
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeProtocol, true)
	}
	if c.isGoingAway {
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeRefusedStream, false)
	}
	// Pushes are server-initiated; SETTINGS_MAX_CONCURRENT_STREAMS limits
	// only the peer's.
	if c.openStreams >= c.config.maxConcurrentStreams {
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeRefusedStream, false)
	}
	// The stream's own hint applies to it; RFC 9218, Section 7.1 bounds the
	// hints left for idle streams plus the open streams, this one included.
	hint, hasHint := c.priorityUpdates[event.streamID]
	c.prunePriorityUpdates()
	if c.prioritizedStreamsExceed(1) {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errTooManyPrioritizedStreams}
	}

	stream := newServerStream(c, event.streamID)
	stream.priority = priority{urgency: defaultUrgency}
	if hasHint {
		stream.priority = hint
	}
	stream.recv.window = c.initialStreamRecvWindow()
	requestCtx := c.protocolContext.AcquireRequestCtx(c.conn, stream)
	stream.request = requestCtx
	if event.truncated {
		return c.refuseOversizedRequest(stream, event)
	}
	parsed, err := populateRequest(requestCtx, event.fields, c.protocolContext, c.config.enableExtendedConnect)
	if err != nil {
		c.protocolContext.ReleaseRequestCtx(requestCtx, nil)
		stream.request = nil
		stream.cancel(err)
		releaseServerStream(stream)
		return c.rejectNewStream(event.streamID, xhttp2.ErrCodeProtocol, true)
	}
	expectedBody := parsed.contentLength
	var requestConfig fasthttp.RequestConfig
	if c.server.HeaderReceived != nil {
		requestConfig = c.server.HeaderReceived(&requestCtx.Request.Header)
	}
	// After HeaderReceived, as for HTTP/1; a Trailer declaration's error,
	// which HTTP/1's header parser stops at, comes first.
	if err := parseRequestURI(requestCtx, c.protocolContext, parsed.scheme); err != nil && parsed.refusal == nil {
		parsed.refusal = err
	}
	isTunnel := stream.isTunnelRequest()
	if isTunnel {
		// A CONNECT has no content (RFC 9110, Section 9.3.6): the DATA that
		// follows it is the tunnel's, and a Content-Length the request came
		// with says nothing about how much of it there will be.
		expectedBody = -1
	}
	stream.expectedBody = expectedBody
	c.applyRequestConfig(stream, &requestConfig, isTunnel)
	if parsed.priority != "" && !hasHint {
		if hint, parseErr := parsePriority(parsed.priority); parseErr == nil {
			stream.priority = hint
		}
	}
	c.streams[event.streamID] = stream
	c.openStreams++
	c.lastProcessedID = event.streamID
	// A tunnel has no request read timeout; applyRequestConfig cleared
	// maxBody likewise.
	if !event.endStream && !isTunnel && stream.readTimeout > 0 {
		c.armRequestReadTimeout(stream)
	}
	// Refused as HTTP/1 refuses them: ErrorHandler answers, the upload is
	// dropped. HTTP/1's parser fails on the declaration before GetOnly
	// applies.
	refusal := parsed.refusal
	switch {
	case refusal != nil:
	case c.server.GetOnly && !requestCtx.Request.Header.IsGet() && !requestCtx.Request.Header.IsHead():
		refusal = fasthttp.ErrGetOnly
	case stream.maxBody > 0 && expectedBody > int64(stream.maxBody):
		refusal = fasthttp.ErrBodyTooLarge
	}
	if refusal != nil {
		c.refuseRequest(stream, refusal)
		if event.endStream {
			return c.finishRequestBody(stream)
		}
		return nil
	}
	switch {
	case expectsContinue(&requestCtx.Request.Header):
		// The Expect job answers first, as HTTP/1 consults the callbacks
		// for every request carrying the expectation; the upload is staged
		// in the body until it does. An outstanding job keeps
		// finishRequestBody from starting the handler.
		c.newRequestBodyStream(stream)
		stream.stagedBuffered = !c.server.StreamRequestBody && !isTunnel
		c.startJob(stream, jobExpect)
		if event.endStream {
			return c.finishRequestBody(stream)
		}
	case event.endStream:
		// A declared length means body framing: the stream is empty rather
		// than absent, as HTTP/1's ContinueReadBodyStream has it.
		if (c.server.StreamRequestBody || isTunnel) && expectedBody >= 0 {
			c.newRequestBodyStream(stream)
			c.attachRequestBodyStream(stream)
		}
		return c.finishRequestBody(stream)
	case c.server.StreamRequestBody || isTunnel:
		// A tunnel's handler runs at the headers, as HTTP/1 runs a CONNECT's;
		// the body stream is the tunnel's read side.
		c.newRequestBodyStream(stream)
		c.attachRequestBodyStream(stream)
		c.startJob(stream, jobHandler)
	}
	return nil
}

// applyRequestConfig sets a stream's body limit and timeouts: the Server's
// values, a HeaderReceived override where positive, and no body cap for a
// streamed body or a CONNECT tunnel, as HTTP/1 has it. readTimeout bounds
// the request body from the end of the header block, writeTimeout the
// response from the handler's return.
func (c *serverConn) applyRequestConfig(stream *serverStream, config *fasthttp.RequestConfig, isTunnel bool) {
	stream.maxBody = c.server.MaxRequestBodySize
	if stream.maxBody <= 0 {
		stream.maxBody = fasthttp.DefaultMaxRequestBodySize
	}
	stream.readTimeout = c.server.ReadTimeout
	stream.writeTimeout = c.server.WriteTimeout
	if config.MaxRequestBodySize > 0 {
		stream.maxBody = config.MaxRequestBodySize
	}
	if config.ReadTimeout > 0 {
		stream.readTimeout = config.ReadTimeout
	}
	if config.WriteTimeout > 0 {
		stream.writeTimeout = config.WriteTimeout
	}
	stream.declaredOverLimit = stream.expectedBody > int64(stream.maxBody)
	if isTunnel || c.server.StreamRequestBody {
		stream.maxBody = 0
	}
}

// refuseOversizedRequest registers a stream whose header block exceeded
// MaxHeaderListSize and answers it as HTTP/1 answers a header it won't read
// in full: through Server.ErrorHandler with its *fasthttp.ErrSmallBuffer,
// 431 by default. The request holds the pseudo-headers that decoded;
// HeaderReceived doesn't see the partial header, and the upload is dropped.
func (c *serverConn) refuseOversizedRequest(stream *serverStream, event *incomingFrame) error {
	populateTruncatedRequest(stream.request, event.fields)
	c.applyRequestConfig(stream, &fasthttp.RequestConfig{}, false)
	c.streams[event.streamID] = stream
	c.openStreams++
	c.lastProcessedID = event.streamID
	c.refuseRequest(stream, c.protocolContext.HeaderTooLargeError(errRequestHeaderTooLarge))
	if event.endStream {
		return c.finishRequestBody(stream)
	}
	return nil
}

// refuseRequest answers a request its handler never gets through
// Server.ErrorHandler on a worker, as HTTP/1's error response does. DATA is
// credited and dropped from here on.
func (c *serverConn) refuseRequest(stream *serverStream, cause error) {
	c.stopRequestReadTimeout(stream)
	stream.requestBodyDiscarded = true
	stream.jobErr = cause
	c.startJob(stream, jobError)
}

// handlerPending reports whether no job owns the request yet, so that a
// refusal can still answer in the handler's place.
func (s *serverStream) handlerPending() bool {
	return s.jobState == jobStateNone && !s.handlerStarted || s.jobState == jobStateAwaitingBody
}

// newRequestBodyStream creates the stream's body, whose credit reaches the
// event loop through the credit queue by stream ID: the stream may be back in
// the pool when it is applied.
func (c *serverConn) newRequestBodyStream(stream *serverStream) {
	stream.body = newRequestBody(c, stream.id)
	stream.body.header = &stream.request.Request.Header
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
		if stream == nil || stream.body != body || stream.isReset {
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

func (c *serverConn) attachRequestBodyStream(stream *serverStream) {
	bodySize := -1
	if stream.expectedBody >= 0 {
		bodySize = int(stream.expectedBody)
	}
	stream.request.Request.SetBodyStream(stream.body, bodySize)
}

// expectStatus answers Expect: 100-continue as the HTTP/1 serve loop does.
func (c *serverConn) expectStatus(requestCtx *fasthttp.RequestCtx) int {
	switch {
	case c.server.ExpectHandler != nil:
		return c.server.ExpectHandler(requestCtx)
	case c.server.ContinueHandler != nil && !c.server.ContinueHandler(&requestCtx.Request.Header):
		return fasthttp.StatusExpectationFailed
	default:
		return fasthttp.StatusContinue
	}
}

func (c *serverConn) runExpectJob(stream *serverStream) {
	statusCode := c.expectStatus(stream.request)
	if statusCode != fasthttp.StatusContinue {
		// The callback's answer is the response. An accepted expectation
		// leaves it to the handler, and its deadline to the handler's return.
		stream.markJobReturned()
	} else if request := stream.request; request.LastTimeoutErrorResponse() == nil && request.Request.IsBodyStream() {
		// A body stream the callback put on the request gives way to the
		// upload it accepted. Its Close is the application's code, and
		// runs here, not where the event loop puts the upload in its place.
		_ = request.Request.CloseBodyStream()
	}
	c.markAbandonedIfTimedOut(stream)
	c.postJobDone(stream, statusCode)
}

func (c *serverConn) runErrorJob(stream *serverStream) {
	c.writeErrorResponse(stream.request, stream.jobErr)
	stream.markJobReturned()
	c.markAbandonedIfTimedOut(stream)
	c.postJobDone(stream, 0)
}

// markJobReturned records when the job that made the stream's response
// returned, which is where the response's deadline counts from. The job's
// goroutine calls it; the command that follows hands the time to the event
// loop.
func (s *serverStream) markJobReturned() {
	if s.writeTimeout > 0 {
		s.jobReturned = time.Now()
	}
}

// markAbandonedIfTimedOut keeps a stream whose job set a timeout response out
// of the pool: the job's goroutine may keep using its RequestCtx, which still
// points at the stream. Marked by the job rather than the event loop, which
// may never process the completion.
func (c *serverConn) markAbandonedIfTimedOut(stream *serverStream) {
	if stream.request.LastTimeoutErrorResponse() == nil {
		return
	}
	stream.acceptMu.Lock()
	stream.hasAbandonedRequest = true
	stream.acceptMu.Unlock()
}

// writeErrorResponse builds the response of a request answered without its
// handler, as HTTP/1's error path does: Server.ErrorHandler, else 431 for an
// oversized header, 408 for a timeout and 400 for anything else.
func (c *serverConn) writeErrorResponse(requestCtx *fasthttp.RequestCtx, err error) {
	_, headerTooLarge := errors.AsType[*fasthttp.ErrSmallBuffer](err)
	switch {
	case c.server.ErrorHandler != nil:
		c.server.ErrorHandler(requestCtx, err)
	case headerTooLarge:
		requestCtx.Error("Too big request header", fasthttp.StatusRequestHeaderFieldsTooLarge)
	case isTimeout(err):
		requestCtx.Error("Request timeout", fasthttp.StatusRequestTimeout)
	default:
		requestCtx.Error("Error when parsing request", fasthttp.StatusBadRequest)
	}
}

func (c *serverConn) postJobDone(stream *serverStream, statusCode int) {
	c.finishStreamWork(stream, &serverCommand{
		kind:       serverCommandJobDone,
		streamID:   stream.id,
		generation: stream.handlerGen,
		statusCode: statusCode,
	})
}

// handleJobDone continues a stream whose Expect or error job returned. The
// job's worker is free; the request keeps its slot, for the job that follows
// and until its context is released. A reset stream only finalizes.
func (c *serverConn) handleJobDone(stream *serverStream, statusCode int) error {
	kind := stream.job
	stream.job = jobNone
	stream.jobState = jobStateFinished
	stream.handlerDone = true
	if stream.isReset {
		c.maybeFinalizeStream(stream)
		return nil
	}
	if kind == jobError {
		return c.respondWithoutHandler(stream)
	}
	if stream.refusedDuringJob {
		// Refused while the Expect job ran: ErrorHandler answers instead.
		c.startJob(stream, jobError)
		return nil
	}
	if statusCode != fasthttp.StatusContinue {
		stream.request.Response.SetStatusCode(statusCode)
		return c.respondWithoutHandler(stream)
	}
	// No 100 for a request the peer already completed (RFC 9110,
	// Section 10.1.1).
	if !stream.remoteClosed {
		block, err := c.encodeContinueHeaders()
		if err != nil {
			return err
		}
		if err := c.writeHeaderBlock(stream.id, false, block); err != nil {
			return err
		}
	}
	if c.server.StreamRequestBody || stream.isTunnelRequest() {
		// A request complete without body framing gets what processHeaders
		// gives one without the expectation: an empty stream for a declared
		// length, none otherwise; its trailers, if any, apply at once.
		if !stream.remoteClosed || stream.bodyFramed || stream.expectedBody >= 0 {
			c.attachRequestBodyStream(stream)
		} else {
			commit := stream.body.drain(func([]byte) {})
			stream.body = nil
			if commit != nil {
				if err := commit(); err != nil {
					return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
				}
			}
			reportUndeclaredLength(stream)
		}
		c.startJob(stream, jobHandler)
		return nil
	}
	if err := c.drainStagedBody(stream); err != nil {
		return err
	}
	if stream.remoteClosed {
		reportUndeclaredLength(stream)
		c.startJob(stream, jobHandler)
		return nil
	}
	stream.jobState = jobStateAwaitingBody
	return nil
}

// drainStagedBody moves the upload staged during an Expect job, already
// counted toward the buffered budget, into the buffered request and returns
// its flow credit.
func (c *serverConn) drainStagedBody(stream *serverStream) error {
	body := stream.body
	staged := int64(body.staged())
	request := &stream.request.Request
	commit := body.drain(func(chunk []byte) { request.AppendBody(chunk) })
	stream.body = nil
	stream.stagedBuffered = false
	stream.unconsumedFlow -= staged
	if stream.unconsumedFlow < 0 {
		return errors.New("http2: request body flow accounting underflow")
	}
	if err := c.consumeRequestBytes(stream, staged); err != nil {
		return err
	}
	if commit != nil {
		if err := commit(); err != nil {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
		}
	}
	return nil
}

// respondWithoutHandler sends what stream.request holds as the response of a
// request no handler runs for. The rest of the upload is credited and
// dropped; finishResponse resets a request still open.
func (c *serverConn) respondWithoutHandler(stream *serverStream) error {
	stream.handlerStarted = true
	stream.handlerDone = true
	stream.jobState = jobStateFinished
	if err := c.discardRequestBody(stream); err != nil {
		return err
	}
	return c.handleHandlerDone(stream, stream.request)
}

// discardRequestBody switches the stream to dropping its upload: retained
// chunks are freed and their credit returned, later DATA is credited only.
func (c *serverConn) discardRequestBody(stream *serverStream) error {
	stream.requestBodyDiscarded = true
	if stream.body != nil {
		stream.body.dropChunks()
	}
	amount := stream.unconsumedFlow
	stream.unconsumedFlow = 0
	return c.consumeRequestBytes(stream, amount)
}

func expectsContinue(header *fasthttp.RequestHeader) bool {
	return bytes.EqualFold(header.Peek("expect"), strContinue)
}

// rejectNewStream refuses a stream before it is registered. Only a refusal
// the peer's input forced counts toward MaxRapidResetsPerSecond; one for
// capacity or draining doesn't.
func (c *serverConn) rejectNewStream(streamID uint32, code xhttp2.ErrCode, peerInduced bool) error {
	delete(c.priorityUpdates, streamID)
	c.trackClosedClientStream(streamID, true)
	if peerInduced {
		if err := c.recordRapidReset(); err != nil {
			return err
		}
	}
	return c.framer.WriteRSTStream(streamID, code)
}

func (c *serverConn) processTrailers(stream *serverStream, event *incomingFrame) error {
	if stream.remoteClosed {
		return c.resetStream(stream.id, xhttp2.ErrCodeStreamClosed, errors.New("http2: headers on half-closed remote stream"))
	}
	if !event.endStream {
		return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, errors.New("http2: invalid request trailers"))
	}
	for _, field := range event.fields {
		if field.IsPseudo() || isConnectionSpecificHeader(field.Name) {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, errors.New("http2: invalid trailer field"))
		}
	}
	if stream.requestBodyDiscarded {
		// Validated and dropped: a job may own the request.
		var discarded fasthttp.RequestHeader
		if err := applyRequestTrailers(c.protocolContext, &discarded, event.fields); err != nil {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
		}
		return c.finishRequestBody(stream)
	}
	if stream.body == nil {
		// The request is buffered and no job has it yet. A partial trailer
		// set on error is unobservable: the stream resets and the RequestCtx
		// is recycled first.
		if err := applyRequestTrailers(c.protocolContext, &stream.request.Request.Header, event.fields); err != nil {
			return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
		}
		return c.finishRequestBody(stream)
	}
	// A streaming body applies trailers only when its reader drains, too late
	// to reject the frame. They are the trailers of the request the body
	// belongs to, which stream.request no longer is once its handler timed
	// out.
	var validationHeader fasthttp.RequestHeader
	if err := applyRequestTrailers(c.protocolContext, &validationHeader, event.fields); err != nil {
		return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, err)
	}
	fields := slices.Clone(event.fields)
	requestHeader := stream.body.header
	stream.body.setEOFCommit(func() error {
		return applyRequestTrailers(c.protocolContext, requestHeader, fields)
	})
	return c.finishRequestBody(stream)
}

// rejectData returns the frame's flow to the connection and resets the stream.
func (c *serverConn) rejectData(stream *serverStream, flowLength int64, code xhttp2.ErrCode, cause error) error {
	c.restoreConnectionWindow(flowLength)
	return c.resetStream(stream.id, code, cause)
}

func (c *serverConn) processData(event *incomingFrame) error {
	stream := c.streams[event.streamID]
	if stream == nil && c.streamIsIdle(event.streamID) {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: data on idle stream")}
	}
	flowLength := int64(event.flowLength)
	payloadBytes := int64(len(event.data))
	if !c.recv.debit(flowLength) {
		return &serverError{code: xhttp2.ErrCodeFlowControl, err: errors.New("http2: connection receive window exceeded")}
	}
	if increment := c.recv.starved(); increment != 0 {
		c.recv.grant(increment)
		if err := c.framer.WriteWindowUpdate(0, uint32(increment)); err != nil { // #nosec G115
			return err
		}
	}
	if stream == nil {
		if err := c.consumeConnectionBytes(flowLength); err != nil {
			return err
		}
		if c.closedClientStreams[event.streamID] {
			return nil
		}
		return c.resetClosedStream(event.streamID)
	}
	if stream.resetSent {
		return c.consumeConnectionBytes(flowLength)
	}
	if stream.isPush && !stream.responseHeaderSent {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errFrameOnReservedStream}
	}
	if stream.remoteClosed {
		return c.rejectData(stream, flowLength, xhttp2.ErrCodeStreamClosed, errDataOnHalfClosedStream)
	}
	if !stream.recv.debit(flowLength) {
		return c.rejectData(stream, flowLength, xhttp2.ErrCodeFlowControl, errStreamRecvWindowExceeded)
	}
	// What is held back of a stream's own credit is due as well once the
	// peer has no more than that left: a peer that writes before it reads,
	// as this side may be doing too, gets no other.
	if !event.endStream {
		if increment := stream.recv.starved(); increment != 0 {
			stream.recv.grant(increment)
			if err := c.framer.WriteWindowUpdate(stream.id, uint32(increment)); err != nil { // #nosec G115
				return err
			}
		}
	}
	stream.bodyBytes += payloadBytes
	if stream.expectedBody >= 0 && stream.bodyBytes > stream.expectedBody {
		return c.rejectData(stream, flowLength, xhttp2.ErrCodeProtocol, errRequestBodyLengthMismatch)
	}
	stream.bodyFramed = true
	if !stream.requestBodyDiscarded && stream.maxBody > 0 && stream.bodyBytes > int64(stream.maxBody) {
		switch {
		case stream.handlerPending():
			c.refuseRequest(stream, fasthttp.ErrBodyTooLarge)
		case stream.job == jobExpect:
			// The refusal follows the Expect job.
			if err := c.discardRequestBody(stream); err != nil {
				return err
			}
			stream.jobErr = fasthttp.ErrBodyTooLarge
			stream.refusedDuringJob = true
			if stream.jobState == jobStateQueued {
				stream.job = jobError
			}
		default:
			// The handler reads the error from its body stream.
			return c.rejectData(stream, flowLength, xhttp2.ErrCodeCancel, errRequestBodyTooLarge)
		}
	}
	if stream.requestBodyDiscarded {
		if err := c.consumeRequestBytes(stream, flowLength); err != nil {
			return err
		}
		if event.endStream {
			return c.finishRequestBody(stream)
		}
		return nil
	}
	if stream.body != nil {
		// A buffered request's upload staged for an Expect job is retained
		// like a buffered body and is bounded by the same budget.
		if stream.stagedBuffered && payloadBytes > int64(c.config.maxBufferedRequestBody)-c.bufferedRequestBytes {
			return c.rejectData(stream, flowLength, xhttp2.ErrCodeEnhanceYourCalm, errBufferedBodyLimit)
		}
		buffer := event.dataBuffer
		event.dataBuffer = nil
		data := event.data
		event.data = nil
		var writeErr error
		if buffer != nil {
			writeErr = stream.body.writeIncoming(buffer)
		} else {
			writeErr = stream.body.writeOwned(data, nil)
		}
		if writeErr != nil {
			// The reader closed the body: the rest of the upload is dropped
			// while the response proceeds, as HTTP/1 drains it. The chunk was
			// released and never counted, so its flow is credited whole.
			if err := c.discardRequestBody(stream); err != nil {
				return err
			}
			if err := c.consumeRequestBytes(stream, flowLength); err != nil {
				return err
			}
			if event.endStream {
				return c.finishRequestBody(stream)
			}
			return nil
		}
		if stream.stagedBuffered {
			stream.bufferedBytes += payloadBytes
			c.bufferedRequestBytes += payloadBytes
		}
		stream.unconsumedFlow += payloadBytes
		padding := flowLength - payloadBytes
		if padding > 0 {
			if err := c.consumeRequestBytes(stream, padding); err != nil {
				return err
			}
		}
	} else {
		limit := int64(c.config.maxBufferedRequestBody)
		if payloadBytes > limit-c.bufferedRequestBytes {
			return c.rejectData(stream, flowLength, xhttp2.ErrCodeEnhanceYourCalm, errBufferedBodyLimit)
		}
		stream.request.Request.AppendBody(event.data)
		stream.bufferedBytes += payloadBytes
		c.bufferedRequestBytes += payloadBytes
		if err := c.consumeRequestBytes(stream, flowLength); err != nil {
			return err
		}
	}
	if event.endStream {
		return c.finishRequestBody(stream)
	}
	return nil
}

func (c *serverConn) finishRequestBody(stream *serverStream) error {
	c.stopRequestReadTimeout(stream)
	if stream.expectedBody >= 0 && stream.bodyBytes != stream.expectedBody {
		return c.resetStream(stream.id, xhttp2.ErrCodeProtocol, errors.New("http2: request body length doesn't match content-length"))
	}
	stream.remoteClosed = true
	if stream.body != nil {
		stream.body.complete()
	}
	if stream.localClosed {
		c.closeOnWire(stream)
	}
	if stream.handlerPending() {
		reportUndeclaredLength(stream)
		c.startJob(stream, jobHandler)
	}
	return nil
}

// reportUndeclaredLength settles the length of a completed request without a
// declared one as HTTP/1's reader does: -1 with the Transfer-Encoding entry
// after a framed body with content, as a parsed chunked request has; 0 for an
// empty framed body, as an empty chunked body reads, and for a bodyless
// request whose method doesn't ignore the body; -2 for a GET or HEAD.
func reportUndeclaredLength(stream *serverStream) {
	if stream.expectedBody >= 0 || stream.body != nil {
		return
	}
	header := &stream.request.Request.Header
	switch {
	case stream.bodyFramed:
		// Padding and empty frames aren't content.
		if stream.bufferedBytes == 0 {
			header.SetContentLength(0)
		} else {
			header.SetContentLength(-1)
		}
	case !header.IsGet() && !header.IsHead():
		header.SetContentLength(0)
	}
}

func (c *serverConn) armRequestReadTimeout(stream *serverStream) {
	stream.readTimer = stream.armTimer(c, stream.readTimeout, serverCommandRequestReadTimeout, 0)
}

func (c *serverConn) stopRequestReadTimeout(stream *serverStream) {
	if stream.readTimer != nil {
		stream.stopTimer(stream.readTimer)
		stream.readTimer = nil
	}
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
	stream.isReset = true
	stream.remoteClosed = true
	stream.localClosed = true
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
	stream.responseEOF = false
	if !stream.handlerStarted || stream.handlerDone {
		c.maybeFinalizeStream(stream)
	}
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

func (c *serverConn) streamIsIdle(streamID uint32) bool {
	if streamID == 0 {
		return false
	}
	if streamID&1 == 1 {
		return streamID > c.lastClientStreamID
	}
	// Server-initiated stream IDs below nextPushStreamID were promised. Once
	// they close, late RST_STREAM and WINDOW_UPDATE frames are the races
	// RFC 9113, Section 5.1 explicitly requires endpoints to tolerate.
	return streamID >= c.nextPushStreamID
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

func (c *serverConn) processPriorityUpdate(event *incomingFrame) error {
	if event.streamID == 0 {
		return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: priority update targets stream zero")}
	}
	updated, err := parsePriority(event.priority)
	if err != nil {
		// RFC 9218, Section 7.1: an unparsable priority signal is treated as if
		// it were absent rather than as a protocol violation.
		return nil //nolint:nilerr
	}
	if stream := c.streams[event.streamID]; stream != nil {
		stream.priority = updated
		return nil
	}
	if event.streamID&1 == 0 {
		// RFC 9218, Section 7.1: a closed push stream's signal is discarded;
		// only an idle one is an error.
		if c.streamIsIdle(event.streamID) {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errors.New("http2: priority update targets an invalid future stream")}
		}
		return nil
	}
	if event.streamID > c.lastClientStreamID {
		// RFC 9218, Section 7.1: prioritized idle streams plus open streams may
		// not exceed SETTINGS_MAX_CONCURRENT_STREAMS; a signal that would is a
		// connection error.
		c.prunePriorityUpdates()
		added := 1
		if _, exists := c.priorityUpdates[event.streamID]; exists {
			added = 0
		}
		if c.prioritizedStreamsExceed(added) {
			return &serverError{code: xhttp2.ErrCodeProtocol, err: errTooManyPrioritizedStreams}
		}
		c.priorityUpdates[event.streamID] = updated
	}
	return nil
}

// prioritizedStreamsExceed reports whether the hints held for idle streams,
// the open client streams and added more streams exceed the limit.
func (c *serverConn) prioritizedStreamsExceed(added int) bool {
	return len(c.priorityUpdates)+int(c.openStreams)+added > int(c.config.maxConcurrentStreams)
}

// prunePriorityUpdates drops the hints of streams that are no longer idle. A
// hint is stored only for an ID above lastClientStreamID, so there is
// nothing to drop until that moves.
func (c *serverConn) prunePriorityUpdates() {
	if c.priorityPrunedThroughID == c.lastClientStreamID {
		return
	}
	c.priorityPrunedThroughID = c.lastClientStreamID
	for streamID := range c.priorityUpdates {
		if streamID <= c.lastClientStreamID {
			delete(c.priorityUpdates, streamID)
		}
	}
}

// writeOffPendingHandlers stops the flush from waiting for the handlers that
// haven't reported back. They proved slow, or a response is going out without
// them: either way their own responses go out as they complete.
func (c *serverConn) writeOffPendingHandlers() {
	if c.pendingHandlers == 0 {
		return
	}
	c.pendingHandlers = 0
	c.handlerGen++
}

// streamedOutput records output a stream produces apart from its handler's
// return: a chunk or the end of a streamed body, an informational response.
// The flush waits for the batch that stream's handler started in, and for no
// later one.
func (c *serverConn) streamedOutput(stream *serverStream) {
	if stream.handlerGen != c.handlerGen {
		c.flushSoon = true
	}
}

func (c *serverConn) processCommand(command *serverCommand) error {
	if command.kind == serverCommandHandlerDone || command.kind == serverCommandJobDone {
		if command.generation == c.handlerGen && c.pendingHandlers > 0 {
			c.pendingHandlers--
		} else {
			// A written-off handler's response waits for nobody.
			c.flushSoon = true
		}
	}
	// A write its StreamConn already cut reports the cut whatever became of
	// the stream.
	if command.kind == serverCommandResponseData && command.write != nil && command.write.isCut() {
		command.write.complete(errInterrupted)
		return nil
	}
	if command.kind == serverCommandInspect {
		command.inspect(c)
		command.result <- nil
		return nil
	}
	switch command.kind {
	case serverCommandContextReleased:
		c.returnDeferredCharges(command.stream)
		return nil
	case serverCommandBodyClosed:
		return c.handleBodyClosed(command.stream, command.err)
	}
	stream := c.streams[command.streamID]
	if stream == nil {
		command.fail(ErrStreamClosed)
		return nil
	}
	switch command.kind {
	case serverCommandHandlerDone:
		c.releaseStreamWorker(stream)
		return c.handleHandlerDone(stream, command.requestCtx)
	case serverCommandJobDone:
		c.releaseStreamWorker(stream)
		return c.handleJobDone(stream, command.statusCode)
	case serverCommandInformational:
		if !stream.precedesFinalResponse() {
			command.result <- ErrStreamClosed
			return nil
		}
		block, err := c.encodeInformationalHeaders(command.statusCode, command.header, c.peerMaxHeaderListSize)
		if err != nil {
			command.result <- err
			if errors.Is(err, errHeaderBlockEncode) {
				return err
			}
			// Nothing reached the HPACK encoder, so this is the handler's
			// problem, not the connection's.
			return nil
		}
		err = c.writeHeaderBlock(stream.id, false, block)
		stream.informationalSent = true
		command.result <- err
		c.streamedOutput(stream)
		return err
	case serverCommandResponseData:
		if stream.isReset || stream.localClosed {
			command.fail(stream.closedError())
			return nil
		}
		responseBusy := len(stream.pendingData) != 0 || stream.pendingAck != nil ||
			stream.pendingWrite != nil || stream.responseEOF
		if responseBusy {
			command.fail(errors.New("http2: response stream has pending data"))
			return nil
		}
		if stream.expectedResponse >= 0 && stream.responseBytes+int64(len(command.data)) > stream.expectedResponse {
			err := errors.New("http2: response body exceeds content-length")
			command.fail(err)
			return c.abortStream(stream.id, xhttp2.ErrCodeInternal, err)
		}
		stream.pendingData = command.data
		if command.write != nil {
			stream.pendingWrite = command.write
		} else {
			stream.pendingAck = command.result
		}
		stream.responseBytes += int64(len(command.data))
		c.queueFlush(stream)
		c.streamedOutput(stream)
		return nil
	case serverCommandResponseEOF:
		if stream.isReset || stream.localClosed {
			command.result <- stream.closedError()
			return nil
		}
		// err is the body stream's failure as the pump classified it: a read
		// error other than the bare io.EOF, or any Close error.
		if command.err != nil {
			command.result <- command.err
			return c.abortStream(stream.id, xhttp2.ErrCodeInternal, command.err)
		}
		if stream.expectedResponse >= 0 && stream.responseBytes != stream.expectedResponse {
			err := errors.New("http2: response body length doesn't match content-length")
			command.result <- err
			return c.abortStream(stream.id, xhttp2.ErrCodeInternal, err)
		}
		// The body's producer is done, and the trailer section is as it
		// left it: one it declared while it ran, which the header block
		// didn't know of, ends the stream too, as it follows the last
		// chunk over HTTP/1. An adapted net/http handler's TrailerPrefix
		// fields are declared this late.
		stream.responseHasTrailers = len(stream.request.Response.Header.PeekTrailerKeys()) != 0
		stream.responseEOF = true
		c.queueFlush(stream)
		c.streamedOutput(stream)
		if stream.pendingData == nil {
			command.result <- nil
		} else {
			stream.pendingAck = command.result
		}
		return nil
	case serverCommandResponsePumpDone:
		stream.responsePumpDone = true
		c.maybeFinalizeStream(stream)
		return nil
	case serverCommandStreamHandlerDone:
		stream.handlerDone = true
		if stream.localClosed {
			return c.finishResponse(stream)
		}
		stream.responseEOF = true
		c.queueFlush(stream)
		c.streamedOutput(stream)
		return nil
	case serverCommandPush:
		err := c.handlePush(stream, command.target, command.pushOpts)
		command.result <- err
		if _, fatal := errors.AsType[*serverError](err); fatal {
			return err
		}
		return nil
	case serverCommandCloseRead:
		if err := c.discardRequestBody(stream); err != nil {
			command.result <- err
			return err
		}
		if stream.body != nil {
			stream.body.fail(net.ErrClosed)
		}
		command.result <- nil
		return nil
	case serverCommandRequestReadTimeout:
		if stream.remoteClosed {
			return nil
		}
		return c.requestReadTimedOut(stream)
	case serverCommandCancelStream:
		return c.abortStream(stream.id, xhttp2.ErrCodeCancel, command.err)
	case serverCommandInterruptWrite:
		// A notification can arrive after its write ended and another began;
		// only the cut write is ended.
		if stream.pendingWrite != nil && stream.pendingWrite == command.write && command.write.isCut() {
			c.cutPendingWrite(stream)
		}
		return nil
	case serverCommandResponseWriteTimeout:
		if command.generation != stream.writeTimeoutGen || stream.writeTimer == nil {
			return nil
		}
		return c.abortStream(stream.id, xhttp2.ErrCodeInternal, command.err)
	default:
		return nil
	}
}

// requestReadTimedOut answers a request whose body didn't arrive within the
// read timeout as HTTP/1's serve loop does: through the error path, with the
// *net.OpError shape its ErrorHandler sees, when no handler owns the request
// yet; a handler that already reads the body gets the error from its reads.
func (c *serverConn) requestReadTimedOut(stream *serverStream) error {
	timeoutErr := &net.OpError{Op: "read", Err: fasthttp.ErrTimeout}
	switch {
	case stream.handlerPending():
		c.refuseRequest(stream, timeoutErr)
		return nil
	case stream.jobState == jobStateFinished:
		// No job will start again: the response in progress stands.
		return nil
	case stream.job == jobExpect:
		// The Expect job's completion answers; a refusal already recorded
		// stands.
		if stream.refusedDuringJob {
			return nil
		}
		if err := c.discardRequestBody(stream); err != nil {
			return err
		}
		stream.jobErr = timeoutErr
		stream.refusedDuringJob = true
		if stream.jobState == jobStateQueued {
			stream.job = jobError
		}
		return nil
	case stream.job == jobError:
		// The error response in progress stands.
		return nil
	default:
		// The handler owns a streamed body: its reads report the timeout and
		// it answers as it sees fit.
		if stream.body != nil {
			stream.body.fail(timeoutErr)
		}
		return nil
	}
}

func (c *serverConn) runHandler(stream *serverStream) {
	requestCtx := stream.request
	if err := c.preParseMultipartForm(stream); err != nil {
		// As HTTP/1's body read: the request is reset before ErrorHandler
		// sees it, and the handler never runs.
		requestCtx.Request.Reset()
		c.writeErrorResponse(requestCtx, err)
	} else {
		c.protocolContext.StartHandler(requestCtx)
		c.server.Handler(requestCtx)
	}
	stream.markJobReturned()
	c.markAbandonedIfTimedOut(stream)
	c.finishStreamWork(stream, &serverCommand{
		kind:       serverCommandHandlerDone,
		streamID:   stream.id,
		generation: stream.handlerGen,
		requestCtx: requestCtx,
	})
}

// preParseMultipartForm parses the form before the handler where HTTP/1
// does, which the root package decides: a body within the request's limit is
// all that is this package's to say.
func (c *serverConn) preParseMultipartForm(stream *serverStream) error {
	if stream.declaredOverLimit {
		return nil
	}
	return c.protocolContext.PreParseMultipartForm(stream.request)
}

func (c *serverConn) handleHandlerDone(stream *serverStream, requestCtx *fasthttp.RequestCtx) error {
	stream.handlerDone = true
	if stream.request != requestCtx {
		return errors.New("http2: handler returned an unexpected request context")
	}
	if timeoutResponse := requestCtx.LastTimeoutErrorResponse(); timeoutResponse != nil {
		// The same request: its number and connection, not a new count.
		replacement := c.protocolContext.AcquireReplacementRequestCtx(stream, requestCtx)
		timeoutResponse.CopyTo(&replacement.Response)
		// The timed-out handler keeps the original; AcceptStream stops
		// reading stream.request once runHandler marked the stream abandoned.
		stream.request = replacement
		// And it keeps what the request is charged for, its slot and its
		// body, until it returns: the stream goes on without them, with a
		// timeout response to send.
		if c.protocolContext.ReleaseRequestCtx(requestCtx, c.contextReleased) == fasthttp.RequestCtxReleasing {
			c.deferCharges(stream)
		}
		requestCtx = replacement
	}
	if stream.isReset {
		c.maybeFinalizeStream(stream)
		return nil
	}
	// Connection-close intent ends the connection's use for requests, as
	// it does over HTTP/1: the response goes out, then the drain starts. The
	// field itself never reaches the wire.
	closeAfterResponse := c.server.DisableKeepalive || requestCtx.Response.ConnectionClose()
	if !stream.hasAbandonedRequest && stream.hijackRejected {
		if stream.hijackNoResponse {
			// The handler gave the exchange up without answering, as the
			// adaptor's abort does; HTTP/1 closes the connection on it.
			if err := c.abortStream(stream.id, xhttp2.ErrCodeInternal, errHijackWithoutResponse); err != nil {
				return err
			}
			if closeAfterResponse {
				return c.beginDrain()
			}
			return nil
		}
		requestCtx = c.replaceRejectedHijack(stream, requestCtx)
	}
	if err := c.sendResponse(stream, requestCtx); err != nil {
		return err
	}
	if closeAfterResponse {
		return c.beginDrain()
	}
	return nil
}

// replaceRejectedHijack answers a handler that hijacked its connection with
// a 501, which HTTP/2 has no way to do, and returns the context that carries
// it. That is a context of its own, as a timeout's response has one: the
// handler's response isn't sent, and its context is released as a whole,
// with what the application's code is still to do for it: a body writer that
// runs or was never started, the Close of its body stream, its completion
// callback. None of that is the 501's to wait for, or to fail with. The
// request's charges stay with the handler's context until it is released.
func (c *serverConn) replaceRejectedHijack(stream *serverStream, requestCtx *fasthttp.RequestCtx) *fasthttp.RequestCtx {
	replacement := c.protocolContext.AcquireReplacementRequestCtx(stream, requestCtx)
	replacement.Response.SetStatusCode(fasthttp.StatusNotImplemented)
	replacement.Response.SetBodyString("connection hijacking isn't supported for HTTP/2 requests")
	stream.request = replacement
	stream.closeOwnRequestBodyOf(requestCtx)
	if c.protocolContext.ReleaseRequestCtx(requestCtx, c.contextReleased) == fasthttp.RequestCtxReleasing {
		c.deferCharges(stream)
	}
	return replacement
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
		stream.responseHeaderSent = true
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
		stream.discarding = requestCtx
		c.closeBodyOffLoop(stream, requestCtx, false)
		return nil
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
		stream.responseHeaderSent = true
		stream.localClosed = true
		return c.finishResponse(stream)
	}
	if response.IsBodyStream() {
		stream.expectedResponse = expectedResponse
		if err := c.writeHeaderBlock(stream.id, false, block); err != nil {
			return err
		}
		stream.responseHeaderSent = true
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
	stream.responseHeaderSent = true
	if endStream {
		stream.localClosed = true
		return c.finishResponse(stream)
	}
	c.armResponseWriteTimeout(stream)
	if len(body) != 0 {
		stream.pendingData = body
	}
	stream.responseEOF = true
	c.queueFlush(stream)
	return nil
}

// startResponsePump streams requestCtx's response body to the stream. The
// response's declared length was settled before its header block was encoded,
// so the transfer reader applies HTTP/1's sized rules. The stream the
// response holds stays the raw one, which a cancel takes from it to close
// under the pump's Read.
func (c *serverConn) startResponsePump(stream *serverStream, requestCtx *fasthttp.RequestCtx) {
	stream.responsePumpStarted = true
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
	if stream.isReset || stream.request != requestCtx {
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

// logf writes through Server.Logger, or the standard logger as the Server's
// default.
func (c *serverConn) logf(format string, args ...any) {
	if c.server.Logger != nil {
		c.server.Logger.Printf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// cancelResponsePump marks a started pump as cut short by the connection and,
// when the body stream's type allows a Close during a Read, closes it from a
// goroutine of its own so that a Read the pump is blocked in returns. The
// Close is the pump's otherwise, and whoever takes it does so under pumpMu.
func (c *serverConn) cancelResponsePump(stream *serverStream) {
	if !stream.responsePumpStarted || stream.responsePumpDone || stream.pumpCanceled {
		return
	}
	stream.pumpCanceled = true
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

func (c *serverConn) startStreamHandler(stream *serverStream, handler fasthttp.StreamHandler) {
	stream.handlerDone = false
	stream.hasStreamConn = true
	// The stream handler counts toward the job bound like the handler did.
	c.reserveJobSlot(stream)
	stream.work.Add(1)
	c.workers.Go(func() {
		streamConn := newStreamConn(c, stream)
		handler(streamConn)
		_ = streamConn.Close()
		c.finishStreamWork(stream, &serverCommand{kind: serverCommandStreamHandlerDone, streamID: stream.id})
	})
}

// queueFlush marks a stream as owing output. Entries are stream IDs kept in
// ascending order; a connection never reuses an ID, so a stale entry resolves
// to nil and drops. IDs mostly rise, making the sorted insert an append.
func (c *serverConn) queueFlush(stream *serverStream) {
	if stream.flushQueued {
		return
	}
	stream.flushQueued = true
	if n := len(c.flushQueue); n == 0 || c.flushQueue[n-1] < stream.id {
		c.flushQueue = append(c.flushQueue, stream.id)
		return
	}
	at, _ := slices.BinarySearch(c.flushQueue, stream.id)
	c.flushQueue = slices.Insert(c.flushQueue, at, stream.id)
}

func (c *serverConn) flushResponses() error {
	if len(c.flushQueue) == 0 {
		return nil
	}
	defer c.compactFlushQueue()
	for urgency := range c.flushBuckets {
		c.flushBuckets[urgency] = c.flushBuckets[urgency][:0]
	}
	for _, streamID := range c.flushQueue {
		if stream := c.streams[streamID]; stream != nil {
			urgency := min(stream.priority.urgency, uint8(len(c.flushBuckets)-1))
			c.flushBuckets[urgency] = append(c.flushBuckets[urgency], streamID)
		}
	}
	// The queue ascends by stream ID, so non-incremental responses drain in
	// stream order while incremental ones share their urgency round-robin
	// (RFC 9218, Section 10). A level is done before the next one starts.
	for urgency := range c.flushBuckets {
		// The round-robin goes on where the flush before left it: with
		// credit for one frame at a time, starting over each time would
		// give every frame to the lowest stream.
		cursor := &c.incrementalCursor[urgency]
		if !c.hasIncrementalAfter(c.flushBuckets[urgency], *cursor) {
			*cursor = 0
		}
		first := true
		for another := true; another; first = false {
			another = false
			for _, streamID := range c.flushBuckets[urgency] {
				stream := c.streams[streamID]
				if stream == nil {
					continue
				}
				incremental := stream.priority.incremental
				if incremental && first && streamID <= *cursor {
					// Its turn comes after the streams behind it.
					another = true
					continue
				}
				pending := len(stream.pendingData)
				more, err := c.flushStream(stream, !incremental)
				if err != nil {
					return err
				}
				if incremental && c.streams[streamID] == stream && len(stream.pendingData) != pending {
					*cursor = streamID
				}
				another = another || more
			}
		}
	}
	return nil
}

// hasIncrementalAfter reports whether an incremental response of bucket is
// on a stream past cursor, the one that sent last.
func (c *serverConn) hasIncrementalAfter(bucket []uint32, cursor uint32) bool {
	for _, streamID := range bucket {
		if streamID > cursor {
			if stream := c.streams[streamID]; stream != nil && stream.priority.incremental {
				return true
			}
		}
	}
	return false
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
		canSendData := len(stream.pendingData) != 0 && !stream.isReset && !stream.localClosed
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
		isLast := amount == len(stream.pendingData) && stream.responseEOF && !stream.responseHasTrailers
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
			stream.localClosed = true
			return false, c.finishResponse(stream)
		}
		if !drain {
			return true, nil
		}
	}

	responseComplete := len(stream.pendingData) == 0 && stream.responseEOF && !stream.localClosed
	if !responseComplete {
		return false, nil
	}
	if !stream.responseHasTrailers {
		if err := c.framer.WriteData(stream.id, true, nil); err != nil {
			return false, err
		}
		stream.localClosed = true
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
	stream.localClosed = true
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

func (c *serverConn) compactFlushQueue() {
	remaining := c.flushQueue[:0]
	for _, streamID := range c.flushQueue {
		stream := c.streams[streamID]
		if stream == nil {
			continue
		}
		pendingEOF := len(stream.pendingData) == 0 && stream.responseEOF
		pendingData := len(stream.pendingData) != 0 && !stream.isReset
		if !stream.localClosed && (pendingData || pendingEOF) {
			remaining = append(remaining, streamID)
			continue
		}
		stream.flushQueued = false
	}
	c.flushQueue = remaining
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
	stream.responseEOF = false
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

func (c *serverConn) restoreUnconsumedFlow(stream *serverStream) {
	stream.requestBodyDiscarded = true
	c.restoreConnectionWindow(stream.unconsumedFlow)
	stream.unconsumedFlow = 0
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
	return !s.responsePumpStarted && s.request != nil && s.request.LastTimeoutErrorResponse() == nil &&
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
	if stream.responsePumpStarted && !stream.responsePumpDone {
		return false
	}
	if !stream.isReset && (!stream.localClosed || !stream.remoteClosed) {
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
	stream.responseEOF = false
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
		stream.isReset = true
		stream.localClosed = true
		stream.remoteClosed = true
		stream.handlerDone = true
		stream.responsePumpDone = true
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
	if stream != nil && (stream.isReset || stream.resetSent) {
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

func (c *serverConn) handlePush(parent *serverStream, target string, opts *fasthttp.PushOptions) error {
	if c.peerGoingAway {
		return fasthttp.ErrPushNotAllowed
	}
	if !c.config.enablePush || !c.peerAllowsPush {
		return fasthttp.ErrPushDisabled
	}
	if !parent.precedesFinalResponse() {
		return fasthttp.ErrPushNotAllowed
	}
	// Two counts: the pushes open on the wire, which the peer limits too,
	// and the pushes whose work isn't over, a handler, a body or what
	// outlives the stream. One that the peer reset leaves the first at once.
	pushExhausted := parent.isPush || c.activePushes >= maxPromisedStreams ||
		c.activePushes >= c.peerMaxConcurrentStreams || c.pushWork >= maxPromisedStreams
	if pushExhausted {
		return fasthttp.ErrPushLimit
	}
	if c.nextPushStreamID == 0 || c.nextPushStreamID > math.MaxInt32 {
		return fasthttp.ErrPushLimit
	}

	method := fasthttp.MethodGet
	if opts != nil && opts.Method != "" {
		method = opts.Method
	}
	if method != fasthttp.MethodGet && method != fasthttp.MethodHead {
		return errors.New("http2: pushed request method must be GET or HEAD")
	}
	if target == "" {
		return errors.New("http2: pushed request target is empty")
	}

	if opts != nil && opts.Header != nil {
		// The rules of RFC 9113, Section 8.4, shared with the client's
		// promise validation; All yields canonical names.
		for key, value := range opts.Header.All() {
			if err := validatePromisedField(c.strings.name(key), string(value)); err != nil {
				return err
			}
		}
	}

	parentURI := parent.request.URI()
	uri := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(uri)
	if err := uri.Parse(parentURI.Host(), []byte(target)); err != nil {
		return fmt.Errorf("http2: invalid pushed request target: %w", err)
	}
	// An origin-form target is relative to the parent's origin.
	if target[0] == '/' {
		uri.SetSchemeBytes(parentURI.Scheme())
	}
	if !bytes.Equal(uri.Host(), parentURI.Host()) || !bytes.Equal(uri.Scheme(), parentURI.Scheme()) {
		return errors.New("http2: pushed request must have the same origin as its parent")
	}

	streamID := c.nextPushStreamID
	stream := newServerStream(c, streamID)
	stream.isPush = true
	stream.priority = parent.priority
	stream.remoteClosed = true
	stream.maxBody = parent.maxBody
	stream.writeTimeout = c.server.WriteTimeout
	requestCtx := c.protocolContext.AcquireRequestCtx(c.conn, stream)
	stream.request = requestCtx
	if opts != nil && opts.Header != nil {
		opts.Header.CopyTo(&requestCtx.Request.Header)
	}
	requestCtx.Request.SetURI(uri)
	requestCtx.Request.Header.SetMethod(method)
	requestCtx.Request.Header.SetHostBytes(uri.Host())
	requestCtx.Request.Header.SetRequestURIBytes(uri.RequestURI())
	requestCtx.Request.Header.SetProtocol(protocolName)
	requestCtx.Request.Header.SetConnectProtocol("")

	block, err := c.encodeRequestHeaders(&requestCtx.Request, wireOnlyFields{}, c.peerMaxHeaderListSize, false)
	encoded := err == nil
	if encoded {
		err = c.writePushPromise(parent.id, streamID, block)
	}
	if err != nil {
		c.protocolContext.ReleaseRequestCtx(requestCtx, nil)
		stream.request = nil
		stream.cancel(err)
		releaseServerStream(stream)
		// Past the HPACK encoder the block is owed to the peer.
		if encoded || errors.Is(err, errHeaderBlockEncode) {
			return &serverError{code: xhttp2.ErrCodeInternal, err: err}
		}
		return err
	}
	c.nextPushStreamID += 2
	c.activePushes++
	c.pushWork++
	stream.holdsPushWork = true
	c.streams[streamID] = stream
	c.startJob(stream, jobHandler)
	return nil
}

func (c *serverConn) writePushPromise(parentID, promisedID uint32, block []byte) error {
	// The payload also carries the 4-byte promised stream ID.
	firstLength := min(len(block), c.peerMaxFrameSize-4)
	if err := c.framer.WritePushPromise(xhttp2.PushPromiseParam{
		StreamID:      parentID,
		PromiseID:     promisedID,
		BlockFragment: block[:firstLength],
		EndHeaders:    firstLength == len(block),
	}); err != nil {
		return err
	}
	return writeContinuationFrames(c.framer, parentID, block[firstLength:], c.peerMaxFrameSize)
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
