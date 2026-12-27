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
	"os/exec"
	"strings"
	"sync"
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
				if i < maxStreams {
					if !peer.waitForStreamHeaders(streamID, 5*time.Second) {
						t.Fatalf("stream %d got no response", streamID)
					}
					// The response's start isn't the work's: a reset that
					// comes before the work waits lets it return instead.
					if !eventually(5*time.Second, func() bool { return blocked.Load() == int64(i+1) }) {
						t.Fatalf("%d are blocked after stream %d was answered, want %d", blocked.Load(), streamID, i+1)
					}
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

// What lets go of a request's resources is the application's code: the Close
// of a user value, the completion callback of a response, the Close of a
// body stream the handler put on its request. It runs when its stream is
// over, and not on the connection's event loop: while it is busy, or waits
// for something another stream of the connection has yet to receive, the
// other streams are served. That holds for the response of a rejected
// hijack too, which the connection drops for a 501. Here an upload that
// already runs gets its DATA with the cleanup of another request still in
// progress.
func TestRequestCleanupLeavesConnectionServing(t *testing.T) {
	for name, set := range map[string]func(ctx *fasthttp.RequestCtx, cleanup blockingCloser){
		"user value": func(ctx *fasthttp.RequestCtx, cleanup blockingCloser) {
			ctx.SetUserValue("resource", cleanup)
		},
		"completion callback": func(ctx *fasthttp.RequestCtx, cleanup blockingCloser) {
			ctx.Response.SetCompletionCallback(func() { _ = cleanup.Close() })
		},
		"request body stream": func(ctx *fasthttp.RequestCtx, cleanup blockingCloser) {
			ctx.Request.SetBodyStream(struct {
				io.Reader
				io.Closer
			}{strings.NewReader("replacement"), cleanup}, -1)
		},
		"rejected hijack, buffered response": func(ctx *fasthttp.RequestCtx, cleanup blockingCloser) {
			ctx.Response.SetCompletionCallback(func() { _ = cleanup.Close() })
			ctx.Hijack(func(net.Conn) {})
		},
		"rejected hijack, body stream": func(ctx *fasthttp.RequestCtx, cleanup blockingCloser) {
			ctx.SetBodyStream(strings.NewReader("unsent"), -1)
			ctx.Response.SetCompletionCallback(func() { _ = cleanup.Close() })
			ctx.Hijack(func(net.Conn) {})
		},
	} {
		t.Run(name, func(t *testing.T) {
			reading := make(chan struct{})
			uploaded := make(chan string, 1)
			entered, gate := make(chan struct{}, 1), make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			server := &fasthttp.Server{
				StreamRequestBody: true,
				Handler: func(ctx *fasthttp.RequestCtx) {
					if string(ctx.Path()) == "/upload" {
						close(reading)
						body, _ := io.ReadAll(ctx.RequestBodyStream())
						uploaded <- string(body)
						return
					}
					ctx.SetBodyString("ok")
					set(ctx, blockingCloser{entered: entered, gate: gate})
				},
			}
			testServer := newTestServer(t, server, ServerConfig{MaxConcurrentStreams: 2})
			peer := dialRawPeer(t, testServer.listener.Addr().String())
			post := func(streamID uint32, path string, endStream bool) {
				peer.writeHeaders(streamID, endStream, [2]string{":method", fasthttp.MethodPost}, [2]string{":scheme", "http"},
					[2]string{":authority", "example.com"}, [2]string{":path", path})
			}
			post(1, "/upload", false)
			select {
			case <-reading:
			case <-time.After(5 * time.Second):
				t.Fatal("the upload's handler didn't start")
			}
			post(3, "/cleanup", true)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the request's cleanup didn't run")
			}
			if err := peer.framer.WriteData(1, true, []byte("payload")); err != nil {
				t.Fatal(err)
			}
			select {
			case body := <-uploaded:
				if body != "payload" {
					t.Fatalf("the upload's handler read %q", body)
				}
			case <-time.After(2 * time.Second):
				release()
				select {
				case body := <-uploaded:
					t.Fatalf("the upload's handler read %q only when another stream's cleanup had returned", body)
				case <-time.After(5 * time.Second):
					t.Fatal("the upload never completed")
				}
			}
		})
	}
}

// A SetBodyStreamWriter writer whose body is never read still runs, its writes
// failing: what it releases is released. That holds for a handler that timed
// out as well. Over HTTP/2 its unread writer runs after the handler
// returns. Either protocol can close the user values while the writer runs.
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

// The deadline of a response that ErrorHandler made in the handler's place
// counts from that job's return, as the handler's does from the handler's: with
// the event loop held up past it, the response isn't started.
func TestErrorResponsePastItsDeadlineIsNotStarted(t *testing.T) {
	loopBusy := make(chan struct{})
	server := &fasthttp.Server{
		GetOnly:      true,
		WriteTimeout: 100 * time.Millisecond,
		HeaderReceived: func(header *fasthttp.RequestHeader) fasthttp.RequestConfig {
			if string(header.RequestURI()) == "/busy" {
				close(loopBusy)
				time.Sleep(400 * time.Millisecond)
			}
			return fasthttp.RequestConfig{}
		},
		ErrorHandler: func(ctx *fasthttp.RequestCtx, err error) {
			<-loopBusy
			ctx.Error("error body", 400)
		},
		Handler: func(*fasthttp.RequestCtx) {},
	}
	host := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, host.listener.Addr().String())
	fields := requestFields("/first")
	fields[0][1] = "POST"
	peer.writeHeaders(1, true, fields...)
	peer.request(3, "/busy", true)
	if status, reset := streamOutcome(peer, 1); status != "" || reset == nil || *reset != xhttp2.ErrCodeInternal {
		t.Fatalf("status = %q, reset = %v; want INTERNAL_ERROR without HEADERS", status, reset)
	}
}

// A handler that timed out reads its upload on with its own request, while
// the stream answers with the context that took its place. The trailers the
// upload ends with are that request's: they belong to the body, not to
// whichever context the stream answers with.
func TestTimedOutHandlersUploadKeepsItsTrailers(t *testing.T) {
	type result struct {
		trailer string
		err     error
	}
	read := make(chan result, 1)
	server := &fasthttp.Server{
		StreamRequestBody: true,
		Handler: fasthttp.TimeoutHandler(func(ctx *fasthttp.RequestCtx) {
			_, err := io.ReadAll(ctx.RequestBodyStream())
			read <- result{string(ctx.Request.Header.PeekTrailer("X-Checksum")), err}
		}, 50*time.Millisecond, "timeout"),
	}
	host, conns := newOwnedTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	if err := peer.framer.WriteSettings(xhttp2.Setting{ID: xhttp2.SettingInitialWindowSize, Val: 0}); err != nil {
		t.Fatal(err)
	}
	fields := requestFields("/")
	fields[0][1] = "POST"
	peer.writeHeaders(1, false, append(fields, [2]string{"trailer", "x-checksum"})...)
	if headers := peer.responseFields(1); headers[":status"] != "408" {
		t.Fatalf("expected timeout, got %v", headers)
	}
	peer.writeHeaders(1, true, [2]string{"x-checksum", "ok"})
	select {
	case got := <-read:
		if got.err != nil || got.trailer != "ok" {
			var replacement string
			inspectOwner(t, conn, func(owner *serverConn) {
				replacement = string(owner.streams[1].request.Request.Header.PeekTrailer("X-Checksum"))
			})
			t.Fatalf("ReadAll: %v; reader's trailer=%q, replacement's trailer=%q", got.err, got.trailer, replacement)
		}
	case <-time.After(time.Second):
		t.Fatal("handler did not return")
	}
}

// The reader of NewBoundedStreamReader allows a Close under its Read, and
// so does the stream the server compresses it with: a reset ends the pump's
// Read of either while the application's writer waits for its next event, and
// the request's slot is free for the next one.
func TestResetEndsBoundedStreamReaderBody(t *testing.T) {
	for _, encoding := range []string{"identity", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			next := make(chan struct{})
			server := &fasthttp.Server{Handler: fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
				if string(ctx.Path()) == "/next" {
					close(next)
					return
				}
				ctx.SetContentType("text/plain")
				ctx.SetBodyStream(fasthttp.NewBoundedStreamReader(func(*bufio.Writer) { <-release }), -1)
			})}
			host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
			peer := dialRawPeer(t, host.listener.Addr().String())
			conn := <-conns
			peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", encoding})...)
			fields := peer.responseFields(1)
			if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
				t.Fatal(err)
			}
			peer.request(3, "/next", true)
			select {
			case <-next:
			case <-time.After(time.Second):
				var queued int
				var pumpRunning bool
				inspectOwner(t, conn, func(owner *serverConn) {
					queued = len(owner.jobQueue) - owner.jobQueueHead
					first := owner.streams[1]
					pumpRunning = first != nil && first.pumpState.active()
				})
				t.Fatalf("after reset, encoding=%q: pump running=%v, queued=%d", fields["content-encoding"], pumpRunning, queued)
			}
		})
	}
}

// stalledBody is a body stream that isn't known to allow a Close under its
// Read. Its second Read waits to be released, and then ends the stream or
// panics with what panics says.
type stalledBody struct {
	reading chan struct{}
	closed  chan struct{}
	release chan struct{}
	panics  string
	read    bool
}

func newStalledBody() *stalledBody {
	return &stalledBody{reading: make(chan struct{}), closed: make(chan struct{}), release: make(chan struct{})}
}

func (body *stalledBody) Read(dst []byte) (int, error) {
	if !body.read {
		body.read = true
		return copy(dst, "a chunk for the compressor"), nil
	}
	close(body.reading)
	<-body.release
	if body.panics != "" {
		panic(body.panics)
	}
	return 0, io.EOF
}

func (body *stalledBody) Close() error {
	close(body.closed)
	return nil
}

// A pump that stops before the end of a compressed body leaves the
// compressor in the application's stream, whoever takes the Close: the pump
// that woke before the connection canceled it, and the one that stopped by
// itself where the body overran its declared length, as much as the
// connection. The stream isn't closed under the compressor's Read, which it
// isn't known to allow, and the request keeps its slot until the compressor
// has let go of it. The peer hears of the failure without that wait.
func TestPumpEndingCompressedBodyWaitsForCompressor(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		declared      int
		cutBeforePump func(t *testing.T, conn *serverConn, peer *rawPeer, body *stalledBody)
	}{
		{
			name:     "overrun of the declared length",
			declared: 1,
			cutBeforePump: func(t *testing.T, _ *serverConn, peer *rawPeer, _ *stalledBody) {
				t.Helper()
				if err := peer.framer.WriteWindowUpdate(1, 1); err != nil {
					t.Fatal(err)
				}
				// The compressor is still in its Read.
				if _, reset := streamOutcome(peer, 1); reset == nil || *reset != xhttp2.ErrCodeInternal {
					t.Fatalf("reset = %v, want INTERNAL_ERROR", reset)
				}
			},
		},
		{
			name:     "pump ahead of the cancel",
			declared: -1,
			cutBeforePump: func(t *testing.T, conn *serverConn, _ *rawPeer, body *stalledBody) {
				t.Helper()
				if !eventually(time.Second, func() bool {
					var pending bool
					inspectOwner(t, conn, func(owner *serverConn) { pending = owner.streams[1].pendingAck != nil })
					return pending
				}) {
					t.Fatal("the pump has no chunk waiting for credit")
				}
				// Between the two steps of a teardown the pump is awake and
				// the connection hasn't taken the stream's Close yet.
				inspectOwner(t, conn, func(owner *serverConn) {
					stream := owner.streams[1]
					cause := peerResetError{code: xhttp2.ErrCodeCancel}
					stream.cancel(cause)
					select {
					case <-body.closed:
					case <-time.After(100 * time.Millisecond):
					}
					owner.teardownStream(stream, cause)
				})
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body := newStalledBody()
			release := sync.OnceFunc(func() { close(body.release) })
			defer release()
			compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
				ctx.SetContentType("text/plain")
				ctx.SetBodyStream(body, -1)
			})
			server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				compress(ctx)
				if scenario.declared >= 0 {
					ctx.Response.Header.SetContentLength(scenario.declared)
				}
			}}
			host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
			peer := dialRawPeer(t, host.listener.Addr().String())
			conn := <-conns
			if err := peer.framer.WriteSettings(xhttp2.Setting{ID: xhttp2.SettingInitialWindowSize, Val: 0}); err != nil {
				t.Fatal(err)
			}
			peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", "gzip"})...)
			peer.responseFields(1)
			select {
			case <-body.reading:
			case <-time.After(time.Second):
				t.Fatal("the compressor isn't reading the body stream")
			}
			scenario.cutBeforePump(t, conn, peer, body)
			runningJobs := func() (jobs uint32) {
				inspectOwner(t, conn, func(owner *serverConn) { jobs = owner.runningJobs })
				return jobs
			}
			select {
			case <-body.closed:
				t.Fatal("the body stream was closed under the compressor's Read")
			case <-time.After(100 * time.Millisecond):
			}
			if jobs := runningJobs(); jobs != 1 {
				t.Fatalf("runningJobs = %d with the compressor in the body stream, want 1", jobs)
			}
			release()
			select {
			case <-body.closed:
			case <-time.After(time.Second):
				t.Fatal("the compressor didn't close the body stream once its Read returned")
			}
			if !eventually(time.Second, func() bool { return runningJobs() == 0 }) {
				t.Fatalf("runningJobs = %d after the compressor returned, want 0", runningJobs())
			}
		})
	}
}

// inChildProcess runs the calling top-level test once more in a child
// process and reports whether this is that process. A panic nothing recovers
// ends the child, and fails the test in the parent with the child's output.
func inChildProcess(t *testing.T) bool {
	t.Helper()
	const env = "FASTHTTP_HTTP2_TEST_CHILD_PROCESS"
	if os.Getenv(env) == t.Name() {
		return true
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout=30s")
	cmd.Env = append(os.Environ(), env+"="+t.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("in a child process: %v\n%s", err, output)
	}
	return false
}

// A panic of the body stream is the stream's failure for a body the server
// compresses too: RST_STREAM(INTERNAL_ERROR), logged as HTTP/1's
// *ErrBodyStreamWritePanic, the connection going on. The compressor reads
// and closes that stream on a goroutine of its own, which recovers the panic;
// one that comes after the stream was reset is logged all the same. The
// exchange runs in a child process, which a panic nothing recovers ends.
func TestCompressedBodyStreamPanics(t *testing.T) {
	if !inChildProcess(t) {
		return
	}
	logger := &recordingLogger{}
	late := newStalledBody()
	late.panics = "late boom"
	server := &fasthttp.Server{Logger: logger, Handler: fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain")
		switch string(ctx.Path()) {
		case "/read-panic":
			ctx.SetBodyStream(&panicReader{}, -1)
		case "/close-panic", "/unread-close-panic":
			ctx.SetBodyStream(panicCloser{strings.NewReader("hello")}, -1)
		case "/read-and-close-panic":
			ctx.SetBodyStream(panicCloser{&panicReader{}}, -1)
		case "/late-read-panic":
			ctx.SetBodyStream(late, -1)
		default:
			ctx.SetBodyString("ok")
		}
	})}
	host := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, host.listener.Addr().String())
	gzip := [2]string{"accept-encoding", "gzip"}
	logged := func(message string) int {
		return strings.Count(logger.String(), "panic while writing body stream: "+message)
	}
	streamID := uint32(1)
	for _, scenario := range []struct {
		path, method, encoding string
		logged                 []string
	}{
		{"/read-panic", fasthttp.MethodGet, "gzip", []string{"read boom"}},
		{"/close-panic", fasthttp.MethodGet, "gzip", []string{"close boom"}},
		{"/unread-close-panic", fasthttp.MethodHead, "", []string{"close boom"}},
		// Two failures of one stream, and both are heard of.
		{"/read-and-close-panic", fasthttp.MethodGet, "gzip", []string{"read boom", "close boom"}},
	} {
		before := make([]int, len(scenario.logged))
		for i, message := range scenario.logged {
			before[i] = logged(message)
		}
		fields := requestFields(scenario.path)
		fields[0][1] = scenario.method
		peer.writeHeaders(streamID, true, append(fields, gzip)...)
		var encoding string
		var reset *xhttp2.ErrCode
		peer.readHeaders(streamID, func(frame xhttp2.Frame) bool {
			switch frame := frame.(type) {
			case *xhttp2.MetaHeadersFrame:
				for _, field := range frame.Fields {
					if frame.StreamID == streamID && field.Name == "content-encoding" {
						encoding = field.Value
					}
				}
			case *xhttp2.RSTStreamFrame:
				if frame.StreamID == streamID {
					reset = &frame.ErrCode
					return true
				}
			}
			return false
		})
		switch {
		case reset == nil || *reset != xhttp2.ErrCodeInternal:
			t.Fatalf("%s: reset = %v, want INTERNAL_ERROR", scenario.path, reset)
		case encoding != scenario.encoding:
			t.Fatalf("%s: content-encoding = %q, want %q", scenario.path, encoding, scenario.encoding)
		}
		// The Close of the body stream logs what the compressor recovered,
		// after the peer was told.
		waitUntil(t, scenario.path+" logs its panic", func() bool {
			for i, message := range scenario.logged {
				if logged(message) != before[i]+1 {
					return false
				}
			}
			return true
		})
		streamID += 2
	}

	peer.writeHeaders(streamID, true, append(requestFields("/late-read-panic"), gzip)...)
	peer.responseFields(streamID)
	select {
	case <-late.reading:
	case <-time.After(time.Second):
		t.Fatal("the compressor isn't reading the body stream")
	}
	if err := peer.framer.WriteRSTStream(streamID, xhttp2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	// The PING's ACK says the reset was taken.
	if err := peer.framer.WritePing(false, [8]byte{1}); err != nil {
		t.Fatal(err)
	}
	peer.readHeaders(streamID, isPingAck)
	close(late.release)
	waitUntil(t, "the panic of the Read that outlasted the reset is logged", func() bool { return logged(late.panics) == 1 })
	streamID += 2

	peer.request(streamID, "/", true)
	if status, _, ended, reset := collectStream(peer, streamID); status != "200" || !ended || reset != nil {
		t.Fatalf("after the panics: status %q, ended %v, reset %v", status, ended, reset)
	}
	if read, closed := logged("read boom"), logged("close boom"); read != 2 || closed != 3 || logged(late.panics) != 1 {
		t.Fatalf("each panic is logged once: log %q", logger.String())
	}
}

// The response of a handler that timed out is never sent, and the Server
// closes its body stream when the handler is done with the context. A panic
// of that Close is the stream's failure there too: logged once, with the
// release still reported, so that the request's slot comes back. The exchange
// runs in a child process, which a panic nothing recovers ends.
func TestTimedOutHandlersBodyStreamClosePanicIsRecovered(t *testing.T) {
	if !inChildProcess(t) {
		return
	}
	logger := &recordingLogger{}
	ready, release := make(chan struct{}), make(chan struct{})
	compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(panicCloser{strings.NewReader("late")}, -1)
	})
	inner := func(ctx *fasthttp.RequestCtx) {
		compress(ctx)
		close(ready)
		<-release
	}
	server := &fasthttp.Server{Logger: logger, Handler: fasthttp.TimeoutHandler(inner, 100*time.Millisecond, "timeout")}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", "gzip"})...)
	<-ready
	status, reset := streamOutcome(peer, 1)
	close(release)
	if status != "408" || reset != nil {
		t.Fatalf("timeout status=%q, reset=%v", status, reset)
	}
	waitUntil(t, "the timed-out request's slot is released", func() bool {
		var jobs uint32
		inspectOwner(t, conn, func(owner *serverConn) { jobs = owner.runningJobs })
		return jobs == 0
	})
	if got := strings.Count(logger.String(), "panic while writing body stream: close boom"); got != 1 {
		t.Fatalf("logged the panic %d times; want once", got)
	}
}

// That the connection started no pump doesn't say that nothing reads the
// body: a handler that read from the compressed stream started its compressor,
// which may be in a Read of the application's stream when the response turns
// out to have no body. Dropping the body doesn't close that stream under the
// Read, the request keeps its slot until the compressor has let go of it, and
// what the compressor recovered meanwhile fails the response and is logged.
func TestDroppedBodyWaitsForCompressorTheHandlerStarted(t *testing.T) {
	body := newStalledBody()
	body.panics = "late discard boom"
	logger := &recordingLogger{}
	release := sync.OnceFunc(func() { close(body.release) })
	defer release()
	compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(body, -1)
	})
	server := &fasthttp.Server{Logger: logger, Handler: func(ctx *fasthttp.RequestCtx) {
		compress(ctx)
		_, _ = ctx.Response.BodyStream().Read(make([]byte, 1))
		<-body.reading
		ctx.SetStatusCode(204)
	}}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", "gzip"})...)
	select {
	case <-body.reading:
	case <-time.After(time.Second):
		t.Fatal("compressor didn't start")
	}
	select {
	case <-body.closed:
		t.Error("discard closed the original under its Read")
	case <-time.After(100 * time.Millisecond):
	}
	if eventually(100*time.Millisecond, func() bool {
		var jobs uint32
		inspectOwner(t, conn, func(owner *serverConn) { jobs = owner.runningJobs })
		return jobs == 0
	}) {
		t.Error("runningJobs=0 while original Read is still blocked, want 1")
	}
	release()
	if status, reset := streamOutcome(peer, 1); status != "" || reset == nil || *reset != xhttp2.ErrCodeInternal {
		t.Errorf("response status=%q, reset=%v, want INTERNAL_ERROR before headers", status, reset)
	}
	if !eventually(time.Second, func() bool { return strings.Contains(logger.String(), body.panics) }) {
		t.Error("the late panic was not logged")
	}
}

// failedBody is a body stream whose Read fails and whose Close waits.
type failedBody struct{ blockingCloser }

func (failedBody) Read([]byte) (int, error) { return 0, errReaderFailed }

// A body stream that failed in Read fails its response at once, compressed
// or not: the peer doesn't wait for the stream's Close, which is the
// application's code and may take its time.
func TestBodyStreamReadFailureDoesNotWaitForClose(t *testing.T) {
	for _, encoding := range []string{"identity", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			entered, gate := make(chan struct{}, 1), make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			server := &fasthttp.Server{Handler: fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
				ctx.SetContentType("text/plain")
				ctx.SetBodyStream(failedBody{blockingCloser{entered: entered, gate: gate}}, -1)
			})}
			host := newTestServer(t, server, ServerConfig{})
			peer := dialRawPeer(t, host.listener.Addr().String())
			peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", encoding})...)
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("Close not entered")
			}
			frames := peer.collect(300 * time.Millisecond)
			release()
			if frames["rst_INTERNAL_ERROR"] == 0 {
				_, reset := streamOutcome(peer, 1)
				t.Fatalf("before releasing Close: %v; after: reset=%v", frames, reset)
			}
		})
	}
}

// The response of a handler that timed out is never sent. A body writer of
// it that already runs, because the handler read from its own response, would
// wait for a reader that never comes: when the handler is done with the
// context the writer's writes fail, it returns, and the request's user values
// and its slot are released.
func TestTimedOutHandlersStartedBodyWriterIsEnded(t *testing.T) {
	for _, encoding := range []string{"identity", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			var cleaned atomic.Int32
			finished := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			primed := make(chan io.Reader, 1)
			compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("cleanup", countingCloser{closes: &cleaned})
				ctx.SetContentType("text/plain")
				ctx.SetBodyStreamWriter(func(writer *bufio.Writer) {
					defer close(finished)
					chunk := make([]byte, 32768)
					for range 256 {
						if _, err := writer.Write(chunk); err != nil || writer.Flush() != nil {
							return
						}
					}
				})
			})
			inner := func(ctx *fasthttp.RequestCtx) {
				compress(ctx)
				body := ctx.Response.BodyStream()
				_, _ = body.Read(make([]byte, 1))
				primed <- body
				<-release
			}
			server := &fasthttp.Server{Handler: fasthttp.TimeoutHandler(inner, 100*time.Millisecond, "timeout")}
			host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
			peer := dialRawPeer(t, host.listener.Addr().String())
			conn := <-conns
			peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", encoding})...)
			var body io.Reader
			select {
			case body = <-primed:
			case <-time.After(time.Second):
				t.Fatal("body didn't start")
			}
			if status, reset := streamOutcome(peer, 1); status != "408" || reset != nil {
				t.Fatalf("status=%q, reset=%v", status, reset)
			}
			unblock()
			select {
			case <-finished:
			case <-time.After(500 * time.Millisecond):
				t.Errorf("writer stuck after 408: jobs=%d, user value closes=%d", runningJobsOf(t, conn), cleaned.Load())
				// So that the test ends.
				if closer, ok := body.(io.Closer); ok {
					_ = closer.Close()
				}
			}
			waitUntil(t, "release after writer exits", func() bool { return runningJobsOf(t, conn) == 0 && cleaned.Load() == 1 })
		})
	}
}

// A compressor a timed-out handler started is in the application's stream,
// in a Read that returns when it does. The request keeps its slot until the
// compressor has returned. The user values aren't kept for it: what ends
// that Read may be one of them, and the stream isn't known to end a Read
// with its Close, so it isn't closed under it either.
func TestTimedOutHandlersCompressorKeepsTheSlotNotTheUserValues(t *testing.T) {
	body := newStalledBody()
	release := sync.OnceFunc(func() { close(body.release) })
	defer release()
	var cleaned atomic.Int32
	gate := make(chan struct{})
	finish := sync.OnceFunc(func() { close(gate) })
	defer finish()
	compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue("resource", countingCloser{closes: &cleaned})
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(body, -1)
	})
	inner := func(ctx *fasthttp.RequestCtx) {
		compress(ctx)
		_, _ = ctx.Response.BodyStream().Read(make([]byte, 1))
		<-gate
	}
	server := &fasthttp.Server{Handler: fasthttp.TimeoutHandler(inner, 100*time.Millisecond, "timeout")}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", "gzip"})...)
	select {
	case <-body.reading:
	case <-time.After(time.Second):
		t.Fatal("compressor didn't start")
	}
	if status, reset := streamOutcome(peer, 1); status != "408" || reset != nil {
		t.Fatalf("status=%q, reset=%v", status, reset)
	}
	finish()
	waitUntil(t, "the user value's Close", func() bool { return cleaned.Load() == 1 })
	select {
	case <-body.closed:
		t.Fatal("the body stream was closed under the compressor's Read")
	default:
	}
	if eventually(200*time.Millisecond, func() bool { return runningJobsOf(t, conn) == 0 }) {
		t.Fatal("the request gave its slot back with the compressor in the body stream")
	}
	release()
	waitUntil(t, "context release", func() bool { return cleaned.Load() == 1 && runningJobsOf(t, conn) == 0 })
	select {
	case <-body.closed:
	case <-time.After(time.Second):
		t.Fatal("the compressor didn't close the body stream")
	}
}

type closeFunc func()

func (f closeFunc) Close() error {
	f()
	return nil
}

// Close interrupts a net.Conn Read, but the compressor calls WriteTo here.
type writerToConn struct {
	net.Conn

	write func()
}

func (c writerToConn) WriteTo(io.Writer) (int64, error) {
	c.write()
	return 0, nil
}

// An abandoned response's producer can wait for a user value of the very
// same request. Let it see that Close and then hold it a little longer to
// check the request is still charged, including the buffered upload.
func TestDiscardedResponseReleasesUserValues(t *testing.T) {
	for _, path := range []string{"/timeout", "/reset", "/unpumped", "/204", "/501", "/replaced"} {
		for _, producer := range []string{"writer", "compressor"} {
			t.Run(path[1:]+"/"+producer, func(t *testing.T) {
				started, value, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
				handler := make(chan struct{})
				release := sync.OnceFunc(func() { close(value) })
				unblock := sync.OnceFunc(func() { close(finish) })
				returnHandler := sync.OnceFunc(func() { close(handler) })
				defer release()
				defer unblock()
				defer returnHandler()
				body, other := net.Pipe()
				defer body.Close()
				defer other.Close()
				produce := func() {
					close(started)
					<-value
					<-finish
				}
				var completed atomic.Int32
				compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
					ctx.SetUserValue("resource", closeFunc(release))
					ctx.SetContentType("text/plain")
					if producer == "writer" {
						ctx.SetBodyStreamWriter(func(*bufio.Writer) { produce() })
					} else {
						ctx.SetBodyStream(writerToConn{body, produce}, -1)
					}
				})
				serve := func(ctx *fasthttp.RequestCtx) {
					compress(ctx)
					if path != "/reset" && (path != "/replaced" || producer == "compressor") {
						_, _ = ctx.Response.BodyStream().Read(nil)
						<-started
					}
					if path == "/replaced" {
						ctx.SetBodyString("ok")
					}
					ctx.Response.SetCompletionCallback(func() { completed.Add(1) })
					switch path {
					case "/timeout", "/unpumped":
						<-handler
					case "/204":
						ctx.SetStatusCode(204)
					case "/501":
						ctx.Hijack(func(net.Conn) {})
					}
				}
				if path == "/timeout" {
					serve = fasthttp.TimeoutHandler(serve, 30*time.Millisecond, "timeout")
				}
				host, conns := newOwnedTestServer(t, &fasthttp.Server{Handler: serve}, ServerConfig{MaxConcurrentStreams: 1})
				peer := dialRawPeer(t, host.listener.Addr().String())
				conn := <-conns
				fields := requestFields(path)
				fields[0][1] = "POST"
				peer.writeHeaders(1, false, append(fields, [2]string{"accept-encoding", "gzip"})...)
				if err := peer.framer.WriteData(1, true, []byte("body")); err != nil {
					t.Fatal(err)
				}
				if path == "/timeout" {
					if status, reset := streamOutcome(peer, 1); status != "408" || reset != nil {
						t.Fatalf("timeout status=%q, reset=%v", status, reset)
					}
					returnHandler()
				}
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("producer did not start")
				}
				if path == "/reset" || path == "/unpumped" {
					if path == "/reset" {
						peer.responseFields(1)
					}
					if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
						t.Fatal(err)
					}
					if path == "/unpumped" {
						// Make the reset reach the owner before the handler returns.
						if err := peer.framer.WritePing(false, [8]byte{1}); err != nil {
							t.Fatal(err)
						}
						peer.readHeaders(1, isPingAck)
						returnHandler()
					}
				}
				select {
				case <-value:
				case <-time.After(time.Second):
					t.Fatal("producer and user value are waiting for each other")
				}
				charges := func() (jobs uint32, buffered int64) {
					inspectOwner(t, conn, func(c *serverConn) { jobs, buffered = c.runningJobs, c.bufferedRequestBytes })
					return
				}
				if jobs, buffered := charges(); jobs != 1 || buffered != 4 || completed.Load() != 0 {
					t.Fatalf("while producer runs, jobs=%d buffered=%d callbacks=%d", jobs, buffered, completed.Load())
				}
				unblock()
				waitUntil(t, "the producer returns its charges", func() bool {
					jobs, buffered := charges()
					return jobs == 0 && buffered == 0
				})
				want := int32(1)
				if path == "/timeout" {
					want = 0 // A timed-out context isn't reset.
				}
				if completed.Load() != want {
					t.Fatalf("completion callbacks=%d, want %d", completed.Load(), want)
				}
			})
		}
	}
}

// A writer nobody reads runs after the headers. A user value can need that
// writer to run just as a writer can need a user value closed.
func TestDroppedBodyWriterUnblocksUserValue(t *testing.T) {
	started := make(chan struct{})
	rescue := make(chan struct{})
	defer close(rescue)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(204)
		ctx.SetUserValue("closer", closeFunc(func() {
			select {
			case <-started:
			case <-rescue:
			}
		}))
		ctx.SetBodyStreamWriter(func(*bufio.Writer) { close(started) })
	}}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.request(1, "/", true)
	if status, reset := streamOutcome(peer, 1); status != "204" || reset != nil {
		t.Fatalf("status=%q, reset=%v", status, reset)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the user value held up the writer it was waiting for")
	}
	waitUntil(t, "the user value returns its slot", func() bool { return runningJobsOf(t, conn) == 0 })
}

// panicUnderCloseBody is a body stream that allows a Close under its Read,
// as a net.Conn does: the Close ends the Read, and both panic.
type panicUnderCloseBody struct {
	net.Conn

	reading chan struct{}
	closed  chan struct{}
}

func (body *panicUnderCloseBody) Read([]byte) (int, error) {
	close(body.reading)
	<-body.closed
	panic("interrupted read boom")
}

func (body *panicUnderCloseBody) Close() error {
	close(body.closed)
	panic("interrupting close boom")
}

// A reset closes a compressed body's stream under the compressor's Read
// when the stream allows that. A Close that panics there and the Read it ends,
// panicking too, are both the stream's failure and both logged, once: the
// Close's panic doesn't take the Read's away. The exchange runs in a child
// process, which a panic nothing recovers ends.
func TestCompressedBodyStreamPanicsUnderInterrupt(t *testing.T) {
	if !inChildProcess(t) {
		return
	}
	body := &panicUnderCloseBody{reading: make(chan struct{}), closed: make(chan struct{})}
	logger := &recordingLogger{}
	server := &fasthttp.Server{Logger: logger, Handler: fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(body, -1)
	})}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", "gzip"})...)
	peer.responseFields(1)
	select {
	case <-body.reading:
	case <-time.After(time.Second):
		t.Fatal("compressor didn't start")
	}
	if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "stream release", func() bool { return runningJobsOf(t, conn) == 0 })
	log := logger.String()
	if strings.Count(log, "interrupted read boom") != 1 || strings.Count(log, "interrupting close boom") != 1 {
		t.Fatalf("want both panics exactly once, got %q", log)
	}
}

// runningJobsOf returns the number of job slots taken on conn.
func runningJobsOf(t *testing.T, conn *serverConn) uint32 {
	t.Helper()
	var jobs uint32
	inspectOwner(t, conn, func(owner *serverConn) { jobs = owner.runningJobs })
	return jobs
}

// A rejected hijack's 501 takes the place of the handler's response, and
// the connection is the one that replaces it. It resets that response, which
// tells the application by its completion callback that the response and
// what it holds are done with, only when the body stream it had is closed:
// here a compressor the handler started is still in the application's
// stream. Until then that stream isn't closed under the Read, and the request
// keeps its slot.
func TestRejectedHijackResetsResponseAfterItsBodyIsClosed(t *testing.T) {
	body := newStalledBody()
	release := sync.OnceFunc(func() { close(body.release) })
	defer release()
	completed := make(chan struct{})
	compress := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(body, -1)
		ctx.Response.SetCompletionCallback(func() { close(completed) })
	})
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		compress(ctx)
		_, _ = ctx.Response.BodyStream().Read(make([]byte, 1))
		<-body.reading
		ctx.Hijack(func(net.Conn) {})
	}}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true, append(requestFields("/"), [2]string{"accept-encoding", "gzip"})...)
	select {
	case <-body.reading:
	case <-time.After(time.Second):
		t.Fatal("the compressor isn't reading the body stream")
	}
	select {
	case <-body.closed:
		t.Error("the body stream was closed under the compressor's Read")
	case <-completed:
		t.Error("the response was reset with the compressor in its body stream")
	case <-time.After(200 * time.Millisecond):
	}
	if jobs := runningJobsOf(t, conn); jobs != 1 {
		t.Errorf("runningJobs = %d with the compressor in the body stream, want 1", jobs)
	}
	release()
	if status, reset := streamOutcome(peer, 1); status != "501" || reset != nil {
		t.Fatalf("status = %q, reset = %v, want the 501", status, reset)
	}
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("the replaced response's completion callback didn't run")
	}
}

func completionAfterDeferredWriter(t *testing.T, wantStatus string) {
	t.Helper()
	started, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	var calls atomic.Int32
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyStreamWriter(func(*bufio.Writer) {
			close(started)
			<-gate
		})
		if wantStatus == "204" {
			ctx.SetStatusCode(fasthttp.StatusNoContent)
		} else {
			ctx.Response.SetBodyRaw([]byte("ok"))
		}
		ctx.Response.SetCompletionCallback(func() { calls.Add(1) })
	}}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.request(1, "/", true)
	if status, reset := streamOutcome(peer, 1); status != wantStatus || reset != nil {
		t.Fatalf("status=%q, reset=%v", status, reset)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("dropped writer did not start")
	}
	if jobs := runningJobsOf(t, conn); jobs != 1 {
		t.Fatalf("jobs while writer active = %d, want 1", jobs)
	}
	release()
	waitUntil(t, "the last writer returned its job slot", func() bool { return runningJobsOf(t, conn) == 0 })
	if got := calls.Load(); got != 1 {
		t.Fatalf("%s response released after last writer: completion callback ran %d times, want 1", wantStatus, got)
	}
}

// A body writer whose body isn't sent runs when its stream is over, and
// its context is released when it returns, like any other: the completion
// callback of the response runs then, once, and the request's slot comes
// back. The body may have been replaced, or dropped for a status without one.
func TestCompletionCallbackRunsAfterDeferredBodyWriter(t *testing.T) {
	for _, status := range []string{"200", "204"} {
		t.Run(status, func(t *testing.T) { completionAfterDeferredWriter(t, status) })
	}
}

// The response a rejected hijack's 501 replaces is released with its
// context, as a whole: a body writer of it that never started runs first, its
// writes failing, and the completion callback after it has returned. A
// callback that waits for the writer finds it done.
func TestRejectedHijackRunsBodyWriterBeforeCompletionCallback(t *testing.T) {
	writerDone := make(chan struct{})
	entered, rescue := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(rescue) })
	defer release()
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.Response.SetBodyStreamWriter(func(*bufio.Writer) { close(writerDone) })
		ctx.Response.SetCompletionCallback(func() {
			close(entered)
			select {
			case <-writerDone:
			case <-rescue:
			}
		})
		ctx.Hijack(func(net.Conn) {})
	}}
	host := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, host.listener.Addr().String())
	peer.request(1, "/", true)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("completion callback did not run")
	}
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		release()
		select {
		case <-writerDone:
			t.Error("the dropped writer ran only after rescuing its completion callback")
		case <-time.After(2 * time.Second):
			t.Fatal("the dropped writer never ran")
		}
	}
	if status, reset := streamOutcome(peer, 1); status != "501" || reset != nil {
		t.Fatalf("status=%q reset=%v, want 501", status, reset)
	}
}

func startedWriterOfDroppedResponse(t *testing.T, wantStatus string) {
	t.Helper()
	finished := make(chan struct{})
	primed := make(chan error, 1)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		header := &ctx.Response.Header
		if err := header.AddTrailer("Grpc-Status"); err != nil {
			primed <- err
			return
		}
		header.Set("Grpc-Status", "0")
		ctx.Response.SetBodyStreamWriter(func(writer *bufio.Writer) {
			defer close(finished)
			for {
				if _, err := writer.WriteString("message"); err != nil || writer.Flush() != nil {
					header.Set("Grpc-Status", "13")
					return
				}
			}
		})
		_, err := ctx.Response.BodyStream().Read(make([]byte, 1))
		primed <- err
		if wantStatus == "501" {
			ctx.Hijack(func(net.Conn) {})
		} else {
			ctx.SetStatusCode(fasthttp.StatusNoContent)
		}
	}}
	host := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, host.listener.Addr().String())
	peer.request(1, "/", true)
	select {
	case err := <-primed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not start")
	}
	if status, reset := streamOutcome(peer, 1); status != wantStatus || reset != nil {
		t.Fatalf("status=%q reset=%v, want %s", status, reset, wantStatus)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("dropped writer did not finish")
	}
}

// Closing the reader of a body writer tells the writer to stop. It doesn't
// say that it has: a writer that already runs, because the handler read from
// its own response, finds its writes failing and may set a trailer for that,
// which is what the design has it do. Nothing else reads or resets that
// response until the writer has returned: the 204 goes out after it, and the
// 501 of a rejected hijack with a response of its own. The race detector
// checks this.
func TestStartedBodyWriterHasDroppedResponseToItself(t *testing.T) {
	for _, status := range []string{"501", "204"} {
		t.Run(status, func(t *testing.T) { startedWriterOfDroppedResponse(t, status) })
	}
}

// A body stream that an Expect callback put on the request gives way to
// the upload it accepted. Its Close is the application's code and runs with
// the callback's job, not on the event loop: another stream is served while it
// takes its time.
func TestAcceptedExpectBodyCloseLeavesConnectionServing(t *testing.T) {
	for _, mode := range []string{"streamed", "buffered"} {
		t.Run(mode, func(t *testing.T) {
			entered, gate := make(chan struct{}, 1), make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			other := make(chan struct{})
			server := &fasthttp.Server{
				StreamRequestBody: mode == "streamed",
				ExpectHandler: func(ctx *fasthttp.RequestCtx) int {
					body := struct {
						io.Reader
						io.Closer
					}{strings.NewReader("local"), blockingCloser{entered: entered, gate: gate}}
					ctx.Request.SetBodyStream(body, -1)
					return fasthttp.StatusContinue
				},
				Handler: func(ctx *fasthttp.RequestCtx) {
					if string(ctx.Path()) == "/other" {
						close(other)
					}
				},
			}
			host := newTestServer(t, server, ServerConfig{MaxConcurrentStreams: 2})
			peer := dialRawPeer(t, host.listener.Addr().String())
			writeExpectPost(peer, 1, "/expect")
			if err := peer.framer.WriteData(1, true, []byte("actual")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("ExpectHandler's request body was not closed")
			}
			peer.request(3, "/other", true)
			select {
			case <-other:
			case <-time.After(time.Second):
				release()
				select {
				case <-other:
					t.Fatal("stream 3 ran only after the accepted Expect's request closer returned")
				case <-time.After(2 * time.Second):
					t.Fatal("stream 3 did not run")
				}
			}
		})
	}
}

// A body writer that already runs when its handler returns, started by a
// Read of the handler's, may set a trailer it declared while the connection
// prepares the response: that is the writer's part of the header, and the
// header block is made of the rest and asks for nothing else. That holds where
// the response has no body, where the default Server depends on the header's
// own, and where the default Content-Type is left out. The race detector
// checks it.
func TestStartedBodyWriterSetsTrailerWhileResponseIsPrepared(t *testing.T) {
	for _, mode := range []string{"204", "200", "server-trailer", "zero-length"} {
		t.Run(mode, func(t *testing.T) {
			status, trailer := "200", "Grpc-Status"
			switch mode {
			case "204":
				status = "204"
			case "server-trailer":
				trailer = "Server"
			}
			primed := make(chan error, 1)
			finished := make(chan struct{})
			server := &fasthttp.Server{NoDefaultServerHeader: mode == "server-trailer"}
			server.Handler = func(ctx *fasthttp.RequestCtx) {
				if status == "204" {
					ctx.SetStatusCode(fasthttp.StatusNoContent)
				}
				header := &ctx.Response.Header
				if err := header.AddTrailer(trailer); err != nil {
					primed <- err
					return
				}
				returning := make(chan struct{})
				defer close(returning)
				ctx.Response.SetBodyStreamWriter(func(writer *bufio.Writer) {
					defer close(finished)
					if _, err := writer.WriteString("x"); err != nil || writer.Flush() != nil {
						return
					}
					<-returning
					if mode == "server-trailer" || mode == "zero-length" {
						header.SetCanonical([]byte(trailer), []byte("0"))
					} else {
						header.Set(trailer, "0")
					}
				})
				if mode == "zero-length" {
					header.SetContentLength(0)
				}
				_, err := ctx.Response.BodyStream().Read(make([]byte, 1))
				primed <- err
			}
			host := newTestServer(t, server, ServerConfig{})
			peer := dialRawPeer(t, host.listener.Addr().String())
			peer.request(1, "/", true)
			select {
			case err := <-primed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("could not prime the writer")
			}
			if got := peer.readHeaders(1, isStreamEnd(1)); len(got) == 0 || got[0] != status {
				t.Fatalf("statuses %q, want %s", got, status)
			}
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatal("writer still running")
			}
		})
	}
}

// A response without a body drops its body stream and waits for a writer
// of it that already runs. That writer may be in a Read of the upload, which
// the peer needn't finish before it has the response: the upload is ended for
// its reader first, so that the writer returns and the response goes out.
func TestBodylessResponseEndsUploadForItsBodyWriter(t *testing.T) {
	reading := make(chan struct{})
	primed := make(chan error, 1)
	readDone := make(chan error, 1)
	server := &fasthttp.Server{
		StreamRequestBody: true,
		Handler: func(ctx *fasthttp.RequestCtx) {
			input := ctx.RequestBodyStream()
			ctx.SetStatusCode(fasthttp.StatusNoContent)
			ctx.Response.SetBodyStreamWriter(func(writer *bufio.Writer) {
				if _, err := writer.WriteString("message"); err != nil || writer.Flush() != nil {
					return
				}
				close(reading)
				_, err := io.Copy(writer, input)
				readDone <- err
			})
			_, err := ctx.Response.BodyStream().Read(make([]byte, 1))
			primed <- err
		},
	}
	host, conns := newOwnedTestServer(t, server, ServerConfig{MaxConcurrentStreams: 1})
	peer := dialRawPeer(t, host.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, false, [2]string{":method", "POST"}, [2]string{":scheme", "http"},
		[2]string{":authority", "example.com"}, [2]string{":path", "/"})
	select {
	case err := <-primed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("could not prime the writer")
	}
	select {
	case <-reading:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not reach the request reader")
	}
	select {
	case <-readDone:
	case <-time.After(time.Second):
		var dropping, sent bool
		inspectOwner(t, conn, func(owner *serverConn) {
			if stream := owner.streams[1]; stream != nil {
				dropping = stream.bodyClosing != 0
				sent = stream.responseHeaderSent()
			}
		})
		if err := peer.framer.WriteData(1, true, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-readDone:
			t.Errorf("writer's upload Read needed peer END_STREAM: closing=%v, response sent=%v", dropping, sent)
		case <-time.After(time.Second):
			t.Fatal("writer still waiting after peer END_STREAM")
		}
	}
	if got, reset := streamOutcome(peer, 1); got != "204" || reset != nil {
		t.Fatalf("got %q reset %v, want 204", got, reset)
	}
}

// The pump already runs off the event loop. Closing its response body
// there needn't allocate a function to pass to another goroutine.
func TestResponsePumpCloseAllocations(t *testing.T) {
	var c serverConn
	var ctx fasthttp.RequestCtx
	var reader bytes.Reader
	closeBody := func() {
		ctx.Response.SetBodyStream(&reader, 0)
		if err := c.closeBodyStream(&ctx); err != nil || ctx.Response.IsBodyStream() {
			t.Fatalf("closing the response returned %v, stream still attached: %v", err, ctx.Response.IsBodyStream())
		}
	}
	if n := testing.AllocsPerRun(100, closeBody); n != 0 {
		t.Fatalf("closing the response on its pump took %v allocations, want none", n)
	}
}
