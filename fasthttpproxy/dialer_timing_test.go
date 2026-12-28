package fasthttpproxy

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// connectConn answers a CONNECT request with a fixed response.
type connectConn struct {
	net.Conn

	response strings.Reader
}

func (c *connectConn) Read(p []byte) (int, error)  { return c.response.Read(p) }
func (c *connectConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *connectConn) Close() error                { return nil }
func (c *connectConn) SetDeadline(time.Time) error { return nil }

func BenchmarkHTTPProxyDial(b *testing.B) {
	const response = "HTTP/1.1 200 Connection Established\r\n\r\n"

	for _, bb := range []struct {
		name   string
		tunnel string
	}{
		{"ShortResponse", ""},
		{"ShortResponseWithTunnelBytes", "SSH-2.0-OpenSSH_9.0\r\n"},
	} {
		b.Run(bb.name, func(b *testing.B) {
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				conn := &connectConn{}
				dialer := DialerFunc(func(_, _ string) (net.Conn, error) {
					conn.response.Reset(response + bb.tunnel)
					return conn, nil
				})
				tunnel := make([]byte, len(bb.tunnel))
				for pb.Next() {
					c, err := httpProxyDial(dialer, "tcp4", "target.example:443", "127.0.0.1:8080", "")
					if err != nil {
						b.Error(err)
						return
					}
					if _, err := io.ReadFull(c, tunnel); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}
