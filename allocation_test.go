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

	n := testing.AllocsPerRun(100, func() {
		req := AcquireRequest()
		res := AcquireResponse()

		req.SetRequestURI(url)
		req.Header.Add("Foo", "bar")
		if err := c.Do(req, res); err != nil {
			t.Fatal(err)
		}

		ReleaseRequest(req)
		ReleaseResponse(res)
	})

	if n != 0 {
		t.Fatalf("expected 0 allocations, got %f", n)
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

// Peek and PeekAll allocate nothing for the Cookie header of kept fields once
// it is built, whether it is a field as it is, one that isn't written as it
// is, or several fields and collected cookies in one value.
func TestAllocationRequestHeaderPeekKeptCookieField(t *testing.T) {
	long := "long=" + string(bytes.Repeat([]byte("x"), 100))
	for _, tc := range []struct {
		name   string
		fields []string
		// set is a cookie set once special headers are enabled.
		set string
		// want is the Cookie header, empty for none.
		want string
	}{
		{name: "a field as it is written", fields: []string{"sid=first; theme=dark"}, want: "sid=first; theme=dark"},
		{name: "a quoted value", fields: []string{`sid="first"; theme=dark`}, want: "sid=first; theme=dark"},
		{name: "no space between the cookies", fields: []string{"sid=first;theme=dark"}, want: "sid=first; theme=dark"},
		{name: "two fields", fields: []string{"sid=first", "theme=dark"}, want: "sid=first; theme=dark"},
		{name: "a field and a cookie that is set", fields: []string{`sid="first"; theme=dark`}, set: "extra", want: "sid=first; theme=dark; extra=ok"},
		{name: "two fields and a long value", fields: []string{"sid=first", long}, want: "sid=first; " + long},
		{name: "a field without a cookie", fields: []string{"; "}},
	} {
		var h RequestHeader
		h.DisableSpecialHeader()
		for _, field := range tc.fields {
			h.Add(HeaderCookie, field)
		}
		h.EnableSpecialHeader()
		if tc.set != "" {
			h.SetCookie(tc.set, "ok")
		}

		var peeked []byte
		if n := testing.AllocsPerRun(100, func() { peeked = h.Peek(HeaderCookie) }); n != 0 {
			t.Errorf("%s: Peek(Cookie): expected 0 allocations, got %f", tc.name, n)
		}
		if string(peeked) != tc.want {
			t.Errorf("%s: Peek(Cookie) = %q, want %q", tc.name, peeked, tc.want)
		}
		var all [][]byte
		if n := testing.AllocsPerRun(100, func() { all = h.PeekAll(HeaderCookie) }); n != 0 {
			t.Errorf("%s: PeekAll(Cookie): expected 0 allocations, got %f", tc.name, n)
		}
		if tc.want == "" && len(all) != 0 || tc.want != "" && (len(all) != 1 || string(all[0]) != tc.want) {
			t.Errorf("%s: PeekAll(Cookie) = %q, want %q", tc.name, all, tc.want)
		}

		if tc.set != "" {
			// Nor does building it again after a change, in the room it has.
			value, next := "ok", "no"
			if n := testing.AllocsPerRun(100, func() {
				value, next = next, value
				h.SetCookie(tc.set, value)
				_ = h.Peek(HeaderCookie)
				_ = h.PeekAll(HeaderCookie)
				_ = h.Len()
			}); n != 0 {
				t.Errorf("%s: SetCookie, Peek(Cookie), PeekAll(Cookie) and Len: expected 0 allocations, got %f", tc.name, n)
			}
		}

		// Nothing was moved for it: the fields are the ones that were
		// added, whatever read the header's cookies in between.
		_ = h.Cookie("sid")
		_ = h.Len()
		_ = h.Header()
		h.DisableSpecialHeader()
		all = h.PeekAll(HeaderCookie)
		if len(all) != len(tc.fields) {
			t.Errorf("%s: with special headers disabled again the header has the Cookie fields %q, want %q", tc.name, all, tc.fields)
			continue
		}
		for i, field := range tc.fields {
			if string(all[i]) != field {
				t.Errorf("%s: with special headers disabled again the header has the Cookie fields %q, want %q", tc.name, all, tc.fields)
				break
			}
		}
	}
}

// A header that built a Cookie header once still returns a kept field as it
// is on the first call after Reset, without room for a copy of it.
func TestAllocationRequestHeaderPeekKeptCookieFieldAfterReset(t *testing.T) {
	long := "sid=" + string(bytes.Repeat([]byte("a"), 2048))
	for name, peek := range map[string]func(h *RequestHeader) []byte{
		"Peek":    func(h *RequestHeader) []byte { return h.Peek(HeaderCookie) },
		"PeekAll": func(h *RequestHeader) []byte { return h.PeekAll(HeaderCookie)[0] },
	} {
		var h RequestHeader
		first := func(field string) []byte {
			h.Reset()
			h.DisableSpecialHeader()
			h.Add(HeaderCookie, field)
			h.EnableSpecialHeader()
			return peek(&h)
		}
		// Room for the field, but none for a built value of its length.
		h.Set("X-Long", long)
		if got := string(first("a=1;b=2")); got != "a=1; b=2" {
			t.Fatalf("%s: got %q, want the cookies as they are written", name, got)
		}
		field := first(long)
		if string(field) != long {
			t.Fatalf("%s: got %d bytes after Reset, want the field", name, len(field))
		}
		// The field itself is returned, not a copy.
		if stored := h.PeekAll(HeaderCookie)[0]; &stored[0] != &field[0] || &h.h[0].value[0] != &field[0] {
			t.Errorf("%s: the first call after Reset returned a copy of the field", name)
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
