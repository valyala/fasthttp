package fasthttp

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"sync"
	"testing"
)

const benchmarkServerTCPRequest = "GET /api/v1/items?page=2&limit=50 HTTP/1.1\r\n" +
	"Host: api.example.com\r\n" +
	"User-Agent: Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36\r\n" +
	"Accept: application/json, text/plain, */*\r\n" +
	"Accept-Language: en-US,en;q=0.9\r\n" +
	"Accept-Encoding: identity\r\n" +
	"Referer: https://app.example.com/dashboard\r\n" +
	"Cookie: session=abc123def456; theme=dark\r\n" +
	"Connection: keep-alive\r\n\r\n"

// startBenchmarkServerTCP serves benchmarkServerTCPRequest over loopback
// TCP. It returns the server's address, the size of a response, which is the
// same for every request, and a function that stops the server.
func startBenchmarkServerTCP(b *testing.B) (addr string, respLen int, stop func()) {
	body := []byte(`{"items":[],"page":2,"total":0}`)
	s := &Server{
		NoDefaultDate: true,
		Handler: func(ctx *RequestCtx) {
			ctx.SetContentType("application/json")
			ctx.SetBody(body)
		},
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve(ln) }()
	addr = ln.Addr().String()

	c, err := net.Dial("tcp4", addr)
	if err != nil {
		b.Fatal(err)
	}
	if _, err = c.Write([]byte(benchmarkServerTCPRequest)); err != nil {
		b.Fatal(err)
	}
	var resp Response
	buf := make([]byte, 4096)
	respLen, err = c.Read(buf)
	if err != nil {
		b.Fatal(err)
	}
	if err = resp.Read(bufio.NewReader(bytes.NewReader(buf[:respLen]))); err != nil {
		b.Fatalf("unexpected response %q: %v", buf[:respLen], err)
	}
	c.Close()

	return addr, respLen, func() {
		ln.Close()
		<-serveDone
	}
}

// benchmarkServerTCPKeepAlive measures request/response round trips on
// keep-alive connections over loopback TCP. A client sends its next request
// only after it has the response, so the server waits for every request.
func benchmarkServerTCPKeepAlive(b *testing.B, conns int) {
	addr, respLen, stop := startBenchmarkServerTCP(b)

	var err error
	cs := make([]net.Conn, conns)
	for i := range cs {
		if cs[i], err = net.Dial("tcp4", addr); err != nil {
			b.Fatal(err)
		}
	}

	b.SetBytes(int64(len(benchmarkServerTCPRequest)))
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for i, c := range cs {
		n := b.N / conns
		if i < b.N%conns {
			n++
		}
		wg.Add(1)
		go func(c net.Conn, n int) {
			defer wg.Done()
			req := []byte(benchmarkServerTCPRequest)
			buf := make([]byte, respLen)
			for ; n > 0; n-- {
				if _, err := c.Write(req); err != nil {
					b.Error(err)
					return
				}
				if _, err := io.ReadFull(c, buf); err != nil {
					b.Error(err)
					return
				}
			}
		}(c, n)
	}
	wg.Wait()
	b.StopTimer()

	for _, c := range cs {
		c.Close()
	}
	stop()
}

func BenchmarkServerTCPKeepAlive1Conn(b *testing.B) {
	benchmarkServerTCPKeepAlive(b, 1)
}

func BenchmarkServerTCPKeepAlive64Conns(b *testing.B) {
	benchmarkServerTCPKeepAlive(b, 64)
}

func BenchmarkServerTCPKeepAlive4kConns(b *testing.B) {
	benchmarkServerTCPKeepAlive(b, 4096)
}

// benchmarkServerTCPConnPerRequest measures a connection that carries a
// single request: dial, one round trip, close. idle is how many other
// connections stay open without sending anything. At idleReleaseMinConns of
// them and more, the server waits for the request with an idleWaiter where
// the platform has one, so the difference between the two benchmarks below
// is what setting that wait up costs a connection. The client's side of the
// connection is measured too, the same in both.
func benchmarkServerTCPConnPerRequest(b *testing.B, idle int) {
	addr, respLen, stop := startBenchmarkServerTCP(b)

	var err error
	cs := make([]net.Conn, idle)
	for i := range cs {
		if cs[i], err = net.Dial("tcp4", addr); err != nil {
			b.Fatal(err)
		}
	}

	req := []byte(benchmarkServerTCPRequest)
	buf := make([]byte, respLen)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c, err := net.Dial("tcp4", addr)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := c.Write(req); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(c, buf); err != nil {
			b.Fatal(err)
		}
		c.Close()
	}
	b.StopTimer()

	for _, c := range cs {
		c.Close()
	}
	stop()
}

func BenchmarkServerTCPConnPerRequest(b *testing.B) {
	benchmarkServerTCPConnPerRequest(b, 0)
}

func BenchmarkServerTCPConnPerRequestManyConns(b *testing.B) {
	benchmarkServerTCPConnPerRequest(b, idleReleaseMinConns)
}
