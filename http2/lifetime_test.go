package http2

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	stdhttp "net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// These tests are about who may use a RequestCtx, and what it holds, once
// its stream is over: a handler that timed out, a response body nobody
// reads, a connection that ends first.

// countingCloser is a user value the server closes with its request.
type countingCloser struct{ closes *atomic.Int32 }

func (c countingCloser) Close() error {
	c.closes.Add(1)
	return nil
}

// countingBody is a response body stream of a type the server can't close
// while it reads it, with no goroutine of its own.
type countingBody struct {
	io.Reader

	closes *atomic.Int32
}

func (b *countingBody) Close() error {
	b.closes.Add(1)
	return nil
}

// eventually reports whether cond held within timeout.
func eventually(timeout time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// A context whose handler fasthttp.TimeoutHandler gave up on is released as
// the server releases it for an HTTP/1 request, once that handler returns:
// its user values are closed, its multipart files removed and its response
// body stream closed.
func TestTimedOutHandlerContextIsReleased(t *testing.T) {
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	file, err := writer.CreateFormFile("f", "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	// More than a streamed form keeps in memory.
	if _, err := file.Write(bytes.Repeat([]byte("a"), 64<<10)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	for _, protocol := range []string{"HTTP/1", "HTTP/2"} {
		t.Run(protocol, func(t *testing.T) {
			var valueCloses, bodyCloses atomic.Int32
			release := make(chan struct{})
			forms := make(chan *multipart.Form, 1)
			returned := make(chan struct{})
			inner := func(ctx *fasthttp.RequestCtx) {
				defer close(returned)
				ctx.SetUserValue("closer", countingCloser{closes: &valueCloses})
				parsed, _ := ctx.MultipartForm()
				forms <- parsed
				ctx.SetBodyStream(&countingBody{Reader: strings.NewReader("late"), closes: &bodyCloses}, -1)
				<-release
			}
			server := &fasthttp.Server{
				// A streamed form of this size goes to temporary files.
				StreamRequestBody:            true,
				DisablePreParseMultipartForm: true,
				Handler:                      fasthttp.TimeoutHandler(inner, 100*time.Millisecond, "timeout"),
			}
			testServer := newTestServer(t, server, ServerConfig{})
			client := testServer.client
			if protocol == "HTTP/1" {
				client = http1Client(t)
			}
			response := postMultipart(t, client, testServer.URL("/"), writer.FormDataContentType(), form.Bytes())
			if response.status != fasthttp.StatusRequestTimeout || response.body != "timeout" {
				close(release)
				t.Fatalf("response = (%d, %q), want the TimeoutHandler's", response.status, response.body)
			}
			parsed := <-forms
			if parsed == nil || len(parsed.File["f"]) != 1 {
				close(release)
				t.Fatal("the handler parsed no form")
			}
			t.Cleanup(func() { _ = parsed.RemoveAll() })
			onDisk := func() bool {
				opened, err := parsed.File["f"][0].Open()
				if err != nil {
					return !errors.Is(err, os.ErrNotExist)
				}
				_ = opened.Close()
				return true
			}
			// The handler still runs with what its context holds.
			if closes := valueCloses.Load() + bodyCloses.Load(); closes != 0 || !onDisk() {
				close(release)
				t.Fatalf("under the running handler: %d closes, file on disk = %v", closes, onDisk())
			}
			close(release)
			<-returned
			released := func() bool { return valueCloses.Load() == 1 && bodyCloses.Load() == 1 && !onDisk() }
			if !eventually(2*time.Second, released) {
				t.Fatalf("after the handler returned: user value closed %d times, body stream %d times, want once each; "+
					"file on disk = %v, want it removed", valueCloses.Load(), bodyCloses.Load(), onDisk())
			}
		})
	}
}

// A connection can end with a stream whose handler timed out and still runs
// with the context it was given: the event loop went before it heard of the
// handler's wrapper, so no replacement took the context's place. Ending the
// stream leaves that context's response to the handler.
func TestTeardownLeavesTimedOutHandlersResponse(t *testing.T) {
	for _, closeConn := range []bool{false, true} {
		t.Run(fmt.Sprintf("connection-closed=%v", closeConn), func(t *testing.T) {
			var bodyCloses atomic.Int32
			started, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			handler := func(ctx *fasthttp.RequestCtx) {
				defer close(returned)
				ctx.SetBodyStream(&countingBody{Reader: strings.NewReader(""), closes: &bodyCloses}, -1)
				close(started)
				// It goes on setting its response, as a handler may.
				for {
					select {
					case <-release:
						return
					default:
						ctx.Response.SetStatusCode(fasthttp.StatusAccepted)
					}
				}
			}
			closed := make(chan struct{})
			server := &fasthttp.Server{
				Handler: fasthttp.TimeoutHandler(handler, 300*time.Millisecond, "timeout"),
				ConnState: func(_ net.Conn, state fasthttp.ConnState) {
					if state == fasthttp.StateClosed {
						close(closed)
					}
				},
			}
			testServer := newTestServer(t, server, ServerConfig{})
			peer := dialRawPeer(t, testServer.listener.Addr().String())
			peer.request(1, "/", true)
			<-started
			if closeConn {
				// Long before the wrapper times out.
				_ = peer.conn.Close()
				select {
				case <-closed:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatal("the server didn't finish the connection")
				}
			} else {
				if _, kind := peer.waitForAny(5*time.Second, "headers"); kind != "headers" {
					close(release)
					t.Fatalf("no timeout response: %s", kind)
				}
				// A PING round trip: the event loop is past the handler's end.
				if err := peer.framer.WritePing(false, [8]byte{2, 1}); err != nil {
					close(release)
					t.Fatalf("WritePing() error: %v", err)
				}
				_ = peer.readHeaders(1, isPingAck)
			}
			closedUnderHandler := bodyCloses.Load()
			close(release)
			<-returned
			if closedUnderHandler != 0 {
				t.Fatal("the body stream of a handler that still ran was closed")
			}
			// And released once that handler is done with it.
			if !eventually(2*time.Second, func() bool { return bodyCloses.Load() == 1 }) {
				t.Fatalf("the body stream was closed %d times after the handler returned, want once", bodyCloses.Load())
			}
		})
	}
}

// endlessBody yields data until it is closed.
type endlessBody struct {
	closed atomic.Bool
	closes *atomic.Int32
}

func (b *endlessBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func (b *endlessBody) Close() error {
	b.closed.Store(true)
	b.closes.Add(1)
	return nil
}

// A response body stream the server doesn't send, a HEAD request's, or stops
// sending, a download the client gave up, leaves a context nothing uses any
// longer. It is reset like any other, which closes its user values, as the
// HTTP/1 server resets it.
func TestUnsentBodyStreamLeavesContextToReset(t *testing.T) {
	for _, protocol := range []string{"HTTP/1", "HTTP/2"} {
		t.Run(protocol+"/HEAD", func(t *testing.T) {
			var valueCloses, bodyCloses atomic.Int32
			server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("closer", countingCloser{closes: &valueCloses})
				ctx.SetBodyStream(&countingBody{Reader: strings.NewReader("hello"), closes: &bodyCloses}, 5)
			}}
			testServer := newTestServer(t, server, ServerConfig{})
			client := testServer.client
			if protocol == "HTTP/1" {
				client = http1Client(t)
			}
			const requests = 3
			for range requests {
				if response := doProtocolRequest(t, client, stdhttp.MethodHead, testServer.URL("/"), nil); response.status != fasthttp.StatusOK {
					t.Fatalf("HEAD status = %d", response.status)
				}
			}
			if !eventually(2*time.Second, func() bool { return valueCloses.Load() == requests && bodyCloses.Load() == requests }) {
				t.Fatalf("after %d responses: user values closed %d times, body streams %d times",
					requests, valueCloses.Load(), bodyCloses.Load())
			}
		})
		t.Run(protocol+"/canceled download", func(t *testing.T) {
			var valueCloses, bodyCloses atomic.Int32
			server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("closer", countingCloser{closes: &valueCloses})
				ctx.SetBodyStream(&endlessBody{closes: &bodyCloses}, -1)
			}}
			testServer := newTestServer(t, server, ServerConfig{})
			client := testServer.client
			if protocol == "HTTP/1" {
				client = http1Client(t)
			}
			response, err := client.Get(testServer.URL("/"))
			if err != nil {
				t.Fatalf("Get() error: %v", err)
			}
			if _, err := io.ReadFull(response.Body, make([]byte, 1024)); err != nil {
				t.Fatalf("reading the start of the body: %v", err)
			}
			// HTTP/1 closes the connection, HTTP/2 resets the stream.
			_ = response.Body.Close()
			if !eventually(3*time.Second, func() bool { return valueCloses.Load() == 1 && bodyCloses.Load() == 1 }) {
				t.Fatalf("after the download was canceled: user value closed %d times, body stream %d times, want once each",
					valueCloses.Load(), bodyCloses.Load())
			}
		})
	}
}

// blockingBody is a response body stream whose Read waits for release, as a
// reader on a slow upstream does. The server can't close it under a Read.
type blockingBody struct {
	blocked *atomic.Int64
	release <-chan struct{}
}

func (b *blockingBody) Read([]byte) (int, error) {
	b.blocked.Add(1)
	defer b.blocked.Add(-1)
	<-b.release
	return 0, io.EOF
}

// What runs for a stream after its handler counts toward the bound on jobs
// as the handler did: the pump of a response body whose reader stays blocked
// when the stream is reset, and a SetBodyStreamWriter writer that waits for
// its next event and hasn't noticed. A peer that opens and resets streams
// can leave MaxConcurrentStreams of them behind and no more; the requests
// after that wait for a slot.
func TestResetStreamsLeaveBoundedWork(t *testing.T) {
	const maxStreams, cycles = 2, 20
	for name, respond := range map[string]func(ctx *fasthttp.RequestCtx, blocked *atomic.Int64, release <-chan struct{}){
		"response pump": func(ctx *fasthttp.RequestCtx, blocked *atomic.Int64, release <-chan struct{}) {
			ctx.SetBodyStream(&blockingBody{blocked: blocked, release: release}, -1)
		},
		"body writer": func(ctx *fasthttp.RequestCtx, blocked *atomic.Int64, release <-chan struct{}) {
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = w.WriteString("event\n")
				if w.Flush() != nil {
					return
				}
				blocked.Add(1)
				defer blocked.Add(-1)
				<-release
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			var blocked atomic.Int64
			release := make(chan struct{})
			server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				if string(ctx.Path()) == "/ok" {
					ctx.SetBodyString("ok")
					return
				}
				respond(ctx, &blocked, release)
			}}
			testServer, conns := newTunedTestServer(t, server, ServerConfig{MaxConcurrentStreams: maxStreams}, nil)
			released := false
			t.Cleanup(func() {
				if !released {
					close(release)
				}
			})
			peer := dialRawPeer(t, testServer.listener.Addr().String())
			conn := <-conns
			for i := range cycles {
				streamID := uint32(2*i + 1)
				peer.request(streamID, "/", true)
				// The first ones are answered: their work has started. The
				// rest wait behind it and are reset where they wait.
				if i < maxStreams && !peer.waitForStreamHeaders(streamID, 5*time.Second) {
					t.Fatalf("stream %d got no response", streamID)
				}
				if err := peer.framer.WriteRSTStream(streamID, xhttp2.ErrCodeCancel); err != nil {
					t.Fatalf("resetting stream %d: %v", streamID, err)
				}
			}
			// A PING's ACK: the event loop has seen every reset.
			if err := peer.framer.WritePing(false, [8]byte{3, 1}); err != nil {
				t.Fatal(err)
			}
			peer.readHeaders(0, isPingAck)
			if !eventually(2*time.Second, func() bool { return blocked.Load() == maxStreams }) {
				t.Fatalf("%d are blocked after %d streams were reset, want the %d the bound allows", blocked.Load(), cycles, maxStreams)
			}
			var running uint32
			inspectOwner(t, conn, func(c *serverConn) { running = c.runningJobs })
			if running != maxStreams {
				t.Fatalf("%d jobs count as running with %d blocked", running, blocked.Load())
			}

			// A request after that waits for a slot, and gets one when the
			// work that holds them returns.
			next := uint32(2*cycles + 1)
			peer.request(next, "/ok", true)
			if counts := peer.collect(100 * time.Millisecond); counts["headers"] != 0 {
				t.Fatalf("a request was served past the bound on jobs: %v", counts)
			}
			close(release)
			released = true
			if !peer.waitForStreamHeaders(next, 5*time.Second) {
				t.Fatal("the request wasn't served after the blocked work returned")
			}
			if !eventually(2*time.Second, func() bool {
				inspectOwner(t, conn, func(c *serverConn) { running = c.runningJobs })
				return running == 0
			}) {
				t.Fatalf("%d jobs still count as running after all of them returned", running)
			}
		})
	}
}

// blockingCloser is a user value whose Close waits.
type blockingCloser struct {
	entered chan<- struct{}
	gate    <-chan struct{}
}

func (c blockingCloser) Close() error {
	c.entered <- struct{}{}
	select {
	case <-c.gate:
	case <-time.After(10 * time.Second):
	}
	return nil
}

// A user value's Close is the application's code, and a request's values are
// closed when its stream is over. It doesn't run on the connection's event
// loop: while one is busy, or waits for something another stream of the
// connection has yet to receive, the other streams are served.
func TestUserValueCloserLeavesConnectionServing(t *testing.T) {
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	uploaded := make(chan string, 1)
	server := &fasthttp.Server{
		StreamRequestBody: true,
		Handler: func(ctx *fasthttp.RequestCtx) {
			switch string(ctx.Path()) {
			case "/closer":
				ctx.SetUserValue("resource", blockingCloser{entered: entered, gate: gate})
			case "/upload":
				body, _ := io.ReadAll(ctx.RequestBodyStream())
				uploaded <- string(body)
			}
			ctx.SetBodyString("ok")
		},
	}
	testServer := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, testServer.listener.Addr().String())
	defer close(gate)

	peer.request(1, "/closer", true)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the user value wasn't closed")
	}
	// With the Close still running: a request is answered, and an upload's
	// DATA reaches its handler.
	peer.request(3, "/fast", true)
	if !peer.waitForStreamHeaders(3, 5*time.Second) {
		t.Fatal("the connection ended")
	}
	peer.writeHeaders(5, false, [2]string{":method", fasthttp.MethodPost}, [2]string{":scheme", "http"},
		[2]string{":authority", "example.com"}, [2]string{":path", "/upload"})
	if err := peer.framer.WriteData(5, true, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-uploaded:
		if body != "payload" {
			t.Fatalf("the upload's handler read %q", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an upload's DATA wasn't delivered while another stream's user value was being closed")
	}
}

// A SetBodyStreamWriter writer whose body is never read still runs, its writes
// failing: what it releases is released. That holds for a handler that timed
// out as well, whose response nobody sends: its writer runs once the handler
// has returned, before the context's user values are closed, as over HTTP/1.
func TestTimedOutHandlersBodyWriterStillRuns(t *testing.T) {
	for _, name := range []string{"HTTP1", "HTTP2"} {
		t.Run(name, func(t *testing.T) {
			gate := make(chan struct{})
			var cleaned, ran atomic.Int32
			inner := func(ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("resource", countingCloser{closes: &cleaned})
				ctx.SetBodyStreamWriter(func(*bufio.Writer) { ran.Add(1) })
				<-gate
			}
			server := &fasthttp.Server{Handler: fasthttp.TimeoutHandler(inner, 30*time.Millisecond, "timeout")}
			host := newTestServer(t, server, ServerConfig{})
			client := host.client
			if name == "HTTP1" {
				client = http1Client(t)
			}
			response := postMultipart(t, client, host.URL("/"), "text/plain", []byte("post"))
			close(gate)
			if response.status != 408 || !eventually(time.Second, func() bool { return cleaned.Load() == 1 }) {
				t.Fatalf("status=%d, user value closes=%d", response.status, cleaned.Load())
			}
			if !eventually(time.Second, func() bool { return ran.Load() == 1 }) {
				t.Fatalf("after timeout cleanup: writer calls=%d, want 1", ran.Load())
			}
		})
	}
}

// A handler that fasthttp.TimeoutHandler gave up on goes on with its request:
// it still runs, and it still holds the body the server buffered for it. The
// request stays charged for both, its slot of the job bound and its part of
// MaxBufferedRequestBodyPerConnection, until that handler returns, and not
// only until the timeout response has gone out.
func TestTimedOutHandlerKeepsRequestCharged(t *testing.T) {
	var held atomic.Int32
	gate := make(chan struct{})
	defer close(gate)
	const budget = 8
	inner := func(ctx *fasthttp.RequestCtx) {
		held.Add(int32(len(ctx.PostBody())))
		<-gate
		held.Add(-int32(len(ctx.PostBody())))
	}
	server := &fasthttp.Server{Handler: fasthttp.TimeoutHandler(inner, 30*time.Millisecond, "timeout")}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1, MaxBufferedRequestBodyPerConnection: budget})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	for _, streamID := range []uint32{1, 3} {
		peer.writeHeaders(streamID, false, [2]string{":method", "POST"}, [2]string{":scheme", "http"}, [2]string{":authority", "example.com"}, [2]string{":path", "/"})
		if err := peer.framer.WriteData(streamID, true, []byte("12345678")); err != nil {
			t.Fatal(err)
		}
		if streamID == 1 {
			statuses := peer.readHeaders(streamID, isStreamEnd(streamID))
			if len(statuses) != 1 || statuses[0] != "408" {
				t.Fatalf("response = %v", statuses)
			}
			var jobs uint32
			var buffered int64
			inspectOwner(t, conn, func(owner *serverConn) { jobs, buffered = owner.runningJobs, owner.bufferedRequestBytes })
			t.Logf("after 408: jobs=%d, buffered=%d, handler still holds %d bytes", jobs, buffered, held.Load())
		}
	}
	if eventually(time.Second, func() bool { return held.Load() > budget }) {
		t.Fatalf("handlers hold %d buffered bytes on one connection, limit=%d", held.Load(), budget)
	}
}

// A request holds its slot of the job bound from its first job until its
// context is released. A handler that has returned keeps it while its response
// waits for the peer's credit: given up there, it would be taken by the next
// request, and the closing of this one's user values would run on top of a
// bound that is already full.
func TestRequestKeepsItsSlotUntilReleased(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)
	started := make(chan struct{}, 2)
	closing := make(chan struct{}, 1)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/close" {
			ctx.SetUserValue("resource", blockingCloser{entered: closing, gate: gate})
			ctx.SetBodyString("x")
			return
		}
		started <- struct{}{}
		<-gate
	}}
	const limit = 2
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: limit})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	if err := peer.framer.WriteSettings(xhttp2.Setting{ID: xhttp2.SettingInitialWindowSize, Val: 0}); err != nil {
		t.Fatal(err)
	}
	peer.request(1, "/close", true)
	if !peer.waitForStreamHeaders(1, time.Second) {
		t.Fatal("no response headers")
	}
	for _, streamID := range []uint32{3, 5} {
		peer.request(streamID, "/wait", true)
		select {
		case <-started:
		case <-time.After(time.Second):
			if streamID == 5 {
				return
			}
			t.Fatal("handler not started")
		}
		if streamID == 3 {
			if err := peer.framer.WriteRSTStream(streamID, xhttp2.ErrCodeCancel); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := peer.framer.WriteWindowUpdate(1, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closing:
		var running uint32
		inspectOwner(t, conn, func(owner *serverConn) { running = owner.runningJobs })
		t.Fatalf("two handlers and a user-value closer running, runningJobs=%d, limit=%d", running, limit)
	case <-time.After(time.Second):
	}
}

type signalingConn struct {
	net.Conn

	reading chan struct{}
}

func (body *signalingConn) Read(dst []byte) (int, error) {
	select {
	case body.reading <- struct{}{}:
	default:
	}
	return body.Conn.Read(dst)
}

// A response body stream that can be closed under a Read, a net.Conn, is
// closed when its stream is reset, so that the pump blocked in it returns. It
// still is when the server compresses the response: the stream the pump reads
// is fasthttp's compressor then, which ends its output and closes the
// application's stream underneath.
func TestResetInterruptsCompressedBodyStream(t *testing.T) {
	for _, name := range []string{"identity", "gzip"} {
		t.Run(name, func(t *testing.T) {
			reader, writer := net.Pipe()
			defer writer.Close()
			body := &signalingConn{Conn: reader, reading: make(chan struct{}, 1)}
			next := make(chan struct{})
			server := &fasthttp.Server{Handler: fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
				if string(ctx.Path()) == "/next" {
					close(next)
					return
				}
				ctx.SetContentType("text/plain")
				ctx.SetBodyStream(body, -1)
			})}
			host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
			peer := dialRawPeer(t, host.listener.Addr().String())
			conn := <-conns
			peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", name})...)
			fields := peer.responseFields(1)
			select {
			case <-body.reading:
			case <-time.After(time.Second):
				t.Fatal("reader never started")
			}
			if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
				t.Fatal(err)
			}
			peer.request(3, "/next", true)
			select {
			case <-next:
			case <-time.After(time.Second):
				var jobs uint32
				var queued int
				inspectOwner(t, conn, func(owner *serverConn) {
					jobs, queued = owner.runningJobs, len(owner.jobQueue)-owner.jobQueueHead
				})
				t.Fatalf("after reset of %q response: jobs=%d, requests still queued=%d", fields["content-encoding"], jobs, queued)
			}
		})
	}
}

// The job that answers an Expect: 100-continue is the first of its request,
// which keeps the slot for what follows: the handler, or, when the stream was
// reset meanwhile, the closing of what the job left in the context. A queued
// request doesn't get in between.
func TestExpectJobKeepsSlotForWhatFollows(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	closing, unblock := make(chan struct{}, 1), make(chan struct{})
	defer close(unblock)
	server, conns := newOwnedTestServer(t, &fasthttp.Server{
		ExpectHandler: func(ctx *fasthttp.RequestCtx) int {
			ctx.SetUserValue("resource", blockingCloser{entered: closing, gate: unblock})
			close(started)
			<-finish
			return fasthttp.StatusContinue
		},
		Handler: func(*fasthttp.RequestCtx) { <-unblock },
	}, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, server.listener.Addr().String())
	conn := <-conns
	writeExpectPost(peer, 1, "/first")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("ExpectHandler did not start")
	}
	if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	peer.request(3, "/second", true)
	if err := peer.framer.WritePing(false, [8]byte{1}); err != nil {
		t.Fatal(err)
	}
	peer.readHeaders(0, isPingAck)
	close(finish)
	select {
	case <-closing:
	case <-time.After(time.Second):
		t.Fatal("closer did not start")
	}
	var jobs uint32
	inspectOwner(t, conn, func(owner *serverConn) { jobs = owner.runningJobs })
	if jobs != 1 {
		t.Fatalf("after reset: runningJobs=%d (closer plus next handler), limit=1", jobs)
	}
}

// A push leaves the count of pushes open on the wire when its response is
// done. What still runs for it, here the closing of its user values, counts
// toward the bound on pushes until it has returned: a handler can't push past
// the bound by pushing faster than its pushes are released.
func TestPushWorkCountsTowardPushLimit(t *testing.T) {
	entered, unblock := make(chan struct{}, 1), make(chan struct{})
	defer close(unblock)
	result := make(chan error, 1)
	server, conns := newOwnedTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) != "/" {
			ctx.SetUserValue("resource", blockingCloser{entered: entered, gate: unblock})
			return
		}
		for index := 0; index <= maxPromisedStreams; index++ {
			if err := ctx.Push(fmt.Sprintf("/item%d", index), nil); err != nil {
				result <- err
				return
			}
			select {
			case <-entered:
			case <-time.After(time.Second):
				result <- errors.New("cleanup did not start")
				return
			}
		}
		result <- nil
		<-unblock
	}}, ServerConfig{EnablePush: true, MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, server.listener.Addr().String())
	conn := <-conns
	peer.request(1, "/", true)
	select {
	case err := <-result:
		if errors.Is(err, fasthttp.ErrPushLimit) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("parent did not finish pushing")
	}
	var jobs, pushes uint32
	inspectOwner(t, conn, func(owner *serverConn) { jobs, pushes = owner.runningJobs, owner.activePushes })
	t.Fatalf("%d pushed closers still running, activePushes=%d, runningJobs=%d; limits: pushes=%d, jobs=1", maxPromisedStreams+1, pushes, jobs, maxPromisedStreams)
}

type slowClosingBody struct {
	net.Conn

	started chan struct{}
	release chan struct{}
}

func (body *slowClosingBody) Close() error {
	close(body.started)
	<-body.release
	_ = body.Conn.Close()
	return errors.New("dropped body close failed")
}

// The Close of a body stream that a response without a body drops runs off
// the event loop, for a stream of any type, and is the stream's work while it
// does: the request keeps its slot. The response waits for it, and the
// stream fails with a Close that does, as the HTTP/1 response fails with it.
func TestDroppedBodyStreamCloseIsTheStreamsWork(t *testing.T) {
	reader, writer := net.Pipe()
	defer writer.Close()
	body := &slowClosingBody{Conn: reader, started: make(chan struct{}), release: make(chan struct{})}
	server, conns := newOwnedTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyStream(body, -1)
	}}, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, server.listener.Addr().String())
	conn := <-conns
	fields := requestFields("/")
	fields[0][1] = "HEAD"
	peer.writeHeaders(1, true, fields...)
	select {
	case <-body.started:
	case <-time.After(time.Second):
		close(body.release)
		t.Fatal("body Close did not start")
	}
	inspected := make(chan uint32, 1)
	conn.commands <- serverCommand{kind: serverCommandInspect, result: make(chan error, 1), inspect: func(owner *serverConn) {
		inspected <- owner.runningJobs
	}}
	select {
	case jobs := <-inspected:
		if jobs != 1 {
			t.Errorf("response body Close is running but runningJobs=%d, want 1", jobs)
		}
	case <-time.After(250 * time.Millisecond):
	}
	close(body.release)
	if status, reset := streamOutcome(peer, 1); reset == nil || *reset != xhttp2.ErrCodeInternal {
		t.Fatalf("HEAD with failed body Close: status=%q reset=%v, want INTERNAL_ERROR", status, reset)
	}
}

// The compressor that reads the application's stream for a compressed
// response is a goroutine of the server's. A reset ends the pump at once,
// which reads the compressor's output. When the application's stream can't
// be closed under a Read, the compressor stays in that Read: the request
// keeps its slot until it has returned.
func TestCompressorOfResetStreamKeepsRequestCharged(t *testing.T) {
	var blocked atomic.Int64
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	server := &fasthttp.Server{Handler: fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(&blockingBody{blocked: &blocked, release: release}, -1)
	})}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", "gzip"})...)
	if fields := peer.responseFields(1); fields["content-encoding"] != "gzip" {
		t.Fatalf("response = %v, want it compressed", fields)
	}
	if !eventually(2*time.Second, func() bool { return blocked.Load() == 1 }) {
		t.Fatal("the compressor didn't read the body stream")
	}
	if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	if err := peer.framer.WritePing(false, [8]byte{4, 1}); err != nil {
		t.Fatal(err)
	}
	peer.readHeaders(0, isPingAck)
	// The pump is back by now or will be at once; the compressor isn't.
	time.Sleep(50 * time.Millisecond)
	var running uint32
	inspectOwner(t, conn, func(c *serverConn) { running = c.runningJobs })
	if running != 1 || blocked.Load() != 1 {
		t.Fatalf("%d jobs count as running with %d compressors in the stream's Read", running, blocked.Load())
	}
	close(release)
	released = true
	if !eventually(2*time.Second, func() bool {
		inspectOwner(t, conn, func(c *serverConn) { running = c.runningJobs })
		return running == 0
	}) {
		t.Fatalf("%d jobs still count as running after the compressor returned", running)
	}
}

// failingBody is a response body stream whose Close fails.
type failingBody struct {
	io.Reader

	closes *atomic.Int32
}

func (b *failingBody) Close() error {
	b.closes.Add(1)
	return errors.New("close failed")
}

// A handler that hijacks its connection is answered 501: HTTP/2 has none to
// give away. The response the handler left is dropped for it, with a body
// stream if it set one: that is closed, and a Close that fails doesn't take
// the 501's place.
func TestRejectedHijackClosesDroppedBody(t *testing.T) {
	var closes atomic.Int32
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyStream(&failingBody{Reader: strings.NewReader("unsent"), closes: &closes}, -1)
		ctx.Hijack(func(net.Conn) {})
	}}
	testServer := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, testServer.listener.Addr().String())
	peer.request(1, "/", true)
	if status, reset := streamOutcome(peer, 1); status != "501" || reset != nil {
		t.Fatalf("status = %q, reset = %v, want the 501", status, reset)
	}
	if !eventually(2*time.Second, func() bool { return closes.Load() == 1 }) {
		t.Fatalf("the dropped body stream was closed %d times, want once", closes.Load())
	}
}

// A response with a body whose deadline is gone before the event loop gets
// to it isn't started: the stream is reset without a header block.
func TestResponsePastItsDeadlineIsNotStarted(t *testing.T) {
	const writeTimeout, busy = 200 * time.Millisecond, 700 * time.Millisecond
	loopBusy := make(chan struct{})
	server := &fasthttp.Server{
		WriteTimeout: writeTimeout,
		HeaderReceived: func(header *fasthttp.RequestHeader) fasthttp.RequestConfig {
			if string(header.RequestURI()) == "/busy" {
				close(loopBusy)
				time.Sleep(busy)
			}
			return fasthttp.RequestConfig{}
		},
		Handler: func(ctx *fasthttp.RequestCtx) {
			if string(ctx.Path()) == "/first" {
				<-loopBusy
				ctx.SetBodyString("late")
			}
		},
	}
	testServer := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, testServer.listener.Addr().String())
	peer.request(1, "/first", true)
	peer.request(3, "/busy", true)
	if status, reset := streamOutcome(peer, 1); status != "" || reset == nil || *reset != xhttp2.ErrCodeInternal {
		t.Fatalf("status = %q, reset = %v; want RST_STREAM(INTERNAL_ERROR) and no response", status, reset)
	}
}
