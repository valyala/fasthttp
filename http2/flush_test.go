package http2

import (
	"bufio"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// busyConn keeps a connection the way steady traffic does: requests keep
// arriving whose handlers are still running, so the flush always has a
// handler to wait for.
type busyConn struct {
	t    *testing.T
	peer *rawPeer
	// started receives once for every handler that stays running.
	started <-chan struct{}
	// held counts the requests whose handlers are running.
	held   atomic.Int32
	nextID uint32
}

func newBusyConn(t *testing.T, addr string, started <-chan struct{}) *busyConn {
	t.Helper()
	return &busyConn{t: t, peer: dialRawPeer(t, addr), started: started, nextID: 1}
}

// request sends a GET for path on the next stream and returns the stream's ID.
func (b *busyConn) request(path string) uint32 {
	b.t.Helper()
	streamID := b.nextID
	b.nextID += 2
	b.peer.request(streamID, path, true)
	return streamID
}

// hold sends a request whose handler stays running and waits for the handler
// to start: the owner has taken the request into its batch by then.
func (b *busyConn) hold() {
	b.t.Helper()
	b.request("/held")
	select {
	case <-b.started:
	case <-time.After(5 * time.Second):
		b.t.Fatal("the handler didn't start")
	}
	b.held.Add(1)
}

// arrival reads the connection's frames and reports how many handlers were
// held when match first accepted one, or -1 if the connection ended first.
// Nothing else may read the connection from then on.
func (b *busyConn) arrival(match func(xhttp2.Frame) bool) <-chan int32 {
	result := make(chan int32, 1)
	_ = b.peer.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	go func() {
		for {
			frame, err := b.peer.framer.ReadFrame()
			if err != nil {
				result <- -1
				return
			}
			if match(frame) {
				result <- b.held.Load()
				return
			}
		}
	}()
	return result
}

// holdUntil holds one more handler after another, pause apart, until arrived
// reports, and returns how many were held by then. It gives up after more
// requests than a batch takes.
func (b *busyConn) holdUntil(arrived <-chan int32, pause time.Duration) int32 {
	b.t.Helper()
	for range 2 * maxCoalescedEvents {
		select {
		case held := <-arrived:
			return b.checkArrival(held)
		default:
		}
		b.hold()
		time.Sleep(pause)
	}
	select {
	case held := <-arrived:
		return b.checkArrival(held)
	case <-time.After(5 * time.Second):
		b.t.Fatal("nothing arrived")
		return 0
	}
}

func (b *busyConn) checkArrival(held int32) int32 {
	b.t.Helper()
	if held < 0 {
		b.t.Fatal("the connection ended")
	}
	return held
}

// heldBackLimit is how many requests a batch may take in while output waits
// in it: half of what the batch's cap would let through.
const heldBackLimit = maxCoalescedEvents / 2

// testFlushWait is the flush's wait in these tests, long next to the time
// heldBackLimit requests take to arrive: a response that waits for it where
// it mustn't is told from one that doesn't.
const testFlushWait = 20 * time.Millisecond

// newFlushTestServer starts a server whose flushes wait for testFlushWait.
func newFlushTestServer(t *testing.T, server *fasthttp.Server) *testServer {
	t.Helper()
	testServer, _ := newTunedTestServer(t, server, ServerConfig{}, func(h *ownedServerHandler) {
		h.config.flushWait = testFlushWait
	})
	return testServer
}

func isResponseHeaders(streamID uint32) func(xhttp2.Frame) bool {
	return func(frame xhttp2.Frame) bool {
		headers, ok := frame.(*xhttp2.MetaHeadersFrame)
		return ok && headers.StreamID == streamID
	}
}

// A handler that outlasted the flush's wait is answered when it returns. The
// handlers of requests that arrived since are still running, and more keep
// arriving: the response must not wait for them.
func TestSlowHandlerResponseDoesNotWaitForNewerHandlers(t *testing.T) {
	started := make(chan struct{}, 4*maxCoalescedEvents)
	hold := make(chan struct{})
	release := make(chan struct{})
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		started <- struct{}{}
		if string(ctx.Path()) == "/slow" {
			<-release
			return
		}
		<-hold
	}}
	testServer := newFlushTestServer(t, server)
	defer close(hold)
	busy := newBusyConn(t, testServer.listener.Addr().String(), started)

	slow := busy.request("/slow")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler didn't start")
	}
	// The flush gives up on the handler.
	time.Sleep(10 * testFlushWait)

	arrived := busy.arrival(isResponseHeaders(slow))
	// A batch is under way that waits for a handler of its own.
	busy.hold()
	close(release)
	if held := busy.holdUntil(arrived, 0); held >= heldBackLimit {
		t.Fatalf("the response was held back while %d requests arrived", held)
	}
}

// A finished response waits for the handlers started in its batch no longer
// than its timeout. Requests that keep arriving meanwhile don't
// extend the wait.
func TestFlushWaitIsNotExtendedByTraffic(t *testing.T) {
	started := make(chan struct{}, 4*maxCoalescedEvents)
	hold := make(chan struct{})
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/fast" {
			return
		}
		started <- struct{}{}
		<-hold
	}}
	testServer := newFlushTestServer(t, server)
	defer close(hold)
	busy := newBusyConn(t, testServer.listener.Addr().String(), started)

	// The batch waits for this handler, and the next request's response
	// with it.
	busy.hold()
	arrived := busy.arrival(isResponseHeaders(busy.nextID))
	busy.request("/fast")
	// A fifth of the wait apart, the requests leave no silence in which it
	// could end, and fewer than heldBackLimit of them fit in it.
	if held := busy.holdUntil(arrived, testFlushWait/5); held >= heldBackLimit {
		t.Fatalf("the response was held back while %d requests arrived", held)
	}
}

// A batch of handlers ends when all of them are back, as it does when the
// flush gives up on the rest. What a stream of that batch goes on to produce,
// a chunk of its body, belongs to no later batch and doesn't wait for one.
func TestStreamedOutputAfterItsBatchFlushesSoon(t *testing.T) {
	hold := make(chan struct{})
	defer close(hold)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyStreamWriter(func(*bufio.Writer) { <-hold })
	}}
	testServer, conns := newOwnedTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, testServer.listener.Addr().String())
	owner := <-conns
	peer.request(1, "/stream", true)
	// The response's header block: the stream's handler is back, and no
	// other was started with it.
	_ = peer.readHeaders(1, isResponseHeaders(1))

	found, pending, flushSoon := false, 0, false
	inspectOwner(t, owner, func(c *serverConn) {
		stream := c.streams[1]
		if stream == nil {
			return
		}
		found, pending = true, c.pendingHandlers
		// What a chunk of the stream does to the next flush.
		saved := c.flushSoon
		c.flushSoon = false
		c.streamedOutput(stream)
		flushSoon, c.flushSoon = c.flushSoon, saved
	})
	if !found || pending != 0 {
		t.Fatalf("stream found = %v with %d handlers pending, want the stream alone and idle", found, pending)
	}
	if !flushSoon {
		t.Fatal("a chunk of a stream whose batch is over would wait for the handlers started next")
	}
}

// A chunk of a streamed response goes out when its writer flushes it. The
// flush doesn't wait for handlers that started after the stream's own batch
// ended.
func TestStreamedChunkDoesNotWaitForNewerHandlers(t *testing.T) {
	started := make(chan struct{}, 4*maxCoalescedEvents)
	hold := make(chan struct{})
	chunk := make(chan struct{})
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/stream" {
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				<-chunk
				_, _ = w.WriteString("chunk")
				_ = w.Flush()
				<-hold
			})
			return
		}
		started <- struct{}{}
		<-hold
	}}
	testServer := newFlushTestServer(t, server)
	defer close(hold)
	busy := newBusyConn(t, testServer.listener.Addr().String(), started)

	stream := busy.request("/stream")
	busy.peer.readHeaders(stream, isResponseHeaders(stream))
	// The stream's batch is over, and so is a later one, on a handler the
	// flush gave up on.
	busy.hold()
	time.Sleep(10 * testFlushWait)

	arrived := busy.arrival(func(frame xhttp2.Frame) bool {
		data, ok := frame.(*xhttp2.DataFrame)
		return ok && data.StreamID == stream
	})
	busy.hold()
	close(chunk)
	if held := busy.holdUntil(arrived, 0); held >= heldBackLimit {
		t.Fatalf("the chunk was held back while %d requests arrived", held)
	}
}
