//go:build !race

package fasthttp

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestAllocationServeConn(t *testing.T) {
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetStatusCode(StatusOK)
			ctx.SetBodyString("Hello, World!")
			ctx.Response.Header.Set("Content-Type", "text/plain; charset=utf-8")
		},
	}

	rw := &readWriter{}
	// Make space for the request and response here so it
	// doesn't allocate within the test.
	rw.r.Grow(1024)
	rw.w.Grow(1024)

	n := testing.AllocsPerRun(100, func() {
		rw.r.WriteString("GET / HTTP/1.1\r\nHost: google.com\r\nCookie: foo=bar\r\n\r\n")
		if err := s.ServeConn(rw); err != nil {
			t.Fatal(err)
		}

		// Reset the write buffer to make space for the next response.
		rw.w.Reset()
	})

	if n != 0 {
		t.Fatalf("expected 0 allocations, got %f", n)
	}
}

func TestAllocationClient(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("cannot listen: %v", err)
	}
	defer ln.Close()

	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetStatusCode(StatusOK)
			ctx.SetBodyString("Hello, World!")
			ctx.Response.Header.Set("Content-Type", "text/plain; charset=utf-8")
		},
	}
	go s.Serve(ln) //nolint:errcheck

	c := &Client{}
	url := "http://test:test@" + ln.Addr().String() + "/foo?bar=baz"

	// A response that StreamBodyIf keeps buffered costs what one without
	// streaming does.
	for _, streamBodyIf := range []bool{false, true} {
		n := testing.AllocsPerRun(100, func() {
			req := AcquireRequest()
			res := AcquireResponse()

			req.SetRequestURI(url)
			req.Header.Add("Foo", "bar")
			if streamBodyIf {
				res.StreamBody = true
				res.StreamBodyIf = func(*ResponseHeader) bool { return false }
			}
			if err := c.Do(req, res); err != nil {
				t.Fatal(err)
			}

			ReleaseRequest(req)
			ReleaseResponse(res)
		})

		if n != 0 {
			t.Fatalf("StreamBodyIf=%t: expected 0 allocations, got %f", streamBodyIf, n)
		}
	}
}

func TestAllocationURI(t *testing.T) {
	uri := []byte("http://username:password@hello.%e4%b8%96%e7%95%8c.com/some/path?foo=bar#test")

	n := testing.AllocsPerRun(100, func() {
		u := AcquireURI()
		u.Parse(nil, uri) //nolint:errcheck
		ReleaseURI(u)
	})

	if n != 0 {
		t.Fatalf("expected 0 allocations, got %f", n)
	}
}

func TestAllocationFS(t *testing.T) {
	// Create a simple test filesystem handler
	fs := &FS{
		Root:               ".",
		GenerateIndexPages: false,
		Compress:           false,
		AcceptByteRange:    false,
	}
	h := fs.NewRequestHandler()

	ctx := &RequestCtx{}

	n := testing.AllocsPerRun(100, func() {
		ctx.Request.Reset()
		ctx.Response.Reset()
		ctx.Request.SetRequestURI("/allocation_test.go")
		ctx.Request.Header.Set("Host", "localhost")

		h(ctx)
	})

	t.Logf("FS operations allocate %f times per request", n)

	if n != 0 {
		t.Fatalf("expected 0 allocations, got %f", n)
	}
}

func TestAllocationsHeaderScanner(t *testing.T) {
	body := []byte("Host: a.com\r\nCookie: foo=bar\r\nWithTabs: \t v1 \t\r\nWithTabs-Start: \t \t v1 \r\nWithTabs-End: v1 \t \t\t\t\r\nWithTabs-Multi-Line: \t v1 \t;\r\n \t v2 \t;\r\n\t v3\r\n\r\n")

	n := testing.AllocsPerRun(100, func() {
		var s headerScanner
		s.b = body

		for s.next() {
		}

		if s.err != nil {
			t.Fatal(s.err)
		}
	})

	if n != 0 {
		t.Fatalf("expected 0 allocations, got %f", n)
	}
}

// Peek, PeekAll, All and AppendBytes allocate nothing for the Cookie header of
// kept fields once it is built, and a field that is that header as it is isn't
// copied: not after a header that had to be built either, or after Reset.
func TestAllocationRequestHeaderPeekKeptCookieField(t *testing.T) {
	long := "sid=" + string(bytes.Repeat([]byte("a"), 2048))
	for _, tc := range []struct {
		fields []string
		set    string
		want   string
		asIs   bool
	}{
		{fields: []string{"sid=first; theme=dark"}, want: "sid=first; theme=dark", asIs: true},
		{fields: []string{long}, want: long, asIs: true},
		{fields: []string{long, "", "; "}, want: long, asIs: true},
		{fields: []string{`sid="first"; theme=dark`}, want: "sid=first; theme=dark"},
		{fields: []string{"sid=first;theme=dark"}, want: "sid=first; theme=dark"},
		{fields: []string{"sid=first", "theme=dark"}, want: "sid=first; theme=dark"},
		{fields: []string{`sid="first"`}, set: "extra", want: "sid=first; extra=ok"},
	} {
		var h RequestHeader
		h.SetCookie("room", long)
		buf := make([]byte, 0, 8<<10)
		for _, built := range []bool{false, true} {
			if built {
				h.Reset()
				h.DisableSpecialHeader()
				h.Add(HeaderCookie, "a=1;b=2")
				h.EnableSpecialHeader()
				h.Peek(HeaderCookie)
			}
			h.Reset()
			h.DisableSpecialHeader()
			for _, field := range tc.fields {
				h.Add(HeaderCookie, field)
			}
			h.EnableSpecialHeader()
			if tc.set != "" {
				h.SetCookie(tc.set, "ok")
			}
			field := &h.h[0].value[0]
			if v := h.Peek(HeaderCookie); string(v) != tc.want || (&v[0] == field) != tc.asIs {
				t.Fatalf("%q, built=%t: Peek(Cookie) = %q, the field itself: %t; want %q and %t", tc.fields, built, v, &v[0] == field, tc.want, tc.asIs)
			}
			if built && tc.asIs {
				// PeekAll must be the first read after Reset on this round.
				h.Reset()
				h.DisableSpecialHeader()
				for _, field := range tc.fields {
					h.Add(HeaderCookie, field)
				}
				h.EnableSpecialHeader()
				all := h.PeekAll(HeaderCookie)
				if len(all) != 1 || string(all[0]) != tc.want || &all[0][0] != &h.h[0].value[0] {
					t.Fatal("first PeekAll after Reset changed or copied the field")
				}
			}
			for name, f := range map[string]func(){
				"Peek":        func() { h.Peek(HeaderCookie) },
				"PeekAll":     func() { h.PeekAll(HeaderCookie) },
				"VisitAll":    func() { h.VisitAll(func(_, _ []byte) {}) },
				"AppendBytes": func() { buf = h.AppendBytes(buf[:0]) },
				"switch and Peek": func() {
					h.DisableSpecialHeader()
					h.EnableSpecialHeader()
					h.Peek(HeaderCookie)
				},
			} {
				if n := testing.AllocsPerRun(100, f); n != 0 {
					t.Errorf("%q, built=%t: %s: expected 0 allocations, got %f", tc.fields, built, name, n)
				}
			}
		}
	}
}

func TestAllocationFSTrimmedSlash(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"docs/index.html": "docs", "file.txt": "file"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	file := []byte("file.txt")
	h := (&FS{
		FS:             os.DirFS(dir),
		AllowEmptyRoot: true,
		IndexNames:     []string{"index.html"},
		PathRewrite: func(ctx *RequestCtx) []byte {
			if string(ctx.Path()) == "/asset/" {
				return file // an alias: the client's slash is not in the rewritten path
			}
			return bytes.Trim(ctx.Path(), "/")
		},
	}).NewRequestHandler()

	ctx := &RequestCtx{}
	for _, uri := range []string{"/docs/", "/asset/"} {
		get := func() {
			ctx.Request.Reset()
			ctx.Response.Reset()
			ctx.Request.SetRequestURI(uri)
			ctx.Request.Header.Set("Host", "localhost")
			h(ctx)
		}
		get() // warm the cache
		if ctx.Response.StatusCode() != StatusOK {
			t.Fatalf("%s: unexpected status code %d", uri, ctx.Response.StatusCode())
		}
		if n := testing.AllocsPerRun(100, get); n != 0 {
			t.Fatalf("%s: expected 0 allocations, got %f", uri, n)
		}
	}
}

func TestAllocationHeaderTrailer(t *testing.T) {
	var resp ResponseHeader
	if err := resp.SetTrailer("Grpc-Status, Grpc-Message"); err != nil {
		t.Fatal(err)
	}
	var req RequestHeader
	if err := req.SetTrailer("Grpc-Status, Grpc-Message"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 0, 1024)

	for name, f := range map[string]func(){
		"ResponseHeader.AppendBytes": func() { buf = resp.AppendBytes(buf[:0]) },
		"RequestHeader.AppendBytes":  func() { buf = req.AppendBytes(buf[:0]) },
	} {
		f()
		if n := testing.AllocsPerRun(100, f); n != 0 {
			t.Errorf("%s: expected 0 allocations, got %f", name, n)
		}
	}
}

func TestAllocationAppendDecompress(t *testing.T) {
	for _, codec := range withLimitCodecs {
		if codec.name != "gzip" && codec.name != "deflate" {
			continue
		}
		t.Run(codec.name, func(t *testing.T) {
			src := codec.compress(nil, compressBenchBody)
			dst := make([]byte, 0, len(compressBenchBody))
			for _, limit := range []int{0, len(compressBenchBody)} {
				n := testing.AllocsPerRun(100, func() {
					got, err := codec.withLimit(dst, src, limit)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(got, compressBenchBody) {
						t.Fatal("unexpected decompressed body")
					}
				})
				if n != 0 {
					t.Errorf("limit=%d: expected 0 allocations, got %v", limit, n)
				}
			}
		})
	}
}
