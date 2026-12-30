package websocket

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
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

func TestPing(t *testing.T) {
	ts := startServer(t, nil, echo)
	c := ts.dial(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	err := c.Ping(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ping without reader: %v", err)
	}
	c.CloseRead(t.Context())
	for range 3 {
		if err := c.Ping(t.Context()); err != nil {
			t.Fatalf("ping: %v", err)
		}
	}
}

func TestCloseByClient(t *testing.T) {
	errCh := make(chan error, 1)
	ts := startServer(t, nil, func(c *Conn) {
		_, _, err := c.Read(c.Context())
		errCh <- err
	})
	c := ts.dial(t, nil)
	if err := c.Close(t.Context(), StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := c.Close(t.Context(), StatusNormalClosure, ""); err != nil {
		t.Fatalf("second close: %v", err)
	}
	err := <-errCh
	if ce, ok := errors.AsType[CloseError](err); !ok || ce.Code != StatusNormalClosure || ce.Reason != "bye" {
		t.Fatalf("server read: %v", err)
	}
	<-c.Context().Done()
	if CloseStatus(context.Cause(c.Context())) != StatusNormalClosure {
		t.Fatalf("cause: %v", context.Cause(c.Context()))
	}
	if err := c.Write(t.Context(), MessageText, nil); CloseStatus(err) != StatusNormalClosure {
		t.Fatalf("write after close: %v", err)
	}
}

func TestCloseByServer(t *testing.T) {
	ts := startServer(t, nil, func(c *Conn) {
		_ = c.Close(c.Context(), StatusGoingAway, "shutting down")
	})
	c := ts.dial(t, nil)
	err := readErr(t, c)
	if CloseStatus(err) != StatusGoingAway || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("read: %v", err)
	}
}

func TestCloseWhileReading(t *testing.T) {
	ts := startServer(t, nil, echo)
	c := ts.dial(t, nil)
	errCh := make(chan error, 1)
	go func() {
		_, _, err := c.Read(c.Context())
		errCh <- err
	}()
	ts.awaitRead(t)
	if err := c.Close(t.Context(), StatusNormalClosure, ""); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := <-errCh; CloseStatus(err) != StatusNormalClosure {
		t.Fatalf("read: %v", err)
	}
}

func TestCloseTimeout(t *testing.T) {
	took := make(chan time.Duration, 1)
	ts := startServer(t, &AcceptOptions{ReadTimeout: 50 * time.Millisecond}, func(c *Conn) {
		start := time.Now()
		_ = c.Close(c.Context(), StatusNormalClosure, "")
		took <- time.Since(start)
	})
	c := ts.dial(t, nil)
	// The client does not answer; the server must give up after ReadTimeout.
	if d := <-took; d > time.Second {
		t.Fatalf("server close took %v", d)
	}
	if err := readErr(t, c); CloseStatus(err) != StatusNormalClosure {
		t.Fatalf("client read: %v", err)
	}
}

func TestCloseRead(t *testing.T) {
	ts := startServer(t, nil, func(c *Conn) {
		ctx := c.Context()
		c.CloseRead(ctx)
		for i := range 3 {
			if err := c.Write(ctx, MessageText, []byte{byte('a' + i)}); err != nil {
				return
			}
		}
		<-ctx.Done()
	})
	c := ts.dial(t, nil)
	ctx := t.Context()
	for i := range 3 {
		_, p, err := c.Read(ctx)
		if err != nil || string(p) != string(rune('a'+i)) {
			t.Fatalf("read %d: %q, %v", i, p, err)
		}
	}
	if err := c.Write(ctx, MessageText, []byte("unexpected")); err != nil {
		t.Fatal(err)
	}
	if err := readErr(t, c); CloseStatus(err) != StatusPolicyViolation {
		t.Fatalf("read: %v", err)
	}
}

func TestContextCancel(t *testing.T) {
	ts := startServer(t, nil, echo)
	c := ts.dial(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := c.Read(ctx)
		errCh <- err
	}()
	ts.awaitRead(t)
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("read: %v", err)
	}
	<-c.Context().Done()
	if _, _, err := c.Read(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after close: %v", err)
	}
}

func TestCloseNowUnblocksRead(t *testing.T) {
	ts := startServer(t, nil, echo)
	c := ts.dial(t, nil)
	errCh := make(chan error, 1)
	go func() {
		_, _, err := c.Read(c.Context())
		errCh <- err
	}()
	ts.awaitRead(t)
	if err := c.CloseNow(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("read: %v", err)
	}
}

// Closing the connection closes the socket at once, although the handler has
// not returned, and gives its place under MaxConnsPerIP back.
func TestCloseNowClosesSocketBeforeHandlerReturns(t *testing.T) {
	tlsConfig := serverTLSConfig(t)

	for _, tt := range []struct {
		name          string
		maxConnsPerIP int
		tls           bool
	}{
		{name: "plain"},
		{name: "MaxConnsPerIP", maxConnsPerIP: 1},
		{name: "TLS", tls: true},
		{name: "MaxConnsPerIP TLS", maxConnsPerIP: 1, tls: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			closed := make(chan struct{}, 2)
			ts := startServerWith(t, nil, func(c *Conn) {
				_ = c.CloseNow()
				if err := rawConn(c.nc).SetDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
					t.Errorf("the socket is open when CloseNow returns: %v", err)
				}
				closed <- struct{}{}
				<-release
			}, func(s *fasthttp.Server) {
				s.MaxConnsPerIP = tt.maxConnsPerIP
				if tt.tls {
					s.TLSConfig = tlsConfig
				}
			})
			c := ts.dial(t, nil)
			nc := c.nc
			if tc, ok := nc.(*tls.Conn); ok {
				nc = tc.NetConn() // close_notify alone ends the reads of a tls.Conn.
			}
			_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.Copy(io.Discard, nc); isTimeout(err) {
				t.Fatalf("the socket is still open: %v", err)
			}
			// The place is given back by the time CloseNow returns, which is
			// after the peer sees the socket closed.
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("CloseNow did not return")
			}
			// The address can connect again while the handler runs.
			ts.dial(t, nil)
		})
	}
}

// The conn given to Server.ServeConn is closed once, with the Conn: before the
// handler returns too, whether or not the server keeps hijacked conns.
func TestServeConnClosedOnce(t *testing.T) {
	var h fasthttp.ResponseHeader
	_ = h.Header() // fasthttp's date goroutine must not start inside the bubble.
	for _, keep := range []bool{false, true} {
		for _, closeNow := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				srv, cli := net.Pipe()
				defer srv.Close()
				defer cli.Close()
				var closed atomic.Int32
				dialed, inHandler := make(chan struct{}), make(chan int32, 1)
				s := &fasthttp.Server{KeepHijackedConns: keep, Handler: func(ctx *fasthttp.RequestCtx) {
					_ = Accept(ctx, nil, func(c *Conn) {
						<-dialed
						if closeNow {
							_ = c.CloseNow()
							synctest.Wait()
						}
						inHandler <- closed.Load()
					})
				}}
				go func() { _ = s.ServeConn(closeCountConn{Conn: srv, closed: &closed}) }()
				opts := &DialOptions{Dial: func(string) (net.Conn, error) { return cli, nil }}
				if _, err := Dial(t.Context(), "ws://example.com/", opts); err != nil {
					t.Fatal(err)
				}
				close(dialed)
				want := int32(0)
				if closeNow {
					want = 1
				}
				if n := <-inHandler; n != want {
					t.Fatalf("keep=%v closeNow=%v: %d Close calls in the handler, want %d", keep, closeNow, n, want)
				}
				synctest.Wait() // The handler has returned and fasthttp is done with the conn.
				if n := closed.Load(); n != 1 {
					t.Fatalf("keep=%v closeNow=%v: the served conn was closed %d times", keep, closeNow, n)
				}
			})
		}
	}
}

func TestHandlerReturnClosesConn(t *testing.T) {
	ts := startServer(t, nil, func(*Conn) {})
	c := ts.dial(t, nil)
	if err := readErr(t, c); CloseStatus(err) != StatusAbnormalClosure {
		t.Fatalf("read: %v", err)
	}
}

// slowCloseConn takes a while to close, like a TLS connection sending its
// close_notify alert to a peer that does not read.
type slowCloseConn struct {
	net.Conn
}

func (c *slowCloseConn) Close() error {
	time.Sleep(300 * time.Millisecond)
	return c.Conn.Close()
}

func TestCloseFrames(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	peer.send(frame(opClose, true, []byte{0x0b, 0xb8, 'o', 'k'}))
	_, _, err := c.Read(t.Context())
	if CloseStatus(err) != 3000 || err.Error() != "websocket: close 3000: ok" {
		t.Fatalf("read: %v", err)
	}
	if h, p := peer.recv(); h != 0x80|opClose || !bytes.Equal(p, []byte{0x0b, 0xb8}) {
		t.Fatalf("reply %#x %v", h, p)
	}

	c, peer = newRawServer(t, connConfig{})
	peer.send(frame(opClose, true, nil))
	if _, _, err := c.Read(t.Context()); CloseStatus(err) != StatusNoStatusReceived {
		t.Fatalf("read: %v", err)
	}
	if h, p := peer.recv(); h != 0x80|opClose || len(p) != 0 {
		t.Fatalf("reply %#x %v", h, p)
	}
}

func TestCloseNoReply(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := c.Close(ctx, StatusGoingAway, "bye"); err != nil {
		t.Fatalf("close: %v", err)
	}
	if d := time.Since(start); d < 40*time.Millisecond || d > time.Second {
		t.Fatalf("close took %v", d)
	}
	peer.expectClose(StatusGoingAway)
	<-c.Context().Done()
	if err := context.Cause(c.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cause: %v", err)
	}
}

func TestCtxWatch(t *testing.T) {
	c1, c2 := net.Pipe()
	t.Cleanup(func() { c1.Close(); c2.Close() })
	w := &newConn(c1, c1, false, "", connConfig{}).rdWatch
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := w.begin(ctx, time.Time{}); err != nil {
		t.Fatal(err)
	}
	w.end()
	cancel()
	// An idle watch must not disturb the next call with a fresh context.
	start := time.Now()
	if _, err := w.begin(t.Context(), start.Add(50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := c1.Read(b[:]); err == nil {
		t.Fatal("expected timeout")
	}
	if d := time.Since(start); d < 40*time.Millisecond {
		t.Fatalf("read returned after %v", d)
	}
	w.end()
	// Cancellation during a call aborts it.
	ctx, cancel = context.WithCancel(t.Context())
	if _, err := w.begin(ctx, time.Time{}); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := c1.Read(b[:]); err == nil {
		t.Fatal("expected abort")
	}
	w.end()
}

// The connection's own context needs no watch, a context shared by calls keeps
// its watch between them, and contexts that serve one call each lose it with
// the call, so that cancelling them does nothing.
func TestCtxWatchLifetime(t *testing.T) {
	c1, c2 := net.Pipe()
	t.Cleanup(func() { c1.Close(); c2.Close() })
	c := newConn(c1, c1, false, "", connConfig{})
	w := &c.rdWatch
	call := func(ctx context.Context, during, after bool) {
		t.Helper()
		if _, err := w.begin(ctx, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if (w.stop != nil) != during {
			t.Fatalf("watched during the call: %v", !during)
		}
		w.end()
		if (w.stop != nil) != after {
			t.Fatalf("watched after the call: %v", !after)
		}
	}
	type key struct{}
	fresh := func() context.Context {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		return ctx
	}
	call(c.Context(), false, false)
	call(context.WithValue(c.Context(), key{}, 1), false, false)
	call(context.Background(), false, false)
	shared := fresh()
	for range 3 {
		call(shared, true, true)
	}
	call(fresh(), true, true)  // The context before it was shared.
	call(fresh(), true, false) // The one before this was not.
	again := fresh()
	call(again, true, false)
	call(again, true, true) // Shared after all.
	call(again, true, true)

	// A call whose watch goes with it is still aborted.
	call(fresh(), true, true)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, _, err := c.Read(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("read: %v", err)
	}
}

// Two concurrent Close calls send exactly one Close frame and both return nil.
func TestCloseConcurrentCallsSendOneFrame(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- c.Close(t.Context(), StatusNormalClosure, "") }()
	}
	peer.expectClose(StatusNormalClosure)
	peer.send(frame(opClose, true, []byte{3, 0xe8}))
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := peer.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("after the handshake: %d bytes, %v", n, err)
	}
}

// A peer Close or violation arriving while our Close frame is on its way out
// yields exactly one Close frame on the wire, and both Close calls return nil.
func TestCloseFrameDedupAgainstPeer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input []byte
		code  StatusCode
	}{
		{"peer close", frame(opClose, true, []byte{3, 0xe8}), StatusNormalClosure},
		{"bad frame", []byte{0xc1, 0x80}, StatusProtocolError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, cli, writes := pipePair(t)
			c := newConn(hastyConn{srv}, srv, false, "", connConfig{})
			t.Cleanup(func() { _ = c.CloseNow() })
			readDone := make(chan error, 1)
			go func() {
				_, _, err := c.Read(t.Context())
				readDone <- err
			}()
			closeDone := make(chan error, 2)
			go func() { closeDone <- c.Close(t.Context(), StatusGoingAway, "") }()
			<-writes // Our Close frame is blocked: the peer is not reading yet.
			if _, err := cli.Write(tc.input); err != nil {
				t.Fatal(err)
			}
			go func() { closeDone <- c.Close(t.Context(), StatusGoingAway, "") }()
			wire, err := io.ReadAll(cli)
			if err != nil || !bytes.Equal(wire, []byte{0x80 | opClose, 2, 3, 0xe9}) {
				t.Fatalf("wire %x, %v; want exactly one Close frame", wire, err)
			}
			if err := <-readDone; CloseStatus(err) != tc.code {
				t.Fatalf("read: %v", err)
			}
			for range 2 {
				if err := <-closeDone; err != nil {
					t.Fatalf("close: %v", err)
				}
			}
			if err := c.Write(t.Context(), MessageText, []byte("late")); err == nil {
				t.Fatal("data accepted after the Close frame")
			}
		})
	}
}

// lockWaiter returns the lock that method needs and a call that waits for it.
func lockWaiter(t *testing.T, ctx context.Context, c *Conn, method string) (lock, func() error) {
	t.Helper()
	switch method {
	case "Write":
		return c.msgMu, func() error { return c.Write(ctx, MessageText, nil) }
	case "Writer":
		return c.msgMu, func() error { _, err := c.Writer(ctx, MessageText); return err }
	case "Ping":
		return c.pingMu, func() error { return c.Ping(ctx) }
	case "Ping frame":
		return c.frameMu, func() error { return c.Ping(ctx) }
	case "Close":
		return c.frameMu, func() error { return c.Close(ctx, StatusNormalClosure, "") }
	case "Read":
		return c.readMu, func() error { _, _, err := c.Read(ctx); return err }
	case "Reader":
		return c.readMu, func() error { _, _, err := c.Reader(ctx); return err }
	case "msgReader":
		r := &msgReader{c: c, ctx: ctx}
		return c.readMu, func() error { _, err := r.Read(make([]byte, 1)); return err }
	default:
		w, err := c.Writer(ctx, MessageText)
		if err != nil {
			t.Fatal(err)
		}
		return c.frameMu, w.Close
	}
}

// A lock wait ends with the caller's error when its context ends and with the
// close reason when the connection closes, taking no token and closing nothing.
func TestLockWaitHonorsContextAndClose(t *testing.T) {
	methods := []string{"Write", "Writer", "Ping", "Ping frame", "Close", "Read", "Reader", "msgReader", "msgWriter"}
	for _, closeConn := range []bool{false, true} {
		for _, method := range methods {
			t.Run(method+" closed="+strconv.FormatBool(closeConn), func(t *testing.T) {
				srv, _ := tcpPair(t)
				c := newConn(srv, srv, false, "", connConfig{})
				t.Cleanup(func() { _ = c.CloseNow() })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				held, call := lockWaiter(t, ctx, c, method)
				held <- struct{}{}
				done := make(chan error, 1)
				go func() { done <- call() }()
				want := context.Canceled
				if closeConn {
					_ = c.CloseNow()
					want = net.ErrClosed
				} else {
					cancel()
				}
				err := <-done
				// Close reports a closed connection with nil, whoever closed it.
				if closeConn && method == "Close" {
					want, err = nil, nil
				}
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
				if len(held) != 1 {
					t.Fatal("the waiter took the holder's token")
				}
				if !closeConn && c.isClosed() {
					t.Fatal("a cancelled wait closed the connection")
				}
				held.release()
			})
		}
	}
}

// shutdown returns only after the in-flight read and write have left the
// transport, and no call made afterwards touches it.
func TestShutdownWaitsForInFlightIO(t *testing.T) {
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	nc := newGatedConn(srv)
	c := newConn(nc, nc, false, "", connConfig{})
	readDone, writeDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, _, err := c.Read(t.Context())
		readDone <- err
	}()
	go func() { writeDone <- c.Write(t.Context(), MessageBinary, []byte("x")) }()
	<-nc.readEntered
	<-nc.writeEntered
	shutdownDone := make(chan struct{})
	go func() { c.shutdown(); close(shutdownDone) }()
	<-nc.readReturned // The shutdown deadline interrupted both pipe operations.
	<-nc.writeReturned
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned with a read and a write in flight")
	default:
	}
	close(nc.readExit)
	if err := <-readDone; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("read: %v", err)
	}
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned with a write in flight")
	default:
	}
	close(nc.writeExit)
	if err := <-writeDone; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write: %v", err)
	}
	<-shutdownDone
	nc.retired.Store(true)
	if _, _, err := c.Read(t.Context()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("late read: %v", err)
	}
	_ = c.Write(t.Context(), MessageText, nil)
	_, _ = c.Writer(t.Context(), MessageText)
	_ = c.Ping(t.Context())
	_ = c.Close(t.Context(), StatusNormalClosure, "")
	c.CloseRead(t.Context())
	c.readMu.wait()
	c.shutdown()
	if n := nc.late.Load(); n != 0 {
		t.Fatalf("%d transport calls after shutdown", n)
	}
}

// Once the connection reports itself closed, context.Cause already carries the
// reason, although the transport close may still be in progress.
func TestCloseCauseVisibleWithClosedState(t *testing.T) {
	srv, _ := tcpPair(t)
	nc := &slowCloseConn{Conn: srv}
	c := newConn(nc, nc, false, "", connConfig{})
	go func() { _ = c.CloseNow() }()
	for !c.isClosed() {
		runtime.Gosched()
	}
	if err := context.Cause(c.Context()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("cause: %v", err)
	}
	if err := c.Close(t.Context(), StatusNormalClosure, ""); err != nil {
		t.Fatalf("close on a closing connection: %v", err)
	}
}

// CloseRead, a local Close, the peer's Close and a CloseNow racing on one
// connection never deadlock: Close returns nil and shutdown completes.
func TestCloseReadClosePeerCloseStorm(t *testing.T) {
	for i := range 60 {
		mode := i % 3
		srv, cli := tcpPair(t)
		c := newConn(srv, srv, false, "", connConfig{})
		c.CloseRead(t.Context())
		input := frame(opClose, true, []byte{3, 0xe8})
		if mode == 1 {
			input = append(frame(opText, true, []byte("x")), input...)
		}
		go func() { _, _ = cli.Write(input) }()
		// The peer closes once the server ends its side.
		go func() { _, _ = io.Copy(io.Discard, cli); cli.Close() }()
		if mode == 2 {
			go func() { _ = c.CloseNow() }()
		}
		done := make(chan error, 1)
		go func() { done <- c.Close(c.Context(), StatusNormalClosure, "") }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("iteration %d: close: %v", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: close hung", i)
		}
		<-c.Context().Done()
		cause := context.Cause(c.Context())
		if code := CloseStatus(cause); code != StatusNormalClosure && code != StatusPolicyViolation && !errors.Is(cause, net.ErrClosed) {
			t.Fatalf("iteration %d: cause %v", i, cause)
		}
		shutdownDone := make(chan struct{})
		go func() { c.shutdown(); close(shutdownDone) }()
		select {
		case <-shutdownDone:
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: shutdown hung", i)
		}
		cli.Close()
	}
}

// A handler that returns while its own goroutines still read and write on the
// connection leaves fasthttp's recycled transport untouched.
func TestShutdownRacesHandlerGoroutines(t *testing.T) {
	const conns = 20
	finished := make(chan struct{}, conns)
	ts := startServer(t, nil, func(c *Conn) {
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				if _, _, err := c.Read(c.Context()); err != nil {
					return
				}
			}
		})
		wg.Go(func() {
			for {
				if err := c.Write(c.Context(), MessageText, []byte("tick")); err != nil {
					return
				}
			}
		})
		go func() { wg.Wait(); finished <- struct{}{} }()
	})
	for range conns {
		c := ts.dial(t, nil)
		_ = c.Write(t.Context(), MessageText, []byte("x"))
		_, _, _ = c.Read(t.Context())
		_ = c.CloseNow()
	}
	for range conns {
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("handler goroutines did not finish")
		}
	}
}

// A pong satisfies only the ping it answers: duplicates, pongs for an earlier
// ping and foreign pongs do not complete the next one.
func TestPingIgnoresStalePongs(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	c.CloseRead(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Ping(t.Context()) }()
	h, first := peer.recv()
	if h != 0x80|opPing {
		t.Fatalf("got %#x", h)
	}
	peer.send(frame(opPong, true, first), frame(opPong, true, first))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	go func() { done <- c.Ping(ctx) }()
	_, second := peer.recv()
	if bytes.Equal(first, second) {
		t.Fatal("the ping payload did not change")
	}
	peer.send(frame(opPong, true, first), frame(opPong, true, []byte("foreign")))
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stale pong completed the ping: %v", err)
	}
	go func() { done <- c.Ping(t.Context()) }()
	_, third := peer.recv()
	peer.send(frame(opPong, true, third))
	if err := <-done; err != nil {
		t.Fatalf("ping after stale pongs: %v", err)
	}
}

// Ping waiting for its pong on the connection's own context reports the close
// reason, not a cancellation, when the connection closes.
func TestPingOnConnContextReportsCloseReason(t *testing.T) {
	for range 20 {
		c, peer := newRawServer(t, connConfig{})
		done := make(chan error, 1)
		go func() { done <- c.Ping(c.Context()) }()
		peer.recv() // The ping is out; the pong never comes.
		_ = c.CloseNow()
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("ping: %v", err)
		}
	}
}

// ReadTimeout does not apply to CloseRead: a write-only connection whose peer
// is silent for longer than ReadTimeout still answers a later ping.
func TestCloseReadIgnoresReadTimeout(t *testing.T) {
	c, peer := newRawServer(t, connConfig{readTimeout: 20 * time.Millisecond})
	c.CloseRead(t.Context())
	time.Sleep(80 * time.Millisecond) // Longer than ReadTimeout; nothing else to wait for.
	peer.send(frame(opPing, true, []byte("p")))
	if h, p := peer.recv(); h != 0x80|opPong || string(p) != "p" {
		t.Fatalf("got %#x %q", h, p)
	}
	if c.isClosed() {
		t.Fatal("CloseRead closed the connection after ReadTimeout")
	}
}

// Read, Write and Ping with an already ended context fail with the context's
// error on the uncontended path and leave the connection usable.
func TestDoneContextLeavesConnectionUsable(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := c.Read(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("read: %v", err)
	}
	if err := c.Write(ctx, MessageText, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("write: %v", err)
	}
	if err := c.Ping(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ping: %v", err)
	}
	if c.isClosed() {
		t.Fatal("a call with an ended context closed the connection")
	}
	if err := c.Write(t.Context(), MessageText, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if h, p := peer.recv(); h != 0x80|opText || string(p) != "ok" {
		t.Fatalf("got %#x %q", h, p)
	}
}

// A peer that sends its Close frame and then ends the TCP connection is
// reported with its status code, not as an abnormal closure.
func TestCloseFrameThenEOFReportsPeerStatus(t *testing.T) {
	srv, cli := tcpPair(t)
	c := newConn(srv, srv, false, "", connConfig{})
	t.Cleanup(func() { _ = c.CloseNow() })
	if _, err := cli.Write(frame(opClose, true, []byte{3, 0xe9})); err != nil {
		t.Fatal(err)
	}
	cli.Close()
	if _, _, err := c.Read(t.Context()); CloseStatus(err) != StatusGoingAway {
		t.Fatalf("read: %v", err)
	}
	if CloseStatus(context.Cause(c.Context())) != StatusGoingAway {
		t.Fatalf("cause: %v", context.Cause(c.Context()))
	}
}

// A failed acquire, whatever ended it, never takes or disturbs the holder's
// token, and wait leaves the lock free.
func TestAcquireFailureKeepsToken(t *testing.T) {
	for _, mode := range []string{"cancelled", "deadline", "expired", "closed", "released"} {
		t.Run(mode, func(t *testing.T) {
			c, _ := newRawServer(t, connConfig{})
			l := newLock()
			l <- struct{}{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var deadline time.Time
			var want error
			switch mode {
			case "cancelled":
				cancel()
				want = context.Canceled
			case "deadline":
				deadline, want = time.Now().Add(20*time.Millisecond), os.ErrDeadlineExceeded
			case "expired":
				deadline, want = time.Now().Add(-time.Second), os.ErrDeadlineExceeded
			case "closed":
				_ = c.CloseNow()
				want = net.ErrClosed
			default:
				l.release()
			}
			if err := c.acquire(ctx, l, deadline); !errors.Is(err, want) {
				t.Fatalf("acquire: %v, want %v", err, want)
			}
			if len(l) != 1 {
				t.Fatalf("%d tokens after acquire", len(l))
			}
			l.release()
			l.wait()
			if len(l) != 0 {
				t.Fatal("wait leaked a token")
			}
		})
	}
}

// deadlineConn records the read deadlines set on it.
type deadlineConn struct {
	net.Conn

	mu   sync.Mutex
	last time.Time
	n    int
}

func (c *deadlineConn) SetReadDeadline(d time.Time) error {
	c.mu.Lock()
	c.last, c.n = d, c.n+1
	c.mu.Unlock()
	return nil
}

func (c *deadlineConn) deadline() (time.Time, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last, c.n
}

// An abort from a call's earlier context must not touch the deadline of a
// later call, and after stopWatch nothing is armed or aborted any more.
func TestWatchStaleAbortIgnored(t *testing.T) {
	nc := &deadlineConn{}
	w := &newConn(nc, nc, false, "", connConfig{}).rdWatch
	old, cancelOld := context.WithCancel(t.Context())
	defer cancelOld()
	if _, err := w.begin(old, time.Time{}); err != nil {
		t.Fatal(err)
	}
	oldGen := w.gen
	w.end()
	next := time.Now().Add(time.Hour)
	if _, err := w.begin(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	w.abort(oldGen, context.Canceled) // The old context's callback runs late.
	if d, _ := nc.deadline(); !d.Equal(next) {
		t.Fatalf("a stale abort changed the deadline to %v", d)
	}
	w.abort(w.gen, context.Canceled)
	if d, _ := nc.deadline(); !d.Equal(aLongTimeAgo) {
		t.Fatalf("the current abort left the deadline at %v", d)
	}
	w.end()
	w.close()
	_, n := nc.deadline()
	w.abort(w.gen, context.Canceled)
	if _, err := w.begin(t.Context(), time.Time{}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("begin after stop: %v", err)
	}
	if _, m := nc.deadline(); m != n {
		t.Fatal("the stopped watch touched the transport")
	}
}

// refusingConn reports its reads and refuses the deadline a cancellation sets.
type refusingConn struct {
	net.Conn

	reading chan struct{}
}

func (c refusingConn) Read(p []byte) (int, error) {
	signal(c.reading)
	return c.Conn.Read(p)
}

func (c refusingConn) SetReadDeadline(d time.Time) error {
	if d.Equal(aLongTimeAgo) {
		return errors.New("deadline refused")
	}
	return c.Conn.SetReadDeadline(d)
}

// A cancelled call whose transport refuses the deadline is interrupted by
// closing the connection, which reports the context's error.
func TestCancelClosesConnWhenDeadlineRefused(t *testing.T) {
	srv, _ := tcpPair(t)
	reading := make(chan struct{}, 1)
	nc := hijackLike{Conn: refusingConn{Conn: srv, reading: reading}}
	c := newConn(nc, nc, false, "", connConfig{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, err := c.Read(ctx)
		done <- err
	}()
	<-reading
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !errors.Is(context.Cause(c.Context()), context.Canceled) {
			t.Fatalf("read: %v, cause: %v", err, context.Cause(c.Context()))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read was not interrupted")
	}
}

// fatal reports the context's error first, then an expired deadline, keeps a
// timeout, maps anything else to an abnormal closure; the first reason sticks.
func TestFatalPrecedence(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context //nolint:containedctx // Table input.
		in   error
		want error
	}{
		{"cancelled context wins over EOF", cancelled, io.EOF, context.Canceled},
		{"expired deadline wins over EOF", pastDeadlineContext{t.Context()}, io.EOF, context.DeadlineExceeded},
		{"timeout kept", t.Context(), os.ErrDeadlineExceeded, os.ErrDeadlineExceeded},
		{"transport error", t.Context(), io.EOF, CloseError{Code: StatusAbnormalClosure, Reason: "EOF"}},
	} {
		c, _ := newRawServer(t, connConfig{})
		if err := c.fatal(tc.ctx, tc.in); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if err := c.fatal(t.Context(), errors.New("later")); !errors.Is(err, tc.want) {
			t.Fatalf("%s: a second fatal returned %v", tc.name, err)
		}
	}
}

// A pong that CloseRead cannot deliver within WriteTimeout ends the connection
// rather than leaving a silent reader behind a live context.
func TestCloseReadPongTimeoutClosesConnection(t *testing.T) {
	srv, cli, _ := pipePair(t)
	c := newConn(srv, srv, false, "", connConfig{writeTimeout: 50 * time.Millisecond})
	t.Cleanup(func() { _ = c.CloseNow() })
	c.CloseRead(t.Context())
	if _, err := cli.Write(frame(opPing, true, []byte("p"))); err != nil { // The pong is never read.
		t.Fatal(err)
	}
	select {
	case <-c.Context().Done():
		if cause := context.Cause(c.Context()); !isTimeout(cause) {
			t.Fatalf("cause: %v", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("connection not closed after the pong timed out")
	}
}

// When two Close calls wait for the peer, the one with the earlier deadline
// closes the connection at its deadline and both return nil.
func TestCloseShorterDeadlineEndsBothWaits(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	long := make(chan error, 1)
	go func() { long <- c.Close(t.Context(), StatusNormalClosure, "") }()
	peer.expectClose(StatusNormalClosure)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.Close(ctx, StatusNormalClosure, ""); err != nil {
		t.Fatalf("close with the shorter deadline: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("close with the shorter deadline took %v", d)
	}
	if err := <-long; err != nil {
		t.Fatalf("close with the longer deadline: %v", err)
	}
	if cause := context.Cause(c.Context()); !errors.Is(cause, context.DeadlineExceeded) {
		t.Fatalf("cause: %v", cause)
	}
}

// The wait of Close ends at the caller's deadline; a shorter ReadTimeout does
// not cut it short.
func TestCloseContextDeadlineOutlivesReadTimeout(t *testing.T) {
	const readTimeout = 30 * time.Millisecond
	c, peer := newRawServer(t, connConfig{readTimeout: readTimeout})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Close(ctx, StatusNormalClosure, "") }()
	peer.expectClose(StatusNormalClosure)
	time.Sleep(4 * readTimeout) // The peer answers only after ReadTimeout has passed.
	peer.send(frame(opClose, true, []byte{3, 0xe8}))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if cause := context.Cause(c.Context()); CloseStatus(cause) != StatusNormalClosure {
		t.Fatalf("cause: %v", cause)
	}
}

// Once the Close frame is out, a later Close with its own deadline ends the
// wait at that deadline even while a control reply holds the frame lock.
func TestSecondCloseDeadlineEndsWait(t *testing.T) {
	srv, cli, writes := pipePair(t)
	c := newConn(srv, srv, false, "", connConfig{})
	t.Cleanup(func() { _ = c.CloseNow() })
	peer := &rawPeer{Conn: cli, t: t}
	firstDone := make(chan error, 1)
	go func() { firstDone <- c.Close(t.Context(), StatusNormalClosure, "") }()
	peer.expectClose(StatusNormalClosure)
	<-writes // The first Close's frame.
	if _, err := cli.Write(frame(opPing, true, []byte("p"))); err != nil {
		t.Fatal(err)
	}
	<-writes // The pong holds the frame lock until the peer reads it.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := c.Close(ctx, StatusNormalClosure, ""); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if cause := context.Cause(c.Context()); !errors.Is(cause, context.DeadlineExceeded) {
		t.Fatalf("cause: %v", cause)
	}
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the first Close did not end")
	}
}

// After the peer closed the connection, Ping reports the close reason like
// Read and Write do.
func TestPingAfterPeerCloseReportsReason(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	peer.send(frame(opClose, true, append([]byte{3, 0xf0}, "policy"...)))
	if _, _, err := c.Read(t.Context()); CloseStatus(err) != StatusPolicyViolation {
		t.Fatalf("read: %v", err)
	}
	if err := c.Ping(t.Context()); CloseStatus(err) != StatusPolicyViolation {
		t.Fatalf("ping: %v", err)
	}
	if err := c.Write(t.Context(), MessageText, nil); CloseStatus(err) != StatusPolicyViolation {
		t.Fatalf("write: %v", err)
	}
}

// Nothing but the peer's reply may follow the Close frame; Ping is refused.
func TestPingAfterCloseFrame(t *testing.T) {
	c, peer := newRawServer(t, connConfig{})
	closeDone := make(chan error, 1)
	go func() { closeDone <- c.Close(t.Context(), StatusNormalClosure, "bye") }()
	if h, _ := peer.recv(); h != 0x80|opClose {
		t.Fatalf("first frame %#x, want close", h)
	}
	if err := c.Ping(t.Context()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("ping after the Close frame: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var h [2]byte
	if _, err := io.ReadFull(peer, h[:]); !isTimeout(err) {
		t.Fatalf("after the Close frame: frame %#x, %v", h[0], err)
	}
	peer.send(frame(opClose, true, []byte{3, 0xe8}))
	if err := <-closeDone; err != nil {
		t.Fatalf("close: %v", err)
	}
}

// deadlineSpyConn records the read and write deadlines actually set.
type deadlineSpyConn struct {
	net.Conn

	mu          sync.Mutex
	read, write time.Time
}

func (c *deadlineSpyConn) SetReadDeadline(d time.Time) error {
	c.mu.Lock()
	c.read = d
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(d)
}

func (c *deadlineSpyConn) SetWriteDeadline(d time.Time) error {
	c.mu.Lock()
	c.write = d
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(d)
}

func (c *deadlineSpyConn) SetDeadline(d time.Time) error {
	c.mu.Lock()
	c.read, c.write = d, d
	c.mu.Unlock()
	return c.Conn.SetDeadline(d)
}

// The deadline cache agrees with the socket after every call while the
// connection stays usable, contexts expiring between calls included.
func TestDeadlineCacheAgreesWithSocket(t *testing.T) {
	srv, cli := tcpPair(t)
	dc := &deadlineSpyConn{Conn: srv}
	c := newConn(dc, dc, false, "", connConfig{readTimeout: 2 * time.Second, writeTimeout: 3 * time.Second})
	t.Cleanup(func() { _ = c.CloseNow() })
	peer := bufio.NewReader(cli)
	agree := func(stage string) {
		t.Helper()
		dc.mu.Lock()
		defer dc.mu.Unlock()
		for _, w := range []struct {
			name string
			w    *ctxWatch
			got  time.Time
		}{{"read", &c.rdWatch, dc.read}, {"write", &c.wrWatch, dc.write}} {
			w.w.mu.Lock()
			set, last := w.w.set, w.w.last
			w.w.mu.Unlock()
			if set && !last.Equal(w.got) {
				t.Fatalf("%s: %s cache says %v, socket has %v", stage, w.name, last, w.got)
			}
		}
	}
	ctx := t.Context()
	// 1. Write with a context deadline, then let that deadline pass between calls.
	wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if err := c.Write(wctx, MessageBinary, []byte("a")); err != nil {
		t.Fatal(err)
	}
	agree("write with ctx deadline")
	if _, _, _, err := readPlainFrame(peer); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond) // The AfterFunc fires with no call active.
	cancel()
	agree("after the write context expired")
	// 2. A plain Write afterwards.
	if err := c.Write(ctx, MessageBinary, []byte("b")); err != nil {
		t.Fatal(err)
	}
	agree("plain write")
	if _, _, _, err := readPlainFrame(peer); err != nil {
		t.Fatal(err)
	}
	// 3. Read serving a ping, whose reply arms the write side, then data.
	if _, err := cli.Write(append(frame(opPing, true, []byte("p")), frame(opBinary, true, []byte("x"))...)); err != nil {
		t.Fatal(err)
	}
	rctx, rcancel := context.WithTimeout(ctx, time.Second)
	if _, p, err := c.Read(rctx); err != nil || string(p) != "x" {
		t.Fatalf("read: %q %v", p, err)
	}
	agree("read with reply")
	if op, _, _, err := readPlainFrame(peer); err != nil || op != opPong {
		t.Fatalf("pong: %d %v", op, err)
	}
	time.Sleep(1100 * time.Millisecond) // The read context expires with no call active.
	rcancel()
	agree("after the read context expired")
	// 4. Ping/pong round trip from our side, pong handled by a Read.
	go func() {
		op, _, payload, err := readPlainFrame(peer)
		if err == nil && op == opPing {
			_, _ = cli.Write(frame(opPong, true, payload))
			_, _ = cli.Write(frame(opBinary, true, []byte("y")))
		}
	}()
	readDone := make(chan error, 1)
	go func() {
		_, _, err := c.Read(ctx)
		readDone <- err
	}()
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-readDone; err != nil {
		t.Fatal(err)
	}
	agree("after ping and read")
	// 5. A Reader whose context is cancelled between its Read calls.
	if _, err := cli.Write(append(frame(opBinary, false, []byte("12")), frame(opContinuation, true, []byte("34"))...)); err != nil {
		t.Fatal(err)
	}
	mctx, mcancel := context.WithCancel(ctx)
	_, r, err := c.Reader(mctx)
	if err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := r.Read(one[:]); err != nil {
		t.Fatal(err)
	}
	mcancel()
	time.Sleep(20 * time.Millisecond)
	agree("after the reader context was cancelled between reads")
	if _, err := r.Read(one[:]); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel: %v", err)
	}
	if c.isClosed() {
		t.Fatal("closed")
	}
	// 6. Plain write still works and the socket agrees.
	if err := c.Write(ctx, MessageBinary, []byte("z")); err != nil {
		t.Fatal(err)
	}
	agree("final write")
}

// A callback that panics or exits its goroutine closes the connection,
// whichever call it ran in, and leaves shutdown nothing to wait for.
func TestControlCallbackPanicClosesConnection(t *testing.T) {
	boom := func(context.Context, []byte) { panic("callback") }
	def := newTestDeflater()
	z := def.message(t, []byte(strings.Repeat("compressed ", 100)))
	for _, tc := range []struct {
		name    string
		deflate bool
		frames  [][]byte
		close   bool
	}{
		{name: "Read", frames: [][]byte{frame(opText, false, []byte("hel")), frame(opPing, true, nil), frame(opContinuation, true, []byte("lo"))}},
		{name: "compressed Read", deflate: true, frames: [][]byte{frame(opText|rsv1, false, z[:len(z)/2]), frame(opPing, true, nil), frame(opContinuation, true, z[len(z)/2:])}},
		{name: "Close", frames: [][]byte{frame(opPing, true, nil)}, close: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := connConfig{onPing: boom}
			if tc.deflate {
				cfg.deflate = newDeflateConfig(true, true, 0, 0)
			}
			c, peer := newRawServer(t, cfg)
			peer.send(append(tc.frames, frame(opText, true, []byte("next")))...)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			func() {
				defer func() {
					if recover() == nil {
						t.Error("the callback's panic did not reach the caller")
					}
				}()
				if tc.close {
					_ = c.Close(ctx, StatusNormalClosure, "")
				} else {
					_, _, _ = c.Read(ctx)
				}
			}()
			if cause := context.Cause(c.Context()); !errors.Is(cause, errCallbackPanicked) {
				t.Fatalf("closed with %v", cause)
			}
			if err := readErr(t, c); !errors.Is(err, errCallbackPanicked) || !errors.Is(err, net.ErrClosed) {
				t.Fatalf("next read: %v", err)
			}
			done := make(chan struct{})
			go func() { c.shutdown(); close(done) }()
			receive(t, done, "shutdown")
		})
	}
	t.Run("pong with a Ping in flight", func(t *testing.T) {
		c, peer := newRawServer(t, connConfig{onPong: boom})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		pingErr := make(chan error, 1)
		go func() { pingErr <- c.Ping(ctx) }()
		peer.recv()
		peer.send(frame(opPong, true, []byte("unsolicited")))
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the callback's panic did not reach the caller")
				}
			}()
			_, _, _ = c.Read(ctx)
		}()
		if err := receive(t, pingErr, "Ping"); !errors.Is(err, errCallbackPanicked) {
			t.Fatalf("ping: %v", err)
		}
	})
	t.Run("Goexit", func(t *testing.T) {
		c, peer := newRawServer(t, connConfig{onPing: func(context.Context, []byte) { runtime.Goexit() }})
		peer.send(frame(opPing, true, nil), frame(opText, true, []byte("next")))
		returned := false
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _, _ = c.Read(t.Context())
			returned = true
		}()
		receive(t, done, "the reading goroutine to end")
		if returned {
			t.Fatal("Read returned after its callback exited the goroutine")
		}
		if err := readErr(t, c); !errors.Is(err, errCallbackPanicked) || !errors.Is(err, net.ErrClosed) {
			t.Fatalf("next read: %v", err)
		}
		done = make(chan struct{})
		go func() { c.shutdown(); close(done) }()
		receive(t, done, "shutdown")
	})
}

// sendTooBig sends a message far over the limit of the peer, which must not fail
// before the peer's Close frame tells why it was refused.
func sendTooBig(t *testing.T, sender *Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := sender.Write(ctx, MessageBinary, make([]byte, 8<<20))
	if err != nil {
		t.Errorf("write: %v", err)
	}
	for err == nil {
		_, _, err = sender.Read(ctx)
	}
	if CloseStatus(err) != StatusMessageTooBig {
		t.Errorf("read: %v, want status %d", err, StatusMessageTooBig)
	}
}

// A peer in the middle of sending a message that is too big still learns why
// the connection was closed: closing the socket with its data unread would
// reset the connection and lose the Close frame.
func TestTooBigStatusReachesSendingPeer(t *testing.T) {
	tlsConfig := serverTLSConfig(t)
	for _, tt := range []struct {
		name          string
		maxConnsPerIP int
		tls           bool
	}{
		{name: "plain"},
		{name: "MaxConnsPerIP", maxConnsPerIP: 100},
		{name: "TLS", tls: true},
		{name: "MaxConnsPerIP TLS", maxConnsPerIP: 100, tls: true},
	} {
		configure := func(s *fasthttp.Server) {
			s.MaxConnsPerIP = tt.maxConnsPerIP
			if tt.tls {
				s.TLSConfig = tlsConfig
			}
		}
		t.Run(tt.name+"/to server", func(t *testing.T) {
			got := make(chan error, 1)
			ts := startServerWith(t, &AcceptOptions{MaxMessageSize: 1024}, func(c *Conn) {
				_, _, err := c.Read(context.Background())
				got <- err
			}, configure)
			sendTooBig(t, ts.dial(t, nil))
			if err := receive(t, got, "the server's read"); CloseStatus(err) != StatusMessageTooBig {
				t.Fatalf("server read: %v", err)
			}
		})
		t.Run(tt.name+"/to client", func(t *testing.T) {
			done := make(chan struct{})
			ts := startServerWith(t, nil, func(c *Conn) { sendTooBig(t, c); close(done) }, configure)
			// The connection is not wrapped, so that it can be closed for writing.
			opts := ts.dialOpts(&DialOptions{MaxMessageSize: 1024})
			opts.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", ts.addr) }
			url := "ws://example.com/"
			if tt.tls {
				url, opts.TLSConfig = "wss://example.com/", &tls.Config{InsecureSkipVerify: true}
			}
			c, err := Dial(t.Context(), url, opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := c.Read(t.Context()); CloseStatus(err) != StatusMessageTooBig {
				t.Fatalf("client read: %v", err)
			}
			receive(t, done, "the server's check")
		})
	}
}

// The peer learns the reason as well over the connections of a listener that
// wraps them, whether they show how to end one direction or, as those of
// netutil.LimitListener, do not, and over connections in memory. One that waits
// for the server to end its direction is not kept waiting if the server can.
func TestTooBigStatusOverWrappedTransports(t *testing.T) {
	hidden := func(nc net.Conn) net.Conn { return struct{ net.Conn }{nc} }
	shown := func(nc net.Conn) net.Conn {
		return struct{ *net.TCPConn }{nc.(*net.TCPConn)} //nolint:forcetypeassert // The listener accepts TCP.
	}
	for _, tt := range []struct {
		name          string
		wrap          func(net.Conn) net.Conn
		maxConnsPerIP int
		ends          bool
	}{
		{"hidden", hidden, 0, false},
		{"hidden MaxConnsPerIP", hidden, 100, false},
		{"shown", shown, 0, true},
		{"shown MaxConnsPerIP", shown, 100, true},
		{"memory", nil, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mem := fasthttputil.NewInmemoryListener()
			opts := &DialOptions{Dial: func(string) (net.Conn, error) { return mem.Dial() }}
			var ln net.Listener = mem
			if tt.wrap != nil {
				tcp, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				ln = wrapListener{Listener: tcp, wrap: tt.wrap}
				opts.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", tcp.Addr().String()) }
			}
			defer ln.Close()
			s := &fasthttp.Server{
				Handler: func(ctx *fasthttp.RequestCtx) {
					_ = Accept(ctx, nil, func(c *Conn) { _, _, _ = c.Read(context.Background()) })
				},
				MaxConnsPerIP: tt.maxConnsPerIP,
			}
			go func() { _ = s.Serve(ln) }()
			c, err := Dial(t.Context(), "ws://example.com/", opts)
			if err != nil {
				t.Fatal(err)
			}
			sendTooBig(t, c)
			if !tt.ends {
				return
			}

			if c, err = Dial(t.Context(), "ws://example.com/", opts); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.CloseNow() }()
			start := time.Now()
			if _, err := c.nc.Write(frame(opBinary, false, make([]byte, DefaultMaxMessageSize+1))[:1024]); err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, c.r)
			if d := time.Since(start); d > lingerTimeout/2 {
				t.Errorf("the server ended its direction after %v", d)
			}
		})
	}
}

// halfPipe is a pipe that says its directions end apart, and takes a while to
// end one, as a TLS connection can.
type halfPipe struct{ net.Conn }

const halfCloseTime = time.Millisecond

func (halfPipe) CloseWrite() error {
	time.Sleep(halfCloseTime)
	return nil
}

// The wait for a peer that keeps its side open after a violation ends at the
// read's deadline, or once the peer has been silent for long enough. What the
// application does after the peer was told does not cut it short.
func TestViolationWaitIsBounded(t *testing.T) {
	const at = 50 * time.Millisecond // The peer was told at once, and sends once more at twice that.
	read := func(c *Conn) error {
		_, _, err := c.Read(context.Background())
		return err
	}
	// during runs f, which must take no more than bound, while the read waits.
	during := func(f func(c *Conn), bound time.Duration) func(t *testing.T, c *Conn) error {
		return func(t *testing.T, c *Conn) error {
			var wg sync.WaitGroup
			defer wg.Wait()
			wg.Go(func() {
				time.Sleep(at)
				start := time.Now()
				f(c)
				if d := time.Since(start); d != bound {
					t.Errorf("the call returned after %v, want %v", d, bound)
				}
			})
			return read(c)
		}
	}
	for _, tt := range []struct {
		name string
		cfg  connConfig
		read func(t *testing.T, c *Conn) error
		want time.Duration
	}{
		{"context deadline", connConfig{}, func(_ *testing.T, c *Conn) error {
			ctx, cancel := context.WithTimeout(context.Background(), at)
			defer cancel()
			_, _, err := c.Read(ctx)
			return err
		}, at},
		{"ReadTimeout", connConfig{readTimeout: at}, func(_ *testing.T, c *Conn) error { return read(c) }, at},
		{"silent peer", connConfig{}, func(_ *testing.T, c *Conn) error { return read(c) }, 2*at + lingerTimeout},
		{"context of the connection", connConfig{}, func(_ *testing.T, c *Conn) error {
			// The violation ends it, which aborts a read in progress.
			ctx, cancel := context.WithTimeout(c.Context(), time.Minute)
			defer cancel()
			_, _, err := c.Read(ctx)
			return err
		}, 2*at + lingerTimeout},
		{"context cancelled", connConfig{}, func(_ *testing.T, c *Conn) error {
			ctx, cancel := context.WithCancel(context.Background())
			defer time.AfterFunc(at, cancel).Stop()
			_, _, err := c.Read(ctx)
			return err
		}, 2*at + lingerTimeout},
		{"CloseNow", connConfig{}, during(func(c *Conn) { _ = c.CloseNow() }, 0), 2*at + lingerTimeout},
		{"Close", connConfig{}, during(func(c *Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), at/2)
			defer cancel()
			_ = c.Close(ctx, StatusNormalClosure, "")
		}, at/2), 2*at + lingerTimeout},
		{"Close with the connection's context", connConfig{}, during(func(c *Conn) {
			_ = c.Close(c.Context(), StatusNormalClosure, "")
		}, 0), 2*at + lingerTimeout},
		{"handler returns", connConfig{}, during((*Conn).shutdown, at+lingerTimeout), 2*at + lingerTimeout},
	} {
		test := func(t *testing.T, halfClose bool) {
			synctest.Test(t, func(t *testing.T) {
				srv, peer := net.Pipe()
				nc := srv
				if halfClose {
					nc = halfPipe{srv}
				}
				tt.cfg.maxMessageSize = 100
				c := newConn(nc, nc, false, "", tt.cfg)
				var wg sync.WaitGroup
				defer peer.Close()
				defer wg.Wait()
				_ = peer.SetDeadline(time.Now().Add(time.Minute))
				wg.Go(func() {
					_, _ = peer.Write(frame(opBinary, false, make([]byte, 200))[:8])
					op, _, payload, err := readPlainFrame(peer)
					if err != nil || op != opClose || StatusCode(binary.BigEndian.Uint16(payload)) != StatusMessageTooBig {
						t.Errorf("peer got op %d %q, %v", op, payload, err)
					}
					time.Sleep(2 * at)
					if _, err := peer.Write([]byte{0}); (err == nil) != (tt.want > 2*at) {
						t.Errorf("the peer's write at %v: %v", 2*at, err)
					}
					if n, err := peer.Read(make([]byte, 1)); n != 0 || err != io.EOF {
						t.Errorf("peer read %d bytes, %v, want EOF", n, err)
					}
				})
				start := time.Now()
				if err := tt.read(t, c); CloseStatus(err) != StatusMessageTooBig {
					t.Errorf("read: %v", err)
				}
				if d := time.Since(start); d != tt.want {
					t.Errorf("the wait ended after %v, want %v", d, tt.want)
				}
				if err := context.Cause(c.Context()); CloseStatus(err) != StatusMessageTooBig {
					t.Errorf("cause: %v", err)
				}
			})
		}
		t.Run(tt.name, func(t *testing.T) { test(t, true) })
		t.Run(tt.name+" without half-close", func(t *testing.T) { test(t, false) })
	}
}

// A peer that waits for the server to close the connection first, as RFC 6455
// asks of a client, sees the server's direction end: the read does not wait for
// it any longer than that takes, and closes the transport.
func TestViolationWaitEndsWithPeer(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		t.Run("tls="+strconv.FormatBool(useTLS), func(t *testing.T) {
			srv, peer := tcpPair(t)
			sock := srv
			if useTLS {
				srv = tls.Server(srv, serverTLSConfig(t))
				peer = tls.Client(peer, &tls.Config{InsecureSkipVerify: true})
			}
			go func() {
				_, _ = peer.Write(frame(opBinary, false, make([]byte, 2048)))
				_, _ = io.Copy(io.Discard, peer)
				peer.Close()
			}()
			c := newConn(srv, srv, false, "", connConfig{maxMessageSize: 1024})
			start := time.Now()
			if _, _, err := c.Read(t.Context()); CloseStatus(err) != StatusMessageTooBig {
				t.Fatalf("read: %v", err)
			}
			if d := time.Since(start); d > lingerTimeout/2 {
				t.Errorf("the read waited for %v", d)
			}
			if err := sock.SetDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
				t.Errorf("the socket is still open: %v", err)
			}
		})
	}
}

// noDeadlineConn ignores deadlines, as a wrapper may.
type noDeadlineConn struct{ halfPipe }

func (noDeadlineConn) SetDeadline(time.Time) error      { return nil }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return nil }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return nil }

// The wait for the peer ends without the help of the transport's deadlines.
func TestViolationWaitEndsWithoutDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, peer := net.Pipe()
		defer peer.Close()
		c := newConn(noDeadlineConn{halfPipe{srv}}, srv, false, "", connConfig{maxMessageSize: 100})
		go func() {
			_, _ = peer.Write(frame(opBinary, false, make([]byte, 200))[:8])
			_, _, _, _ = readPlainFrame(peer) // Then silence.
		}()
		done := make(chan error, 1)
		start := time.Now()
		go func() {
			_, _, err := c.Read(t.Context())
			done <- err
		}()
		select {
		case err := <-done:
			if d := time.Since(start); CloseStatus(err) != StatusMessageTooBig || d != lingerTimeout {
				t.Errorf("read returned %v after %v", err, d)
			}
		case <-time.After(time.Minute):
			t.Error("the read is still waiting after a minute")
			srv.Close()
			<-done
		}
	})
}

// callersConn is a connection that the caller gives a server. It hides its
// socket, ignores deadlines and counts its Close calls.
type callersConn struct {
	noDeadlineConn

	closed *atomic.Int32
}

func (c callersConn) Close() error {
	c.closed.Add(1)
	return c.noDeadlineConn.Close()
}

// acceptCallersConn has a server run handler on a callersConn that counts its
// Close calls in closed, and returns the peer's end after the handshake.
func acceptCallersConn(t *testing.T, closed *atomic.Int32, keep bool, handler func(*Conn)) net.Conn {
	t.Helper()
	srv, peer := net.Pipe()
	t.Cleanup(func() { srv.Close(); peer.Close() })
	s := &fasthttp.Server{KeepHijackedConns: keep, Handler: func(ctx *fasthttp.RequestCtx) {
		_ = Accept(ctx, &AcceptOptions{MaxMessageSize: 100}, handler)
	}}
	go func() { _ = s.ServeConn(callersConn{noDeadlineConn{halfPipe{srv}}, closed}) }()
	opts := &DialOptions{Dial: func(string) (net.Conn, error) { return peer, nil }}
	if _, err := Dial(t.Context(), "ws://example.com/", opts); err != nil {
		t.Fatal(err)
	}
	return peer
}

// The wait for the peer ends without the help of deadlines over an accepted
// connection of the caller's as well, for the read and for a handler that
// returns meanwhile. The connection is closed once.
func TestAcceptedViolationWaitEndsWithoutDeadlines(t *testing.T) {
	var h fasthttp.ResponseHeader
	_ = h.Header() // fasthttp's date goroutine must not start inside the bubble.
	for _, tt := range []struct {
		name      string
		peerReads bool
		returns   bool // The handler returns while the read waits.
		want      time.Duration
	}{
		{"silent peer", true, false, lingerTimeout},
		{"handler returns", true, true, lingerTimeout},
		{"peer does not read", false, false, closeTimeout},
	} {
		for _, keep := range []bool{false, true} {
			t.Run(tt.name+"/keep="+strconv.FormatBool(keep), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					type result struct {
						err    error
						at     time.Time
						closed int32
					}
					var closed atomic.Int32
					done := make(chan result, 1)
					peer := acceptCallersConn(t, &closed, keep, func(c *Conn) {
						read := func() {
							_, _, err := c.Read(context.Background())
							done <- result{err, time.Now(), closed.Load()}
						}
						if !tt.returns {
							read()
							return
						}
						go read()
						<-c.Context().Done()
					})
					start := time.Now()
					_, _ = peer.Write(frame(opBinary, true, make([]byte, 200)))
					if tt.peerReads {
						if op, _, p, err := readPlainFrame(peer); err != nil || op != opClose || StatusCode(binary.BigEndian.Uint16(p)) != StatusMessageTooBig {
							t.Errorf("the peer read opcode %d, %q, %v", op, p, err)
						}
					}
					select {
					case r := <-done:
						if d := r.at.Sub(start); CloseStatus(r.err) != StatusMessageTooBig || d != tt.want {
							t.Errorf("read returned %v after %v, want %v", r.err, d, tt.want)
						}
						if r.closed != 1 {
							t.Errorf("the connection was closed %d times when the read returned", r.closed)
						}
					case <-time.After(time.Minute):
						t.Error("the read is still waiting after a minute")
						peer.Close()
						<-done
					}
					synctest.Wait() // The handler has returned and fasthttp is done with the connection.
					if n := closed.Load(); n != 1 {
						t.Errorf("the connection was closed %d times", n)
					}
				})
			})
		}
	}
}

// CloseNow and a handler that returns end the calls in progress over a
// connection of the caller's that ignores deadlines as well. It is closed at
// once then, also if the handler goes on, and only once.
func TestCloseEndsCallsWithoutDeadlines(t *testing.T) {
	var h fasthttp.ResponseHeader
	_ = h.Header() // fasthttp's date goroutine must not start inside the bubble.
	read := func(c *Conn) error {
		_, _, err := c.Read(context.Background())
		return err
	}
	write := func(c *Conn) error { // The peer does not read.
		return c.Write(context.Background(), MessageBinary, make([]byte, 100))
	}
	for _, tt := range []struct {
		name    string
		call    func(c *Conn) error
		returns bool
	}{
		{"CloseNow ends a read", read, false},
		{"CloseNow ends a write", write, false},
		{"returning ends a read", read, true},
		{"returning ends a write", write, true},
	} {
		for _, keep := range []bool{false, true} {
			t.Run(tt.name+"/keep="+strconv.FormatBool(keep), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var closed atomic.Int32
					ended, release := make(chan error, 1), make(chan struct{})
					peer := acceptCallersConn(t, &closed, keep, func(c *Conn) {
						go func() { ended <- tt.call(c) }()
						time.Sleep(time.Second) // The call is in progress.
						if !tt.returns {
							_ = c.CloseNow()
							<-release
						}
					})
					start := time.Now()
					select {
					case err := <-ended:
						if d := time.Since(start); !errors.Is(err, net.ErrClosed) || d != time.Second {
							t.Errorf("the call returned %v after %v", err, d)
						}
					case <-time.After(time.Minute):
						t.Error("the call is still waiting after a minute")
						peer.Close()
						<-ended
					}
					synctest.Wait()
					if n := closed.Load(); n != 1 {
						t.Errorf("the connection was closed %d times when the call returned", n)
					}
					close(release)
					synctest.Wait() // The handler has returned and fasthttp is done with the connection.
					if n := closed.Load(); n != 1 {
						t.Errorf("the connection was closed %d times", n)
					}
				})
			})
		}
	}
}

// The Close of a connection of the caller's can take its time: under this one
// is a TLS connection, which says goodbye for up to five seconds to a peer that
// does not read. No call waits for that, only the end of the handler.
func TestCallsDoNotWaitForCallersClose(t *testing.T) {
	var h fasthttp.ResponseHeader
	_ = h.Header() // fasthttp's date goroutine must not start inside the bubble.
	tlsConfig := serverTLSConfig(t)
	for _, tt := range []struct {
		name string
		call func(c *Conn)
		want time.Duration
	}{
		{"CloseNow", func(c *Conn) { _ = c.CloseNow() }, 0},
		{"Read that CloseNow ends", func(c *Conn) {
			time.AfterFunc(time.Second, func() { _ = c.CloseNow() })
			_, _, _ = c.Read(context.Background())
		}, time.Second},
		{"Write that times out", func(c *Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = c.Write(ctx, MessageBinary, make([]byte, 100))
		}, time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, peer := net.Pipe() // Unbuffered: a write lasts until the peer reads it.
				defer peer.Close()
				var closed atomic.Int32
				took := make(chan time.Duration, 1)
				s := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
					_ = Accept(ctx, nil, func(c *Conn) {
						start := time.Now()
						tt.call(c)
						took <- time.Since(start)
					})
				}}
				go func() { _ = s.ServeConn(closeCountConn{Conn: tls.Server(srv, tlsConfig), closed: &closed}) }()
				opts := &DialOptions{Dial: func(string) (net.Conn, error) {
					return tls.Client(peer, &tls.Config{InsecureSkipVerify: true}), nil
				}}
				if _, err := Dial(t.Context(), "ws://example.com/", opts); err != nil {
					t.Fatal(err)
				}
				if d := <-took; d != tt.want {
					t.Errorf("the call returned after %v, want %v", d, tt.want)
				}
				time.Sleep(10 * time.Second)
				if n := closed.Load(); n != 1 {
					t.Errorf("the connection was closed %d times", n)
				}
			})
		})
	}
}

// slowPipe takes its time to end one direction and to close, after that has
// ended a read in progress, and counts the calls that it is in the middle of.
type slowPipe struct {
	noDeadlineConn

	busy                    *atomic.Int32
	endingTime, closingTime time.Duration
}

func (c slowPipe) CloseWrite() error {
	c.busy.Add(1)
	defer c.busy.Add(-1)
	time.Sleep(c.endingTime)
	return nil
}

func (c slowPipe) Close() error {
	c.busy.Add(1)
	defer c.busy.Add(-1)
	err := c.noDeadlineConn.Close()
	time.Sleep(c.closingTime)
	return err
}

// A handler that returns after a violation waits until nothing uses the
// transport anymore, since fasthttp recycles it next: neither what closes it
// when the peer's time runs out, nor what ends its direction when the peer is
// quick to close.
func TestShutdownWaitsForTransportAfterViolation(t *testing.T) {
	for _, tt := range []struct {
		name                    string
		endingTime, closingTime time.Duration
		peerCloses              bool
	}{
		{"silent peer", 0, 50 * time.Millisecond, false},
		{"peer closes", 50 * time.Millisecond, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, peer := net.Pipe()
			defer peer.Close()
			nc := slowPipe{noDeadlineConn{halfPipe{srv}}, new(atomic.Int32), tt.endingTime, tt.closingTime}
			c := newConn(nc, nc, false, "", connConfig{maxMessageSize: 100})
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond) // Bounds the peer's time.
			defer cancel()
			c.CloseRead(ctx)
			go func() {
				_, _ = peer.Write(frame(opBinary, false, make([]byte, 200))[:8])
				_, _, _, _ = readPlainFrame(peer)
				if tt.peerCloses {
					peer.Close()
				}
			}()
			<-c.Context().Done()
			c.shutdown()
			if n := nc.busy.Load(); n != 0 {
				t.Fatalf("shutdown returned while %d calls used the transport", n)
			}
		})
	}
}

// A connection whose Close frame for a violation cannot go out, since the peer
// does not read, is closed at once when the application asks for it, as the peer
// was not told yet, and after five seconds otherwise.
func TestCloseBeforePeerIsTold(t *testing.T) {
	for _, tt := range []struct {
		name      string
		close     func(c *Conn, cancel context.CancelFunc)
		deadlines bool // The transport honors them, as the end of a context requires.
		want      time.Duration
	}{
		{"CloseNow", func(c *Conn, _ context.CancelFunc) { _ = c.CloseNow() }, false, time.Second},
		{"handler returns", func(c *Conn, _ context.CancelFunc) { c.shutdown() }, false, time.Second},
		{"context cancelled", func(_ *Conn, cancel context.CancelFunc) { cancel() }, true, time.Second},
		{"nobody asks", func(*Conn, context.CancelFunc) {}, false, closeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, peer := net.Pipe()
				defer peer.Close()
				var nc net.Conn = noDeadlineConn{halfPipe{srv}}
				if tt.deadlines {
					nc = srv
				}
				c := newConn(nc, nc, false, "", connConfig{maxMessageSize: 100})
				go func() { _, _ = peer.Write(frame(opBinary, false, make([]byte, 200))[:8]) }()
				done := make(chan error, 1)
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() {
					_, _, err := c.Read(ctx)
					done <- err
				}()
				time.AfterFunc(time.Second, func() { tt.close(c, cancel) })
				select {
				case err := <-done:
					if d := time.Since(start); CloseStatus(err) != StatusMessageTooBig || d != tt.want {
						t.Errorf("read returned %v after %v", err, d)
					}
				case <-time.After(time.Minute):
					t.Error("the connection is still open after a minute")
					srv.Close()
					<-done
				}
			})
		})
	}
}

// The reason in the peer's Close frame explains why a write fails that was in
// progress, and the answer to the frame waiting for it, when the peer closes the
// connection: a peer refuses a message that way while it is still being sent.
func TestReceivedReasonExplainsFailedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cli, peer := net.Pipe()
		c := newConn(cli, cli, true, "", connConfig{})
		writeDone, readDone := make(chan error, 1), make(chan error, 1)
		go func() { writeDone <- c.Write(t.Context(), MessageBinary, make([]byte, 1000)) }()
		go func() {
			_, _, err := c.Read(t.Context())
			readDone <- err
		}()
		synctest.Wait() // The write is in progress.
		reason := appendClosePayload(nil, StatusMessageTooBig, "message too big")
		if _, err := peer.Write(appendFrame(nil, opClose, true, false, reason)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		peer.Close()
		for name, err := range map[string]error{
			"write": <-writeDone,
			"read":  <-readDone,
			"cause": context.Cause(c.Context()),
		} {
			if CloseStatus(err) != StatusMessageTooBig {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}

// A write can fail with the violation as soon as the Close frame is out, shortly
// before the connection's context ends. CloseNow leaves the transport to the
// read from then on.
func TestCloseNowBetweenCloseFrameAndContext(t *testing.T) {
	srv, _ := tcpPair(t)
	c := newConn(srv, srv, false, "", connConfig{})
	t.Cleanup(c.hangUp)
	c.reason.Store(&CloseError{Code: StatusMessageTooBig})
	c.closeStarted.Store(true)
	c.closeSent.Store(true)
	if err := c.Write(t.Context(), MessageText, nil); CloseStatus(err) != StatusMessageTooBig {
		t.Fatalf("write: %v", err)
	}
	if c.isClosed() {
		t.Fatal("the context ended already")
	}
	_ = c.CloseNow()
	if err := context.Cause(c.Context()); CloseStatus(err) != StatusMessageTooBig || c.ncClosed {
		t.Fatalf("cause: %v, transport closed: %v", err, c.ncClosed)
	}
}

// Calls that wait for another one, and the connection's context, report the
// violation as soon as the peer was told, not when the wait for it is over.
func TestViolationReportedToWaitingCalls(t *testing.T) {
	srv, peer := tcpPair(t)
	c := newConn(srv, srv, false, "", connConfig{maxMessageSize: 1024})
	t.Cleanup(func() { _ = c.CloseNow() })
	w, err := c.Writer(t.Context(), MessageText) // Left open: other writes wait for it.
	if err != nil {
		t.Fatal(err)
	}
	pingDone, writeDone, readDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { pingDone <- c.Ping(t.Context()) }()
	if op, _, _, err := readPlainFrame(peer); err != nil || op != opPing {
		t.Fatalf("peer got op %d, %v", op, err)
	}
	go func() { writeDone <- c.Write(t.Context(), MessageText, []byte("early")) }()
	go func() {
		_, _, err := c.Read(t.Context())
		readDone <- err
	}()
	if _, err := peer.Write(frame(opBinary, false, make([]byte, 2048))); err != nil {
		t.Fatal(err)
	}
	// The Close frame has arrived, and the peer keeps its side open.
	if op, _, _, err := readPlainFrame(peer); err != nil || op != opClose {
		t.Fatalf("peer got op %d, %v", op, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	for name, err := range map[string]error{
		"write":        c.Write(ctx, MessageText, []byte("x")),
		"cause":        context.Cause(c.Context()),
		"early write":  receive(t, writeDone, "the write"),
		"ping":         receive(t, pingDone, "the ping"),
		"writer":       w.Close(),
		"second write": c.Write(ctx, MessageText, []byte("x")),
	} {
		if CloseStatus(err) != StatusMessageTooBig {
			t.Errorf("%s: %v", name, err)
		}
	}
	select {
	case err := <-readDone:
		t.Fatalf("the read stopped waiting for the peer: %v", err)
	default:
	}
	peer.Close()
	if err := receive(t, readDone, "the read"); CloseStatus(err) != StatusMessageTooBig {
		t.Fatalf("read: %v", err)
	}
}

// A write that stalls until its own deadline, with the Close frame of a
// violation waiting behind it, does not hide the violation either.
func TestViolationReportedBehindStalledWrite(t *testing.T) {
	srv, peer, writes := pipePair(t)
	c := newConn(srv, srv, false, "", connConfig{maxMessageSize: 100})
	t.Cleanup(func() { _ = c.CloseNow() })
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	writeDone, readDone := make(chan error, 1), make(chan error, 1)
	go func() { writeDone <- c.Write(ctx, MessageBinary, make([]byte, 1000)) }()
	receive(t, writes, "a write")
	go func() {
		_, _, err := c.Read(t.Context())
		readDone <- err
	}()
	// The peer violates the limit and reads nothing.
	if _, err := peer.Write(frame(opBinary, false, make([]byte, 200))[:8]); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"write": receive(t, writeDone, "the write"),
		"read":  receive(t, readDone, "the read"),
		"cause": context.Cause(c.Context()),
	} {
		if CloseStatus(err) != StatusMessageTooBig {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A handler that closes the connection once its context ends, which it does
// while the peer is still sending, does not take the reason from the peer.
func TestTooBigStatusReachesPeerBeforeCloseNow(t *testing.T) {
	ts := startServer(t, &AcceptOptions{MaxMessageSize: 1024}, func(c *Conn) {
		defer func() { _ = c.CloseNow() }()
		c.CloseRead(context.Background())
		<-c.Context().Done()
	})
	sendTooBig(t, ts.dial(t, nil))
}

// A peer that reads only once it has sent its message learns the reason also
// when the handler was writing: that write is stalled until the peer reads, and
// the Close frame has to wait for it.
func TestTooBigStatusReachesPeerBehindStalledWrite(t *testing.T) {
	stalled := make(chan struct{})
	ts := startServer(t, &AcceptOptions{MaxMessageSize: 1024}, func(c *Conn) {
		var writes atomic.Int64
		go func() {
			for c.Write(context.Background(), MessageBinary, make([]byte, 1<<20)) == nil {
				writes.Add(1)
			}
		}()
		for before := int64(-1); before != writes.Load(); time.Sleep(50 * time.Millisecond) {
			before = writes.Load()
		}
		close(stalled)
		_, _, _ = c.Read(context.Background())
	})
	c := ts.dial(t, nil)
	receive(t, stalled, "a stalled write")
	start := time.Now()
	sendTooBig(t, c)
	if d := time.Since(start); d > closeTimeout/2 {
		t.Errorf("the peer learned it after %v", d)
	}
}

// A peer that was told of its violation can go on sending, and so gets to read
// the reason, whatever a handler does once the connection is over, whichever way
// it learns of that itself, and also when its calls use the connection's own
// context or one made from it, which the violation ends.
func TestPeerCanGoOnSendingAfterViolation(t *testing.T) {
	contexts := map[string]func(c *Conn) (context.Context, context.CancelFunc){
		"background": func(*Conn) (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
		"own": func(c *Conn) (context.Context, context.CancelFunc) { return c.Context(), func() {} },
		"derived": func(c *Conn) (context.Context, context.CancelFunc) {
			return context.WithTimeout(c.Context(), time.Minute)
		},
	}
	reads := map[string]func(ctx context.Context, c *Conn){
		"Read":      func(ctx context.Context, c *Conn) { go func() { _, _, _ = c.Read(ctx) }() },
		"CloseRead": func(ctx context.Context, c *Conn) { c.CloseRead(ctx) },
	}
	learns := map[string]func(ctx context.Context, c *Conn){
		"Context": func(_ context.Context, c *Conn) { <-c.Context().Done() },
		"Write": func(ctx context.Context, c *Conn) {
			for c.Write(ctx, MessageText, []byte("tick")) == nil {
				time.Sleep(time.Millisecond)
			}
		},
	}
	// Each of them also cancels the context of the read when the handler returns.
	ends := map[string]func(ctx context.Context, cancel context.CancelFunc, c *Conn){
		"returns":  func(context.Context, context.CancelFunc, *Conn) {},
		"CloseNow": func(_ context.Context, _ context.CancelFunc, c *Conn) { _ = c.CloseNow() },
		"Close": func(ctx context.Context, _ context.CancelFunc, c *Conn) {
			ctx, cancel := context.WithTimeout(ctx, time.Millisecond)
			defer cancel()
			_ = c.Close(ctx, StatusNormalClosure, "")
		},
		"cancelled Close": func(ctx context.Context, cancel context.CancelFunc, c *Conn) {
			cancel()
			_ = c.Close(ctx, StatusNormalClosure, "")
		},
	}
	run := func(t *testing.T, app func(c *Conn)) {
		cleanedUp := make(chan struct{})
		ts := startServer(t, &AcceptOptions{MaxMessageSize: 1024}, func(c *Conn) {
			defer close(cleanedUp)
			app(c)
		})
		peer := ts.dial(t, nil)
		_ = peer.nc.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := peer.nc.Write(frame(opBinary, false, make([]byte, 2048))); err != nil {
			t.Fatal(err)
		}
		op, payload := opText, []byte(nil)
		for op == opText {
			var err error
			if op, _, payload, err = readPlainFrame(peer.r); err != nil {
				t.Fatalf("read: %v", err)
			}
		}
		if op != opClose || StatusCode(binary.BigEndian.Uint16(payload)) != StatusMessageTooBig {
			t.Fatalf("peer got op %d %q", op, payload)
		}
		receive(t, cleanedUp, "the end of the handler")
		// The first write to a closed socket succeeds and has it reset.
		for i := range 10 {
			if _, err := peer.nc.Write(make([]byte, 100)); err != nil {
				t.Fatalf("write %d after the Close frame: %v", i, err)
			}
			time.Sleep(time.Millisecond)
		}
		peer.nc.Close()
	}
	for ctxName, connContext := range contexts {
		for readName, read := range reads {
			for learnName, learn := range learns {
				for endName, end := range ends {
					t.Run(ctxName+"/"+readName+"/"+learnName+"/"+endName, func(t *testing.T) {
						run(t, func(c *Conn) {
							ctx, cancel := connContext(c)
							defer cancel()
							read(ctx, c)
							learn(ctx, c)
							end(ctx, cancel, c)
						})
					})
				}
			}
		}
	}
}

// A peer that never stops sending is cut off five seconds after the violation,
// the time the Close frame took to go out included.
func TestViolationWaitEndsForSendingPeer(t *testing.T) {
	for _, delay := range []time.Duration{0, 3 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, peer := net.Pipe()
				var wg sync.WaitGroup
				defer wg.Wait()
				defer peer.Close()
				c := newConn(halfPipe{srv}, srv, false, "", connConfig{maxMessageSize: 100})
				wg.Go(func() {
					_, _ = peer.Write(frame(opBinary, false, make([]byte, 200)))
					time.Sleep(delay) // The server cannot send its Close frame before this.
					_, _, _, _ = readPlainFrame(peer)
					for {
						if _, err := peer.Write([]byte{0}); err != nil {
							return
						}
						time.Sleep(lingerTimeout / 2)
					}
				})
				start := time.Now()
				if _, _, err := c.Read(t.Context()); CloseStatus(err) != StatusMessageTooBig {
					t.Fatalf("read: %v", err)
				}
				if d := time.Since(start); d != closeTimeout {
					t.Fatalf("read returned after %v, want %v", d, closeTimeout)
				}
			})
		})
	}
}

// Ending a TLS connection's direction writes an alert, which stalls on a peer
// that no longer reads: the read's own bounds hold for that too.
func TestViolationWaitIsBoundedWithTLSPeerNotReading(t *testing.T) {
	const bound = 100 * time.Millisecond
	tlsConfig := serverTLSConfig(t)
	for _, tt := range []struct {
		name string
		cfg  connConfig
		ctx  func() (context.Context, context.CancelFunc)
		want time.Duration
	}{
		{"context deadline", connConfig{}, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), bound)
		}, bound},
		{"context cancelled", connConfig{}, func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(bound, cancel)
			return ctx, cancel
		}, lingerTimeout},
		{"ReadTimeout", connConfig{readTimeout: bound}, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, bound},
		{"silent peer", connConfig{}, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, lingerTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe() // Unbuffered: a write lasts until the peer reads it.
				defer b.Close()
				srv, peer := tls.Server(a, tlsConfig), tls.Client(b, &tls.Config{InsecureSkipVerify: true})
				status := make(chan StatusCode, 1)
				go func() {
					_, _ = peer.Write(frame(opBinary, false, make([]byte, 200)))
					_, _, payload, err := readPlainFrame(peer)
					if err != nil {
						status <- -1
						return
					}
					status <- StatusCode(binary.BigEndian.Uint16(payload))
				}()
				if err := srv.Handshake(); err != nil {
					t.Fatal(err)
				}
				tt.cfg.maxMessageSize = 100
				c := newConn(srv, srv, false, "", tt.cfg)
				ctx, cancel := tt.ctx()
				defer cancel()
				start := time.Now()
				if _, _, err := c.Read(ctx); CloseStatus(err) != StatusMessageTooBig {
					t.Fatalf("read: %v", err)
				}
				if d := time.Since(start); d != tt.want {
					t.Fatalf("read returned after %v, want %v", d, tt.want)
				}
				if code := <-status; code != StatusMessageTooBig {
					t.Fatalf("peer got status %d", code)
				}
			})
		})
	}
}
