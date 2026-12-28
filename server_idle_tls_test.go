package fasthttp

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// serveIdleTLSTest serves s on TLS connections that wrap has returned for the
// connections of a TCP listener, until the test ends.
func serveIdleTLSTest(t *testing.T, s *Server, wrap func(c net.Conn, cfg *tls.Config) net.Conn) net.Addr {
	t.Helper()

	cert, err := idleTestCertificate()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	return idleTestTLSAddr{serveIdleTestListener(t, s, &idleTestWrapListener{
		Listener: listenIdleTest(t, "tcp4"),
		wrap:     func(c net.Conn) net.Conn { return wrap(c, cfg) },
	})}
}

type idleTestWrapListener struct {
	net.Listener

	wrap func(c net.Conn) net.Conn
}

func (ln *idleTestWrapListener) Accept() (net.Conn, error) {
	c, err := ln.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return ln.wrap(c), nil
}

// idleTestReadCounter counts the calls of Read.
type idleTestReadCounter struct {
	net.Conn

	reads *atomic.Int64
}

func (c idleTestReadCounter) Read(p []byte) (int, error) {
	c.reads.Add(1)
	return c.Conn.Read(p)
}

// Waiting without buffers must not take more system calls: a TLS connection
// reads a record as a whole, whatever part of it is asked for.
func TestServerIdleTLSReads(t *testing.T) {
	t.Parallel()

	const requests = 20
	count := func(t *testing.T, manyConns bool) int64 {
		t.Helper()

		s := &Server{Handler: idleTestEcho}
		if manyConns {
			idleTestManyConns(t, s)
		}
		var reads atomic.Int64
		addr := serveIdleTLSTest(t, s, func(c net.Conn, cfg *tls.Config) net.Conn {
			return tls.Server(idleTestReadCounter{c, &reads}, cfg)
		})
		c := dialIdleTest(t, addr)
		br := bufio.NewReader(c)
		idleTestRoundTrip(t, c, br, "/first", nil)
		before := reads.Load()
		for i := range requests {
			// The server waits for each request.
			time.Sleep(idleTestPause / 5)
			idleTestRoundTrip(t, c, br, fmt.Sprintf("/request/%d", i), []byte("body"))
		}
		return reads.Load() - before
	}
	few, many := count(t, false), count(t, true)
	// The server may or may not have got to its next read yet, at the start
	// and at the end of each count.
	if many > few+2 {
		t.Fatalf("%d reads for %d requests on a server with many connections, %d on one with few", many, requests, few)
	}
}

// idleTestTLSConn defines its own Read, like a connection that meters what it
// reads. All bytes have to go through it.
type idleTestTLSConn struct {
	*tls.Conn

	read *atomic.Int64
}

func (c idleTestTLSConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func TestServerIdleTLSWrappedConnection(t *testing.T) {
	t.Parallel()

	for _, maxConnsPerIP := range []int{0, 8} {
		s := &Server{Handler: idleTestEcho, MaxConnsPerIP: maxConnsPerIP}
		idleTestManyConns(t, s)
		var read atomic.Int64
		addr := serveIdleTLSTest(t, s, func(c net.Conn, cfg *tls.Config) net.Conn {
			return idleTestTLSConn{tls.Server(c, cfg), &read}
		})
		c := dialIdleTest(t, addr)
		br := bufio.NewReader(c)
		var sent int64
		for i := range 4 {
			uri, body := fmt.Sprintf("/request/%d", i), idleTestBody(2, i)
			idleTestRoundTrip(t, c, br, uri, body)
			sent += int64(len(idleTestRequest(uri, body)))
			time.Sleep(idleTestPause)
		}
		if got := read.Load(); got != sent {
			t.Errorf("MaxConnsPerIP=%d: the server read %d bytes through the connection's Read. Expecting %d", maxConnsPerIP, got, sent)
		}
	}
}

// A record may hold any part of a request, down to a single byte.
func TestServerIdleTLSOneByteRecords(t *testing.T) {
	t.Parallel()

	s := &Server{Handler: idleTestEcho}
	c := dialIdleTest(t, serveIdleTest(t, s, "tls"))
	br := bufio.NewReader(c)
	for i := range 3 {
		uri, body := fmt.Sprintf("/request/%d", i), []byte("some body")
		for _, b := range idleTestRequest(uri, body) {
			if _, err := c.Write([]byte{b}); err != nil {
				t.Fatal(err)
			}
		}
		idleTestVerifyEcho(t, br, uri, body)
		time.Sleep(idleTestPause)
	}
}

// What a client gets, and what the server reports, for a connection that ends
// early must not depend on the number of connections.
func TestServerIdleTLSUnfinishedRequests(t *testing.T) {
	t.Parallel()

	const request = "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
	for _, tc := range []struct {
		name  string
		send  []string // With a pause after each.
		close bool
	}{
		{"nothing", nil, true},
		{"nothing, stalled", nil, false},
		{"one byte", []string{"G"}, true},
		{"one byte, stalled", []string{"G"}, false},
		{"part of the header", []string{"GET / HTTP/1.1\r\nHo"}, true},
		{"part of the header, stalled", []string{"GET / HTTP/1.1\r\nHo"}, false},
		{"one request", []string{request}, true},
		{"one byte of a second request", []string{request, "G"}, true},
		{"one byte of a second request, stalled", []string{request, "G"}, false},
		{"one byte of a second request, with the first", []string{request + "G"}, false},
		{"part of a second request, stalled", []string{request, "GET / HTTP/1.1\r\nHo"}, false},
		{"garbage", []string{"\x00\x01\r\n\r\n"}, false},
		{"garbage after a request", []string{request, "\x00\x01\r\n\r\n"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			run := func(manyConns bool) string {
				errs := make(chan error, 4)
				closed := make(chan struct{})
				s := &Server{
					Handler:      func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
					ErrorHandler: func(_ *RequestCtx, err error) { errs <- err },
					// The handshake has to fit into it.
					ReadTimeout: testTimeout(time.Second),
					// Longer than the test may take: only ReadTimeout ends
					// a request that has begun.
					IdleTimeout: time.Hour,
					ConnState: func(_ net.Conn, state ConnState) {
						if state == StateClosed {
							close(closed)
						}
					},
				}
				if manyConns {
					idleTestManyConns(t, s)
				}
				c := dialIdleTest(t, serveIdleTestListener(t, s, listenIdleTest(t, "tls")))
				for _, part := range tc.send {
					if _, err := io.WriteString(c, part); err != nil {
						t.Fatal(err)
					}
					time.Sleep(idleTestPause)
				}
				if tc.close {
					if err := c.(*tls.Conn).CloseWrite(); err != nil { //nolint:forcetypeassert
						t.Fatal(err)
					}
				}
				if err := c.SetReadDeadline(time.Now().Add(testTimeout(10 * time.Second))); err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(c)
				if err != nil {
					t.Fatalf("ManyConns=%v: unexpected error when reading until the server closes the connection: %v", manyConns, err)
				}
				<-closed
				close(errs)
				var result strings.Builder
				for _, line := range strings.SplitAfter(string(got), "\r\n") {
					if !strings.HasPrefix(line, "Date: ") {
						result.WriteString(line)
					}
				}
				for err := range errs {
					// Leave out the addresses.
					msg, _, _ := strings.Cut(err.Error(), "read tcp")
					fmt.Fprintf(&result, "\nerror: %s", msg)
				}
				return result.String()
			}
			few, many := run(false), run(true)
			if few != many {
				t.Errorf("a server with many connections: %q\nwith few: %q", many, few)
			}
		})
	}
}

// A failed handshake is reported by the first Read of the connection.
func TestServerIdleTLSFailedHandshake(t *testing.T) {
	t.Parallel()

	errLookup := errors.New("certificate lookup error")
	for _, manyConns := range []bool{false, true} {
		var handlerErr error
		s := &Server{
			Handler:      func(ctx *RequestCtx) { t.Errorf("unexpected request %s %s", ctx.Method(), ctx.RequestURI()) },
			ErrorHandler: func(_ *RequestCtx, err error) { handlerErr = err },
		}
		if manyConns {
			idleTestManyConns(t, s)
		}
		server, client := idleTestConnPair(t, "tcp4")
		served := make(chan error, 1)
		go func() {
			served <- s.ServeConn(tls.Server(server, &tls.Config{
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, errLookup },
			}))
		}()
		if err := tls.Client(client, &tls.Config{InsecureSkipVerify: true}).Handshake(); err == nil {
			t.Fatal("expecting the handshake to fail without a certificate")
		}
		if err := <-served; !errors.Is(err, errLookup) || !errors.Is(handlerErr, errLookup) {
			t.Errorf("ManyConns=%v: ServeConn returned %v and ErrorHandler got %v. Expecting %v", manyConns, err, handlerErr, errLookup)
		}
	}
}

// idleTestRecordConn has a request ready for each time that the server waits
// for one, like a TLS connection that keeps what a Read leaves of a record.
type idleTestRecordConn struct {
	net.Conn

	record, left []byte
}

func (c *idleTestRecordConn) Read(p []byte) (int, error) {
	if len(c.left) == 0 {
		c.left = c.record
	}
	n := copy(p, c.left)
	c.left = c.left[n:]
	return n, nil
}

// Not parallel: it counts allocations.
func TestTLSIdleReaderNoAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector")
	}
	s := &Server{}
	r := &tlsIdleReader{c: &idleTestRecordConn{record: []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")}}
	ctx := s.acquireCtx(r.c)
	br, bw := acquireReader(ctx), acquireWriter(ctx)
	n := testing.AllocsPerRun(1000, func() {
		var err error
		if ctx, br, bw, err = r.wait(ctx, br, bw); err != nil {
			t.Fatal(err)
		}
		if br.Buffered() != 1 || bw != nil {
			t.Fatalf("%d bytes read, writer %v. Expecting the first byte and no writer", br.Buffered(), bw)
		}
		if err := ctx.Request.Header.Read(br); err != nil {
			t.Fatal(err)
		}
		ctx.Request.Header.Reset()
		bw = acquireWriter(ctx)
	})
	if n != 0 {
		t.Errorf("%v allocations for each request that is waited for", n)
	}
}
