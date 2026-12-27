package http2

import (
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// With one stream per connection, the second waiting request needs its
// own connection. Each dial must own a slot before it enters the dialer.
// A change in MaxConns can admit another dial, but can't revoke a slot.
func TestClientParallelDialsOwnSlots(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{MaxConcurrentStreams: 1})
	hc.MaxConns = 2
	hc.MaxConnWaitTimeout = 5 * time.Second
	var dials atomic.Int32
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	hc.Dial = func(addr string) (net.Conn, error) {
		if dials.Add(1) > 1 {
			<-gate
		}
		return net.Dial("tcp", addr)
	}
	held := doAsync(hc, "POST", "/held", nil, nil)
	one := xhttp2.Setting{ID: xhttp2.SettingMaxConcurrentStreams, Val: 1}
	peer := acceptPeer(t, ln, one)
	id := peer.nextHeaders().streamID
	peer.sync()
	pool := clientPoolFor(t, tr, hc)
	var requests [3]<-chan error
	for i := range requests {
		requests[i] = doAsync(hc, "POST", "/", nil, nil)
	}
	waitUntil(t, "one dial and two waiters at MaxConns", func() bool {
		return dials.Load() == 2 && pool.waiters.Load() == 2
	})
	hc.SetMaxConns(4)
	waitUntil(t, "two dials and a waiter after raising MaxConns", func() bool {
		return dials.Load() >= 3 && pool.waiters.Load() <= 1
	})
	// A rescan with a fourth slot still available must respect the dial cap.
	pool.capacityChanged()
	waitUntil(t, "the excess request to queue again", func() bool {
		return pool.waiters.Load() == 1 || dials.Load() > 3
	})
	hc.CloseIdleConnections()
	if n := hc.ConnsCount(); n != 3 || dials.Load() != 3 {
		t.Fatalf("%d slots and %d dials, want 3 of each", n, dials.Load())
	}
	hc.SetMaxConns(2)
	release()
	a, b := acceptPeer(t, ln, one), acceptPeer(t, ln, one)
	ai, bi := a.nextHeaders().streamID, b.nextHeaders().streamID
	peer.writeHeaders(id, true, ":status", "200")
	if err := waitResultOf(t, held); err != nil {
		t.Fatal(err)
	}
	peer.writeHeaders(peer.nextHeaders().streamID, true, ":status", "200")
	a.writeHeaders(ai, true, ":status", "200")
	b.writeHeaders(bi, true, ":status", "200")
	for _, ch := range requests {
		if err := waitResultOf(t, ch); err != nil {
			t.Fatal(err)
		}
	}
	hc.CloseIdleConnections()
	waitUntil(t, "all slots and the pool to be released", func() bool {
		return hc.ConnsCount() == 0 && tr.poolCount() == 0
	})
}

// A dial can carry its initiator and 99 more requests before SETTINGS.
// A low limit on an existing connection doesn't apply to a new one.
func TestClientParallelDialDemand(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{})
	var dials atomic.Int32
	first, second := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(first) })
	releaseSecond := sync.OnceFunc(func() { close(second) })
	defer releaseFirst()
	defer releaseSecond()
	failure := errors.New("parallel dial failed")
	hc.Dial = func(addr string) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
		case 2:
			<-first
		default:
			<-second
			return nil, failure
		}
		return net.Dial("tcp", addr)
	}
	held := doAsync(hc, "GET", "/held", nil, nil)
	peer := acceptPeer(t, ln, xhttp2.Setting{ID: xhttp2.SettingMaxConcurrentStreams, Val: 1})
	id := peer.nextHeaders().streamID
	peer.sync()
	pool := clientPoolFor(t, tr, hc)
	var requests [100]<-chan error
	for i := range requests {
		requests[i] = doAsync(hc, "POST", "/", nil, nil)
	}
	waitUntil(t, "the provisional capacity to fill", func() bool {
		return pool.waiters.Load() == 99 && dials.Load() == 2 || dials.Load() > 2
	})
	if dials.Load() != 2 {
		t.Fatal("started a parallel dial within the provisional stream limit")
	}
	excess := doAsync(hc, "POST", "/excess", nil, nil)
	waitUntil(t, "demand beyond 100 streams to start a parallel dial", func() bool { return dials.Load() == 3 })
	releaseSecond()
	if err := waitResultOf(t, excess); err != failure {
		t.Fatalf("parallel dial returned %v, want %v", err, failure)
	}
	if n := hc.ConnsCount(); n != 2 {
		t.Fatalf("%d slots after failure, want 2", n)
	}
	releaseFirst()
	next := acceptPeer(t, ln)
	for range requests {
		next.writeHeaders(next.nextHeaders().streamID, true, ":status", "200")
	}
	for _, ch := range requests {
		if err := waitResultOf(t, ch); err != nil {
			t.Fatalf("request on the first dial: %v", err)
		}
	}
	peer.writeHeaders(id, true, ":status", "200")
	if err := waitResultOf(t, held); err != nil {
		t.Fatal(err)
	}
	if n := dials.Load(); n != 3 {
		t.Fatalf("got %d dials, want 3", n)
	}
}

// A failed first dial leaves the second one in charge of its own waiters.
// Neither CloseIdleConnections nor the first failure may forget its slot.
func TestClientParallelDialFailures(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{MaxConcurrentStreams: 1})
	hc.MaxConns = 3
	var dials atomic.Int32
	first, second := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(first) })
	releaseSecond := sync.OnceFunc(func() { close(second) })
	defer releaseFirst()
	defer releaseSecond()
	errFirst, errSecond := errors.New("first"), errors.New("second")
	hc.Dial = func(addr string) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
			return net.Dial("tcp", addr)
		case 2:
			<-first
			return nil, errFirst
		default:
			<-second
			return nil, errSecond
		}
	}
	held := doAsync(hc, "GET", "/held", nil, nil)
	peer := acceptPeer(t, ln)
	id := peer.nextHeaders().streamID
	p := clientPoolFor(t, tr, hc)
	a := doAsync(hc, "POST", "/a", nil, nil)
	waitUntil(t, "first expansion", func() bool { return dials.Load() == 2 })
	b := doAsync(hc, "POST", "/b", nil, nil)
	waitUntil(t, "second expansion", func() bool { return dials.Load() == 3 })
	w := doAsync(hc, "POST", "/waiting", nil, nil)
	waitUntil(t, "the remaining request to queue", func() bool { return p.waiters.Load() == 1 })
	hc.SetMaxConns(2)
	releaseFirst()
	if err := waitResultOf(t, a); err != errFirst {
		t.Fatalf("first dial: %v", err)
	}
	p.mu.Lock()
	stillDialing := p.dialing != nil && p.parallel == nil
	p.mu.Unlock()
	if !stillDialing {
		t.Fatal("the pool lost track of the second dial")
	}
	hc.CloseIdleConnections()
	releaseSecond()
	for _, ch := range []<-chan error{b, w} {
		if err := waitResultOf(t, ch); err != errSecond {
			t.Fatalf("second dial: %v", err)
		}
	}
	if dials.Load() != 3 || hc.ConnsCount() != 1 {
		t.Fatalf("got %d dials and %d slots, want 3 and 1", dials.Load(), hc.ConnsCount())
	}
	peer.writeHeaders(id, true, ":status", "200")
	if err := waitResultOf(t, held); err != nil {
		t.Fatal(err)
	}
}

// The dialer has returned its slot to the HostClient, but hasn't yet
// published the error under the pool lock. A waiter must see the error
// before it can use that slot to start a new dial.
func TestClientParallelDialPendingFailure(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{MaxConcurrentStreams: 1})
	hc.MaxConns = 2
	held := doAsync(hc, "GET", "/held", nil, nil)
	peer := acceptPeer(t, ln)
	id := peer.nextHeaders().streamID
	p := clientPoolFor(t, tr, hc)
	p.mu.Lock()
	p.dialing = &dialCall{reserved: true}
	call := p.startDialLocked(nil, false)
	p.dialing = nil
	p.mu.Unlock()
	if call != nil || hc.ConnsCount() != 1 {
		t.Fatal("started a second dial with the unpublished failure's slot")
	}
	peer.writeHeaders(id, true, ":status", "200")
	if err := waitResultOf(t, held); err != nil {
		t.Fatal(err)
	}
}

// A later ALPN result belongs to its own request. Even when one dial
// negotiates HTTP/1, the other can still supply an HTTP/2 connection.
func TestClientParallelDialMixedALPN(t *testing.T) {
	certData, keyData, err := fasthttp.GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(listenPeer(t), &tls.Config{
		Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"},
	})
	h1 := newHTTP1OnlyTLSServer(t)
	var dials atomic.Int32
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	hc := &fasthttp.HostClient{
		Addr: ln.Addr().String(), IsTLS: true, MaxConns: 3,
		TLSConfig: &tls.Config{InsecureSkipVerify: true},
		Dial: func(addr string) (net.Conn, error) {
			switch dials.Add(1) {
			case 2:
				<-gate
			case 3:
				addr = h1
			}
			return net.Dial("tcp", addr)
		},
	}
	if err := ConfigureHostClient(hc, ClientConfig{MaxConcurrentStreams: 1}); err != nil {
		t.Fatal(err)
	}
	defer hc.CloseIdleConnections()
	request := func(want string) <-chan error {
		done := make(chan error, 1)
		go func() {
			var req fasthttp.Request
			var resp fasthttp.Response
			req.SetRequestURI("https://" + hc.Addr + "/")
			err := hc.DoTimeout(&req, &resp, 5*time.Second)
			if err == nil && string(resp.Header.Protocol()) != want {
				t.Errorf("got %s, want %s", resp.Header.Protocol(), want)
			}
			done <- err
		}()
		return done
	}
	held := request("HTTP/2")
	first := acceptPeer(t, ln)
	id := first.nextHeaders().streamID
	second := request("HTTP/2")
	waitUntil(t, "the HTTP/2 expansion dial", func() bool { return dials.Load() == 2 })
	if err := waitResultOf(t, request("HTTP/1.1")); err != nil {
		t.Fatal(err)
	}
	release()
	next := acceptPeer(t, ln)
	next.writeHeaders(next.nextHeaders().streamID, true, ":status", "200")
	if err := waitResultOf(t, second); err != nil {
		t.Fatal(err)
	}
	reuse := request("HTTP/2")
	select {
	case err := <-reuse:
		t.Fatalf("didn't reuse the available HTTP/2 connection: %v", err)
	case f := <-next.frames:
		if f.typ != xhttp2.FrameHeaders {
			t.Fatalf("got %v, want HEADERS", f.typ)
		}
		next.writeHeaders(f.streamID, true, ":status", "200")
	case <-time.After(5 * time.Second):
		t.Fatal("no request on the available HTTP/2 connection")
	}
	first.writeHeaders(id, true, ":status", "200")
	for _, done := range []<-chan error{held, reuse} {
		if err := waitResultOf(t, done); err != nil {
			t.Fatal(err)
		}
	}
	hc.CloseIdleConnections()
	if dials.Load() != 3 || hc.ConnsCount() != 0 {
		t.Fatalf("got %d dials and %d slots, want 3 and 0", dials.Load(), hc.ConnsCount())
	}
}
