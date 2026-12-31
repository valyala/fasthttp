//go:build !race

package fasthttpadaptor

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
)

// A target that does not fit the stack is allocated once, and one that does
// not at all. Not parallel: it counts allocations.
func TestConvertNetHTTPRequestTargetAllocations(t *testing.T) {
	for _, tc := range []struct {
		path, query int
		want        float64
	}{
		{100, 100, 0},
		{200, maxStackTarget - 201, 0},
		{200, maxStackTarget - 200, 1},
		{257, 1024, 1},
		{1024, 10, 1},
	} {
		r := &http.Request{
			Method: http.MethodGet,
			Host:   "example.com",
			URL:    &url.URL{Path: "/" + strings.Repeat("p", tc.path-1), RawQuery: strings.Repeat("q", tc.query)},
		}
		var req fasthttp.Request
		allocs := testing.AllocsPerRun(100, func() {
			req.Reset()
			ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
		})
		if allocs != tc.want {
			t.Errorf("path of %d bytes and query of %d: %v allocations, want %v", tc.path, tc.query, allocs, tc.want)
		}
	}
}

// The adaptor allocates a fixed number of objects for a request, whatever the
// number of its headers: this catches a change that makes it allocate one for
// each of them again.
func TestHandlerAllocations(t *testing.T) {
	body := []byte("ok")
	handler := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	allocs := func(headers int) float64 {
		var ctx fasthttp.RequestCtx
		var req fasthttp.Request
		req.SetRequestURI("/api/users?id=1")
		req.Header.SetHost("example.com")
		for i := range headers {
			req.Header.Set(fmt.Sprintf("X-Header-%d", i), "value")
		}
		ctx.Init(&req, nil, nil)
		return testing.AllocsPerRun(200, func() {
			ctx.Response.Reset()
			handler(&ctx)
		})
	}
	few, many := allocs(4), allocs(7)
	if few != many {
		t.Errorf("%v allocations with 4 headers and %v with 7, want the same number", few, many)
	}
	// The writer, its channel and its header map, the request, its URL, its
	// strings, its header map, which is two, that map's values, and the
	// function the handler's goroutine runs.
	if few > 10 {
		t.Errorf("%v allocations for a request, want at most 10", few)
	}
}

// A stream allocates nothing for an event, not even for the goroutine that
// hands it over.
func TestPipeWriterAllocations(t *testing.T) {
	r, p := newPipe()
	defer p.Close()
	go func() { _, _ = io.Copy(io.Discard, r) }()
	piece := make([]byte, 33)
	if allocs := testing.AllocsPerRun(200, func() {
		for range 3 {
			_, _ = p.Write(piece)
		}
		_ = p.Flush()
		for started := true; started; { // or the next event has no goroutine of its own
			runtime.Gosched()
			p.mu.Lock()
			started = p.delivering
			p.mu.Unlock()
		}
	}); allocs != 0 {
		t.Errorf("%v allocations for an event, want none", allocs)
	}
}

// The server doesn't leave the buffer of a large body with its connection, so
// the handler has to get it from where the server puts it. Smaller bodies on
// the same connection must not cost it a buffer either.
func TestHandlerReusesLargeBodyBuffer(t *testing.T) {
	const (
		conns  = 8
		rounds = 4
		size   = 1 << 20
	)
	body := make([]byte, size)
	write := func(piece int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for n := 0; n < size; n += piece {
				if _, err := w.Write(body[n : n+piece]); err != nil {
					t.Error(err)
				}
			}
		}
	}
	get := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		request []byte
	}{
		{"small writes", write(4096), get},
		{"one write", write(size), get},
		{"copied through a wrapper", func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(struct{ io.Writer }{w}, r.Body); err != nil {
				t.Error(err)
			}
		}, append(fmt.Appendf(nil, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", size), body...)},
	} {
		for _, small := range []string{"", "small"} {
			t.Run(fmt.Sprintf("%s, then %q", tc.name, small), func(t *testing.T) {
				c := serveAdapted(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/small":
						_, _ = io.WriteString(w, small)
					case "/empty":
					default:
						tc.handler(w, r)
					}
				}, conns)
				round := func() {
					for i := range conns {
						if got := c.roundTrip(i, tc.request); len(got) != size {
							t.Fatalf("unexpected body of %d bytes. Expecting %d", len(got), size)
						}
						if small != "" {
							if got := c.roundTrip(i, []byte("GET /small HTTP/1.1\r\nHost: example.com\r\n\r\n")); string(got) != small {
								t.Fatalf("unexpected body %.10q. Expecting %q", got, small)
							}
						}
						// The server may put a buffer back after it has sent the
						// response, but has done so once it serves the next request.
						c.roundTrip(i, []byte("GET /empty HTTP/1.1\r\nHost: example.com\r\n\r\n"))
					}
				}
				// Every connection gets its small buffer first.
				round()
				round()

				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for range rounds {
					round()
				}
				runtime.ReadMemStats(&after)
				if got := (after.TotalAlloc - before.TotalAlloc) / (conns * rounds); got > 32<<10 {
					t.Errorf("allocated %d bytes for a body of %d", got, size)
				}
			})
		}
	}
}

// The buffer of the second body has outgrown the adaptor's, and is a little too
// large to stay with the connection. The response would trade it for the buffer
// of the first body, and the adaptor has no use for that. It would only do so
// on a connection that hasn't had such a body yet.
func TestHandlerLeavesLargeBodyBuffer(t *testing.T) {
	const (
		rounds = 8
		size   = 1 << 20
	)
	body := make([]byte, size)
	c := serveAdapted(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/large" {
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write(body[:50_000])
		_, _ = w.Write(body[:8000])
	}, 2+rounds)
	round := func(conn int) {
		for _, req := range []struct {
			conn, size int
			path       string
		}{{0, size, "/large"}, {conn, 58_000, "/"}} {
			if got := c.roundTrip(req.conn, fmt.Appendf(nil, "GET %s HTTP/1.1\r\nHost: example.com\r\n\r\n", req.path)); len(got) != req.size {
				t.Fatalf("unexpected body of %d bytes. Expecting %d", len(got), req.size)
			}
		}
	}
	round(1)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range rounds {
		round(2 + i)
	}
	runtime.ReadMemStats(&after)
	if got := (after.TotalAlloc - before.TotalAlloc) / rounds; got > size/2 {
		t.Errorf("allocated %d bytes in each round with a body of %d", got, size)
	}
}

// Blocks are joined in a buffer that has room for all of them. No pool takes it
// back if it is over the limit, so every such body needs a new one, but no more
// than that.
//
// Not parallel: SetBodySizePoolLimit is global.
func TestHandlerJoinsBodyOverPoolLimit(t *testing.T) {
	defer fasthttp.SetBodySizePoolLimit(-1, -1)
	fasthttp.SetBodySizePoolLimit(-1, 4096)

	const (
		size   = 1_200_000
		rounds = 8
	)
	c := serveAdapted(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(struct{ io.Writer }{w}, r.Body); err != nil {
			t.Error(err)
		}
	}, 1)
	req := append(fmt.Appendf(nil, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", size), make([]byte, size)...)
	c.roundTrip(0, req)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range rounds {
		if got := c.roundTrip(0, req); len(got) != size {
			t.Fatalf("unexpected body of %d bytes. Expecting %d", len(got), size)
		}
	}
	runtime.ReadMemStats(&after)
	if got := (after.TotalAlloc - before.TotalAlloc) / rounds; got > size*3/2 {
		t.Errorf("allocated %d bytes for a body of %d", got, size)
	}
}

// A stream may be open for long, so it must not hold a buffer that it doesn't
// need, however large those are that others have left.
//
// Not parallel: it measures the heap.
func TestHandlerStreamHoldsNoLargeBuffer(t *testing.T) {
	for _, first := range []int{0, 200_000} {
		t.Run(fmt.Sprintf("%d bytes before the first event", first), func(t *testing.T) {
			testHandlerStreamHoldsNoLargeBuffer(t, first)
		})
	}
}

func testHandlerStreamHoldsNoLargeBuffer(t *testing.T, first int) {
	const (
		streams = 16
		size    = 1 << 20
	)
	done := make(chan struct{})
	c := serveAdapted(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			return
		}
		piece := strings.Repeat("x", 4000)
		for n := 0; n < first; n += len(piece) {
			_, _ = io.WriteString(w, piece)
		}
		_, _ = io.WriteString(w, "\nevent\n")
		w.(http.Flusher).Flush() //nolint:forcetypeassert
		<-done
	}, streams+1)
	t.Cleanup(func() { close(done) })
	upload := append(fmt.Appendf(nil, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", size), make([]byte, size)...)
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}

	c.roundTrip(streams, upload)
	before := heap()
	for i := range streams {
		// The buffer of this one is there for the next one, or for the stream.
		c.roundTrip(streams, upload)
		if _, err := io.WriteString(c.conns[i], "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		for line := ""; line != "event\n"; {
			var err error
			if line, err = c.readers[i].ReadString('\n'); err != nil {
				t.Fatal(err)
			}
		}
	}
	if after := heap(); after > before+streams*size/8 {
		t.Errorf("%d open streams hold %d bytes", streams, after-before)
	}
}

// adaptedConns are connections to a server.
type adaptedConns struct {
	t       *testing.T
	conns   []net.Conn
	readers []*bufio.Reader
	resp    fasthttp.Response
}

func serveAdapted(t *testing.T, h http.HandlerFunc, conns int) *adaptedConns {
	t.Helper()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go (&fasthttp.Server{Handler: NewFastHTTPHandlerFunc(h)}).Serve(ln) //nolint:errcheck

	c := &adaptedConns{t: t}
	c.resp.KeepBodyBuffer = true
	for range conns {
		conn, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		c.conns = append(c.conns, conn)
		c.readers = append(c.readers, bufio.NewReader(conn))
	}
	return c
}

// roundTrip returns the body of the response, which is valid until the next one.
func (c *adaptedConns) roundTrip(i int, req []byte) []byte {
	c.t.Helper()

	if _, err := c.conns[i].Write(req); err != nil {
		c.t.Fatal(err)
	}
	if err := c.resp.Read(c.readers[i]); err != nil {
		c.t.Fatal(err)
	}
	return c.resp.Body()
}
