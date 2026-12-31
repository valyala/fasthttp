package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valyala/bytebufferpool"
)

// largeBodyTestSize is a body size that no connection may keep a buffer for.
const largeBodyTestSize = 1 << 20

// largeBodyTestRoundTrip sends req on c and returns the body of the response.
func largeBodyTestRoundTrip(tb testing.TB, c net.Conn, br *bufio.Reader, req []byte) []byte {
	tb.Helper()

	if _, err := c.Write(req); err != nil {
		tb.Fatalf("unexpected error when writing the request: %v", err)
	}
	var resp Response
	if err := resp.Read(br); err != nil {
		tb.Fatalf("unexpected error when reading the response: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		tb.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
	return resp.Body()
}

// largeBodyTestCases are the ways a connection gets a large body buffer.
func largeBodyTestCases(t *testing.T) []struct {
	name    string
	handler RequestHandler
	request []byte
} {
	t.Helper()

	body := strings.Repeat("x", largeBodyTestSize)
	ok := func(ctx *RequestCtx) { ctx.SetBodyString("ok") }
	get := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: gzip\r\n\r\n")

	// Its own response bodies aren't buffered, so it holds none of them.
	upstream := serveIdleTestListener(t, &Server{
		Handler: func(ctx *RequestCtx) { ctx.Response.SetBodyRaw(s2b(body)) },
	}, listenIdleTest(t, "tcp4"))
	client := &HostClient{Addr: upstream.String()}
	t.Cleanup(client.CloseIdleConnections)

	pipeline := &PipelineClient{Addr: upstream.String()}
	cached := &Response{}
	cached.SetBodyString(body)
	random := make([]byte, largeBodyTestSize)
	rand.New(rand.NewSource(1)).Read(random)
	compressible := strings.Repeat(string(random[:4096])+body[:8192], largeBodyTestSize/(3*4096))
	own := make(chan []byte, 1)
	own <- nil

	return []struct {
		name    string
		handler RequestHandler
		request []byte
	}{
		{"request", ok, idleTestRequest("/", []byte(body))},
		{"chunked request", ok, fmt.Appendf(nil,
			"POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body)},
		{"SetBody", func(ctx *RequestCtx) { ctx.SetBody(s2b(body)) }, get},
		{"SetBodyString", func(ctx *RequestCtx) { ctx.SetBodyString(body) }, get},
		{"Write", func(ctx *RequestCtx) {
			for i := 0; i < len(body); i += 4096 {
				ctx.WriteString(body[i : i+4096]) //nolint:errcheck
			}
		}, get},
		{"compressed", CompressHandler(func(ctx *RequestCtx) { ctx.SetBody(random) }), get},
		{"compressed raw body", CompressHandler(func(ctx *RequestCtx) { ctx.Response.SetBodyRaw(random) }), get},
		{"compressed to a small body", CompressHandler(func(ctx *RequestCtx) { ctx.SetBodyString(compressible) }), get},
		{"proxied", func(ctx *RequestCtx) {
			ctx.Request.SetHost(upstream.String())
			if err := client.Do(&ctx.Request, &ctx.Response); err != nil {
				ctx.Error(err.Error(), StatusBadGateway)
			}
		}, get},
		{"proxied through a response of its own", func(ctx *RequestCtx) {
			ctx.Request.SetHost(upstream.String())
			resp := AcquireResponse()
			defer ReleaseResponse(resp)
			if err := client.Do(&ctx.Request, resp); err != nil {
				ctx.Error(err.Error(), StatusBadGateway)
				return
			}
			// Move the body, not a copy of it.
			resp.SwapBody(ctx.Response.SwapBody(resp.SwapBody(nil)))
		}, get},
		{"PipelineClient", func(ctx *RequestCtx) {
			ctx.Request.SetHost(upstream.String())
			if err := pipeline.DoTimeout(&ctx.Request, &ctx.Response, time.Minute); err != nil {
				ctx.Error(err.Error(), StatusBadGateway)
			}
		}, get},
		{"CopyTo", func(ctx *RequestCtx) { cached.CopyTo(&ctx.Response) }, get},
		{"SwapBody", func(ctx *RequestCtx) {
			b := ctx.Response.SwapBody(nil)
			ctx.Response.SwapBody(append(b[:0], body...))
		}, get},
		{"Request.SwapBody", func(ctx *RequestCtx) {
			b := ctx.Request.SwapBody(nil)
			ctx.Request.SwapBody(append(b[:0], body...))
			ok(ctx)
		}, get},
		{"SwapBody for a buffer of the handler", func(ctx *RequestCtx) {
			b := <-own
			ctx.Response.SetBodyStream(struct{ io.Reader }{strings.NewReader(body)}, len(body))
			ctx.Response.CloseBodyStream() //nolint:errcheck
			own <- ctx.Response.SwapBody(append(b[:0], body...))
		}, get},
		{"Request.SwapBody for a buffer of the handler", func(ctx *RequestCtx) {
			b := <-own
			own <- ctx.Request.SwapBody(append(b[:0], body...))
			ok(ctx)
		}, get},
		{"SwapBody of a stream", func(ctx *RequestCtx) {
			ctx.Response.SetBodyStream(struct{ io.Reader }{strings.NewReader(body)}, -1)
			ctx.Response.SwapBody(ctx.Response.SwapBody(nil))
		}, get},
		{"Body of a stream", func(ctx *RequestCtx) {
			ctx.Response.SetBodyStream(struct{ io.Reader }{strings.NewReader(body)}, -1)
			ctx.Response.Body()
		}, get},
		{"Request.SetBody", func(ctx *RequestCtx) {
			ctx.Request.SetBody(s2b(body))
			ctx.Request.SetBodyString(body)
			ok(ctx)
		}, get},
		{"Request.AppendBody", func(ctx *RequestCtx) {
			for i := 0; i < len(body); i += 8192 {
				ctx.Request.AppendBody(s2b(body[i : i+4096]))
				ctx.Request.AppendBodyString(body[i+4096 : i+8192])
			}
			ok(ctx)
		}, get},
		{"SwapBody of a request of its own", func(ctx *RequestCtx) {
			req := AcquireRequest()
			defer ReleaseRequest(req)
			req.SwapBody(append(req.SwapBody(nil)[:0], body...))
			ok(ctx)
		}, get},
		{"Request.CopyTo", func(ctx *RequestCtx) {
			req := AcquireRequest()
			defer ReleaseRequest(req)
			req.SetBodyString(body)
			req.CopyTo(&ctx.Request)
			ok(ctx)
		}, get},
		{"Client request and response", func(ctx *RequestCtx) {
			req, resp := AcquireRequest(), AcquireResponse()
			defer ReleaseRequest(req)
			defer ReleaseResponse(resp)
			req.SetRequestURI("http://" + upstream.String())
			req.Header.SetMethod(MethodPost)
			req.SetBodyString(body)
			if err := client.Do(req, resp); err != nil || len(resp.Body()) != len(body) {
				ctx.Error("unexpected response", StatusBadGateway)
				return
			}
			ok(ctx)
		}, get},
	}
}

// Not parallel: it measures the heap.
func TestServerConnectionsKeepNoLargeBodies(t *testing.T) {
	// Few enough for the server to leave the context with its connection.
	const conns = 16

	for _, tc := range largeBodyTestCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			addr := serveIdleTestListener(t, &Server{
				Handler: func(ctx *RequestCtx) {
					if string(ctx.Path()) == "/small" {
						ctx.SetBodyString("small")
						return
					}
					tc.handler(ctx)
				},
			}, listenIdleTest(t, "tcp4"))

			before := idleTestHeapInUse()
			cs := make([]net.Conn, conns)
			for i := range cs {
				cs[i] = dialIdleTest(t, addr)
				largeBodyTestRoundTrip(t, cs[i], bufio.NewReader(cs[i]), tc.request)
			}

			// The last connection may not have finished its request yet.
			const limit = conns * largeBodyTestSize / 4
			deadline := time.Now().Add(testTimeout(5 * time.Second))
			var held uint64
			for {
				held = 0
				// Don't wait for the pool to drop what isn't used any more.
				largeBodyTestTrim(&largeBodies)
				largeBodyTestTrim(&largeBodies)
				if after := idleTestHeapInUse(); after > before {
					held = after - before
				}
				if held < limit || time.Now().After(deadline) {
					break
				}
				time.Sleep(idleTestPause)
			}
			if held >= limit {
				t.Errorf("%d idle connections hold %d bytes of heap, %d each, after one body of %d bytes each",
					conns, held, held/conns, largeBodyTestSize)
			}

			// All of them must still be served.
			for _, c := range cs {
				got := largeBodyTestRoundTrip(t, c, bufio.NewReader(c), []byte("GET /small HTTP/1.1\r\nHost: example.com\r\n\r\n"))
				if string(got) != "small" {
					t.Fatalf("unexpected body %.80q", got)
				}
			}
		})
	}
}

// Not parallel: it measures allocations.
func TestServerConnectionsShareLargeBodies(t *testing.T) {
	const (
		conns  = 16
		rounds = 3
	)
	for _, tc := range largeBodyTestCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			if raceEnabled && (strings.HasPrefix(tc.name, "compressed") || tc.name == "SwapBody of a request of its own") {
				t.Skip("the pools of compressors and requests drop items at random under the race detector")
			}
			addr := serveIdleTestListener(t, &Server{
				Handler: func(ctx *RequestCtx) {
					if string(ctx.Path()) != "/empty" {
						tc.handler(ctx)
					}
				},
			}, listenIdleTest(t, "tcp4"))
			cs := make([]net.Conn, conns)
			brs := make([]*bufio.Reader, conns)
			for i := range cs {
				cs[i] = dialIdleTest(t, addr)
				brs[i] = bufio.NewReader(cs[i])
			}
			// Reuse the client's buffer, so that only the server's are counted.
			var resp Response
			resp.KeepBodyBuffer = true
			roundTrip := func(i int) {
				// The server may put the buffers back after it has sent the
				// response, but has done so once it serves the next request.
				for _, req := range [][]byte{tc.request, []byte("GET /empty HTTP/1.1\r\nHost: example.com\r\n\r\n")} {
					if _, err := cs[i].Write(req); err != nil {
						t.Fatal(err)
					}
					if err := resp.Read(brs[i]); err != nil {
						t.Fatal(err)
					}
				}
			}
			roundTrip(0)
			if tc.name == "SwapBody" || tc.name == "Request.SwapBody" {
				// These get a large buffer only if the last body was large.
				for i := range cs {
					roundTrip(i)
				}
			}

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range rounds {
				for i := range cs {
					roundTrip(i)
				}
			}
			runtime.ReadMemStats(&after)

			// One buffer per connection would be 16 MiB.
			limit := uint64(conns * largeBodyTestSize / 2)
			if strings.HasPrefix(tc.name, "compressed") {
				// A new buffer grows step by step here, and the garbage collector
				// may drop compressors. One buffer per connection would take
				// over 90 MiB.
				limit *= 4
			}
			if got := after.TotalAlloc - before.TotalAlloc; got > limit {
				t.Errorf("%d requests on %d connections allocated %d bytes for bodies of %d bytes",
					conns*rounds, conns, got, largeBodyTestSize)
			}
		})
	}
}

// largeBodyTestSizes are around the largest size a connection keeps a buffer
// for, and around powers of two, which buffers are rounded up to.
var largeBodyTestSizes = []int{
	0, 1, 4096, 40 << 10, 64<<10 - 1, 64 << 10, 64<<10 + 1, 100 << 10, 128 << 10, 128<<10 + 1, 300 << 10, 1 << 20,
}

func TestServerLargeBodiesConcurrent(t *testing.T) {
	t.Parallel()

	for _, reduceMemoryUsage := range []bool{false, true} {
		t.Run(fmt.Sprintf("ReduceMemoryUsage=%v", reduceMemoryUsage), func(t *testing.T) {
			t.Parallel()

			// Body stays valid until the handler returns, also after the
			// response was reset or its body has grown.
			handler := func(ctx *RequestCtx) {
				if ctx.Request.bodyExposed || ctx.Response.bodyExposed.Load() {
					ctx.Error("the last request on the connection exposed its bodies", StatusInternalServerError)
					return
				}
				body := ctx.PostBody()
				ctx.Response.SetBody(body)
				if !reduceMemoryUsage {
					kept := ctx.Response.Body()
					ctx.Response.Reset()
					runtime.Gosched()
					if !bytes.Equal(kept, body) {
						ctx.Error("the body changed after Reset", StatusInternalServerError)
						return
					}
					half := len(body) / 2
					ctx.Response.SetBody(body[:half])
					kept = ctx.Response.Body()
					ctx.Response.AppendBody(body[half:])
					runtime.Gosched()
					if !bytes.Equal(kept, body[:half]) {
						ctx.Error("the body changed when it grew", StatusInternalServerError)
						return
					}
				}
			}
			addr := serveIdleTestListener(t, &Server{Handler: handler, ReduceMemoryUsage: reduceMemoryUsage}, listenIdleTest(t, "tcp4"))

			var wg sync.WaitGroup
			for i := range 8 {
				c := dialIdleTest(t, addr)
				wg.Go(func() {
					rnd := rand.New(rand.NewSource(int64(i)))
					br := bufio.NewReader(c)
					var resp Response
					for k := range 40 {
						size := largeBodyTestSizes[rnd.Intn(len(largeBodyTestSizes))]
						body := bytes.Repeat([]byte{byte(i), byte(k), byte(size), byte(size >> 8)}, size/4+1)[:size]
						if _, err := c.Write(idleTestRequest("/", body)); err != nil {
							t.Errorf("unexpected error when writing a request: %v", err)
							return
						}
						if err := resp.Read(br); err != nil {
							t.Errorf("unexpected error when reading a response: %v", err)
							return
						}
						if resp.StatusCode() != StatusOK || !bytes.Equal(resp.Body(), body) {
							t.Errorf("connection %d, request %d: status code %d, unexpected body of %d bytes, %.60q. Expecting %d bytes",
								i, k, resp.StatusCode(), len(resp.Body()), resp.Body(), len(body))
							return
						}
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestServerContextBodyGrows(t *testing.T) {
	t.Parallel()

	pattern := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i % 251)
		}
		return b
	}
	ctx := (&Server{}).acquireCtx(nil)
	for _, from := range largeBodyTestSizes {
		for _, to := range largeBodyTestSizes {
			if to < from {
				continue
			}
			want := pattern(to)

			ctx.Response.SetBody(want[:from])
			ctx.Response.AppendBody(want[from:])
			if !bytes.Equal(ctx.Response.Body(), want) {
				t.Fatalf("AppendBody from %d to %d bytes: unexpected response body", from, to)
			}
			ctx.Response.SetBodyString(string(want[:from]))
			ctx.Response.AppendBodyString(string(want[from:]))
			if !bytes.Equal(ctx.Response.Body(), want) {
				t.Fatalf("AppendBodyString from %d to %d bytes: unexpected response body", from, to)
			}
			ctx.Response.SetBodyRaw(want[:from])
			ctx.Response.AppendBody(want[from:])
			if !bytes.Equal(ctx.Response.Body(), want) {
				t.Fatalf("AppendBody to a raw body from %d to %d bytes: unexpected response body", from, to)
			}

			// The argument may be the body itself.
			ctx.Response.SetBody(want[:from])
			ctx.Response.AppendBody(ctx.Response.Body())
			if got := ctx.Response.Body(); !bytes.Equal(got, append(want[:from:from], want[:from]...)) {
				t.Fatalf("appending a body of %d bytes to itself: unexpected response body", from)
			}
			ctx.Response.SetBody(ctx.Response.Body()[from/2:])
			if got := ctx.Response.Body(); !bytes.Equal(got, append(want[from/2:from:from], want[:from]...)) {
				t.Fatalf("setting the body to a part of itself, %d bytes: unexpected response body", len(got))
			}
			ctx.reset()
		}
	}
}

// largeBodyTestPooled reports whether largeBodies holds the buffer of one of
// bodies. It empties the pool.
func largeBodyTestPooled(bodies ...[]byte) bool {
	found := false
	for {
		b := largeBodies.get(unknownBodySize, math.MaxInt)
		if b == nil {
			return found
		}
		for _, body := range bodies {
			found = found || &b.B[:1][0] == &body[0]
		}
	}
}

// largeBodyTestPoolTakes reports whether pool, one of those for small buffers,
// takes one of size bytes. After 42,000 bodies that were mostly smaller it
// doesn't any more, which happens if the tests run several times.
func largeBodyTestPoolTakes(pool *bytebufferpool.Pool, size int) bool {
	// The race detector makes a pool drop some of the buffers.
	for range 20 {
		b := &bytebufferpool.ByteBuffer{B: make([]byte, 0, size)}
		pool.Put(b)
		if pool.Get() == b {
			return true
		}
	}
	return false
}

// Body stays valid until the handler returns, so a buffer that Body has
// returned must not go to the pool before that, whatever happens to the body.
func TestServerLargeBodiesNotPooledDuringRequest(t *testing.T) {
	large := make([]byte, 100<<10)
	for _, tc := range []struct {
		name   string
		change func(ctx *RequestCtx)
	}{
		{"AppendBody", func(ctx *RequestCtx) { ctx.Response.AppendBody(large) }},
		{"SetBody", func(ctx *RequestCtx) { ctx.Response.SetBody(make([]byte, 4*len(large))) }},
		{"SetBodyRaw", func(ctx *RequestCtx) { ctx.Response.SetBodyRaw(large) }},
		{"ResetBody", func(ctx *RequestCtx) { ctx.Response.ResetBody() }},
		{"Reset", func(ctx *RequestCtx) { ctx.Response.Reset(); ctx.Request.Reset() }},
		{"Error", func(ctx *RequestCtx) { ctx.Error("error", StatusInternalServerError) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := (&Server{}).acquireCtx(nil)
			// Fill the buffer, so that it has to be replaced for more.
			if err := ctx.Request.Read(bufio.NewReader(bytes.NewReader(idleTestRequest("/", large)))); err != nil {
				t.Fatal(err)
			}
			ctx.Response.SetBody(large)
			ctx.Response.AppendBody(make([]byte, cap(ctx.Response.body.B)-len(large)))
			req, resp := ctx.Request.Body(), ctx.Response.Body()
			tc.change(ctx)
			if largeBodyTestPooled(req, resp) {
				t.Error("the pool holds a buffer that the handler may still use")
			}
			ctx.reset()
		})
	}
}

// Not parallel: it changes a global limit.
func TestServerLargeBodiesPoolLimit(t *testing.T) {
	defer SetBodySizePoolLimit(-1, -1)
	SetBodySizePoolLimit(2*largeBodyTestSize, 2*largeBodyTestSize)

	s := &Server{}
	use := func(size int) (req, resp []byte) {
		ctx := s.acquireCtx(nil)
		ctx.Request.keepBodyBuffer, ctx.Response.keepBodyBuffer = true, true
		body := idleTestRequest("/", make([]byte, size))
		if err := ctx.Request.Read(bufio.NewReader(bytes.NewReader(body))); err != nil {
			t.Fatal(err)
		}
		ctx.Response.SetBody(make([]byte, size))
		req, resp = ctx.Request.body.B, ctx.Response.body.B
		ctx.reset()
		if isLargeBody(ctx.Request.body) || isLargeBody(ctx.Response.body) {
			t.Error("the context keeps a large body buffer")
		}
		if ctx.Request.spareBody != nil || ctx.Response.spareBody != nil {
			t.Error("the context keeps a buffer that it doesn't use")
		}
		return req, resp
	}
	if req, resp := use(3 * largeBodyTestSize); largeBodyTestPooled(req, resp) {
		t.Errorf("a body buffer over the limit of SetBodySizePoolLimit went back to the pool")
	}
	if req, resp := use(largeBodyTestSize); !largeBodyTestPooled(req, resp) {
		t.Errorf("a body buffer within the limit of SetBodySizePoolLimit didn't go back to the pool")
	}

	// The limit is for the buffer that a large body has replaced as well. That
	// one can only be over the limit if the application has lowered it since.
	SetBodySizePoolLimit(-1, -1)
	ctx := s.acquireCtx(nil)
	ctx.Request.body, ctx.Response.body = &bytebufferpool.ByteBuffer{}, &bytebufferpool.ByteBuffer{}
	for _, size := range []int{50 << 10, largeBodyTestSize} {
		ctx.Request.SetBody(make([]byte, size))
		ctx.Response.SetBody(make([]byte, size))
	}
	if ctx.Request.spareBody == nil || ctx.Response.spareBody == nil {
		t.Fatal("the large body has replaced no buffer")
	}
	SetBodySizePoolLimit(4096, 4096)
	ctx.reset()
	for _, b := range []*bytebufferpool.ByteBuffer{
		ctx.Request.body, ctx.Response.body, ctx.Request.spareBody, ctx.Response.spareBody,
	} {
		if b != nil && cap(b.B) > 4096 {
			t.Errorf("the context keeps a buffer of %d bytes with a limit of 4096", cap(b.B))
		}
	}
}

// A response gives up its large buffer as soon as its body is reset. The limit
// holds there too, not only at the end of the request.
//
// Not parallel: SetBodySizePoolLimit is global.
func TestResponseResetBodyPoolLimit(t *testing.T) {
	defer SetBodySizePoolLimit(-1, -1)

	for name, reset := range map[string]func(ctx *RequestCtx){
		"ResetBody":     func(ctx *RequestCtx) { ctx.Response.ResetBody() },
		"SetBodyRaw":    func(ctx *RequestCtx) { ctx.Response.SetBodyRaw([]byte("ok")) },
		"SetBodyStream": func(ctx *RequestCtx) { ctx.SetBodyStream(strings.NewReader("ok"), 2) },
		"Read": func(ctx *RequestCtx) {
			r := bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
			if err := ctx.Response.Read(r); err != nil {
				t.Fatal(err)
			}
		},
	} {
		// A server keeps the buffer of a response, unless it reduces its memory
		// usage. Others put it back into the pool.
		for _, keep := range []bool{true, false} {
			for _, limit := range []int{4096, largeBodyTestSize - 1, 2 * largeBodyTestSize, -1} {
				SetBodySizePoolLimit(-1, limit)
				largeBodyTestPooled() // Empty the pool.

				ctx := (&Server{}).acquireCtx(nil)
				ctx.Response.keepBodyBuffer = keep
				ctx.SetBody(make([]byte, largeBodyTestSize))
				body := ctx.Response.body.B
				reset(ctx)
				if isLargeBody(ctx.Response.body) {
					t.Errorf("%s, keep %v, limit %d: the response still has the large buffer", name, keep, limit)
				}
				want := limit < 0 || limit > largeBodyTestSize
				if got := largeBodyTestPooled(body); got != want {
					t.Errorf("%s, keep %v, limit %d: a buffer of %d bytes went to the pool: %v. Expecting %v",
						name, keep, limit, cap(body), got, want)
				}
			}
		}
	}
}

// Only a server keeps the buffer of a request. Others put it back into the pool
// when the body is reset.
//
// Not parallel: SetBodySizePoolLimit is global.
func TestRequestResetBodyPoolLimit(t *testing.T) {
	defer SetBodySizePoolLimit(-1, -1)

	for name, reset := range map[string]func(req *Request){
		"ResetBody":     (*Request).ResetBody,
		"SetBodyRaw":    func(req *Request) { req.SetBodyRaw([]byte("ok")) },
		"SetBodyStream": func(req *Request) { req.SetBodyStream(strings.NewReader("ok"), 2) },
		"Read": func(req *Request) {
			if err := req.Read(bufio.NewReader(bytes.NewReader(idleTestRequest("/", []byte("ok"))))); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, limit := range []int{4096, largeBodyTestSize - 1, 2 * largeBodyTestSize, -1} {
			SetBodySizePoolLimit(limit, -1)
			largeBodyTestPooled() // Empty the pool.

			var req Request
			req.SetBody(make([]byte, largeBodyTestSize))
			body := req.body.B
			reset(&req)
			want := limit < 0 || limit > largeBodyTestSize
			if got := largeBodyTestPooled(body); got != want {
				t.Errorf("%s, limit %d: a buffer of %d bytes went to the pool: %v. Expecting %v", name, limit, cap(body), got, want)
			}
		}
	}
}

// The stream of a request puts back the buffer that the request has left to it.
//
// Not parallel: SetBodySizePoolLimit is global.
func TestRequestStreamPoolLimit(t *testing.T) {
	// A pool keeps a buffer where only the P that has put it back finds it.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	defer SetBodySizePoolLimit(-1, -1)

	const size = 4096
	takes := largeBodyTestPoolTakes(&requestBodyPool, 2*size)
	for _, limit := range []int{size / 4, 1 << 20} {
		SetBodySizePoolLimit(limit, -1)
		pooled := false
		// The race detector makes a pool drop some of the buffers.
		for range 20 {
			var b *bytebufferpool.ByteBuffer
			s := &Server{
				ReduceMemoryUsage: true,
				StreamRequestBody: true,
				Handler: func(ctx *RequestCtx) {
					b = ctx.Request.body
					ctx.Request.ResetBody()
				},
			}
			rw := &readWriter{}
			rw.r.Write(idleTestRequest("/", make([]byte, size)))
			if err := s.ServeConn(rw); err != nil {
				t.Fatal(err)
			}
			for range 10 {
				pooled = pooled || requestBodyPool.Get() == b
			}
		}
		if want := takes && limit > size; pooled != want {
			t.Errorf("limit %d: the buffer of a stream went to the pool: %v. Expecting %v", limit, pooled, want)
		}
	}
}

// The limit holds for the buffer of the uncompressed body, too. The response
// gives it up for the one of the compressed body, even with KeepBodyBuffer.
//
// Not parallel: SetBodySizePoolLimit is global.
func TestCompressedBodyPoolLimit(t *testing.T) {
	defer SetBodySizePoolLimit(-1, -1)

	for _, encoding := range []string{"br", "deflate", "gzip", "zstd"} {
		for _, keep := range []bool{false, true} {
			for _, limit := range []int{4096, largeBodyTestSize - 1, 2 * largeBodyTestSize, -1} {
				SetBodySizePoolLimit(-1, limit)
				largeBodyTestPooled() // Empty the pool.

				ctx := (&Server{}).acquireCtx(nil)
				ctx.Request.Header.Set(HeaderAcceptEncoding, encoding)
				ctx.Response.KeepBodyBuffer = keep
				ctx.Response.SetBody(make([]byte, largeBodyTestSize))
				body := ctx.Response.body.B
				CompressHandlerBrotliLevel(func(*RequestCtx) {}, CompressBrotliBestSpeed, CompressBestSpeed)(ctx)
				if got := string(ctx.Response.Header.ContentEncoding()); got != encoding {
					t.Fatalf("unexpected content encoding %q. Expecting %q", got, encoding)
				}
				want := limit < 0 || limit > largeBodyTestSize
				if got := largeBodyTestPooled(body); got != want {
					t.Errorf("%s, KeepBodyBuffer %v, limit %d: the uncompressed body's buffer of %d bytes went to the pool: %v. Expecting %v",
						encoding, keep, limit, cap(body), got, want)
				}
			}
		}
	}
}

// allocatedBytesPerRun returns how many bytes f allocates in a run once the pools
// have what it needs.
//
// It can only count what the whole process allocates. On several processors
// that depends on the scheduler: each has its own part of every pool, and its
// own finished goroutines that a new one can reuse, as those of the zstd encoder
// do. So f gets only one. Goroutines that other tests have left may still
// allocate something in a few of the runs, which don't count.
//
// The test must not be parallel, nor run under the race detector, which makes
// the pools drop items at random.
func allocatedBytesPerRun(f func()) uint64 {
	// The compressors start a worker for each processor when they are first used,
	// and other tests need them, too.
	f()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	// A garbage collection empties the pools.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	for range 5 {
		f()
	}
	allocated := make([]uint64, 20)
	for i := range allocated {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		allocated[i] = after.TotalAlloc - before.TotalAlloc
	}
	slices.Sort(allocated)
	return allocated[len(allocated)*3/4]
}

// The buffers that a response has are the same after it was compressed and
// sent, or come from the pools that have got the others.
//
// Not parallel: it measures allocations.
func TestCompressedBodyAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the pools drop items at random under the race detector")
	}

	ctx := (&Server{}).acquireCtx(nil)
	for _, size := range []int{100 << 10, 1 << 20} {
		half := make([]byte, size)
		rand.New(rand.NewSource(1)).Read(half[:size/2])
		// The compressors make these half as large and almost empty.
		for _, body := range [][]byte{half, make([]byte, size)} {
			for name, compress := range map[string]func(){
				"gzip":    func() { ctx.Response.gzipBody(CompressBestSpeed) },
				"deflate": func() { ctx.Response.deflateBody(CompressBestSpeed) },
				"brotli":  func() { ctx.Response.brotliBody(CompressBrotliBestSpeed) },
				"zstd":    func() { ctx.Response.zstdBody(CompressZstdSpeedNotSet) },
			} {
				var compressed int
				if got := allocatedBytesPerRun(func() {
					ctx.SetBodyString("small")
					ctx.SetBody(body)
					compress()
					compressed = len(ctx.Response.body.B)
					ctx.reset()
					ctx.Request.keepBodyBuffer, ctx.Response.keepBodyBuffer = true, true
				}); got > 4<<10 {
					t.Errorf("%s: a body of %d bytes, compressed to %d, allocated %d bytes", name, size, compressed, got)
				}
			}
		}
	}
}

// largeBodyTestFill leaves n buffers in the pool.
func largeBodyTestFill(n int) {
	largeBodyTestPooled()
	for range n {
		largeBodies.put(&bytebufferpool.ByteBuffer{B: make([]byte, 0, largeBodyTestSize)})
	}
}

// Who trades a large buffer gets a large one for it, if there is one, to fill
// it with the next body. Who gives none gets one if the last body was large, as
// the message would still have its buffer otherwise. Nobody else takes one from
// the pool with SwapBody.
//
// Not parallel: it looks at the pool.
func TestSwapBodyLargeBuffers(t *testing.T) {
	ctx := (&Server{}).acquireCtx(nil)
	for name, m := range map[string]interface {
		Body() []byte
		SetBodyString(s string)
		SwapBody(b []byte) []byte
	}{"Request": &ctx.Request, "Response": &ctx.Response} {
		t.Run(name, func(t *testing.T) {
			check := func(b []byte, body string, large bool, left int) {
				t.Helper()
				if string(b) != body || cap(b) == largeBodyTestSize != large {
					t.Errorf("%.10q in a buffer of %d bytes. Expecting %.10q, in a large one: %v", b, cap(b), body, large)
				}
				if n := largeBodyTestCount(&largeBodies); n != left {
					t.Errorf("%d buffers in the pool. Expecting %d", n, left)
				}
			}
			largeBodyTestFill(2)
			check(m.SwapBody(nil), "", false, 2)
			m.SetBodyString("old")
			check(m.SwapBody([]byte("small")), "old", false, 2)
			check(m.SwapBody(nil), "small", false, 2)
			check(m.SwapBody(nil), "", false, 2)

			// This may be the buffer that the caller has just taken, with a
			// large body now. It doesn't expect one for that.
			own := make([]byte, 0, largeBodyTestSize)
			check(m.SwapBody(append(own, "own"...)), "", false, 2)
			check(m.SwapBody([]byte("small")), "own", true, 2)

			check(m.SwapBody(append(own, "own"...)), "small", true, 1)
			check(m.SwapBody(append(own, "own"...)), "own", true, 1)
			ctx.reset()
			check(nil, "", false, 2)

			// The last body had a large buffer, until one has a small buffer.
			for _, large := range []func(){
				func() { m.SwapBody(append(own, make([]byte, maxKeptBodySize+1)...)) },
				func() { m.SetBodyString(strings.Repeat("x", maxKeptBodySize+1)) },
			} {
				large()
				ctx.reset()
				largeBodyTestFill(2)
				b := m.SwapBody(nil)
				check(b, "", true, 1)
				// The sizes may vary, so what counts is the buffer.
				check(m.SwapBody(append(b, "small"...)), "", false, 1)
				ctx.reset()
				check(m.SwapBody(nil), "", true, 1)
				check(m.SwapBody([]byte("small")), "", false, 1)
				ctx.reset()
				check(m.SwapBody(nil), "", false, 1)
				ctx.reset()
			}

			// An empty body is no buffer that the caller has taken.
			for _, empty := range []func(){func() {}, func() { m.SetBodyString("") }, func() { m.Body() }} {
				largeBodyTestFill(2)
				empty()
				check(m.SwapBody(own), "", true, 1)
				ctx.reset()
				check(nil, "", false, 2)
			}

			// With KeepBodyBuffer the message has its own buffer only.
			ctx.Request.KeepBodyBuffer, ctx.Response.KeepBodyBuffer = true, true
			m.SetBodyString("old")
			check(m.SwapBody(own), "old", false, 2)
			check(m.SwapBody(nil), "", true, 2)
			ctx.reset()
		})
	}
}

// A buffer that the application has got from a message, and may pass on to
// another one with SwapBody, must not be used by the message as well.
func TestLargeBodyLeavesSlicesOfSmallBody(t *testing.T) {
	const kept = "a body that the application keeps"
	large := make([]byte, largeBodyTestSize)
	ctx := (&Server{}).acquireCtx(nil)
	for name, m := range map[string]interface {
		Body() []byte
		SetBody(b []byte)
		SwapBody(b []byte) []byte
		Reset()
	}{"Request": &ctx.Request, "Response": &ctx.Response} {
		for _, tc := range []struct {
			name string
			// keep returns a slice of the body that the caller owns.
			keep func() []byte
		}{
			{"swapped back and taken", func() []byte {
				b := m.Body()
				m.SetBody(large)
				m.SwapBody(b)
				return m.SwapBody(nil)
			}},
			{"moved to another message", func() []byte {
				b := m.Body()
				m.SwapBody(m.SwapBody(nil)) // As fasthttpadaptor does.
				m.SetBody(large)
				var other Response
				other.SwapBody(b)
				return other.Body()
			}},
			{"moved after Reset", func() []byte {
				b := m.Body()
				m.Reset()
				m.SetBody(large)
				var other Response
				other.SwapBody(b)
				return other.Body()
			}},
		} {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				m.SetBody([]byte(kept))
				own := tc.keep()
				for range 3 {
					// What the server does between two requests.
					ctx.reset()
					ctx.Request.keepBodyBuffer, ctx.Response.keepBodyBuffer = true, true
					m.SetBody(bytes.Repeat([]byte("x"), len(kept)))
				}
				if string(own) != kept {
					t.Errorf("the body is %q after the next request. Expecting %q", own, kept)
				}
			})
		}
	}
}

// An application may keep a response and send its body from many handlers.
func TestResponseBodyConcurrently(t *testing.T) {
	t.Parallel()

	var cached Response
	cached.SetBodyString("cached")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			var resp Response
			resp.SetBody(cached.Body())
			cached.CopyTo(&resp)
			if got := resp.Body(); string(got) != "cached" {
				t.Errorf("unexpected body %q", got)
			}
		})
	}
	wg.Wait()
}

// Only a body that needs a large buffer takes one from the pool, however long
// it is until its size is known.
//
// Not parallel: it looks at the pool.
func TestSmallBodiesTakeNoLargeBuffer(t *testing.T) {
	chunked := func(n int) string {
		return "Transfer-Encoding: chunked\r\n\r\n" + strings.Repeat("400\r\n"+strings.Repeat("x", 1024)+"\r\n", n/1024) + "0\r\n\r\n"
	}
	// A body that fills the buffer of maxKeptBodySize needs more room for the
	// read that finds its end.
	for _, size := range []int{1024, maxKeptBodySize - 2048, maxKeptBodySize + 1024} {
		body := strings.Repeat("x", size)
		stream := func() io.Reader { return struct{ io.Reader }{strings.NewReader(body)} }
		request := func(body string) *bufio.Reader {
			return bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: example.com\r\n" + body))
		}
		response := func(body string) *bufio.Reader {
			return bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\n" + body))
		}
		// form returns body from a pre-parsed form in req that get returns.
		form := func(req *Request, get func() []byte) ([]byte, error) {
			const head, tail = "--b\r\nContent-Disposition: form-data; name=\"n\"\r\n\r\n", "\r\n--b--\r\n"
			err := req.Read(request(fmt.Sprintf("Content-Type: multipart/form-data; boundary=b\r\nContent-Length: %d\r\n\r\n%s",
				len(head)+len(body)+len(tail), head+body+tail)))
			if err == nil && !req.onlyMultipartForm() {
				err = errors.New("the form wasn't parsed")
			}
			got := get()
			return got[min(len(head), len(got)):max(len(head), len(got)-len(tail))], err
		}
		for _, tc := range []struct {
			name string
			body func(ctx *RequestCtx) ([]byte, error)
		}{
			{"chunked request", func(ctx *RequestCtx) ([]byte, error) {
				err := ctx.Request.Read(request(chunked(size)))
				return ctx.Request.Body(), err
			}},
			{"chunked request stream", func(ctx *RequestCtx) ([]byte, error) {
				r := request(chunked(size))
				err := ctx.Request.Header.Read(r)
				if err == nil {
					err = ctx.Request.readBodyStream(r, 0, false, true)
				}
				return ctx.Request.Body(), err
			}},
			{"SwapBody of a request form", func(ctx *RequestCtx) ([]byte, error) {
				return form(&ctx.Request, func() []byte { return ctx.Request.SwapBody(nil) })
			}},
			{"copy of a request form", func(ctx *RequestCtx) ([]byte, error) {
				var other Request
				return form(&other, func() []byte {
					other.CopyTo(&ctx.Request)
					return ctx.Request.Body()
				})
			}},
			{"chunked response", func(ctx *RequestCtx) ([]byte, error) {
				err := ctx.Response.Read(response(chunked(size)))
				return ctx.Response.Body(), err
			}},
			{"response until the end", func(ctx *RequestCtx) ([]byte, error) {
				err := ctx.Response.Read(response("\r\n" + body))
				return ctx.Response.Body(), err
			}},
			{"Body of a stream", func(ctx *RequestCtx) ([]byte, error) {
				ctx.Response.SetBodyStream(stream(), -1)
				return ctx.Response.Body(), nil
			}},
			{"SwapBody of a stream", func(ctx *RequestCtx) ([]byte, error) {
				ctx.Response.SetBodyStream(stream(), -1)
				return ctx.Response.SwapBody(nil), nil
			}},
			{"Request.Body of a stream", func(ctx *RequestCtx) ([]byte, error) {
				ctx.Request.SetBodyStream(stream(), -1)
				return ctx.Request.Body(), nil
			}},
			{"Body of a stream that claims to be larger", func(ctx *RequestCtx) ([]byte, error) {
				ctx.Response.SetBodyStream(stream(), 1<<30)
				return ctx.Response.Body(), nil
			}},
			{"Request.Body of a stream that claims to be larger", func(ctx *RequestCtx) ([]byte, error) {
				ctx.Request.SetBodyStream(stream(), 1<<30)
				return ctx.Request.Body(), nil
			}},
			{"Write", func(ctx *RequestCtx) ([]byte, error) {
				for i := 0; i < size; i += 1024 {
					ctx.WriteString(body[i : i+1024]) //nolint:errcheck
				}
				return ctx.Response.Body(), nil
			}},
		} {
			t.Run(fmt.Sprintf("%s, %d bytes", tc.name, size), func(t *testing.T) {
				const buffers = 5
				largeBodyTestFill(buffers)
				ctx := (&Server{}).acquireCtx(nil)
				got, err := tc.body(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != body {
					t.Errorf("unexpected body of %d bytes. Expecting %d", len(got), size)
				}
				if n := buffers - largeBodyTestCount(&largeBodies); n > 0 != (size > maxKeptBodySize) {
					t.Errorf("a body of %d bytes has taken %d large buffers", size, n)
				}
				if room := cap(got); room > maxKeptBodySize != (size > maxKeptBodySize) {
					t.Errorf("a body of %d bytes has room for %d", size, room)
				}
				ctx.reset()
			})
		}
	}
}

// If neither the message nor a pool has a buffer with enough room, a body gets
// one of its own size, as append makes it. But append also makes a buffer larger
// than a context keeps if the old one was only a little too small.
func TestNewBodyBufferSize(t *testing.T) {
	t.Parallel()

	for _, had := range []int{0, 1 << 10, 40 << 10, 56 << 10} {
		for size := maxKeptBodySize / 2; size <= maxKeptBodySize; size += 1 << 10 {
			req := Request{body: &bytebufferpool.ByteBuffer{B: make([]byte, 0, had)}}
			resp := Response{body: &bytebufferpool.ByteBuffer{B: make([]byte, 0, had)}}
			req.SetBody(make([]byte, size))
			resp.SetBody(make([]byte, size))
			want := maxKeptBodySize
			if size > 2*had {
				// The allocator rounds it up to 8 KiB.
				want = (size + 8<<10 - 1) &^ (8<<10 - 1)
			}
			if got := max(cap(req.body.B), cap(resp.body.B)); got > want {
				t.Errorf("a body of %d bytes got a buffer of %d in place of one of %d. Expecting up to %d", size, got, had, want)
			}
		}
	}
}

// A context keeps the small buffers it had before a large body came along.
func TestServerContextKeepsSmallBodyBuffers(t *testing.T) {
	t.Parallel()

	ctx := (&Server{}).acquireCtx(nil)
	// Not from the pools, which may have a large one from another test.
	ctx.Request.body, ctx.Response.body = &bytebufferpool.ByteBuffer{}, &bytebufferpool.ByteBuffer{}
	small, large := make([]byte, 1000), make([]byte, largeBodyTestSize)
	read := func(body []byte) {
		if err := ctx.Request.Read(bufio.NewReader(bytes.NewReader(idleTestRequest("/", body)))); err != nil {
			t.Fatal(err)
		}
		ctx.Response.SetBody(body)
		// The handler may have used the bodies.
		ctx.Request.Body()
		ctx.Response.Body()
	}
	keep := func() { ctx.Request.keepBodyBuffer, ctx.Response.keepBodyBuffer = true, true }
	read(small)
	req, resp := &ctx.Request.body.B[0], &ctx.Response.body.B[0]
	ctx.reset()
	keep()
	read(large)
	ctx.reset()
	keep()
	read(small)
	if req != &ctx.Request.body.B[0] || resp != &ctx.Response.body.B[0] {
		t.Error("the context lost its small body buffers to a large body")
	}
}

// Something else than the server may take the large buffer of a body. The small
// one that it has replaced is used again then, as after any large body, and
// doesn't stay with a message that keeps no buffers.
func TestSmallBodyBufferAfterLargeOneIsGone(t *testing.T) {
	t.Parallel()

	large := make([]byte, largeBodyTestSize)
	gone := map[string]func(req *Request, resp *Response){
		"ReleaseBody": func(req *Request, resp *Response) {
			req.ReleaseBody(maxKeptBodySize)
			resp.ReleaseBody(maxKeptBodySize)
		},
		// What PipelineClient does with the bodies.
		"swapped": func(req *Request, resp *Response) {
			var otherReq Request
			var otherResp Response
			swapRequestBody(req, &otherReq)
			swapResponseBody(resp, &otherResp)
		},
	}
	for name, take := range gone {
		for _, reduceMemoryUsage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ReduceMemoryUsage=%v", name, reduceMemoryUsage), func(t *testing.T) {
				t.Parallel()

				ctx := (&Server{ReduceMemoryUsage: reduceMemoryUsage}).acquireCtx(nil)
				reqBuf, respBuf := &bytebufferpool.ByteBuffer{}, &bytebufferpool.ByteBuffer{}
				ctx.Request.body, ctx.Response.body = reqBuf, respBuf
				ctx.Request.SetBodyString("small")
				ctx.Response.SetBodyString("small")
				ctx.Request.SetBody(large)
				ctx.Response.SetBody(large)
				take(&ctx.Request, &ctx.Response)

				ctx.Request.Reset()
				ctx.Response.Reset()
				if ctx.Request.spareBody != nil || ctx.Response.spareBody != nil {
					t.Error("a small buffer is still set aside")
				}
				if reduceMemoryUsage {
					reqBuf, respBuf = nil, nil
				}
				if ctx.Request.body != reqBuf || ctx.Response.body != respBuf {
					t.Errorf("the buffers of the context are %v and %v. Expecting %v and %v",
						ctx.Request.body, ctx.Response.body, reqBuf, respBuf)
				}
				if reqBuf != nil && len(reqBuf.B)+len(respBuf.B) != 0 {
					t.Error("the buffers aren't empty")
				}
			})
		}
	}
}

// largeBodyTestTrim does what the pool does after each idleTime.
func largeBodyTestTrim(p *largeBodyPool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropIdle()
}

func largeBodyTestCount(p *largeBodyPool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for i := range p.free {
		n += len(p.free[i])
	}
	return n
}

func TestLargeBodyPool(t *testing.T) {
	t.Parallel()

	newPool := func(sizes ...int) (*largeBodyPool, []*bytebufferpool.ByteBuffer) {
		p := &largeBodyPool{idleTime: time.Hour}
		bs := make([]*bytebufferpool.ByteBuffer, len(sizes))
		for i, size := range sizes {
			bs[i] = &bytebufferpool.ByteBuffer{B: make([]byte, 10, size)}
			p.put(bs[i])
		}
		return p, bs
	}
	get := func(t *testing.T, p *largeBodyPool, size int, want *bytebufferpool.ByteBuffer) {
		t.Helper()

		got := p.get(size, math.MaxInt)
		if got != want {
			capacity := func(b *bytebufferpool.ByteBuffer) int {
				if b == nil {
					return 0
				}
				return cap(b.B)
			}
			t.Fatalf("got a buffer of %d bytes for a body of %d. Expecting the one of %d", capacity(got), size, capacity(want))
		}
		if got != nil && len(got.B) != 0 {
			t.Fatalf("the buffer holds %d bytes of another body", len(got.B))
		}
	}

	t.Run("the smallest that is large enough", func(t *testing.T) {
		t.Parallel()

		p, bs := newPool(4<<20, 128<<10, 1<<20)
		get(t, p, 5<<20, nil)
		get(t, p, 100<<10, bs[1])
		get(t, p, 100<<10, bs[2])
		get(t, p, 2<<20, bs[0])
		get(t, p, 100<<10, nil)
	})
	t.Run("the last used of a size", func(t *testing.T) {
		t.Parallel()

		p, bs := newPool(128<<10, 128<<10, 128<<10)
		get(t, p, 128<<10, bs[2])
		get(t, p, 65<<10, bs[1])
		p.put(bs[2])
		get(t, p, 128<<10, bs[2])
		get(t, p, 128<<10, bs[0])
		get(t, p, 128<<10, nil)
	})
	t.Run("sizes that are not a power of two", func(t *testing.T) {
		t.Parallel()

		p, bs := newPool(100000, 200000)
		get(t, p, 200001, nil)
		get(t, p, 100001, bs[1])
		get(t, p, 100000, bs[0])
	})
	t.Run("none over the limit", func(t *testing.T) {
		t.Parallel()

		p, bs := newPool(1 << 20)
		for _, size := range []int{100 << 10, 1 << 20, unknownBodySize} {
			if b := p.get(size, 1<<20-1); b != nil {
				t.Fatalf("got a buffer of %d bytes for a body of %d. Expecting none", cap(b.B), size)
			}
		}
		if b := p.get(100<<10, 1<<20); b != bs[0] {
			t.Fatal("the buffer isn't in the pool any more")
		}
	})
	t.Run("the last used for an unknown size", func(t *testing.T) {
		t.Parallel()

		p, bs := newPool(4<<20, 1<<20, 128<<10)
		get(t, p, 1<<20, bs[1])
		p.put(bs[1])
		get(t, p, unknownBodySize, bs[1])
		get(t, p, unknownBodySize, bs[2])
		get(t, p, unknownBodySize, bs[0])
		get(t, p, unknownBodySize, nil)
	})
	t.Run("drops what isn't used", func(t *testing.T) {
		t.Parallel()

		p, bs := newPool(128<<10, 128<<10, 1<<20)
		largeBodyTestTrim(p)
		get(t, p, 128<<10, bs[1])
		p.put(bs[1])
		largeBodyTestTrim(p)
		get(t, p, 1<<20, nil)
		get(t, p, 128<<10, bs[1])
		get(t, p, 128<<10, nil)
		p.put(bs[1])
		largeBodyTestTrim(p)
		largeBodyTestTrim(p)
		get(t, p, unknownBodySize, nil)
	})
	t.Run("on its own", func(t *testing.T) {
		t.Parallel()

		p := &largeBodyPool{idleTime: time.Millisecond}
		for range 3 {
			p.put(&bytebufferpool.ByteBuffer{B: make([]byte, 0, 128<<10)})
			deadline := time.Now().Add(testTimeout(5 * time.Second))
			for largeBodyTestCount(p) > 0 {
				if time.Now().After(deadline) {
					t.Fatal("the pool still holds a buffer that nobody uses")
				}
				time.Sleep(time.Millisecond)
			}
		}
	})
}

// A client that is given a buffer for the body returns the body in it.
func TestClientLargeBodyInGivenBuffer(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("0123456789abcdef"), 20000)
	addr := serveIdleTestListener(t, &Server{
		Handler: func(ctx *RequestCtx) { ctx.SetBody(body) },
	}, listenIdleTest(t, "tcp4"))
	largeBodies.put(&bytebufferpool.ByteBuffer{B: make([]byte, 0, 1<<20)})
	for _, size := range []int{0, 1000, len(body), 2 * len(body)} {
		dst := make([]byte, size)
		_, got, err := Get(dst, "http://"+addr.String()+"/")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("buffer of %d bytes: unexpected body of %d bytes", size, len(got))
		}
		if size >= len(body) && &got[0] != &dst[0] {
			t.Errorf("the body is not in the buffer of %d bytes that was given for it", size)
		}
	}
}
