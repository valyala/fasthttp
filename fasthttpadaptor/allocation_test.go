//go:build !race

package fasthttpadaptor

import (
	"fmt"
	"io"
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

// Not parallel: it counts allocations.
func TestConvertNetHTTPRequestHostlessTargetAllocations(t *testing.T) {
	path := "//x/" + strings.Repeat("p", 40)
	for _, r := range []*http.Request{
		{Method: http.MethodGet, RequestURI: path},
		{Method: http.MethodGet, URL: &url.URL{Path: path}},
		{Method: http.MethodGet, URL: &url.URL{Path: path, RawQuery: "a=b"}},
	} {
		var req fasthttp.Request
		if allocs := testing.AllocsPerRun(100, func() {
			req.Reset()
			ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
		}); allocs != 0 {
			t.Errorf("RequestURI %q and URL %v: %v allocations, want none", r.RequestURI, r.URL, allocs)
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
