package http2

import (
	"bufio"
	"errors"
	"io"
	stdhttp "net/http"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
	xhttp2 "golang.org/x/net/http2"
)

// A net/http handler can't hijack a multiplexed connection; the adaptor
// reports that instead of handing out the shared connection.
func TestAdaptorHijackOverHTTP2(t *testing.T) {
	handler := fasthttpadaptor.NewFastHTTPHandler(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		hijacker, ok := w.(stdhttp.Hijacker)
		if !ok {
			stdhttp.Error(w, "not a Hijacker", stdhttp.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if conn != nil {
			_ = conn.Close()
			stdhttp.Error(w, "hijack handed out a connection", stdhttp.StatusInternalServerError)
			return
		}
		if !errors.Is(err, stdhttp.ErrNotSupported) {
			stdhttp.Error(w, "unexpected error: "+err.Error(), stdhttp.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "not hijacked")
	}))
	s := newTestServer(t, &fasthttp.Server{Handler: handler}, ServerConfig{})
	for range 2 {
		resp, err := s.client.Get(s.URL("/"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "not hijacked" {
			t.Fatalf("status %d body %q", resp.StatusCode, body)
		}
	}
}

// An adapted handler keeps running after Flush, and its stream can be over
// before it returns: a reset ends it. The RequestCtx then serves the
// connection's next request while the first handler still reads its own:
// the body, and the values of its context, of which one that is a part of
// the request reads as it did at the Flush. What the request no longer owns
// isn't returned: the RequestCtx itself is nil under RequestCtxKey.
func TestAdaptedRequestOutlivesItsStream(t *testing.T) {
	flushed := make(chan struct{})
	streamOver := make(chan struct{})
	writeFailed := make(chan struct{})
	secondRunning := make(chan struct{})
	firstDone := make(chan struct{})
	type seen struct {
		body, borrowed string
		value          any
		requestCtx     any
	}
	first := make(chan seen, 1)
	adapted := fasthttpadaptor.NewFastHTTPHandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.URL.Path != "/first" {
			close(secondRunning)
			<-firstDone
			return
		}
		defer close(firstDone)
		w.WriteHeader(stdhttp.StatusOK)
		w.(stdhttp.Flusher).Flush() //nolint:forcetypeassert
		close(flushed)
		// The pump sees the reset once a Read of it returns, and closes
		// the body then: the write that follows fails.
		<-streamOver
		for range 5000 {
			if _, err := w.Write([]byte("more")); err != nil {
				close(writeFailed)
				break
			}
			time.Sleep(time.Millisecond)
		}
		<-secondRunning
		ctx := r.Context()
		body, _ := io.ReadAll(r.Body)
		borrowed, _ := ctx.Value("body").([]byte)
		first <- seen{
			body: string(body), borrowed: string(borrowed),
			value: ctx.Value("path"), requestCtx: ctx.Value(fasthttpadaptor.RequestCtxKey),
		}
	})
	testServer, conns := newOwnedTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue("path", string(ctx.Path()))
		// A part of the request, whose storage is the RequestCtx's.
		ctx.SetUserValue("body", ctx.PostBody())
		adapted(ctx)
	}}, ServerConfig{})
	peer := dialRawPeer(t, testServer.listener.Addr().String())
	conn := <-conns
	post := func(id uint32, path, body string) {
		peer.writeHeaders(id, false,
			[2]string{":method", "POST"}, [2]string{":scheme", "http"},
			[2]string{":authority", "example.com"}, [2]string{":path", path},
		)
		if err := peer.framer.WriteData(id, true, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	post(1, "/first", "one")
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush didn't return")
	}
	if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	close(streamOver)
	// The pump has closed the body once the handler's write fails.
	select {
	case <-writeFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler's writes to the reset stream didn't fail")
	}
	// The connection is done with the request, and its RequestCtx is
	// released, once nothing runs for it any more.
	waitUntil(t, "the first request's release", func() bool { return runningJobsOf(t, conn) == 0 })
	select {
	case <-firstDone:
		t.Fatal("the first handler returned early")
	default:
	}
	post(3, "/second", "two")
	select {
	case got := <-first:
		if got.body != "one" || got.borrowed != "one" || got.value != "/first" || got.requestCtx != nil {
			t.Fatalf("with the next request being served, the first handler read the body %q, the context values %q and %v, and RequestCtxKey %v; want its own: \"one\", \"one\", \"/first\", and no RequestCtx",
				got.body, got.borrowed, got.value, got.requestCtx)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first handler didn't read its request")
	}
	if status, reset := streamOutcome(peer, 3); status != "200" || reset != nil {
		t.Fatalf("second stream: status %q, reset %v", status, reset)
	}
}

// A response without a body ends with its header block, which goes out when
// an adapted handler calls Flush, as it does over HTTP/1. The server then
// cancels the handler's context and waits for the handler, as it does there:
// the request keeps its place on the connection until the handler returns.
func TestAdaptedBodilessResponseIsFlushedAheadOfItsHandler(t *testing.T) {
	flushed, sent := make(chan struct{}), make(chan struct{})
	cancelled := make(chan bool, 1)
	adapted := fasthttpadaptor.NewFastHTTPHandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusNoContent)
		w.(stdhttp.Flusher).Flush() //nolint:forcetypeassert
		close(flushed)
		<-sent
		select {
		case <-r.Context().Done():
			cancelled <- true
		case <-time.After(5 * time.Second):
			cancelled <- false
		}
	})
	testServer, conns := newOwnedTestServer(t, &fasthttp.Server{Handler: adapted}, ServerConfig{})
	peer := dialRawPeer(t, testServer.listener.Addr().String())
	conn := <-conns
	peer.writeHeaders(1, true,
		[2]string{":method", "GET"}, [2]string{":scheme", "http"},
		[2]string{":authority", "example.com"}, [2]string{":path", "/"},
	)
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush didn't return")
	}
	if status, reset := streamOutcome(peer, 1); status != "204" || reset != nil {
		t.Fatalf("with the handler still running: status %q, reset %v; want the 204 it flushed", status, reset)
	}
	if runningJobsOf(t, conn) == 0 {
		t.Fatal("the request gave up its place with its handler still running")
	}
	close(sent)
	if !<-cancelled {
		t.Fatal("the handler's context wasn't cancelled once the response was sent")
	}
	waitUntil(t, "the request's release", func() bool { return runningJobsOf(t, conn) == 0 })
}

// A net/http handler's TrailerPrefix fields become trailers when the handler
// returns, which the adaptor learns at the end of the body: later than the
// header block, which has no Trailer field for them. They still end the
// stream, as they follow the last chunk over HTTP/1. A Trailer announcement
// is known with the header block.
func TestAdaptedTrailerPrefixFieldsEndTheStream(t *testing.T) {
	for _, variant := range []string{"announced", "prefix set before Flush", "prefix set after Flush", "prefix on a body that isn't flushed"} {
		t.Run(variant, func(t *testing.T) {
			handler := fasthttpadaptor.NewFastHTTPHandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
				switch variant {
				case "announced":
					w.Header().Set("Trailer", "X-Result")
				case "prefix set before Flush", "prefix on a body that isn't flushed":
					w.Header().Set(stdhttp.TrailerPrefix+"X-Result", "complete")
				}
				_, _ = io.WriteString(w, "o")
				if variant != "prefix on a body that isn't flushed" {
					w.(stdhttp.Flusher).Flush() //nolint:forcetypeassert
				}
				_, _ = io.WriteString(w, "k")
				switch variant {
				case "announced":
					w.Header().Set("X-Result", "complete")
				case "prefix set after Flush":
					w.Header().Set(stdhttp.TrailerPrefix+"X-Result", "complete")
				}
			})
			testServer := newTestServer(t, &fasthttp.Server{Handler: handler}, ServerConfig{})
			resp, err := testServer.client.Get(testServer.URL("/"))
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || string(body) != "ok" {
				t.Fatalf("body = %q, %v", body, err)
			}
			if got := resp.Trailer.Get("X-Result"); got != "complete" {
				t.Fatalf("trailer X-Result = %q, want the handler's: \"complete\"", got)
			}
		})
	}
}

// The same goes for a body writer of fasthttp's own that declares a trailer
// while it runs.
func TestTrailerDeclaredByTheBodyWriterEndsTheStream(t *testing.T) {
	testServer := newTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
			_, _ = w.WriteString("ok")
			_ = w.Flush()
			if err := ctx.Response.Header.AddTrailer("X-Result"); err != nil {
				t.Error(err)
			}
			ctx.Response.Header.Set("X-Result", "complete")
		})
	}}, ServerConfig{})
	resp, err := testServer.client.Get(testServer.URL("/"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "ok" {
		t.Fatalf("body = %q, %v", body, err)
	}
	if got := resp.Trailer.Get("X-Result"); got != "complete" {
		t.Fatalf("trailer X-Result = %q, want the writer's: \"complete\"", got)
	}
}

// A stream has no connection of its own to set a deadline on. The adaptor
// reports that as net/http does, with the error http.ResponseController's
// callers look for, like the Hijack it can't do either.
func TestAdaptedDeadlinesAreNotSupportedOverHTTP2(t *testing.T) {
	results := make(chan [2]error, 1)
	handler := fasthttpadaptor.NewFastHTTPHandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		controller := stdhttp.NewResponseController(w)
		results <- [2]error{
			controller.SetReadDeadline(time.Now().Add(time.Minute)),
			controller.SetWriteDeadline(time.Now().Add(time.Minute)),
		}
	})
	testServer := newTestServer(t, &fasthttp.Server{Handler: handler}, ServerConfig{})
	resp, err := testServer.client.Get(testServer.URL("/"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	got := <-results
	if !errors.Is(got[0], stdhttp.ErrNotSupported) || !errors.Is(got[1], stdhttp.ErrNotSupported) {
		t.Fatalf("SetReadDeadline() = %v, SetWriteDeadline() = %v; want http.ErrNotSupported from both", got[0], got[1])
	}
}

// A trailer that is declared once the header block is out follows the body
// with the value it is given. The field of that name which the header
// section had went out with the block and stays there: it isn't sent again
// with the trailers, as it isn't over HTTP/1.
func TestLateTrailerLeavesTheHeaderFieldOfItsNameWhereItWent(t *testing.T) {
	handler := fasthttpadaptor.NewFastHTTPHandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.Header().Set("X-Both", "early")
		w.(stdhttp.Flusher).Flush() //nolint:forcetypeassert
		_, _ = io.WriteString(w, "ok")
		w.Header().Set(stdhttp.TrailerPrefix+"X-Both", "late")
	})
	testServer := newTestServer(t, &fasthttp.Server{Handler: handler}, ServerConfig{})
	resp, err := testServer.client.Get(testServer.URL("/"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "ok" {
		t.Fatalf("body = %q, %v", body, err)
	}
	if header, trailer := resp.Header.Values("X-Both"), resp.Trailer.Values("X-Both"); len(header) != 1 || header[0] != "early" || len(trailer) != 1 || trailer[0] != "late" {
		t.Fatalf("X-Both: header %q, trailer %q; want \"early\" in the one and \"late\" in the other", header, trailer)
	}
}
