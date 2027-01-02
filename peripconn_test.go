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

func TestPerIPConnNoPeerIP(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		remoteAddr net.Addr
	}{
		{name: "typed-nil TCPAddr", remoteAddr: (*net.TCPAddr)(nil)},
		{name: "nil addr"},
		{name: "non-TCP addr", remoteAddr: &net.UnixAddr{Name: "sock"}},
	} {
		conn := &perIPTestConn{remoteAddr: tt.remoteAddr}
		if ip := getConnIP(conn); ip != nil {
			t.Fatalf("%s: expected nil IP, got %v", tt.name, ip)
		}
		if _, ok := getPerIPKey(conn, 0); ok {
			t.Fatalf("%s: expected ok=false for connection with no IP", tt.name)
		}

		// The connection is served without being counted against MaxConnsPerIP.
		s := &Server{MaxConnsPerIP: 1, Logger: &testLogger{}}
		if wrapPerIPConn(s, conn) != conn {
			t.Fatalf("%s: connection with no IP must be left uncounted", tt.name)
		}
		if n := len(s.perIPConnCounter.m); n != 0 {
			t.Fatalf("%s: %d addresses counted for connection with no IP", tt.name, n)
		}
	}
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

func TestPerIPConnCounterIPv6Prefix(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		prefixLen     int
		first, second string
		sameClient    bool
	}{
		{0, "2001:db8::1", "2001:db8::2", false},
		{-1, "2001:db8::1", "2001:db8::2", false},
		{128, "2001:db8::1", "2001:db8::2", false},
		{1000, "2001:db8::1", "2001:db8::2", false},
		{127, "2001:db8::2", "2001:db8::3", true},
		{127, "2001:db8::1", "2001:db8::2", false},
		{64, "2001:db8::1", "2001:db8::ffff:ffff:ffff:ffff", true},
		{64, "2001:db8:0:1::1", "2001:db8:0:2::1", false},
		{60, "2001:db8:0:1f::1", "2001:db8:0:10::1", true},
		{60, "2001:db8:0:1f::1", "2001:db8:0:20::1", false},
		{56, "2001:db8:0:1ff::1", "2001:db8:0:100::1", true},
		{56, "2001:db8:0:1ff::1", "2001:db8:0:200::1", false},
		{1, "2001:db8::1", "4001:db8::1", true},
		{1, "2001:db8::1", "fe80::1", false},
		// The length is for IPv6 only.
		{64, "1.2.3.4", "1.2.3.5", false},
		{64, "::ffff:1.2.3.4", "::ffff:1.2.3.5", false},
		{64, "::ffff:1.2.3.4", "1.2.3.4", true},
		{64, "::1", "0.0.0.1", false},
	} {
		s := &Server{MaxConnsPerIP: 1, PerIPv6PrefixLen: tt.prefixLen, Logger: &testLogger{}}
		first := wrapPerIPConn(s, perIPTestDial(t, net.JoinHostPort(tt.first, "1111")))
		if first == nil {
			t.Fatalf("/%d: first connection from %s refused", tt.prefixLen, tt.first)
		}
		second := wrapPerIPConn(s, perIPTestDial(t, net.JoinHostPort(tt.second, "2222")))
		if sameClient := second == nil; sameClient != tt.sameClient {
			t.Fatalf("/%d: %s and %s are one client: %v, want %v",
				tt.prefixLen, tt.first, tt.second, sameClient, tt.sameClient)
		}

		// The place is given back under the same key.
		first.Close()
		if second != nil {
			second.Close()
		}
		if n := len(s.perIPConnCounter.m); n != 0 {
			t.Fatalf("/%d: %d clients counted after all connections were closed", tt.prefixLen, n)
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
