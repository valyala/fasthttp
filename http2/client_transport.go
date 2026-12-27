package http2

import (
	"crypto/tls"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/protocol"
)

type clientPool struct {
	transport *Transport
	hc        *fasthttp.HostClient
	config    clientConfig

	// idleSeq numbers the moments connections turned idle; ConnPoolStrategy
	// orders them by it.
	idleSeq atomic.Uint64

	mu       sync.Mutex
	conns    []*clientConn
	dialing  *dialCall
	parallel *dialCall // a second expansion dial, only while dialing is set
	// retiring counts connections closing outside mu; their HostClient slots
	// free once they finish.
	retiring int
	h1Only   bool
	closed   bool
	// closeRequested records a CloseIdleConnections that found the pool in
	// use; the cleanup that empties it then removes it, h1Only included.
	closeRequested bool

	// FIFO of requests waiting for a dial or MaxConns capacity: queue from
	// queueHead on, so that waking the first doesn't move the rest. wakeMu
	// is a leaf lock: connections signal waiters under their own lock.
	wakeMu    sync.Mutex
	queue     []*poolWaiter
	queueHead int
	waiters   atomic.Int32 // len(queue) - queueHead
}

// A dialCall belongs to the requests waiting on one dial. The dialer
// publishes its error under pool.mu before waking those requests. They can
// still see it after another dial has started or the pool has been removed.
type dialCall struct {
	err      error
	reserved bool
}

// A timeout at the initiating request's deadline only ends that request.
// The dialer's own timeout, like any other dial failure, reaches the waiters.
func (d *dialCall) finish(err error, deadline time.Time) {
	if err == nil || errors.Is(err, fasthttp.ErrNoFreeConns) {
		return
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) &&
		(isTimeout(err) || errors.Is(err, fasthttp.ErrTimeout) ||
			errors.Is(err, fasthttp.ErrDialTimeout) || errors.Is(err, fasthttp.ErrTLSHandshakeTimeout)) {
		return
	}
	d.err = err
}

type poolWaiter struct {
	ready chan struct{}
	// The request owns its deadline. The queue only touches ready.
	deadline time.Time
	expiry   error
}

// limit keeps the first bound on the wait. The request deadline is set
// first and wins a tie. Rescanning the pool never renews either bound.
func (w *poolWaiter) limit(deadline time.Time, expiry error) {
	if !deadline.IsZero() && (w.deadline.IsZero() || deadline.Before(w.deadline)) {
		w.deadline, w.expiry = deadline, expiry
	}
}

func (w *poolWaiter) expired() bool {
	return w != nil && w.expiry != nil && !time.Now().Before(w.deadline)
}

// Transport is a native fasthttp HTTP/2 client transport. A Transport may be
// shared by multiple HostClient values.
type Transport struct {
	config      ClientConfig
	configError error

	// mu serializes pool creation and removal; lookups go through the
	// lock-free fast path of pools.
	mu    sync.Mutex
	pools sync.Map // map[*fasthttp.HostClient]*clientPool
}

// NewTransport returns a transport that ConfigureHostClient can install on
// several HostClients. Each keeps its own HTTP/1 fallback and connection pool.
func NewTransport(config ClientConfig) *Transport { //nolint:gocritic // config by value is the public contract
	_, err := normalizeClientConfig(nil, &config)
	return &Transport{
		config:      config,
		configError: err,
	}
}

// ConfigureHostClient enables HTTP/2 on hc while preserving the built-in
// HTTP/1 transport as its fallback.
//
//nolint:gocritic // config by value is the public contract
func ConfigureHostClient(hc *fasthttp.HostClient, config ClientConfig) error {
	return NewTransport(config).ConfigureHostClient(hc)
}

// ConfigureClient arranges for every HostClient lazily created by c to use a
// shared HTTP/2 transport. A ConfigureClient hook already set on c runs first.
func ConfigureClient(c *fasthttp.Client, config ClientConfig) error { //nolint:gocritic // config by value is the public contract
	if c == nil {
		return errors.New("http2: client is nil")
	}
	transport := NewTransport(config)
	if transport.configError != nil {
		return transport.configError
	}
	previous := c.ConfigureClient
	c.ConfigureClient = func(hc *fasthttp.HostClient) error {
		if previous != nil {
			if err := previous(hc); err != nil {
				return err
			}
		}
		return transport.ConfigureHostClient(hc)
	}
	return nil
}

// validateClientMode rejects a mode hc's scheme can't serve.
func validateClientMode(hc *fasthttp.HostClient, mode ClientMode) error {
	if mode == PriorKnowledge && hc.IsTLS {
		return errors.New("http2: prior knowledge mode requires a cleartext HostClient")
	}
	if mode == RequireHTTP2 && !hc.IsTLS {
		return errors.New("http2: require HTTP/2 mode requires a TLS HostClient")
	}
	return nil
}

// ConfigureHostClient installs t on hc before its first use. When discarding
// hc, call hc.CloseIdleConnections to release its pool.
func (t *Transport) ConfigureHostClient(hc *fasthttp.HostClient) error {
	if hc == nil {
		return errors.New("http2: host client is nil")
	}
	if t == nil {
		return errors.New("http2: transport is nil")
	}
	if _, err := t.configFor(hc); err != nil {
		return err
	}
	return t.register(hc)
}

func (t *Transport) register(hc *fasthttp.HostClient) error {
	return clientHooks.Register(hc, &clientTransport{
		RoundTrip:            t.roundTrip,
		OpenStream:           t.openStream,
		IdleConnsCount:       t.IdleConnsCount,
		CloseIdleConnections: t.CloseIdleConnections,
		MinTLSVersion:        tls.VersionTLS12,
	})
}

// A Transport registered directly must make the same checks as
// ConfigureHostClient, even for a call that won't need a pool.
func (t *Transport) configFor(hc *fasthttp.HostClient) (clientConfig, error) {
	if t.configError != nil {
		return clientConfig{}, t.configError
	}
	if err := validateClientMode(hc, t.config.Mode); err != nil {
		return clientConfig{}, err
	}
	return normalizeClientConfig(hc, &t.config)
}

// loadPool returns the pool registered for hc, or nil.
func (t *Transport) loadPool(hc *fasthttp.HostClient) *clientPool {
	value, _ := t.pools.Load(hc)
	pool, _ := value.(*clientPool)
	return pool
}

func (t *Transport) poolFor(hc *fasthttp.HostClient) (*clientPool, error) {
	if pool := t.loadPool(hc); pool != nil {
		return pool, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if pool := t.loadPool(hc); pool != nil {
		return pool, nil
	}
	config, err := t.configFor(hc)
	if err != nil {
		return nil, err
	}
	pool := &clientPool{
		transport: t,
		hc:        hc,
		config:    config,
	}
	t.pools.Store(hc, pool)
	return pool, nil
}

func (t *Transport) roundTrip(
	attempt clientAttempt,
	hc *fasthttp.HostClient,
	req *fasthttp.Request,
	resp *fasthttp.Response,
) (protocol.Retry, error) {
	if !hc.IsTLS && t.config.Mode != PriorKnowledge {
		if _, err := t.configFor(hc); err != nil {
			return protocol.NoRetry, err
		}
		return protocol.HTTP1(clientHooks.RoundTripHTTP1(hc, req, resp, attempt.Deadline))
	}
	stream, fallback, err := t.acquireStream(attempt.Deadline, hc, req, resp, false)
	if err != nil {
		return protocol.NoRetry, err
	}
	if fallback != nil {
		return protocol.HTTP1(fallback.RoundTripHTTP1(req, resp))
	}
	if stream == nil {
		return protocol.HTTP1(clientHooks.RoundTripHTTP1(hc, req, resp, attempt.Deadline))
	}
	return stream.conn.roundTrip(attempt, stream)
}

func (t *Transport) openStream(
	attempt clientAttempt,
	hc *fasthttp.HostClient,
	req *fasthttp.Request,
	resp *fasthttp.Response,
) (fasthttp.StreamConn, error) {
	if !t.config.EnableExtendedConnect || !hc.IsTLS && t.config.Mode != PriorKnowledge {
		if _, err := t.configFor(hc); err != nil {
			return nil, err
		}
		return nil, fasthttp.ErrProtocolNotSupported
	}
	stream, fallback, err := t.acquireStream(attempt.Deadline, hc, req, resp, true)
	if err != nil {
		return nil, err
	}
	if fallback != nil {
		_ = fallback.Close()
		return nil, fasthttp.ErrProtocolNotSupported
	}
	if stream == nil {
		return nil, fasthttp.ErrProtocolNotSupported
	}
	result := stream.conn.openStream(attempt, stream)
	return result.streamConn, result.err
}

// IdleConnsCount reports the open HTTP/2 connections owned for hc with no
// stream in flight; HostClient.IdleConnsCount adds it to its HTTP/1 count.
func (t *Transport) IdleConnsCount(hc *fasthttp.HostClient) int {
	pool := t.loadPool(hc)
	if pool == nil {
		return 0
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	idle := 0
	for _, conn := range pool.conns {
		if conn.isIdle() {
			idle++
		}
	}
	return idle
}

// CloseIdleConnections closes idle HTTP/2 connections owned for hc.
func (t *Transport) CloseIdleConnections(hc *fasthttp.HostClient) {
	if pool := t.loadPool(hc); pool != nil {
		pool.closeIdle()
		t.removePoolIfEmpty(hc, pool, true)
	}
}

// removePoolIfEmpty unregisters pool once nothing uses or waits for it. An
// automatic cleanup keeps a pool that recorded the ALPN fallback to HTTP/1
// for as long as the HostClient lives; an explicit one (CloseIdleConnections)
// removes it, at once or, while the pool is still in use, through the cleanup
// that empties it. Lock order: t.mu, then pool.mu.
func (t *Transport) removePoolIfEmpty(hc *fasthttp.HostClient, pool *clientPool, explicit bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.loadPool(hc) != pool {
		return
	}
	pool.mu.Lock()
	if explicit {
		pool.closeRequested = true
	}
	empty := len(pool.conns) == 0 && pool.dialing == nil && pool.retiring == 0 && pool.waiters.Load() == 0 &&
		(!pool.h1Only || pool.closeRequested)
	if empty {
		pool.closed = true
	}
	pool.mu.Unlock()
	if empty {
		t.pools.Delete(hc)
	}
}

func (t *Transport) acquireStream(
	deadline time.Time,
	hc *fasthttp.HostClient,
	req *fasthttp.Request,
	resp *fasthttp.Response,
	isOpenStream bool,
) (*clientStream, clientLease, error) {
	p, err := t.poolFor(hc)
	if err != nil {
		return nil, nil, err
	}
	var waiter *poolWaiter
	var waitingOn *dialCall
	queued := false
	defer func() {
		if queued {
			p.stopWaiting(waiter)
		}
	}()
	for {
		// Taken before the limit is read: a SetMaxConns in between closes
		// the channel the wait below has.
		var limitGrown <-chan struct{}
		if queued {
			limitGrown = clientHooks.MaxConnsGrown(hc)
		}
		p.mu.Lock()
		if waiter.expired() {
			p.mu.Unlock()
			break
		}
		if waitingOn != nil && waitingOn.err != nil {
			p.mu.Unlock()
			return nil, nil, waitingOn.err
		}
		if p.closed {
			waitingOn = nil
			p.mu.Unlock()
			// The last connection can retire and unregister the pool
			// before a woken request gets here. Keep its wait budget
			// when following it to the new pool.
			if queued {
				p.stopWaiting(waiter)
				queued = false
			}
			p, err = t.poolFor(hc)
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		now := time.Now()
		var expired []*clientConn
		if len(p.conns) == 1 {
			conn := p.conns[0]
			if stream := conn.reserveStream(req, resp, isOpenStream, deadline, now, waiter); stream != nil {
				p.mu.Unlock()
				return stream, nil, nil
			}
			if conn.retiredIdle() {
				expired = append(expired, conn)
			}
		} else if len(p.conns) > 1 {
			var chosen *clientConn
			chosen, expired = p.pickConnLocked(now)
			if chosen != nil {
				stream := chosen.reserveStream(req, resp, isOpenStream, deadline, now, waiter)
				p.mu.Unlock()
				if stream != nil {
					return stream, nil, nil
				}
				continue // changed since it was picked: scan again
			}
		}
		if len(expired) != 0 {
			// Their slots count against MaxConns until they close, which
			// happens off this goroutine: the request deadline still applies.
			for _, conn := range expired {
				if conn.retireIdleLocked(true) {
					go conn.finishRetire()
				}
			}
			p.mu.Unlock()
			continue
		}

		// ALPN can differ between expansion dials. A fallback applies
		// to future dials, after trying the established HTTP/2 connections.
		if p.h1Only {
			p.mu.Unlock()
			return nil, nil, nil
		}
		call := p.startDialLocked(waiter, queued)
		if call == nil && waiter.expired() {
			// A connection lock or the limit check took the rest of
			// the wait. Don't start a dial now.
			p.mu.Unlock()
			break
		}
		atLimit := p.dialing == nil
		if atLimit && len(p.conns) == 0 && p.retiring == 0 && p.config.mode == PreferHTTP2 {
			// Every slot is an HTTP/1 connection: the request is HTTP/1's.
			p.mu.Unlock()
			return nil, nil, nil
		}
		// A retiring connection frees its slot, like a dial in progress.
		waitForSlot := atLimit && p.retiring == 0
		if call != nil {
			if queued {
				p.unlinkWaiter(waiter)
				queued = false
			}
			p.mu.Unlock()
			conn, fallback, err := p.dial(deadline, call.reserved)
			p.mu.Lock()
			call.finish(err, deadline)
			if p.dialing == call {
				p.dialing = p.parallel
			}
			p.parallel = nil
			if fallback != nil {
				p.h1Only = true
			}
			var stream *clientStream
			if conn != nil {
				p.conns = append(p.conns, conn)
				// Reserved before the pool is unlocked: the new connection
				// is never seen idle. At its creation time, so that it serves
				// the request that dialed it whatever MaxConnDuration is.
				stream = conn.reserveStream(req, resp, isOpenStream, deadline, conn.created, nil)
			}
			p.mu.Unlock()
			p.capacityChanged()
			if conn != nil {
				go conn.readLoop()
			}
			if err != nil {
				// A pool that holds nothing after its dial failed is gone;
				// the next request registers a new one.
				p.transport.removePoolIfEmpty(p.hc, p, false)
			}
			if fallback != nil || err != nil {
				return nil, fallback, err
			}
			if stream != nil {
				return stream, nil, nil
			}
			continue
		}
		if waitForSlot && p.hc.MaxConnWaitTimeout <= 0 {
			// Like a dial, a probe either supplies capacity or frees a
			// slot. Its own timer bounds the wait.
			if !p.probingLocked() {
				p.mu.Unlock()
				return nil, nil, fasthttp.ErrNoFreeConns
			}
			waitForSlot = false
		}
		if waiter == nil {
			waiter = &poolWaiter{ready: make(chan struct{}, 1)}
			waiter.limit(deadline, fasthttp.ErrTimeout)
		}
		if waitForSlot {
			// The wait starts when the pool is full, before joining
			// the queue. A later dial or retirement has what is left.
			waiter.limit(now.Add(p.hc.MaxConnWaitTimeout), fasthttp.ErrNoFreeConns)
		}
		if waitingOn == nil || waitingOn != p.dialing && waitingOn != p.parallel {
			waitingOn = p.dialing
			if p.parallel != nil {
				waitingOn = p.parallel
			}
		}
		if !queued {
			// Queued before the state is checked again, so a change in
			// between can't be missed.
			p.startWaiting(waiter)
			queued = true
			p.mu.Unlock()
			continue
		}
		p.mu.Unlock()

		dequeued, err := waiter.wait(limitGrown)
		if err != nil {
			return nil, nil, err
		}
		// A wakeup dequeued the waiter. A raised MaxConns leaves it in the
		// queue, where it keeps its place if the limit isn't what it waits
		// for.
		if dequeued {
			queued = false
		}
	}
	if !queued {
		// The wakeup was taken, but the stream wasn't. A waiter still
		// in the queue passes its wakeup on in stopWaiting.
		p.streamFreed()
	}
	return nil, nil, waiter.expiry
}

func (p *clientPool) probingLocked() bool {
	for _, c := range p.conns {
		c.mu.Lock()
		probing := c.probing != nil
		c.mu.Unlock()
		if probing {
			return true
		}
	}
	return false
}

// pickConnLocked chooses the connection to reserve on as HTTP/1's idle list
// does: among idle connections FIFO takes the one released earliest and LIFO
// the one released latest; without one, the first created with capacity. It
// also reports the connections found retired and idle. p.mu must be held.
func (p *clientPool) pickConnLocked(now time.Time) (chosen *clientConn, expired []*clientConn) {
	lifo := p.hc.ConnPoolStrategy == fasthttp.LIFO
	var chosenSeq uint64
	var active *clientConn
	for _, conn := range p.conns {
		seq, ok := conn.reservable(now)
		switch {
		case !ok:
			if conn.retiredIdle() {
				expired = append(expired, conn)
			}
		case seq == 0:
			if active == nil {
				active = conn
			}
		case chosen == nil || lifo && seq > chosenSeq || !lifo && seq < chosenSeq:
			chosen, chosenSeq = conn, seq
		}
	}
	if chosen == nil {
		chosen = active
	}
	return chosen, expired
}

// startDialLocked runs after the scan found no stream. The first dial
// discovers ALPN on its own. To expand a busy pool, claim the physical slot
// here, without joining the HostClient queue while holding the pool lock.
func (p *clientPool) startDialLocked(waiter *poolWaiter, queued bool) *dialCall {
	if len(p.conns) == 0 {
		if p.dialing != nil || p.hc.ConnsCount() >= clientHooks.MaxConns(p.hc) || waiter.expired() {
			return nil
		}
		p.dialing = &dialCall{}
		return p.dialing
	}
	if p.dialing != nil {
		if p.parallel != nil {
			return nil
		}
		// The dialer takes the first stream. Count this request once.
		// It may have taken its wakeup before wakeLocked published
		// the shorter queue.
		p.wakeMu.Lock()
		demand := len(p.queue) - p.queueHead
		p.wakeMu.Unlock()
		if !queued {
			demand++
		}
		if demand < int(min(provisionalStreams, p.config.maxConcurrentStreams)) {
			return nil
		}
		// A failed dial releases its slot before it can publish its
		// error under mu. Count it until its waiters have a result.
		if len(p.conns)+1 >= clientHooks.MaxConns(p.hc) {
			return nil
		}
	}
	var until time.Time
	if waiter != nil {
		until = waiter.deadline
	}
	if !clientHooks.TryReserveConn(p.hc, until) {
		return nil
	}
	call := &dialCall{reserved: true}
	if p.dialing == nil {
		p.dialing = call
	} else {
		p.parallel = call
	}
	return call
}

func (p *clientPool) dial(deadline time.Time, reserved bool) (*clientConn, clientLease, error) {
	var nextProtos []string
	if p.hc.IsTLS {
		nextProtos = []string{"h2", "http/1.1"}
	}
	dial := clientHooks.AcquireConn
	if reserved {
		dial = clientHooks.DialReserved
	}
	lease, err := dial(p.hc, deadline, nextProtos)
	if err != nil {
		return nil, nil, err
	}
	if p.hc.IsTLS {
		switch lease.NegotiatedProtocol() {
		case "h2":
		case "", "http/1.1":
			if p.config.mode == RequireHTTP2 {
				_ = lease.Close()
				return nil, nil, ErrHTTP2Required
			}
			return nil, lease, nil
		default:
			// Any other protocol came from the caller's NextProtos.
			_ = lease.Close()
			return nil, nil, errUnsupportedProtocol
		}
	}
	conn, err := newClientConn(p, lease)
	if err != nil {
		_ = lease.Close()
		return nil, nil, err
	}
	return conn, nil, nil
}

func (p *clientPool) startWaiting(waiter *poolWaiter) {
	p.wakeMu.Lock()
	p.queue = append(p.queue, waiter)
	p.queueChangedLocked()
	p.wakeMu.Unlock()
}

// stopWaiting dequeues a waiter that stops waiting. A wakeup it received
// but didn't take passes to the next waiter. The last waiter to leave retries
// the cleanup a failed dial couldn't finish while requests were queued.
func (p *clientPool) stopWaiting(waiter *poolWaiter) {
	if p.unlinkWaiter(waiter) {
		p.transport.removePoolIfEmpty(p.hc, p, false)
	}
}

// unlinkWaiter reports whether the queue is now empty.
func (p *clientPool) unlinkWaiter(waiter *poolWaiter) bool {
	p.wakeMu.Lock()
	if i := slices.Index(p.queue[p.queueHead:], waiter); i >= 0 {
		p.queue = slices.Delete(p.queue, p.queueHead+i, p.queueHead+i+1)
		p.queueChangedLocked()
	} else {
		// Dequeued by a wakeup it didn't take.
		select {
		case <-waiter.ready:
		default:
		}
		p.wakeLocked(1)
	}
	last := p.waiters.Load() == 0
	p.wakeMu.Unlock()
	return last
}

func (p *clientPool) wakeLocked(n int) {
	n = min(n, len(p.queue)-p.queueHead)
	for i := p.queueHead; i < p.queueHead+n; i++ {
		p.queue[i].ready <- struct{}{}
		p.queue[i] = nil
	}
	p.queueHead += n
	p.queueChangedLocked()
}

// queueChangedLocked publishes the queue's length, and reclaims the room in
// front of its head once that is the larger part of the array: every waiter
// is moved once for the woken ones that made the room.
func (p *clientPool) queueChangedLocked() {
	if p.queueHead != 0 && p.queueHead >= len(p.queue)-p.queueHead {
		n := copy(p.queue, p.queue[p.queueHead:])
		clear(p.queue[n:])
		p.queue, p.queueHead = p.queue[:n], 0
	}
	p.waiters.Store(int32(len(p.queue) - p.queueHead)) // #nosec G115
}

// streamFreed wakes the first waiter: a stream finished.
func (p *clientPool) streamFreed() {
	if p.waiters.Load() == 0 {
		return
	}
	p.wakeMu.Lock()
	p.wakeLocked(1)
	p.wakeMu.Unlock()
}

// capacityChanged wakes every waiter: a connection came or went, or a peer
// changed its stream limit.
func (p *clientPool) capacityChanged() {
	if p.waiters.Load() == 0 {
		return
	}
	p.wakeMu.Lock()
	p.wakeLocked(len(p.queue) - p.queueHead)
	p.wakeMu.Unlock()
}

// retireLocked takes conn out of the pool while it still holds its slot;
// retired follows once the slot is released. p.mu must be held.
func (p *clientPool) retireLocked(conn *clientConn) {
	if i := slices.Index(p.conns, conn); i >= 0 {
		p.conns = slices.Delete(p.conns, i, i+1)
	}
	p.retiring++
}

func (p *clientPool) retired() {
	p.mu.Lock()
	p.retiring--
	p.mu.Unlock()
	// Also wakes waiters blocked on MaxConns: the physical slot is free.
	p.capacityChanged()
	p.transport.removePoolIfEmpty(p.hc, p, false)
}

func (p *clientPool) closeIdle() {
	p.mu.Lock()
	connections := slices.Clone(p.conns)
	p.mu.Unlock()
	for _, conn := range connections {
		conn.cancelUnansweredPushes()
		conn.closeIfIdle()
	}
}

// wait reports whether a wakeup dequeued the waiter. A raised limit
// wakes it too, but leaves it in the queue.
func (w *poolWaiter) wait(limitGrown <-chan struct{}) (bool, error) {
	var expired <-chan time.Time
	if w.expiry != nil {
		wait := time.Until(w.deadline)
		if wait <= 0 {
			return false, w.expiry
		}
		timer := fasthttp.AcquireTimer(wait)
		defer fasthttp.ReleaseTimer(timer)
		expired = timer.C
	}
	select {
	case <-w.ready:
		return true, nil
	case <-limitGrown:
		return false, nil
	case <-expired:
		return false, w.expiry
	}
}
