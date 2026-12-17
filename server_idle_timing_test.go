package fasthttp

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"sync"
	"testing"
)

// benchmarkServerTCPKeepAlive measures request/response round trips on
// keep-alive connections over loopback TCP. A client sends its next request
// only after it has the response, so the server waits for every request.
func benchmarkServerTCPKeepAlive(b *testing.B, conns int) {
	const request = "GET /api/v1/items?page=2&limit=50 HTTP/1.1\r\n" +
		"Host: api.example.com\r\n" +
		"User-Agent: Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36\r\n" +
		"Accept: application/json, text/plain, */*\r\n" +
		"Accept-Language: en-US,en;q=0.9\r\n" +
		"Accept-Encoding: identity\r\n" +
		"Referer: https://app.example.com/dashboard\r\n" +
		"Cookie: session=abc123def456; theme=dark\r\n" +
		"Connection: keep-alive\r\n\r\n"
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

	// Learn the size of a response, which is the same for every request.
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	if _, err = c.Write([]byte(request)); err != nil {
		b.Fatal(err)
	}
	var resp Response
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		b.Fatal(err)
	}
	respLen := n
	if err = resp.Read(bufio.NewReader(bytes.NewReader(buf[:n]))); err != nil {
		b.Fatalf("unexpected response %q: %v", buf[:n], err)
	}
	c.Close()

	cs := make([]net.Conn, conns)
	for i := range cs {
		if cs[i], err = net.Dial("tcp4", ln.Addr().String()); err != nil {
			b.Fatal(err)
		}
	}

	b.SetBytes(int64(len(request)))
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
			req := []byte(request)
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
	ln.Close()
	<-serveDone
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
