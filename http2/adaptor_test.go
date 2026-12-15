package http2

import (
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
// before it returns: a response without a body ends with its header block,
// and a reset ends any. The RequestCtx then serves the connection's next
// request while the first handler still reads its own: the body, and the
// values of its context.
func TestAdaptedRequestOutlivesItsStream(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reset  bool
	}{
		{name: "a response without a body", status: stdhttp.StatusNoContent},
		{name: "a reset stream", status: stdhttp.StatusOK, reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flushed := make(chan struct{})
			streamOver := make(chan struct{})
			secondRunning := make(chan struct{})
			firstDone := make(chan struct{})
			type seen struct {
				body  string
				value any
			}
			first := make(chan seen, 1)
			adapted := fasthttpadaptor.NewFastHTTPHandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				if r.URL.Path != "/first" {
					close(secondRunning)
					<-firstDone
					return
				}
				defer close(firstDone)
				w.WriteHeader(tc.status)
				w.(stdhttp.Flusher).Flush() //nolint:forcetypeassert
				close(flushed)
				if tc.reset {
					// The pump sees the reset once a Read of it returns, and
					// closes the body then: the write that follows fails.
					<-streamOver
					for range 1000 {
						if _, err := w.Write([]byte("more")); err != nil {
							break
						}
						time.Sleep(time.Millisecond)
					}
				}
				<-secondRunning
				body, _ := io.ReadAll(r.Body)
				first <- seen{body: string(body), value: r.Context().Value("path")}
			})
			testServer := newTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("path", string(ctx.Path()))
				adapted(ctx)
			}}, ServerConfig{})
			peer := dialRawPeer(t, testServer.listener.Addr().String())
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
			if tc.reset {
				if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
					t.Fatal(err)
				}
				close(streamOver)
				// The server is done with the stream once its handler's
				// writes fail and it has answered a PING after that.
				select {
				case <-firstDone:
					t.Fatal("the first handler returned early")
				case <-time.After(50 * time.Millisecond):
				}
				if err := peer.framer.WritePing(false, [8]byte{1}); err != nil {
					t.Fatal(err)
				}
				peer.readHeaders(0, isPingAck)
			} else if status, reset := streamOutcome(peer, 1); status != "204" || reset != nil {
				t.Fatalf("first stream: status %q, reset %v", status, reset)
			}
			post(3, "/second", "two")
			select {
			case got := <-first:
				if got.body != "one" || got.value != "/first" {
					t.Fatalf("with the next request being served, the first handler read the body %q and the context value %v; want its own: \"one\" and \"/first\"",
						got.body, got.value)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the first handler didn't read its request")
			}
			if status, reset := streamOutcome(peer, 3); status != "200" || reset != nil {
				t.Fatalf("second stream: status %q, reset %v", status, reset)
			}
		})
	}
}
