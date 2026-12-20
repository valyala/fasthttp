package fasthttp

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/valyala/fasthttp/fasthttputil"
)

func TestResponseStreamBodyIf(t *testing.T) {
	t.Parallel()

	const next = "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nnext"

	tests := []struct {
		name string
		wire string
		body string
		// trailer is the value of the Foo trailer.
		trailer string
		// lengths are the content lengths StreamBodyIf is called with.
		lengths []int
	}{
		{
			name:    "fixed length",
			wire:    "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\n123456789" + next,
			body:    "123456789",
			lengths: []int{9},
		},
		{
			name: "chunked with trailer",
			wire: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: Foo\r\n\r\n" +
				"9\r\n123456789\r\n0\r\nFoo: bar\r\n\r\n" + next,
			body:    "123456789",
			trailer: "bar",
			lengths: []int{-1},
		},
		{
			name:    "close delimited",
			wire:    "HTTP/1.1 200 OK\r\n\r\n123456789",
			body:    "123456789",
			lengths: []int{-2},
		},
		{
			name: "no body",
			wire: "HTTP/1.1 204 No Content\r\n\r\n" + next,
		},
	}

	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				t.Parallel()

				var resp Response
				resp.StreamBody = true
				var lengths []int
				resp.StreamBodyIf = func(header *ResponseHeader) bool {
					lengths = append(lengths, header.ContentLength())
					return stream
				}
				br := bufio.NewReader(strings.NewReader(tc.wire))
				if err := resp.Read(br); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !slices.Equal(lengths, tc.lengths) {
					t.Fatalf("StreamBodyIf called with content lengths %v, want %v", lengths, tc.lengths)
				}
				if want := stream && tc.body != ""; resp.IsBodyStream() != want {
					t.Fatalf("unexpected IsBodyStream %t, want %t", resp.IsBodyStream(), want)
				}
				if body := string(resp.Body()); body != tc.body {
					t.Fatalf("unexpected body %q, want %q", body, tc.body)
				}
				if trailer := string(resp.Header.Peek("Foo")); trailer != tc.trailer {
					t.Errorf("unexpected trailer %q, want %q", trailer, tc.trailer)
				}

				if !strings.HasSuffix(tc.wire, next) {
					return
				}
				var nextResp Response
				if err := nextResp.Read(br); err != nil {
					t.Fatalf("cannot read the next response: %v", err)
				}
				if body := string(nextResp.Body()); body != "next" {
					t.Fatalf("unexpected next body %q", body)
				}
			})
		}
	}
}

func TestResponseStreamBodyIfMaxBodySize(t *testing.T) {
	t.Parallel()

	for _, stream := range []bool{false, true} {
		var resp Response
		resp.StreamBody = true
		resp.StreamBodyIf = func(*ResponseHeader) bool { return stream }
		br := bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\n123456789"))
		err := resp.ReadLimitBody(br, 8)
		if tooLarge := errors.Is(err, ErrBodyTooLarge); tooLarge == stream {
			t.Errorf("stream=%t: unexpected error %v", stream, err)
		}
	}
}

func TestResponseStreamBodyIfReset(t *testing.T) {
	t.Parallel()

	streamBodyIf := func(*ResponseHeader) bool { return true }

	var resp, dst Response
	resp.StreamBodyIf = streamBodyIf
	resp.CopyTo(&dst)
	if dst.StreamBodyIf != nil {
		t.Error("CopyTo copied StreamBodyIf")
	}
	resp.Reset()
	if resp.StreamBodyIf != nil {
		t.Error("Reset kept StreamBodyIf")
	}

	// With KeepHeadersOnError, FS resets the response without Reset.
	var ctx RequestCtx
	ctx.Init(&Request{}, nil, TestLogger{t: t})
	ctx.Request.SetRequestURI("/missing")
	ctx.Response.StreamBodyIf = streamBodyIf
	(&FS{FS: fstest.MapFS{}, KeepHeadersOnError: true, SkipCache: true}).NewRequestHandler()(&ctx)
	if ctx.Response.StatusCode() != StatusNotFound || ctx.Response.StreamBodyIf != nil {
		t.Errorf("an FS error kept StreamBodyIf, status code %d", ctx.Response.StatusCode())
	}
}

func TestClientStreamBodyIf(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	t.Cleanup(func() { _ = ln.Close() })
	s := &Server{Handler: func(ctx *RequestCtx) {
		if string(ctx.Path()) == "/redirect" {
			ctx.Redirect("/", StatusFound)
			return
		}
		ctx.SetBodyString("123456789")
	}}
	go s.Serve(ln) //nolint:errcheck

	type client interface {
		Do(req *Request, resp *Response) error
		DoTimeout(req *Request, resp *Response, timeout time.Duration) error
		DoDeadline(req *Request, resp *Response, deadline time.Time) error
		DoRedirects(req *Request, resp *Response, maxRedirectsCount int) error
	}
	// The ways to enable streaming.
	clients := []struct {
		newClient  func(dial DialFunc) client
		name       string
		streamBody bool
	}{
		{
			name:       "Response.StreamBody",
			newClient:  func(dial DialFunc) client { return &HostClient{Addr: "example.com:80", Dial: dial} },
			streamBody: true,
		},
		{
			name: "HostClient.StreamResponseBody",
			newClient: func(dial DialFunc) client {
				return &HostClient{Addr: "example.com:80", Dial: dial, StreamResponseBody: true}
			},
		},
		{
			name:      "Client.StreamResponseBody",
			newClient: func(dial DialFunc) client { return &Client{Dial: dial, StreamResponseBody: true} },
		},
	}
	methods := []struct {
		do    func(c client, req *Request, resp *Response) error
		name  string
		path  string
		calls int
	}{
		{name: "Do", path: "/", calls: 1, do: func(c client, req *Request, resp *Response) error {
			return c.Do(req, resp)
		}},
		{name: "DoTimeout", path: "/", calls: 1, do: func(c client, req *Request, resp *Response) error {
			return c.DoTimeout(req, resp, testTimeout(5*time.Second))
		}},
		{name: "DoDeadline", path: "/", calls: 1, do: func(c client, req *Request, resp *Response) error {
			return c.DoDeadline(req, resp, time.Now().Add(testTimeout(5*time.Second)))
		}},
		{name: "DoRedirects", path: "/redirect", calls: 2, do: func(c client, req *Request, resp *Response) error {
			return c.DoRedirects(req, resp, 1)
		}},
	}

	for _, tc := range clients {
		for _, method := range methods {
			t.Run(tc.name+"/"+method.name, func(t *testing.T) {
				t.Parallel()

				var dials atomic.Int32
				c := tc.newClient(func(string) (net.Conn, error) {
					dials.Add(1)
					return ln.Dial()
				})

				// All responses use one connection, whether they are streamed or not.
				for _, stream := range []bool{false, true, false} {
					var req Request
					req.SetRequestURI("http://example.com" + method.path)
					var resp Response
					resp.StreamBody = tc.streamBody
					calls := 0
					resp.StreamBodyIf = func(*ResponseHeader) bool {
						calls++
						return stream
					}
					if err := method.do(c, &req, &resp); err != nil {
						t.Fatalf("stream=%t: unexpected error: %v", stream, err)
					}
					if calls != method.calls {
						t.Fatalf("stream=%t: StreamBodyIf called %d times, want %d", stream, calls, method.calls)
					}
					if resp.IsBodyStream() != stream {
						t.Fatalf("stream=%t: unexpected IsBodyStream %t", stream, resp.IsBodyStream())
					}
					// Body reads a body stream to the end and closes it.
					if body := string(resp.Body()); body != "123456789" {
						t.Fatalf("stream=%t: unexpected body %q", stream, body)
					}
				}
				if got := dials.Load(); got != 1 {
					t.Fatalf("the connection was not reused: got %d dials", got)
				}
			})
		}
	}
}
