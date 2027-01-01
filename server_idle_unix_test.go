//go:build unix

package fasthttp

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestNewIdleWaiterConnections(t *testing.T) {
	t.Parallel()

	s := &Server{}
	tcp, _ := idleTestConnPair(t, "tcp4")
	unix, _ := idleTestConnPair(t, "unix")

	if newIdleWaiter(s, tcp) == nil {
		t.Fatal("expecting a TCP connection to be waited for without buffers")
	}
	if newIdleWaiter(s, unix) == nil {
		t.Fatal("expecting a unix stream connection to be waited for without buffers")
	}
	var key perIPKey
	if newIdleWaiter(s, newPerIPConn(tcp, key, &s.perIPConnCounter)) == nil {
		t.Fatal("expecting a TCP connection counted for MaxConnsPerIP to be waited for without buffers")
	}

	// A zero-byte read doesn't mean end of file on a datagram socket.
	unixgram, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: idleTestSocketPath(t), Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer unixgram.Close()

	// Connections that have to be read through their Read method.
	tlsConn := tls.Server(tcp, &tls.Config{MinVersion: tls.VersionTLS12})
	pipe, pipeEnd := net.Pipe()
	defer pipe.Close()
	defer pipeEnd.Close()

	for name, c := range map[string]net.Conn{
		"a unix datagram socket":                     unixgram,
		"a TLS connection":                           tlsConn,
		"a TLS connection counted for MaxConnsPerIP": newPerIPConn(tlsConn, key, &s.perIPConnCounter),
		"a connection that embeds a TCP connection":  &idleTestCountingConn{TCPConn: tcp.(*net.TCPConn)}, //nolint:forcetypeassert
		"an in-memory connection":                    pipe,
	} {
		if newIdleWaiter(s, c) != nil {
			t.Fatalf("unexpected idleWaiter for %s", name)
		}
	}
}

// idleWaiterTest holds what a test of idleWaiter.wait needs: both ends of a
// connection, and the ctx, reader and writer a server holds for the end it
// serves.
type idleWaiterTest struct {
	s      *Server
	w      *idleWaiter
	server net.Conn
	client net.Conn
	ctx    *RequestCtx
	br     *bufio.Reader
	bw     *bufio.Writer
}

func newIdleWaiterTest(t *testing.T) *idleWaiterTest {
	t.Helper()

	it := &idleWaiterTest{s: &Server{}}
	it.server, it.client = idleTestConnPair(t, "tcp4")
	it.w = newIdleWaiter(it.s, it.server)
	if it.w == nil {
		t.Fatal("unexpected nil idleWaiter for a TCP connection")
	}
	it.ctx = it.s.acquireCtx(it.server)
	it.br = acquireReader(it.ctx)
	it.bw = acquireWriter(it.ctx)
	return it
}

// waitReadable returns once the server end has something to read.
func (it *idleWaiterTest) waitReadable(t *testing.T) {
	t.Helper()

	rc, err := it.server.(*net.TCPConn).SyscallConn() //nolint:forcetypeassert
	if err != nil {
		t.Fatal(err)
	}
	if err := it.server.SetReadDeadline(time.Now().Add(testTimeout(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	var peekErr error
	err = rc.Read(func(fd uintptr) bool {
		var b [1]byte
		_, _, peekErr = syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK)
		return peekErr != syscall.EAGAIN
	})
	if err != nil || peekErr != nil {
		t.Fatalf("unexpected error when waiting for data to arrive: %v, %v", err, peekErr)
	}
	if err := it.server.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestIdleWaiterDataAlreadyThere(t *testing.T) {
	t.Parallel()

	it := newIdleWaiterTest(t)
	if _, err := it.client.Write([]byte("GET / HTTP/1.1\r\n")); err != nil {
		t.Fatal(err)
	}
	it.waitReadable(t)

	ctx, br, bw, err := it.w.wait(it.ctx, it.br, it.bw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// wait didn't have to wait, so it must not have released anything.
	if ctx != it.ctx || br != it.br || bw != it.bw {
		t.Fatal("unexpected release of what the connection holds while its request was already there")
	}
	b, err := br.Peek(br.Buffered())
	if err != nil || string(b) != "GET / HTTP/1.1\r\n" {
		t.Fatalf("unexpected buffered data %q, error %v", b, err)
	}

	// The rest of the request is read from the connection as usual.
	if _, err := it.client.Write([]byte("Host: example.com\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	var h RequestHeader
	if err := h.Read(br); err != nil {
		t.Fatalf("unexpected error when reading the request header: %v", err)
	}
	if string(h.Host()) != "example.com" {
		t.Fatalf("unexpected host %q", h.Host())
	}
}

// A request that is already in the reader isn't waited for, and stays there.
func TestIdleWaiterDataAlreadyBuffered(t *testing.T) {
	t.Parallel()

	it := newIdleWaiterTest(t)
	if _, err := it.client.Write([]byte("GET")); err != nil {
		t.Fatal(err)
	}
	if _, err := it.br.Peek(3); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ctx, br, bw, err := it.w.wait(it.ctx, it.br, it.bw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ctx != it.ctx || br != it.br || bw != it.bw {
		t.Fatal("unexpected release of what the connection holds while its request was already there")
	}
	if b, err := br.Peek(br.Buffered()); err != nil || string(b) != "GET" {
		t.Fatalf("unexpected buffered data %q, error %v", b, err)
	}
}

func TestIdleWaiterDataArrivesLater(t *testing.T) {
	t.Parallel()

	for _, withBuffers := range []bool{true, false} {
		it := newIdleWaiterTest(t)
		br, bw := it.br, it.bw
		if !withBuffers {
			// Like a connection that hasn't been read from yet.
			releaseReader(it.s, br)
			releaseWriter(it.s, bw)
			br, bw = nil, nil
		}

		go func() {
			time.Sleep(idleTestPause)
			it.client.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")) //nolint:errcheck
		}()
		ctx, br, _, err := it.w.wait(it.ctx, br, bw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ctx == nil || br == nil {
			t.Fatalf("unexpected nil ctx (%v) or reader (%v) after a successful wait", ctx == nil, br == nil)
		}
		if ctx.c != it.server || ctx.s != it.s {
			t.Fatal("the context returned isn't one of the connection and its server")
		}
		var h RequestHeader
		if err := h.Read(br); err != nil {
			t.Fatalf("unexpected error when reading the request header: %v", err)
		}
		if string(h.Host()) != "example.com" {
			t.Fatalf("unexpected host %q", h.Host())
		}
	}
}

func TestIdleWaiterDeadline(t *testing.T) {
	t.Parallel()

	it := newIdleWaiterTest(t)
	// A writer that still holds a response is kept as it is: the waiter may
	// neither drop the response nor send it.
	if _, err := it.bw.WriteString("pending"); err != nil {
		t.Fatal(err)
	}
	if err := it.server.SetReadDeadline(time.Now().Add(5 * idleTestPause)); err != nil {
		t.Fatal(err)
	}

	ctx, br, bw, err := it.w.wait(it.ctx, it.br, it.bw)
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "read" || !opErr.Timeout() {
		t.Fatalf("unexpected error %T %v. Expecting a read that timed out", err, err)
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("unexpected error %v. Expecting os.ErrDeadlineExceeded", err)
	}
	if ctx == nil {
		t.Fatal("unexpected nil ctx")
	}
	// The connection had nothing to read, so the reader went back to its
	// pool before the wait.
	if br != nil {
		t.Fatal("the reader was kept while the connection had nothing to read")
	}
	if bw != it.bw || bw.Buffered() != len("pending") {
		t.Fatal("a writer with a response in it was not kept as it was")
	}
}

func TestIdleWaiterReleasesWriter(t *testing.T) {
	t.Parallel()

	it := newIdleWaiterTest(t)
	if err := it.server.SetReadDeadline(time.Now().Add(5 * idleTestPause)); err != nil {
		t.Fatal(err)
	}
	_, br, bw, err := it.w.wait(it.ctx, it.br, it.bw)
	if err == nil {
		t.Fatal("expecting an error")
	}
	if br != nil || bw != nil {
		t.Fatalf("the reader (kept: %v) and the empty writer (kept: %v) must not be held while the connection has nothing to read",
			br != nil, bw != nil)
	}
}

func TestIdleWaiterDeadlineAlreadyPassed(t *testing.T) {
	t.Parallel()

	it := newIdleWaiterTest(t)
	if err := it.server.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, br, bw, err := it.w.wait(it.ctx, it.br, it.bw)
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "read" || !opErr.Timeout() {
		t.Fatalf("unexpected error %T %v. Expecting a read that timed out", err, err)
	}
	if ctx != it.ctx || br != it.br || bw != it.bw {
		t.Fatal("unexpected change of what the connection holds without an attempt to read it")
	}
}

func TestIdleWaiterClientCloses(t *testing.T) {
	t.Parallel()

	for _, whileWaiting := range []bool{false, true} {
		it := newIdleWaiterTest(t)
		if whileWaiting {
			go func() {
				time.Sleep(idleTestPause)
				it.client.Close()
			}()
		} else {
			it.client.Close()
			it.waitReadable(t)
		}
		ctx, _, _, err := it.w.wait(it.ctx, it.br, it.bw)
		if err != io.EOF {
			t.Fatalf("unexpected error %v. Expecting io.EOF", err)
		}
		if ctx == nil {
			t.Fatal("unexpected nil ctx")
		}
	}
}

func TestIdleWaiterClientResets(t *testing.T) {
	t.Parallel()

	for _, whileWaiting := range []bool{false, true} {
		it := newIdleWaiterTest(t)
		reset := func() {
			// Closing with a linger time of zero sends a reset.
			it.client.(*net.TCPConn).SetLinger(0) //nolint:errcheck,forcetypeassert
			it.client.Close()
		}
		if whileWaiting {
			go func() {
				time.Sleep(idleTestPause)
				reset()
			}()
		} else {
			reset()
			time.Sleep(idleTestPause)
		}
		ctx, _, _, err := it.w.wait(it.ctx, it.br, it.bw)
		var opErr *net.OpError
		if !errors.As(err, &opErr) || opErr.Op != "read" || !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("unexpected error %T %v. Expecting a read that failed with ECONNRESET", err, err)
		}
		// The same fields that Read on the connection reports.
		if opErr.Net != "tcp" || opErr.Source == nil || opErr.Addr == nil {
			t.Fatalf("unexpected error %#v. Expecting the network and both addresses of the connection", opErr)
		}
		if ctx == nil {
			t.Fatal("unexpected nil ctx")
		}
	}
}

func TestIdleWaiterConnectionClosedWhileWaiting(t *testing.T) {
	t.Parallel()

	it := newIdleWaiterTest(t)
	go func() {
		time.Sleep(idleTestPause)
		it.server.Close()
	}()
	ctx, _, _, err := it.w.wait(it.ctx, it.br, it.bw)
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("unexpected error %v. Expecting net.ErrClosed", err)
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "read" {
		t.Fatalf("unexpected error %T %v. Expecting a failed read", err, err)
	}
	if ctx == nil {
		t.Fatal("unexpected nil ctx")
	}
}

// A reader may read the connection directly, as it does after the server
// resets it to the connection. wait must not go through the connection's
// Read with such a reader while the waiter holds the descriptor.
func TestIdleWaiterTakesOverReader(t *testing.T) {
	t.Parallel()

	it := newIdleWaiterTest(t)
	it.br.Reset(it.server)
	go func() {
		time.Sleep(idleTestPause)
		it.client.Write([]byte("data")) //nolint:errcheck
	}()

	done := make(chan error, 1)
	go func() {
		_, br, _, err := it.w.wait(it.ctx, it.br, it.bw)
		if err == nil && br.Buffered() != len("data") {
			err = errors.New("unexpected amount of buffered data")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(testTimeout(5 * time.Second)):
		t.Fatal("the wait did not end when data arrived")
	}
}

// Not parallel: it counts allocations.
func TestIdleWaiterNoAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}

	it := newIdleWaiterTest(t)
	request := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	ctx, br, bw := it.ctx, it.br, it.bw

	// One goroutine does all the waiting, so that starting goroutines isn't
	// counted.
	start := make(chan struct{})
	waited := make(chan error)
	defer close(start)
	go func() {
		for range start {
			var err error
			ctx, br, bw, err = it.w.wait(ctx, br, bw)
			waited <- err
		}
	}()

	round := func() {
		// Let the wait find nothing to read and release the buffers before
		// the request is sent.
		start <- struct{}{}
		runtime.Gosched()
		if _, err := it.client.Write(request); err != nil {
			t.Fatal(err)
		}
		if err := <-waited; err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := br.Peek(len(request)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := br.Discard(len(request)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if n := testing.AllocsPerRun(200, round); n != 0 {
		t.Fatalf("unexpected allocations in a wait: %v per request", n)
	}
}

// A released idleWaiter keeps nothing of its connection but stays bound to
// its try method, and the next connection's idleWaiter, which may be the
// same one, serves that connection.
//
// Not parallel: it looks at an idleWaiter after releasing it, which a test
// running at the same time could have taken from the pool.
func TestIdleWaiterRelease(t *testing.T) {
	first := newIdleWaiterTest(t)
	if _, err := first.client.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	first.waitReadable(t)
	_, br, _, err := first.w.wait(first.ctx, first.br, first.bw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if b, err := br.Peek(br.Buffered()); err != nil || string(b) != "first" {
		t.Fatalf("unexpected buffered data %q, error %v", b, err)
	}

	w := first.w
	w.release()
	if w.s != nil || w.c != nil || w.rc != nil || w.ctx != nil || w.br != nil || w.bw != nil || w.err != nil {
		t.Fatalf("a released idleWaiter still holds something of its connection: %+v", w)
	}
	if w.tryRead == nil {
		t.Fatal("a released idleWaiter lost its bound try method")
	}

	second := newIdleWaiterTest(t)
	if second.w.c != second.server || second.w.s != second.s {
		t.Fatal("unexpected connection or server in an idleWaiter taken for another connection")
	}
	if _, err := second.client.Write([]byte("second")); err != nil {
		t.Fatal(err)
	}
	second.waitReadable(t)
	_, br, _, err = second.w.wait(second.ctx, second.br, second.bw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if b, err := br.Peek(br.Buffered()); err != nil || string(b) != "second" {
		t.Fatalf("unexpected buffered data %q, error %v", b, err)
	}
}

// Not parallel: it counts allocations.
func TestNewIdleWaiterAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates, and its sync.Pool drops what is put into it")
	}

	it := newIdleWaiterTest(t)
	it.w.release()
	n := testing.AllocsPerRun(200, func() {
		w := newIdleWaiter(it.s, it.server)
		if w == nil {
			t.Fatal("unexpected nil idleWaiter for a TCP connection")
		}
		w.release()
	})
	// SyscallConn allocates the RawConn it returns. The idleWaiter and its
	// bound try method are reused.
	if n > 1 {
		t.Fatalf("unexpected allocations for a connection's idleWaiter: %v. Expecting at most 1", n)
	}
}
