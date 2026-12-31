package fasthttp

import (
	"bufio"
	"fmt"
	"net"
	"testing"
)

// BenchmarkServerLargeBodies sends a large body on each of many keep-alive
// connections in turn, and gets it back. held-B/conn is the heap that is still
// in use once all of them are idle.
func BenchmarkServerLargeBodies(b *testing.B) {
	const conns = 64

	for _, size := range []int{128 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			defer ln.Close()
			s := &Server{Handler: func(ctx *RequestCtx) { ctx.SetBody(ctx.PostBody()) }}
			go s.Serve(ln) //nolint:errcheck

			req := idleTestRequest("/", make([]byte, size))
			cs := make([]net.Conn, conns)
			brs := make([]*bufio.Reader, conns)
			var resp Response
			resp.KeepBodyBuffer = true
			roundTrip := func(i int) {
				// The request and the response don't fit in the socket buffers.
				go cs[i].Write(req) //nolint:errcheck
				if err := resp.Read(brs[i]); err != nil {
					b.Fatal(err)
				}
			}
			before := idleTestHeapInUse()
			for i := range cs {
				if cs[i], err = net.Dial("tcp4", ln.Addr().String()); err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { cs[i].Close() })
				brs[i] = bufio.NewReader(cs[i])
				roundTrip(i)
			}

			b.SetBytes(int64(2 * size))
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				roundTrip(i % conns)
			}
			for i := range cs {
				roundTrip(i)
			}
			held := float64(idleTestHeapInUse()) - float64(before)
			b.ReportMetric(max(held, 0)/conns, "held-B/conn")
		})
	}
}
