package fasthttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp/fasthttputil"
	"github.com/valyala/fasthttp/internal/hijack"
)

// Make sure RequestCtx implements context.Context.
var _ context.Context = &RequestCtx{}

type closerWithRequestCtx struct {
	ctx       *RequestCtx
	closeFunc func(ctx *RequestCtx) error
}

func (c *closerWithRequestCtx) Close() error {
	return c.closeFunc(c.ctx)
}

func TestServerCRNLAfterPostPipeline(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
		Logger: &testLogger{},
	}

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	c, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer c.Close()
	if _, err = c.Write([]byte("POST / HTTP/1.1\r\nHost: go.dev\r\nContent-Length: 3\r\n\r\nABC" +
		"\r\n\r\n" + // <-- this stuff is bogus, but we'll ignore it
		"GET / HTTP/1.1\r\nHost: go.dev\r\n\r\n")); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(c)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
}

func TestServerCRNLAfterPost(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
		Logger:      &testLogger{},
		ReadTimeout: testTimeout(time.Millisecond * 100),
	}

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	c, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer c.Close()
	if _, err = c.Write([]byte("POST / HTTP/1.1\r\nHost: go.dev\r\nContent-Length: 3\r\n\r\nABC" +
		"\r\n\r\n", // <-- this stuff is bogus, but we'll ignore it
	)); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(c)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
	if err := resp.Read(br); err == nil {
		t.Fatal("expected error") // We didn't send a request so we should get an error here.
	}
}

type pipelineEOFConn struct {
	readWriter
}

func (c *pipelineEOFConn) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.r.Len() == 0 {
		// The last read delivers both a pipelined request and EOF.
		err = io.EOF
	}
	return n, err
}

func TestServerPipelinedRequestBeforeEOF(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		reduce bool
	}{
		{"reuse", false}, {"reduce memory", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &pipelineEOFConn{}
			c.r.WriteString("GET /one HTTP/1.1\r\nHost: a\r\n\r\nGET /two HTTP/1.1\r\nHost: a\r\n\r\n")
			var calls uint64
			var active, idle int
			s := &Server{
				ReduceMemoryUsage: tc.reduce,
				Handler: func(ctx *RequestCtx) {
					calls++
					if ctx.ConnRequestNum() != calls {
						t.Errorf("request number %d, want %d", ctx.ConnRequestNum(), calls)
					}
					ctx.SetBody(ctx.Path())
				},
				ConnState: func(_ net.Conn, state ConnState) {
					switch state {
					case StateActive:
						active++
					case StateIdle:
						idle++
					}
				},
			}
			if err := s.ServeConn(c); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || active != 2 || idle != 2 {
				t.Fatalf("requests %d, active %d, idle %d, want 2 of each", calls, active, idle)
			}
			if got := c.w.String(); !strings.Contains(got, "\r\n\r\n/oneHTTP/1.1 200") || !strings.HasSuffix(got, "\r\n\r\n/two") {
				t.Fatalf("unexpected responses %q", got)
			}
		})
	}
}

func TestServerPipelineFlush(t *testing.T) {
	t.Parallel()

	s := &Server{Handler: func(ctx *RequestCtx) { ctx.SetBody(ctx.Path()) }}
	client, server := net.Pipe()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(testTimeout(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.ServeConn(server) }()

	// Send a complete request and a partial one together. Only finish the
	// second header once the first response reaches the client.
	br := bufio.NewReader(client)
	for _, tc := range []struct {
		send string
		want string
	}{
		{"GET /one HTTP/1.1\r\nHost: a\r\n\r\nGET /two HTTP/1.1\r\nHo", "/one"},
		{"st: a\r\nConnection: close\r\n\r\n", "/two"},
	} {
		if _, err := io.WriteString(client, tc.send); err != nil {
			t.Fatal(err)
		}
		var resp Response
		if err := resp.Read(br); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode() != StatusOK || string(resp.Body()) != tc.want {
			t.Fatalf("status %d, body %q, want 200 and %q", resp.StatusCode(), resp.Body(), tc.want)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(testTimeout(5 * time.Second)):
		t.Fatal("ServeConn did not return after Connection: close")
	}
}

type pipelineFlushErrorConn struct {
	readWriter

	reads int
}

func (c *pipelineFlushErrorConn) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

func (*pipelineFlushErrorConn) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestServerPipelineFlushError(t *testing.T) {
	t.Parallel()

	// A partial second header requires flushing the first response before
	// waiting for the remaining bytes. A failed flush ends the connection.
	c := &pipelineFlushErrorConn{}
	c.r.WriteString("GET /one HTTP/1.1\r\nHost: a\r\n\r\nGET /two HTTP/1.1\r\nHo")
	var requests int
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			requests++
			ctx.SetBodyString("first")
		},
		ErrorHandler: func(*RequestCtx, error) { t.Error("write error reported as a request error") },
	}
	if err := s.ServeConn(c); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("ServeConn returned %v, want io.ErrClosedPipe", err)
	}
	if requests != 1 || c.reads != 1 {
		t.Fatalf("handled %d requests in %d reads, want one of each", requests, c.reads)
	}
}

func TestServerInvalidHeader(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if ctx.Request.Header.Peek("Foő") != nil || ctx.Request.Header.Peek("Foő ") != nil {
				t.Error("expected Foő header")
			}
		},
		Logger: &testLogger{},
	}

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	c, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = c.Write([]byte("POST /foo HTTP/1.1\r\nHost: gle.com\r\nFoő : bar\r\nContent-Length: 5\r\n\r\n12345")); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(c)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusBadRequest {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusBadRequest)
	}

	c, err = ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = c.Write([]byte("GET /foo HTTP/1.1\r\nHost: gle.com\r\nFoő : bar\r\n\r\n")); err != nil {
		t.Fatal(err)
	}

	br = bufio.NewReader(c)
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.StatusCode() != StatusBadRequest {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusBadRequest)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestServerConnState(t *testing.T) {
	t.Parallel()

	states := make([]string, 0)
	s := &Server{
		Handler: func(ctx *RequestCtx) {},
		ConnState: func(_ net.Conn, state ConnState) {
			states = append(states, state.String())
		},
	}

	ln := fasthttputil.NewInmemoryListener()

	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		br := bufio.NewReader(c)
		// Send 2 requests on the same connection.
		for range 2 {
			if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			var resp Response
			if err := resp.Read(br); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if resp.StatusCode() != StatusOK {
				t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
			}
		}
		if err := c.Close(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		// Give the server a little bit of time to transition the connection to the close state.
		time.Sleep(time.Millisecond * 100)
		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	// 2 requests so we go to active and idle twice.
	expected := []string{"new", "active", "idle", "active", "idle", "closed"}

	if !reflect.DeepEqual(expected, states) {
		t.Fatalf("wrong state, expected %q, got %q", expected, states)
	}
}

func TestSaveMultipartFile(t *testing.T) {
	t.Parallel()

	filea := "This is a test file."
	fileb := strings.Repeat("test", 64)

	mr := multipart.NewReader(strings.NewReader(""+
		"--foo\r\n"+
		"Content-Disposition: form-data; name=\"filea\"; filename=\"filea.txt\"\r\n"+
		"Content-Type: text/plain\r\n"+
		"\r\n"+
		filea+"\r\n"+
		"--foo\r\n"+
		"Content-Disposition: form-data; name=\"fileb\"; filename=\"fileb.txt\"\r\n"+
		"Content-Type: text/plain\r\n"+
		"\r\n"+
		fileb+"\r\n"+
		"--foo--\r\n",
	), "foo")

	f, err := mr.ReadForm(64)
	if err != nil {
		t.Fatal(err)
	}

	if err := SaveMultipartFile(f.File["filea"][0], "filea.txt"); err != nil {
		t.Fatal(err)
	}
	defer os.Remove("filea.txt")

	if c, err := os.ReadFile("filea.txt"); err != nil {
		t.Fatal(err)
	} else if string(c) != filea {
		t.Fatalf("filea changed expected %q got %q", filea, c)
	}

	// Make sure fileb was saved to a file.
	if ff, err := f.File["fileb"][0].Open(); err != nil {
		t.Fatal("expected FileHeader.Open to work")
	} else if _, ok := ff.(*os.File); !ok {
		t.Fatal("expected fileb to be an os.File")
	} else {
		ff.Close()
	}

	if err := SaveMultipartFile(f.File["fileb"][0], "fileb.txt"); err != nil {
		t.Fatal(err)
	}
	defer os.Remove("fileb.txt")

	if c, err := os.ReadFile("fileb.txt"); err != nil {
		t.Fatal(err)
	} else if string(c) != fileb {
		t.Fatalf("fileb changed expected %q got %q", fileb, c)
	}
}

func TestSaveMultipartFileRetryAfterError(t *testing.T) {
	t.Parallel()

	const data = "upload to retry"
	mr := multipart.NewReader(strings.NewReader("--foo\r\n"+
		"Content-Disposition: form-data; name=\"file\"; filename=\"data.txt\"\r\n\r\n"+
		data+"\r\n--foo--\r\n"), "foo")
	form, err := mr.ReadForm(0) // Force the upload to disk.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := form.RemoveAll(); err != nil {
			t.Error(err)
		}
	})

	fh := form.File["file"][0]
	dir := t.TempDir()
	if err := SaveMultipartFile(fh, filepath.Join(dir, "missing", "data.txt")); err == nil {
		t.Fatal("expected saving into a missing directory to fail")
	}
	dst := filepath.Join(dir, "data.txt")
	if err := SaveMultipartFile(fh, dst); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != data {
		t.Fatalf("got %q, want %q", got, data)
	}
}

func TestServerName(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}

	getResponse := func() []byte {
		rw := &readWriter{}
		rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")

		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}

		resp, err := io.ReadAll(&rw.w)
		if err != nil {
			t.Fatalf("Unexpected error from ReadAll: %v", err)
		}

		return resp
	}

	resp := getResponse()
	if !bytes.Contains(resp, []byte("\r\nServer: "+defaultServerName+"\r\n")) {
		t.Fatalf("Unexpected response %q expected Server: "+defaultServerName, resp)
	}

	// We can't just overwrite s.Name as fasthttp caches the name in an atomic.Value
	s = &Server{
		Handler: func(ctx *RequestCtx) {
		},
		Name: "foobar",
	}

	resp = getResponse()
	if !bytes.Contains(resp, []byte("\r\nServer: foobar\r\n")) {
		t.Fatalf("Unexpected response %q expected Server: foobar", resp)
	}

	s = &Server{
		Handler: func(ctx *RequestCtx) {
		},
		NoDefaultServerHeader: true,
		NoDefaultContentType:  true,
		NoDefaultDate:         true,
	}

	resp = getResponse()
	if bytes.Contains(resp, []byte("\r\nServer: ")) {
		t.Fatalf("Unexpected response %q expected no Server header", resp)
	}

	if bytes.Contains(resp, []byte("\r\nContent-Type: ")) {
		t.Fatalf("Unexpected response %q expected no Content-Type header", resp)
	}

	if bytes.Contains(resp, []byte("\r\nDate: ")) {
		t.Fatalf("Unexpected response %q expected no Date header", resp)
	}
}

func TestRequestCtxString(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx

	s := ctx.String()
	expectedS := "#0000000000000000 - 0.0.0.0:0<->0.0.0.0:0 - GET http:///"
	if s != expectedS {
		t.Fatalf("unexpected ctx.String: %q. Expecting %q", s, expectedS)
	}

	ctx.Request.SetRequestURI("https://foobar.com/aaa?bb=c")
	s = ctx.String()
	expectedS = "#0000000000000000 - 0.0.0.0:0<->0.0.0.0:0 - GET https://foobar.com/aaa?bb=c"
	if s != expectedS {
		t.Fatalf("unexpected ctx.String: %q. Expecting %q", s, expectedS)
	}
}

func TestServerBodyTooLargeStatus(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]string{
		"content-length": "POST / HTTP/1.1\r\nHost: a.com\r\nContent-Length: 11\r\n\r\nhello world",
		"chunked":        "POST / HTTP/1.1\r\nHost: a.com\r\nTransfer-Encoding: chunked\r\n\r\nb\r\nhello world\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := &Server{
				Handler: func(ctx *RequestCtx) {
					t.Error("handler must not be called")
				},
				MaxRequestBodySize: 5,
			}

			rw := &readWriter{}
			rw.r.WriteString(req)
			if err := s.ServeConn(rw); !errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("ServeConn error = %v; want %v", err, ErrBodyTooLarge)
			}

			verifyResponse(t, bufio.NewReader(&rw.w), StatusRequestEntityTooLarge, string(defaultContentType), "Request Entity Too Large")
		})
	}
}

func TestServerErrSmallBuffer(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("shouldn't be never called") //nolint:errcheck
		},
		ReadBufferSize: 20,
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: aabb.com\r\nVERY-long-Header: sdfdfsd dsf dsaf dsf df fsd\r\n\r\n")

	ch := make(chan error)
	go func() {
		ch <- s.ServeConn(rw)
	}()

	var serverErr error
	select {
	case serverErr = <-ch:
	case <-time.After(testTimeout(200 * time.Millisecond)):
		t.Fatal("timeout")
	}

	if serverErr == nil {
		t.Fatal("expected error")
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	statusCode := resp.StatusCode()
	if statusCode != StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("unexpected status code: %d. Expecting %d", statusCode, StatusRequestHeaderFieldsTooLarge)
	}
	if !resp.ConnectionClose() {
		t.Fatal("missing 'Connection: close' response header")
	}

	expectedErr := ErrSmallReadBuffer.Error()
	if !strings.Contains(serverErr.Error(), expectedErr) {
		t.Fatalf("unexpected log output: %v. Expecting %q", serverErr, expectedErr)
	}
}

func TestRequestCtxIsTLS(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx

	// tls.Conn
	ctx.c = &tls.Conn{}
	if !ctx.IsTLS() {
		t.Fatal("IsTLS must return true")
	}

	// non-tls.Conn
	ctx.c = &readWriter{}
	if ctx.IsTLS() {
		t.Fatal("IsTLS must return false")
	}

	// overridden tls.Conn
	ctx.c = &struct {
		*tls.Conn

		fooBar bool
	}{}
	if !ctx.IsTLS() {
		t.Fatal("IsTLS must return true")
	}

	ctx.c = &perIPConn{Conn: &tls.Conn{}}
	if !ctx.IsTLS() {
		t.Fatal("IsTLS must return true")
	}
}

func TestRequestCtxRedirectHTTPSSchemeless(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx

	s := "GET /foo/bar?baz HTTP/1.1\r\nHost: aaa.com\r\n\r\n"
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := ctx.Request.Read(br); err != nil {
		t.Fatalf("cannot read request: %v", err)
	}
	ctx.Request.isTLS = true

	ctx.Redirect("//foobar.com/aa/bbb", StatusFound)
	location := ctx.Response.Header.Peek(HeaderLocation)
	expectedLocation := "https://foobar.com/aa/bbb"
	if string(location) != expectedLocation {
		t.Fatalf("Unexpected location: %q. Expecting %q", location, expectedLocation)
	}
}

func TestRequestCtxRedirect(t *testing.T) {
	t.Parallel()

	testRequestCtxRedirect(t, "http://qqq/", "", "http://qqq/")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "", "http://qqq/foo/bar?baz=111")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "#aaa", "http://qqq/foo/bar?baz=111#aaa")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "?abc=de&f", "http://qqq/foo/bar?abc=de&f")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "?abc=de&f#sf", "http://qqq/foo/bar?abc=de&f#sf")
	testRequestCtxRedirect(t, "http://qqq/path?old=1#before", "?next=2#", "http://qqq/path?next=2#")
	testRequestCtxRedirect(t, "http://qqq/path?old=1#before", "?#new", "http://qqq/path?#new")
	testRequestCtxRedirect(t, "http://qqq/path?old=1#before", "?#", "http://qqq/path?#")
	testRequestCtxRedirect(t, "http://qqq/path?old=1", "?", "http://qqq/path?")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "?\r\nInjected: yes", "http://qqq/foo/bar?  Injected: yes")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "x.html", "http://qqq/foo/x.html")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "x.html?a=1", "http://qqq/foo/x.html?a=1")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "x.html#aaa=bbb&cc=ddd", "http://qqq/foo/x.html#aaa=bbb&cc=ddd")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "x.html?b=1#aaa=bbb&cc=ddd", "http://qqq/foo/x.html?b=1#aaa=bbb&cc=ddd")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "/x.html", "http://qqq/x.html")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "/x.html#aaa=bbb&cc=ddd", "http://qqq/x.html#aaa=bbb&cc=ddd")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "#\r\nInjected: yes", "http://qqq/foo/bar?baz=111#  Injected: yes")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "http://foo.bar/baz", "http://foo.bar/baz")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "https://foo.bar/baz", "https://foo.bar/baz")
	testRequestCtxRedirect(t, "https://foo.com/bar?aaa", "//google.com/aaa?bb", "https://google.com/aaa?bb")
	testRequestCtxRedirect(t, "http://qqq/foo/bar", "://foo.bar/baz", "http://qqq/foo/:/foo.bar/baz")

	if runtime.GOOS != "windows" {
		testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "../x.html", "http://qqq/x.html")
		testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "../../x.html", "http://qqq/x.html")
		testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "./.././../x.html", "http://qqq/x.html")
	}
}

func TestRequestCtxRedirectEmptyAuthority(t *testing.T) {
	t.Parallel()

	const base = "https://example.org:8443/start"
	testRequestCtxRedirect(t, base, "///other.test/path?q#f", "https://example.org:8443/other.test/path?q#f")
	testRequestCtxRedirect(t, base, "http:///other.test/path", "http://example.org:8443/other.test/path")
	testRequestCtxRedirect(t, base, "https://@/other.test/path", "https://example.org:8443/other.test/path")
	testRequestCtxRedirect(t, base, "file:///tmp/example", "file:///tmp/example")
}

func TestRequestCtxRedirectConnectAuthority(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	s := "CONNECT a:80 HTTP/1.1\r\nHost: a:80\r\n\r\n"
	if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(s))); err != nil {
		t.Fatal(err)
	}
	ctx.Redirect("next", StatusFound)
	if got := string(ctx.Response.Header.Peek(HeaderLocation)); got != "http://a:80/next" {
		t.Fatalf("unexpected redirect location %q", got)
	}
}

func TestRequestCtxRedirectSchemeWithoutAuthority(t *testing.T) {
	t.Parallel()

	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "mailto:info@example.com", "mailto:info@example.com")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "tel:+15551234567", "tel:+15551234567")
	testRequestCtxRedirect(t, "https://qqq/foo/bar", "com.example.app:/oauth2redirect?code=abc&state=xyz", "com.example.app:/oauth2redirect?code=abc&state=xyz")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "urn:isbn:0451450523", "urn:isbn:0451450523")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "mailto:x@example.com\r\nInjected: yes", "mailto:x@example.com  Injected: yes")

	// A colon that doesn't follow a valid scheme keeps the reference relative.
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "./a:b", "http://qqq/foo/a:b")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "x.html?a=b:c", "http://qqq/foo/x.html?a=b:c")
	testRequestCtxRedirect(t, "http://qqq/foo/bar?baz=111", "1a:b", "http://qqq/foo/1a:b")
}

func testRequestCtxRedirect(t *testing.T, origURL, redirectURL, expectedURL string) {
	var ctx RequestCtx
	var req Request
	req.SetRequestURI(origURL)
	ctx.Init(&req, nil, nil)

	ctx.Redirect(redirectURL, StatusFound)
	loc := ctx.Response.Header.Peek(HeaderLocation)
	if string(loc) != expectedURL {
		t.Fatalf("unexpected redirect url %q. Expecting %q. origURL=%q, redirectURL=%q", loc, expectedURL, origURL, redirectURL)
	}
	if strings.ContainsAny(redirectURL, "\r\n") {
		s := ctx.Response.String()
		if strings.Contains(s, "\r\nInjected: yes\r\n") {
			t.Fatalf("serialized response contains injected header line: %q", s)
		}
	}
}

func TestRequestCtxNotModified(t *testing.T) {
	t.Parallel()

	for _, setDate := range []string{
		"Set",
		// A 304 has no trailer section: a Date in the header section is
		// its Date, whatever the handler set as a trailer.
		"Set then AddTrailer of another spelling and Set",
		// A header with a Date too many, as one read from another server
		// can be: the 304 has one, the first, however the names are spelled.
		"two read from a response",
		"two of different spellings read from a response",
	} {
		for _, disableNormalizing := range []bool{false, true} {
			if strings.Contains(setDate, "another spelling") && !disableNormalizing {
				// One name, whose Date is the one set last.
				continue
			}
			for _, noDefaultDate := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/disableNormalizing=%t/noDefaultDate=%t", setDate, disableNormalizing, noDefaultDate), func(t *testing.T) {
					testRequestCtxNotModified(t, setDate, disableNormalizing, noDefaultDate)
				})
			}
		}
	}
	t.Run("empty first Date with two more spellings", func(t *testing.T) {
		var ctx RequestCtx
		h := &ctx.Response.Header
		h.DisableNormalizing()
		const input = "HTTP/1.1 200 OK\r\ndAte: \r\nVary: Origin\r\nDate: second\r\nVary: Accept-Encoding\r\nDATE: third\r\n\r\n"
		if err := h.Read(bufio.NewReader(strings.NewReader(input))); err != nil {
			t.Fatal(err)
		}
		ctx.NotModified()
		h.noDefaultDate = true
		got := h.String()
		if !strings.Contains(got, "\r\ndAte: \r\nVary: Origin\r\nVary: Accept-Encoding\r\n") ||
			strings.Count(strings.ToLower(got), "\r\ndate:") != 1 {
			t.Fatalf("expected the first Date and both Vary fields, got %q", got)
		}
	})
}

func testRequestCtxNotModified(t *testing.T, setDate string, disableNormalizing, noDefaultDate bool) {
	t.Helper()

	const date = "Thu, 01 Dec 2033 15:00:00 GMT"
	when := fmt.Sprintf("%s, disableNormalizing=%t, noDefaultDate=%t", setDate, disableNormalizing, noDefaultDate)
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			h := &ctx.Response.Header
			if second, ok := map[string]string{
				"two read from a response":                        "date",
				"two of different spellings read from a response": "DATE",
			}[setDate]; ok {
				read := "HTTP/1.1 200 OK\r\ndate: " + date + "\r\n" + second + ": Wed, 30 Nov 2033 15:00:00 GMT\r\nContent-Length: 5\r\n\r\n"
				if err := h.Read(bufio.NewReader(strings.NewReader(read))); err != nil {
					t.Errorf("%s: %v", when, err)
				}
			}
			h.Set("x-custom", "foo")
			h.Set("cache-control", "max-age=60")
			h.Set("content-location", "/foo.en")
			switch setDate {
			case "Set":
				h.Set("date", date)
			case "Set then AddTrailer of another spelling and Set":
				// With names that aren't normalized these are two names,
				// and the first stays in the header section.
				h.Set("date", date)
				if err := h.AddTrailer("DATE"); err != nil {
					t.Error(err)
				}
				h.Set("DATE", "Wed, 30 Nov 2033 15:00:00 GMT")
			}
			h.Set("etag", `"abc"`)
			h.Set("expires", "Thu, 01 Dec 2033 16:00:00 GMT")
			h.Add("vary", "Origin")
			h.Add("vary", "Accept-Encoding")
			h.Set("content-type", "text/html")
			h.Set("content-encoding", "gzip")
			h.Set("set-cookie", "a=b")
			ctx.SetBodyString("hello")
			ctx.NotModified()
		},
		DisableHeaderNamesNormalizing: disableNormalizing,
		NoDefaultDate:                 noDefaultDate,
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("%s: unexpected error from serveConn: %v", when, err)
	}
	resp := strings.ToLower(rw.w.String())

	if !strings.HasPrefix(resp, "http/1.1 304 not modified\r\n") || !strings.HasSuffix(resp, "\r\n\r\n") {
		t.Fatalf("%s: unexpected response %q", when, resp)
	}
	for _, line := range []string{
		"cache-control: max-age=60",
		"content-location: /foo.en",
		`etag: "abc"`,
		"expires: thu, 01 dec 2033 16:00:00 gmt",
		"vary: origin",
		"vary: accept-encoding",
		"date: ",
	} {
		if !strings.Contains(resp, "\r\n"+line) {
			t.Fatalf("%s: missing %q in response %q", when, line, resp)
		}
	}
	for _, name := range []string{"x-custom", "content-type", "content-encoding", "content-length", "set-cookie", "trailer", "transfer-encoding"} {
		if strings.Contains(resp, "\r\n"+name+":") {
			t.Fatalf("%s: unexpected %q in response %q", when, name, resp)
		}
	}
	// The 304 has the Date the 200 would have had: the one the handler set
	// where the server writes none of its own, and the server's otherwise.
	if n := strings.Count(resp, "\r\ndate: "); n != 1 {
		t.Fatalf("%s: %d Date headers in response %q, want one", when, n, resp)
	}
	if set := strings.Contains(resp, "\r\ndate: "+strings.ToLower(date)+"\r\n"); set != noDefaultDate {
		t.Fatalf("%s: the Date the handler set is in the response: %t; response %q", when, set, resp)
	}
}

func TestRequestCtxResponseHeaderNormalization(t *testing.T) {
	t.Parallel()

	for _, disableNormalizing := range []bool{false, true} {
		for name, respond := range map[string]func(*RequestCtx){
			"Error":       func(ctx *RequestCtx) { ctx.Error("bad gateway", StatusBadGateway) },
			"NotFound":    (*RequestCtx).NotFound,
			"NotModified": (*RequestCtx).NotModified,
		} {
			t.Run(fmt.Sprintf("%s/disableNormalizing=%t", name, disableNormalizing), func(t *testing.T) {
				s := &Server{
					Handler: func(ctx *RequestCtx) {
						respond(ctx)
						ctx.Response.Header.Set("x-request-id", "1")
					},
					DisableHeaderNamesNormalizing: disableNormalizing,
				}

				rw := &readWriter{}
				rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("Unexpected error from serveConn: %v", err)
				}
				want := "\r\nX-Request-Id: 1\r\n"
				if disableNormalizing {
					want = "\r\nx-request-id: 1\r\n"
				}
				if resp := rw.w.String(); !strings.Contains(resp, want) {
					t.Fatalf("missing %q in response %q", want, resp)
				}
			})
		}
	}
}

func TestRequestCtxNotModifiedClosesBodyStreamFirst(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	h := &ctx.Response.Header
	h.Set(HeaderVary, "Origin")
	h.Set("X-Discard", "1")
	ctx.SetBodyStream(&closeHookReader{Reader: strings.NewReader("hello"), close: func() { h.Del(HeaderVary) }}, 5)
	ctx.NotModified()

	if resp := ctx.Response.String(); strings.Contains(resp, "X-Discard") || strings.Contains(resp, "Vary") {
		t.Fatalf("unexpected response %q", resp)
	}
}

type closeHookReader struct {
	io.Reader

	close func()
}

func (r *closeHookReader) Close() error {
	r.close()
	return nil
}

func TestServerResponseServerHeader(t *testing.T) {
	t.Parallel()

	serverName := "foobar serv"

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			name := ctx.Response.Header.Server()
			if string(name) != serverName {
				fmt.Fprintf(ctx, "unexpected server name: %q. Expecting %q", name, serverName)
			} else {
				ctx.WriteString("OK") //nolint:errcheck
			}

			// make sure the server name is sent to the client after ctx.Response.Reset()
			ctx.NotFound()
		},
		Name: serverName,
	}

	ln := fasthttputil.NewInmemoryListener()

	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		br := bufio.NewReader(c)
		var resp Response
		if err = resp.Read(br); err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if resp.StatusCode() != StatusNotFound {
			t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotFound)
		}
		if string(resp.Body()) != "404 Page not found" {
			t.Errorf("unexpected body: %q. Expecting %q", resp.Body(), "404 Page not found")
		}
		if string(resp.Header.Server()) != serverName {
			t.Errorf("unexpected server header: %q. Expecting %q", resp.Header.Server(), serverName)
		}
		if err = c.Close(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestServerResponseBodyStream(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	readyCh := make(chan struct{})
	h := func(ctx *RequestCtx) {
		ctx.SetConnectionClose()
		if ctx.IsBodyStream() {
			t.Fatal("IsBodyStream must return false")
		}
		ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
			fmt.Fprintf(w, "first")
			if err := w.Flush(); err != nil {
				return
			}
			<-readyCh
			fmt.Fprintf(w, "second")
			// there is no need to flush w here, since it will
			// be flushed automatically after returning from StreamWriter.
		})
		if !ctx.IsBodyStream() {
			t.Fatal("IsBodyStream must return true")
		}
	}

	serverCh := make(chan struct{})
	go func() {
		if err := Serve(ln, h); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		br := bufio.NewReader(c)
		var respH ResponseHeader
		if err = respH.Read(br); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if respH.StatusCode() != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", respH.StatusCode(), StatusOK)
		}

		buf := make([]byte, 1024)
		n, err := br.Read(buf)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		b := buf[:n]
		if string(b) != "5\r\nfirst\r\n" {
			t.Errorf("unexpected result %q. Expecting %q", b, "5\r\nfirst\r\n")
		}
		close(readyCh)

		tail, err := io.ReadAll(br)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if string(tail) != "6\r\nsecond\r\n0\r\n\r\n" {
			t.Errorf("unexpected tail %q. Expecting %q", tail, "6\r\nsecond\r\n0\r\n\r\n")
		}

		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestServerDisableKeepalive(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
		DisableKeepalive: true,
	}

	ln := fasthttputil.NewInmemoryListener()

	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	clientCh := make(chan struct{})
	go func() {
		c, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		if _, err = c.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		br := bufio.NewReader(c)
		var resp Response
		if err = resp.Read(br); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
		}
		if !resp.ConnectionClose() {
			t.Error("expecting 'Connection: close' response header")
		}
		if string(resp.Body()) != "OK" {
			t.Errorf("unexpected body: %q. Expecting %q", resp.Body(), "OK")
		}

		// make sure the connection is closed
		data, err := io.ReadAll(br)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if len(data) > 0 {
			t.Errorf("unexpected data read from the connection: %q. Expecting empty data", data)
		}

		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestServerMaxConnsPerIPLimit(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
		MaxConnsPerIP: 1,
		Logger:        &testLogger{},
	}

	ln := fasthttputil.NewInmemoryListener()

	serverCh := make(chan struct{})
	go func() {
		fakeLN := &fakeIPListener{
			Listener: ln,
		}
		if err := s.Serve(fakeLN); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	clientCh := make(chan struct{})
	go func() {
		c1, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		c2, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		br := bufio.NewReader(c2)
		var resp Response
		if err = resp.Read(br); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusTooManyRequests {
			t.Errorf("unexpected status code for the second connection: %d. Expecting %d",
				resp.StatusCode(), StatusTooManyRequests)
		}

		if _, err = c1.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error when writing to the first connection: %v", err)
		}
		br = bufio.NewReader(c1)
		if err = resp.Read(br); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Errorf("unexpected status code for the first connection: %d. Expecting %d",
				resp.StatusCode(), StatusOK)
		}
		if string(resp.Body()) != "OK" {
			t.Errorf("unexpected body for the first connection: %q. Expecting %q", resp.Body(), "OK")
		}
		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

// A hijack handler that closes its connection gives the connection's place
// under MaxConnsPerIP back, although it has not returned.
func TestServerMaxConnsPerIPHijackClose(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	defer close(release)
	closed := make(chan struct{})
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if string(ctx.Path()) != "/hijack" {
				ctx.WriteString("OK") //nolint:errcheck
				return
			}
			ctx.Hijack(func(c net.Conn) {
				c.Close()
				close(closed)
				<-release
			})
		},
		MaxConnsPerIP: 1,
		Logger:        &testLogger{},
	}

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()
	go s.Serve(&fakeIPListener{Listener: ln}) //nolint:errcheck

	// The client's reads and writes have a deadline, so a server that keeps
	// the connection open or its place taken fails the test.
	dial := func() net.Conn {
		t.Helper()
		c, err := ln.Dial()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err = c.SetDeadline(time.Now().Add(testTimeout(time.Second))); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return c
	}

	c1 := dial()
	defer c1.Close()
	if _, err := c1.Write([]byte("GET /hijack HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error when writing to the first connection: %v", err)
	}
	br := bufio.NewReader(c1)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The connection is closed while its handler is still running.
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("unexpected error on the hijacked connection: %v. Expecting %v", err, io.EOF)
	}
	// The place is given back by the time Close returns, which is after the
	// client sees the connection closed.
	select {
	case <-closed:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	c2 := dial()
	defer c2.Close()
	if _, err := c2.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error when writing to the second connection: %v", err)
	}
	if err := resp.Read(bufio.NewReader(c2)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code for the second connection: %d. Expecting %d",
			resp.StatusCode(), StatusOK)
	}
}

func TestServerMaxConnsPerIPLimitIPv6(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler:       func(ctx *RequestCtx) { ctx.WriteString("OK") }, //nolint:errcheck
		MaxConnsPerIP: 1,
		Logger:        &testLogger{},
	}

	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback available: %v", err)
	}
	serverCh := make(chan error, 1)
	go func() { serverCh <- s.Serve(ln) }()

	first, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dialing: %v", err)
	}
	defer first.Close()
	second, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dialing: %v", err)
	}
	defer second.Close()

	if err := second.SetReadDeadline(time.Now().Add(testTimeout(time.Second))); err != nil {
		t.Fatalf("setting deadline: %v", err)
	}
	var resp Response
	if err := resp.Read(bufio.NewReader(second)); err != nil {
		t.Fatalf("reading the refusal: %v", err)
	}
	if resp.StatusCode() != StatusTooManyRequests {
		t.Fatalf("second connection status code = %d, want %d", resp.StatusCode(), StatusTooManyRequests)
	}

	first.Close()
	second.Close()
	if err := s.Shutdown(); err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
	if err := <-serverCh; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
}

func TestServerMaxConnsPerIPTLSRejectDoesNotBlockAccept(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
		ReadTimeout:   testTimeout(2 * time.Second),
		MaxConnsPerIP: 1,
		Logger:        &testLogger{},
	}
	if err = s.AppendCertEmbed(certData, keyData); err != nil {
		t.Fatal(err)
	}
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- s.ServeTLS(ln, "", "")
	}()
	defer func() {
		ln.Close()
		select {
		case err := <-serverErr:
			if err != nil {
				t.Errorf("ServeTLS: %v", err)
			}
		case <-time.After(testTimeout(3 * time.Second)):
			t.Error("ServeTLS did not stop after closing its listener")
		}
	}()

	// The first client occupies the per-IP slot without sending a ClientHello.
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()

	waitForCount := func(want int) {
		t.Helper()
		deadline := time.Now().Add(testTimeout(3 * time.Second))
		for time.Now().Before(deadline) {
			s.perIPConnCounter.lock.Lock()
			count := 0
			for _, n := range s.perIPConnCounter.m {
				count += n
			}
			s.perIPConnCounter.lock.Unlock()
			if count == want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("per-IP connection count did not become %d", want)
	}
	waitForCount(1)

	// The second client also sends nothing. Its rejected TLS socket must be
	// closed without a handshake on the accept loop.
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if err = c2.SetReadDeadline(time.Now().Add(testTimeout(500 * time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err = c2.Read(b[:]); err != io.EOF {
		t.Fatalf("rejected TLS connection should close without a handshake; read error: %v", err)
	}
	c1.Close()
	waitForCount(0)

	c3, err := tls.DialWithDialer(&net.Dialer{Timeout: testTimeout(time.Second)},
		"tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("TLS handshake after per-IP slot was released: %v", err)
	}
	defer c3.Close()
	if _, err = c3.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err = resp.Read(bufio.NewReader(c3)); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode() != StatusOK || string(resp.Body()) != "OK" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode(), resp.Body())
	}
}

func TestServerConcurrencyTLSRejectDoesNotBlockAccept(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
		Concurrency: 1,
		ReadTimeout: testTimeout(2 * time.Second),
		Logger:      &testLogger{},
	}
	if err = s.AppendCertEmbed(certData, keyData); err != nil {
		t.Fatal(err)
	}
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- s.ServeTLS(ln, "", "")
	}()
	defer func() {
		ln.Close()
		select {
		case err := <-serverErr:
			if err != nil {
				t.Errorf("ServeTLS: %v", err)
			}
		case <-time.After(testTimeout(3 * time.Second)):
			t.Error("ServeTLS did not stop after closing its listener")
		}
	}()

	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	dialTLS := func() (*tls.Conn, error) {
		return tls.DialWithDialer(&net.Dialer{Timeout: testTimeout(time.Second)},
			"tcp", ln.Addr().String(), tlsConfig)
	}
	// Finish the first handshake so its worker is definitely occupied while
	// it waits for an HTTP request.
	c1, err := dialTLS()
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()

	// The over-limit connection never sends a ClientHello. It must be closed
	// before the server attempts to accept another connection.
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if err = c2.SetReadDeadline(time.Now().Add(testTimeout(500 * time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err = c2.Read(b[:]); err != io.EOF {
		t.Fatalf("rejected TLS connection should close without a handshake; read error: %v", err)
	}
	c1.Close()

	deadline := time.Now().Add(testTimeout(3 * time.Second))
	for s.open.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("first TLS connection did not close")
		}
		time.Sleep(time.Millisecond)
	}
	var c3 *tls.Conn
	for time.Now().Before(deadline) {
		c3, err = dialTLS()
		if err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		t.Fatalf("TLS handshake after worker was released: %v", err)
	}
	defer c3.Close()
	if _, err = c3.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err = resp.Read(bufio.NewReader(c3)); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode() != StatusOK || string(resp.Body()) != "OK" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode(), resp.Body())
	}
}

func TestServeConnTLSConcurrencyRejectDoesNotBlock(t *testing.T) {
	t.Parallel()

	s := &Server{Concurrency: 1}
	if !s.tryAcquireConcurrency() {
		t.Fatal("could not occupy concurrency slot")
	}
	defer s.releaseConcurrency()
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	result := make(chan error, 1)
	go func() {
		result <- s.ServeConn(tls.Server(server, &tls.Config{}))
	}()
	select {
	case err := <-result:
		if !errors.Is(err, ErrConcurrencyLimit) {
			t.Fatalf("ServeConn error = %v; want %v", err, ErrConcurrencyLimit)
		}
	case <-time.After(testTimeout(500 * time.Millisecond)):
		client.Close()
		t.Fatal("ServeConn blocked waiting for a TLS ClientHello on a rejected connection")
	}
}

func TestServeConnWrappedTLSConcurrencyRejectDoesNotBlock(t *testing.T) {
	t.Parallel()

	s := &Server{Concurrency: 1, MaxConnsPerIP: 1}
	if !s.tryAcquireConcurrency() {
		t.Fatal("could not occupy concurrency slot")
	}
	defer s.releaseConcurrency()
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	// Embedding tls.Conn preserves its TLS methods, but causes the per-IP
	// limiter to use perIPConn rather than perIPTLSConn.
	c := struct{ *tls.Conn }{tls.Server(&fakeIPConn{Conn: server}, &tls.Config{})}
	result := make(chan error, 1)
	go func() {
		result <- s.ServeConn(c)
	}()
	select {
	case err := <-result:
		if !errors.Is(err, ErrConcurrencyLimit) {
			t.Fatalf("ServeConn error = %v; want %v", err, ErrConcurrencyLimit)
		}
	case <-time.After(testTimeout(500 * time.Millisecond)):
		client.Close()
		<-result
		t.Fatal("ServeConn blocked waiting for a TLS ClientHello on a wrapped rejected connection")
	}

	s.perIPConnCounter.lock.Lock()
	defer s.perIPConnCounter.lock.Unlock()
	if len(s.perIPConnCounter.m) != 0 {
		t.Fatal("rejected connection did not release its per-IP slot")
	}
}

type acceptErrorListener struct {
	net.Listener

	err error
}

func (ln *acceptErrorListener) Accept() (net.Conn, error) {
	if ln.err != nil {
		err := ln.err
		ln.err = nil
		return nil, err
	}
	return ln.Listener.Accept()
}

func TestAcceptConnRetriesDescriptorExhaustion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c, peer := net.Pipe()
		defer c.Close()
		defer peer.Close()
		ln := &acceptErrorListener{
			Listener: newOneConnListener(c),
			err: &net.OpError{
				Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE),
			},
		}
		var lastPerIPErrorTime time.Time
		got, err := acceptConn(&Server{Logger: &testLogger{}}, ln, &lastPerIPErrorTime)
		if err != nil || got != c {
			t.Fatalf("expected connection after descriptor exhaustion, got %v, %v", got, err)
		}
	})
}

// connsListener accepts the given connections and then reports io.EOF.
type connsListener struct {
	net.Listener

	conns []net.Conn
}

func (ln *connsListener) Accept() (net.Conn, error) {
	if len(ln.conns) == 0 {
		return nil, io.EOF
	}
	c := ln.conns[0]
	ln.conns = ln.conns[1:]
	return c, nil
}

type keepAliveErrorConn struct {
	readWriter

	keepAliveErr error
	periodErr    error
	closed       chan struct{}
}

func (c *keepAliveErrorConn) SetKeepAlive(bool) error {
	return c.keepAliveErr
}

func (c *keepAliveErrorConn) SetKeepAlivePeriod(time.Duration) error {
	return c.periodErr
}

func (c *keepAliveErrorConn) Close() error {
	close(c.closed)
	return nil
}

func TestServerTCPKeepaliveErrorKeepsServing(t *testing.T) {
	t.Parallel()

	for _, logAllErrors := range []bool{false, true} {
		conns := []*keepAliveErrorConn{
			{keepAliveErr: errors.New("keepalive failed")},
			{periodErr: errors.New("period failed")},
			{},
		}
		ln := &connsListener{}
		for _, c := range conns {
			c.closed = make(chan struct{})
			c.r.WriteString("GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")
			ln.conns = append(ln.conns, c)
		}

		logger := &testLogger{}
		s := &Server{
			Handler:            func(ctx *RequestCtx) { ctx.WriteString("OK") }, //nolint:errcheck
			TCPKeepalive:       true,
			TCPKeepalivePeriod: time.Minute,
			LogAllErrors:       logAllErrors,
			Logger:             logger,
		}
		if err := s.Serve(ln); err != nil {
			t.Fatalf("a keepalive error stopped the server: %v", err)
		}
		for i, c := range conns {
			select {
			case <-c.closed:
			case <-time.After(testTimeout(5 * time.Second)):
				t.Fatalf("connection %d was not served", i)
			}
			if got := c.w.String(); !strings.HasSuffix(got, "\r\n\r\nOK") {
				t.Fatalf("unexpected response on connection %d: %q", i, got)
			}
		}

		logger.lock.Lock()
		out := logger.out
		logger.lock.Unlock()
		for _, msg := range []string{"keepalive failed", "period failed"} {
			if strings.Contains(out, msg) != logAllErrors {
				t.Fatalf("unexpected log with LogAllErrors=%v: %q", logAllErrors, out)
			}
		}
	}
}

type keepAliveConnRecorder struct {
	readWriter

	keepAlive bool
	period    time.Duration
}

func (c *keepAliveConnRecorder) SetKeepAlive(keepalive bool) error {
	c.keepAlive = keepalive
	return nil
}

func (c *keepAliveConnRecorder) SetKeepAlivePeriod(d time.Duration) error {
	c.period = d
	return nil
}

func TestServerTCPKeepaliveTLS(t *testing.T) {
	t.Parallel()

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		c := &keepAliveConnRecorder{}
		s := &Server{
			Handler:            func(*RequestCtx) {},
			TCPKeepalive:       enabled,
			TCPKeepalivePeriod: time.Minute,
			Logger:             &testLogger{},
		}
		if err := s.ServeTLSEmbed(&connsListener{conns: []net.Conn{c}}, certData, keyData); err != nil {
			t.Fatal(err)
		}
		var period time.Duration
		if enabled {
			period = time.Minute
		}
		if c.keepAlive != enabled || c.period != period {
			t.Fatalf("TCPKeepalive=%v: got keep-alive %v with period %v; want %v with period %v",
				enabled, c.keepAlive, c.period, enabled, period)
		}
	}
}

type fakeIPListener struct {
	net.Listener
}

func (ln *fakeIPListener) Accept() (net.Conn, error) {
	conn, err := ln.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &fakeIPConn{
		Conn: conn,
	}, nil
}

type fakeIPConn struct {
	net.Conn
}

func (conn *fakeIPConn) RemoteAddr() net.Addr {
	addr, err := net.ResolveTCPAddr("tcp4", "1.2.3.4:5789")
	if err != nil {
		panic(fmt.Sprintf("BUG: unexpected error: %v", err))
	}
	return addr
}

func TestServerConcurrencyLimit(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
		Concurrency: 1,
		Logger:      &testLogger{},
	}

	ln := fasthttputil.NewInmemoryListener()

	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	clientCh := make(chan struct{})
	go func() {
		c1, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		c2, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		br := bufio.NewReader(c2)
		var resp Response
		if err = resp.Read(br); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusServiceUnavailable {
			t.Errorf("unexpected status code for the second connection: %d. Expecting %d",
				resp.StatusCode(), StatusServiceUnavailable)
		}

		if _, err = c1.Write([]byte("GET / HTTP/1.1\r\nHost: aa\r\n\r\n")); err != nil {
			t.Errorf("unexpected error when writing to the first connection: %v", err)
		}
		br = bufio.NewReader(c1)
		if err = resp.Read(br); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Errorf("unexpected status code for the first connection: %d. Expecting %d",
				resp.StatusCode(), StatusOK)
		}
		if string(resp.Body()) != "OK" {
			t.Errorf("unexpected body for the first connection: %q. Expecting %q", resp.Body(), "OK")
		}
		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestRejectedRequestsCount(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
		Concurrency: 1,
		Logger:      &testLogger{},
	}

	ln := fasthttputil.NewInmemoryListener()

	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	clientCh := make(chan struct{})
	expectedCount := 5
	go func() {
		for i := 0; i < expectedCount+1; i++ {
			_, err := ln.Dial()
			if err != nil {
				t.Errorf("unexpected error: %v", err)

				return
			}
		}

		// The server's worker pool is a separate goroutine, give it
		// a little bit of time to process the failed connection,
		// otherwise the test may fail from time to time.
		time.Sleep(time.Millisecond * 10)

		if cnt := s.GetRejectedConnectionsCount(); cnt != uint32(expectedCount) {
			t.Errorf("unexpected rejected connections count: %d. Expecting %d",
				cnt, expectedCount)
		}

		close(clientCh)
	}()

	select {
	case <-clientCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestServerWriteFastError(t *testing.T) {
	t.Parallel()

	s := &Server{
		Name: "foobar",
	}
	var buf bytes.Buffer
	expectedBody := "access denied"
	s.writeFastError(&buf, StatusForbidden, expectedBody)

	br := bufio.NewReader(&buf)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusForbidden {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusForbidden)
	}
	body := resp.Body()
	if string(body) != expectedBody {
		t.Fatalf("unexpected body: %q. Expecting %q", body, expectedBody)
	}
	server := string(resp.Header.Server())
	if server != s.Name {
		t.Fatalf("unexpected server: %q. Expecting %q", server, s.Name)
	}
	contentType := string(resp.Header.ContentType())
	if contentType != "text/plain" {
		t.Fatalf("unexpected content-type: %q. Expecting %q", contentType, "text/plain")
	}
	if !resp.Header.ConnectionClose() {
		t.Fatal("expecting 'Connection: close' response header")
	}
	date := string(resp.Header.Peek(HeaderDate))
	if _, err := time.Parse(time.RFC1123, date); err != nil {
		t.Fatalf("invalid date header %q: %v", date, err)
	}
}

func TestServerTLS(t *testing.T) {
	t.Parallel()

	text := []byte("Make fasthttp great again")
	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Write(text) //nolint:errcheck
		},
	}

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}

	err = s.AppendCertEmbed(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		err = s.ServeTLS(ln, "", "")
		if err != nil {
			t.Error(err)
		}
	}()

	c := &Client{
		ReadTimeout: time.Second * 2,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	req, res := AcquireRequest(), AcquireResponse()
	req.SetRequestURI("https://some.url")

	err = c.Do(req, res)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(text, res.Body()) {
		t.Fatal("error transmitting information")
	}
}

func TestServerAppendCertEmbedConcurrent(t *testing.T) {
	t.Parallel()

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}

	var s Server
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if err := s.AppendCertEmbed(certData, keyData); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
	wg.Wait()

	s.mu.Lock()
	certs := len(s.TLSConfig.Certificates)
	s.mu.Unlock()
	if certs != 10 {
		t.Fatalf("unexpected certificate count: %d. Expecting 10", certs)
	}
}

func TestServerTLSReadTimeout(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		ReadTimeout: time.Millisecond * 500,
		Logger:      &testLogger{}, // Ignore log output.
		Handler: func(ctx *RequestCtx) {
		},
	}

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}

	err = s.AppendCertEmbed(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		err = s.ServeTLS(ln, "", "")
		if err != nil {
			t.Error(err)
		}
	}()

	c, err := ln.Dial()
	if err != nil {
		t.Error(err)
	}

	r := make(chan error)

	go func() {
		b := make([]byte, 1)
		_, err := c.Read(b)
		c.Close()
		r <- err
	}()

	select {
	case err = <-r:
	case <-time.After(testTimeout(time.Second * 2)):
	}

	if err == nil {
		t.Error("server didn't close connection after timeout")
	}
}

func TestServerReduceMemoryUsageReadTimeoutOnFirstByte(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			t.Error("shouldn't reach handler")
		},
		ReduceMemoryUsage: true,
		ReadTimeout:       100 * time.Millisecond,
		Logger:            &testLogger{},
	}

	pipe := fasthttputil.NewPipeConns()
	cc, sc := pipe.Conn1(), pipe.Conn2()
	defer cc.Close()

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- s.ServeConn(sc)
	}()

	readErrCh := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := cc.Read(b[:])
		readErrCh <- err
	}()

	select {
	case err := <-readErrCh:
		if err == nil {
			t.Fatal("server didn't close connection after first-byte timeout")
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("server didn't close connection after first-byte timeout")
	}

	select {
	case err := <-serveErrCh:
		if err != nil {
			t.Fatalf("unexpected error from ServeConn: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout waiting for ServeConn")
	}
}

func TestServerServeTLSEmbed(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}

	// start the server
	ch := make(chan struct{})
	go func() {
		err := ServeTLSEmbed(ln, certData, keyData, func(ctx *RequestCtx) {
			if !ctx.IsTLS() {
				ctx.Error("expecting tls", StatusBadRequest)
				return
			}
			if !ctx.URI().isHTTPS() {
				ctx.Error(fmt.Sprintf("unexpected scheme=%q. Expecting %q", ctx.URI().Scheme(), "https"), StatusBadRequest)
				return
			}
			ctx.WriteString("success") //nolint:errcheck
		})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(ch)
	}()

	// establish connection to the server
	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tlsConn := tls.Client(conn, &tls.Config{
		InsecureSkipVerify: true,
	})

	// send request
	if _, err = tlsConn.Write([]byte("GET / HTTP/1.1\r\nHost: aaa\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// read response
	respCh := make(chan struct{})
	go func() {
		br := bufio.NewReader(tlsConn)
		var resp Response
		if err := resp.Read(br); err != nil {
			t.Error("unexpected error")
		}
		body := resp.Body()
		if string(body) != "success" {
			t.Errorf("unexpected response body %q. Expecting %q", body, "success")
		}
		close(respCh)
	}()
	select {
	case <-respCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	// close the server
	if err = ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestServerServeTLSGetConfigForClient(t *testing.T) {
	t.Parallel()

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}

	for name, serve := range map[string]func(*Server, net.Listener) error{
		"ServeTLS":      func(s *Server, ln net.Listener) error { return s.ServeTLS(ln, "", "") },
		"ServeTLSEmbed": func(s *Server, ln net.Listener) error { return s.ServeTLSEmbed(ln, nil, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ln := fasthttputil.NewInmemoryListener()
			s := &Server{
				Handler: func(ctx *RequestCtx) {
					ctx.WriteString("success") //nolint:errcheck
				},
				TLSConfig: &tls.Config{
					GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
						return &tls.Config{Certificates: []tls.Certificate{cert}}, nil
					},
				},
			}
			serverErr := make(chan error, 1)
			go func() {
				serverErr <- serve(s, ln)
				ln.Close()
			}()

			c := &HostClient{
				Addr:      "localhost",
				IsTLS:     true,
				TLSConfig: &tls.Config{InsecureSkipVerify: true},
				Dial:      func(string) (net.Conn, error) { return ln.Dial() },
			}
			_, body, err := c.GetTimeout(nil, "https://localhost/", testTimeout(5*time.Second))
			if err != nil || string(body) != "success" {
				t.Errorf("unexpected response body %q, error %v", body, err)
			}
			ln.Close()
			if err := <-serverErr; err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			if err := serve(&Server{}, ln); err != errNoCertOrKeyProvided {
				t.Errorf("unexpected error without a certificate: %v. Expecting %v", err, errNoCertOrKeyProvided)
			}
		})
	}
}

func TestServerListenAndServeTLSClosesListenerOnCertError(t *testing.T) {
	// Not parallel on purpose: the test binds a specific address and then
	// rebinds the same address to verify that the listener allocated by
	// ListenAndServeTLS is closed when ServeTLS fails before handing
	// ownership of the listener over to Serve.

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	addr := ln.Addr().String()
	if err = ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	s := &Server{
		Handler: func(*RequestCtx) {},
	}

	// Missing certificate files make ServeTLS return an error before Serve
	// takes ownership of the listener created by ListenAndServeTLS.
	if err = s.ListenAndServeTLS(addr, "does-not-exist-cert", "does-not-exist-key"); err == nil {
		t.Fatal("expected error when serving TLS with missing certificate files")
	}

	// The listener must have been closed on the error path; otherwise the
	// address is still in use and rebinding it fails.
	ln, err = net.Listen("tcp4", addr)
	if err != nil {
		t.Fatalf("listener leaked: address %q still in use after serve error: %v", addr, err)
	}
	if err = ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestServerListenAndServeTLSEmbedClosesListenerOnCertError(t *testing.T) {
	// Not parallel on purpose: see TestServerListenAndServeTLSClosesListenerOnCertError.

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	addr := ln.Addr().String()
	if err = ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	s := &Server{
		Handler: func(*RequestCtx) {},
	}

	// Invalid certificate data makes ServeTLSEmbed return an error before
	// Serve takes ownership of the listener created by ListenAndServeTLSEmbed.
	if err = s.ListenAndServeTLSEmbed(addr, []byte("invalid cert"), []byte("invalid key")); err == nil {
		t.Fatal("expected error when serving TLS with invalid certificate data")
	}

	// The listener must have been closed on the error path; otherwise the
	// address is still in use and rebinding it fails.
	ln, err = net.Listen("tcp4", addr)
	if err != nil {
		t.Fatalf("listener leaked: address %q still in use after serve error: %v", addr, err)
	}
	if err = ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestServerMultipartFormDataRequest(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		StreamRequestBody            bool
		DisablePreParseMultipartForm bool
	}{
		{StreamRequestBody: false, DisablePreParseMultipartForm: false},
		{StreamRequestBody: false, DisablePreParseMultipartForm: true},
		{StreamRequestBody: true, DisablePreParseMultipartForm: false},
		{StreamRequestBody: true, DisablePreParseMultipartForm: true},
	} {
		b := strings.ReplaceAll(`------WebKitFormBoundaryJwfATyF8tmxSJnLg
Content-Disposition: form-data; name="f1"

value1
------WebKitFormBoundaryJwfATyF8tmxSJnLg
Content-Disposition: form-data; name="fileaaa"; filename="TODO"
Content-Type: application/octet-stream

- SessionClient with referer and cookies support.
- Client with requests' pipelining support.
- ProxyHandler similar to FSHandler.
- WebSockets. See https://tools.ietf.org/html/rfc6455 .
- HTTP/2.0. See https://tools.ietf.org/html/rfc7540 .

------WebKitFormBoundaryJwfATyF8tmxSJnLg--
`, "\n", "\r\n")

		reqS := fmt.Sprintf(strings.ReplaceAll(`POST /upload HTTP/1.1
Host: qwerty.com
Content-Length: %d
Content-Type: multipart/form-data; boundary=----WebKitFormBoundaryJwfATyF8tmxSJnLg

%s

GET / HTTP/1.1
Host: asbd
Connection: close

`, "\n", "\r\n"), len(b), b)

		ln := fasthttputil.NewInmemoryListener()

		s := &Server{
			StreamRequestBody:            test.StreamRequestBody,
			DisablePreParseMultipartForm: test.DisablePreParseMultipartForm,
			Handler: func(ctx *RequestCtx) {
				switch string(ctx.Path()) {
				case "/upload":
					f, err := ctx.MultipartForm()
					if err != nil {
						t.Errorf("unexpected error: %v", err)
					}
					if len(f.Value) != 1 {
						t.Errorf("unexpected values %d. Expecting %d", len(f.Value), 1)
					}
					if len(f.File) != 1 {
						t.Errorf("unexpected file values %d. Expecting %d", len(f.File), 1)
					}
					fv := ctx.FormValue("f1")
					if string(fv) != "value1" {
						t.Errorf("unexpected form value: %q. Expecting %q", fv, "value1")
					}
					ctx.Redirect("/", StatusSeeOther)
				default:
					ctx.WriteString("non-upload") //nolint:errcheck
				}
			},
		}

		ch := make(chan struct{})
		go func() {
			if err := s.Serve(ln); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			close(ch)
		}()

		conn, err := ln.Dial()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err = conn.Write([]byte(reqS)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var resp Response
		br := bufio.NewReader(conn)
		respCh := make(chan struct{})
		go func() {
			if err := resp.Read(br); err != nil {
				t.Errorf("error when reading response: %v", err)
			}
			if resp.StatusCode() != StatusSeeOther {
				t.Errorf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusSeeOther)
			}
			loc := resp.Header.Peek(HeaderLocation)
			if string(loc) != "http://qwerty.com/" {
				t.Errorf("unexpected location %q. Expecting %q", loc, "http://qwerty.com/")
			}

			if err := resp.Read(br); err != nil {
				t.Errorf("error when reading the second response: %v", err)
			}
			if resp.StatusCode() != StatusOK {
				t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
			}
			body := resp.Body()
			if string(body) != "non-upload" {
				t.Errorf("unexpected body %q. Expecting %q", body, "non-upload")
			}
			close(respCh)
		}()

		select {
		case <-respCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("timeout")
		}

		if err := ln.Close(); err != nil {
			t.Fatalf("error when closing listener: %v", err)
		}

		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("timeout when waiting for the server to stop")
		}
	}
}

func TestServerDoesNotParseStreamedMultipartEpilogueAsRequest(t *testing.T) {
	t.Parallel()

	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := form + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				if _, err := ctx.MultipartForm(); err != nil {
					t.Error(err)
				}
			}
		},
	}

	_ = s.ServeConn(rw)

	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerRejectsTruncatedMultipartBody(t *testing.T) {
	t.Parallel()

	body := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"

	rw := &readWriter{}
	fmt.Fprintf(&rw.r,
		"POST / HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body)+1, body,
	)

	called := false
	s := Server{
		Handler: func(*RequestCtx) {
			called = true
		},
	}

	err := s.ServeConn(rw)

	if called {
		t.Error("handler was called for a truncated request body")
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("ServeConn error = %v; want unexpected EOF", err)
	}
}

func TestServerDoesNotParseMalformedStreamedMultipartAsRequest(t *testing.T) {
	t.Parallel()

	// ReadForm gives up on the malformed part header, well before the end of
	// the declared body.
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := "--x\r\nMalformed-Header\r\n" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				if _, err := ctx.MultipartForm(); err == nil {
					t.Error("expecting error for a malformed multipart body")
				}
			}
		},
	}

	_ = s.ServeConn(rw)

	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerRejectsTruncatedStreamedMultipartBody(t *testing.T) {
	t.Parallel()

	body := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST / HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body)+1, body,
	)

	var err error
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			_, err = ctx.MultipartForm()
		},
	}

	_ = s.ServeConn(rw)

	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("MultipartForm error = %v; want unexpected EOF", err)
	}
}

func TestServerStreamedMultipartEpilogueCountsTowardsLimit(t *testing.T) {
	t.Parallel()

	// The epilogue is request body too, so it has to be charged to maxBodySize
	// the same way the buffered path charges it, and it still has to leave the
	// connection framed once the limit is hit.
	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := form + strings.Repeat("z", 1024) + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var (
		err   error
		paths []string
	)
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				_, err = ctx.Request.MultipartFormWithLimit(len(form) + 1)
			}
		},
	}

	_ = s.ServeConn(rw)

	if !errors.Is(err, ErrBodyTooLarge) {
		t.Errorf("MultipartFormWithLimit error = %v; want %v", err, ErrBodyTooLarge)
	}
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerStreamedMultipartFormLeavesOversizedBodyUnread(t *testing.T) {
	t.Parallel()

	// Rejecting a body for exceeding the limit must not read the rest of the
	// upload first. What is left over is the server's to deal with, and here it
	// is well past maxUnreadStreamBodySize, so the connection closes rather
	// than being reused for the pipelined request.
	const limit = 1024
	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n" +
		strings.Repeat("z", maxUnreadStreamBodySize+limit) + "\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := form + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var (
		err      error
		bodyRead int
		paths    []string
	)
	s := Server{
		StreamRequestBody:  true,
		MaxRequestBodySize: 1, // A large upload must bypass multipart pre-parsing.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) != "/first" {
				return
			}
			_, err = ctx.Request.MultipartFormWithLimit(limit)
			if rs, ok := ctx.Request.bodyStream.(*requestStream); ok {
				bodyRead = rs.totalBytesRead
			}
		},
	}

	_ = s.ServeConn(rw)

	if !errors.Is(err, ErrBodyTooLarge) {
		t.Errorf("MultipartFormWithLimit error = %v; want %v", err, ErrBodyTooLarge)
	}
	if bodyRead > limit+1 {
		t.Errorf("read %d body bytes to reject a %d byte limit; want at most %d", bodyRead, limit, limit+1)
	}
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
	if resp := rw.w.String(); !strings.Contains(resp, "Connection: close") {
		t.Errorf("response = %q; want Connection: close", resp)
	}
}

func TestServerStreamedMultipartFormLeavesBodyUnreadOnEarlyError(t *testing.T) {
	t.Parallel()

	// The early validation errors return before the size limiter is installed,
	// so draining there could read an entire unbounded upload just to reject
	// it. The body stays unread, and with more than maxUnreadStreamBodySize
	// left the server closes the connection instead of reusing it.
	cases := []struct {
		name            string
		contentType     string
		contentEncoding string
		// How many body bytes the rejection itself may consume: none, except
		// for the gzip header read.
		maxRead int
	}{
		{name: "MissingBoundary", contentType: "multipart/form-data"},
		{name: "BadContentEncoding", contentType: "multipart/form-data; boundary=x", contentEncoding: "br"},
		{name: "BadGzip", contentType: "multipart/form-data; boundary=x", contentEncoding: "gzip", maxRead: 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const limit = 1024
			smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
			body := strings.Repeat("z", maxUnreadStreamBodySize+limit) + smuggled

			ce := ""
			if tc.contentEncoding != "" {
				ce = "Content-Encoding: " + tc.contentEncoding + "\r\n"
			}
			rw := &oneByteReadWriter{}
			fmt.Fprintf(&rw.r,
				"POST /first HTTP/1.1\r\n"+
					"Host: x\r\n"+
					"Content-Type: %s\r\n"+
					"%s"+
					"Content-Length: %d\r\n\r\n%s",
				tc.contentType, ce, len(body), body,
			)

			var (
				err      error
				bodyRead int
				paths    []string
			)
			s := Server{
				StreamRequestBody:            true,
				DisablePreParseMultipartForm: true,
				MaxRequestBodySize:           1, // Force RequestBodyStream.
				Handler: func(ctx *RequestCtx) {
					paths = append(paths, string(ctx.Path()))
					if string(ctx.Path()) != "/first" {
						return
					}
					_, err = ctx.Request.MultipartFormWithLimit(limit)
					if rs, ok := ctx.Request.bodyStream.(*requestStream); ok {
						bodyRead = rs.totalBytesRead
					}
				},
			}

			_ = s.ServeConn(rw)

			if err == nil {
				t.Error("expecting an error from MultipartFormWithLimit")
			}
			if bodyRead > tc.maxRead {
				t.Errorf("read %d body bytes to reject the request; want at most %d", bodyRead, tc.maxRead)
			}
			if len(paths) != 1 {
				t.Fatalf("handler paths = %q; want only [/first]", paths)
			}
			if resp := rw.w.String(); !strings.Contains(resp, "Connection: close") {
				t.Errorf("response = %q; want Connection: close", resp)
			}
		})
	}
}

func TestServerStreamedMultipartFormLeavesBodyUnreadOnCorruptGzip(t *testing.T) {
	t.Parallel()

	// A valid gzip header gets ReadForm past the setup checks and arms the
	// drain, but a corrupt DEFLATE block then aborts ReadForm and the limited
	// drain with the raw body still on the wire and the limiter nowhere near
	// zero. The remainder must be left to the server's drain rather than read in
	// full just to reject it; it is well past maxUnreadStreamBodySize, so the
	// connection closes instead of serving the pipelined request.
	const limit = 1024
	// 10-byte gzip header (magic, DEFLATE method, no flags) followed by a
	// reserved DEFLATE block type that flate rejects on the first read.
	gzipPrefix := "\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\x00\x07"
	compressed := gzipPrefix + strings.Repeat("z", maxUnreadStreamBodySize+limit)
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := compressed + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Encoding: gzip\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var (
		err      error
		bodyRead int
		paths    []string
	)
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) != "/first" {
				return
			}
			_, err = ctx.Request.MultipartFormWithLimit(limit)
			if rs, ok := ctx.Request.bodyStream.(*requestStream); ok {
				bodyRead = rs.totalBytesRead
			}
		},
	}

	_ = s.ServeConn(rw)

	if err == nil {
		t.Error("expecting an error from MultipartFormWithLimit")
	}
	// Decoding reads the gzip header and whatever the flate reader buffers
	// before it trips, but nowhere near the whole upload.
	if bodyRead >= maxUnreadStreamBodySize {
		t.Errorf("read %d body bytes to reject the request; want well under %d", bodyRead, maxUnreadStreamBodySize)
	}
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
	if resp := rw.w.String(); !strings.Contains(resp, "Connection: close") {
		t.Errorf("response = %q; want Connection: close", resp)
	}
}

func TestServerStreamedMultipartFormLeavesBodyUnreadOnMalformedHeader(t *testing.T) {
	t.Parallel()

	// A malformed part header aborts ReadForm a few bytes in, with the rest of
	// the declared body still on the wire. The remainder must be left to the
	// server's drain rather than read in full just to reject it; it is well
	// past maxUnreadStreamBodySize, so the connection closes instead of
	// serving the pipelined request.
	malformed := "--x\r\nMalformed-Header\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := malformed + strings.Repeat("z", maxUnreadStreamBodySize+1024) + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var (
		err      error
		bodyRead int
		paths    []string
	)
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) != "/first" {
				return
			}
			_, err = ctx.MultipartForm()
			if rs, ok := ctx.Request.bodyStream.(*requestStream); ok {
				bodyRead = rs.totalBytesRead
			}
		},
	}

	_ = s.ServeConn(rw)

	if err == nil {
		t.Error("expecting an error from MultipartForm")
	}
	// ReadForm buffers whatever its reader has fetched when the bad header
	// trips it, but nowhere near the whole upload.
	if bodyRead >= maxUnreadStreamBodySize {
		t.Errorf("read %d body bytes to reject the request; want well under %d", bodyRead, maxUnreadStreamBodySize)
	}
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
	if resp := rw.w.String(); !strings.Contains(resp, "Connection: close") {
		t.Errorf("response = %q; want Connection: close", resp)
	}
}

func TestServerDoesNotParseStreamedMultipartMissingBoundaryAsRequest(t *testing.T) {
	t.Parallel()

	// multipart/form-data with no boundary returns ErrNoMultipartForm before a
	// single body byte is read, so the whole declared body is the smuggled
	// request.
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				if _, err := ctx.MultipartForm(); err == nil {
					t.Error("expecting error for a multipart body without a boundary")
				}
			}
		},
	}

	_ = s.ServeConn(rw)

	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerDoesNotParseStreamedMultipartBadContentEncodingAsRequest(t *testing.T) {
	t.Parallel()

	// An unsupported Content-Encoding returns before any body byte is read.
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Encoding: br\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				if _, err := ctx.MultipartForm(); err == nil {
					t.Error("expecting error for an unsupported content-encoding")
				}
			}
		},
	}

	_ = s.ServeConn(rw)

	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerDoesNotParseStreamedMultipartBadGzipAsRequest(t *testing.T) {
	t.Parallel()

	// gzip.NewReader reads the 10-byte header before it rejects the bad magic,
	// so the smuggled request starts right after those 10 bytes.
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := "0123456789" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Content-Encoding: gzip\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		len(body), body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				if _, err := ctx.MultipartForm(); err == nil {
					t.Error("expecting error for a malformed gzip body")
				}
			}
		},
	}

	_ = s.ServeConn(rw)

	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerDoesNotParseStreamedMultipartMalformedChunkAsRequest(t *testing.T) {
	t.Parallel()

	// The epilogue drain gives up on a malformed chunk size partway through the
	// declared body, leaving the connection mid-body. The leftover bytes must
	// not be read back as the next request, so the connection has to close.
	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	// One valid chunk carrying the whole form, then a chunk whose size line is
	// invalid, followed by the smuggled request.
	body := fmt.Sprintf("%x\r\n%s\r\n", len(form), form) + "\x00" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\n"+
			"Host: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n%s",
		body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1, // Force RequestBodyStream.
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				_ = ctx.FormValue("x")
			}
		},
	}

	_ = s.ServeConn(rw)

	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerClosesAfterStreamedResponseReadsBrokenChunk(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		ignoreErr bool
	}{
		{"echo", false},
		{"handler hides read error", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rw readWriter
			rw.r.WriteString("POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" +
				"1\r\na!0\r\n\r\nGET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n")
			var paths []string
			s := Server{
				StreamRequestBody: true,
				Handler: func(ctx *RequestCtx) {
					paths = append(paths, string(ctx.Path()))
					if string(ctx.Path()) == "/echo" {
						stream := ctx.RequestBodyStream()
						if tc.ignoreErr {
							r := stream
							stream = bodyReadFunc(func(p []byte) (int, error) {
								n, err := r.Read(p)
								if err != nil && err != io.EOF {
									// Finish consuming the stream before reporting a clean EOF.
									_, _ = io.Copy(io.Discard, r)
									err = io.EOF
								}
								return n, err
							})
						}
						ctx.SetBodyStream(stream, -1)
					}
				},
			}
			err := s.ServeConn(&rw)
			if len(paths) != 1 || paths[0] != "/echo" {
				t.Fatalf("handler paths = %q; want only [/echo]", paths)
			}
			if tc.ignoreErr {
				if err != nil {
					t.Fatal(err)
				}
				var resp Response
				if err := resp.Read(bufio.NewReader(&rw.w)); err != nil {
					t.Fatal(err)
				}
				if body := string(resp.Body()); body != "a" {
					t.Fatalf("response body = %q, want a", body)
				}
			} else if _, ok := errors.AsType[ErrBrokenChunk](err); !ok {
				t.Fatalf("ServeConn error = %v; want ErrBrokenChunk", err)
			}
		})
	}
}

func TestServerClosesAfterAnyStreamedMultipartDrainError(t *testing.T) {
	t.Parallel()

	// The inline drain fails on the invalid chunk-size byte, but the terminating
	// chunk right after it lets the deferred drain resume and return cleanly.
	// The first framing failure has to stay sticky, otherwise the connection is
	// reused and the bytes after the terminator run as the next request.
	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := fmt.Sprintf("%x\r\n%s\r\n", len(form), form) +
		"\x00" + "0\r\n\r\n" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\nHost: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n%s",
		body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1,
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			if string(ctx.Path()) == "/first" {
				_ = ctx.FormValue("x")
			}
		},
	}

	_ = s.ServeConn(rw)
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerPreservesMultipartDrainErrorAcrossTimeoutResponse(t *testing.T) {
	t.Parallel()

	// TimeoutErrorWithCode swaps out ctx after the handler, so the drain error
	// has to be read off the original request before the swap; otherwise the
	// close decision sees a fresh context and reuses the connection.
	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := fmt.Sprintf("%x\r\n%s\r\n", len(form), form) + "\x00" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\nHost: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n%s",
		body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1,
		Handler: func(ctx *RequestCtx) {
			path := string(ctx.Path())
			paths = append(paths, path)
			if path == "/first" {
				_ = ctx.FormValue("x")
				ctx.TimeoutErrorWithCode("timeout", StatusRequestTimeout)
			}
		},
	}

	_ = s.ServeConn(rw)
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerPreservesMultipartDrainErrorAcrossRequestReset(t *testing.T) {
	t.Parallel()

	// Request.Reset in the handler clears the request and releases its body
	// stream, so the drain failure has to be held by the connection; otherwise
	// the close decision sees a clean request and reuses the connection.
	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := fmt.Sprintf("%x\r\n%s\r\n", len(form), form) +
		"\x00" + "0\r\n\r\n" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\nHost: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n%s",
		body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1,
		Handler: func(ctx *RequestCtx) {
			path := string(ctx.Path())
			paths = append(paths, path)
			if path == "/first" {
				_, _ = ctx.MultipartForm()
				ctx.Request.Reset()
			}
		},
	}

	_ = s.ServeConn(rw)
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerClosesAfterStreamedMultipartParseReadError(t *testing.T) {
	t.Parallel()

	// The invalid chunk-size byte is hit while ReadForm is still parsing, not
	// during a drain. Both drains then resume at the terminating chunk and
	// return cleanly, so the failed read itself has to make the connection
	// non-reusable.
	part := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := fmt.Sprintf("%x\r\n%s\r\n", len(part), part) +
		"\x00" + "0\r\n\r\n" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\nHost: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n%s",
		body,
	)

	var paths []string
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1,
		Handler: func(ctx *RequestCtx) {
			path := string(ctx.Path())
			paths = append(paths, path)
			if path == "/first" {
				if _, err := ctx.MultipartForm(); err == nil {
					t.Error("expecting error for a multipart body cut short by a malformed chunk")
				}
			}
		},
	}

	_ = s.ServeConn(rw)
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerPreservesMultipartDrainErrorAcrossTimeoutHandler(t *testing.T) {
	t.Parallel()

	// TimeoutHandler returns while h keeps running on its own goroutine, so
	// h's failed read of the body stream isn't synchronized with the server.
	// The server must not look at the stream once the request has timed out,
	// and the connection has to close without it.
	form := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := fmt.Sprintf("%x\r\n%s\r\n", len(form), form) +
		"\x00" + "0\r\n\r\n" + smuggled

	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /first HTTP/1.1\r\nHost: x\r\n"+
			"Content-Type: multipart/form-data; boundary=x\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n%s",
		body,
	)

	var (
		mu    sync.Mutex
		paths []string
	)
	readDone := make(chan struct{})
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	h := func(ctx *RequestCtx) {
		path := string(ctx.Path())
		mu.Lock()
		paths = append(paths, path)
		mu.Unlock()
		if path == "/first" {
			_, _ = ctx.MultipartForm()
			close(readDone)
			// Wait past the timeout.
			<-release
			close(handlerDone)
		}
	}
	s := Server{
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           1,
		Handler:                      TimeoutHandler(h, testTimeout(20*time.Millisecond), "timeout"),
	}

	_ = s.ServeConn(rw)

	select {
	case <-readDone:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
	close(release)
	select {
	case <-handlerDone:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	var resp Response
	if err := resp.Read(bufio.NewReader(&rw.w)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusRequestTimeout {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusRequestTimeout)
	}
	if !resp.ConnectionClose() {
		t.Fatal("expecting 'Connection: close' response header")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
}

func TestServerStreamedMultipartFormLeavesNonMultipartBodyUnread(t *testing.T) {
	t.Parallel()

	// MultipartForm only drains a multipart/form-data body. A streamed body of
	// any other type has to stay on the stream after ErrNoMultipartForm, so
	// the handler can still read it.
	body := `{"a":1}`

	for name, parse := range map[string]func(ctx *RequestCtx){
		"MultipartForm": func(ctx *RequestCtx) {
			if _, err := ctx.MultipartForm(); !errors.Is(err, ErrNoMultipartForm) {
				t.Errorf("MultipartForm error = %v; want %v", err, ErrNoMultipartForm)
			}
		},
		"FormValue": func(ctx *RequestCtx) {
			if v := ctx.FormValue("missing"); v != nil {
				t.Errorf("FormValue = %q; want nil", v)
			}
		},
	} {
		rw := &oneByteReadWriter{}
		fmt.Fprintf(&rw.r,
			"POST / HTTP/1.1\r\n"+
				"Host: x\r\n"+
				"Content-Type: application/json\r\n"+
				"Content-Length: %d\r\n\r\n%s",
			len(body), body,
		)

		var postBody string
		s := Server{
			StreamRequestBody:  true,
			MaxRequestBodySize: 1, // Force RequestBodyStream.
			Logger:             &testLogger{},
			Handler: func(ctx *RequestCtx) {
				parse(ctx)
				postBody = string(ctx.PostBody())
			},
		}

		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		if postBody != body {
			t.Errorf("%s: PostBody() = %q; want %q", name, postBody, body)
		}
	}
}

func TestServerStreamedMultipartFormLeavesSimilarMediaTypeBodyUnread(t *testing.T) {
	t.Parallel()

	// multipart/form-data-alt is a media type of its own, not
	// multipart/form-data with a parameter, so its body stays on the stream the
	// same way a JSON one does.
	body := "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--x--\r\n"

	for _, contentType := range []string{"multipart/form-data-alt", "multipart/form-data-alt; boundary=x"} {
		rw := &oneByteReadWriter{}
		fmt.Fprintf(&rw.r,
			"POST / HTTP/1.1\r\n"+
				"Host: x\r\n"+
				"Content-Type: %s\r\n"+
				"Content-Length: %d\r\n\r\n%s",
			contentType, len(body), body,
		)

		var postBody string
		s := Server{
			StreamRequestBody:  true,
			MaxRequestBodySize: 1, // Force RequestBodyStream.
			Logger:             &testLogger{},
			Handler: func(ctx *RequestCtx) {
				if _, err := ctx.MultipartForm(); !errors.Is(err, ErrNoMultipartForm) {
					t.Errorf("%s: MultipartForm error = %v; want %v", contentType, err, ErrNoMultipartForm)
				}
				postBody = string(ctx.PostBody())
			},
		}

		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("%s: unexpected error: %v", contentType, err)
		}
		if postBody != body {
			t.Errorf("%s: PostBody() = %q; want %q", contentType, postBody, body)
		}
	}
}

func TestServerGetWithContent(t *testing.T) {
	t.Parallel()

	h := func(ctx *RequestCtx) {
		ctx.Success("foo/bar", []byte("success"))
	}
	s := &Server{
		Handler: h,
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: mm.com\r\nContent-Length: 5\r\n\r\nabcde")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	resp := rw.w.String()
	if !strings.HasSuffix(resp, "success") {
		t.Fatalf("unexpected response %q.", resp)
	}
}

func TestServerDisableHeaderNamesNormalizing(t *testing.T) {
	t.Parallel()

	headerName := "CASE-senSITive-HEAder-NAME"
	headerNameLower := strings.ToLower(headerName)
	headerValue := "foobar baz"
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			hv := ctx.Request.Header.Peek(headerName)
			if string(hv) != headerValue {
				t.Errorf("unexpected header value for %q: %q. Expecting %q", headerName, hv, headerValue)
			}
			hv = ctx.Request.Header.Peek(headerNameLower)
			if len(hv) > 0 {
				t.Errorf("unexpected header value for %q: %q. Expecting empty value", headerNameLower, hv)
			}
			ctx.Response.Header.Set(headerName, headerValue)
			ctx.WriteString("ok") //nolint:errcheck
			ctx.SetContentType("aaa")
		},
		DisableHeaderNamesNormalizing: true,
	}

	rw := &readWriter{}
	fmt.Fprintf(&rw.r, "GET / HTTP/1.1\r\n%s: %s\r\nHost: google.com\r\n\r\n", headerName, headerValue)

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	resp.Header.DisableNormalizing()
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	hv := resp.Header.Peek(headerName)
	if string(hv) != headerValue {
		t.Fatalf("unexpected header value for %q: %q. Expecting %q", headerName, hv, headerValue)
	}
	hv = resp.Header.Peek(headerNameLower)
	if len(hv) > 0 {
		t.Fatalf("unexpected header value for %q: %q. Expecting empty value", headerNameLower, hv)
	}
}

func TestServerHeaderNamesNormalizingDisabled(t *testing.T) {
	t.Parallel()

	for _, disable := range []bool{false, true} {
		var req, resp bool
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				req = ctx.Request.Header.NormalizingDisabled()
				resp = ctx.Response.Header.NormalizingDisabled()
			},
			DisableHeaderNamesNormalizing: disable,
		}

		rw := &readWriter{}
		rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")
		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("disable=%v: unexpected error from ServeConn: %v", disable, err)
		}
		if req != disable || resp != disable {
			t.Fatalf("disable=%v: NormalizingDisabled is %v for the request and %v for the response headers", disable, req, resp)
		}
	}
}

func TestServerReduceMemoryUsageSerial(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler:           func(ctx *RequestCtx) {},
		ReduceMemoryUsage: true,
	}

	ch := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(ch)
	}()

	testServerRequests(t, ln)

	if err := ln.Close(); err != nil {
		t.Fatalf("error when closing listener: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when waiting for the server to stop")
	}
}

func TestServerReduceMemoryUsageConcurrent(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler:           func(ctx *RequestCtx) {},
		ReduceMemoryUsage: true,
	}

	ch := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(ch)
	}()

	gCh := make(chan struct{})
	for range 10 {
		go func() {
			testServerRequests(t, ln)
			gCh <- struct{}{}
		}()
	}
	for i := range 10 {
		select {
		case <-gCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout on goroutine %d", i)
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("error when closing listener: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when waiting for the server to stop")
	}
}

func testServerRequests(t *testing.T, ln *fasthttputil.InmemoryListener) {
	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	br := bufio.NewReader(conn)
	var resp Response
	for i := range 10 {
		if _, err = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: aaa\r\n\r\n"); err != nil {
			t.Fatalf("unexpected error on iteration %d: %v", i, err)
		}

		respCh := make(chan struct{})
		go func() {
			if err = resp.Read(br); err != nil {
				t.Errorf("unexpected error when reading response on iteration %d: %v", i, err)
			}
			close(respCh)
		}()
		select {
		case <-respCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout on iteration %d", i)
		}
	}

	if err = conn.Close(); err != nil {
		t.Fatalf("error when closing the connection: %v", err)
	}
}

func TestServerHTTP10ConnectionKeepAlive(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	ch := make(chan struct{})
	go func() {
		err := Serve(ln, func(ctx *RequestCtx) {
			if string(ctx.Path()) == "/close" {
				ctx.SetConnectionClose()
			}
		})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(ch)
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, err = fmt.Fprintf(conn, "%s", "GET / HTTP/1.0\r\nHost: aaa\r\nConnection: keep-alive\r\n\r\n")
	if err != nil {
		t.Fatalf("error when writing request: %v", err)
	}
	_, err = fmt.Fprintf(conn, "%s", "GET /close HTTP/1.0\r\nHost: aaa\r\nConnection: keep-alive\r\n\r\n")
	if err != nil {
		t.Fatalf("error when writing request: %v", err)
	}

	br := bufio.NewReader(conn)
	var resp Response
	if err = resp.Read(br); err != nil {
		t.Fatalf("error when reading response: %v", err)
	}
	if resp.ConnectionClose() {
		t.Fatal("response mustn't have 'Connection: close' header")
	}
	if err = resp.Read(br); err != nil {
		t.Fatalf("error when reading response: %v", err)
	}
	if !resp.ConnectionClose() {
		t.Fatal("response must have 'Connection: close' header")
	}

	tailCh := make(chan struct{})
	go func() {
		tail, err := io.ReadAll(br)
		if err != nil {
			t.Errorf("error when reading tail: %v", err)
		}
		if len(tail) > 0 {
			t.Errorf("unexpected non-zero tail %q", tail)
		}
		close(tailCh)
	}()

	select {
	case <-tailCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when reading tail")
	}

	if err = conn.Close(); err != nil {
		t.Fatalf("error when closing the connection: %v", err)
	}

	if err = ln.Close(); err != nil {
		t.Fatalf("error when closing listener: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when waiting for the server to stop")
	}
}

func TestServerHTTP10ConnectionClose(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	ch := make(chan struct{})
	go func() {
		err := Serve(ln, func(ctx *RequestCtx) {
			// The server must close the connection regardless
			// of request and response state set inside request
			// handler, since the HTTP/1.0 request
			// had no 'Connection: keep-alive' header.
			ctx.Request.Header.ResetConnectionClose()
			ctx.Request.Header.Set(HeaderConnection, "keep-alive")
			ctx.Response.Header.ResetConnectionClose()
			ctx.Response.Header.Set(HeaderConnection, "keep-alive")
		})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(ch)
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, err = fmt.Fprintf(conn, "%s", "GET / HTTP/1.0\r\nHost: aaa\r\n\r\n")
	if err != nil {
		t.Fatalf("error when writing request: %v", err)
	}

	br := bufio.NewReader(conn)
	var resp Response
	if err = resp.Read(br); err != nil {
		t.Fatalf("error when reading response: %v", err)
	}

	if !resp.ConnectionClose() {
		t.Fatal("HTTP1.0 response must have 'Connection: close' header")
	}

	tailCh := make(chan struct{})
	go func() {
		tail, err := io.ReadAll(br)
		if err != nil {
			t.Errorf("error when reading tail: %v", err)
		}
		if len(tail) > 0 {
			t.Errorf("unexpected non-zero tail %q", tail)
		}
		close(tailCh)
	}()

	select {
	case <-tailCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when reading tail")
	}

	if err = conn.Close(); err != nil {
		t.Fatalf("error when closing the connection: %v", err)
	}

	if err = ln.Close(); err != nil {
		t.Fatalf("error when closing listener: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when waiting for the server to stop")
	}
}

func TestRequestCtxFormValue(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.SetRequestURI("/foo/bar?baz=123&aaa=bbb")
	req.SetBodyString("qqq=port&mmm=sddd")
	req.Header.SetContentType("application/x-www-form-urlencoded")

	ctx.Init(&req, nil, nil)

	v := ctx.FormValue("baz")
	if string(v) != "123" {
		t.Fatalf("unexpected value %q. Expecting %q", v, "123")
	}
	v = ctx.FormValue("mmm")
	if string(v) != "sddd" {
		t.Fatalf("unexpected value %q. Expecting %q", v, "sddd")
	}
	v = ctx.FormValue("aaaasdfsdf")
	if len(v) > 0 {
		t.Fatalf("unexpected value for unknown key %q", v)
	}
}

func TestSetStandardFormValueFunc(t *testing.T) {
	t.Parallel()
	var ctx RequestCtx
	var req Request
	req.SetRequestURI("/foo/bar?aaa=bbb")
	req.SetBodyString("aaa=port")
	req.Header.SetContentType("application/x-www-form-urlencoded")
	req.Header.SetMethod(MethodPost)
	ctx.Init(&req, nil, nil)
	ctx.formValueFunc = NetHttpFormValueFunc
	v := ctx.FormValue("aaa")
	if string(v) != "port" {
		t.Fatalf("unexpected value %q. Expecting %q", v, "port")
	}
}

func TestNetHttpFormValueFuncPrecedence(t *testing.T) {
	t.Parallel()

	const (
		key           = "field"
		urlEncoded    = "application/x-www-form-urlencoded"
		multipartType = "multipart/form-data; boundary=form"
		multipartBody = "--form\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nmultipart\r\n--form--\r\n"
	)

	for _, tc := range []struct {
		name        string
		method      string
		target      string
		contentType string
		body        string
		want        string
		wantNetHTTP string
	}{
		{"query only", MethodGet, "/?field=query", "", "", "query", "query"},
		{"URL-encoded body only", MethodPost, "/", urlEncoded, "field=body", "body", "body"},
		{"URL-encoded body before query", MethodPost, "/?field=query", urlEncoded, "field=body", "body", "body"},
		{"PUT body before query", MethodPut, "/?field=query", urlEncoded, "field=body", "body", "body"},
		{"PATCH body before query", MethodPatch, "/?field=query", urlEncoded, "field=body", "body", "body"},
		{"DELETE ignores URL-encoded body", MethodDelete, "/?field=query", urlEncoded, "field=", "query", "query"},
		{"GET ignores URL-encoded body", MethodGet, "/?field=query", urlEncoded, "field=", "query", "query"},
		{"POST ignores media type suffix", MethodPost, "/?field=query", urlEncoded + "-v2", "field=", "query", "query"},
		{"URL-encoded body with charset", MethodPost, "/?field=query", urlEncoded + "; charset=UTF-8", "field=body", "body", "body"},
		{"URL-encoded body with mixed case media type", MethodPost, "/?field=query", "Application/X-Www-Form-Urlencoded", "field=body", "body", "body"},
		{"query before multipart", MethodPost, "/?field=query", multipartType, multipartBody, "query", "query"},
		{"semicolon query before multipart", MethodPost, "/?field=one;two", multipartType, multipartBody, "one;two", "multipart"},
		{"multipart only", MethodPost, "/", multipartType, multipartBody, "multipart", "multipart"},
		{"empty query before multipart", MethodPost, "/?field=", multipartType, multipartBody, "", ""},
		{"empty URL-encoded body value before query", MethodPost, "/?field=query", urlEncoded, "field=", "", ""},
		{"absent key", MethodPost, "/?other=query", urlEncoded, "other=body", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: example.com\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
				tc.method, tc.target, tc.contentType, len(tc.body), tc.body)

			httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
			if err != nil {
				t.Fatalf("net/http could not read the request: %v", err)
			}
			want := httpReq.FormValue(key)
			if want != tc.wantNetHTTP {
				t.Fatalf("net/http FormValue(%q) = %q; want %q", key, want, tc.wantNetHTTP)
			}

			var ctx RequestCtx
			defer ctx.Request.Reset()
			if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
				t.Fatalf("fasthttp could not read the request: %v", err)
			}
			ctx.formValueFunc = NetHttpFormValueFunc
			if got := string(ctx.FormValue(key)); got != tc.want {
				t.Fatalf("fasthttp FormValue(%q) = %q; want %q (net/http returned %q)", key, got, tc.want, want)
			}
		})
	}
}

func TestNetHttpFormValueFuncNilValue(t *testing.T) {
	t.Parallel()

	for _, source := range []string{"body", "query"} {
		t.Run(source, func(t *testing.T) {
			var ctx RequestCtx
			defer ctx.Request.Reset()
			ctx.Request.Header.SetMethod(MethodPost)
			ctx.Request.Header.SetContentType("application/x-www-form-urlencoded")
			ctx.Request.SetRequestURI("/?field=query")
			ctx.Request.SetBodyString("other=body")
			if source == "body" {
				ctx.PostArgs().args = []argsKV{{key: []byte("field")}}
			} else {
				ctx.QueryArgs().args = []argsKV{{key: []byte("field")}}
				ctx.Request.multipartForm = &multipart.Form{Value: map[string][]string{"field": {"multipart"}}}
			}
			ctx.formValueFunc = NetHttpFormValueFunc
			if got := ctx.FormValue("field"); got != nil {
				t.Fatalf("FormValue(field) = %q; want present nil %s value", got, source)
			}
		})
	}
}

func TestRequestCtxUserValue(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx

	for i := range 5 {
		k := fmt.Sprintf("key-%d", i)
		ctx.SetUserValue(k, i)
	}
	for i := 5; i < 10; i++ {
		k := fmt.Sprintf("key-%d", i)
		ctx.SetUserValueBytes([]byte(k), i)
	}

	for i := range 10 {
		k := fmt.Sprintf("key-%d", i)
		v := ctx.UserValue(k)
		n, ok := v.(int)
		if !ok || n != i {
			t.Fatalf("unexpected value obtained for key %q: %v. Expecting %d", k, v, i)
		}
	}
	vlen := 0
	ctx.VisitUserValues(func(key []byte, value any) {
		vlen++
		v := ctx.UserValue(key)
		if v != value {
			t.Fatalf("unexpected value obtained from VisitUserValues for key: %q, expecting: %#v but got: %#v", key, v, value)
		}
	})
	if len(ctx.Request.userValues.entries) != vlen {
		t.Fatalf("the length of user values returned from VisitUserValues is not equal to the length of the userValues, expecting: %d but got: %d", len(ctx.Request.userValues.entries), vlen)
	}

	ctx.ResetUserValues()
	for i := range 10 {
		k := fmt.Sprintf("key-%d", i)
		v := ctx.UserValue(k)
		if v != nil {
			t.Fatalf("unexpected value obtained for key %q: %v. Expecting nil", k, v)
		}
	}
}

func TestServerHeadRequest(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			fmt.Fprintf(ctx, "Request method is %q", ctx.Method())
			ctx.SetContentType("aaa/bbb")
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("HEAD /foobar HTTP/1.1\r\nHost: aaa.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	resp.SkipBody = true
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when parsing response: %v", err)
	}
	if resp.Header.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.Header.StatusCode(), StatusOK)
	}
	if len(resp.Body()) > 0 {
		t.Fatalf("Unexpected non-zero body %q", resp.Body())
	}
	if resp.Header.ContentLength() != 24 {
		t.Fatalf("unexpected content-length %d. Expecting %d", resp.Header.ContentLength(), 24)
	}
	if string(resp.Header.ContentType()) != "aaa/bbb" {
		t.Fatalf("unexpected content-type %q. Expecting %q", resp.Header.ContentType(), "aaa/bbb")
	}

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) > 0 {
		t.Fatalf("unexpected remaining data %q", data)
	}
}

func TestServerHeadRequestTimeout(t *testing.T) {
	t.Parallel()

	s := &Server{Handler: func(ctx *RequestCtx) {
		if ctx.IsHead() {
			ctx.TimeoutErrorWithCode("timeout", StatusRequestTimeout)
			return
		}
		ctx.SetBodyString("ok")
	}}
	rw := &readWriter{}
	rw.r.WriteString("HEAD / HTTP/1.1\r\nHost: example.com\r\n\r\nGET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(&rw.w)
	var header ResponseHeader
	if err := header.Read(br); err != nil {
		t.Fatal(err)
	}
	if header.StatusCode() != StatusRequestTimeout || header.ContentLength() != len("timeout") {
		t.Fatalf("unexpected HEAD response: %s", &header)
	}
	statusLine, err := br.ReadString('\n')
	if err != nil || statusLine != "HTTP/1.1 200 OK\r\n" {
		t.Fatalf("unexpected start of GET response: %q, %v", statusLine, err)
	}
}

func TestServerAbsoluteTargetHost(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ target, host, parsed string }{
		{"http://public.example:80/path@user?q=user@example.org", "public.example:80", "public.example:80"},
		{"http://[fe80::1%25eth0]/path", "[fe80::1%25eth0]", "[fe80::1%eth0]"},
		{"//public.example/path?q=a://b", "internal.example", "internal.example"},
		{"http://user@/path", "", ""},
	} {
		s := &Server{
			HeaderReceived: func(h *RequestHeader) RequestConfig {
				if got := string(h.Host()); got != tt.host {
					t.Errorf("%s: HeaderReceived Host = %q, want %q", tt.target, got, tt.host)
				}
				return RequestConfig{}
			},
			Handler: func(ctx *RequestCtx) {
				_ = ctx.Request.RequestURI()
				ctx.Request.SetRequestURI("/rewritten")
				if got := string(ctx.Host()); got != tt.parsed {
					t.Errorf("%s: rewritten Host = %q, want %q", tt.target, got, tt.parsed)
				}
			},
		}
		rw := &readWriter{}
		rw.r.WriteString("GET " + tt.target + " HTTP/1.1\r\nHost: internal.example\r\n\r\n")
		err := s.ServeConn(rw)
		if tt.host == "" {
			if !errors.Is(err, ErrorInvalidURI) {
				t.Errorf("%s: expected invalid URI, got %v", tt.target, err)
			}
			verifyResponse(t, bufio.NewReader(&rw.w), StatusBadRequest, string(defaultContentType), "Error when parsing request")
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestServerRejectsRequestUserinfo(t *testing.T) {
	t.Parallel()

	for _, wire := range []string{
		"GET / HTTP/1.1\r\nHost: admin:secret@example.org",
		"GET http://example.org/ HTTP/1.1\r\nHost: @other.org",
		"GET http://admin:secret@example.org/ HTTP/1.1\r\nHost: example.org",
		"GET //@example.org/ HTTP/1.0",
		"CONNECT admin:secret@example.org:443 HTTP/1.1\r\nHost: example.org",
	} {
		s := &Server{
			HeaderReceived: func(*RequestHeader) RequestConfig {
				t.Errorf("HeaderReceived called for %q", wire)
				return RequestConfig{}
			},
			Handler: func(*RequestCtx) {
				t.Errorf("handler called for %q", wire)
			},
		}
		rw := &readWriter{}
		rw.r.WriteString(wire + "\r\n\r\n")
		if err := s.ServeConn(rw); !errors.Is(err, ErrorInvalidURI) {
			t.Errorf("ServeConn(%q) = %v, want ErrorInvalidURI", wire, err)
		}
		verifyResponse(t, bufio.NewReader(&rw.w), StatusBadRequest, string(defaultContentType), "Error when parsing request")
	}
}

func TestServerRejectsBackslashInAbsoluteURI(t *testing.T) {
	t.Parallel()

	var handlerCalled atomic.Bool
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			handlerCalled.Store(true)
			ctx.Success("text/plain", []byte("ok"))
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET http://vulndetector.com\\\\admin\\\\api HTTP/1.1\r\nHost: example.com\r\n\r\n")

	_ = s.ServeConn(rw)

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusBadRequest, string(defaultContentType), "Error when parsing request")

	if handlerCalled.Load() {
		t.Fatal("handler should not run for invalid absolute URI")
	}

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) > 0 {
		t.Fatalf("unexpected remaining data %q", data)
	}
}

func TestServerExpect100Continue(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if !ctx.IsPost() {
				t.Errorf("unexpected method %q. Expecting POST", ctx.Method())
			}
			if string(ctx.Path()) != "/foo" {
				t.Errorf("unexpected path %q. Expecting %q", ctx.Path(), "/foo")
			}
			ct := ctx.Request.Header.ContentType()
			if string(ct) != "a/b" {
				t.Errorf("unexpected content-type: %q. Expecting %q", ct, "a/b")
			}
			if string(ctx.PostBody()) != "12345" {
				t.Errorf("unexpected body: %q. Expecting %q", ctx.PostBody(), "12345")
			}
			ctx.WriteString("foobar") //nolint:errcheck
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusOK, string(defaultContentType), "foobar")

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) > 0 {
		t.Fatalf("unexpected remaining data %q", data)
	}
}

func TestServerExpect100ContinueBodyTooLarge(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			t.Errorf("unexpected handler call")
		},
		MaxRequestBodySize: 4,
	}

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n")

	if err := s.ServeConn(rw); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("unexpected error from serveConn: %v. Expecting %v", err, ErrBodyTooLarge)
	}

	// Response.Read skips 1xx responses, so check the first header directly.
	var h ResponseHeader
	if err := h.Read(bufio.NewReader(&rw.w)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.StatusCode() == StatusContinue {
		t.Fatalf("unexpected 100 Continue for a body over MaxRequestBodySize")
	}
	if !h.ConnectionClose() {
		t.Fatalf("expecting Connection: close")
	}
}

func TestServerExpect100ContinueHTTP10(t *testing.T) {
	t.Parallel()

	s := &Server{
		ContinueHandler: func(*RequestHeader) bool {
			t.Error("ContinueHandler must not be called for an HTTP/1.0 request")
			return false
		},
		Handler: func(ctx *RequestCtx) {
			if string(ctx.PostBody()) != "12345" {
				t.Errorf("unexpected body: %q. Expecting %q", ctx.PostBody(), "12345")
			}
			ctx.WriteString("foobar") //nolint:errcheck
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.0\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	// An HTTP/1.0 client doesn't understand 1xx responses, so the expectation
	// must be ignored and only the final response sent.
	if bytes.HasPrefix(rw.w.Bytes(), []byte("HTTP/1.1 100 ")) {
		t.Fatalf("unexpected 100 Continue response to an HTTP/1.0 request: %q", rw.w.Bytes())
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusOK, string(defaultContentType), "foobar")
}

func TestServerExpect103EarlyHints(t *testing.T) {
	t.Parallel()

	s := &Server{
		NoDefaultContentType:  true,
		NoDefaultDate:         true,
		NoDefaultServerHeader: true,
		Handler: func(ctx *RequestCtx) {
			if ctx.ConnRequestNum() == 1 {
				return
			}
			ctx.Response.Header.Add("Link", "<https://cdn.com>; rel=preload; as=script")
			ctx.EarlyHints() //nolint:errcheck
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	scanner := bufio.NewScanner(&rw.w)
	expected := []string{
		"HTTP/1.1 200 OK",
		"Content-Length: 0",
		"",
		"HTTP/1.1 103 Early Hints",
		"Link: <https://cdn.com>; rel=preload; as=script",
		"",
		"HTTP/1.1 200 OK",
		"Content-Length: 0",
		"Link: <https://cdn.com>; rel=preload; as=script",
	}

	i := 0
	for scanner.Scan() {
		if i >= len(expected) {
			break
		}
		line := scanner.Text()
		if line != expected[i] {
			t.Fatalf("unexpected data: %s. Expecting %s", line, expected[i])
		}
		i++
	}
}

// The hints of a 103 are the Link fields the response writes in its header,
// those that have a value.
//
// A Link that is announced as a trailer is written after the body, with the
// trailers, whenever it was set: it isn't sent ahead of the response. A Link
// of the header section is a hint whatever the trailers are: when a trailer
// of its name is announced as well, which a response read from the wire can
// have, and when its name is spelled in another case, which names that
// aren't normalized can be.
func TestServerEarlyHintsLinks(t *testing.T) {
	t.Parallel()

	const early, late = "</early.css>; rel=preload", "</late.css>; rel=preload"
	const earlyHints = "HTTP/1.1 103 Early Hints\r\nLink: " + early + "\r\n\r\n"
	trailer := func(withEarly bool) func(t *testing.T, ctx *RequestCtx) {
		return func(t *testing.T, ctx *RequestCtx) {
			h := &ctx.Response.Header
			if withEarly {
				h.Add("Link", early)
			}
			if err := h.AddTrailer("Link"); err != nil {
				t.Errorf("unexpected error from AddTrailer: %v", err)
			}
			h.Add("Link", late)
		}
	}
	read := func(trailers string) func(t *testing.T, ctx *RequestCtx) {
		return func(t *testing.T, ctx *RequestCtx) {
			wire := "HTTP/1.1 200 OK\r\nLink: " + early + "\r\nTransfer-Encoding: chunked\r\nTrailer: Link\r\n\r\n" +
				"4\r\nbody\r\n0\r\n" + trailers + "\r\n"
			if err := ctx.Response.Read(bufio.NewReader(strings.NewReader(wire))); err != nil {
				t.Errorf("unexpected error from Response.Read: %v", err)
			}
		}
	}
	unnormalized := func(link string, withTrailer bool) func(t *testing.T, ctx *RequestCtx) {
		return func(t *testing.T, ctx *RequestCtx) {
			h := &ctx.Response.Header
			h.DisableNormalizing()
			h.Add("link", link)
			if withTrailer {
				if err := h.AddTrailer("Link"); err != nil {
					t.Errorf("unexpected error from AddTrailer: %v", err)
				}
				h.Add("Link", late)
			}
		}
	}
	for _, tt := range []struct {
		name     string
		response func(t *testing.T, ctx *RequestCtx)
		// hints is the 103 that is sent, if one is.
		hints string
		// headerLink is the Link field of the response's header, if it has
		// one.
		headerLink string
		end        string
	}{
		{name: "a trailer set after the announcement", response: trailer(false), end: "\r\n0\r\nLink: " + late + "\r\n\r\n"},
		{
			name: "a trailer added before and after the announcement", response: trailer(true),
			end: "\r\n0\r\nLink: " + early + "\r\nLink: " + late + "\r\n\r\n",
		},
		{
			name: "read with the trailer announced", response: read(""),
			hints: earlyHints, headerLink: "Link: " + early, end: "\r\n0\r\n\r\n",
		},
		{
			name: "read with the trailer sent", response: read("Link: " + late + "\r\n"),
			hints: earlyHints, headerLink: "Link: " + early, end: "\r\n0\r\nLink: " + late + "\r\n\r\n",
		},
		{
			name: "spelled in another case", response: unnormalized(early, false),
			hints: earlyHints, headerLink: "link: " + early, end: "body",
		},
		{
			name: "spelled in another case than its trailer", response: unnormalized(early, true),
			hints: earlyHints, headerLink: "link: " + early, end: "\r\n0\r\nLink: " + late + "\r\n\r\n",
		},
		{
			name:       "without a value",
			response:   func(_ *testing.T, ctx *RequestCtx) { ctx.Response.Header.Add("Link", "") },
			headerLink: "Link: ", end: "body",
		},
		{
			name: "without a value, spelled in another case", response: unnormalized("", false),
			headerLink: "link: ", end: "body",
		},
		{
			name: "with nothing but space for a value", response: unnormalized(" \t ", false),
			headerLink: "link:  \t ", end: "body",
		},
		{
			name: "one of two without a value", response: func(_ *testing.T, ctx *RequestCtx) {
				ctx.Response.Header.Add("Link", "")
				ctx.Response.Header.Add("Link", early)
			},
			hints: earlyHints, headerLink: "Link: \r\n" + "Link: " + early, end: "body",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{
				Handler: func(ctx *RequestCtx) {
					tt.response(t, ctx)
					if err := ctx.EarlyHints(); err != nil {
						t.Errorf("unexpected error from EarlyHints: %v", err)
					}
					if !ctx.Response.IsBodyStream() {
						ctx.WriteString("body") //nolint:errcheck
					}
				},
			}
			rw := &readWriter{}
			rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: example.com\r\n\r\n")
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("Unexpected error from serveConn: %v", err)
			}

			out := rw.w.String()
			response, ok := strings.CutPrefix(out, tt.hints)
			if !ok || strings.HasPrefix(response, "HTTP/1.1 103 ") {
				t.Fatalf("the response starts with another 103 than %q: %q", tt.hints, out)
			}
			// The response itself has the fields where they were.
			header, _, _ := strings.Cut(response, "\r\n\r\n")
			if !strings.HasPrefix(header, "HTTP/1.1 200 OK\r\n") {
				t.Fatalf("unexpected response header: %q", header)
			}
			var headerLinks []string
			for line := range strings.SplitSeq(header, "\r\n") {
				if len(line) >= 5 && strings.EqualFold(line[:5], "link:") {
					headerLinks = append(headerLinks, line)
				}
			}
			if headerLink := strings.Join(headerLinks, "\r\n"); headerLink != tt.headerLink {
				t.Fatalf("the response header has the Link field %q, want %q: %q", headerLink, tt.headerLink, header)
			}
			if !strings.HasSuffix(out, tt.end) {
				t.Fatalf("unexpected end of the response: %q", out)
			}
		})
	}
}

func TestServerEarlyHintsWriteErrorReleasesReader(t *testing.T) {
	t.Parallel()

	var handled *RequestCtx
	s := &Server{Handler: func(ctx *RequestCtx) {
		handled = ctx
		if ctx.br == nil {
			t.Fatal("expected a reader with the next request buffered")
		}
		ctx.Response.Header.Add(HeaderLink, "</a.css>; rel=preload")
		if err := ctx.EarlyHints(); err == nil {
			t.Fatal("expected EarlyHints to fail")
		}
	}}

	rw := &failingWriteConn{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: a\r\n\r\nGET /next HTTP/1.1\r\nHost: a\r\n\r\n")
	if err := s.ServeConn(rw); err == nil {
		t.Fatal("expected ServeConn to fail")
	}
	// This server serves just one connection, so the context cannot be reused.
	if handled == nil || handled.br != nil {
		t.Fatal("expected the released context to drop the reader")
	}
}

func TestServerEarlyHintsBlockedWrite(t *testing.T) {
	for _, name := range []string{"TimeoutHandler", "WriteTimeout"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := net.Pipe()
				defer client.Close()
				hints := make(chan error, 1)
				s := &Server{Handler: func(ctx *RequestCtx) {
					ctx.Response.Header.Add(HeaderLink, "</a.css>; rel=preload")
					hints <- ctx.EarlyHints()
					// The final response must not follow an incomplete 103,
					// even if the handler clears the deadline.
					_ = ctx.SetWriteDeadline(time.Time{})
				}}
				if name == "TimeoutHandler" {
					s.Handler = TimeoutHandler(s.Handler, time.Second, "timeout")
				} else {
					s.WriteTimeout = time.Second
				}
				done := make(chan error, 1)
				go func() { done <- s.ServeConn(server) }()
				if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(client, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Second)
				select {
				case err := <-done:
					if err == nil {
						t.Fatal("ServeConn succeeded after a partial 103")
					}
				default:
					t.Fatal("ServeConn blocked on the partial 103")
				}
				if err := <-hints; err == nil {
					t.Fatal("EarlyHints succeeded after a partial write")
				}
			})
		})
	}
}

// A handler that calls EarlyHints after its timeout must not write into the
// response to the next request on the connection.
func TestServerEarlyHintsAfterTimeout(t *testing.T) {
	t.Parallel()

	next, done := make(chan struct{}), make(chan error, 1)
	slow := func(ctx *RequestCtx) {
		<-next
		ctx.Response.Header.Add(HeaderLink, "</a.css>; rel=preload")
		done <- ctx.EarlyHints()
	}
	for name, h := range map[string]RequestHandler{
		"TimeoutHandler": TimeoutHandler(slow, time.Millisecond, "timeout"),
		"TimeoutError": func(ctx *RequestCtx) {
			go slow(ctx)
			ctx.TimeoutError("timeout")
		},
	} {
		s := &Server{Handler: func(ctx *RequestCtx) {
			if string(ctx.Path()) == "/slow" {
				h(ctx)
				return
			}
			// The slow handler goes on while this response is sent.
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				w.WriteString("one") //nolint:errcheck
				w.Flush()
				next <- struct{}{}
				if err := <-done; err != ErrTimeout {
					t.Errorf("%s: EarlyHints returned %v, want %v", name, err, ErrTimeout)
				}
				w.WriteString("two") //nolint:errcheck
			})
		}}
		ln := fasthttputil.NewInmemoryListener()
		go s.Serve(ln) //nolint:errcheck
		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(c)
		for _, want := range []string{"timeout", "onetwo"} {
			path := "/"
			if want == "timeout" {
				path = "/slow"
			}
			if _, err := c.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			var resp Response
			if err := resp.Read(br); err != nil {
				t.Fatalf("%s: %s: %v", name, path, err)
			}
			if got := string(resp.Body()); got != want {
				t.Fatalf("%s: %s: got body %q, want %q", name, path, got, want)
			}
		}
		_ = c.Close()
		_ = ln.Close()
	}
}

func TestServerEarlyHintsHTTP10(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Response.Header.Add("Link", "<https://cdn.com>; rel=preload; as=script")
			if err := ctx.EarlyHints(); err != nil {
				t.Errorf("unexpected error from EarlyHints: %v", err)
			}
			ctx.WriteString("foobar") //nolint:errcheck
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.0\r\nHost: example.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	// An HTTP/1.0 client doesn't understand 1xx responses, so only the final
	// response must be sent.
	if bytes.HasPrefix(rw.w.Bytes(), []byte("HTTP/1.1 103 ")) {
		t.Fatalf("unexpected 103 Early Hints response to an HTTP/1.0 request: %q", rw.w.Bytes())
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusOK, string(defaultContentType), "foobar")
}

func TestServerRejectsMissingHostHTTP11(t *testing.T) {
	t.Parallel()

	var handlerCalled atomic.Bool
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			handlerCalled.Store(true)
			ctx.Success("text/plain", []byte("ok"))
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.1\r\n\r\n")

	_ = s.ServeConn(rw)

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusBadRequest, string(defaultContentType), "Error when parsing request")

	if handlerCalled.Load() {
		t.Fatal("handler should not run for HTTP/1.1 request without Host")
	}
}

func TestServerRejectsInvalidContentLengthWithTransferEncoding(t *testing.T) {
	t.Parallel()

	var handlerCalled atomic.Bool
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			handlerCalled.Store(true)
			ctx.Success("text/plain", []byte("ok"))
		},
		Logger: &testLogger{},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST / HTTP/1.1\r\nHost: a\r\nContent-Length: nope\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")

	_ = s.ServeConn(rw)

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusBadRequest, string(defaultContentType), "Error when parsing request")

	if handlerCalled.Load() {
		t.Fatal("handler should not run for request with invalid Content-Length")
	}

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) > 0 {
		t.Fatalf("unexpected remaining data %q", data)
	}
}

func TestServerClosesConnOnContentLengthWithTransferEncoding(t *testing.T) {
	t.Parallel()

	for _, req := range []string{
		"POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 1\r\nTransfer-Encoding: chunked\r\n\r\n4\r\ntest\r\n0\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\nContent-Length: 1\r\n\r\n4\r\ntest\r\n0\r\n\r\n",
	} {
		var requests atomic.Int32
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				requests.Add(1)
				ctx.Success("text/plain", ctx.PostBody())
			},
		}

		rw := &readWriter{}
		rw.r.WriteString(req)
		rw.r.WriteString("GET /must/be/ignored HTTP/1.1\r\nHost: a\r\n\r\n")

		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("unexpected error from ServeConn: %v", err)
		}

		br := bufio.NewReader(&rw.w)
		var resp Response
		if err := resp.Read(br); err != nil {
			t.Fatalf("unexpected error when parsing response: %v", err)
		}
		if string(resp.Body()) != "test" {
			t.Fatalf("unexpected body %q. Expecting %q", resp.Body(), "test")
		}
		if !resp.ConnectionClose() {
			t.Fatalf("expecting Connection: close header for %q", req)
		}

		data, err := io.ReadAll(br)
		if err != nil {
			t.Fatalf("unexpected error when reading remaining data: %v", err)
		}
		if len(data) > 0 {
			t.Fatalf("unexpected data after the first response %q", data)
		}
		if n := requests.Load(); n != 1 {
			t.Fatalf("unexpected number of handled requests: %d. Expecting 1", n)
		}
	}
}

func TestServerContinueHandler(t *testing.T) {
	t.Parallel()

	acceptContentLength := 5
	s := &Server{
		ContinueHandler: func(headers *RequestHeader) bool {
			if !headers.IsPost() {
				t.Errorf("unexpected method %q. Expecting POST", headers.Method())
			}

			ct := headers.ContentType()
			if string(ct) != "a/b" {
				t.Errorf("unexpected content-type: %q. Expecting %q", ct, "a/b")
			}

			// Pass on any request that isn't the accepted content length
			return headers.contentLength == acceptContentLength
		},
		Handler: func(ctx *RequestCtx) {
			if ctx.Request.Header.contentLength != acceptContentLength {
				t.Errorf("all requests with content-length: other than %d, should be denied", acceptContentLength)
			}
			if !ctx.IsPost() {
				t.Errorf("unexpected method %q. Expecting POST", ctx.Method())
			}
			if string(ctx.Path()) != "/foo" {
				t.Errorf("unexpected path %q. Expecting %q", ctx.Path(), "/foo")
			}
			ct := ctx.Request.Header.ContentType()
			if string(ct) != "a/b" {
				t.Errorf("unexpected content-type: %q. Expecting %q", ct, "a/b")
			}
			if string(ctx.PostBody()) != "12345" {
				t.Errorf("unexpected body: %q. Expecting %q", ctx.PostBody(), "12345")
			}
			ctx.WriteString("foobar") //nolint:errcheck
		},
	}

	sendRequest := func(rw *readWriter, expectedStatusCode int, expectedResponse string) {
		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}

		br := bufio.NewReader(&rw.w)
		verifyResponse(t, br, expectedStatusCode, string(defaultContentType), expectedResponse)

		data, err := io.ReadAll(br)
		if err != nil {
			t.Fatalf("Unexpected error when reading remaining data: %v", err)
		}
		if len(data) > 0 {
			t.Fatalf("unexpected remaining data %q", data)
		}
	}

	// The same server should not fail when handling the three different types of requests
	// Regular requests
	// Expect 100 continue accepted
	// Expect 100 continue denied
	rw := &readWriter{}
	for range 25 {
		// Regular requests without Expect 100 continue header
		rw.r.Reset()
		rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")
		sendRequest(rw, StatusOK, "foobar")

		// Regular Expect 100 continue requests that are accepted
		rw.r.Reset()
		rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")
		sendRequest(rw, StatusOK, "foobar")

		// Requests being denied
		rw.r.Reset()
		rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 6\r\nContent-Type: a/b\r\n\r\n123456")
		sendRequest(rw, StatusExpectationFailed, "")
	}
}

func TestServerContinueHandlerExpectCaseInsensitive(t *testing.T) {
	t.Parallel()

	s := &Server{
		ContinueHandler: func(*RequestHeader) bool {
			return false
		},
		Handler: func(*RequestCtx) {
			t.Error("the handler must not be called for a denied request")
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-Continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when reading response: %v", err)
	}
	if resp.StatusCode() != StatusExpectationFailed {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusExpectationFailed)
	}
}

func TestServerContinueHandlerConnectionClose(t *testing.T) {
	t.Parallel()

	var paths []string
	s := &Server{
		ContinueHandler: func(headers *RequestHeader) bool {
			return headers.ContentLength() <= 5
		},
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			ctx.WriteString("ok") //nolint:errcheck
		},
	}

	// A denied request leaves its declared body unread, so the connection must
	// not be reused: those bytes would be read as the next request.
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: gle.com\r\n\r\n"
	rw := &oneByteReadWriter{}
	fmt.Fprintf(&rw.r,
		"POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\n"+
			"Content-Length: %d\r\nContent-Type: a/b\r\n\r\n%s",
		len(smuggled), smuggled)

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when reading response: %v", err)
	}
	if resp.StatusCode() != StatusExpectationFailed {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusExpectationFailed)
	}
	if !resp.Header.ConnectionClose() {
		t.Fatal("response should have Connection: close header")
	}

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) > 0 {
		t.Fatalf("unexpected remaining data %q. Connection should have been closed", data)
	}
	if len(paths) > 0 {
		t.Fatalf("unexpected handler paths %q. Expecting none", paths)
	}
}

func TestServerExpectHandler(t *testing.T) {
	t.Parallel()

	acceptContentLength := 5
	s := &Server{
		ExpectHandler: func(ctx *RequestCtx) int {
			if !ctx.IsPost() {
				t.Errorf("unexpected method %q. Expecting POST", ctx.Method())
			}

			ct := ctx.Request.Header.ContentType()
			if string(ct) != "a/b" {
				t.Errorf("unexpected content-type: %q. Expecting %q", ct, "a/b")
			}

			if ctx.Request.Header.contentLength == acceptContentLength {
				return StatusContinue
			}
			return StatusExpectationFailed
		},
		Handler: func(ctx *RequestCtx) {
			if ctx.Request.Header.contentLength != acceptContentLength {
				t.Errorf("all requests with content-length other than %d should be denied", acceptContentLength)
			}
			if !ctx.IsPost() {
				t.Errorf("unexpected method %q. Expecting POST", ctx.Method())
			}
			if string(ctx.Path()) != "/foo" {
				t.Errorf("unexpected path %q. Expecting %q", ctx.Path(), "/foo")
			}
			ct := ctx.Request.Header.ContentType()
			if string(ct) != "a/b" {
				t.Errorf("unexpected content-type: %q. Expecting %q", ct, "a/b")
			}
			if string(ctx.PostBody()) != "12345" {
				t.Errorf("unexpected body: %q. Expecting %q", ctx.PostBody(), "12345")
			}
			ctx.WriteString("foobar") //nolint:errcheck
		},
	}

	sendRequest := func(rw *readWriter, expectedStatusCode int, expectedResponse string) {
		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}

		br := bufio.NewReader(&rw.w)
		verifyResponse(t, br, expectedStatusCode, string(defaultContentType), expectedResponse)

		data, err := io.ReadAll(br)
		if err != nil {
			t.Fatalf("Unexpected error when reading remaining data: %v", err)
		}
		if len(data) > 0 {
			t.Fatalf("unexpected remaining data %q", data)
		}
	}

	rw := &readWriter{}
	for range 25 {
		// Regular requests without Expect header
		rw.r.Reset()
		rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")
		sendRequest(rw, StatusOK, "foobar")

		// Expect 100-continue requests that are accepted
		rw.r.Reset()
		rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")
		sendRequest(rw, StatusOK, "foobar")

		// Requests rejected with 417
		rw.r.Reset()
		rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 6\r\nContent-Type: a/b\r\n\r\n123456")
		sendRequest(rw, StatusExpectationFailed, "")
	}
}

func TestServerExpectHandlerCustomStatusCode(t *testing.T) {
	t.Parallel()

	s := &Server{
		ExpectHandler: func(ctx *RequestCtx) int {
			// Reject with 413 Request Entity Too Large for large bodies
			if ctx.Request.Header.ContentLength() > 5 {
				return StatusRequestEntityTooLarge
			}
			return StatusContinue
		},
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("ok") //nolint:errcheck
		},
	}

	// Accepted request
	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}
	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusOK, string(defaultContentType), "ok")

	// Rejected request with 413 — connection should be closed
	rw = &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 6\r\nContent-Type: a/b\r\n\r\n123456")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}
	br = bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusRequestEntityTooLarge, string(defaultContentType), "")
}

func TestServerExpectHandlerConnectionClose(t *testing.T) {
	t.Parallel()

	s := &Server{
		ExpectHandler: func(ctx *RequestCtx) int {
			if ctx.Request.Header.ContentLength() > 5 {
				return StatusExpectationFailed
			}
			return StatusContinue
		},
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("ok") //nolint:errcheck
		},
	}

	// When rejected, the response should have Connection: close and
	// subsequent pipelined requests should NOT be processed.
	rw := &readWriter{}
	// Send two pipelined requests: one rejected, one that should never be processed.
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 6\r\nContent-Type: a/b\r\n\r\n123456")
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when reading response: %v", err)
	}
	if resp.StatusCode() != StatusExpectationFailed {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusExpectationFailed)
	}
	if !resp.Header.ConnectionClose() {
		t.Fatal("response should have Connection: close header")
	}

	// Verify no second response was sent (connection was closed after first rejection).
	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) > 0 {
		t.Fatalf("unexpected remaining data %q. Connection should have been closed", data)
	}
}

func TestServerExpectHandlerPrecedence(t *testing.T) {
	t.Parallel()

	// When both ExpectHandler and ContinueHandler are set,
	// ExpectHandler should take precedence.
	continueHandlerCalled := false
	s := &Server{
		ContinueHandler: func(headers *RequestHeader) bool {
			continueHandlerCalled = true
			return true
		},
		ExpectHandler: func(ctx *RequestCtx) int {
			return StatusRequestEntityTooLarge
		},
		Handler: func(ctx *RequestCtx) {
			t.Error("handler should not be called when ExpectHandler rejects")
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusRequestEntityTooLarge, string(defaultContentType), "")

	if continueHandlerCalled {
		t.Fatal("ContinueHandler should not be called when ExpectHandler is set")
	}
}

func TestServerExpectHandlerRemoteAddr(t *testing.T) {
	t.Parallel()

	// ExpectHandler can use ctx.RemoteAddr() for IP-based filtering.
	// readWriter returns zeroTCPAddr (0.0.0.0:0) as the remote address.
	s := &Server{
		ExpectHandler: func(ctx *RequestCtx) int {
			if ctx.RemoteAddr().String() == "0.0.0.0:0" {
				return StatusForbidden
			}
			return StatusContinue
		},
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("ok") //nolint:errcheck
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: a/b\r\n\r\n12345")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}
	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusForbidden, string(defaultContentType), "")
}

func TestCompressHandlerTimeout(t *testing.T) {
	t.Parallel()

	for _, encoding := range []string{"gzip", "br"} {
		t.Run(encoding, func(t *testing.T) {
			compress := CompressHandler
			if encoding == "br" {
				compress = func(h RequestHandler) RequestHandler {
					return CompressHandlerBrotliLevel(h, CompressBrotliDefaultCompression, CompressDefaultCompression)
				}
			}
			for _, timeoutFirst := range []bool{false, true} {
				var ctx RequestCtx
				ctx.s = &Server{}
				ctx.Request.Header.Set("Accept-Encoding", encoding)
				body := strings.Repeat("handler response", 128)
				ctx.Response.SetBodyString(body)
				release := make(chan struct{})
				h := RequestHandler(func(_ *RequestCtx) { <-release })
				timeout := func(h RequestHandler) RequestHandler {
					return TimeoutHandler(h, testTimeout(time.Millisecond), "timeout")
				}
				if timeoutFirst {
					timeout(compress(h))(&ctx)
				} else {
					compress(timeout(h))(&ctx)
				}
				close(release)
				<-ctx.timeoutCh // The timed-out handler has finished using ctx.
				if resp := ctx.LastTimeoutErrorResponse(); resp == nil || resp.StatusCode() != StatusRequestTimeout {
					t.Fatalf("expected timeout response (timeoutFirst=%t)", timeoutFirst)
				}
				if !bytes.Equal(ctx.Response.Body(), []byte(body)) {
					t.Errorf("compression changed the timed-out handler's body (timeoutFirst=%t)", timeoutFirst)
				}
			}
		})
	}
}

func TestCompressHandler(t *testing.T) {
	t.Parallel()

	expectedBody := string(createFixedBody(2e4))
	h := CompressHandler(func(ctx *RequestCtx) {
		ctx.WriteString(expectedBody) //nolint:errcheck
	})

	var ctx RequestCtx
	var resp Response

	// verify uncompressed response
	h(&ctx)
	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce := resp.Header.ContentEncoding()
	if len(ce) != 0 {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "")
	}
	body := resp.Body()
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}

	// verify gzip-compressed response
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.Header.Set("Accept-Encoding", "gzip, deflate, sdhc")

	h(&ctx)
	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce = resp.Header.ContentEncoding()
	if string(ce) != "gzip" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "gzip")
	}
	body, err := resp.BodyGunzip()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}

	// an attempt to compress already compressed response
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.Header.Set("Accept-Encoding", "gzip, deflate, sdhc")
	hh := CompressHandler(h)
	hh(&ctx)
	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce = resp.Header.ContentEncoding()
	if string(ce) != "gzip" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "gzip")
	}
	body, err = resp.BodyGunzip()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}

	// verify deflate-compressed response
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.Header.Set(HeaderAcceptEncoding, "foobar, deflate, sdhc")

	h(&ctx)
	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce = resp.Header.ContentEncoding()
	if string(ce) != "deflate" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "deflate")
	}
	body, err = resp.BodyInflate()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}
}

func TestCompressHandlerVary(t *testing.T) {
	t.Parallel()

	expectedBody := string(createFixedBody(2e4))

	h := CompressHandlerBrotliLevel(func(ctx *RequestCtx) {
		ctx.WriteString(expectedBody) //nolint:errcheck
	}, CompressBrotliBestSpeed, CompressBestSpeed)

	var ctx RequestCtx
	var resp Response

	// verify uncompressed response
	h(&ctx)
	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce := resp.Header.ContentEncoding()
	if len(ce) != 0 {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "")
	}
	vary := resp.Header.Peek("Vary")
	if len(vary) != 0 {
		t.Fatalf("unexpected Vary: %q. Expecting %q", vary, "")
	}
	body := resp.Body()
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}

	// verify gzip-compressed response
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.Header.Set("Accept-Encoding", "gzip, deflate, sdhc")

	h(&ctx)
	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce = resp.Header.ContentEncoding()
	if string(ce) != "gzip" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "gzip")
	}
	vary = resp.Header.Peek("Vary")
	if string(vary) != "Accept-Encoding" {
		t.Fatalf("unexpected Vary: %q. Expecting %q", vary, "Accept-Encoding")
	}
	body, err := resp.BodyGunzip()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}

	// an attempt to compress already compressed response
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.Header.Set("Accept-Encoding", "gzip, deflate, sdhc")
	hh := CompressHandler(h)
	hh(&ctx)
	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce = resp.Header.ContentEncoding()
	if string(ce) != "gzip" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "gzip")
	}
	vary = resp.Header.Peek("Vary")
	if string(vary) != "Accept-Encoding" {
		t.Fatalf("unexpected Vary: %q. Expecting %q", vary, "Accept-Encoding")
	}
	body, err = resp.BodyGunzip()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}

	// verify deflate-compressed response
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.Header.Set(HeaderAcceptEncoding, "foobar, deflate, sdhc")

	h(&ctx)
	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce = resp.Header.ContentEncoding()
	if string(ce) != "deflate" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "deflate")
	}
	vary = resp.Header.Peek("Vary")
	if string(vary) != "Accept-Encoding" {
		t.Fatalf("unexpected Vary: %q. Expecting %q", vary, "Accept-Encoding")
	}
	body, err = resp.BodyInflate()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}

	// verify br-compressed response
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, deflate, br")

	h(&ctx)
	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ce = resp.Header.ContentEncoding()
	if string(ce) != "br" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", ce, "br")
	}
	vary = resp.Header.Peek("Vary")
	if string(vary) != "Accept-Encoding" {
		t.Fatalf("unexpected Vary: %q. Expecting %q", vary, "Accept-Encoding")
	}
	body, err = resp.BodyUnbrotli()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}
}

func TestCompressHandlerKeepsAdditionalVaryLines(t *testing.T) {
	t.Parallel()

	h := CompressHandler(func(ctx *RequestCtx) {
		ctx.Response.Header.Add("Vary", "Origin")
		ctx.Response.Header.Add("Vary", "Cookie")
		ctx.SetBodyString(strings.Repeat("private ", 100))
	})

	var ctx RequestCtx
	ctx.Request.Header.Set("Accept-Encoding", "gzip")
	h(&ctx)

	got := ctx.Response.Header.PeekAll("Vary")
	lines := make([]string, len(got))
	for i, v := range got {
		lines[i] = string(v)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Cookie") {
		t.Fatalf("later Vary line was dropped: %q", lines)
	}
	if !strings.Contains(joined, "Origin") {
		t.Fatalf("missing Origin in Vary: %q", lines)
	}
	if !strings.Contains(joined, "Accept-Encoding") {
		t.Fatalf("missing Accept-Encoding in Vary: %q", lines)
	}
	if string(ctx.Response.Header.ContentEncoding()) != "gzip" {
		t.Fatalf("expected gzip, got %q", ctx.Response.Header.ContentEncoding())
	}
}

func TestCompressHandlerPartialContent(t *testing.T) {
	t.Parallel()

	content := createFixedBody(2e4)
	part := content[1000:10000]
	for _, tc := range []struct {
		wrap      func(RequestHandler) RequestHandler
		name      string
		encodings []string
	}{
		{
			name:      "CompressHandler",
			wrap:      CompressHandler,
			encodings: []string{"gzip", "deflate", "zstd"},
		},
		{
			name: "CompressHandlerBrotliLevel",
			wrap: func(h RequestHandler) RequestHandler {
				return CompressHandlerBrotliLevel(h, CompressBrotliDefaultCompression, CompressDefaultCompression)
			},
			encodings: []string{"br", "gzip", "deflate", "zstd"},
		},
	} {
		for _, stream := range []bool{false, true} {
			for _, encoding := range tc.encodings {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", tc.name, encoding, stream), func(t *testing.T) {
					t.Parallel()

					serve := func(status int) *Response {
						h := tc.wrap(func(ctx *RequestCtx) {
							ctx.SetContentType("text/plain")
							body := content
							if status == StatusPartialContent {
								ctx.SetStatusCode(StatusPartialContent)
								ctx.Response.Header.SetContentRange(1000, 9999, len(content))
								body = part
							}
							if stream {
								ctx.SetBodyStream(bytes.NewReader(body), len(body))
							} else {
								ctx.SetBody(body)
							}
						})
						var ctx RequestCtx
						ctx.Request.Header.Set(HeaderAcceptEncoding, encoding)
						if status == StatusPartialContent {
							ctx.Request.Header.Set(HeaderRange, "bytes=1000-9999")
						}
						h(&ctx)
						var resp Response
						if err := resp.Read(bufio.NewReader(bytes.NewBufferString(ctx.Response.String()))); err != nil {
							t.Fatalf("unexpected error: %v", err)
						}
						return &resp
					}

					// The whole representation is compressed as usual.
					full := serve(StatusOK)
					if ce := full.Header.ContentEncoding(); string(ce) != encoding {
						t.Fatalf("unexpected Content-Encoding of the 200 response: %q. Expecting %q", ce, encoding)
					}
					if v := full.Header.Peek(HeaderVary); string(v) != HeaderAcceptEncoding {
						t.Fatalf("unexpected Vary of the 200 response: %q. Expecting %q", v, HeaderAcceptEncoding)
					}

					// A range of it is sent as it is, so that Content-Range
					// describes the bytes sent.
					resp := serve(StatusPartialContent)
					if resp.StatusCode() != StatusPartialContent {
						t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusPartialContent)
					}
					if ce := resp.Header.ContentEncoding(); len(ce) != 0 {
						t.Fatalf("unexpected Content-Encoding of the 206 response: %q. Expecting none", ce)
					}
					// It still varies by Accept-Encoding, as the 200 response does.
					if v := resp.Header.Peek(HeaderVary); string(v) != HeaderAcceptEncoding {
						t.Fatalf("unexpected Vary of the 206 response: %q. Expecting %q", v, HeaderAcceptEncoding)
					}
					if cr := resp.Header.Peek(HeaderContentRange); string(cr) != "bytes 1000-9999/20000" {
						t.Fatalf("unexpected Content-Range: %q. Expecting %q", cr, "bytes 1000-9999/20000")
					}
					if !bytes.Equal(resp.Body(), part) {
						t.Fatalf("unexpected body of %d bytes. Expecting bytes 1000-9999 of the content", len(resp.Body()))
					}
				})
			}
		}
	}
}

func TestCompressHandlerVaryTrailer(t *testing.T) {
	t.Parallel()

	h := CompressHandler(func(ctx *RequestCtx) {
		if err := ctx.Response.Header.SetTrailer("Vary"); err != nil {
			t.Error(err)
		}
		ctx.Response.Header.Set("Vary", "Origin")
		ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
			fmt.Fprint(w, strings.Repeat("private ", 100))
		})
	})

	var ctx RequestCtx
	ctx.Request.Header.Set("Accept-Encoding", "gzip")
	h(&ctx)

	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	if err := ctx.Response.Write(bw); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}

	var resp Response
	if err := resp.Read(bufio.NewReader(&buf)); err != nil {
		t.Fatal(err)
	}
	if ce := string(resp.Header.ContentEncoding()); ce != "gzip" {
		t.Fatalf("expected gzip, got %q", ce)
	}
	if got := string(resp.Header.TrailerHeader()); got != "Vary: Origin,Accept-Encoding\r\n\r\n" {
		t.Fatalf("unexpected trailer %q", got)
	}
}

func TestRequestCtxWriteString(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	n, err := ctx.WriteString("foo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 3 {
		t.Fatalf("unexpected n %d. Expecting 3", n)
	}
	n, err = ctx.WriteString("привет")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 12 {
		t.Fatalf("unexpected n=%d. Expecting 12", n)
	}

	s := ctx.Response.Body()
	if string(s) != "fooпривет" {
		t.Fatalf("unexpected response body %q. Expecting %q", s, "fooпривет")
	}
}

func TestServeConnBufferedBodyWithTrailer(t *testing.T) {
	t.Parallel()

	handler := func(ctx *RequestCtx) {
		if err := ctx.Response.Header.AddTrailer("Foo"); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		ctx.Response.Header.Set("Foo", "testfoo")
		ctx.SetBodyString("data")
	}

	for _, tc := range []struct {
		proto   string
		chunked bool
	}{
		// HTTP/1.0 clients can't read chunked encoding, so the
		// buffered body keeps Content-Length framing.
		{proto: "HTTP/1.0", chunked: false},
		{proto: "HTTP/1.1", chunked: true},
	} {
		rw := &readWriter{}
		rw.r.WriteString("GET / " + tc.proto + "\r\nHost: example.com\r\n\r\n")

		ch := make(chan struct{})
		go func() {
			if err := ServeConn(rw, handler); err != nil {
				t.Errorf("unexpected error in ServeConn: %v", err)
			}
			close(ch)
		}()

		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("timeout")
		}

		wire := rw.w.String()
		if chunked := strings.Contains(wire, "Transfer-Encoding: chunked\r\n"); chunked != tc.chunked {
			t.Fatalf("%s: chunked=%v, expecting %v, got:\n%q", tc.proto, chunked, tc.chunked, wire)
		}
		if tc.chunked {
			if !strings.HasSuffix(wire, "0\r\nFoo: testfoo\r\n\r\n") {
				t.Fatalf("%s: expected the trailer after the last chunk, got:\n%q", tc.proto, wire)
			}
			continue
		}
		if !strings.Contains(wire, "Content-Length: 4\r\n") || !strings.HasSuffix(wire, "\r\n\r\ndata") {
			t.Fatalf("%s: expected a Content-Length framed body, got:\n%q", tc.proto, wire)
		}
	}
}

func TestServeConnBodyStreamHTTP10(t *testing.T) {
	t.Parallel()

	setStream := func(size int) RequestHandler {
		return func(ctx *RequestCtx) {
			ctx.SetBodyStream(strings.NewReader("data"), size)
		}
	}

	// The size doesn't fit in an int on 32-bit platforms, so it is unknown there.
	largeHeader := "Content-Length: 2147483648\r\nConnection: keep-alive\r\n"
	if strconv.IntSize == 32 {
		largeHeader = "Connection: close\r\n"
	}

	for _, tc := range []struct {
		name    string
		req     string
		handler RequestHandler
		header  string
		body    string
	}{
		{"unknown size", "GET / HTTP/1.0\r\n", setStream(-1), "Connection: close\r\n", "data"},
		{"unknown size, keep-alive", "GET / HTTP/1.0\r\nConnection: keep-alive\r\n", setStream(-1), "Connection: close\r\n", "data"},
		{"HEAD", "HEAD / HTTP/1.0\r\nConnection: keep-alive\r\n", setStream(-1), "Connection: close\r\n", ""},
		{"stream writer", "GET / HTTP/1.0\r\n", func(ctx *RequestCtx) {
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				w.WriteString("da") //nolint:errcheck
				w.Flush()
				w.WriteString("ta") //nolint:errcheck
			})
		}, "Connection: close\r\n", "data"},
		{"proxied HTTP/1.0 response", "GET / HTTP/1.1\r\nHost: a\r\n", func(ctx *RequestCtx) {
			br := bufio.NewReader(strings.NewReader("HTTP/1.0 200 OK\r\n\r\n"))
			if err := ctx.Response.Header.Read(br); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			ctx.Response.Header.ResetConnectionClose()
			ctx.SetBodyStream(strings.NewReader("data"), -1)
		}, "Connection: close\r\n", "data"},
		{"HTTP/1.0 set by the handler", "GET / HTTP/1.1\r\nHost: a\r\n", func(ctx *RequestCtx) {
			ctx.Response.Header.SetProtocol([]byte("HTTP/1.0"))
			ctx.SetBodyStream(strings.NewReader("data"), -1)
		}, "Connection: close\r\n", "data"},
		{"known size", "GET / HTTP/1.0\r\nConnection: keep-alive\r\n", setStream(4), "Content-Length: 4\r\nConnection: keep-alive\r\n", "data"},
		{"limited reader", "GET / HTTP/1.0\r\nConnection: keep-alive\r\n", func(ctx *RequestCtx) {
			ctx.SetBodyStream(io.LimitReader(strings.NewReader("data"), 4), -1)
		}, "Content-Length: 4\r\nConnection: keep-alive\r\n", "data"},
		{"large limited reader", "HEAD / HTTP/1.0\r\nConnection: keep-alive\r\n", func(ctx *RequestCtx) {
			ctx.SetBodyStream(io.LimitReader(strings.NewReader("data"), 1<<31), -1)
		}, largeHeader, ""},
		{"HTTP/1.1", "GET / HTTP/1.1\r\nHost: a\r\n", setStream(-1), "Transfer-Encoding: chunked\r\n", "4\r\ndata\r\n0\r\n\r\n"},
		{"proxied HTTP/1.0 response sent as HTTP/1.1", "GET / HTTP/1.1\r\nHost: a\r\n", func(ctx *RequestCtx) {
			br := bufio.NewReader(strings.NewReader("HTTP/1.0 200 OK\r\n\r\n"))
			if err := ctx.Response.Header.Read(br); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			ctx.Response.Header.ResetConnectionClose()
			ctx.Response.Header.SetProtocol([]byte("HTTP/1.1"))
			ctx.SetBodyStream(strings.NewReader("data"), -1)
		}, "Transfer-Encoding: chunked\r\n", "4\r\ndata\r\n0\r\n\r\n"},
	} {
		rw := &readWriter{}
		rw.r.WriteString(tc.req + "\r\n")
		if err := ServeConn(rw, tc.handler); err != nil {
			t.Fatalf("%s: unexpected error in ServeConn: %v", tc.name, err)
		}

		wire := rw.w.String()
		header, body, _ := strings.Cut(wire, "\r\n\r\n")
		if !strings.Contains(header+"\r\n", tc.header) || body != tc.body {
			t.Errorf("%s: expected header %q and body %q, got:\n%q", tc.name, tc.header, tc.body, wire)
		}
		chunked := strings.HasPrefix(tc.header, "Transfer-Encoding")
		if strings.Contains(header, "Transfer-Encoding") != chunked {
			t.Errorf("%s: unexpected Transfer-Encoding, got:\n%q", tc.name, wire)
		}
		if chunked && strings.Contains(header, "Connection: close") {
			t.Errorf("%s: unexpected Connection: close, got:\n%q", tc.name, wire)
		}
	}
}

func TestServeConnTimeoutErrorWithResponseBufferedBodyWithTrailer(t *testing.T) {
	t.Parallel()

	handler := func(ctx *RequestCtx) {
		var resp Response
		if err := resp.Header.AddTrailer("Foo"); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		resp.Header.Set("Foo", "testfoo")
		resp.SetBodyString("data")
		ctx.TimeoutErrorWithResponse(&resp)
	}

	for _, tc := range []struct {
		proto   string
		chunked bool
	}{
		// The timeout response is written from a fresh ctx, so the framing
		// and the Connection header must still follow the original request.
		{proto: "HTTP/1.0", chunked: false},
		{proto: "HTTP/1.1", chunked: true},
	} {
		rw := &readWriter{}
		rw.r.WriteString("GET / ")
		rw.r.WriteString(tc.proto)
		rw.r.WriteString("\r\nHost: example.com\r\nConnection: keep-alive\r\n\r\n")

		ch := make(chan struct{})
		go func() {
			if err := ServeConn(rw, handler); err != nil {
				t.Errorf("unexpected error in ServeConn: %v", err)
			}
			close(ch)
		}()

		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("timeout")
		}

		wire := rw.w.String()
		if chunked := strings.Contains(wire, "Transfer-Encoding: chunked\r\n"); chunked != tc.chunked {
			t.Fatalf("%s: chunked=%v, expecting %v, got:\n%q", tc.proto, chunked, tc.chunked, wire)
		}
		if tc.chunked {
			if !strings.HasSuffix(wire, "0\r\nFoo: testfoo\r\n\r\n") {
				t.Fatalf("%s: expected the trailer after the last chunk, got:\n%q", tc.proto, wire)
			}
			continue
		}
		if !strings.Contains(wire, "Content-Length: 4\r\n") || !strings.HasSuffix(wire, "\r\n\r\ndata") {
			t.Fatalf("%s: expected a Content-Length framed body, got:\n%q", tc.proto, wire)
		}
		if !strings.Contains(wire, "Connection: keep-alive\r\n") {
			t.Fatalf("%s: expected a keep-alive header for an HTTP/1.0 request, got:\n%q", tc.proto, wire)
		}
	}
}

func TestServeConnKeepRequestAndResponseUntilResetUserValues(t *testing.T) {
	t.Parallel()

	reqStr := "POST /foo HTTP/1.0\r\nHost: google.com\r\nContent-Type: application/octet-stream\r\nContent-Length: 0\r\nConnection: keep-alive\r\n\r\n"
	respRegex := regexp.MustCompile("HTTP/1.1 308 Permanent Redirect\r\nServer: fasthttp\r\nDate: (.*)\r\nContent-Length: 0\r\nConnection: keep-alive\r\n\r\n")

	rw := &readWriter{}
	rw.r.WriteString(reqStr)

	var resultReqStr, resultRespStr string

	ch := make(chan struct{})
	go func() {
		err := ServeConn(rw, func(ctx *RequestCtx) {
			ctx.Response.SetStatusCode(StatusPermanentRedirect)

			ctx.SetUserValue("myKey", &closerWithRequestCtx{
				ctx: ctx,
				closeFunc: func(closerCtx *RequestCtx) error {
					if closerCtx.Value("myKey") == nil {
						t.Error("user value removed before Close")
					}
					resultReqStr = closerCtx.Request.String()
					resultRespStr = closerCtx.Response.String()

					return nil
				},
			})
		})
		if err != nil {
			t.Errorf("unexpected error in ServeConn: %v", err)
		}
		close(ch)
	}()

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if resultReqStr != reqStr {
		t.Errorf("Request == %q, want %q", resultReqStr, reqStr)
	}

	if !respRegex.MatchString(resultRespStr) {
		t.Errorf("Response == %q, want regex %q", resultRespStr, respRegex)
	}
}

// TestServerErrorHandler tests unexpected cases the for loop will break
// before request/response reset call. in such cases, call it before
// release to fix #548.
func TestServerErrorHandler(t *testing.T) {
	t.Parallel()

	var resultReqStr, resultRespStr string

	s := &Server{
		Handler: func(ctx *RequestCtx) {},
		ErrorHandler: func(ctx *RequestCtx, _ error) {
			resultReqStr = ctx.Request.String()
			resultRespStr = ctx.Response.String()
		},
		MaxRequestBodySize: 10,
	}

	reqStrTpl := "POST %s HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\nConnection: keep-alive\r\n\r\n"
	respRegex := regexp.MustCompile("HTTP/1.1 200 OK\r\nDate: (.*)\r\nContent-Length: 0\r\n\r\n")

	rw := &readWriter{}

	for i := range 100 {
		body := strings.Repeat("@", s.MaxRequestBodySize+1)
		path := fmt.Sprintf("/%d", i)

		reqStr := fmt.Sprintf(reqStrTpl, path, len(body))
		expectedReqStr := fmt.Sprintf(reqStrTpl, path, 0)

		rw.r.WriteString(reqStr)
		rw.r.WriteString(body)

		ch := make(chan struct{})
		go func() {
			err := s.ServeConn(rw)
			if err != nil && !errors.Is(err, ErrBodyTooLarge) {
				t.Errorf("unexpected error in ServeConn: %v", err)
			}
			close(ch)
		}()

		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("timeout")
		}

		if resultReqStr != expectedReqStr {
			t.Errorf("[iter: %d] Request == %q, want %s", i, resultReqStr, reqStr)
		}

		if !respRegex.MatchString(resultRespStr) {
			t.Errorf("[iter: %d] Response == %q, want regex %q", i, resultRespStr, respRegex)
		}
	}
}

func TestServeConnHijackResetUserValues(t *testing.T) {
	t.Parallel()

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.0\r\nConnection: keep-alive\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("")

	ch := make(chan struct{})
	go func() {
		err := ServeConn(rw, func(ctx *RequestCtx) {
			ctx.Hijack(func(c net.Conn) {})
			ctx.SetUserValue("myKey", &closerWithRequestCtx{
				closeFunc: func(_ *RequestCtx) error {
					close(ch)

					return nil
				},
			},
			)
		})
		if err != nil {
			t.Errorf("unexpected error in ServeConn: %v", err)
		}
	}()

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Errorf("Timeout: UserValues should be reset")
	}
}

func TestServeConnNonHTTP11KeepAlive(t *testing.T) {
	t.Parallel()

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.0\r\nConnection: keep-alive\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /bar HTTP/1.0\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /must/be/ignored HTTP/1.0\r\nHost: google.com\r\n\r\n")

	requestsServed := 0

	ch := make(chan struct{})
	go func() {
		err := ServeConn(rw, func(ctx *RequestCtx) {
			requestsServed++
			ctx.SuccessString("aaa/bbb", "foobar")
		})
		if err != nil {
			t.Errorf("unexpected error in ServeConn: %v", err)
		}
		close(ch)
	}()

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	br := bufio.NewReader(&rw.w)

	var resp Response

	// verify the first response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when parsing response: %v", err)
	}
	if string(resp.Header.Peek(HeaderConnection)) != "keep-alive" {
		t.Fatalf("unexpected Connection header %q. Expecting %q", resp.Header.Peek(HeaderConnection), "keep-alive")
	}
	if resp.Header.ConnectionClose() {
		t.Fatal("unexpected Connection: close")
	}

	// verify the second response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when parsing response: %v", err)
	}
	if string(resp.Header.Peek(HeaderConnection)) != "close" {
		t.Fatalf("unexpected Connection header %q. Expecting %q", resp.Header.Peek(HeaderConnection), "close")
	}
	if !resp.Header.ConnectionClose() {
		t.Fatal("expecting Connection: close")
	}

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("Unexpected data read after responses %q", data)
	}

	if requestsServed != 2 {
		t.Fatalf("unexpected number of requests served: %d. Expecting 2", requestsServed)
	}
}

func TestRequestCtxSetBodyStreamWriter(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	ctx.Init(&req, nil, defaultLogger)

	if ctx.IsBodyStream() {
		t.Fatal("IsBodyStream must return false")
	}
	ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
		fmt.Fprintf(w, "body writer line 1\n")
		if err := w.Flush(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		fmt.Fprintf(w, "body writer line 2\n")
	})
	if !ctx.IsBodyStream() {
		t.Fatal("IsBodyStream must return true")
	}

	s := ctx.Response.String()

	br := bufio.NewReader(bytes.NewBufferString(s))
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Error when reading response: %v", err)
	}

	body := string(resp.Body())
	expectedBody := "body writer line 1\nbody writer line 2\n"
	if body != expectedBody {
		t.Fatalf("unexpected body: %q. Expecting %q", body, expectedBody)
	}
}

func TestRequestCtxIfModifiedSince(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	ctx.Init(&req, nil, defaultLogger)

	lastModified := time.Now().Add(-time.Hour)

	if !ctx.IfModifiedSince(lastModified) {
		t.Fatal("IfModifiedSince must return true for non-existing If-Modified-Since header")
	}

	ctx.Request.Header.Set("If-Modified-Since", string(AppendHTTPDate(nil, lastModified)))

	if ctx.IfModifiedSince(lastModified) {
		t.Fatal("If-Modified-Since current time must return false")
	}

	past := lastModified.Add(-time.Hour)
	if ctx.IfModifiedSince(past) {
		t.Fatal("If-Modified-Since past time must return false")
	}

	future := lastModified.Add(time.Hour)
	if !ctx.IfModifiedSince(future) {
		t.Fatal("If-Modified-Since future time must return true")
	}

	// RFC 9110, section 5.6.7: recipients must accept the obsolete formats too.
	for _, layout := range []string{"Monday, 02-Jan-06 15:04:05 GMT", time.ANSIC} {
		ctx.Request.Header.Set("If-Modified-Since", lastModified.UTC().Format(layout))
		if ctx.IfModifiedSince(lastModified) {
			t.Fatalf("If-Modified-Since %q must return false", ctx.Request.Header.Peek("If-Modified-Since"))
		}
	}
}

func TestRequestCtxIfModifiedSinceDisableNormalizing(t *testing.T) {
	t.Parallel()

	lastModified := time.Date(2025, time.January, 15, 12, 30, 0, 0, time.UTC)
	for _, name := range []string{"If-Modified-Since", "if-modified-since", "IF-MODIFIED-SINCE", "If-Modified-since"} {
		var ctx RequestCtx
		ctx.Request.Header.DisableNormalizing()
		wire := "GET /news HTTP/1.1\r\nHost: example.org\r\n" + name + ": Wed, 15 Jan 2025 12:30:00 GMT\r\n\r\n"
		if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(wire))); err != nil {
			t.Fatal(err)
		}
		if ctx.IfModifiedSince(lastModified) {
			t.Errorf("%s: unchanged resource reported as modified", name)
		}
		if !ctx.IfModifiedSince(lastModified.Add(time.Second)) {
			t.Errorf("%s: modified resource reported as unchanged", name)
		}
	}
}

func TestRequestCtxSendFileNotModified(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	ctx.Init(&req, nil, defaultLogger)

	filePath := "./server_test.go"
	lastModified, err := FileLastModified(filePath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ctx.Request.Header.Set("If-Modified-Since", string(AppendHTTPDate(nil, lastModified)))

	ctx.SendFile(filePath)

	s := ctx.Response.String()

	var resp Response
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("error when reading response: %v", err)
	}
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
	if len(resp.Body()) > 0 {
		t.Fatalf("unexpected non-zero response body: %q", resp.Body())
	}
}

func TestRequestCtxSendFileModified(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	ctx.Init(&req, nil, defaultLogger)

	filePath := "./server_test.go"
	lastModified, err := FileLastModified(filePath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lastModified = lastModified.Add(-time.Hour)
	ctx.Request.Header.Set("If-Modified-Since", string(AppendHTTPDate(nil, lastModified)))

	ctx.SendFile(filePath)

	s := ctx.Response.String()

	var resp Response
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("error when reading response: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}

	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("cannot open file: %v", err)
	}
	body, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatalf("error when reading file: %v", err)
	}

	if !bytes.Equal(resp.Body(), body) {
		t.Fatalf("unexpected response body: %q. Expecting %q", resp.Body(), body)
	}
}

func TestRequestCtxSendFile(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	ctx.Init(&req, nil, defaultLogger)

	filePath := "./server_test.go"
	ctx.SendFile(filePath)

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := ctx.Response.Write(bw); err != nil {
		t.Fatalf("error when writing response: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("error when flushing response: %v", err)
	}

	var resp Response
	br := bufio.NewReader(w)
	if err := resp.Read(br); err != nil {
		t.Fatalf("error when reading response: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}

	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("cannot open file: %v", err)
	}
	body, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatalf("error when reading file: %v", err)
	}

	if !bytes.Equal(resp.Body(), body) {
		t.Fatalf("unexpected response body: %q. Expecting %q", resp.Body(), body)
	}
}

func testRequestCtxHijack(t *testing.T, s *Server) {
	t.Helper()

	type hijackSignal struct {
		rw *readWriter
		id int
	}

	wg := sync.WaitGroup{}
	totalConns := 100
	hijackStartCh := make(chan *hijackSignal, totalConns)
	hijackStopCh := make(chan *hijackSignal, totalConns)

	s.Handler = func(ctx *RequestCtx) {
		if ctx.Hijacked() {
			t.Error("connection mustn't be hijacked")
		}

		ctx.Hijack(func(c net.Conn) {
			signal := <-hijackStartCh
			defer func() {
				hijackStopCh <- signal
				wg.Done()
			}()

			b := make([]byte, 1)
			stop := false

			// ping-pong echo via hijacked conn
			for !stop {
				n, err := c.Read(b)
				if err != nil {
					if errors.Is(err, io.EOF) {
						stop = true

						continue
					}

					t.Errorf("unexpected read error: %v", err)
				} else if n != 1 {
					t.Errorf("unexpected number of bytes read: %d. Expecting 1", n)
				}

				if _, err = c.Write(b); err != nil {
					t.Errorf("unexpected error when writing data: %v", err)
				}
			}
		})

		if !ctx.Hijacked() {
			t.Error("connection must be hijacked")
		}

		ctx.Success("foo/bar", []byte("hijack it!"))
	}

	hijackedString := "foobar baz hijacked!!!"

	for i := range totalConns {
		wg.Add(1)

		go func(t *testing.T, id int) {
			t.Helper()

			rw := new(readWriter)
			rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\n\r\n")
			rw.r.WriteString(hijackedString)

			if err := s.ServeConn(rw); err != nil {
				t.Errorf("[iter: %d] Unexpected error from serveConn: %v", id, err)
			}

			hijackStartCh <- &hijackSignal{id: id, rw: rw}
		}(t, i)
	}

	wg.Wait()

	count := 0
	for count != totalConns {
		select {
		case signal := <-hijackStopCh:
			count++

			id := signal.id
			rw := signal.rw

			br := bufio.NewReader(&rw.w)
			verifyResponse(t, br, StatusOK, "foo/bar", "hijack it!")

			data, err := io.ReadAll(br)
			if err != nil {
				t.Errorf("[iter: %d] Unexpected error when reading remaining data: %v", id, err)

				return
			}
			if string(data) != hijackedString {
				t.Errorf(
					"[iter: %d] Unexpected response %q. Expecting %q",
					id, data, hijackedString,
				)

				return
			}
		case <-time.After(testTimeout(200 * time.Millisecond)):
			t.Errorf("timeout")

			return
		}
	}

	close(hijackStartCh)
	close(hijackStopCh)
}

func TestRequestCtxHijack(t *testing.T) {
	t.Parallel()

	testRequestCtxHijack(t, &Server{})
}

func TestRequestCtxHijackReduceMemoryUsage(t *testing.T) {
	t.Parallel()

	testRequestCtxHijack(t, &Server{
		ReduceMemoryUsage: true,
	})
}

func TestRequestCtxHijackKeepHijackedConnsKeepsReaderOutOfPool(t *testing.T) {
	t.Parallel()

	s := &Server{
		KeepHijackedConns: true,
	}
	ctx := &RequestCtx{s: s}

	firstConn := &readWriter{}
	firstConn.r.WriteString("first")
	secondConn := &readWriter{}
	secondConn.r.WriteString("second")

	br := bufio.NewReaderSize(firstConn, 1)

	var hijacked net.Conn
	hijackConnHandler(ctx, br, firstConn, s, func(c net.Conn) {
		hijacked = c
	})

	if hijacked == nil {
		t.Fatal("expected hijacked connection")
	}

	if v := s.readerPool.Get(); v != nil {
		v.(*bufio.Reader).Reset(secondConn) //nolint:forcetypeassert
	}

	buf := make([]byte, len("first"))
	if _, err := io.ReadFull(hijacked, buf); err != nil {
		t.Fatalf("unexpected read error from hijacked connection: %v", err)
	}
	if string(buf) != "first" {
		t.Fatalf("unexpected hijacked data %q. Expecting %q", buf, "first")
	}

	if err := hijacked.Close(); err != nil {
		t.Fatalf("unexpected close error from hijacked connection: %v", err)
	}

	if v := s.readerPool.Get(); v != nil {
		t.Fatal("did not expect hijacked reader to be released after close")
	}
}

// closeCountingConn counts its Close calls.
type closeCountingConn struct {
	net.Conn

	closes int
}

func (c *closeCountingConn) Close() error {
	c.closes++
	return nil
}

// After hijack.TakeClose the Close of a hijacked connection closes it at once,
// and the server doesn't close it again. It closes the next connection itself
// as always, though it uses the same hijackConn for that.
func TestHijackTakeClose(t *testing.T) {
	t.Parallel()

	for _, keep := range []bool{false, true} {
		s := &Server{KeepHijackedConns: keep}
		for i := range 10 {
			take := i%2 == 0
			c := &closeCountingConn{}
			hijackConnHandler(&RequestCtx{s: s}, nil, c, s, func(hjc net.Conn) {
				want := 0
				if take {
					hijack.TakeClose(hjc)
				}
				if take || keep {
					want = 1
				}
				if err := hjc.Close(); err != nil || c.closes != want {
					t.Errorf("keep=%v take=%v: Close returned %v and closed the connection %d times, want %d", keep, take, err, c.closes, want)
				}
			})
			if c.closes != 1 {
				t.Errorf("keep=%v take=%v: the connection was closed %d times", keep, take, c.closes)
			}
		}
	}
}

func TestRequestCtxHijackKeepaliveLimits(t *testing.T) {
	t.Parallel()

	// DisableKeepalive and MaxRequestsPerConn do not skip the hijack: the
	// response does not announce a close, the handler's data follows it, and
	// the connection is closed once the handler returns.
	for _, s := range []*Server{{DisableKeepalive: true}, {MaxRequestsPerConn: 1}} {
		s.Handler = func(ctx *RequestCtx) {
			ctx.Hijack(func(c net.Conn) {
				_, _ = c.Write([]byte("hijacked"))
			})
			ctx.SetStatusCode(StatusSwitchingProtocols)
			ctx.Response.Header.Set(HeaderUpgrade, "test")
			ctx.Response.Header.Set(HeaderConnection, "Upgrade")
		}
		pc := fasthttputil.NewPipeConns()
		serveErr := make(chan error, 1)
		go func() { serveErr <- s.ServeConn(pc.Conn1()) }()
		c := pc.Conn2()
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		br := bufio.NewReader(c)
		resp := AcquireResponse()
		if err := resp.Header.Read(br); err != nil {
			t.Fatalf("cannot read response: %v", err)
		}
		if resp.StatusCode() != StatusSwitchingProtocols || resp.Header.ConnectionClose() || string(resp.Header.Peek(HeaderConnection)) != "Upgrade" {
			t.Fatalf("unexpected response header:\n%s", resp.Header.String())
		}
		ReleaseResponse(resp)
		if rest, err := io.ReadAll(br); err != nil || string(rest) != "hijacked" {
			t.Fatalf("unexpected hijacked data %q, %v", rest, err)
		}
		if err := <-serveErr; err != nil {
			t.Fatalf("unexpected error from ServeConn: %v", err)
		}
	}

	// An explicit Connection: close skips the hijack and releases the context.
	var closeCalls int
	hijacked := make(chan struct{}, 1)
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetUserValue("closer", &closerValue{closeCalls: &closeCalls})
			ctx.Hijack(func(net.Conn) { hijacked <- struct{}{} })
		},
	}
	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error from ServeConn: %v", err)
	}
	select {
	case <-hijacked:
		t.Fatal("hijack handler called despite Connection: close")
	case <-time.After(testTimeout(100 * time.Millisecond)):
	}
	if closeCalls != 1 {
		t.Fatalf("user value closed %d times, want 1", closeCalls)
	}
	if !strings.Contains(rw.w.String(), "Connection: close") {
		t.Fatalf("response lacks Connection: close:\n%s", rw.w.String())
	}
}

func TestRequestCtxHijackKeepHijackedConnsReduceMemoryUsage(t *testing.T) {
	// With ReduceMemoryUsage the request reader reads through the context,
	// which is reset, and may be reused, once the hijack handler returns; a
	// kept connection must not depend on it. A streamed request body shares
	// the reader and must still be readable from the hijack handler.
	serverDateOnce.Do(updateServerDate) // Its refresh goroutine must not start inside the bubble.
	for _, stream := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			s := &Server{KeepHijackedConns: true, ReduceMemoryUsage: true, StreamRequestBody: stream}
			kept := make(chan net.Conn, 2)
			bodies := make(chan string, 2)
			s.Handler = func(ctx *RequestCtx) {
				body := ctx.Request.BodyStream()
				if body == nil {
					body = bytes.NewReader(bytes.Clone(ctx.Request.Body()))
				}
				ctx.Hijack(func(c net.Conn) {
					b, err := io.ReadAll(body)
					if err != nil {
						t.Errorf("unexpected error reading the body: %v", err)
					}
					bodies <- string(b)
					kept <- c
				})
			}
			request := "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n"
			pc := fasthttputil.NewPipeConns()
			go func() { _ = s.ServeConn(pc.Conn1()) }()
			client := pc.Conn2()
			// The first bytes for the hijack handler arrive with the request,
			// so the request reader buffers them.
			if _, err := client.Write([]byte(request + "buffered")); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			c := <-kept
			synctest.Wait() // The hijack handler has returned and released its context.

			// A second connection may reuse the context.
			pc2 := fasthttputil.NewPipeConns()
			go func() { _ = s.ServeConn(pc2.Conn1()) }()
			if _, err := pc2.Conn2().Write([]byte(request + "other")); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			c2 := <-kept
			synctest.Wait()

			if _, err := client.Write([]byte(" and more")); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			buf := make([]byte, len("buffered and more"))
			if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "buffered and more" {
				t.Fatalf("stream=%v: read %q, %v from the kept connection", stream, buf, err)
			}
			for range 2 {
				if body := <-bodies; body != "abc" {
					t.Fatalf("stream=%v: body %q", stream, body)
				}
			}
			for _, conn := range []net.Conn{c, c2} {
				if err := conn.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestRequestCtxHijackNoResponse(t *testing.T) {
	t.Parallel()

	hijackDone := make(chan error)
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Hijack(func(c net.Conn) {
				_, err := c.Write([]byte("test"))
				hijackDone <- err
			})
			ctx.HijackSetNoResponse(true)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\nContent-Length: 0\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	select {
	case err := <-hijackDone:
		if err != nil {
			t.Fatalf("Unexpected error from hijack: %v", err)
		}
	case <-time.After(testTimeout(100 * time.Millisecond)):
		t.Fatal("timeout")
	}

	if got := rw.w.String(); got != "test" {
		t.Errorf(`expected "test", got %q`, got)
	}
}

type hijackFlushErrorConn struct {
	readWriter

	writes      int
	deadlineSet bool
}

func (c *hijackFlushErrorConn) Write(p []byte) (int, error) {
	c.writes++
	return 0, io.ErrClosedPipe
}

func (c *hijackFlushErrorConn) SetDeadline(time.Time) error {
	c.deadlineSet = true
	return nil
}

func TestRequestCtxHijackFlushError(t *testing.T) {
	t.Parallel()

	// Even with no response to the hijacking request, a pipelined
	// response may be waiting for the writer to be flushed.
	c := &hijackFlushErrorConn{}
	c.r.WriteString("GET /one HTTP/1.1\r\nHost: a\r\n\r\nGET /two HTTP/1.1\r\nHost: a\r\n\r\n")
	var state ConnState
	var calls, cleanups int
	s := &Server{
		ConnState: func(_ net.Conn, st ConnState) { state = st },
		Handler: func(ctx *RequestCtx) {
			calls++
			if calls == 1 {
				ctx.SetBodyString("first")
				return
			}
			ctx.SetUserValue("cleanup", &closerWithRequestCtx{ctx: ctx, closeFunc: func(*RequestCtx) error {
				cleanups++
				return nil
			}})
			ctx.HijackSetNoResponse(true)
			ctx.Hijack(func(net.Conn) { t.Error("hijacked after a failed flush") })
		},
	}

	if err := s.ServeConn(c); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("ServeConn returned %v, want io.ErrClosedPipe", err)
	}
	if calls != 2 || c.writes != 1 || c.deadlineSet {
		t.Fatalf("got %d requests, %d writes, deadline set %t", calls, c.writes, c.deadlineSet)
	}
	if state != StateClosed || cleanups != 1 {
		t.Fatalf("got state %v and %d cleanups, want StateClosed and 1", state, cleanups)
	}
}

type hijackDeadlineErrorConn struct {
	readWriter

	flushed bool
}

func (c *hijackDeadlineErrorConn) SetDeadline(time.Time) error {
	c.flushed = strings.HasSuffix(c.w.String(), "\r\n\r\nok")
	return net.ErrClosed
}

func TestRequestCtxHijackDeadlineError(t *testing.T) {
	t.Parallel()

	// Buffered input would normally allow batching the response. It must
	// reach the peer before clearing the deadlines for the hijack.
	c := &hijackDeadlineErrorConn{}
	c.r.WriteString("GET / HTTP/1.1\r\nHost: example.org\r\n\r\nearly bytes")
	var state ConnState
	s := &Server{
		ConnState: func(_ net.Conn, st ConnState) { state = st },
		Handler: func(ctx *RequestCtx) {
			ctx.SetBodyString("ok")
			ctx.Hijack(func(net.Conn) {})
		},
	}
	if err := s.ServeConn(c); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("ServeConn returned %v, want net.ErrClosed", err)
	}
	if !c.flushed || state != StateClosed {
		t.Fatalf("response flushed=%t, final state %v, want true and StateClosed", c.flushed, state)
	}
}

func TestRequestCtxHijackClearsDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		hijacked := make(chan error, 1)
		s := &Server{
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 10 * time.Second,
			Handler: func(ctx *RequestCtx) {
				_ = ctx.SetReadDeadline(time.Now().Add(time.Second))
				ctx.HijackSetNoResponse(true)
				ctx.Hijack(func(c net.Conn) {
					_, err := io.CopyN(c, c, 1)
					hijacked <- err
				})
			},
		}
		go s.ServeConn(server) //nolint:errcheck
		if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: example.org\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if _, err := client.Write([]byte("a")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(client, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		if err := <-hijacked; err != nil {
			t.Errorf("echo error = %v, want nil", err)
		}
	})
}

func TestRequestCtxNoHijackNoResponse(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("test") //nolint:errcheck
			ctx.HijackSetNoResponse(true)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\nContent-Length: 0\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	bf := bufio.NewReader(
		strings.NewReader(rw.w.String()),
	)
	resp := AcquireResponse()
	resp.Read(bf) //nolint:errcheck
	if got := string(resp.Body()); got != "test" {
		t.Errorf(`expected "test", got %q`, got)
	}
}

// UnsafeConn returns a hijacked connection's connection as the server holds
// it, and UnsafeRawConn the same without the server's wrapper for
// MaxConnsPerIP, which is the only one it skips.
func TestHijackConnUnsafeConn(t *testing.T) {
	t.Parallel()

	inner, peer := net.Pipe()
	defer inner.Close()
	defer peer.Close()
	tlsInner := tls.Server(inner, &tls.Config{})
	callers := &fakeIPConn{Conn: inner}
	s := &Server{}
	wrap := func(c net.Conn) net.Conn {
		return newPerIPConn(c, perIPKey{}, &s.perIPConnCounter)
	}
	for _, tt := range []struct {
		name string
		c    net.Conn
		raw  net.Conn
	}{
		{name: "plain", c: inner, raw: inner},
		{name: "TLS", c: tlsInner, raw: tlsInner},
		{name: "caller's wrapper", c: callers, raw: callers},
		{name: "counted", c: wrap(inner), raw: inner},
		{name: "counted TLS", c: wrap(tlsInner), raw: tlsInner},
		{name: "counted caller's wrapper", c: wrap(callers), raw: callers},
	} {
		hjc := &hijackConn{Conn: tt.c, s: s}
		if got := hjc.UnsafeConn(); got != tt.c {
			t.Errorf("%s: UnsafeConn returned %T, want %T", tt.name, got, tt.c)
		}
		if got := hjc.UnsafeRawConn(); got != tt.raw {
			t.Errorf("%s: UnsafeRawConn returned %T, want %T", tt.name, got, tt.raw)
		}
	}
}

func TestRequestCtxHijackNoResponseGetter(t *testing.T) {
	t.Parallel()

	n := 0
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			n++
			if ctx.HijackNoResponse() {
				t.Errorf("request %d: HijackNoResponse must be false before HijackSetNoResponse", n)
			}
			ctx.HijackSetNoResponse(true)
			if !ctx.HijackNoResponse() {
				t.Errorf("request %d: HijackNoResponse must be true after HijackSetNoResponse(true)", n)
			}
		},
	}

	// The second request reuses the ctx and must not see the first one's setting.
	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /bar HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 requests, got %d", n)
	}

	var ctx RequestCtx
	ctx.HijackSetNoResponse(true)
	ctx.reset()
	if ctx.HijackNoResponse() {
		t.Fatal("HijackNoResponse must be false after reset")
	}
}

func TestRequestCtxInit(t *testing.T) {
	var ctx RequestCtx
	var logger testLogger
	ctx.Init(&ctx.Request, zeroTCPAddr, &logger)
	ip := ctx.RemoteIP()
	if !ip.IsUnspecified() {
		t.Fatalf("unexpected ip for bare RequestCtx: %q. Expected 0.0.0.0", ip)
	}
	if requestNum := ctx.ID() & 0xffffffff; requestNum != 0 {
		t.Fatalf("unexpected request number in ID: %d. Expected 0", requestNum)
	}
	if d := time.Since(ctx.Time()); d < 0 || d > time.Minute {
		t.Fatalf("unexpected request time for bare RequestCtx: %v", ctx.Time())
	}
	ctx.Logger().Printf("foo bar %d", 10)

	expectedLog := fmt.Sprintf("#%016X - 0.0.0.0:0<->0.0.0.0:0 - GET http:/// - foo bar 10\n", ctx.ID())
	if logger.out != expectedLog {
		t.Fatalf("Unexpected log output: %q. Expected %q", logger.out, expectedLog)
	}
}

func TestRequestCtxRemoteIPTypedNil(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var logger testLogger
	ctx.Init(&ctx.Request, (*net.TCPAddr)(nil), &logger)
	if ip := ctx.RemoteIP(); !ip.Equal(net.IPv4zero) {
		t.Fatalf("unexpected RemoteIP: %q. Expected %q", ip, net.IPv4zero)
	}
}

func TestRequestCtxNextRequest(t *testing.T) {
	t.Parallel()

	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		serverConn.Close()
		clientConn.Close()
	})

	var ctx RequestCtx
	var logger testLogger
	ctx.Init2(serverConn, &logger, false)

	connID := ctx.ConnID()
	connTime := ctx.ConnTime()
	ctx.SetRemoteAddr(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234})

	time.Sleep(2 * time.Millisecond)
	ctx.NextRequest()

	if got := ctx.ConnRequestNum(); got != 1 {
		t.Fatalf("unexpected request number: %d. Expecting 1", got)
	}
	if got := ctx.ConnID(); got != connID {
		t.Fatalf("connection ID changed: %d. Expecting %d", got, connID)
	}
	if got := ctx.ConnTime(); !got.Equal(connTime) {
		t.Fatalf("connection time changed: %v. Expecting %v", got, connTime)
	}
	if got := ctx.Time(); !got.After(connTime) {
		t.Fatalf("request time was not refreshed: %v. Expecting after %v", got, connTime)
	}
	if got, want := ctx.RemoteAddr().String(), serverConn.RemoteAddr().String(); got != want {
		t.Fatalf("remote address was not reset: %q. Expecting %q", got, want)
	}

	ctx.HijackSetNoResponse(true)
	ctx.NextRequest()
	if got := ctx.ConnRequestNum(); got != 2 {
		t.Fatalf("unexpected request number: %d. Expecting 2", got)
	}
	if ctx.HijackNoResponse() {
		t.Fatal("hijack no-response setting was carried over from the previous request")
	}
}

// The handler of the last request has returned by then, so nobody has slices of
// the bodies any more.
func TestRequestCtxNextRequestForgetsSlicesOfBodies(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	ctx.Init2(&readWriter{}, &testLogger{}, false)
	ctx.Request.SetBodyString("body")
	ctx.PostBody()
	ctx.SetContentType("text/plain")
	ctx.SetBodyString(strings.Repeat("text to compress;", 100))
	ctx.Response.Body()
	ctx.Response.WriteGzip(bufio.NewWriter(io.Discard)) //nolint:errcheck
	ctx.Response.Body()
	if ctx.Response.replacedBody == nil {
		t.Fatal("the buffer that the handler may still read wasn't set aside")
	}

	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.NextRequest()
	if ctx.Response.replacedBody != nil {
		t.Error("the buffer set aside for the last request is still there")
	}
	if ctx.Request.bodyExposed || ctx.Response.bodyExposed.Load() {
		t.Error("the bodies of the next request count as read by a handler that hasn't run")
	}
}

func TestRequestCtxNextRequestStreamWarning(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var logger testLogger
	ctx.Init2(&readWriter{}, &logger, false)
	t.Cleanup(ctx.Request.Reset)

	const requests = "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nhello" +
		"POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nworld"
	reader := bufio.NewReader(strings.NewReader(requests))
	for i, want := range []string{"hello", "world"} {
		if i > 0 {
			ctx.Request.Reset()
		}
		if err := ctx.Request.Header.Read(reader); err != nil {
			t.Fatalf("request %d: reading header: %v", i+1, err)
		}
		if err := ctx.Request.ContinueReadBodyStream(reader, 0); err != nil {
			t.Fatalf("request %d: reading streamed body: %v", i+1, err)
		}
		ctx.NextRequest()
		if got := string(ctx.Request.Body()); got != want {
			t.Fatalf("request %d: body = %q, want %q", i+1, got, want)
		}
	}

	const warning = "Request.Body() reads the entire stream into memory. " +
		"Use Request.BodyStream() or Request.BodyWriteTo() instead to avoid out-of-memory errors.\n"
	if got, want := logger.out, warning+warning; got != want {
		t.Fatalf("unexpected warnings: got %q, want %q", got, want)
	}
}

// Server.NoDefaultDate is for every response the server writes, also one
// that isn't the response the handler was given: one that Error or
// NotModified reset, a timeout's, one copied over it, and the answer to a
// request the server couldn't read. Server.NoDefaultContentType is for the
// message of a timeout too, which is the server's own.
func TestServerNoDefaultDateAndContentTypeOfEveryResponse(t *testing.T) {
	t.Parallel()

	// The handler under TimeoutHandler returns when the test is over.
	over := make(chan struct{})
	defer close(over)
	for _, tt := range []struct {
		name    string
		handler RequestHandler
		request string
		status  int
		// defaultContentType says that the response sets the default
		// Content-Type itself, as Error does.
		defaultContentType bool
	}{
		{name: "the handler's", status: StatusOK, handler: func(ctx *RequestCtx) { ctx.SetBodyString("body") }},
		{name: "Error", status: StatusBadRequest, defaultContentType: true, handler: func(ctx *RequestCtx) { ctx.Error("message", StatusBadRequest) }},
		{name: "NotModified", status: StatusNotModified, handler: func(ctx *RequestCtx) { ctx.NotModified() }},
		{name: "TimeoutError", status: StatusRequestTimeout, handler: func(ctx *RequestCtx) { ctx.TimeoutError("late") }},
		{
			name: "TimeoutHandler", status: StatusRequestTimeout,
			handler: TimeoutHandler(func(*RequestCtx) { <-over }, time.Millisecond, "timeout"),
		},
		{name: "a response copied over it", status: StatusOK, handler: func(ctx *RequestCtx) {
			var resp Response
			resp.Header.SetNoDefaultContentType(true)
			resp.SetBodyString("body")
			resp.CopyTo(&ctx.Response)
		}},
		{
			name: "a request that can't be read", status: StatusBadRequest, defaultContentType: true,
			request: "GET / HTTP/1.1\r\nHost : example.org\r\n\r\n",
			handler: func(*RequestCtx) {},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{Handler: tt.handler, NoDefaultDate: true, NoDefaultContentType: true}
			rw := &readWriter{}
			request := tt.request
			if request == "" {
				request = "GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n"
			}
			rw.r.WriteString(request)
			_ = s.ServeConn(rw)
			head, _, _ := strings.Cut(rw.w.String(), "\r\n\r\n")
			if !strings.HasPrefix(head, fmt.Sprintf("HTTP/1.1 %d ", tt.status)) {
				t.Fatalf("unexpected response: %q", head)
			}
			hasDate := strings.Contains(head, "\r\nDate:")
			hasContentType := strings.Contains(head, "\r\nContent-Type:")
			if hasDate || hasContentType != tt.defaultContentType {
				t.Fatalf("response header %q: a Date: %v, want none; a Content-Type: %v, want %v", head, hasDate, hasContentType, tt.defaultContentType)
			}
		})
	}
}

func TestServerTimeoutHandlerCleanup(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name                   string
		middlewareLast, retain bool
	}{
		{name: "handler returns last"},
		{name: "middleware returns last", middlewareLast: true},
		{name: "explicit timeout retains context", retain: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			unblockClose := make(chan struct{})
			if !tt.middlewareLast {
				close(unblockClose)
			}
			stream := &blockingCloseReader{closed: make(chan struct{})}
			var closes int
			const multipartBody = "--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"f\"\r\n\r\na\r\n--x--\r\n"
			form, err := multipart.NewReader(strings.NewReader(multipartBody), "x").ReadForm(0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := form.RemoveAll(); err != nil {
					t.Error(err)
				}
			})
			s := Server{Concurrency: 2}
			waitHandlers := func() {
				// Both slots become available after the handler finishes.
				ch := s.getConcurrencyCh()
				ch <- struct{}{}
				ch <- struct{}{}
				<-ch
				<-ch
			}
			inner := TimeoutHandler(func(ctx *RequestCtx) {
				ctx.Request.multipartForm = form
				ctx.SetUserValue("closer", &slowCloserValue{closeCalls: &closes, unblock: unblockClose})
				ctx.SetBodyStream(stream, -1)
				<-release
				if tt.retain {
					ctx.TimeoutError("retained")
				}
			}, time.Millisecond, "timeout")
			s.Handler = func(ctx *RequestCtx) {
				inner(ctx)
				if tt.middlewareLast {
					close(release)
					waitHandlers()
					if closes != 0 || !ctx.IsBodyStream() {
						t.Error("released resources while middleware was still using them")
					}
				}
			}
			rw := &readWriter{}
			rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
			serveErr := make(chan error, 1)
			go func() { serveErr <- s.ServeConn(rw) }()
			select {
			case err := <-serveErr:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				// A slow closer must not hold up the timeout response.
				if tt.middlewareLast {
					close(unblockClose)
				}
				t.Fatal("timeout response waited for user value cleanup")
			}
			verifyResponse(t, bufio.NewReader(&rw.w), StatusRequestTimeout, string(defaultContentType), "timeout")
			if !tt.middlewareLast {
				if closes != 0 {
					t.Fatal("released user value while inner handler was running")
				}
				close(release)
				waitHandlers()
			} else {
				close(unblockClose)
			}
			if tt.retain {
				select {
				case <-stream.closed:
					t.Fatal("closed the stream of a retained context")
				default:
				}
				if closes != 0 {
					t.Fatalf("user value closes = %d", closes)
				}
			} else {
				select {
				case <-stream.closed:
				case <-time.After(5 * time.Second):
					t.Fatal("stream was not closed")
				}
				if closes != 1 {
					t.Fatalf("user value closes = %d", closes)
				}
			}
			file, err := form.File["f"][0].Open()
			if err == nil {
				_ = file.Close()
				if !tt.retain {
					t.Error("multipart temp file still exists")
				}
			} else if tt.retain || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("opening multipart temp file: %v", err)
			}
		})
	}
}

type slowCloserValue struct {
	closeCalls *int
	unblock    chan struct{}
}

func (cv *slowCloserValue) Close() error {
	<-cv.unblock
	(*cv.closeCalls)++
	return nil
}

// countingCloser is a user value the server closes with its request.
type countingCloser struct{ closes *atomic.Int32 }

func (c countingCloser) Close() error {
	c.closes.Add(1)
	return nil
}

// panicOnCloseReader is a body stream whose Close panics.
type panicOnCloseReader struct{ io.Reader }

func (panicOnCloseReader) Close() error { panic("close boom") }

// panicOnCloseConn is a net.Conn body stream whose Close panics, and doesn't
// end a Read.
type panicOnCloseConn struct {
	net.Conn

	reading chan struct{}
}

func (c panicOnCloseConn) Read(p []byte) (int, error) {
	select {
	case <-c.reading:
	default:
		close(c.reading)
	}
	return c.Conn.Read(p)
}

func (panicOnCloseConn) Close() error { panic("close boom") }

// A body stream's Close that panics while its response is written fails that
// response, with ErrBodyStreamWritePanic. The response of a handler that
// timed out is never written, and its body stream is closed when the handler
// is done with its context: a panic there is recovered and logged as well,
// and the rest of what the context holds is still released. The request is
// served in a child process, which a panic nothing recovers ends.
func TestServerTimeoutHandlerCleanupRecoversClosePanic(t *testing.T) {
	for name, setBody := range map[string]func(ctx *RequestCtx){
		"a stream nothing read": func(ctx *RequestCtx) {
			ctx.SetBodyStream(panicOnCloseReader{strings.NewReader("late")}, -1)
		},
		// The Close panics without ending the Read the compressor is in,
		// and nothing else ends it: the compressor doesn't get to close the
		// stream itself, on a goroutine where nothing recovers.
		"a stream the compressor reads": func(ctx *RequestCtx) {
			body, _ := net.Pipe()
			reading := make(chan struct{})
			ctx.SetContentType("text/plain")
			ctx.SetBodyStream(panicOnCloseConn{Conn: body, reading: reading}, -1)
			ctx.Response.gzipBody(CompressDefaultCompression)
			// Compression starts with the first read.
			_, _ = ctx.Response.BodyStream().Read(nil)
			<-reading
		},
	} {
		t.Run(name, func(t *testing.T) {
			const child = "FASTHTTP_TEST_TIMEOUT_CLEANUP_CHILD"
			if os.Getenv(child) != t.Name() {
				t.Parallel()
				// Each element of the name is matched on its own.
				pattern := "^" + strings.ReplaceAll(regexp.QuoteMeta(t.Name()), "/", "$/^") + "$"
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run="+pattern, "-test.timeout=30s")
				cmd.Env = append(os.Environ(), child+"="+t.Name())
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("in a child process: %v\n%s", err, output)
				}
				return
			}
			logger := &testLogger{}
			release := make(chan struct{})
			var closes atomic.Int32
			s := Server{Logger: logger, Concurrency: 2}
			s.Handler = TimeoutHandler(func(ctx *RequestCtx) {
				ctx.SetUserValue("closer", countingCloser{closes: &closes})
				setBody(ctx)
				<-release
			}, 10*time.Millisecond, "timeout")
			rw := &readWriter{}
			rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
			if err := s.ServeConn(rw); err != nil {
				t.Fatal(err)
			}
			verifyResponse(t, bufio.NewReader(&rw.w), StatusRequestTimeout, string(defaultContentType), "timeout")
			close(release)
			logged := func() int {
				logger.lock.Lock()
				defer logger.lock.Unlock()
				return strings.Count(logger.out, "panic while writing body stream: close boom")
			}
			for deadline := time.Now().Add(testTimeout(5 * time.Second)); logged() == 0 || closes.Load() == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the panic of the body stream's Close was logged %d times and %d user values were closed, want one of each", logged(), closes.Load())
				}
			}
			if logged() != 1 || closes.Load() != 1 {
				t.Fatalf("the panic was logged %d times and %d user values were closed, want one of each", logged(), closes.Load())
			}
		})
	}
}

// closerFunc is a user value whose Close is the function.
type closerFunc func()

func (f closerFunc) Close() error {
	f()
	return nil
}

// readSignal says when its reader is first read.
type readSignal struct {
	io.Reader

	reading chan struct{}
}

func (r readSignal) Read(p []byte) (int, error) {
	select {
	case <-r.reading:
	default:
		close(r.reading)
	}
	return r.Reader.Read(p)
}

// lockedReader is a body stream that lets one of its Read and Close run at a
// time, as a stream may whose storage can't be used by both: its Close waits
// for a Read that is in progress.
type lockedReader struct {
	mu sync.Mutex
	r  io.ReadCloser
}

func (r *lockedReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Read(p)
}

func (r *lockedReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Close()
}

// The Read a compressor waits in may be one that only a user value ends: the
// writer of a pipe that the body stream, with something in front of it,
// reads. The stream may have no Close at all, or one that waits for the
// Read. The cleanup closes the user values before it closes the response,
// where it would wait for itself, and the handler's place under
// TimeoutHandler comes back.
func TestServerTimeoutHandlerCleanupClosesTheUserValueACompressorWaitsFor(t *testing.T) {
	t.Parallel()

	for name, wrap := range map[string]func(pipe *io.PipeReader, reading chan struct{}) io.Reader{
		"a stream without a Close": func(pipe *io.PipeReader, reading chan struct{}) io.Reader {
			return io.MultiReader(strings.NewReader("a chunk for the compressor"), readSignal{pipe, reading})
		},
		"a stream whose Close waits for its Read": func(pipe *io.PipeReader, reading chan struct{}) io.Reader {
			return &lockedReader{r: struct {
				io.Reader
				io.Closer
			}{readSignal{pipe, reading}, pipe}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			pipeReader, pipeWriter := io.Pipe()
			reading, release := make(chan struct{}), make(chan struct{})
			s := Server{Concurrency: 1}
			s.Handler = TimeoutHandler(func(ctx *RequestCtx) {
				ctx.SetUserValue("writer", pipeWriter)
				ctx.SetContentType("text/plain")
				ctx.SetBodyStream(wrap(pipeReader, reading), -1)
				ctx.Response.gzipBody(CompressDefaultCompression)
				_, _ = ctx.Response.BodyStream().Read(nil)
				<-reading
				<-release
			}, 10*time.Millisecond, "timeout")
			rw := &readWriter{}
			rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
			if err := s.ServeConn(rw); err != nil {
				t.Fatal(err)
			}
			verifyResponse(t, bufio.NewReader(&rw.w), StatusRequestTimeout, string(defaultContentType), "timeout")
			close(release)
			slots := s.getConcurrencyCh()
			free := func() bool {
				select {
				case slots <- struct{}{}:
					<-slots
					return true
				default:
					return false
				}
			}
			for deadline := time.Now().Add(testTimeout(5 * time.Second)); !free(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					// Let the handler's goroutine go.
					_ = pipeWriter.Close()
					t.Fatal("the cleanup waits for a compressor that waits for a user value: the handler's place didn't come back")
				}
			}
		})
	}
}

// heldConn is a net.Conn body stream whose Close ends a Read, and whose
// CloseWithError, which the compressor calls once it has read the stream for
// the last time, returns when a user value has been closed.
type heldConn struct {
	net.Conn

	released chan struct{}
}

func (c *heldConn) CloseWithError(error) error {
	<-c.released
	return nil
}

// What the compressor closes the stream with may wait for a user value as
// well. The cleanup closes the user values first and waits for nothing the
// compressor does, and the handler's place under TimeoutHandler comes back.
func TestServerTimeoutHandlerCleanupDoesNotWaitForTheCompressorsClose(t *testing.T) {
	t.Parallel()

	streamConn, peer := net.Pipe()
	defer peer.Close()
	released := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(released) })
	release := make(chan struct{})
	s := Server{Concurrency: 1}
	s.Handler = TimeoutHandler(func(ctx *RequestCtx) {
		ctx.SetUserValue("resource", closerFunc(releaseOnce))
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(&heldConn{Conn: streamConn, released: released}, -1)
		ctx.Response.gzipBody(CompressDefaultCompression)
		// Compression starts with the first read.
		_, _ = ctx.Response.BodyStream().Read(nil)
		<-release
	}, 10*time.Millisecond, "timeout")
	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatal(err)
	}
	verifyResponse(t, bufio.NewReader(&rw.w), StatusRequestTimeout, string(defaultContentType), "timeout")
	close(release)
	slots := s.getConcurrencyCh()
	free := func() bool {
		select {
		case slots <- struct{}{}:
			<-slots
			return true
		default:
			return false
		}
	}
	for deadline := time.Now().Add(testTimeout(5 * time.Second)); !free(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			// Let the handler's goroutine go.
			releaseOnce()
			t.Fatal("the cleanup waits for the compressor's Close of the stream, which waits for a user value: the handler's place didn't come back")
		}
	}
}

func TestTimeoutHandlerNested(t *testing.T) {
	t.Parallel()

	serverDateOnce.Do(updateServerDate) // Its refresh goroutine must not start inside a bubble.
	const ms = time.Millisecond
	for _, tt := range []struct {
		name         string
		outer, inner time.Duration
		before       time.Duration // Until the first call of the inner handler.
		work         time.Duration // How long each call works.
		calls        int
		want         string // The path of the request if empty.
	}{
		{name: "no timeout", outer: time.Minute, inner: time.Minute, work: ms, calls: 1},
		{name: "sequential", outer: time.Minute, inner: time.Minute, work: ms, calls: 2},
		{name: "inner expires", outer: time.Minute, inner: 10 * ms, work: 15 * ms, calls: 1, want: "inner"},
		{name: "outer expires", outer: 10 * ms, inner: time.Minute, work: 15 * ms, calls: 1, want: "outer"},
		{name: "inner expires before outer", outer: 15 * ms, inner: 10 * ms, work: 40 * ms, calls: 2, want: "inner"},
		{name: "outer expires before inner", outer: 10 * ms, inner: 15 * ms, work: 40 * ms, calls: 1, want: "outer"},
		{name: "inner starts after outer expired", outer: 10 * ms, inner: 10 * ms, before: 20 * ms, work: 15 * ms, calls: 2, want: "outer"},
		// The first call signals its completion while the second one waits.
		{name: "sequential without outer", inner: 10 * ms, work: 15 * ms, calls: 2, want: "inner"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var finished atomic.Int32
				inner := TimeoutHandler(func(*RequestCtx) { time.Sleep(tt.work) }, tt.inner, "inner")
				s := &Server{Concurrency: 16}
				s.Handler = TimeoutHandler(func(ctx *RequestCtx) {
					path := string(ctx.Path())
					time.Sleep(tt.before)
					for range tt.calls {
						start := time.Now()
						inner(ctx)
						if d, want := time.Since(start), min(tt.inner, tt.work); d != want {
							t.Errorf("the inner handler returned after %v, want %v", d, want)
						}
					}
					ctx.SetBodyString(path)
					finished.Add(1)
				}, tt.outer, "outer")

				rw := &readWriter{}
				rw.r.WriteString("GET /1 HTTP/1.1\r\nHost: a\r\n\r\nGET /2 HTTP/1.1\r\nHost: a\r\n\r\n")
				if err := s.ServeConn(rw); err != nil {
					t.Error(err)
				}
				br := bufio.NewReader(&rw.w)
				for _, want := range []string{"/1", "/2"} {
					if tt.want != "" {
						want = tt.want
					}
					var resp Response
					if err := resp.Read(br); err != nil {
						t.Error(err)
					} else if string(resp.Body()) != want {
						t.Errorf("got response %q, want %q", resp.Body(), want)
					}
				}

				time.Sleep(time.Hour) // Every handler finishes or times out.
				if n := finished.Load(); n != 2 {
					t.Errorf("%d outer handlers finished, want 2", n)
				}
				if n := len(s.getConcurrencyCh()); n != 0 {
					t.Errorf("%d concurrency slots still in use", n)
				}
			})
		})
	}
}

func TestTimeoutHandlerKeepsExplicitTimeoutError(t *testing.T) {
	t.Parallel()

	serverDateOnce.Do(updateServerDate) // Its refresh goroutine must not start inside a bubble.
	synctest.Test(t, func(t *testing.T) {
		s := &Server{
			Handler: TimeoutWithCodeHandler(func(ctx *RequestCtx) {
				ctx.TimeoutErrorWithCode("explicit", StatusServiceUnavailable)
				time.Sleep(time.Minute)
			}, time.Second, "wrapper", StatusGatewayTimeout),
		}

		rw := &readWriter{}
		rw.r.WriteString("GET / HTTP/1.1\r\nHost: a\r\n\r\n")
		start := time.Now()
		if err := s.ServeConn(rw); err != nil {
			t.Error(err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("the response took %v, want the timeout of %v", d, time.Second)
		}
		time.Sleep(time.Minute) // The handler returns.
		verifyResponse(t, bufio.NewReader(&rw.w), StatusServiceUnavailable, string(defaultContentType), "explicit")
	})
}

func TestTimeoutHandlerSuccess(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	h := func(ctx *RequestCtx) {
		if string(ctx.Path()) == "/" {
			ctx.Success("aaa/bbb", []byte("real response"))
		}
	}
	s := &Server{
		Handler: TimeoutHandler(h, 10*time.Second, "timeout!!!"),
	}
	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	concurrency := 20
	clientCh := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			conn, err := ln.Dial()
			if err != nil {
				t.Errorf("unexpected error: %v", err)

				return
			}
			if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			br := bufio.NewReader(conn)
			verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
			clientCh <- struct{}{}
		}()
	}

	for range concurrency {
		select {
		case <-clientCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("timeout")
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestTimeoutHandlerTimeout(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	readyCh := make(chan struct{})
	doneCh := make(chan struct{})
	h := func(ctx *RequestCtx) {
		ctx.Success("aaa/bbb", []byte("real response"))
		<-readyCh
		doneCh <- struct{}{}
	}
	s := &Server{
		Handler: TimeoutHandler(h, 20*time.Millisecond, "timeout!!!"),
	}
	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	concurrency := 20
	clientCh := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			conn, err := ln.Dial()
			if err != nil {
				t.Errorf("unexpected error: %v", err)

				return
			}
			if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			br := bufio.NewReader(conn)
			verifyResponse(t, br, StatusRequestTimeout, string(defaultContentType), "timeout!!!")
			clientCh <- struct{}{}
		}()
	}

	for range concurrency {
		select {
		case <-clientCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("timeout")
		}
	}

	close(readyCh)
	for range concurrency {
		select {
		case <-doneCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("timeout")
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestTimeoutHandlerSetProtocolRace(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		proto        string
		handlerProto string
		keepAlive    bool
	}{
		// TimeoutHandler returns while h keeps running on its own goroutine,
		// so the request version used for the timeout response must be read
		// before the handler is called instead of after it returns.
		{proto: "HTTP/1.0", handlerProto: "HTTP/1.1", keepAlive: true},
		{proto: "HTTP/1.1", handlerProto: "HTTP/1.0", keepAlive: false},
	} {
		release := make(chan struct{})
		done := make(chan struct{})
		h := func(ctx *RequestCtx) {
			ctx.Request.Header.SetProtocol(tc.handlerProto)
			<-release
			close(done)
		}

		ln := fasthttputil.NewInmemoryListener()
		s := &Server{
			Handler: TimeoutHandler(h, 20*time.Millisecond, "timeout"),
		}
		serverCh := make(chan struct{})
		go func() {
			if err := s.Serve(ln); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			close(serverCh)
		}()

		conn, err := ln.Dial()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err = conn.Write([]byte("GET / " + tc.proto + "\r\nHost: example.com\r\nConnection: keep-alive\r\n\r\n")); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		br := bufio.NewReader(conn)
		resp := verifyResponse(t, br, StatusRequestTimeout, string(defaultContentType), "timeout")
		if keepAlive := bytes.Equal(resp.Header.Peek(HeaderConnection), strKeepAlive); keepAlive != tc.keepAlive {
			t.Fatalf("%s: keep-alive header=%v, expecting %v, got:\n%s", tc.proto, keepAlive, tc.keepAlive, resp.Header.String())
		}
		if err = conn.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Let the handler goroutine finish only after the response was read.
		close(release)
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timeout")
		}

		if err = ln.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		select {
		case <-serverCh:
		case <-time.After(time.Second):
			t.Fatal("timeout")
		}
	}
}

func TestTimeoutHandlerTimeoutReuse(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	h := func(ctx *RequestCtx) {
		if string(ctx.Path()) == "/timeout" {
			time.Sleep(time.Second)
		}
		ctx.SetBodyString("ok")
	}
	s := &Server{
		Handler: TimeoutHandler(h, 500*time.Millisecond, "timeout!!!"),
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	br := bufio.NewReader(conn)
	if _, err = conn.Write([]byte("GET /timeout HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	verifyResponse(t, br, StatusRequestTimeout, string(defaultContentType), "timeout!!!")

	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	verifyResponse(t, br, StatusOK, string(defaultContentType), "ok")

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTimeoutHandlerKeepsRequestTime(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	idleCh := make(chan int64, 4)
	connTimeCh := make(chan time.Time, 4)
	h := func(ctx *RequestCtx) {
		if string(ctx.Path()) == "/timeout" {
			time.Sleep(time.Second)
		} else {
			connTimeCh <- ctx.ConnTime()
		}
		ctx.SetBodyString("ok")
	}
	var s *Server
	s = &Server{
		Handler: TimeoutHandler(h, 50*time.Millisecond, "timeout!!!"),
		ConnState: func(c net.Conn, state ConnState) {
			if state != StateIdle {
				return
			}
			s.idleConnsMu.Lock()
			idleCh <- s.idleConns[c].Load()
			s.idleConnsMu.Unlock()
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	br := bufio.NewReader(conn)
	if _, err = conn.Write([]byte("GET /timeout HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	verifyResponse(t, br, StatusRequestTimeout, string(defaultContentType), "timeout!!!")

	if idle := <-idleCh; time.Since(time.Unix(idle, 0)) > time.Minute {
		t.Fatalf("unexpected idle timestamp after a timeout: %v", time.Unix(idle, 0))
	}

	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	verifyResponse(t, br, StatusOK, string(defaultContentType), "ok")

	if connTime := <-connTimeCh; time.Since(connTime) > time.Minute {
		t.Fatalf("unexpected connection time after a timeout: %v", connTime)
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestServerLazyRequestTime(t *testing.T) {
	t.Parallel()

	var first, second time.Time
	idleCh := make(chan int64, 1)
	var s *Server
	s = &Server{
		LazyRequestTime: true,
		Handler: func(ctx *RequestCtx) {
			first = ctx.Time()
			second = ctx.Time()
			ctx.SetBodyString("ok")
		},
		ConnState: func(c net.Conn, state ConnState) {
			if state != StateIdle {
				return
			}
			s.idleConnsMu.Lock()
			idleCh <- s.idleConns[c].Load()
			s.idleConnsMu.Unlock()
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if d := time.Since(first); d < 0 || d > time.Minute {
		t.Fatalf("unexpected request time: %v", first)
	}
	if !second.Equal(first) {
		t.Fatalf("request time changed between calls: %v and %v", first, second)
	}
	if idle := <-idleCh; time.Since(time.Unix(idle, 0)) > time.Minute {
		t.Fatalf("unexpected idle timestamp: %v", time.Unix(idle, 0))
	}

	var bare RequestCtx
	if !bare.Time().IsZero() {
		t.Fatalf("a ctx without a server read the clock: %v", bare.Time())
	}
}

func TestServerConnStateSeesIdleMarkers(t *testing.T) {
	t.Parallel()

	activeCh := make(chan int64, 1)
	idleCh := make(chan int64, 1)

	var s *Server
	s = &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Success("text/plain", []byte("OK"))
		},
		ConnState: func(c net.Conn, state ConnState) {
			switch state {
			case StateActive:
				s.idleConnsMu.Lock()
				idleConnTime := s.idleConns[c]
				activeCh <- idleConnTime.Load()
				s.idleConnsMu.Unlock()
			case StateIdle:
				s.idleConnsMu.Lock()
				idleConnTime := s.idleConns[c]
				idleCh <- idleConnTime.Load()
				s.idleConnsMu.Unlock()
			}
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from ServeConn: %v", err)
	}

	select {
	case active := <-activeCh:
		if active != 0 {
			t.Fatalf("unexpected active marker: %d. Expecting 0", active)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for active state")
	}

	select {
	case idle := <-idleCh:
		if idle == 0 {
			t.Fatalf("unexpected idle marker: %d. Expecting non-zero", idle)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for idle state")
	}
}

func TestRequestCtxIDKeepsRequestNumberInItsField(t *testing.T) {
	for _, tc := range []struct {
		name               string
		connID, requestNum uint64
		otherConnID        uint64
	}{
		{"one past the field", 0, 1 << 32, 1},
		{"twice past the field", 5, 2 << 32, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var overflowed, other RequestCtx
			overflowed.connID = tc.connID
			overflowed.connRequestNum = tc.requestNum
			other.connID = tc.otherConnID

			if overflowed.ID() == other.ID() {
				t.Fatalf("connection %d request %d has the same ID as connection %d request 0: %#016x",
					tc.connID, tc.requestNum, tc.otherConnID, other.ID())
			}
			if got := overflowed.ID() >> 32; got != tc.connID {
				t.Fatalf("connection field = %d, want %d", got, tc.connID)
			}
		})
	}
}

func TestServerShutdownClosesConnectionThatSentNothing(t *testing.T) {
	t.Parallel()

	// Shutdown closes the connection under its serving goroutine, which must
	// neither answer nor log the failed read, through a per-IP wrapper too.
	for _, tc := range []struct {
		name  string
		perIP int
	}{{"plain", 0}, {"perIP", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			logs := &testLogger{}
			closed := make(chan struct{})
			server := &Server{
				Handler:       func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
				MaxConnsPerIP: tc.perIP,
				Logger:        logs,
				ConnState: func(_ net.Conn, st ConnState) {
					if st == StateClosed {
						close(closed)
					}
				},
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listening: %v", err)
			}
			served := make(chan error, 1)
			go func() { served <- server.Serve(listener) }()

			conn, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatalf("dialing: %v", err)
			}
			defer conn.Close()
			// The peer connects and then says nothing at all. Serve counts it as
			// closeable once the accept-time grace has passed, so Shutdown must not
			// wait on it forever.
			time.Sleep(testTimeout(100 * time.Millisecond))

			stopped := make(chan error, 1)
			go func() { stopped <- server.Shutdown() }()
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatalf("Shutdown() error: %v", err)
				}
			case <-time.After(testTimeout(30 * time.Second)):
				t.Fatal("Shutdown() did not return for a connection that sent nothing")
			}
			if err := <-served; err != nil {
				t.Fatalf("Serve() error: %v", err)
			}
			// The server logs, if at all, before it reports the connection closed.
			<-closed
			if logs.out != "" {
				t.Fatalf("server log = %q, want nothing", logs.out)
			}
		})
	}
}

func TestServerShutdownClosesStalledTLSHandshake(t *testing.T) {
	t.Parallel()

	for _, readTimeout := range []time.Duration{0, 10 * time.Second} {
		t.Run(readTimeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client := net.Pipe()
				defer client.Close()
				ln := newOneConnListener(tls.Server(server, &tls.Config{}))
				logs := &testLogger{}
				s := Server{
					// Let the worker pool's cleaner exit within the shutdown grace period.
					MaxIdleWorkerDuration: time.Second,
					ReadTimeout:           readTimeout,
					Logger:                logs,
				}
				served := make(chan error, 1)
				// Start partway through a second to exercise deadline rounding.
				time.Sleep(900 * time.Millisecond)
				go func() { served <- s.Serve(ln) }()
				synctest.Wait() // The server is waiting for the ClientHello.

				ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
				defer cancel()
				start := time.Now()
				if err := s.ShutdownWithContext(ctx); err != nil {
					t.Fatal(err)
				}
				// The grace period is measured in whole Unix seconds.
				if time.Now().Unix()-start.Unix() < 5 {
					t.Fatalf("shutdown closed the connection after %v, before the grace period expired", time.Since(start))
				}
				if err := <-served; err != nil {
					t.Fatal(err)
				}
				synctest.Wait() // The worker logs after it stops counting the connection as open.
				if logs.out != "" {
					t.Fatalf("server log = %q, want nothing", logs.out)
				}
			})
		})
	}
}

// A peer that sends garbage gets its 400 on a connection that went active.
func TestServerConnStateActiveOnMalformedRequest(t *testing.T) {
	var mu sync.Mutex
	var states []string
	s := &Server{
		Handler:   func(*RequestCtx) {},
		ConnState: func(_ net.Conn, st ConnState) { mu.Lock(); states = append(states, st.String()); mu.Unlock() },
	}
	ln := fasthttputil.NewInmemoryListener()
	serveDone := make(chan struct{})
	go func() { defer close(serveDone); _ = s.Serve(ln) }()
	defer func() { _ = ln.Close(); <-serveDone }()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("GARBAGE NOSPACE\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(c); !bytes.Contains(b, []byte("400")) {
		t.Fatalf("response %q, want a 400", b)
	}
	_ = c.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := strings.Join(states, ",")
		mu.Unlock()
		if got == "new,active,closed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("states = %q, want new,active,closed", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Shutdown must not reclaim a keep-alive connection whose next request has
// started arriving: the connection is active from its first byte.
func TestServerShutdownWaitsForPartialKeepAliveRequest(t *testing.T) {
	active := make(chan struct{}, 4)
	s := &Server{
		Handler: func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
		ConnState: func(_ net.Conn, st ConnState) {
			if st == StateActive {
				active <- struct{}{}
			}
		},
	}
	ln := fasthttputil.NewInmemoryListener()
	served := make(chan error, 1)
	go func() { served <- s.Serve(ln) }()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	if _, err := c.Write([]byte("GET /1 HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	<-active
	var first Response
	if err := first.Read(br); err != nil {
		t.Fatalf("first response: %v", err)
	}

	// Start the second request but hold back its final CRLF.
	if _, err := c.Write([]byte("GET /2 HTTP/1.1\r\nHost: a\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-active:
	case <-time.After(time.Second):
		t.Fatal("connection did not go active on the first byte of a partial request")
	}

	stopped := make(chan error, 1)
	go func() { stopped <- s.Shutdown() }()
	// Give Shutdown a sweep over the idle connections before completing the request.
	time.Sleep(testTimeout(50 * time.Millisecond))
	if _, err := c.Write([]byte("\r\n")); err != nil {
		t.Fatal(err)
	}
	var second Response
	if err := second.Read(br); err != nil {
		t.Fatalf("second response after Shutdown began: %v", err)
	}
	if second.StatusCode() != StatusOK {
		t.Fatalf("second response status = %d, want 200", second.StatusCode())
	}
	if err := <-stopped; err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
}

// Shutdown may close an idle keep-alive connection just as its next request
// is read. That request must go unhandled, silently, since its response could
// no longer reach the client.
func TestServerShutdownDoesNotHandleRequestOnConnectionItClosed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name              string
		reduceMemoryUsage bool
	}{{"plain", false}, {"ReduceMemoryUsage", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handled := make(chan string, 2)
			logs := &testLogger{}
			closed := make(chan struct{})
			s := &Server{
				Handler: func(ctx *RequestCtx) {
					handled <- string(ctx.Path())
					ctx.SetBodyString("ok")
				},
				ReduceMemoryUsage: tc.reduceMemoryUsage,
				Logger:            logs,
				ConnState: func(_ net.Conn, st ConnState) {
					if st == StateClosed {
						close(closed)
					}
				},
			}
			conn := newNextRequestOnCloseConn("GET /1 HTTP/1.1\r\nHost: a\r\n\r\n", "GET /2 HTTP/1.1\r\nHost: a\r\n\r\n")
			served := make(chan error, 1)
			go func() { served <- s.Serve(newOneConnListener(conn)) }()

			// The first request is served and the connection waits, idle, for the next.
			<-conn.waitingForNextRequest

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout(5*time.Second))
			defer cancel()
			if err := s.ShutdownWithContext(ctx); err != nil {
				t.Fatalf("ShutdownWithContext() error: %v", err)
			}
			if err := <-served; err != nil {
				t.Fatalf("Serve() error: %v", err)
			}
			// The server logs, if at all, before it reports the connection closed.
			<-closed
			if path := <-handled; path != "/1" {
				t.Fatalf("handler saw %q first, want /1", path)
			}
			select {
			case path := <-handled:
				t.Fatalf("handler saw %q, read on a connection Shutdown closed", path)
			default:
			}
			if logs.out != "" {
				t.Fatalf("server log = %q, want nothing", logs.out)
			}
		})
	}
}

// nextRequestOnCloseConn hands over its first request at once and holds the
// next one back until Close: the server reads it just as Shutdown closes the
// connection.
type nextRequestOnCloseConn struct {
	*writeFailsAfterCloseReadWriter

	nextRequest           []byte
	waitingForNextRequest chan struct{}
}

func newNextRequestOnCloseConn(firstRequest, nextRequest string) *nextRequestOnCloseConn {
	c := &nextRequestOnCloseConn{
		writeFailsAfterCloseReadWriter: newWriteFailsAfterCloseReadWriter(),
		nextRequest:                    []byte(nextRequest),
		waitingForNextRequest:          make(chan struct{}),
	}
	c.r.WriteString(firstRequest)
	return c
}

func (c *nextRequestOnCloseConn) Read(b []byte) (int, error) {
	if c.r.Len() == 0 && c.nextRequest != nil {
		close(c.waitingForNextRequest)
		<-c.closed
		c.r.Write(c.nextRequest)
		c.nextRequest = nil
	}
	return c.r.Read(b)
}

// writeFailsAfterCloseReadWriter fails writes with net.ErrClosed once it is
// closed, as a net.Conn does.
type writeFailsAfterCloseReadWriter struct {
	readWriter

	closed    chan struct{}
	closeOnce sync.Once
}

func newWriteFailsAfterCloseReadWriter() *writeFailsAfterCloseReadWriter {
	return &writeFailsAfterCloseReadWriter{closed: make(chan struct{})}
}

func (rw *writeFailsAfterCloseReadWriter) Write(b []byte) (int, error) {
	select {
	case <-rw.closed:
		return 0, net.ErrClosed
	default:
		return rw.readWriter.Write(b)
	}
}

func (rw *writeFailsAfterCloseReadWriter) Close() error {
	rw.closeOnce.Do(func() { close(rw.closed) })
	return nil
}

// oneConnListener accepts conn once and then waits to be closed.
type oneConnListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newOneConnListener(conn net.Conn) *oneConnListener {
	ln := &oneConnListener{
		conns:  make(chan net.Conn, 1),
		closed: make(chan struct{}),
	}
	ln.conns <- conn
	return ln
}

func (ln *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-ln.conns:
		return c, nil
	case <-ln.closed:
		return nil, net.ErrClosed
	}
}

func (ln *oneConnListener) Close() error {
	ln.closeOnce.Do(func() { close(ln.closed) })
	return nil
}

func (ln *oneConnListener) Addr() net.Addr {
	return zeroTCPAddr
}

// A pipelined request's response waits in the writer to go out with the next
// one's. Shutdown must not lose it: the loop ending on stop must flush it, and
// the sweep must not close the connection as idle while it waits.
func TestServerShutdownDeliversPipelinedResponse(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		sweepIdleConns bool
	}{{"flush", false}, {"sweep", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var s *Server
			s = &Server{
				Handler: func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
				ConnState: func(_ net.Conn, st ConnState) {
					// Once the first response is written, do what ShutdownWithContext
					// would: set stop, then sweep the idle connections.
					if st == StateIdle {
						s.stop.Store(1)
						if tc.sweepIdleConns {
							s.closeIdleConns()
						}
					}
				},
			}
			rw := newWriteFailsAfterCloseReadWriter()
			rw.r.WriteString("GET /1 HTTP/1.1\r\nHost: a\r\n\r\nGET /2 HTTP/1.1\r\nHost: a\r\n\r\n")

			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("ServeConn() error: %v", err)
			}
			verifyResponse(t, bufio.NewReader(&rw.w), StatusOK, string(defaultContentType), "ok")
		})
	}
}

// Shutdown must not wait forever on a connection that started its first
// request and then stalled: unlike a keep-alive connection (see
// TestServerShutdownWaitsForPartialKeepAliveRequest) it keeps the
// accept-time grace, after which Shutdown closes it, through a per-IP
// wrapper too. Without a ReadTimeout such a connection used to stay active
// forever and ShutdownWithContext always hit its context deadline.
func TestServerShutdownClosesConnectionWithStalledFirstRequest(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		perIP int
	}{{"plain", 0}, {"perIP", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			logs := &testLogger{}
			closed := make(chan struct{})
			active := make(chan struct{}, 1)
			server := &Server{
				Handler:       func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
				MaxConnsPerIP: tc.perIP,
				Logger:        logs,
				ConnState: func(_ net.Conn, st ConnState) {
					if st == StateActive {
						select {
						case active <- struct{}{}:
						default:
						}
					}
					if st == StateClosed {
						close(closed)
					}
				},
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listening: %v", err)
			}
			served := make(chan error, 1)
			go func() { served <- server.Serve(listener) }()

			conn, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatalf("dialing: %v", err)
			}
			defer conn.Close()
			// The peer starts a request and then says nothing more.
			if _, err := conn.Write([]byte("G")); err != nil {
				t.Fatalf("writing: %v", err)
			}
			// Wait until the server has accepted the connection and marked it
			// active. Sleeping here is racy: the client can write before the
			// server accepts, and shutdown then closes the listener before any
			// connection can reach StateClosed, hanging the wait below.
			select {
			case <-active:
			case <-time.After(testTimeout(10 * time.Second)):
				t.Fatal("connection did not go active after writing the first byte of a request")
			}

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout(30*time.Second))
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- server.ShutdownWithContext(ctx) }()
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatalf("ShutdownWithContext() error: %v", err)
				}
			case <-time.After(testTimeout(30 * time.Second)):
				t.Fatal("ShutdownWithContext() did not return for a connection with a stalled first request")
			}
			if err := <-served; err != nil {
				t.Fatalf("Serve() error: %v", err)
			}
			// The server logs, if at all, before it reports the connection closed.
			<-closed
			if logs.out != "" {
				t.Fatalf("server log = %q, want nothing", logs.out)
			}
		})
	}
}

// A first request that completes while Shutdown is in progress is still
// served: the connection is only closed if it is still being read once the
// accept-time grace has passed, and the handler protects it while it runs.
func TestServerShutdownServesFirstRequestCompletedDuringShutdown(t *testing.T) {
	active := make(chan struct{}, 4)
	s := &Server{
		Handler: func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
		ConnState: func(_ net.Conn, st ConnState) {
			if st == StateActive {
				active <- struct{}{}
			}
		},
	}
	ln := fasthttputil.NewInmemoryListener()
	served := make(chan error, 1)
	go func() { served <- s.Serve(ln) }()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)

	// Start the first request but hold back its final CRLF.
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-active:
	case <-time.After(time.Second):
		t.Fatal("connection did not go active on the first byte of a partial request")
	}

	stopped := make(chan error, 1)
	go func() { stopped <- s.Shutdown() }()
	// Give Shutdown a sweep over the idle connections before completing the request.
	time.Sleep(testTimeout(50 * time.Millisecond))
	if _, err := c.Write([]byte("\r\n")); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("response after Shutdown began: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("response status = %d, want 200", resp.StatusCode())
	}
	if err := <-stopped; err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
}

// The accept-time grace applies to unfinished headers, not to body reads:
// a first request whose headers are fully read but whose body is still
// arriving must not be cut off by Shutdown once the grace passes. The
// upload below keeps making progress past the grace (one byte every
// 500ms, about 6.5s in total) and completes, like it does on a server
// that is not shutting down and with net/http.
func TestServerShutdownWaitsForFirstRequestBodyUpload(t *testing.T) {
	t.Parallel()

	const body = "0123456789abc" // 13 bytes at one per 500ms: ~6.5s > 5s grace
	received := make(chan string, 1)
	headerReceived := make(chan struct{}, 1)
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			received <- string(ctx.PostBody())
			ctx.SetBodyString("done")
		},
		HeaderReceived: func(header *RequestHeader) RequestConfig {
			select {
			case headerReceived <- struct{}{}:
			default:
			}
			return RequestConfig{}
		},
		ReadTimeout: 30 * time.Second,
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dialing: %v", err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout(20 * time.Second))); err != nil {
		t.Fatalf("setting read deadline: %v", err)
	}
	br := bufio.NewReader(conn)

	// Send the complete headers and the first body byte, then keep the
	// upload going past the accept-time grace.
	if _, err := conn.Write([]byte("POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 13\r\n\r\n")); err != nil {
		t.Fatalf("writing headers: %v", err)
	}

	// Wait until the server has received the headers: the client can
	// finish writing them while the connection is still waiting to be
	// accepted, and starting shutdown first can close the listener
	// before the server starts reading the upload.
	select {
	case <-headerReceived:
	case <-time.After(testTimeout(20 * time.Second)):
		t.Fatal("server did not receive the request headers")
	}

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout(30*time.Second))
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- s.ShutdownWithContext(ctx) }()

	for i := range len(body) {
		if _, err := conn.Write([]byte{body[i]}); err != nil {
			t.Fatalf("writing body byte %d during shutdown: %v", i, err)
		}
		if i+1 < len(body) {
			time.Sleep(500 * time.Millisecond)
		}
	}

	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("response to the upload: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("response status = %d, want %d", resp.StatusCode(), StatusOK)
	}
	if got := string(resp.Body()); got != "done" {
		t.Fatalf("response body = %q, want %q", got, "done")
	}
	select {
	case got := <-received:
		if got != body {
			t.Fatalf("handler received body %q, want %q", got, body)
		}
	default:
		t.Fatal("handler did not receive the uploaded body")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("ShutdownWithContext() error: %v", err)
		}
	case <-time.After(testTimeout(20 * time.Second)):
		t.Fatal("ShutdownWithContext() did not return after the upload completed")
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
}

// The first byte makes the connection active before the hook runs. A
// stalled header is still subject to the original grace period afterwards.
func TestServerFirstHeaderGraceAcrossStateActive(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		conn := newNextRequestOnCloseConn("GET / HTTP/1.1\r\nHost: a\r\n", "\r\n")
		s := &Server{
			// Keep the date updater out of the test if the handler runs.
			NoDefaultDate: true,
			Handler: func(*RequestCtx) {
				t.Error("handled a request after Shutdown claimed its connection")
			},
		}
		s.ConnState = func(_ net.Conn, state ConnState) {
			if state != StateActive {
				return
			}
			time.Sleep(6 * time.Second)
			s.closeIdleConns()
			select {
			case <-conn.closed:
				t.Error("closed the connection during StateActive")
			default:
			}
		}

		served := make(chan error, 1)
		go func() { served <- s.ServeConn(conn) }()
		select {
		case <-conn.waitingForNextRequest:
		case err := <-served:
			t.Fatalf("connection ended before the first header read: %v", err)
		}

		// The original grace period has passed. Close supplies the final
		// CRLF, so the header can still parse successfully.
		s.closeIdleConns()
		select {
		case <-conn.closed:
		default:
			t.Error("first header read started a new grace period")
			_ = conn.Close()
		}
		if err := <-served; err != nil {
			t.Fatal(err)
		}
	})
}

// If Shutdown claims and closes a connection while its first request is
// still being read, the serving goroutine must not call the handler for
// that request afterwards: the client already saw the connection close,
// so a handler run could only fail writing the response.
//
// The first header arrives at once, minus its final CRLF, so the serving
// goroutine is blocked reading the headers when Shutdown closes the
// connection; the close delivers the CRLF, so the headers then parse
// successfully. Unlike gating the first Read, this exercises the claim
// check after a successful header read.
func TestServerShutdownDoesNotCallHandlerForClaimedFirstRequest(t *testing.T) {
	t.Parallel()

	handled := make(chan struct{}, 1)
	logs := &testLogger{}
	closed := make(chan struct{})
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			handled <- struct{}{}
			ctx.SetBodyString("ok")
		},
		Logger: logs,
		ConnState: func(_ net.Conn, st ConnState) {
			if st == StateClosed {
				close(closed)
			}
		},
	}
	conn := newNextRequestOnCloseConn("GET / HTTP/1.1\r\nHost: a\r\n", "\r\n")
	served := make(chan error, 1)
	go func() { served <- s.Serve(newOneConnListener(conn)) }()

	// The serving goroutine is now blocked in the first header read.
	<-conn.waitingForNextRequest

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout(30*time.Second))
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- s.ShutdownWithContext(ctx) }()

	// Shutdown claims and closes the connection once the accept-time
	// grace passes; the close delivers the final CRLF, so the headers
	// parse successfully, but the handler must not run for them.
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("ShutdownWithContext() error: %v", err)
		}
	case <-time.After(testTimeout(30 * time.Second)):
		t.Fatal("ShutdownWithContext() did not return")
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
	// The server logs, if at all, before it reports the connection closed.
	<-closed
	select {
	case <-handled:
		t.Fatal("handler was called for a first request whose connection Shutdown had already closed")
	default:
	}
	if logs.out != "" {
		t.Fatalf("server log = %q, want nothing", logs.out)
	}
}

// Shutdown claims a connection that has not sent its first request yet:
// the first byte only arrives because Shutdown closes the connection,
// so the StateActive hook must not fire for a request that is never
// answered. The first-request CAS catches the claim; without the break
// on its failure the hook ran once after close.
func TestServerShutdownDoesNotCallStateActiveForClaimedFirstRequest(t *testing.T) {
	t.Parallel()

	handled := make(chan struct{}, 1)
	states := make(chan ConnState, 4)
	logs := &testLogger{}
	closed := make(chan struct{})
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			handled <- struct{}{}
			ctx.SetBodyString("ok")
		},
		Logger: logs,
		ConnState: func(_ net.Conn, st ConnState) {
			states <- st
			if st == StateClosed {
				close(closed)
			}
		},
	}
	// Nothing arrives until Shutdown closes the connection; the close
	// then delivers the whole first request at once.
	conn := newNextRequestOnCloseConn("", "GET / HTTP/1.1\r\nHost: a\r\n\r\n")
	served := make(chan error, 1)
	go func() { served <- s.Serve(newOneConnListener(conn)) }()

	// The serving goroutine is now blocked waiting for the first byte.
	<-conn.waitingForNextRequest

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout(30*time.Second))
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- s.ShutdownWithContext(ctx) }()

	// Shutdown claims and closes the connection once the accept-time
	// grace passes; the close delivers the first request, but it must
	// not go active or reach the handler.
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("ShutdownWithContext() error: %v", err)
		}
	case <-time.After(testTimeout(30 * time.Second)):
		t.Fatal("ShutdownWithContext() did not return")
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
	// The server logs, if at all, before it reports the connection closed.
	<-closed
	// StateClosed is terminal, so no hook call can follow it: the
	// recorded states are complete once the connection is closed.
	close(states)
	for st := range states {
		if st == StateActive {
			t.Fatal("StateActive fired for a first request whose connection Shutdown had already closed")
		}
	}
	select {
	case <-handled:
		t.Fatal("handler was called for a first request whose connection Shutdown had already closed")
	default:
	}
	if logs.out != "" {
		t.Fatalf("server log = %q, want nothing", logs.out)
	}
}

// A header parse error on the first request still gets its error response
// during Shutdown: once the first header read returns, the connection is
// no longer closable as still reading its headers, even while the
// ErrorHandler takes a while to produce the 400. Without that, Shutdown's
// sweep closes the connection once the accept-time grace passes while the
// error response is being written, and the client only sees EOF.
func TestServerShutdownDeliversFirstRequestHeaderErrorResponse(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{}, 1)
	s := &Server{
		Handler: func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
		ErrorHandler: func(ctx *RequestCtx, err error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			// Producing the error response takes longer than the
			// accept-time grace left: Shutdown must not close the
			// connection under it.
			time.Sleep(6 * time.Second)
			ctx.SetStatusCode(StatusBadRequest)
			ctx.SetBodyString("bad request")
		},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dialing: %v", err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout(20 * time.Second))); err != nil {
		t.Fatalf("setting read deadline: %v", err)
	}
	br := bufio.NewReader(conn)

	// A complete HTTP/1.1 request without Host: a header parse error.
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\n\r\n")); err != nil {
		t.Fatalf("writing request: %v", err)
	}

	// Start Shutdown once the ErrorHandler has been entered.
	select {
	case <-entered:
	case <-time.After(testTimeout(10 * time.Second)):
		t.Fatal("ErrorHandler was not entered for the request without Host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout(30*time.Second))
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- s.ShutdownWithContext(ctx) }()

	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("error response during Shutdown: %v", err)
	}
	if resp.StatusCode() != StatusBadRequest {
		t.Fatalf("response status = %d, want %d", resp.StatusCode(), StatusBadRequest)
	}
	if got := string(resp.Body()); got != "bad request" {
		t.Fatalf("response body = %q, want %q", got, "bad request")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("ShutdownWithContext() error: %v", err)
		}
	case <-time.After(testTimeout(20 * time.Second)):
		t.Fatal("ShutdownWithContext() did not return after the error response")
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
}

// A new connection that sends nothing is closed without calling the
// ErrorHandler. It needs real sockets, whose read errors have an address.
func TestServerNewConnectionThatSendsNothing(t *testing.T) {
	t.Parallel()

	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}}

	readTimeout := testTimeout(100 * time.Millisecond)
	tests := []struct {
		name            string
		send            string
		tls             bool
		clientHandshake bool
		reset           bool
		wantErr         bool
	}{
		{name: "plain"},
		{name: "reset", reset: true},
		{name: "tls without a hello", tls: true},
		{name: "tls reset without a hello", tls: true, reset: true},
		{name: "tls after the handshake", tls: true, clientHandshake: true},
		{
			name:    "plain request to tls",
			tls:     true,
			send:    "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		for _, reduceMemoryUsage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reduceMemoryUsage=%v", tt.name, reduceMemoryUsage), func(t *testing.T) {
				t.Parallel()

				var handlerErr error
				s := &Server{
					ReadTimeout:       readTimeout,
					ReduceMemoryUsage: reduceMemoryUsage,
					Handler: func(ctx *RequestCtx) {
						t.Errorf("unexpected request %s %s", ctx.Method(), ctx.RequestURI())
					},
					ErrorHandler: func(ctx *RequestCtx, err error) {
						handlerErr = err
						defaultErrorHandler(ctx, err)
					},
				}

				c, peer := newTCPConnPair(t)
				var serverConn net.Conn = c
				if tt.tls {
					serverConn = tls.Server(c, tlsConfig)
				}
				start := time.Now()
				served := make(chan error, 1)
				go func() { served <- s.ServeConn(serverConn) }()

				var client net.Conn = peer
				if tt.clientHandshake {
					tlsClient := tls.Client(peer, &tls.Config{InsecureSkipVerify: true})
					if err := tlsClient.Handshake(); err != nil {
						t.Fatal(err)
					}
					client = tlsClient
				}
				if tt.send != "" {
					if _, err := peer.Write([]byte(tt.send)); err != nil {
						t.Fatal(err)
					}
				}
				if tt.reset {
					resetTCPConn(t, peer)
				}
				var serveErr error
				select {
				case serveErr = <-served:
				case <-time.After(testTimeout(5 * time.Second)):
					t.Fatal("the connection was not closed")
				}

				// With ReduceMemoryUsage no error from the first byte is reported.
				if tt.wantErr && !reduceMemoryUsage {
					if serveErr == nil || handlerErr == nil {
						t.Fatalf("ServeConn returned %v and the ErrorHandler got %v. Expecting both to report the failed handshake", serveErr, handlerErr)
					}
					return
				}
				if handlerErr != nil {
					t.Fatalf("the ErrorHandler got %v for a connection that sent nothing", handlerErr)
				}
				if serveErr != nil {
					t.Fatalf("unexpected error from ServeConn: %v", serveErr)
				}
				if tt.reset || tt.wantErr {
					return
				}
				if elapsed := time.Since(start); elapsed < readTimeout {
					t.Fatalf("the connection was closed after %v, before the ReadTimeout of %v", elapsed, readTimeout)
				}
				got, err := io.ReadAll(client)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != 0 {
					t.Fatalf("unexpected response %q to a connection that sent nothing", got)
				}
			})
		}
	}
}

type readErrorAfterInput struct {
	readWriter
}

func (c *readErrorAfterInput) Read(p []byte) (int, error) {
	if c.r.Len() == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	return c.r.Read(p)
}

func TestServerErrorBeforeRequestByte(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		input  string
		want   error
		reduce bool
	}{
		{name: "first request", want: io.ErrUnexpectedEOF},
		{name: "byte reader", reduce: true},
		{name: "keep-alive", input: "GET / HTTP/1.1\r\nHost: example.org\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reported error
			s := &Server{
				ReduceMemoryUsage: tc.reduce,
				Handler:           func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
				ErrorHandler: func(ctx *RequestCtx, err error) {
					reported = err
					ctx.Error("bad request", StatusBadRequest)
				},
			}
			c := &readErrorAfterInput{}
			c.r.WriteString(tc.input)
			if err := s.ServeConn(c); err != tc.want || reported != tc.want {
				t.Fatalf("ServeConn returned %v, ErrorHandler got %v, want %v", err, reported, tc.want)
			}
			switch {
			case tc.want != nil:
				verifyResponse(t, bufio.NewReader(&c.w), StatusBadRequest, string(defaultContentType), "bad request")
			case tc.input != "":
				verifyResponse(t, bufio.NewReader(&c.w), StatusOK, string(defaultContentType), "ok")
			case c.w.Len() != 0:
				t.Fatalf("unexpected response: %q", c.w.Bytes())
			}
		})
	}
}

type sliceAddr []byte

func (sliceAddr) Network() string  { return "test" }
func (a sliceAddr) String() string { return string(a) }

type firstReadErrorConn struct {
	readWriter

	err *net.OpError
}

func (c *firstReadErrorConn) Read([]byte) (int, error) { return 0, c.err }
func (c *firstReadErrorConn) RemoteAddr() net.Addr     { return c.err.Addr }

func TestServerFirstReadTimeoutWithUncomparableAddr(t *testing.T) {
	t.Parallel()

	addr := sliceAddr("peer")
	tests := []struct {
		name string
		addr net.Addr
	}{
		{"slice", addr},
		{"wrapped slice", struct{ net.Addr }{addr}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var handlerErr error
			s := &Server{
				ErrorHandler: func(ctx *RequestCtx, err error) {
					handlerErr = err
					defaultErrorHandler(ctx, err)
				},
			}
			timeout := &net.OpError{Op: "read", Net: "test", Addr: tt.addr, Err: os.ErrDeadlineExceeded}
			c := &firstReadErrorConn{err: timeout}
			err := s.ServeConn(c)
			if !errors.Is(err, timeout) {
				t.Fatalf("ServeConn returned %v, want %v", err, timeout)
			}
			if !errors.Is(handlerErr, timeout) {
				t.Fatalf("ErrorHandler got %v, want %v", handlerErr, timeout)
			}
			verifyResponse(t, bufio.NewReader(&c.w), StatusRequestTimeout, string(defaultContentType), "Request timeout")
		})
	}
}

func TestServerReportsCertificateLookupError(t *testing.T) {
	t.Parallel()

	// What a lookup gets when the connection to its certificate store is reset.
	lookupConn, store := newTCPConnPair(t)
	resetTCPConn(t, store)
	_, errReset := lookupConn.Read(make([]byte, 1))
	if _, ok := errors.AsType[*net.OpError](errReset); !ok {
		t.Fatalf("unexpected error from a reset connection: %v", errReset)
	}

	errTimeout := fmt.Errorf("certificate lookup: %w", context.DeadlineExceeded)
	errWrappedReset := fmt.Errorf("certificate lookup: %w", errReset)
	errNoAddr := fmt.Errorf("certificate lookup: %w", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET})
	tests := []struct {
		err                error
		name               string
		getConfigForClient bool
		hideTLS            bool // As netutil.LimitListener does.
	}{
		{name: "GetCertificate timeout", err: context.DeadlineExceeded},
		{name: "GetCertificate wrapped timeout", err: errTimeout},
		{name: "GetCertificate reset", err: errReset},
		{name: "GetCertificate wrapped reset", err: errWrappedReset},
		{name: "GetConfigForClient wrapped timeout", err: errTimeout, getConfigForClient: true},
		{name: "GetConfigForClient reset", err: errReset, getConfigForClient: true},
		{name: "GetConfigForClient wrapped reset", err: errWrappedReset, getConfigForClient: true},
		{name: "GetConfigForClient reset without an address", err: errNoAddr, getConfigForClient: true},
		{name: "hidden GetCertificate wrapped timeout", err: errTimeout, hideTLS: true},
		{name: "hidden GetCertificate reset", err: errReset, hideTLS: true},
		{name: "hidden GetCertificate wrapped reset", err: errWrappedReset, hideTLS: true},
		{name: "hidden GetCertificate reset without an address", err: errNoAddr, hideTLS: true},
		{name: "hidden GetConfigForClient wrapped reset", err: errWrappedReset, getConfigForClient: true, hideTLS: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var handlerErr error
			s := &Server{
				Handler: func(ctx *RequestCtx) {
					t.Errorf("unexpected request %s %s", ctx.Method(), ctx.RequestURI())
				},
				ErrorHandler: func(_ *RequestCtx, err error) {
					handlerErr = err
				},
			}

			tlsConfig := &tls.Config{
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
					return nil, tt.err
				},
			}
			if tt.getConfigForClient {
				tlsConfig = &tls.Config{
					GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
						return nil, tt.err
					},
				}
			}
			c, peer := newTCPConnPair(t)
			var serverConn net.Conn = tls.Server(c, tlsConfig)
			if tt.hideTLS {
				serverConn = struct{ net.Conn }{serverConn}
			}
			served := make(chan error, 1)
			go func() { served <- s.ServeConn(serverConn) }()

			if err := tls.Client(peer, &tls.Config{InsecureSkipVerify: true}).Handshake(); err == nil {
				t.Fatal("expecting the handshake to fail without a certificate")
			}
			if err := <-served; !errors.Is(err, tt.err) {
				t.Fatalf("ServeConn returned %v. Expecting %v", err, tt.err)
			}
			if !errors.Is(handlerErr, tt.err) {
				t.Fatalf("the ErrorHandler got %v. Expecting %v", handlerErr, tt.err)
			}
		})
	}
}

// newTCPConnPair returns the two ends of a loopback connection.
func newTCPConnPair(t *testing.T) (server, client *net.TCPConn) {
	t.Helper()

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err = net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr)) //nolint:forcetypeassert
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	server, err = ln.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return server, client
}

// resetTCPConn closes c with a reset instead of a FIN.
func resetTCPConn(t *testing.T, c *net.TCPConn) {
	t.Helper()

	if err := c.SetLinger(0); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestServerGetOnly(t *testing.T) {
	t.Parallel()

	h := func(ctx *RequestCtx) {
		if !ctx.IsGet() {
			t.Errorf("non-get request: %q", ctx.Method())
		}
		ctx.Success("foo/bar", []byte("success"))
	}
	s := &Server{
		Handler: h,
		GetOnly: true,
	}

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: google.com\r\nContent-Length: 5\r\nContent-Type: aaa\r\n\r\n12345")

	ch := make(chan error)
	go func() {
		ch <- s.ServeConn(rw)
	}()

	select {
	case err := <-ch:
		if err == nil {
			t.Fatal("expecting error")
		}
		if err != ErrGetOnly {
			t.Fatalf("Unexpected error from serveConn: %v. Expecting %v", err, ErrGetOnly)
		}
	case <-time.After(testTimeout(100 * time.Millisecond)):
		t.Fatal("timeout")
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	statusCode := resp.StatusCode()
	if statusCode != StatusBadRequest {
		t.Fatalf("unexpected status code: %d. Expecting %d", statusCode, StatusBadRequest)
	}
	if !resp.ConnectionClose() {
		t.Fatal("missing 'Connection: close' response header")
	}
}

func TestServerTimeoutErrorWithResponse(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			go func() {
				ctx.Success("aaa/bbb", []byte("xxxyyy"))
			}()

			var resp Response

			resp.SetStatusCode(123)
			resp.SetBodyString("foobar. Should be ignored")
			ctx.TimeoutErrorWithResponse(&resp)

			resp.SetStatusCode(456)
			resp.ResetBody()
			fmt.Fprintf(resp.BodyWriter(), "path=%s", ctx.Path())
			resp.Header.SetContentType("foo/bar")
			ctx.TimeoutErrorWithResponse(&resp)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /bar HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 456, "foo/bar", "path=/foo")
	verifyResponse(t, br, 456, "foo/bar", "path=/bar")

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("Unexpected data read after the first response %q. Expecting %q", data, "")
	}
}

func TestServerTimeoutErrorWithCode(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			go func() {
				ctx.Success("aaa/bbb", []byte("xxxyyy"))
			}()
			ctx.TimeoutErrorWithCode("should be ignored", 234)
			ctx.TimeoutErrorWithCode("stolen ctx", StatusBadRequest)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusBadRequest, string(defaultContentType), "stolen ctx")
	verifyResponse(t, br, StatusBadRequest, string(defaultContentType), "stolen ctx")

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("Unexpected data read after the first response %q. Expecting %q", data, "")
	}
}

func TestServerTimeoutError(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			go func() {
				ctx.Success("aaa/bbb", []byte("xxxyyy"))
			}()
			ctx.TimeoutError("should be ignored")
			ctx.TimeoutError("stolen ctx")
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /foo HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, StatusRequestTimeout, string(defaultContentType), "stolen ctx")
	verifyResponse(t, br, StatusRequestTimeout, string(defaultContentType), "stolen ctx")

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("Unexpected data read after the first response %q. Expecting %q", data, "")
	}
}

func TestServerMaxRequestsPerConn(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler:            func(ctx *RequestCtx) {},
		MaxRequestsPerConn: 1,
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo1 HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /bar HTTP/1.1\r\nHost: aaa.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when parsing response: %v", err)
	}
	if !resp.ConnectionClose() {
		t.Fatal("Response must have 'connection: close' header")
	}
	verifyResponseHeader(t, &resp.Header, 200, 0, string(defaultContentType), "")

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("Unexpected data read after the first response %q. Expecting %q", data, "")
	}
}

func TestServerMaxRequestsPerConnAfterTimeout(t *testing.T) {
	t.Parallel()

	// A timeout replaces the request context. The request still counts
	// towards the connection limit and its response must announce the close.
	var calls int
	s := &Server{
		MaxRequestsPerConn: 2,
		Handler: func(ctx *RequestCtx) {
			calls++
			ctx.TimeoutError("timeout")
		},
	}
	rw := &readWriter{}
	rw.r.WriteString(strings.Repeat("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n", 3))
	if err := s.ServeConn(rw); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("handler called %d times, want 2", calls)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	for i := range calls {
		if err := resp.Read(br); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode() != StatusRequestTimeout || resp.ConnectionClose() != (i == calls-1) {
			t.Fatalf("unexpected response %d: %s", i+1, &resp.Header)
		}
	}
}

func TestServerConnectionClose(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetConnectionClose()
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo1 HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /must/be/ignored HTTP/1.1\r\nHost: aaa.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response

	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when parsing response: %v", err)
	}
	if !resp.ConnectionClose() {
		t.Fatal("expecting Connection: close header")
	}

	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading remaining data: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("Unexpected data read after the first response %q. Expecting %q", data, "")
	}
}

func TestServerRequestNumAndTime(t *testing.T) {
	t.Parallel()

	n := uint64(0)
	var connT time.Time
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			n++
			if ctx.ConnRequestNum() != n {
				t.Errorf("unexpected request number: %d. Expecting %d", ctx.ConnRequestNum(), n)
			}
			if connT.IsZero() {
				connT = ctx.ConnTime()
			}
			if ctx.ConnTime() != connT {
				t.Errorf("unexpected serve conn time: %q. Expecting %q", ctx.ConnTime(), connT)
			}
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo1 HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /bar HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /baz HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	if n != 3 {
		t.Fatalf("unexpected number of requests served: %d. Expecting %d", n, 3)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, string(defaultContentType), "")
}

func TestServerEmptyResponse(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			// do nothing :)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo1 HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, string(defaultContentType), "")
}

func TestServerQueryMethod(t *testing.T) {
	t.Parallel()

	// RFC 10008 QUERY carries the query in the request content, so the body
	// must reach the handler the same way it does for POST.
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if !ctx.IsQuery() {
				t.Errorf("IsQuery() must be true for method %q", ctx.Method())
			}
			ctx.SetBodyString(string(ctx.Method()) + "|" +
				string(ctx.PostBody()) + "|" + string(ctx.PostArgs().Peek("q")))
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("QUERY /contacts HTTP/1.1\r\nHost: example.org\r\n" +
		"Content-Type: application/x-www-form-urlencoded\r\n" +
		"Content-Length: 14\r\n\r\nq=foo&limit=10")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, string(defaultContentType), "QUERY|q=foo&limit=10|foo")
}

func TestServerLogger(t *testing.T) {
	cl := &testLogger{}
	var connID uint64
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			connID = ctx.ConnID()
			logger := ctx.Logger()
			h := &ctx.Request.Header
			logger.Printf("begin")
			ctx.Success("text/html", fmt.Appendf(nil, "requestURI=%s, body=%q, remoteAddr=%s",
				h.RequestURI(), ctx.Request.Body(), ctx.RemoteAddr()))
			logger.Printf("end")
		},
		Logger: cl,
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo1 HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("POST /foo2 HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: 5\r\nContent-Type: aa\r\n\r\nabcde")

	rwx := &readWriterRemoteAddr{
		rw: rw,
		addr: &net.TCPAddr{
			IP:   []byte{1, 2, 3, 4},
			Port: 8765,
		},
	}

	if err := s.ServeConn(rwx); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, "text/html", "requestURI=/foo1, body=\"\", remoteAddr=1.2.3.4:8765")
	verifyResponse(t, br, 200, "text/html", "requestURI=/foo2, body=\"abcde\", remoteAddr=1.2.3.4:8765")

	expectedLogOut := fmt.Sprintf(`#%016X - 1.2.3.4:8765<->1.2.3.4:8765 - GET http://google.com/foo1 - begin
#%016X - 1.2.3.4:8765<->1.2.3.4:8765 - GET http://google.com/foo1 - end
#%016X - 1.2.3.4:8765<->1.2.3.4:8765 - POST http://aaa.com/foo2 - begin
#%016X - 1.2.3.4:8765<->1.2.3.4:8765 - POST http://aaa.com/foo2 - end
`, connID<<32|1, connID<<32|1, connID<<32|2, connID<<32|2)
	if cl.out != expectedLogOut {
		t.Fatalf("Unexpected logger output: %q. Expected %q", cl.out, expectedLogOut)
	}
}

func TestServerRemoteAddr(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			h := &ctx.Request.Header
			ctx.Success("text/html", fmt.Appendf(nil, "requestURI=%s, remoteAddr=%s, remoteIP=%s",
				h.RequestURI(), ctx.RemoteAddr(), ctx.RemoteIP()))
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo1 HTTP/1.1\r\nHost: google.com\r\n\r\n")

	rwx := &readWriterRemoteAddr{
		rw: rw,
		addr: &net.TCPAddr{
			IP:   []byte{1, 2, 3, 4},
			Port: 8765,
		},
	}

	if err := s.ServeConn(rwx); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, "text/html", "requestURI=/foo1, remoteAddr=1.2.3.4:8765, remoteIP=1.2.3.4")
}

func TestServerCustomRemoteAddr(t *testing.T) {
	t.Parallel()

	customRemoteAddrHandler := func(h RequestHandler) RequestHandler {
		return func(ctx *RequestCtx) {
			if ctx.ConnRequestNum() == 1 {
				ctx.SetRemoteAddr(&net.TCPAddr{
					IP:   []byte{1, 2, 3, 5},
					Port: 0,
				})
			}
			h(ctx)
		}
	}

	s := &Server{
		Handler: customRemoteAddrHandler(func(ctx *RequestCtx) {
			h := &ctx.Request.Header
			ctx.Success("text/html", fmt.Appendf(nil, "requestURI=%s, remoteAddr=%s, remoteIP=%s",
				h.RequestURI(), ctx.RemoteAddr(), ctx.RemoteIP()))
		}),
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo1 HTTP/1.1\r\nHost: google.com\r\n\r\n")
	rw.r.WriteString("GET /foo2 HTTP/1.1\r\nHost: google.com\r\n\r\n")

	rwx := &readWriterRemoteAddr{
		rw: rw,
		addr: &net.TCPAddr{
			IP:   []byte{1, 2, 3, 4},
			Port: 8765,
		},
	}

	if err := s.ServeConn(rwx); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, "text/html", "requestURI=/foo1, remoteAddr=1.2.3.5:0, remoteIP=1.2.3.5")
	verifyResponse(t, br, 200, "text/html", "requestURI=/foo2, remoteAddr=1.2.3.4:8765, remoteIP=1.2.3.4")
}

type readWriterRemoteAddr struct {
	net.Conn

	rw   io.ReadWriteCloser
	addr net.Addr
}

func (rw *readWriterRemoteAddr) Close() error {
	return rw.rw.Close()
}

func (rw *readWriterRemoteAddr) Read(b []byte) (int, error) {
	return rw.rw.Read(b)
}

func (rw *readWriterRemoteAddr) Write(b []byte) (int, error) {
	return rw.rw.Write(b)
}

func (rw *readWriterRemoteAddr) RemoteAddr() net.Addr {
	return rw.addr
}

func (rw *readWriterRemoteAddr) LocalAddr() net.Addr {
	return rw.addr
}

func TestServerConnError(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Error("foobar", 423)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo/bar?baz HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when reading response: %v", err)
	}
	if resp.Header.StatusCode() != 423 {
		t.Fatalf("Unexpected status code %d. Expected %d", resp.Header.StatusCode(), 423)
	}
	if resp.Header.ContentLength() != 6 {
		t.Fatalf("Unexpected Content-Length %d. Expected %d", resp.Header.ContentLength(), 6)
	}
	if !bytes.Equal(resp.Header.Peek(HeaderContentType), defaultContentType) {
		t.Fatalf("Unexpected Content-Type %q. Expected %q", resp.Header.Peek(HeaderContentType), defaultContentType)
	}
	if !bytes.Equal(resp.Body(), []byte("foobar")) {
		t.Fatalf("Unexpected body %q. Expected %q", resp.Body(), "foobar")
	}
}

func TestServeConnSingleRequest(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			h := &ctx.Request.Header
			ctx.Success("aaa", fmt.Appendf(nil, "requestURI=%s, host=%s", h.RequestURI(), h.Peek(HeaderHost)))
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo/bar?baz HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, "aaa", "requestURI=/foo/bar?baz, host=google.com")
}

func TestServeConnCountsConcurrencyOnce(t *testing.T) {
	t.Parallel()

	var s *Server
	s = &Server{
		Concurrency: 1,
		Handler: func(ctx *RequestCtx) {
			if n := s.GetCurrentConcurrency(); n != 1 {
				t.Errorf("unexpected concurrency %d. Expecting 1", n)
			}
			ctx.Success("text/plain", []byte("OK"))
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from ServeConn: %v", err)
	}
	if n := s.GetCurrentConcurrency(); n != 0 {
		t.Fatalf("unexpected concurrency after ServeConn: %d. Expecting 0", n)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, "text/plain", "OK")
}

func TestServerSetFormValueFunc(t *testing.T) {
	t.Parallel()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Success("aaa", ctx.FormValue("aaa"))
		},
		FormValueFunc: func(ctx *RequestCtx, s string) []byte {
			return []byte(s)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo/bar?baz HTTP/1.1\r\nHost: google.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, "aaa", "aaa")
}

func TestServeConnMultiRequests(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			h := &ctx.Request.Header
			ctx.Success("aaa", fmt.Appendf(nil, "requestURI=%s, host=%s", h.RequestURI(), h.Peek(HeaderHost)))
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /foo/bar?baz HTTP/1.1\r\nHost: google.com\r\n\r\nGET /abc HTTP/1.1\r\nHost: foobar.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	verifyResponse(t, br, 200, "aaa", "requestURI=/foo/bar?baz, host=google.com")
	verifyResponse(t, br, 200, "aaa", "requestURI=/abc, host=foobar.com")
}

func TestShutdown(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			time.Sleep(time.Millisecond * 500)
			ctx.Success("aaa/bbb", []byte("real response"))
		},
	}
	serveCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		_, err := ln.Dial()
		if err == nil {
			t.Error("server is still listening")
		}
		serveCh <- struct{}{}
	}()
	clientCh := make(chan struct{})
	go func() {
		conn, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		br := bufio.NewReader(conn)
		resp := verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
		verifyResponseHeaderConnection(t, &resp.Header, "")
		clientCh <- struct{}{}
	}()
	time.Sleep(time.Millisecond * 100)
	shutdownCh := make(chan struct{})
	go func() {
		if err := s.Shutdown(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		shutdownCh <- struct{}{}
	}()
	done := 0
	for {
		select {
		case <-time.After(testTimeout(time.Second * 2)):
			t.Fatal("shutdown took too long")
		case <-serveCh:
			done++
		case <-clientCh:
			done++
		case <-shutdownCh:
			done++
		}
		if done == 3 {
			return
		}
	}
}

func TestCloseOnShutdown(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	handlerStarted := make(chan struct{})
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			close(handlerStarted)
			time.Sleep(time.Millisecond * 500)
			ctx.Success("aaa/bbb", []byte("real response"))
		},
		CloseOnShutdown: true,
	}
	serveCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		_, err := ln.Dial()
		if err == nil {
			t.Error("server is still listening")
		}
		serveCh <- struct{}{}
	}()
	clientCh := make(chan struct{})
	go func() {
		conn, err := ln.Dial()
		if err != nil {
			t.Errorf("unexpected error: %v", err)

			return
		}
		if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		br := bufio.NewReader(conn)
		resp := verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
		verifyResponseHeaderConnection(t, &resp.Header, "close")
		clientCh <- struct{}{}
	}()
	select {
	case <-handlerStarted:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("handler didn't start")
	}
	shutdownCh := make(chan struct{})
	go func() {
		if err := s.Shutdown(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		shutdownCh <- struct{}{}
	}()
	done := 0
	for {
		select {
		case <-time.After(testTimeout(time.Second * 2)):
			t.Fatal("shutdown took too long")
		case <-serveCh:
			done++
		case <-clientCh:
			done++
		case <-shutdownCh:
			done++
		}
		if done == 3 {
			return
		}
	}
}

func TestShutdownReuse(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Success("aaa/bbb", []byte("real response"))
		},
		ReadTimeout: testTimeout(time.Millisecond * 100),
		Logger:      &testLogger{}, // Ignore log output.
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	br := bufio.NewReader(conn)
	verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
	if err := s.Shutdown(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ln = fasthttputil.NewInmemoryListener()
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	conn, err = ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	br = bufio.NewReader(conn)
	verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
	if err := s.Shutdown(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCloseIdleConnsKeepsTimestampOwnedByItsConn(t *testing.T) {
	// Drain the pool so a hit below is unambiguous, and hand everything back
	// afterwards so concurrent tests keep their pooled counters.
	var drained []any
	for {
		v := idleConnTimePool.Get()
		if v == nil {
			break
		}
		drained = append(drained, v)
	}
	defer func() {
		for _, v := range drained {
			idleConnTimePool.Put(v)
		}
	}()

	c, peer := net.Pipe()
	defer c.Close()
	defer peer.Close()

	// serveConnCounted keeps storing into this counter after closeIdleConns
	// reaps the connection, so closeIdleConns must not hand it out again.
	ict := &atomic.Int64{}
	ict.Store(time.Now().Unix() - 10)

	s := &Server{idleConns: map[net.Conn]*atomic.Int64{c: ict}}
	s.closeIdleConns()

	if _, ok := s.idleConns[c]; ok {
		t.Fatal("closeIdleConns did not drop the reaped connection")
	}
	if v := idleConnTimePool.Get(); v == any(ict) {
		t.Fatal("closeIdleConns recycled a timestamp that its connection still owns")
	}
}

func TestShutdownWithContextTimeoutThenShutdownAgain(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	firstInHandler := make(chan struct{})
	release := make(chan struct{})
	doneChanged := make(chan bool, 1)

	var served atomic.Int32
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if served.Add(1) == 1 {
				done := ctx.Done()
				close(firstInHandler)
				<-release
				doneChanged <- done != ctx.Done()

				return
			}
			ctx.Success("aaa/bbb", []byte("real response"))
		},
		Logger: &testLogger{},
	}
	go func() {
		_ = s.Serve(ln)
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	<-firstInHandler

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout(100*time.Millisecond))
	defer cancel()
	if err := s.ShutdownWithContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected error: %v. Expecting %v", err, context.DeadlineExceeded)
	}

	// Serving again must not change what the request that is still running
	// observes, so done stays in place rather than being replaced.
	ln = fasthttputil.NewInmemoryListener()
	go func() {
		_ = s.Serve(ln)
	}()

	conn, err = ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	verifyResponse(t, bufio.NewReader(conn), StatusOK, "aaa/bbb", "real response")

	close(release)
	if <-doneChanged {
		t.Fatal("RequestCtx.Done() changed for the request still running after shutdown timed out")
	}

	// done is already closed at this point, so this must not close it twice.
	if err := s.Shutdown(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestShutdownDone(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			<-ctx.Done()
			ctx.Success("aaa/bbb", []byte("real response"))
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	go func() {
		// Shutdown won't return if the connection doesn't close,
		// which doesn't happen until we read the response.
		if err := s.Shutdown(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	// We can only reach this point and get a valid response
	// if reading from ctx.Done() returned.
	br := bufio.NewReader(conn)
	verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
}

func TestShutdownErr(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			// This will panic, but I was not able to intercept with recover()
			c, cancel := context.WithCancel(ctx)
			defer cancel()
			<-c.Done()
			ctx.Success("aaa/bbb", []byte("real response"))
		},
	}

	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	go func() {
		// Shutdown won't return if the connection doesn't close,
		// which doesn't happen until we read the response.
		if err := s.Shutdown(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	// We can only reach this point and get a valid response
	// if reading from ctx.Done() returned.
	br := bufio.NewReader(conn)
	verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
}

func TestShutdownCloseIdleConns(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Success("aaa/bbb", []byte("real response"))
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	br := bufio.NewReader(conn)
	verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")

	shutdownErr := make(chan error)
	go func() {
		shutdownErr <- s.Shutdown()
	}()

	timer := time.NewTimer(time.Second)
	select {
	case <-timer.C:
		t.Fatal("idle connections not closed on shutdown")
	case err = <-shutdownErr:
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		if _, err := conn.Read(make([]byte, 1)); err == nil {
			t.Fatal("connection not closed")
		}
	}
}

func TestShutdownWithContext(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	var closeDone sync.Once
	defer closeDone.Do(func() { close(done) })
	handlerStarted := make(chan struct{})
	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			close(handlerStarted)
			<-done
			ctx.Success("aaa/bbb", []byte("real response"))
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	clientErr := make(chan error, 1)
	go func() {
		conn, err := ln.Dial()
		if err != nil {
			clientErr <- fmt.Errorf("unexpected error: %w", err)
			return
		}

		if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
			clientErr <- fmt.Errorf("unexpected error: %w", err)
			return
		}
		br := bufio.NewReader(conn)
		verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
		clientErr <- nil
	}()

	select {
	case <-handlerStarted:
	case err := <-clientErr:
		if err != nil {
			t.Fatal(err)
		}
		t.Fatal("client finished before handler started")
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("handler didn't start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	shutdownErr := make(chan error)
	go func() {
		shutdownErr <- s.ShutdownWithContext(ctx)
	}()

	timer := time.NewTimer(time.Second)
	select {
	case <-timer.C:
		t.Fatal("idle connections not closed on shutdown")
	case err := <-shutdownErr:
		if err == nil || err != context.DeadlineExceeded {
			t.Fatalf("unexpected err %v. Expecting %v", err, context.DeadlineExceeded)
		}
	}
	if o := s.open.Load(); o != 1 {
		t.Fatalf("unexpected open connection num: %#v. Expecting %#v", o, 1)
	}
	closeDone.Do(func() { close(done) })
	select {
	case err := <-clientErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("client didn't receive response")
	}
}

func TestMultipleServe(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Success("aaa/bbb", []byte("real response"))
		},
	}

	ln1 := fasthttputil.NewInmemoryListener()
	ln2 := fasthttputil.NewInmemoryListener()

	go func() {
		if err := s.Serve(ln1); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	go func() {
		if err := s.Serve(ln2); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	conn, err := ln1.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	br := bufio.NewReader(conn)
	verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")

	conn, err = ln2.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: google.com\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	br = bufio.NewReader(conn)
	verifyResponse(t, br, StatusOK, "aaa/bbb", "real response")
}

func TestMaxBodySizePerRequest(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			// do nothing :)
		},
		HeaderReceived: func(header *RequestHeader) RequestConfig {
			return RequestConfig{
				MaxRequestBodySize: 5 << 10,
			}
		},
		ReadTimeout:        time.Second * 5,
		WriteTimeout:       time.Second * 5,
		MaxRequestBodySize: 1 << 20,
	}

	rw := &readWriter{}
	fmt.Fprintf(&rw.r, "POST /foo2 HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: %d\r\nContent-Type: aa\r\n\r\n%s", (5<<10)+1, strings.Repeat("a", (5<<10)+1))

	if err := s.ServeConn(rw); err != ErrBodyTooLarge {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}
}

func TestHeaderReceivedBodyLimitKeepAlive(t *testing.T) {
	t.Parallel()

	s := &Server{
		MaxRequestBodySize: 4,
		HeaderReceived: func(h *RequestHeader) RequestConfig {
			if string(h.RequestURI()) == "/first" {
				return RequestConfig{MaxRequestBodySize: 5}
			}
			return RequestConfig{}
		},
		Handler: func(ctx *RequestCtx) {
			ctx.SetBody(ctx.PostBody())
		},
	}
	c := &readWriter{}
	c.r.WriteString("POST /first HTTP/1.1\r\nHost: a\r\nContent-Length: 5\r\n\r\n12345" +
		"POST /second HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n")
	if err := s.ServeConn(c); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("ServeConn returned %v, want ErrBodyTooLarge", err)
	}
	br := bufio.NewReader(&c.w)
	verifyResponse(t, br, StatusOK, string(defaultContentType), "12345")
	// The second request must use the server limit before sending 100 Continue.
	var h ResponseHeader
	if err := h.Read(br); err != nil {
		t.Fatal(err)
	}
	if h.StatusCode() != StatusRequestEntityTooLarge {
		t.Fatalf("second response status = %d, want 413", h.StatusCode())
	}
}

func TestStreamRequestBody(t *testing.T) {
	t.Parallel()

	part1 := strings.Repeat("1", 1<<15)
	part2 := strings.Repeat("2", 1<<16)
	contentLength := len(part1) + len(part2)
	next := make(chan struct{})

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			checkReader(t, ctx.RequestBodyStream(), part1)
			close(next)
			checkReader(t, ctx.RequestBodyStream(), part2)
		},
		StreamRequestBody: true,
		Logger:            &testLogger{},
	}

	pipe := fasthttputil.NewPipeConns()
	cc, sc := pipe.Conn1(), pipe.Conn2()
	// write headers and part1 body
	if _, err := fmt.Fprintf(cc, "POST /foo2 HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: %d\r\nContent-Type: aa\r\n\r\n", contentLength); err != nil {
		t.Fatal(err)
	}
	if _, err := cc.Write([]byte(part1)); err != nil {
		t.Fatal(err)
	}

	ch := make(chan error)
	go func() {
		ch <- s.ServeConn(sc)
	}()

	select {
	case <-next:
	case <-time.After(testTimeout(500 * time.Millisecond)):
		t.Fatal("part1 timeout")
	}

	if _, err := cc.Write([]byte(part2)); err != nil {
		t.Fatal(err)
	}
	if err := sc.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-ch:
		if err != nil && err.Error() != fasthttputil.ErrConnectionClosed.Error() {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}
	case <-time.After(testTimeout(500 * time.Millisecond)):
		t.Fatal("part2 timeout")
	}
}

func TestStreamRequestBodyExceedMaxSize(t *testing.T) {
	part1 := strings.Repeat("1", 1<<18)
	part2 := strings.Repeat("2", 1<<20-1<<18)
	contentLength := len(part1) + len(part2)
	next := make(chan struct{})

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			checkReader(t, ctx.RequestBodyStream(), part1)
			close(next)
			checkReader(t, ctx.RequestBodyStream(), part2)
		},
		DisableKeepalive:   true,
		StreamRequestBody:  true,
		MaxRequestBodySize: 1,
	}

	pipe := fasthttputil.NewPipeConns()
	cc, sc := pipe.Conn1(), pipe.Conn2()
	// write headers and part1 body
	if _, err := fmt.Fprintf(cc, "POST /foo2 HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: %d\r\nContent-Type: aa\r\n\r\n%s", contentLength, part1); err != nil {
		t.Error(err)
	}

	ch := make(chan error)
	go func() {
		ch <- s.ServeConn(sc)
	}()

	select {
	case <-next:
	case <-time.After(testTimeout(500 * time.Millisecond)):
		t.Fatal("part1 timeout")
	}

	if _, err := cc.Write([]byte(part2)); err != nil {
		t.Error(err)
	}

	select {
	case err := <-ch:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(testTimeout(500 * time.Millisecond)):
		t.Fatal("part2 timeout")
	}
}

func TestStreamBodyRequestContentLength(t *testing.T) {
	content := strings.Repeat("1", 1<<15) // 32K
	contentLength := len(content)

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			realContentLength := ctx.Request.Header.ContentLength()
			if realContentLength != contentLength {
				t.Error("incorrect content length")
			}
			if _, err := io.Copy(io.Discard, ctx.RequestBodyStream()); err != nil {
				t.Errorf("unexpected error when reading request body: %v", err)
			}
		},
		MaxRequestBodySize: 1 * 1024 * 1024, // 1M
		StreamRequestBody:  true,
	}

	pipe := fasthttputil.NewPipeConns()
	cc, sc := pipe.Conn1(), pipe.Conn2()
	defer cc.Close()
	if _, err := fmt.Fprintf(cc, "POST /foo2 HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: %d\r\nContent-Type: aa\r\n\r\n%s", contentLength, content); err != nil {
		t.Fatal(err)
	}

	ch := make(chan error, 1)
	go func() {
		ch <- s.ServeConn(sc)
	}()

	// Wait for the response before closing, so shutdown cannot race its write.
	if err := cc.SetReadDeadline(time.Now().Add(testTimeout(time.Second))); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := resp.Read(bufio.NewReader(cc)); err != nil {
		t.Fatalf("unexpected error reading response: %v", err)
	}
	if err := cc.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("test timeout")
	}
}

func checkReader(t *testing.T, r io.Reader, expected string) {
	b := make([]byte, len(expected))
	if _, err := io.ReadFull(r, b); err != nil {
		t.Fatalf("Unexpected error from reader: %v", err)
	}
	if string(b) != expected {
		t.Fatal("incorrect request body")
	}
}

func TestHeaderReceivedReadTimeoutKeepAlive(t *testing.T) {
	t.Parallel()

	c := &deadlineRecordingConn{response: []byte("GET /first HTTP/1.1\r\nHost: a\r\n\r\n" +
		"GET /second HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")}
	var deadlines []time.Time
	s := &Server{
		HeaderReceived: func(h *RequestHeader) RequestConfig {
			if string(h.RequestURI()) == "/first" {
				return RequestConfig{ReadTimeout: time.Second}
			}
			return RequestConfig{}
		},
		Handler: func(*RequestCtx) {
			deadlines = append(deadlines, c.readDeadline)
		},
	}
	if err := s.ServeConn(c); err != nil {
		t.Fatal(err)
	}
	if len(deadlines) != 2 || deadlines[0].IsZero() || !deadlines[1].IsZero() {
		t.Fatalf("expected a read deadline only on the first request, got %v", deadlines)
	}
}

func TestMaxReadTimeoutPerRequest(t *testing.T) {
	t.Parallel()

	headers := fmt.Appendf(nil, "POST /foo2 HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: %d\r\nContent-Type: aa\r\n\r\n", 5*1024)
	s := &Server{
		Handler: func(_ *RequestCtx) {
			t.Error("shouldn't reach handler")
		},
		HeaderReceived: func(header *RequestHeader) RequestConfig {
			return RequestConfig{
				ReadTimeout: time.Millisecond,
			}
		},
		ReadBufferSize: len(headers),
		ReadTimeout:    time.Second * 5,
		WriteTimeout:   time.Second * 5,
	}

	pipe := fasthttputil.NewPipeConns()
	cc, sc := pipe.Conn1(), pipe.Conn2()
	go func() {
		// write headers
		_, err := cc.Write(headers)
		if err != nil {
			t.Error(err)
		}
		// write body
		for range 5 * 1024 {
			time.Sleep(time.Millisecond)
			_, err = cc.Write([]byte{'a'})
			if err != nil {
				return
			}
		}
	}()
	ch := make(chan error)
	go func() {
		ch <- s.ServeConn(sc)
	}()

	select {
	case err := <-ch:
		if err == nil || !strings.EqualFold(err.Error(), fasthttputil.ErrTimeout.Error()) {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("test timeout")
	}
}

func TestMaxWriteTimeoutPerRequest(t *testing.T) {
	t.Parallel()

	headers := []byte("GET /foo2 HTTP/1.1\r\nHost: aaa.com\r\nContent-Type: aa\r\n\r\n")
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				var buf [192]byte
				for {
					_, err := w.Write(buf[:])
					if err != nil {
						return
					}
				}
			})
		},
		HeaderReceived: func(header *RequestHeader) RequestConfig {
			return RequestConfig{
				WriteTimeout: time.Millisecond,
			}
		},
		ReadBufferSize: 192,
		ReadTimeout:    time.Second * 5,
		WriteTimeout:   time.Second * 5,
	}

	pipe := fasthttputil.NewPipeConns()
	cc, sc := pipe.Conn1(), pipe.Conn2()

	var resp Response
	go func() {
		// write headers
		_, err := cc.Write(headers)
		if err != nil {
			t.Error(err)
		}
		br := bufio.NewReaderSize(cc, 192)
		err = resp.Header.Read(br)
		if err != nil {
			t.Error(err)
		}

		var chunk [192]byte
		for {
			time.Sleep(time.Millisecond)
			_, err = br.Read(chunk[:])
			if err != nil {
				return
			}
		}
	}()
	ch := make(chan error)
	go func() {
		ch <- s.ServeConn(sc)
	}()

	select {
	case err := <-ch:
		if err == nil || !strings.EqualFold(err.Error(), fasthttputil.ErrTimeout.Error()) {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("test timeout")
	}
}

func TestIncompleteBodyReturnsUnexpectedEOF(t *testing.T) {
	t.Parallel()

	rw := &readWriter{}
	rw.r.WriteString("POST /foo HTTP/1.1\r\nHost: google.com\r\nContent-Length: 5\r\n\r\n123")
	s := &Server{
		Handler: func(ctx *RequestCtx) {},
	}
	ch := make(chan error)
	go func() {
		ch <- s.ServeConn(rw)
	}()
	if err := <-ch; err == nil || err.Error() != "unexpected EOF" {
		t.Fatal(err)
	}
}

func TestServerFixedLengthRequestStream(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		body string
		err  error
	}{
		{"123", io.ErrUnexpectedEOF},
		{"12345", nil},
	} {
		rw := &readWriter{}
		rw.r.WriteString("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\n" + tc.body)
		var body []byte
		var err error
		s := Server{
			StreamRequestBody:  true,
			MaxRequestBodySize: 1, // Prefetch only the first byte.
			Handler: func(ctx *RequestCtx) {
				body, err = io.ReadAll(ctx.RequestBodyStream())
			},
		}
		if serveErr := s.ServeConn(rw); serveErr != nil {
			t.Fatal(serveErr)
		}
		if string(body) != tc.body || err != tc.err {
			t.Fatalf("ReadAll returned %q, %v, want %q, %v", body, err, tc.body, tc.err)
		}
	}
}

func TestServerChunkedResponse(t *testing.T) {
	t.Parallel()

	trailer := map[string]string{
		"AtEnd1": "1111",
		"AtEnd2": "2222",
		"AtEnd3": "3333",
	}

	h := func(ctx *RequestCtx) {
		ctx.Response.Header.DisableNormalizing()
		ctx.Response.Header.Set("Transfer-Encoding", "chunked")
		for k := range trailer {
			err := ctx.Response.Header.AddTrailer(k)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		}
		ctx.Response.SetBodyStreamWriter(func(w *bufio.Writer) {
			for i := range 3 {
				fmt.Fprintf(w, "message %d", i)
				if err := w.Flush(); err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				time.Sleep(time.Millisecond * 100)
			}
		})
		for k, v := range trailer {
			ctx.Response.Header.Set(k, v)
		}
	}
	s := &Server{
		Handler: h,
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: test.com\r\n\r\n")

	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("Unexpected error from serveConn: %v", err)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("Unexpected error when reading response: %v", err)
	}
	if resp.Header.ContentLength() != -1 {
		t.Fatalf("Unexpected Content-Length %d. Expected %d", resp.Header.ContentLength(), -1)
	}
	if !bytes.Equal(resp.Body(), []byte("message 0"+"message 1"+"message 2")) {
		t.Fatalf("Unexpected body %q. Expected %q", resp.Body(), "foobar")
	}
	for k, v := range trailer {
		h := resp.Header.Peek(k)
		if !bytes.Equal(h, []byte(v)) {
			t.Fatalf("Unexpected trailer %q. Expected %q. Got %q", k, v, h)
		}
	}
}

func verifyResponse(t *testing.T, r *bufio.Reader, expectedStatusCode int, expectedContentType, expectedBody string) *Response {
	t.Helper()

	var resp Response
	if err := resp.Read(r); err != nil {
		t.Fatalf("Unexpected error when parsing response: %v", err)
	}

	if !bytes.Equal(resp.Body(), []byte(expectedBody)) {
		t.Fatalf("Unexpected body %q. Expected %q", resp.Body(), []byte(expectedBody))
	}
	verifyResponseHeader(t, &resp.Header, expectedStatusCode, len(resp.Body()), expectedContentType, "")
	return &resp
}

type readWriter struct {
	net.Conn

	r bytes.Buffer
	w bytes.Buffer
}

func (rw *readWriter) Close() error {
	return nil
}

func (rw *readWriter) Read(b []byte) (int, error) {
	return rw.r.Read(b)
}

func (rw *readWriter) Write(b []byte) (int, error) {
	return rw.w.Write(b)
}

func (rw *readWriter) RemoteAddr() net.Addr {
	return zeroTCPAddr
}

func (rw *readWriter) LocalAddr() net.Addr {
	return zeroTCPAddr
}

func (rw *readWriter) SetDeadline(t time.Time) error {
	return nil
}

func (rw *readWriter) SetReadDeadline(t time.Time) error {
	return nil
}

func (rw *readWriter) SetWriteDeadline(t time.Time) error {
	return nil
}

// oneByteReadWriter hands out a single byte per Read, so nothing past the
// header block ends up buffered. That is what a request body arriving after
// its headers looks like to the server.
type oneByteReadWriter struct {
	readWriter
}

func (rw *oneByteReadWriter) Read(b []byte) (int, error) {
	if len(b) > 1 {
		b = b[:1]
	}
	return rw.readWriter.Read(b)
}

type testLogger struct {
	out  string
	lock sync.Mutex
}

func (cl *testLogger) Printf(format string, args ...any) {
	cl.lock.Lock()
	line := fmt.Sprintf(format, args...)
	space := strings.IndexByte(line, ' ') + 1
	cl.out += line[space:] + "\n"
	cl.lock.Unlock()
}

func TestRequestBodyStreamReadIssue1816(t *testing.T) {
	pcs := fasthttputil.NewPipeConns()
	cliCon, serverCon := pcs.Conn1(), pcs.Conn2()
	go func() {
		req := AcquireRequest()
		defer ReleaseRequest(req)
		req.Header.SetContentLength(10)
		req.Header.SetMethod("POST")
		req.SetRequestURI("http://localhsot:8080")
		req.SetBodyRaw(bytes.Repeat([]byte{'1'}, 10))
		reqBody := req.String()
		pipelineReqBody := make([]byte, 0, len(reqBody)*2)
		pipelineReqBody = append(pipelineReqBody, reqBody...)
		pipelineReqBody = append(pipelineReqBody, reqBody...)
		_, err := cliCon.Write(pipelineReqBody)
		if err != nil {
			t.Error(err)
		}
		resp := AcquireResponse()
		err = resp.Read(bufio.NewReader(cliCon))
		if err != nil {
			t.Error(err)
		}
		err = cliCon.Close()
		if err != nil {
			t.Error(err)
		}
	}()
	server := Server{StreamRequestBody: true, MaxRequestBodySize: 5, Handler: func(ctx *RequestCtx) {
		r := ctx.RequestBodyStream()
		p := make([]byte, 1300)
		for {
			_, err := r.Read(p)
			if err != nil {
				if err != io.EOF {
					t.Fatal(err)
				}
				break
			}
		}
	}}
	err := server.serveConn(serverCon)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRequestCtxInitShouldNotBeCanceledIssue1879(t *testing.T) {
	var r Request
	var requestCtx RequestCtx
	requestCtx.Init(&r, nil, nil)
	err := requestCtx.Err()
	if err != nil {
		t.Fatal(err)
	}
}

// TimeoutHandler must admit requests on a server driven by ServeConn, which
// never allocates the concurrency gate that Serve does.
func TestTimeoutHandlerViaServeConn(t *testing.T) {
	s := &Server{Handler: TimeoutHandler(func(ctx *RequestCtx) {
		ctx.SetBodyString("ok")
	}, time.Second, "timeout")}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: a.com\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
	var resp Response
	if err := resp.Read(bufio.NewReader(&rw.w)); err != nil {
		t.Fatalf("Read() error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("status = %d, want 200 (no requests were in flight)", resp.StatusCode())
	}
}

func TestServerDefaultServerHeaderVisibleToHandler(t *testing.T) {
	t.Parallel()

	for name, h := range map[string]RequestHandler{
		"Server": func(ctx *RequestCtx) { ctx.SetBody(ctx.Response.Header.Server()) },
		"Peek":   func(ctx *RequestCtx) { ctx.SetBody(ctx.Response.Header.Peek(HeaderServer)) },
		"All": func(ctx *RequestCtx) {
			for k, v := range ctx.Response.Header.All() {
				if string(k) == HeaderServer {
					ctx.SetBody(v)
				}
			}
		},
		"CopyTo": func(ctx *RequestCtx) {
			var cp ResponseHeader
			ctx.Response.Header.CopyTo(&cp)
			ctx.SetBody(cp.Server())
		},
	} {
		s := &Server{Name: "edge", Handler: h}
		rw := &readWriter{}
		rw.r.WriteString("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		out := rw.w.String()
		if body := out[strings.Index(out, "\r\n\r\n")+4:]; body != "edge" {
			t.Errorf("%s: handler saw %q, expecting %q", name, body, "edge")
		}
		if !strings.Contains(out, "Server: edge\r\n") {
			t.Errorf("%s: Server header missing from the response", name)
		}
	}
}

func TestServerDefaultServerHeaderReappliedAfterDel(t *testing.T) {
	t.Parallel()

	s := &Server{Name: "edge", Handler: func(ctx *RequestCtx) {
		ctx.Response.Header.Del(HeaderServer)
		if got := ctx.Response.Header.Server(); len(got) != 0 {
			t.Errorf("Server()=%q after Del, expecting empty", got)
		}
		ctx.SetBodyString("x")
	}}
	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The default is re-applied after the handler, as it always has been.
	if !strings.Contains(rw.w.String(), "Server: edge\r\n") {
		t.Error("default Server header was not re-applied")
	}
}

func TestServerNameWithNewlinesCannotSplitHeaders(t *testing.T) {
	t.Parallel()

	s := &Server{
		Name:    "edge\r\nX-Injected: yes",
		Handler: func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
	}
	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := rw.w.String()
	if !strings.Contains(out, "Server: edge  X-Injected: yes\r\n") {
		t.Errorf("Server name was not stripped of newlines: %q", out)
	}
	head, _, _ := strings.Cut(out, "\r\n\r\n")
	if n := strings.Count(head, "\r\n"); n != 4 {
		t.Errorf("response has %d header lines, expecting 4: %q", n, out)
	}
}

func TestServerDefaultServerHeaderCannotBeAppendedInto(t *testing.T) {
	t.Parallel()

	// The default is served from a line shared by every connection, so a
	// handler appending to what Server() returns must not reach it.
	var second string
	requestNum := 0
	s := &Server{Name: "edge", Handler: func(ctx *RequestCtx) {
		requestNum++
		if requestNum == 1 {
			_ = append(ctx.Response.Header.Server(), 'X')
		}
		ctx.SetBodyString("x")
	}}
	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: x\r\n\r\nGET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := rw.w.String()
	if i := strings.LastIndex(out, "HTTP/1.1 200"); i >= 0 {
		second = out[i:]
	}
	if !strings.Contains(second, "Server: edge\r\n") {
		t.Errorf("the shared Server line was corrupted: %q", second)
	}
	if strings.Contains(out, "edgeX") {
		t.Errorf("append reached the cached line: %q", out)
	}
}

func TestServerExpectHandlerServerHeaderPrecedence(t *testing.T) {
	t.Parallel()

	// The configured name replaces a Server value set before the handler runs,
	// as the per-request Set it used to be did; the handler's own value wins.
	s := &Server{
		Name: "configured",
		ExpectHandler: func(ctx *RequestCtx) int {
			ctx.Response.Header.SetServer("expect")
			return StatusContinue
		},
		Handler: func(ctx *RequestCtx) {
			if string(ctx.Response.Header.Server()) != "configured" {
				t.Errorf("Server()=%q in the handler, expecting configured", ctx.Response.Header.Server())
			}
			if string(ctx.Path()) == "/override" {
				ctx.Response.Header.SetServer("handler")
			}
		},
	}
	ln := fasthttputil.NewInmemoryListener()
	serverCh := make(chan error, 1)
	go func() { serverCh <- s.Serve(ln) }()

	for _, tc := range []struct{ path, want string }{{"/", "configured"}, {"/override", "handler"}} {
		c, err := ln.Dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("POST " + tc.path + " HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\nhello")); err != nil {
			t.Fatal(err)
		}
		var resp Response
		if err := resp.Read(bufio.NewReader(c)); err != nil {
			t.Fatal(err)
		}
		if got := string(resp.Header.Server()); got != tc.want {
			t.Errorf("%s: Server=%q, expecting %q", tc.path, got, tc.want)
		}
		c.Close()
	}
	ln.Close()
	if err := <-serverCh; err != nil {
		t.Fatal(err)
	}
}

// IsTLS unwraps perIPConn; TLSConnectionState must agree with it.
func TestTLSConnectionStateThroughPerIPConn(t *testing.T) {
	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	serverSide, clientSide := net.Pipe()
	defer clientSide.Close()
	tlsServer := tls.Server(serverSide, &tls.Config{Certificates: []tls.Certificate{cert}})
	go func() {
		c := tls.Client(clientSide, &tls.Config{InsecureSkipVerify: true})
		_ = c.Handshake()
	}()
	if err := tlsServer.Handshake(); err != nil {
		t.Fatal(err)
	}

	var ctx RequestCtx
	ctx.c = &perIPConn{Conn: tlsServer}
	if !ctx.IsTLS() {
		t.Fatal("IsTLS() = false through perIPConn")
	}
	if ctx.TLSConnectionState() == nil {
		t.Fatal("IsTLS() reports TLS but TLSConnectionState() is nil")
	}
}

func TestServerKeepAliveRequestStateIsolation(t *testing.T) {
	t.Parallel()

	var requestNum int
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			requestNum++
			switch requestNum {
			case 1:
				// Contaminate every piece of per-request state a handler can reach.
				ctx.SetUserValue("k", "v")
				ctx.Request.Header.DisableNormalizing()
				ctx.Request.Header.DisableSpecialHeader()
				ctx.Request.Header.SetNoDefaultContentType(true)
				ctx.URI().SetPath("/mutated")
				ctx.URI().QueryArgs().Add("injected", "1")
				ctx.PostArgs().Add("injected", "1")
				ctx.Request.SetBodyString("contaminated")
				ctx.Request.UseHostHeader = true
			case 2:
				if v := ctx.UserValue("k"); v != nil {
					t.Errorf("user value leaked: %v", v)
				}
				if string(ctx.Path()) != "/second" {
					t.Errorf("unexpected path %q", ctx.Path())
				}
				if ctx.URI().QueryArgs().Has("injected") {
					t.Error("query args leaked")
				}
				if ctx.PostArgs().Has("injected") {
					t.Error("post args leaked")
				}
				if len(ctx.Request.Body()) != 0 {
					t.Errorf("body leaked: %q", ctx.Request.Body())
				}
				if ctx.Request.UseHostHeader {
					t.Error("UseHostHeader leaked")
				}
				if name := ctx.Request.Header.Peek("x-lower-case"); string(name) != "yes" {
					t.Errorf("normalization not restored: %q", name)
				}
			}
			ctx.SetBodyString("ok")
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET /first HTTP/1.1\r\nHost: a\r\n\r\n")
	rw.r.WriteString("GET /second HTTP/1.1\r\nHost: a\r\nX-Lower-Case: yes\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if requestNum != 2 {
		t.Fatalf("served %d requests, expecting 2", requestNum)
	}
}

func TestServerRequestBodyStreamWarningPipelined(t *testing.T) {
	for _, reduceMemoryUsage := range []bool{false, true} {
		t.Run(fmt.Sprintf("ReduceMemoryUsage_%v", reduceMemoryUsage), func(t *testing.T) {
			tl := &testLogger{}
			s := &Server{
				StreamRequestBody: true,
				ReduceMemoryUsage: reduceMemoryUsage,
				Logger:            tl,
				Handler: func(ctx *RequestCtx) {
					_ = ctx.Request.Body()
					ctx.SetStatusCode(StatusOK)
				},
			}

			ln := fasthttputil.NewInmemoryListener()
			defer ln.Close()

			go func() {
				_ = s.Serve(ln)
			}()

			c, err := ln.Dial()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			defer c.Close()

			req := "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nhello" +
				"POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\nConnection: close\r\n\r\nworld"
			if _, err = c.Write([]byte(req)); err != nil {
				t.Fatal(err)
			}

			br := bufio.NewReader(c)
			for i := range 2 {
				var resp Response
				if err := resp.Read(br); err != nil {
					t.Fatalf("request %d: unexpected error: %v", i+1, err)
				}
				if resp.StatusCode() != StatusOK {
					t.Fatalf("request %d: unexpected status code: %d", i+1, resp.StatusCode())
				}
			}

			tl.lock.Lock()
			out := tl.out
			tl.lock.Unlock()

			expectedWarning := "Request.Body() reads the entire stream into memory. " +
				"Use Request.BodyStream() or Request.BodyWriteTo() instead to avoid out-of-memory errors.\n"
			expectedOut := expectedWarning + expectedWarning

			if out != expectedOut {
				t.Fatalf("unexpected warnings: got %q, want %q (ReduceMemoryUsage=%v)", out, expectedOut, reduceMemoryUsage)
			}
		})
	}
}

func TestServerDiscardsUnreadStreamedBody(t *testing.T) {
	t.Parallel()

	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	next := "GET /next HTTP/1.1\r\nHost: x\r\n\r\n"

	// The first 8KiB of a fixed-length body are prefetched, so the rest of
	// the body is what the next request would be parsed from.
	body := strings.Repeat("a", 8*1024) + smuggled

	for _, tc := range []struct {
		name string
		req  string
	}{
		{
			name: "content-length",
			req: fmt.Sprintf("POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s",
				len(body), body),
		},
		{
			name: "chunked",
			req: fmt.Sprintf("POST /first HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n",
				len(body), body),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw := &readWriter{}
			rw.r.WriteString(tc.req)
			rw.r.WriteString(next)

			var paths []string
			s := Server{
				StreamRequestBody: true,
				Handler: func(ctx *RequestCtx) {
					paths = append(paths, string(ctx.Path()))
				},
			}
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(paths) != 2 || paths[0] != "/first" || paths[1] != "/next" {
				t.Fatalf("handler paths = %q; want [/first /next]", paths)
			}

			br := bufio.NewReader(&rw.w)
			var resp Response
			for range 2 {
				if err := resp.Read(br); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.ConnectionClose() {
					t.Fatal("unexpected 'Connection: close' response header")
				}
			}
		})
	}
}

func TestServerClosesConnOnLargeUnreadStreamedBody(t *testing.T) {
	t.Parallel()

	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := strings.Repeat("a", maxUnreadStreamBodySize) + smuggled

	rw := &readWriter{}
	fmt.Fprintf(&rw.r, "POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	rw.r.WriteString("GET /next HTTP/1.1\r\nHost: x\r\n\r\n")

	var paths []string
	s := Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
		},
	}
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(paths) != 1 || paths[0] != "/first" {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.ConnectionClose() {
		t.Fatal("expecting 'Connection: close' response header")
	}
	if br.Buffered() != 0 {
		t.Fatalf("unexpected data after the first response: %q", rw.w.String())
	}
}

func TestServerDiscardsStreamedBodyClosedByHandler(t *testing.T) {
	t.Parallel()

	// A handler that abandons the stream with CloseBodyStream instead of
	// reading it must not leave the unread body on the connection either.
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := strings.Repeat("a", 8*1024) + smuggled

	rw := &readWriter{}
	fmt.Fprintf(&rw.r, "POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	rw.r.WriteString("GET /next HTTP/1.1\r\nHost: x\r\n\r\n")

	var paths []string
	s := Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			ctx.Request.CloseBodyStream() //nolint:errcheck
		},
	}
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(paths) != 2 || paths[0] != "/first" || paths[1] != "/next" {
		t.Fatalf("handler paths = %q; want [/first /next]", paths)
	}
}

func TestServerSkipsDiscardOnHandlerConnectionClose(t *testing.T) {
	t.Parallel()

	// A handler that closes the connection must respond right away instead of
	// blocking on the rest of an unfinished chunked upload that never arrives.
	ln := fasthttputil.NewInmemoryListener()

	var mu sync.Mutex
	var paths []string
	s := &Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			mu.Lock()
			paths = append(paths, string(ctx.Path()))
			mu.Unlock()
			ctx.Response.Header.SetConnectionClose()
		},
	}
	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Only the chunked header is sent, the body chunks never follow.
	if _, err = conn.Write([]byte("POST /first HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	respCh := make(chan error, 1)
	go func() {
		var resp Response
		if rerr := resp.Read(bufio.NewReader(conn)); rerr != nil {
			respCh <- rerr
			return
		}
		if !resp.ConnectionClose() {
			respCh <- errors.New("expecting 'Connection: close' response header")
			return
		}
		respCh <- nil
	}()

	select {
	case err = <-respCh:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("no response: the server blocked on the unfinished body")
	}

	mu.Lock()
	if len(paths) != 1 || paths[0] != "/first" {
		mu.Unlock()
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}
	mu.Unlock()

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestServerClosesConnOnTimedOutStreamedBody(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	var mu sync.Mutex
	var paths []string
	handlerDone := make(chan struct{})
	h := func(ctx *RequestCtx) {
		mu.Lock()
		paths = append(paths, string(ctx.Path()))
		mu.Unlock()
		if string(ctx.Path()) == "/first" {
			<-handlerDone
		}
	}
	s := &Server{
		StreamRequestBody: true,
		Handler:           TimeoutHandler(h, testTimeout(20*time.Millisecond), "timeout"),
	}
	serverCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverCh)
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := strings.Repeat("a", 8*1024) + smuggled
	if _, err = fmt.Fprintf(conn, "POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	br := bufio.NewReader(conn)
	var resp Response
	if err = resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusRequestTimeout {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusRequestTimeout)
	}
	if !resp.ConnectionClose() {
		t.Fatal("expecting 'Connection: close' response header")
	}
	if _, err = br.ReadByte(); err != io.EOF {
		t.Fatalf("expecting the connection to be closed, got %v", err)
	}
	close(handlerDone)

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || paths[0] != "/first" {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}
}

func TestServerKeepsStreamFramingWhenHandlerMutatesRequest(t *testing.T) {
	t.Parallel()

	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	next := "GET /next HTTP/1.1\r\nHost: x\r\n\r\n"
	// The first 8KiB of a fixed-length body are prefetched, so the rest of the
	// body is what a desync would parse as the next request.
	body := strings.Repeat("a", 8*1024) + smuggled

	for _, tc := range []struct {
		name string
		read bool
	}{
		// Resetting the request without reading the body must not let the unread
		// bytes through: the drain has to use the framing captured when the
		// stream was created, not the now-cleared request header.
		{name: "reset-without-read", read: false},
		// Reading the whole body first and then resetting the request must not
		// make the drain read on into the next request.
		{name: "read-then-reset", read: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw := &readWriter{}
			fmt.Fprintf(&rw.r, "POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			rw.r.WriteString(next)

			var paths []string
			s := Server{
				StreamRequestBody: true,
				Handler: func(ctx *RequestCtx) {
					paths = append(paths, string(ctx.Path()))
					if string(ctx.Path()) != "/first" {
						return
					}
					if tc.read {
						if _, err := io.Copy(io.Discard, ctx.RequestBodyStream()); err != nil {
							t.Errorf("unexpected error reading body: %v", err)
						}
					}
					ctx.Request.Reset()
				},
			}
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(paths) != 2 || paths[0] != "/first" || paths[1] != "/next" {
				t.Fatalf("handler paths = %q; want [/first /next]", paths)
			}
		})
	}
}

func TestServerLetsResponseConsumeStreamedBody(t *testing.T) {
	t.Parallel()

	// A handler may stream the response body straight from the request body.
	// The drain must run after the response has been written, so the response
	// still gets the bytes instead of finding an already-drained stream, and
	// closing the response body must not release the request stream before
	// the drain reads it.
	payload := "hello streamed body req"
	next := "GET /next HTTP/1.1\r\nHost: x\r\n\r\n"

	for _, tc := range []struct {
		name     string
		body     func(ctx *RequestCtx)
		compress bool
	}{
		{
			name: "limit-reader",
			body: func(ctx *RequestCtx) {
				n := len(payload)
				ctx.Response.SetBodyStream(io.LimitReader(ctx.RequestBodyStream(), int64(n)), n)
			},
		},
		{
			// The request stream itself is the response body: writing the
			// response closes it, which must not return it to the pool.
			name: "direct",
			body: func(ctx *RequestCtx) {
				ctx.Response.SetBodyStream(ctx.RequestBodyStream(), len(payload))
			},
		},
		{
			// Same, wrapped by the compressed body stream.
			name:     "compressed",
			compress: true,
			body: func(ctx *RequestCtx) {
				ctx.Response.SetBodyStream(ctx.RequestBodyStream(), len(payload))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw := &readWriter{}
			fmt.Fprintf(&rw.r, "POST /first HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
			rw.r.WriteString(next)

			var paths []string
			h := func(ctx *RequestCtx) {
				paths = append(paths, string(ctx.Path()))
				if string(ctx.Path()) == "/first" {
					tc.body(ctx)
				}
			}
			if tc.compress {
				h = CompressHandler(h)
			}
			s := Server{
				StreamRequestBody: true,
				Handler:           h,
			}
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(paths) != 2 || paths[0] != "/first" || paths[1] != "/next" {
				t.Fatalf("handler paths = %q; want [/first /next]", paths)
			}

			br := bufio.NewReader(&rw.w)
			var resp Response
			if err := resp.Read(br); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			body := resp.Body()
			if tc.compress {
				var err error
				if body, err = resp.BodyGunzip(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if string(body) != payload {
				t.Fatalf("response body = %q; want %q", body, payload)
			}
			if resp.ConnectionClose() {
				t.Fatal("unexpected 'Connection: close' response header")
			}
			if err := resp.Read(br); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestServerCompressedGatewayWriteFailure(t *testing.T) {
	t.Parallel()
	upstream, origin := net.Pipe()
	defer upstream.Close()
	defer origin.Close()
	if err := origin.SetDeadline(time.Now().Add(testTimeout(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	hc := HostClient{
		Addr:               "upstream:80",
		StreamResponseBody: true,
		Dial:               func(string) (net.Conn, error) { return upstream, nil },
	}
	cleaned := make(chan struct{})
	s := Server{Handler: CompressHandler(func(ctx *RequestCtx) {
		ctx.SetUserValue("cleanup", &closerWithRequestCtx{closeFunc: func(*RequestCtx) error {
			close(cleaned)
			return nil
		}})
		if err := hc.Do(&ctx.Request, &ctx.Response); err != nil {
			t.Error(err)
		}
	})}
	client, done := streamCompatServeConn(t, &s)
	if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: upstream\r\nAccept-Encoding: gzip\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	var req Request
	if err := req.Read(bufio.NewReader(origin)); err != nil {
		t.Fatal(err)
	}
	// The compressor can send the first chunk, but cannot finish the upstream
	// response until the origin sends its trailers.
	if _, err := io.WriteString(origin, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n1\r\nx\r\n"); err != nil {
		t.Fatal(err)
	}
	streamClose(t, client)
	if err := streamAwait(t, done, "failed response write"); err == nil {
		t.Fatal("expected response write error")
	}
	select {
	case <-cleaned:
		t.Error("context released before upstream trailers arrived")
	default:
	}
	if _, err := io.WriteString(origin, "0\r\nX-End: yes\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	streamAwait(t, cleaned, "gateway context cleanup")
}

func TestServerCompressedEchoWriteFailure(t *testing.T) {
	reading, resume := make(chan struct{}), make(chan struct{})
	tail := make(chan string, 1)
	cleaned := make(chan struct{})
	s := Server{
		StreamRequestBody: true,
		Handler: CompressHandler(func(ctx *RequestCtx) {
			ctx.SetUserValue("cleanup", &closerWithRequestCtx{closeFunc: func(*RequestCtx) error {
				close(cleaned)
				return nil
			}})
			r := ctx.RequestBodyStream()
			first := true
			ctx.SetBodyStream(bodyReadFunc(func(p []byte) (int, error) {
				if first {
					first = false
					return r.Read(p[:1])
				}
				// Hold the compressor between reads until the response write
				// has failed and the server has closed the connection.
				close(reading)
				<-resume
				n, err := r.Read(p)
				tail <- string(p[:n])
				return n, err
			}), -1)
		}),
	}
	client, serverDone := streamCompatServeConn(t, &s)
	if _, err := io.WriteString(client, "POST / HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\nContent-Length: 2\r\n\r\nab"); err != nil {
		t.Fatal(err)
	}
	streamAwait(t, reading, "second compression read")
	streamClose(t, client)
	if err := streamAwait(t, serverDone, "failed response write"); err == nil {
		t.Fatal("expected response write error")
	}
	close(resume)
	if got := streamAwait(t, tail, "remaining request body"); got != "b" {
		t.Fatalf("remaining request body = %q, want b", got)
	}
	streamAwait(t, cleaned, "request cleanup")
}

func TestServerKeepsConnWhenResponseConsumesLargeStreamedBody(t *testing.T) {
	t.Parallel()

	payload := strings.Repeat("x", maxUnreadStreamBodySize+1)
	next := "GET /next HTTP/1.1\r\nHost: x\r\n\r\n"

	for _, tc := range []struct {
		name     string
		body     func(*RequestCtx)
		wantBody string
	}{
		{
			name: "direct",
			body: func(ctx *RequestCtx) {
				ctx.Response.SetBodyStream(ctx.RequestBodyStream(), len(payload))
			},
			wantBody: payload,
		},
		{
			name: "wrapped",
			body: func(ctx *RequestCtx) {
				ctx.Response.SetBodyStream(io.LimitReader(ctx.RequestBodyStream(), int64(len(payload))), len(payload))
			},
			wantBody: payload,
		},
		{
			name: "wrapped-leaves-small-tail",
			body: func(ctx *RequestCtx) {
				n := len(payload) - 128
				ctx.Response.SetBodyStream(io.LimitReader(ctx.RequestBodyStream(), int64(n)), n)
			},
			wantBody: payload[:len(payload)-128],
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw := &readWriter{}
			fmt.Fprintf(&rw.r, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
			rw.r.WriteString(next)

			var paths []string
			s := Server{
				StreamRequestBody: true,
				Handler: func(ctx *RequestCtx) {
					paths = append(paths, string(ctx.Path()))
					if string(ctx.Path()) == "/echo" {
						tc.body(ctx)
					}
				},
			}
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(paths) != 2 || paths[0] != "/echo" || paths[1] != "/next" {
				t.Fatalf("handler paths = %q; want [/echo /next]", paths)
			}

			br := bufio.NewReader(&rw.w)
			var resp Response
			if err := resp.Read(br); err != nil {
				t.Fatalf("unexpected error reading echo response: %v", err)
			}
			if string(resp.Body()) != tc.wantBody {
				t.Fatal("unexpected echo response body")
			}
			if resp.ConnectionClose() {
				t.Fatal("echo response unexpectedly closes the connection")
			}
			if err := resp.Read(br); err != nil {
				t.Fatalf("unexpected error reading next response: %v", err)
			}
		})
	}
}

func TestServerClosesConnWhenResponseStreamLeavesLargeBodyUnread(t *testing.T) {
	t.Parallel()

	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := strings.Repeat("a", maxUnreadStreamBodySize) + smuggled
	rw := &readWriter{}
	fmt.Fprintf(&rw.r, "POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	rw.r.WriteString("GET /next HTTP/1.1\r\nHost: x\r\n\r\n")

	var paths []string
	s := Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			paths = append(paths, string(ctx.Path()))
			ctx.Response.SetBodyStream(strings.NewReader("ok"), 2)
		},
	}
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(paths) != 1 || paths[0] != "/first" {
		t.Fatalf("handler paths = %q; want only [/first]", paths)
	}

	br := bufio.NewReader(&rw.w)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error reading response: %v", err)
	}
	if string(resp.Body()) != "ok" {
		t.Fatalf("response body = %q; want ok", resp.Body())
	}
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("expected the connection to close after the response, got %v", err)
	}
}

func TestServerFlushesResponseBeforeDiscardingStreamedBody(t *testing.T) {
	t.Parallel()

	client, server := net.Pipe()
	done := make(chan struct{})
	s := Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			ctx.SetBodyString("rejected")
		},
	}
	go func() {
		defer close(done)
		_ = s.ServeConn(server)
		_ = server.Close()
	}()
	defer func() {
		_ = client.Close()
		<-done
	}()

	// The handler can respond from the headers alone. The client has not sent
	// the chunked body yet, so draining it must not hold the response back.
	if _, err := client.Write([]byte("POST /first HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")); err != nil {
		t.Fatalf("unexpected write error: %v", err)
	}
	if err := client.SetReadDeadline(time.Now().Add(testTimeout(time.Second))); err != nil {
		t.Fatalf("unexpected deadline error: %v", err)
	}
	var resp Response
	if err := resp.Read(bufio.NewReader(client)); err != nil {
		t.Fatalf("no prompt response before sending the body: %v", err)
	}
	if string(resp.Body()) != "rejected" {
		t.Fatalf("response body = %q; want rejected", resp.Body())
	}
}

func TestServerKeepsPrefetchedBodyWhenHandlerResetsRequest(t *testing.T) {
	// Not parallel: the check below needs the pool to hand back the buffer
	// that was just put into it.

	// With ReduceMemoryUsage the request body buffer goes back to the pool once
	// the handler has returned. The stream's prefetched bytes live in that
	// buffer and the server still drains them then, so the buffer must not be
	// pooled, and reused by another request, before the stream is released.
	smuggled := "GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n"
	body := strings.Repeat("a", 8*1024) + smuggled

	for _, tc := range []struct {
		name        string
		closeStream bool
	}{
		{name: "reset"},
		// Closing the stream first takes it off the request, but the server
		// still drains it, so the buffer has to be kept all the same.
		{name: "close-then-reset", closeStream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw := &readWriter{}
			fmt.Fprintf(&rw.r, "POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			rw.r.WriteString("GET /next HTTP/1.1\r\nHost: x\r\n\r\n")

			var paths []string
			written := make(chan struct{})
			s := Server{
				StreamRequestBody: true,
				ReduceMemoryUsage: true,
				Handler: func(ctx *RequestCtx) {
					paths = append(paths, string(ctx.Path()))
					if string(ctx.Path()) != "/first" {
						return
					}
					prefetched := ctx.Request.body
					if tc.closeStream {
						ctx.Request.CloseBodyStream() //nolint:errcheck
					}
					ctx.Request.Reset()
					// Another request would get the pooled buffer now and write to it
					// while the drain still reads the prefetched bytes from it.
					bb := requestBodyPool.Get()
					if bb == prefetched {
						t.Error("prefetched body buffer was pooled while the stream still reads it")
					}
					go func() {
						bb.SetString("reused by another request")
						close(written)
					}()
				},
			}
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			<-written

			if len(paths) != 2 || paths[0] != "/first" || paths[1] != "/next" {
				t.Fatalf("handler paths = %q; want [/first /next]", paths)
			}
		})
	}
}

// The first bytes of a streamed request body are read ahead into the buffer
// of the request's body. A handler can hold on to the stream while it replaces
// the body, and what it sets as the body then mustn't overwrite them.
func TestServerRequestStreamOutlivesReplacedBody(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := 0; b.Len() < 20<<10; i++ {
		fmt.Fprintf(&b, "line %d;", i)
	}
	body := b.String()

	for _, tc := range []struct {
		handler RequestHandler
		name    string
		want    string
	}{
		{
			name: "SetBody",
			handler: func(ctx *RequestCtx) {
				ctx.SetBodyStream(ctx.RequestBodyStream(), len(body))
				ctx.Request.SetBody([]byte("another body"))
			},
			want: body,
		},
		{
			name: "SetBodyString",
			handler: func(ctx *RequestCtx) {
				ctx.SetBodyStream(ctx.RequestBodyStream(), len(body))
				ctx.Request.SetBodyString("another body")
			},
			want: body,
		},
		{
			name: "ResetBody",
			handler: func(ctx *RequestCtx) {
				ctx.SetBodyStream(ctx.RequestBodyStream(), len(body))
				ctx.Request.ResetBody()
				ctx.Request.AppendBodyString("another body")
			},
			want: body,
		},
		{
			name: "SetBodyStream",
			handler: func(ctx *RequestCtx) {
				ctx.Request.SetBodyStream(io.MultiReader(strings.NewReader("prefix;"), ctx.RequestBodyStream()), -1)
				ctx.SetBody(ctx.Request.Body())
			},
			want: "prefix;" + body,
		},
		{
			name: "SwapBody",
			handler: func(ctx *RequestCtx) {
				ctx.SetBodyStream(ctx.RequestBodyStream(), len(body))
				ctx.Request.CloseBodyStream() //nolint:errcheck
				old := ctx.Request.SwapBody([]byte("another body"))
				if len(old) == 0 || !strings.HasPrefix(body, string(old)) {
					t.Errorf("SwapBody returned %.40q... Expecting the start of the body", old)
				}
				clear(old) // The handler can do with the old body what it wants.
			},
			want: body,
		},
		{
			name: "ReadBody",
			handler: func(ctx *RequestCtx) {
				ctx.SetBodyStream(ctx.RequestBodyStream(), len(body))
				ctx.Request.CloseBodyStream() //nolint:errcheck
				another := "another body"
				if err := ctx.Request.ReadBody(bufio.NewReader(strings.NewReader(another)), len(another), 0); err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			},
			want: body,
		},
		{
			// The text of the error is the body then.
			name: "BodyUncompressedWithLimit",
			handler: func(ctx *RequestCtx) {
				stream := ctx.RequestBodyStream()
				if _, err := ctx.Request.BodyUncompressedWithLimit(1); !errors.Is(err, ErrBodyTooLarge) {
					t.Errorf("unexpected error %v. Expecting %v", err, ErrBodyTooLarge)
				}
				ctx.SetBodyStream(stream, -1)
			},
			want: body[2:], // It reads a byte more to know that there is one.
		},
		{
			// Another goroutine reads the stream before the body is replaced.
			name: "SetBodyStreamWriter",
			handler: func(ctx *RequestCtx) {
				stream := ctx.RequestBodyStream()
				ctx.Request.SetBodyStreamWriter(func(w *bufio.Writer) {
					w.WriteString("prefix;") //nolint:errcheck
					io.Copy(w, stream)       //nolint:errcheck
				})
				ctx.SetBody(ctx.Request.Body())
			},
			want: "prefix;" + body,
		},
	} {
		for _, reduce := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ReduceMemoryUsage=%v", tc.name, reduce), func(t *testing.T) {
				t.Parallel()

				s := &Server{
					ReduceMemoryUsage: reduce,
					StreamRequestBody: true,
					Logger:            &testLogger{}, // Body warns about reading a stream.
					Handler: func(ctx *RequestCtx) {
						if ctx.IsPost() {
							tc.handler(ctx)
						} else {
							ctx.SetBodyString("next")
						}
					},
				}
				rw := &readWriter{}
				fmt.Fprintf(&rw.r, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				rw.r.WriteString("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				br := bufio.NewReader(&rw.w)
				for _, want := range []string{tc.want, "next"} {
					var resp Response
					if err := resp.Read(br); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if got := string(resp.Body()); got != want {
						t.Fatalf("got a body of %d bytes, %.60q... Expecting %d bytes, %.60q...", len(got), got, len(want), want)
					}
				}
			})
		}
	}
}

// The stream of a request goes back to a pool, so a context that does must not
// lead to the stream of its last request.
func TestServerReleasedCtxHasNoRequestStream(t *testing.T) {
	t.Parallel()

	var ctx *RequestCtx
	s := &Server{
		StreamRequestBody: true,
		DisableKeepalive:  true,
		Handler:           func(c *RequestCtx) { ctx = c },
	}
	rw := &readWriter{}
	rw.r.WriteString("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nbody")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ctx == nil {
		t.Fatal("the handler didn't run")
	}
	if ctx.Request.serverStream != nil {
		t.Fatal("the released context still has the request stream")
	}
}

// The stream of a hijacked request can be read for as long as its connection is
// used. So the buffer that it reads from doesn't go back to the pool with the
// context, once the hijack handler has returned.
func TestHijackedRequestStreamOutlivesContext(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("a", 1000)
	var stream io.Reader
	released := make(chan struct{})
	s := &Server{
		KeepHijackedConns: true,
		ReduceMemoryUsage: true,
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			stream = ctx.RequestBodyStream()
			// The response is reset after the request.
			ctx.Response.SetCompletionCallback(func() {
				b := requestBodyPool.Get().B
				b = b[:cap(b)]
				for i := range b {
					b[i] = 'x'
				}
				close(released)
			})
			ctx.Hijack(func(net.Conn) {})
		},
	}
	rw := &readWriter{}
	fmt.Fprintf(&rw.r, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-released:
	case <-time.After(testTimeout(5 * time.Second)):
		t.Fatal("timeout")
	}
	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(got) != body {
		t.Fatalf("the stream is %d bytes, %.40q... Expecting %d bytes, %.40q...", len(got), got, len(body), body)
	}
}

func TestRequestCtxDeadlines(t *testing.T) {
	t.Parallel()

	// When connection is nil
	var ctx RequestCtx
	d := time.Now().Add(time.Second)
	if err := ctx.SetReadDeadline(d); !errors.Is(err, ErrNilConnection) {
		t.Fatalf("expected ErrNilConnection, got %v", err)
	}
	if err := ctx.SetWriteDeadline(d); !errors.Is(err, ErrNilConnection) {
		t.Fatalf("expected ErrNilConnection, got %v", err)
	}

	ctx.Init(&Request{}, nil, nil)
	if err := ctx.Conn().SetDeadline(d); !errors.Is(err, ErrNilConnection) {
		t.Fatalf("SetDeadline after Init: got %v, want ErrNilConnection", err)
	}
	if err := ctx.SetReadDeadline(d); !errors.Is(err, ErrNilConnection) {
		t.Fatalf("SetReadDeadline after Init: got %v, want ErrNilConnection", err)
	}
	if err := ctx.SetWriteDeadline(d); !errors.Is(err, ErrNilConnection) {
		t.Fatalf("SetWriteDeadline after Init: got %v, want ErrNilConnection", err)
	}

	// When connection is present
	rw := &readWriter{}
	ctx.c = rw
	if err := ctx.SetReadDeadline(d); err != nil {
		t.Fatalf("unexpected error from SetReadDeadline: %v", err)
	}
	if err := ctx.SetWriteDeadline(d); err != nil {
		t.Fatalf("unexpected error from SetWriteDeadline: %v", err)
	}
}

func TestServerTimeoutHandlerKeepAliveDeadlineCleared(t *testing.T) {
	t.Parallel()

	serverDateOnce.Do(updateServerDate) // Its refresh goroutine must not start inside the bubble.
	// In a bubble the timeout fires only once the handler is blocked.
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Second) // A failed test still has to outlast the first handler.

		var reqNum atomic.Int64
		s := &Server{
			ReadTimeout:  0,
			WriteTimeout: 0,
			Handler: TimeoutHandler(func(ctx *RequestCtx) {
				n := reqNum.Add(1)
				if n == 1 {
					if err := ctx.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
						t.Errorf("unexpected SetReadDeadline error: %v", err)
					}
					time.Sleep(50 * time.Millisecond)
				} else {
					ctx.SetBodyString("ok-2")
				}
			}, 10*time.Millisecond, "timeout"),
		}

		pc := fasthttputil.NewPipeConns()
		go s.ServeConn(pc.Conn1()) //nolint:errcheck
		c := pc.Conn2()
		defer c.Close()

		br := bufio.NewReader(c)

		// First request: triggers timeout
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		var resp1 Response
		if err := resp1.Read(br); err != nil {
			t.Fatalf("reading response 1: %v", err)
		}
		if resp1.StatusCode() != StatusRequestTimeout {
			t.Fatalf("unexpected status code: %d", resp1.StatusCode())
		}

		// Wait for the 100ms deadline to expire
		time.Sleep(150 * time.Millisecond)

		// Second request on the same keep-alive connection: should succeed
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: a\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		var resp2 Response
		if err := resp2.Read(br); err != nil {
			t.Fatalf("reading response 2: %v", err)
		}
		if string(resp2.Body()) != "ok-2" {
			t.Fatalf("unexpected response 2 body: %q", string(resp2.Body()))
		}
	})
}

func TestServerWriteTimeoutAfterHandlerDeadline(t *testing.T) {
	t.Parallel()

	s := &Server{
		WriteTimeout: 10 * time.Millisecond,
		Handler: func(ctx *RequestCtx) {
			if err := ctx.SetWriteDeadline(time.Time{}); err != nil {
				t.Error(err)
			}
		},
	}
	server, client := net.Pipe()
	defer client.Close()
	done := make(chan error, 1)
	go func() { done <- s.ServeConn(server) }()

	if err := client.SetDeadline(time.Now().Add(testTimeout(time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := resp.Read(bufio.NewReader(client)); err != nil {
		t.Fatal(err)
	}
	// Leave the error response unread so the write can only finish by timing out.
	if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nInvalid Header\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a malformed request error")
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("ServeConn blocked writing the error response")
	}
}

func TestServerWriteTimeoutAfterIdle(t *testing.T) {
	t.Parallel()

	// The write timeout of a response that the server writes before the
	// handler runs starts at that response, not at the previous one.
	const writeTimeout = 100 * time.Millisecond
	for _, handlerDeadline := range []bool{false, true} {
		for name, tc := range map[string]struct{ request, want string }{
			"continue": {
				"POST / HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 1\r\n\r\n",
				"HTTP/1.1 100 Continue\r\n",
			},
			"error": {"GET / HTTP/1.1\r\nInvalid Header\r\n\r\n", "HTTP/1.1 400 Bad Request\r\n"},
		} {
			t.Run(fmt.Sprintf("%s/handlerDeadline=%v", name, handlerDeadline), func(t *testing.T) {
				t.Parallel()

				s := &Server{
					WriteTimeout: writeTimeout,
					Handler: func(ctx *RequestCtx) {
						if !handlerDeadline {
							return
						}
						if err := ctx.SetWriteDeadline(time.Time{}); err != nil {
							t.Error(err)
						}
					},
					// The time that the error handler takes doesn't count either.
					ErrorHandler: func(ctx *RequestCtx, err error) {
						time.Sleep(2 * writeTimeout)
						defaultErrorHandler(ctx, err)
					},
				}
				server, client := net.Pipe()
				defer client.Close()
				go s.ServeConn(server) //nolint:errcheck

				if err := client.SetDeadline(time.Now().Add(testTimeout(time.Second))); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				br := bufio.NewReader(client)
				var resp Response
				if err := resp.Read(br); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * writeTimeout)
				if _, err := io.WriteString(client, tc.request); err != nil {
					t.Fatal(err)
				}
				if line, err := br.ReadString('\n'); err != nil || line != tc.want {
					t.Fatalf("response line = %q, %v; want %q", line, err, tc.want)
				}
			})
		}
	}
}

type writeDeadlineRecorder struct {
	readWriter

	deadlines []time.Time
}

func (c *writeDeadlineRecorder) SetWriteDeadline(t time.Time) error {
	c.deadlines = append(c.deadlines, t)
	return nil
}

func TestHeaderReceivedWriteTimeoutKeepAlive(t *testing.T) {
	t.Parallel()

	c := &writeDeadlineRecorder{}
	c.r.WriteString("GET /first HTTP/1.1\r\nHost: a\r\n\r\n" +
		"GET /second HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")
	s := &Server{
		HeaderReceived: func(h *RequestHeader) RequestConfig {
			if string(h.RequestURI()) == "/first" {
				return RequestConfig{ReadTimeout: time.Second, WriteTimeout: time.Minute}
			}
			return RequestConfig{}
		},
		Handler: func(*RequestCtx) {},
	}
	if err := s.ServeConn(c); err != nil {
		t.Fatal(err)
	}
	// Clearing the first request's read deadline must leave the server's
	// write timeout tracked so the second response can remove it.
	if len(c.deadlines) != 2 || c.deadlines[0].IsZero() || !c.deadlines[1].IsZero() {
		t.Fatalf("expected a write deadline followed by a reset, got %v", c.deadlines)
	}
}

func TestServerKeepsWriteDeadlineOfOthers(t *testing.T) {
	t.Parallel()

	const malformed = "GET / HTTP/1.1\r\nInvalid Header\r\n\r\n"
	handlerDeadline := time.Now().Add(time.Hour)
	for name, tc := range map[string]struct {
		server   *Server
		requests string
		want     func(deadlines []time.Time) bool
	}{
		// Without a write timeout the deadline belongs to the ServeConn caller.
		"error response": {
			server:   &Server{},
			requests: malformed,
			want:     func(deadlines []time.Time) bool { return len(deadlines) == 0 },
		},
		"expect handler": {
			server: &Server{
				WriteTimeout: time.Minute,
				ExpectHandler: func(ctx *RequestCtx) int {
					if err := ctx.SetWriteDeadline(handlerDeadline); err != nil {
						t.Error(err)
					}
					return StatusContinue
				},
			},
			requests: "POST / HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 1\r\n\r\nx",
			want: func(deadlines []time.Time) bool {
				for _, d := range deadlines {
					if !d.IsZero() && !d.Equal(handlerDeadline) {
						return false
					}
				}
				return len(deadlines) > 0 && deadlines[0].Equal(handlerDeadline)
			},
		},
		// The timeout of a request config doesn't carry over to a request
		// whose headers can't be read.
		"request config": {
			server: &Server{
				HeaderReceived: func(*RequestHeader) RequestConfig {
					return RequestConfig{WriteTimeout: time.Minute}
				},
			},
			requests: "GET / HTTP/1.1\r\nHost: a\r\n\r\n" + malformed,
			want: func(deadlines []time.Time) bool {
				return len(deadlines) == 2 && !deadlines[0].IsZero() && deadlines[1].IsZero()
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &writeDeadlineRecorder{}
			c.r.WriteString(tc.requests)
			tc.server.Handler = func(ctx *RequestCtx) {}
			tc.server.ServeConn(c) //nolint:errcheck
			if !tc.want(c.deadlines) {
				t.Fatalf("the server set write deadlines %v", c.deadlines)
			}
		})
	}
}

func TestServerPipelinedWriteDeadline(t *testing.T) {
	t.Parallel()

	var reqNum atomic.Int64
	var req1Arrived time.Time
	req1Done := make(chan struct{})

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			n := reqNum.Add(1)
			if n == 1 {
				if err := ctx.SetWriteDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
					t.Errorf("SetWriteDeadline error: %v", err)
				}
				ctx.SetBodyString("response-1")
			} else {
				<-req1Done
				time.Sleep(120 * time.Millisecond)
				ctx.SetBodyString("response-2")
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

	// Send two pipelined requests
	pipelined := "GET /1 HTTP/1.1\r\nHost: a\r\n\r\nGET /2 HTTP/1.1\r\nHost: a\r\n\r\n"
	if _, err := c.Write([]byte(pipelined)); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(c)
	start := time.Now()

	var resp1 Response
	if err := resp1.Read(br); err != nil {
		t.Fatalf("reading response 1: %v", err)
	}
	req1Arrived = time.Now()
	close(req1Done)

	if string(resp1.Body()) != "response-1" {
		t.Fatalf("unexpected response 1 body: %q", string(resp1.Body()))
	}
	// First response must arrive before the 120ms second request sleep
	if elapsed := req1Arrived.Sub(start); elapsed >= 80*time.Millisecond {
		t.Fatalf("response 1 was delayed by pipelining: took %v, expected < 80ms", elapsed)
	}

	var resp2 Response
	if err := resp2.Read(br); err != nil {
		t.Fatalf("reading response 2: %v", err)
	}
	if string(resp2.Body()) != "response-2" {
		t.Fatalf("unexpected response 2 body: %q", string(resp2.Body()))
	}
}

func TestServerTimeoutHandlerConcurrentAddressesAndDeadlines(t *testing.T) {
	t.Parallel()

	timeoutFinished := make(chan struct{})
	responded := make(chan struct{})
	s := &Server{
		Handler: TimeoutHandler(func(ctx *RequestCtx) {
			// Wait until the timeout response has reached the client.
			select {
			case <-responded:
			case <-t.Context().Done():
				return
			}

			logger := ctx.Logger()
			// Concurrently call RemoteAddr, LocalAddr, Logger, and deadlines
			var wg sync.WaitGroup
			for range 5 {
				wg.Go(func() {
					remote := ctx.RemoteAddr()
					if remote == nil || remote.String() == "0.0.0.0:0" {
						t.Errorf("unexpected RemoteAddr: %v", remote)
					}
					local := ctx.LocalAddr()
					if local == nil || local.String() == "0.0.0.0:0" {
						t.Errorf("unexpected LocalAddr: %v", local)
					}
					ip := ctx.RemoteIP()
					if ip == nil || ip.IsUnspecified() {
						t.Errorf("unexpected RemoteIP: %v", ip)
					}
					logger.Printf("test log after timeout")

					err := ctx.SetReadDeadline(time.Now().Add(time.Second))
					if !errors.Is(err, ErrDeadlineUpdatesDisabled) {
						t.Errorf("expected ErrDeadlineUpdatesDisabled, got %v", err)
					}
					err = ctx.SetWriteDeadline(time.Now().Add(time.Second))
					if !errors.Is(err, ErrDeadlineUpdatesDisabled) {
						t.Errorf("expected ErrDeadlineUpdatesDisabled, got %v", err)
					}
				})
			}
			wg.Wait()
			close(timeoutFinished)
		}, 10*time.Millisecond, "timeout"),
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

	br := bufio.NewReader(c)
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("reading response: %v", err)
	}
	if resp.StatusCode() != StatusRequestTimeout {
		t.Fatalf("unexpected status code: %d", resp.StatusCode())
	}
	close(responded)

	select {
	case <-timeoutFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out handler did not finish in time")
	}
}

func TestServerKeepBodyBufferWithPoolSizeLimit(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	SetBodySizePoolLimit(1024, 1024)
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	payload := bytes.Repeat([]byte("x"), 2048)

	s := &Server{
		ReduceMemoryUsage: false,
	}

	t.Run("DefaultServerReuseAppliesPoolLimit", func(t *testing.T) {
		ctx := s.acquireCtx(nil)
		defer s.releaseCtx(ctx)

		if ctx.Request.KeepBodyBuffer || ctx.Response.KeepBodyBuffer {
			t.Fatalf("expected KeepBodyBuffer to be false by default on acquired ctx")
		}

		ctx.Request.SetBody(payload)
		ctx.Response.SetBody(payload)
		if ctx.Request.body == nil || cap(ctx.Request.body.B) <= 1024 {
			t.Fatalf("expected request buffer capacity > 1024")
		}
		if ctx.Response.body == nil || cap(ctx.Response.body.B) <= 1024 {
			t.Fatalf("expected response buffer capacity > 1024")
		}

		ctx.Request.Reset()
		ctx.Response.Reset()

		if ctx.Request.body != nil {
			t.Fatalf("expected ctx.Request.body to be nil after Reset when exceeding pool size limit")
		}
		if ctx.Response.body != nil {
			t.Fatalf("expected ctx.Response.body to be nil after Reset when exceeding pool size limit")
		}

		smallPayload := bytes.Repeat([]byte("y"), 512)
		ctx.Request.SetBody(smallPayload)
		ctx.Response.SetBody(smallPayload)
		reqBuf := ctx.Request.body
		respBuf := ctx.Response.body

		ctx.Request.Reset()
		ctx.Response.Reset()

		if ctx.Request.body == nil || ctx.Request.body != reqBuf {
			t.Fatalf("expected ctx.Request.body to be preserved across Reset when within pool limit")
		}
		if ctx.Response.body == nil || ctx.Response.body != respBuf {
			t.Fatalf("expected ctx.Response.body to be preserved across Reset when within pool limit")
		}
	})

	t.Run("ExplicitHandlerOptInRetainsLargeBuffer", func(t *testing.T) {
		ctx := s.acquireCtx(nil)
		defer s.releaseCtx(ctx)

		ctx.Request.KeepBodyBuffer = true
		ctx.Response.KeepBodyBuffer = true

		ctx.Request.SetBody(payload)
		ctx.Response.SetBody(payload)
		reqBuf := ctx.Request.body
		respBuf := ctx.Response.body

		ctx.Request.Reset()
		ctx.Response.Reset()

		if ctx.Request.body == nil || ctx.Request.body != reqBuf {
			t.Fatalf("expected ctx.Request.body to be retained when handler explicitly set KeepBodyBuffer=true")
		}
		if ctx.Response.body == nil || ctx.Response.body != respBuf {
			t.Fatalf("expected ctx.Response.body to be retained when handler explicitly set KeepBodyBuffer=true")
		}
	})
}

func TestServerBodyBufferOverridesEndWithRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		reduce bool
	}{
		{"reuse", false}, {"reduce memory", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cleanups int
			s := &Server{
				ReduceMemoryUsage: tc.reduce,
				Handler: func(ctx *RequestCtx) {
					if ctx.Request.KeepBodyBuffer || ctx.Response.KeepBodyBuffer {
						t.Error("inherited a previous handler's KeepBodyBuffer")
					}
					if ctx.UserValue("check") != nil || ctx.Response.Header.Peek("X-Previous") != nil {
						t.Error("inherited a user value or response header")
					}
					ctx.Response.Header.Set("X-Previous", "yes")
					ctx.Request.KeepBodyBuffer = true
					ctx.Response.KeepBodyBuffer = true
					ctx.SetBodyString("response")
					ctx.SetUserValue("check", &closerWithRequestCtx{ctx: ctx, closeFunc: func(c *RequestCtx) error {
						cleanups++
						if c.Request.KeepBodyBuffer || c.Response.KeepBodyBuffer {
							t.Error("KeepBodyBuffer still set during request cleanup")
						}
						if string(c.PostBody()) != "abc" || string(c.Response.Body()) != "response" {
							t.Error("body reset before user values were closed")
						}
						return nil
					}})
				},
			}
			// An empty reader between requests exercises the fallback that
			// releases the context with ReduceMemoryUsage.
			c := &oneByteReadWriter{}
			const head = "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n"
			c.r.WriteString(head + "\r\nabc" + head + "Connection: close\r\n\r\nabc")
			if err := s.ServeConn(c); err != nil {
				t.Fatal(err)
			}
			if cleanups != 2 {
				t.Fatalf("got %d cleanups, want 2", cleanups)
			}
		})
	}
}

func TestServerKeepBodyBufferClearedBetweenRequests(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	SetBodySizePoolLimit(1024, 1024)
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	payload := strings.Repeat("x", 2048)
	requestNum := 0
	var reqBodyRetained, respBodyRetained bool
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			requestNum++
			if requestNum == 1 {
				ctx.Request.KeepBodyBuffer = true
				ctx.Response.KeepBodyBuffer = true
				ctx.SetBodyString(payload)
				return
			}
			reqBodyRetained = ctx.Request.body != nil && cap(ctx.Request.body.B) > 1024
			respBodyRetained = ctx.Response.body != nil && cap(ctx.Response.body.B) > 1024
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 2048\r\n\r\n" + payload)
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if requestNum != 2 {
		t.Fatalf("expected 2 requests, got %d", requestNum)
	}
	if reqBodyRetained {
		t.Fatalf("expected the request body buffer over the pool size limit to be released before the next request")
	}
	if respBodyRetained {
		t.Fatalf("expected the response body buffer over the pool size limit to be released before the next request")
	}
}

// Not parallel: SetBodySizePoolLimit is global, and other tests would take the
// buffer from the pool.
func TestServerPoolLimitForBufferOfStream(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	SetBodySizePoolLimit(1024, int(oldResponseLimit))
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	for name, replace := range map[string]func(req *Request){
		"nothing":   func(*Request) {},
		"ResetBody": (*Request).ResetBody,
		// The buffer is in use again then.
		"SetBody": func(req *Request) { req.SetBodyString("body") },
	} {
		for _, reduce := range []bool{false, true} {
			// The connection ends with the stream still unread if it's closed.
			for _, disableKeepalive := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, ReduceMemoryUsage=%v, DisableKeepalive=%v", name, reduce, disableKeepalive), func(t *testing.T) {
					var memory *byte
					s := &Server{
						DisableKeepalive:  disableKeepalive,
						ReduceMemoryUsage: reduce,
						StreamRequestBody: true,
						Handler: func(ctx *RequestCtx) {
							if b := ctx.Request.body; b != nil && len(b.B) > 0 {
								memory = &b.B[0]
							}
							replace(&ctx.Request)
						},
					}
					rw := &readWriter{}
					rw.r.WriteString("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4096\r\n\r\n" + strings.Repeat("a", 4096))
					if err := s.ServeConn(rw); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if memory == nil {
						t.Fatal("the handler didn't get a buffer with the start of the body")
					}
					for range 10 {
						for _, b := range []*bytebufferpool.ByteBuffer{
							requestBodyPool.Get(),
							detachedBodyPool.Get().(*bytebufferpool.ByteBuffer), //nolint:forcetypeassert
						} {
							if cap(b.B) > 0 && &b.B[:1][0] == memory {
								t.Fatalf("a pool has a buffer of %d bytes over a limit of 1024", cap(b.B))
							}
						}
					}
				})
			}
		}
	}
}

// The server reads the start of a streamed body into the buffer of the request.
// The request keeps the buffer when the body is replaced, however much of the
// stream has been read by then, and the rest of the stream stays as it is.
func TestServerKeepBodyBufferOfReadStream(t *testing.T) {
	t.Parallel()

	// The server reads that much of a body into the buffer before the handler
	// runs, but nothing of a chunked one.
	const readAhead = 8 * 1024
	var b strings.Builder
	for i := 0; b.Len() < readAhead+1000; i++ {
		fmt.Fprintf(&b, "line %d;", i)
	}
	body := b.String()
	read := func(n int) func(ctx *RequestCtx) {
		return func(ctx *RequestCtx) {
			if _, err := io.CopyN(io.Discard, ctx.RequestBodyStream(), int64(n)); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		}
	}

	for _, tc := range []struct {
		read    func(ctx *RequestCtx)
		name    string
		size    int // of what the handler reads
		chunked bool
	}{
		{name: "PostBody", read: func(ctx *RequestCtx) { ctx.PostBody() }, size: len(body)},
		{name: "whole stream", read: func(ctx *RequestCtx) {
			if _, err := io.Copy(io.Discard, ctx.RequestBodyStream()); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		}, size: len(body)},
		{name: "more than is in the buffer", read: read(readAhead + 1), size: readAhead + 1},
		{name: "all that is in the buffer", read: read(readAhead), size: readAhead},
		{name: "all but a byte of that", read: read(readAhead - 1), size: readAhead - 1},
		{name: "a part of that", read: read(1000), size: 1000},
		{name: "nothing", read: read(0)},
		{name: "nothing of a chunked body", read: read(0), chunked: true},
	} {
		for _, keepBodyBuffer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, KeepBodyBuffer=%v", tc.name, keepBodyBuffer), func(t *testing.T) {
				t.Parallel()

				handled := 0
				s := &Server{
					StreamRequestBody: true,
					Logger:            &testLogger{}, // PostBody warns about reading a stream.
					Handler: func(ctx *RequestCtx) {
						handled++
						ctx.Request.KeepBodyBuffer = keepBodyBuffer
						buf, stream := ctx.Request.body, ctx.RequestBodyStream()
						if buf == nil || ctx.Request.serverStream.body != nil {
							t.Errorf("the request has the buffer %v, its stream %v", buf, ctx.Request.serverStream.body)
							return
						}
						memory := buf.B[:cap(buf.B)]
						tc.read(ctx)
						if len(memory) >= len(body) && &memory[0] != &buf.B[:1][0] {
							t.Error("reading the stream has moved the body to other memory")
						}
						ctx.Request.ResetBody()
						if ctx.Request.body != buf {
							t.Error("the request hasn't kept its buffer")
						}
						memory = buf.B[:cap(buf.B)]
						// There is room for this one in the buffer.
						ctx.Request.SetBodyString(strings.Repeat("x", readAhead))
						if ctx.Request.body != buf {
							t.Error("the request has another buffer for the next body")
						}
						if len(memory) >= readAhead {
							unread := !tc.chunked && tc.size < readAhead
							if other := &memory[0] != &buf.B[0]; other != unread {
								t.Errorf("the next body is in other memory: %v. Expecting %v", other, unread)
							}
						}
						memory = buf.B
						ctx.Request.SetBodyString("x")
						if &memory[0] != &buf.B[0] {
							t.Error("the body after that is in other memory once more")
						}
						rest, err := io.ReadAll(stream)
						if err != nil {
							t.Errorf("unexpected error: %v", err)
						}
						if string(rest) != body[tc.size:] {
							t.Errorf("the rest of the stream is %d bytes, %.40q... Expecting %d bytes, %.40q...", len(rest), rest, len(body)-tc.size, body[tc.size:])
						}
					},
				}
				rw := &readWriter{}
				// The second request can get the same stream again.
				for range 2 {
					rw.r.WriteString("POST / HTTP/1.1\r\nHost: example.com\r\n")
					if tc.chunked {
						fmt.Fprintf(&rw.r, "Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body)
					} else {
						fmt.Fprintf(&rw.r, "Content-Length: %d\r\n\r\n%s", len(body), body)
					}
				}
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if handled != 2 {
					t.Fatalf("the handler ran %d times. Expecting 2", handled)
				}
			})
		}
	}
}

// The same with a buffer that the request has got since then, while the stream
// still reads from the first one.
func TestServerKeepBodyBufferOfReplacement(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := 0; b.Len() < 9000; i++ {
		fmt.Fprintf(&b, "line %d;", i)
	}
	body := b.String()

	for _, tc := range []struct {
		replace func(req *Request)
		name    string
	}{
		{name: "ReleaseBody", replace: func(req *Request) {
			req.ReleaseBody(0)
			req.SetBodyString("replacement")
		}},
		{name: "SwapBody", replace: func(req *Request) {
			// SwapBody would read the stream otherwise.
			req.CloseBodyStream() //nolint:errcheck
			req.SwapBody([]byte("replacement"))
		}},
		{name: "SwapBody with nil", replace: func(req *Request) {
			req.CloseBodyStream() //nolint:errcheck
			req.SwapBody(nil)
		}},
		{name: "AppendBody", replace: func(req *Request) {
			// More than there is room for, so the body moves to a new array.
			req.AppendBody(make([]byte, cap(req.body.B)))
		}},
	} {
		for _, keepBodyBuffer := range []bool{false, true} {
			for _, reduce := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, KeepBodyBuffer=%v, ReduceMemoryUsage=%v", tc.name, keepBodyBuffer, reduce), func(t *testing.T) {
					t.Parallel()

					handled := false
					s := &Server{
						ReduceMemoryUsage: reduce,
						StreamRequestBody: true,
						Handler: func(ctx *RequestCtx) {
							handled = true
							ctx.Request.KeepBodyBuffer = keepBodyBuffer
							stream := ctx.RequestBodyStream()
							tc.replace(&ctx.Request)
							buf := ctx.Request.body
							ctx.Request.ResetBody()
							if buf == nil || ctx.Request.body != buf {
								t.Error("the request hasn't kept the buffer of the replacement")
							}
							ctx.Request.SetBodyString(strings.Repeat("x", 8*1024))
							got, err := io.ReadAll(stream)
							if err != nil {
								t.Errorf("unexpected error: %v", err)
							}
							if string(got) != body {
								t.Errorf("the stream is %d bytes, %.40q... Expecting %d bytes, %.40q...", len(got), got, len(body), body)
							}
						},
					}
					rw := &readWriter{}
					fmt.Fprintf(&rw.r, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
					if err := s.ServeConn(rw); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if !handled {
						t.Fatal("the handler didn't run")
					}
				})
			}
		}
	}
}

// The handler can put other bodies into the buffer while another goroutine reads
// the stream.
func TestServerReplacesBodyWhileStreamIsRead(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := 0; b.Len() < 9000; i++ {
		fmt.Fprintf(&b, "line %d;", i)
	}
	body := b.String()
	const requests = 20
	handled := 0
	s := &Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			handled++
			stream, serverStream := ctx.RequestBodyStream(), ctx.Request.serverStream
			reading, read := make(chan struct{}), make(chan string, 1)
			go func() {
				var got []byte
				p := make([]byte, 100)
				for {
					n, err := stream.Read(p)
					if got = append(got, p[:n]...); len(got) == n {
						close(reading)
					}
					if err != nil {
						if err != io.EOF {
							t.Errorf("unexpected error: %v", err)
						}
						break
					}
				}
				read <- string(got)
			}()
			<-reading
			if handled%2 == 0 {
				// The body stays in its memory once the stream doesn't need it.
				for !serverStream.detached.Load() && len(read) == 0 {
					runtime.Gosched()
				}
			}
			for range 3 {
				ctx.Request.SetBodyString(strings.Repeat("x", 8*1024))
			}
			if got := <-read; got != body {
				t.Errorf("the stream is %d bytes, %.40q... Expecting %d bytes, %.40q...", len(got), got, len(body), body)
			}
		},
	}
	rw := &readWriter{}
	for range requests {
		fmt.Fprintf(&rw.r, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	}
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if handled != requests {
		t.Fatalf("the handler ran %d times. Expecting %d", handled, requests)
	}
}

// Whatever the handler does with a body that it hasn't read, the connection
// still has its buffer for the next request afterwards. If it got another one
// every time, the pool could drop them all because most bodies are smaller.
// ReleaseBody gets rid of the buffer.
func TestServerKeepsBodyBufferOfUnreadStream(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		handle func(req *Request, size int) // The buffer has room for size bytes.
		name   string
		keep   bool
	}{
		{name: "nothing", keep: true, handle: func(*Request, int) {}},
		{name: "ResetBody", keep: true, handle: func(req *Request, _ int) { req.ResetBody() }},
		{name: "SetBodyRaw", keep: true, handle: func(req *Request, _ int) { req.SetBodyRaw([]byte("raw")) }},
		{name: "SetBody", keep: true, handle: func(req *Request, _ int) { req.SetBodyString("another") }},
		{name: "ReleaseBody", handle: func(req *Request, size int) {
			req.ResetBody()
			req.ReleaseBody(size - 1)
		}},
		{name: "ReleaseBody of larger buffers", keep: true, handle: func(req *Request, size int) {
			req.ResetBody()
			req.ReleaseBody(size)
		}},
	} {
		for _, reduce := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ReduceMemoryUsage=%v", tc.name, reduce), func(t *testing.T) {
				t.Parallel()

				var ctx *RequestCtx
				var want *bytebufferpool.ByteBuffer
				s := &Server{
					ReduceMemoryUsage: reduce,
					StreamRequestBody: true,
					Handler: func(c *RequestCtx) {
						ctx = c
						if ctx.Request.body == nil {
							t.Error("the start of the body isn't in a buffer")
							return
						}
						if tc.keep && !reduce {
							want = ctx.Request.body
						}
						tc.handle(&ctx.Request, cap(ctx.Request.body.B))
					},
				}
				waited := false
				rw := &idleReadWriter{idle: func() {
					waited = true
					if ctx.Request.body != want {
						t.Errorf("the request has the buffer %p between two requests. Expecting %p", ctx.Request.body, want)
					}
				}}
				rw.r.WriteString("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\nbody")
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !waited {
					t.Fatal("the server didn't wait for another request")
				}
			})
		}
	}
}

// Once another body is set, the stream still reads from the memory of the first
// one. ReleaseBody is for that as well.
func TestServerReleaseBodyOfUnreadStream(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("a", 4096)
	handled := false
	s := &Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			handled = true
			req, stream := &ctx.Request, ctx.RequestBodyStream()
			size := cap(req.body.B)
			req.SetBodyString("another body")
			req.ReleaseBody(size)
			if b := req.serverStream.body; b == nil || cap(b.B) != size {
				t.Errorf("the stream has the buffer %v. Expecting one of %d bytes", b, size)
			}
			req.ReleaseBody(size - 1)
			if req.serverStream.body != nil {
				t.Errorf("the stream still has a buffer of %d bytes", size)
			}
			got, err := io.ReadAll(stream)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if string(got) != body {
				t.Errorf("the stream is %d bytes, %.40q... Expecting %d bytes, %.40q...", len(got), got, len(body), body)
			}
		},
	}
	rw := &readWriter{}
	fmt.Fprintf(&rw.r, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !handled {
		t.Fatal("the handler didn't run")
	}
}

func TestServerReduceMemoryUsageKeepBodyBufferCleanup(t *testing.T) {
	s := &Server{
		ReduceMemoryUsage: true,
	}

	ctx := s.acquireCtx(nil)
	ctx.Request.KeepBodyBuffer = true
	ctx.Response.KeepBodyBuffer = true
	ctx.Request.SetBody([]byte("test request body"))
	ctx.Response.SetBody([]byte("test response body"))

	if ctx.Request.body == nil || ctx.Response.body == nil {
		t.Fatalf("expected non-nil body buffers before release")
	}

	s.releaseCtx(ctx)

	ctx2 := s.acquireCtx(nil)
	defer s.releaseCtx(ctx2)

	if ctx2.Request.body != nil {
		t.Fatalf("expected ctx2.Request.body to be nil after release with ReduceMemoryUsage=true")
	}
	if ctx2.Response.body != nil {
		t.Fatalf("expected ctx2.Response.body to be nil after release with ReduceMemoryUsage=true")
	}
	if ctx2.Request.KeepBodyBuffer {
		t.Fatalf("expected ctx2.Request.KeepBodyBuffer to be false")
	}
	if ctx2.Response.KeepBodyBuffer {
		t.Fatalf("expected ctx2.Response.KeepBodyBuffer to be false")
	}
}

func TestServerReduceMemoryUsageKeepBodyBufferConnectionLifecycle(t *testing.T) {
	var handledCtx *RequestCtx
	s := &Server{
		ReduceMemoryUsage: true,
		Handler: func(ctx *RequestCtx) {
			handledCtx = ctx
			ctx.Request.KeepBodyBuffer = true
			ctx.Response.KeepBodyBuffer = true
			ctx.SetBodyString("response content")
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 12\r\n\r\nrequest body")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if handledCtx == nil {
		t.Fatalf("handler was not invoked")
	}
	if handledCtx.Request.body != nil {
		t.Fatalf("expected handledCtx.Request.body to be nil after connection closed")
	}
	if handledCtx.Response.body != nil {
		t.Fatalf("expected handledCtx.Response.body to be nil after connection closed")
	}
}

// The slice that Body returns stays valid until the handler returns, also once
// the handler has replaced the body: the buffer mustn't take the body of
// another connection before. That holds for everything the server runs with a
// RequestCtx, and for a handler that goes on after its timeout.
//
// Not parallel: it changes GOMAXPROCS, and other tests would take the buffers
// from the pools.
func TestBodySliceStaysValidInHandler(t *testing.T) {
	// A pool keeps a buffer where only the P that has put it back finds it.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	const token = "the first client's token"
	for _, reduce := range []bool{false, true} {
		for _, runner := range []string{"Handler", "ExpectHandler", "ErrorHandler", "timed out Handler"} {
			for _, side := range []string{"request", "response"} {
				t.Run(fmt.Sprintf("%s, %s, ReduceMemoryUsage=%v", runner, side, reduce), func(t *testing.T) {
					answered, holding, look := make(chan struct{}), make(chan struct{}), make(chan struct{})
					seen := make(chan string, 1)
					hold := func(ctx *RequestCtx) {
						if len(ctx.PostBody()) == 0 {
							// Only the Handler gets the body of its request.
							ctx.Request.SetBodyString(token)
						}
						b := ctx.PostBody()
						if side == "response" {
							ctx.SetBody(b)
							b = ctx.Response.Body()
						}
						if runner == "timed out Handler" {
							<-answered
						}
						if side == "response" {
							ctx.Response.SetBodyRaw([]byte("replaced"))
						} else {
							ctx.Request.SetBodyRaw([]byte("replaced"))
						}
						close(holding)
						<-look
						seen <- string(b)
					}
					// The others keep their buffers for a moment, so that together they
					// empty the pools.
					echo := func(ctx *RequestCtx) {
						ctx.SetBody(ctx.PostBody())
						time.Sleep(time.Millisecond)
					}
					holdFirst := func(ctx *RequestCtx) {
						if string(ctx.Path()) == "/first" {
							hold(ctx)
						} else {
							echo(ctx)
						}
					}
					s := &Server{ReduceMemoryUsage: reduce, Handler: echo, Logger: &testLogger{}}
					var header string
					switch runner {
					case "Handler":
						s.Handler = holdFirst
					case "ExpectHandler":
						header = "Expect: 100-continue\r\n"
						s.ExpectHandler = func(ctx *RequestCtx) int {
							hold(ctx)
							return StatusExpectationFailed
						}
					case "ErrorHandler":
						header = "Transfer-Encoding: unsupported\r\n"
						s.ErrorHandler = func(ctx *RequestCtx, _ error) { hold(ctx) }
					case "timed out Handler":
						s.Handler = TimeoutHandler(holdFirst, 10*time.Millisecond, "timeout")
					}
					ln, err := net.Listen("tcp4", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					defer ln.Close()
					go s.Serve(ln) //nolint:errcheck
					post := func(c net.Conn, path, header, body string) error {
						_, err := fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: a\r\n%sContent-Length: %d\r\n\r\n%s", path, header, len(body), body)
						return err
					}
					first, err := net.Dial("tcp4", ln.Addr().String())
					if err != nil {
						t.Fatal(err)
					}
					defer first.Close()
					if err := post(first, "/first", header, token); err != nil {
						t.Fatal(err)
					}
					var resp Response
					if runner == "timed out Handler" {
						if err := resp.Read(bufio.NewReader(first)); err != nil {
							t.Fatal(err)
						}
						close(answered)
					}
					streamAwait(t, holding, "the first request")
					serveOtherClients(t, ln.Addr().String(), len(token))
					close(look)
					if got := streamAwait(t, seen, "the first request's slice"); got != token {
						t.Errorf("the slice that Body returned reads %q. Expecting %q", got, token)
					}
				})
			}
		}
	}
}

// serveOtherClients sends requests with a body of bodySize bytes from several
// clients at a time. If the handler answers with the body and takes a moment,
// they get every buffer that is in the pools, and overwrite it.
func serveOtherClients(t *testing.T, addr string, bodySize int) {
	t.Helper()

	body := strings.Repeat("ANOTHER ", bodySize/8)
	var clients sync.WaitGroup
	for range 16 {
		clients.Go(func() {
			c, err := net.Dial("tcp4", addr)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			for range 5 {
				if _, err := fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
					t.Error(err)
					return
				}
				var resp Response
				if err := resp.Read(br); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	clients.Wait()
}

// fasthttp replaces the response's body as well: when it compresses the body,
// and when a PipelineClient reads another response. The slices that Body
// returned before stay valid until the handler returns all the same.
//
// Not parallel: it changes GOMAXPROCS, and other tests would take the buffers
// from the pools.
func TestResponseBodySliceStaysValidWhenFasthttpReplacesBody(t *testing.T) {
	// A pool keeps a buffer where only the P that has put it back finds it.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	upstream := fasthttputil.NewInmemoryListener()
	defer upstream.Close()
	go (&Server{Handler: func(ctx *RequestCtx) { ctx.SetBodyString("upstream") }}).Serve(upstream) //nolint:errcheck
	pipeline := &PipelineClient{Addr: "upstream", Dial: func(string) (net.Conn, error) { return upstream.Dial() }}
	fromUpstream := func(ctx *RequestCtx, do func(req *Request, resp *Response) error) {
		var req Request
		req.SetRequestURI("http://upstream/")
		if err := do(&req, &ctx.Response); err != nil {
			t.Error(err)
		}
		if got := string(ctx.Response.Body()); got != "upstream" {
			t.Errorf("got %q from the upstream", got)
		}
	}
	compress := func(encoding string) RequestHandler {
		return CompressHandlerBrotliLevel(func(ctx *RequestCtx) {
			ctx.Request.Header.Set(HeaderAcceptEncoding, encoding)
		}, CompressBrotliBestSpeed, CompressBestSpeed)
	}

	// The first client's bodies, which differ from each other as well.
	body := func(i int) string { return strings.Repeat(fmt.Sprintf("the first client's body %d;", i), 20) }
	for _, tc := range []struct {
		replace RequestHandler
		name    string
		bodies  int

		// inRoomOfEmpty: the handler appends the body to the empty slice that
		// Body returns, which is in the response's buffer as well.
		inRoomOfEmpty bool
	}{
		{name: "gzip", replace: compress("gzip")},
		{name: "deflate", replace: compress("deflate")},
		{name: "br", replace: compress("br")},
		{name: "zstd", replace: compress("zstd")},
		{name: "WriteGzip", replace: func(ctx *RequestCtx) {
			ctx.Response.WriteGzip(bufio.NewWriter(io.Discard)) //nolint:errcheck
		}},
		{name: "WriteDeflate", replace: func(ctx *RequestCtx) {
			ctx.Response.WriteDeflate(bufio.NewWriter(io.Discard)) //nolint:errcheck
		}},
		{name: "WriteGzip of several bodies", bodies: 3, replace: func(ctx *RequestCtx) {
			ctx.Response.WriteGzip(bufio.NewWriter(io.Discard)) //nolint:errcheck
			ctx.Response.Reset()
		}},
		{name: "gzip of a body appended to an empty one", replace: compress("gzip"), inRoomOfEmpty: true},
		{name: "DoTimeout", replace: func(ctx *RequestCtx) {
			fromUpstream(ctx, func(req *Request, resp *Response) error {
				return pipeline.DoTimeout(req, resp, testTimeout(5*time.Second))
			})
		}},
		{name: "DoDeadline", replace: func(ctx *RequestCtx) {
			fromUpstream(ctx, func(req *Request, resp *Response) error {
				return pipeline.DoDeadline(req, resp, time.Now().Add(testTimeout(5*time.Second)))
			})
		}},
	} {
		for _, reduce := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ReduceMemoryUsage=%v", tc.name, reduce), func(t *testing.T) {
				holding, look := make(chan struct{}), make(chan struct{})
				seen := make(chan []string, 1)
				s := &Server{ReduceMemoryUsage: reduce, Handler: func(ctx *RequestCtx) {
					if string(ctx.Path()) != "/first" {
						ctx.SetBody(ctx.PostBody())
						time.Sleep(time.Millisecond)
						return
					}
					var slices [][]byte
					for i := range max(tc.bodies, 1) {
						ctx.SetContentType("text/plain")
						ctx.SetBodyString(body(i))
						if tc.inRoomOfEmpty {
							ctx.Response.ResetBody()
							ctx.Response.SetBodyRaw(append(ctx.Response.Body(), body(i)...))
						}
						slices = append(slices, ctx.Response.Body())
						tc.replace(ctx)
					}
					close(holding)
					<-look
					var got []string
					for _, b := range slices {
						got = append(got, string(b))
					}
					seen <- got
				}}
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				go s.Serve(ln) //nolint:errcheck
				first, err := net.Dial("tcp4", ln.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer first.Close()
				if _, err := io.WriteString(first, "GET /first HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				streamAwait(t, holding, "the first request")
				serveOtherClients(t, ln.Addr().String(), len(body(0)))
				close(look)
				for i, got := range streamAwait(t, seen, "the first request's slices") {
					if got != body(i) {
						t.Errorf("slice %d that Body returned reads %.30q... Expecting %.30q...", i, got, body(i))
					}
				}
			})
		}
	}
}

// idleReadWriter calls idle on the server's goroutine once the server waits
// for another request, and then ends the connection.
type idleReadWriter struct {
	readWriter

	idle func()
}

func (rw *idleReadWriter) Read(b []byte) (int, error) {
	if rw.r.Len() == 0 {
		rw.idle()
	}
	return rw.readWriter.Read(b)
}

// A compressed body has another buffer. The old one goes back at once, unless
// Body has returned a slice of it: then it is set aside until the request is
// over. Neither a connection that waits for its next request nor a context that
// goes back to its pool has it any more.
func TestServerSetsBufferOfCompressedBodyAside(t *testing.T) {
	t.Parallel()

	for i := range 8 {
		exposed, keep, reduce := i&1 != 0, i&2 != 0, i&4 != 0
		t.Run(fmt.Sprintf("Body called: %v, KeepBodyBuffer=%v, ReduceMemoryUsage=%v", exposed, keep, reduce), func(t *testing.T) {
			t.Parallel()

			var ctx *RequestCtx
			check := func(when string) {
				if ctx.Response.replacedBody != nil {
					t.Errorf("%s: the buffer that was set aside is still there", when)
				}
				if ctx.Response.bodyExposed.Load() {
					t.Errorf("%s: the next response counts as read by its handler before it is there", when)
				}
			}
			s := &Server{ReduceMemoryUsage: reduce, Handler: func(c *RequestCtx) {
				ctx = c
				ctx.Response.KeepBodyBuffer = keep
				ctx.SetContentType("text/plain")
				ctx.SetBodyString(strings.Repeat("text to compress;", 100))
				if exposed {
					ctx.Response.Body()
				}
				buf := ctx.Response.body
				ctx.Response.WriteGzip(bufio.NewWriter(io.Discard)) //nolint:errcheck
				if ctx.Response.body == buf {
					t.Error("the compressed body is in the buffer of the old one")
				}
				if !exposed {
					buf = nil
				}
				if ctx.Response.replacedBody != buf {
					t.Errorf("the buffer set aside is %p. Expecting %p", ctx.Response.replacedBody, buf)
				}
				// The handler may still read it after a reset.
				ctx.Response.ResetBody()
				if ctx.Response.replacedBody != buf {
					t.Errorf("the buffer set aside is %p after a reset. Expecting %p", ctx.Response.replacedBody, buf)
				}
				// The compressed body counts as read as well now.
				ctx.Response.Body()
			}}
			waited := 0
			rw := &idleReadWriter{idle: func() {
				waited++
				check("idle connection")
			}}
			for _, header := range []string{"", "Connection: close\r\n"} {
				rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.com\r\n" + header + "\r\n")
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				check("released context")
			}
			if waited != 1 {
				t.Fatalf("the server waited %d times for another request. Expecting once", waited)
			}
		})
	}
}

// Not parallel: SetBodySizePoolLimit is global, and other tests would take the
// buffer from the pool.
func TestServerPoolLimitForBufferSetAside(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	SetBodySizePoolLimit(int(oldRequestLimit), 1024)
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	for _, nextBody := range []string{"", "body"} {
		for _, reduce := range []bool{false, true} {
			t.Run(fmt.Sprintf("next body %q, ReduceMemoryUsage=%v", nextBody, reduce), func(t *testing.T) {
				var buf *bytebufferpool.ByteBuffer
				s := &Server{ReduceMemoryUsage: reduce, Handler: func(ctx *RequestCtx) {
					ctx.SetBodyString(strings.Repeat("a", 4096))
					ctx.Response.Body()
					buf = ctx.Response.body
					// As a PipelineClient does that reads another response.
					ctx.Response.setBodyAside()
					if nextBody != "" {
						ctx.SetBodyString(nextBody)
					}
					if ctx.Response.replacedBody != buf {
						t.Error("the buffer that the handler may still read wasn't set aside")
					}
				}}
				rw := &readWriter{}
				rw.r.WriteString("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				for range 10 {
					if responseBodyPool.Get() == buf {
						t.Fatalf("the pool has a buffer of %d bytes over a limit of 1024", cap(buf.B))
					}
				}
			})
		}
	}
}

// ReduceMemoryUsage is for servers with many idle connections, so none of them
// may hold a body buffer, also after a handler has replaced the bodies.
func TestServerReduceMemoryUsageIdleConnHoldsNoBodies(t *testing.T) {
	t.Parallel()

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("StreamRequestBody=%v", stream), func(t *testing.T) {
			var ctx *RequestCtx
			s := &Server{
				ReduceMemoryUsage: true,
				StreamRequestBody: stream,
				Logger:            &testLogger{}, // PostBody warns about reading a stream.
				Handler: func(c *RequestCtx) {
					ctx = c
					ctx.SetBody(ctx.PostBody())
					ctx.Request.SetBodyRaw([]byte("replaced"))
					ctx.Response.SetBodyRaw([]byte("replaced"))
					if ctx.Request.body == nil || ctx.Response.body == nil {
						t.Error("a replaced body has lost its buffer before the handler returned")
					}
				},
			}
			waited := false
			rw := &idleReadWriter{idle: func() {
				waited = true
				if ctx.Request.body != nil {
					t.Error("the idle connection holds the buffer of its request body")
				}
				if ctx.Response.body != nil {
					t.Error("the idle connection holds the buffer of its response body")
				}
			}}
			rw.r.WriteString("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\nbody")
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !waited {
				t.Fatal("the server didn't wait for another request")
			}
		})
	}
}

// A pool makes new buffers of the length that most buffers have when they come
// back, and drops those that are larger. The buffer of a body that the handler
// has replaced is empty by then, and must not count as an empty one: the server
// would allocate a new buffer for every body.
func TestServerReduceMemoryUsagePoolsBuffersOfReplacedBodies(t *testing.T) {
	if raceEnabled {
		t.Skip("takes long with the race detector, and nothing here runs at the same time")
	}

	const bodySize = 1000
	replacement := bytes.Repeat([]byte("replaced"), 50)
	upstream := fasthttputil.NewInmemoryListener()
	defer upstream.Close()
	go (&Server{Handler: func(ctx *RequestCtx) { ctx.SetBody(replacement) }}).Serve(upstream) //nolint:errcheck
	pipeline := &PipelineClient{Addr: "upstream", Dial: func(string) (net.Conn, error) { return upstream.Dial() }}
	keepsBuffer := func(pool *bodyPool) bool {
		// A pool keeps a buffer where only the P that has put it back finds it.
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
		b := &bytebufferpool.ByteBuffer{B: make([]byte, bodySize)}
		pool.Put(b)
		for range 10 {
			// Another buffer can come first.
			if pool.Get() == b {
				return true
			}
		}
		return false
	}

	for _, tc := range []struct {
		handler RequestHandler
		name    string
	}{
		{name: "reset", handler: func(ctx *RequestCtx) {
			ctx.SetBody(ctx.PostBody())
			ctx.Request.SetBodyRaw(replacement)
			ctx.Response.SetBodyRaw(replacement)
		}},
		{name: "compressed", handler: CompressHandlerLevel(func(ctx *RequestCtx) {
			ctx.SetContentType("text/plain")
			ctx.SetBody(ctx.PostBody())
			ctx.Response.SetBodyRaw(replacement)
			ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
		}, CompressBestSpeed)},
		{name: "compressed after Body", handler: CompressHandlerLevel(func(ctx *RequestCtx) {
			ctx.SetContentType("text/plain")
			ctx.SetBody(ctx.PostBody())
			ctx.Response.SetBodyRaw(ctx.Response.Body()[:bodySize/2])
			ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
		}, CompressBestSpeed)},
		{name: "DoTimeout", handler: func(ctx *RequestCtx) {
			// The client gets both of the buffers. The one with the upstream's
			// body is dropped, as its size would count as well.
			ctx.SetBody(replacement)
			ctx.Response.AppendBody(replacement)
			ctx.Response.AppendBody(replacement)
			ctx.Request.SetBodyStream(bytes.NewReader(replacement), len(replacement))
			ctx.Request.SetHost("upstream")
			if err := pipeline.DoTimeout(&ctx.Request, &ctx.Response, testTimeout(5*time.Second)); err != nil {
				t.Error(err)
			}
			ctx.Response.ReleaseBody(0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The pools are global, and other tests would have to do with what
			// this one makes of them.
			if !inChildProcess(t) {
				return
			}

			s := &Server{ReduceMemoryUsage: true, Handler: tc.handler}
			request := fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", bodySize, strings.Repeat("a", bodySize))
			// A pool looks at the lengths once it has got 42,000 buffers.
			for range 43 {
				rw := &readWriter{}
				rw.r.WriteString(strings.Repeat(request, 1000))
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if !keepsBuffer(&requestBodyPool) {
				t.Errorf("the pool drops buffers for request bodies of %d bytes", bodySize)
			}
			if !keepsBuffer(&responseBodyPool) {
				t.Errorf("the pool drops buffers for response bodies of %d bytes", bodySize)
			}
		})
	}
}

// The size that a reset has recorded is that of the buffer. The next buffer must
// not go back to the pool with it.
func TestServerResetBodySizeGoesWithBuffer(t *testing.T) {
	t.Parallel()

	for name, release := range map[string]func(req *Request, resp *Response){
		"released": func(req *Request, resp *Response) {
			req.ReleaseBody(0)
			resp.ReleaseBody(0)
		},
		"pooled, set aside": func(req *Request, resp *Response) {
			// As when a connection with ReduceMemoryUsage ends.
			req.keepBodyBuffer = false
			req.ResetBody()
			resp.Body()
			resp.setBodyAside()
		},
		"released, pooled": func(req *Request, resp *Response) {
			req.ReleaseBody(0)
			resp.keepBodyBuffer = false
			resp.ResetBody()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			requests := 0
			s := &Server{
				StreamRequestBody: true,
				Logger:            &testLogger{}, // PostBody warns about reading a stream.
				Handler: func(ctx *RequestCtx) {
					requests++
					if requests == 1 {
						// The buffers stay on the connection.
						ctx.SetBody(ctx.PostBody())
						return
					}
					req, resp := &ctx.Request, &ctx.Response
					if req.resetBodySize != 4 || resp.resetBodySize != 4 {
						t.Errorf("recorded sizes of %d and %d for bodies of 4 bytes", req.resetBodySize, resp.resetBodySize)
					}
					release(req, resp)
					if req.body != nil || resp.body != nil {
						t.Error("the request or the response still has its buffer")
					}
					if req.resetBodySize != 0 || resp.resetBodySize != 0 {
						t.Errorf("recorded sizes of %d and %d without a buffer", req.resetBodySize, resp.resetBodySize)
					}
				},
			}
			rw := &readWriter{}
			rw.r.WriteString(strings.Repeat("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\nbody", 2))
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if requests != 2 {
				t.Fatalf("the handler ran %d times. Expecting 2", requests)
			}
		})
	}
}

// An ErrorHandler can tell the errors of a method that is not a token and of a
// Transfer-Encoding that fasthttp doesn't read from the other bad requests with
// errors.Is, with or without SecureErrorLogMessage. Which status it answers is
// its own choice: this one answers 400 for all of them, as Server does.
func TestServerErrorHandlerHeaderErrorKinds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		// matches is the sentinel that errors.Is has to match on the error that
		// the ErrorHandler gets, and nil for an error that matches neither.
		matches error
	}{
		{
			// The method is a token, and a parenthesis is not a character of one.
			name:    "method that is not a token",
			raw:     "BAD(METHOD / HTTP/1.1\r\nHost: example.com\r\n\r\n",
			matches: ErrUnsupportedRequestMethod,
		},
		{
			name: "missing method",
			raw:  "FOO\r\nHost: example.com\r\n\r\n",
		},
		{
			name:    "transfer coding that fasthttp doesn't read",
			raw:     "POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: gzip, chunked\r\n\r\n",
			matches: ErrUnsupportedTransferEncoding,
		},
		{
			name:    "repeated transfer-encoding",
			raw:     "POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
			matches: ErrUnsupportedTransferEncoding,
		},
	}
	for _, tt := range tests {
		for _, secure := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/secure=%v", tt.name, secure), func(t *testing.T) {
				t.Parallel()

				var handlerErr error
				s := &Server{
					Handler:               func(ctx *RequestCtx) {},
					SecureErrorLogMessage: secure,
					ErrorHandler: func(ctx *RequestCtx, err error) {
						handlerErr = err
						ctx.SetStatusCode(StatusBadRequest)
					},
				}

				rw := &readWriter{}
				rw.r.WriteString(tt.raw)
				if err := s.ServeConn(rw); err == nil {
					t.Fatal("expecting an error from ServeConn")
				}

				var resp Response
				if err := resp.Read(bufio.NewReader(&rw.w)); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := resp.StatusCode(); got != StatusBadRequest {
					t.Fatalf("unexpected status code %d. Expecting %d, from the ErrorHandler", got, StatusBadRequest)
				}
				if handlerErr == nil {
					t.Fatal("the ErrorHandler didn't get an error")
				}
				for _, sentinel := range []error{ErrUnsupportedRequestMethod, ErrUnsupportedTransferEncoding} {
					if got, want := errors.Is(handlerErr, sentinel), sentinel == tt.matches; got != want { //nolint:errorlint // which sentinel the row names
						t.Fatalf("errors.Is(%q, %q) = %v. Expecting %v", handlerErr, sentinel, got, want)
					}
				}
			})
		}
	}
}

func TestServerErrorHandlerSeesRequestWhoseBodyFailed(t *testing.T) {
	t.Parallel()

	head := "POST /widgets HTTP/1.1\r\nHost: example.com\r\n"
	tests := []struct {
		name    string
		raw     string
		streams []bool
	}{
		{
			name:    "content length",
			raw:     head + "Content-Length: 10\r\n\r\nabc",
			streams: []bool{false, true},
		},
		{
			// With StreamRequestBody the Handler sees a chunked body's failure.
			name:    "chunked",
			raw:     head + "Transfer-Encoding: chunked\r\n\r\n5\r\nab",
			streams: []bool{false},
		},
		{
			name: "multipart form",
			raw: head + "Content-Type: multipart/form-data; boundary=foo\r\nContent-Length: 100\r\n\r\n" +
				"--foo\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nb",
			streams: []bool{false, true},
		},
		{
			name:    "expect 100-continue",
			raw:     head + "Expect: 100-continue\r\nContent-Length: 10\r\n\r\nabc",
			streams: []bool{false, true},
		},
	}
	for _, tt := range tests {
		for _, stream := range tt.streams {
			for _, reduceMemoryUsage := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/reduceMemoryUsage=%v", tt.name, stream, reduceMemoryUsage), func(t *testing.T) {
					t.Parallel()

					var method, uri, host string
					var handlerErr error
					s := &Server{
						StreamRequestBody: stream,
						ReduceMemoryUsage: reduceMemoryUsage,
						Handler: func(ctx *RequestCtx) {
							t.Errorf("unexpected request %s %s", ctx.Method(), ctx.RequestURI())
						},
						ErrorHandler: func(ctx *RequestCtx, err error) {
							method = string(ctx.Method())
							uri = string(ctx.RequestURI())
							host = string(ctx.Host())
							handlerErr = err
							ctx.SetStatusCode(StatusBadRequest)
						},
					}

					rw := &readWriter{}
					rw.r.WriteString(tt.raw)
					if err := s.ServeConn(rw); err == nil {
						t.Fatal("expecting an error from ServeConn")
					}
					if handlerErr == nil {
						t.Fatal("the ErrorHandler didn't get an error")
					}
					if method != MethodPost || uri != "/widgets" || host != "example.com" {
						t.Fatalf("the ErrorHandler got %s %s on host %q. Expecting POST /widgets on host %q", method, uri, host, "example.com")
					}
				})
			}
		}
	}
}

// A method that is a token reaches the Handler, whether the application knows it
// or not: Server doesn't reject it, and the application decides whether to
// answer 501 (Not Implemented, RFC 9110, section 9.1).
func TestServerExtensionMethodReachesHandler(t *testing.T) {
	t.Parallel()

	var methods []string
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			methods = append(methods, string(ctx.Method()))
			// The application doesn't implement the method, and says so.
			ctx.SetStatusCode(StatusNotImplemented)
		},
		ErrorHandler: func(ctx *RequestCtx, err error) {
			t.Errorf("unexpected call of the ErrorHandler with %q", err)
			ctx.SetStatusCode(StatusBadRequest)
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("BREW / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(methods) != 1 || methods[0] != "BREW" {
		t.Fatalf("the Handler got the methods %q. Expecting [\"BREW\"]", methods)
	}
	var resp Response
	if err := resp.Read(bufio.NewReader(&rw.w)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.StatusCode(); got != StatusNotImplemented {
		t.Fatalf("unexpected status code %d. Expecting %d, from the Handler", got, StatusNotImplemented)
	}
}

func TestServerRejectsFragmentInRequestTarget(t *testing.T) {
	t.Parallel()

	for _, wire := range []string{
		"GET /file?name=secret#.png HTTP/1.1\r\nHost: example.org",
		"GET http://example.org/admin# HTTP/1.1\r\nHost: example.org",
	} {
		s := &Server{
			HeaderReceived: func(*RequestHeader) RequestConfig {
				t.Errorf("HeaderReceived called for %q", wire)
				return RequestConfig{}
			},
			Handler: func(*RequestCtx) {
				t.Errorf("handler called for %q", wire)
			},
		}
		rw := &readWriter{}
		rw.r.WriteString(wire + "\r\n\r\n")
		if err := s.ServeConn(rw); !errors.Is(err, ErrorInvalidURI) {
			t.Errorf("ServeConn(%q) = %v, want ErrorInvalidURI", wire, err)
		}
		verifyResponse(t, bufio.NewReader(&rw.w), StatusBadRequest, string(defaultContentType), "Error when parsing request")
	}
}

func TestServerExpectHandlerParsesPostArgs(t *testing.T) {
	t.Parallel()

	s := &Server{
		ExpectHandler: func(ctx *RequestCtx) int {
			ctx.FormValue("token")
			return StatusContinue
		},
		Handler: func(ctx *RequestCtx) {
			fmt.Fprintf(ctx, "body=%q a=%q", ctx.PostBody(), ctx.PostArgs().Peek("a"))
		},
	}

	for _, stream := range []bool{false, true} {
		s.StreamRequestBody = stream
		rw := &readWriter{}
		rw.r.WriteString("POST / HTTP/1.1\r\nHost: gle.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: application/x-www-form-urlencoded\r\n\r\na=new")
		if err := s.ServeConn(rw); err != nil {
			t.Fatalf("Unexpected error from serveConn: %v", err)
		}
		br := bufio.NewReader(&rw.w)
		verifyResponse(t, br, StatusOK, string(defaultContentType), `body="a=new" a="new"`)
	}
}
