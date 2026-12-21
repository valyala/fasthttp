package fasthttpadaptor

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

func TestNewFastHTTPHandler(t *testing.T) {
	t.Parallel()

	expectedMethod := fasthttp.MethodPost
	expectedProto := "HTTP/1.1"
	expectedProtoMajor := 1
	expectedProtoMinor := 1
	expectedRequestURI := "/foo/bar?baz=123"
	expectedBody := "<!doctype html><html>"
	expectedContentLength := len(expectedBody)
	expectedHost := "foobar.com"
	expectedRemoteAddr := "1.2.3.4:6789"
	expectedHeader := map[string]string{
		"Foo-Bar":         "baz",
		"Abc":             "defg",
		"XXX-Remote-Addr": "123.43.4543.345",
	}
	expectedURL, err := url.ParseRequestURI(expectedRequestURI)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expectedContextKey := "contextKey"
	expectedContextValue := "contextValue"
	expectedContentType := "text/html; charset=utf-8"

	callsCount := 0
	nethttpH := func(w http.ResponseWriter, r *http.Request) {
		callsCount++
		if r.Method != expectedMethod {
			t.Fatalf("unexpected method %q. Expecting %q", r.Method, expectedMethod)
		}
		if r.Proto != expectedProto {
			t.Fatalf("unexpected proto %q. Expecting %q", r.Proto, expectedProto)
		}
		if r.ProtoMajor != expectedProtoMajor {
			t.Fatalf("unexpected protoMajor %d. Expecting %d", r.ProtoMajor, expectedProtoMajor)
		}
		if r.ProtoMinor != expectedProtoMinor {
			t.Fatalf("unexpected protoMinor %d. Expecting %d", r.ProtoMinor, expectedProtoMinor)
		}
		if r.RequestURI != expectedRequestURI {
			t.Fatalf("unexpected requestURI %q. Expecting %q", r.RequestURI, expectedRequestURI)
		}
		if r.ContentLength != int64(expectedContentLength) {
			t.Fatalf("unexpected contentLength %d. Expecting %d", r.ContentLength, expectedContentLength)
		}
		if len(r.TransferEncoding) != 0 {
			t.Fatalf("unexpected transferEncoding %q. Expecting []", r.TransferEncoding)
		}
		if r.Host != expectedHost {
			t.Fatalf("unexpected host %q. Expecting %q", r.Host, expectedHost)
		}
		if r.RemoteAddr != expectedRemoteAddr {
			t.Fatalf("unexpected remoteAddr %q. Expecting %q", r.RemoteAddr, expectedRemoteAddr)
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			t.Fatalf("unexpected error when reading request body: %v", err)
		}
		if string(body) != expectedBody {
			t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
		}
		if !reflect.DeepEqual(r.URL, expectedURL) {
			t.Fatalf("unexpected URL: %#v. Expecting %#v", r.URL, expectedURL)
		}
		if r.Context().Value(expectedContextKey) != expectedContextValue {
			t.Fatalf("unexpected context value for key %q. Expecting %q", expectedContextKey, expectedContextValue)
		}

		for k, expectedV := range expectedHeader {
			v := r.Header.Get(k)
			if v != expectedV {
				t.Fatalf("unexpected header value %q for key %q. Expecting %q", v, k, expectedV)
			}
		}

		w.Header().Set("Header1", "value1")
		w.Header().Set("Header2", "value2")
		w.WriteHeader(http.StatusBadRequest)
		if _, err := w.Write(body); err != nil {
			t.Fatalf("unexpected error when writing response body: %v", err)
		}
	}
	fasthttpH := NewFastHTTPHandler(http.HandlerFunc(nethttpH))
	fasthttpH = setContextValueMiddleware(fasthttpH, expectedContextKey, expectedContextValue)

	var ctx fasthttp.RequestCtx
	var req fasthttp.Request

	req.Header.SetMethod(expectedMethod)
	req.SetRequestURI(expectedRequestURI)
	req.Header.SetHost(expectedHost)
	if _, err := req.BodyWriter().Write([]byte(expectedBody)); err != nil {
		t.Fatalf("unexpected error when writing request body: %v", err)
	}
	for k, v := range expectedHeader {
		req.Header.Set(k, v)
	}

	remoteAddr, err := net.ResolveTCPAddr("tcp", expectedRemoteAddr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ctx.Init(&req, remoteAddr, nil)

	fasthttpH(&ctx)

	if callsCount != 1 {
		t.Fatalf("unexpected callsCount: %d. Expecting 1", callsCount)
	}

	resp := &ctx.Response
	if resp.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("unexpected statusCode: %d. Expecting %d", resp.StatusCode(), fasthttp.StatusBadRequest)
	}
	if string(resp.Header.Peek("Header1")) != "value1" {
		t.Fatalf("unexpected header value: %q. Expecting %q", resp.Header.Peek("Header1"), "value1")
	}
	if string(resp.Header.Peek("Header2")) != "value2" {
		t.Fatalf("unexpected header value: %q. Expecting %q", resp.Header.Peek("Header2"), "value2")
	}
	if string(resp.Body()) != expectedBody {
		t.Fatalf("unexpected response body %q. Expecting %q", resp.Body(), expectedBody)
	}
	if string(resp.Header.Peek("Content-Type")) != expectedContentType {
		t.Fatalf("unexpected response content-type %q. Expecting %q", string(resp.Header.Peek("Content-Type")), expectedContentType)
	}
}

func TestNewFastHTTPHandlerRemovesMultipartFiles(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.Header.SetContentType("multipart/form-data; boundary=test")
	ctx.Request.SetBodyString("--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"upload\"\r\n\r\ndata\r\n--test--\r\n")

	var form *multipart.Form
	NewFastHTTPHandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(0); err != nil {
			t.Errorf("parse multipart form: %v", err)
			return
		}
		form = r.MultipartForm
	})(&ctx)
	if form == nil {
		t.Fatal("handler did not parse the upload")
	}
	t.Cleanup(func() { _ = form.RemoveAll() })
	file, err := form.File["file"][0].Open()
	if err == nil {
		_ = file.Close()
		t.Fatal("temporary upload still exists after the handler returned")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opening removed upload: %v", err)
	}
}

func TestNewFastHTTPHandlerWithCookies(t *testing.T) {
	expectedMethod := fasthttp.MethodPost
	expectedRequestURI := "/foo/bar?baz=123"
	expectedHost := "foobar.com"
	expectedRemoteAddr := "1.2.3.4:6789"

	var ctx fasthttp.RequestCtx
	var req fasthttp.Request

	req.Header.SetMethod(expectedMethod)
	req.SetRequestURI(expectedRequestURI)
	req.Header.SetHost(expectedHost)
	req.Header.SetCookie("cookieOne", "valueCookieOne")
	req.Header.SetCookie("cookieTwo", "valueCookieTwo")

	remoteAddr, err := net.ResolveTCPAddr("tcp", expectedRemoteAddr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ctx.Init(&req, remoteAddr, nil)

	nethttpH := func(w http.ResponseWriter, r *http.Request) {
		// real handler warped by middleware, in this example do nothing
	}
	fasthttpH := NewFastHTTPHandler(http.HandlerFunc(nethttpH))

	netMiddleware := func(_ http.ResponseWriter, r *http.Request) {
		// assume middleware do some change on r, such as reset header's host
		r.Header.Set("Host", "example.com")
		// convert ctx again in case request may modify by middleware
		ctx.Request.Header.Set("Host", r.Header.Get("Host"))
		// since cookies of r are not changed, expect "cookieOne=valueCookieOne"
		cookie, _ := r.Cookie("cookieOne")
		if err != nil {
			// will error, but if line 172 is commented, then no error will happen
			t.Errorf("should not error")
		}
		if cookie.Value != "valueCookieOne" {
			t.Errorf("cookie error, expect %s, find %s", "valueCookieOne", cookie.Value)
		}
		// instead of using responseWriter and r, use ctx again, like what have done in fiber
		fasthttpH(&ctx)
	}
	fastMiddleware := NewFastHTTPHandler(http.HandlerFunc(netMiddleware))
	fastMiddleware(&ctx)
}

func setContextValueMiddleware(next fasthttp.RequestHandler, key string, value any) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue(key, value)
		next(ctx)
	}
}

func TestHijack(t *testing.T) {
	t.Parallel()

	nethttpH := func(w http.ResponseWriter, r *http.Request) {
		if f, ok := w.(http.Hijacker); !ok {
			t.Errorf("expected http.ResponseWriter to implement http.Hijacker")
		} else {
			if _, err := w.Write([]byte("foo")); err != nil {
				t.Error(err)
			}

			if c, rw, err := f.Hijack(); err != nil {
				t.Error(err)
			} else {
				if n, err := w.Write([]byte("late")); n != 4 || err != nil {
					t.Errorf("Write after Hijack = (%d, %v), want (4, nil)", n, err)
				}
				if _, err := rw.WriteString("bar"); err != nil {
					t.Error(err)
				}

				if err := rw.Flush(); err != nil {
					t.Error(err)
				}

				if err := c.Close(); err != nil {
					t.Error(err)
				}
			}
		}
	}

	s := &fasthttp.Server{
		Handler: NewFastHTTPHandler(http.HandlerFunc(nethttpH)),
	}

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		buf, err := io.ReadAll(c)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if string(buf) != "foobar" {
			t.Errorf("unexpected response: %q. Expecting %q", buf, "foobar")
		}

		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestHijackRequestContextLifetime(t *testing.T) {
	for _, path := range []string{"handoff", "connection-close", "deadline-error", "canceled"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var closed bool
				value := &closeTrackingReader{closed: &closed}
				closeConn := make(chan struct{})
				checkContext := make(chan struct{})
				var servedCtx *fasthttp.RequestCtx
				handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requestContext := r.Context()
					if got := requestContext.Value(RequestCtxKey); got != servedCtx {
						t.Errorf("RequestCtxKey = %v before Hijack, want the RequestCtx", got)
					}
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					// The server may reuse the RequestCtx from here on.
					if got := requestContext.Value(RequestCtxKey); got != nil {
						t.Errorf("RequestCtxKey = %v after Hijack, want nil", got)
					}
					<-closeConn
					_ = conn.Close()
					<-checkContext
					if got := requestContext.Value("key"); got != value || closed {
						t.Errorf("context value = %v, closed = %v before ServeHTTP returned", got, closed)
					}
				})
				s := &fasthttp.Server{
					NoDefaultDate: true,
					Handler: func(ctx *fasthttp.RequestCtx) {
						servedCtx = ctx
						ctx.SetUserValue("key", value)
						handler(ctx)
						switch path {
						case "connection-close":
							ctx.HijackSetNoResponse(false)
							ctx.Response.SetConnectionClose()
						case "deadline-error":
							// Clearing the deadline during handoff will fail.
							_ = ctx.Conn().Close()
						case "canceled":
							ctx.Hijack(nil)
						}
					},
				}
				client, server := net.Pipe()
				defer client.Close()
				served := make(chan error, 1)
				go func() { served <- s.ServeConn(server) }()
				if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				if path == "connection-close" || path == "canceled" {
					if _, err := io.Copy(io.Discard, client); err != nil {
						t.Fatal(err)
					}
				}
				var wantErr error
				if path == "deadline-error" {
					wantErr = io.ErrClosedPipe
				}
				if err := <-served; !errors.Is(err, wantErr) {
					t.Fatalf("ServeConn returned %v, want %v", err, wantErr)
				}
				close(closeConn)
				synctest.Wait() // Let connection cleanup finish while ServeHTTP is still running.
				close(checkContext)
				synctest.Wait()
				if !closed {
					t.Error("context value still open after ServeHTTP returned")
				}
			})
		})
	}
}

func TestHijackedWriterReleasesEmptyBuffer(t *testing.T) {
	var ctx fasthttp.RequestCtx
	w := acquireWriter(&ctx)
	if _, err := w.Write(nil); err != nil {
		t.Fatal(err)
	}
	_, _, err := w.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	releaseWriter(w)
	if n, err := w.Write([]byte("late")); n != 4 || err != nil {
		t.Fatalf("Write after Hijack = (%d, %v)", n, err)
	}
	if w.responseBody != nil || w.bufPool != nil {
		t.Fatal("released writer retained a buffer")
	}
}

func TestFlushHandler(t *testing.T) {
	t.Parallel()

	nethttpH := func(w http.ResponseWriter, r *http.Request) {
		if f, ok := w.(http.Flusher); !ok {
			t.Errorf("expected http.ResponseWriter to implement http.Flusher")
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Length", "6")
			w.Header().Set("X-Foo", "bar")

			if _, err := w.Write([]byte("foo")); err != nil {
				t.Error(err)
			}

			f.Flush()

			time.Sleep(time.Millisecond * 500)

			if _, err := w.Write([]byte("bar")); err != nil {
				t.Error(err)
			}

			f.Flush()
		}
	}

	s := &fasthttp.Server{
		Handler: NewFastHTTPHandler(http.HandlerFunc(nethttpH)),
	}

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Errorf("unexpected error reading response: %v", err)
		}

		if resp.StatusCode != http.StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode, http.StatusOK)
		}

		if resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("unexpected Content-Type header: %q. Expecting %q", resp.Header.Get("Content-Type"), "text/plain; charset=utf-8")
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil && err != io.ErrUnexpectedEOF {
			t.Errorf("unexpected error reading body: %v", err)
		}

		if string(body) != "foobar" {
			t.Errorf("unexpected response body: %q. Expecting %q", body, "foobar")
		}

		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestFlushHandlerClosed(t *testing.T) {
	t.Parallel()

	nethttpH := func(w http.ResponseWriter, r *http.Request) {
		if f, ok := w.(http.Flusher); !ok {
			t.Errorf("expected http.ResponseWriter to implement http.Flusher")
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Length", "6")
			w.Header().Set("X-Foo", "bar")

			if _, err := w.Write([]byte("foo")); err != nil {
				t.Error(err)
			}

			f.Flush()

			time.Sleep(time.Second)

			if _, err := w.Write([]byte("bar")); err != nil {
				t.Error(err)
			}

			f.Flush()
		}
	}

	s := &fasthttp.Server{
		Handler: NewFastHTTPHandler(http.HandlerFunc(nethttpH)),
	}

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		time.AfterFunc(500*time.Millisecond, func() {
			c.Close()
		})
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Errorf("unexpected error reading response: %v", err)
		}

		if resp.StatusCode != http.StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode, http.StatusOK)
		}

		if resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("unexpected Content-Type header: %q. Expecting %q", resp.Header.Get("Content-Type"), "text/plain; charset=utf-8")
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil && err != io.ErrUnexpectedEOF {
			t.Errorf("unexpected error reading body: %v", err)
		}

		if string(body) != "foo" {
			t.Errorf("unexpected response body: %q. Expecting %q", body, "foo")
		}

		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestHijackAfterFlush(t *testing.T) {
	t.Parallel()

	s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.Flush(); err != nil {
			t.Error(err)
			return
		}
		conn, rw, err := rc.Hijack()
		if conn != nil {
			_ = conn.Close()
		}
		if conn != nil || rw != nil || !errors.Is(err, http.ErrNotSupported) {
			t.Errorf("Hijack after Flush = (%v, %v, %v), want (nil, nil, ErrNotSupported)", conn, rw, err)
			return
		}
		// A failed hijack must leave the response stream writable.
		_, _ = io.WriteString(w, "still streaming")
	})}
	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()
	go s.Serve(ln) //nolint:errcheck

	req := httptest.NewRequest("GET", "/", http.NoBody)
	req.Close = true
	body, err := sendRequest(ln, req, 5*time.Second)
	if err != nil || string(body) != "still streaming" {
		t.Fatalf("unexpected response %q, error %v", body, err)
	}
}

func TestHijackFlush(t *testing.T) {
	t.Parallel()

	nethttpH := func(w http.ResponseWriter, r *http.Request) {
		if f, ok := w.(http.Hijacker); !ok {
			t.Errorf("expected http.ResponseWriter to implement http.Hijacker")
		} else {
			if _, err := w.Write([]byte("foo")); err != nil {
				t.Error(err)
			}

			if c, rw, err := f.Hijack(); err != nil {
				t.Error(err)
			} else {
				// Flushing the ResponseWriter after Hijack must not block.
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}

				if _, err := rw.WriteString("bar"); err != nil {
					t.Error(err)
				}

				if err := rw.Flush(); err != nil {
					t.Error(err)
				}

				time.Sleep(time.Second)

				_ = c.Close()
			}
		}
	}

	s := &fasthttp.Server{
		Handler: NewFastHTTPHandler(http.HandlerFunc(nethttpH)),
	}

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		time.AfterFunc(500*time.Millisecond, func() {
			c.Close()
		})
		buf, err := io.ReadAll(c)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if string(buf) != "foobar" {
			t.Errorf("unexpected response: %q. Expecting %q", buf, "foobar")
		}

		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestResourceRecyclingUnderLoadOneEndpoint(t *testing.T) {
	t.Parallel()

	handler := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hello World!")
	}

	s := &fasthttp.Server{
		Handler: NewFastHTTPHandler(http.HandlerFunc(handler)),
	}

	requestCount := 10
	responseTimeout := 500 * time.Millisecond
	expectedBody := "Hello World!"

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	for reqID := 1; reqID <= requestCount; reqID++ {
		req := httptest.NewRequest("GET", "/", http.NoBody)
		body, err := sendRequest(ln, req, responseTimeout)
		if err != nil {
			t.Errorf("[%d] unexpected error sending request: %v", reqID, err)
		}
		if string(body) != expectedBody {
			t.Errorf("[%d] unexpected response: %q. Expecting %q", reqID, body, expectedBody)
		}
	}
}

func TestResourceRecyclingUnderLoadMultipleEndpoints(t *testing.T) {
	t.Parallel()

	handlers := []struct {
		endpoint     string
		handler      fasthttp.RequestHandler
		expectedBody string
	}{
		{
			endpoint: "/done",
			handler: NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "Hello World!")
			})),
			expectedBody: "Hello World!",
		},
		{
			endpoint: "/flush",
			handler: NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if f, ok := w.(http.Flusher); ok {
					if _, err := w.Write([]byte("foo")); err != nil {
						t.Error(err)
					}
					f.Flush()
					time.Sleep(250 * time.Millisecond)
					if _, err := w.Write([]byte("bar")); err != nil {
						t.Error(err)
					}
					f.Flush()
				} else {
					http.Error(w, "Flusher not supported", http.StatusInternalServerError)
				}
			})),
			expectedBody: "foobar",
		},
		{
			endpoint: "/hijack",
			handler: NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hj, ok := w.(http.Hijacker); ok {
					conn, rw, err := hj.Hijack()
					if err != nil {
						t.Errorf("unexpected error: %v", err)
						return
					}
					defer conn.Close()
					if _, err := rw.WriteString("hijacked"); err != nil {
						t.Errorf("unexpected error: %v", err)
					}
					rw.Flush()
				} else {
					http.Error(w, "Hijacker not supported", http.StatusInternalServerError)
				}
			})),
			expectedBody: "hijacked",
		},
	}

	s := &fasthttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			for _, h := range handlers {
				if string(ctx.Path()) == h.endpoint {
					h.handler(ctx)
					return
				}
			}
			ctx.Error("Not Found", fasthttp.StatusNotFound)
		},
	}

	repeatCount := 3
	responseTimeout := 500 * time.Millisecond

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	for range repeatCount {
		for _, handler := range handlers {
			req := httptest.NewRequest("GET", handler.endpoint, http.NoBody)
			body, err := sendRequest(ln, req, responseTimeout)
			if err != nil {
				t.Errorf("[%s] unexpected error sending request: %v", handler.endpoint, err)
			}
			if string(body) != handler.expectedBody {
				t.Errorf("[%s] unexpected response: %q. Expecting %q", handler.endpoint, body, handler.expectedBody)
			}
		}
	}
}

func sendRequest(ln *fasthttputil.InmemoryListener, req *http.Request, responseTimeout time.Duration) ([]byte, error) {
	c, err := ln.Dial()
	if err != nil {
		return nil, err
	}

	if err := req.Write(c); err != nil {
		return nil, err
	}

	time.AfterFunc(responseTimeout, func() {
		c.Close()
	})
	response, err := io.ReadAll(c)
	if err != nil {
		return nil, err
	}

	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(response)), nil)
	if err != nil {
		// Hijacked response, return the full response instead of the parsed body.
		return response, nil
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	return body, nil
}

func TestNewFastHTTPHandlerPanic(t *testing.T) {
	var ctx fasthttp.RequestCtx
	var req fasthttp.Request

	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetRequestURI("/")
	req.Header.SetHost("example.com")

	remoteAddr, err := net.ResolveTCPAddr("tcp", "1.2.3.4:6789")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ctx.Init(&req, remoteAddr, nil)

	nethttpH := func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	}
	fasthttpH := NewFastHTTPHandler(http.HandlerFunc(nethttpH))

	defer func() {
		recover() //nolint:errcheck
	}()

	fasthttpH(&ctx)

	t.Error("expected panic, but it didn't happen")
}

func TestWriterWriteRechecksStreamingReadyAfterLock(t *testing.T) {
	var ctx fasthttp.RequestCtx
	w := acquireWriter(&ctx)
	defer releaseWriter(w)

	w.mu.Lock()
	writeCh := make(chan error, 1)
	go func() {
		_, err := w.Write([]byte("late"))
		writeCh <- err
	}()

	time.Sleep(10 * time.Millisecond)
	// Flush builds the pipe before it makes streaming ready; do the same here.
	w.pr, w.pw = io.Pipe()
	close(w.streamReady)

	readCh := make(chan []byte, 1)
	go func() {
		buf := make([]byte, len("late"))
		if _, err := io.ReadFull(w.pr, buf); err != nil {
			readCh <- nil
			return
		}
		readCh <- buf
	}()

	w.mu.Unlock()

	select {
	case body := <-readCh:
		if string(body) != "late" {
			t.Fatalf("unexpected streamed body %q. Expecting %q", body, "late")
		}
	case <-time.After(time.Second):
		t.Fatalf("timeout waiting for streamed write")
	}

	select {
	case err := <-writeCh:
		if err != nil {
			t.Fatalf("unexpected write error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("timeout waiting for Write")
	}
}

func TestNewFastHTTPHandlerPreservesPresetStatusCode(t *testing.T) {
	t.Parallel()

	// Verify that a status code set on ctx before calling NewFastHTTPHandler
	// is preserved when the net/http handler does not call WriteHeader.
	nethttpH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})

	fasthttpH := NewFastHTTPHandler(nethttpH)

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/test")
	// Pre-set a status code that should survive through the adaptor.
	ctx.Response.SetStatusCode(fasthttp.StatusForbidden)

	fasthttpH(&ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("unexpected status code: %d. Expecting %d (pre-set code should be preserved)",
			ctx.Response.StatusCode(), fasthttp.StatusForbidden)
	}
	if string(ctx.Response.Body()) != "ok" {
		t.Fatalf("unexpected body: %q. Expecting %q", string(ctx.Response.Body()), "ok")
	}
}

func TestNewFastHTTPHandlerPresetStatusCodeOverriddenByHandler(t *testing.T) {
	t.Parallel()

	// If the net/http handler explicitly calls WriteHeader, that should take precedence
	// over any pre-set status code.
	nethttpH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found"))
	})

	fasthttpH := NewFastHTTPHandler(nethttpH)

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/test")
	ctx.Response.SetStatusCode(fasthttp.StatusForbidden)

	fasthttpH(&ctx)

	// WriteHeader(404) should override the pre-set 403.
	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("unexpected status code: %d. Expecting %d (handler's WriteHeader should win)",
			ctx.Response.StatusCode(), fasthttp.StatusNotFound)
	}
}

func TestNewFastHTTPHandlerInterimStatusIsNotFinal(t *testing.T) {
	t.Parallel()

	nethttpH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("X-Final", "1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	fasthttpH := NewFastHTTPHandler(nethttpH)

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/test")

	fasthttpH(&ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", ctx.Response.StatusCode(), fasthttp.StatusOK)
	}
	if string(ctx.Response.Body()) != "ok" {
		t.Fatalf("unexpected body: %q. Expecting %q", ctx.Response.Body(), "ok")
	}
	if string(ctx.Response.Header.Peek("X-Final")) != "1" {
		t.Fatalf("header set after the interim status is missing")
	}
}

// A client vanishing mid-stream must not race the request's teardown.
func TestHandlerStreamClientDisconnect(t *testing.T) {
	t.Parallel()

	s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("chunk"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		for range 50 {
			if _, err := w.Write([]byte("more")); err != nil {
				return
			}
		}
	})}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	for range 50 {
		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		_, _ = c.Read(buf)
		_ = c.Close()
	}
}

// A response without a body is done as soon as its header is flushed, and the
// server goes on to the next request of the connection in the same RequestCtx
// while the handler of the first one is still running. What that handler
// reads of its request stays its own: the body, and the values of its context.
func TestHandlerRequestOutlivesFlushedResponse(t *testing.T) {
	t.Parallel()

	// The rest of the body is the handler's own whichever way it is read:
	// a copy into memory, or one that is discarded, takes it from where
	// it is.
	for name, readRest := range map[string]func(io.Reader) (string, error){
		"ReadAll": func(body io.Reader) (string, error) {
			rest, err := io.ReadAll(body)
			return string(rest), err
		},
		"a copy into a bytes.Buffer": func(body io.Reader) (string, error) {
			var rest bytes.Buffer
			_, err := io.Copy(&rest, body)
			return rest.String(), err
		},
		"a copy into a strings.Builder": func(body io.Reader) (string, error) {
			var rest strings.Builder
			_, err := io.Copy(&rest, body)
			return rest.String(), err
		},
		"a copy that is discarded": func(body io.Reader) (string, error) {
			// What is discarded isn't seen: the byte before it is.
			var next [1]byte
			if _, err := io.ReadFull(body, next[:]); err != nil {
				return "", err
			}
			n, err := io.Copy(io.Discard, body)
			return string(next[:]) + strings.Repeat("e", int(n)), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			flushed := make(chan struct{})
			secondRunning := make(chan struct{})
			firstDone := make(chan struct{})
			type seen struct {
				body  string
				value any
				err   error
			}
			first := make(chan seen, 1)
			adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/first" {
					close(secondRunning)
					<-firstDone
					return
				}
				defer close(firstDone)
				// Part of the body is read before the response is flushed, the
				// rest after it.
				var head [1]byte
				_, err := io.ReadFull(r.Body, head[:])
				w.WriteHeader(http.StatusNoContent)
				w.(http.Flusher).Flush() //nolint:forcetypeassert
				close(flushed)
				<-secondRunning
				rest, restErr := readRest(r.Body)
				first <- seen{
					body:  string(head[:]) + rest,
					value: r.Context().Value("path"),
					err:   errors.Join(err, restErr),
				}
			})
			s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("path", string(ctx.Path()))
				adapted(ctx)
			}}
			ln := fasthttputil.NewInmemoryListener()
			go s.Serve(ln) //nolint:errcheck
			defer ln.Close()

			c, err := ln.Dial()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			br := bufio.NewReader(c)
			if _, err := c.Write([]byte("POST /first HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\none")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-flushed:
			case <-time.After(5 * time.Second):
				t.Fatal("Flush didn't return")
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("reading the first response: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("first status = %d, want 204", resp.StatusCode)
			}
			if _, err := c.Write([]byte("POST /second HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\ntwo")); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-first:
				if got.err != nil || got.body != "one" || got.value != "/first" {
					t.Fatalf("with the next request being served, the first handler read the body %q (%v) and the context value %v; want its own: \"one\" and \"/first\"",
						got.body, got.err, got.value)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the first handler didn't read its request")
			}
			resp, err = http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("reading the second response: %v", err)
			}
			_ = resp.Body.Close()
		})
	}
}

// A client that goes away ends a flushed response too, and with it the
// request as far as the server is concerned. The handler still gets the
// values of its context until it returns.
func TestHandlerContextValuesOutliveClientDisconnect(t *testing.T) {
	t.Parallel()

	flushed := make(chan struct{})
	served := make(chan struct{})
	type seen struct {
		body  string
		value any
	}
	got := make(chan seen, 1)
	adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("chunk"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		close(flushed)
		<-served
		body, _ := io.ReadAll(r.Body)
		got <- seen{body: string(body), value: r.Context().Value("path")}
	})
	s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue("path", string(ctx.Path()))
		adapted(ctx)
	}}
	client, server := net.Pipe()
	go func() {
		_ = s.ServeConn(server)
		close(served)
	}()
	if _, err := client.Write([]byte("POST /first HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\none")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush didn't return")
	}
	_ = client.Close()
	select {
	case seen := <-got:
		if seen.body != "one" || seen.value != "/first" {
			t.Fatalf("with its client gone, the handler read the body %q and the context value %v; want \"one\" and \"/first\"", seen.body, seen.value)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler didn't read its request")
	}
}

// pooledValue is a user value that goes back to a pool when the request it
// was set on is over, where the next request takes it.
type pooledValue struct {
	owner string
	pool  chan *pooledValue
}

func (v *pooledValue) Close() error {
	v.pool <- v
	return nil
}

// What a flushed handler's context returns is the handler's for as long as
// the handler runs, or it is nothing. With the server done with the response
// and serving the next request on the RequestCtx:
//
//   - a []byte value, which may be a part of the request, reads as it did at
//     the Flush, under the key as a string or as its bytes;
//   - a value that implements io.Closer was closed with the request, and may
//     be another request's by now: Value returns nil for it;
//   - RequestCtxKey returns nil, and not the RequestCtx of the next request.
func TestHandlerContextOfFlushedResponseAfterTheRequestIsOver(t *testing.T) {
	t.Parallel()

	pool := make(chan *pooledValue, 1)
	flushed := make(chan struct{})
	secondRunning := make(chan *fasthttp.RequestCtx, 1)
	firstDone := make(chan struct{})
	type seen struct {
		body, byString, byBytes string
		pooled                  string
		requestCtx              string
	}
	first := make(chan seen, 1)
	var secondCtx *fasthttp.RequestCtx
	adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(firstDone)
		w.WriteHeader(http.StatusNoContent)
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		close(flushed)
		secondCtx = <-secondRunning
		ctx := r.Context()
		got := seen{pooled: "none", requestCtx: "none"}
		body, _ := io.ReadAll(r.Body)
		got.body = string(body)
		if value, ok := ctx.Value("body").([]byte); ok {
			got.byString = string(value)
		}
		if value, ok := ctx.Value([]byte("body")).([]byte); ok {
			got.byBytes = string(value)
		}
		if value, ok := ctx.Value("pooled").(*pooledValue); ok {
			got.pooled = "the value that is now the " + value.owner + " request's"
		}
		switch ctx.Value(RequestCtxKey) {
		case nil:
		case secondCtx:
			got.requestCtx = "the RequestCtx that serves the second request"
		default:
			got.requestCtx = "another RequestCtx"
		}
		first <- got
	})
	s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue("body", ctx.PostBody())
		if string(ctx.Path()) == "/first" {
			ctx.SetUserValue("pooled", &pooledValue{owner: "first", pool: pool})
			adapted(ctx)
			return
		}
		// The value the first request gave back is this request's now.
		select {
		case value := <-pool:
			value.owner = "second"
			ctx.SetUserValue("mine", value)
		default:
		}
		secondRunning <- ctx
		<-firstDone
	}}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	if _, err := c.Write([]byte("POST /first HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\none")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush didn't return")
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("reading the first response: %v", err)
	}
	_ = resp.Body.Close()
	if _, err := c.Write([]byte("POST /second HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\ntwo")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-first:
		want := seen{body: "one", byString: "one", byBytes: "one", pooled: "none", requestCtx: "none"}
		if got != want {
			t.Fatalf("with the next request being served, the first handler's context returned %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first handler didn't look at its context")
	}
	resp, err = http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("reading the second response: %v", err)
	}
	_ = resp.Body.Close()
}

// While the server still sends a flushed response the RequestCtx is the
// request's: RequestCtxKey returns it, and a value that implements io.Closer
// is returned and isn't closed.
func TestHandlerContextOfFlushedResponseWhileItIsSent(t *testing.T) {
	t.Parallel()

	var closed atomic.Bool
	type seen struct {
		isRequestCtx, hasValue, closed bool
	}
	got := make(chan seen, 1)
	served := make(chan *fasthttp.RequestCtx, 1)
	adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("chunk"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		ctx := r.Context()
		_, hasValue := ctx.Value("resource").(io.Closer)
		got <- seen{isRequestCtx: ctx.Value(RequestCtxKey) == <-served, hasValue: hasValue, closed: closed.Load()}
	})
	s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue("resource", closerFunc(func() { closed.Store(true) }))
		served <- ctx
		adapted(ctx)
	}}
	client, server := net.Pipe()
	defer client.Close()
	go s.ServeConn(server)         //nolint:errcheck
	go io.Copy(io.Discard, client) //nolint:errcheck
	if _, err := client.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case seen := <-got:
		if !seen.isRequestCtx || !seen.hasValue || seen.closed {
			t.Fatalf("with its response still being sent, the handler's context: RequestCtxKey returns the RequestCtx: %v, the io.Closer value is there: %v and closed: %v; want it there both times and not closed",
				seen.isRequestCtx, seen.hasValue, seen.closed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler didn't look at its context")
	}
}

// closerFunc is a user value whose Close is the function.
type closerFunc func()

func (f closerFunc) Close() error {
	f()
	return nil
}

// flushThenRead is a destination that flushes the response before it looks
// at what it was given to write, and by then the next request is served.
type flushThenRead struct {
	w     http.ResponseWriter
	wait  <-chan struct{}
	wrote chan<- string
	once  sync.Once
}

func (d *flushThenRead) Write(p []byte) (int, error) {
	d.once.Do(func() {
		d.w.WriteHeader(http.StatusNoContent)
		d.w.(http.Flusher).Flush() //nolint:forcetypeassert
		<-d.wait
	})
	d.wrote <- string(p)
	return len(p), nil
}

// io.Copy takes a request body's WriteTo where it has one, and the body has
// one so that a copy needs no buffer of its own. What it writes isn't the
// RequestCtx's buffer: the destination can be what flushes the response, and
// the buffer holds the next request's body before that Write has returned.
func TestHandlerRequestBodyWriteToOutlivesFlushedResponse(t *testing.T) {
	t.Parallel()

	secondRunning := make(chan struct{})
	firstDone := make(chan struct{})
	wrote := make(chan string, 4)
	adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/first" {
			close(secondRunning)
			<-firstDone
			return
		}
		defer close(firstDone)
		if _, ok := r.Body.(io.WriterTo); !ok {
			wrote <- "the body has no WriteTo"
			return
		}
		_, _ = io.Copy(&flushThenRead{w: w, wait: secondRunning, wrote: wrote}, r.Body)
	})
	s := &fasthttp.Server{Handler: adapted}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	if _, err := c.Write([]byte("POST /first HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\none")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("reading the first response: %v", err)
	}
	_ = resp.Body.Close()
	if _, err := c.Write([]byte("POST /second HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\ntwo")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-wrote:
		if got != "one" {
			t.Fatalf("with the next request being served, the first handler's body was written as %q, want its own: \"one\"", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first handler's body wasn't written")
	}
	resp, err = http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("reading the second response: %v", err)
	}
	_ = resp.Body.Close()
}

// After Hijack the server recycles the RequestCtx, and the buffer its request
// body is in, while the handler has the connection. The outer handler writing
// another body into that buffer stands for the request that is read into it
// next. A handler mustn't read its body after Hijack, as http.Hijacker says:
// one that does gets an error, and nothing of what the buffer holds by then.
func TestHandlerRequestBodyAfterHijack(t *testing.T) {
	t.Parallel()

	for _, read := range []string{"Read", "WriteTo", "WriteTo of a strings.Builder", "WriteTo of io.Discard"} {
		t.Run(read, func(t *testing.T) {
			t.Parallel()

			type result struct {
				body string
				n    int64
				err  error
			}
			rewritten := make(chan struct{})
			got := make(chan result, 1)
			adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					got <- result{err: err}
					return
				}
				defer conn.Close()
				<-rewritten
				var body bytes.Buffer
				var n int64
				switch read {
				case "Read":
					// Without the body's WriteTo.
					n, err = body.ReadFrom(struct{ io.Reader }{r.Body})
				case "WriteTo":
					n, err = io.Copy(&body, r.Body)
				case "WriteTo of a strings.Builder":
					var built strings.Builder
					n, err = io.Copy(&built, r.Body)
					body.WriteString(built.String())
				case "WriteTo of io.Discard":
					n, err = io.Copy(io.Discard, r.Body)
				}
				got <- result{body: body.String(), n: n, err: err}
			})
			s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				adapted(ctx)
				ctx.Request.SetBodyString("two")
				close(rewritten)
			}}
			client, server := net.Pipe()
			defer client.Close()
			go s.ServeConn(server) //nolint:errcheck
			if _, err := client.Write([]byte("POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\none")); err != nil {
				t.Fatal(err)
			}
			select {
			case res := <-got:
				if res.n != 0 || res.body != "" || !errors.Is(res.err, http.ErrBodyReadAfterClose) {
					t.Fatalf("after Hijack the handler read (%d, %v) and the body %q, want nothing and %v",
						res.n, res.err, res.body, http.ErrBodyReadAfterClose)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the handler didn't read its request")
			}
		})
	}
}

// A copy of a body that has nothing left to read writes nothing, as a copy
// from a bytes.Reader does: a Write of no bytes would commit the response's
// header, and what the handler does with the header afterwards would be lost.
func TestHandlerRequestBodyWriteToOfNothingWritesNothing(t *testing.T) {
	t.Parallel()

	for _, body := range []string{"", "read before the copy"} {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("http://example.com/")
		ctx.Request.SetBodyString(body)
		NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				t.Error(err)
			}
			if n, err := io.Copy(w, r.Body); n != 0 || err != nil {
				t.Errorf("io.Copy returned (%d, %v), want (0, nil)", n, err)
			}
			// Turned off before the header is committed, no type is sent.
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("hello"))
		})(&ctx)
		if got := ctx.Response.Header.ContentType(); len(got) != 0 {
			t.Fatalf("body %q: the response has the Content-Type %q: the copy of nothing committed its header", body, got)
		}
	}
}

// A destination may hijack the connection as it takes the last of the body.
// The copy has written all of it, and succeeds.
func TestHandlerRequestBodyWriteToWithHijackInTheLastWrite(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	ctx.Init2(conn, nil, true)
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("http://example.com/")
	ctx.Request.SetBodyString("abcdef")
	done := make(chan struct{})
	NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		var got bytes.Buffer
		n, err := io.Copy(writerFunc(func(p []byte) (int, error) {
			hijacked, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return 0, err
			}
			defer hijacked.Close()
			return got.Write(p)
		}), r.Body)
		if n != 6 || got.String() != "abcdef" || err != nil {
			t.Errorf("io.Copy returned (%d, %v) and wrote %q, want (6, nil) and the body", n, err, got.String())
		}
	})(&ctx)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler didn't return")
	}
}

// A bytes.Buffer can't flush the response, so a copy into it needs nothing in
// between: it gets what is left of the body in one Write, as it does from a
// bytes.Reader, and has room for little more than that. Written 32 KiB at a
// time it doubles its way up, to nearly twice a body of just over 1 MiB.
// After a Flush what it gets is the handler's own, whatever the RequestCtx
// holds by then: the cleared body stands for the next request.
func TestHandlerRequestBodyWriteToBufferLimitsCapacity(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("a"), 1<<20+1)
	for _, flushed := range []bool{false, true} {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("http://example.com/")
		ctx.Request.SetBody(body)
		done := make(chan struct{})
		reused := make(chan struct{})
		NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			if flushed {
				w.(http.Flusher).Flush() //nolint:forcetypeassert
				<-reused
			}
			var got bytes.Buffer
			n, err := io.Copy(&got, r.Body)
			if n != int64(len(body)) || err != nil || !bytes.Equal(got.Bytes(), body) {
				t.Errorf("flushed=%v: io.Copy returned (%d, %v) with %d bytes in the buffer, want (%d, nil) and the body",
					flushed, n, err, got.Len(), len(body))
			}
			if limit := len(body) + len(body)/2; got.Cap() >= limit {
				t.Errorf("flushed=%v: the buffer has room for %d bytes after a copy of %d, want less than %d",
					flushed, got.Cap(), len(body), limit)
			}
		})(&ctx)
		if flushed {
			clear(ctx.Request.Body())
			close(reused)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("flushed=%v: the handler didn't return", flushed)
		}
		if err := ctx.Response.CloseBodyStream(); err != nil {
			t.Fatal(err)
		}
	}
}

// A copy into memory, or one that is discarded, takes what another one left
// of the body, to the last byte and in its order whatever its size, and
// leaves nothing to read. After a Flush it takes that from the handler's own
// copy of the body.
func TestHandlerRequestBodyWriteToMemoryAndDiscard(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		size    int
		flushed bool
	}{{0, false}, {1, false}, {32 << 10, false}, {32<<10 + 1, false}, {100 << 10, false}, {100 << 10, true}} {
		size, flushed := tc.size, tc.flushed
		for _, dst := range []string{"bytes.Buffer", "strings.Builder", "io.Discard"} {
			name := fmt.Sprintf("%d bytes to %s, flushed=%t", size, dst, flushed)
			// A piece of the body isn't like the next one.
			body := make([]byte, 1+size)
			for i := range body {
				body[i] = byte(i*7 + i>>15)
			}
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("http://example.com/")
			ctx.Request.SetBody(body)
			done, reused := make(chan struct{}), make(chan struct{})
			NewFastHTTPHandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				defer close(done)
				if n, err := io.Copy(partialWriter{}, r.Body); n != 1 || !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("%s: io.Copy returned (%d, %v) first, want (1, %v)", name, n, err, io.ErrClosedPipe)
				}
				if flushed {
					rw.(http.Flusher).Flush() //nolint:forcetypeassert
					<-reused
				}
				var buffer bytes.Buffer
				var builder strings.Builder
				w := io.Discard
				var got func() string
				switch dst {
				case "bytes.Buffer":
					w, got = &buffer, buffer.String
				case "strings.Builder":
					w, got = &builder, builder.String
				}
				n, err := io.Copy(w, r.Body)
				if n != int64(size) || err != nil {
					t.Errorf("%s: io.Copy returned (%d, %v), want (%d, nil)", name, n, err, size)
				}
				if got != nil && got() != string(body[1:]) {
					t.Errorf("%s: io.Copy wrote %d bytes that aren't what was left of the body", name, len(got()))
				}
				rest, err := io.ReadAll(r.Body)
				if len(rest) != 0 || err != nil {
					t.Errorf("%s: after that copy the body reads as (%d bytes, %v), want nothing", name, len(rest), err)
				}
				n, err = io.Copy(w, r.Body)
				if n != 0 || err != nil {
					t.Errorf("%s: a second io.Copy returned (%d, %v), want (0, nil)", name, n, err)
				}
				if got != nil && got() != string(body[1:]) {
					t.Errorf("%s: a second io.Copy left %d bytes that aren't what was written", name, len(got()))
				}
			})(&ctx)
			if flushed {
				clear(ctx.Request.Body())
				close(reused)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: the handler didn't return", name)
				}
				if err := ctx.Response.CloseBodyStream(); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// A Flush on another goroutine returns the RequestCtx to the server, which
// reads the next request into it: a copy into memory that is under way is
// done with the bytes by then, and one that begins later has its own. The
// cleared body stands for that request. The first round's copy begins once
// the body is cleared, the others' around the Flush.
func TestHandlerRequestBodyWriteToBufferWithFlushOnAnotherGoroutine(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("abcdefgh"), 1<<17)
	for i := range 20 {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("http://example.com/")
		ctx.Request.SetBody(body)
		done := make(chan struct{})
		type result struct {
			n     int64
			err   error
			equal bool
		}
		reused := make(chan struct{})
		var got result
		copied := make(chan result, 1)
		NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			copying := make(chan struct{})
			go func() {
				close(copying)
				if i == 0 {
					<-reused
				}
				var got bytes.Buffer
				n, err := io.Copy(&got, r.Body)
				copied <- result{n: n, err: err, equal: bytes.Equal(got.Bytes(), body)}
			}()
			<-copying
			if i != 0 && i%2 == 0 {
				// Rather into the copy than ahead of it.
				time.Sleep(10 * time.Microsecond)
			}
			w.WriteHeader(http.StatusNoContent)
			w.(http.Flusher).Flush() //nolint:forcetypeassert
			got = <-copied
		})(&ctx)
		clear(ctx.Request.Body())
		close(reused)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the handler didn't return")
		}
		if got.n != int64(len(body)) || got.err != nil || !got.equal {
			t.Fatalf("round %d: io.Copy returned (%d, %v), the body copied as it was: %v; want (%d, nil) and the handler's body",
				i, got.n, got.err, got.equal, len(body))
		}
		if err := ctx.Response.CloseBodyStream(); err != nil {
			t.Fatal(err)
		}
	}
}

// Record the capacity of the writer's contiguous buffer after each Write,
// including a buffered wrapper's final Flush.
type sizeRecorder struct {
	*writer

	sizes []int
}

func recordSizes(w http.ResponseWriter) *sizeRecorder {
	return &sizeRecorder{writer: w.(*writer)} //nolint:forcetypeassert
}

func (r *sizeRecorder) Write(p []byte) (int, error) {
	n, err := r.writer.Write(p)
	r.mu.Lock()
	size := cap(r.responseBody)
	r.mu.Unlock()
	if len(r.sizes) == 0 || r.sizes[len(r.sizes)-1] != size {
		r.sizes = append(r.sizes, size)
	}
	return n, err
}

func (r *sizeRecorder) checkRoom(t *testing.T, body []byte, limit int) {
	t.Helper()
	if len(r.sizes) == 0 || slices.Max(r.sizes) > limit || cap(body) > limit {
		t.Fatalf("for %d bytes the writer's buffer capacities were %v and the response's %d, want at most %d",
			len(body), r.sizes, cap(body), limit)
	}
}

// Give each 32 KiB chunk different contents so the check of the whole
// response also catches a chunk duplicated or written out of order.
func requestBodyForCopy() []byte {
	body := make([]byte, 1<<20)
	for i := range body {
		body[i] = byte(i*7 + i/(32<<10))
	}
	return body
}

func bufferedCopy(size int) func(w http.ResponseWriter, body io.Reader) (int64, error) {
	return func(w http.ResponseWriter, body io.Reader) (int64, error) {
		bw := bufio.NewWriterSize(w, size)
		n, err := io.Copy(bw, body)
		if err != nil {
			return n, err
		}
		return n, bw.Flush()
	}
}

// A wrapper may forward the bytes it was given, split them or write from a
// buffer of its own. None should make the response grow its contiguous
// buffer over and over as the body arrives.
func TestHandlerRequestBodyWriteToThroughWrapperGrowsTheResponseOnce(t *testing.T) {
	t.Parallel()

	body := requestBodyForCopy()
	for name, copyBody := range map[string]func(w http.ResponseWriter, body io.Reader) (int64, error){
		"embedded": func(w http.ResponseWriter, body io.Reader) (int64, error) {
			return io.Copy(struct{ http.ResponseWriter }{w}, body)
		},
		"written in two halves": func(w http.ResponseWriter, body io.Reader) (int64, error) {
			return io.Copy(writerFunc(func(p []byte) (int, error) {
				n, err := w.Write(p[:len(p)/2])
				if err != nil {
					return n, err
				}
				m, err := w.Write(p[len(p)/2:])
				return n + m, err
			}), body)
		},
		// Written from the wrapper's buffer, a Write behind the copy.
		"buffered":                      bufferedCopy(32 << 10),
		"buffered, a smaller buffer":    bufferedCopy(4 << 10),
		"buffered, a larger buffer":     bufferedCopy(100 << 10),
		"buffered, all of it at a time": bufferedCopy(2 << 20),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("http://example.com/")
			ctx.Request.SetBody(body)
			var recorder *sizeRecorder
			var n int64
			var err error
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				recorder = recordSizes(w)
				n, err = copyBody(recorder, r.Body)
			})(&ctx)
			if n != int64(len(body)) || err != nil {
				t.Fatalf("the copy returned (%d, %v), want (%d, nil)", n, err, len(body))
			}
			if got := ctx.Response.Body(); !bytes.Equal(got, body) {
				t.Fatalf("the response has %d bytes that aren't the body's %d", len(got), len(body))
			}
			if len(recorder.sizes) > 2 {
				t.Fatalf("the response's buffer grew %d times as the body was copied: %v", len(recorder.sizes)-1, recorder.sizes)
			}
		})
	}
}

// copyUntilStopped forwards the first limit bytes, whether the destination
// gets them all in one Write or in several, and fails at that point.
func copyUntilStopped(w io.Writer, body io.Reader, limit int) (int64, error) {
	return io.Copy(writerFunc(func(p []byte) (int, error) {
		n, err := w.Write(p[:min(len(p), limit)])
		limit -= n
		if err == nil && limit == 0 {
			err = io.ErrShortWrite
		}
		return n, err
	}), body)
}

// A wrapper may stop even just after it has filled the first buffer. The
// response shouldn't make room for the unread part of the request.
func TestHandlerRequestBodyWriteToThroughWrapperThatStops(t *testing.T) {
	t.Parallel()

	body := requestBodyForCopy()
	for _, tc := range []struct{ limit, maxSize int }{
		{512, 32 << 10},
		{32<<10 + 1, 64 << 10},
	} {
		limit := tc.limit
		t.Run(fmt.Sprintf("after %d bytes", limit), func(t *testing.T) {
			t.Parallel()

			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("http://example.com/")
			ctx.Request.SetBody(body)
			// Don't inherit a large response buffer from another test.
			ctx.Response.SwapBody(make([]byte, 0, 32<<10))
			var recorder *sizeRecorder
			var n int64
			var rest []byte
			var err, readErr error
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				recorder = recordSizes(w)
				n, err = copyUntilStopped(recorder, r.Body, limit)
				rest, readErr = io.ReadAll(r.Body)
			})(&ctx)
			if n != int64(limit) || !errors.Is(err, io.ErrShortWrite) {
				t.Fatalf("io.Copy returned (%d, %v), want (%d, %v)", n, err, limit, io.ErrShortWrite)
			}
			if readErr != nil || !bytes.Equal(rest, body[limit:]) {
				t.Fatalf("after %d bytes written, reading the rest returned %d bytes and %v, want the unwritten suffix", limit, len(rest), readErr)
			}
			got := ctx.Response.Body()
			if !bytes.Equal(got, body[:limit]) {
				t.Fatalf("the response has %d bytes, want the first %d", len(got), limit)
			}
			recorder.checkRoom(t, got, tc.maxSize)
		})
	}
}

// Even a wrapper that takes the whole body may send much less of it on.
func TestHandlerRequestBodyWriteToThroughWrapperThatShrinks(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("a"), 1<<20)
	var ctx fasthttp.RequestCtx
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("http://example.com/")
	ctx.Request.SetBody(body)
	ctx.Response.SwapBody(make([]byte, 0, 32<<10))
	var recorder *sizeRecorder
	var n int64
	var err error
	NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder = recordSizes(w)
		n, err = io.Copy(writerFunc(func(p []byte) (int, error) {
			_, writeErr := recorder.Write(p[:len(p)/16])
			return len(p), writeErr
		}), r.Body)
	})(&ctx)
	if n != int64(len(body)) || err != nil {
		t.Fatalf("io.Copy returned (%d, %v), want (%d, nil)", n, err, len(body))
	}
	want := body[:len(body)/16]
	got := ctx.Response.Body()
	if !bytes.Equal(got, want) {
		t.Fatalf("the response has %d bytes, want %d", len(got), len(want))
	}
	recorder.checkRoom(t, got, 2*len(want))
}

// The response may already have outgrown its first pooled buffer. Keep
// that prefix and the bytes written after the copy, even across a Flush.
func TestHandlerRequestBodyWriteToAfterLargeWrite(t *testing.T) {
	t.Parallel()

	body := requestBodyForCopy()
	prefix := bytes.Repeat([]byte("p"), 64<<10+1)
	want := bytes.Join([][]byte{prefix, body, []byte("end")}, nil)
	for _, flush := range []bool{false, true} {
		t.Run(fmt.Sprintf("flush=%t", flush), func(t *testing.T) {
			t.Parallel()

			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("http://example.com/")
			ctx.Request.SetBody(body)
			// The final buffer already fits the whole response. Give it
			// a distinctive capacity so we can tell it was reused.
			ctx.Response.SwapBody(make([]byte, 0, len(want)+1))
			done := make(chan struct{})
			var n int64
			var err error
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				if _, err = w.Write(prefix); err != nil {
					return
				}
				// Flush part way through a Write, with more than one
				// buffer of the body already written.
				untilFlush := 96<<10 + 1
				n, err = io.Copy(writerFunc(func(p []byte) (int, error) {
					if !flush || untilFlush == 0 {
						return w.Write(p)
					}
					m, writeErr := w.Write(p[:min(len(p), untilFlush)])
					untilFlush -= m
					if writeErr != nil || untilFlush > 0 {
						return m, writeErr
					}
					if flushErr := http.NewResponseController(w).Flush(); flushErr != nil {
						return m, flushErr
					}
					k, writeErr := w.Write(p[m:])
					return m + k, writeErr
				}), r.Body)
				if err == nil {
					_, err = w.Write([]byte("end"))
				}
			})(&ctx)
			// Drain the pipe before waiting for the handler to return.
			streamed := ctx.Response.IsBodyStream()
			got := ctx.Response.Body()
			<-done
			if streamed != flush {
				t.Fatalf("streamed = %v, want %v", streamed, flush)
			}
			if !flush && cap(got) != len(want)+1 {
				t.Fatalf("the response didn't reuse its buffer: capacity %d, want %d", cap(got), len(want)+1)
			}
			if n != int64(len(body)) || err != nil {
				t.Fatalf("copied %d bytes with error %v, want %d and no error", n, err, len(body))
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("the %d-byte response doesn't match the prefix, body and suffix (%d bytes)", len(got), len(want))
			}
		})
	}
}

// writerFunc is a destination whose Write is the function.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// partialWriter takes the first byte it is given and fails.
type partialWriter struct{}

func (partialWriter) Write(p []byte) (int, error) {
	return min(len(p), 1), io.ErrClosedPipe
}

// A copy of the body that fails leaves unread what the destination didn't
// take, as a copy from a bytes.Reader does.
func TestHandlerRequestBodyWriteToKeepsWhatWasNotWritten(t *testing.T) {
	t.Parallel()

	for _, flushed := range []bool{false, true} {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("http://example.com/")
		ctx.Request.SetBodyString("abcdef")
		done := make(chan struct{})
		NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			if flushed {
				w.(http.Flusher).Flush() //nolint:forcetypeassert
			}
			n, err := io.Copy(partialWriter{}, r.Body)
			if n != 1 || !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("flushed=%v: io.Copy returned (%d, %v), want (1, %v)", flushed, n, err, io.ErrClosedPipe)
			}
			rest, err := io.ReadAll(r.Body)
			if string(rest) != "bcdef" || err != nil {
				t.Errorf("flushed=%v: after that copy the body reads as (%q, %v), want what wasn't written: %q", flushed, rest, err, "bcdef")
			}
		})(&ctx)
		// The handler runs on behind a Flush.
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("flushed=%v: the handler didn't return", flushed)
		}
		if err := ctx.Response.CloseBodyStream(); err != nil {
			t.Fatal(err)
		}
	}
}

// A middleware around the adapted handler can reset the user values when the
// handler has returned to it, which is at the Flush: a value that implements
// io.Closer is closed by that, with the response still being sent. The
// handler's context doesn't return it any more.
func TestHandlerContextOfFlushedResponseAfterUserValuesReset(t *testing.T) {
	t.Parallel()

	var closed atomic.Bool
	reset := make(chan struct{})
	type seen struct {
		resource, plain any
	}
	got := make(chan seen, 1)
	adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("chunk"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		<-reset
		ctx := r.Context()
		got <- seen{resource: ctx.Value("resource"), plain: ctx.Value("plain")}
	})
	s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue("resource", closerFunc(func() { closed.Store(true) }))
		ctx.SetUserValue("plain", "value")
		adapted(ctx)
		ctx.ResetUserValues()
		close(reset)
		// The response is still being sent when the handler looks.
		select {
		case res := <-got:
			got <- res
		case <-time.After(5 * time.Second):
		}
	}}
	client, server := net.Pipe()
	defer client.Close()
	go s.ServeConn(server)         //nolint:errcheck
	go io.Copy(io.Discard, client) //nolint:errcheck
	if _, err := client.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case seen := <-got:
		if !closed.Load() {
			t.Fatal("resetting the user values didn't close the io.Closer value")
		}
		if seen.resource != nil {
			t.Fatalf("the handler's context returns the io.Closer value %v after it was removed and closed, want nil", seen.resource)
		}
		// A value that isn't the RequestCtx's to close is the handler's
		// from the Flush on.
		if seen.plain != "value" {
			t.Fatalf("the handler's context returns %v for a value set before the Flush, want %q", seen.plain, "value")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler didn't look at its context")
	}
}

// A HEAD response discards the stream while CompressHandler's goroutine may
// still be reading it; the pre-flush buffer must not be recycled under it.
func TestHandlerFlushedHeadWithCompression(t *testing.T) {
	t.Parallel()

	s := &fasthttp.Server{Handler: fasthttp.CompressHandler(NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), 32*1024))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
	}))}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			c, err := ln.Dial()
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			for range 100 {
				if _, err := c.Write([]byte("HEAD / HTTP/1.1\r\nHost: a\r\nAccept-Encoding: gzip\r\n\r\n")); err != nil {
					t.Error(err)
					return
				}
				var resp fasthttp.Response
				resp.SkipBody = true
				if err := resp.Read(br); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// panic(http.ErrAbortHandler) gives up on the response without crashing.
func TestHandlerAbortIsQuiet(t *testing.T) {
	t.Parallel()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.SetHost("example.com")

	NewFastHTTPHandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})(ctx)
}

// ReverseProxy can relay 099 from an upstream as status code 99.
func TestHandlerInvalidStatusCode(t *testing.T) {
	t.Parallel()

	var req fasthttp.Request
	req.SetRequestURI("http://example.com/")
	var ctx fasthttp.RequestCtx
	var logs logRecorder
	ctx.Init(&req, nil, &logs)
	NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(99)
	})(&ctx)
	if !ctx.Hijacked() {
		t.Fatal("expected the invalid status code to abort the response")
	}
	if !strings.Contains(logs.String(), "invalid WriteHeader code 99") {
		t.Fatalf("missing invalid status code in log: %s", logs.String())
	}
}

// An abort before the first write sends nothing and closes the connection,
// freeing its per-IP slot with or without KeepHijackedConns.
func TestHandlerAbortWithPerIPLimit(t *testing.T) {
	t.Parallel()

	for _, keep := range []bool{false, true} {
		s := &fasthttp.Server{
			Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/abort" {
					panic(http.ErrAbortHandler)
				}
				_, _ = w.Write([]byte("ok"))
			}),
			MaxConnsPerIP:     1,
			KeepHijackedConns: keep,
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go s.Serve(ln) //nolint:errcheck

		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET /abort HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
			t.Fatalf("keep=%v: aborted response carried %q (err=%v), want nothing", keep, b, err)
		}
		_ = c.Close()

		// The per-IP slot must free up and the server must still be serving.
		var follow string
		for range 50 {
			c2, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			_, _ = c2.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n"))
			_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
			b, _ := io.ReadAll(c2)
			_ = c2.Close()
			follow = string(b)
			if strings.Contains(follow, " 200 ") && strings.HasSuffix(follow, "ok") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !strings.Contains(follow, " 200 ") || !strings.HasSuffix(follow, "ok") {
			t.Fatalf("keep=%v: follow-up response %q, want a 200 with body ok", keep, follow)
		}
		_ = ln.Close()
	}
}

type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRecorder) Printf(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *logRecorder) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// A panic after a Flush must neither hang the client on a body that never
// completes nor let the connection serve a pipelined request, as in net/http;
// an abort stays quiet, any other panic is logged once. Under CompressHandler
// the response completes, but the log and the close remain.
func TestHandlerPanicAfterFlush(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		prefix     string
		panic      any
		compressed bool
		wantLog    string
	}{
		{"abort", "partial", http.ErrAbortHandler, false, ""},
		{"abort-headers-only", "", http.ErrAbortHandler, false, ""},
		{"panic", "partial", "boom", false, "panic in net/http handler: boom"},
		{"panic-eof", "partial", io.ErrUnexpectedEOF, false, "panic in net/http handler: unexpected EOF"},
		{"abort-compressed", "partial", http.ErrAbortHandler, true, ""},
		{"panic-compressed", "partial", "boom", true, "panic in net/http handler: boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var secondServed atomic.Bool
			logs := &logRecorder{}
			closed := make(chan struct{}, 1)
			h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					secondServed.Store(true)
					return
				}
				_, _ = w.Write([]byte(tc.prefix))
				w.(http.Flusher).Flush() //nolint:forcetypeassert
				panic(tc.panic)
			})
			if tc.compressed {
				h = fasthttp.CompressHandler(h)
			}
			s := &fasthttp.Server{
				Handler: h,
				Logger:  logs,
				ConnState: func(_ net.Conn, st fasthttp.ConnState) {
					if st == fasthttp.StateClosed {
						select {
						case closed <- struct{}{}:
						default:
						}
					}
				},
			}
			ln := fasthttputil.NewInmemoryListener()
			go s.Serve(ln) //nolint:errcheck
			defer ln.Close()

			c, err := ln.Dial()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := c.Write([]byte(
				"GET / HTTP/1.1\r\nHost: a\r\nAccept-Encoding: gzip\r\n\r\nGET /second HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() {
				br := bufio.NewReader(c)
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					done <- fmt.Errorf("reading the flushed headers: %w", err)
					return
				}
				defer resp.Body.Close()
				first := make([]byte, len(tc.prefix))
				if _, err := io.ReadFull(resp.Body, first); err != nil {
					done <- err
					return
				}
				if _, err := io.ReadAll(resp.Body); err == nil && !tc.compressed {
					done <- errors.New("the aborted body ended in a clean EOF")
					return
				}
				if resp2, err := http.ReadResponse(br, nil); err == nil {
					_ = resp2.Body.Close()
					done <- errors.New("the connection served a second response after the abort")
					return
				}
				done <- nil
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the body of an aborted flushed response never ended")
			}
			if secondServed.Load() {
				t.Fatal("the handler ran for a pipelined request after the abort")
			}
			// The server logs, if at all, before it reports the connection closed.
			<-closed
			if got := logs.String(); !strings.Contains(got, tc.wantLog) || (tc.wantLog == "" && got != "") {
				t.Fatalf("server log = %q, want %q", got, tc.wantLog)
			}
		})
	}
}

// A HEAD response flushed before a panic still reaches the client with its
// headers, although the server skips the body that would have carried them.
func TestHandlerPanicAfterFlushOnHead(t *testing.T) {
	t.Parallel()

	logged := &logSignal{logged: make(chan struct{})}
	h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		panic("boom")
	})
	s := &fasthttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			h(ctx)
			// The panic is recorded before the server writes the response.
			<-logged.logged
		},
		Logger: logged,
	}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("HEAD / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodHead})
	if err != nil {
		t.Fatalf("reading the flushed headers: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

// logSignal closes logged on the first line logged.
type logSignal struct {
	once   sync.Once
	logged chan struct{}
}

func (l *logSignal) Printf(string, ...any) { l.once.Do(func() { close(l.logged) }) }

// Flush() puts the headers on the wire, with any bytes written before it,
// as in net/http.
func TestHandlerFlushSendsHeaders(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{"", "early bytes"} {
		release := make(chan struct{})
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Early", "1")
			_, _ = w.Write([]byte(prefix))
			w.(http.Flusher).Flush() //nolint:forcetypeassert
			<-release
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		flushed := make(chan error, 1)
		go func() {
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				flushed <- err
				return
			}
			defer resp.Body.Close()
			if resp.Header.Get("X-Early") != "1" {
				flushed <- fmt.Errorf("X-Early = %q, want 1", resp.Header.Get("X-Early"))
				return
			}
			body := make([]byte, len(prefix))
			if _, err := io.ReadFull(resp.Body, body); err != nil || string(body) != prefix {
				flushed <- fmt.Errorf("body prefix = %q (%v), want %q", body, err, prefix)
				return
			}
			flushed <- nil
			// Let the handler finish so Close can drain the body.
			<-release
		}()
		select {
		case err := <-flushed:
			if err != nil {
				t.Fatalf("prefix %q: %v", prefix, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("prefix %q: the flush did not reach the peer while the handler was still running", prefix)
		}
		close(release)
		_ = c.Close()
		_ = ln.Close()
	}
}

// A handler announces a trailer up front or sends one via http.TrailerPrefix;
// both reach the wire exactly once, on a chunked body, flushed or buffered.
// A header sent before Flush stays a header when a TrailerPrefix trailer of
// the same name follows: the client sees ["upfront"] and ["late"], as with
// net/http, not the upfront value repeated in the trailers.
func TestHandlerTrailerPrefixKeepsUpfrontHeader(t *testing.T) {
	t.Parallel()

	s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Mixed", "upfront")
		_, _ = w.Write([]byte("body"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		w.Header().Set(http.TrailerPrefix+"X-Mixed", "late")
	})}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	if got := resp.Header["X-Mixed"]; !slices.Equal(got, []string{"upfront"}) {
		t.Fatalf("header X-Mixed = %q, want [upfront]", got)
	}
	if got := resp.Trailer["X-Mixed"]; !slices.Equal(got, []string{"late"}) {
		t.Fatalf("trailer X-Mixed = %q, want [late]", got)
	}
}

// A buffered response that announces trailers keeps an upfront header when a
// TrailerPrefix trailer of the same name follows, as net/http does.
func TestHandlerBufferedTrailerPrefixKeepsUpfrontHeader(t *testing.T) {
	t.Parallel()

	s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fasthttp.HeaderTrailer, "X-Other")
		w.Header().Set("X-Mixed", "upfront")
		_, _ = w.Write([]byte("body"))
		w.Header().Set(http.TrailerPrefix+"X-Mixed", "late")
		w.Header().Set("X-Other", "other")
	})}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "body" {
		t.Fatalf("body = %q, %v", body, err)
	}
	if got := resp.Header["X-Mixed"]; !slices.Equal(got, []string{"upfront"}) {
		t.Fatalf("header X-Mixed = %q, want [upfront]", got)
	}
	if got := resp.Trailer["X-Mixed"]; !slices.Equal(got, []string{"late"}) {
		t.Fatalf("trailer X-Mixed = %q, want [late]", got)
	}
	if got := resp.Trailer["X-Other"]; !slices.Equal(got, []string{"other"}) || resp.Header["X-Other"] != nil {
		t.Fatalf("X-Other: trailer %q, header %q; want the value as a trailer only", got, resp.Header["X-Other"])
	}
}

// A buffered HEAD response that announces trailers has no body to carry
// them: nothing may follow its header block on the connection.
func TestHandlerBufferedHeadWithTrailersStaysFramed(t *testing.T) {
	t.Parallel()

	s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fasthttp.HeaderTrailer, "X-Sum")
		_, _ = w.Write([]byte("body"))
		w.Header().Set("X-Sum", "1")
	})}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("HEAD / HTTP/1.1\r\nHost: a\r\n\r\nGET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	head, err := http.ReadResponse(br, &http.Request{Method: http.MethodHead})
	if err != nil {
		t.Fatalf("HEAD response: %v", err)
	}
	_ = head.Body.Close()
	get, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("GET response after HEAD: %v", err)
	}
	defer get.Body.Close()
	if body, err := io.ReadAll(get.Body); err != nil || string(body) != "body" || get.Trailer.Get("X-Sum") != "1" {
		t.Fatalf("GET after HEAD: body %q, %v, trailer %q", body, err, get.Trailer)
	}
}

// A TrailerPrefix field present at the first Write makes a buffered response
// chunked with the trailer, as in net/http, whose framing is fixed then; one
// added afterwards is dropped, as net/http drops it.
func TestHandlerBufferedTrailerPrefixFollowsFirstWrite(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		header  bool   // WriteHeader before the prefix field commits the header first
		before  bool   // the prefix field precedes the first Write
		chunked bool   // an explicit chunked Transfer-Encoding
		length  string // a Content-Length that is no length, which net/http also chunks around
		size    int
	}{
		{false, true, false, "-", 4},
		{false, false, false, "-", 4},
		{false, false, false, "-", 2 * bufferBeforeChunkingSize},
		{true, true, false, "-", 4},
		{true, true, false, "-", 2 * bufferBeforeChunkingSize},
		{false, false, true, "-", 4},
		{false, false, false, "", 4},
		{false, false, false, "x", 4},
	} {
		before, sent := tc.before, (tc.before && !tc.header) || tc.chunked || tc.length != "-" || tc.size > bufferBeforeChunkingSize
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.chunked {
				w.Header().Set(fasthttp.HeaderTransferEncoding, "chunked")
			}
			if tc.length != "-" {
				w.Header().Set(fasthttp.HeaderContentLength, tc.length)
			}
			if tc.header {
				w.WriteHeader(http.StatusOK)
			}
			if before {
				w.Header().Set(http.TrailerPrefix+"X-Sum", "1")
			}
			_, _ = w.Write(bytes.Repeat([]byte("b"), tc.size))
			if !before {
				w.Header().Set(http.TrailerPrefix+"X-Sum", "1")
			}
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatal(err)
		}
		if got, chunked := resp.Trailer["X-Sum"], slices.Contains(resp.TransferEncoding, "chunked"); sent && (!chunked || !slices.Equal(got, []string{"1"})) || !sent && (chunked || got != nil) {
			t.Fatalf("%+v: chunked=%v trailer X-Sum=%q", tc, chunked, got)
		}
		_ = resp.Body.Close()
		_ = c.Close()
		_ = ln.Close()
	}
}

// Middleware that materializes the streamed body before the server writes
// the response ends the stream early; the trailers still register and no
// value is lost, the upfront one moving to the trailer section along with
// the announcement.
func TestHandlerTrailersSurviveBodyMaterialization(t *testing.T) {
	t.Parallel()

	h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Mixed", "upfront")
		_, _ = w.Write([]byte("body"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		w.Header().Set(http.TrailerPrefix+"X-Mixed", "late")
	})
	s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		h(ctx)
		if string(ctx.Response.Body()) != "body" {
			t.Errorf("materialized body = %q", ctx.Response.Body())
		}
	}}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "body" {
		t.Fatalf("body = %q, %v", body, err)
	}
	got := slices.Concat(resp.Header["X-Mixed"], resp.Trailer["X-Mixed"])
	if !slices.Equal(got, []string{"upfront", "late"}) {
		t.Fatalf("X-Mixed values = %q (header %q, trailer %q), want both", got, resp.Header["X-Mixed"], resp.Trailer["X-Mixed"])
	}
}

func TestHandlerForbiddenTrailerStaysHeader(t *testing.T) {
	t.Parallel()

	for _, flush := range []bool{false, true} {
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fasthttp.HeaderTrailer, "Content-Type, X-Ok")
			w.Header().Set(fasthttp.HeaderContentType, "application/json")
			_, _ = w.Write([]byte("{}"))
			if flush {
				w.(http.Flusher).Flush() //nolint:forcetypeassert
			}
			w.Header().Set("X-Ok", "done")
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(c)
		if err != nil {
			t.Fatal(err)
		}
		wire := string(raw)
		if strings.Count(wire, "Content-Type") != 1 || !strings.Contains(wire, "Content-Type: application/json\r\n") ||
			!strings.Contains(wire, "Trailer: X-Ok\r\n") || !strings.Contains(wire, "X-Ok: done") {
			t.Errorf("flush=%v: want the forbidden name as a header and X-Ok as the trailer in:\n%s", flush, wire)
		}
		_ = c.Close()
		_ = ln.Close()
	}
}

func TestHandlerExplicitContentLengthKeepsFraming(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		length, te string
		announce   bool
		late       string // set after the first Write, once the framing is fixed: the "length", the "trailer" announcement, a new "value", or the "only" value
	}{
		{"4", "", false, ""},
		{"4", "", true, ""},
		{"", "", true, ""},
		{"x", "", true, ""},
		{"4", "chunked", true, ""},
		{"", "identity", true, ""},
		{"4", "", true, "length"},
		{"", "", true, "trailer"},
		{"4", "", true, "value"},
		{"4", "", true, "only"},
	} {
		announce := tc.announce
		fixed := tc.te == "identity" || (tc.te == "" && tc.length == "4" && tc.late != "length") || tc.late == "trailer"
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.late != "length" {
				w.Header().Set(fasthttp.HeaderContentLength, tc.length)
			}
			if tc.te != "" {
				w.Header().Set(fasthttp.HeaderTransferEncoding, tc.te)
			}
			switch {
			case announce && tc.late != "trailer":
				w.Header().Set(fasthttp.HeaderTrailer, "X-Sum")
				if tc.late != "only" {
					w.Header().Set("X-Sum", "1")
				}
			case !announce:
				w.Header().Set(http.TrailerPrefix+"X-Sum", "1")
			}
			_, _ = w.Write([]byte("body"))
			switch tc.late {
			case "length":
				w.Header().Set(fasthttp.HeaderContentLength, tc.length)
			case "trailer", "only":
				w.Header().Set(fasthttp.HeaderTrailer, "X-Sum")
				w.Header().Set("X-Sum", "1")
			case "value":
				w.Header().Set("X-Sum", "2")
			}
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(c)
		if err != nil {
			t.Fatal(err)
		}
		wire := string(raw)
		if fixed {
			// The announced value is a header as committed, as net/http writes
			// its header block, and so is one announced too late; the prefix
			// value and a value set after the commit are dropped.
			wantHeader := announce && tc.late != "only"
			if !strings.Contains(wire, "Content-Length: 4\r\n") || strings.Contains(wire, "chunked") || !strings.HasSuffix(wire, "\r\n\r\nbody") ||
				strings.Contains(wire, "X-Sum: 1\r\n") != wantHeader || strings.Contains(wire, "X-Sum: 2") {
				t.Errorf("%+v: want fixed-length framing without trailers in:\n%s", tc, wire)
			}
		} else if !strings.Contains(wire, "chunked") || !strings.HasSuffix(wire, "0\r\nX-Sum: 1\r\n\r\n") {
			// An unusable length, or one beside a chunked encoding, is no explicit length.
			t.Errorf("%+v: want a chunked response with the trailer in:\n%s", tc, wire)
		}
		_ = c.Close()
		_ = ln.Close()
	}
}

func TestHandlerTrailerPrefixValuesComeFirst(t *testing.T) {
	t.Parallel()

	for range 8 {
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fasthttp.HeaderTrailer, "X-T")
			_, _ = w.Write([]byte("body"))
			w.Header().Set("X-T", "announced")
			w.Header().Set(http.TrailerPrefix+"X-T", "prefixed")
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatal(err)
		}
		if got := resp.Trailer["X-T"]; !slices.Equal(got, []string{"prefixed", "announced"}) {
			t.Fatalf("trailer X-T = %q, want the prefix value first", got)
		}
		_ = resp.Body.Close()
		_ = c.Close()
		_ = ln.Close()
	}
}

func TestHandlerFlushedFixedFramingDropsTrailers(t *testing.T) {
	t.Parallel()

	for _, te := range []string{"", "identity"} {
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if te != "" {
				w.Header().Set(fasthttp.HeaderTransferEncoding, te)
			} else {
				w.Header().Set(fasthttp.HeaderContentLength, "4")
			}
			w.Header().Set(fasthttp.HeaderTrailer, "X-Sum")
			w.Header().Set("X-Sum", "1")
			_, _ = w.Write([]byte("body"))
			w.(http.Flusher).Flush() //nolint:forcetypeassert
			w.Header().Set("X-Sum", "2")
			w.Header().Set(http.TrailerPrefix+"X-Late", "late")
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(c)
		if err != nil {
			t.Fatal(err)
		}
		// The committed value is a header; nothing set after the flush is sent.
		if wire := string(raw); !strings.Contains(wire, "X-Sum: 1\r\n") || strings.Contains(wire, "X-Sum: 2") || strings.Contains(wire, "X-Late") || strings.Contains(wire, "Trailer:") {
			t.Errorf("te=%q: want the committed value as a header and no trailers in:\n%s", te, wire)
		}
		_ = c.Close()
		_ = ln.Close()
	}
}

func TestHandlerAnnouncedValueWithoutTrailerSection(t *testing.T) {
	t.Parallel()

	// HEAD and HTTP/1.0 carry no trailers: the announced name keeps the value
	// committed with the header as a header, as net/http writes it.
	for _, request := range []string{"HEAD / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n", "GET / HTTP/1.0\r\nHost: a\r\n\r\n"} {
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fasthttp.HeaderTrailer, "X-Sum")
			w.Header().Set("X-Sum", "1")
			_, _ = w.Write([]byte("body"))
			w.Header().Set("X-Sum", "2")
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte(request)); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(c)
		if err != nil {
			t.Fatal(err)
		}
		if wire := string(raw); !strings.Contains(wire, "X-Sum: 1\r\n") || strings.Contains(wire, "X-Sum: 2") || strings.Contains(wire, "chunked") {
			t.Errorf("%q: want the committed value as a header and no trailer section in:\n%s", request, wire)
		}
		_ = c.Close()
		_ = ln.Close()
	}
}

func TestHandlerTrailersKeepDateAndRepeatedServer(t *testing.T) {
	t.Parallel()

	const date = "Mon, 28 Sep 2026 00:00:00 GMT"
	for _, flush := range []bool{false, true} {
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fasthttp.HeaderTrailer, "Date, Server")
			_, _ = w.Write([]byte("body"))
			if flush {
				w.(http.Flusher).Flush() //nolint:forcetypeassert
			}
			w.Header().Add(fasthttp.HeaderServer, "one")
			w.Header().Add(fasthttp.HeaderServer, "two")
			w.Header().Set(fasthttp.HeaderDate, date)
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatal(err)
		}
		if got := resp.Trailer.Values(fasthttp.HeaderServer); !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("flush=%v: trailer Server = %q, want both values", flush, got)
		}
		if got := resp.Trailer.Values(fasthttp.HeaderDate); !slices.Equal(got, []string{date}) {
			t.Errorf("flush=%v: trailer Date = %q, want the handler's", flush, got)
		}
		_ = resp.Body.Close()
		_ = c.Close()
		_ = ln.Close()
	}
}

func TestHandlerWritesTrailers(t *testing.T) {
	t.Parallel()

	for _, flush := range []bool{false, true} {
		s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fasthttp.HeaderTrailer, "X-Result")
			_, _ = w.Write([]byte("body"))
			if flush {
				w.(http.Flusher).Flush() //nolint:forcetypeassert
			}
			w.Header().Add("X-Result", "done")
			w.Header().Add("X-Result", "twice")
			w.Header().Set(http.TrailerPrefix+"X-Late", "late")
		})}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck

		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(c)
		if err != nil {
			t.Fatal(err)
		}
		wire := string(raw)
		for _, want := range []string{"Transfer-Encoding: chunked", "X-Result: done", "X-Result: twice", "X-Late: late"} {
			if strings.Count(wire, want) != 1 {
				t.Errorf("flush=%v: %q not exactly once in:\n%s", flush, want, wire)
			}
		}
		if strings.Count(wire, "X-Result") != 3 { // the announcement plus both trailer lines
			t.Errorf("flush=%v: wrong X-Result count in:\n%s", flush, wire)
		}
		_ = c.Close()
		_ = ln.Close()
	}
}

// A compression goroutine may reach the end of the stream while the server
// closes it early; the trailers must not land on a response it then resets.
func TestStreamBodyTrailersAfterClose(t *testing.T) {
	t.Parallel()

	for range 500 {
		var ctx fasthttp.RequestCtx
		w := acquireWriter(&ctx)
		w.Header().Set(fasthttp.HeaderTrailer, "X-Sum")
		w.Header().Set("X-Sum", "1")
		w.pr, w.pw = io.Pipe()
		b := &streamBody{w: w, announced: announceTrailers(&ctx, w.Header()[fasthttp.HeaderTrailer]), trailers: true}

		reading, read := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(read)
			close(reading)
			_, _ = b.Read(make([]byte, 1))
		}()
		<-reading
		// The handler returns as the server gives up on the stream.
		_ = w.pw.Close()
		_ = b.Close()
		ctx.Response.Reset()
		<-read
	}
}

type unwrapResponseWriter struct {
	http.ResponseWriter
}

func (u *unwrapResponseWriter) Unwrap() http.ResponseWriter {
	return u.ResponseWriter
}

func TestResponseControllerDeadlines(t *testing.T) {
	t.Parallel()

	// Direct tests on writer with nil ctx
	w := &writer{}
	d := time.Now().Add(time.Second)
	if err := w.SetReadDeadline(d); !errors.Is(err, fasthttp.ErrNilConnection) {
		t.Fatalf("expected ErrNilConnection, got %v", err)
	}
	if err := w.SetWriteDeadline(d); !errors.Is(err, fasthttp.ErrNilConnection) {
		t.Fatalf("expected ErrNilConnection, got %v", err)
	}

	var (
		directReadErr, directWriteErr   error
		wrappedReadErr, wrappedWriteErr error
		implementsRead, implementsWrite bool
	)

	s := &fasthttp.Server{
		Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := w.(interface{ SetReadDeadline(time.Time) error }); ok {
				implementsRead = true
			}
			if _, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
				implementsWrite = true
			}

			// Test direct http.ResponseController
			rc := http.NewResponseController(w)
			directReadErr = rc.SetReadDeadline(time.Now().Add(5 * time.Second))
			directWriteErr = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))

			// Test wrapped ResponseController with Unwrap()
			wrappedRC := http.NewResponseController(&unwrapResponseWriter{ResponseWriter: w})
			wrappedReadErr = wrappedRC.SetReadDeadline(time.Now().Add(5 * time.Second))
			wrappedWriteErr = wrappedRC.SetWriteDeadline(time.Now().Add(5 * time.Second))

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}),
	}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	_ = resp.Body.Close()

	if !implementsRead {
		t.Fatal("expected ResponseWriter to implement SetReadDeadline")
	}
	if !implementsWrite {
		t.Fatal("expected ResponseWriter to implement SetWriteDeadline")
	}
	if directReadErr != nil {
		t.Fatalf("unexpected directReadErr: %v", directReadErr)
	}
	if directWriteErr != nil {
		t.Fatalf("unexpected directWriteErr: %v", directWriteErr)
	}
	if wrappedReadErr != nil {
		t.Fatalf("unexpected wrappedReadErr: %v", wrappedReadErr)
	}
	if wrappedWriteErr != nil {
		t.Fatalf("unexpected wrappedWriteErr: %v", wrappedWriteErr)
	}
}

func TestResponseControllerDeadlinesAfterInit(t *testing.T) {
	t.Parallel()

	var req fasthttp.Request
	req.SetRequestURI("http://example.com/")
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)

	var readErr, writeErr error
	h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		readErr = rc.SetReadDeadline(time.Time{})
		writeErr = rc.SetWriteDeadline(time.Time{})
	})
	h(&ctx)
	if !errors.Is(readErr, http.ErrNotSupported) {
		t.Errorf("SetReadDeadline: got %v, want http.ErrNotSupported", readErr)
	}
	if !errors.Is(writeErr, http.ErrNotSupported) {
		t.Errorf("SetWriteDeadline: got %v, want http.ErrNotSupported", writeErr)
	}
}

func TestResponseControllerStreamingWriteDeadlineOverride(t *testing.T) {
	t.Parallel()

	s := &fasthttp.Server{
		WriteTimeout: 40 * time.Millisecond,
		Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if err := rc.SetWriteDeadline(time.Time{}); err != nil {
				t.Errorf("unexpected SetWriteDeadline error: %v", err)
			}
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(120 * time.Millisecond)
			_, _ = w.Write([]byte("streaming body content"))
		}),
	}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if string(body) != "streaming body content" {
		t.Fatalf("unexpected body: %q", string(body))
	}
}

func TestResponseControllerStreamingPostFlushWriteDeadlineClear(t *testing.T) {
	t.Parallel()

	for i := range 5 {
		t.Run(fmt.Sprintf("iter-%d", i), func(t *testing.T) {
			t.Parallel()

			s := &fasthttp.Server{
				WriteTimeout: 40 * time.Millisecond,
				Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					rc := http.NewResponseController(w)
					if err := rc.SetWriteDeadline(time.Time{}); err != nil {
						t.Errorf("unexpected SetWriteDeadline error: %v", err)
					}
					time.Sleep(120 * time.Millisecond)
					_, _ = w.Write([]byte("streaming body content"))
				}),
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go s.Serve(ln) //nolint:errcheck
			defer ln.Close()

			c, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatalf("reading response: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("reading body: %v", err)
			}
			if string(body) != "streaming body content" {
				t.Fatalf("unexpected body: %q", string(body))
			}
		})
	}
}

func TestResponseControllerKeepAliveDeadlinesCleared(t *testing.T) {
	t.Parallel()

	for _, deadlineType := range []string{"read", "write"} {
		t.Run(deadlineType, func(t *testing.T) {
			var requestCount atomic.Int64
			s := &fasthttp.Server{
				ReadTimeout:  0,
				IdleTimeout:  0,
				WriteTimeout: 0,
				Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reqNum := requestCount.Add(1)
					rc := http.NewResponseController(w)
					if reqNum == 1 {
						deadline := time.Now().Add(100 * time.Millisecond)
						if deadlineType == "read" {
							if err := rc.SetReadDeadline(deadline); err != nil {
								t.Errorf("SetReadDeadline error: %v", err)
							}
						} else {
							if err := rc.SetWriteDeadline(deadline); err != nil {
								t.Errorf("SetWriteDeadline error: %v", err)
							}
						}
					}
					w.WriteHeader(http.StatusOK)
					fmt.Fprintf(w, "resp-%d", reqNum)
				}),
			}
			ln := fasthttputil.NewInmemoryListener()
			go s.Serve(ln) //nolint:errcheck
			defer ln.Close()

			c, err := ln.Dial()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			br := bufio.NewReader(c)

			// First request
			if _, err := c.Write([]byte("GET /req1 HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			resp1, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("reading response 1: %v", err)
			}
			body1, err := io.ReadAll(resp1.Body)
			_ = resp1.Body.Close()
			if err != nil || string(body1) != "resp-1" {
				t.Fatalf("response 1 unexpected: body=%q, err=%v", string(body1), err)
			}

			// Wait for the 100ms deadline to expire
			time.Sleep(150 * time.Millisecond)

			// Second request on the same keep-alive connection
			if _, err := c.Write([]byte("GET /req2 HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
				t.Fatalf("writing request 2: %v", err)
			}
			resp2, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("reading response 2: %v", err)
			}
			body2, err := io.ReadAll(resp2.Body)
			_ = resp2.Body.Close()
			if err != nil || string(body2) != "resp-2" {
				t.Fatalf("response 2 unexpected: body=%q, err=%v", string(body2), err)
			}
		})
	}
}

func TestResponseControllerKeepAliveStreamingHeadNoDeadlineLeak(t *testing.T) {
	t.Parallel()

	var reqCount atomic.Int64
	deadlineApplied := make(chan struct{})

	s := &fasthttp.Server{
		Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			if n == 1 {
				rc := http.NewResponseController(w)
				w.WriteHeader(http.StatusOK)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				go func() {
					for range 50 {
						_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Millisecond))
						_ = rc.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
					}
					close(deadlineApplied)
				}()
			} else {
				// Sleep longer than the 10ms deadline set by the first request.
				// If the deadline leaked into this request, writing will fail.
				time.Sleep(50 * time.Millisecond)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("second ok"))
			}
		}),
	}

	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	br := bufio.NewReader(c)

	// Send HEAD request
	if _, err := c.Write([]byte("HEAD /head HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp1, err := http.ReadResponse(br, &http.Request{Method: http.MethodHead})
	if err != nil {
		t.Fatalf("reading HEAD response: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("unexpected HEAD status: %d", resp1.StatusCode)
	}

	<-deadlineApplied

	// Send second request on the same keep-alive connection
	if _, err := c.Write([]byte("GET /second HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp2, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("reading second response: %v", err)
	}
	body2, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if err != nil {
		t.Fatalf("reading second body: %v", err)
	}
	if string(body2) != "second ok" {
		t.Fatalf("unexpected second body: %q", string(body2))
	}
}

func TestResponseControllerDeadlinesAfterReleaseWriter(t *testing.T) {
	t.Parallel()

	var releasedWriter *writer
	done := make(chan struct{})

	s := &fasthttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			w := acquireWriter(ctx)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			releaseWriter(w)
			releasedWriter = w
			close(done)
		},
	}

	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}

	var resp fasthttp.Response
	br := bufio.NewReader(c)
	if err := resp.Read(br); err != nil {
		t.Fatal(err)
	}

	<-done

	d := time.Now().Add(time.Second)
	if err := releasedWriter.SetReadDeadline(d); !errors.Is(err, fasthttp.ErrNilConnection) {
		t.Fatalf("expected ErrNilConnection, got %v", err)
	}
	if err := releasedWriter.SetWriteDeadline(d); !errors.Is(err, fasthttp.ErrNilConnection) {
		t.Fatalf("expected ErrNilConnection, got %v", err)
	}
}

func TestNewFastHTTPHandlerNoContentTypeSniffWithContentEncoding(t *testing.T) {
	t.Parallel()

	// A gzip stream, which http.DetectContentType reports as application/x-gzip.
	body := []byte("\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\xff")

	for _, flush := range []bool{false, true} {
		handler := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(body) //nolint:errcheck
			if flush {
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Errorf("flush failed: %v", err)
				}
			}
		}))

		var ctx fasthttp.RequestCtx
		var req fasthttp.Request
		req.SetRequestURI("http://example.com/")
		ctx.Init(&req, nil, nil)
		handler(&ctx)

		// net/http does not sniff the Content-Type of an encoded body.
		if ct := ctx.Response.Header.ContentType(); len(ct) != 0 {
			t.Fatalf("flush=%v: unexpected Content-Type %q for a body with Content-Encoding", flush, ct)
		}
		if ce := ctx.Response.Header.ContentEncoding(); string(ce) != "gzip" {
			t.Fatalf("flush=%v: unexpected Content-Encoding %q, expecting %q", flush, ce, "gzip")
		}
	}
}

// contentTypeValues serves h through the adaptor and through net/http and
// returns the Content-Type fields each of them sent.
func contentTypeValues(t *testing.T, h http.HandlerFunc) (adaptor, std []string) {
	t.Helper()

	get := func(c net.Conn) []string {
		defer c.Close()
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || len(body) == 0 {
			t.Fatalf("body %q, %v", body, err)
		}
		return resp.Header.Values("Content-Type")
	}

	s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(h)}
	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()
	go s.Serve(ln) //nolint:errcheck
	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	adaptor = get(c)

	srv := httptest.NewServer(h)
	defer srv.Close()
	c, err = net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return adaptor, get(c)
}

// A handler turns the Content-Type header off by setting it to nil, as the
// http.ResponseWriter docs describe and http.ServeContent honors; net/http
// then sends none. The adaptor must not send fasthttp's default in its place.
func TestHandlerNilContentTypeSendsNone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		std  []string // what net/http sends, where the adaptor differs
	}{
		{name: "buffered", h: func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("<html>"))
		}},
		{name: "flushed", h: func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("<html>"))
			w.(http.Flusher).Flush() //nolint:forcetypeassert
		}},
		{name: "ServeContent", h: func(w http.ResponseWriter, r *http.Request) {
			w.Header()["Content-Type"] = nil
			http.ServeContent(w, r, "f.txt", time.Unix(0, 0), strings.NewReader("0123456789"))
		}},
		// net/http sends an explicitly empty value as one empty field.
		// fasthttp cannot write an empty Content-Type, so the adaptor sends
		// none.
		{name: "empty value", h: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "")
			_, _ = w.Write([]byte("<html>"))
		}, std: []string{""}},
	} {
		adaptor, std := contentTypeValues(t, tc.h)
		if len(adaptor) != 0 {
			t.Errorf("%s: Content-Type = %q, want none", tc.name, adaptor)
		}
		if !slices.Equal(std, tc.std) {
			t.Errorf("%s: net/http sent Content-Type %q, want %q", tc.name, std, tc.std)
		}
	}
}

func TestNewFastHTTPHandlerContentTypeSniffWithLateContentEncoding(t *testing.T) {
	t.Parallel()

	for _, flush := range []bool{false, true} {
		handler := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			// Set after the header is committed, so net/http ignores it.
			w.Header().Set("Content-Encoding", "gzip")
			w.Write([]byte("hello")) //nolint:errcheck
			if flush {
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Errorf("flush failed: %v", err)
				}
			}
		}))

		var ctx fasthttp.RequestCtx
		var req fasthttp.Request
		req.SetRequestURI("http://example.com/")
		ctx.Init(&req, nil, nil)
		handler(&ctx)

		// The body is still sniffed, as the header was committed without a Content-Encoding.
		if ct := ctx.Response.Header.ContentType(); string(ct) != "text/plain; charset=utf-8" {
			t.Errorf("flush=%v: unexpected Content-Type %q, expecting %q", flush, ct, "text/plain; charset=utf-8")
		}
	}
}

// net/http commits the header at WriteHeader or the first Write. A
// Content-Type set to nil after that is too late to turn the header off: the
// type is still sniffed from the body.
func TestHandlerLateNilContentTypeIsIgnored(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
	}{
		{"WriteHeader", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("<html>"))
		}},
		{"WriteHeader, flushed", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("<html>"))
			w.(http.Flusher).Flush() //nolint:forcetypeassert
		}},
		{"Write", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>"))
			w.Header()["Content-Type"] = nil
		}},
		{"Write, flushed", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>"))
			w.Header()["Content-Type"] = nil
			w.(http.Flusher).Flush() //nolint:forcetypeassert
		}},
	} {
		want := []string{"text/html; charset=utf-8"}
		adaptor, std := contentTypeValues(t, tc.h)
		if !slices.Equal(adaptor, want) {
			t.Errorf("%s: Content-Type = %q, want %q", tc.name, adaptor, want)
		}
		if !slices.Equal(std, want) {
			t.Errorf("%s: net/http sent Content-Type %q, want %q", tc.name, std, want)
		}
	}
}

// A []byte user value can be a part of the request, here its body. After
// Hijack the server goes on with the RequestCtx, and the handler's context
// has a copy of the value, as it has after Flush.
func TestHandlerContextBytesOutliveHijack(t *testing.T) {
	rewritten := make(chan struct{})
	got := make(chan string, 1)
	adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		<-rewritten
		v, _ := r.Context().Value("body").([]byte)
		got <- string(v)
	})
	s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue("body", ctx.PostBody())
		adapted(ctx)
		ctx.Request.SetBodyString("two")
		close(rewritten)
	}}
	client, server := net.Pipe()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	go func() { _ = s.ServeConn(server) }()
	if _, err := io.WriteString(client, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\none"); err != nil {
		t.Fatal(err)
	}
	select {
	case seen := <-got:
		if seen != "one" {
			t.Fatalf("after Hijack the handler read the []byte context value %q, want its own: \"one\"", seen)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not resume")
	}
}

// Copy a 1 MiB request body directly, through a wrapper, or through a
// wrapper that stops after forwarding only part of it.
func BenchmarkHandlerCopyRequestBody(b *testing.B) {
	body := bytes.Repeat([]byte("a"), 1<<20)
	// want is how much of the body is copied, and response how much of
	// that to the response.
	run := func(name string, want, response int, copyBody func(http.ResponseWriter, io.Reader) (int64, error)) {
		b.Run(name, func(b *testing.B) {
			var n int64
			var err, wantErr error
			if want < len(body) {
				wantErr = io.ErrShortWrite
			}
			handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n, err = copyBody(w, r.Body)
			})
			var ctx fasthttp.RequestCtx
			b.ReportAllocs()
			b.SetBytes(int64(want))
			for b.Loop() {
				ctx.Request.Reset()
				ctx.Response.Reset()
				ctx.Request.Header.SetMethod(fasthttp.MethodPost)
				ctx.Request.SetRequestURI("http://example.com/")
				ctx.Request.SetBody(body)
				handler(&ctx)
				if n != int64(want) || !errors.Is(err, wantErr) || len(ctx.Response.Body()) != response {
					b.Fatalf("copied (%d, %v) with %d response bytes, want (%d, %v) with %d", n, err, len(ctx.Response.Body()), want, wantErr, response)
				}
			}
		})
	}
	run("response writer", len(body), len(body), func(w http.ResponseWriter, body io.Reader) (int64, error) {
		return io.Copy(w, body)
	})
	run("wrapped response writer", len(body), len(body), func(w http.ResponseWriter, body io.Reader) (int64, error) {
		return io.Copy(struct{ http.ResponseWriter }{w}, body)
	})
	run("buffered response writer", len(body), len(body), bufferedCopy(32<<10))
	for _, limit := range []int{512, 32<<10 + 1} {
		run(fmt.Sprintf("stop after %d bytes", limit), limit, limit, func(w http.ResponseWriter, body io.Reader) (int64, error) {
			return copyUntilStopped(w, body, limit)
		})
	}
	run("bytes.Buffer", len(body), 0, func(_ http.ResponseWriter, body io.Reader) (int64, error) {
		return io.Copy(new(bytes.Buffer), body)
	})
	run("strings.Builder", len(body), 0, func(_ http.ResponseWriter, body io.Reader) (int64, error) {
		return io.Copy(new(strings.Builder), body)
	})
	run("io.Discard", len(body), 0, func(_ http.ResponseWriter, body io.Reader) (int64, error) {
		return io.Copy(io.Discard, body)
	})
}
