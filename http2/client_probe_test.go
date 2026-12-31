package http2

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// Finish the initial SETTINGS exchange before starting a request that
// should see no frames at all. Tests send the probe ACKs themselves.
func warmProbePeer(t *testing.T, ln net.Listener, hc *fasthttp.HostClient) *clientPeer {
	t.Helper()
	warm := doAsync(hc, "GET", "/warm", nil, nil)
	peer := acceptPeer(t, ln)
	peer.noPingAck.Store(true)
	peer.writeHeaders(peer.nextHeaders().streamID, true, ":status", "204")
	if err := waitResultOf(t, warm); err != nil {
		t.Fatal(err)
	}
	peer.sync()
	return peer
}

func (p *clientPeer) checkResetWithoutProbe(id uint32) {
	p.t.Helper()
	frames := p.sync()
	if countResets(frames, id) != 1 {
		p.t.Fatalf("wanted one reset of stream %d", id)
	}
	for _, frame := range frames {
		if frame.typ == xhttp2.FramePing && !frame.ack {
			p.t.Fatalf("unexpected probe after stream %d", id)
		}
	}
}

func (p *clientPeer) readProbe(id uint32) [8]byte {
	p.t.Helper()
	frames := p.until(func(f peerFrame) bool { return f.typ == xhttp2.FramePing && !f.ack })
	for _, f := range frames {
		if f.typ == xhttp2.FrameHeaders {
			p.t.Fatal("new request on a connection awaiting a probe")
		}
	}
	if countResets(frames, id) != 1 {
		p.t.Fatal("probe wasn't preceded by the stream's reset")
	}
	return [8]byte(frames[len(frames)-1].data)
}

func (p *clientPeer) ackProbe(ping [8]byte) {
	p.write(func(f *xhttp2.Framer) error { return f.WritePing(true, ping) })
}

// Even with one slot and no MaxConnWaitTimeout, a retry must wait for
// the probe to succeed or retire the connection before it can proceed.
func TestClientReadTimeoutRedialsSilentPeer(t *testing.T) {
	ln := listenPeer(t)
	hc, _ := newPeerClient(t, ln, &ClientConfig{PingTimeout: 100 * time.Millisecond})
	hc.MaxConns = 1
	hc.MaxIdemponentCallAttempts = 2
	hc.ReadTimeout = 200 * time.Millisecond
	var dials atomic.Int32
	hc.Dial = func(addr string) (net.Conn, error) {
		dials.Add(1)
		return net.Dial("tcp", addr)
	}
	peer := warmProbePeer(t, ln, hc)
	done := doAsync(hc, "GET", "/", nil, nil)
	id := peer.nextHeaders().streamID
	peer.readProbe(id)
	next := acceptPeer(t, ln)
	next.writeHeaders(next.nextHeaders().streamID, true, ":status", "200")
	if err := waitResultOf(t, done); err != nil || dials.Load() != 2 || hc.ConnsCount() != 1 {
		t.Fatalf("retry: %v with %d dials and %d slots", err, dials.Load(), hc.ConnsCount())
	}
}

// Two timeouts share one probe. Other streams can complete, but neither
// their traffic nor another PING's ACK reopens the connection.
func TestClientReadTimeoutRequiresMatchingAck(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{PingTimeout: 3 * time.Second})
	hc.MaxConns = 1
	hc.ReadTimeout = 10 * time.Second
	hc.StreamResponseBody = true
	hc.MaxIdemponentCallAttempts = 1
	peer := warmProbePeer(t, ln, hc)
	held := doAsync(hc, "GET", "/held", nil, nil)
	heldID := peer.nextHeaders().streamID
	c := poolConns(tr, hc)[0]
	start := func() (<-chan error, uint32) {
		ch := doAsync(hc, "POST", "/", nil, nil)
		return ch, peer.nextHeaders().streamID
	}
	expire := func(done <-chan error, id uint32) {
		firePerStreamReadTimer(t, c, id)
		if err := waitResultOf(t, done); err != fasthttp.ErrTimeout {
			t.Fatalf("stream %d: %v, want timeout", id, err)
		}
	}
	first, id := start()
	second, other := start()
	expire(first, id)
	ping := peer.readProbe(id)
	c.mu.Lock()
	old := c.probing
	c.mu.Unlock()
	expire(second, other)
	peer.writeHeaders(heldID, true, ":status", "204")
	if err := waitResultOf(t, held); err != nil {
		t.Fatalf("sibling failed: %v", err)
	}
	peer.ackProbe(healthCheckPing)
	check := func() {
		t.Helper()
		for _, f := range peer.sync() {
			if f.typ == xhttp2.FramePing || f.typ == xhttp2.FrameHeaders {
				t.Fatalf("unexpected frame during probe: %v", f.typ)
			}
		}
		if hc.IdleConnsCount() != 0 {
			t.Fatal("probing connection counted as idle")
		}
	}
	check()
	next := doAsync(hc, "POST", "/waiting", nil, nil)
	waitUntil(t, "a request waiting for the probe", func() bool { return c.pool.waiters.Load() == 1 })
	check()
	peer.ackProbe(ping)
	peer.writeHeaders(peer.nextHeaders().streamID, true, ":status", "204")
	if err := waitResultOf(t, next); err != nil {
		t.Fatal(err)
	}
	next, nextID := start()
	expire(next, nextID)
	newPing := peer.readProbe(nextID)
	if newPing == ping {
		t.Fatal("reused probe payload")
	}
	peer.ackProbe(ping)
	c.failIfProbing(errPingTimeout, old)
	check()
	peer.ackProbe(newPing)
	peer.sync()
	if hc.IdleConnsCount() != 1 {
		t.Fatal("matching ACK didn't restore the connection")
	}
}

// The probe bounds the wait for the write slot too. An existing request
// fails with the connection, while the timeout retains its own cause.
func TestClientReadTimeoutProbeBlockedWriter(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{WriteByteTimeout: 100 * time.Millisecond, PingTimeout: 10 * time.Second})
	hc.ReadTimeout = 10 * time.Second
	hc.StreamResponseBody = true
	hc.MaxIdemponentCallAttempts = 1
	peer := warmProbePeer(t, ln, hc)
	sibling := doAsync(hc, "POST", "/held", nil, nil)
	peer.nextHeaders()
	done := doAsync(hc, "POST", "/slow", nil, nil)
	id := peer.nextHeaders().streamID
	c := poolConns(tr, hc)[0]
	if err := c.acquireWrite(time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	defer c.releaseWrite()
	firePerStreamReadTimer(t, c, id)
	if err := waitResultOf(t, done); err != fasthttp.ErrTimeout {
		t.Fatalf("timeout: %v", err)
	}
	if err := waitResultOf(t, sibling); !errors.Is(err, errPingTimeout) {
		t.Fatalf("sibling: %v, want PING timeout", err)
	}
	waitUntil(t, "the blocked connection's slot to be returned", func() bool { return hc.ConnsCount() == 0 })
}

// gRPC limits PINGs between response frames. Once the peer answers a
// probe, further timeouts only reset their streams until HEADERS or DATA.
func TestClientReadTimeoutLimitsProbes(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{PingTimeout: 3 * time.Second})
	hc.MaxConns = 1
	hc.ReadTimeout = 10 * time.Second
	hc.StreamResponseBody = true
	peer := warmProbePeer(t, ln, hc)
	c := poolConns(tr, hc)[0]
	expire := func() uint32 {
		t.Helper()
		done := doAsync(hc, "POST", "/", nil, nil)
		id := peer.nextHeaders().streamID
		firePerStreamReadTimer(t, c, id)
		if err := waitResultOf(t, done); err != fasthttp.ErrTimeout {
			t.Fatalf("timeout: %v", err)
		}
		return id
	}
	peer.ackProbe(peer.readProbe(expire()))
	peer.sync()
	var id uint32
	for range 2 {
		id = expire()
		peer.checkResetWithoutProbe(id)
		if !c.isIdle() {
			t.Fatal("suppressed probe took the connection out of service")
		}
	}

	// DATA in flight on a reset stream counts too.
	peer.writeData(id, true, []byte("late"))
	peer.sync()
	peer.ackProbe(peer.readProbe(expire()))
	peer.sync()
}

// Any incoming frame after the timed-out request went out is a sign of
// life. HEADERS and DATA can belong to a different stream.
func TestClientReadTimeoutAfterTraffic(t *testing.T) {
	for _, traffic := range []string{"headers", "data", "ping", "streaming response"} {
		t.Run(traffic, func(t *testing.T) {
			ln := listenPeer(t)
			hc, tr := newPeerClient(t, ln, &ClientConfig{})
			hc.ReadTimeout = 10 * time.Second
			hc.MaxConns = 1
			peer := warmProbePeer(t, ln, hc)
			c := poolConns(tr, hc)[0]
			var other <-chan error
			var otherID uint32
			if traffic == "headers" || traffic == "data" {
				other = doAsync(hc, "GET", "/other", nil, nil)
				otherID = peer.nextHeaders().streamID
				if traffic == "data" {
					peer.writeHeaders(otherID, false, ":status", "200")
					peer.sync()
				}
			}
			resp := &fasthttp.Response{StreamBody: true}
			defer resp.Reset()
			done := doAsync(hc, "POST", "/slow", nil, resp)
			id := peer.nextHeaders().streamID
			switch traffic {
			case "headers":
				peer.writeHeaders(otherID, true, ":status", "204")
			case "data":
				peer.writeData(otherID, true, []byte("ok"))
			case "ping":
				peer.sync()
			case "streaming response":
				peer.writeHeaders(id, false, ":status", "200")
				if err := waitResultOf(t, done); err != nil {
					t.Fatal(err)
				}
			}
			if other != nil {
				if err := waitResultOf(t, other); err != nil {
					t.Fatal(err)
				}
			}
			firePerStreamReadTimer(t, c, id)
			var err error
			if traffic == "streaming response" {
				_, err = resp.BodyStream().Read(make([]byte, 1))
			} else {
				err = waitResultOf(t, done)
			}
			if !errors.Is(err, fasthttp.ErrTimeout) {
				t.Fatalf("timeout: %v", err)
			}
			peer.checkResetWithoutProbe(id)
			if !c.isIdle() {
				t.Fatal("live connection no longer idle")
			}
			next := doAsync(hc, "GET", "/next", nil, nil)
			peer.writeHeaders(peer.nextHeaders().streamID, true, ":status", "204")
			if err := waitResultOf(t, next); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A caller deadline doesn't make the request retryable. It can still
// uncover a silent connection when the HostClient has no ReadTimeout.
func TestClientCallerDeadlineProbesSilentPeer(t *testing.T) {
	for _, mode := range []string{"DoTimeout", "DoDeadline", "earlier than ReadTimeout"} {
		t.Run(mode, func(t *testing.T) {
			ln := listenPeer(t)
			hc, tr := newPeerClient(t, ln, &ClientConfig{PingTimeout: 150 * time.Millisecond})
			hc.MaxConns = 1
			if mode == "earlier than ReadTimeout" {
				hc.ReadTimeout = 10 * time.Second
			}
			peer := warmProbePeer(t, ln, hc)
			c := poolConns(tr, hc)[0]
			var req fasthttp.Request
			req.SetRequestURI("http://" + hc.Addr + "/slow")
			done := make(chan error, 1)
			go func() {
				switch mode {
				case "DoTimeout":
					done <- hc.DoTimeout(&req, nil, 200*time.Millisecond)
				case "DoDeadline":
					done <- hc.DoDeadline(&req, &fasthttp.Response{StreamBody: true}, time.Now().Add(5*time.Second))
				default:
					done <- hc.DoTimeout(&req, &fasthttp.Response{StreamBody: true}, 5*time.Second)
				}
			}()
			id := peer.nextHeaders().streamID
			switch mode {
			case "DoDeadline":
				c.mu.Lock()
				c.streams[id].timer.Reset(0)
				c.mu.Unlock()
			case "earlier than ReadTimeout":
				firePerStreamReadTimer(t, c, id)
			}
			if err := waitResultOf(t, done); err != fasthttp.ErrTimeout {
				t.Fatalf("caller deadline: %v", err)
			}
			if _, ok := c.reservable(time.Now()); ok {
				t.Fatal("silent connection still available after the caller's deadline")
			}
			peer.readProbe(id)
			waitUntil(t, "the unanswered probe to retire the connection", func() bool {
				return hc.ConnsCount() == 0
			})
		})
	}
}

// A request deadline can expire after HEADERS while an upload waits
// for credit. A write timeout or an error from the reader is local.
func TestClientProbeDuringUpload(t *testing.T) {
	for _, mode := range []string{"request deadline", "write timeout", "reader timeout"} {
		t.Run(mode, func(t *testing.T) {
			ln := listenPeer(t)
			hc, _ := newPeerClient(t, ln, &ClientConfig{})
			if mode == "write timeout" {
				hc.WriteTimeout = 200 * time.Millisecond
			}
			peer := warmProbePeer(t, ln, hc)
			peer.write(func(f *xhttp2.Framer) error {
				return f.WriteSettings(xhttp2.Setting{ID: xhttp2.SettingInitialWindowSize, Val: 0})
			})
			peer.sync()

			var req fasthttp.Request
			req.SetRequestURI("http://" + hc.Addr + "/upload")
			req.Header.SetMethod("POST")
			if mode == "reader timeout" {
				req.SetBodyStream(iotest.ErrReader(fasthttp.ErrTimeout), 1)
			} else {
				req.SetBodyString("x")
			}
			if mode == "request deadline" {
				req.SetTimeout(200 * time.Millisecond)
			}
			done := make(chan error, 1)
			go func() { done <- hc.Do(&req, nil) }()
			id := peer.nextHeaders().streamID
			if err := waitResultOf(t, done); err != fasthttp.ErrTimeout {
				t.Fatalf("upload: %v", err)
			}
			if mode == "request deadline" {
				peer.ackProbe(peer.readProbe(id))
			} else {
				peer.checkResetWithoutProbe(id)
			}
		})
	}
}

// With a free slot a new request needn't wait for the probe.
func TestClientReadTimeoutUsesFreeSlot(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{PingTimeout: 3 * time.Second})
	hc.ReadTimeout = 10 * time.Second
	hc.MaxConns = 2
	hc.StreamResponseBody = true
	peer := warmProbePeer(t, ln, hc)
	first := doAsync(hc, "POST", "/", nil, nil)
	id := peer.nextHeaders().streamID
	firePerStreamReadTimer(t, poolConns(tr, hc)[0], id)
	if err := waitResultOf(t, first); err != fasthttp.ErrTimeout {
		t.Fatalf("timeout: %v", err)
	}
	ping := peer.readProbe(id)
	done := doAsync(hc, "POST", "/", nil, nil)
	next := acceptPeer(t, ln)
	next.writeHeaders(next.nextHeaders().streamID, true, ":status", "204")
	if err := waitResultOf(t, done); err != nil {
		t.Fatal(err)
	}
	peer.ackProbe(ping)
	peer.sync()
	if hc.IdleConnsCount() != 2 {
		t.Fatal("expected two idle connections")
	}
}

func TestClientReadTimeoutProbeDuration(t *testing.T) {
	for _, tc := range []struct{ read, ping, want time.Duration }{
		{0, 0, time.Second},
		{100 * time.Millisecond, 0, time.Second},
		{3 * time.Second, 0, 3 * time.Second},
		{time.Minute, 0, 15 * time.Second},
		{time.Minute, 50 * time.Millisecond, 50 * time.Millisecond},
	} {
		cfg, err := normalizeClientConfig(&fasthttp.HostClient{ReadTimeout: tc.read}, &ClientConfig{PingTimeout: tc.ping})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.probeTimeout != tc.want || cfg.readIdleTimeout != 0 {
			t.Errorf("read %v, ping %v: probe %v, idle %v, want %v and 0", tc.read, tc.ping,
				cfg.probeTimeout, cfg.readIdleTimeout, tc.want)
		}
	}
}

type probeFlushGate struct {
	flushWriter

	release <-chan struct{}
}

func (w *probeFlushGate) Flush() error {
	if err := w.flushWriter.Flush(); err != nil {
		return err
	}
	<-w.release
	return nil
}

// Waiting for the write slot doesn't consume the peer's ACK interval.
// Conversely, the ACK can arrive before the sender returns from Flush.
func TestClientReadTimeoutProbeWriteTiming(t *testing.T) {
	const interval = 100 * time.Millisecond
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{PingTimeout: interval, WriteByteTimeout: 3 * time.Second})
	hc.StreamResponseBody = true
	hc.ReadTimeout = 10 * time.Second
	peer := warmProbePeer(t, ln, hc)
	done := doAsync(hc, "POST", "/", nil, nil)
	id := peer.nextHeaders().streamID
	c := poolConns(tr, hc)[0]
	c.writeSem <- struct{}{}
	release := sync.OnceFunc(c.releaseWrite)
	defer release()
	gate := make(chan struct{})
	defer close(gate)
	c.bufferedWriter = &probeFlushGate{flushWriter: c.bufferedWriter, release: gate}
	firePerStreamReadTimer(t, c, id)
	if err := waitResultOf(t, done); err != fasthttp.ErrTimeout {
		t.Fatal(err)
	}
	select {
	case <-c.done:
		t.Fatal("ACK timeout ran before the sender got the write slot")
	case <-time.After(2 * interval):
	}
	release()
	peer.ackProbe(peer.readProbe(id))
	waitUntil(t, "probe ACK while Flush is blocked", c.isIdle)
	select {
	case <-c.done:
		t.Fatal("ACK before Flush returned was lost")
	case <-time.After(2 * interval):
	}
}

func TestClientReadTimeoutProbeRetirement(t *testing.T) {
	for _, reason := range []string{"GOAWAY", "CloseIdleConnections", "idle timer"} {
		t.Run(reason, func(t *testing.T) {
			ln := listenPeer(t)
			hc, tr := newPeerClient(t, ln, &ClientConfig{PingTimeout: 10 * time.Second})
			hc.StreamResponseBody = true
			hc.ReadTimeout = 10 * time.Second
			peer := warmProbePeer(t, ln, hc)
			done := doAsync(hc, "POST", "/", nil, nil)
			id := peer.nextHeaders().streamID
			c := poolConns(tr, hc)[0]
			firePerStreamReadTimer(t, c, id)
			if err := waitResultOf(t, done); err != fasthttp.ErrTimeout {
				t.Fatal(err)
			}
			ping := peer.readProbe(id)
			c.mu.Lock()
			probe := c.probing
			c.mu.Unlock()
			switch reason {
			case "GOAWAY":
				peer.write(func(f *xhttp2.Framer) error { return f.WriteGoAway(id, xhttp2.ErrCodeNo, nil) })
			case "CloseIdleConnections":
				hc.CloseIdleConnections()
			case "idle timer":
				c.closeIfIdle()
			}
			waitUntil(t, "retirement during the probe", func() bool { return hc.ConnsCount() == 0 })
			c.ackProbe(ping)
			c.failIfProbing(errPingTimeout, probe)
			c.mu.Lock()
			defer c.mu.Unlock()
			if !c.closed || c.probing != nil || probe.timer.Stop() {
				t.Fatal("retirement left a live probe")
			}
		})
	}
}
