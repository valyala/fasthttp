package http2

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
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
