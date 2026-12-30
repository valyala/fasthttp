package websocket

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// tlsPipe connects a TLS client and server over a synchronous pipe. TLS 1.3
// would hide the type of a record.
func tlsPipe(t *testing.T, cfg *tls.Config) (srv, cli *tls.Conn) {
	t.Helper()
	sc, cc, _ := pipePair(t)
	cfg.MaxVersion = tls.VersionTLS12
	srv, cli = tls.Server(sc, cfg), tls.Client(cc, &tls.Config{InsecureSkipVerify: true})
	done := make(chan error, 1)
	go func() { done <- cli.Handshake() }()
	if err := cmp.Or(srv.Handshake(), <-done); err != nil {
		t.Fatal(err)
	}
	return srv, cli
}

// Closing sends close_notify before it closes the socket. tls.Conn would give
// a peer that does not read five seconds.
func TestCloseNowSendsCloseNotify(t *testing.T) {
	const alert = 21
	cfg := serverTLSConfig(t)
	for _, reads := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			tc, peer := tlsPipe(t, cfg)
			sent, took := make(chan []byte, 1), closeNotifyTimeout
			if reads {
				took = 0
				go func() { b, _ := io.ReadAll(peer.NetConn()); sent <- b }()
			}
			start := time.Now()
			_ = newConn(hijackLike{Conn: tc}, tc, false, "", connConfig{}).CloseNow()
			if elapsed := time.Since(start); elapsed != took {
				t.Fatalf("reads=%v: CloseNow took %v, want %v", reads, elapsed, took)
			}
			if reads {
				if b := <-sent; len(b) == 0 || b[0] != alert {
					t.Fatalf("sent %x, want an alert", b)
				}
			}
		})
	}
}

// A read does not wait for a peer that does not read close_notify, except after a
// Close frame, while it has time. Close, while it has time, and CloseNow do, also
// when a read has begun to close the connection: an application may exit after them.
func TestCallsDoNotWaitForCloseNotify(t *testing.T) {
	const (
		alert = 21
		bound = closeNotifyTimeout / 2
		reads = bound + closeNotifyTimeout/4 // When the peer reads on.
	)
	cfg := serverTLSConfig(t)
	nothing := func(*tls.Conn) {}
	closeWrite := func(p *tls.Conn) { _ = p.CloseWrite() }
	readFrame := func(p *tls.Conn) { _, _, _, _ = readPlainFrame(p) }
	closeFrame := func(p *tls.Conn) {
		_, _ = p.Write(frame(opClose, true, nil))
		readFrame(p)
	}
	answer := func(p *tls.Conn) {
		readFrame(p)
		_, _ = p.Write(frame(opClose, true, nil))
	}
	read := func(ctx context.Context, c *Conn) { _, _, _ = c.Read(ctx) }
	closeConn := func(ctx context.Context, c *Conn) { _ = c.Close(ctx, StatusNormalClosure, "") }
	for _, tt := range []struct {
		name                string
		peer                func(*tls.Conn)
		call                func(context.Context, *Conn)
		readTimeout, cancel time.Duration
		want                time.Duration
	}{
		{"Read, ReadTimeout", nothing, read, bound, time.Hour, bound},
		{"Read, peer ends its side", closeWrite, read, time.Hour, time.Hour, 0},
		{"Read, Close frame and ReadTimeout", closeFrame, read, bound, time.Hour, bound},
		{"Read, Close frame and cancelled context", closeFrame, read, time.Hour, bound, bound},
		{"Read, Close frame and time left", closeFrame, read, time.Hour, time.Hour, reads},
		{"Close, no answer and ReadTimeout", readFrame, closeConn, bound, time.Hour, bound},
		{"Close, answer and ReadTimeout", answer, closeConn, bound, time.Hour, bound},
		{"Close, answer and time left", answer, closeConn, time.Hour, time.Hour, reads},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tc, peer := tlsPipe(t, cfg)
				start, sent := time.Now(), make(chan []byte, 1)
				go func() {
					tt.peer(peer)
					time.Sleep(reads)
					b, _ := io.ReadAll(peer.NetConn())
					sent <- b
				}()
				ctx, cancel := context.WithCancel(t.Context())
				defer time.AfterFunc(tt.cancel, cancel).Stop()
				c := newConn(hijackLike{Conn: tc}, tc, false, "", connConfig{readTimeout: tt.readTimeout})
				tt.call(ctx, c)
				if elapsed := time.Since(start); elapsed != tt.want {
					t.Errorf("returned after %v, want %v", elapsed, tt.want)
				}
				closed := make(chan time.Duration, 2)
				go func() { _ = c.CloseNow(); closed <- time.Since(start) }()
				go func() { closeConn(t.Context(), c); closed <- time.Since(start) }()
				if first, second := <-closed, <-closed; first != reads || second != reads {
					t.Errorf("CloseNow and Close returned after %v and %v, want %v", first, second, reads)
				}
				if b := <-sent; len(b) == 0 || b[0] != alert {
					t.Errorf("sent %x, want an alert", b)
				}
			})
		})
	}
}

// A server that does not read holds up close_notify, but Dial no longer than its
// context allows, and what ended the handshake stays the error.
func TestDialClosesWithinContext(t *testing.T) {
	const timeout = closeNotifyTimeout / 2
	cfg := serverTLSConfig(t)
	for _, tt := range []struct{ answer, want string }{
		{"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n", "status 403"},
		{"", context.DeadlineExceeded.Error()},
	} {
		synctest.Test(t, func(t *testing.T) {
			srv, cli, _ := pipePair(t)
			go func() {
				tc := tls.Server(srv, cfg)
				_, _ = readHead(bufio.NewReader(tc))
				_, _ = io.WriteString(tc, tt.answer)
			}()
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			start := time.Now()
			_, err := Dial(ctx, "wss://example.com/", &DialOptions{
				Dial:      func(string) (net.Conn, error) { return cli, nil },
				TLSConfig: &tls.Config{InsecureSkipVerify: true},
			})
			if elapsed := time.Since(start); err == nil || !strings.Contains(err.Error(), tt.want) || elapsed != timeout {
				t.Errorf("answer %q: got %v after %v, want %q after %v", tt.answer, err, elapsed, tt.want, timeout)
			}
		})
	}
}

// Closing cuts off a write in progress, after which an alert would have the
// wrong sequence number: the peer would take it for a forged one.
func TestCloseNowDuringTLSWrite(t *testing.T) {
	cfg := serverTLSConfig(t)
	synctest.Test(t, func(t *testing.T) {
		tc, peer := tlsPipe(t, cfg)
		c := newConn(hijackLike{Conn: tc}, tc, false, "", connConfig{})
		go func() { _ = c.Write(t.Context(), MessageBinary, make([]byte, 64<<10)) }()
		if _, err := peer.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // The rest of the message waits to be read.
		go func() { _ = c.CloseNow() }()
		synctest.Wait()
		if _, err := io.Copy(io.Discard, peer); err != nil {
			t.Fatalf("the peer got %v", err)
		}
	})
}

// lateWriteConn writes once more right before close_notify, as a Conn.Write
// that passed its checks before the connection was closed can.
type lateWriteConn struct{ *tls.Conn }

func (c lateWriteConn) CloseWrite() error {
	_, _ = c.Write([]byte("late"))
	return c.Conn.CloseWrite()
}

// A write that starts while the connection is being closed must not use up a
// sequence number without sending its record, or the alert looks forged.
func TestCloseNowBeforeLateTLSWrite(t *testing.T) {
	cfg := serverTLSConfig(t)
	synctest.Test(t, func(t *testing.T) {
		tc, peer := tlsPipe(t, cfg)
		c := newConn(hijackLike{Conn: lateWriteConn{tc}}, tc, false, "", connConfig{})
		go func() { _ = c.CloseNow() }()
		if _, err := io.Copy(io.Discard, peer); err != nil {
			t.Fatalf("the peer got %v", err)
		}
	})
}
