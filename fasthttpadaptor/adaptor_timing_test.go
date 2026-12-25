package fasthttpadaptor

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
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
