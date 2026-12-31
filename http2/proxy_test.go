package http2

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	stdhttp "net/http"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
)

// A response an HTTP/2 client filled in is relayed to an HTTP/1 client with
// an HTTP/1.1 status line.
func TestProxyHTTP2ResponseToHTTP1Client(t *testing.T) {
	upstream := newTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		_ = ctx.Response.Header.AddTrailer("X-T")
		ctx.Response.Header.Set("X-T", "v")
		ctx.SetBodyString("hello")
	}}, ServerConfig{})
	h2 := &fasthttp.HostClient{Addr: upstream.listener.Addr().String()}
	if err := ConfigureHostClient(h2, ClientConfig{Mode: PriorKnowledge}); err != nil {
		t.Fatalf("ConfigureHostClient() error: %v", err)
	}
	t.Cleanup(h2.CloseIdleConnections)
	front := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		req.SetRequestURI("http://" + upstream.listener.Addr().String() + "/")
		if err := h2.Do(req, &ctx.Response); err != nil {
			ctx.Error(err.Error(), fasthttp.StatusBadGateway)
		}
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- front.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = front.ShutdownWithContext(ctx)
		<-done
	})
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: front\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(bufio.NewReader(client))
	if err != nil {
		t.Fatal(err)
	}
	wire := string(raw)
	if !strings.HasPrefix(wire, "HTTP/1.1 200 OK\r\n") {
		t.Fatalf("status line = %q", wire)
	}
	if !strings.Contains(wire, "Transfer-Encoding: chunked") || !strings.Contains(wire, "\r\nX-T: v\r\n") || !strings.Contains(wire, "hello") {
		t.Fatalf("relayed response = %q", wire)
	}
}

// A request an HTTP/2 server filled in is forwarded to an HTTP/1 upstream with
// an HTTP/1.1 request line.
func TestProxyHTTP2RequestToHTTP1Upstream(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	requestLines := make(chan string, 2)
	go func() {
		for {
			conn, err := upstream.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				requestLines <- strings.TrimRight(line, "\r\n")
				var req fasthttp.Request
				_ = req.Header.Read(reader) // the rest of the header
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
			}()
		}
	}()
	h1 := &fasthttp.HostClient{Addr: upstream.Addr().String()}
	t.Cleanup(h1.CloseIdleConnections)
	s := newTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		if err := h1.Do(&ctx.Request, &ctx.Response); err != nil {
			ctx.Error(err.Error(), fasthttp.StatusBadGateway)
		}
	}}, ServerConfig{})
	resp, err := s.client.Get(s.URL("/x"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	select {
	case line := <-requestLines:
		if line != "GET /x HTTP/1.1" {
			t.Fatalf("upstream saw request line %q", line)
		}
	case <-time.After(time.Second):
		t.Fatal("upstream saw no request")
	}
}

// A form the server parsed before the handler keeps the size it was received
// with: MultipartFormWithLimit applies its limit to it, over HTTP/2 as over
// HTTP/1.
func TestPreParsedMultipartFormKeepsItsLimit(t *testing.T) {
	contentType, payload := multipartFormBody(t)
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("StreamRequestBody=%v", streaming), func(t *testing.T) {
			testServer := newTestServer(t, &fasthttp.Server{
				StreamRequestBody: streaming,
				Handler: func(ctx *fasthttp.RequestCtx) {
					limit := len(payload)
					if string(ctx.Path()) == "/short" {
						limit--
					}
					switch _, err := ctx.Request.MultipartFormWithLimit(limit); {
					case errors.Is(err, fasthttp.ErrBodyTooLarge):
						ctx.SetStatusCode(fasthttp.StatusRequestEntityTooLarge)
					case err != nil:
						ctx.Error(err.Error(), fasthttp.StatusInternalServerError)
					}
				},
			}, ServerConfig{})
			for name, client := range map[string]*stdhttp.Client{"HTTP/1": http1Client(t), "HTTP/2": testServer.client} {
				short := postMultipart(t, client, testServer.URL("/short"), contentType, payload)
				exact := postMultipart(t, client, testServer.URL("/exact"), contentType, payload)
				if short.status != fasthttp.StatusRequestEntityTooLarge || exact.status != fasthttp.StatusOK {
					t.Errorf("%s: a %d-byte form got %d with a limit one byte short and %d with the limit itself, want 413 and 200",
						name, len(payload), short.status, exact.status)
				}
			}
		})
	}
}

// A form with a boundary that mime/multipart reads and can't write again
// isn't parsed before the handler: the request would be written from the
// form, which fails with that boundary, and its body would read as the
// error's text. It reaches the handler as it came, over HTTP/2 as over HTTP/1.
func TestMultipartFormWithUnwritableBoundaryReachesTheHandlerAsItCame(t *testing.T) {
	const (
		contentType = `multipart/form-data; boundary="foo;bar"`
		body        = "--foo;bar\r\nContent-Disposition: form-data; name=k\r\n\r\nv\r\n--foo;bar--\r\n"
	)
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("StreamRequestBody=%v", streaming), func(t *testing.T) {
			testServer := newTestServer(t, &fasthttp.Server{
				StreamRequestBody: streaming,
				Handler: func(ctx *fasthttp.RequestCtx) {
					if stream := ctx.RequestBodyStream(); stream != nil {
						data, _ := io.ReadAll(stream)
						ctx.SetBody(data)
						return
					}
					ctx.SetBody(ctx.PostBody())
				},
			}, ServerConfig{})
			for name, client := range map[string]*stdhttp.Client{"HTTP/1": http1Client(t), "HTTP/2": testServer.client} {
				if got := postMultipart(t, client, testServer.URL("/"), contentType, []byte(body)); got.status != 200 || got.body != body {
					t.Errorf("%s: the handler read %q with status %d, want the form as it was sent", name, got.body, got.status)
				}
			}
		})
	}
}

// A message received over HTTP/2 can have a declared length and trailers
// both. Written as HTTP/1, as a proxy writes a request upstream or a response
// back to its client, it keeps the trailers, also when its body is streamed:
// chunked, since HTTP/1 has a trailer section after a chunked body only.
func TestMessageReceivedWithTrailersIsWrittenWithThemAsHTTP1(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed=%v", streaming), func(t *testing.T) {
			requests := make(chan string, 1)
			testServer := newTestServer(t, &fasthttp.Server{
				StreamRequestBody: streaming,
				Handler: func(ctx *fasthttp.RequestCtx) {
					requests <- ctx.Request.String()
					_ = ctx.Response.Header.AddTrailer("X-Output")
					ctx.Response.Header.Set("X-Output", "after")
					ctx.SetBodyString("ok")
				},
			}, ServerConfig{})
			client := newPriorKnowledgeHostClient(t, testServer.listener.Addr().String())
			client.StreamResponseBody = streaming
			var req fasthttp.Request
			req.SetRequestURI(testServer.URL("/"))
			req.Header.SetMethod(fasthttp.MethodPost)
			req.SetBodyString("hi")
			_ = req.Header.AddTrailer("X-Input")
			req.Header.Set("X-Input", "before")
			var resp fasthttp.Response
			if err := client.DoTimeout(&req, &resp, 3*time.Second); err != nil {
				t.Fatal(err)
			}
			if got := <-requests; !strings.HasSuffix(got, "\r\n\r\n2\r\nhi\r\n0\r\nX-Input: before\r\n\r\n") {
				t.Errorf("the request is written as %q, want its trailer after a chunked body", got)
			}
			if got := resp.String(); !strings.HasSuffix(got, "\r\n\r\n2\r\nok\r\n0\r\nX-Output: after\r\n\r\n") {
				t.Errorf("the response is written as %q, want its trailer after a chunked body", got)
			}
		})
	}
}

// A response received over HTTP/2 says so by both of its accessors, as a
// request the server received does.
func TestClientResponseReportsItsProtocol(t *testing.T) {
	type version struct {
		protocol string
		isHTTP11 bool
	}
	requests := make(chan version, 1)
	testServer := newTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		var copied fasthttp.RequestHeader
		ctx.Request.Header.CopyTo(&copied)
		requests <- version{string(copied.Protocol()), copied.IsHTTP11()}
		if line := copied.String(); !strings.HasPrefix(line, "GET / HTTP/1.1\r\n") {
			t.Errorf("a copy of the received request serializes as %q", line)
		}
		ctx.SetBodyString("ok")
	}}, ServerConfig{})
	client := newPriorKnowledgeHostClient(t, testServer.listener.Addr().String())
	var req fasthttp.Request
	var resp fasthttp.Response
	req.SetRequestURI(testServer.URL("/"))
	if err := client.DoTimeout(&req, &resp, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := <-requests; got != (version{protocol: "HTTP/2"}) {
		t.Errorf("the request has Protocol() = %q with IsHTTP11() = %v, want HTTP/2 and false", got.protocol, got.isHTTP11)
	}
	var swapped fasthttp.ResponseHeader
	resp.Header.Swap(&swapped)
	if line := swapped.String(); !strings.HasPrefix(line, "HTTP/1.1 200 OK\r\n") {
		t.Errorf("the received response after Swap serializes as %q", line)
	}
	if got := string(swapped.Protocol()); got != "HTTP/2" || swapped.IsHTTP11() {
		t.Errorf("the response has Protocol() = %q with IsHTTP11() = %v, want HTTP/2 and false", got, swapped.IsHTTP11())
	}
}

// A Connection field nominates under any spelling of its name: with names
// that aren't normalized, a message read from HTTP/1 with a lowercase
// `connection` goes on without the trailer it nominates, both ways.
func TestTrailersConnectionNominatesInAnyCaseStayBehind(t *testing.T) {
	const fields = "connection: x-local\r\nTransfer-Encoding: chunked\r\nTrailer: X-Local, X-Keep\r\n\r\n2\r\nhi\r\n0\r\nX-Local: here\r\nX-Keep: yes\r\n\r\n"
	check := func(kind string, local, keep []byte) {
		if string(keep) != "yes" {
			t.Errorf("%s lost X-Keep: %q", kind, keep)
		}
		if len(local) > 0 {
			t.Errorf("%s retained X-Local: %s", kind, local)
		}
	}
	s := newTestServer(t, &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		check("request", ctx.Request.Header.PeekTrailer("X-Local"), ctx.Request.Header.PeekTrailer("X-Keep"))
		var upstream fasthttp.Response
		upstream.Header.DisableNormalizing()
		if err := upstream.Read(bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\n" + fields))); err != nil {
			t.Error(err)
			return
		}
		upstream.CopyTo(&ctx.Response)
	}}, ServerConfig{})
	hc := newPriorKnowledgeHostClient(t, s.listener.Addr().String())
	var req fasthttp.Request
	req.Header.DisableNormalizing()
	if err := req.Read(bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: example.org\r\n" + fields))); err != nil {
		t.Fatal(err)
	}
	var resp fasthttp.Response
	if err := hc.DoTimeout(&req, &resp, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	check("response", resp.Header.PeekTrailer("X-Local"), resp.Header.PeekTrailer("X-Keep"))
}
