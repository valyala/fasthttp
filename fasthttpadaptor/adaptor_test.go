package fasthttpadaptor

import (
	"bufio"
	"bytes"
	"context"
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
	"runtime"
	"slices"
	"strconv"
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
						if path == "deadline-error" {
							// Clearing the deadlines will fail.
							_ = ctx.Conn().Close()
						}
						handler(ctx)
						switch path {
						case "connection-close":
							ctx.HijackSetNoResponse(false)
							ctx.Response.SetConnectionClose()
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

// The server may be done with the RequestCtx when a handler panics after
// Hijack: the panic is logged for its own request, without the RequestCtx.
func TestHandlerPanicAfterHijack(t *testing.T) {
	const logged = "pipe - GET /ws?u=1 - panic in net/http handler: boom"
	for _, tc := range []struct {
		name     string
		panic    any
		released bool
		wantLog  string
	}{
		{"connection open", "boom", false, logged},
		{"RequestCtx reused", "boom", true, logged},
		{"abort", http.ErrAbortHandler, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var servedCtx *fasthttp.RequestCtx
				logs := &logRecorder{}
				doPanic := make(chan struct{})
				handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if tc.released {
						_ = conn.Close()
					}
					<-doPanic
					panic(tc.panic)
				})
				s := &fasthttp.Server{
					Logger: logs,
					Handler: func(ctx *fasthttp.RequestCtx) {
						servedCtx = ctx
						handler(ctx)
					},
				}
				client, server := net.Pipe()
				defer client.Close()
				go s.ServeConn(server) //nolint:errcheck
				if _, err := io.WriteString(client, "GET /ws?u=1 HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if tc.released {
					// As the server does for the next request.
					servedCtx.Request.SetRequestURI("/other")
				}
				close(doPanic)
				synctest.Wait()
				if got := logs.String(); got != tc.wantLog {
					t.Errorf("server log = %q, want %q", got, tc.wantLog)
				}
			})
		})
	}
}

// slowClearConn takes a minute to return from clearing the deadlines once the
// handler has set its own, to delay the server if it still clears them.
type slowClearConn struct {
	net.Conn

	deadlineSet chan struct{}
}

func (c *slowClearConn) SetDeadline(t time.Time) error {
	err := c.Conn.SetDeadline(t)
	select {
	case <-c.deadlineSet:
		time.Sleep(time.Minute)
	default:
	}
	return err
}

func TestHijackDeadlines(t *testing.T) {
	for _, tt := range []struct {
		name        string
		set         func(net.Conn, time.Time) error
		read, write error
	}{
		// The server's own timeouts don't apply to the hijacked connection.
		{name: "none", set: func(net.Conn, time.Time) error { return nil }},
		{name: "both", set: net.Conn.SetDeadline, read: os.ErrDeadlineExceeded, write: os.ErrDeadlineExceeded},
		{name: "read", set: net.Conn.SetReadDeadline, read: os.ErrDeadlineExceeded},
		{name: "write", set: net.Conn.SetWriteDeadline, write: os.ErrDeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := net.Pipe()
				deadlineSet := make(chan struct{})
				adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					// Outlast the server's ReadTimeout.
					time.Sleep(15 * time.Second)
					c, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						close(deadlineSet)
						return
					}
					defer c.Close()
					if err := tt.set(c, time.Now().Add(5*time.Second)); err != nil {
						t.Error(err)
					}
					close(deadlineSet)
					b := make([]byte, 1)
					if _, err := c.Read(b); !errors.Is(err, tt.read) {
						t.Errorf("Read error = %v, want %v", err, tt.read)
					}
					if _, err := c.Write(b); !errors.Is(err, tt.write) {
						t.Errorf("Write error = %v, want %v", err, tt.write)
					}
				})
				s := &fasthttp.Server{
					ReadTimeout:  10 * time.Second,
					WriteTimeout: 10 * time.Second,
					Handler: func(ctx *fasthttp.RequestCtx) {
						adapted(ctx)
						// The server takes over after the handler set its deadline.
						<-deadlineSet
					},
				}
				var wg sync.WaitGroup
				defer wg.Wait()
				wg.Go(func() { _ = s.ServeConn(&slowClearConn{Conn: server, deadlineSet: deadlineSet}) })
				if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: example.org\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				// Send a byte once every deadline has passed, and read only then.
				time.Sleep(30 * time.Second)
				go client.Write([]byte("a")) //nolint:errcheck
				_, _ = io.Copy(io.Discard, client)
				_ = client.Close()
			})
		})
	}
}

// limitedWriteDeadlineConn fails SetWriteDeadline after the first n calls.
type limitedWriteDeadlineConn struct {
	net.Conn

	n int
}

func (c *limitedWriteDeadlineConn) SetWriteDeadline(t time.Time) error {
	if c.n == 0 {
		return errors.ErrUnsupported
	}
	c.n--
	return c.Conn.SetWriteDeadline(t)
}

// Hijack sends the response held back for a pipelined request before the
// handler gets the connection, and does so under the request's write timeout.
func TestHijackFlushesPipelinedResponse(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		timeout               time.Duration
		headerTimeout         time.Duration // WriteTimeout from HeaderReceived
		deadlines             int           // SetWriteDeadline calls that succeed
		wantHijack, wantServe error
	}{
		{"success", time.Second, 0, 2, nil, nil},
		{"timeout", time.Second, 0, 2, os.ErrDeadlineExceeded, os.ErrDeadlineExceeded},
		{"HeaderReceived timeout", time.Hour, time.Second, 2, os.ErrDeadlineExceeded, os.ErrDeadlineExceeded},
		// Without a timeout there is no deadline to set.
		{"no timeout", 0, 0, 0, nil, nil},
		{"deadline error", time.Second, 0, 1, errors.ErrUnsupported, errors.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hijack := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					c, _, err := http.NewResponseController(w).Hijack()
					if !errors.Is(err, tc.wantHijack) {
						t.Errorf("Hijack error = %v, want %v", err, tc.wantHijack)
					}
					if err != nil {
						return
					}
					if tc.wantHijack == nil {
						_, _ = io.WriteString(c, "hijacked")
					}
					_ = c.Close()
				})
				s := &fasthttp.Server{
					WriteTimeout:  tc.timeout,
					NoDefaultDate: true,
					Logger:        &logRecorder{},
					Handler: func(ctx *fasthttp.RequestCtx) {
						if string(ctx.Path()) == "/hijack" {
							hijack(ctx)
							return
						}
						ctx.SetBodyString("first")
					},
				}
				if tc.headerTimeout > 0 {
					s.HeaderReceived = func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
						return fasthttp.RequestConfig{WriteTimeout: tc.headerTimeout}
					}
				}
				client, server := net.Pipe()
				served := make(chan error, 1)
				go func() { served <- s.ServeConn(&limitedWriteDeadlineConn{server, tc.deadlines}) }()
				if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"+
					"GET /hijack HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				if !errors.Is(tc.wantHijack, os.ErrDeadlineExceeded) {
					got, err := io.ReadAll(client)
					if err != nil {
						t.Error(err)
					}
					if tc.wantHijack == nil && !strings.HasSuffix(string(got), "\r\n\r\nfirsthijacked") {
						t.Errorf("client read %q, want the first response, then the handler's bytes", got)
					}
				} else {
					time.Sleep(10 * time.Second)
				}
				// Unblocks a server that has no write deadline.
				_ = client.Close()
				if err := <-served; !errors.Is(err, tc.wantServe) {
					t.Errorf("ServeConn returned %v, want %v", err, tc.wantServe)
				}
			})
		})
	}
}

// A timeout handler that expires while Hijack sends the response held back for
// a pipelined request doesn't answer as well, and Hijack fails once one has
// answered: the connection has one owner.
func TestHijackTimeout(t *testing.T) {
	const timeout = 50 * time.Millisecond
	for _, tc := range []struct {
		name       string
		late       bool // Hijack only after the timeout
		wantHijack error
		want       string
	}{
		{"during the flush", false, nil, "firsthijacked"},
		{"before Hijack", true, http.ErrHandlerTimeout, "last"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hijackErr := make(chan error, 1)
			timedOut := make(chan struct{})
			hijack := fasthttp.TimeoutHandler(NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.late {
					<-timedOut
				}
				c, _, err := http.NewResponseController(w).Hijack()
				hijackErr <- err
				if err == nil {
					_, _ = io.WriteString(c, "hijacked")
					_ = c.Close()
				}
			}), timeout, "timeout")
			s := &fasthttp.Server{
				Handler: func(ctx *fasthttp.RequestCtx) {
					switch string(ctx.Path()) {
					case "/hijack":
						hijack(ctx)
						close(timedOut)
					case "/last":
						ctx.SetConnectionClose()
						ctx.SetBodyString("last")
					default:
						ctx.SetBodyString("first")
					}
				},
			}
			client, server := net.Pipe()
			defer client.Close()
			go s.ServeConn(server) //nolint:errcheck
			if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"+
				"GET /hijack HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			// The client doesn't read until the timeout has passed.
			time.Sleep(3 * timeout)
			if tc.late {
				// The connection is still the server's.
				if err := <-hijackErr; !errors.Is(err, tc.wantHijack) {
					t.Errorf("Hijack error = %v, want %v", err, tc.wantHijack)
				}
				go io.WriteString(client, "GET /last HTTP/1.1\r\nHost: a\r\n\r\n") //nolint:errcheck
			}
			got, err := io.ReadAll(client)
			if err != nil {
				t.Error(err)
			}
			if !strings.HasSuffix(string(got), "\r\n\r\n"+tc.want) || strings.Contains(string(got), " 408 ") != tc.late {
				t.Errorf("client read %q", got)
			}
			if !tc.late {
				if err := <-hijackErr; !errors.Is(err, tc.wantHijack) {
					t.Errorf("Hijack error = %v, want %v", err, tc.wantHijack)
				}
			}
		})
	}
}

// The reader Hijack returns starts with what the client sent right after the
// request, and Buffered reports it, as in net/http.
func TestHijackEarlyBytes(t *testing.T) {
	early := strings.Repeat("early", 1000)
	for _, tc := range []struct{ name, header, body, early string }{
		{"none", "GET / HTTP/1.1\r\nHost: a\r\n\r\n", "", ""},
		{"no body", "GET / HTTP/1.1\r\nHost: a\r\n\r\n", "", early},
		{"body", "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 4\r\n\r\nbody", "", early},
		// A streamed body is read, with the early bytes, once the handler runs.
		{"late body", "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n", "4\r\nbody\r\n0\r\n\r\n", early},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				client, server := net.Pipe()
				defer client.Close()
				s := &fasthttp.Server{
					ReadBufferSize:    8192,
					StreamRequestBody: stream,
					Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						c, rw, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						defer c.Close()
						if n := rw.Reader.Buffered(); n != len(tc.early) {
							t.Errorf("Buffered() = %d, want %d", n, len(tc.early))
						}
						_, _ = io.CopyN(c, rw, int64(len(tc.early)+len("late")))
					}),
				}
				go s.ServeConn(server) //nolint:errcheck
				if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				go func() {
					// The server reads the early bytes along with what is
					// written before them.
					last := tc.header
					if tc.body != "" {
						_, _ = io.WriteString(client, tc.header)
						last = tc.body
					}
					_, _ = io.WriteString(client, last+tc.early)
					_, _ = io.WriteString(client, "late")
				}()
				got, err := io.ReadAll(client)
				if want := tc.early + "late"; err != nil || string(got) != want {
					t.Errorf("handler read %d bytes, %v, want %d", len(got), err, len(want))
				}
			})
		}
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
	w.pr, w.pw = newPipe()
	w.streaming.Store(true)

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

func TestNewFastHTTPHandlerWriteAfterReturn(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		body    string
		abort   bool
		preset  int
		wantN   int
		wantErr error
	}{
		{"no write", "", false, 0, 4, nil},
		{"earlier write", "hello", false, 0, 4, nil},
		{"abort", "", true, 0, 4, nil},
		{"preset", "", false, http.StatusNoContent, 0, http.ErrBodyNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var ctx fasthttp.RequestCtx
			ctx.Request.SetRequestURI("/")
			if tc.preset != 0 {
				ctx.SetStatusCode(tc.preset)
			}
			var saved http.ResponseWriter
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				saved = w
				if tc.body != "" {
					if _, err := io.WriteString(w, tc.body); err != nil {
						t.Error(err)
					}
				}
				if tc.abort {
					panic(http.ErrAbortHandler)
				}
			})(&ctx)

			if n, err := saved.Write([]byte("late")); n != tc.wantN || err != tc.wantErr {
				t.Fatalf("late Write = (%d, %v), want (%d, %v)", n, err, tc.wantN, tc.wantErr)
			}
			if got := string(ctx.Response.Body()); got != tc.body {
				t.Fatalf("body after late Write = %q, want %q", got, tc.body)
			}
		})
	}
}

func TestNewFastHTTPHandlerBodilessWrites(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		method  string
		preset  int
		status  int
		wantN   int
		wantErr error
	}{
		{"switch", http.MethodGet, 0, http.StatusSwitchingProtocols, 0, http.ErrBodyNotAllowed},
		{"no content", http.MethodGet, 0, http.StatusNoContent, 0, http.ErrBodyNotAllowed},
		{"not modified", http.MethodGet, 0, http.StatusNotModified, 0, http.ErrBodyNotAllowed},
		{"preset", http.MethodGet, http.StatusNoContent, 0, 0, http.ErrBodyNotAllowed},
		{"head", http.MethodHead, 0, http.StatusOK, 4, nil},
		{"head no content", http.MethodHead, 0, http.StatusNoContent, 0, http.ErrBodyNotAllowed},
	} {
		for _, flush := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/flush=%t", tc.name, flush), func(t *testing.T) {
				t.Parallel()

				var ctx fasthttp.RequestCtx
				ctx.Request.SetRequestURI("/")
				ctx.Request.Header.SetMethod(tc.method)
				if tc.preset != 0 {
					ctx.SetStatusCode(tc.preset)
				}
				NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.status != 0 {
						w.WriteHeader(tc.status)
					}
					if flush {
						if err := http.NewResponseController(w).Flush(); err != nil {
							t.Error(err)
							return
						}
					}
					if n, err := w.Write(nil); n != 0 || err != nil {
						t.Errorf("empty Write = (%d, %v), want (0, nil)", n, err)
					}
					if n, err := w.Write([]byte("body")); n != tc.wantN || err != tc.wantErr {
						t.Errorf("Write = (%d, %v), want (%d, %v)", n, err, tc.wantN, tc.wantErr)
					}
				})(&ctx)
				if err := ctx.Response.CloseBodyStream(); err != nil {
					t.Fatal(err)
				}
				if got := ctx.Response.Body(); tc.wantErr != nil && len(got) != 0 {
					t.Errorf("unexpected body %q", got)
				}
			})
		}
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

func TestNewFastHTTPHandlerStatusAfterWriteIsIgnored(t *testing.T) {
	t.Parallel()

	// net/http sends the header with an implied 200 on the first Write and
	// ignores a WriteHeader call after it, even one with an invalid code.
	for _, code := range []int{http.StatusInternalServerError, http.StatusEarlyHints, 99, 1000} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()

			nethttpH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("partial"))
				w.WriteHeader(code)
			})

			fasthttpH := NewFastHTTPHandler(nethttpH)

			var ctx fasthttp.RequestCtx
			ctx.Request.SetRequestURI("/test")

			fasthttpH(&ctx)

			if ctx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("unexpected status code: %d. Expecting %d", ctx.Response.StatusCode(), fasthttp.StatusOK)
			}
			if string(ctx.Response.Body()) != "partial" {
				t.Fatalf("unexpected body: %q. Expecting %q", ctx.Response.Body(), "partial")
			}
		})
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

// A handler that waits for its context after the client went away must end,
// though it no longer writes.
func TestHandlerStreamClientDisconnectCancelsContext(t *testing.T) {
	t.Parallel()

	for _, compress := range []bool{false, true} {
		t.Run(fmt.Sprintf("compress=%t", compress), func(t *testing.T) {
			t.Parallel()

			disconnected, ended := make(chan struct{}), make(chan error, 1)
			h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("chunk"))
				w.(http.Flusher).Flush() //nolint:forcetypeassert
				if err := r.Context().Err(); err != nil {
					t.Errorf("Err() before the disconnect = %v", err)
				}
				<-disconnected
				// The server gathers this write, which succeeds, and fails to
				// send it.
				_, _ = w.Write([]byte("more"))
				select {
				case <-r.Context().Done():
					ended <- r.Context().Err()
				case <-time.After(10 * time.Second):
					ended <- errors.New("the context isn't canceled")
				}
			})
			if compress {
				h = fasthttp.CompressHandler(h)
			}
			s := &fasthttp.Server{Handler: h}
			ln := fasthttputil.NewInmemoryListener()
			go s.Serve(ln) //nolint:errcheck
			defer ln.Close()

			c, err := ln.Dial()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: a\r\nAccept-Encoding: gzip\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Read(make([]byte, 64)); err != nil {
				t.Fatal(err)
			}
			_ = c.Close()
			close(disconnected)
			if err := <-ended; err != context.Canceled {
				t.Errorf("got %v, want %v", err, context.Canceled)
			}
		})
	}
}

// writerFunc is a destination whose Write is the function.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// serveBody runs h for a request with body. If h flushes the response or
// hijacks the connection it runs on when the server is done with the
// RequestCtx: the request's buffer is cleared then, as the next request
// would overwrite it, and reused is closed.
func serveBody(t *testing.T, body []byte, h func(w http.ResponseWriter, r *http.Request, reused <-chan struct{})) {
	t.Helper()

	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	var ctx fasthttp.RequestCtx
	ctx.Init2(conn, nil, true)
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("http://example.com/")
	ctx.Request.SetBody(body)
	reused, done := make(chan struct{}), make(chan struct{})
	NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h(w, r, reused)
	})(&ctx)
	clear(ctx.Request.Body())
	close(reused)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler didn't return")
	}
	if err := ctx.Response.CloseBodyStream(); err != nil {
		t.Fatal(err)
	}
}

// leaveRequest has the server done with the request by a Flush or a Hijack.
func leaveRequest(w http.ResponseWriter, by string) error {
	if by == "Flush" {
		return http.NewResponseController(w).Flush()
	}
	_, _, err := http.NewResponseController(w).Hijack()
	return err
}

// testBody has different contents in every 32 KiB, so that a piece that is
// missing, repeated or out of order shows.
func testBody(size int) []byte {
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(i*7 + i>>15 + 1)
	}
	return body
}

// What a failed copy left of the body is the handler's own after Flush, and
// can't be read after Hijack, whichever way it is read.
func TestHandlerRequestBodyOutlivesRequestCtx(t *testing.T) {
	t.Parallel()

	body := testBody(1<<20 + 2)
	for _, by := range []string{"", "Flush", "Hijack"} {
		for _, dst := range []string{"Read", "bytes.Buffer", "strings.Builder", "io.Discard"} {
			t.Run(by+"/"+dst, func(t *testing.T) {
				t.Parallel()

				serveBody(t, body, func(w http.ResponseWriter, r *http.Request, reused <-chan struct{}) {
					n, err := io.Copy(writerFunc(func([]byte) (int, error) { return 1, io.ErrClosedPipe }), r.Body)
					if n != 1 || !errors.Is(err, io.ErrClosedPipe) {
						t.Errorf("the first copy returned (%d, %v), want (1, %v)", n, err, io.ErrClosedPipe)
					}
					want, wantErr := string(body[1:]), error(nil)
					if by != "" {
						if err := leaveRequest(w, by); err != nil {
							t.Error(err)
						}
						<-reused
					}
					if by == "Hijack" {
						want, wantErr = "", http.ErrBodyReadAfterClose
					}
					var buffer bytes.Buffer
					var builder strings.Builder
					got := buffer.String
					switch dst {
					case "Read":
						n, err = buffer.ReadFrom(struct{ io.Reader }{r.Body})
					case "bytes.Buffer":
						n, err = io.Copy(&buffer, r.Body)
						// In pieces it would grow to nearly twice the body.
						if buffer.Cap() > len(body)*3/2 {
							t.Errorf("the buffer has room for %d bytes", buffer.Cap())
						}
					case "strings.Builder":
						n, err = io.Copy(&builder, r.Body)
						got = builder.String
					case "io.Discard":
						n, err = io.Copy(io.Discard, r.Body)
						got = func() string { return want }
					}
					if n != int64(len(want)) || !errors.Is(err, wantErr) || got() != want {
						t.Errorf("read (%d, %v), the rest of the body: %t; want (%d, %v)", n, err, got() == want, len(want), wantErr)
					}
				})
			})
		}
	}
}

// The destination of a copy can be what ends the request. The bytes it was
// given stay the body's until its Write returns, and the copy succeeds.
func TestHandlerRequestBodyWriteToOutlivesRequestCtx(t *testing.T) {
	t.Parallel()

	for _, by := range []string{"Flush", "Hijack"} {
		serveBody(t, []byte("abcdef"), func(w http.ResponseWriter, r *http.Request, reused <-chan struct{}) {
			var got string
			n, err := io.Copy(writerFunc(func(p []byte) (int, error) {
				err := leaveRequest(w, by)
				<-reused
				got = string(p)
				return len(p), err
			}), r.Body)
			if n != 6 || err != nil || got != "abcdef" {
				t.Errorf("%s: io.Copy returned (%d, %v) and wrote %q, want (6, nil) and the body", by, n, err, got)
			}
		})
	}
}

// A Flush on another goroutine waits for a copy into memory that is reading
// the RequestCtx's bytes.
func TestHandlerRequestBodyWriteToDuringFlush(t *testing.T) {
	t.Parallel()

	body := testBody(1 << 20)
	for range 20 {
		serveBody(t, body, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
			copying, copied := make(chan struct{}), make(chan struct{})
			var got bytes.Buffer
			go func() {
				defer close(copied)
				close(copying)
				_, _ = io.Copy(&got, r.Body)
			}()
			<-copying
			time.Sleep(10 * time.Microsecond)
			w.(http.Flusher).Flush() //nolint:forcetypeassert
			<-copied
			if !bytes.Equal(got.Bytes(), body) {
				t.Error("the copy isn't the handler's body")
			}
		})
	}
}

// A copy of a body with nothing left writes nothing: a Write of no bytes
// would commit the response's header.
func TestHandlerRequestBodyWriteToOfNothing(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("http://example.com/")
	NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, err := io.Copy(w, r.Body); n != 0 || err != nil {
			t.Errorf("io.Copy returned (%d, %v), want (0, nil)", n, err)
		}
		// No type is sent if that is said before the header is committed.
		w.Header()["Content-Type"] = nil
		_, _ = w.Write([]byte("hello"))
	})(&ctx)
	if got := ctx.Response.Header.ContentType(); len(got) != 0 {
		t.Fatalf("Content-Type = %q, want none: the copy committed the header", got)
	}
}

func bufferedCopy(size int) func(w http.ResponseWriter, body io.Reader) (int64, error) {
	return func(w http.ResponseWriter, body io.Reader) (int64, error) {
		bw := bufio.NewWriterSize(w, size)
		n, err := io.Copy(bw, body)
		return n, errors.Join(err, bw.Flush())
	}
}

// copyUntilStopped passes on the first limit bytes and fails at that point.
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

// A body copied through a wrapper of the response writer arrives in pieces.
// They make neither the writer's buffer grow nor room for what a wrapper
// doesn't pass on.
func TestHandlerRequestBodyWriteToThroughWrapper(t *testing.T) {
	t.Parallel()

	body := testBody(1 << 20)
	large := bytes.Repeat([]byte("p"), 64<<10+1)
	stop := func(limit int) func(http.ResponseWriter, io.Reader) (int64, error) {
		return func(w http.ResponseWriter, body io.Reader) (int64, error) {
			n, err := copyUntilStopped(w, body, limit)
			if !errors.Is(err, io.ErrShortWrite) {
				return n, fmt.Errorf("the copy returned %w, want %w", err, io.ErrShortWrite)
			}
			return n, nil
		}
	}
	for _, tc := range []struct {
		name     string
		copyBody func(w http.ResponseWriter, body io.Reader) (int64, error)
		want     []byte
		// room is how far the writer's buffer may grow, 0 if it isn't
		// looked at.
		room int
	}{
		{"embedded", func(w http.ResponseWriter, body io.Reader) (int64, error) {
			return io.Copy(struct{ http.ResponseWriter }{w}, body)
		}, body, 32 << 10},
		{"buffered", bufferedCopy(4 << 10), body, 32 << 10},
		// The last of it is written behind the copy.
		{"buffered, 100 KiB", bufferedCopy(100 << 10), body, 32 << 10},
		{"stopped", stop(512), body[:512], 32 << 10},
		{"stopped behind the first buffer", stop(32<<10 + 1), body[:32<<10+1], 32 << 10},
		{"flushed on the way, between other writes", func(w http.ResponseWriter, body io.Reader) (int64, error) {
			_, _ = w.Write(large)
			writes := 0
			n, err := io.Copy(writerFunc(func(p []byte) (int, error) {
				writes++
				if writes == 4 {
					w.(http.Flusher).Flush() //nolint:forcetypeassert
				}
				return w.Write(p)
			}), body)
			_, _ = w.Write([]byte("end"))
			return n, err
		}, bytes.Join([][]byte{large, body, []byte("end")}, nil), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("http://example.com/")
			ctx.Request.SetBody(body)
			// Not a large buffer of another test.
			ctx.Response.SwapBody(make([]byte, 0, 1))
			done := make(chan struct{})
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				if _, err := tc.copyBody(w, r.Body); err != nil {
					t.Error(err)
				}
				if room := cap(w.(*writer).responseBody); tc.room != 0 && room > tc.room { //nolint:forcetypeassert
					t.Errorf("the writer's buffer grew to %d bytes, want at most %d", room, tc.room)
				}
			})(&ctx)
			got := ctx.Response.Body()
			<-done
			if !bytes.Equal(got, tc.want) {
				t.Errorf("the response has %d bytes that aren't the %d written", len(got), len(tc.want))
			}
			if tc.room != 0 && cap(got) > 2*len(tc.want) {
				t.Errorf("the response has room for %d bytes, want about %d", cap(got), len(tc.want))
			}
		})
	}
}

// closableValue is a user value that the RequestCtx owns.
type closableValue struct{ closed atomic.Bool }

func (v *closableValue) Close() error {
	v.closed.Store(true)
	return nil
}

// A handler can keep running after Flush or Hijack while the RequestCtx
// serves another request. What its context returns then is this request's.
func TestHandlerContextOutlivesRequestCtx(t *testing.T) {
	t.Parallel()

	for _, hijack := range []bool{false, true} {
		t.Run(fmt.Sprintf("hijack=%t", hijack), func(t *testing.T) {
			t.Parallel()

			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			var ctx fasthttp.RequestCtx
			ctx.Init2(conn, nil, true)
			ctx.Request.SetRequestURI("http://example.com/")
			ctx.Request.SetBodyString("one")
			resource := &closableValue{}
			ctx.SetUserValue("body", ctx.PostBody())
			ctx.SetUserValue("path", "/first")
			ctx.SetUserValue("resource", resource)
			// The application's own is neither copied nor read: it is being
			// written to.
			scratch := make([]byte, 1)
			ctx.SetUserValue("scratch", scratch)
			stop, stopped := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stopped)
				for {
					select {
					case <-stop:
						return
					default:
						scratch[0]++
					}
				}
			}()

			contexts, done := make(chan context.Context, 1), make(chan struct{})
			defer close(done)
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hijack {
					if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
						t.Error(err)
					}
				} else {
					w.(http.Flusher).Flush() //nolint:forcetypeassert
				}
				contexts <- r.Context()
				<-done
			})(&ctx)
			c := <-contexts
			close(stop)
			<-stopped
			if got, _ := c.Value("scratch").([]byte); len(got) != 1 || &got[0] != &scratch[0] {
				t.Error("the application's []byte was copied")
			}

			check := func(when string, key, want any) {
				t.Helper()
				got := c.Value(key)
				if b, ok := got.([]byte); ok {
					got = string(b)
				}
				if got != want {
					t.Errorf("%s: Value(%v) = %v, want %v", when, key, got, want)
				}
			}
			if !hijack {
				// While the response is sent the RequestCtx is the request's.
				check("response being sent", RequestCtxKey, &ctx)
				check("response being sent", "resource", resource)
				// A middleware can close the values before it is over.
				ctx.ResetUserValues()
				if !resource.closed.Load() {
					t.Error("the value wasn't closed")
				}
				check("user values reset", "resource", nil)
				if err := ctx.Response.CloseBodyStream(); err != nil {
					t.Fatal(err)
				}
			}

			ctx.Request.SetBodyString("two")
			ctx.SetUserValue("path", "/second")
			ctx.SetUserValue("resource", &closableValue{})
			check("RequestCtx reused", "body", "one")
			check("RequestCtx reused", []byte("body"), "one")
			check("RequestCtx reused", "path", "/first")
			check("RequestCtx reused", RequestCtxKey, nil)
			if hijack {
				// The value went to the handler with the connection.
				check("RequestCtx reused", "resource", resource)
			} else {
				check("RequestCtx reused", "resource", nil)
			}
		})
	}
}

// A middleware can keep a part of the body as a user value and replace the
// body. The value is a part of the request all the same, and a handler that
// outlives the RequestCtx gets a copy: the buffer takes other bodies then.
//
// Not parallel: it changes GOMAXPROCS, and other tests would take the buffer
// from the pool.
func TestHandlerValueOfReplacedBodyOutlivesRequestCtx(t *testing.T) {
	// A pool keeps a buffer where only the P that has put it back finds it.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	const token = "the first client's token"
	for _, reduce := range []bool{false, true} {
		t.Run(fmt.Sprintf("ReduceMemoryUsage=%v", reduce), func(t *testing.T) {
			left, look := make(chan struct{}), make(chan struct{})
			seen := make(chan string, 1)
			adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.(http.Flusher).Flush() //nolint:forcetypeassert
				// A Write fails once the server has given up on the client.
				for {
					if _, err := w.Write([]byte("more")); err != nil {
						break
					}
					time.Sleep(time.Millisecond)
				}
				close(left)
				<-look
				value, _ := r.Context().Value("token").([]byte)
				seen <- string(value)
			})
			s := &fasthttp.Server{ReduceMemoryUsage: reduce, Handler: func(ctx *fasthttp.RequestCtx) {
				if string(ctx.Path()) != "/first" {
					ctx.SetBody(ctx.PostBody())
					return
				}
				ctx.SetUserValue("token", ctx.PostBody())
				ctx.Request.SetBodyRaw([]byte("replaced"))
				adapted(ctx)
			}}
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go s.Serve(ln) //nolint:errcheck
			post := func(path, body string) {
				t.Helper()
				c, err := net.Dial("tcp4", ln.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: a\r\nContent-Length: %d\r\n\r\n%s", path, len(body), body)
				if _, err := c.Read(make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
			}
			post("/first", token)
			select {
			case <-left:
			case <-time.After(5 * time.Second):
				t.Fatal("the server didn't give up on the client")
			}
			for range 20 {
				post("/", strings.Repeat("ANOTHER ", len(token)/8))
			}
			close(look)
			if got := <-seen; got != token {
				t.Errorf("the value of the replaced body reads %q, want %q", got, token)
			}
		})
	}
}

// http.TimeoutHandler leaves its handler running after a timeout. What that
// one then reads must not be of the request that the RequestCtx serves next.
func TestHandlerRequestOutlivesServeHTTP(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	ctx.Init(&fasthttp.Request{}, nil, nil)
	resource := &closableValue{}
	setRequest := func(body, path string, resource any) {
		ctx.Request.Reset()
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("http://example.com/")
		ctx.Request.SetBodyString(body)
		ctx.SetUserValue("body", ctx.PostBody())
		ctx.SetUserValue("path", path)
		ctx.SetUserValue("resource", resource)
	}
	setRequest("attacker", "/first", resource)

	started, reused, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	handler := func(r *http.Request) {
		defer close(done)
		if _, err := io.ReadFull(r.Body, make([]byte, 1)); err != nil {
			t.Error(err)
		}
		close(started)
		<-reused
		if b, err := io.ReadAll(r.Body); len(b) != 0 || err != http.ErrBodyReadAfterClose {
			t.Errorf("read %q (%v) of the body, want %v", b, err, http.ErrBodyReadAfterClose)
		}
		if n, err := io.Copy(io.Discard, r.Body); n != 0 || err != http.ErrBodyReadAfterClose {
			t.Errorf("copied %d bytes (%v) of the body, want %v", n, err, http.ErrBodyReadAfterClose)
		}
		if got, _ := r.Context().Value("body").([]byte); string(got) != "attacker" {
			t.Errorf("Value(body) = %q, want its own", got)
		}
		for key, want := range map[any]any{"path": "/first", "resource": nil, RequestCtxKey: nil} {
			if got := r.Context().Value(key); got != want {
				t.Errorf("Value(%v) = %v, want %v", key, got, want)
			}
		}
	}
	// Like http.TimeoutHandler, but it only gives up once the handler has started.
	NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		go handler(r)
		<-started
		w.WriteHeader(http.StatusServiceUnavailable)
	}))(&ctx)
	if got := ctx.Response.StatusCode(); got != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", got, http.StatusServiceUnavailable)
	}
	if resource.closed.Load() {
		t.Error("the value was closed before the request was over")
	}
	setRequest("victim's", "/second", &closableValue{})
	close(reused)
	<-done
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

func TestHandlerContextShutdown(t *testing.T) {
	t.Parallel()

	for _, flush := range []bool{false, true} {
		t.Run(fmt.Sprintf("flush=%t", flush), func(t *testing.T) {
			t.Parallel()

			started := make(chan struct{})
			h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				done := r.Context().Done()
				if flush {
					w.(http.Flusher).Flush() //nolint:forcetypeassert
				}
				if err := r.Context().Err(); err != nil {
					t.Errorf("Err before shutdown = %v", err)
				}
				close(started)
				<-done
				if err := r.Context().Err(); err != context.Canceled {
					t.Errorf("Err = %v, want %v", err, context.Canceled)
				}
			})
			s := &fasthttp.Server{Handler: h}
			ln := fasthttputil.NewInmemoryListener()
			go s.Serve(ln) //nolint:errcheck
			defer ln.Close()
			c, err := ln.Dial()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			<-started
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := s.ShutdownWithContext(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A response without a body is sent while the handler that flushed it is still
// running. Pipelined requests must not pile such handlers up, and one that
// streams until its context is done must end.
func TestHandlerFlushedBodilessResponseWaits(t *testing.T) {
	t.Parallel()

	const requests = 20
	for _, tc := range []struct {
		method string
		status int
	}{
		{http.MethodHead, http.StatusOK},
		{http.MethodGet, http.StatusNoContent},
		{http.MethodGet, http.StatusNotModified},
	} {
		for _, compress := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s %d compress=%t", tc.method, tc.status, compress), func(t *testing.T) {
				t.Parallel()

				var running, served atomic.Int32
				h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if n := running.Add(1); n != 1 {
						t.Errorf("%d handlers are running", n)
					}
					defer running.Add(-1)
					var done <-chan struct{}
					if tc.status != http.StatusNotModified {
						done = r.Context().Done()
					}
					w.WriteHeader(tc.status)
					w.(http.Flusher).Flush() //nolint:forcetypeassert
					if done == nil {
						done = r.Context().Done()
					} else if done != r.Context().Done() {
						t.Error("Done changed after Flush")
					}
					<-done
					if err := r.Context().Err(); err != context.Canceled {
						t.Errorf("Err() = %v, want %v", err, context.Canceled)
					}
					served.Add(1)
				})
				if compress {
					h = fasthttp.CompressHandler(h)
				}
				s := &fasthttp.Server{Handler: h}
				ln := fasthttputil.NewInmemoryListener()
				go s.Serve(ln) //nolint:errcheck
				defer ln.Close()

				c, err := ln.Dial()
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				request := tc.method + " / HTTP/1.1\r\nHost: a\r\nAccept-Encoding: gzip\r\n\r\n"
				if _, err := io.WriteString(c, strings.Repeat(request, requests)); err != nil {
					t.Fatal(err)
				}
				br := bufio.NewReader(c)
				for i := range requests {
					resp, err := http.ReadResponse(br, &http.Request{Method: tc.method})
					if err != nil {
						t.Fatalf("response %d: %v", i, err)
					}
					_ = resp.Body.Close()
					if resp.StatusCode != tc.status {
						t.Fatalf("response %d: status = %d, want %d", i, resp.StatusCode, tc.status)
					}
				}
				if got := served.Load(); got < requests-1 {
					t.Errorf("%d handlers returned before the last response, want %d", got, requests-1)
				}
			})
		}
	}
}

// panic(http.ErrAbortHandler) gives up on the response without crashing.
func TestHandlerAbortIsQuiet(t *testing.T) {
	t.Parallel()

	var req fasthttp.Request
	req.SetRequestURI("http://example.com/")
	var ctx fasthttp.RequestCtx
	var logs logRecorder
	ctx.Init(&req, nil, &logs)
	NewFastHTTPHandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})(&ctx)
	if got := logs.String(); got != "" {
		t.Fatalf("log = %q for an abort, want none", got)
	}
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

// An upstream of a ReverseProxy must not move headers of the gateway to the
// trailers by announcing their names. As with net/http, they stay headers and
// the trailers have the final values.
func TestHandlerAnnouncedTrailerKeepsUpfrontHeader(t *testing.T) {
	t.Parallel()

	for _, mode := range []struct{ flush, readBody bool }{
		{}, {flush: true}, {readBody: true}, {flush: true, readBody: true},
	} {
		h := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Handler", "one")
			w.Header().Set(fasthttp.HeaderTrailer, "X-Handler, X-Middleware, X-Late, Content-Type")
			w.Header().Set(fasthttp.HeaderContentType, "text/html")
			_, _ = w.Write([]byte("body"))
			if mode.flush {
				w.(http.Flusher).Flush() //nolint:forcetypeassert
			}
			w.Header().Add("X-Handler", "two")
			w.Header().Set("X-Middleware", "upstream")
			w.Header().Set("X-Late", "late")
			w.Header().Set(http.TrailerPrefix+"X-Prefix", "late")
		})
		s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
			ctx.Response.Header.Set("X-Middleware", "gateway")
			ctx.Response.Header.Set("X-Prefix", "gateway")
			h(ctx)
			if mode.readBody {
				_ = ctx.Response.Body()
			}
		}}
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
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name            string
			header, trailer []string
		}{
			{"X-Handler", []string{"one"}, []string{"one", "two"}},
			{"X-Middleware", []string{"gateway"}, []string{"upstream"}},
			{"X-Prefix", []string{"gateway"}, []string{"late"}},
			{"X-Late", nil, []string{"late"}},
			{fasthttp.HeaderContentType, []string{"text/html"}, nil},
		} {
			if got := resp.Header[tc.name]; !slices.Equal(got, tc.header) {
				t.Errorf("%+v: header %s = %q, want %q", mode, tc.name, got, tc.header)
			}
			if got := resp.Trailer[tc.name]; !slices.Equal(got, tc.trailer) {
				t.Errorf("%+v: trailer %s = %q, want %q", mode, tc.name, got, tc.trailer)
			}
		}
		_ = resp.Body.Close()
		_ = c.Close()
		_ = ln.Close()
	}
}

// A handler's Date trailer is the response's Date where the server writes
// none of its own. Where it does, that one is the response's Date, in the
// header section, and the response has no other.
func TestHandlerTrailersKeepDateAndRepeatedServer(t *testing.T) {
	t.Parallel()

	const date = "Mon, 28 Sep 2026 00:00:00 GMT"
	for _, flush := range []bool{false, true} {
		for _, noDefaultDate := range []bool{false, true} {
			when := fmt.Sprintf("flush=%v, noDefaultDate=%v", flush, noDefaultDate)
			s := &fasthttp.Server{NoDefaultDate: noDefaultDate, Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
				t.Errorf("%s: trailer Server = %q, want both values", when, got)
			}
			headerDate, trailerDate := resp.Header.Values(fasthttp.HeaderDate), resp.Trailer.Values(fasthttp.HeaderDate)
			if noDefaultDate {
				if len(headerDate) != 0 || !slices.Equal(trailerDate, []string{date}) {
					t.Errorf("%s: header Date = %q and trailer Date = %q, want the handler's as a trailer and no other", when, headerDate, trailerDate)
				}
			} else if len(headerDate) != 1 || headerDate[0] == date || len(trailerDate) != 0 {
				t.Errorf("%s: header Date = %q and trailer Date = %q, want the server's as a header and no other", when, headerDate, trailerDate)
			}
			_ = resp.Body.Close()
			_ = c.Close()
			_ = ln.Close()
		}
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
		w.pr, w.pw = newPipe()
		b := &streamBody{w: w, announced: frameOf(w.Header()).announce(&ctx, true), trailers: true}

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

func TestHandlerFlushBeforeBodyContentType(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, contentType, prefix string
	}{
		{name: "flush before body"},
		{name: "explicit type", contentType: "application/octet-stream"},
		{name: "body before flush", prefix: "<html>"},
	} {
		adaptor, std := contentTypeValues(t, func(w http.ResponseWriter, _ *http.Request) {
			if tc.contentType != "" {
				w.Header().Set("Content-Type", tc.contentType)
			}
			if tc.prefix != "" {
				_, _ = io.WriteString(w, tc.prefix)
			}
			w.(http.Flusher).Flush() //nolint:forcetypeassert
			_, _ = io.WriteString(w, "body")
		})
		if !slices.Equal(adaptor, std) {
			t.Errorf("%s: adaptor sent Content-Type %q, net/http sent %q", tc.name, adaptor, std)
		}
	}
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

// Closing a flushed response reports that the handler panicked, also when the
// server doesn't read the body.
func TestHandlerFlushedCloseReportsPanic(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("http://example.com/")
	NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})(&ctx)
	// The read ends once the panic is recorded.
	if _, err := io.Copy(io.Discard, ctx.Response.BodyStream()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if err := ctx.Response.CloseBodyStream(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("close error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
}

type closeRecorder struct {
	io.Reader

	closed atomic.Bool
}

func (c *closeRecorder) Close() error {
	c.closed.Store(true)
	return nil
}

// The body is whole whatever the sizes of the writes that make it up. It is
// written to the buffer that the response has if it fits, and otherwise to one
// of the pool, as long as it fits into that.
func TestHandlerBodyGrowth(t *testing.T) {
	t.Parallel()

	for _, sizes := range [][]int{
		{1},
		{5000},
		{40_000},
		{10, 5000},
		{10, 40_000},
		{40_000, 100, 40_000},
		{3000, 3000, 3000},
		{bufferSize - 1, 1, 1},
		{bufferSize, 1},
		slices.Repeat([]int{7}, 6000),
	} {
		var want []byte
		for i, size := range sizes {
			want = append(want, bytes.Repeat([]byte{byte('a' + i%26)}, size)...)
		}
		var pooled bool
		handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			rest := want
			for _, size := range sizes {
				if n, err := w.Write(rest[:size]); n != size || err != nil {
					t.Errorf("Write() = (%d, %v)", n, err)
				}
				rest = rest[size:]
			}
			pooled = w.(*writer).bufPool != nil //nolint:forcetypeassert
		})
		for _, capacity := range []int{0, 16, 8000, 100_000} {
			var ctx fasthttp.RequestCtx
			ctx.Response.KeepBodyBuffer = true
			ctx.Response.SwapBody(make([]byte, 0, capacity))
			for range 3 {
				room := cap(ctx.Response.Body())
				handler(&ctx)
				if got := ctx.Response.Body(); !bytes.Equal(got, want) {
					t.Fatalf("writes of %.8v into a buffer of %d: body of %d bytes, want %d", sizes, room, len(got), len(want))
				}
				if fits := len(want) <= room; pooled == fits && len(want) <= bufferSize {
					t.Errorf("writes of %.8v into a buffer of %d: a buffer of the pool was used = %v", sizes, room, pooled)
				}
				ctx.Response.Reset()
			}
		}
	}
}

// The response gets its buffer back when the body goes elsewhere, for the next
// one on the RequestCtx, and what is sent doesn't refer to it.
func TestHandlerReturnsResponseBuffer(t *testing.T) {
	t.Parallel()

	x := bytes.Repeat([]byte("x"), 100_000)
	for _, tc := range []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request)
		flush   bool
		size    int
	}{
		{"empty write", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(nil) }, false, 0},
		{"empty write and flush", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(nil) }, true, 0},
		{"trailer", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fasthttp.HeaderTrailer, "X-End")
			_, _ = w.Write(x[:10])
		}, false, 10},
		{"flush", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(x[:10]) }, true, 10},
		{"flush of a large body", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(x[:40_000]) }, true, 40_000},
		{"flush of a body that outgrew it", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(x[:10])
			_, _ = w.Write(x[:60_000])
		}, true, 60_010},
		{"flush of a copied body", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(struct{ io.Writer }{w}, r.Body)
		}, true, 100_000},
	} {
		var ctx fasthttp.RequestCtx
		ctx.Request.SetBody(x)
		ctx.Response.KeepBodyBuffer = true
		buf := make([]byte, 50_000)
		ctx.Response.SwapBody(buf[:0])
		NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tc.handler(w, r)
			if tc.flush {
				_ = http.NewResponseController(w).Flush()
			}
		})(&ctx)
		clear(buf)

		var sent bytes.Buffer
		if err := ctx.Response.BodyWriteTo(&sent); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(sent.Bytes(), x[:tc.size]) {
			t.Errorf("%s: the %d bytes sent are not the %d written", tc.name, sent.Len(), tc.size)
		}
		ctx.Response.Reset()
		if got := ctx.Response.Body(); cap(got) != cap(buf) || &got[:1][0] != &buf[0] {
			t.Errorf("%s: the response has a buffer of %d, not its own", tc.name, cap(got))
		}
	}
}

// A compressed body has another buffer, and the old one goes back to its pool at
// once unless Body was called before. The adaptor doesn't count as a reader:
// every compressed response would hold both buffers until it has been sent.
//
// Not parallel: it changes GOMAXPROCS, and other tests would take the buffer
// from the pool.
func TestHandlerBodyIsPooledOnceCompressed(t *testing.T) {
	// A pool keeps a buffer where only the P that has put it back finds it.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	text := bytes.Repeat([]byte("text to compress;"), 1000)
	for _, tc := range []struct {
		name  string
		write func(w http.ResponseWriter, r *http.Request)
	}{
		{"one write", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(text) }},
		{"several writes", func(w http.ResponseWriter, _ *http.Request) {
			for i := range 10 {
				_, _ = w.Write(text[i*1000 : (i+1)*1000])
			}
		}},
		{"copy", func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(struct{ io.Writer }{w}, r.Body) }},
	} {
		// The adaptor borrows the buffer of the response, and leaves it for one
		// of its own if it has too little room.
		for _, room := range []int{100, 50_000} {
			var uncompressed []byte
			adapted := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(fasthttp.HeaderContentType, "text/plain")
				tc.write(w, r)
			})
			h := fasthttp.CompressHandler(func(ctx *fasthttp.RequestCtx) {
				adapted(ctx)
				// SwapBody doesn't count as reading the body either.
				uncompressed = ctx.Response.SwapBody(nil)
				ctx.Response.SwapBody(uncompressed)
			})

			pooled := false
			// With the race detector a pool drops some of the buffers.
			for range 20 {
				var ctx fasthttp.RequestCtx
				ctx.Request.Header.Set(fasthttp.HeaderAcceptEncoding, "gzip")
				ctx.Request.SetBody(text)
				ctx.Response.SwapBody(make([]byte, 0, room))
				h(&ctx)
				for range 10 {
					var resp fasthttp.Response
					if b := resp.SwapBody(nil); cap(b) > 0 && &b[:1][0] == &uncompressed[0] {
						pooled = true
					}
				}
			}
			if !pooled {
				t.Errorf("%s, buffer of %d: the response still holds the uncompressed body", tc.name, room)
			}
		}
	}
}

// A body that the handler doesn't replace stays as it is. SetBodyRaw is for large
// ones, which nobody wants to copy.
func TestHandlerDoesNotCopyRawBody(t *testing.T) {
	t.Parallel()

	raw := []byte("raw")
	for _, inHandler := range []bool{false, true} {
		var ctx fasthttp.RequestCtx
		if !inHandler {
			ctx.Response.SetBodyRaw(raw)
		}
		NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(nil)
			if inHandler {
				ctx.Response.SetBodyRaw(raw)
			}
		})(&ctx)
		if got := ctx.Response.Body(); len(got) != len(raw) || &got[0] != &raw[0] {
			t.Errorf("set in the handler = %v: the response has another body, %q", inHandler, got)
		}
	}
}

// However small the buffer of the response is, the type of a body that is
// copied through a wrapper is sniffed from its first 512 bytes, and its whole
// size decides whether a late trailer is sent.
func TestHandlerCopyIntoSmallBuffer(t *testing.T) {
	t.Parallel()

	body := strings.Repeat(" ", 24) + "<html>" + strings.Repeat("x", 64<<10)
	for _, capacity := range []int{0, 16, 1000, 40_000} {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetBodyString(body)
		ctx.Response.SwapBody(make([]byte, 0, capacity))
		NewFastHTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, " ")
			_, _ = io.Copy(struct{ io.Writer }{w}, r.Body)
			_, _ = io.WriteString(w, "</html>")
			w.Header().Set(http.TrailerPrefix+"X-End", "done")
		})(&ctx)

		var wire bytes.Buffer
		bw := bufio.NewWriter(&wire)
		if err := errors.Join(ctx.Response.Write(bw), bw.Flush()); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(&wire), nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if want := " " + body + "</html>"; err != nil || string(got) != want {
			t.Errorf("buffer of %d: body of %d bytes, %v, want %d", capacity, len(got), err, len(want))
		}
		if ct, end := resp.Header.Get("Content-Type"), resp.Trailer.Get("X-End"); ct != "text/html; charset=utf-8" || end != "done" {
			t.Errorf("buffer of %d: Content-Type %q and trailer %q, want text/html and done", capacity, ct, end)
		}
	}
}

// What the handler writes replaces a body that the response has already, or
// that the handler sets on the RequestCtx itself. A handler that writes nothing
// leaves that body as it is.
func TestHandlerReplacesBody(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"body", "raw", "stream"} {
		for _, inHandler := range []bool{false, true} {
			for _, writes := range [][]int{nil, {0}, {7}, {5000, 5000}, {5000, bufferSize}} {
				var ctx fasthttp.RequestCtx
				ctx.Response.KeepBodyBuffer = true
				ctx.Response.SwapBody(make([]byte, 0, 8000))
				unread := strings.NewReader("other")
				stream := &closeRecorder{Reader: unread}
				setBody := func() {
					switch kind {
					case "body":
						ctx.Response.SetBodyString("other")
					case "raw":
						ctx.Response.SetBodyRaw([]byte("other"))
					case "stream":
						ctx.Response.SetBodyStream(stream, -1)
					}
				}
				if !inHandler {
					setBody()
				}
				pieces := make([]string, len(writes))
				for i, size := range writes {
					pieces[i] = strings.Repeat(string(rune('a'+i)), size)
				}
				NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					for _, piece := range pieces {
						_, _ = io.WriteString(w, piece)
					}
					if inHandler {
						setBody()
					}
				})(&ctx)
				want := strings.Join(pieces, "")
				if want == "" {
					want = "other"
				} else if kind == "stream" && (!stream.closed.Load() || unread.Len() != len("other")) {
					t.Errorf("writes of %v: the replaced stream was not closed unread", writes)
				}
				if got := string(ctx.Response.Body()); got != want {
					t.Errorf("writes of %v, %s set in the handler = %v: body of %d bytes = %.10q, want %d = %.10q", writes, kind, inHandler, len(got), got, len(want), want)
				}
			}
		}
	}
}

// Once the handler returned, the response is the server's: a writer the
// handler left behind writes nothing to it, and neither blocks nor takes the
// connection.
func TestHandlerWriterAfterReturn(t *testing.T) {
	t.Parallel()

	var kept http.ResponseWriter
	handler := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		kept = w
		_, _ = w.Write([]byte("body"))
	}))
	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/")
	handler(&ctx)

	if n, err := kept.Write([]byte("late")); n != 4 || err != nil {
		t.Errorf("Write after return = (%d, %v), want (4, nil)", n, err)
	}
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		_ = http.NewResponseController(kept).Flush()
	}()
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush after return blocked")
	}
	if _, _, err := http.NewResponseController(kept).Hijack(); !errors.Is(err, http.ErrNotSupported) {
		t.Errorf("Hijack after return = %v, want http.ErrNotSupported", err)
	}
	if ctx.Hijacked() || ctx.Response.IsBodyStream() {
		t.Error("the writer changed the response after the handler returned")
	}
	if got := string(ctx.Response.Body()); got != "body" {
		t.Errorf("body = %q, want %q", got, "body")
	}
}

// A write that races the server setting up the stream is not lost, and
// follows what was written before the flush.
func TestHandlerWriteDuringFlush(t *testing.T) {
	t.Parallel()

	for range 200 {
		handler := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("a"))
			var wg sync.WaitGroup
			wg.Go(func() { _ = http.NewResponseController(w).Flush() })
			wg.Go(func() { _, _ = w.Write([]byte("b")) })
			wg.Wait()
			_ = http.NewResponseController(w).Flush()
			_, _ = w.Write([]byte("c"))
		}))
		var ctx fasthttp.RequestCtx
		ctx.Request.SetRequestURI("/")
		handler(&ctx)
		if got := string(ctx.Response.Body()); got != "abc" {
			t.Fatalf("body = %q, want %q", got, "abc")
		}
	}
}

// A handler can panic while another goroutine of it is in the first Flush. The
// response is cut off then, or not sent at all if the panic was first.
func TestHandlerPanicDuringFlush(t *testing.T) {
	t.Parallel()

	handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		go func() { _ = http.NewResponseController(w).Flush() }()
		runtime.Gosched()
		panic(http.ErrAbortHandler)
	})
	for range 1000 {
		var ctx fasthttp.RequestCtx
		handler(&ctx)
		flushed := ctx.Response.IsBodyStream()
		if err := ctx.Response.BodyWriteTo(io.Discard); flushed == (err == nil) || flushed == ctx.Hijacked() {
			t.Fatalf("flushed = %v: the body ended with %v, dropped the connection = %v", flushed, err, ctx.Hijacked())
		}
	}
}

// The request body is copied to the response in one Write, and the server
// waits for that Write before it starts the stream of a response that another
// goroutine flushes. So the Write must not wait for the stream.
func TestHandlerCopyRequestBodyDuringFlush(t *testing.T) {
	t.Parallel()

	body := testBody(64 << 10)
	handler := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = io.Copy(w, r.Body) })
		wg.Go(func() { _ = http.NewResponseController(w).Flush() })
		wg.Wait()
	}))
	for range 1000 {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("/")
		ctx.Request.SetBody(body)
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler(&ctx)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the copy and the server wait for each other")
		}
		if got := ctx.Response.Body(); !bytes.Equal(got, body) {
			t.Fatalf("the response has %d bytes, want the %d of the request", len(got), len(body))
		}
	}
}

// Flush a response with and without user values for the handler's context to keep.
func BenchmarkHandlerFlush(b *testing.B) {
	handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "body")
		_ = http.NewResponseController(w).Flush()
	})
	for _, values := range []int{0, 3} {
		b.Run(fmt.Sprintf("%d user values", values), func(b *testing.B) {
			var ctx fasthttp.RequestCtx
			ctx.Request.SetRequestURI("http://example.com/")
			for i := range values {
				ctx.SetUserValue(i, "value")
			}
			b.ReportAllocs()
			for b.Loop() {
				ctx.Response.Reset()
				handler(&ctx)
				if err := ctx.Response.BodyWriteTo(io.Discard); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Serve a buffered response with and without user values, which the handler's
// context keeps when ServeHTTP returns.
func BenchmarkHandlerBuffered(b *testing.B) {
	handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "body")
	})
	for _, values := range []int{0, 3} {
		b.Run(fmt.Sprintf("%d user values", values), func(b *testing.B) {
			var ctx fasthttp.RequestCtx
			ctx.Request.SetRequestURI("http://example.com/")
			for i := range values {
				ctx.SetUserValue(i, "value")
			}
			b.ReportAllocs()
			for b.Loop() {
				ctx.Response.Reset()
				handler(&ctx)
			}
		})
	}
}

// Flush a response to a HEAD request, which has no body.
func BenchmarkHandlerFlushHead(b *testing.B) {
	handler := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).Flush()
	})
	var ctx fasthttp.RequestCtx
	ctx.Init(&fasthttp.Request{}, nil, nil)
	ctx.Request.Header.SetMethod(fasthttp.MethodHead)
	b.ReportAllocs()
	for b.Loop() {
		ctx.Response.Reset()
		handler(&ctx)
		if err := ctx.Response.CloseBodyStream(); err != nil {
			b.Fatal(err)
		}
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
			ctx.Response.KeepBodyBuffer = true // as the server does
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
