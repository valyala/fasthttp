package fasthttp

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests in this file serve real connections. A server with many
// connections waits on these for the next request without holding buffers: on
// TLS connections with a tlsIdleReader, and on others with an idleWaiter where
// the platform allows it. The tests apply to every platform: elsewhere they
// cover the wait the server falls back to.

// eachIdleTestNetwork runs f for connections that are waited for in different
// ways.
func eachIdleTestNetwork(t *testing.T, f func(t *testing.T, network string)) {
	t.Helper()

	for _, network := range []string{"tcp4", "tls"} {
		t.Run(network, func(t *testing.T) {
			t.Parallel()

			f(t, network)
		})
	}
}

// serveIdleTest serves s on a loopback listener of the given network until
// the test ends and returns the listener's address. It first makes s count
// many open connections (see idleTestManyConns).
func serveIdleTest(t *testing.T, s *Server, network string) net.Addr {
	t.Helper()

	idleTestManyConns(t, s)
	return serveIdleTestListener(t, s, listenIdleTest(t, network))
}

// idleTestManyConns raises s's count of open connections to the number at
// which it releases the buffers and the context of an idle connection, so
// that a test doesn't have to open that many. The returned function lowers
// the count again, and so does the end of the test.
func idleTestManyConns(t *testing.T, s *Server) (undo func()) {
	t.Helper()

	s.open.Add(idleReleaseMinConns)
	var once sync.Once
	undo = func() { once.Do(func() { s.open.Add(-idleReleaseMinConns) }) }
	t.Cleanup(undo)
	return undo
}

// listenIdleTest listens on the given network, or for TLS connections over
// TCP if that is "tls".
func listenIdleTest(t *testing.T, network string) net.Listener {
	t.Helper()

	address := "127.0.0.1:0"
	switch network {
	case "tls":
		cert, err := idleTestCertificate()
		if err != nil {
			t.Fatal(err)
		}
		return idleTestTLSListener{tls.NewListener(listenIdleTest(t, "tcp4"), &tls.Config{
			Certificates: []tls.Certificate{cert},
		})}
	case "unix":
		address = idleTestSocketPath(t)
	}
	ln, err := net.Listen(network, address)
	if err != nil {
		if network == "unix" {
			t.Skipf("cannot listen on a unix socket: %v", err)
		}
		t.Fatal(err)
	}
	return ln
}

var idleTestCertificate = sync.OnceValues(func() (tls.Certificate, error) {
	cert, key, err := GenerateTestCertificate("localhost")
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(cert, key)
})

// idleTestTLSListener has dialIdleTest make TLS connections to its address.
type idleTestTLSListener struct{ net.Listener }

func (ln idleTestTLSListener) Addr() net.Addr { return idleTestTLSAddr{ln.Listener.Addr()} }

type idleTestTLSAddr struct{ net.Addr }

// idleTestSocketPath returns a path for a unix socket that is removed when
// the test ends.
func idleTestSocketPath(t *testing.T) string {
	t.Helper()

	// Not t.TempDir(): its path can exceed the sockaddr_un limit.
	f, err := os.CreateTemp("", "fh*.sock") //nolint:usetesting // t.TempDir() is too long for sockaddr_un
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	f.Close()
	os.Remove(path)
	t.Cleanup(func() { os.Remove(path) })
	return path
}

func serveIdleTestListener(t *testing.T, s *Server, ln net.Listener) net.Addr {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()
	t.Cleanup(func() {
		ln.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("unexpected error from Serve: %v", err)
			}
		case <-time.After(testTimeout(5 * time.Second)):
			t.Error("Serve did not return after its listener was closed")
		}
	})
	return ln.Addr()
}

func dialIdleTest(t *testing.T, addr net.Addr) net.Conn {
	t.Helper()

	c, err := net.Dial(addr.Network(), addr.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, ok := addr.(idleTestTLSAddr); ok {
		tlsConn := tls.Client(c, &tls.Config{InsecureSkipVerify: true})
		if err := tlsConn.Handshake(); err != nil {
			t.Fatal(err)
		}
		return tlsConn
	}
	return c
}

// idleTestPause is long enough for a server that has answered a request to
// find that the next one isn't there yet.
const idleTestPause = 10 * time.Millisecond

// idleTestEcho answers with the request target and body, so that each
// response identifies its request.
func idleTestEcho(ctx *RequestCtx) {
	ctx.Response.AppendBody(ctx.RequestURI())
	ctx.Response.AppendBodyString("|")
	ctx.Response.AppendBody(ctx.PostBody())
}

func idleTestRequest(uri string, body []byte) []byte {
	req := fmt.Appendf(nil, "POST %s HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", uri, len(body))
	return append(req, body...)
}

func idleTestRoundTrip(t *testing.T, c net.Conn, br *bufio.Reader, uri string, body []byte) {
	t.Helper()

	if _, err := c.Write(idleTestRequest(uri, body)); err != nil {
		t.Fatalf("unexpected error when writing the request for %q: %v", uri, err)
	}
	idleTestVerifyEcho(t, br, uri, body)
}

func idleTestVerifyEcho(t *testing.T, br *bufio.Reader, uri string, body []byte) {
	t.Helper()

	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error when reading the response for %q: %v", uri, err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code %d for %q. Expecting %d", resp.StatusCode(), uri, StatusOK)
	}
	if want := uri + "|" + string(body); string(resp.Body()) != want {
		t.Fatalf("unexpected response for %q: %d bytes, %.80q. Expecting %d bytes, %.80q",
			uri, len(resp.Body()), resp.Body(), len(want), want)
	}
}

// idleTestBody returns a body that differs from one request to the next in
// both length and content, and is sometimes larger than the read buffer.
func idleTestBody(conn, request int) []byte {
	return bytes.Repeat([]byte{byte('a' + (conn+request)%26)}, (conn*977+request*4099)%10000)
}

func TestServerIdleWaitKeepAlive(t *testing.T) {
	t.Parallel()

	for _, network := range []string{"tcp4", "unix", "tls"} {
		for _, reduceMemoryUsage := range []bool{false, true} {
			for _, maxConnsPerIP := range []int{0, 8} {
				// A server with few connections lets each one keep its
				// buffers, unless ReduceMemoryUsage is set.
				for _, manyConns := range []bool{false, true} {
					name := fmt.Sprintf("%s/ReduceMemoryUsage=%v/MaxConnsPerIP=%d/ManyConns=%v",
						network, reduceMemoryUsage, maxConnsPerIP, manyConns)
					t.Run(name, func(t *testing.T) {
						t.Parallel()

						testServerIdleWaitKeepAlive(t, network, reduceMemoryUsage, maxConnsPerIP, manyConns)
					})
				}
			}
		}
	}
}

func testServerIdleWaitKeepAlive(t *testing.T, network string, reduceMemoryUsage bool, maxConnsPerIP int, manyConns bool) {
	type seen struct {
		connTime   time.Time
		connID     uint64
		requestNum uint64
	}
	seenCh := make(chan seen, 16)
	s := &Server{
		ReduceMemoryUsage: reduceMemoryUsage,
		MaxConnsPerIP:     maxConnsPerIP,
		Handler: func(ctx *RequestCtx) {
			seenCh <- seen{connTime: ctx.ConnTime(), connID: ctx.ConnID(), requestNum: ctx.ConnRequestNum()}
			idleTestEcho(ctx)
		},
	}
	if manyConns {
		idleTestManyConns(t, s)
	}
	addr := serveIdleTestListener(t, s, listenIdleTest(t, network))

	start := time.Now()
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)
	var first seen
	for i := range 6 {
		if i > 0 {
			// Pause so that the server finds nothing to read and has
			// to wait for this request.
			time.Sleep(idleTestPause)
		}
		idleTestRoundTrip(t, c, br, "/request/"+strconv.Itoa(i), idleTestBody(1, i))

		got := <-seenCh
		if i == 0 {
			first = got
			if first.connTime.Before(start) || first.connTime.After(time.Now()) {
				t.Fatalf("unexpected connection time %v. Expecting one since %v", first.connTime, start)
			}
		}
		// The request may be served with a different RequestCtx than the
		// previous one, and it must still report the right connection.
		if !got.connTime.Equal(first.connTime) {
			t.Fatalf("unexpected connection time %v in request %d. Expecting %v", got.connTime, i, first.connTime)
		}
		if got.connID != first.connID {
			t.Fatalf("unexpected connection id %d in request %d. Expecting %d", got.connID, i, first.connID)
		}
		if got.requestNum != uint64(i)+1 {
			t.Fatalf("unexpected request number %d. Expecting %d", got.requestNum, i+1)
		}
	}
}

// Connections that alternate between waiting and being served swap buffers
// and contexts with each other. None of them may see another connection's
// request.
func TestServerIdleWaitConcurrentConnections(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitConcurrentConnections)
}

func testServerIdleWaitConcurrentConnections(t *testing.T, network string) {
	for _, reduceMemoryUsage := range []bool{false, true} {
		t.Run(fmt.Sprintf("ReduceMemoryUsage=%v", reduceMemoryUsage), func(t *testing.T) {
			t.Parallel()

			s := &Server{
				ReduceMemoryUsage: reduceMemoryUsage,
				Handler:           idleTestEcho,
			}
			addr := serveIdleTest(t, s, network)

			const conns = 24
			requests := 40
			if testing.Short() {
				requests = 10
			}
			var wg sync.WaitGroup
			for i := range conns {
				c := dialIdleTest(t, addr)
				wg.Go(func() {
					br := bufio.NewReader(c)
					for j := range requests {
						uri := fmt.Sprintf("/conn/%d/request/%d", i, j)
						body := idleTestBody(i, j)
						req := idleTestRequest(uri, body)
						// Every third request arrives in two parts.
						split := len(req)
						if j%3 == 0 {
							split = len(req) / 2
						}
						if _, err := c.Write(req[:split]); err != nil {
							t.Errorf("unexpected error when writing the request for %q: %v", uri, err)
							return
						}
						if split < len(req) {
							time.Sleep(time.Millisecond)
							if _, err := c.Write(req[split:]); err != nil {
								t.Errorf("unexpected error when writing the request for %q: %v", uri, err)
								return
							}
						}

						var resp Response
						if err := resp.Read(br); err != nil {
							t.Errorf("unexpected error when reading the response for %q: %v", uri, err)
							return
						}
						if want := uri + "|" + string(body); string(resp.Body()) != want {
							t.Errorf("unexpected response for %q: %d bytes, %.80q. Expecting %d bytes, %.80q",
								uri, len(resp.Body()), resp.Body(), len(want), want)
							return
						}
						// Some of the connections wait for their next
						// request, others find it already there.
						time.Sleep(time.Duration((i+j)%3) * time.Millisecond)
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestServerIdleWaitPipelinedAndPartialRequests(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitPipelinedAndPartialRequests)
}

func testServerIdleWaitPipelinedAndPartialRequests(t *testing.T, network string) {
	s := &Server{Handler: idleTestEcho}
	addr := serveIdleTest(t, s, network)
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)

	// Send only the first byte of a request, then the rest after a pause.
	req := idleTestRequest("/first-byte", []byte("body"))
	if _, err := c.Write(req[:1]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(idleTestPause)
	if _, err := c.Write(req[1:]); err != nil {
		t.Fatal(err)
	}
	idleTestVerifyEcho(t, br, "/first-byte", []byte("body"))
	time.Sleep(idleTestPause)

	// Send three requests at once, followed by the start of a fourth. The
	// fourth stops inside its header: given a complete header, the server
	// would wait for the body before sending the responses it already has.
	batch := make([]byte, 0, 512)
	for i := range 3 {
		batch = append(batch, idleTestRequest("/pipelined/"+strconv.Itoa(i), []byte("abc"))...)
	}
	last := idleTestRequest("/pipelined/last", idleTestBody(3, 3))
	const lastStart = len("POST /pipelined/last HTTP/1.1\r\nHost: ")
	batch = append(batch, last[:lastStart]...)
	if _, err := c.Write(batch); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		idleTestVerifyEcho(t, br, "/pipelined/"+strconv.Itoa(i), []byte("abc"))
	}
	time.Sleep(idleTestPause)
	if _, err := c.Write(last[lastStart:]); err != nil {
		t.Fatal(err)
	}
	idleTestVerifyEcho(t, br, "/pipelined/last", idleTestBody(3, 3))

	// The connection still serves a request after that.
	time.Sleep(idleTestPause)
	idleTestRoundTrip(t, c, br, "/after", nil)
}

func TestServerIdleWaitStreamRequestBody(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitStreamRequestBody)
}

func testServerIdleWaitStreamRequestBody(t *testing.T, network string) {
	s := &Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			body, err := io.ReadAll(ctx.RequestBodyStream())
			if err != nil {
				ctx.Error(err.Error(), StatusInternalServerError)
				return
			}
			ctx.Response.AppendBody(ctx.RequestURI())
			ctx.Response.AppendBodyString("|")
			ctx.Response.AppendBody(body)
		},
	}
	addr := serveIdleTest(t, s, network)
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)

	for i := range 4 {
		uri := "/stream/" + strconv.Itoa(i)
		body := bytes.Repeat([]byte{byte('a' + i)}, 20000+i)
		req := idleTestRequest(uri, body)
		// The body arrives after the handler has started reading it.
		split := len(req) - len(body) + 100
		if _, err := c.Write(req[:split]); err != nil {
			t.Fatal(err)
		}
		time.Sleep(idleTestPause)
		if _, err := c.Write(req[split:]); err != nil {
			t.Fatal(err)
		}
		idleTestVerifyEcho(t, br, uri, body)
		time.Sleep(idleTestPause)
	}
}

// A handler that has timed out may still read the streamed request body
// after the server has answered for it and stopped serving the connection.
func TestServerIdleWaitTimedOutHandlerKeepsReading(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitTimedOutHandlerKeepsReading)
}

func testServerIdleWaitTimedOutHandlerKeepsReading(t *testing.T, network string) {
	proceed := make(chan struct{})
	letProceed := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(letProceed)
	read := make(chan error, 1)
	s := &Server{
		StreamRequestBody: true,
		Handler: TimeoutHandler(func(ctx *RequestCtx) {
			// Read only once the server is done with the connection.
			<-proceed
			_, err := io.Copy(io.Discard, ctx.RequestBodyStream())
			read <- err
		}, 5*idleTestPause, "timed out"),
	}
	addr := serveIdleTest(t, s, network)
	c := dialIdleTest(t, addr)
	if err := c.SetDeadline(time.Now().Add(testTimeout(10 * time.Second))); err != nil {
		t.Fatal(err)
	}

	// A request with a body larger than the read buffer, after a pause that
	// lets the server wait for it.
	time.Sleep(idleTestPause)
	if _, err := c.Write(idleTestRequest("/slow", bytes.Repeat([]byte("b"), 20000))); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := resp.Read(bufio.NewReader(c)); err != nil {
		t.Fatalf("unexpected error when reading the response: %v", err)
	}
	if resp.StatusCode() != StatusRequestTimeout {
		t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusRequestTimeout)
	}
	// The server closes the connection, as the handler may still read it.
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("unexpected data from a connection the server should have closed")
	}

	// The handler reads what is left of the body from the closed connection:
	// whatever that returns, it has to return.
	letProceed()
	select {
	case <-read:
	case <-time.After(testTimeout(10 * time.Second)):
		t.Fatal("the timed out handler did not finish reading")
	}
}

func TestServerIdleWaitHijack(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitHijack)
}

func testServerIdleWaitHijack(t *testing.T, network string) {
	for _, reduceMemoryUsage := range []bool{false, true} {
		t.Run(fmt.Sprintf("ReduceMemoryUsage=%v", reduceMemoryUsage), func(t *testing.T) {
			t.Parallel()

			s := &Server{
				ReduceMemoryUsage: reduceMemoryUsage,
				Handler: func(ctx *RequestCtx) {
					if string(ctx.Path()) != "/hijack" {
						idleTestEcho(ctx)
						return
					}
					ctx.Hijack(func(c net.Conn) {
						// The first five bytes came with the request
						// and are in the server's read buffer. The
						// next five have yet to arrive.
						buf := make([]byte, 10)
						if _, err := io.ReadFull(c, buf); err != nil {
							return
						}
						c.Write(bytes.ToUpper(buf)) //nolint:errcheck
					})
				},
			}
			addr := serveIdleTest(t, s, network)
			c := dialIdleTest(t, addr)
			br := bufio.NewReader(c)

			idleTestRoundTrip(t, c, br, "/before", []byte("x"))
			time.Sleep(idleTestPause)

			if _, err := c.Write([]byte("GET /hijack HTTP/1.1\r\nHost: example.com\r\n\r\nhello")); err != nil {
				t.Fatal(err)
			}
			var resp Response
			if err := resp.Read(br); err != nil {
				t.Fatalf("unexpected error when reading the response: %v", err)
			}
			time.Sleep(idleTestPause)
			if _, err := c.Write([]byte("world")); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 10)
			if _, err := io.ReadFull(br, buf); err != nil {
				t.Fatalf("unexpected error when reading from the hijacked connection: %v", err)
			}
			if string(buf) != "HELLOWORLD" {
				t.Fatalf("unexpected data %q from the hijacked connection. Expecting %q", buf, "HELLOWORLD")
			}
		})
	}
}

// A hijacked connection keeps reading its own connection after the server
// has stopped serving it and gone on to serve others, which reuse what a
// served connection gives back.
func TestServerIdleWaitHijackOutlivesOtherConnections(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitHijackOutlivesOtherConnections)
}

func testServerIdleWaitHijackOutlivesOtherConnections(t *testing.T, network string) {
	proceed := make(chan struct{})
	letProceed := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(letProceed)
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if string(ctx.Path()) != "/hijack" {
				idleTestEcho(ctx)
				return
			}
			ctx.Hijack(func(c net.Conn) {
				// Read only once the other connections have been served.
				<-proceed
				buf := make([]byte, 10)
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				c.Write(bytes.ToUpper(buf)) //nolint:errcheck
			})
		},
	}
	addr := serveIdleTest(t, s, network)
	c := dialIdleTest(t, addr)
	if err := c.SetDeadline(time.Now().Add(testTimeout(10 * time.Second))); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)

	idleTestRoundTrip(t, c, br, "/before", []byte("x"))
	time.Sleep(idleTestPause)

	if _, err := c.Write([]byte("GET /hijack HTTP/1.1\r\nHost: example.com\r\n\r\nhello")); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error when reading the response: %v", err)
	}
	// Let the server finish with the hijacked connection.
	time.Sleep(idleTestPause)

	type other struct {
		c  net.Conn
		br *bufio.Reader
	}
	others := make([]other, 4*runtime.GOMAXPROCS(0))
	for i := range others {
		oc := dialIdleTest(t, addr)
		if err := oc.SetDeadline(time.Now().Add(testTimeout(10 * time.Second))); err != nil {
			t.Fatal(err)
		}
		others[i] = other{c: oc, br: bufio.NewReader(oc)}
		idleTestRoundTrip(t, oc, others[i].br, fmt.Sprintf("/other/%d", i), []byte("y"))
	}
	// Let them wait for their next requests.
	time.Sleep(idleTestPause)

	letProceed()
	if _, err := c.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 10)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("unexpected error when reading from the hijacked connection: %v", err)
	}
	if string(buf) != "HELLOWORLD" {
		t.Fatalf("unexpected data %q from the hijacked connection. Expecting %q", buf, "HELLOWORLD")
	}
	for i, o := range others {
		idleTestRoundTrip(t, o.c, o.br, fmt.Sprintf("/other/%d/again", i), []byte("z"))
	}
}

func TestServerIdleWaitIdleTimeout(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitIdleTimeout)
}

func testServerIdleWaitIdleTimeout(t *testing.T, network string) {
	var errorHandlerCalls atomic.Int32
	s := &Server{
		// Long enough for a stalled runner to send the second request in time.
		IdleTimeout: testTimeout(500 * time.Millisecond),
		Handler:     idleTestEcho,
		ErrorHandler: func(_ *RequestCtx, _ error) {
			errorHandlerCalls.Add(1)
		},
	}
	addr := serveIdleTest(t, s, network)
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)

	idleTestRoundTrip(t, c, br, "/first", nil)
	// A request within the idle time is served.
	time.Sleep(idleTestPause)
	idleTestRoundTrip(t, c, br, "/second", nil)

	// After that the server closes the connection without sending anything.
	if err := c.SetReadDeadline(time.Now().Add(testTimeout(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("unexpected error when waiting for the server to close the connection: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("unexpected data %q on an idle connection", data)
	}
	if n := errorHandlerCalls.Load(); n != 0 {
		t.Fatalf("unexpected call of ErrorHandler for an idle connection that timed out: %d", n)
	}
}

func TestServerIdleWaitReadTimeoutBeforeFirstRequest(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, func(t *testing.T, network string) {
		for _, reduceMemoryUsage := range []bool{false, true} {
			name := fmt.Sprintf("ReduceMemoryUsage=%v", reduceMemoryUsage)
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				testServerIdleWaitReadTimeoutBeforeFirstRequest(t, network, reduceMemoryUsage)
			})
		}
	})
}

func testServerIdleWaitReadTimeoutBeforeFirstRequest(t *testing.T, network string, reduceMemoryUsage bool) {
	readTimeout := 50 * time.Millisecond
	if network == "tls" {
		// The handshake has to fit into it.
		readTimeout = testTimeout(time.Second)
	}
	var errorHandlerCalls atomic.Int32
	s := &Server{
		ReduceMemoryUsage: reduceMemoryUsage,
		ReadTimeout:       readTimeout,
		Handler:           idleTestEcho,
		ErrorHandler: func(_ *RequestCtx, _ error) {
			errorHandlerCalls.Add(1)
		},
	}
	addr := serveIdleTest(t, s, network)
	c := dialIdleTest(t, addr)

	deadline := time.Now().Add(readTimeout + testTimeout(5*time.Second))
	err := c.SetReadDeadline(deadline)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("unexpected error when waiting for the server to close the connection: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("unexpected data %q on a connection that sent nothing", data)
	}
	calls := errorHandlerCalls.Load()
	if calls != 0 {
		t.Fatalf("unexpected call of ErrorHandler for a connection that sent nothing: %d", calls)
	}
}

func TestServerIdleWaitClientClosesConnection(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitClientClosesConnection)
}

func testServerIdleWaitClientClosesConnection(t *testing.T, network string) {
	var errorHandlerCalls atomic.Int32
	closed := make(chan struct{}, 1)
	s := &Server{
		Handler: idleTestEcho,
		ErrorHandler: func(_ *RequestCtx, _ error) {
			errorHandlerCalls.Add(1)
		},
		ConnState: func(_ net.Conn, state ConnState) {
			if state == StateClosed {
				closed <- struct{}{}
			}
		},
	}
	addr := serveIdleTest(t, s, network)
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)

	idleTestRoundTrip(t, c, br, "/only", nil)
	time.Sleep(idleTestPause)
	c.Close()

	select {
	case <-closed:
	case <-time.After(testTimeout(5 * time.Second)):
		t.Fatal("the server did not notice that the client closed the connection")
	}
	if n := errorHandlerCalls.Load(); n != 0 {
		t.Fatalf("unexpected call of ErrorHandler for a connection its client closed: %d", n)
	}
}

func TestServerIdleWaitShutdown(t *testing.T) {
	t.Parallel()

	eachIdleTestNetwork(t, testServerIdleWaitShutdown)
}

func testServerIdleWaitShutdown(t *testing.T, network string) {
	s := &Server{Handler: idleTestEcho}
	undoManyConns := idleTestManyConns(t, s)
	addr := serveIdleTestListener(t, s, listenIdleTest(t, network))
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)

	idleTestRoundTrip(t, c, br, "/only", nil)
	time.Sleep(idleTestPause)

	// The connection is waiting for its next request, so Shutdown closes
	// it instead of waiting for it. Shutdown does wait for every connection
	// the server counts as open, so take the pretended ones off the count
	// first.
	undoManyConns()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- s.Shutdown() }()
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("unexpected error from Shutdown: %v", err)
		}
	case <-time.After(testTimeout(5 * time.Second)):
		t.Fatal("Shutdown did not close the idle connection")
	}

	if err := c.SetReadDeadline(time.Now().Add(testTimeout(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("unexpected error when waiting for the server to close the connection: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("unexpected data %q on an idle connection", data)
	}
}

// idleTestCountingConn defines its own Read, like a connection that decodes
// or meters what it reads. Embedding *net.TCPConn gives it every other
// method of a TCP connection, including SyscallConn.
type idleTestCountingConn struct {
	*net.TCPConn

	read *atomic.Int64
}

func (c *idleTestCountingConn) Read(p []byte) (int, error) {
	n, err := c.TCPConn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

type idleTestCountingListener struct {
	net.Listener

	read *atomic.Int64
}

func (ln *idleTestCountingListener) Accept() (net.Conn, error) {
	c, err := ln.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &idleTestCountingConn{TCPConn: c.(*net.TCPConn), read: ln.read}, nil //nolint:forcetypeassert
}

// The server reads a connection that isn't one of package net's own types
// only through its Read method, even if it could reach the descriptor
// underneath.
func TestServerIdleWaitKeepsToReadOfWrappedConnection(t *testing.T) {
	t.Parallel()

	var read atomic.Int64
	s := &Server{Handler: idleTestEcho}
	ln := &idleTestCountingListener{Listener: listenIdleTest(t, "tcp4"), read: &read}
	addr := serveIdleTestListener(t, s, ln)
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)

	written := int64(0)
	for i := range 4 {
		req := idleTestRequest("/wrapped/"+strconv.Itoa(i), idleTestBody(2, i))
		if _, err := c.Write(req); err != nil {
			t.Fatal(err)
		}
		written += int64(len(req))
		idleTestVerifyEcho(t, br, "/wrapped/"+strconv.Itoa(i), idleTestBody(2, i))
		time.Sleep(idleTestPause)
	}
	if got := read.Load(); got != written {
		t.Fatalf("the connection's Read method saw %d bytes of the %d the server read", got, written)
	}
}

// idleTestWaitsWithoutBuffers reports whether the server waits for requests
// on TCP connections without holding buffers on this platform.
func idleTestWaitsWithoutBuffers(t *testing.T) bool {
	t.Helper()

	server, _ := idleTestConnPair(t, "tcp4")
	return newIdleWaiter(&Server{}, server) != nil
}

// idleTestConnPair returns the server end and the client end of a new
// connection on the given network.
func idleTestConnPair(t *testing.T, network string) (server, client net.Conn) {
	t.Helper()

	ln := listenIdleTest(t, network)
	defer ln.Close()
	client = dialIdleTest(t, ln.Addr())
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return server, client
}

// idleTestHeapInUse returns the size of the heap once the pools have dropped
// everything that nothing else references.
func idleTestHeapInUse() uint64 {
	// A sync.Pool drops its contents over two garbage collection cycles.
	for range 3 {
		runtime.GC()
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// Not parallel: it measures the heap.
func TestServerIdleConnectionsHoldNoBuffers(t *testing.T) {
	for _, network := range []string{"tcp4", "tls"} {
		for _, reduceMemoryUsage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ReduceMemoryUsage=%v", network, reduceMemoryUsage), func(t *testing.T) {
				testServerIdleConnectionsHoldNoBuffers(t, network, reduceMemoryUsage)
			})
		}
	}
}

func testServerIdleConnectionsHoldNoBuffers(t *testing.T, network string, reduceMemoryUsage bool) {
	// Open enough connections for the server to release the buffers of the
	// idle ones, and use buffers large enough to stand out in the heap: a
	// server that kept them would hold conns times both.
	const (
		conns      = idleReleaseMinConns + 8
		bufferSize = 256 << 10
	)
	s := &Server{
		ReduceMemoryUsage: reduceMemoryUsage,
		ReadBufferSize:    bufferSize,
		WriteBufferSize:   bufferSize,
		Handler:           idleTestEcho,
	}
	if network != "tls" && !idleTestWaitsWithoutBuffers(t) {
		t.Skip("the server keeps the buffers of idle connections on this platform")
	}
	addr := serveIdleTestListener(t, s, listenIdleTest(t, network))
	before := idleTestHeapInUse()

	cs := make([]net.Conn, conns)
	for i := range cs {
		cs[i] = dialIdleTest(t, addr)
	}
	deadline := time.Now().Add(testTimeout(5 * time.Second))
	for s.open.Load() < conns {
		if time.Now().After(deadline) {
			t.Fatalf("the server has accepted %d connections of %d", s.open.Load(), conns)
		}
		time.Sleep(idleTestPause)
	}
	for i, c := range cs {
		br := bufio.NewReader(c)
		// Two round trips, so that the connection has been through both
		// the wait for its first request and the wait for a later one.
		idleTestRoundTrip(t, c, br, "/conn/"+strconv.Itoa(i), []byte("first"))
		idleTestRoundTrip(t, c, br, "/conn/"+strconv.Itoa(i), []byte("second"))
	}

	// All the connections are now waiting for their next request, or are
	// about to. Give the last ones time to get there.
	limit := uint64(conns * bufferSize / 4)
	deadline = time.Now().Add(testTimeout(5 * time.Second))
	var held uint64
	for {
		held = 0
		if after := idleTestHeapInUse(); after > before {
			held = after - before
		}
		if held < limit || time.Now().After(deadline) {
			break
		}
		time.Sleep(idleTestPause)
	}
	if held >= limit {
		t.Fatalf("%d idle connections hold %d bytes of heap, %d each: with buffers of %d bytes that is the buffers",
			conns, held, held/conns, bufferSize)
	}

	// All of them must still be served.
	for i, c := range cs {
		idleTestRoundTrip(t, c, bufio.NewReader(c), "/again/"+strconv.Itoa(i), []byte("third"))
	}
}
