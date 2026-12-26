package fasthttpadaptor

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// benchmarkHeaders are the headers of a request as a browser sends it.
var benchmarkHeaders = [][2]string{
	{"User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"},
	{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
	{"Accept-Encoding", "gzip, deflate, br"},
	{"Accept-Language", "en-US,en;q=0.9"},
	{"Cache-Control", "no-cache"},
	{"Cookie", "session=0123456789abcdef; theme=dark"},
	{"X-Request-ID", "5f1c7a52-6c1e-4a0f-9d3b-0a4f7a9a8f11"},
	{"X-Forwarded-For", "203.0.113.7"},
}

func benchmarkRequestCtx() *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.SetRequestURI("/api/v1/users/42?fields=name,email&expand=groups")
	req.Header.SetHost("example.com")
	for _, h := range benchmarkHeaders {
		req.Header.Set(h[0], h[1])
	}
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	ctx.Response.KeepBodyBuffer = true // as the server does
	return &ctx
}

// ConvertRequest into a new request, as NewFastHTTPHandler and Fiber call it.
func benchmarkConvertRequest(b *testing.B, ctx *fasthttp.RequestCtx) {
	b.Helper()
	b.ReportAllocs()
	for b.Loop() {
		var r http.Request
		if err := ConvertRequest(ctx, &r, true); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkConvertRequestBrowserFresh(b *testing.B) {
	benchmarkConvertRequest(b, benchmarkRequestCtx())
}

// A request with 40 header lines.
func BenchmarkConvertRequestManyHeaders(b *testing.B) {
	ctx := benchmarkRequestCtx()
	for i := ctx.Request.Header.Len(); i < 40; i++ {
		ctx.Request.Header.Set("X-Header-"+strconv.Itoa(i), "the value of a header")
	}
	benchmarkConvertRequest(b, ctx)
}

func benchmarkConvertNetHTTPRequest(b *testing.B, target string) {
	b.Helper()
	r, err := http.NewRequest(http.MethodPost, "http://example.com"+target, strings.NewReader("{}"))
	if err != nil {
		b.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	for _, h := range benchmarkHeaders {
		r.Header.Set(h[0], h[1])
	}
	var req fasthttp.Request
	b.ReportAllocs()
	for b.Loop() {
		req.Reset()
		ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
	}
}

func BenchmarkConvertNetHTTPRequestToFastHTTPRequestBrowser(b *testing.B) {
	benchmarkConvertNetHTTPRequest(b, "/api/v1/users/42?fields=name")
}

// A target that does not fit the stack: a path of 257 bytes and a query of
// 1 KiB.
func BenchmarkConvertNetHTTPRequestToFastHTTPRequestLongTarget(b *testing.B) {
	benchmarkConvertNetHTTPRequest(b, "/"+strings.Repeat("p", 256)+"?"+strings.Repeat("q", 1024))
}

func benchmarkHandler(b *testing.B, h http.HandlerFunc) {
	b.Helper()
	handler := NewFastHTTPHandler(h)
	ctx := benchmarkRequestCtx()
	b.ReportAllocs()
	for b.Loop() {
		ctx.Response.Reset()
		handler(ctx)
	}
}

// serveJSON is the common API handler: a header and a small body.
func serveJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":42,"name":"Ada","email":"ada@example.com"}`)
}

func BenchmarkNewFastHTTPHandler(b *testing.B) {
	benchmarkHandler(b, serveJSON)
}

func BenchmarkNewFastHTTPHandlerParallel(b *testing.B) {
	handler := NewFastHTTPHandlerFunc(serveJSON)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		ctx := benchmarkRequestCtx()
		for pb.Next() {
			ctx.Response.Reset()
			handler(ctx)
		}
	})
}

// A response with the headers that middlewares add.
func BenchmarkNewFastHTTPHandlerHeaders(b *testing.B) {
	benchmarkHandler(b, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Strict-Transport-Security", "max-age=63072000")
		h.Add("Set-Cookie", "a=1; Path=/; HttpOnly")
		h.Add("Set-Cookie", "b=2; Path=/; HttpOnly")
		h.Set("Vary", "Accept-Encoding")
		serveJSON(w, r)
	})
}

// A body written in many small pieces, as a template does.
func BenchmarkNewFastHTTPHandlerManyWrites(b *testing.B) {
	piece := []byte("<li class=\"item\">an item of the list</li>\n")
	benchmarkHandler(b, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		for range 256 {
			_, _ = w.Write(piece)
		}
	})
}

// A body of 128 KiB that is written at once.
func BenchmarkNewFastHTTPHandlerLargeBody(b *testing.B) {
	payload := make([]byte, 128<<10)
	benchmarkHandler(b, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
}

// A buffered response of 32 KiB and a flushed one of a byte, in turn on one
// RequestCtx: the second must not cost the first its buffer.
func BenchmarkNewFastHTTPHandlerBufferedAndFlushed(b *testing.B) {
	page := make([]byte, 32<<10)
	buffered := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(page) })
	flushed := NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(page[:1])
		_ = http.NewResponseController(w).Flush()
	})
	ctx := benchmarkRequestCtx()
	b.ReportAllocs()
	for b.Loop() {
		for _, handler := range []fasthttp.RequestHandler{buffered, flushed} {
			ctx.Response.Reset()
			handler(ctx)
			if err := ctx.Response.BodyWriteTo(io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// Requests over keep-alive connections to a server.
func BenchmarkNewFastHTTPHandlerServer(b *testing.B) {
	s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(serveJSON)}
	ln := fasthttputil.NewInmemoryListener()
	go s.Serve(ln) //nolint:errcheck
	defer ln.Close()
	b.ReportAllocs()
	b.SetParallelism(8)
	b.RunParallel(func(pb *testing.PB) {
		c, err := ln.Dial()
		if err != nil {
			b.Error(err)
			return
		}
		defer c.Close()
		req := []byte("GET /api/v1/users/42?fields=name HTTP/1.1\r\nHost: example.com\r\nUser-Agent: bench\r\n" +
			"Accept: */*\r\nAccept-Encoding: gzip\r\nCookie: session=0123456789abcdef\r\n\r\n")
		br := bufio.NewReader(c)
		var resp fasthttp.Response
		resp.KeepBodyBuffer = true // as the server does
		for pb.Next() {
			_, err := c.Write(req)
			if err := errors.Join(err, resp.Read(br)); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// A flushed response of two events, one on each side of the flush, and the
// reading of the stream it is.
func BenchmarkNewFastHTTPHandlerFlush(b *testing.B) {
	payload := []byte("data: tick\n\n")
	handler := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(payload)
		_ = http.NewResponseController(w).Flush()
		_, _ = w.Write(payload)
	}))
	ctx := benchmarkRequestCtx()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx.Response.Reset()
		handler(ctx)
		if _, err := io.Copy(io.Discard, ctx.Response.BodyStream()); err != nil {
			b.Fatal(err)
		}
		if err := ctx.Response.CloseBodyStream(); err != nil {
			b.Fatal(err)
		}
	}
}

// Flushed responses over a TCP connection, where every chunk the server sends
// costs system calls.
func BenchmarkNewFastHTTPHandlerServerFlush(b *testing.B) {
	for _, bm := range []struct {
		name   string
		events int // each with a Flush after it
		writes int // of an event
		size   int // of a write
		pause  time.Duration
	}{
		{"SmallWrites", 1, 256, 40, 0},
		{"Blocks4K", 1, 256, 4 * 1024, 0},
		{"Blocks32K", 1, 32, 32 * 1024, 0},
		{"Events", 64, 1, 100, 0},
		{"EventsInPieces", 64, 3, 33, 0},
		{"EventsInPiecesWithPauses", 64, 3, 33, 100 * time.Microsecond},
	} {
		b.Run(bm.name, func(b *testing.B) {
			piece := make([]byte, bm.size)
			s := &fasthttp.Server{Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = http.NewResponseController(w).Flush()
				for range bm.events {
					for range bm.writes {
						_, _ = w.Write(piece)
					}
					_ = http.NewResponseController(w).Flush()
					if bm.pause > 0 {
						time.Sleep(bm.pause)
					}
				}
			})}
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			defer ln.Close()
			go s.Serve(ln) //nolint:errcheck
			c, err := net.Dial("tcp4", ln.Addr().String())
			if err != nil {
				b.Fatal(err)
			}
			defer c.Close()
			br := bufio.NewReaderSize(c, 64*1024)
			var resp fasthttp.Response
			resp.KeepBodyBuffer = true // as the server does
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"); err != nil {
					b.Fatal(err)
				}
				if err := resp.Read(br); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
