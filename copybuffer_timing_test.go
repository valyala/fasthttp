package fasthttp

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"testing"
)

// BenchmarkServerBodyStream serves a response with a body stream over TCP.
func BenchmarkServerBodyStream(b *testing.B) {
	for _, sized := range []bool{true, false} {
		for _, size := range []int{1 << 10, 16 << 10, 64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("sized=%v/%dKiB", sized, size>>10), func(b *testing.B) {
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					b.Fatal(err)
				}
				defer ln.Close()
				data := make([]byte, size)
				s := &Server{Handler: func(ctx *RequestCtx) {
					bodySize := -1
					if sized {
						bodySize = size
					}
					// Hide the WriteTo of bytes.Reader.
					ctx.SetBodyStream(struct{ io.Reader }{bytes.NewReader(data)}, bodySize)
				}}
				go s.Serve(ln) //nolint:errcheck
				c, err := net.Dial("tcp4", ln.Addr().String())
				if err != nil {
					b.Fatal(err)
				}
				defer c.Close()

				req := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
				br := bufio.NewReaderSize(c, 64<<10)
				var resp Response
				resp.KeepBodyBuffer = true
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := c.Write(req); err != nil {
						b.Fatal(err)
					}
					if err := resp.Read(br); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
