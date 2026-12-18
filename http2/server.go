// Connection setup, the frame reader and the server event loop.
// Only the connection's owner goroutine touches the connection's state.

package http2

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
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
	// One timer bounds the flush waits of the connection's lifetime.
	flushWait := flushCoalesceTimeout
	if c.config.flushWait != 0 {
		flushWait = c.config.flushWait
	}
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
					coalesceTimer = time.NewTimer(flushWait)
				} else {
					coalesceTimer.Reset(flushWait)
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
		if stream.sendClosed() {
			command.fail(stream.closedError())
			return nil
		}
		responseBusy := len(stream.pendingData) != 0 || stream.pendingAck != nil ||
			stream.pendingWrite != nil || stream.responseState == responseEnding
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
		if stream.sendClosed() {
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
		stream.responseState = responseEnding
		c.queueFlush(stream)
		c.streamedOutput(stream)
		if stream.pendingData == nil {
			command.result <- nil
		} else {
			stream.pendingAck = command.result
		}
		return nil
	case serverCommandResponsePumpDone:
		stream.pumpState = pumpDone
		c.maybeFinalizeStream(stream)
		return nil
	case serverCommandStreamHandlerDone:
		stream.handlerDone = true
		if stream.sendClosed() {
			return c.finishResponse(stream)
		}
		stream.responseState = responseEnding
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

// logf writes through Server.Logger, or the standard logger as the Server's
// default.
func (c *serverConn) logf(format string, args ...any) {
	if c.server.Logger != nil {
		c.server.Logger.Printf(format, args...)
		return
	}
	log.Printf(format, args...)
}
