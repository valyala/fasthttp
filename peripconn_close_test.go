package fasthttp

import (
	"crypto/tls"
	"net"
	"testing"
)

type panickingCloseConn struct {
	net.Conn
}

func (c *panickingCloseConn) Close() error {
	panic("boom in underlying Close")
}

// Regression test for #2783: if the underlying Conn.Close panics, the
// per-IP counter must still be unregistered. Previously Unregister ran
// only after a successful Close, so a panic (recovered by the server's
// connection recovery) leaked the slot permanently: closed was already
// true, so every later Close was a no-op and the IP stayed counted
// forever, eventually exhausting MaxConnsPerIP with 429s.
func TestPerIPConnClosePanicUnregistersCounter(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		isTLS bool
	}{
		{name: "perIPConn", isTLS: false},
		{name: "perIPTLSConn", isTLS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var counter perIPConnCounter
			key := perIPKey{10, 0, 0, 1}

			var inner net.Conn = &panickingCloseConn{}
			if tc.isTLS {
				inner = tls.Server(inner, &tls.Config{})
			}

			counter.Register(key)
			wrapped := newPerIPConn(inner, key, &counter)

			var recovered interface{}
			func() {
				defer func() { recovered = recover() }()
				_ = wrapped.Close()
			}()
			if recovered == nil {
				t.Fatalf("expected panic from underlying Close, got none")
			}

			// Subsequent Close is a no-op because closed is already true;
			// it must not double-unregister (which would panic in Unregister
			// on the now-empty counter).
			if err := wrapped.Close(); err != nil {
				t.Fatalf("second Close() returned unexpected error: %v", err)
			}

			counter.lock.Lock()
			leaked := counter.m[key]
			counter.lock.Unlock()
			if leaked != 0 {
				t.Fatalf("per-IP counter leaked: got %d, want 0 (slot permanently leaked)", leaked)
			}
		})
	}
}
