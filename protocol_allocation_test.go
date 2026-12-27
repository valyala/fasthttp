//go:build !race

package fasthttp

import (
	"net"
	"testing"
)

// An HTTP/1 connection of a server that has a protocol with a cleartext
// preface allocates nothing, as one of a server without protocols: what
// detection reads of the connection, and replays to the HTTP/1 parser, comes
// from a pool and goes back there.
func TestAllocationServeConnWithCleartextProtocol(t *testing.T) {
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetStatusCode(StatusOK)
			ctx.SetBodyString("Hello, World!")
			ctx.Response.Header.Set("Content-Type", "text/plain; charset=utf-8")
		},
	}
	if err := s.RegisterProtocol(ProtocolRegistration{
		CleartextPreface: []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"),
		Handler:          protocolHandlerFunc(func(*ProtocolServerContext, net.Conn) error { return nil }),
	}); err != nil {
		t.Fatal(err)
	}

	rw := &readWriter{}
	// Make space for the request and response here so it
	// doesn't allocate within the test.
	rw.r.Grow(1024)
	rw.w.Grow(1024)

	// A request that ends within what detection reads, and one that goes on.
	for _, request := range []string{
		"GET / HTTP/1.0\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: google.com\r\nCookie: foo=bar\r\n\r\n",
	} {
		n := testing.AllocsPerRun(100, func() {
			rw.r.WriteString(request)
			if err := s.ServeConn(rw); err != nil {
				t.Fatal(err)
			}

			// Reset the write buffer to make space for the next response.
			rw.w.Reset()
		})
		if n != 0 {
			t.Fatalf("a connection with the request %q: expected 0 allocations, got %f", request, n)
		}
	}
}
