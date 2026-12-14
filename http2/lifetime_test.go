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
