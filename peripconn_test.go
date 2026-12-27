package fasthttp

import (
	"crypto/tls"
	"net"
	"testing"
)

var _ tlsConn = &perIPTLSConn{}

func TestPerIPConnCounter(t *testing.T) {
	t.Parallel()

	var cc perIPConnCounter

	first := perIPKey{1, 2, 3, 4}
	second := perIPKey{5, 6, 7, 8}

	for i := 1; i < 100; i++ {
		if n := cc.Register(first); n != i {
			t.Fatalf("Unexpected counter value=%d. Expected %d", n, i)
		}
	}

	n := cc.Register(second)
	if n != 1 {
		t.Fatalf("Unexpected counter value=%d. Expected 1", n)
	}

	cc.Unregister(first)
	if n := cc.Register(first); n != 99 {
		t.Fatalf("Unexpected counter value=%d. Expected 99", n)
	}

	for i := 1; i < 100; i++ {
		cc.Unregister(first)
	}
	cc.Unregister(second)

	n = cc.Register(first)
	if n != 1 {
		t.Fatalf("Unexpected counter value=%d. Expected 1", n)
	}
	cc.Unregister(first)

	if len(cc.m) != 0 {
		t.Fatalf("Unexpected counter map size=%d. Expected 0", len(cc.m))
	}
}

// perIPTestConn reports a fixed remote address; wrapPerIPConn only reads that,
// writes the refusal and closes.
type perIPTestConn struct {
	net.Conn

	remoteAddr net.Addr
}

func (c *perIPTestConn) RemoteAddr() net.Addr        { return c.remoteAddr }
func (c *perIPTestConn) Write(b []byte) (int, error) { return len(b), nil }
func (c *perIPTestConn) Close() error                { return nil }

func perIPTestDial(t *testing.T, addr string) net.Conn {
	t.Helper()

	remoteAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		t.Fatalf("resolving %q: %v", addr, err)
	}
	return &perIPTestConn{remoteAddr: remoteAddr}
}

func TestPerIPConnCounterIPv6(t *testing.T) {
	t.Parallel()

	s := &Server{MaxConnsPerIP: 2, Logger: &testLogger{}}

	// Two connections from one IPv6 client reach the limit, and the third is
	// refused like an IPv4 one would be.
	for i, addr := range []string{"[2001:db8::1]:1111", "[2001:db8::1]:2222"} {
		if wrapPerIPConn(s, perIPTestDial(t, addr)) == nil {
			t.Fatalf("connection %d from %s refused below MaxConnsPerIP", i, addr)
		}
	}
	if c := wrapPerIPConn(s, perIPTestDial(t, "[2001:db8::1]:3333")); c != nil {
		t.Fatal("third connection from 2001:db8::1 served above MaxConnsPerIP=2")
	}

	// A different IPv6 client keeps its own count.
	if wrapPerIPConn(s, perIPTestDial(t, "[2001:db8::2]:4444")) == nil {
		t.Fatal("connection from 2001:db8::2 refused for 2001:db8::1 connections")
	}

	// An IPv4 peer and its IPv4-mapped form are the same client.
	s = &Server{MaxConnsPerIP: 1, Logger: &testLogger{}}
	if wrapPerIPConn(s, perIPTestDial(t, "1.2.3.4:1111")) == nil {
		t.Fatal("first connection from 1.2.3.4 refused below MaxConnsPerIP")
	}
	if c := wrapPerIPConn(s, perIPTestDial(t, "[::ffff:1.2.3.4]:2222")); c != nil {
		t.Fatal("::ffff:1.2.3.4 counted apart from 1.2.3.4")
	}
}

type perIPPanicCloseConn struct {
	net.Conn

	panics int
}

func (c *perIPPanicCloseConn) Write(b []byte) (int, error) { return len(b), nil }
func (c *perIPPanicCloseConn) Close() error {
	c.panics++
	panic("perIPPanicCloseConn.Close")
}

// A connection whose underlying Close panics still gives its place under
// MaxConnsPerIP back, so a recovered panic cannot leak the per-IP slot.
func TestPerIPConnClosePanicReleasesCounter(t *testing.T) {
	t.Parallel()

	key := perIPKey{10, 0, 0, 1}
	for _, tt := range []struct {
		name string
		tls  bool
	}{
		{name: "plain"},
		{name: "TLS", tls: true},
	} {
		var counter perIPConnCounter
		counter.Register(key)

		inner := &perIPPanicCloseConn{}
		var conn net.Conn = inner
		if tt.tls {
			conn = tls.Server(inner, &tls.Config{})
		}
		wrapped := newPerIPConn(conn, key, &counter)

		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: Close did not panic", tt.name)
				}
			}()
			_ = wrapped.Close()
		}()

		if tt.tls && inner.panics == 0 {
			t.Fatalf("%s: underlying Close was not reached", tt.name)
		}
		counter.lock.Lock()
		leaked := counter.m[key]
		counter.lock.Unlock()
		if leaked != 0 {
			t.Fatalf("%s: per-IP counter leaked: got %d, want 0", tt.name, leaked)
		}
		if len(counter.m) != 0 {
			t.Fatalf("%s: %d addresses are still counted", tt.name, len(counter.m))
		}

		// A second Close is still a no-op and must not unregister twice.
		if err := wrapped.Close(); err != nil {
			t.Fatalf("%s: second Close: %v", tt.name, err)
		}
	}
}

type perIPCloseCountConn struct {
	net.Conn

	closed int
}

func (c *perIPCloseCountConn) Close() error {
	c.closed++
	return nil
}

// The server closes a hijacked connection once its handler has returned. The
// connection's own Close does it before that only for one counted for
// MaxConnsPerIP, whose place under the limit it gives back.
func TestHijackConnClosePerIP(t *testing.T) {
	t.Parallel()

	key := perIPKey{1, 2, 3, 4}
	for _, tt := range []struct {
		name    string
		keep    bool
		counted bool
		tls     bool
		want    int
	}{
		{name: "plain"},
		{name: "TLS", tls: true},
		{name: "counted", counted: true, want: 1},
		{name: "counted TLS", counted: true, tls: true, want: 1},
		{name: "kept", keep: true, want: 1},
		{name: "kept and counted", keep: true, counted: true, want: 1},
	} {
		s := &Server{KeepHijackedConns: tt.keep}
		inner := &perIPCloseCountConn{}
		var c net.Conn = inner
		if tt.tls {
			c = tls.Server(inner, &tls.Config{})
		}
		if tt.counted {
			s.perIPConnCounter.Register(key)
			c = newPerIPConn(c, key, &s.perIPConnCounter)
		}

		hjc := &hijackConn{Conn: c, s: s}
		if err := hjc.Close(); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if inner.closed != tt.want {
			t.Fatalf("%s: Close closed the connection %d times, want %d", tt.name, inner.closed, tt.want)
		}
		if n := len(s.perIPConnCounter.m); n != 0 {
			t.Fatalf("%s: %d addresses are still counted", tt.name, n)
		}
		if tt.keep {
			continue
		}
		// What hijackConnHandler does when the handler has returned.
		_ = c.Close()
		if inner.closed != 1 {
			t.Fatalf("%s: the connection was closed %d times", tt.name, inner.closed)
		}
	}
}
