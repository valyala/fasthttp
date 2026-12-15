package http2

import (
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
)

// When a connection ends, each of its streams ends when its own work is
// back. Here stream 1's compressor reads a pipe whose writer is a user value
// of stream 3's request, closed when that request is released: neither the
// pump of stream 1 nor the Close of its body, unsent, holds that release up,
// which they wait for. The second is tried under several orders of the
// stream table.
func TestTeardownReleasesStreamsIndependently(t *testing.T) {
	t.Run("unpumped", func(t *testing.T) {
		for range 8 {
			testRelayTeardown(t, false)
		}
	})
	t.Run("pumped", func(t *testing.T) { testRelayTeardown(t, true) })
}

func testRelayTeardown(t *testing.T, pumped bool) {
	t.Helper()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	ready, returned := make(chan error, 2), make(chan struct{}, 2)
	gate, closed := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(gate) })
	defer finish()
	compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(io.MultiReader(strings.NewReader("prefix"), reader), -1)
	})
	server := &fasthttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			download := string(ctx.Path()) == "/download"
			var err error
			if download {
				compress(ctx)
				// The compressor starts with the first Read.
				var count int
				if count, err = ctx.Response.BodyStream().Read(make([]byte, 1)); err == nil && count != 1 {
					err = io.ErrNoProgress
				}
			} else {
				ctx.SetUserValue("producer", writer)
			}
			ready <- err
			if !download || !pumped {
				<-gate
			}
			returned <- struct{}{}
		},
		ConnState: func(_ net.Conn, state fasthttp.ConnState) {
			if state == fasthttp.StateClosed {
				close(closed)
			}
		},
	}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 2})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, append(requestFields("/download"), [2]string{"accept-encoding", "gzip"})...)
	peer.request(3, "/upload", true)
	for range 2 {
		select {
		case err := <-ready:
			if err != nil {
				t.Fatalf("starting the compressor: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("handlers didn't start")
		}
	}
	if pumped {
		peer.responseFields(1)
	}
	_ = peer.conn.Close()
	select {
	case <-conn.ownerDone:
	case <-time.After(time.Second):
		t.Fatal("event loop didn't stop")
	}
	finish()
	for range 2 {
		select {
		case <-returned:
		case <-time.After(time.Second):
			t.Fatal("handler didn't return")
		}
	}
	select {
	case <-closed:
		return
	case <-time.After(time.Second):
	}
	_ = writer.Close()
	select {
	case <-closed:
		t.Fatal("both handlers returned but teardown needed a manual Close of stream 3's user value to unblock stream 1")
	case <-time.After(time.Second):
		t.Fatal("teardown stuck even after closing the pipe")
	}
}

// A goroutine of a stream's is past the stream once its work is back: the
// connection's end may give the stream to the pool while that goroutine
// still posts its completion, which is made before. The connection's context
// stays live here and nothing takes commands, so that the worker can't
// finish posting before the stream was reset for the pool: reading as much
// as the stream's ID after that would be a data race.
func TestTeardownPoolsStreamWhileWorkerPostsCompletion(t *testing.T) {
	protocol := testProtocolContext(t)
	protocol.Server().Handler = func(*fasthttp.RequestCtx) {}
	conn := newServerConn(protocol, nil, &serverConfig{maxConcurrentStreams: 1})
	conn.commands = make(chan serverCommand)
	conn.handlerGen = 7
	stream := newServerStream(conn, 1)
	stream.request = protocol.AcquireRequestCtx(nil, stream)
	conn.streams[stream.id] = stream
	conn.openStreams++
	conn.startJob(stream, jobHandler)
	conn.failPendingStreams(ErrStreamClosed)
	conn.stopStreamWorkers()
	defer conn.workers.Wait()
	defer conn.cancel(ErrStreamClosed)

	released := make(chan struct{})
	go func() {
		conn.releaseAllStreams()
		close(released)
	}()
	select {
	case <-released:
		if len(conn.streams) != 0 || conn.runningJobs != 0 {
			t.Fatalf("teardown left %d streams and %d jobs", len(conn.streams), conn.runningJobs)
		}
	case <-time.After(time.Second):
		t.Fatal("teardown waited for the worker's command")
	}
	select {
	case command := <-conn.commands:
		if command.kind != serverCommandHandlerDone || command.streamID != 1 || command.generation != 7 {
			t.Fatalf("completion = %d for stream %d, generation %d", command.kind, command.streamID, command.generation)
		}
	case <-time.After(time.Second):
		t.Fatal("worker didn't post its completion")
	}
}

// The Close of a body stream the handler put on its request is the
// application's code too, and may wait for what another stream's end releases:
// here for the completion callback of stream 3's response. When the connection
// ends, stream 1's context is released off the goroutine that ends the
// streams, and stream 3 gets its turn.
func TestTeardownRequestBodyCloseDoesNotHoldOtherStream(t *testing.T) {
	ready := make(chan struct{}, 2)
	first, second := make(chan struct{}), make(chan struct{})
	finishFirst := sync.OnceFunc(func() { close(first) })
	finishSecond := sync.OnceFunc(func() { close(second) })
	defer finishFirst()
	defer finishSecond()
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/first" {
			body := struct {
				io.Reader
				io.Closer
			}{strings.NewReader("replacement"), blockingCloser{entered: entered, gate: gate}}
			ctx.Request.SetBodyStream(body, -1)
			ready <- struct{}{}
			<-first
			return
		}
		ctx.Response.SetCompletionCallback(release)
		ready <- struct{}{}
		<-second
	}}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 2})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, [2]string{":method", "POST"}, [2]string{":scheme", "http"},
		[2]string{":authority", "example.com"}, [2]string{":path", "/first"})
	peer.request(3, "/second", true)
	for range 2 {
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			t.Fatal("handlers did not start")
		}
	}
	_ = peer.conn.Close()
	select {
	case <-conn.ownerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("owner loop did not stop")
	}
	finishFirst()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("replacement request body's Close did not start")
	}
	finishSecond()
	select {
	case <-gate:
	case <-time.After(time.Second):
		t.Fatal("stream 1's request Close prevented stream 3's completion callback from unblocking it")
	}
}
