package http2

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// The first dial must own a slot before the pool lock is dropped.
// Even if the limit grows while it dials, ALPN discovery stays serialized.
func TestClientColdDialReservesSlot(t *testing.T) {
	hc := &fasthttp.HostClient{MaxConns: 1}
	p := &clientPool{hc: hc, config: clientConfig{mode: PreferHTTP2, maxConcurrentStreams: 1}}
	p.mu.Lock()
	first := p.startDialLocked(nil, false)
	slots := hc.ConnsCount()
	hc.SetMaxConns(2)
	second := p.startDialLocked(nil, false)
	p.mu.Unlock()
	if first == nil || slots != 1 {
		t.Fatalf("first dial = %v with %d slots, want a dial with one slot", first, slots)
	}
	if second != nil || hc.ConnsCount() != 1 {
		t.Fatal("started a second dial before ALPN discovery")
	}
	if _, err := clientHooks.DialReserved(hc, time.Now().Add(-time.Second), nil); err != fasthttp.ErrTimeout || hc.ConnsCount() != 0 {
		t.Fatalf("expired cold dial: %v with %d slots, want ErrTimeout and 0 slots", err, hc.ConnsCount())
	}
}

// A failed cold dial belongs to the requests that waited for it. A later
// request makes a fresh attempt, even if the failed pool was unregistered.
func TestClientSharesDialFailure(t *testing.T) {
	for _, failure := range []error{
		errors.New("dial failed"), fasthttp.ErrDialTimeout, fasthttp.ErrTLSHandshakeTimeout, fasthttp.ErrNoFreeConns,
	} {
		t.Run(failure.Error(), func(t *testing.T) {
			var dials atomic.Int32
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			hc := &fasthttp.HostClient{Addr: "test.local:80", Dial: func(string) (net.Conn, error) {
				dials.Add(1)
				<-gate
				return nil, failure
			}}
			tr := &transport{config: ClientConfig{Mode: PriorKnowledge}}
			if err := tr.configureHostClient(hc); err != nil {
				t.Fatal(err)
			}
			defer hc.CloseIdleConnections()
			const count = 6
			var results [count]<-chan error
			for i := range results {
				results[i] = doAsync(hc, "POST", "/", nil, nil)
			}
			waitUntil(t, "the cold dial and all its waiters", func() bool {
				p := tr.loadPool(hc)
				return p != nil && p.waiters.Load() == count-1 && dials.Load() == 1
			})
			hc.CloseIdleConnections()
			release()
			for _, ch := range results {
				if err := waitResultOf(t, ch); err != failure {
					t.Fatalf("got %v, want the original dial error %v", err, failure)
				}
			}
			if n := dials.Load(); n != 1 || hc.ConnsCount() != 0 || tr.poolCount() != 0 {
				t.Fatalf("%d dials, %d slots, %d pools, want 1, 0, 0", n, hc.ConnsCount(), tr.poolCount())
			}
			if err := waitResultOf(t, doAsync(hc, "POST", "/", nil, nil)); err != failure || dials.Load() != 2 {
				t.Fatalf("fresh request: %v, %d dials", err, dials.Load())
			}
		})
	}
}

// A short deadline ends only its own request, whether the request started
// the dial or joined one already in progress.
func TestClientDialWaiterDeadlines(t *testing.T) {
	for _, shortLeader := range []bool{false, true} {
		name := "follower"
		if shortLeader {
			name = "leader"
		}
		t.Run(name, func(t *testing.T) {
			var dials atomic.Int32
			started, gate := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			shared := errors.New("shared failure")
			hc := &fasthttp.HostClient{Addr: "test.local:80", DialTimeout: func(_ string, timeout time.Duration) (net.Conn, error) {
				if dials.Add(1) == 1 {
					close(started)
					if shortLeader {
						time.Sleep(timeout)
						return nil, fasthttp.ErrDialTimeout
					}
				}
				<-gate
				return nil, shared
			}}
			tr := &transport{config: ClientConfig{Mode: PriorKnowledge}}
			if err := tr.configureHostClient(hc); err != nil {
				t.Fatal(err)
			}
			defer hc.CloseIdleConnections()
			request := func(short bool) <-chan error {
				ch := make(chan error, 1)
				go func() {
					var req fasthttp.Request
					req.Header.SetMethod("POST")
					req.SetRequestURI("http://test.local/")
					if short {
						req.SetTimeout(250 * time.Millisecond)
					}
					ch <- hc.Do(&req, nil)
				}()
				return ch
			}
			leader := request(shortLeader)
			<-started
			followers := []<-chan error{request(false), request(false)}
			var short <-chan error
			if shortLeader {
				short = leader
			} else {
				short = request(true)
				followers = append(followers, leader)
			}
			p := clientPoolFor(t, tr, hc)
			waitUntil(t, "the requests to share the dial", func() bool { return int(p.waiters.Load()) == len(followers) })
			want := error(fasthttp.ErrTimeout)
			if shortLeader {
				want = fasthttp.ErrDialTimeout
			}
			if err := waitResultOf(t, short); err != want {
				t.Fatalf("short request: %v, want %v", err, want)
			}
			if shortLeader {
				waitUntil(t, "both surviving requests to share a new dial", func() bool {
					p := tr.loadPool(hc)
					return p != nil && dials.Load() == 2 && p.waiters.Load() == 1
				})
			}
			release()
			for _, ch := range followers {
				if err := waitResultOf(t, ch); err != shared {
					t.Fatalf("other request: %v, want %v", err, shared)
				}
			}
			count := int32(1)
			if shortLeader {
				count++
			}
			if got := dials.Load(); got != count || hc.ConnsCount() != 0 {
				t.Fatalf("got %d dials and %d slots, want %d and 0", got, hc.ConnsCount(), count)
			}
		})
	}
}

// A waiter can take a stream on an existing connection while another
// request dials. It no longer belongs to the dial when the dial fails.
func TestClientDialWaiterTakesFreedStream(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{MaxConcurrentStreams: 1})
	hc.MaxConns = 2
	var n atomic.Int32
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	failure := errors.New("second dial")
	hc.Dial = func(addr string) (net.Conn, error) {
		if n.Add(1) == 1 {
			return net.Dial("tcp", addr)
		}
		<-gate
		return nil, failure
	}
	held := doAsync(hc, "GET", "/held", nil, nil)
	peer := acceptPeer(t, ln, xhttp2.Setting{ID: xhttp2.SettingMaxConcurrentStreams, Val: 1})
	id := peer.nextHeaders().streamID
	dialing := doAsync(hc, "POST", "/dial", nil, nil)
	waitUntil(t, "the second dial", func() bool { return n.Load() == 2 })
	p := clientPoolFor(t, tr, hc)
	next := doAsync(hc, "POST", "/next", nil, nil)
	waiting := doAsync(hc, "POST", "/waiting", nil, nil)
	waitUntil(t, "two waiters", func() bool { return p.waiters.Load() == 2 })
	peer.writeHeaders(id, true, ":status", "200")
	if err := waitResultOf(t, held); err != nil {
		t.Fatal(err)
	}
	h := peer.nextHeaders()
	if h.header(":path") == "/waiting" {
		next, waiting = waiting, next
	}
	release()
	for _, ch := range []<-chan error{dialing, waiting} {
		if err := waitResultOf(t, ch); err != failure {
			t.Fatalf("dial result: %v", err)
		}
	}
	peer.writeHeaders(h.streamID, true, ":status", "200")
	if err := waitResultOf(t, next); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 2 {
		t.Fatalf("%d dials, want 2", n.Load())
	}
}
