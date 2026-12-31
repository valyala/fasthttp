package fasthttp

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/valyala/bytebufferpool"
)

var strFoobar = []byte("foobar.com")

// it has the same length as Content-Type.
var strNonSpecialHeader = []byte("Dontent-Type")

type benchReadBuf struct {
	s []byte
	n int
}

func (r *benchReadBuf) Read(p []byte) (int, error) {
	if r.n == len(r.s) {
		return 0, io.EOF
	}

	n := copy(p, r.s[r.n:])
	r.n += n
	return n, nil
}

func BenchmarkRequestHeaderRead(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h RequestHeader
		buf := &benchReadBuf{
			s: []byte(
				"GET /foo/bar HTTP/1.1\r\n" +
					"Host: foobar.com\r\n" +
					"User-Agent: aaa.bbb\r\n" +
					"Referer: http://google.com/aaa/bbb\r\n" +
					"Content-Type: text/html\r\n" +
					"Server: aaa 1/2.3\r\n" +
					"Test: 1.2.3\r\n" +
					"Foo: bar\r\n" +
					"X-Forwarded-For: 1.2.3.4\r\n" +
					"X-Forwarded-Proto: https\r\n" +
					"\r\n",
			),
		}
		br := bufio.NewReader(buf)
		for pb.Next() {
			buf.n = 0
			br.Reset(buf)
			h.Reset()
			if err := h.Read(br); err != nil {
				b.Fatalf("unexpected error when reading header: %v", err)
			}
		}
	})
}

// Benchmark net/http as a comparison.
func BenchmarkRequestHeaderReadNetHttp(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		buf := &benchReadBuf{
			s: []byte(
				"GET /foo/bar HTTP/1.1\r\n" +
					"Host: foobar.com\r\n" +
					"User-Agent: aaa.bbb\r\n" +
					"Referer: http://google.com/aaa/bbb\r\n" +
					"Content-Type: text/html\r\n" +
					"Test: 1.2.3\r\n" +
					"Foo: bar\r\n" +
					"X-Forwarded-For: 1.2.3.4\r\n" +
					"X-Forwarded-Proto: https\r\n" +
					"\r\n",
			),
		}
		br := bufio.NewReader(buf)
		for pb.Next() {
			buf.n = 0
			br.Reset(buf)

			if _, err := http.ReadRequest(br); err != nil {
				b.Fatalf("unexpected error when reading header: %v", err)
			}
		}
	})
}

func BenchmarkResponseHeaderRead(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h ResponseHeader
		buf := &benchReadBuf{
			s: []byte(
				"HTTP/1.1 200 OK\r\n" +
					"Content-Type: text/html\r\n" +
					"Server: aaa 1/2.3\r\n" +
					"Test: 1.2.3\r\n" +
					"Foo: bar\r\n" +
					"Content-Length: 1256\r\n" +
					"Content-Encoding: gzip\r\n" +
					"Cache-Control: no-cache\r\n" +
					"\r\n",
			),
		}
		br := bufio.NewReader(buf)
		for pb.Next() {
			buf.n = 0
			br.Reset(buf)
			h.Reset()
			if err := h.Read(br); err != nil {
				b.Fatalf("unexpected error when reading header: %v", err)
			}
		}
	})
}

func BenchmarkRequestHeaderWrite(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h RequestHeader
		h.SetRequestURI("/foo/bar")
		h.SetHost("foobar.com")
		h.SetUserAgent("aaa.bbb")
		h.SetReferer("http://google.com/aaa/bbb")
		var w bytebufferpool.ByteBuffer
		for pb.Next() {
			if _, err := h.WriteTo(&w); err != nil {
				b.Fatalf("unexpected error when writing header: %v", err)
			}
			w.Reset()
		}
	})
}

func BenchmarkResponseHeaderWrite(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h ResponseHeader
		h.SetStatusCode(200)
		h.SetContentType("text/html")
		h.SetContentLength(1256)
		h.SetServer("aaa 1/2.3")
		h.Set("Test", "1.2.3")
		var w bytebufferpool.ByteBuffer
		for pb.Next() {
			if _, err := h.WriteTo(&w); err != nil {
				b.Fatalf("unexpected error when writing header: %v", err)
			}
			w.Reset()
		}
	})
}

// A browser navigation: 17 header lines with a cookie.
const benchBrowserRequestHeader = "GET /products/42?ref=home HTTP/1.1\r\n" +
	"Host: shop.example.com\r\n" +
	"User-Agent: Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36\r\n" +
	"Accept: text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8\r\n" +
	"Accept-Language: en-US,en;q=0.9,de;q=0.8\r\n" +
	"Accept-Encoding: gzip, deflate, br, zstd\r\n" +
	"Referer: https://shop.example.com/\r\n" +
	"Cookie: session=4f2a9c1e8b7d6a5f; theme=dark; _ga=GA1.2.123456789.1700000000\r\n" +
	"Connection: keep-alive\r\n" +
	"Upgrade-Insecure-Requests: 1\r\n" +
	"Sec-Fetch-Dest: document\r\n" +
	"Sec-Fetch-Mode: navigate\r\n" +
	"Sec-Fetch-Site: same-origin\r\n" +
	"Sec-Fetch-User: ?1\r\n" +
	"Sec-Ch-Ua: \"Chromium\";v=\"130\", \"Google Chrome\";v=\"130\", \"Not?A_Brand\";v=\"99\"\r\n" +
	"Sec-Ch-Ua-Mobile: ?0\r\n" +
	"Sec-Ch-Ua-Platform: \"macOS\"\r\n" +
	"\r\n"

func BenchmarkRequestHeaderCopyTo(b *testing.B) {
	var h, dst RequestHeader
	if err := h.Read(bufio.NewReader(strings.NewReader(benchBrowserRequestHeader))); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		h.CopyTo(&dst)
	}
}

// A boundary is set on a header that has a value: the buffer the Content-Type
// is built in has room for it, and the header is a new one each time, so the
// buffers it allocates are counted.
func BenchmarkRequestHeaderSetMultipartFormBoundaryNewHeader(b *testing.B) {
	value := strings.Repeat("v", 64)
	boundary := []byte("0123456789abcdef")
	b.ReportAllocs()
	for b.Loop() {
		var h RequestHeader
		h.Set("X-Id", value)
		h.SetMultipartFormBoundaryBytes(boundary)
	}
}

func BenchmarkRequestHeaderSwap(b *testing.B) {
	var h, other RequestHeader
	if err := h.Read(bufio.NewReader(strings.NewReader(benchBrowserRequestHeader))); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		h.Swap(&other)
	}
}

// Result: 2.2 ns/op.
func BenchmarkRequestHeaderPeekBytesSpecialHeader(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h RequestHeader
		h.SetContentTypeBytes(strFoobar)
		for pb.Next() {
			v := h.PeekBytes(strContentType)
			if !bytes.Equal(v, strFoobar) {
				b.Fatalf("unexpected result: %q. Expected %q", v, strFoobar)
			}
		}
	})
}

// Result: 2.9 ns/op.
func BenchmarkRequestHeaderPeekBytesNonSpecialHeader(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h RequestHeader
		h.SetBytesKV(strNonSpecialHeader, strFoobar)
		for pb.Next() {
			v := h.PeekBytes(strNonSpecialHeader)
			if !bytes.Equal(v, strFoobar) {
				b.Fatalf("unexpected result: %q. Expected %q", v, strFoobar)
			}
		}
	})
}

// Result: 2.3 ns/op.
func BenchmarkResponseHeaderPeekBytesSpecialHeader(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h ResponseHeader
		h.SetContentTypeBytes(strFoobar)
		for pb.Next() {
			v := h.PeekBytes(strContentType)
			if !bytes.Equal(v, strFoobar) {
				b.Fatalf("unexpected result: %q. Expected %q", v, strFoobar)
			}
		}
	})
}

// Result: 2.9 ns/op.
func BenchmarkResponseHeaderPeekBytesNonSpecialHeader(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		var h ResponseHeader
		h.SetBytesKV(strNonSpecialHeader, strFoobar)
		for pb.Next() {
			v := h.PeekBytes(strNonSpecialHeader)
			if !bytes.Equal(v, strFoobar) {
				b.Fatalf("unexpected result: %q. Expected %q", v, strFoobar)
			}
		}
	})
}

func BenchmarkNormalizeHeaderKeyCommonCase(b *testing.B) {
	src := []byte("User-Agent-Host-Content-Type-Content-Length-Server")
	benchmarkNormalizeHeaderKey(b, src)
}

func BenchmarkNormalizeHeaderKeyLowercase(b *testing.B) {
	src := []byte("user-agent-host-content-type-content-length-server")
	benchmarkNormalizeHeaderKey(b, src)
}

func BenchmarkNormalizeHeaderKeyUppercase(b *testing.B) {
	src := []byte("USER-AGENT-HOST-CONTENT-TYPE-CONTENT-LENGTH-SERVER")
	benchmarkNormalizeHeaderKey(b, src)
}

func benchmarkNormalizeHeaderKey(b *testing.B, src []byte) {
	b.RunParallel(func(pb *testing.PB) {
		buf := make([]byte, len(src))
		for pb.Next() {
			copy(buf, src)
			normalizeHeaderKey(buf, false)
		}
	})
}

func BenchmarkVisitHeaderParams(b *testing.B) {
	var h RequestHeader
	h.SetBytesKV(strContentType, []byte(`text/plain  ;  foo=bar  ;   param2="dquote is: [\"], ok?" ; version=1; q=0.324  `))

	header := h.ContentType()
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		VisitHeaderParams(header, func(key, value []byte) bool { return true })
	}
}

func BenchmarkRemoveNewLines(b *testing.B) {
	type testcase struct {
		value         string
		expectedValue string
	}

	testcases := []testcase{
		{value: "MaliciousValue", expectedValue: "MaliciousValue"},
		{value: "MaliciousValue\r\n", expectedValue: "MaliciousValue  "},
		{value: "Malicious\nValue", expectedValue: "Malicious Value"},
		{value: "Malicious\rValue", expectedValue: "Malicious Value"},
		{value: strings.Repeat("LongValue", 12), expectedValue: strings.Repeat("LongValue", 12)},
		{value: strings.Repeat("a", 1000), expectedValue: strings.Repeat("a", 1000)},
		{value: strings.Repeat("LongValue", 12) + "\r\n", expectedValue: strings.Repeat("LongValue", 12) + "  "},
	}

	for i, tcase := range testcases {
		caseName := strconv.FormatInt(int64(i), 10)
		b.Run(caseName, func(subB *testing.B) {
			subB.ReportAllocs()
			var h RequestHeader
			for i := 0; i < subB.N; i++ {
				h.Set("Test", tcase.value)
			}
			subB.StopTimer()
			actualValue := string(h.Peek("Test"))

			if actualValue != tcase.expectedValue {
				subB.Errorf("unexpected value, got: %+v", actualValue)
			}
		})
	}
}

func BenchmarkRequestHeaderIsGet(b *testing.B) {
	req := &RequestHeader{method: []byte(MethodGet)}
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req.IsGet()
		}
	})
}

func BenchmarkRequestHeaderReadDrip(b *testing.B) {
	// One byte per read: every retry must stay cheap until the block is in.
	wire := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n")
	for len(wire) < 4096 {
		wire = append(wire, "X-Header-Name: some ordinary header value here\r\n"...)
	}
	wire = append(wire, "\r\n"...)
	dr := &dripTestReader{data: wire}
	br := bufio.NewReaderSize(dr, 16384)
	var h RequestHeader
	b.ReportAllocs()
	for b.Loop() {
		dr.pos = 0
		br.Reset(dr)
		if err := h.Read(br); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRequestHeaderReadTrailerAnnouncement(b *testing.B) {
	// A Trailer field full of distinct names: recording the set must not
	// cost a scan of every name already in it.
	wire := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nTrailer: X-T0")
	for i := 1; len(wire) < 8192; i++ {
		wire = fmt.Appendf(wire, ",X-T%d", i)
	}
	wire = append(wire, "\r\n\r\n"...)
	dr := &benchReadBuf{s: wire}
	br := bufio.NewReaderSize(dr, 16384)
	var h RequestHeader
	b.ReportAllocs()
	for b.Loop() {
		dr.n = 0
		br.Reset(dr)
		h.Reset()
		if err := h.Read(br); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRequestReadTrailerSection(b *testing.B) {
	// The same set, arriving as the trailer section of a chunked body.
	wire := []byte("POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n")
	for i := 0; len(wire) < 8192; i++ {
		wire = fmt.Appendf(wire, "X-T%d: v\r\n", i)
	}
	wire = append(wire, "\r\n"...)
	dr := &benchReadBuf{s: wire}
	br := bufio.NewReaderSize(dr, 16384)
	var req Request
	b.ReportAllocs()
	for b.Loop() {
		dr.n = 0
		br.Reset(dr)
		req.Reset()
		if err := req.ReadLimitBody(br, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRequestHeaderReadTrailerAnnouncementFields(b *testing.B) {
	// The same set split over one Trailer field per name: the index has to
	// survive the whole header parse, or every field rebuilds it.
	wire := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n")
	for i := 0; len(wire) < 8192; i++ {
		wire = fmt.Appendf(wire, "Trailer: X-T%d\r\n", i)
	}
	wire = append(wire, "\r\n"...)
	dr := &benchReadBuf{s: wire}
	br := bufio.NewReaderSize(dr, 16384)
	var h RequestHeader
	b.ReportAllocs()
	for b.Loop() {
		dr.n = 0
		br.Reset(dr)
		h.Reset()
		if err := h.Read(br); err != nil {
			b.Fatal(err)
		}
	}
}

// Replacing the announced trailers with a list that keeps a name leaves the
// values under that name where they are, however many there are.
func BenchmarkResponseHeaderSetTrailerKeepsValues(b *testing.B) {
	trailer := []byte(strings.Repeat("X,", 32) + HeaderDate)
	var h ResponseHeader
	if err := h.SetTrailerBytes(trailer); err != nil {
		b.Fatal(err)
	}
	for range 1000 {
		h.Add(HeaderDate, "Mon, 02 Jan 2006 15:04:05 GMT")
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := h.SetTrailerBytes(trailer); err != nil {
			b.Fatal(err)
		}
	}
	if got := len(h.PeekAll(HeaderDate)); got != 1000 {
		b.Fatalf("the header has %d values under the name, want the 1000 it had", got)
	}
}

// A Date that is set while its name is announced as a trailer returns to the
// header section when the announcement is withdrawn, which allocates nothing
// once the header's buffers have grown: not for an HTTP date, and not for a
// value longer than a buffer that would be set aside for one.
func BenchmarkResponseHeaderDateReturnsFromTrailer(b *testing.B) {
	for _, withdraw := range []string{"Del", "SetTrailer"} {
		for _, value := range []string{"Mon, 02 Jan 2006 15:04:05 GMT", strings.Repeat("a", 49), strings.Repeat("a", 1024)} {
			for _, dates := range []int{1, 2} {
				b.Run(fmt.Sprintf("%s/%d bytes/%d dates", withdraw, len(value), dates), func(b *testing.B) {
					var h ResponseHeader
					b.ReportAllocs()
					for b.Loop() {
						if err := h.AddTrailer(HeaderDate); err != nil {
							b.Fatal(err)
						}
						// Set, for a header that keeps every value that returns
						// to start each round with one.
						if dates == 2 {
							h.Set(HeaderDate, "Sun, 01 Jan 2006 15:04:05 GMT")
							h.Add(HeaderDate, value)
						} else {
							h.Set(HeaderDate, value)
						}
						if withdraw == "Del" {
							h.Del(HeaderTrailer)
						} else if err := h.SetTrailer("X-Checksum"); err != nil {
							b.Fatal(err)
						}
					}
					if got := h.PeekAll(HeaderDate); len(got) == 0 || string(got[len(got)-1]) != value {
						b.Fatalf("the header has the Date values %q, want the one added last: %q", got, value)
					}
				})
			}
		}
	}
}

func BenchmarkRequestHeaderReadTrailerDrip(b *testing.B) {
	// One byte per read: every retry must stay cheap until the section is in.
	for _, size := range []int{4096, 16384} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			var wire []byte
			for len(wire) < size {
				wire = append(wire, "X-Trailer-Name: some ordinary trailer value here\r\n"...)
			}
			wire = append(wire, "\r\n"...)
			dr := &dripTestReader{data: wire}
			br := bufio.NewReaderSize(dr, 2*size)
			var h RequestHeader
			b.ReportAllocs()
			for b.Loop() {
				dr.pos = 0
				br.Reset(dr)
				h.Reset()
				if err := h.ReadTrailer(br); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkRequestHeaderCookies reads a request into a new header each time,
// since a reused one hides the allocations for the cookies.
func BenchmarkRequestHeaderCookies(b *testing.B) {
	req := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nCookie: " + string(browserRequestCookies) + "\r\n\r\n")
	for _, bc := range []struct {
		name string
		f    func(h *RequestHeader)
	}{
		{"none", func(h *RequestHeader) {}},
		{"Cookie", func(h *RequestHeader) { h.Cookie("session_id") }},
		{"DelCookie", func(h *RequestHeader) { h.DelCookie("session_id") }},
		{"SetCookie", func(h *RequestHeader) { h.SetCookie("session_id", "1") }},
	} {
		b.Run(bc.name, func(b *testing.B) {
			r := bytes.NewReader(nil)
			br := bufio.NewReader(r)
			b.ReportAllocs()
			for b.Loop() {
				r.Reset(req)
				br.Reset(r)
				var h RequestHeader
				if err := h.Read(br); err != nil {
					b.Fatal(err)
				}
				bc.f(&h)
			}
		})
	}
}

// BenchmarkRequestHeaderCopyToAfterCookie copies to a new header each time,
// since a reused one hides the allocations for the cookies.
func BenchmarkRequestHeaderCopyToAfterCookie(b *testing.B) {
	var h RequestHeader
	req := "GET / HTTP/1.1\r\nHost: example.com\r\nCookie: " + string(browserRequestCookies) + "\r\n\r\n"
	if err := h.Read(bufio.NewReader(strings.NewReader(req))); err != nil {
		b.Fatal(err)
	}
	h.Cookie("session_id")
	b.ReportAllocs()
	for b.Loop() {
		var dst RequestHeader
		h.CopyTo(&dst)
	}
}

func BenchmarkRequestHeaderAll(b *testing.B) {
	const fields = "Accept: */*\r\nAccept-Encoding: gzip\r\nAccept-Language: en\r\nCache-Control: no-cache\r\nReferer: /\r\nX-Request-Id: 1\r\n"
	for _, bc := range []struct{ name, fields string }{
		{"without cookies", fields},
		{"with cookies", fields + "Cookie: a=1; b=2\r\n"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			var h RequestHeader
			if err := h.Read(bufio.NewReader(strings.NewReader("GET / HTTP/1.1\r\nHost: example.com\r\n" + bc.fields + "\r\n"))); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				for range h.All() {
				}
			}
		})
	}
}

func BenchmarkRequestHeaderSetRequestURILong(b *testing.B) {
	var h RequestHeader
	uri := "/" + strings.Repeat("a", 999)
	h.SetRequestURI(uri)
	b.ReportAllocs()
	for b.Loop() {
		h.SetRequestURI(uri)
	}
}

func BenchmarkRequestHeaderSet(b *testing.B) {
	for _, tc := range []struct{ name, key, value string }{
		{"Cache-Control", HeaderCacheControl, "no-cache"},
		{"Content-Encoding", HeaderContentEncoding, "gzip"},
		{"Content-Length", HeaderContentLength, "42"},
		{"InvalidContentLength", HeaderContentLength, "invalid"},
		{"Connection", HeaderConnection, "keep-alive"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var h RequestHeader
			h.Set(tc.key, tc.value)
			b.ReportAllocs()
			for b.Loop() {
				h.Set(tc.key, tc.value)
			}
		})
	}
}

func BenchmarkRequestHeaderSetLongValue(b *testing.B) {
	var h RequestHeader
	value := strings.Repeat("a", 1000)
	h.Set("X-Long-Value", value)
	b.ReportAllocs()
	for b.Loop() {
		h.Set("X-Long-Value", value)
	}
}

func BenchmarkResponseHeaderSetLongValue(b *testing.B) {
	var h ResponseHeader
	value := strings.Repeat("a", 1000)
	h.Set("X-Long-Value", value)
	b.ReportAllocs()
	for b.Loop() {
		h.Set("X-Long-Value", value)
	}
}
