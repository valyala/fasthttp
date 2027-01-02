package fasthttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/valyala/fasthttp/fasthttputil"
)

func TestCloseIdleConnections(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	if _, _, err := c.Get(nil, "http://google.com"); err != nil {
		t.Fatal(err)
	}

	connsLen := func() int {
		c.mLock.Lock()
		defer c.mLock.Unlock()

		if _, ok := c.m["google.com"]; !ok {
			return 0
		}

		c.m["google.com"].connsLock.Lock()
		defer c.m["google.com"].connsLock.Unlock()

		return len(c.m["google.com"].conns)
	}

	if conns := connsLen(); conns > 1 {
		t.Errorf("expected 1 conns got %d", conns)
	}

	c.CloseIdleConnections()

	if conns := connsLen(); conns > 0 {
		t.Errorf("expected 0 conns got %d", conns)
	}
}

func TestClientConnectionCounts(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	if n := c.ConnsCount(); n != 0 {
		t.Errorf("unexpected connection count %d. Expecting %d", n, 0)
	}
	if n := c.IdleConnsCount(); n != 0 {
		t.Errorf("unexpected idle connection count %d. Expecting %d", n, 0)
	}

	if _, _, err := c.Get(nil, "http://google.com"); err != nil {
		t.Fatal(err)
	}

	if n := c.ConnsCount(); n != 1 {
		t.Errorf("unexpected connection count %d. Expecting %d", n, 1)
	}
	if n := c.IdleConnsCount(); n != 1 {
		t.Errorf("unexpected idle connection count %d. Expecting %d", n, 1)
	}

	c.CloseIdleConnections()

	if n := c.IdleConnsCount(); n != 0 {
		t.Errorf("unexpected idle connection count %d. Expecting %d", n, 0)
	}
}

func TestHostClientConnectionUpgradeEOFBodyNotReused(t *testing.T) {
	t.Parallel()

	for _, stream := range []bool{false, true} {
		ln := fasthttputil.NewInmemoryListener()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			var req Request
			if err := req.Read(bufio.NewReader(conn)); err != nil {
				t.Error(err)
				return
			}
			// No Content-Length and not chunked: the body ends at EOF.
			wire := "HTTP/1.1 200 OK\r\nConnection: keep-alive\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\nfoobar"
			_, _ = conn.Write([]byte(wire))
		}()

		c := &HostClient{
			Addr:               "example.com",
			Dial:               func(string) (net.Conn, error) { return ln.Dial() },
			StreamResponseBody: stream,
		}
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/")
		if err := c.Do(&req, &resp); err != nil {
			t.Fatalf("stream=%v: %v", stream, err)
		}
		var body []byte
		if stream {
			var err error
			if body, err = io.ReadAll(resp.BodyStream()); err != nil {
				t.Fatalf("stream=%v: %v", stream, err)
			}
			if err = resp.CloseBodyStream(); err != nil {
				t.Fatalf("stream=%v: %v", stream, err)
			}
		} else {
			body = resp.Body()
		}
		if string(body) != "foobar" {
			t.Errorf("stream=%v: unexpected body %q. Expecting %q", stream, body, "foobar")
		}
		if n := c.IdleConnsCount(); n != 0 {
			t.Errorf("stream=%v: unexpected idle connection count %d. Expecting %d", stream, n, 0)
		}
		ln.Close()
	}
}

func TestClientConnectionUpgradeEOFBodySkipBodyConnectionClose(t *testing.T) {
	t.Parallel()

	dialer := func() (func(string) (net.Conn, error), func()) {
		ln := fasthttputil.NewInmemoryListener()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			var req Request
			if err := req.Read(bufio.NewReader(conn)); err != nil {
				t.Error(err)
				return
			}
			// No Content-Length and not chunked: the body ends at EOF.
			wire := "HTTP/1.1 200 OK\r\nConnection: keep-alive\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\nfoobar"
			_, _ = conn.Write([]byte(wire))
		}()
		return func(string) (net.Conn, error) { return ln.Dial() }, func() { ln.Close() }
	}

	hostDial, hostClose := dialer()
	defer hostClose()
	pipelineDial, pipelineClose := dialer()
	defer pipelineClose()
	for name, do := range map[string]func(*Request, *Response) error{
		"HostClient":     (&HostClient{Addr: "example.com", Dial: hostDial}).Do,
		"PipelineClient": (&PipelineClient{Addr: "example.com", Dial: pipelineDial}).Do,
	} {
		var req Request
		var resp Response
		resp.SkipBody = true
		req.SetRequestURI("http://example.com/")
		if err := do(&req, &resp); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !resp.ConnectionClose() {
			t.Errorf("%s: expecting 'Connection: close' on a response with a body that ends at EOF", name)
		}
	}
}

func TestHostClientConnectionUpgradeHeadResponseReused(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		var req Request
		if err := req.Read(br); err != nil {
			t.Error(err)
			return
		}
		// A HEAD response has no body, so no Content-Length doesn't mean EOF framing.
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"))
		_, _ = br.ReadByte() // keep the connection open until the client closes it
	}()

	c := &HostClient{
		Addr: "example.com",
		Dial: func(string) (net.Conn, error) { return ln.Dial() },
	}
	defer c.CloseIdleConnections()
	var req Request
	var resp Response
	req.Header.SetMethod(MethodHead)
	req.SetRequestURI("http://example.com/")
	if err := c.Do(&req, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ConnectionClose() {
		t.Error("unexpected 'Connection: close' on a HEAD response")
	}
	if n := c.IdleConnsCount(); n != 1 {
		t.Errorf("unexpected idle connection count %d. Expecting %d", n, 1)
	}
}

func TestClientStreamCloseWaitsForRead(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	delayedConn := &delayedReadReturnConn{
		Conn:               clientConn,
		readStarted:        make(chan struct{}),
		underlyingReturned: make(chan struct{}),
		allowReadReturn:    make(chan struct{}),
	}
	serverDone := make(chan struct{})
	go func() {
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\r\n" {
				break
			}
		}
		if _, err := io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n"); err != nil {
			return
		}
		<-serverDone
	}()

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			close(delayedConn.allowReadReturn)
			close(serverDone)
			clientConn.Close()
		})
	}
	t.Cleanup(cleanup)

	client := HostClient{
		Addr:               "example.com:80",
		Dial:               func(string) (net.Conn, error) { return delayedConn, nil },
		StreamResponseBody: true,
	}
	var req Request
	req.SetRequestURI("http://example.com/")
	resp := AcquireResponse()
	defer ReleaseResponse(resp)
	if err := client.Do(&req, resp); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}

	stream, ok := resp.BodyStream().(ReadCloserWithError)
	if !ok {
		t.Fatalf("unexpected body stream type %T", resp.BodyStream())
	}
	buf := make([]byte, 1)
	if n, err := stream.Read(buf); n != 1 || err != nil || buf[0] != 'a' {
		t.Fatalf("unexpected first stream read: n=%d err=%v body=%q", n, err, buf[:n])
	}

	delayedConn.delayRead.Store(true)
	readDone := make(chan error, 1)
	go func() {
		_, err := stream.Read(buf)
		readDone <- err
	}()
	select {
	case <-delayedConn.readStarted:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for stream read to block")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- stream.CloseWithError(errors.New("cancel stream"))
	}()
	select {
	case <-delayedConn.underlyingReturned:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for connection close to unblock the stream read")
	}

	if got := client.ConnsCount(); got != 1 {
		t.Errorf("connection was released while the in-flight read was still running: got %d active connections", got)
	}

	cleanup()
	select {
	case <-readDone:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for stream read to finish")
	}
	var closeErr error
	select {
	case closeErr = <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for stream close to finish")
	}
	if closeErr != nil {
		t.Fatalf("unexpected stream close error: %v", closeErr)
	}
	if got := client.ConnsCount(); got != 0 {
		t.Fatalf("connection was not released after the stream read finished: got %d active connections", got)
	}
}

func TestClientStreamCloseReusesFullyReadResponseConnection(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello world")
	}))
	t.Cleanup(server.Close)

	var dialCount atomic.Int32
	client := HostClient{
		Addr: strings.TrimPrefix(server.URL, "http://"),
		Dial: func(addr string) (net.Conn, error) {
			dialCount.Add(1)
			return net.Dial("tcp", addr)
		},
		StreamResponseBody: true,
	}
	t.Cleanup(client.CloseIdleConnections)

	for range 2 {
		var req Request
		req.SetRequestURI(server.URL)
		resp := AcquireResponse()
		if err := client.Do(&req, resp); err != nil {
			ReleaseResponse(resp)
			t.Fatalf("unexpected request error: %v", err)
		}
		if _, err := io.Copy(io.Discard, resp.BodyStream()); err != nil {
			ReleaseResponse(resp)
			t.Fatalf("unexpected stream read error: %v", err)
		}
		if err := resp.CloseBodyStream(); err != nil {
			ReleaseResponse(resp)
			t.Fatalf("unexpected stream close error: %v", err)
		}
		ReleaseResponse(resp)
	}

	if got := dialCount.Load(); got != 1 {
		t.Fatalf("fully read response connection was not reused: got %d dials", got)
	}
}

func TestClientStreamCloseReusesZeroLengthResponseConnection(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(HeaderContentLength, "0")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	var dialCount atomic.Int32
	client := HostClient{
		Addr: strings.TrimPrefix(server.URL, "http://"),
		Dial: func(addr string) (net.Conn, error) {
			dialCount.Add(1)
			return net.Dial("tcp", addr)
		},
		StreamResponseBody: true,
	}
	t.Cleanup(client.CloseIdleConnections)

	for range 2 {
		var req Request
		req.SetRequestURI(server.URL)
		resp := AcquireResponse()
		if err := client.Do(&req, resp); err != nil {
			ReleaseResponse(resp)
			t.Fatalf("unexpected request error: %v", err)
		}
		if err := resp.CloseBodyStream(); err != nil {
			ReleaseResponse(resp)
			t.Fatalf("unexpected stream close error: %v", err)
		}
		ReleaseResponse(resp)
	}

	if got := dialCount.Load(); got != 1 {
		t.Fatalf("zero-length response connection was not reused: got %d dials", got)
	}
}

func TestClientByteReturningHelpersWithStreamingEnabled(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := []byte("get response")
		if r.Method == http.MethodPost {
			body, _ = io.ReadAll(r.Body)
		}
		w.Header().Set(HeaderContentLength, strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	client := &Client{StreamResponseBody: true}
	hostClient := &HostClient{
		Addr:               strings.TrimPrefix(server.URL, "http://"),
		StreamResponseBody: true,
	}
	t.Cleanup(client.CloseIdleConnections)
	t.Cleanup(hostClient.CloseIdleConnections)

	clients := []struct {
		name   string
		client interface {
			Get([]byte, string) (int, []byte, error)
			Post([]byte, string, *Args) (int, []byte, error)
		}
	}{
		{name: "Client", client: client},
		{name: "HostClient", client: hostClient},
	}

	for _, tc := range clients {
		t.Run(tc.name, func(t *testing.T) {
			statusCode, body, err := tc.client.Get(nil, server.URL)
			if err != nil {
				t.Fatalf("unexpected GET error: %v", err)
			}
			if statusCode != StatusOK {
				t.Fatalf("unexpected GET status code %d", statusCode)
			}
			if string(body) != "get response" {
				t.Fatalf("unexpected GET body %q", body)
			}

			var args Args
			args.Set("foo", "bar")
			statusCode, body, err = tc.client.Post(body[:0], server.URL, &args)
			if err != nil {
				t.Fatalf("unexpected POST error: %v", err)
			}
			if statusCode != StatusOK {
				t.Fatalf("unexpected POST status code %d", statusCode)
			}
			if string(body) != args.String() {
				t.Fatalf("unexpected POST body %q", body)
			}
		})
	}
}

func TestClientByteReturningHelpersHonorMaxResponseBodySizeWithStreamingEnabled(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "response exceeds limit")
	}))
	t.Cleanup(server.Close)

	client := &Client{
		StreamResponseBody:  true,
		MaxResponseBodySize: 8,
	}
	hostClient := &HostClient{
		Addr:                strings.TrimPrefix(server.URL, "http://"),
		StreamResponseBody:  true,
		MaxResponseBodySize: 8,
	}
	t.Cleanup(client.CloseIdleConnections)
	t.Cleanup(hostClient.CloseIdleConnections)

	clients := []struct {
		name   string
		client interface {
			Get([]byte, string) (int, []byte, error)
			Post([]byte, string, *Args) (int, []byte, error)
		}
	}{
		{name: "Client", client: client},
		{name: "HostClient", client: hostClient},
	}

	for _, tc := range clients {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := tc.client.Get(nil, server.URL); !errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("unexpected GET error %v; want %v", err, ErrBodyTooLarge)
			}
			if _, _, err := tc.client.Post(nil, server.URL, nil); !errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("unexpected POST error %v; want %v", err, ErrBodyTooLarge)
			}
		})
	}
}

func TestClientByteReturningHelperPreservesBodyWithPoolLimit(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	SetBodySizePoolLimit(int(oldRequestLimit), 1)
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	client := Client{
		Transport: &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
			resp.Header.SetStatusCode(StatusOK)
			resp.SetBodyString("fresh response")
			return false, nil
		}},
	}
	tests := []struct {
		name string
		do   func([]byte) (int, []byte, error)
	}{
		{name: "GET", do: func(dst []byte) (int, []byte, error) {
			return client.Get(dst, "http://example.com/")
		}},
		{name: "POST", do: func(dst []byte) (int, []byte, error) {
			return client.Post(dst, "http://example.com/", nil)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dst := make([]byte, len("stale response"), 64)
			copy(dst, "stale response")

			statusCode, body, err := tc.do(dst)
			if err != nil {
				t.Fatalf("unexpected request error: %v", err)
			}
			if statusCode != StatusOK {
				t.Fatalf("unexpected status code %d", statusCode)
			}
			if string(body) != "fresh response" {
				t.Fatalf("unexpected response body %q", body)
			}
		})
	}
}

func TestClientByteReturningHelperRetriesBodyReadError(t *testing.T) {
	t.Parallel()

	var dialCount atomic.Int32
	serverDone := make(chan error, 2)
	client := HostClient{
		Addr:                      "example.com:80",
		StreamResponseBody:        true,
		MaxIdemponentCallAttempts: 2,
		RetryIfErr: func(_ *Request, attempts int, err error) (bool, bool) {
			if attempts != 1 {
				t.Errorf("unexpected retry attempt %d", attempts)
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("unexpected retry error %v; want %v", err, io.ErrUnexpectedEOF)
			}
			return false, true
		},
		Dial: func(string) (net.Conn, error) {
			attempt := dialCount.Add(1)
			if attempt > 2 {
				return nil, fmt.Errorf("unexpected dial attempt %d", attempt)
			}
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				reader := bufio.NewReader(serverConn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						serverDone <- err
						return
					}
					if line == "\r\n" {
						break
					}
				}
				body := "short"
				if attempt == 2 {
					body = "hello world"
				}
				_, err := io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 11\r\n\r\n"+body)
				serverDone <- err
			}()
			return clientConn, nil
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	statusCode, body, err := client.Get(nil, "http://example.com/")
	if err != nil {
		t.Fatalf("unexpected GET error: %v", err)
	}
	if statusCode != StatusOK {
		t.Fatalf("unexpected GET status code %d", statusCode)
	}
	if string(body) != "hello world" {
		t.Fatalf("unexpected GET body %q", body)
	}
	if got := dialCount.Load(); got != 2 {
		t.Fatalf("unexpected dial count %d; want 2", got)
	}
	for range 2 {
		if err := <-serverDone; err != nil {
			t.Fatalf("unexpected server error: %v", err)
		}
	}
}

func TestClientStreamingDoesNotPreReadFixedLengthBody(t *testing.T) {
	tests := []struct {
		name               string
		streamResponseBody bool
	}{
		{name: "client option", streamResponseBody: true},
		{name: "response option"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			allowBody := make(chan struct{})
			var allowBodyOnce sync.Once
			releaseBody := func() {
				allowBodyOnce.Do(func() {
					close(allowBody)
				})
			}
			serverDone := make(chan error, 1)
			go func() {
				defer serverConn.Close()
				reader := bufio.NewReader(serverConn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						serverDone <- err
						return
					}
					if line == "\r\n" {
						break
					}
				}
				if _, err := io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 11\r\n\r\n"); err != nil {
					serverDone <- err
					return
				}
				<-allowBody
				_, err := io.WriteString(serverConn, "hello world")
				serverDone <- err
			}()
			t.Cleanup(func() {
				releaseBody()
				_ = clientConn.Close()
				_ = serverConn.Close()
			})

			client := HostClient{
				Addr:               "example.com:80",
				Dial:               func(string) (net.Conn, error) { return clientConn, nil },
				StreamResponseBody: tc.streamResponseBody,
			}
			t.Cleanup(client.CloseIdleConnections)

			var req Request
			req.SetRequestURI("http://example.com/")
			var resp Response
			resp.StreamBody = !tc.streamResponseBody

			doDone := make(chan error, 1)
			go func() {
				doDone <- client.Do(&req, &resp)
			}()

			select {
			case err := <-doDone:
				if err != nil {
					t.Fatalf("unexpected request error: %v", err)
				}
			case <-time.After(time.Second):
				releaseBody()
				select {
				case <-doDone:
				case <-time.After(time.Second):
					_ = clientConn.Close()
					select {
					case <-doDone:
					case <-time.After(time.Second):
						t.Fatal("client did not stop after its connection was closed")
					}
				}
				_ = resp.CloseBodyStream()
				t.Fatal("client waited for the fixed-length response body")
			}

			if _, ok := resp.BodyStream().(*clientStreamBody); !ok {
				t.Fatalf("unexpected body stream type %T", resp.BodyStream())
			}
			releaseBody()
			body, err := io.ReadAll(resp.BodyStream())
			if err != nil {
				t.Fatalf("unexpected body stream error: %v", err)
			}
			if string(body) != "hello world" {
				t.Fatalf("unexpected body %q", body)
			}
			if err := resp.CloseBodyStream(); err != nil {
				t.Fatalf("unexpected close error: %v", err)
			}
			if err := <-serverDone; err != nil {
				t.Fatalf("unexpected server error: %v", err)
			}

			// Only the caller's streaming option should follow resp to another client.
			limited := HostClient{
				Addr:                client.Addr,
				MaxResponseBodySize: 1,
				Dial: func(string) (net.Conn, error) {
					return &singleReadConn{s: "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nbody"}, nil
				},
			}
			t.Cleanup(limited.CloseIdleConnections)
			defer resp.Reset()
			err = limited.Do(&req, &resp)
			if tc.streamResponseBody {
				if !errors.Is(err, ErrBodyTooLarge) {
					t.Fatalf("got %v, want %v", err, ErrBodyTooLarge)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !resp.IsBodyStream() || string(resp.Body()) != "body" {
				t.Fatal("expected the second client to honor Response.StreamBody")
			}
		})
	}
}

func TestClientStreamCloseHonorsLateSetConnectionClose(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                string
		maxResponseBodySize int
	}{
		{name: "zero limit", maxResponseBodySize: 0},
		{name: "positive limit", maxResponseBodySize: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(HeaderContentLength, "11")
				_, _ = io.WriteString(w, "hello world")
			}))
			t.Cleanup(server.Close)

			var dialCount atomic.Int32
			client := HostClient{
				Addr: strings.TrimPrefix(server.URL, "http://"),
				Dial: func(addr string) (net.Conn, error) {
					dialCount.Add(1)
					return net.Dial("tcp", addr)
				},
				MaxResponseBodySize: tc.maxResponseBodySize,
				StreamResponseBody:  true,
			}
			t.Cleanup(client.CloseIdleConnections)

			for i := range 2 {
				var req Request
				req.SetRequestURI(server.URL)
				resp := AcquireResponse()
				if err := client.Do(&req, resp); err != nil {
					ReleaseResponse(resp)
					t.Fatalf("unexpected request error: %v", err)
				}
				if _, ok := resp.BodyStream().(*clientStreamBody); !ok {
					ReleaseResponse(resp)
					t.Fatalf("unexpected body stream type %T", resp.BodyStream())
				}
				if _, err := io.ReadAll(resp.BodyStream()); err != nil {
					ReleaseResponse(resp)
					t.Fatalf("unexpected stream read error: %v", err)
				}
				// The caller only decides the connection is unusable after it
				// consumed the streamed body.
				if i == 0 {
					resp.SetConnectionClose()
				}
				if err := resp.CloseBodyStream(); err != nil {
					ReleaseResponse(resp)
					t.Fatalf("unexpected stream close error: %v", err)
				}
				ReleaseResponse(resp)
			}

			if got := dialCount.Load(); got != 2 {
				t.Fatalf("connection was reused after a late SetConnectionClose: got %d dials", got)
			}
		})
	}
}

func TestClientStreamCloseInterruptsActiveReadAfterEOF(t *testing.T) {
	t.Parallel()

	reader := &blockingStreamReader{
		started: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	var unblockOnce sync.Once
	unblock := func() {
		unblockOnce.Do(func() {
			close(reader.unblock)
		})
	}
	t.Cleanup(unblock)

	released := make(chan bool, 1)
	stream := &clientStreamBody{
		reader:    reader,
		interrupt: unblock,
		release: func(discard bool) {
			released <- discard
		},
	}
	stream.fullyRead = true

	readDone := make(chan error, 1)
	go func() {
		_, err := stream.Read(make([]byte, 1))
		readDone <- err
	}()
	select {
	case <-reader.started:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for stream read to block")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- stream.CloseWithError(nil)
	}()
	select {
	case discard := <-released:
		if !discard {
			t.Fatal("active stream read did not force the connection closed")
		}
	case <-time.After(time.Second):
		t.Fatal("stream close did not interrupt the active read")
	}
	select {
	case <-readDone:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for stream read to finish")
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("unexpected stream close error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for stream close to finish")
	}
}

type blockingStreamReader struct {
	started chan struct{}
	unblock chan struct{}
}

func (r *blockingStreamReader) Read([]byte) (int, error) {
	close(r.started)
	<-r.unblock
	return 0, io.EOF
}

type delayedReadReturnConn struct {
	net.Conn

	delayRead          atomic.Bool
	readStarted        chan struct{}
	underlyingReturned chan struct{}
	allowReadReturn    chan struct{}
	readStartOnce      sync.Once
	readReturnOnce     sync.Once
}

func (c *delayedReadReturnConn) Read(p []byte) (int, error) {
	if !c.delayRead.Load() {
		return c.Conn.Read(p)
	}
	c.readStartOnce.Do(func() {
		close(c.readStarted)
	})
	n, err := c.Conn.Read(p)
	c.readReturnOnce.Do(func() {
		close(c.underlyingReturned)
	})
	<-c.allowReadReturn
	return n, err
}

func TestPipelineClientSetUserAgent(t *testing.T) {
	t.Parallel()

	testPipelineClientSetUserAgent(t, 0)
}

func TestPipelineClientSetUserAgentTimeout(t *testing.T) {
	t.Parallel()

	testPipelineClientSetUserAgent(t, time.Second)
}

func testPipelineClientSetUserAgent(t *testing.T, timeout time.Duration) {
	ln := fasthttputil.NewInmemoryListener()

	userAgentSeen := ""
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			userAgentSeen = string(ctx.UserAgent())
		},
	}
	go s.Serve(ln) //nolint:errcheck

	userAgent := "I'm not fasthttp"
	c := &HostClient{
		Name: userAgent,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	res := AcquireResponse()

	req.SetRequestURI("http://example.com")

	var err error
	if timeout <= 0 {
		err = c.Do(req, res)
	} else {
		err = c.DoTimeout(req, res, timeout)
	}

	if err != nil {
		t.Fatal(err)
	}
	if userAgentSeen != userAgent {
		t.Fatalf("User-Agent defers %q != %q", userAgentSeen, userAgent)
	}
}

func TestHostClientNegativeTimeout(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &HostClient{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://example.com")
	if err := c.DoTimeout(req, nil, -time.Second); err != ErrTimeout {
		t.Fatalf("expected ErrTimeout error got: %+v", err)
	}
	if err := c.DoDeadline(req, nil, time.Now().Add(-time.Second)); err != ErrTimeout {
		t.Fatalf("expected ErrTimeout error got: %+v", err)
	}
	ln.Close()
}

func TestDoDeadlineRetry(t *testing.T) {
	t.Parallel()

	// Fake time, as a stalled machine could use up the deadline on the first try.
	synctest.Test(t, func(t *testing.T) {
		var tries atomic.Int32
		done := make(chan struct{})

		ln := fasthttputil.NewInmemoryListener()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					close(done)
					break
				}
				tries.Add(1)
				br := bufio.NewReader(c)
				(&RequestHeader{}).Read(br)                      //nolint:errcheck
				(&Request{}).readBodyStream(br, 0, false, false) //nolint:errcheck
				if tries.Load() == 1 {
					time.Sleep(time.Millisecond * 10)
				} else {
					time.Sleep(time.Millisecond * 200)
				}
				c.Close()
			}
		}()
		c := &HostClient{
			Dial: func(addr string) (net.Conn, error) {
				return ln.Dial()
			},
		}
		req := AcquireRequest()
		req.Header.SetMethod(MethodGet)
		req.SetRequestURI("http://example.com")
		if err := c.DoDeadline(req, nil, time.Now().Add(time.Millisecond*200)); err != ErrTimeout {
			t.Fatalf("expected ErrTimeout error got: %+v", err)
		}
		ln.Close()
		<-done
		if tr := tries.Load(); tr != 2 {
			t.Fatalf("expected 2 tries got %d", tr)
		}
	})
}

func TestPipelineClientIssue832(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	req := AcquireRequest()
	// Don't defer ReleaseRequest as we use it in a goroutine that might not be done at the end.

	req.SetHost("example.com")

	res := AcquireResponse()
	// Don't defer ReleaseResponse as we use it in a goroutine that might not be done at the end.

	client := PipelineClient{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		ReadTimeout: time.Millisecond * 10,
		Logger:      &testLogger{}, // Ignore log output.
	}

	attempts := 10
	go func() {
		for range attempts {
			c, err := ln.Accept()
			if err != nil {
				t.Error(err)
			}
			if c != nil {
				go func() {
					time.Sleep(time.Millisecond * 50)
					c.Close()
				}()
			}
		}
	}()

	done := make(chan int)
	go func() {
		defer close(done)

		for range attempts {
			if err := client.Do(req, res); err == nil {
				t.Error("error expected")
			}
		}
	}()

	select {
	case <-time.After(testTimeout(time.Second * 2)):
		t.Fatal("PipelineClient did not restart worker")
	case <-done:
	}
}

func TestPipelineClientRestartsAfterIdle(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
	}

	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &PipelineClient{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxIdleConnDuration: 10 * time.Millisecond,
		MaxPendingRequests:  1,
		Logger:              &testLogger{},
	}

	testPipelineClientDoOnce(t, c)
	time.Sleep(50 * time.Millisecond)
	testPipelineClientDoOnce(t, c)

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

func TestPipelineClientChannelLifecycleRace(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
	}

	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &PipelineClient{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxIdleConnDuration: time.Millisecond,
		MaxPendingRequests:  2,
		Logger:              &testLogger{},
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				testPipelineClientDoOnce(t, c)
				time.Sleep(time.Millisecond)
			}
		})
	}
	wg.Wait()

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

func testPipelineClientDoOnce(t *testing.T, c *PipelineClient) {
	t.Helper()

	req := AcquireRequest()
	req.SetRequestURI("http://foobar/baz")
	resp := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(resp)

	if err := c.DoTimeout(req, resp, testTimeout(time.Second)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
	if body := string(resp.Body()); body != "OK" {
		t.Fatalf("unexpected body: %q. Expecting %q", body, "OK")
	}
}

func waitPipelineClientStopped(t *testing.T, c *PipelineClient) {
	t.Helper()

	deadline := time.Now().Add(testTimeout(3 * time.Second))
	for {
		stopped := true
		c.connClientsLock.Lock()
		for _, cc := range c.connClients {
			cc.chLock.Lock()
			stopped = stopped && cc.chs == nil
			cc.chLock.Unlock()
		}
		c.connClientsLock.Unlock()
		if stopped {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("pipeline worker did not stop")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPipelineClientRetiresAfterDialFailure(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"DoTimeout", "DoDeadline"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			clientConn, serverConn := net.Pipe()
			var available atomic.Bool
			var dials atomic.Int64
			c := &PipelineClient{
				MaxIdleConnDuration: 10 * time.Millisecond,
				Logger:              log.New(io.Discard, "", 0),
				Dial: func(string) (net.Conn, error) {
					dials.Add(1)
					if !available.Load() {
						return nil, errors.New("connection refused")
					}
					return clientConn, nil
				},
			}
			t.Cleanup(func() {
				_ = clientConn.Close()
				_ = serverConn.Close()
				waitPipelineClientStopped(t, c)
			})
			var req Request
			var resp Response
			req.SetRequestURI("http://example.test/")
			timeout := testTimeout(50 * time.Millisecond)
			var err error
			switch method {
			case "DoTimeout":
				err = c.DoTimeout(&req, &resp, timeout)
			case "DoDeadline":
				err = c.DoDeadline(&req, &resp, time.Now().Add(timeout))
			}
			if !errors.Is(err, ErrTimeout) {
				t.Fatalf("got %v, want ErrTimeout", err)
			}
			waitPipelineClientStopped(t, c)
			if got := dials.Load(); got == 0 || got > 2 {
				t.Fatalf("got %d failed dials for one timed-out request", got)
			}

			// Retirement must allow the same client to serve new requests.
			available.Store(true)
			go func() {
				defer serverConn.Close()
				var req Request
				if req.Read(bufio.NewReader(serverConn)) == nil {
					_, _ = io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
				}
			}()
			if err := c.DoTimeout(&req, &resp, testTimeout(time.Second)); err != nil {
				t.Fatalf("request after retirement failed: %v", err)
			}
			if got := string(resp.Body()); got != "OK" {
				t.Fatalf("body = %q, want OK", got)
			}
		})
	}
}

func TestPipelineClientClosesAbandonedRequestStream(t *testing.T) {
	t.Parallel()

	c := &PipelineClient{
		Logger: log.New(io.Discard, "", 0),
		Dial: func(string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		},
	}
	t.Cleanup(func() { waitPipelineClientStopped(t, c) })
	closed := make(chan struct{})
	var req Request
	req.SetRequestURI("http://example.test/")
	req.SetBodyStream(&testReader{
		onClose: func() error {
			// Closing an abandoned stream must not hold the client lock.
			if n := c.PendingRequests(); n != 0 {
				t.Errorf("got %d pending requests after timeout", n)
			}
			close(closed)
			return nil
		},
	}, 1)
	if err := c.DoTimeout(&req, nil, testTimeout(50*time.Millisecond)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v, want ErrTimeout", err)
	}
	select {
	case <-closed:
	case <-time.After(testTimeout(3 * time.Second)):
		t.Fatal("abandoned request body stream was not closed")
	}
}

func TestPipelineClientDeadlineStreamOwnership(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		capacity   int
		wantClosed int
	}{
		{"before enqueue", 0, 1},
		{"after enqueue", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Leave the queue without a worker so the deadline expires
				// either waiting for a slot or waiting for the response.
				chs := &pipelineConnChannels{chW: make(chan *pipelineWork, tc.capacity)}
				c := &pipelineConnClient{chs: chs}
				var req Request
				var closed int
				req.SetRequestURI("http://example.test/")
				req.SetBodyStream(&testReader{onClose: func() error {
					closed++
					return nil
				}}, 1)
				err := c.DoDeadline(&req, nil, time.Now().Add(time.Second))
				if !errors.Is(err, ErrTimeout) {
					t.Fatalf("got %v, want ErrTimeout", err)
				}
				req.Reset()
				if closed != tc.wantClosed {
					t.Fatalf("closed %d times at timeout, want %d", closed, tc.wantClosed)
				}
				c.tryRetirePipelineConnChannels(chs)
				if closed != 1 {
					t.Fatalf("closed %d times after retirement, want 1", closed)
				}
			})
		})
	}
}

func TestPipelineClientPendingRequestsDoesNotStartWorker(t *testing.T) {
	t.Parallel()

	var dials atomic.Int32
	var serverWG sync.WaitGroup
	dialAndServeOnce := func(string) (net.Conn, error) {
		dials.Add(1)
		clientConn, serverConn := net.Pipe()
		serverWG.Go(func() {
			defer serverConn.Close()
			var req Request
			if req.Read(bufio.NewReader(serverConn)) == nil {
				_, _ = io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
			}
		})
		return clientConn, nil
	}

	c := &PipelineClient{
		MaxIdleConnDuration: 10 * time.Millisecond,
		Logger:              log.New(io.Discard, "", 0),
		Dial:                dialAndServeOnce,
	}
	t.Cleanup(func() {
		waitPipelineClientStopped(t, c)
		serverWG.Wait()
	})

	var req Request
	var resp Response
	req.SetRequestURI("http://example.test/")
	if err := c.DoTimeout(&req, &resp, testTimeout(time.Second)); err != nil {
		t.Fatalf("initial request failed: %v", err)
	}
	if got := string(resp.Body()); got != "OK" {
		t.Fatalf("body = %q, want OK", got)
	}

	// Wait for the idle pipeline worker to retire and clear cc.chs.
	waitPipelineClientStopped(t, c)
	dialsAfterFirst := dials.Load()

	assertNoActiveChannels := func(step string) {
		t.Helper()
		c.connClientsLock.Lock()
		defer c.connClientsLock.Unlock()
		for _, cc := range c.connClients {
			cc.chLock.Lock()
			active := cc.chs != nil
			cc.chLock.Unlock()
			if active {
				t.Fatalf("%s: expected pipeline worker to stay stopped, but channels were initialized", step)
			}
		}
	}

	// Polling PendingRequests on an idle client (directly or via LBClient)
	// must not allocate channels, start a pipelineWorker, or dial upstream.
	if n := c.PendingRequests(); n != 0 {
		t.Fatalf("PendingRequests = %d, want 0", n)
	}
	assertNoActiveChannels("after PendingRequests")

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				if n := c.PendingRequests(); n != 0 {
					t.Errorf("concurrent PendingRequests = %d, want 0", n)
				}
			}
		})
	}
	wg.Wait()
	assertNoActiveChannels("after concurrent PendingRequests")

	// A rejected call (such as an already-expired timeout) picks a connClient via
	// PendingRequests and must not restart the retired worker either.
	if err := c.DoTimeout(&req, &resp, 0); !errors.Is(err, ErrTimeout) {
		t.Fatalf("DoTimeout(0) = %v, want ErrTimeout", err)
	}
	assertNoActiveChannels("after expired DoTimeout")

	if got := dials.Load(); got != dialsAfterFirst {
		t.Fatalf("Dial called %d times, want %d (spurious dials from PendingRequests)", got, dialsAfterFirst)
	}

	// Verify PendingRequests still reports queued requests accurately when a worker is active.
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	var dialOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseDial) }) }
	var activeWG sync.WaitGroup
	c2 := &PipelineClient{
		MaxIdleConnDuration: 10 * time.Millisecond,
		Logger:              log.New(io.Discard, "", 0),
		Dial: func(string) (net.Conn, error) {
			dialOnce.Do(func() { close(dialStarted) })
			<-releaseDial
			clientConn, serverConn := net.Pipe()
			activeWG.Go(func() {
				defer serverConn.Close()
				var r Request
				if r.Read(bufio.NewReader(serverConn)) == nil {
					_, _ = io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
				}
			})
			return clientConn, nil
		},
	}
	t.Cleanup(func() {
		release()
		waitPipelineClientStopped(t, c2)
		activeWG.Wait()
	})

	doErr := make(chan error, 1)
	go func() {
		var r Request
		r.SetRequestURI("http://example.test/")
		doErr <- c2.Do(&r, nil)
	}()

	select {
	case <-dialStarted:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timed out waiting for dial to start")
	}

	deadline := time.Now().Add(testTimeout(time.Second))
	for c2.PendingRequests() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("PendingRequests = %d, want 1 while request is queued", c2.PendingRequests())
		}
		time.Sleep(time.Millisecond)
	}

	release()
	select {
	case err := <-doErr:
		if err != nil {
			t.Fatalf("queued Do failed: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timed out waiting for queued Do")
	}
}

func TestPipelineClientThrottlesDialFailures(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	firstDial := make(chan struct{})
	var available atomic.Bool
	var dials atomic.Int64
	c := &PipelineClient{
		MaxIdleConnDuration: 10 * time.Millisecond,
		Logger:              log.New(io.Discard, "", 0),
		Dial: func(string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				close(firstDial)
			}
			if !available.Load() {
				return nil, errors.New("connection refused")
			}
			return clientConn, nil
		},
	}
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
		waitPipelineClientStopped(t, c)
	})
	go func() {
		defer serverConn.Close()
		var req Request
		if req.Read(bufio.NewReader(serverConn)) == nil {
			_, _ = io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
		}
	}()
	done := make(chan error, 1)
	go func() {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.test/")
		err := c.DoTimeout(&req, &resp, testTimeout(5*time.Second))
		if err == nil && string(resp.Body()) != "OK" {
			err = fmt.Errorf("body = %q, want OK", resp.Body())
		}
		done <- err
	}()
	select {
	case <-firstDial:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("request did not start dialing")
	}
	time.Sleep(100 * time.Millisecond)
	if got := dials.Load(); got > 2 {
		t.Errorf("connection failure caused %d dials in 100ms", got)
	}
	available.Store(true)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("pending request failed after connection recovered: %v", err)
		}
	case <-time.After(testTimeout(6 * time.Second)):
		t.Fatal("pending request was not retried")
	}
}

func TestClientClosesSwitchedProtocolConnection(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"HostClient", "PipelineClient"} {
		t.Run(name, func(t *testing.T) {
			clientConn, peer := net.Pipe()
			defer clientConn.Close()
			defer peer.Close()

			dial := func(string) (net.Conn, error) { return clientConn, nil }
			var do func(*Request, *Response) error
			switch name {
			case "HostClient":
				c := &HostClient{Addr: "example.com:80", Dial: dial, MaxIdleConnDuration: time.Hour}
				do = c.Do
			case "PipelineClient":
				c := &PipelineClient{Addr: "example.com:80", Dial: dial, MaxIdleConnDuration: time.Hour}
				do = c.Do
			}

			serverDone := make(chan error, 1)
			go func() {
				var req Request
				if err := req.Read(bufio.NewReader(peer)); err != nil {
					serverDone <- err
					return
				}
				_, err := io.WriteString(peer, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
				serverDone <- err
			}()

			var req Request
			req.SetRequestURI("http://example.com/")
			req.Header.Set(HeaderConnection, "Upgrade")
			req.Header.Set(HeaderUpgrade, "test")
			var resp Response
			if err := do(&req, &resp); err != nil {
				t.Fatal(err)
			}
			if err := <-serverDone; err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode() != StatusSwitchingProtocols {
				t.Fatalf("unexpected response status %d", resp.StatusCode())
			}
			_ = peer.SetReadDeadline(time.Now().Add(testTimeout(time.Second)))
			var b [1]byte
			if _, err := peer.Read(b[:]); err != io.EOF {
				t.Fatalf("expected the client to close the upgraded connection, got %v", err)
			}
		})
	}
}

func TestPipelineClientSkipsEarlyHints(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	firstRequestRead := make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		defer serverConn.Close()

		br := bufio.NewReader(serverConn)
		for i := range 2 {
			var req Request
			if err := req.Read(br); err != nil {
				serverDone <- fmt.Errorf("read request %d: %w", i, err)
				return
			}
			if i == 0 {
				close(firstRequestRead)
			}
		}

		_, err := io.WriteString(serverConn,
			"HTTP/1.1 103 Early Hints\r\nLink: </style.css>; rel=preload\r\n\r\n"+
				"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nFIRST"+
				"HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nSECOND")
		serverDone <- err
	}()

	var dialMu sync.Mutex
	dialed := false
	c := &PipelineClient{
		Dial: func(string) (net.Conn, error) {
			dialMu.Lock()
			defer dialMu.Unlock()
			if dialed {
				return nil, errors.New("unexpected second dial")
			}
			dialed = true
			return clientConn, nil
		},
		MaxPendingRequests:  2,
		MaxIdleConnDuration: time.Second,
		Logger:              &testLogger{},
	}

	type result struct {
		index  int
		status int
		body   string
		err    error
	}
	results := make(chan result, 2)
	do := func(index int, uri string) {
		go func() {
			var req Request
			var resp Response
			req.SetRequestURI(uri)
			err := c.DoTimeout(&req, &resp, testTimeout(time.Second))
			results <- result{index: index, status: resp.StatusCode(), body: string(resp.Body()), err: err}
		}()
	}

	do(0, "http://example.test/first")
	select {
	case <-firstRequestRead:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("server did not receive first request")
	}
	do(1, "http://example.test/second")

	got := make([]result, 2)
	for range 2 {
		r := <-results
		got[r.index] = r
	}
	for i, want := range []string{"FIRST", "SECOND"} {
		if got[i].err != nil {
			t.Fatalf("request %d failed: %v", i, got[i].err)
		}
		if got[i].status != StatusOK || got[i].body != want {
			t.Fatalf("request %d received status %d and body %q; want 200 and %q", i, got[i].status, got[i].body, want)
		}
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("server failed: %v", err)
	}
}

func TestClientReuseResponseAfterHead(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetBodyString("body of " + string(ctx.Method()))
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()
	defer ln.Close()

	dial := func(string) (net.Conn, error) { return ln.Dial() }
	clients := map[string]clientDoer{
		"HostClient":     &HostClient{Addr: "example.com", Dial: dial},
		"PipelineClient": &PipelineClient{Addr: "example.com", Dial: dial},
	}
	for name, c := range clients {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/")
		req.Header.SetMethod(MethodHead)
		if err := c.Do(&req, &resp); err != nil {
			t.Fatalf("%s: HEAD: %v", name, err)
		}
		// Writing the HEAD response must keep the advertised length even
		// though no body was read.
		var w bytes.Buffer
		if _, err := resp.WriteTo(&w); err != nil {
			t.Fatalf("%s: WriteTo: %v", name, err)
		}
		head, body, _ := strings.Cut(w.String(), "\r\n\r\n")
		if !strings.Contains(head+"\r\n", "\r\nContent-Length: 12\r\n") {
			t.Errorf("%s: HEAD response written as %q, want Content-Length: 12", name, w.String())
		}
		if body != "" {
			t.Errorf("%s: HEAD response written with body %q, want none", name, body)
		}
		req.Header.SetMethod(MethodGet)
		if err := c.Do(&req, &resp); err != nil {
			t.Fatalf("%s: GET: %v", name, err)
		}
		if got := string(resp.Body()); got != "body of GET" {
			t.Errorf("%s: GET after HEAD with the same Response got body %q, want %q", name, got, "body of GET")
		}
	}
}

func TestClientSkipBodyKeepsConnectionUsable(t *testing.T) {
	t.Parallel()

	// The skipped body is larger than the read buffer and ends with something
	// that looks like a response, so it must not stay on the connection.
	bigBody := strings.Repeat("x", 64*1024) + "HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\nINJECTED"
	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		// The server sees the connection closed while it writes the skipped body.
		Logger: &testLogger{},
		Handler: func(ctx *RequestCtx) {
			if string(ctx.Path()) == "/big" {
				ctx.SetBodyString(bigBody)
				return
			}
			ctx.SetBodyString("body of " + string(ctx.Method()) + " " + string(ctx.Path()))
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()
	defer ln.Close()

	dial := func(string) (net.Conn, error) { return ln.Dial() }
	clients := map[string]clientDoer{
		"HostClient":     &HostClient{Addr: "example.com", Dial: dial},
		"PipelineClient": &PipelineClient{Addr: "example.com", Dial: dial},
	}
	for name, c := range clients {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/big")
		resp.SkipBody = true
		if err := c.Do(&req, &resp); err != nil {
			t.Fatalf("%s: GET /big: %v", name, err)
		}
		if len(resp.Body()) != 0 {
			t.Errorf("%s: SkipBody response has a %d byte body", name, len(resp.Body()))
		}

		var req2 Request
		var resp2 Response
		req2.SetRequestURI("http://example.com/next")
		req2.Header.SetMethod(MethodPost)
		if err := c.Do(&req2, &resp2); err != nil {
			t.Fatalf("%s: POST /next after a skipped body: %v", name, err)
		}
		if got, want := string(resp2.Body()), "body of POST /next"; got != want {
			t.Errorf("%s: POST /next after a skipped body got %q, want %q", name, got, want)
		}
	}
}

func TestHostClientClosesConnAfterAmbiguousResponse(t *testing.T) {
	t.Parallel()

	// The injected response starts right after the client's read buffer, so the
	// next request gets it if the connection is reused.
	const readBufferSize = 4096
	inject := func(response string) string {
		return response + strings.Repeat("x", readBufferSize-len(response)) +
			"HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\nINJECTED"
	}
	tests := []struct {
		name     string
		method   string
		response string
		idle     int
	}{
		{"clean", MethodGet, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirst", 1},
		{"CRLF after Content-Length", MethodGet, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirst\r\n", 1},
		{"CR after Content-Length", MethodGet, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirst\r", 0},
		{"LF CR after Content-Length", MethodGet, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirst\n\r", 0},
		{"bytes after Content-Length", MethodGet, inject("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirst"), 0},
		{"bytes after last chunk", MethodGet, inject("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nfirst\r\n0\r\n\r\n"), 0},
		{"bytes after HEAD", MethodHead, inject("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\n"), 0},
		{"bytes after 304", MethodGet, inject("HTTP/1.1 304 Not Modified\r\n\r\n"), 0},
		{"Content-Length and Transfer-Encoding", MethodGet, "HTTP/1.1 200 OK\r\nContent-Length: 15\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nfirst\r\n0\r\n\r\n", 0},
		{"Transfer-Encoding in HTTP/1.0", MethodGet, "HTTP/1.0 200 OK\r\nConnection: keep-alive\r\nTransfer-Encoding: chunked\r\nContent-Length: 5\r\n\r\nfirst", 0},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tt.name, stream), func(t *testing.T) {
				t.Parallel()

				ln := fasthttputil.NewInmemoryListener()
				defer ln.Close()
				var requests atomic.Int32
				go func() {
					for {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						go func() {
							defer conn.Close()
							br := bufio.NewReader(conn)
							for {
								var req Request
								if err := req.Read(br); err != nil {
									return
								}
								response := "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nnext"
								if requests.Add(1) == 1 {
									response = tt.response
								}
								if _, err := conn.Write([]byte(response)); err != nil {
									return
								}
							}
						}()
					}
				}()

				c := &HostClient{
					Addr:               "example.com",
					Dial:               func(string) (net.Conn, error) { return ln.Dial() },
					ReadBufferSize:     readBufferSize,
					StreamResponseBody: stream,
				}
				do := func(method string) string {
					var req Request
					var resp Response
					req.SetRequestURI("http://example.com/")
					req.Header.SetMethod(method)
					if err := c.Do(&req, &resp); err != nil {
						t.Fatal(err)
					}
					if resp.BodyStream() == nil {
						return string(resp.Body())
					}
					body, err := io.ReadAll(resp.BodyStream())
					if err != nil {
						t.Fatal(err)
					}
					if err := resp.CloseBodyStream(); err != nil {
						t.Fatal(err)
					}
					return string(body)
				}

				want := "first"
				if tt.method == MethodHead || strings.Contains(tt.response, " 304 ") {
					want = ""
				}
				if got := do(tt.method); got != want {
					t.Fatalf("unexpected body %q. Expecting %q", got, want)
				}
				if n := c.IdleConnsCount(); n != tt.idle {
					t.Errorf("unexpected idle connection count %d. Expecting %d", n, tt.idle)
				}
				if got := do(MethodGet); got != "next" {
					t.Errorf("next request got %q. Expecting %q", got, "next")
				}
			})
		}
	}
}

func TestPipelineClientSkipBodyDoesNotBufferBody(t *testing.T) {
	t.Parallel()

	const bigSize = 8 << 20
	bigBody := strings.Repeat("x", bigSize)
	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			switch string(ctx.Path()) {
			case "/big":
				ctx.SetBodyString(bigBody)
			case "/big-chunked":
				ctx.SetBodyStream(strings.NewReader(bigBody), -1)
			default:
				ctx.SetBodyString("body of " + string(ctx.Path()))
			}
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()
	defer ln.Close()

	var dials atomic.Int32
	c := &PipelineClient{
		Addr: "example.com",
		Dial: func(string) (net.Conn, error) {
			dials.Add(1)
			return ln.Dial()
		},
	}
	methods := []struct {
		name string
		do   func(*Request, *Response) error
	}{
		{"Do", c.Do},
		{"DoTimeout", func(req *Request, resp *Response) error {
			return c.DoTimeout(req, resp, 10*time.Second)
		}},
		{"DoDeadline", func(req *Request, resp *Response) error {
			return c.DoDeadline(req, resp, time.Now().Add(10*time.Second))
		}},
	}
	for _, m := range methods {
		for _, keepBodyBuffer := range []bool{false, true} {
			for _, path := range []string{"/big", "/big-chunked"} {
				name := fmt.Sprintf("%s KeepBodyBuffer=%v GET %s", m.name, keepBodyBuffer, path)
				var req Request
				var resp Response
				resp.KeepBodyBuffer = keepBodyBuffer
				resp.SkipBody = true
				req.SetRequestURI("http://example.com" + path)
				if err := m.do(&req, &resp); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if !resp.SkipBody {
					t.Errorf("%s: SkipBody was cleared", name)
				}
				if len(resp.Body()) != 0 {
					t.Errorf("%s: SkipBody response has a %d byte body", name, len(resp.Body()))
				}
				if resp.body != nil && cap(resp.body.B) >= bigSize {
					t.Errorf("%s: skipping the body grew the response buffer to %d bytes", name, cap(resp.body.B))
				}

				req.SetRequestURI("http://example.com/next")
				resp.SkipBody = false
				if err := m.do(&req, &resp); err != nil {
					t.Fatalf("%s: GET /next after the skipped body: %v", name, err)
				}
				if got, want := string(resp.Body()), "body of /next"; got != want {
					t.Errorf("%s: GET /next after the skipped body got %q, want %q", name, got, want)
				}
			}
		}
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("skipped bodies took %d dials, want 1", n)
	}
}

func TestPipelineClientSkipBodyHonorsMaxResponseBodySize(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Logger: &testLogger{},
		Handler: func(ctx *RequestCtx) {
			if string(ctx.Path()) == "/chunked" {
				ctx.SetBodyStream(strings.NewReader(strings.Repeat("x", 1024)), -1)
				return
			}
			ctx.SetBodyString(strings.Repeat("x", 1024))
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()
	defer ln.Close()

	for _, path := range []string{"/fixed", "/chunked"} {
		c := &PipelineClient{
			Addr:                "example.com",
			Dial:                func(string) (net.Conn, error) { return ln.Dial() },
			MaxResponseBodySize: 100,
		}
		var req Request
		var resp Response
		resp.SkipBody = true
		req.SetRequestURI("http://example.com" + path)
		if err := c.Do(&req, &resp); !errors.Is(err, ErrBodyTooLarge) {
			t.Errorf("GET %s: got error %v, want %v", path, err, ErrBodyTooLarge)
		}
	}
}

func TestPipelineClientSkipBodyIdentityBodyTooLargeDoesNotBlock(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	release := make(chan struct{})
	defer close(release)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		var req Request
		if err := req.Read(br); err != nil {
			t.Error(err)
			return
		}
		// No Content-Length and no Transfer-Encoding: the body runs until the
		// connection closes. Send one byte more than the limit, far less than
		// the client's read buffer, and keep the connection open.
		resp := "HTTP/1.1 200 OK\r\n\r\n" + strings.Repeat("x", 101)
		if _, err := conn.Write([]byte(resp)); err != nil {
			t.Error(err)
			return
		}
		<-release
	}()

	c := &PipelineClient{
		Addr:                "example.com",
		Dial:                func(string) (net.Conn, error) { return ln.Dial() },
		MaxResponseBodySize: 100,
	}
	var req Request
	var resp Response
	resp.SkipBody = true
	req.SetRequestURI("http://example.com/")

	errCh := make(chan error, 1)
	go func() { errCh <- c.Do(&req, &resp) }()
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrBodyTooLarge) {
			t.Fatalf("got error %v, want %v", err, ErrBodyTooLarge)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Do blocked instead of returning ErrBodyTooLarge")
	}
}

func TestClientConnectTunnelResponseHasNoBody(t *testing.T) {
	t.Parallel()

	for _, skipBody := range []bool{false, true} {
		ln := fasthttputil.NewInmemoryListener()
		release := make(chan struct{})
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					var req Request
					if err := req.Read(bufio.NewReader(conn)); err != nil {
						return
					}
					// The tunnel is established: the response ends at its
					// header and the connection stays open.
					if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
						t.Error(err)
						return
					}
					<-release
				}()
			}
		}()

		dial := func(string) (net.Conn, error) { return ln.Dial() }
		clients := map[string]clientDoer{
			"HostClient":     &HostClient{Addr: "proxy.example.com", Dial: dial},
			"PipelineClient": &PipelineClient{Addr: "proxy.example.com", Dial: dial},
		}
		for name, c := range clients {
			var req Request
			var resp Response
			resp.SkipBody = skipBody
			req.Header.SetMethod(MethodConnect)
			req.SetRequestURI("http://example.com:443/")

			errCh := make(chan error, 1)
			go func() { errCh <- c.Do(&req, &resp) }()
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("%s (SkipBody=%v): %v", name, skipBody, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s (SkipBody=%v): Do blocked on the open tunnel", name, skipBody)
			}
			if resp.StatusCode() != StatusOK || len(resp.Body()) != 0 {
				t.Fatalf("%s (SkipBody=%v): got status %d body %q", name, skipBody, resp.StatusCode(), resp.Body())
			}
		}
		close(release)
		ln.Close()
	}
}

func TestPipelineClientQueuedRequestWaitsForConnectResponse(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	connectReceived := make(chan struct{})
	respond := make(chan struct{})
	leaked := make(chan string, 1)
	release := make(chan struct{})
	defer close(release)
	secondReq := make(chan string, 1)
	go func() {
		// First connection: the proxy holds the CONNECT response open.
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		var req Request
		if err := req.Read(br); err != nil {
			t.Error(err)
			return
		}
		close(connectReceived)
		go func() {
			// Anything the client sends from here on would go to the
			// tunnel target.
			buf := make([]byte, 4096)
			n, _ := br.Read(buf)
			if n > 0 {
				leaked <- string(buf[:n])
			}
		}()
		<-respond
		if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			t.Error(err)
			return
		}

		// Second connection: queued requests must arrive here.
		conn2, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn2.Close()
		br2 := bufio.NewReader(conn2)
		var req2 Request
		if err := req2.Read(br2); err != nil {
			t.Error(err)
			return
		}
		secondReq <- string(req2.Header.Method()) + " " + string(req2.Header.Peek(HeaderAuthorization))
		if _, err := conn2.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")); err != nil {
			t.Error(err)
		}
		<-release
	}()

	c := &PipelineClient{
		Addr:     "proxy.example.com",
		Dial:     func(string) (net.Conn, error) { return ln.Dial() },
		MaxConns: 1,
	}

	var connectReq Request
	var connectResp Response
	connectReq.Header.SetMethod(MethodConnect)
	connectReq.SetRequestURI("http://example.com:443/")
	connectErr := make(chan error, 1)
	go func() { connectErr <- c.Do(&connectReq, &connectResp) }()
	<-connectReceived

	var getReq Request
	var getResp Response
	getReq.SetRequestURI("http://proxy.example.com/secret")
	getReq.Header.Set(HeaderAuthorization, "Bearer secret")
	getErr := make(chan error, 1)
	go func() { getErr <- c.Do(&getReq, &getResp) }()

	// The reader already took CONNECT off the queue, so the GET is the only
	// pending request. Then give the writer time to send it if it would.
	deadline := time.Now().Add(5 * time.Second)
	for c.PendingRequests() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("GET was not queued")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	close(respond)

	select {
	case err := <-connectErr:
		if err != nil {
			t.Fatalf("CONNECT: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CONNECT blocked")
	}
	if connectResp.StatusCode() != StatusOK {
		t.Fatalf("CONNECT: got status %d", connectResp.StatusCode())
	}
	select {
	case err := <-getErr:
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GET blocked")
	}
	if got := string(getResp.Body()); got != "ok" {
		t.Fatalf("GET: got body %q, want %q", got, "ok")
	}
	select {
	case got := <-secondReq:
		if got != "GET Bearer secret" {
			t.Fatalf("second connection got %q", got)
		}
	default:
		t.Fatal("GET didn't reach the second connection")
	}
	select {
	case b := <-leaked:
		t.Fatalf("bytes sent on the CONNECT connection after the CONNECT request: %q", b)
	default:
	}
}

func TestClientResponseReadAfterHead(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetBodyString("body")
		},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()
	defer ln.Close()

	dial := func(string) (net.Conn, error) { return ln.Dial() }
	clients := map[string]clientDoer{
		"HostClient":     &HostClient{Addr: "example.com", Dial: dial},
		"PipelineClient": &PipelineClient{Addr: "example.com", Dial: dial},
	}
	for name, c := range clients {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/")
		req.Header.SetMethod(MethodHead)
		if err := c.Do(&req, &resp); err != nil {
			t.Fatalf("%s: HEAD: %v", name, err)
		}

		// Reading a new response into the same Response must not treat it
		// as a response to the earlier HEAD.
		resp.SkipBody = false
		br := bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nbody"))
		if err := resp.Read(br); err != nil {
			t.Fatalf("%s: Read: %v", name, err)
		}
		if got := string(resp.Body()); got != "body" {
			t.Errorf("%s: Read after HEAD got body %q, want %q", name, got, "body")
		}
		if n := br.Buffered(); n != 0 {
			t.Errorf("%s: Read after HEAD left %d bytes unread", name, n)
		}
	}
}

func TestPipelineClientSkipBodyChunkExtensionLimit(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	ext := strings.Repeat("a", 1024)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req Request
		if err := req.Read(bufio.NewReader(conn)); err != nil {
			t.Error(err)
			return
		}
		// 32 one-byte chunks: within a 32-byte body limit, but with 32 KiB
		// of chunk extensions.
		wire := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" +
			strings.Repeat("1;"+ext+"\r\nx\r\n", 32) + "0\r\n\r\n"
		_, _ = conn.Write([]byte(wire))
	}()

	c := &PipelineClient{
		Addr:                "example.com",
		Dial:                func(string) (net.Conn, error) { return ln.Dial() },
		MaxResponseBodySize: 32,
	}
	var req Request
	var resp Response
	resp.SkipBody = true
	req.SetRequestURI("http://example.com/")
	err := c.Do(&req, &resp)
	if !errors.As(err, new(ErrBrokenChunk)) {
		t.Fatalf("got %v, want ErrBrokenChunk", err)
	}
}

func TestPipelineClientSkipBodyIdentityBodyMaxIntLimit(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req Request
		if err := req.Read(bufio.NewReader(conn)); err != nil {
			t.Error(err)
			return
		}
		// Close-delimited body: no Content-Length, no Transfer-Encoding.
		if _, err := conn.Write([]byte("HTTP/1.1 200 OK\r\n\r\nBODY")); err != nil {
			t.Error(err)
		}
	}()

	c := &PipelineClient{
		Addr:                "example.com",
		Dial:                func(string) (net.Conn, error) { return ln.Dial() },
		MaxResponseBodySize: math.MaxInt,
	}
	var req Request
	var resp Response
	resp.SkipBody = true
	req.SetRequestURI("http://example.com/")
	if err := c.Do(&req, &resp); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.Body()) != 0 {
		t.Fatalf("SkipBody response has a %d byte body", len(resp.Body()))
	}
}

func TestDiscardBodyIdentityMaxIntLimit(t *testing.T) {
	t.Parallel()

	br := bufio.NewReader(strings.NewReader("BODY"))
	if err := discardBodyIdentity(br, math.MaxInt); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("body was not consumed: %v", err)
	}
}

func TestPipelineClientStreamBodyHeadHasNoBodyStream(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		keepBodyBuffer bool
		do             func(*PipelineClient, *Request, *Response) error
	}{
		{name: "Do", do: func(c *PipelineClient, req *Request, resp *Response) error {
			return c.Do(req, resp)
		}},
		{name: "DoTimeout", do: func(c *PipelineClient, req *Request, resp *Response) error {
			return c.DoTimeout(req, resp, 5*time.Second)
		}},
		{name: "DoDeadline", do: func(c *PipelineClient, req *Request, resp *Response) error {
			return c.DoDeadline(req, resp, time.Now().Add(5*time.Second))
		}},
		{name: "DoTimeout KeepBodyBuffer", keepBodyBuffer: true, do: func(c *PipelineClient, req *Request, resp *Response) error {
			return c.DoTimeout(req, resp, 5*time.Second)
		}},
		{name: "DoDeadline KeepBodyBuffer", keepBodyBuffer: true, do: func(c *PipelineClient, req *Request, resp *Response) error {
			return c.DoDeadline(req, resp, time.Now().Add(5*time.Second))
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ln := fasthttputil.NewInmemoryListener()
			t.Cleanup(func() { _ = ln.Close() })

			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				br := bufio.NewReader(conn)
				var req Request
				if err := req.Read(br); err != nil {
					t.Error(err)
					return
				}
				// HEAD response announcing a body it doesn't send.
				if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\n"); err != nil {
					t.Error(err)
					return
				}
				// Keep the connection open until the client is done.
				_, _ = br.ReadByte()
			}()

			c := &PipelineClient{
				Addr:   "example.com",
				Dial:   func(string) (net.Conn, error) { return ln.Dial() },
				Logger: &testLogger{},
			}
			var req Request
			req.Header.SetMethod(MethodHead)
			req.SetRequestURI("http://example.com/")
			var resp Response
			resp.StreamBody = true
			if tc.keepBodyBuffer {
				resp.KeepBodyBuffer = true
				resp.SetBodyString("stale")
			}
			if err := tc.do(c, &req, &resp); err != nil {
				t.Fatalf("request failed: %v", err)
			}
			if resp.IsBodyStream() {
				t.Fatalf("HEAD response has a body stream %T", resp.BodyStream())
			}
			if len(resp.Body()) != 0 {
				t.Fatalf("HEAD response has a %d byte body", len(resp.Body()))
			}
		})
	}
}

func TestClientSkipBodyReusesConnectionForEmptyBody(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {},
	}
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Error(err)
		}
	}()
	defer ln.Close()

	var dials atomic.Int32
	dial := func(string) (net.Conn, error) {
		dials.Add(1)
		return ln.Dial()
	}
	clients := map[string]clientDoer{
		"HostClient":     &HostClient{Addr: "example.com", Dial: dial},
		"PipelineClient": &PipelineClient{Addr: "example.com", Dial: dial},
	}
	for name, c := range clients {
		dials.Store(0)
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/")
		resp.SkipBody = true
		for i := range 10 {
			if err := c.Do(&req, &resp); err != nil {
				t.Fatalf("%s: request %d: %v", name, i, err)
			}
			if resp.Header.ContentLength() != 0 {
				t.Fatalf("%s: got Content-Length %d, want 0", name, resp.Header.ContentLength())
			}
		}
		if n := dials.Load(); n != 1 {
			t.Errorf("%s: 10 empty SkipBody responses took %d dials, want 1", name, n)
		}
	}
}

func TestPipelineClientHeadResponseWithContentLength(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	firstRequestRead := make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		defer serverConn.Close()

		br := bufio.NewReader(serverConn)
		for i := range 2 {
			var req Request
			if err := req.Read(br); err != nil {
				serverDone <- fmt.Errorf("read request %d: %w", i, err)
				return
			}
			if i == 0 {
				if !req.Header.IsHead() {
					serverDone <- fmt.Errorf("request 0 method is %q; want HEAD", req.Header.Method())
					return
				}
				close(firstRequestRead)
			}
		}

		// The HEAD response declares the length of the body a GET would
		// return, but carries none (RFC 9112 section 6.3).
		_, err := io.WriteString(serverConn,
			"HTTP/1.1 200 OK\r\nContent-Length: 12\r\n\r\n"+
				"HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nSECOND")
		serverDone <- err
	}()

	var dialMu sync.Mutex
	dialed := false
	c := &PipelineClient{
		Dial: func(string) (net.Conn, error) {
			dialMu.Lock()
			defer dialMu.Unlock()
			if dialed {
				return nil, errors.New("unexpected second dial")
			}
			dialed = true
			return clientConn, nil
		},
		MaxPendingRequests:  2,
		MaxIdleConnDuration: time.Second,
		Logger:              &testLogger{},
	}

	type result struct {
		err           error
		body          string
		index         int
		status        int
		contentLength int
	}
	results := make(chan result, 2)
	do := func(index int, method, uri string) {
		go func() {
			var req Request
			var resp Response
			req.SetRequestURI(uri)
			req.Header.SetMethod(method)
			err := c.DoTimeout(&req, &resp, testTimeout(time.Second))
			results <- result{
				index:         index,
				status:        resp.StatusCode(),
				body:          string(resp.Body()),
				contentLength: resp.Header.ContentLength(),
				err:           err,
			}
		}()
	}

	do(0, MethodHead, "http://example.test/first")
	select {
	case <-firstRequestRead:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("server did not receive the HEAD request")
	}
	do(1, MethodGet, "http://example.test/second")

	got := make([]result, 2)
	for range 2 {
		r := <-results
		got[r.index] = r
	}
	for i := range got {
		if got[i].err != nil {
			t.Fatalf("request %d failed: %v", i, got[i].err)
		}
		if got[i].status != StatusOK {
			t.Fatalf("request %d received status %d; want 200", i, got[i].status)
		}
	}
	if got[0].body != "" || got[0].contentLength != 12 {
		t.Fatalf("HEAD received body %q and Content-Length %d; want no body and 12", got[0].body, got[0].contentLength)
	}
	if got[1].body != "SECOND" {
		t.Fatalf("request 1 received body %q; want %q", got[1].body, "SECOND")
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("server failed: %v", err)
	}
}

func TestPipelineClientMaxResponseBodySize(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		limit    int
		response string
		tooLarge bool
	}{
		{"fixed-over-limit", 4, "Content-Length: 5\r\n\r\nHELLO", true},
		{"chunked-over-limit", 4, "Transfer-Encoding: chunked\r\n\r\n3\r\nHEL\r\n2\r\nLO\r\n0\r\n\r\n", true},
		{"identity-over-limit", 4, "Connection: close\r\n\r\nHELLO", true},
		{"at-limit", 5, "Content-Length: 5\r\n\r\nHELLO", false},
		{"unlimited", 0, "Content-Length: 5\r\n\r\nHELLO", false},
		{"negative-unlimited", -1, "Content-Length: 5\r\n\r\nHELLO", false},
	} {
		for _, stream := range []bool{false, true} {
			for _, method := range []string{"Do", "DoTimeout", "DoDeadline"} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", tc.name, stream, method), func(t *testing.T) {
					t.Parallel()
					clientConn, serverConn := net.Pipe()
					go func() {
						defer serverConn.Close()
						var req Request
						if req.Read(bufio.NewReader(serverConn)) == nil {
							_, _ = io.WriteString(serverConn, "HTTP/1.1 200 OK\r\n"+tc.response)
						}
					}()
					var dialed atomic.Bool
					client := PipelineClient{
						MaxIdleConnDuration: 10 * time.Millisecond,
						MaxResponseBodySize: tc.limit,
						ReadTimeout:         testTimeout(time.Second),
						WriteTimeout:        testTimeout(time.Second),
						Logger:              &testLogger{},
						Dial: func(string) (net.Conn, error) {
							if !dialed.CompareAndSwap(false, true) {
								return nil, errors.New("unexpected second dial")
							}
							return clientConn, nil
						},
					}
					t.Cleanup(func() {
						_ = clientConn.Close()
						_ = serverConn.Close()
						waitPipelineClientStopped(t, &client)
					})
					var req Request
					req.SetRequestURI("http://example.test/")
					var resp Response
					resp.StreamBody = stream
					defer func() {
						if err := resp.CloseBodyStream(); err != nil {
							t.Errorf("close response body stream: %v", err)
						}
					}()
					var err error
					switch method {
					case "Do":
						err = client.Do(&req, &resp)
					case "DoTimeout":
						err = client.DoTimeout(&req, &resp, testTimeout(5*time.Second))
					case "DoDeadline":
						err = client.DoDeadline(&req, &resp, time.Now().Add(testTimeout(5*time.Second)))
					}
					if tc.tooLarge {
						if !errors.Is(err, ErrBodyTooLarge) {
							t.Fatalf("got %v, want ErrBodyTooLarge", err)
						}
					} else if err != nil {
						t.Fatalf("request failed: %v", err)
					} else if got := string(resp.Body()); got != "HELLO" {
						t.Fatalf("body = %q, want HELLO", got)
					}
				})
			}
		}
	}
}

func TestPipelineClientBuffersStreamBody(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	serverDone := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		br := bufio.NewReader(serverConn)
		for _, body := range []string{"FIRST", "SECOND"} {
			var req Request
			if err := req.Read(br); err != nil {
				serverDone <- err
				return
			}
			if _, err := fmt.Fprintf(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
				serverDone <- err
				return
			}
		}
		serverDone <- nil
	}()

	var dialed atomic.Bool
	client := PipelineClient{
		Dial: func(string) (net.Conn, error) {
			if !dialed.CompareAndSwap(false, true) {
				return nil, errors.New("unexpected second dial")
			}
			return clientConn, nil
		},
		MaxIdleConnDuration: time.Second,
		Logger:              &testLogger{},
	}

	var req1 Request
	req1.SetRequestURI("http://example.test/first")
	var resp1 Response
	resp1.StreamBody = true
	if err := client.Do(&req1, &resp1); err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	if got := string(resp1.bodyBytes()); got != "FIRST" {
		t.Fatalf("first response was not buffered: got %q", got)
	}

	var req2 Request
	req2.SetRequestURI("http://example.test/second")
	var resp2 Response
	if err := client.Do(&req2, &resp2); err != nil {
		t.Fatalf("second request failed: %v", err)
	}
	if got := string(resp2.Body()); got != "SECOND" {
		t.Fatalf("unexpected second response body %q", got)
	}

	firstBody, err := io.ReadAll(resp1.BodyStream())
	if err != nil {
		t.Fatalf("read first buffered body stream: %v", err)
	}
	if got := string(firstBody); got != "FIRST" {
		t.Fatalf("unexpected first response body %q", got)
	}
	if err := resp1.CloseBodyStream(); err != nil {
		t.Fatalf("close first buffered body stream: %v", err)
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("server failed: %v", err)
	}
}

func TestPipelineClientTimeoutMultipartForm(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.FormValue("field"))
	}))
	defer server.Close()
	client := PipelineClient{Addr: server.Listener.Addr().String()}

	const body = "--x\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n--x--\r\n"
	raw := fmt.Sprintf("POST / HTTP/1.1\r\nHost: test\r\nContent-Type: multipart/form-data; boundary=x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	var req Request
	if err := req.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		t.Fatal(err)
	}
	defer req.RemoveMultipartFormFiles()

	var resp Response
	if err := client.DoTimeout(&req, &resp, time.Second); err != nil {
		t.Fatal(err)
	}
	if got := string(resp.Body()); got != "value" {
		t.Fatalf("forwarded multipart field = %q, want value", got)
	}
}

func TestPipelineClientDeadlineMethodsPreservePostArgs(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	defer server.Close()

	for _, method := range []string{"DoTimeout", "DoDeadline"} {
		t.Run(method, func(t *testing.T) {
			client := PipelineClient{Addr: server.Listener.Addr().String()}
			var req Request
			req.KeepBodyBuffer = true
			req.SetBodyString("color=blue")
			req.Reset()
			req.Header.SetMethod(MethodPost)
			req.SetRequestURI(server.URL)
			req.PostArgs().Set("color", "red")

			var resp Response
			var err error
			if method == "DoTimeout" {
				err = client.DoTimeout(&req, &resp, time.Second)
			} else {
				err = client.DoDeadline(&req, &resp, time.Now().Add(time.Second))
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := string(resp.Body()); got != "color=red" {
				t.Fatalf("server received %q, want color=red", got)
			}
		})
	}
}

func TestPipelineClientDeadlineMethodsPreserveStreamBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		do   func(*PipelineClient, *Request, *Response) error
		keep bool
	}{
		{
			name: "DoTimeout",
			do: func(c *PipelineClient, req *Request, resp *Response) error {
				return c.DoTimeout(req, resp, time.Second)
			},
		},
		{
			name: "DoDeadline",
			do: func(c *PipelineClient, req *Request, resp *Response) error {
				return c.DoDeadline(req, resp, time.Now().Add(time.Second))
			},
		},
		{
			name: "DoDeadline/keep buffer",
			keep: true,
			do: func(c *PipelineClient, req *Request, resp *Response) error {
				return c.DoDeadline(req, resp, time.Now().Add(time.Second))
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			t.Cleanup(func() {
				_ = clientConn.Close()
				_ = serverConn.Close()
			})

			serverDone := make(chan error, 1)
			go func() {
				defer serverConn.Close()
				var req Request
				if err := req.Read(bufio.NewReader(serverConn)); err != nil {
					serverDone <- err
					return
				}
				_, err := io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nBODY")
				serverDone <- err
			}()

			client := PipelineClient{
				Addr:                "example.com:80",
				Dial:                func(string) (net.Conn, error) { return clientConn, nil },
				MaxIdleConnDuration: time.Second,
				Logger:              &testLogger{},
			}
			var req Request
			req.SetRequestURI("http://example.com/")
			var resp Response
			if tc.keep {
				resp.KeepBodyBuffer = true
				resp.SetBodyString("previous response")
			}
			original := resp.body
			resp.StreamBody = true
			resp.StreamBodyIf = func(*ResponseHeader) bool {
				t.Error("PipelineClient called StreamBodyIf")
				return false
			}

			if err := tc.do(&client, &req, &resp); err != nil {
				t.Fatalf("request failed: %v", err)
			}
			if tc.keep && resp.body != original {
				t.Fatal("the worker replaced the caller's response buffer")
			}
			if !resp.StreamBody || !resp.IsBodyStream() {
				t.Fatalf("stream body setting was lost: enabled=%v, stream=%T", resp.StreamBody, resp.BodyStream())
			}
			if resp.StreamBodyIf == nil {
				t.Fatal("StreamBodyIf was lost")
			}
			body, err := io.ReadAll(resp.BodyStream())
			if err != nil {
				t.Fatalf("read buffered body stream: %v", err)
			}
			if string(body) != "BODY" {
				t.Fatalf("unexpected response body %q", body)
			}
			if err := resp.CloseBodyStream(); err != nil {
				t.Fatalf("close body stream: %v", err)
			}
			if err := <-serverDone; err != nil {
				t.Fatalf("server failed: %v", err)
			}
		})
	}
}

func TestPipelineClientUnexposedRequestBody(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	defer backend.Close()
	client := PipelineClient{Addr: backend.Listener.Addr().String()}
	forward := func(req *Request) {
		t.Helper()
		var resp Response
		if err := client.DoTimeout(req, &resp, time.Second); err != nil {
			t.Fatal(err)
		}
		if req.body != nil {
			t.Error("expected the client to take the unexposed request body")
		}
		if got := string(resp.Body()); got != "body" {
			t.Fatalf("forwarded body = %q, want body", got)
		}
	}

	var req Request
	req.Header.SetMethod(MethodPost)
	req.SetRequestURI(backend.URL)
	if req.Body() != nil {
		t.Fatal("expected a nil body")
	}
	req.SetBodyString("body")
	forward(&req)

	s := Server{Handler: func(ctx *RequestCtx) {
		forward(&ctx.Request)
	}}
	rw := &readWriter{}
	rw.r.WriteString("POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 4\r\n\r\nbody")
	if err := s.ServeConn(rw); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineClientServerRequestStream(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	defer backend.Close()
	client := PipelineClient{Addr: backend.Listener.Addr().String()}
	rw := &readWriter{}
	rw.r.WriteString("POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 0\r\n\r\n")
	rw.r.WriteString("POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 4\r\n\r\nbody")
	var resp Response
	s := Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			var req Request
			ctx.Request.Header.CopyTo(&req.Header)
			req.SetBodyStream(ctx.RequestBodyStream(), req.Header.ContentLength())
			if req.Header.ContentLength() == 0 {
				stream := ctx.RequestBodyStream()
				req.PostArgs().Set("unused", "value") // The stream takes precedence.
				if err := client.DoTimeout(&req, &resp, time.Second); err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode() != StatusOK || len(resp.Body()) != 0 {
					t.Fatalf("unexpected response: %s", &resp)
				}
				if err := client.DoDeadline(&ctx.Request, &resp, time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				if stream == nil || ctx.RequestBodyStream() != stream || req.BodyStream() != stream {
					t.Fatal("empty stream must stay with the caller")
				}
				return
			}
			if err := client.DoTimeout(&req, nil, time.Second); err != errPipelineServerStream {
				t.Fatalf("DoTimeout with forwarded stream: got %v, want %v", err, errPipelineServerStream)
			}
			// Changing the outgoing length doesn't make the incoming stream empty.
			req.Header.SetContentLength(0)
			if err := client.DoTimeout(&req, nil, time.Second); err != errPipelineServerStream {
				t.Fatalf("DoTimeout with changed length: got %v, want %v", err, errPipelineServerStream)
			}
			if err := client.DoDeadline(&ctx.Request, nil, time.Now().Add(time.Second)); err != errPipelineServerStream {
				t.Fatalf("DoDeadline with server request: got %v, want %v", err, errPipelineServerStream)
			}

			// Both rejections must leave the body available for a buffered retry.
			ctx.PostBody()
			if err := client.DoTimeout(&ctx.Request, &resp, time.Second); err != nil {
				t.Fatal(err)
			}
		},
	}
	if err := s.ServeConn(rw); err != nil {
		t.Fatal(err)
	}
	if got := string(resp.Body()); got != "body" {
		t.Fatalf("forwarded body = %q, want body", got)
	}
}

func TestPipelineClientContinueReadBodyStreamTimeoutReuse(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"DoTimeout", "DoDeadline"} {
		t.Run(method, func(t *testing.T) {
			// In a bubble the deadline cannot pass before the writer has the request.
			synctest.Test(t, func(t *testing.T) {
				origBody := bytes.Repeat([]byte("a"), 8192)
				newBody := bytes.Repeat([]byte("z"), 1024)

				clientConn, serverConn := net.Pipe()
				t.Cleanup(func() {
					_ = clientConn.Close()
					_ = serverConn.Close()
				})

				client := &PipelineClient{
					WriteBufferSize:     64, // blocks in header write before streaming body
					MaxIdleConnDuration: 10 * time.Millisecond,
					Dial: func(string) (net.Conn, error) {
						return clientConn, nil
					},
					Logger: &testLogger{},
				}
				t.Cleanup(func() {
					waitPipelineClientStopped(t, client)
				})

				req := AcquireRequest()
				defer ReleaseRequest(req)
				req.Header.SetMethod(MethodPost)
				req.SetRequestURI("http://example.com/test")
				req.KeepBodyBuffer = true
				req.Header.SetContentLength(len(origBody))

				br := bufio.NewReader(bytes.NewReader(origBody))
				if err := req.ContinueReadBodyStream(br, 1024); err != nil {
					t.Fatalf("unexpected ContinueReadBodyStream error: %v", err)
				}

				buf := req.body
				if buf == nil || len(buf.B) != 1024 {
					t.Fatalf("expected req.body to contain 1024 prefetched bytes")
				}
				initialCap := cap(buf.B)

				resp := AcquireResponse()
				defer ReleaseResponse(resp)

				// 1. Worker begins writing req, but net.Pipe blocks on small write buffer before prefetched bytes are read.
				// The deadline arrives and DoTimeout/DoDeadline returns ErrTimeout.
				var err error
				if method == "DoTimeout" {
					err = client.DoTimeout(req, resp, 20*time.Millisecond)
				} else {
					err = client.DoDeadline(req, resp, time.Now().Add(20*time.Millisecond))
				}
				if !errors.Is(err, ErrTimeout) {
					t.Fatalf("expected ErrTimeout, got %v", err)
				}

				// 2. Caller reuses req with req.SetBody after timeout; caller buffer ownership must be preserved.
				req.SetBody(newBody)
				if req.body != buf {
					t.Fatalf("expected req.body to remain identical on caller, got %p != %p", req.body, buf)
				}
				if cap(req.body.B) != initialCap {
					t.Fatalf("expected req.body capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
				}

				// 3. Server now reads the request written by the worker.
				serverBodyCh := make(chan []byte, 1)
				serverErrCh := make(chan error, 1)
				go func() {
					var serverReq Request
					if err := serverReq.Read(bufio.NewReader(serverConn)); err != nil {
						serverErrCh <- err
						return
					}
					serverBodyCh <- append([]byte(nil), serverReq.Body()...)
					_, _ = io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
				}()

				select {
				case err := <-serverErrCh:
					t.Fatalf("server read error: %v", err)
				case received := <-serverBodyCh:
					if len(received) != len(origBody) {
						t.Fatalf("expected server to receive %d bytes, got %d", len(origBody), len(received))
					}
					if !bytes.Equal(received, origBody) {
						t.Fatalf("server received corrupted body: first 1KB was mutated (got %q..., want %q...)",
							received[:16], origBody[:16])
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("timeout waiting for server to receive request")
				}
			})
		})
	}
}

func TestPipelineClientTLSMalformedAddrFailsBeforeDial(t *testing.T) {
	t.Parallel()

	c := &PipelineClient{
		Addr:  "::1",
		IsTLS: true,
		Dial: func(addr string) (net.Conn, error) {
			t.Fatalf("Dial must not be called for malformed TLS addr %q", addr)
			return nil, errors.New("unexpected dial")
		},
		Logger: &testLogger{},
	}

	var req Request
	var resp Response
	req.SetRequestURI("https://foobar/baz")

	errCh := make(chan error, 1)
	go func() {
		errCh <- c.Do(&req, &resp)
	}()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("expected error")
		}
		if !strings.Contains(err.Error(), "cannot determine tls server name") {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for PipelineClient.Do")
	}
}

func TestClientInvalidURI(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	var requests atomic.Int64
	s := &Server{
		Handler: func(_ *RequestCtx) {
			requests.Add(1)
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req, res := AcquireRequest(), AcquireResponse()
	defer func() {
		ReleaseRequest(req)
		ReleaseResponse(res)
	}()
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://example.com\r\n\r\nGET /\r\n\r\n")
	err := c.Do(req, res)
	if err == nil && res.StatusCode() != StatusBadRequest {
		t.Fatalf("expected invalid URI to be rejected, got status code %d", res.StatusCode())
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("0 requests expected, got %d", n)
	}
}

func TestClientRequestProtocolSetterSanitizesNewlines(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	var requests atomic.Int64
	s := &Server{
		Handler: func(_ *RequestCtx) {
			requests.Add(1)
		},
	}
	go s.Serve(ln) //nolint:errcheck

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	req, res := AcquireRequest(), AcquireResponse()
	defer func() {
		ReleaseRequest(req)
		ReleaseResponse(res)
	}()

	req.SetRequestURI("http://example.com/")
	req.Header.SetProtocol("HTTP/1.1\r\nX-Injected-Protocol: true")

	if err := c.Do(req, res); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := res.StatusCode(); got != StatusBadRequest {
		t.Fatalf("unexpected status code: %d. Expected %d", got, StatusBadRequest)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("expected malformed request to be rejected before reaching handler, got %d handled requests", n)
	}
}

func TestClientResponseStatusMessageSetterSanitizesNewlines(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Response.Header.SetStatusCode(StatusOK)
			ctx.Response.Header.SetStatusMessage([]byte("OK\r\nX-Injected-Status: true"))
		},
	}
	go s.Serve(ln) //nolint:errcheck

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	req, res := AcquireRequest(), AcquireResponse()
	defer func() {
		ReleaseRequest(req)
		ReleaseResponse(res)
	}()

	req.SetRequestURI("http://example.com/")

	if err := c.Do(req, res); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := string(res.Header.StatusMessage()); got != "OK  X-Injected-Status: true" {
		t.Fatalf("unexpected status message: %q. Expected %q", got, "OK  X-Injected-Status: true")
	}
	if got := string(res.Header.Peek("X-Injected-Status")); got != "" {
		t.Fatalf("unexpected injected response header value: %q", got)
	}
}

func TestClientGetWithBody(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			body := ctx.Request.Body()
			ctx.Write(body) //nolint:errcheck
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req, res := AcquireRequest(), AcquireResponse()
	defer func() {
		ReleaseRequest(req)
		ReleaseResponse(res)
	}()
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://example.com")
	req.SetBodyString("test")
	err := c.Do(req, res)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Body()) == 0 {
		t.Fatal("missing request body")
	}
}

func TestClientURLAuth(t *testing.T) {
	t.Parallel()

	cases := []struct{ userinfo, want string }{
		{"user:pass@", "Basic dXNlcjpwYXNz"},
		{"", ""},
		{"user:p%40ss@", "Basic dXNlcjpwQHNz"},
		{"us%20er:pass@", "Basic dXMgZXI6cGFzcw=="},
		{"foo:@", "Basic Zm9vOg=="},
		{":@", ""},
		{"@", ""},
	}

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			auth := ctx.Request.Header.Peek(HeaderAuthorization)
			switch string(ctx.Path()) {
			case "/start":
				ctx.Redirect("http://sub.example.com/trusted", StatusFound)
			case "/trusted":
				if len(auth) != 0 {
					t.Errorf("absolute redirect received authorization %q", auth)
				}
				ctx.Redirect("http://other.example/untrusted", StatusFound)
			case "/untrusted":
				if len(auth) != 0 {
					t.Errorf("untrusted redirect received authorization %q", auth)
				}
				ctx.Redirect("http://example.com/end", StatusFound)
			default:
				ctx.SetBody(auth)
			}
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	var req Request
	var resp Response
	for i, tc := range cases {
		req.SetRequestURI(fmt.Sprintf("http://%shost%d.example/foo/bar", tc.userinfo, i))
		if err := c.Do(&req, &resp); err != nil {
			t.Fatal(err)
		}
		if got := string(resp.Body()); got != tc.want {
			t.Fatalf("request %d: got authorization %q, want %q", i, got, tc.want)
		}
	}

	status, body, err := c.Get(nil, "http://user:pass@example.com/start")
	if err != nil || status != StatusOK || len(body) != 0 {
		t.Fatalf("return redirect: got status %d, authorization %q, error %v", status, body, err)
	}
}

// TestClientRedirectAuthMatchesNetHTTP runs the same redirects through
// net/http and fasthttp and checks that every request gets the same
// Authorization header from both.
func TestClientRedirectAuthMatchesNetHTTP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		uri           string
		authorization string
		// The n-th request is redirected to locations[n].
		locations []string
	}{
		{
			name:      "relative",
			uri:       "http://user:pass@example.com/start",
			locations: []string{"/landing"},
		},
		{
			name:      "same host",
			uri:       "http://user:pass@example.com/start",
			locations: []string{"http://example.com/landing"},
		},
		{
			name:      "subdomain",
			uri:       "http://user:pass@example.com/start",
			locations: []string{"http://sub.example.com/landing"},
		},
		{
			name:      "other host",
			uri:       "http://user:pass@example.com/start",
			locations: []string{"http://example.org/landing"},
		},
		{
			name:      "new userinfo",
			uri:       "http://user:pass@example.com/start",
			locations: []string{"http://other:secret@example.com/landing"},
		},
		{
			name: "chain",
			uri:  "http://user:pass@example.com/start",
			locations: []string{
				"/a", "b?c=d", "?e=f", "http://sub.example.com/g", "/h",
				"http://other:secret@example.org/i", "/j", "http://example.com/k",
			},
		},
		{
			name:          "authorization header",
			uri:           "http://example.com/start",
			authorization: "Bearer token",
			locations: []string{
				"/a", "http://example.com/b", "http://sub.example.com/c", "http://example.org/d", "http://example.com/e",
			},
		},
		{
			name:          "authorization header and userinfo",
			uri:           "http://user:pass@example.com/start",
			authorization: "Bearer token",
			locations: []string{
				"/a", "http://other:secret@example.com/b", "http://sub.example.com/c",
				"http://other:secret@example.org/d", "/e", "http://example.com/f",
			},
		},
	}

	// serve runs do against a server that answers with the redirects in
	// locations, and returns the host, request uri and Authorization header
	// of every request it got.
	serve := func(t *testing.T, locations []string, do func(dial func() (net.Conn, error)) error) []string {
		t.Helper()

		var (
			mu       sync.Mutex
			requests []string
		)
		ln := fasthttputil.NewInmemoryListener()
		defer ln.Close()
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				mu.Lock()
				defer mu.Unlock()
				if n := len(requests); n < len(locations) {
					ctx.Response.Header.Set(HeaderLocation, locations[n])
					ctx.SetStatusCode(StatusFound)
				}
				requests = append(requests, string(ctx.Host())+string(ctx.RequestURI())+" "+
					string(ctx.Request.Header.Peek(HeaderAuthorization)))
			},
		}
		go s.Serve(ln) //nolint:errcheck

		if err := do(ln.Dial); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != len(locations)+1 {
			t.Fatalf("got %d requests, expected %d: %q", len(requests), len(locations)+1, requests)
		}
		return requests
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			expected := serve(t, tc.locations, func(dial func() (net.Conn, error)) error {
				c := &http.Client{
					Transport: &http.Transport{
						DialContext: func(context.Context, string, string) (net.Conn, error) {
							return dial()
						},
					},
				}
				defer c.CloseIdleConnections()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.uri, http.NoBody)
				if err != nil {
					return err
				}
				if tc.authorization != "" {
					req.Header.Set(HeaderAuthorization, tc.authorization)
				}
				resp, err := c.Do(req)
				if err != nil {
					return err
				}
				return resp.Body.Close()
			})

			doRedirects := func(setUserinfo bool) func(dial func() (net.Conn, error)) error {
				return func(dial func() (net.Conn, error)) error {
					c := &Client{
						Dial: func(string) (net.Conn, error) {
							return dial()
						},
					}
					req := AcquireRequest()
					defer ReleaseRequest(req)
					if setUserinfo {
						// The same request, with the userinfo set on the URI.
						u, err := url.Parse(tc.uri)
						if err != nil {
							return err
						}
						username := u.User.Username()
						password, _ := u.User.Password()
						u.User = nil
						req.SetRequestURI(u.String())
						req.URI().SetUsername(username)
						req.URI().SetPassword(password)
					} else {
						req.SetRequestURI(tc.uri)
					}
					if tc.authorization != "" {
						req.Header.Set(HeaderAuthorization, tc.authorization)
					}
					return c.DoRedirects(req, nil, 16)
				}
			}
			clients := map[string]func(dial func() (net.Conn, error)) error{
				"DoRedirects": doRedirects(false),
			}
			if strings.Contains(tc.uri, "@") {
				clients["DoRedirects with URI.SetUsername"] = doRedirects(true)
			}
			if tc.authorization == "" {
				clients["Get"] = func(dial func() (net.Conn, error)) error {
					c := &Client{
						Dial: func(string) (net.Conn, error) {
							return dial()
						},
					}
					_, _, err := c.Get(nil, tc.uri)
					return err
				}
			}
			for name, do := range clients {
				if requests := serve(t, tc.locations, do); !slices.Equal(requests, expected) {
					t.Errorf("%s sent %q\nnet/http sent %q", name, requests, expected)
				}
			}
		})
	}
}

func TestClientNilResp(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://example.com")
	if err := c.Do(req, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.DoTimeout(req, nil, testTimeout(time.Second)); err != nil {
		t.Fatal(err)
	}
	ln.Close()
}

func TestClientNilRespWithStreamingEnabledReusesConnection(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello world")
	}))
	t.Cleanup(server.Close)

	var dialCount atomic.Int32
	client := HostClient{
		Addr: strings.TrimPrefix(server.URL, "http://"),
		Dial: func(addr string) (net.Conn, error) {
			dialCount.Add(1)
			return net.Dial("tcp", addr)
		},
		StreamResponseBody: true,
	}
	t.Cleanup(client.CloseIdleConnections)

	for range 2 {
		var req Request
		req.SetRequestURI(server.URL)
		if err := client.Do(&req, nil); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
	}

	if got := dialCount.Load(); got != 1 {
		t.Fatalf("ignored response body prevented connection reuse: got %d dials", got)
	}
}

func TestClientNilRespWithStreamingEnabledDoesNotDrainDiscardedBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		responseHeader      string
		maxResponseBodySize int
	}{
		{
			name:           "unknown length",
			responseHeader: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n",
		},
		{
			name:                "over configured limit",
			responseHeader:      "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n",
			maxResponseBodySize: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			t.Cleanup(func() {
				_ = clientConn.Close()
				_ = serverConn.Close()
			})

			serverDone := make(chan error, 1)
			go func() {
				defer serverConn.Close()
				var req Request
				if err := req.Read(bufio.NewReader(serverConn)); err != nil {
					serverDone <- err
					return
				}
				if _, err := io.WriteString(serverConn, tc.responseHeader); err != nil {
					serverDone <- err
					return
				}

				var b [1]byte
				if _, err := serverConn.Read(b[:]); err == nil {
					serverDone <- errors.New("client kept the discarded response stream open")
					return
				}
				serverDone <- nil
			}()

			client := HostClient{
				Addr:                "example.com:80",
				Dial:                func(string) (net.Conn, error) { return clientConn, nil },
				StreamResponseBody:  true,
				MaxResponseBodySize: tc.maxResponseBodySize,
			}
			t.Cleanup(client.CloseIdleConnections)

			var req Request
			req.SetRequestURI("http://example.com/")
			doDone := make(chan error, 1)
			go func() {
				doDone <- client.Do(&req, nil)
			}()

			select {
			case err := <-doDone:
				if err != nil {
					t.Fatalf("unexpected request error: %v", err)
				}
			case <-time.After(time.Second):
				_ = clientConn.Close()
				t.Fatal("client tried to drain a discarded response")
			}

			if err := <-serverDone; err != nil {
				t.Fatalf("server failed: %v", err)
			}
		})
	}
}

func TestClientNegativeTimeout(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://example.com")
	if err := c.DoTimeout(req, nil, -time.Second); err != ErrTimeout {
		t.Fatalf("expected ErrTimeout error got: %+v", err)
	}
	if err := c.DoDeadline(req, nil, time.Now().Add(-time.Second)); err != ErrTimeout {
		t.Fatalf("expected ErrTimeout error got: %+v", err)
	}
	ln.Close()
}

func TestPipelineClientNilResp(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &PipelineClient{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://example.com")
	if err := c.Do(req, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.DoTimeout(req, nil, testTimeout(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := c.DoDeadline(req, nil, time.Now().Add(testTimeout(time.Second))); err != nil {
		t.Fatal(err)
	}
}

func TestClientParseConn(t *testing.T) {
	t.Parallel()

	network := "tcp"
	ln, _ := net.Listen(network, "127.0.0.1:0")
	s := &Server{
		Handler: func(ctx *RequestCtx) {
		},
	}
	go s.Serve(ln) //nolint:errcheck
	host := ln.Addr().String()
	c := &Client{}
	req, res := AcquireRequest(), AcquireResponse()
	defer func() {
		ReleaseRequest(req)
		ReleaseResponse(res)
	}()
	req.SetRequestURI("http://" + host + "")
	if err := c.Do(req, res); err != nil {
		t.Fatal(err)
	}

	if res.RemoteAddr().Network() != network {
		t.Fatalf("req RemoteAddr parse network fail: %q, hope: %q", res.RemoteAddr().Network(), network)
	}
	if host != res.RemoteAddr().String() {
		t.Fatalf("req RemoteAddr parse addr fail: %q, hope: %q", res.RemoteAddr().String(), host)
	}

	if !regexp.MustCompile(`^127\.0\.0\.1:\d{4,5}$`).MatchString(res.LocalAddr().String()) {
		t.Fatalf("res LocalAddr addr match fail: %q, hope match: %q", res.LocalAddr().String(), "^127.0.0.1:[0-9]{4,5}$")
	}
}

func TestClientPostArgs(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			body := ctx.Request.Body()
			if len(body) == 0 {
				return
			}
			ctx.Write(body) //nolint:errcheck
		},
	}
	go s.Serve(ln) //nolint:errcheck
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req, res := AcquireRequest(), AcquireResponse()
	defer func() {
		ReleaseRequest(req)
		ReleaseResponse(res)
	}()
	args := req.PostArgs()
	args.Add("addhttp2", "support")
	args.Add("fast", "http")
	req.Header.SetMethod(MethodPost)
	req.SetRequestURI("http://make.fasthttp.great?again")
	err := c.Do(req, res)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Body()) == 0 {
		t.Fatal("cannot set args as body")
	}
}

func TestClientRedirectSameSchema(t *testing.T) {
	t.Parallel()

	listenHTTPS1 := testClientRedirectListener(t, true)
	defer listenHTTPS1.Close()

	listenHTTPS2 := testClientRedirectListener(t, true)
	defer listenHTTPS2.Close()

	sHTTPS1 := testClientRedirectChangingSchemaServer(t, listenHTTPS1, listenHTTPS1, true)
	defer sHTTPS1.Stop()

	sHTTPS2 := testClientRedirectChangingSchemaServer(t, listenHTTPS2, listenHTTPS2, false)
	defer sHTTPS2.Stop()

	destURL := fmt.Sprintf("https://%s/baz", listenHTTPS1.Addr().String())

	urlParsed, err := url.Parse(destURL)
	if err != nil {
		t.Fatal(err)
		return
	}

	reqClient := &HostClient{
		IsTLS: true,
		Addr:  urlParsed.Host,
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	statusCode, _, err := reqClient.GetTimeout(nil, destURL, 4000*time.Millisecond)
	if err != nil {
		t.Fatalf("HostClient error: %v", err)
		return
	}

	if statusCode != 200 {
		t.Fatalf("HostClient error code response %d", statusCode)
		return
	}
}

func TestClientRedirectClientChangingSchemaHttp2Https(t *testing.T) {
	t.Parallel()

	listenHTTPS := testClientRedirectListener(t, true)
	defer listenHTTPS.Close()

	listenHTTP := testClientRedirectListener(t, false)
	defer listenHTTP.Close()

	sHTTPS := testClientRedirectChangingSchemaServer(t, listenHTTPS, listenHTTP, true)
	defer sHTTPS.Stop()

	sHTTP := testClientRedirectChangingSchemaServer(t, listenHTTPS, listenHTTP, false)
	defer sHTTP.Stop()

	destURL := fmt.Sprintf("http://%s/baz", listenHTTP.Addr().String())

	reqClient := &Client{
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	statusCode, _, err := reqClient.GetTimeout(nil, destURL, 4000*time.Millisecond)
	if err != nil {
		t.Fatalf("HostClient error: %v", err)
		return
	}

	if statusCode != 200 {
		t.Fatalf("HostClient error code response %d", statusCode)
		return
	}
}

func TestClientRedirectHostClientChangingSchemaHttp2Https(t *testing.T) {
	t.Parallel()

	listenHTTPS := testClientRedirectListener(t, true)
	defer listenHTTPS.Close()

	listenHTTP := testClientRedirectListener(t, false)
	defer listenHTTP.Close()

	sHTTPS := testClientRedirectChangingSchemaServer(t, listenHTTPS, listenHTTP, true)
	defer sHTTPS.Stop()

	sHTTP := testClientRedirectChangingSchemaServer(t, listenHTTPS, listenHTTP, false)
	defer sHTTP.Stop()

	destURL := fmt.Sprintf("http://%s/baz", listenHTTP.Addr().String())

	urlParsed, err := url.Parse(destURL)
	if err != nil {
		t.Fatal(err)
		return
	}

	reqClient := &HostClient{
		Addr: urlParsed.Host,
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	_, _, err = reqClient.GetTimeout(nil, destURL, 4000*time.Millisecond)
	if err != ErrHostClientRedirectToDifferentScheme {
		t.Fatal("expected HostClient error")
	}
}

func testClientRedirectListener(t *testing.T, isTLS bool) net.Listener {
	var ln net.Listener
	var err error
	var tlsConfig *tls.Config

	if isTLS {
		certData, keyData, kerr := GenerateTestCertificate("localhost")
		if kerr != nil {
			t.Fatal(kerr)
		}

		cert, kerr := tls.X509KeyPair(certData, keyData)
		if kerr != nil {
			t.Fatal(kerr)
		}

		tlsConfig = &tls.Config{
			Certificates: []tls.Certificate{cert},
		}
		ln, err = tls.Listen("tcp", "localhost:0", tlsConfig)
	} else {
		ln, err = net.Listen("tcp", "localhost:0")
	}

	if err != nil {
		t.Fatalf("cannot listen isTLS %v: %v", isTLS, err)
	}

	return ln
}

func testClientRedirectChangingSchemaServer(t *testing.T, https, http net.Listener, isTLS bool) *testEchoServer {
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if ctx.IsTLS() {
				ctx.SetStatusCode(200)
			} else {
				ctx.Redirect(fmt.Sprintf("https://%s/baz", https.Addr().String()), 301)
			}
		},
	}

	var ln net.Listener
	if isTLS {
		ln = https
	} else {
		ln = http
	}

	ch := make(chan struct{})
	go func() {
		err := s.Serve(ln)
		if err != nil {
			t.Errorf("unexpected error returned from Serve(): %v", err)
		}
		close(ch)
	}()
	return &testEchoServer{
		s:  s,
		ln: ln,
		ch: ch,
		t:  t,
	}
}

func TestClientHeaderCase(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	go func() {
		c, err := ln.Accept()
		if err != nil {
			t.Error(err)
		}
		c.Write([]byte("HTTP/1.1 200 OK\r\n" + //nolint:errcheck
			"content-type: text/plain\r\n" +
			"transfer-encoding: chunked\r\n\r\n" +
			"24\r\nThis is the data in the first chunk \r\n" +
			"1B\r\nand this is the second one \r\n" +
			"0\r\n\r\n",
		))
	}()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		// A missed deadline must fail the test, not retry: the listener above
		// accepts once, so a second dial would block forever.
		ReadTimeout:               testTimeout(200 * time.Millisecond),
		MaxIdemponentCallAttempts: 1,

		// Even without name normalizing we should parse headers correctly.
		DisableHeaderNamesNormalizing: true,
	}

	code, body, err := c.Get(nil, "http://example.com")
	if err != nil {
		t.Fatal(err)
	}
	if code != 200 {
		t.Errorf("expected status code 200 got %d", code)
	}
	if string(body) != "This is the data in the first chunk and this is the second one " {
		t.Errorf("wrong body: %q", body)
	}
}

func TestClientReadTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	timeout := false
	s := &Server{
		Handler: func(_ *RequestCtx) {
			if timeout {
				time.Sleep(time.Second)
			} else {
				timeout = true
			}
		},
		Logger: &testLogger{}, // Don't print closed pipe errors.
	}
	go s.Serve(ln) //nolint:errcheck

	c := &HostClient{
		ReadTimeout:               time.Millisecond * 400,
		MaxIdemponentCallAttempts: 1,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	req := AcquireRequest()
	res := AcquireResponse()

	req.SetRequestURI("http://localhost")

	// Setting Connection: Close will make the connection be
	// returned to the pool.
	req.SetConnectionClose()

	if err := c.Do(req, res); err != nil {
		t.Fatal(err)
	}

	ReleaseRequest(req)
	ReleaseResponse(res)

	done := make(chan struct{})
	go func() {
		req := AcquireRequest()
		res := AcquireResponse()

		req.SetRequestURI("http://localhost")
		req.SetConnectionClose()

		if err := c.Do(req, res); err != ErrTimeout {
			t.Errorf("expected ErrTimeout got %#v", err)
		}

		ReleaseRequest(req)
		ReleaseResponse(res)
		close(done)
	}()

	select {
	case <-done:
		// This shouldn't take longer than the timeout times the number of requests it is going to try to do.
		// Give it an extra second just to be sure.
	case <-time.After(c.ReadTimeout*time.Duration(c.MaxIdemponentCallAttempts) + time.Second):
		t.Fatal("Client.ReadTimeout didn't work")
	}
}

func TestHostClientRequestAndClientTimeoutPrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		clientTimeout   time.Duration
		requestTimeout  time.Duration
		expectedTimeout time.Duration
	}{
		{
			name:            "client timeout is shorter",
			clientTimeout:   time.Second,
			requestTimeout:  4 * time.Second,
			expectedTimeout: time.Second,
		},
		{
			name:            "request timeout is shorter",
			clientTimeout:   4 * time.Second,
			requestTimeout:  time.Second,
			expectedTimeout: time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &deadlineRecordingConn{
				response: []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"),
			}
			c := &HostClient{
				Addr:                      "example.com:80",
				ReadTimeout:               tt.clientTimeout,
				WriteTimeout:              tt.clientTimeout,
				MaxIdemponentCallAttempts: 1,
				Dial: func(string) (net.Conn, error) {
					return conn, nil
				},
			}

			var req Request
			var resp Response
			req.SetRequestURI("http://example.com/")
			if err := c.DoTimeout(&req, &resp, tt.requestTimeout); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			assertDeadlineWithin(t, "write", conn.writeDeadline, tt.expectedTimeout)
			assertDeadlineWithin(t, "read", conn.readDeadline, tt.expectedTimeout)
		})
	}
}

func assertDeadlineWithin(t *testing.T, name string, deadline time.Time, timeout time.Duration) {
	t.Helper()

	margin := timeout / 4
	minDeadline := time.Now().Add(timeout - margin)
	maxDeadline := time.Now().Add(timeout + margin)
	if deadline.Before(minDeadline) || deadline.After(maxDeadline) {
		t.Fatalf("%s deadline %s; want it within %s of now", name, deadline, timeout)
	}
}

type deadlineRecordingConn struct {
	net.Conn

	response      []byte
	readDeadline  time.Time
	writeDeadline time.Time
}

func (c *deadlineRecordingConn) Read(p []byte) (int, error) {
	if len(c.response) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.response)
	c.response = c.response[n:]
	return n, nil
}

func (c *deadlineRecordingConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func (c *deadlineRecordingConn) Close() error {
	return nil
}

func (c *deadlineRecordingConn) LocalAddr() net.Addr {
	return nil
}

func (c *deadlineRecordingConn) RemoteAddr() net.Addr {
	return nil
}

func (c *deadlineRecordingConn) SetReadDeadline(deadline time.Time) error {
	c.readDeadline = deadline
	return nil
}

func (c *deadlineRecordingConn) SetWriteDeadline(deadline time.Time) error {
	c.writeDeadline = deadline
	return nil
}

func TestClientDefaultUserAgent(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	userAgentSeen := ""
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			userAgentSeen = string(ctx.UserAgent())
		},
	}
	go s.Serve(ln) //nolint:errcheck

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	res := AcquireResponse()

	req.SetRequestURI("http://example.com")

	err := c.Do(req, res)
	if err != nil {
		t.Fatal(err)
	}
	if userAgentSeen != defaultUserAgent {
		t.Fatalf("User-Agent defers %q != %q", userAgentSeen, defaultUserAgent)
	}
}

func TestClientSetUserAgent(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	userAgentSeen := ""
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			userAgentSeen = string(ctx.UserAgent())
		},
	}
	go s.Serve(ln) //nolint:errcheck

	userAgent := "I'm not fasthttp"
	c := &Client{
		Name: userAgent,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	res := AcquireResponse()

	req.SetRequestURI("http://example.com")

	err := c.Do(req, res)
	if err != nil {
		t.Fatal(err)
	}
	if userAgentSeen != userAgent {
		t.Fatalf("User-Agent defers %q != %q", userAgentSeen, userAgent)
	}
}

func TestClientNoUserAgent(t *testing.T) {
	ln := fasthttputil.NewInmemoryListener()

	userAgentSeen := ""
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			userAgentSeen = string(ctx.UserAgent())
		},
	}
	go s.Serve(ln) //nolint:errcheck

	c := &Client{
		NoDefaultUserAgentHeader: true,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	req := AcquireRequest()
	res := AcquireResponse()

	req.SetRequestURI("http://example.com")

	err := c.Do(req, res)
	if err != nil {
		t.Fatal(err)
	}
	if userAgentSeen != "" {
		t.Fatalf("User-Agent wrong %q != %q", userAgentSeen, "")
	}
}

func TestClientDoWithCustomHeaders(t *testing.T) {
	t.Parallel()

	// make sure that the client sends all the request headers and body.
	ln := fasthttputil.NewInmemoryListener()
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	uri := "/foo/bar/baz?a=b&cd=12"
	headers := map[string]string{
		"Foo":          "bar",
		"Host":         "example.com",
		"Content-Type": "asdfsdf",
		"a-b-c-d-f":    "",
	}
	body := "request body"

	ch := make(chan error)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			ch <- fmt.Errorf("cannot accept client connection: %w", err)
			return
		}
		br := bufio.NewReader(conn)

		var req Request
		if err = req.Read(br); err != nil {
			ch <- fmt.Errorf("cannot read client request: %w", err)
			return
		}
		if string(req.Header.Method()) != MethodPost {
			ch <- fmt.Errorf("unexpected request method: %q. Expecting %q", req.Header.Method(), MethodPost)
			return
		}
		reqURI := req.RequestURI()
		if string(reqURI) != uri {
			ch <- fmt.Errorf("unexpected request uri: %q. Expecting %q", reqURI, uri)
			return
		}
		for k, v := range headers {
			hv := req.Header.Peek(k)
			if string(hv) != v {
				ch <- fmt.Errorf("unexpected value for header %q: %q. Expecting %q", k, hv, v)
				return
			}
		}
		cl := req.Header.ContentLength()
		if cl != len(body) {
			ch <- fmt.Errorf("unexpected content-length %d. Expecting %d", cl, len(body))
			return
		}
		reqBody := req.Body()
		if string(reqBody) != body {
			ch <- fmt.Errorf("unexpected request body: %q. Expecting %q", reqBody, body)
			return
		}

		var resp Response
		bw := bufio.NewWriter(conn)
		if err = resp.Write(bw); err != nil {
			ch <- fmt.Errorf("cannot send response: %w", err)
			return
		}
		if err = bw.Flush(); err != nil {
			ch <- fmt.Errorf("cannot flush response: %w", err)
			return
		}

		ch <- nil
	}()

	var req Request
	req.Header.SetMethod(MethodPost)
	req.SetRequestURI(uri)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.SetBodyString(body)

	var resp Response

	err := c.DoTimeout(&req, &resp, testTimeout(time.Second))
	if err != nil {
		t.Fatalf("error when doing request: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(testTimeout(5 * time.Second)):
		t.Fatalf("timeout")
	}
}

func TestPipelineClientDoSerial(t *testing.T) {
	t.Parallel()

	testPipelineClientDoConcurrent(t, 1, 0, 0)
}

func TestPipelineClientDoConcurrent(t *testing.T) {
	t.Parallel()

	testPipelineClientDoConcurrent(t, 10, 0, 1)
}

func TestPipelineClientDoBatchDelayConcurrent(t *testing.T) {
	t.Parallel()

	testPipelineClientDoConcurrent(t, 10, 5*time.Millisecond, 1)
}

func TestPipelineClientDoBatchDelayConcurrentMultiConn(t *testing.T) {
	t.Parallel()

	testPipelineClientDoConcurrent(t, 10, 5*time.Millisecond, 3)
}

func testPipelineClientDoConcurrent(t *testing.T, concurrency int, maxBatchDelay time.Duration, maxConns int) {
	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("OK") //nolint:errcheck
		},
	}

	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &PipelineClient{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxConns:           maxConns,
		MaxPendingRequests: concurrency,
		MaxBatchDelay:      maxBatchDelay,
		Logger:             &testLogger{},
	}

	clientStopCh := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			testPipelineClientDo(t, c)
			clientStopCh <- struct{}{}
		}()
	}

	for range concurrency {
		select {
		case <-clientStopCh:
		case <-time.After(testTimeout(3 * time.Second)):
			t.Fatalf("timeout")
		}
	}

	if c.PendingRequests() != 0 {
		t.Fatalf("unexpected number of pending requests: %d. Expecting zero", c.PendingRequests())
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

func testPipelineClientDo(t *testing.T, c *PipelineClient) {
	var err error
	req := AcquireRequest()
	req.SetRequestURI("http://foobar/baz")
	resp := AcquireResponse()
	for i := range 10 {
		if i&1 == 0 {
			err = c.DoTimeout(req, resp, testTimeout(time.Second))
		} else {
			err = c.Do(req, resp)
		}
		if err != nil {
			if err == ErrPipelineOverflow {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			t.Errorf("unexpected error on iteration %d: %v", i, err)
		}
		if resp.StatusCode() != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
		}
		body := string(resp.Body())
		if body != "OK" {
			t.Errorf("unexpected body: %q. Expecting %q", body, "OK")
		}

		// sleep for a while, so the connection to the host may expire.
		if i%5 == 0 {
			time.Sleep(30 * time.Millisecond)
		}
	}
	ReleaseRequest(req)
	ReleaseResponse(resp)
}

func TestPipelineClientDoDisableHeaderNamesNormalizing(t *testing.T) {
	t.Parallel()

	testPipelineClientDisableHeaderNamesNormalizing(t, 0)
}

func TestPipelineClientDoTimeoutDisableHeaderNamesNormalizing(t *testing.T) {
	t.Parallel()

	testPipelineClientDisableHeaderNamesNormalizing(t, time.Second)
}

func testPipelineClientDisableHeaderNamesNormalizing(t *testing.T, timeout time.Duration) {
	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Response.Header.Set("foo-BAR", "baz")
		},
		DisableHeaderNamesNormalizing: true,
	}

	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &PipelineClient{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		DisableHeaderNamesNormalizing: true,
	}

	var req Request
	req.SetRequestURI("http://aaaai.com/bsdf?sddfsd")
	var resp Response
	for range 5 {
		if timeout > 0 {
			if err := c.DoTimeout(&req, &resp, timeout); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		} else {
			if err := c.Do(&req, &resp); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		hv := resp.Header.Peek("foo-BAR")
		if string(hv) != "baz" {
			t.Fatalf("unexpected header value: %q. Expecting %q", hv, "baz")
		}
		hv = resp.Header.Peek("Foo-Bar")
		if len(hv) > 0 {
			t.Fatalf("unexpected non-empty header value %q", hv)
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

func TestClientDoTimeoutDisableHeaderNamesNormalizing(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Response.Header.Set("foo-BAR", "baz")
		},
		DisableHeaderNamesNormalizing: true,
	}

	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		DisableHeaderNamesNormalizing: true,
	}

	var req Request
	req.SetRequestURI("http://aaaai.com/bsdf?sddfsd")
	var resp Response
	for range 5 {
		if err := c.DoTimeout(&req, &resp, testTimeout(time.Second)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		hv := resp.Header.Peek("foo-BAR")
		if string(hv) != "baz" {
			t.Fatalf("unexpected header value: %q. Expecting %q", hv, "baz")
		}
		hv = resp.Header.Peek("Foo-Bar")
		if len(hv) > 0 {
			t.Fatalf("unexpected non-empty header value %q", hv)
		}
		if !resp.Header.NormalizingDisabled() {
			t.Fatal("the response header must report that normalizing is disabled")
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

func TestClientDoTimeoutDisablePathNormalizing(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			uri := ctx.URI()
			uri.DisablePathNormalizing = true
			ctx.Response.Header.Set("received-uri", string(uri.FullURI()))
		},
	}

	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		DisablePathNormalizing: true,
	}

	urlWithEncodedPath := "http://example.com/encoded/Y%2BY%2FY%3D/stuff"

	var req Request
	req.SetRequestURI(urlWithEncodedPath)
	var resp Response
	for range 5 {
		if err := c.DoTimeout(&req, &resp, testTimeout(time.Second)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		hv := resp.Header.Peek("received-uri")
		if string(hv) != urlWithEncodedPath {
			t.Fatalf("request uri was normalized: %q. Expecting %q", hv, urlWithEncodedPath)
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

func TestHostClientPendingRequests(t *testing.T) {
	t.Parallel()

	const concurrency = 10
	doneCh := make(chan struct{})
	readyCh := make(chan struct{}, concurrency)
	s := &Server{
		Handler: func(_ *RequestCtx) {
			readyCh <- struct{}{}
			<-doneCh
		},
	}
	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "foobar",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	pendingRequests := c.PendingRequests()
	if pendingRequests != 0 {
		t.Fatalf("non-zero pendingRequests: %d", pendingRequests)
	}

	resultCh := make(chan error, concurrency)
	for range concurrency {
		go func() {
			req := AcquireRequest()
			req.SetRequestURI("http://foobar/baz")
			resp := AcquireResponse()

			if err := c.DoTimeout(req, resp, testTimeout(10*time.Second)); err != nil {
				resultCh <- fmt.Errorf("unexpected error: %w", err)
				return
			}

			if resp.StatusCode() != StatusOK {
				resultCh <- fmt.Errorf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
				return
			}
			resultCh <- nil
		}()
	}

	// wait while all the requests reach server
	for range concurrency {
		select {
		case <-readyCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}

	pendingRequests = c.PendingRequests()
	if pendingRequests != concurrency {
		t.Fatalf("unexpected pendingRequests: %d. Expecting %d", pendingRequests, concurrency)
	}

	// unblock request handlers on the server and wait until all the requests are finished.
	close(doneCh)
	for range concurrency {
		select {
		case err := <-resultCh:
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}

	pendingRequests = c.PendingRequests()
	if pendingRequests != 0 {
		t.Fatalf("non-zero pendingRequests: %d", pendingRequests)
	}

	// stop the server
	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

func TestHostClientMaxConnsWithDeadline(t *testing.T) {
	t.Parallel()

	var (
		emptyBodyCount uint8
		ln             = fasthttputil.NewInmemoryListener()
		timeout        = 200 * time.Millisecond
		wg             sync.WaitGroup
	)

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if len(ctx.PostBody()) == 0 {
				emptyBodyCount++
			}

			ctx.WriteString("foo") //nolint:errcheck
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "foobar",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxConns: 1,
	}

	for range 5 {
		wg.Go(func() {
			req := AcquireRequest()
			req.SetRequestURI("http://foobar/baz")
			req.Header.SetMethod(MethodPost)
			req.SetBodyString("bar")
			resp := AcquireResponse()

			for {
				if err := c.DoDeadline(req, resp, time.Now().Add(testTimeout(timeout))); err != nil {
					if err == ErrNoFreeConns {
						time.Sleep(time.Millisecond)
						continue
					}
					t.Errorf("unexpected error: %v", err)
					return
				}
				break
			}

			if resp.StatusCode() != StatusOK {
				t.Errorf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
			}

			body := resp.Body()
			if string(body) != "foo" {
				t.Errorf("unexpected body %q. Expecting %q", body, "abcd")
			}
		})
	}
	wg.Wait()

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}

	if emptyBodyCount > 0 {
		t.Fatalf("at least one request body was empty")
	}
}

func TestHostClientMaxConnDuration(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	var connectionCloseCount atomic.Uint32
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("abcd") //nolint:errcheck
			if ctx.Request.ConnectionClose() {
				connectionCloseCount.Add(1)
			}
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "foobar",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxConnDuration: 10 * time.Millisecond,
	}

	for range 5 {
		statusCode, body, err := c.Get(nil, "http://aaaa.com/bbb/cc")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if statusCode != StatusOK {
			t.Fatalf("unexpected status code %d. Expecting %d", statusCode, StatusOK)
		}
		if string(body) != "abcd" {
			t.Fatalf("unexpected body %q. Expecting %q", body, "abcd")
		}
		time.Sleep(c.MaxConnDuration)
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}

	if connectionCloseCount.Load() == 0 {
		t.Fatalf("expecting at least one 'Connection: close' request header")
	}
}

func TestHostClientMaxConnDurationStream(t *testing.T) {
	t.Parallel()

	var conn readWriter
	conn.r.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	c := &HostClient{
		Addr:               "example.org",
		Dial:               func(string) (net.Conn, error) { return &conn, nil },
		MaxConnDuration:    time.Second,
		StreamResponseBody: true,
	}
	defer c.CloseIdleConnections()
	cc, err := c.AcquireConn(0, false)
	if err != nil {
		t.Fatal(err)
	}
	cc.createdTime = time.Now().Add(-2 * c.MaxConnDuration)
	c.ReleaseConn(cc)

	var req Request
	var resp Response
	defer resp.Reset()
	req.SetRequestURI("http://example.org/")
	if err := c.Do(&req, &resp); err != nil {
		t.Fatal(err)
	}
	// The caller should get the original request back once the header is on the wire.
	if req.ConnectionClose() || !strings.Contains(conn.w.String(), "\r\nConnection: close\r\n") {
		t.Fatalf("request close=%v, sent %q", req.ConnectionClose(), conn.w.Bytes())
	}
	if !resp.IsBodyStream() || c.ConnsCount() != 1 || c.IdleConnsCount() != 0 {
		t.Fatal("the stream should still own the connection")
	}
	if got := string(resp.Body()); got != "ok" || c.ConnsCount() != 0 {
		t.Fatalf("got body %q and %d connections after reading the stream", got, c.ConnsCount())
	}
}

func TestHostClientMultipleAddrs(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Write(ctx.Host()) //nolint:errcheck
			ctx.SetConnectionClose()
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	dialsCount := make(map[string]int)
	c := &HostClient{
		Addr: "foo,bar,baz",
		Dial: func(addr string) (net.Conn, error) {
			dialsCount[addr]++
			return ln.Dial()
		},
	}

	for range 9 {
		statusCode, body, err := c.Get(nil, "http://foobar/baz/aaa?bbb=ddd")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if statusCode != StatusOK {
			t.Fatalf("unexpected status code %d. Expecting %d", statusCode, StatusOK)
		}
		if string(body) != "foobar" {
			t.Fatalf("unexpected body %q. Expecting %q", body, "foobar")
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}

	if len(dialsCount) != 3 {
		t.Fatalf("unexpected dialsCount size %d. Expecting 3", len(dialsCount))
	}
	for _, k := range []string{"foo", "bar", "baz"} {
		if dialsCount[k] != 3 {
			t.Fatalf("unexpected dialsCount for %q. Expecting 3", k)
		}
	}
}

// TestHostClientFirstDialTriesAllAddrs checks that a HostClient that has not
// dialed before moves on to its next address when one is down.
func TestHostClientFirstDialTriesAllAddrs(t *testing.T) {
	t.Parallel()

	errDown := errors.New("connection refused")
	for _, tt := range []struct {
		wantErr error
		addr    string
		dialed  []string
	}{
		{addr: "down1,down2,up", dialed: []string{"down1", "down2", "up"}},
		{addr: "up,down1", dialed: []string{"up"}},
		{addr: "down1,down2", dialed: []string{"down1", "down2"}, wantErr: errDown},
	} {
		t.Run(tt.addr, func(t *testing.T) {
			t.Parallel()

			ln := fasthttputil.NewInmemoryListener()
			defer ln.Close()
			go Serve(ln, func(ctx *RequestCtx) {}) //nolint:errcheck

			var dialed []string
			c := &HostClient{
				Addr: tt.addr,
				Dial: func(addr string) (net.Conn, error) {
					dialed = append(dialed, addr)
					if addr != "up" {
						return nil, errDown
					}
					return ln.Dial()
				},
			}
			if _, _, err := c.Get(nil, "http://foobar/"); !errors.Is(err, tt.wantErr) {
				t.Errorf("unexpected error %v, want %v", err, tt.wantErr)
			}
			if !slices.Equal(dialed, tt.dialed) {
				t.Errorf("dialed %q, want %q", dialed, tt.dialed)
			}
		})
	}
}

func TestClientFollowRedirects(t *testing.T) {
	t.Parallel()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			switch string(ctx.Path()) {
			case "/foo":
				u := ctx.URI()
				u.Update("/xy?z=wer")
				ctx.Redirect(u.String(), StatusFound)
			case "/xy":
				u := ctx.URI()
				u.Update("/bar")
				ctx.Redirect(u.String(), StatusFound)
			case "/abc/*/123":
				u := ctx.URI()
				u.Update("/xyz/*/456")
				ctx.Redirect(u.String(), StatusFound)
			default:
				ctx.Success("text/plain", ctx.Path())
			}
		},
	}
	ln := fasthttputil.NewInmemoryListener()

	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "xxx",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	for range 10 {
		statusCode, body, err := c.GetTimeout(nil, "http://xxx/foo", time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if statusCode != StatusOK {
			t.Fatalf("unexpected status code: %d", statusCode)
		}
		if string(body) != "/bar" {
			t.Fatalf("unexpected response %q. Expecting %q", body, "/bar")
		}
	}

	for range 10 {
		statusCode, body, err := c.Get(nil, "http://xxx/aaab/sss")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if statusCode != StatusOK {
			t.Fatalf("unexpected status code: %d", statusCode)
		}
		if string(body) != "/aaab/sss" {
			t.Fatalf("unexpected response %q. Expecting %q", body, "/aaab/sss")
		}
	}

	for range 10 {
		req := AcquireRequest()
		resp := AcquireResponse()

		req.SetRequestURI("http://xxx/foo")

		err := c.DoRedirects(req, resp, 16)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if statusCode := resp.StatusCode(); statusCode != StatusOK {
			t.Fatalf("unexpected status code: %d", statusCode)
		}

		if body := string(resp.Body()); body != "/bar" {
			t.Fatalf("unexpected response %q. Expecting %q", body, "/bar")
		}

		ReleaseRequest(req)
		ReleaseResponse(resp)
	}

	for range 10 {
		req := AcquireRequest()
		resp := AcquireResponse()

		req.SetRequestURI("http://xxx/foo")

		req.SetTimeout(testTimeout(time.Second))
		err := c.DoRedirects(req, resp, 16)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if statusCode := resp.StatusCode(); statusCode != StatusOK {
			t.Fatalf("unexpected status code: %d", statusCode)
		}

		if body := string(resp.Body()); body != "/bar" {
			t.Fatalf("unexpected response %q. Expecting %q", body, "/bar")
		}

		ReleaseRequest(req)
		ReleaseResponse(resp)
	}

	for range 10 {
		req := AcquireRequest()
		resp := AcquireResponse()

		req.SetRequestURI("http://xxx/foo")

		testConn, _ := net.Dial("tcp", ln.Addr().String())
		timeoutConn := &Client{
			Dial: func(addr string) (net.Conn, error) {
				return &readTimeoutConn{Conn: testConn, t: time.Second}, nil
			},
		}

		req.SetTimeout(time.Millisecond)
		err := timeoutConn.DoRedirects(req, resp, 16)
		if err == nil {
			t.Errorf("expecting error")
		}
		if err != ErrTimeout {
			t.Errorf("unexpected error: %v. Expecting %v", err, ErrTimeout)
		}

		ReleaseRequest(req)
		ReleaseResponse(resp)
	}

	for range 10 {
		req := AcquireRequest()
		resp := AcquireResponse()

		req.SetRequestURI("http://xxx/abc/*/123")
		req.URI().DisablePathNormalizing = true
		req.DisableRedirectPathNormalizing = true

		err := c.DoRedirects(req, resp, 16)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if statusCode := resp.StatusCode(); statusCode != StatusOK {
			t.Fatalf("unexpected status code: %d", statusCode)
		}

		if body := string(resp.Body()); body != "/xyz/*/456" {
			t.Fatalf("unexpected response %q. Expecting %q", body, "/xyz/*/456")
		}

		ReleaseRequest(req)
		ReleaseResponse(resp)
	}

	req := AcquireRequest()
	resp := AcquireResponse()

	req.SetRequestURI("http://xxx/foo")

	err := c.DoRedirects(req, resp, 0)
	if have, want := err, ErrTooManyRedirects; have != want {
		t.Fatalf("want error: %v, have %v", want, have)
	}

	ReleaseRequest(req)
	ReleaseResponse(resp)
}

func TestClientRedirectAfterTransportReadsRequestURI(t *testing.T) {
	t.Parallel()

	for _, hostClient := range []bool{false, true} {
		for _, disablePathNormalizing := range []bool{false, true} {
			for _, disableRedirectPathNormalizing := range []bool{false, true} {
				name := fmt.Sprintf("host_client=%t/path=%t/redirect=%t", hostClient,
					disablePathNormalizing, disableRedirectPathNormalizing)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					var hosts, targets []string
					transport := &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
						hosts = append(hosts, string(req.URI().Host()))
						targets = append(targets, string(req.RequestURI()))
						resp.SetStatusCode(StatusOK)
						if len(targets) == 1 {
							resp.SetStatusCode(StatusFound)
							resp.Header.Set(HeaderLocation, "next")
						}
						return false, nil
					}}
					var doRedirects func(*Request, *Response, int) error
					if hostClient {
						c := &HostClient{Addr: "example.com", DisablePathNormalizing: disablePathNormalizing, Transport: transport}
						doRedirects = c.DoRedirects
					} else {
						c := &Client{DisablePathNormalizing: disablePathNormalizing, Transport: transport}
						doRedirects = c.DoRedirects
					}
					var req Request
					var resp Response
					req.SetRequestURI("http://example.com/dir/start")
					req.DisableRedirectPathNormalizing = disableRedirectPathNormalizing
					if err := doRedirects(&req, &resp, 1); err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(hosts, []string{"example.com", "example.com"}) {
						t.Errorf("hosts = %q", hosts)
					}
					if !slices.Equal(targets, []string{"/dir/start", "/dir/next"}) {
						t.Errorf("request targets = %q", targets)
					}
				})
			}
		}
	}
}

func TestClientRedirectConnectAuthorityTarget(t *testing.T) {
	t.Parallel()

	for _, host := range []string{"[::1]:443", "example.com:443"} {
		for _, hostClient := range []bool{false, true} {
			for _, disableRedirectPathNormalizing := range []bool{false, true} {
				t.Run(fmt.Sprintf("host=%s/host_client=%t/redirect=%t", host, hostClient,
					disableRedirectPathNormalizing), func(t *testing.T) {
					t.Parallel()
					requests := make(chan [3]string, 2)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						requests <- [3]string{r.Method, r.Host, r.RequestURI}
						if len(requests) == 1 {
							w.Header().Set(HeaderLocation, "?step=2")
							w.WriteHeader(StatusSeeOther)
						}
					}))
					defer server.Close()
					dial := func(string) (net.Conn, error) { return net.Dial("tcp", server.Listener.Addr().String()) }
					var doRedirects func(*Request, *Response, int) error
					if hostClient {
						client := &HostClient{Addr: host, Dial: dial}
						defer client.CloseIdleConnections()
						doRedirects = client.DoRedirects
					} else {
						client := &Client{Dial: dial}
						defer client.CloseIdleConnections()
						doRedirects = client.DoRedirects
					}
					var req Request
					var resp Response
					req.Header.SetMethod(MethodConnect)
					req.Header.SetHost(host)
					req.SetRequestURI(host)
					req.SetTimeout(testTimeout(time.Second))
					req.DisableRedirectPathNormalizing = disableRedirectPathNormalizing
					if err := doRedirects(&req, &resp, 1); err != nil {
						t.Fatal(err)
					}
					if got, want := <-requests, [3]string{MethodConnect, host, host}; got != want {
						t.Errorf("CONNECT request = %q, want %q", got, want)
					}
					redirected := <-requests
					if redirected[0] != MethodGet || redirected[1] != host {
						t.Errorf("redirected request = %q, want GET to %q", redirected, host)
					}
					requestTarget, err := url.ParseRequestURI(redirected[2])
					if err != nil {
						t.Fatal(err)
					}
					if requestTarget.RawQuery != "step=2" {
						t.Errorf("redirected query = %q, want step=2", requestTarget.RawQuery)
					}
				})
			}
		}
	}
}

func TestClientRedirectAbsoluteProxyTarget(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, start, first, location, want string
	}{
		{"relative path", "http://example.com/dir/start?before=1", "http://example.com/dir/start?before=1", "next?after=2", "http://example.com/dir/next?after=2"},
		{"query only", "http://example.com/dir/start?before=1", "http://example.com/dir/start?before=1", "?after=2", "http://example.com/dir/start?after=2"},
		{"empty path", "http://example.com?before=1", "http://example.com/?before=1", "next", "http://example.com/next"},
	} {
		for _, hostClient := range []bool{false, true} {
			for _, disablePathNormalizing := range []bool{false, true} {
				for _, disableRedirectPathNormalizing := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/host_client=%t/path=%t/redirect=%t", tc.name, hostClient,
						disablePathNormalizing, disableRedirectPathNormalizing), func(t *testing.T) {
						t.Parallel()
						var targets []string
						transport := &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
							// Forward proxies send the absolute URL as the request target.
							req.SetRequestURI(req.URI().String())
							targets = append(targets, string(req.Header.RequestURI()))
							resp.SetStatusCode(StatusOK)
							if len(targets) == 1 {
								resp.SetStatusCode(StatusFound)
								resp.Header.Set(HeaderLocation, tc.location)
							}
							return false, nil
						}}
						var doRedirects func(*Request, *Response, int) error
						if hostClient {
							c := &HostClient{Addr: "example.com", DisablePathNormalizing: disablePathNormalizing, Transport: transport}
							doRedirects = c.DoRedirects
						} else {
							c := &Client{DisablePathNormalizing: disablePathNormalizing, Transport: transport}
							doRedirects = c.DoRedirects
						}
						var req Request
						var resp Response
						req.SetRequestURI(tc.start)
						req.DisableRedirectPathNormalizing = disableRedirectPathNormalizing
						if err := doRedirects(&req, &resp, 1); err != nil {
							t.Fatal(err)
						}
						if !slices.Equal(targets, []string{tc.first, tc.want}) {
							t.Errorf("proxy request targets = %q, want [%q %q]", targets, tc.first, tc.want)
						}
					})
				}
			}
		}
	}
}

func TestClientRedirectPreservesAuthorityAndFragment(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, path, location, first, normalizedFinal, originalFinal, fragment string
	}{
		{"double slash", "//other/dir/start?before=1", "next?after=2", "//other/dir/start?before=1", "/other/dir/next?after=2", "//other/dir/next?after=2", ""},
		{"fragment", "/items#section", "?page=2", "/items", "/items?page=2", "/items?page=2", "#section"},
	} {
		for _, hostClient := range []bool{false, true} {
			for _, disablePathNormalizing := range []bool{false, true} {
				for _, disableRedirectPathNormalizing := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/host_client=%t/path=%t/redirect=%t", tc.name, hostClient,
						disablePathNormalizing, disableRedirectPathNormalizing), func(t *testing.T) {
						t.Parallel()
						targets, hosts := make(chan string, 2), make(chan string, 2)
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							targets <- r.RequestURI
							hosts <- r.Host
							if len(targets) == 1 {
								w.Header().Set(HeaderLocation, tc.location)
								w.WriteHeader(StatusFound)
							}
						}))
						defer server.Close()
						addr := server.Listener.Addr().String()
						dial := func(string) (net.Conn, error) { return net.Dial("tcp", addr) }
						var doRedirects func(*Request, *Response, int) error
						if hostClient {
							c := &HostClient{Addr: addr, Dial: dial, DisablePathNormalizing: disablePathNormalizing}
							defer c.CloseIdleConnections()
							doRedirects = c.DoRedirects
						} else {
							c := &Client{Dial: dial, DisablePathNormalizing: disablePathNormalizing}
							defer c.CloseIdleConnections()
							doRedirects = c.DoRedirects
						}
						var req Request
						var resp Response
						req.SetRequestURI(server.URL + tc.path)
						req.SetTimeout(testTimeout(time.Second))
						req.DisableRedirectPathNormalizing = disableRedirectPathNormalizing
						if err := doRedirects(&req, &resp, 1); err != nil {
							t.Fatal(err)
						}
						first := tc.first
						if !disablePathNormalizing {
							first = "/" + strings.TrimLeft(first, "/")
						}
						final := tc.normalizedFinal
						if disablePathNormalizing && disableRedirectPathNormalizing {
							final = tc.originalFinal
						}
						for i, want := range []string{first, final} {
							if got := <-targets; got != want {
								t.Errorf("request %d target = %q, want %q", i, got, want)
							}
							if got := <-hosts; got != addr {
								t.Errorf("request %d host = %q, want %q", i, got, addr)
							}
						}
						if got, want := req.URI().String(), server.URL+final+tc.fragment; got != want {
							t.Errorf("final URI = %q, want %q", got, want)
						}
					})
				}
			}
		}
	}
}

func TestClientRedirectBodyStreamPreservesRequestURI(t *testing.T) {
	t.Parallel()

	for _, hostClient := range []bool{false, true} {
		for _, status := range []int{StatusTemporaryRedirect, StatusPermanentRedirect} {
			t.Run(fmt.Sprintf("host_client=%t/status=%d", hostClient, status), func(t *testing.T) {
				t.Parallel()
				transport := &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
					resp.SetStatusCode(status)
					resp.Header.Set(HeaderLocation, "http://example.com/next")
					return false, nil
				}}
				var doRedirects func(*Request, *Response, int) error
				if hostClient {
					c := &HostClient{Addr: "example.com", IsTLS: true, Transport: transport}
					doRedirects = c.DoRedirects
				} else {
					c := &Client{Transport: transport}
					doRedirects = c.DoRedirects
				}
				var req Request
				var resp Response
				const original = "https://example.com/upload#section"
				const authorization = "Bearer secret-authorization"
				req.SetRequestURI(original)
				req.Header.SetMethod(MethodPost)
				req.Header.Set(HeaderAuthorization, authorization)
				req.SetBodyStream(strings.NewReader("data"), 4)
				if err := doRedirects(&req, &resp, 1); !errors.Is(err, ErrRedirectBodyStream) {
					t.Fatalf("error = %v, want %v", err, ErrRedirectBodyStream)
				}
				if got := req.URI().String(); got != original {
					t.Errorf("request URI after error = %q, want %q", got, original)
				}
				if got := string(req.Header.Peek(HeaderAuthorization)); got != authorization {
					t.Errorf("authorization after error = %q, want %q", got, authorization)
				}
			})
		}
	}
}

func TestHostClientRedirectSchemeErrorKeepsRequest(t *testing.T) {
	t.Parallel()

	transport := &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
		resp.SetStatusCode(StatusFound)
		resp.Header.Set(HeaderLocation, "http://example.com/b")
		return false, nil
	}}
	c := &HostClient{Addr: "example.com", IsTLS: true, Transport: transport}

	var req Request
	var resp Response
	const original = "https://example.com/a"
	const authorization = "Bearer secret-authorization"
	req.SetRequestURI(original)
	// A POST on 302 would be rewritten to a GET without a body.
	req.Header.SetMethod(MethodPost)
	req.SetBodyString("payload")
	req.Header.Set(HeaderAuthorization, authorization)
	if err := c.DoRedirects(&req, &resp, 1); !errors.Is(err, ErrHostClientRedirectToDifferentScheme) {
		t.Fatalf("error = %v, want %v", err, ErrHostClientRedirectToDifferentScheme)
	}
	if got := req.URI().String(); got != original {
		t.Errorf("request URI after error = %q, want %q", got, original)
	}
	if got := string(req.Header.Method()); got != MethodPost {
		t.Errorf("method after error = %q, want %q", got, MethodPost)
	}
	if got := string(req.Body()); got != "payload" {
		t.Errorf("body after error = %q, want %q", got, "payload")
	}
	if got := string(req.Header.Peek(HeaderAuthorization)); got != authorization {
		t.Errorf("authorization after error = %q, want %q", got, authorization)
	}
}

func BenchmarkHostClientRelativeRedirect(b *testing.B) {
	for _, path := range []string{"/photo%2Dfolder/ordinary/object/start", "/" + strings.Repeat("long-path/", 60) + "start"} {
		for _, disablePathNormalizing := range []bool{false, true} {
			b.Run(fmt.Sprintf("path_length=%d/disable_path_normalizing=%t", len(path), disablePathNormalizing), func(b *testing.B) {
				requests := 0
				c := &HostClient{
					Addr:                   "example.com",
					DisablePathNormalizing: disablePathNormalizing,
					Transport: &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
						requests++
						resp.SetStatusCode(StatusOK)
						if requests%2 == 1 {
							resp.SetStatusCode(StatusFound)
							resp.Header.Set(HeaderLocation, "next")
						}
						return false, nil
					}},
				}
				var req Request
				var resp Response
				url := "http://example.com" + path
				run := func() {
					req.SetRequestURI(url)
					req.DisableRedirectPathNormalizing = disablePathNormalizing
					if err := c.DoRedirects(&req, &resp, 1); err != nil {
						b.Fatal(err)
					}
				}
				run()
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					run()
				}
			})
		}
	}
}

func TestClientRedirectChainUsesSentPath(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name            string
		location        string
		normalized      string
		normalizedFinal string
		originalFinal   string
	}{
		{
			name:            "escaped slash",
			location:        "/folder%2Fstart",
			normalized:      "/folder/start",
			normalizedFinal: "/folder/next",
			originalFinal:   "/next",
		},
		{
			name:            "escaped unreserved character",
			location:        "/photo%2Dfolder/start",
			normalized:      "/photo-folder/start",
			normalizedFinal: "/photo-folder/next",
			originalFinal:   "/photo%2Dfolder/next",
		},
	} {
		for _, hostClient := range []bool{false, true} {
			for _, disablePathNormalizing := range []bool{false, true} {
				for _, disableRedirectPathNormalizing := range []bool{false, true} {
					name := fmt.Sprintf("%s/host_client=%t/path=%t/redirect=%t", tt.name, hostClient,
						disablePathNormalizing, disableRedirectPathNormalizing)
					t.Run(name, func(t *testing.T) {
						t.Parallel()

						targets := make(chan string, 4)
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							targets <- r.RequestURI
							switch r.RequestURI {
							case "/begin":
								w.Header().Set("Location", tt.location)
								w.WriteHeader(http.StatusFound)
							case tt.location, tt.normalized:
								w.Header().Set("Location", "next")
								w.WriteHeader(http.StatusFound)
							default:
								w.WriteHeader(http.StatusOK)
							}
						}))
						defer server.Close()

						var doRedirects func(*Request, *Response, int) error
						if hostClient {
							c := &HostClient{
								Addr:                   strings.TrimPrefix(server.URL, "http://"),
								DisablePathNormalizing: disablePathNormalizing,
							}
							defer c.CloseIdleConnections()
							doRedirects = c.DoRedirects
						} else {
							c := &Client{DisablePathNormalizing: disablePathNormalizing}
							defer c.CloseIdleConnections()
							doRedirects = c.DoRedirects
						}

						var req Request
						var resp Response
						req.SetRequestURI(server.URL + "/begin")
						req.SetTimeout(testTimeout(time.Second))
						req.DisableRedirectPathNormalizing = disableRedirectPathNormalizing
						if err := doRedirects(&req, &resp, 3); err != nil {
							t.Fatal(err)
						}
						if resp.StatusCode() != StatusOK {
							t.Fatalf("unexpected status code: %d", resp.StatusCode())
						}

						want := []string{"/begin", tt.normalized, tt.normalizedFinal}
						if disablePathNormalizing && disableRedirectPathNormalizing {
							want[1], want[2] = tt.location, tt.originalFinal
						}
						for i, target := range want {
							select {
							case got := <-targets:
								if got != target {
									t.Errorf("request %d target = %q, want %q", i, got, target)
								}
							default:
								t.Fatalf("request %d was not received", i)
							}
						}
					})
				}
			}
		}
	}
}

func TestClientStreamingRedirectsReuseConnection(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/first":
			body = "first redirect"
			w.Header().Set(HeaderLocation, "/second")
			w.Header().Set(HeaderContentLength, strconv.Itoa(len(body)))
			w.WriteHeader(StatusFound)
		case "/second":
			body = "second redirect"
			w.Header().Set(HeaderLocation, "/final")
			w.Header().Set(HeaderContentLength, strconv.Itoa(len(body)))
			w.WriteHeader(StatusFound)
		case "/final":
			body = "final response"
			w.Header().Set(HeaderContentLength, strconv.Itoa(len(body)))
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			w.WriteHeader(StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	var dialCount atomic.Int32
	client := HostClient{
		Addr: strings.TrimPrefix(server.URL, "http://"),
		Dial: func(addr string) (net.Conn, error) {
			dialCount.Add(1)
			return net.Dial("tcp", addr)
		},
		MaxConns:           1,
		StreamResponseBody: true,
	}
	t.Cleanup(client.CloseIdleConnections)

	var req Request
	req.SetRequestURI(server.URL + "/first")
	var resp Response
	if err := client.DoRedirects(&req, &resp, 2); err != nil {
		t.Fatalf("follow redirects: %v", err)
	}
	body, err := io.ReadAll(resp.BodyStream())
	if err != nil {
		t.Fatalf("read final response: %v", err)
	}
	if string(body) != "final response" {
		t.Fatalf("unexpected final response %q", body)
	}
	if err := resp.CloseBodyStream(); err != nil {
		t.Fatalf("close final response: %v", err)
	}
	if got := dialCount.Load(); got != 1 {
		t.Fatalf("redirect responses prevented connection reuse: got %d dials", got)
	}

	// A caller may discard the response when DoRedirects returns an error.
	for range 2 {
		req.SetRequestURI(server.URL + "/first")
		var failed Response
		if err := client.DoRedirects(&req, &failed, 0); !errors.Is(err, ErrTooManyRedirects) {
			t.Fatalf("expected redirect limit error, got %v", err)
		}
	}
}

func TestClientsRejectInvalidURI(t *testing.T) {
	t.Parallel()

	dial := func(string) (net.Conn, error) {
		return nil, errors.New("unexpected dial")
	}
	hc := &HostClient{Addr: "localhost:80", Dial: dial}
	c := &Client{Dial: dial}
	pc := &PipelineClient{Addr: "localhost:80", Dial: dial}
	for name, do := range map[string]func(*Request, *Response) error{
		"client":   c.Do,
		"host":     hc.Do,
		"pipeline": pc.Do,
		"pipeline deadline": func(req *Request, resp *Response) error {
			return pc.DoDeadline(req, resp, time.Now().Add(time.Second))
		},
		"redirects": func(req *Request, resp *Response) error {
			return hc.DoRedirects(req, resp, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var req Request
			req.Header.SetHost("shop.example:x")
			req.SetRequestURI("/public/page?id=1")
			if err := do(&req, nil); err == nil || !strings.Contains(err.Error(), "invalid port") {
				t.Fatalf("expected invalid port error, got %v", err)
			}
		})
	}
}

func TestPipelineClientKeepsRequestTarget(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Write(ctx.Request.Header.RequestURI()) //nolint:errcheck
		},
	}
	go s.Serve(ln) //nolint:errcheck

	pc := &PipelineClient{
		Addr: "example.com:80",
		Dial: func(string) (net.Conn, error) { return ln.Dial() },
	}
	// Checking the URI before queueing must not rebuild a request target
	// that Request.Write would send as it is.
	for _, tc := range []struct{ method, target string }{
		{MethodGet, "/art/a%2Fb"},
		{MethodGet, "http://example.com/resource"},
		{MethodOptions, "*"},
	} {
		for name, do := range map[string]func(*Request, *Response) error{
			"do": pc.Do,
			"timeout": func(req *Request, resp *Response) error {
				return pc.DoTimeout(req, resp, time.Second)
			},
		} {
			var req Request
			var resp Response
			req.Header.SetMethod(tc.method)
			req.Header.SetHost("example.com")
			req.Header.SetRequestURI(tc.target)
			if err := do(&req, &resp); err != nil {
				t.Fatalf("%s %s %q: %v", name, tc.method, tc.target, err)
			}
			if got := string(resp.Body()); got != tc.target {
				t.Fatalf("%s %s: request target = %q, want %q", name, tc.method, got, tc.target)
			}
		}
	}
}

func TestClientDoRedirectsAllowsNilResponse(t *testing.T) {
	t.Parallel()

	requests := 0
	client := HostClient{
		Addr: "example.com:80",
		Transport: &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
			requests++
			if requests == 1 {
				resp.Header.SetStatusCode(StatusFound)
				resp.Header.Set(HeaderLocation, "/final")
			} else {
				resp.Header.SetStatusCode(StatusOK)
			}
			return false, nil
		}},
	}

	var req Request
	req.SetRequestURI("http://example.com/start")
	if err := client.DoRedirects(&req, nil, 1); err != nil {
		t.Fatalf("follow redirects with nil response: %v", err)
	}
	if requests != 2 {
		t.Fatalf("unexpected request count %d; want 2", requests)
	}
}

func TestClientRedirectMethodSwitch(t *testing.T) {
	t.Parallel()

	// /redirect-NNN replies with the given status code and a Location
	// pointing at /landing. /landing echoes back the method and body it
	// received, so the test can verify how the redirect was followed.
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			switch string(ctx.Path()) {
			case "/redirect-301":
				ctx.Redirect("/landing", StatusMovedPermanently)
			case "/redirect-302":
				ctx.Redirect("/landing", StatusFound)
			case "/redirect-303":
				ctx.Redirect("/landing", StatusSeeOther)
			case "/redirect-307":
				ctx.Redirect("/landing", StatusTemporaryRedirect)
			case "/redirect-308":
				ctx.Redirect("/landing", StatusPermanentRedirect)
			case "/landing":
				ctx.SetBodyString(string(ctx.Method()) + "|" + string(ctx.PostBody()))
			default:
				ctx.Error("not found", StatusNotFound)
			}
		},
	}
	ln := fasthttputil.NewInmemoryListener()
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	c := &HostClient{
		Addr: "xxx",
		Dial: func(addr string) (net.Conn, error) { return ln.Dial() },
	}

	tests := []struct {
		method       string
		path         string
		expectedBody string
	}{
		// 303 must always switch a POST to a body-less GET.
		{MethodPost, "/redirect-303", "GET|"},
		// 303 must also drop the body of an original GET request.
		{MethodGet, "/redirect-303", "GET|"},
		// A 301 or 302 converts POST to GET and discards the posted body.
		{MethodPost, "/redirect-301", "GET|"},
		{MethodPost, "/redirect-302", "GET|"},
		// 307 and 308 must preserve both the method and the body.
		{MethodPost, "/redirect-307", "POST|hello"},
		{MethodPost, "/redirect-308", "POST|hello"},
		// RFC 10008 section 2.5: the POST exception for 301/302 does not
		// apply to QUERY, so the method and body survive all four.
		{MethodQuery, "/redirect-301", "QUERY|hello"},
		{MethodQuery, "/redirect-302", "QUERY|hello"},
		{MethodQuery, "/redirect-307", "QUERY|hello"},
		{MethodQuery, "/redirect-308", "QUERY|hello"},
		// 303 switches QUERY to a body-less GET like any other method.
		{MethodQuery, "/redirect-303", "GET|"},
	}

	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := AcquireRequest()
			resp := AcquireResponse()
			defer ReleaseRequest(req)
			defer ReleaseResponse(resp)

			req.Header.SetMethod(tc.method)
			req.SetRequestURI("http://xxx" + tc.path)
			req.SetBodyString("hello")

			if err := c.DoRedirects(req, resp, 16); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := resp.StatusCode(); got != StatusOK {
				t.Fatalf("unexpected status code: %d", got)
			}
			if got := string(resp.Body()); got != tc.expectedBody {
				t.Fatalf("unexpected landing echo %q. Expecting %q", got, tc.expectedBody)
			}
		})
	}
}

func TestClientRedirectBodyStream(t *testing.T) {
	t.Parallel()

	// The hop that receives the redirect has already consumed the body stream,
	// so a redirect that keeps the body cannot be replayed: 307 and 308 used to
	// arrive with an empty body.
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			switch string(ctx.Path()) {
			case "/redirect-301":
				ctx.Redirect("/landing", StatusMovedPermanently)
			case "/redirect-302":
				ctx.Redirect("/landing", StatusFound)
			case "/redirect-303":
				ctx.Redirect("/landing", StatusSeeOther)
			case "/redirect-307":
				ctx.Redirect("/landing", StatusTemporaryRedirect)
			case "/redirect-308":
				ctx.Redirect("/landing", StatusPermanentRedirect)
			case "/redirect-303-then-307":
				ctx.Redirect("/redirect-307", StatusSeeOther)
			case "/landing":
				ctx.SetBodyString(string(ctx.Method()) + "|" + string(ctx.PostBody()))
			default:
				ctx.Error("not found", StatusNotFound)
			}
		},
	}
	ln := fasthttputil.NewInmemoryListener()
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	c := &HostClient{
		Addr: "xxx",
		Dial: func(addr string) (net.Conn, error) { return ln.Dial() },
	}

	tests := []struct {
		expectedErr  error
		method       string
		path         string
		expectedBody string
	}{
		// Switching a POST to GET does not require replaying the stream.
		{nil, MethodPost, "/redirect-301", "GET|"},
		{nil, MethodPost, "/redirect-302", "GET|"},
		// Redirects that preserve the body must report the unusable stream.
		{ErrRedirectBodyStream, MethodPost, "/redirect-307", ""},
		{ErrRedirectBodyStream, MethodPost, "/redirect-308", ""},
		{ErrRedirectBodyStream, MethodQuery, "/redirect-301", ""},
		{ErrRedirectBodyStream, MethodQuery, "/redirect-302", ""},
		{ErrRedirectBodyStream, MethodQuery, "/redirect-307", ""},
		{ErrRedirectBodyStream, MethodQuery, "/redirect-308", ""},
		// 303 drops the body, so a consumed stream is not in the way.
		{nil, MethodPost, "/redirect-303", "GET|"},
		{nil, MethodQuery, "/redirect-303", "GET|"},
		// Once 303 has dropped the body there is nothing left to replay, so a
		// body-preserving status later in the chain must still be followed.
		{nil, MethodPost, "/redirect-303-then-307", "GET|"},
		{nil, MethodQuery, "/redirect-303-then-307", "GET|"},
	}

	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := AcquireRequest()
			resp := AcquireResponse()
			defer ReleaseRequest(req)
			defer ReleaseResponse(resp)

			req.Header.SetMethod(tc.method)
			req.SetRequestURI("http://xxx" + tc.path)
			body := bytes.NewBufferString("hello")
			req.SetBodyStream(body, body.Len())

			err := c.DoRedirects(req, resp, 16)
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("unexpected error %v. Expecting %v", err, tc.expectedErr)
			}
			if tc.expectedErr != nil {
				return
			}
			if got := string(resp.Body()); got != tc.expectedBody {
				t.Fatalf("unexpected landing echo %q. Expecting %q", got, tc.expectedBody)
			}
		})
	}
}

func TestClientRedirectDropsBodyHeaders(t *testing.T) {
	t.Parallel()

	metadata := []string{
		HeaderContentEncoding, HeaderContentLanguage, HeaderContentLocation,
		HeaderContentRange, HeaderLastModified, "Digest", "Content-Digest", "Repr-Digest",
	}
	dropped := append([]string{
		HeaderContentLength, HeaderContentType, HeaderTransferEncoding, HeaderTrailer, "X-Sum",
	}, metadata...)
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if string(ctx.Path()) != "/landing" {
				if got := string(ctx.Request.Header.PeekTrailer("X-Sum")); got != "original" {
					t.Errorf("original trailer = %q", got)
				}
			}
			switch string(ctx.Path()) {
			case "/301":
				ctx.Redirect("http://other.test/landing", StatusMovedPermanently)
			case "/302":
				ctx.Redirect("http://other.test/landing", StatusFound)
			case "/303":
				ctx.Redirect("http://other.test/landing", StatusSeeOther)
			case "/landing":
				for _, key := range dropped {
					if got := ctx.Request.Header.Peek(key); len(got) > 0 {
						t.Errorf("redirected GET carried %s = %q", key, got)
					}
				}
				ctx.SetBodyString(string(ctx.Host()) + "|" + string(ctx.Method()) + "|" + string(ctx.PostBody()))
			default:
				ctx.Error("not found", StatusNotFound)
			}
		},
	}
	ln := fasthttputil.NewInmemoryListener()
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) { return ln.Dial() },
	}

	for _, status := range []string{"301", "302", "303"} {
		t.Run(status, func(t *testing.T) {
			req := AcquireRequest()
			resp := AcquireResponse()
			defer ReleaseRequest(req)
			defer ReleaseResponse(resp)

			// The redirected GET must lose the POST body and its framing.
			req.Header.SetMethod(MethodPost)
			req.SetRequestURI("http://original.test/" + status)
			req.Header.SetContentType("text/plain")
			req.Header.DisableNormalizing()
			for _, key := range metadata {
				req.Header.Set(strings.ToLower(key), "original")
			}
			if err := req.Header.SetTrailer("X-Sum"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			req.Header.Set("X-Sum", "original")
			req.SetBodyStream(strings.NewReader("hello"), -1)

			if err := c.DoRedirects(req, resp, 16); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := resp.StatusCode(); got != StatusOK {
				t.Fatalf("unexpected status code: %d", got)
			}
			if got, want := string(resp.Body()), "other.test|GET|"; got != want {
				t.Fatalf("unexpected landing echo %q. Expecting %q", got, want)
			}
		})
	}
}

func TestClientRedirectNonHTTPScheme(t *testing.T) {
	t.Parallel()

	for _, location := range []string{
		"mailto:info@example.com",
		"tel:+1-201-555-0123",
		"urn:isbn:0451450523",
		"com.example.app:/oauth2redirect?code=abc",
	} {
		t.Run(location, func(t *testing.T) {
			t.Parallel()

			var requested []string
			client := HostClient{
				Addr: "example.com:80",
				Transport: &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
					requested = append(requested, string(req.URI().RequestURI()))
					if len(requested) == 1 {
						resp.Header.SetStatusCode(StatusFound)
						resp.Header.Set(HeaderLocation, location)
					} else {
						resp.Header.SetStatusCode(StatusNotFound)
					}
					return false, nil
				}},
			}

			req := AcquireRequest()
			resp := AcquireResponse()
			defer ReleaseRequest(req)
			defer ReleaseResponse(resp)

			req.SetRequestURI("http://example.com/foo/bar")
			if err := client.DoRedirects(req, resp, 16); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(requested) != 1 {
				t.Fatalf("unexpected requests %q. Expecting only %q", requested, "/foo/bar")
			}
			if got := resp.StatusCode(); got != StatusFound {
				t.Fatalf("unexpected status code: %d", got)
			}
			if got := string(resp.Header.Peek(HeaderLocation)); got != location {
				t.Fatalf("unexpected location %q. Expecting %q", got, location)
			}
		})
	}
}

func TestDefaultMaxRedirectsCount(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"HostClient", "Client"} {
		for _, redirects := range []int{DefaultMaxRedirectsCount, DefaultMaxRedirectsCount + 1} {
			t.Run(fmt.Sprintf("%s/%d redirects", kind, redirects), func(t *testing.T) {
				t.Parallel()

				hops := 0
				transport := &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
					hops++
					if hops <= redirects {
						resp.Header.SetStatusCode(StatusFound)
						resp.Header.Set(HeaderLocation, "/next")
					} else {
						resp.Header.SetStatusCode(StatusOK)
					}
					return false, nil
				}}

				var get func(dst []byte, url string) (int, []byte, error)
				if kind == "HostClient" {
					hc := &HostClient{Addr: "example.com:80", Transport: transport}
					get = hc.Get
				} else {
					c := &Client{Transport: transport}
					get = c.Get
				}

				statusCode, _, err := get(nil, "http://example.com/start")
				if redirects > DefaultMaxRedirectsCount {
					if !errors.Is(err, ErrTooManyRedirects) {
						t.Fatalf("unexpected error %v. Expecting %v after %d redirects", err, ErrTooManyRedirects, redirects)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if statusCode != StatusOK {
					t.Fatalf("unexpected status code %d. Expecting %d", statusCode, StatusOK)
				}
			})
		}
	}
}

// DoRedirects has no default: it follows the number of redirects it is given.
func TestClientDoRedirectsNonPositiveCount(t *testing.T) {
	t.Parallel()

	for _, maxRedirectsCount := range []int{0, -1} {
		t.Run(strconv.Itoa(maxRedirectsCount), func(t *testing.T) {
			t.Parallel()

			requests := 0
			hc := &HostClient{Addr: "example.com:80", Transport: &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
				requests++
				resp.Header.SetStatusCode(StatusFound)
				resp.Header.Set(HeaderLocation, "/next")
				return false, nil
			}}}

			req := AcquireRequest()
			resp := AcquireResponse()
			defer ReleaseRequest(req)
			defer ReleaseResponse(resp)

			req.SetRequestURI("http://example.com/start")
			if err := hc.DoRedirects(req, resp, maxRedirectsCount); !errors.Is(err, ErrTooManyRedirects) {
				t.Fatalf("unexpected error %v. Expecting %v", err, ErrTooManyRedirects)
			}
			if requests != 1 {
				t.Fatalf("unexpected number of requests %d. Expecting 1", requests)
			}
		})
	}
}

func TestHasNonHTTPSchemeWithoutAuthority(t *testing.T) {
	t.Parallel()

	tests := []struct {
		location string
		want     bool
	}{
		// a scheme other than http and https, without an authority
		{location: "mailto:info@example.com", want: true},
		{location: "MAILTO:info@example.com", want: true},
		{location: "mailto:", want: true},
		{location: "tel:+1-201-555-0123", want: true},
		{location: "urn:isbn:0451450523", want: true},
		{location: "javascript:alert(1)", want: true},
		{location: "data:text/plain,hello", want: true},
		{location: "file:/etc/passwd", want: true},
		{location: "com.example.app:/oauth2redirect?code=abc", want: true},
		{location: "x-app+v1.0:callback", want: true},
		{location: "a:b", want: true},

		// http and https are resolved like any other location, whether they
		// have an authority or not
		{location: "http://example.com/baz"},
		{location: "https://example.com/baz"},
		{location: "HTTP://example.com/baz"},
		{location: "http:baz"},
		{location: "HTTPS:/baz"},
		{location: "http:"},

		// an authority is something URI can hold, whatever the scheme
		{location: "ftp://example.com/baz"},
		{location: "file:///etc/passwd"},

		// no scheme
		{location: ""},
		{location: "//example.com/baz"},
		{location: "/baz"},
		{location: "baz"},
		{location: "baz/qux:quux"},
		{location: "/dir/mailto:info@example.com"},
		{location: "?q=a:b"},
		{location: "#a:b"},
		{location: ":baz"},

		// what comes before the colon is not a scheme
		{location: "1http:baz"},
		{location: "a b:c"},
		{location: "a_b:c"},
	}
	for _, tt := range tests {
		t.Run(strconv.Quote(tt.location), func(t *testing.T) {
			t.Parallel()

			if got := HasNonHTTPSchemeWithoutAuthority([]byte(tt.location)); got != tt.want {
				t.Fatalf("HasNonHTTPSchemeWithoutAuthority(%q) = %v. Expecting %v", tt.location, got, tt.want)
			}
		})
	}

	if HasNonHTTPSchemeWithoutAuthority(nil) {
		t.Fatal("HasNonHTTPSchemeWithoutAuthority(nil) = true. Expecting false")
	}
}

func TestClientIPv6ZoneHost(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Write(ctx.Host()) //nolint:errcheck
		},
	}
	go s.Serve(ln) //nolint:errcheck

	var dialed []string
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			return ln.Dial()
		},
	}
	req, resp := AcquireRequest(), AcquireResponse()
	defer func() {
		ReleaseRequest(req)
		ReleaseResponse(resp)
	}()
	req.SetRequestURI("http://[fe80::1%25en0]:8080/foo")
	req.SetConnectionClose()
	// The second request checks that the address to dial keeps the zone.
	for i := range 2 {
		if err := c.Do(req, resp); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if resp.StatusCode() != StatusOK || string(resp.Body()) != "[fe80::1]:8080" {
			t.Fatalf("request %d: unexpected response %d %q. Expecting 200 %q", i, resp.StatusCode(), resp.Body(), "[fe80::1]:8080")
		}
	}
	if len(dialed) != 2 || dialed[0] != "[fe80::1%en0]:8080" || dialed[1] != dialed[0] {
		t.Fatalf("unexpected dialed addresses %q. Expecting %q twice", dialed, "[fe80::1%en0]:8080")
	}
}

func TestClientRedirectSameSchemeRelative(t *testing.T) {
	t.Parallel()

	var requested []string
	client := HostClient{
		Addr: "example.com:80",
		Transport: &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
			requested = append(requested, string(req.URI().RequestURI()))
			if len(requested) == 1 {
				resp.Header.SetStatusCode(StatusFound)
				resp.Header.Set(HeaderLocation, "http:baz")
			} else {
				resp.Header.SetStatusCode(StatusOK)
			}
			return false, nil
		}},
	}

	req := AcquireRequest()
	resp := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(resp)

	req.SetRequestURI("http://example.com/foo/bar")
	if err := client.DoRedirects(req, resp, 16); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(requested) != 2 || requested[1] != "/foo/baz" {
		t.Fatalf("unexpected requests %q. Expecting a redirect to %q", requested, "/foo/baz")
	}
}

func TestClientRedirectIPv6Zone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ location, target string }{
		{"/bar", "/bar"},
		{"baz", "/foo/baz"},
		{"?q=1", "/foo/bar?q=1"},
	} {
		var hosts, requested, auth, cookies []string
		transport := &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
			hosts = append(hosts, string(req.URI().Host()))
			requested = append(requested, string(req.URI().RequestURI()))
			auth = append(auth, string(req.Header.Peek(HeaderAuthorization)))
			cookies = append(cookies, string(req.Header.Cookie("session")))
			if len(requested) == 1 {
				resp.Header.SetStatusCode(StatusFound)
				resp.Header.Set(HeaderLocation, tc.location)
			} else {
				resp.Header.SetStatusCode(StatusOK)
			}
			return false, nil
		}}
		c := &Client{Transport: transport}

		req := AcquireRequest()
		resp := AcquireResponse()
		req.SetRequestURI("http://[fe80::1%25en0]:8080/foo/bar")
		req.Header.Set(HeaderAuthorization, "Bearer token")
		req.Header.SetCookie("session", "abc")
		if err := c.DoRedirects(req, resp, 1); err != nil {
			t.Fatalf("unexpected error for location %q: %v", tc.location, err)
		}
		if len(requested) != 2 || requested[1] != tc.target {
			t.Fatalf("unexpected requests %q for location %q. Expecting a redirect to %q", requested, tc.location, tc.target)
		}
		// The zone stays in the address the redirect is sent to.
		if hosts[1] != "[fe80::1%en0]:8080" {
			t.Fatalf("unexpected host %q for location %q. Expecting %q", hosts[1], tc.location, "[fe80::1%en0]:8080")
		}
		// The host is the same, so the credentials go along.
		if auth[1] != "Bearer token" || cookies[1] != "abc" {
			t.Fatalf("unexpected Authorization %q and Cookie session=%q after the redirect to %q. Expecting both kept",
				auth[1], cookies[1], tc.location)
		}
		ReleaseRequest(req)
		ReleaseResponse(resp)
	}
}

func TestClientRedirectCustomHost(t *testing.T) {
	t.Parallel()

	newServer := func(h RequestHandler) string {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s := &Server{Handler: h}
		go s.Serve(ln) //nolint:errcheck
		t.Cleanup(func() { _ = s.Shutdown() })
		return ln.Addr().String()
	}
	echoHost := func(ctx *RequestCtx) {
		_, _ = ctx.Write(ctx.Request.Header.Host())
	}
	target := newServer(func(ctx *RequestCtx) {
		if string(ctx.Path()) == "/relative" {
			ctx.Response.Header.Set(HeaderLocation, "/echo")
			ctx.SetStatusCode(StatusFound)
			return
		}
		echoHost(ctx)
	})
	origin := newServer(func(ctx *RequestCtx) {
		if location := ctx.QueryArgs().Peek("to"); len(location) > 0 {
			ctx.Response.Header.SetBytesV(HeaderLocation, location)
			ctx.SetStatusCode(StatusFound)
			return
		}
		echoHost(ctx)
	})

	for _, tc := range []struct {
		name, location, host string
	}{
		{"relative", "/echo", "app.example.com"},
		{"absolute", "http://" + target + "/echo", target},
		{"scheme-relative", "//" + target + "/echo", target},
		{"absolute then relative", "http://" + target + "/relative", target},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := AcquireRequest()
			defer ReleaseRequest(req)
			resp := AcquireResponse()
			defer ReleaseResponse(resp)

			req.SetRequestURI("http://" + origin + "/")
			req.URI().QueryArgs().Set("to", tc.location)
			req.UseHostHeader = true
			req.Header.SetHost("app.example.com")
			if err := (&Client{}).DoRedirects(req, resp, 3); err != nil {
				t.Fatal(err)
			}
			if got := string(resp.Body()); got != tc.host {
				t.Fatalf("unexpected Host after a redirect to %q: %q, want %q", tc.location, got, tc.host)
			}
		})
	}
}

func TestClientRedirectInvalidLocation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		location string
		// invalidURI is set for the locations that are ErrorInvalidURI itself.
		invalidURI bool
	}{
		{location: "/foo\tbar", invalidURI: true},
		{location: "foo\tbar", invalidURI: true},
		{location: "?foo\tbar", invalidURI: true},
		{location: "#foo\tbar", invalidURI: true},
		{location: "http://example.org/foo\tbar", invalidURI: true},
		{location: "//example.org/foo\tbar", invalidURI: true},
		{location: "http://us er@example.org/", invalidURI: true},
		{location: "http://example.org:abc/"},
	}
	for _, tt := range tests {
		for _, kind := range []string{"HostClient", "Client"} {
			t.Run(kind+"/"+strconv.Quote(tt.location), func(t *testing.T) {
				t.Parallel()

				var requested []string
				transport := &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
					requested = append(requested, string(req.URI().FullURI()))
					if len(requested) == 1 {
						resp.Header.SetStatusCode(StatusFound)
						resp.Header.Set(HeaderLocation, tt.location)
					} else {
						resp.Header.SetStatusCode(StatusOK)
					}
					return false, nil
				}}

				var do func(req *Request, resp *Response, maxRedirectsCount int) error
				if kind == "HostClient" {
					hc := &HostClient{Addr: "example.com:80", Transport: transport}
					do = hc.DoRedirects
				} else {
					c := &Client{Transport: transport}
					do = c.DoRedirects
				}

				req := AcquireRequest()
				resp := AcquireResponse()
				defer ReleaseRequest(req)
				defer ReleaseResponse(resp)

				req.SetRequestURI("http://example.com/foo/bar")
				err := do(req, resp, 16)
				if err == nil {
					t.Fatalf("expecting an error for the location %q", tt.location)
				}
				if tt.invalidURI && !errors.Is(err, ErrorInvalidURI) {
					t.Fatalf("unexpected error %q. Expecting %q", err, ErrorInvalidURI)
				}
				// There is no address in the location, so no second request
				// can go anywhere, not even to the empty host the location
				// used to be turned into.
				if len(requested) != 1 {
					t.Fatalf("unexpected requests %q. Expecting only %q", requested, "http://example.com/foo/bar")
				}
				// The redirect is handed back like the other ones that can't
				// be followed.
				if got := resp.StatusCode(); got != StatusFound {
					t.Fatalf("unexpected status code: %d. Expecting %d", got, StatusFound)
				}
				if got := string(resp.Header.Peek(HeaderLocation)); got != tt.location {
					t.Fatalf("unexpected location %q. Expecting %q", got, tt.location)
				}
			})
		}
	}
}

func TestClientRedirectStripsMixedCaseCredentials(t *testing.T) {
	t.Parallel()

	var req Request
	var resp Response
	req.SetRequestURI("http://example.com/")
	req.Header.DisableNormalizing()
	req.Header.SetCookie("session", "secret")
	for _, key := range []string{"authorization", "AUTHORIZATION", "cOoKiE2", "proxy-authenticate", "Proxy-AUTHORIZATION", "WWW-authenticate"} {
		req.Header.Add(key, "secret")
	}
	req.Header.Set("x-keep", "public")
	client := Client{Transport: &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
		switch host := string(req.URI().Host()); host {
		case "example.com":
			resp.Header.SetStatusCode(StatusFound)
			resp.Header.Set(HeaderLocation, "http://sub.example.com/")
		case "sub.example.com":
			if got := string(req.Header.Peek("authorization")); got != "secret" {
				t.Fatalf("trusted redirect authorization = %q", got)
			}
			resp.Header.SetStatusCode(StatusFound)
			resp.Header.Set(HeaderLocation, "http://other.example/")
		case "other.example":
			headers := req.Header.Header()
			if bytes.Contains(headers, []byte("secret")) || !bytes.Contains(headers, []byte("x-keep: public\r\n")) {
				t.Fatalf("unexpected redirected headers: %s", headers)
			}
			resp.Header.SetStatusCode(StatusOK)
		default:
			t.Fatalf("unexpected host %q", host)
		}
		return false, nil
	}}}
	if err := client.DoRedirects(&req, &resp, 2); err != nil || resp.StatusCode() != StatusOK {
		t.Fatalf("redirects returned status %d, error %v", resp.StatusCode(), err)
	}
}

func TestClientRedirectStripsReceivedCookies(t *testing.T) {
	t.Parallel()

	var req Request
	readCookieLines(t, &req.Header, `session="secret"; prefs={"id":"secret"}`)
	req.Header.Cookie("session")
	req.SetRequestURI("http://example.com/")
	client := Client{Transport: &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
		sent := strings.Contains(req.Header.String(), "secret")
		if string(req.URI().Host()) == "example.com" {
			if !sent {
				t.Errorf("no cookies in %q", req.Header.String())
			}
			resp.Header.SetStatusCode(StatusFound)
			resp.Header.Set(HeaderLocation, "http://other.example/")
		} else if sent {
			t.Errorf("cookies sent to another host: %q", req.Header.String())
		}
		return false, nil
	}}}
	var resp Response
	if err := client.DoRedirects(&req, &resp, 1); err != nil || resp.StatusCode() != StatusOK {
		t.Fatalf("redirects returned status %d, error %v", resp.StatusCode(), err)
	}
}

func TestClientRedirectStripsCredentialsOnHTTPSDowngrade(t *testing.T) {
	t.Parallel()

	const authorization = "Bearer secret-authorization"
	type hop struct {
		url           string
		authorization string
	}
	tests := []struct {
		name      string
		uri       string
		locations []string
		hops      []hop
		// setHTTP makes the transport change the URI of the first request
		// to http while sending it.
		setHTTP bool
	}{
		{
			name:      "same host",
			uri:       "https://example.com/a",
			locations: []string{"http://example.com/b"},
			hops:      []hop{{"https://example.com/a", authorization}, {"http://example.com/b", ""}},
		},
		{
			name:      "upgrade then downgrade",
			uri:       "http://example.com/a",
			locations: []string{"https://example.com/b", "http://example.com/c"},
			hops: []hop{
				{"http://example.com/a", authorization},
				{"https://example.com/b", authorization},
				{"http://example.com/c", ""},
			},
		},
		{
			name:      "downgrade then upgrade",
			uri:       "https://example.com/a",
			locations: []string{"http://example.com/b", "https://example.com/c"},
			hops: []hop{
				{"https://example.com/a", authorization},
				{"http://example.com/b", ""},
				{"https://example.com/c", ""},
			},
		},
		{
			name:      "transport changes the scheme",
			uri:       "https://example.com/a",
			locations: []string{"http://example.com/b"},
			hops:      []hop{{"https://example.com/a", authorization}, {"http://example.com/b", ""}},
			setHTTP:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var n int
			client := Client{Transport: &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
				if n >= len(tc.hops) {
					return false, fmt.Errorf("unexpected request %d to %q", n, req.URI().String())
				}
				if got := req.URI().String(); got != tc.hops[n].url {
					t.Errorf("request %d went to %q, expected %q", n, got, tc.hops[n].url)
				}
				if got := string(req.Header.Peek(HeaderAuthorization)); got != tc.hops[n].authorization {
					t.Errorf("request %d to %q authorization = %q, expected %q", n, tc.hops[n].url, got, tc.hops[n].authorization)
				}
				if n == 0 && tc.setHTTP {
					req.URI().SetScheme("http")
				}
				if n < len(tc.locations) {
					resp.Header.SetStatusCode(StatusFound)
					resp.Header.Set(HeaderLocation, tc.locations[n])
				} else {
					resp.Header.SetStatusCode(StatusOK)
				}
				n++
				return false, nil
			}}}

			req := AcquireRequest()
			resp := AcquireResponse()
			defer ReleaseRequest(req)
			defer ReleaseResponse(resp)

			req.SetRequestURI(tc.uri)
			req.Header.Set(HeaderAuthorization, authorization)
			if err := client.DoRedirects(req, resp, len(tc.locations)); err != nil {
				t.Fatal(err)
			}
			if n != len(tc.hops) {
				t.Fatalf("got %d requests, expected %d", n, len(tc.hops))
			}
		})
	}
}

// An explicit Authorization is stripped on an https to http downgrade, and
// then the userinfo of the location supplies Basic auth for the http request.
func TestClientRedirectUserinfoAuthorizationAfterHTTPSDowngrade(t *testing.T) {
	t.Parallel()

	var requests []string
	client := Client{Transport: &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
		var b bytes.Buffer
		w := bufio.NewWriter(&b)
		if err := req.Write(w); err != nil {
			return false, err
		}
		if err := w.Flush(); err != nil {
			return false, err
		}
		requests = append(requests, b.String())
		if len(requests) == 1 {
			resp.Header.SetStatusCode(StatusFound)
			resp.Header.Set(HeaderLocation, "http://other:pw@example.com/b")
		} else {
			resp.Header.SetStatusCode(StatusOK)
		}
		return false, nil
	}}}

	req := AcquireRequest()
	resp := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(resp)

	req.SetRequestURI("https://example.com/a")
	req.Header.Set(HeaderAuthorization, "Bearer secret-authorization")
	if err := client.DoRedirects(req, resp, 1); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("got %d requests, expected 2", len(requests))
	}
	if strings.Count(requests[0], "Authorization:") != 1 ||
		!strings.Contains(requests[0], "Authorization: Bearer secret-authorization\r\n") {
		t.Fatalf("first request does not carry exactly the original Authorization:\n%s", requests[0])
	}
	if strings.Count(requests[1], "Authorization:") != 1 ||
		!strings.Contains(requests[1], "Authorization: Basic b3RoZXI6cHc=\r\n") {
		t.Fatalf("second request does not carry exactly the target userinfo Authorization:\n%s", requests[1])
	}
}

func TestShouldStripSensitiveHeadersOnRedirect(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		initialURL  string
		redirectURL string
		expected    bool
	}{
		{
			name:        "same host keeps headers",
			initialURL:  "http://example.com/foo",
			redirectURL: "http://example.com/bar",
			expected:    false,
		},
		{
			name:        "subdomain keeps headers",
			initialURL:  "http://example.com/foo",
			redirectURL: "https://sub.example.com:8443/bar",
			expected:    false,
		},
		{
			name:        "same host different port keeps headers",
			initialURL:  "http://example.com/foo",
			redirectURL: "http://example.com:8080/bar",
			expected:    false,
		},
		{
			name:        "http upgrade keeps headers",
			initialURL:  "http://example.com/foo",
			redirectURL: "https://example.com/bar",
			expected:    false,
		},
		{
			name:        "https downgrade strips headers",
			initialURL:  "https://example.com/foo",
			redirectURL: "http://example.com/bar",
			expected:    true,
		},
		{
			name:        "https downgrade to subdomain strips headers",
			initialURL:  "https://example.com/foo",
			redirectURL: "http://sub.example.com/bar",
			expected:    true,
		},
		{
			name:        "uppercase https downgrade strips headers",
			initialURL:  "HTTPS://example.com/foo",
			redirectURL: "http://example.com/bar",
			expected:    true,
		},
		{
			name:        "https to unsupported scheme on same host keeps headers",
			initialURL:  "https://example.com/foo",
			redirectURL: "ftp://example.com/bar",
			expected:    false,
		},
		{
			name:        "https to https subdomain keeps headers",
			initialURL:  "https://example.com/foo",
			redirectURL: "https://sub.example.com:8443/bar",
			expected:    false,
		},
		{
			name:        "parent domain strips when initial host is subdomain",
			initialURL:  "http://sub.example.com/foo",
			redirectURL: "http://example.com/bar",
			expected:    true,
		},
		{
			name:        "unrelated host strips headers",
			initialURL:  "http://example.com/foo",
			redirectURL: "http://example.net/bar",
			expected:    true,
		},
		{
			name:        "same IPv6 host with a zone keeps headers",
			initialURL:  "http://[fe80::1%25en0]:8080/foo",
			redirectURL: "http://[fe80::1%25en0]:8080/bar",
			expected:    false,
		},
		{
			name:        "IPv6 host with another zone strips headers",
			initialURL:  "http://[fe80::1%25en0]/foo",
			redirectURL: "http://[fe80::1%25en1]/bar",
			expected:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			initialHost := hostnameFromURLString(tc.initialURL)

			var initialURI, redirectURI URI
			initialURI.Update(tc.initialURL)
			redirectURI.Update(tc.redirectURL)

			if got := shouldStripSensitiveHeadersOnRedirect(initialHost, initialURI.isHTTPS(), &redirectURI); got != tc.expected {
				t.Fatalf("unexpected redirect stripping decision: got %v, expected %v", got, tc.expected)
			}
		})
	}
}

func TestClientGetTimeoutSuccess(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testClientGetTimeoutSuccess(t, &defaultClient, "http://"+s.Addr(), 100)
}

func TestClientGetTimeoutSuccessConcurrent(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			testClientGetTimeoutSuccess(t, &defaultClient, "http://"+s.Addr(), 100)
		})
	}
	wg.Wait()
}

func TestClientDoTimeoutSuccess(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testClientDoTimeoutSuccess(t, &defaultClient, "http://"+s.Addr(), 100)
	testClientRequestSetTimeoutSuccess(t, &defaultClient, "http://"+s.Addr(), 100)
}

func TestClientDoTimeoutSuccessConcurrent(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			testClientDoTimeoutSuccess(t, &defaultClient, "http://"+s.Addr(), 100)
			testClientRequestSetTimeoutSuccess(t, &defaultClient, "http://"+s.Addr(), 100)
		})
	}
	wg.Wait()
}

func TestClientGetTimeoutError(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testConn, _ := net.Dial("tcp", s.ln.Addr().String())
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return &readTimeoutConn{Conn: testConn, t: time.Second}, nil
		},
	}

	testClientGetTimeoutError(t, c, 100)
}

func TestClientGetDeadlineClosesStalledConnection(t *testing.T) {
	t.Parallel()

	client, peer := net.Pipe()
	defer peer.Close()
	c := &HostClient{
		Addr: "example.com",
		Dial: func(string) (net.Conn, error) { return client, nil },
	}
	closed := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, peer)
		closed <- err
	}()

	dst := []byte("original")
	code, body, err := c.GetDeadline(dst, "http://example.com", time.Now().Add(testTimeout(100*time.Millisecond)))
	if code != 0 || string(body) != "original" || err != ErrTimeout {
		t.Fatalf("GetDeadline returned (%d, %q, %v)", code, body, err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("reading stalled connection: %v", err)
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the client kept the stalled connection open after its deadline")
	}
}

func TestClientGetTimeoutTransportTimeoutAtDeadline(t *testing.T) {
	t.Parallel()

	// A transport that honors the request budget fails at about the same
	// time as the caller's timer. Either way the caller gets ErrTimeout.
	d := clientDoerFunc(func(req *Request, _ *Response) error {
		deadline := time.Now().Add(req.timeout)
		for time.Now().Before(deadline) {
			runtime.Gosched()
		}
		return ErrDialTimeout
	})
	for range 20 {
		dst := []byte("original")
		code, body, err := clientGetURLTimeout(dst, "http://example.com/", 5*time.Millisecond, d)
		if code != 0 || string(body) != "original" || err != ErrTimeout {
			t.Fatalf("GetTimeout returned (%d, %q, %v)", code, body, err)
		}
	}
}

type clientDoerFunc func(req *Request, resp *Response) error

func (f clientDoerFunc) Do(req *Request, resp *Response) error {
	return f(req, resp)
}

func TestClientGetDeadlineSharesBudgetAcrossRedirects(t *testing.T) {
	t.Parallel()

	var firstTimeout time.Duration
	c := &HostClient{
		Addr: "example.com",
		Transport: &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
			if string(req.URI().Path()) == "/" {
				firstTimeout = req.timeout
				time.Sleep(10 * time.Millisecond)
				resp.SetStatusCode(StatusFound)
				resp.Header.Set("Location", "/next")
			} else {
				if req.timeout <= 0 || req.timeout > firstTimeout-10*time.Millisecond {
					t.Errorf("redirect timeout %v after first timeout %v", req.timeout, firstTimeout)
				}
				resp.SetStatusCode(StatusOK)
			}
			return false, nil
		}},
	}
	code, _, err := c.GetTimeout(nil, "http://example.com/", testTimeout(time.Second))
	if code != StatusOK || err != nil {
		t.Fatalf("GetTimeout returned status %d and error %v", code, err)
	}
}

func TestClientGetURLDeadlineDoesNotMutateDstAfterTimeout(t *testing.T) {
	t.Parallel()

	d := &delayedBodyDoer{
		unblock: make(chan struct{}),
		done:    make(chan struct{}),
		body:    "mutated!",
	}
	dst := []byte("original")

	statusCode, body, err := clientGetURLDeadline(dst, "http://example.com/", time.Now().Add(testTimeout(100*time.Millisecond)), d)
	if err != ErrTimeout {
		t.Fatalf("unexpected error: %v. Expecting %v", err, ErrTimeout)
	}
	if statusCode != 0 {
		t.Fatalf("unexpected status code: %d. Expecting 0", statusCode)
	}
	if string(body) != "original" {
		t.Fatalf("unexpected timeout body %q. Expecting %q", body, "original")
	}

	close(d.unblock)
	select {
	case <-d.done:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timed out waiting for background request to finish")
	}

	if string(dst) != "original" {
		t.Fatalf("dst was mutated after timeout: %q. Expecting %q", dst, "original")
	}
	if string(body) != "original" {
		t.Fatalf("returned body was mutated after timeout: %q. Expecting %q", body, "original")
	}
}

type delayedBodyDoer struct {
	unblock chan struct{}
	done    chan struct{}
	body    string
}

func (d *delayedBodyDoer) Do(req *Request, resp *Response) error {
	<-d.unblock
	resp.SetStatusCode(StatusOK)
	resp.SetBodyString(d.body)
	close(d.done)
	return nil
}

func TestClientGetTimeoutErrorConcurrent(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testConn, _ := net.Dial("tcp", s.ln.Addr().String())
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return &readTimeoutConn{Conn: testConn, t: time.Second}, nil
		},
		MaxConnsPerHost: 1000,
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			testClientGetTimeoutError(t, c, 100)
		})
	}
	wg.Wait()
}

func TestClientDoTimeoutError(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testConn, _ := net.Dial("tcp", s.ln.Addr().String())
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return &readTimeoutConn{Conn: testConn, t: time.Second}, nil
		},
	}

	testClientDoTimeoutError(t, c, 100)
	testClientRequestSetTimeoutError(t, c, 100)
}

func TestClientDoTimeoutErrorConcurrent(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testConn, _ := net.Dial("tcp", s.ln.Addr().String())
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return &readTimeoutConn{Conn: testConn, t: time.Second}, nil
		},
		MaxConnsPerHost: 1000,
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			testClientDoTimeoutError(t, c, 100)
		})
	}
	wg.Wait()
}

func testClientDoTimeoutError(t *testing.T, c *Client, n int) {
	var req Request
	var resp Response
	req.SetRequestURI("http://foobar.com/baz")
	for range n {
		err := c.DoTimeout(&req, &resp, time.Millisecond)
		if err == nil {
			t.Errorf("expecting error")
		}
		if err != ErrTimeout {
			t.Errorf("unexpected error: %v. Expecting %v", err, ErrTimeout)
		}
	}
}

func testClientGetTimeoutError(t *testing.T, c *Client, n int) {
	buf := make([]byte, 10)
	for range n {
		statusCode, _, err := c.GetTimeout(buf, "http://foobar.com/baz", time.Millisecond)
		if err == nil {
			t.Errorf("expecting error")
		}
		if err != ErrTimeout {
			t.Errorf("unexpected error: %v. Expecting %v", err, ErrTimeout)
		}
		if statusCode != 0 {
			t.Errorf("unexpected statusCode=%d. Expecting %d", statusCode, 0)
		}
	}
}

func testClientRequestSetTimeoutError(t *testing.T, c *Client, n int) {
	var req Request
	var resp Response
	req.SetRequestURI("http://foobar.com/baz")
	for range n {
		req.SetTimeout(time.Millisecond)
		err := c.Do(&req, &resp)
		if err == nil {
			t.Errorf("expecting error")
		}
		if err != ErrTimeout {
			t.Errorf("unexpected error: %v. Expecting %v", err, ErrTimeout)
		}
	}
}

type readTimeoutConn struct {
	net.Conn

	wc chan struct{}
	rc chan struct{}
	t  time.Duration
}

func (r *readTimeoutConn) Read(p []byte) (int, error) {
	<-r.rc
	return 0, os.ErrDeadlineExceeded
}

func (r *readTimeoutConn) Write(p []byte) (int, error) {
	<-r.wc
	return 0, os.ErrDeadlineExceeded
}

func (r *readTimeoutConn) Close() error {
	return nil
}

func (r *readTimeoutConn) LocalAddr() net.Addr {
	return nil
}

func (r *readTimeoutConn) RemoteAddr() net.Addr {
	return nil
}

func (r *readTimeoutConn) SetReadDeadline(d time.Time) error {
	r.rc = make(chan struct{}, 1)
	go func() {
		time.Sleep(time.Until(d))
		r.rc <- struct{}{}
	}()
	return nil
}

func (r *readTimeoutConn) SetWriteDeadline(d time.Time) error {
	r.wc = make(chan struct{}, 1)
	go func() {
		time.Sleep(time.Until(d))
		r.wc <- struct{}{}
	}()
	return nil
}

func TestClientNonIdempotentRetryBodyStream(t *testing.T) {
	t.Parallel()

	dialsCount := 0
	c := &Client{
		Dial: func(_ string) (net.Conn, error) {
			dialsCount++
			switch dialsCount {
			case 1, 2:
				return &readErrorConn{}, nil
			case 3:
				return &singleEchoConn{
					b: []byte("HTTP/1.1 345 OK\r\nContent-Type: foobar\r\n\r\n"),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected number of dials: %d", dialsCount)
			}
		},
	}

	dialsCount = 0

	req := Request{}
	res := Response{}

	req.SetRequestURI("http://foobar/a/b")
	req.Header.SetMethod("POST")
	body := bytes.NewBufferString("test")
	req.SetBodyStream(body, body.Len())

	err := c.Do(&req, &res)
	if err == nil {
		t.Fatal("expected error from being unable to retry a bodyStream")
	}
}

func TestClientIdempotentRequest(t *testing.T) {
	t.Parallel()

	dialsCount := 0
	c := &Client{
		Dial: func(_ string) (net.Conn, error) {
			dialsCount++
			switch dialsCount {
			case 1:
				return &singleReadConn{
					s: "invalid response",
				}, nil
			case 2:
				return &writeErrorConn{}, nil
			case 3:
				return &readErrorConn{}, nil
			case 4:
				return &singleReadConn{
					s: "HTTP/1.1 345 OK\r\nContent-Type: foobar\r\nContent-Length: 7\r\n\r\n0123456",
				}, nil
			default:
				return nil, fmt.Errorf("unexpected number of dials: %d", dialsCount)
			}
		},
	}

	// idempotent GET must succeed.
	statusCode, body, err := c.Get(nil, "http://foobar/a/b")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if statusCode != 345 {
		t.Fatalf("unexpected status code: %d. Expecting 345", statusCode)
	}
	if string(body) != "0123456" {
		t.Fatalf("unexpected body: %q. Expecting %q", body, "0123456")
	}

	// QUERY is registered as idempotent by RFC 10008, so it must be retried
	// like GET even though it carries a body.
	dialsCount = 0
	req := AcquireRequest()
	resp := AcquireResponse()
	req.SetRequestURI("http://foobar/a/b")
	req.Header.SetMethod(MethodQuery)
	req.Header.SetContentType("application/x-www-form-urlencoded")
	req.SetBodyString("q=foobar")
	if err = c.Do(req, resp); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.StatusCode(); got != 345 {
		t.Fatalf("unexpected status code: %d. Expecting 345", got)
	}
	if got := string(resp.Body()); got != "0123456" {
		t.Fatalf("unexpected body: %q. Expecting %q", got, "0123456")
	}
	ReleaseRequest(req)
	ReleaseResponse(resp)

	var args Args

	// non-idempotent POST must fail on incorrect singleReadConn
	dialsCount = 0
	_, _, err = c.Post(nil, "http://foobar/a/b", &args)
	if err == nil {
		t.Fatalf("expecting error")
	}

	// non-idempotent POST must fail on incorrect singleReadConn
	dialsCount = 0
	_, _, err = c.Post(nil, "http://foobar/a/b", nil)
	if err == nil {
		t.Fatalf("expecting error")
	}
}

func TestClientRetryRequestWithCustomDecider(t *testing.T) {
	t.Parallel()

	dialsCount := 0
	c := &Client{
		Dial: func(_ string) (net.Conn, error) {
			dialsCount++
			switch dialsCount {
			case 1:
				return &singleReadConn{
					s: "invalid response",
				}, nil
			case 2:
				return &writeErrorConn{}, nil
			case 3:
				return &readErrorConn{}, nil
			case 4:
				return &singleReadConn{
					s: "HTTP/1.1 345 OK\r\nContent-Type: foobar\r\nContent-Length: 7\r\n\r\n0123456",
				}, nil
			default:
				return nil, fmt.Errorf("unexpected number of dials: %d", dialsCount)
			}
		},
		RetryIf: func(req *Request) bool {
			return req.URI().String() == "http://foobar/a/b"
		},
	}

	var args Args

	// Post must succeed for http://foobar/a/b uri.
	statusCode, body, err := c.Post(nil, "http://foobar/a/b", &args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if statusCode != 345 {
		t.Fatalf("unexpected status code: %d. Expecting 345", statusCode)
	}
	if string(body) != "0123456" {
		t.Fatalf("unexpected body: %q. Expecting %q", body, "0123456")
	}

	// POST must fail for http://foobar/a/b/c uri.
	dialsCount = 0
	_, _, err = c.Post(nil, "http://foobar/a/b/c", &args)
	if err == nil {
		t.Fatalf("expecting error")
	}
}

type TransportDemo struct {
	br *bufio.Reader
	bw *bufio.Writer
}

func (t TransportDemo) RoundTrip(hc *HostClient, req *Request, res *Response) (retry bool, err error) {
	if err = req.Write(t.bw); err != nil {
		return false, err
	}
	if err = t.bw.Flush(); err != nil {
		return false, err
	}
	err = res.Read(t.br)
	return err != nil, err
}

func TestHostClientTransport(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("abcd") //nolint:errcheck
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "foobar",
		Transport: func() RoundTripper {
			c, _ := ln.Dial()

			br := bufio.NewReader(c)
			bw := bufio.NewWriter(c)

			return TransportDemo{br: br, bw: bw}
		}(),
	}

	for range 5 {
		statusCode, body, err := c.Get(nil, "http://aaaa.com/bbb/cc")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if statusCode != StatusOK {
			t.Fatalf("unexpected status code %d. Expecting %d", statusCode, StatusOK)
		}
		if string(body) != "abcd" {
			t.Fatalf("unexpected body %q. Expecting %q", body, "abcd")
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}
}

type writeErrorConn struct {
	net.Conn
}

func (w *writeErrorConn) Write(p []byte) (int, error) {
	return 1, errors.New("error")
}

func (w *writeErrorConn) Close() error {
	return nil
}

func (w *writeErrorConn) LocalAddr() net.Addr {
	return nil
}

func (w *writeErrorConn) RemoteAddr() net.Addr {
	return nil
}

func (w *writeErrorConn) SetReadDeadline(_ time.Time) error {
	return nil
}

func (w *writeErrorConn) SetWriteDeadline(_ time.Time) error {
	return nil
}

type readErrorConn struct {
	net.Conn
}

func (r *readErrorConn) Read(p []byte) (int, error) {
	return 0, errors.New("error")
}

func (r *readErrorConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func (r *readErrorConn) Close() error {
	return nil
}

func (r *readErrorConn) LocalAddr() net.Addr {
	return nil
}

func (r *readErrorConn) RemoteAddr() net.Addr {
	return nil
}

func (r *readErrorConn) SetReadDeadline(_ time.Time) error {
	return nil
}

func (r *readErrorConn) SetWriteDeadline(_ time.Time) error {
	return nil
}

type singleReadConn struct {
	net.Conn

	s string
	n int
}

func (r *singleReadConn) Read(p []byte) (int, error) {
	if len(r.s) == r.n {
		return 0, io.EOF
	}
	n := copy(p, r.s[r.n:])
	r.n += n
	return n, nil
}

func (r *singleReadConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func (r *singleReadConn) Close() error {
	return nil
}

func (r *singleReadConn) LocalAddr() net.Addr {
	return nil
}

func (r *singleReadConn) RemoteAddr() net.Addr {
	return nil
}

func (r *singleReadConn) SetReadDeadline(_ time.Time) error {
	return nil
}

func (r *singleReadConn) SetWriteDeadline(_ time.Time) error {
	return nil
}

type singleEchoConn struct {
	net.Conn

	b []byte
	n int
}

func (r *singleEchoConn) Read(p []byte) (int, error) {
	if len(r.b) == r.n {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.n:])
	r.n += n
	return n, nil
}

func (r *singleEchoConn) Write(p []byte) (int, error) {
	r.b = append(r.b, p...)
	return len(p), nil
}

func (r *singleEchoConn) Close() error {
	return nil
}

func (r *singleEchoConn) LocalAddr() net.Addr {
	return nil
}

func (r *singleEchoConn) RemoteAddr() net.Addr {
	return nil
}

func (r *singleEchoConn) SetReadDeadline(_ time.Time) error {
	return nil
}

func (r *singleEchoConn) SetWriteDeadline(_ time.Time) error {
	return nil
}

func TestSingleEchoConn(t *testing.T) {
	t.Parallel()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return &singleEchoConn{
				b: []byte("HTTP/1.1 345 OK\r\nContent-Type: foobar\r\n\r\n"),
			}, nil
		},
	}

	req := Request{}
	res := Response{}

	req.SetRequestURI("http://foobar/a/b")
	req.Header.SetMethod("POST")
	req.Header.Set("Content-Type", "text/plain")
	body := bytes.NewBufferString("test")
	req.SetBodyStream(body, body.Len())

	err := c.Do(&req, &res)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.StatusCode() != 345 {
		t.Fatalf("unexpected status code: %d. Expecting 345", res.StatusCode())
	}
	expected := "POST /a/b HTTP/1.1\r\nUser-Agent: fasthttp\r\nHost: foobar\r\nContent-Type: text/plain\r\nContent-Length: 4\r\n\r\ntest"
	if string(res.Body()) != expected {
		t.Fatalf("unexpected body: %q. Expecting %q", res.Body(), expected)
	}
}

func TestClientHTTPSInvalidServerName(t *testing.T) {
	t.Parallel()

	sHTTPS := startEchoServerTLS(t, "tcp", "127.0.0.1:")
	defer sHTTPS.Stop()

	var c Client

	for range 10 {
		_, _, err := c.GetTimeout(nil, "https://"+sHTTPS.Addr(), time.Second)
		if err == nil {
			t.Fatalf("expecting TLS error")
		}
	}
}

func TestHostClientTLSMalformedAddrFailsBeforeDial(t *testing.T) {
	t.Parallel()

	c := &HostClient{
		Addr:  "::1",
		IsTLS: true,
		Dial: func(addr string) (net.Conn, error) {
			t.Fatalf("Dial must not be called for malformed TLS addr %q", addr)
			return nil, errors.New("unexpected dial")
		},
	}

	_, err := c.dialHostHard(time.Second)
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "cannot determine tls server name") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestHostClientTLSMalformedAddrAllowsExplicitServerName(t *testing.T) {
	t.Parallel()

	dialErr := errors.New("dial called")
	c := &HostClient{
		Addr:      "::1",
		IsTLS:     true,
		TLSConfig: &tls.Config{ServerName: "localhost"},
		Dial: func(addr string) (net.Conn, error) {
			return nil, dialErr
		},
	}

	_, err := c.dialHostHard(time.Second)
	if !errors.Is(err, dialErr) {
		t.Fatalf("unexpected error: %v. Expecting %v", err, dialErr)
	}
}

func TestHostClientTLSMalformedAddrAllowsExplicitInsecureSkipVerify(t *testing.T) {
	t.Parallel()

	dialErr := errors.New("dial called")
	c := &HostClient{
		Addr:      "::1",
		IsTLS:     true,
		TLSConfig: &tls.Config{InsecureSkipVerify: true},
		Dial: func(addr string) (net.Conn, error) {
			return nil, dialErr
		},
	}

	_, err := c.dialHostHard(time.Second)
	if !errors.Is(err, dialErr) {
		t.Fatalf("unexpected error: %v. Expecting %v", err, dialErr)
	}
}

func TestClientHTTPSConcurrent(t *testing.T) {
	t.Parallel()

	sHTTP := startEchoServer(t, "tcp", "127.0.0.1:")
	defer sHTTP.Stop()

	sHTTPS := startEchoServerTLS(t, "tcp", "127.0.0.1:")
	defer sHTTPS.Stop()

	c := &Client{
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		addr := "http://" + sHTTP.Addr()
		if i&1 != 0 {
			addr = "https://" + sHTTPS.Addr()
		}
		go func() {
			defer wg.Done()
			testClientGet(t, c, addr, 20)
			testClientPost(t, c, addr, 10)
		}()
	}
	wg.Wait()
}

func TestClientManyServers(t *testing.T) {
	t.Parallel()

	servers := make([]*testEchoServer, 0, 10)
	addrs := make([]string, 0, 10)
	for range 10 {
		s := startEchoServer(t, "tcp", "127.0.0.1:")
		servers = append(servers, s)
		addrs = append(addrs, s.Addr())
	}
	// All servers must stay up until the test ends, so stop them with a single
	// deferred loop rather than deferring inside the loop above.
	defer func() {
		for _, s := range servers {
			s.Stop()
		}
	}()

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		addr := "http://" + addrs[i]
		go func() {
			defer wg.Done()
			testClientGet(t, &defaultClient, addr, 20)
			testClientPost(t, &defaultClient, addr, 10)
		}()
	}
	wg.Wait()
}

func TestClientGet(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testClientGet(t, &defaultClient, "http://"+s.Addr(), 100)
}

func TestClientPost(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	testClientPost(t, &defaultClient, "http://"+s.Addr(), 100)
}

func TestClientConcurrent(t *testing.T) {
	t.Parallel()

	s := startEchoServer(t, "tcp", "127.0.0.1:")
	defer s.Stop()

	addr := "http://" + s.Addr()
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			testClientGet(t, &defaultClient, addr, 30)
			testClientPost(t, &defaultClient, addr, 10)
		})
	}
	wg.Wait()
}

func skipIfNotUnix(tb testing.TB) {
	switch runtime.GOOS {
	case "android", "nacl", "plan9", "windows":
		tb.Skipf("%s does not support unix sockets", runtime.GOOS)
	}
	if runtime.GOOS == "darwin" && (runtime.GOARCH == "arm" || runtime.GOARCH == "arm64") {
		tb.Skip("iOS does not support unix, unixgram")
	}
}

func TestHostClientGet(t *testing.T) {
	t.Parallel()

	skipIfNotUnix(t)
	addr := "TestHostClientGet.unix"
	s := startEchoServer(t, "unix", addr)
	defer s.Stop()
	c := createEchoClient("unix", addr)

	testHostClientGet(t, c, 100)
}

func TestHostClientPost(t *testing.T) {
	t.Parallel()

	skipIfNotUnix(t)
	addr := "./TestHostClientPost.unix"
	s := startEchoServer(t, "unix", addr)
	defer s.Stop()
	c := createEchoClient("unix", addr)

	testHostClientPost(t, c, 100)
}

func TestHostClientConcurrent(t *testing.T) {
	t.Parallel()

	skipIfNotUnix(t)
	addr := "./TestHostClientConcurrent.unix"
	s := startEchoServer(t, "unix", addr)
	defer s.Stop()
	c := createEchoClient("unix", addr)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			testHostClientGet(t, c, 30)
			testHostClientPost(t, c, 10)
		})
	}
	wg.Wait()
}

func testClientGet(t *testing.T, c clientGetter, addr string, n int) {
	var buf []byte
	for i := range n {
		uri := fmt.Sprintf("%s/foo/%d?bar=baz", addr, i)
		statusCode, body, err := c.Get(buf, uri)
		buf = body
		if err != nil {
			t.Errorf("unexpected error when doing http request: %v", err)
		}
		if statusCode != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", statusCode, StatusOK)
		}
		resultURI := string(body)
		if resultURI != uri {
			t.Errorf("unexpected uri %q. Expecting %q", resultURI, uri)
		}
	}
}

func testClientDoTimeoutSuccess(t *testing.T, c *Client, addr string, n int) {
	var req Request
	var resp Response

	for i := range n {
		uri := fmt.Sprintf("%s/foo/%d?bar=baz", addr, i)
		req.SetRequestURI(uri)
		if err := c.DoTimeout(&req, &resp, testTimeout(time.Second)); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
		}
		resultURI := string(resp.Body())
		if strings.HasPrefix(uri, "https") {
			resultURI = uri[:5] + resultURI[4:]
		}
		if resultURI != uri {
			t.Errorf("unexpected uri %q. Expecting %q", resultURI, uri)
		}
	}
}

func testClientRequestSetTimeoutSuccess(t *testing.T, c *Client, addr string, n int) {
	var req Request
	var resp Response

	for i := range n {
		uri := fmt.Sprintf("%s/foo/%d?bar=baz", addr, i)
		req.SetRequestURI(uri)
		req.SetTimeout(testTimeout(time.Second))
		if err := c.Do(&req, &resp); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
		}
		resultURI := string(resp.Body())
		if strings.HasPrefix(uri, "https") {
			resultURI = uri[:5] + resultURI[4:]
		}
		if resultURI != uri {
			t.Errorf("unexpected uri %q. Expecting %q", resultURI, uri)
		}
	}
}

func testClientGetTimeoutSuccess(t *testing.T, c *Client, addr string, n int) {
	var buf []byte
	for i := range n {
		uri := fmt.Sprintf("%s/foo/%d?bar=baz", addr, i)
		statusCode, body, err := c.GetTimeout(buf, uri, testTimeout(time.Second))
		buf = body
		if err != nil {
			t.Fatalf("unexpected error when doing http request: %v", err)
		}
		if statusCode != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", statusCode, StatusOK)
		}
		resultURI := string(body)
		if strings.HasPrefix(uri, "https") {
			resultURI = uri[:5] + resultURI[4:]
		}
		if resultURI != uri {
			t.Errorf("unexpected uri %q. Expecting %q", resultURI, uri)
		}
	}
}

func testClientPost(t *testing.T, c clientPoster, addr string, n int) {
	var buf []byte
	var args Args
	for i := range n {
		uri := fmt.Sprintf("%s/foo/%d?bar=baz", addr, i)
		args.Set("xx", fmt.Sprintf("yy%d", i))
		args.Set("zzz", fmt.Sprintf("qwe_%d", i))
		argsS := args.String()
		statusCode, body, err := c.Post(buf, uri, &args)
		buf = body
		if err != nil {
			t.Errorf("unexpected error when doing http request: %v", err)
		}
		if statusCode != StatusOK {
			t.Errorf("unexpected status code: %d. Expecting %d", statusCode, StatusOK)
		}
		s := string(body)
		if s != argsS {
			t.Errorf("unexpected response %q. Expecting %q", s, argsS)
		}
	}
}

func testHostClientGet(t *testing.T, c *HostClient, n int) {
	testClientGet(t, c, "http://google.com", n)
}

func testHostClientPost(t *testing.T, c *HostClient, n int) {
	testClientPost(t, c, "http://post-host.com", n)
}

type clientPoster interface {
	Post(dst []byte, uri string, postArgs *Args) (int, []byte, error)
}

type clientGetter interface {
	Get(dst []byte, uri string) (int, []byte, error)
}

func createEchoClient(network, addr string) *HostClient {
	return &HostClient{
		Addr: addr,
		Dial: func(addr string) (net.Conn, error) {
			return net.Dial(network, addr)
		},
	}
}

type testEchoServer struct {
	s  *Server
	ln net.Listener
	ch chan struct{}
	t  *testing.T
}

func (s *testEchoServer) Stop() {
	s.ln.Close()
	select {
	case <-s.ch:
	case <-time.After(testTimeout(time.Second)):
		s.t.Fatalf("timeout when waiting for server close")
	}
}

func (s *testEchoServer) Addr() string {
	return s.ln.Addr().String()
}

func startEchoServerTLS(t *testing.T, network, addr string) *testEchoServer {
	return startEchoServerExt(t, network, addr, true)
}

func startEchoServer(t *testing.T, network, addr string) *testEchoServer {
	return startEchoServerExt(t, network, addr, false)
}

func startEchoServerExt(t *testing.T, network, addr string, isTLS bool) *testEchoServer {
	if network == "unix" {
		os.Remove(addr)
	}
	var ln net.Listener
	var err error
	if isTLS {
		certData, keyData, kerr := GenerateTestCertificate("localhost")
		if kerr != nil {
			t.Fatal(kerr)
		}

		cert, kerr := tls.X509KeyPair(certData, keyData)
		if kerr != nil {
			t.Fatal(kerr)
		}

		tlsConfig := &tls.Config{
			Certificates: []tls.Certificate{cert},
		}
		ln, err = tls.Listen(network, addr, tlsConfig)
	} else {
		ln, err = net.Listen(network, addr)
	}
	if err != nil {
		if network == "unix" && (errors.Is(err, syscall.EOPNOTSUPP) || strings.Contains(err.Error(), "operation not supported")) {
			t.Skipf("filesystem does not support unix sockets: %v", err)
		}
		t.Fatalf("cannot listen %q: %v", addr, err)
	}

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if ctx.IsGet() {
				ctx.Success("text/plain", ctx.URI().FullURI())
			} else if ctx.IsPost() {
				ctx.PostArgs().WriteTo(ctx) //nolint:errcheck
			}
		},
		Logger: &testLogger{}, // Ignore log output.
	}
	ch := make(chan struct{})
	go func() {
		err := s.Serve(ln)
		if err != nil {
			t.Errorf("unexpected error returned from Serve(): %v", err)
		}
		close(ch)
	}()
	return &testEchoServer{
		s:  s,
		ln: ln,
		ch: ch,
		t:  t,
	}
}

func TestClientTLSHandshakeTimeout(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := listener.Addr().String()
	defer listener.Close()

	complete := make(chan bool)
	defer close(complete)

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		<-complete
		conn.Close()
	}()

	client := Client{
		WriteTimeout: 100 * time.Millisecond,
		ReadTimeout:  100 * time.Millisecond,
	}

	_, _, err = client.Get(nil, "https://"+addr)
	if err == nil {
		t.Fatal("tlsClientHandshake completed successfully")
	}

	if err != ErrTLSHandshakeTimeout {
		t.Errorf("resulting error not a timeout: %v\nType %T: %#v", err, err, err)
	}
}

func TestClientPartialResponseTimeout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, response string }{
		{name: "header", response: "HTTP/1.1 200 OK\r\nContent-Le"},
		{name: "after interim response", response: "HTTP/1.1 103 Early Hints\r\n\r\n"},
		{name: "fixed size body", response: "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\n12345"},
		{name: "inside a chunk", response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\na\r\n12345"},
		{name: "between chunks", response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\n12345\r\n"},
		{name: "chunk extension", response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5;ext"},
		{name: "chunk size line end", response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\n12345\r\n0\r"},
		{name: "trailer", response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\n12345\r\n0\r\nX-Tr"},
		{name: "body until close", response: "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n12345"},
	} {
		for _, readTimeout := range []bool{false, true} {
			name := tc.name + "/DoTimeout"
			if readTimeout {
				name = tc.name + "/ReadTimeout"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				client, peer := net.Pipe()
				defer peer.Close()
				go func() {
					// Send a part of the response, then stall.
					var req Request
					if err := req.Read(bufio.NewReader(peer)); err == nil {
						_, _ = io.WriteString(peer, tc.response)
					}
				}()

				c := &HostClient{
					Addr: "localhost:80",
					Dial: func(string) (net.Conn, error) { return client, nil },
				}
				var req Request
				var resp Response
				req.SetRequestURI("http://localhost/")
				// A GET is retried, and the retry finds the timeout expired.
				req.Header.SetMethod(MethodPost)
				req.SetBodyString("{}")

				timeout := testTimeout(100 * time.Millisecond)
				var err error
				if readTimeout {
					c.ReadTimeout = timeout
					err = c.Do(&req, &resp)
				} else {
					err = c.DoTimeout(&req, &resp, timeout)
				}
				if err != ErrTimeout {
					t.Fatalf("unexpected error: %v. Expecting %v", err, ErrTimeout)
				}
			})
		}
	}
}

func TestClientTLSHandshakeDeadline(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		readTimeout, writeTimeout, requestTimeout time.Duration
		want                                      error
		preconnect                                bool
	}{
		{name: "request", requestTimeout: 50 * time.Millisecond, want: ErrTimeout},
		{name: "read", readTimeout: 50 * time.Millisecond, want: ErrTimeout},
		{name: "longer write", writeTimeout: time.Minute, requestTimeout: 50 * time.Millisecond, want: ErrTLSHandshakeTimeout},
		{name: "negative write", readTimeout: 30 * time.Millisecond, writeTimeout: -1, want: ErrTLSHandshakeTimeout},
		{name: "unused pooled connection", preconnect: true, requestTimeout: 50 * time.Millisecond, want: ErrTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, peer := net.Pipe()
			defer peer.Close()
			go func() {
				_, _ = io.Copy(io.Discard, peer) // Consume ClientHello without responding.
			}()
			hc := HostClient{
				Addr:                      "localhost:443",
				IsTLS:                     true,
				ReadTimeout:               tc.readTimeout,
				WriteTimeout:              tc.writeTimeout,
				MaxIdemponentCallAttempts: 1,
				Dial:                      func(string) (net.Conn, error) { return client, nil },
			}
			if tc.preconnect {
				cc, err := hc.AcquireConn(0, false)
				if err != nil {
					t.Fatal(err)
				}
				hc.ReleaseConn(cc)
			}
			var req Request
			req.SetRequestURI("https://localhost/")
			req.SetTimeout(tc.requestTimeout)
			done := make(chan error, 1)
			go func() { done <- hc.Do(&req, nil) }()
			select {
			case err := <-done:
				if err != tc.want {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			case <-time.After(2 * time.Second):
				peer.Close()
				t.Fatalf("TLS handshake exceeded timeout (returned %v after closing peer)", <-done)
			}
		})
	}
}

func TestClientTLSHandshakeAfterSlowDial(t *testing.T) {
	t.Parallel()

	s := startEchoServerTLS(t, "tcp", "127.0.0.1:0")
	defer s.Stop()

	writeTimeout := testTimeout(200 * time.Millisecond)
	c := &HostClient{
		Addr:         s.Addr(),
		IsTLS:        true,
		TLSConfig:    &tls.Config{InsecureSkipVerify: true},
		WriteTimeout: writeTimeout,
		Dial: func(addr string) (net.Conn, error) {
			time.Sleep(writeTimeout)
			return net.Dial("tcp", addr)
		},
	}
	defer c.CloseIdleConnections()
	if _, _, err := c.Get(nil, "https://"+s.Addr()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestClientQueuedTLSHandshakeDeadline(t *testing.T) {
	t.Parallel()

	// The connection dialed for a request that waited for a free one gets the
	// rest of the timeout of that request, so it gives the slot back in time.
	client, peer := net.Pipe()
	defer peer.Close()
	go func() {
		_, _ = io.Copy(io.Discard, peer) // Consume ClientHello without responding.
	}()
	hc := &HostClient{
		Addr:               "localhost:443",
		IsTLS:              true,
		WriteTimeout:       time.Minute,
		MaxConns:           1,
		MaxConnWaitTimeout: time.Minute,
		Dial:               func(string) (net.Conn, error) { return client, nil },
	}
	hc.connsLock.Lock()
	hc.connsCount = 1
	hc.connsLock.Unlock()

	acquired := make(chan error, 1)
	go func() {
		_, err := hc.AcquireConn(100*time.Millisecond, false)
		acquired <- err
	}()
	for i := 0; ; i++ {
		hc.connsLock.Lock()
		queued := hc.connsWait != nil && hc.connsWait.len() > 0
		hc.connsLock.Unlock()
		if queued {
			break
		}
		if i > 1000 {
			t.Fatal("waiter never queued")
		}
		time.Sleep(time.Millisecond)
	}

	hc.decConnsCount() // The busy connection is closed.
	if err := <-acquired; err != ErrTimeout && err != ErrTLSHandshakeTimeout {
		t.Fatalf("unexpected error %v", err)
	}
	for i := 0; hc.ConnsCount() != 0; i++ {
		if i > 2000 {
			t.Fatal("the TLS handshake outlived the request that waited for it")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestClientConfigureClientBufferPools(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &Client{
			ConfigureClient: func(hc *HostClient) error {
				hc.ReadBufferSize = defaultReadBufferSize
				hc.WriteBufferSize = defaultWriteBufferSize
				if hc.IsTLS {
					hc.ReadBufferSize *= 2
				} else {
					hc.WriteBufferSize *= 2
				}
				return nil
			},
		}
		t.Cleanup(func() {
			time.Sleep(time.Second)
			synctest.Wait() // Let both mCleaners exit.
		})
		// Simulate a hit in each shared pool even if the GC drops its contents.
		c.readerPool.New = func() any { return bufio.NewReaderSize(nil, defaultReadBufferSize) }
		c.writerPool.New = func() any { return bufio.NewWriterSize(nil, defaultWriteBufferSize) }

		for _, isTLS := range []bool{false, true} {
			hc, err := c.hostClient([]byte("example.com"), isTLS)
			if err != nil {
				t.Fatal(err)
			}
			atomic.AddInt32(&hc.pendingClientRequests, -1)

			br, bw := hc.AcquireReader(nil), hc.AcquireWriter(nil)
			if br.Size() != hc.ReadBufferSize || bw.Size() != hc.WriteBufferSize {
				t.Errorf("tls=%t: got buffer sizes %d/%d, want %d/%d",
					isTLS, br.Size(), bw.Size(), hc.ReadBufferSize, hc.WriteBufferSize)
			}
			hc.ReleaseReader(br)
			hc.ReleaseWriter(bw)

			if hc.ReadBufferSize == defaultReadBufferSize && hc.clientReaderPool != &c.readerPool {
				t.Error("default-sized reader pool was not shared")
			}
			if hc.WriteBufferSize == defaultWriteBufferSize && hc.clientWriterPool != &c.writerPool {
				t.Error("default-sized writer pool was not shared")
			}
		}
	})
}

func TestClientConfigureClientFailed(t *testing.T) {
	t.Parallel()

	c := &Client{
		ConfigureClient: func(hc *HostClient) error {
			return errors.New("failed to configure")
		},
		Dial: func(addr string) (net.Conn, error) {
			return &singleEchoConn{
				b: []byte("HTTP/1.1 345 OK\r\nContent-Type: foobar\r\n\r\n"),
			}, nil
		},
	}

	req := Request{}
	req.SetRequestURI("http://example.com")

	err := c.Do(&req, &Response{})
	if err == nil {
		t.Fatal("expected error (failed to configure)")
	}

	c.ConfigureClient = nil
	err = c.Do(&req, &Response{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestHostClientMaxConnWaitTimeoutSuccess(t *testing.T) {
	t.Parallel()

	var (
		emptyBodyCount uint8
		ln             = fasthttputil.NewInmemoryListener()
		wg             sync.WaitGroup
	)

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if len(ctx.PostBody()) == 0 {
				emptyBodyCount++
			}
			time.Sleep(5 * time.Millisecond)
			ctx.WriteString("foo") //nolint:errcheck
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "foobar",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxConns:           1,
		MaxConnWaitTimeout: time.Second * 2,
	}

	for range 5 {
		wg.Go(func() {
			req := AcquireRequest()
			req.SetRequestURI("http://foobar/baz")
			req.Header.SetMethod(MethodPost)
			req.SetBodyString("bar")
			resp := AcquireResponse()

			if err := c.Do(req, resp); err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			if resp.StatusCode() != StatusOK {
				t.Errorf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
			}

			body := resp.Body()
			if string(body) != "foo" {
				t.Errorf("unexpected body %q. Expecting %q", body, "abcd")
			}
		})
	}
	wg.Wait()

	if c.connsWait.len() > 0 {
		t.Errorf("connsWait has %v items remaining", c.connsWait.len())
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second * 5)):
		t.Fatalf("timeout")
	}

	if emptyBodyCount > 0 {
		t.Fatalf("at least one request body was empty")
	}
}

func TestHostClientMaxConnWaitTimeoutError(t *testing.T) {
	var (
		emptyBodyCount uint8
		ln             = fasthttputil.NewInmemoryListener()
		wg             sync.WaitGroup
	)

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if len(ctx.PostBody()) == 0 {
				emptyBodyCount++
			}
			time.Sleep(5 * time.Millisecond)
			ctx.WriteString("foo") //nolint:errcheck
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "foobar",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxConns:           1,
		MaxConnWaitTimeout: 10 * time.Millisecond,
	}

	var errNoFreeConnsCount atomic.Uint32
	for range 5 {
		wg.Go(func() {
			req := AcquireRequest()
			req.SetRequestURI("http://foobar/baz")
			req.Header.SetMethod(MethodPost)
			req.SetBodyString("bar")
			resp := AcquireResponse()

			if err := c.Do(req, resp); err != nil {
				if err != ErrNoFreeConns {
					t.Errorf("unexpected error: %v. Expecting %v", err, ErrNoFreeConns)
				}
				errNoFreeConnsCount.Add(1)
			} else {
				if resp.StatusCode() != StatusOK {
					t.Errorf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
				}

				body := resp.Body()
				if string(body) != "foo" {
					t.Errorf("unexpected body %q. Expecting %q", body, "abcd")
				}
			}
		})
	}
	wg.Wait()

	time.Sleep(time.Millisecond * 200)

	// Prevent a race condition with the conns cleaner that might still be running.
	c.connsLock.Lock()
	defer c.connsLock.Unlock()

	if c.connsWait.len() > 0 {
		t.Errorf("connsWait has %v items remaining", c.connsWait.len())
	}
	if count := errNoFreeConnsCount.Load(); count == 0 {
		t.Errorf("unexpected errorCount: %d. Expecting > 0", count)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}

	if emptyBodyCount > 0 {
		t.Fatalf("at least one request body was empty")
	}
}

func TestHostClientMaxConnWaitTimeoutWithEarlierDeadline(t *testing.T) {
	t.Parallel()

	var (
		emptyBodyCount uint8
		ln             = fasthttputil.NewInmemoryListener()
		wg             sync.WaitGroup
		// make deadline reach earlier than conns wait timeout
		sleep              = testTimeout(100 * time.Millisecond)
		timeout            = testTimeout(10 * time.Millisecond)
		maxConnWaitTimeout = testTimeout(50 * time.Millisecond)
	)

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if len(ctx.PostBody()) == 0 {
				emptyBodyCount++
			}
			time.Sleep(sleep)
			ctx.WriteString("foo") //nolint:errcheck
		},
		Logger: &testLogger{}, // Don't print connection closed errors.
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	c := &HostClient{
		Addr: "foobar",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		MaxConns:           1,
		MaxConnWaitTimeout: maxConnWaitTimeout,
	}

	var errTimeoutCount atomic.Uint32
	for range 5 {
		wg.Go(func() {
			req := AcquireRequest()
			req.SetRequestURI("http://foobar/baz")
			req.Header.SetMethod(MethodPost)
			req.SetBodyString("bar")
			resp := AcquireResponse()

			if err := c.DoDeadline(req, resp, time.Now().Add(timeout)); err != nil {
				if err != ErrTimeout {
					t.Errorf("unexpected error: %v. Expecting %v", err, ErrTimeout)
				}
				errTimeoutCount.Add(1)
			} else {
				if resp.StatusCode() != StatusOK {
					t.Errorf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
				}

				body := resp.Body()
				if string(body) != "foo" {
					t.Errorf("unexpected body %q. Expecting %q", body, "abcd")
				}
			}
		})
	}
	wg.Wait()

	c.connsLock.Lock()
	for {
		w := c.connsWait.popFront()
		if w == nil {
			break
		}
		w.mu.Lock()
		if w.err != nil && w.err != ErrTimeout {
			t.Errorf("unexpected error: %v. Expecting %v", w.err, ErrTimeout)
		}
		w.mu.Unlock()
	}
	c.connsLock.Unlock()
	if count := errTimeoutCount.Load(); count == 0 {
		t.Errorf("unexpected errTimeoutCount: %d. Expecting > 0", count)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-serverStopCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout")
	}

	if emptyBodyCount > 0 {
		t.Fatalf("at least one request body was empty")
	}
}

type TransportEmpty struct{}

func (t TransportEmpty) RoundTrip(hc *HostClient, req *Request, res *Response) (retry bool, err error) {
	return false, nil
}

func TestHttpsRequestWithoutParsedURL(t *testing.T) {
	t.Parallel()

	client := HostClient{
		IsTLS:     true,
		Transport: TransportEmpty{},
	}

	req := &Request{}

	req.SetRequestURI("https://foo.com/bar")

	_, err := client.doNonNilReqResp(req, &Response{})
	if err != nil {
		t.Fatal("https requests with IsTLS client must succeed")
	}
}

func TestHostClientErrConnPoolStrategyNotImpl(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	server := &Server{
		Handler: func(ctx *RequestCtx) {},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := server.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()

	client := &HostClient{
		Addr: "foobar",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		ConnPoolStrategy: ConnPoolStrategyType(100),
	}

	req := AcquireRequest()
	req.SetRequestURI("http://foobar/baz")

	if err := client.Do(req, AcquireResponse()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := client.Do(req, &Response{}); err != ErrConnPoolStrategyNotImpl {
		t.Errorf("expected ErrConnPoolStrategyNotImpl error, got %v", err)
	}
	if err := client.Do(req, &Response{}); err != ErrConnPoolStrategyNotImpl {
		t.Errorf("expected ErrConnPoolStrategyNotImpl error, got %v", err)
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAddMissingPort(t *testing.T) {
	t.Parallel()

	type args struct {
		addr  string
		isTLS bool
	}
	tests := []struct {
		name     string
		expected string
		args     args
	}{
		{
			args:     args{addr: "127.1", isTLS: false}, // 127.1 is a short form of 127.0.0.1
			expected: "127.1:80",
		},
		{
			args:     args{addr: "127.0.0.1", isTLS: false},
			expected: "127.0.0.1:80",
		},
		{
			args:     args{addr: "127.0.0.1", isTLS: true},
			expected: "127.0.0.1:443",
		},
		{
			args:     args{addr: "[::1]", isTLS: false},
			expected: "[::1]:80",
		},
		{
			args:     args{addr: "::1", isTLS: false},
			expected: "::1", // keep as is
		},
		{
			args:     args{addr: "[::1]", isTLS: true},
			expected: "[::1]:443",
		},
		{
			args:     args{addr: "127.0.0.1:8080", isTLS: false},
			expected: "127.0.0.1:8080",
		},
		{
			args:     args{addr: "127.0.0.1:8443", isTLS: true},
			expected: "127.0.0.1:8443",
		},
		{
			args:     args{addr: "[::1]:8080", isTLS: false},
			expected: "[::1]:8080",
		},
		{
			args:     args{addr: "[::1]:8443", isTLS: true},
			expected: "[::1]:8443",
		},
		{
			args:     args{addr: "example.com:", isTLS: false}, // an empty port is a missing one
			expected: "example.com:80",
		},
		{
			args:     args{addr: "example.com:", isTLS: true},
			expected: "example.com:443",
		},
		{
			args:     args{addr: "[::1]:", isTLS: false},
			expected: "[::1]:80",
		},
		{
			args:     args{addr: "fe80::", isTLS: false},
			expected: "fe80::", // keep as is
		},
	}
	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			if got := AddMissingPort(tt.args.addr, tt.args.isTLS); got != tt.expected {
				t.Errorf("AddMissingPort() = %v, expected %v", got, tt.expected)
			}
		})
	}
}

type TransportWrapper struct {
	base  RoundTripper
	count *int
	t     *testing.T
}

func (tw *TransportWrapper) RoundTrip(hc *HostClient, req *Request, resp *Response) (bool, error) {
	req.Header.Set("trace-id", "123")
	tw.assertRequestLog(req.String())
	retry, err := tw.transport().RoundTrip(hc, req, resp)
	resp.Header.Set("trace-id", "124")
	tw.assertResponseLog(resp.String())
	*tw.count++
	return retry, err
}

func (tw *TransportWrapper) transport() RoundTripper {
	if tw.base == nil {
		return DefaultTransport
	}
	return tw.base
}

func (tw *TransportWrapper) assertRequestLog(reqLog string) {
	if !strings.Contains(reqLog, "Trace-Id: 123") {
		tw.t.Errorf("request log should contains: %v", "Trace-Id: 123")
	}
}

func (tw *TransportWrapper) assertResponseLog(respLog string) {
	if !strings.Contains(respLog, "Trace-Id: 124") {
		tw.t.Errorf("response log should contains: %v", "Trace-Id: 124")
	}
}

func TestClientTransportEx(t *testing.T) {
	sHTTP := startEchoServer(t, "tcp", "127.0.0.1:")
	defer sHTTP.Stop()

	sHTTPS := startEchoServerTLS(t, "tcp", "127.0.0.1:")
	defer sHTTPS.Stop()

	count := 0
	c := &Client{
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
		ConfigureClient: func(hc *HostClient) error {
			hc.Transport = &TransportWrapper{base: hc.Transport, count: &count, t: t}
			return nil
		},
	}
	// test transport
	const loopCount = 4
	const getCount = 20
	const postCount = 10
	for i := range loopCount {
		addr := "http://" + sHTTP.Addr()
		if i&1 != 0 {
			addr = "https://" + sHTTPS.Addr()
		}
		// test get
		testClientGet(t, c, addr, getCount)
		// test post
		testClientPost(t, c, addr, postCount)
	}
	roundTripCount := loopCount * (getCount + postCount)
	if count != roundTripCount {
		t.Errorf("round trip count should be: %v", roundTripCount)
	}
}

func TestGetRedirectURL(t *testing.T) {
	type args struct {
		baseURL                string
		location               []byte
		disablePathNormalizing bool
	}
	tests := []struct {
		name     string
		expected string
		args     args
	}{
		{
			name: "path normalizing enabled, no special characters in path",
			args: args{
				baseURL:                "http://foo.example.com/abc",
				location:               []byte("http://bar.example.com/def"),
				disablePathNormalizing: false,
			},
			expected: "http://bar.example.com/def",
		},
		{
			name: "path normalizing enabled, special characters in path",
			args: args{
				baseURL:                "http://foo.example.com/abc/*/def",
				location:               []byte("http://bar.example.com/123/*/456"),
				disablePathNormalizing: false,
			},
			expected: "http://bar.example.com/123/%2A/456",
		},
		{
			name: "path normalizing disabled, no special characters in path",
			args: args{
				baseURL:                "http://foo.example.com/abc",
				location:               []byte("http://bar.example.com/def"),
				disablePathNormalizing: true,
			},
			expected: "http://bar.example.com/def",
		},
		{
			name: "path normalizing disabled, special characters in path",
			args: args{
				baseURL:                "http://foo.example.com/abc/*/def",
				location:               []byte("http://bar.example.com/123/*/456"),
				disablePathNormalizing: true,
			},
			expected: "http://bar.example.com/123/*/456",
		},
		{
			name: "path normalizing disabled, escaped directory in a relative redirect",
			args: args{
				baseURL:                "http://foo.example.com/photo%2Dfolder/start",
				location:               []byte("next"),
				disablePathNormalizing: true,
			},
			expected: "http://foo.example.com/photo%2Dfolder/next",
		},
		{
			name: "path normalizing enabled, escaped directory in a relative redirect",
			args: args{
				baseURL:  "http://foo.example.com/photo%2Dfolder/start",
				location: []byte("next"),
			},
			expected: "http://foo.example.com/photo-folder/next",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redirectURI := AcquireURI()
			got, err := getRedirectURL(tt.args.baseURL, nil, tt.args.location, tt.args.disablePathNormalizing, redirectURI)
			ReleaseURI(redirectURI)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.expected {
				t.Errorf("getRedirectURL() = %v, expected %v", got, tt.expected)
			}
		})
	}
}

type clientDoTimeOuter interface {
	DoTimeout(req *Request, resp *Response, timeout time.Duration) error
}

func TestDialTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		client         clientDoTimeOuter
		name           string
		requestTimeout time.Duration
		shouldFailFast bool
	}{
		{
			name: "client should fail after a millisecond due to request timeout",
			client: &Client{
				// should be ignored due to DialTimeout
				Dial: func(addr string) (net.Conn, error) {
					time.Sleep(time.Second)
					return nil, errors.New("timeout")
				},
				// should be used
				DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
					time.Sleep(timeout)
					return nil, errors.New("timeout")
				},
			},
			requestTimeout: time.Millisecond,
			shouldFailFast: true,
		},
		{
			name: "client should fail after a second due to no dial timeout set",
			client: &Client{
				Dial: func(addr string) (net.Conn, error) {
					time.Sleep(time.Second)
					return nil, errors.New("timeout")
				},
			},
			// HostClient.Do returns ErrTimeout without dialing once the deadline passed, so 1ms can
			// expire before Dial on a busy runner. 100ms is still far below the 1s Dial takes.
			requestTimeout: 100 * time.Millisecond,
			shouldFailFast: false,
		},
		{
			name: "host client should fail after a millisecond due to request timeout",
			client: &HostClient{
				// should be ignored due to DialTimeout
				Dial: func(addr string) (net.Conn, error) {
					time.Sleep(time.Second)
					return nil, errors.New("timeout")
				},
				// should be used
				DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
					time.Sleep(timeout)
					return nil, errors.New("timeout")
				},
			},
			requestTimeout: time.Millisecond,
			shouldFailFast: true,
		},
		{
			name: "host client should fail after a second due to no dial timeout set",
			client: &HostClient{
				Dial: func(addr string) (net.Conn, error) {
					time.Sleep(time.Second)
					return nil, errors.New("timeout")
				},
			},
			requestTimeout: 100 * time.Millisecond,
			shouldFailFast: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			err := tt.client.DoTimeout(&Request{}, &Response{}, tt.requestTimeout)
			if err == nil {
				t.Fatal("expected error (timeout)")
			}
			if tt.shouldFailFast {
				if time.Since(start) > time.Second {
					t.Fatalf("expected timeout after a millisecond, got %v after %v", err, time.Since(start))
				}
			} else {
				if time.Since(start) < time.Second {
					t.Fatalf("expected timeout after a second, got %v after %v", err, time.Since(start))
				}
			}
		})
	}
}

func TestClientHeadWithBody(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("HTTP/1.1 200 OK\r\n" + //nolint:errcheck
				"content-type: text/plain\r\n" +
				"transfer-encoding: chunked\r\n\r\n" +
				"24\r\nThis is the data in the first chunk \r\n" +
				"1B\r\nand this is the second one \r\n" +
				"0\r\n\r\n",
			))
		}
	}()

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		ReadTimeout:               time.Millisecond * 200,
		MaxIdemponentCallAttempts: 1,
	}

	req := AcquireRequest()
	req.SetRequestURI("http://127.0.0.1:7070")
	req.Header.SetMethod(MethodHead)

	resp := AcquireResponse()

	err := c.Do(req, resp)
	if err != nil {
		t.Fatal(err)
	}

	// The body is left on the connection, so the second request must use a new one.
	err = c.Do(req, resp)
	if err != nil {
		t.Error(err)
	}
}

func TestRevertPull1233(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}
	t.Parallel()
	const expectedStatus = http.StatusTeapot
	ln, err := net.Listen("tcp", "127.0.0.1:8089")
	defer func() { ln.Close() }()
	if err != nil {
		t.Fatal(err.Error())
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if !strings.Contains(err.Error(), "closed") {
					t.Error(err)
				}
				return
			}
			_, err = conn.Write([]byte("HTTP/1.1 418 Teapot\r\n\r\n"))
			if err != nil {
				t.Error(err)
			}
			err = conn.(*net.TCPConn).SetLinger(0) //nolint:forcetypeassert
			if err != nil {
				t.Error(err)
			}
			conn.Close()
		}
	}()

	reqURL := "http://" + ln.Addr().String()
	reqStrBody := "hello 2323 23323 2323 2323 232323 323 2323 2333333 hello 2323 23323 2323 2323 232323 323 2323 2333333 hello 2323 23323 2323 2323 232323 323 2323 2333333 hello 2323 23323 2323 2323 232323 323 2323 2333333 hello 2323 23323 2323 2323 232323 323 2323 2333333"
	req2 := AcquireRequest()
	resp2 := AcquireResponse()
	defer func() {
		ReleaseRequest(req2)
		ReleaseResponse(resp2)
	}()
	req2.SetRequestURI(reqURL)
	req2.SetBodyStream(F{strings.NewReader(reqStrBody)}, -1)
	cli2 := Client{}
	err = cli2.Do(req2, resp2)
	if !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("expected error %v or %v, but got nil", syscall.EPIPE, syscall.ECONNRESET)
	}
	if expectedStatus == resp2.StatusCode() {
		t.Errorf("Not Expected status code %d", resp2.StatusCode())
	}
}

type F struct {
	*strings.Reader
}

func (f F) Read(p []byte) (n int, err error) {
	if len(p) > 10 {
		p = p[:10]
	}
	// Ensure that subsequent segments can see the RST packet caused by sending previous
	// segments to a closed connection.
	time.Sleep(500 * time.Microsecond)
	return f.Reader.Read(p)
}

func TestTCPDialerFlushDNSCache(t *testing.T) {
	resolver := &testResolver{
		lookupCountByHost: make(map[string]int),
		resolver:          net.DefaultResolver,
	}

	dialer := &TCPDialer{
		DNSCacheDuration: 30 * time.Minute, // Long cache
		Resolver:         resolver,
	}

	// First dial - should trigger DNS lookup
	conn1, err := dialer.DialTimeout("httpbin.org:80", 5*time.Second)
	if err != nil {
		t.Skip("Dial failed:", err)
	}
	conn1.Close()

	if resolver.lookupCountByHost["httpbin.org"] != 1 {
		t.Errorf("Expected 1 DNS lookup after first dial, got %d", resolver.lookupCountByHost["httpbin.org"])
	}

	// Second dial - should use cache (no new DNS lookup)
	conn2, err := dialer.DialTimeout("httpbin.org:80", 5*time.Second)
	if err != nil {
		t.Skip("Second dial failed:", err)
	}
	conn2.Close()

	if resolver.lookupCountByHost["httpbin.org"] != 1 {
		t.Errorf("Expected 1 DNS lookup after cached dial, got %d", resolver.lookupCountByHost["httpbin.org"])
	}

	// Flush cache - should clear all entries
	dialer.FlushDNSCache()

	// Third dial - should trigger new DNS lookup since cache was flushed
	conn3, err := dialer.DialTimeout("httpbin.org:80", 5*time.Second)
	if err != nil {
		t.Skip("Third dial failed:", err)
	}
	conn3.Close()

	if resolver.lookupCountByHost["httpbin.org"] != 2 {
		t.Errorf("Expected 2 DNS lookups after cache flush, got %d", resolver.lookupCountByHost["httpbin.org"])
	}
}

func TestTCPDialerDNSCleanerStopsAndRestarts(t *testing.T) {
	interval := atomic.LoadInt64(&tcpAddrsCleanInterval)
	atomic.StoreInt64(&tcpAddrsCleanInterval, int64(time.Millisecond))
	defer func() {
		atomic.StoreInt64(&tcpAddrsCleanInterval, interval)
	}()

	dialer := &TCPDialer{
		DNSCacheDuration: time.Hour,
		Resolver: &staticResolver{
			addrs: []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}},
		},
	}

	dialForDNSCache(t, dialer)
	waitForTCPDialerCleanerState(t, dialer, true)

	dialer.FlushDNSCache()
	waitForTCPDialerCleanerState(t, dialer, false)

	dialForDNSCache(t, dialer)
	waitForTCPDialerCleanerState(t, dialer, true)

	dialer.FlushDNSCache()
	waitForTCPDialerCleanerState(t, dialer, false)
}

func TestTCPDialerDNSCacheDualStack(t *testing.T) {
	t.Parallel()

	dialer := &TCPDialer{
		DNSCacheDuration: time.Hour,
		Resolver: &staticResolver{
			addrs: []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}, {IP: net.IPv6loopback}},
		},
	}
	deadline := time.Now().Add(time.Second)

	// Dial keeps the IPv4 addresses only. DialDualStack must not get them
	// from the cache, or the IPv6 address stays out of its reach.
	for _, dualStack := range []bool{false, true, false, true} {
		addrs, _, err := dialer.getTCPAddrs("example.com:80", dualStack, deadline)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := 1
		if dualStack {
			expected = 2
		}
		if len(addrs) != expected {
			t.Fatalf("unexpected addresses %v with dualStack=%v. Expecting %d", addrs, dualStack, expected)
		}
	}
}

func TestTCPDialerUnresponsiveAddress(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Nothing answers on 192.0.2.1, an address reserved for documentation.
	dialer := &TCPDialer{Resolver: &staticResolver{
		addrs: []net.IPAddr{{IP: net.IPv4(192, 0, 2, 1)}, {IP: net.IPv4(127, 0, 0, 1)}},
	}}

	// The addresses take turns being the first one, so one of these dials
	// starts with the address that doesn't answer.
	for range 2 {
		conn, err := dialer.DialTimeout("example.com:"+port, 4*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		conn.Close()
	}
}

func TestTCPDialerAddrDeadline(t *testing.T) {
	t.Parallel()

	now := time.Now()
	for _, tc := range []struct {
		timeLeft  time.Duration
		addrsLeft uint32
		want      time.Duration
	}{
		{timeLeft: 10 * time.Second, addrsLeft: 1, want: 10 * time.Second},
		{timeLeft: 10 * time.Second, addrsLeft: 2, want: 5 * time.Second},
		{timeLeft: 3 * time.Second, addrsLeft: 2, want: 2 * time.Second},
		{timeLeft: time.Second, addrsLeft: 2, want: time.Second},
		{timeLeft: -time.Second, addrsLeft: 2, want: -time.Second},
	} {
		if got := addrDeadline(now, now.Add(tc.timeLeft), tc.addrsLeft).Sub(now); got != tc.want {
			t.Errorf("unexpected share %v of %v with %d addresses left. Expecting %v", got, tc.timeLeft, tc.addrsLeft, tc.want)
		}
	}
}

func TestTCPDialerDNSLookupTimeout(t *testing.T) {
	t.Parallel()

	dialer := &TCPDialer{Resolver: blockingResolver{}}
	for name, dial := range map[string]DialFuncWithTimeout{
		"DialTimeout":          dialer.DialTimeout,
		"DialDualStackTimeout": dialer.DialDualStackTimeout,
	} {
		conn, err := dial("example.com:80", 20*time.Millisecond)
		if conn != nil {
			conn.Close()
			t.Fatalf("%s: unexpected connection", name)
		}
		if !errors.Is(err, ErrDialTimeout) {
			t.Fatalf("%s: unexpected error %v. Expecting %v", name, err, ErrDialTimeout)
		}
		dialErr, ok := errors.AsType[*ErrDialWithUpstream](err)
		if !ok || dialErr.Upstream != "example.com:80" {
			t.Fatalf("%s: the error doesn't name the upstream: %v", name, err)
		}
		if dnsErr, ok := errors.AsType[*net.DNSError](err); !ok || !dnsErr.IsTimeout {
			t.Fatalf("%s: the lookup error is lost: %v", name, err)
		}
	}
}

func TestTCPDialerDNSLookupError(t *testing.T) {
	t.Parallel()

	// A lookup that fails before the deadline keeps its own error.
	lookupErr := &net.DNSError{Err: "no such host", Name: "example.com", IsNotFound: true}
	dialer := &TCPDialer{Resolver: failingResolver{err: lookupErr}}
	_, err := dialer.DialTimeout("example.com:80", time.Minute)
	if err != error(lookupErr) {
		t.Fatalf("unexpected error %v. Expecting %v", err, lookupErr)
	}
}

func TestTCPDialerConnectTimeout(t *testing.T) {
	t.Parallel()

	// Nothing answers on 192.0.2.1, an address reserved for documentation.
	dialer := &TCPDialer{Resolver: &staticResolver{addrs: []net.IPAddr{{IP: net.IPv4(192, 0, 2, 1)}}}}

	// The socket and the context time out at the same moment. Dial many times,
	// as either of them can be first.
	errs := make(chan error, 200)
	for range cap(errs) {
		go func() {
			conn, err := dialer.DialTimeout("example.com:80", 50*time.Millisecond)
			if err == nil {
				conn.Close()
			}
			errs <- err
		}()
	}
	for range cap(errs) {
		err := <-errs
		// ErrDialTimeout is not a net.Error. Other errors are fine, as the
		// network may refuse to route the address.
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			t.Fatalf("unexpected error %v. Expecting %v", err, ErrDialTimeout)
		}
	}
}

func TestTCPDialerKeepAlive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer ln.Close()

	ch := make(chan struct{})
	go func() {
		defer close(ch)
		conn, err := ln.Accept()
		if err == nil {
			conn.Close()
		}
	}()

	dialer := &TCPDialer{
		KeepAlive: 5 * time.Second,
	}

	conn, err := dialer.Dial(ln.Addr().String())
	if err != nil {
		t.Fatalf("unexpected error dialing with KeepAlive: %v", err)
	}
	defer conn.Close()

	<-ch

	// Test with negative KeepAlive (disabled)
	ch2 := make(chan struct{})
	go func() {
		defer close(ch2)
		conn, err := ln.Accept()
		if err == nil {
			conn.Close()
		}
	}()

	dialerDisabled := &TCPDialer{
		KeepAlive: -1,
	}

	conn2, err := dialerDisabled.DialTimeout(ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error dialing with disabled KeepAlive: %v", err)
	}
	defer conn2.Close()

	<-ch2
}

func dialForDNSCache(t *testing.T, dialer *TCPDialer) {
	t.Helper()

	conn, err := dialer.DialTimeout("example.com:1", 50*time.Millisecond)
	if conn != nil {
		conn.Close()
	}
	if err == nil {
		return
	}

	if _, ok := errors.AsType[*ErrDialWithUpstream](err); !ok {
		t.Fatalf("unexpected dial error: %v", err)
	}
}

func waitForTCPDialerCleanerState(t *testing.T, dialer *TCPDialer, running bool) {
	t.Helper()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		isRunning := dialer.cleanerRunning.Load()
		if isRunning == running {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("unexpected TCPDialer cleaner state: running=%v, want %v", dialer.cleanerRunning.Load(), running)
}

type staticResolver struct {
	addrs []net.IPAddr
}

func (r *staticResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return r.addrs, nil
}

// blockingResolver never answers, like a DNS server that can't be reached.
type blockingResolver struct{}

func (blockingResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	<-ctx.Done()
	return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
}

type failingResolver struct {
	err error
}

func (r failingResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return nil, r.err
}

// Simple test resolver that implements the Resolver interface.
type testResolver struct {
	resolver          *net.Resolver
	lookupCountByHost map[string]int
}

func (r *testResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	r.lookupCountByHost[host]++
	return r.resolver.LookupIPAddr(ctx, host)
}

type TransportMock struct {
	wrapperFunc func(hc *HostClient, req *Request, resp *Response) (retry bool, err error)
}

func (t *TransportMock) RoundTrip(hc *HostClient, req *Request, resp *Response) (retry bool, err error) {
	return t.wrapperFunc(hc, req, resp)
}

func TestHostClientLastUseTime(t *testing.T) {
	t.Parallel()

	c := &HostClient{
		Addr: "example.com",
		Transport: &TransportMock{wrapperFunc: func(_ *HostClient, _ *Request, resp *Response) (bool, error) {
			resp.SetStatusCode(StatusOK)
			return false, nil
		}},
	}
	// A time far from now must be replaced by the time of the next request,
	// and that time kept by the requests after it.
	atomic.StoreUint32(&c.lastUseTime, ^uint32(0))
	for range 3 {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/")
		if err := c.Do(&req, &resp); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(c.LastUseTime()); d < 0 || d > time.Minute {
			t.Fatalf("LastUseTime is %v, %v from now", c.LastUseTime(), d)
		}
	}
}

func TestClientRetryIfErrUpstream(t *testing.T) {
	t.Parallel()
	upstreamErr := errors.New("upstream error")

	t.Run("upstream known", func(t *testing.T) {
		retryIfErrCalled := false
		c := &Client{
			Transport: &TransportMock{
				wrapperFunc: func(hc *HostClient, req *Request, resp *Response) (retry bool, err error) {
					resp.raddr = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
					return true, upstreamErr
				},
			},
			RetryIfErrUpstream: func(request *Request, attempts int, err error, upstream string) (resetTimeout bool, retry bool) {
				retryIfErrCalled = true
				if upstream != "127.0.0.1:8080" {
					t.Errorf("expected upstream to be 127.0.0.1:8080, got %s", upstream)
				}

				return false, false
			},
		}
		req := AcquireRequest()
		res := AcquireResponse()

		req.SetRequestURI("http://example.com")

		err := c.Do(req, res)
		if !errors.Is(err, upstreamErr) {
			t.Fatal(err)
		}
		if !retryIfErrCalled {
			t.Fatal("RetryIfErrUpstream should be called")
		}
	})

	t.Run("no upstream", func(t *testing.T) {
		retryIfErrCalled := false
		c := &Client{
			Transport: &TransportMock{
				wrapperFunc: func(hc *HostClient, req *Request, resp *Response) (retry bool, err error) {
					return true, upstreamErr
				},
			},
			RetryIfErrUpstream: func(request *Request, attempts int, err error, upstream string) (resetTimeout bool, retry bool) {
				retryIfErrCalled = true
				if upstream != "" {
					t.Errorf("expected upstream to be empty, got %s", upstream)
				}

				return false, false
			},
		}
		req := AcquireRequest()
		res := AcquireResponse()

		req.SetRequestURI("http://example.com")

		err := c.Do(req, res)
		if !errors.Is(err, upstreamErr) {
			t.Fatal(err)
		}
		if !retryIfErrCalled {
			t.Fatal("RetryIfErrUpstream should be called")
		}
	})

	t.Run("nil response", func(t *testing.T) {
		retryIfErrCalled := false
		c := &Client{
			Transport: &TransportMock{
				wrapperFunc: func(_ *HostClient, _ *Request, _ *Response) (bool, error) {
					return true, upstreamErr
				},
			},
			RetryIfErrUpstream: func(_ *Request, _ int, _ error, upstream string) (bool, bool) {
				retryIfErrCalled = true
				if upstream != "" {
					t.Errorf("expected upstream to be empty, got %s", upstream)
				}
				return false, false
			},
		}
		var req Request
		req.SetRequestURI("http://example.com")

		if err := c.Do(&req, nil); !errors.Is(err, upstreamErr) {
			t.Fatalf("unexpected error: %v", err)
		}
		if !retryIfErrCalled {
			t.Fatal("RetryIfErrUpstream should be called")
		}
	})
}

func TestHostClientFailedDialDoesNotStartConnsCleaner(t *testing.T) {
	cleanerRunAtDial := make(chan bool, 1)
	var c *HostClient
	c = &HostClient{
		Addr:                "example.com:80",
		MaxIdleConnDuration: time.Hour,
		Dial: func(string) (net.Conn, error) {
			c.connsLock.Lock()
			cleanerRunAtDial <- c.connsCleanerRun
			c.connsLock.Unlock()
			return nil, errors.New("dial failed")
		},
	}

	if _, err := c.AcquireConn(0, false); err == nil {
		t.Fatal("expected dial to fail")
	}

	select {
	case cleanerRun := <-cleanerRunAtDial:
		if cleanerRun {
			t.Fatal("conns cleaner started before dial while its slot was reserved")
		}
	default:
		t.Fatal("dial did not inspect cleaner state")
	}

	c.connsLock.Lock()
	connsCount := c.connsCount
	c.connsLock.Unlock()
	if connsCount != 0 {
		t.Fatalf("unexpected connection count after failed dial: %d", connsCount)
	}
}

func TestHostClientQueueForIdleFailedDialDoesNotStartConnsCleaner(t *testing.T) {
	cleanerRunAtDial := make(chan bool, 1)
	var c *HostClient
	c = &HostClient{
		Addr:                "example.com:80",
		MaxConns:            1,
		MaxConnWaitTimeout:  time.Second,
		MaxIdleConnDuration: time.Hour,
		Dial: func(string) (net.Conn, error) {
			c.connsLock.Lock()
			cleanerRunAtDial <- c.connsCleanerRun
			c.connsLock.Unlock()
			return nil, errors.New("dial failed")
		},
	}
	w := &wantConn{ready: make(chan struct{}, 1)}
	c.queueForIdle(w, false)

	select {
	case <-w.ready:
		if w.err == nil {
			t.Fatal("expected queued dial to fail")
		}
	case <-time.After(time.Second):
		t.Fatal("queued dial did not return")
	}
	select {
	case cleanerRun := <-cleanerRunAtDial:
		if cleanerRun {
			t.Fatal("conns cleaner started before the queued dial while its slot was reserved")
		}
	case <-time.After(time.Second):
		t.Fatal("queued dial did not inspect cleaner state")
	}

	deadline := time.Now().Add(time.Second)
	for {
		c.connsLock.Lock()
		connsCount := c.connsCount
		c.connsLock.Unlock()
		if connsCount == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed queued dial left connsCount=%d", connsCount)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHostClientConcurrentDialFailureStillStartsConnsCleaner(t *testing.T) {
	firstDialStarted := make(chan struct{})
	allowFirstDial := make(chan struct{})
	var dialCount atomic.Int32
	c := &HostClient{
		Addr:                "example.com:80",
		ConnPoolStrategy:    LIFO,
		MaxIdleConnDuration: 10 * time.Millisecond,
		Dial: func(string) (net.Conn, error) {
			if dialCount.Add(1) == 1 {
				close(firstDialStarted)
				<-allowFirstDial
				return nil, errors.New("first dial failed")
			}

			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		},
	}
	t.Cleanup(c.CloseIdleConnections)

	type result struct {
		conn *clientConn
		err  error
	}
	firstResult := make(chan result, 1)
	go func() {
		conn, err := c.AcquireConn(0, false)
		firstResult <- result{conn: conn, err: err}
	}()
	select {
	case <-firstDialStarted:
	case <-time.After(time.Second):
		t.Fatal("first dial did not start")
	}

	secondResult := make(chan result, 1)
	go func() {
		conn, err := c.AcquireConn(0, false)
		secondResult <- result{conn: conn, err: err}
	}()
	var second result
	select {
	case second = <-secondResult:
	case <-time.After(time.Second):
		t.Fatal("second dial did not complete")
	}
	if second.err != nil {
		t.Fatalf("second dial failed: %v", second.err)
	}

	close(allowFirstDial)
	select {
	case first := <-firstResult:
		if first.err == nil {
			t.Fatal("expected first dial to fail")
		}
	case <-time.After(time.Second):
		t.Fatal("first dial did not return")
	}

	c.connsLock.Lock()
	cleanerRun := c.connsCleanerRun
	c.connsLock.Unlock()
	if cleanerRun {
		t.Fatal("conns cleaner started before the successful connection became idle")
	}

	c.ReleaseConn(second.conn)
	deadline := time.Now().Add(time.Second)
	for {
		c.connsLock.Lock()
		idle, count, cleanerRun := len(c.conns), c.connsCount, c.connsCleanerRun
		c.connsLock.Unlock()
		if idle == 0 && count == 0 && !cleanerRun {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle=%d count=%d cleanerRun=%t: cleaner did not close the idle connection", idle, count, cleanerRun)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHostClientQueueForIdleRechecksIdle(t *testing.T) {
	c := &HostClient{
		ConnPoolStrategy:   LIFO,
		MaxConns:           1,
		MaxConnWaitTimeout: time.Second,
		connsCount:         1,
	}
	cc := &clientConn{}
	c.ReleaseConn(cc)

	w := &wantConn{ready: make(chan struct{}, 1)}
	c.queueForIdle(w, false)

	select {
	case <-w.ready:
		if w.conn != cc || w.err != nil {
			t.Fatalf("unexpected waiter result: conn=%p err=%v", w.conn, w.err)
		}
	default:
		t.Fatal("waiter was not given an idle connection")
	}
}

func TestHostClientQueueForIdleRechecksCapacity(t *testing.T) {
	c := &HostClient{
		Addr: "example.com:80",
		Dial: func(string) (net.Conn, error) {
			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		},
		ConnPoolStrategy:   LIFO,
		MaxConns:           1,
		MaxConnWaitTimeout: time.Second,
		connsCount:         1,
	}

	// The last connection is closed after AcquireConn checked the pool and the
	// connection count, but before the waiter is registered: its slot is freed
	// without returning an idle connection to the pool.
	c.decConnsCount()

	w := &wantConn{ready: make(chan struct{}, 1)}
	c.queueForIdle(w, false)

	select {
	case <-w.ready:
		if w.err != nil {
			t.Fatalf("unexpected waiter error: %v", w.err)
		}
		if w.conn == nil {
			t.Fatal("waiter was not given a replacement connection")
		}
		c.CloseConn(w.conn)
	case <-time.After(time.Second):
		t.Fatalf("waiter timed out with connsCount=%d: released capacity was not rechecked", c.ConnsCount())
	}
}

func TestHostClientQueueForIdleCanceledConnectionClose(t *testing.T) {
	for _, connectionClose := range []bool{false, true} {
		for _, cancelBeforeDial := range []bool{true, false} {
			name := fmt.Sprintf("connectionClose=%t/", connectionClose)
			if cancelBeforeDial {
				name += "before_dial_completes"
			} else {
				name += "after_delivery"
			}
			t.Run(name, func(t *testing.T) {
				conn, peer := net.Pipe()
				t.Cleanup(func() { conn.Close() })
				t.Cleanup(func() { peer.Close() })
				// net.Pipe refuses a deadline once the client has closed its end.
				if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				dialStarted := make(chan struct{})
				allowDial := make(chan struct{})
				unblockDial := sync.OnceFunc(func() { close(allowDial) })
				t.Cleanup(unblockDial)
				c := &HostClient{
					Addr: "example.com:80",
					Dial: func(string) (net.Conn, error) {
						close(dialStarted)
						<-allowDial
						return conn, nil
					},
					MaxConns:            1,
					MaxConnWaitTimeout:  time.Second,
					MaxIdleConnDuration: 10 * time.Millisecond,
				}
				t.Cleanup(c.CloseIdleConnections)
				w := &wantConn{ready: make(chan struct{}, 1)}
				c.queueForIdle(w, connectionClose)
				select {
				case <-dialStarted:
				case <-time.After(3 * time.Second):
					t.Fatal("replacement dial did not start")
				}
				if cancelBeforeDial {
					w.cancel(c, ErrTimeout)
					unblockDial()
				} else {
					unblockDial()
					select {
					case <-w.ready:
					case <-time.After(3 * time.Second):
						t.Fatal("replacement connection was not delivered")
					}
					if w.conn == nil || w.err != nil {
						t.Fatalf("unexpected waiter result: conn=%p err=%v", w.conn, w.err)
					}
					w.cancel(c, ErrTimeout)
				}
				var b [1]byte
				if _, err := peer.Read(b[:]); err != io.EOF {
					t.Fatalf("idle connection was not closed: %v", err)
				}
				deadline := time.Now().Add(3 * time.Second)
				for {
					c.connsLock.Lock()
					idle, count, cleanerRun := len(c.conns), c.connsCount, c.connsCleanerRun
					c.connsLock.Unlock()
					if idle == 0 && count == 0 && !cleanerRun {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("idle=%d count=%d cleanerRun=%t: cleaner did not exit", idle, count, cleanerRun)
					}
					time.Sleep(time.Millisecond)
				}
			})
		}
	}
}

func TestHostClientQueueForIdleRestartsCleaner(t *testing.T) {
	c := &HostClient{
		Addr: "example.com:80",
		Dial: func(string) (net.Conn, error) {
			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		},
		ConnPoolStrategy:    LIFO,
		MaxConns:            1,
		MaxConnWaitTimeout:  time.Second,
		MaxIdleConnDuration: 50 * time.Millisecond,
		connsCount:          1,
	}

	// The last connection closes after AcquireConn checked the pool and the
	// connection count. The cleaner has exited by the time the replacement slot
	// is reserved, so the cleaner must restart when that connection becomes idle.
	c.decConnsCount()

	w := &wantConn{ready: make(chan struct{}, 1)}
	c.queueForIdle(w, false)

	select {
	case <-w.ready:
	case <-time.After(time.Second):
		t.Fatal("waiter was not given a replacement connection")
	}
	if w.err != nil {
		t.Fatalf("unexpected waiter error: %v", w.err)
	}
	c.connsLock.Lock()
	cleanerRun := c.connsCleanerRun
	c.connsLock.Unlock()
	if cleanerRun {
		t.Fatal("conns cleaner started before the replacement connection became idle")
	}

	// Once the replacement connection is returned to the pool, the cleaner
	// closes it after MaxIdleConnDuration and exits.
	c.ReleaseConn(w.conn)

	deadline := time.Now().Add(3 * time.Second)
	for {
		c.connsLock.Lock()
		idle := len(c.conns)
		count := c.connsCount
		cleanerRun := c.connsCleanerRun
		c.connsLock.Unlock()
		if idle == 0 && count == 0 && !cleanerRun {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle=%d count=%d cleanerRun=%t: the idle connection was never closed by the conns cleaner", idle, count, cleanerRun)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHostClientTransferDialRestartsCleaner(t *testing.T) {
	var dials atomic.Int32
	dialStarted := make(chan struct{})
	allowDial := make(chan struct{})
	releaseDial := sync.OnceFunc(func() { close(allowDial) })
	t.Cleanup(releaseDial)
	c := &HostClient{
		Addr: "example.com:80",
		Dial: func(string) (net.Conn, error) {
			conn, peer := net.Pipe()
			peer.Close()
			if dials.Add(1) == 2 {
				close(dialStarted)
				<-allowDial
			}
			return conn, nil
		},
		ConnPoolStrategy:    LIFO,
		MaxConns:            1,
		MaxConnWaitTimeout:  250 * time.Millisecond,
		MaxIdleConnDuration: 50 * time.Millisecond,
	}

	// A Connection: close request takes the only slot. As in AcquireConn, no
	// conns cleaner is started for it.
	cc1, err := c.AcquireConn(0, true)
	if err != nil {
		t.Fatal(err)
	}

	acquireDone := make(chan error, 1)
	go func() {
		_, err := c.AcquireConn(0, false)
		acquireDone <- err
	}()

	// Wait until the second request is queued as a waiter.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c.connsLock.Lock()
		queued := c.connsWait != nil && c.connsWait.len() > 0
		c.connsLock.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter was not queued")
		}
		time.Sleep(time.Millisecond)
	}

	// The first connection closes; decConnsCount transfers its slot to the
	// waiter with a replacement dial.
	c.CloseConn(cc1)

	select {
	case <-dialStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("replacement dial did not start")
	}

	// The waiter times out and cancels while the replacement dial is pending.
	select {
	case err := <-acquireDone:
		if err == nil {
			t.Fatal("expected the waiter to time out")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiter did not time out")
	}

	// The replacement dial completes; delivery fails and the connection is
	// returned to the pool. The cleaner must close it once idle.
	releaseDial()

	deadline = time.Now().Add(3 * time.Second)
	for {
		c.connsLock.Lock()
		idle, count, cleanerRun := len(c.conns), c.connsCount, c.connsCleanerRun
		c.connsLock.Unlock()
		if idle == 0 && count == 0 && !cleanerRun {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle=%d count=%d cleanerRun=%t: pooled connection was never closed", idle, count, cleanerRun)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSetMaxConnsWakesQueuedWaiters(t *testing.T) {
	t.Parallel()

	dialed := make(chan net.Conn, 4)
	hc := &HostClient{
		Addr:               "example.com:80",
		MaxConns:           1,
		MaxConnWaitTimeout: 5 * time.Second,
		Dial: func(string) (net.Conn, error) {
			left, right := net.Pipe()
			dialed <- right
			return left, nil
		},
	}
	hc.connsLock.Lock()
	hc.connsCount = 1
	hc.connsLock.Unlock()

	acquired := make(chan error, 1)
	go func() {
		_, err := hc.AcquireConn(0, false)
		acquired <- err
	}()
	for i := 0; ; i++ {
		hc.connsLock.Lock()
		queued := hc.connsWait != nil && hc.connsWait.len() > 0
		hc.connsLock.Unlock()
		if queued {
			break
		}
		if i > 1000 {
			t.Fatal("waiter never queued")
		}
		time.Sleep(time.Millisecond)
	}

	hc.SetMaxConns(2)
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("queued acquire error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("SetMaxConns() didn't wake the queued waiter")
	}
	if got := hc.ConnsCount(); got != 2 {
		t.Fatalf("ConnsCount() = %d, want 2", got)
	}
}

func TestReleasedConnsConvergeAfterMaxConnsShrink(t *testing.T) {
	t.Parallel()

	hc := &HostClient{
		Addr:               "example.com:80",
		MaxConns:           2,
		MaxConnWaitTimeout: 5 * time.Second,
	}
	hc.connsLock.Lock()
	hc.connsCount = 2
	hc.connsLock.Unlock()

	hc.SetMaxConns(1)
	hc.decConnsCount()
	if got := hc.ConnsCount(); got != 1 {
		t.Fatalf("ConnsCount() after shrink = %d, want the retired slot gone", got)
	}
	hc.decConnsCount()
	if got := hc.ConnsCount(); got != 0 {
		t.Fatalf("ConnsCount() = %d, want 0", got)
	}
}

func TestHostClientReleaseConnClearsDeadlines(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}
	defer ln.Close()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.WriteString("ok") //nolint:errcheck
		},
	}
	go s.Serve(ln) //nolint:errcheck

	c := &HostClient{
		Addr: ln.Addr().String(),
		// A retry would hide the failure by dialing a new connection.
		MaxIdemponentCallAttempts: 1,
	}

	req := AcquireRequest()
	resp := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(resp)
	req.SetRequestURI("http://" + ln.Addr().String() + "/")

	// Leave an idle connection behind that has no deadlines set.
	if err := c.Do(req, resp); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Set an already expired deadline on it through the public API.
	cc, err := c.AcquireConn(0, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := cc.Conn().SetDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c.ReleaseConn(cc)

	// The next request must clear that deadline before using the connection.
	if err := c.Do(req, resp); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body := resp.Body(); string(body) != "ok" {
		t.Fatalf("unexpected body %q. Expecting %q", body, "ok")
	}
}

func TestHostClientPreservesNoDefaultContentType(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Suppress net/http's automatic content-type detection.
		w.Header()[HeaderContentType] = nil
		if r.URL.Path == "/explicit" {
			w.Header().Set(HeaderContentType, "application/example")
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	client := &HostClient{Addr: strings.TrimPrefix(srv.URL, "http://")}
	defer client.CloseIdleConnections()

	for _, noDefault := range []bool{false, true} {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("noDefault=%v/explicit=%v", noDefault, explicit), func(t *testing.T) {
				var req Request
				var resp Response
				req.SetRequestURI(srv.URL)
				if explicit {
					req.SetRequestURI(srv.URL + "/explicit")
				}
				resp.Header.SetNoDefaultContentType(noDefault)
				for range 2 {
					if err := client.Do(&req, &resp); err != nil {
						t.Fatal(err)
					}
					if resp.Header.noDefaultContentType != noDefault {
						t.Errorf("unexpected noDefaultContentType %v. Expecting %v", resp.Header.noDefaultContentType, noDefault)
					}
					var want []byte
					if explicit {
						want = []byte("application/example")
					} else if !noDefault {
						want = defaultContentType
					}
					if got := resp.Header.ContentType(); !bytes.Equal(got, want) {
						t.Errorf("unexpected Content-Type %q. Expecting %q", got, want)
					}
				}
			})
		}
	}
}

func TestReleaseKeepBodyBuffer(t *testing.T) {
	t.Parallel()

	req := AcquireRequest()
	req.KeepBodyBuffer = true
	req.SetBodyString("test request")
	ReleaseRequest(req)

	req2 := AcquireRequest()
	defer ReleaseRequest(req2)
	if req2.KeepBodyBuffer {
		t.Fatalf("expected AcquireRequest to return request with KeepBodyBuffer=false")
	}

	resp := AcquireResponse()
	resp.KeepBodyBuffer = true
	resp.SetBodyString("test response")
	ReleaseResponse(resp)

	resp2 := AcquireResponse()
	defer ReleaseResponse(resp2)
	if resp2.KeepBodyBuffer {
		t.Fatalf("expected AcquireResponse to return response with KeepBodyBuffer=false")
	}
}

func TestClientDoKeepBodyBuffer(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("response payload from server"))
	}))
	t.Cleanup(server.Close)

	var client Client
	t.Cleanup(client.CloseIdleConnections)

	resp := AcquireResponse()
	defer ReleaseResponse(resp)
	resp.KeepBodyBuffer = true

	var req Request
	req.SetRequestURI(server.URL)

	if err := client.Do(&req, resp); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if string(resp.Body()) != "response payload from server" {
		t.Fatalf("unexpected response: %q", resp.Body())
	}
	buf := resp.body
	if buf == nil {
		t.Fatalf("expected non-nil resp.body")
	}

	if err := client.Do(&req, resp); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if string(resp.Body()) != "response payload from server" {
		t.Fatalf("unexpected response: %q", resp.Body())
	}
	if resp.body != buf {
		t.Fatalf("expected resp.body to be reused across requests")
	}
}

func TestClientHostClientPinsPendingRequests(t *testing.T) {
	t.Parallel()

	for _, isTLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%t", isTLS), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				c := &Client{
					MaxIdleConnDuration: time.Second,
				}
				host := []byte("example.com")
				hostMap := func() map[string]*HostClient {
					if isTLS {
						return c.ms
					}
					return c.m
				}

				// Creation path must pin pendingClientRequests before mCleaner can evict hc.
				hc1, err := c.hostClient(host, isTLS)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				t.Cleanup(func() {
					atomic.StoreInt32(&hc1.pendingClientRequests, 0)
					time.Sleep(2 * time.Second)
					synctest.Wait()
				})
				if got := atomic.LoadInt32(&hc1.pendingClientRequests); got != 1 {
					t.Fatalf("unexpected pendingClientRequests after create: got %d, want 1", got)
				}

				time.Sleep(2 * time.Second)
				synctest.Wait()

				c.mLock.RLock()
				pinned := hostMap()[string(host)]
				c.mLock.RUnlock()
				if pinned != hc1 {
					t.Fatalf("mCleaner evicted active HostClient while request was pending")
				}

				// RLock fast path must also increment pendingClientRequests under mLock.
				hc2, err := c.hostClient(host, isTLS)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if hc2 != hc1 {
					t.Fatalf("expected cached HostClient to be reused")
				}
				if got := atomic.LoadInt32(&hc1.pendingClientRequests); got != 2 {
					t.Fatalf("unexpected pendingClientRequests after cache hit: got %d, want 2", got)
				}

				// Concurrent callers racing on hostClient must all share and pin hc1.
				const concurrent = 8
				var wg sync.WaitGroup
				for range concurrent {
					wg.Go(func() {
						hc, err := c.hostClient(host, isTLS)
						if err != nil {
							t.Errorf("unexpected error: %v", err)
							return
						}
						if hc != hc1 {
							t.Errorf("expected shared HostClient")
						}
					})
				}
				wg.Wait()
				if got := atomic.LoadInt32(&hc1.pendingClientRequests); got != 2+concurrent {
					t.Fatalf("unexpected pendingClientRequests after concurrent hits: got %d, want %d", got, 2+concurrent)
				}

				// Releasing all but one request keeps hc1 pinned; releasing the last lets mCleaner evict and exit.
				atomic.AddInt32(&hc1.pendingClientRequests, -(1 + concurrent))
				time.Sleep(2 * time.Second)
				synctest.Wait()

				c.mLock.RLock()
				stillPinned := hostMap()[string(host)]
				c.mLock.RUnlock()
				if stillPinned != hc1 {
					t.Fatalf("mCleaner evicted HostClient with 1 pending request remaining")
				}

				atomic.AddInt32(&hc1.pendingClientRequests, -1)
				time.Sleep(2 * time.Second)
				synctest.Wait()

				c.mLock.RLock()
				evicted := hostMap()[string(host)]
				c.mLock.RUnlock()
				if evicted != nil {
					t.Fatalf("expected mCleaner to evict idle HostClient once pending requests reached 0")
				}
			})
		})
	}
}

func TestClientDoContext(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			path := string(ctx.Path())
			switch path {
			case "/fast":
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("fast response")
			case "/slow":
				time.Sleep(300 * time.Millisecond)
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("slow response")
			default:
				ctx.SetStatusCode(StatusNotFound)
			}
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	t.Run("PreCancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/fast")

		err := client.DoContext(ctx, &req, &resp)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("CancelDuringRequest", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/slow")

		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		err := client.DoContext(ctx, &req, &resp)
		elapsed := time.Since(start)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if elapsed >= 250*time.Millisecond {
			t.Fatalf("expected early return on cancel, elapsed: %v", elapsed)
		}
	})

	t.Run("DeadlineExceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/slow")

		start := time.Now()
		err := client.DoContext(ctx, &req, &resp)
		elapsed := time.Since(start)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if elapsed >= 250*time.Millisecond {
			t.Fatalf("expected early return on deadline, elapsed: %v", elapsed)
		}
	})

	t.Run("ContextDeadlineTakesPriorityOverTimeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/slow")
		req.SetTimeout(2 * time.Second)

		start := time.Now()
		err := client.DoContext(ctx, &req, &resp)
		elapsed := time.Since(start)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if elapsed >= 250*time.Millisecond {
			t.Fatalf("expected early return on deadline, elapsed: %v", elapsed)
		}
	})

	t.Run("Success", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/fast")

		if err := client.DoContext(ctx, &req, &resp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code: %d, expected %d", resp.StatusCode(), StatusOK)
		}
		if body := string(resp.Body()); body != "fast response" {
			t.Fatalf("unexpected body: %q, expected %q", body, "fast response")
		}
	})

	t.Run("NilContext", func(t *testing.T) {
		var nilCtx context.Context
		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/fast")

		if err := client.DoContext(nilCtx, &req, &resp); err == nil {
			t.Fatalf("expected error for nil context, got nil")
		}
	})
}

func TestHostClientDoContext(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			path := string(ctx.Path())
			switch path {
			case "/fast":
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("fast host response")
			case "/slow":
				time.Sleep(300 * time.Millisecond)
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("slow host response")
			default:
				ctx.SetStatusCode(StatusNotFound)
			}
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &HostClient{
		Addr: "inmemory",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	t.Run("PreCancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/fast")

		err := client.DoContext(ctx, &req, &resp)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("CancelDuringRequest", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/slow")

		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		err := client.DoContext(ctx, &req, &resp)
		elapsed := time.Since(start)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if elapsed >= 250*time.Millisecond {
			t.Fatalf("expected early return on cancel, elapsed: %v", elapsed)
		}
	})

	t.Run("DeadlineExceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/slow")

		start := time.Now()
		err := client.DoContext(ctx, &req, &resp)
		elapsed := time.Since(start)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if elapsed >= 250*time.Millisecond {
			t.Fatalf("expected early return on deadline, elapsed: %v", elapsed)
		}
	})

	t.Run("Success", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/fast")

		if err := client.DoContext(ctx, &req, &resp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code: %d, expected %d", resp.StatusCode(), StatusOK)
		}
		if body := string(resp.Body()); body != "fast host response" {
			t.Fatalf("unexpected body: %q, expected %q", body, "fast host response")
		}
	})

	t.Run("NilContext", func(t *testing.T) {
		var nilCtx context.Context
		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/fast")

		if err := client.DoContext(nilCtx, &req, &resp); err == nil {
			t.Fatalf("expected error for nil context, got nil")
		}
	})
}

func TestClientDoContext_DialContext(t *testing.T) {
	t.Parallel()

	dialCtxCalled := atomic.Bool{}
	client := &Client{
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			dialCtxCalled.Store(true)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
				return nil, errors.New("dial timeout")
			}
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	var req Request
	var resp Response
	req.SetRequestURI("http://dummyhost/test")

	err := client.DoContext(ctx, &req, &resp)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if !dialCtxCalled.Load() {
		t.Fatalf("expected DialContext to be called")
	}
}

func TestRequestSetContext(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			time.Sleep(300 * time.Millisecond)
			ctx.SetStatusCode(StatusOK)
			ctx.SetBodyString("ok")
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(serverStopCh)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	var req Request
	var resp Response
	req.SetRequestURI("http://inmemory/slow")
	req.SetContext(ctx)

	if gotCtx := req.Context(); gotCtx != ctx {
		t.Fatalf("expected req.Context() to return set context")
	}

	err := client.Do(&req, &resp)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestClientDoContext_TLSHandshakeCancellation(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the raw connection open without performing TLS handshake to simulate a stalled peer.
			conns = append(conns, conn)
		}
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &HostClient{
		Addr:         "inmemory",
		IsTLS:        true,
		WriteTimeout: 500 * time.Millisecond,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	var req Request
	var resp Response
	req.SetRequestURI("https://inmemory/test")

	start := time.Now()
	err := client.DoContext(ctx, &req, &resp)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed >= 350*time.Millisecond {
		t.Fatalf("expected TLS handshake to be interrupted by context cancellation, took %v", elapsed)
	}
}

func TestClientDoContext_DialTimeoutReconciliation(t *testing.T) {
	t.Parallel()

	dialDeadlineObserved := make(chan time.Duration, 1)
	client := &Client{
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			if dl, ok := ctx.Deadline(); ok {
				dialDeadlineObserved <- time.Until(dl)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
				return nil, errors.New("timeout")
			}
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	req := AcquireRequest()
	defer ReleaseRequest(req)
	resp := AcquireResponse()
	defer ReleaseResponse(resp)
	req.SetRequestURI("http://dummyhost/test")
	req.SetContext(ctx)

	start := time.Now()
	err := client.DoTimeout(req, resp, 40*time.Millisecond)
	elapsed := time.Since(start)

	select {
	case dl := <-dialDeadlineObserved:
		if dl > 150*time.Millisecond {
			t.Fatalf("expected dialer context deadline to be reconciled to request timeout (<=150ms), got %v", dl)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timed out waiting for observed dial deadline")
	}

	if elapsed >= 250*time.Millisecond {
		t.Fatalf("expected dial to abort in ~40ms, took %v (err: %v)", elapsed, err)
	}

	// Both req.SetContext + Do and DoContext must pass the remaining context deadline
	// to DialTimeout even when origTimeout is zero, and restore req.Timeout() afterward.
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, c *HostClient, req *Request, resp *Response) error
	}{
		{
			name: "SetContext+Do",
			call: func(ctx context.Context, c *HostClient, req *Request, resp *Response) error {
				req.SetContext(ctx)
				return c.Do(req, resp)
			},
		},
		{
			name: "DoContext",
			call: func(ctx context.Context, c *HostClient, req *Request, resp *Response) error {
				return c.DoContext(ctx, req, resp)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialTimeoutObserved := make(chan time.Duration, 1)
			hc := &HostClient{
				Addr: "dummyhost:80",
				DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
					dialTimeoutObserved <- timeout
					return nil, errors.New("dial aborted for test")
				},
			}

			dCtx, dCancel := context.WithTimeout(context.Background(), time.Second)
			defer dCancel()

			r := AcquireRequest()
			defer ReleaseRequest(r)
			rsp := AcquireResponse()
			defer ReleaseResponse(rsp)
			r.SetRequestURI("http://dummyhost/test")

			_ = tc.call(dCtx, hc, r, rsp)

			select {
			case got := <-dialTimeoutObserved:
				if got <= 0 || got > time.Second {
					t.Fatalf("%s: expected DialTimeout in (0, 1s], got %v", tc.name, got)
				}
			case <-time.After(time.Second):
				t.Fatalf("%s: timed out waiting for DialTimeout callback", tc.name)
			}

			if r.timeout != 0 {
				t.Fatalf("%s: expected req.timeout to be restored to 0, got %v", tc.name, r.timeout)
			}
		})
	}
}

func TestClientHostClientConcurrentCreatePinsPendingRequests(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &Client{
			MaxIdleConnDuration: time.Second,
		}
		host := []byte("example.com")
		const workers = 16
		start := make(chan struct{})
		hcs := make([]*HostClient, workers)
		errs := make([]error, workers)

		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				<-start
				hcs[i], errs[i] = c.hostClient(host, false)
			})
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d unexpected error: %v", i, err)
			}
			if hcs[i] != hcs[0] {
				t.Fatalf("worker %d got distinct HostClient", i)
			}
		}
		hc := hcs[0]
		t.Cleanup(func() {
			atomic.StoreInt32(&hc.pendingClientRequests, 0)
			time.Sleep(2 * time.Second)
			synctest.Wait()
		})
		if got := atomic.LoadInt32(&hc.pendingClientRequests); got != workers {
			t.Fatalf("unexpected pendingClientRequests: got %d, want %d", got, workers)
		}

		// mCleaner must not evict hc while workers hold references.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		c.mLock.RLock()
		pinned := c.m[string(host)]
		c.mLock.RUnlock()
		if pinned != hc {
			t.Fatalf("mCleaner evicted active HostClient during concurrent requests")
		}
	})
}

func TestClientHostClientConfigureErrorDoesNotLeak(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		wantErr := errors.New("configure failed")
		c := &Client{
			MaxIdleConnDuration: time.Second,
			ConfigureClient: func(*HostClient) error {
				return wantErr
			},
		}

		hc, err := c.hostClient([]byte("example.com"), false)
		if !errors.Is(err, wantErr) {
			t.Fatalf("unexpected error: got %v, want %v", err, wantErr)
		}
		if hc != nil {
			t.Fatalf("expected nil HostClient on ConfigureClient error")
		}
		c.mLock.RLock()
		n := len(c.m)
		c.mLock.RUnlock()
		if n != 0 {
			t.Fatalf("expected empty host map on ConfigureClient error, got %d", n)
		}
	})
}

func TestClientDo_UsesConfiguredDialContext(t *testing.T) {
	t.Parallel()

	dialCtxCalled := atomic.Bool{}
	ln := fasthttputil.NewInmemoryListener()

	client := &Client{
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			dialCtxCalled.Store(true)
			return ln.Dial()
		},
	}

	server := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetStatusCode(StatusOK)
			ctx.SetBodyString("ok")
		},
	}
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		_ = server.Serve(ln)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	var req Request
	var resp Response
	req.SetRequestURI("http://inmemory/test")

	// Ordinary Do call without context.
	if err := client.Do(&req, &resp); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !dialCtxCalled.Load() {
		t.Fatalf("expected ordinary Do to use configured DialContext")
	}
}

func TestHostClientQueuedReplacementConn_PropagatesContext(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	req1CanFinish := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s := &Server{
					Handler: func(ctx *RequestCtx) {
						if string(ctx.Path()) == "/test1" {
							<-req1CanFinish
						}
						ctx.SetStatusCode(StatusOK)
						ctx.SetBodyString("ok")
					},
				}
				_ = s.ServeConn(c)
			}(conn)
		}
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	var dialCount atomic.Int32
	replacementDialStarted := make(chan struct{})
	replacementDialCanceled := make(chan struct{})
	replacementHadDeadline := atomic.Bool{}

	client := &HostClient{
		Addr:               "inmemory",
		MaxConns:           1,
		MaxConnWaitTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			count := dialCount.Add(1)
			if count == 1 {
				return ln.Dial()
			}
			if count == 2 {
				if dl, ok := ctx.Deadline(); ok && !dl.IsZero() {
					replacementHadDeadline.Store(true)
				}
				close(replacementDialStarted)
				<-ctx.Done()
				close(replacementDialCanceled)
				return nil, ctx.Err()
			}
			return ln.Dial()
		},
	}

	var req1 Request
	var resp1 Response
	req1.SetRequestURI("http://inmemory/test1")
	req1.SetConnectionClose()

	errCh1 := make(chan error, 1)
	go func() {
		errCh1 <- client.Do(&req1, &resp1)
	}()

	// Wait until req1 starts and holds the only connection slot.
	deadline := time.Now().Add(3 * time.Second)
	for {
		client.connsLock.Lock()
		count := client.connsCount
		client.connsLock.Unlock()
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("req1 never acquired connection")
		}
		time.Sleep(time.Millisecond)
	}

	var req2 Request
	var resp2 Response
	req2.SetRequestURI("http://inmemory/test2")

	errCh2 := make(chan error, 1)
	go func() {
		// Use a 100ms request timeout as reported in the review findings.
		errCh2 <- client.DoTimeout(&req2, &resp2, 100*time.Millisecond)
	}()

	// Wait until req2 is queued as a waiter.
	deadline = time.Now().Add(3 * time.Second)
	for {
		client.connsLock.Lock()
		queued := client.connsWait != nil && client.connsWait.len() > 0
		client.connsLock.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter for req2 was not queued")
		}
		time.Sleep(time.Millisecond)
	}

	// Release req1 so its connection closes, forcing a replacement dial for the queued waiter.
	close(req1CanFinish)
	if err := <-errCh1; err != nil {
		t.Fatalf("req1 failed: %v", err)
	}

	// Wait until the replacement dial starts.
	select {
	case <-replacementDialStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("replacement dial did not start")
	}

	if !replacementHadDeadline.Load() {
		t.Fatal("expected replacement DialContext to receive a context with deadline")
	}

	// Wait for req2 to time out and give up.
	select {
	case err := <-errCh2:
		if !errors.Is(err, ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected timeout error for req2, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("req2 did not time out")
	}

	// The replacement dial must be cancelled when the waiter gives up.
	select {
	case <-replacementDialCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("replacement dial was not cancelled when waiter gave up")
	}

	// The freed slot must be released so next requests can use it.
	deadline = time.Now().Add(3 * time.Second)
	for client.ConnsCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("connsCount was not released: %d", client.ConnsCount())
		}
		time.Sleep(time.Millisecond)
	}

	// Next request must be able to use the freed connection slot.
	var req3 Request
	var resp3 Response
	req3.SetRequestURI("http://inmemory/test3")
	if err := client.Do(&req3, &resp3); err != nil {
		t.Fatalf("req3 failed to use freed slot: %v", err)
	}
	if resp3.StatusCode() != StatusOK {
		t.Fatalf("expected status 200, got %d", resp3.StatusCode())
	}
}

func TestClientDoContext_TLSHandshakeTimeoutBounded(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, conn)
		}
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &HostClient{
		Addr:         "inmemory",
		IsTLS:        true,
		WriteTimeout: 0,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	// Case 1: 25ms request timeout with 250ms context deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	var req Request
	var resp Response
	req.SetRequestURI("https://inmemory/test")
	req.SetTimeout(25 * time.Millisecond)

	start := time.Now()
	err := client.DoContext(ctx, &req, &resp)
	elapsed := time.Since(start)

	if !errors.Is(err, ErrTLSHandshakeTimeout) && !errors.Is(err, ErrTimeout) && !errors.Is(err, fasthttputil.ErrTimeout) {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("expected TLS handshake to be bounded by request timeout, took %v", elapsed)
	}

	// Case 2: WriteTimeout == 0 and context without deadline.
	ctxNoDeadline, cancelNoDeadline := context.WithCancel(context.Background())
	defer cancelNoDeadline()

	req.Reset()
	resp.Reset()
	req.SetRequestURI("https://inmemory/test")
	req.SetTimeout(25 * time.Millisecond)

	start = time.Now()
	err = client.DoContext(ctxNoDeadline, &req, &resp)
	elapsed = time.Since(start)

	if !errors.Is(err, ErrTLSHandshakeTimeout) && !errors.Is(err, ErrTimeout) && !errors.Is(err, fasthttputil.ErrTimeout) {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("expected TLS handshake to be bounded by request timeout, took %v", elapsed)
	}

	// Case 3: 15ms DoTimeout, 40ms legacy Dial, and 1s WriteTimeout -> ErrTimeout (request deadline expired first).
	slowDialClient := &HostClient{
		Addr:         "inmemory",
		IsTLS:        true,
		WriteTimeout: time.Second,
		Dial: func(addr string) (net.Conn, error) {
			time.Sleep(40 * time.Millisecond)
			return ln.Dial()
		},
	}
	req.Reset()
	resp.Reset()
	req.SetRequestURI("https://inmemory/test")
	err = slowDialClient.DoTimeout(&req, &resp, 15*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout when DoTimeout expires before WriteTimeout, got %v", err)
	}
}

func TestClientDoContext_StreamBodyCancellationDiscardConn(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				if string(ctx.Path()) == "/stream" {
					ctx.SetStatusCode(StatusOK)
					ctx.SetBodyString("stream-payload-data")
					return
				}
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("post-ok")
			},
		}
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				_ = s.ServeConn(c)
			}(conn)
		}
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &HostClient{
		Addr: "inmemory",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	var req Request
	var resp Response
	req.SetRequestURI("http://inmemory/stream")
	resp.StreamBody = true

	if err := client.DoContext(ctx, &req, &resp); err != nil {
		t.Fatalf("unexpected error on DoContext: %v", err)
	}

	body, err := io.ReadAll(resp.BodyStream())
	if err != nil {
		t.Fatalf("unexpected error reading stream: %v", err)
	}
	if string(body) != "stream-payload-data" {
		t.Fatalf("unexpected body: %q", body)
	}

	// Cancel context after full read, then close body stream.
	cancel()
	time.Sleep(10 * time.Millisecond)
	if err := resp.CloseBodyStream(); err != nil {
		t.Fatalf("unexpected error closing body stream: %v", err)
	}

	// Next request should dial a fresh connection and succeed without closed pipe error.
	var req2 Request
	var resp2 Response
	req2.Header.SetMethod(MethodPost)
	req2.SetRequestURI("http://inmemory/post")
	req2.SetBodyString("test-data")

	if err := client.Do(&req2, &resp2); err != nil {
		t.Fatalf("expected next request to succeed, got %v", err)
	}
	if resp2.StatusCode() != StatusOK || string(resp2.Body()) != "post-ok" {
		t.Fatalf("unexpected response: status=%d body=%q", resp2.StatusCode(), resp2.Body())
	}
}

func TestClientDoContext_StreamBodyCancellationCloseDelimited(t *testing.T) {
	t.Parallel()

	pc := fasthttputil.NewPipeConns()
	defer pc.Close()

	serverDone := make(chan struct{})
	serverRelease := make(chan struct{})
	defer func() {
		close(serverRelease)
		<-serverDone
	}()

	go func() {
		defer close(serverDone)
		br := bufio.NewReader(pc.Conn2())
		var sreq Request
		if err := sreq.Read(br); err != nil {
			return
		}
		_, _ = pc.Conn2().Write([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\nfirst"))
		<-serverRelease
	}()

	client := &HostClient{
		Addr:                      "pipe",
		MaxIdemponentCallAttempts: 1,
		Dial: func(addr string) (net.Conn, error) {
			return pc.Conn1(), nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var req Request
	var resp Response
	req.SetRequestURI("http://pipe/stream-close-delimited")
	resp.StreamBody = true

	if err := client.DoContext(ctx, &req, &resp); err != nil {
		t.Fatalf("unexpected error on DoContext: %v", err)
	}
	defer func() {
		_ = resp.CloseBodyStream()
	}()

	buf := make([]byte, len("first"))
	if _, err := io.ReadFull(resp.BodyStream(), buf); err != nil {
		t.Fatalf("unexpected error reading initial chunk: %v", err)
	}
	if string(buf) != "first" {
		t.Fatalf("unexpected initial chunk: %q", buf)
	}

	cancel()

	rest, err := io.ReadAll(resp.BodyStream())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on close-delimited stream cancellation, got err=%v body=%q", err, rest)
	}
}

func TestClientDo_RequestTimeoutPreserved(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("ok")
			},
		}
		_ = s.Serve(ln)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &HostClient{
		Addr: "inmemory",
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	// Case 1: req with configured timeout used with DoContext
	var req Request
	var resp Response
	req.SetRequestURI("http://inmemory/test")
	req.SetTimeout(1 * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	if err := client.DoContext(ctx, &req, &resp); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.timeout != 1*time.Second {
		t.Fatalf("expected req.timeout to remain 1s, got %v", req.timeout)
	}

	// Case 2: req with unset timeout used with SetContext and Do
	var req2 Request
	var resp2 Response
	req2.SetRequestURI("http://inmemory/test")
	req2.SetContext(ctx)

	if err := client.Do(&req2, &resp2); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	req2.SetContext(nil) //nolint:staticcheck
	if req2.timeout != 0 {
		t.Fatalf("expected req2.timeout to remain 0, got %v", req2.timeout)
	}
}

func TestClientDoContext_CancelDuringHeaderRead_StreamCleared(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	headerSentCh := make(chan struct{})
	serverDone := make(chan struct{})

	go func() {
		defer close(serverDone)

		// First connection: write an incomplete header so the client blocks in ReadLimitBody.
		conn1, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn1.Close()

		br1 := bufio.NewReader(conn1)
		var req1 Request
		if err := req1.Read(br1); err != nil {
			return
		}

		// Write partial headers without terminating \r\n\r\n.
		if _, err := conn1.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n")); err != nil {
			return
		}
		close(headerSentCh)

		// Wait until client cancels and closes the socket.
		var buf [1]byte
		_, _ = conn1.Read(buf[:])

		// Second connection: respond normally with "HELLO".
		conn2, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn2.Close()

		br2 := bufio.NewReader(conn2)
		var req2 Request
		if err := req2.Read(br2); err != nil {
			return
		}
		_, _ = conn2.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nHELLO"))
	}()

	client := &HostClient{
		Addr:               ln.Addr().String(),
		StreamResponseBody: true,
	}

	ctx, cancel := context.WithCancel(context.Background())
	var req1 Request
	var resp1 Response
	resp1.StreamBody = true
	req1.SetRequestURI("http://" + ln.Addr().String() + "/first")

	errCh := make(chan error, 1)
	go func() {
		errCh <- client.DoContext(ctx, &req1, &resp1)
	}()

	<-headerSentCh
	time.Sleep(20 * time.Millisecond)
	cancel()

	err1 := <-errCh
	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("expected context.Canceled for req1, got %v", err1)
	}

	// Verify that the body stream was closed and cleared upon cancellation.
	stream1 := resp1.BodyStream()
	if stream1 != nil {
		var buf [16]byte
		n, rErr := stream1.Read(buf[:])
		if n > 0 && string(buf[:n]) == "HELLO" {
			t.Fatalf("canceled response stream unexpectedly read bytes from next response: %q", string(buf[:n]))
		}
		if rErr == nil {
			t.Fatalf("expected read error on canceled response stream, got nil")
		}
	}

	// Second request on the same HostClient must succeed.
	var req2 Request
	var resp2 Response
	req2.SetRequestURI("http://" + ln.Addr().String() + "/second")
	if err := client.Do(&req2, &resp2); err != nil {
		t.Fatalf("req2 failed on reused client: %v", err)
	}
	if string(resp2.Body()) != "HELLO" {
		t.Fatalf("expected 'HELLO' for req2, got %q", string(resp2.Body()))
	}

	// Canceled response must still not be able to read the second response's bytes.
	if stream1 != nil {
		var buf [16]byte
		n, _ := stream1.Read(buf[:])
		if n > 0 && string(buf[:n]) == "HELLO" {
			t.Fatalf("canceled response stream read second response bytes: %q", string(buf[:n]))
		}
	}
	if string(resp1.Body()) == "HELLO" {
		t.Fatalf("canceled response body contains second response data")
	}

	<-serverDone
}

func TestHostClientQueuedReplacementConn_MaxConnWaitTimeout(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	req1CanFinish := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s := &Server{
					Handler: func(ctx *RequestCtx) {
						if string(ctx.Path()) == "/test1" {
							<-req1CanFinish
						}
						ctx.SetStatusCode(StatusOK)
						ctx.SetBodyString("ok")
					},
				}
				_ = s.ServeConn(c)
			}(conn)
		}
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	var dialCount atomic.Int32
	replacementDialStarted := make(chan struct{})
	replacementDialCanceled := make(chan struct{})

	maxConnWaitTimeout := testTimeout(200 * time.Millisecond)
	client := &HostClient{
		Addr:               "inmemory",
		MaxConns:           1,
		MaxConnWaitTimeout: maxConnWaitTimeout,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			count := dialCount.Add(1)
			if count == 1 {
				return ln.Dial()
			}
			if count == 2 {
				close(replacementDialStarted)
				<-ctx.Done()
				close(replacementDialCanceled)
				return nil, ctx.Err()
			}
			return ln.Dial()
		},
	}

	var req1 Request
	var resp1 Response
	req1.SetRequestURI("http://inmemory/test1")
	req1.SetConnectionClose()

	errCh1 := make(chan error, 1)
	go func() {
		errCh1 <- client.Do(&req1, &resp1)
	}()

	// Wait until req1 starts and holds the connection slot.
	deadline := time.Now().Add(testTimeout(3 * time.Second))
	for {
		client.connsLock.Lock()
		count := client.connsCount
		client.connsLock.Unlock()
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("req1 never acquired connection")
		}
		time.Sleep(time.Millisecond)
	}

	// req2 uses ordinary Do with only MaxConnWaitTimeout set (no context, no DoTimeout).
	var req2 Request
	var resp2 Response
	req2.SetRequestURI("http://inmemory/test2")

	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- client.Do(&req2, &resp2)
	}()

	// Wait until req2 is queued as a waiter.
	deadline = time.Now().Add(testTimeout(3 * time.Second))
	for {
		client.connsLock.Lock()
		queued := client.connsWait != nil && client.connsWait.len() > 0
		client.connsLock.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter for req2 was not queued")
		}
		time.Sleep(time.Millisecond)
	}

	// Finish req1 so its connection closes, triggering replacement dial for queued req2.
	close(req1CanFinish)
	if err := <-errCh1; err != nil {
		t.Fatalf("req1 failed: %v", err)
	}

	// Replacement dial must start.
	select {
	case <-replacementDialStarted:
	case <-time.After(testTimeout(3 * time.Second)):
		select {
		case err := <-errCh2:
			t.Fatalf("replacement dial did not start (req2 returned: %v)", err)
		default:
			t.Fatal("replacement dial did not start")
		}
	}

	// req2 must return ErrNoFreeConns when MaxConnWaitTimeout expires.
	select {
	case err := <-errCh2:
		if !errors.Is(err, ErrNoFreeConns) {
			t.Fatalf("expected ErrNoFreeConns for req2, got %v", err)
		}
	case <-time.After(testTimeout(3 * time.Second)):
		t.Fatal("req2 did not time out")
	}

	// Replacement dial must be canceled when the waiter gives up on MaxConnWaitTimeout.
	select {
	case <-replacementDialCanceled:
	case <-time.After(testTimeout(3 * time.Second)):
		t.Fatal("replacement dial was not canceled when waiter gave up on MaxConnWaitTimeout")
	}

	// Freed slot must be released.
	deadline = time.Now().Add(testTimeout(3 * time.Second))
	for client.ConnsCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("connection slot was not released: %d", client.ConnsCount())
		}
		time.Sleep(time.Millisecond)
	}

	// Subsequent request must succeed.
	var req3 Request
	var resp3 Response
	req3.SetRequestURI("http://inmemory/test3")
	if err := client.Do(&req3, &resp3); err != nil {
		t.Fatalf("req3 failed to use freed slot: %v", err)
	}
	if resp3.StatusCode() != StatusOK {
		t.Fatalf("expected status 200, got %d", resp3.StatusCode())
	}

	t.Run("TLSHandshake", func(t *testing.T) {
		t.Parallel()

		certData, keyData, err := GenerateTestCertificate("inmemory")
		if err != nil {
			t.Fatal(err)
		}
		cert, err := tls.X509KeyPair(certData, keyData)
		if err != nil {
			t.Fatal(err)
		}
		serverTLSConfig := &tls.Config{
			Certificates: []tls.Certificate{cert},
		}

		tlsLn := fasthttputil.NewInmemoryListener()
		tlsServerStopCh := make(chan struct{})
		tlsReq1CanFinish := make(chan struct{})
		handshakeStarted := make(chan struct{})
		stallRelease := make(chan struct{})
		var acceptedCount atomic.Int32
		go func() {
			defer close(tlsServerStopCh)
			for {
				conn, err := tlsLn.Accept()
				if err != nil {
					return
				}
				n := acceptedCount.Add(1)
				go func(c net.Conn, connNum int32) {
					defer c.Close()
					if connNum == 2 {
						// Dial succeeds; stall TLS handshake until released.
						close(handshakeStarted)
						<-stallRelease
						return
					}
					tlsConn := tls.Server(c, serverTLSConfig)
					s := &Server{
						Handler: func(ctx *RequestCtx) {
							if string(ctx.Path()) == "/test1" {
								<-tlsReq1CanFinish
							}
							ctx.SetStatusCode(StatusOK)
							ctx.SetBodyString("ok")
						},
					}
					_ = s.ServeConn(tlsConn)
				}(conn, n)
			}
		}()
		defer func() {
			close(stallRelease)
			_ = tlsLn.Close()
			<-tlsServerStopCh
		}()

		tlsClient := &HostClient{
			Addr:               "inmemory",
			IsTLS:              true,
			TLSConfig:          &tls.Config{InsecureSkipVerify: true},
			MaxConns:           1,
			MaxConnWaitTimeout: testTimeout(200 * time.Millisecond),
			WriteTimeout:       testTimeout(3 * time.Second),
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				return tlsLn.Dial()
			},
		}

		var r1 Request
		var rp1 Response
		r1.SetRequestURI("https://inmemory/test1")
		r1.SetConnectionClose()

		eCh1 := make(chan error, 1)
		go func() {
			eCh1 <- tlsClient.Do(&r1, &rp1)
		}()

		dl := time.Now().Add(testTimeout(3 * time.Second))
		for tlsClient.ConnsCount() != 1 {
			if time.Now().After(dl) {
				t.Fatal("req1 never acquired TLS connection")
			}
			time.Sleep(time.Millisecond)
		}

		// req2 uses ordinary Do with MaxConnWaitTimeout < WriteTimeout.
		var r2 Request
		var rp2 Response
		r2.SetRequestURI("https://inmemory/test2")

		eCh2 := make(chan error, 1)
		go func() {
			eCh2 <- tlsClient.Do(&r2, &rp2)
		}()

		dl = time.Now().Add(testTimeout(3 * time.Second))
		for {
			tlsClient.connsLock.Lock()
			queued := tlsClient.connsWait != nil && tlsClient.connsWait.len() > 0
			tlsClient.connsLock.Unlock()
			if queued {
				break
			}
			if time.Now().After(dl) {
				t.Fatal("waiter for req2 was not queued")
			}
			time.Sleep(time.Millisecond)
		}

		close(tlsReq1CanFinish)
		if err := <-eCh1; err != nil {
			t.Fatalf("req1 failed: %v", err)
		}

		select {
		case <-handshakeStarted:
		case <-time.After(testTimeout(3 * time.Second)):
			select {
			case err := <-eCh2:
				t.Fatalf("replacement TLS handshake did not start (req2 returned: %v)", err)
			default:
				t.Fatal("replacement TLS handshake did not start")
			}
		}

		select {
		case err := <-eCh2:
			if !errors.Is(err, ErrNoFreeConns) {
				t.Fatalf("expected ErrNoFreeConns for req2, got %v", err)
			}
		case <-time.After(testTimeout(3 * time.Second)):
			t.Fatal("req2 did not time out")
		}

		// Handshake must abort promptly and release the slot without waiting for WriteTimeout.
		dl = time.Now().Add(testTimeout(1 * time.Second))
		for tlsClient.ConnsCount() != 0 {
			if time.Now().After(dl) {
				t.Fatalf("connection slot was not released after TLS handshake abort: %d", tlsClient.ConnsCount())
			}
			time.Sleep(time.Millisecond)
		}

		var r3 Request
		var rp3 Response
		r3.SetRequestURI("https://inmemory/test3")
		if err := tlsClient.Do(&r3, &rp3); err != nil {
			t.Fatalf("req3 failed to use freed slot after TLS handshake abort: %v", err)
		}
		if rp3.StatusCode() != StatusOK {
			t.Fatalf("expected status 200, got %d", rp3.StatusCode())
		}
	})
}

type readSignalReader struct {
	io.ReadCloser

	signalOnce sync.Once
	signaled   chan struct{}
}

func (r *readSignalReader) Read(p []byte) (int, error) {
	r.signalOnce.Do(func() {
		close(r.signaled)
	})
	return r.ReadCloser.Read(p)
}

func TestClientDoContext_StreamUploadCancellation_BlockedPipe(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("ok")
			},
		}
		_ = s.Serve(ln)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	client := &HostClient{
		Addr:     "inmemory",
		MaxConns: 1,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
	}

	pr, pw := io.Pipe()
	readStarted := make(chan struct{})
	uploadReader := &readSignalReader{
		ReadCloser: pr,
		signaled:   readStarted,
	}

	var req Request
	var resp Response
	req.SetRequestURI("http://inmemory/upload")
	req.Header.SetMethod("POST")
	req.SetBodyStream(uploadReader, -1)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- client.DoContext(ctx, &req, &resp)
	}()

	// Wait until DoContext has connected, written headers, and blocked inside upload body Read.
	select {
	case <-readStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("DoContext never entered upload body Read")
	}

	// Cancel context while pipe read is still blocked.
	cancel()

	// Verify DoContext remains blocked while the pipe writer is unclosed.
	select {
	case err := <-errCh:
		t.Fatalf("expected DoContext to stay blocked on unclosed pipe reader, but returned: %v", err)
	case <-time.After(50 * time.Millisecond):
		// Expected: DoContext is still blocked waiting for the upload producer.
	}

	// Unblock upload reader by closing pipe writer.
	_ = pw.CloseWithError(ctx.Err())

	// DoContext must now unblock and return context.Canceled.
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("DoContext did not unblock after pipe writer closed")
	}

	// Connection slot must be released.
	deadline := time.Now().Add(3 * time.Second)
	for client.ConnsCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("connection slot was not freed: %d", client.ConnsCount())
		}
		time.Sleep(time.Millisecond)
	}

	// Subsequent request on the same HostClient must succeed.
	var req2 Request
	var resp2 Response
	req2.SetRequestURI("http://inmemory/next")
	if err := client.Do(&req2, &resp2); err != nil {
		t.Fatalf("subsequent request failed: %v", err)
	}
	if resp2.StatusCode() != StatusOK {
		t.Fatalf("expected status 200, got %d", resp2.StatusCode())
	}
}

func TestClientDoContext_DialContextPrecedence(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("ok")
			},
		}
		_ = s.Serve(ln)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	var dialContextCalled atomic.Bool
	var dialCalled atomic.Bool
	var dialTimeoutCalled atomic.Bool

	client := &HostClient{
		Addr: "inmemory",
		Dial: func(addr string) (net.Conn, error) {
			dialCalled.Store(true)
			return nil, errors.New("legacy Dial called")
		},
		DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
			dialTimeoutCalled.Store(true)
			return nil, errors.New("legacy DialTimeout called")
		},
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			dialContextCalled.Store(true)
			return ln.Dial()
		},
	}

	var req Request
	var resp Response
	req.SetRequestURI("http://inmemory/precedence")
	req.SetConnectionClose()

	// 1. Verify DoContext invokes DialContext instead of Dial or DialTimeout.
	if err := client.DoContext(context.Background(), &req, &resp); err != nil {
		t.Fatalf("DoContext failed: %v", err)
	}
	if !dialContextCalled.Load() {
		t.Fatal("expected DialContext to be called")
	}
	if dialCalled.Load() {
		t.Fatal("unexpected call to legacy Dial callback")
	}
	if dialTimeoutCalled.Load() {
		t.Fatal("unexpected call to legacy DialTimeout callback")
	}

	// 2. Verify ordinary Do on HostClient also respects DialContext precedence over Dial and DialTimeout.
	dialContextCalled.Store(false)
	var req2 Request
	var resp2 Response
	req2.SetRequestURI("http://inmemory/precedence2")
	req2.SetConnectionClose()
	if err := client.Do(&req2, &resp2); err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if !dialContextCalled.Load() {
		t.Fatal("expected DialContext to be called for ordinary Do")
	}
	if dialCalled.Load() {
		t.Fatal("unexpected call to legacy Dial callback during ordinary Do")
	}
	if dialTimeoutCalled.Load() {
		t.Fatal("unexpected call to legacy DialTimeout callback during ordinary Do")
	}

	// 3. Verify Client level precedence with both Dial and DialContext configured.
	dialContextCalled.Store(false)
	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			dialCalled.Store(true)
			return nil, errors.New("legacy Client.Dial called")
		},
		DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
			dialTimeoutCalled.Store(true)
			return nil, errors.New("legacy Client.DialTimeout called")
		},
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			dialContextCalled.Store(true)
			return ln.Dial()
		},
	}
	var req3 Request
	var resp3 Response
	req3.SetRequestURI("http://inmemory/client-precedence")
	if err := c.DoContext(context.Background(), &req3, &resp3); err != nil {
		t.Fatalf("Client.DoContext failed: %v", err)
	}
	if !dialContextCalled.Load() {
		t.Fatal("expected Client.DialContext to be called")
	}
}

func TestClientDoTimeout_TLSHandshakeTimeout_ReturnsErrTimeout(t *testing.T) {
	t.Parallel()

	// HostClient with WriteTimeout unset (0), IsTLS enabled, and an already-connected socket.
	pc1 := fasthttputil.NewPipeConns()
	defer pc1.Close()

	hc := &HostClient{
		Addr:                      "example.com:443",
		IsTLS:                     true,
		TLSConfig:                 &tls.Config{InsecureSkipVerify: true},
		MaxIdemponentCallAttempts: 1,
		Dial: func(addr string) (net.Conn, error) {
			return pc1.Conn1(), nil
		},
	}

	var req Request
	var resp Response
	req.SetRequestURI("https://example.com/tls-timeout")

	start := time.Now()
	err := hc.DoTimeout(&req, &resp, 50*time.Millisecond)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected DoTimeout to fail on stalled TLS handshake")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout for DoTimeout without context, got %v (%T)", err, err)
	}
	if elapsed >= time.Second {
		t.Fatalf("expected timeout in ~50ms, took %v", elapsed)
	}

	// Test Client level DoTimeout as well with an already-connected socket.
	pc2 := fasthttputil.NewPipeConns()
	defer pc2.Close()

	c := &Client{
		TLSConfig:                 &tls.Config{InsecureSkipVerify: true},
		MaxIdemponentCallAttempts: 1,
		Dial: func(addr string) (net.Conn, error) {
			return pc2.Conn1(), nil
		},
	}
	var req2 Request
	var resp2 Response
	req2.SetRequestURI("https://example.com/client-tls-timeout")

	start2 := time.Now()
	err2 := c.DoTimeout(&req2, &resp2, 50*time.Millisecond)
	elapsed2 := time.Since(start2)
	if err2 == nil {
		t.Fatal("expected Client.DoTimeout to fail on stalled TLS handshake")
	}
	if !errors.Is(err2, ErrTimeout) {
		t.Fatalf("expected ErrTimeout for Client.DoTimeout, got %v (%T)", err2, err2)
	}
	if elapsed2 >= time.Second {
		t.Fatalf("expected Client.DoTimeout in ~50ms, took %v", elapsed2)
	}

	// Legacy Dial consuming the request timeout before TLS handshake starts with longer WriteTimeout.
	pc3 := fasthttputil.NewPipeConns()
	defer pc3.Close()

	hc3 := &HostClient{
		Addr:                      "example.com:443",
		IsTLS:                     true,
		WriteTimeout:              time.Second,
		TLSConfig:                 &tls.Config{InsecureSkipVerify: true},
		MaxIdemponentCallAttempts: 1,
		Dial: func(addr string) (net.Conn, error) {
			time.Sleep(40 * time.Millisecond)
			return pc3.Conn1(), nil
		},
	}
	var req3 Request
	var resp3 Response
	req3.SetRequestURI("https://example.com/tls-timeout-slow-dial")

	err3 := hc3.DoTimeout(&req3, &resp3, 15*time.Millisecond)
	if !errors.Is(err3, ErrTimeout) {
		t.Fatalf("expected ErrTimeout when legacy Dial exceeds DoTimeout before TLS handshake, got %v (%T)", err3, err3)
	}
}

func TestClientDoContext_BlockedLegacyDialWaitsForReturn(t *testing.T) {
	t.Parallel()

	dialEntered := make(chan struct{})
	unblockDial := make(chan struct{})

	c := &Client{
		Dial: func(addr string) (net.Conn, error) {
			close(dialEntered)
			<-unblockDial
			return nil, errors.New("legacy dial failed")
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	req := AcquireRequest()
	resp := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(resp)
	req.SetRequestURI("http://example.com/blocked-legacy-dial")

	go func() {
		errCh <- c.DoContext(ctx, req, resp)
	}()

	select {
	case <-dialEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for legacy Dial callback to be invoked")
	}

	cancel()

	select {
	case err := <-errCh:
		t.Fatalf("DoContext returned before legacy Dial returned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(unblockDial)

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after legacy Dial unblocked, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DoContext to return after Dial unblocked")
	}
}

func TestHostClientDoContext_BlockedLegacyDialTimeoutWaitsForReturn(t *testing.T) {
	t.Parallel()

	dialEntered := make(chan struct{})
	unblockDial := make(chan struct{})

	c := &HostClient{
		Addr: "example.com:80",
		DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
			close(dialEntered)
			<-unblockDial
			return nil, errors.New("legacy dial timeout failed")
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	req := AcquireRequest()
	resp := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(resp)
	req.SetRequestURI("http://example.com/blocked-legacy-dialtimeout")

	go func() {
		errCh <- c.DoContext(ctx, req, resp)
	}()

	select {
	case <-dialEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for legacy DialTimeout callback to be invoked")
	}

	cancel()

	select {
	case err := <-errCh:
		t.Fatalf("DoContext returned before legacy DialTimeout returned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(unblockDial)

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after legacy DialTimeout unblocked, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DoContext to return after DialTimeout unblocked")
	}
}

func TestHostClientDoTimeout_TLSClientHelloCloseRetries(t *testing.T) {
	t.Parallel()

	certData, keyData, err := GenerateTestCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	serverTLSConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}
	defer ln.Close()

	var connCount atomic.Int32
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("ok")
			},
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := connCount.Add(1)
			go func(conn net.Conn, attempt int32) {
				if attempt == 1 {
					// Read the TLS ClientHello and close immediately without completing handshake.
					buf := make([]byte, 512)
					_, _ = conn.Read(buf)
					_ = conn.Close()
					return
				}
				tlsConn := tls.Server(conn, serverTLSConfig)
				_ = s.ServeConn(tlsConn)
			}(c, n)
		}
	}()

	client := &HostClient{
		Addr:         ln.Addr().String(),
		IsTLS:        true,
		WriteTimeout: 0,
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	var req Request
	var resp Response
	req.SetRequestURI("https://" + ln.Addr().String() + "/retry-tls")

	if err := client.DoTimeout(&req, &resp, 2*time.Second); err != nil {
		t.Fatalf("expected DoTimeout to retry and succeed on second TLS connection, got: %v", err)
	}
	if resp.StatusCode() != StatusOK || string(resp.Body()) != "ok" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode(), string(resp.Body()))
	}
	if connCount.Load() != 2 {
		t.Fatalf("expected 2 connection attempts, got %d", connCount.Load())
	}

	_ = ln.Close()
	<-serverDone
}

type testRoundTripFunc func(hc *HostClient, req *Request, resp *Response) (bool, error)

func (f testRoundTripFunc) RoundTrip(hc *HostClient, req *Request, resp *Response) (bool, error) {
	return f(hc, req, resp)
}

func TestHostClientDoContext_CanceledAfterStreamRoundTrip(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	serverStopCh := make(chan struct{})
	go func() {
		defer close(serverStopCh)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("stream-ok")
			},
		}
		_ = s.Serve(ln)
	}()
	defer func() {
		_ = ln.Close()
		<-serverStopCh
	}()

	ctx, cancel := context.WithCancel(context.Background())
	var cancelOnce sync.Once

	client := &HostClient{
		Addr:               "inmemory",
		MaxConns:           1,
		StreamResponseBody: true,
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		Transport: testRoundTripFunc(func(hc *HostClient, req *Request, resp *Response) (bool, error) {
			retry, err := DefaultTransport.RoundTrip(hc, req, resp)
			cancelOnce.Do(cancel)
			return retry, err
		}),
	}

	var req1 Request
	var resp1 Response
	req1.SetRequestURI("http://inmemory/stream1")

	err := client.DoContext(ctx, &req1, &resp1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if resp1.IsBodyStream() {
		t.Fatal("expected resp1.IsBodyStream() to be false after cancellation")
	}

	var req2 Request
	var resp2 Response
	req2.SetRequestURI("http://inmemory/stream2")
	if err := client.Do(&req2, &resp2); err != nil {
		t.Fatalf("expected subsequent request to reuse MaxConns=1 slot, got %v", err)
	}
	if resp2.StatusCode() != StatusOK {
		t.Fatalf("expected status 200, got %d", resp2.StatusCode())
	}
	_ = resp2.CloseBodyStream()
}

func TestHostClientDoContext_TLSGetClientCertificateCancel(t *testing.T) {
	t.Parallel()

	certData, keyData, err := GenerateTestCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	serverTLSConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequestClientCert,
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}
	defer ln.Close()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
			},
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				tlsConn := tls.Server(conn, serverTLSConfig)
				_ = s.ServeConn(tlsConn)
			}(c)
		}
	}()

	inCallback := make(chan struct{})
	var callbackOnce sync.Once
	client := &HostClient{
		Addr:         ln.Addr().String(),
		IsTLS:        true,
		WriteTimeout: 0,
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
			GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
				callbackOnce.Do(func() { close(inCallback) })
				<-info.Context().Done()
				return nil, info.Context().Err()
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var req Request
	var resp Response
	req.SetRequestURI("https://" + ln.Addr().String() + "/client-cert")

	errCh := make(chan error, 1)
	go func() {
		errCh <- client.DoContext(ctx, &req, &resp)
	}()

	select {
	case <-inCallback:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for GetClientCertificate callback")
	}

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DoContext stayed blocked after canceling while GetClientCertificate was waiting")
	}

	for _, tc := range []struct {
		writeTimeout time.Duration
		wantErr      error
	}{
		{writeTimeout: 0, wantErr: ErrTimeout},
		{writeTimeout: time.Second, wantErr: ErrTLSHandshakeTimeout},
		{writeTimeout: 80 * time.Millisecond, wantErr: ErrTLSHandshakeTimeout},
	} {
		timeoutClient := &HostClient{
			Addr:         ln.Addr().String(),
			IsTLS:        true,
			WriteTimeout: tc.writeTimeout,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
				GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
					<-info.Context().Done()
					return nil, info.Context().Err()
				},
			},
		}

		parentCtx, parentCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		var timeoutReq Request
		var timeoutResp Response
		timeoutReq.SetRequestURI("https://" + ln.Addr().String() + "/client-cert-timeout")
		timeoutReq.SetTimeout(200 * time.Millisecond)

		err := timeoutClient.DoContext(parentCtx, &timeoutReq, &timeoutResp)
		parentActive := parentCtx.Err() == nil
		parentCancel()

		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("WriteTimeout=%v: expected %v, got %v", tc.writeTimeout, tc.wantErr, err)
		}
		if !parentActive {
			t.Fatalf("WriteTimeout=%v: expected parent context to remain active when request timed out", tc.writeTimeout)
		}
	}

	tlsClientConfig := &tls.Config{
		InsecureSkipVerify: true,
		GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			<-info.Context().Done()
			return nil, info.Context().Err()
		},
	}
	dialTLSClient := &HostClient{
		Addr:                      ln.Addr().String(),
		IsTLS:                     true,
		MaxIdemponentCallAttempts: 1,
		WriteTimeout:              80 * time.Millisecond,
		TLSConfig:                 tlsClientConfig,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			rawConn, err := d.DialContext(ctx, "tcp4", addr)
			if err != nil {
				return nil, err
			}
			return tls.Client(rawConn, tlsClientConfig), nil
		},
	}

	parentCtx, parentCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	var tlsClientReq Request
	var tlsClientResp Response
	tlsClientReq.SetRequestURI("https://" + ln.Addr().String() + "/client-cert-dial-tls-client")

	err = dialTLSClient.DoContext(parentCtx, &tlsClientReq, &tlsClientResp)
	parentActive := parentCtx.Err() == nil
	parentCancel()

	if !errors.Is(err, ErrTLSHandshakeTimeout) {
		t.Fatalf("DialContext returning tls.Client: expected ErrTLSHandshakeTimeout, got %v", err)
	}
	if !parentActive {
		t.Fatal("DialContext returning tls.Client: expected parent context to remain active when WriteTimeout elapsed")
	}

	dialOnlyTLSConfig := &tls.Config{
		InsecureSkipVerify: true,
		GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			<-info.Context().Done()
			return nil, info.Context().Err()
		},
	}
	dialOnlyClient := &HostClient{
		Addr:  ln.Addr().String(),
		IsTLS: true,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			rawConn, err := d.DialContext(ctx, "tcp4", addr)
			if err != nil {
				return nil, err
			}
			return tls.Client(rawConn, dialOnlyTLSConfig), nil
		},
	}

	var dialOnlyReq Request
	var dialOnlyResp Response
	dialOnlyReq.SetRequestURI("https://" + ln.Addr().String() + "/client-cert-dial-only-timeout")
	dialOnlyReq.SetTimeout(200 * time.Millisecond)

	err = dialOnlyClient.DoContext(context.Background(), &dialOnlyReq, &dialOnlyResp)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("DialContext returning tls.Client with nil hc.TLSConfig: expected ErrTimeout, got %v", err)
	}

	errCertLookup := errors.New("client cert lookup failed")
	for _, tc := range []struct {
		name         string
		writeTimeout time.Duration
		useDoContext bool
	}{
		{
			name:         "Do_WriteTimeout1s",
			writeTimeout: time.Second,
			useDoContext: false,
		},
		{
			name:         "DoContext_LazyHandshake",
			writeTimeout: 0,
			useDoContext: true,
		},
	} {
		lookupClient := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			WriteTimeout:              tc.writeTimeout,
			MaxIdemponentCallAttempts: 1,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
				GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
					lookupCtx, lookupCancel := context.WithTimeout(info.Context(), 5*time.Millisecond)
					defer lookupCancel()
					<-lookupCtx.Done()
					return nil, fmt.Errorf("%w: %w", errCertLookup, lookupCtx.Err())
				},
			},
		}

		var lookupReq Request
		var lookupResp Response
		lookupReq.SetRequestURI("https://" + ln.Addr().String() + "/client-cert-lookup-deadline")

		var lookupErr error
		if tc.useDoContext {
			lookupErr = lookupClient.DoContext(context.Background(), &lookupReq, &lookupResp)
		} else {
			lookupErr = lookupClient.Do(&lookupReq, &lookupResp)
		}
		if !errors.Is(lookupErr, errCertLookup) {
			t.Fatalf("%s: expected wrapped lookup error %v, got %v", tc.name, errCertLookup, lookupErr)
		}
		if errors.Is(lookupErr, ErrTLSHandshakeTimeout) || errors.Is(lookupErr, ErrTimeout) {
			t.Fatalf("%s: expected lookup error without timeout mapping, got %v", tc.name, lookupErr)
		}
	}

	_ = ln.Close()
	<-serverDone
}

func TestHostClientDoContext_TLSGetClientCertificateContextValue(t *testing.T) {
	t.Parallel()

	type ctxKey struct{}

	certData, keyData, err := GenerateTestCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	serverTLSConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequestClientCert,
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}
	defer ln.Close()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
			},
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				tlsConn := tls.Server(conn, serverTLSConfig)
				_ = s.ServeConn(tlsConn)
			}(c)
		}
	}()

	for _, writeTimeout := range []time.Duration{0, time.Second} {
		var gotTenant any
		client := &HostClient{
			Addr:         ln.Addr().String(),
			IsTLS:        true,
			WriteTimeout: writeTimeout,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
				GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
					gotTenant = info.Context().Value(ctxKey{})
					return &cert, nil
				},
			},
		}

		ctx := context.WithValue(context.Background(), ctxKey{}, "tenant-a")
		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/client-cert-ctx-value")

		if err := client.DoContext(ctx, &req, &resp); err != nil {
			t.Fatalf("WriteTimeout=%v: unexpected error: %v", writeTimeout, err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("WriteTimeout=%v: expected status 200, got %d", writeTimeout, resp.StatusCode())
		}
		if gotTenant != "tenant-a" {
			t.Fatalf("WriteTimeout=%v: expected tenant-a in GetClientCertificate context, got %v", writeTimeout, gotTenant)
		}
	}

	_ = ln.Close()
	<-serverDone
}

func TestHostClientDoContext_MultiAddrDialDeadline(t *testing.T) {
	t.Parallel()

	type dialAttempt struct {
		addr      string
		remaining time.Duration
		hasDL     bool
	}

	var attempts []dialAttempt
	var mu sync.Mutex

	client := &HostClient{
		Addr:                      "addr1:80,addr2:80",
		MaxIdemponentCallAttempts: 1,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			dl, ok := ctx.Deadline()
			var rem time.Duration
			if ok {
				rem = time.Until(dl)
			}
			mu.Lock()
			attempts = append(attempts, dialAttempt{
				addr:      addr,
				remaining: rem,
				hasDL:     ok,
			})
			idx := len(attempts)
			mu.Unlock()

			if idx == 1 {
				time.Sleep(100 * time.Millisecond)
				return nil, errors.New("first dial failed")
			}
			return nil, errors.New("second dial failed")
		},
	}

	var req Request
	var resp Response
	req.SetRequestURI("http://example.com/multi-addr")
	req.SetTimeout(180 * time.Millisecond)

	err := client.DoContext(context.Background(), &req, &resp)
	if err == nil {
		t.Fatal("expected dial error, got nil")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 2 {
		t.Fatalf("expected 2 dial attempts, got %d", len(attempts))
	}
	if attempts[0].addr != "addr1:80" || attempts[1].addr != "addr2:80" {
		t.Fatalf("unexpected dialed addresses: %+v", attempts)
	}
	if !attempts[1].hasDL {
		t.Fatal("expected second DialContext call to have a deadline")
	}
	if attempts[1].remaining <= 0 || attempts[1].remaining > 120*time.Millisecond {
		t.Fatalf("expected second dial remaining deadline in (0, 120ms], got %v", attempts[1].remaining)
	}

	t.Run("DoTimeout_FirstDialExhaustsTimeout", func(t *testing.T) {
		d := &TCPDialer{
			Concurrency:          1,
			DisableDNSResolution: true,
		}
		// Initialize concurrencyCh before occupying the only dial slot.
		_, _ = d.DialContext(context.Background(), "127.0.0.1:0")

		var dialAttempts atomic.Int32
		timeoutClient := &HostClient{
			Addr:                      "127.0.0.1:1,127.0.0.1:2",
			MaxIdemponentCallAttempts: 1,
			Dial: func(addr string) (net.Conn, error) {
				dialAttempts.Add(1)
				return d.DialTimeout(addr, 50*time.Millisecond)
			},
		}

		// Warm up HostClient address list before occupying the dialer slot.
		var timeoutReq Request
		var timeoutResp Response
		timeoutReq.SetRequestURI("http://example.com/multi-addr-timeout")
		_ = timeoutClient.Do(&timeoutReq, &timeoutResp)
		dialAttempts.Store(0)

		d.concurrencyCh <- struct{}{}
		defer func() { <-d.concurrencyCh }()

		err := timeoutClient.DoTimeout(&timeoutReq, &timeoutResp, 20*time.Millisecond)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrDialTimeout) {
			t.Fatalf("expected ErrTimeout rather than ErrDialTimeout, got %v", err)
		}
		if got := dialAttempts.Load(); got != 1 {
			t.Fatalf("expected 1 dial attempt, got %d", got)
		}
	})

	t.Run("DoContext_FirstDialExhaustsCallerDeadline", func(t *testing.T) {
		var dialAttempts atomic.Int32
		ctxClient := &HostClient{
			Addr:                      "addr1:80,addr2:80",
			MaxIdemponentCallAttempts: 1,
			Dial: func(addr string) (net.Conn, error) {
				dialAttempts.Add(1)
				time.Sleep(50 * time.Millisecond)
				return nil, ErrDialTimeout
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		var ctxReq Request
		var ctxResp Response
		ctxReq.SetRequestURI("http://example.com/multi-addr-ctx-timeout")

		err := ctxClient.DoContext(ctx, &ctxReq, &ctxResp)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if errors.Is(err, ErrTimeout) || errors.Is(err, ErrDialTimeout) {
			t.Fatalf("expected context.DeadlineExceeded rather than %v", err)
		}
		if got := dialAttempts.Load(); got != 1 {
			t.Fatalf("expected 1 dial attempt, got %d", got)
		}
	})
}

func TestHostClient_TLSConfigLockTimeout(t *testing.T) {
	t.Parallel()

	waitForPending := func(t *testing.T, client *HostClient) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for client.PendingRequests() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for pending request")
			}
			runtime.Gosched()
		}
	}

	t.Run("DoTimeout_ExpiresWhileWaitingForTLSConfig", func(t *testing.T) {
		var dialCalls atomic.Int32
		var gotDialTimeout atomic.Int64
		client := &HostClient{
			Addr:                      "example.com:443",
			IsTLS:                     true,
			MaxIdemponentCallAttempts: 1,
			TLSConfig:                 &tls.Config{InsecureSkipVerify: true},
			DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
				dialCalls.Add(1)
				gotDialTimeout.Store(int64(timeout))
				return nil, ErrDialTimeout
			},
		}

		client.tlsConfigMapLock.Lock()
		errCh := make(chan error, 1)
		go func() {
			var req Request
			var resp Response
			req.SetRequestURI("https://example.com/tls-lock-timeout")
			errCh <- client.DoTimeout(&req, &resp, 20*time.Millisecond)
		}()

		waitForPending(t, client)
		time.Sleep(50 * time.Millisecond)
		client.tlsConfigMapLock.Unlock()

		err := <-errCh
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v (dialCalls=%d, dialTimeout=%v)", err, dialCalls.Load(), time.Duration(gotDialTimeout.Load()))
		}
		if errors.Is(err, ErrDialTimeout) {
			t.Fatalf("expected ErrTimeout rather than ErrDialTimeout, got %v", err)
		}
		if got := dialCalls.Load(); got != 0 {
			t.Fatalf("expected 0 dial calls, got %d (dialTimeout=%v)", got, time.Duration(gotDialTimeout.Load()))
		}
	})

	t.Run("DoContext_DeadlineExpiresWhileWaitingForTLSConfig", func(t *testing.T) {
		var dialCalls atomic.Int32
		client := &HostClient{
			Addr:                      "example.com:443",
			IsTLS:                     true,
			MaxIdemponentCallAttempts: 1,
			TLSConfig:                 &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				dialCalls.Add(1)
				return nil, errors.New("unexpected dial")
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		client.tlsConfigMapLock.Lock()
		errCh := make(chan error, 1)
		go func() {
			var req Request
			var resp Response
			req.SetRequestURI("https://example.com/tls-lock-ctx-deadline")
			errCh <- client.DoContext(ctx, &req, &resp)
		}()

		waitForPending(t, client)
		time.Sleep(50 * time.Millisecond)
		client.tlsConfigMapLock.Unlock()

		err := <-errCh
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v (dialCalls=%d)", err, dialCalls.Load())
		}
		if errors.Is(err, ErrTimeout) {
			t.Fatalf("expected context.DeadlineExceeded rather than ErrTimeout, got %v", err)
		}
		if got := dialCalls.Load(); got != 0 {
			t.Fatalf("expected 0 dial calls, got %d", got)
		}
	})

	t.Run("DoContext_CanceledWhileWaitingForTLSConfig", func(t *testing.T) {
		var dialCalls atomic.Int32
		client := &HostClient{
			Addr:                      "example.com:443",
			IsTLS:                     true,
			MaxIdemponentCallAttempts: 1,
			TLSConfig:                 &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				dialCalls.Add(1)
				return nil, errors.New("unexpected dial")
			},
		}

		ctx, cancel := context.WithCancel(context.Background())

		client.tlsConfigMapLock.Lock()
		errCh := make(chan error, 1)
		go func() {
			var req Request
			var resp Response
			req.SetRequestURI("https://example.com/tls-lock-ctx-cancel")
			errCh <- client.DoContext(ctx, &req, &resp)
		}()

		waitForPending(t, client)
		cancel()
		time.Sleep(10 * time.Millisecond)
		client.tlsConfigMapLock.Unlock()

		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v (dialCalls=%d)", err, dialCalls.Load())
		}
		if got := dialCalls.Load(); got != 0 {
			t.Fatalf("expected 0 dial calls, got %d", got)
		}
	})

	t.Run("NormalTLSDial", func(t *testing.T) {
		certData, keyData, err := GenerateTestCertificate("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		cert, err := tls.X509KeyPair(certData, keyData)
		if err != nil {
			t.Fatal(err)
		}
		serverTLSConfig := &tls.Config{
			Certificates: []tls.Certificate{cert},
		}

		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("cannot listen: %v", err)
		}
		defer ln.Close()

		tlsLn := tls.NewListener(ln, serverTLSConfig)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("ok")
			},
		}
		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			_ = s.Serve(tlsLn)
		}()
		defer func() {
			_ = tlsLn.Close()
			<-serverDone
		}()

		var timeoutDialCalls atomic.Int32
		timeoutClient := &HostClient{
			Addr:      ln.Addr().String(),
			IsTLS:     true,
			TLSConfig: &tls.Config{InsecureSkipVerify: true},
			DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
				timeoutDialCalls.Add(1)
				return net.DialTimeout("tcp4", addr, timeout)
			},
		}
		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/ok")
		if err := timeoutClient.DoTimeout(&req, &resp, 2*time.Second); err != nil {
			t.Fatalf("DoTimeout failed: %v", err)
		}
		if resp.StatusCode() != StatusOK || string(resp.Body()) != "ok" {
			t.Fatalf("unexpected DoTimeout response: status=%d body=%q", resp.StatusCode(), resp.Body())
		}
		if got := timeoutDialCalls.Load(); got != 1 {
			t.Fatalf("expected 1 DoTimeout dial call, got %d", got)
		}

		var ctxDialCalls atomic.Int32
		ctxClient := &HostClient{
			Addr:      ln.Addr().String(),
			IsTLS:     true,
			TLSConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				ctxDialCalls.Add(1)
				var d net.Dialer
				return d.DialContext(ctx, "tcp4", addr)
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req.Reset()
		resp.Reset()
		req.SetRequestURI("https://" + ln.Addr().String() + "/ok")
		if err := ctxClient.DoContext(ctx, &req, &resp); err != nil {
			t.Fatalf("DoContext failed: %v", err)
		}
		if resp.StatusCode() != StatusOK || string(resp.Body()) != "ok" {
			t.Fatalf("unexpected DoContext response: status=%d body=%q", resp.StatusCode(), resp.Body())
		}
		if got := ctxDialCalls.Load(); got != 1 {
			t.Fatalf("expected 1 DoContext dial call, got %d", got)
		}
	})
}

func TestHostClientDoContext_TLSClientHelloCloseRetries(t *testing.T) {
	t.Parallel()

	certData, keyData, err := GenerateTestCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certData, keyData)
	if err != nil {
		t.Fatal(err)
	}
	serverTLSConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}
	defer ln.Close()

	var connCount atomic.Int32
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("ok")
			},
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := connCount.Add(1)
			go func(conn net.Conn, attempt int32) {
				if attempt == 1 {
					buf := make([]byte, 512)
					_, _ = conn.Read(buf)
					_ = conn.Close()
					return
				}
				tlsConn := tls.Server(conn, serverTLSConfig)
				_ = s.ServeConn(tlsConn)
			}(c, n)
		}
	}()

	client := &HostClient{
		Addr:         ln.Addr().String(),
		IsTLS:        true,
		WriteTimeout: 0,
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var req Request
	var resp Response
	req.SetRequestURI("https://" + ln.Addr().String() + "/retry-tls-ctx")

	if err := client.DoContext(ctx, &req, &resp); err != nil {
		t.Fatalf("expected DoContext to retry and succeed on second TLS connection, got: %v", err)
	}
	if resp.StatusCode() != StatusOK || string(resp.Body()) != "ok" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode(), string(resp.Body()))
	}
	if connCount.Load() != 2 {
		t.Fatalf("expected 2 connection attempts, got %d", connCount.Load())
	}

	_ = ln.Close()
	<-serverDone
}

func TestHostClientDoContext_RetryResetTimeoutCappedAtContextDeadline(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, useSetContext bool) {
		t.Helper()

		ln := fasthttputil.NewInmemoryListener()
		var connCount atomic.Int32
		serverStopCh := make(chan struct{})
		go func() {
			defer close(serverStopCh)
			s := &Server{
				Handler: func(ctx *RequestCtx) {
					ctx.SetStatusCode(StatusOK)
					ctx.SetBodyString("ok")
				},
			}
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				n := connCount.Add(1)
				go func(conn net.Conn, attempt int32) {
					if attempt == 1 {
						_ = conn.Close()
						return
					}
					_ = s.ServeConn(conn)
				}(c, n)
			}
		}()
		defer func() {
			_ = ln.Close()
			<-serverStopCh
		}()

		const (
			ctxTimeout = 500 * time.Millisecond
			firstSleep = 150 * time.Millisecond
		)

		var mu sync.Mutex
		var dialTimeouts []time.Duration
		var dialDeadlines []time.Time

		client := &HostClient{
			Addr: "inmemory",
			DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
				now := time.Now()
				mu.Lock()
				attempt := len(dialTimeouts) + 1
				dialTimeouts = append(dialTimeouts, timeout)
				dialDeadlines = append(dialDeadlines, now.Add(timeout))
				mu.Unlock()
				if attempt == 1 {
					time.Sleep(firstSleep)
				}
				return ln.Dial()
			},
			RetryIfErr: func(request *Request, attempts int, err error) (bool, bool) {
				return true, true
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
		defer cancel()
		ctxDeadline, _ := ctx.Deadline()

		var req Request
		var resp Response
		req.SetRequestURI("http://inmemory/retry-cap")

		var err error
		if useSetContext {
			req.SetContext(ctx)
			err = client.Do(&req, &resp)
		} else {
			err = client.DoContext(ctx, &req, &resp)
		}
		if err != nil {
			t.Fatalf("expected retry to succeed within remaining deadline, got: %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("expected status 200, got %d", resp.StatusCode())
		}

		mu.Lock()
		gotTimeouts := append([]time.Duration(nil), dialTimeouts...)
		gotDeadlines := append([]time.Time(nil), dialDeadlines...)
		mu.Unlock()

		if len(gotTimeouts) != 2 {
			t.Fatalf("expected 2 dial attempts, got %d (%v)", len(gotTimeouts), gotTimeouts)
		}
		if gotTimeouts[0] <= ctxTimeout-firstSleep || gotTimeouts[0] > ctxTimeout+10*time.Millisecond {
			t.Fatalf("expected first dial timeout around %v, got %v", ctxTimeout, gotTimeouts[0])
		}
		if gotTimeouts[1] <= 0 || gotTimeouts[1] > ctxTimeout-firstSleep {
			t.Fatalf("expected second dial timeout to be capped at remaining deadline (<=%v), got %v", ctxTimeout-firstSleep, gotTimeouts[1])
		}
		if gotDeadlines[1].After(ctxDeadline.Add(25 * time.Millisecond)) {
			t.Fatalf("expected second dial deadline (%v) not to exceed original context deadline (%v)", gotDeadlines[1], ctxDeadline)
		}
	}

	t.Run("DoContext", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("SetContext_Do", func(t *testing.T) {
		runCase(t, true)
	})
}

func TestHostClientDoContext_DialContextTimeoutError(t *testing.T) {
	t.Parallel()

	client := &HostClient{
		Addr: "example.invalid:80",
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	t.Run("DoTimeout", func(t *testing.T) {
		t.Parallel()

		var req Request
		var resp Response
		req.SetRequestURI("http://example.invalid/test")

		err := client.DoTimeout(&req, &resp, 20*time.Millisecond)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
	})

	t.Run("DoContext_ReqTimeoutWins", func(t *testing.T) {
		t.Parallel()

		parentCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://example.invalid/test")
		req.SetTimeout(20 * time.Millisecond)

		err := client.DoContext(parentCtx, &req, &resp)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if parentCtx.Err() != nil {
			t.Fatalf("expected parent context to remain active, got %v", parentCtx.Err())
		}
	})

	t.Run("DoContext_CallerDeadlineWins", func(t *testing.T) {
		t.Parallel()

		parentCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("http://example.invalid/test")
		req.SetTimeout(200 * time.Millisecond)

		err := client.DoContext(parentCtx, &req, &resp)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if errors.Is(err, ErrTimeout) {
			t.Fatalf("expected caller context error rather than ErrTimeout, got %v", err)
		}
	})

	t.Run("DoTimeout_DialerDeadlineExpiresFirst", func(t *testing.T) {
		t.Parallel()

		sentinelErr := errors.New("service discovery")
		dialerClient := &HostClient{
			Addr: "example.invalid:80",
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
				defer cancel()
				<-lookupCtx.Done()
				return nil, fmt.Errorf("%w: %w", sentinelErr, lookupCtx.Err())
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("http://example.invalid/test")

		err := dialerClient.DoTimeout(&req, &resp, time.Second)
		if !errors.Is(err, sentinelErr) {
			t.Fatalf("expected wrapped sentinel error, got %v", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected wrapped context.DeadlineExceeded, got %v", err)
		}
		if errors.Is(err, ErrTimeout) {
			t.Fatalf("expected original dialer error rather than ErrTimeout, got %v", err)
		}
	})

	t.Run("DoTimeout_NetOpErrorDeadlineExceeded", func(t *testing.T) {
		t.Parallel()

		opErr := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
		dialerClient := &HostClient{
			Addr: "example.invalid:80",
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				<-ctx.Done()
				return nil, opErr
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("http://example.invalid/test")

		err := dialerClient.DoTimeout(&req, &resp, 20*time.Millisecond)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
	})

	t.Run("DoTimeout_NetOpErrorDialerDeadlineExpiresFirst", func(t *testing.T) {
		t.Parallel()

		opErr := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
		dialerClient := &HostClient{
			Addr: "example.invalid:80",
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
				defer cancel()
				<-lookupCtx.Done()
				return nil, opErr
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("http://example.invalid/test")

		err := dialerClient.DoTimeout(&req, &resp, time.Second)
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected os.ErrDeadlineExceeded, got %v", err)
		}
		if _, ok := errors.AsType[*net.OpError](err); !ok {
			t.Fatalf("expected *net.OpError, got %T: %v", err, err)
		}
		if errors.Is(err, ErrTimeout) {
			t.Fatalf("expected original dialer error rather than ErrTimeout, got %v", err)
		}
	})

	t.Run("DoTimeout_DeadlineBeforeDialCtxErrSet", func(t *testing.T) {
		t.Parallel()

		const (
			goroutines = 64
			iterations = 10
		)
		var calls atomic.Int64
		dialerClient := &HostClient{
			Addr: "example.invalid:80",
			DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
				dl, ok := ctx.Deadline()
				if !ok {
					return nil, errors.New("missing dial context deadline")
				}
				timer := time.NewTimer(time.Until(dl))
				<-timer.C
				timer.Stop()
				if calls.Add(1)&1 == 0 {
					return nil, context.DeadlineExceeded
				}
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
			},
		}

		errCh := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for range goroutines {
			go func() {
				defer wg.Done()
				var req Request
				var resp Response
				req.SetRequestURI("http://example.invalid/test")
				for i := range iterations {
					err := dialerClient.DoTimeout(&req, &resp, 5*time.Millisecond)
					if !errors.Is(err, ErrTimeout) {
						select {
						case errCh <- fmt.Errorf("iteration %d: expected ErrTimeout, got %T: %v", i, err, err):
						default:
						}
						return
					}
				}
			}()
		}
		wg.Wait()
		select {
		case err := <-errCh:
			t.Fatal(err)
		default:
		}
	})
}

type testHandshakeOnlyConn struct {
	net.Conn

	handshake func() error
}

func (c *testHandshakeOnlyConn) Handshake() error {
	return c.handshake()
}

func TestHostClient_TLSHandshakeReadTimeoutWithoutWriteTimeout(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}
	defer ln.Close()

	var connsMu sync.Mutex
	var conns []net.Conn
	defer func() {
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
	}()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
			go func(conn net.Conn) {
				buf := make([]byte, 512)
				for {
					if _, readErr := conn.Read(buf); readErr != nil {
						return
					}
				}
			}(c)
		}
	}()
	defer func() {
		_ = ln.Close()
		<-serverDone
	}()

	t.Run("Do_GetClientCertificate", func(t *testing.T) {
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               20 * time.Millisecond,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &tls.Certificate{}, nil
				},
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/stalled-handshake-cert")

		start := time.Now()
		err := client.Do(&req, &resp)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("expected ReadTimeout to bound TLS handshake, took %v", elapsed)
		}
	})

	t.Run("DoContext_Background", func(t *testing.T) {
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               20 * time.Millisecond,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/stalled-handshake-ctx-bg")

		start := time.Now()
		err := client.DoContext(context.Background(), &req, &resp)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("expected ReadTimeout to bound TLS handshake, took %v", elapsed)
		}
	})

	t.Run("DoContext_CallerDeadlineWins", func(t *testing.T) {
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               200 * time.Millisecond,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/stalled-handshake-ctx-deadline")

		err := client.DoContext(ctx, &req, &resp)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})

	t.Run("DoContext_ReadTimeoutBeatsLongerCallerDeadline", func(t *testing.T) {
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               20 * time.Millisecond,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/stalled-handshake-read-wins")

		err := client.DoContext(ctx, &req, &resp)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if ctx.Err() != nil {
			t.Fatalf("expected caller context to remain active, got %v", ctx.Err())
		}
	})

	newHandshakeOnlyDial := func(tlsCfg *tls.Config) DialFunc {
		return func(addr string) (net.Conn, error) {
			rawConn, dialErr := net.Dial("tcp4", addr)
			if dialErr != nil {
				return nil, dialErr
			}
			tlsConn := tls.Client(rawConn, tlsCfg)
			return &testHandshakeOnlyConn{
				Conn:      tlsConn,
				handshake: tlsConn.Handshake,
			}, nil
		}
	}

	t.Run("Do_GetClientCertificate_HandshakeOnlyWrapper", func(t *testing.T) {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: true,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &tls.Certificate{}, nil
			},
		}
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               20 * time.Millisecond,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			Dial:                      newHandshakeOnlyDial(tlsCfg),
			TLSConfig:                 tlsCfg,
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/stalled-handshake-wrapper-cert")

		start := time.Now()
		err := client.Do(&req, &resp)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("expected ReadTimeout to bound TLS handshake, took %v", elapsed)
		}
	})

	t.Run("DoContext_Background_HandshakeOnlyWrapper", func(t *testing.T) {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: true,
		}
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               20 * time.Millisecond,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			Dial:                      newHandshakeOnlyDial(tlsCfg),
			TLSConfig:                 tlsCfg,
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/stalled-handshake-wrapper-ctx-bg")

		start := time.Now()
		err := client.DoContext(context.Background(), &req, &resp)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("expected ReadTimeout to bound TLS handshake, took %v", elapsed)
		}
	})

	t.Run("Do_GetClientCertificate_HandshakeOnlyWrapper_SlowUpload", func(t *testing.T) {
		certData, keyData, certErr := GenerateTestCertificate("127.0.0.1")
		if certErr != nil {
			t.Fatalf("cannot generate test certificate: %v", certErr)
		}
		cert, certErr := tls.X509KeyPair(certData, keyData)
		if certErr != nil {
			t.Fatalf("cannot load test certificate: %v", certErr)
		}
		tlsLnRaw, listenErr := net.Listen("tcp4", "127.0.0.1:0")
		if listenErr != nil {
			t.Fatalf("cannot listen: %v", listenErr)
		}
		tlsLn := tls.NewListener(tlsLnRaw, &tls.Config{
			Certificates: []tls.Certificate{cert},
		})
		srv := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBody(ctx.PostBody())
			},
		}
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			_ = srv.Serve(tlsLn)
		}()
		defer func() {
			_ = tlsLn.Close()
			<-srvDone
		}()

		var handshakeCalls atomic.Int32
		readTimeout := testTimeout(100 * time.Millisecond)
		uploadDelay := readTimeout * 2
		tlsCfg := &tls.Config{
			InsecureSkipVerify: true,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &tls.Certificate{}, nil
			},
		}
		client := &HostClient{
			Addr:                      tlsLnRaw.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               readTimeout,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			Dial: func(addr string) (net.Conn, error) {
				rawConn, dialErr := net.Dial("tcp4", addr)
				if dialErr != nil {
					return nil, dialErr
				}
				tlsConn := tls.Client(rawConn, tlsCfg)
				return &testHandshakeOnlyConn{
					Conn: tlsConn,
					handshake: func() error {
						handshakeCalls.Add(1)
						return tlsConn.Handshake()
					},
				}, nil
			},
			TLSConfig: tlsCfg,
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + tlsLnRaw.Addr().String() + "/slow-upload")
		req.Header.SetMethod(MethodPost)
		payload := []byte("slow-upload-payload")
		req.SetBodyStream(&delayedReader{
			delay: uploadDelay,
			r:     bytes.NewReader(payload),
		}, len(payload))

		if err := client.Do(&req, &resp); err != nil {
			t.Fatalf("expected slow upload without WriteTimeout to succeed, got %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code: %d", resp.StatusCode())
		}
		if !bytes.Equal(resp.Body(), payload) {
			t.Fatalf("unexpected response body: %q", resp.Body())
		}
		if got := handshakeCalls.Load(); got != 1 {
			t.Fatalf("expected 1 Handshake() call on first request, got %d", got)
		}

		// Reused connection must not re-run handshake or handshake deadline calculation.
		req.Reset()
		resp.Reset()
		req.SetRequestURI("https://" + tlsLnRaw.Addr().String() + "/reused")
		if err := client.Do(&req, &resp); err != nil {
			t.Fatalf("expected reused connection request to succeed, got %v", err)
		}
		if got := handshakeCalls.Load(); got != 1 {
			t.Fatalf("expected Handshake() not to be called on reused connection, got %d", got)
		}
	})

	t.Run("Do_GetClientCertificate_HandshakeOnlyWrapper_WriteTimeoutEnforced", func(t *testing.T) {
		certData, keyData, certErr := GenerateTestCertificate("127.0.0.1")
		if certErr != nil {
			t.Fatalf("cannot generate test certificate: %v", certErr)
		}
		cert, certErr := tls.X509KeyPair(certData, keyData)
		if certErr != nil {
			t.Fatalf("cannot load test certificate: %v", certErr)
		}
		tlsLnRaw, listenErr := net.Listen("tcp4", "127.0.0.1:0")
		if listenErr != nil {
			t.Fatalf("cannot listen: %v", listenErr)
		}
		tlsLn := tls.NewListener(tlsLnRaw, &tls.Config{
			Certificates: []tls.Certificate{cert},
		})
		srv := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
			},
		}
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			_ = srv.Serve(tlsLn)
		}()
		defer func() {
			_ = tlsLn.Close()
			<-srvDone
		}()

		tlsCfg := &tls.Config{
			InsecureSkipVerify: true,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &tls.Certificate{}, nil
			},
		}
		client := &HostClient{
			Addr:                      tlsLnRaw.Addr().String(),
			IsTLS:                     true,
			ReadTimeout:               500 * time.Millisecond,
			WriteTimeout:              20 * time.Millisecond,
			MaxIdemponentCallAttempts: 1,
			Dial:                      newHandshakeOnlyDial(tlsCfg),
			TLSConfig:                 tlsCfg,
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + tlsLnRaw.Addr().String() + "/slow-upload-write-timeout")
		req.Header.SetMethod(MethodPost)
		payload := []byte("slow-upload-payload")
		req.SetBodyStream(&delayedReader{
			delay: 100 * time.Millisecond,
			r:     bytes.NewReader(payload),
		}, len(payload))

		err := client.Do(&req, &resp)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout when WriteTimeout is exceeded, got %v", err)
		}
	})

	startTLSServer := func(t *testing.T) (addr string, closeFn func()) {
		t.Helper()
		certData, keyData, certErr := GenerateTestCertificate("127.0.0.1")
		if certErr != nil {
			t.Fatalf("cannot generate test certificate: %v", certErr)
		}
		cert, certErr := tls.X509KeyPair(certData, keyData)
		if certErr != nil {
			t.Fatalf("cannot load test certificate: %v", certErr)
		}
		tlsLnRaw, listenErr := net.Listen("tcp4", "127.0.0.1:0")
		if listenErr != nil {
			t.Fatalf("cannot listen: %v", listenErr)
		}
		tlsLn := tls.NewListener(tlsLnRaw, &tls.Config{
			Certificates: []tls.Certificate{cert},
		})
		srv := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("ok")
			},
		}
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			_ = srv.Serve(tlsLn)
		}()
		return tlsLnRaw.Addr().String(), func() {
			_ = tlsLn.Close()
			<-srvDone
		}
	}

	expiredReadDeadlineDial := func(addr string) (net.Conn, error) {
		rawConn, dialErr := net.Dial("tcp4", addr)
		if dialErr != nil {
			return nil, dialErr
		}
		if err := rawConn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		return rawConn, nil
	}

	t.Run("Do_GetClientCertificate_ExpiredDialReadDeadline", func(t *testing.T) {
		addr, closeServer := startTLSServer(t)
		defer closeServer()

		client := &HostClient{
			Addr:                      addr,
			IsTLS:                     true,
			ReadTimeout:               time.Second,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			Dial:                      expiredReadDeadlineDial,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &tls.Certificate{}, nil
				},
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + addr + "/expired-dial-read-deadline")

		if err := client.Do(&req, &resp); err != nil {
			t.Fatalf("expected Do with expired dial read deadline to succeed, got %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code: %d", resp.StatusCode())
		}
		if string(resp.Body()) != "ok" {
			t.Fatalf("unexpected response body: %q", resp.Body())
		}
	})

	t.Run("DoContext_Background_ExpiredDialReadDeadline", func(t *testing.T) {
		addr, closeServer := startTLSServer(t)
		defer closeServer()

		client := &HostClient{
			Addr:                      addr,
			IsTLS:                     true,
			ReadTimeout:               0,
			WriteTimeout:              0,
			MaxIdemponentCallAttempts: 1,
			Dial:                      expiredReadDeadlineDial,
			TLSConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + addr + "/expired-dial-read-deadline-ctx-bg")

		if err := client.DoContext(context.Background(), &req, &resp); err != nil {
			t.Fatalf("expected DoContext with expired dial read deadline to succeed, got %v", err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code: %d", resp.StatusCode())
		}
		if string(resp.Body()) != "ok" {
			t.Fatalf("unexpected response body: %q", resp.Body())
		}
	})
}

type delayedReader struct {
	delay time.Duration
	r     io.Reader
	once  sync.Once
}

func (d *delayedReader) Read(p []byte) (int, error) {
	d.once.Do(func() {
		time.Sleep(d.delay)
	})
	return d.r.Read(p)
}

func TestTCPDialer_DialContextSlotTimeoutCallerDeadlineWins(t *testing.T) {
	t.Parallel()

	d := &TCPDialer{
		Concurrency:          1,
		DisableDNSResolution: true,
	}
	_, _ = d.DialContext(context.Background(), "127.0.0.1:0")

	d.concurrencyCh <- struct{}{}
	defer func() { <-d.concurrencyCh }()

	for i := range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, err := d.DialContextTimeout(ctx, "127.0.0.1:1", 200*time.Millisecond)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("iteration %d: expected context.DeadlineExceeded when caller deadline wins, got %v", i, err)
		}
		if errors.Is(err, ErrDialTimeout) {
			t.Fatalf("iteration %d: expected caller deadline error rather than ErrDialTimeout, got %v", i, err)
		}
	}

	longCtx, longCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer longCancel()
	_, err := d.DialContextTimeout(longCtx, "127.0.0.1:1", 10*time.Millisecond)
	if !errors.Is(err, ErrDialTimeout) {
		t.Fatalf("expected ErrDialTimeout when dial timeout wins, got %v", err)
	}
	if longCtx.Err() != nil {
		t.Fatalf("expected caller context to remain active, got %v", longCtx.Err())
	}
}

func TestHostClient_WantConnCancelClearsContext(t *testing.T) {
	t.Parallel()

	type ctxKey struct{}
	payload := make([]byte, 1024)

	releaseInFlight := make(chan struct{})
	inFlightStarted := make(chan struct{})
	var dialCount atomic.Int32

	client := &HostClient{
		Addr:               "example.com:80",
		MaxConns:           1,
		MaxConnWaitTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			if dialCount.Add(1) == 1 {
				close(inFlightStarted)
				<-releaseInFlight
			}
			c1, c2 := net.Pipe()
			go func() {
				var req Request
				br := bufio.NewReader(c2)
				_ = req.Read(br)
				var resp Response
				resp.SetStatusCode(StatusOK)
				bw := bufio.NewWriter(c2)
				_ = resp.Write(bw)
				_ = bw.Flush()
				_ = c2.Close()
			}()
			return c1, nil
		},
	}

	firstDone := make(chan error, 1)
	go func() {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/first")
		firstDone <- client.Do(&req, &resp)
	}()

	<-inFlightStarted

	waiter1Done := make(chan error, 1)
	go func() {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/waiter1")
		waiter1Done <- client.DoContext(context.Background(), &req, &resp)
	}()

	// Wait until waiter1 is queued at the front of connsWait.
	deadline := time.Now().Add(2 * time.Second)
	for {
		client.connsLock.Lock()
		qLen := 0
		if client.connsWait != nil {
			qLen = client.connsWait.len()
		}
		client.connsLock.Unlock()
		if qLen >= 1 {
			break
		}
		if time.Now().After(deadline) {
			close(releaseInFlight)
			t.Fatal("timed out waiting for first waiter to queue")
		}
		time.Sleep(time.Millisecond)
	}

	waiter2Ctx, cancelWaiter2 := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, payload))
	waiter2Done := make(chan error, 1)
	go func() {
		var req Request
		var resp Response
		req.SetRequestURI("http://example.com/waiter2")
		waiter2Done <- client.DoContext(waiter2Ctx, &req, &resp)
	}()

	// Wait until waiter2 is queued behind waiter1.
	deadline = time.Now().Add(2 * time.Second)
	for {
		client.connsLock.Lock()
		qLen := 0
		if client.connsWait != nil {
			qLen = client.connsWait.len()
		}
		client.connsLock.Unlock()
		if qLen >= 2 {
			break
		}
		if time.Now().After(deadline) {
			cancelWaiter2()
			close(releaseInFlight)
			t.Fatal("timed out waiting for second waiter to queue")
		}
		time.Sleep(time.Millisecond)
	}

	cancelWaiter2()
	if err := <-waiter2Done; !errors.Is(err, context.Canceled) {
		close(releaseInFlight)
		t.Fatalf("expected context.Canceled for waiter2, got %v", err)
	}

	client.connsLock.Lock()
	var queued []*wantConn
	if client.connsWait != nil {
		queued = append(queued, client.connsWait.head[client.connsWait.headPos:]...)
		queued = append(queued, client.connsWait.tail...)
	}
	client.connsLock.Unlock()

	if len(queued) != 2 {
		close(releaseInFlight)
		t.Fatalf("expected 2 waiters in queue (live front + canceled second), got %d", len(queued))
	}
	queued[1].mu.Lock()
	secondCtx := queued[1].ctx
	queued[1].mu.Unlock()
	if secondCtx != nil {
		close(releaseInFlight)
		t.Fatalf("expected canceled waiter to clear ctx, got %v", secondCtx)
	}

	close(releaseInFlight)
	if err := <-firstDone; err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	if err := <-waiter1Done; err != nil {
		t.Fatalf("waiter1 request failed: %v", err)
	}
}

func TestHostClientDialContext_AddMissingPort(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("dial stopped")
	cases := []struct {
		name     string
		addr     string
		isTLS    bool
		wantAddr string
	}{
		{
			name:     "HTTPMissingPort",
			addr:     "example.com",
			isTLS:    false,
			wantAddr: "example.com:80",
		},
		{
			name:     "HTTPSMissingPort",
			addr:     "example.com",
			isTLS:    true,
			wantAddr: "example.com:443",
		},
		{
			name:     "ExplicitPortPreserved",
			addr:     "example.com:8080",
			isTLS:    true,
			wantAddr: "example.com:8080",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotAddr string
			client := &HostClient{
				Addr:  tc.addr,
				IsTLS: tc.isTLS,
				DialContext: func(_ context.Context, addr string) (net.Conn, error) {
					gotAddr = addr
					return nil, sentinel
				},
			}
			var req Request
			var resp Response
			scheme := "http"
			if tc.isTLS {
				scheme = "https"
			}
			req.SetRequestURI(scheme + "://" + tc.addr + "/")

			err := client.DoContext(context.Background(), &req, &resp)
			if !errors.Is(err, sentinel) {
				t.Fatalf("expected %v, got %v", sentinel, err)
			}
			if gotAddr != tc.wantAddr {
				t.Fatalf("DialContext got addr %q, want %q", gotAddr, tc.wantAddr)
			}
		})
	}
}

type testWrappedError struct {
	err error
}

func (e testWrappedError) Error() string { return e.err.Error() }
func (e testWrappedError) Unwrap() error { return e.err }

type testNonTimeoutDeadlineTLSConn struct {
	*tls.Conn
}

func (c *testNonTimeoutDeadlineTLSConn) HandshakeContext(ctx context.Context) error {
	<-ctx.Done()
	return testWrappedError{err: ctx.Err()}
}

type delayedDeadlineContext struct {
	deadline time.Time
}

func (c delayedDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (delayedDeadlineContext) Done() <-chan struct{}         { return nil }
func (delayedDeadlineContext) Err() error                    { return nil }
func (delayedDeadlineContext) Value(any) any                 { return nil }

func TestTCPDialer_DialContextConcurrentDeadlineExceeded(t *testing.T) {
	t.Parallel()

	const (
		goroutines = 100
		iterations = 10
	)
	runConcurrent := func(t *testing.T, d *TCPDialer, addr string, makeCtx func() (context.Context, context.CancelFunc)) {
		t.Helper()
		errCh := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for range goroutines {
			go func() {
				defer wg.Done()
				for i := range iterations {
					ctx, cancel := makeCtx()
					conn, err := d.DialContext(ctx, addr)
					cancel()
					if conn != nil {
						_ = conn.Close()
						select {
						case errCh <- fmt.Errorf("iteration %d: unexpected connection to %s", i, addr):
						default:
						}
						return
					}
					if !errors.Is(err, context.DeadlineExceeded) {
						select {
						case errCh <- fmt.Errorf("iteration %d: expected context.DeadlineExceeded, got %T: %v", i, err, err):
						default:
						}
						return
					}
					if errors.Is(err, ErrDialTimeout) {
						select {
						case errCh <- fmt.Errorf("iteration %d: expected context.DeadlineExceeded rather than ErrDialTimeout, got %T: %v", i, err, err):
						default:
						}
						return
					}
				}
			}()
		}
		wg.Wait()
		select {
		case err := <-errCh:
			t.Fatal(err)
		default:
		}
	}

	withTimeout := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 5*time.Millisecond)
	}
	withDelayedDeadline := func() (context.Context, context.CancelFunc) {
		return delayedDeadlineContext{deadline: time.Now().Add(5 * time.Millisecond)}, func() {}
	}

	t.Run("dial_with_timeout", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int64
		d := &TCPDialer{
			DisableDNSResolution: true,
			dialContextFunc: func(ctx context.Context, network, _ string) (net.Conn, error) {
				calls.Add(1)
				<-ctx.Done()
				return nil, &net.OpError{Op: "dial", Net: network, Err: os.ErrDeadlineExceeded}
			},
		}
		runConcurrent(t, d, "127.0.0.1:0", withTimeout)
		if calls.Load() == 0 {
			t.Fatal("expected dialContextFunc to be invoked")
		}
	})
	t.Run("dial_delayed_ctx_err", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int64
		d := &TCPDialer{
			DisableDNSResolution: true,
			dialContextFunc: func(ctx context.Context, network, _ string) (net.Conn, error) {
				calls.Add(1)
				<-ctx.Done()
				return nil, &net.OpError{Op: "dial", Net: network, Err: os.ErrDeadlineExceeded}
			},
		}
		runConcurrent(t, d, "127.0.0.1:0", withDelayedDeadline)
		if calls.Load() == 0 {
			t.Fatal("expected dialContextFunc to be invoked")
		}
	})
	t.Run("resolve_delayed_ctx_err", func(t *testing.T) {
		t.Parallel()
		d := &TCPDialer{Resolver: blockingResolver{}}
		runConcurrent(t, d, "example.invalid:80", withDelayedDeadline)
	})
}

func TestHostClientDo_TLSClientIncompleteHandshakeWriteTimeout(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}

	var connsMu sync.Mutex
	var conns []net.Conn
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
			go func(conn net.Conn) {
				buf := make([]byte, 512)
				for {
					if _, readErr := conn.Read(buf); readErr != nil {
						return
					}
				}
			}(c)
		}
	}()
	defer func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
		<-serverDone
	}()

	newTLSConfig := func() *tls.Config {
		return &tls.Config{
			InsecureSkipVerify: true,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &tls.Certificate{}, nil
			},
		}
	}

	t.Run("Do_TLSClient", func(t *testing.T) {
		tlsCfg := newTLSConfig()
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			TLSConfig:                 tlsCfg,
			WriteTimeout:              30 * time.Millisecond,
			MaxIdemponentCallAttempts: 1,
			Dial: func(addr string) (net.Conn, error) {
				rawConn, dialErr := net.Dial("tcp4", addr)
				if dialErr != nil {
					return nil, dialErr
				}
				return tls.Client(rawConn, tlsCfg), nil
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/incomplete-handshake")

		err := client.Do(&req, &resp)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrTLSHandshakeTimeout) {
			t.Fatalf("expected ErrTimeout instead of ErrTLSHandshakeTimeout, got %v", err)
		}
	})

	t.Run("Do_NonTimeoutDeadlineExceeded", func(t *testing.T) {
		tlsCfg := newTLSConfig()
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			TLSConfig:                 tlsCfg,
			WriteTimeout:              30 * time.Millisecond,
			MaxIdemponentCallAttempts: 1,
			Dial: func(addr string) (net.Conn, error) {
				rawConn, dialErr := net.Dial("tcp4", addr)
				if dialErr != nil {
					return nil, dialErr
				}
				return &testNonTimeoutDeadlineTLSConn{Conn: tls.Client(rawConn, tlsCfg)}, nil
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/non-timeout-deadline")

		err := client.Do(&req, &resp)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrTLSHandshakeTimeout) {
			t.Fatalf("expected ErrTimeout instead of ErrTLSHandshakeTimeout, got %v", err)
		}
	})

	t.Run("DoContext_WriteTimeout", func(t *testing.T) {
		tlsCfg := newTLSConfig()
		client := &HostClient{
			Addr:                      ln.Addr().String(),
			IsTLS:                     true,
			TLSConfig:                 tlsCfg,
			WriteTimeout:              30 * time.Millisecond,
			MaxIdemponentCallAttempts: 1,
			Dial: func(addr string) (net.Conn, error) {
				rawConn, dialErr := net.Dial("tcp4", addr)
				if dialErr != nil {
					return nil, dialErr
				}
				return tls.Client(rawConn, tlsCfg), nil
			},
		}

		var req Request
		var resp Response
		req.SetRequestURI("https://" + ln.Addr().String() + "/incomplete-handshake-ctx")

		err := client.DoContext(context.Background(), &req, &resp)
		if !errors.Is(err, ErrTLSHandshakeTimeout) {
			t.Fatalf("expected ErrTLSHandshakeTimeout, got %v", err)
		}
	})
}
