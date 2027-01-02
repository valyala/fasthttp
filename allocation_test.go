//go:build !race

package fasthttp

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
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

func TestAllocationServeConnBodyStreamHTTP10(t *testing.T) {
	data := []byte("Hello, World!")
	body := bytes.NewReader(nil)
	// Hide WriteTo, so the stream has to be read.
	stream := struct{ io.Reader }{body}
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			body.Reset(data)
			ctx.SetBodyStream(&stream, -1)
		},
	}

	rw := &readWriter{}
	rw.r.Grow(1024)
	rw.w.Grow(1024)

	n := testing.AllocsPerRun(100, func() {
		rw.r.WriteString("GET / HTTP/1.0\r\n\r\n")
		if err := s.ServeConn(rw); err != nil {
			t.Fatal(err)
		}
		rw.w.Reset()
	})

	if n != 0 {
		t.Fatalf("expected 0 allocations, got %f", n)
	}
}

func TestAllocationServeConnReduceMemoryUsage(t *testing.T) {
	// Deliver just one byte at a time so each new request starts with
	// an empty reader, even though the connection stays open.
	c := &oneByteReadWriter{}
	c.r.Grow(1024)
	c.w.Grow(1024)
	var calls int
	s := &Server{
		ReduceMemoryUsage: true,
		Handler: func(ctx *RequestCtx) {
			calls++
			ctx.SetBodyString("ok")
		},
	}

	const requests = 4
	n := testing.AllocsPerRun(100, func() {
		calls = 0
		for range requests {
			c.r.WriteString("GET / HTTP/1.1\r\nHost: a\r\n\r\n")
		}
		if err := s.ServeConn(c); err != nil {
			t.Fatal(err)
		}
		if calls != requests {
			t.Fatalf("handled %d requests, want %d", calls, requests)
		}
		c.w.Reset()
	})
	if n > 1 {
		t.Fatalf("expected at most one first-byte allocation per connection, got %v", n)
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

func TestAllocationClient_FreshDial(t *testing.T) {
	rw := &readWriter{}
	rw.r.Grow(1024)
	rw.w.Grow(1024)

	c := &HostClient{
		Addr: "example.com:80",
		DialTimeout: func(addr string, timeout time.Duration) (net.Conn, error) {
			rw.r.Reset()
			rw.w.Reset()
			rw.r.WriteString("HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\nok")
			return rw, nil
		},
	}

	req := AcquireRequest()
	res := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(res)

	req.SetRequestURI("http://example.com/")
	req.Header.SetMethod(MethodGet)

	n := testing.AllocsPerRun(100, func() {
		req.Reset()
		res.Reset()
		req.SetRequestURI("http://example.com/")
		req.Header.SetMethod(MethodGet)
		if err := c.DoTimeout(req, res, 100*time.Millisecond); err != nil {
			t.Fatal(err)
		}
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

// Once the header's buffers have grown, a Date that returns from the trailer
// section to the header section allocates nothing, however long its value
// is and whether or not another Date goes for it.
func TestAllocationResponseHeaderDateReturnsFromTrailer(t *testing.T) {
	list := append(bytes.Repeat([]byte(" "), 65-len("X-Checksum")), "X-Checksum"...)
	for _, n := range []int{29, 49, 1024} {
		value := string(bytes.Repeat([]byte("a"), n))
		for _, dates := range []int{1, 2} {
			var h ResponseHeader
			set := func() {
				h.AddTrailer(HeaderDate) //nolint:errcheck
				if dates == 2 {
					h.Set(HeaderDate, "Sun, 01 Jan 2006 15:04:05 GMT")
					h.Add(HeaderDate, value)
				} else {
					h.Set(HeaderDate, value)
				}
			}
			for name, f := range map[string]func(){
				"Del":        func() { set(); h.Del(HeaderTrailer) },
				"SetTrailer": func() { set(); h.SetTrailer("X-Checksum") }, //nolint:errcheck
				// Longer than what is copied on the stack.
				"SetTrailerBytes of a 65 byte list": func() { set(); h.SetTrailerBytes(list) }, //nolint:errcheck
			} {
				f()
				if got := h.PeekAll(HeaderDate); len(got) != 1 || string(got[0]) != value {
					t.Fatalf("%s of the Trailer header with %d Date values: the header has %q, want the %d bytes that were set last", name, dates, got, n)
				}
				if allocs := testing.AllocsPerRun(100, f); allocs != 0 {
					t.Errorf("%s of the Trailer header with %d Date values, the last of %d bytes: expected 0 allocations, got %f", name, dates, n, allocs)
				}
			}
		}
	}
}

func TestAllocationSetInvalidContentLength(t *testing.T) {
	var req RequestHeader
	var resp ResponseHeader
	allocs := testing.AllocsPerRun(100, func() {
		req.Set(HeaderContentLength, "42x")
		resp.Add(HeaderContentLength, "invalid")
	})
	if allocs != 0 {
		t.Fatalf("ignoring invalid lengths took %v allocations", allocs)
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

func TestAllocationAppendUnquotedArgFitsDecoded(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		src    []byte
		want   []byte
		cap    int
	}{
		{
			name: "spare32_src33_decoded11",
			src:  bytes.Repeat([]byte("%41"), 11), // 33 B encoded -> 11 B decoded
			want: bytes.Repeat([]byte("A"), 11),
			cap:  32,
		},
		{
			name: "exact_decoded_cap",
			src:  bytes.Repeat([]byte("%41"), 11), // 33 B encoded -> 11 B decoded
			want: bytes.Repeat([]byte("A"), 11),
			cap:  11,
		},
		{
			name:   "prefix_and_mixed_swar_tail",
			prefix: "p:",
			src:    []byte("hello+world%20%3A%2F%2Fexample+com%21+abcdefghijkl"), // 50 B encoded -> 40 B decoded
			want:   []byte("p:hello world ://example com! abcdefghijkl"),         // 42 B including "p:" prefix
			cap:    44,                                                           // < len(prefix)+len(src) == 52, >= len(want) == 42
		},
		{
			name: "trailing_incomplete_percent",
			src:  []byte("%41%42%43%44%45%46%47%48%49%4A%4B%4"), // 35 B encoded -> 13 B decoded
			want: []byte("ABCDEFGHIJK%4"),
			cap:  13,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, len(tc.prefix), tc.cap)
			copy(buf, tc.prefix)
			n := testing.AllocsPerRun(100, func() {
				got := AppendUnquotedArg(buf[:len(tc.prefix)], tc.src)
				if !bytes.Equal(got, tc.want) {
					t.Fatalf("AppendUnquotedArg(%q) = %q, want %q", tc.src, got, tc.want)
				}
			})
			if n != 0 {
				t.Fatalf("expected 0 allocations, got %v", n)
			}
		})
	}
}

func TestAllocationPathToFilePathDriveRoot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive roots exist on Windows only")
	}

	h := &fsHandler{filesystem: &osFS{}, root: "C:"}
	path := []byte("/")
	var got string
	n := testing.AllocsPerRun(100, func() {
		got = h.pathToFilePath(path, true)
	})
	if got != `C:\` {
		t.Fatalf("unexpected path %q", got)
	}
	if n != 1 {
		t.Fatalf("expected 1 allocation, got %f", n)
	}
}

// measureMinAllocs returns the lowest average allocation count across 3
// testing.AllocsPerRun calls so transient noise from background goroutines
// cannot fail equality checks while deterministic per-call regressions still fail.
func measureMinAllocs(runs int, f func()) float64 {
	best := testing.AllocsPerRun(runs, f)
	for range 2 {
		best = min(best, testing.AllocsPerRun(runs, f))
	}
	return best
}

func TestAllocationClient_FreshTLSDial_WriteTimeout(t *testing.T) {
	if os.Getenv("FASTHTTP_ALLOC_TLS_SERVER_HELPER") == "1" {
		certData, keyData, err := GenerateTestCertificate("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		cert, err := tls.X509KeyPair(certData, keyData)
		if err != nil {
			t.Fatal(err)
		}
		tlsConfig := &tls.Config{
			Certificates: []tls.Certificate{cert},
		}

		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("cannot listen: %v", err)
		}
		defer ln.Close()

		tlsLn := tls.NewListener(ln, tlsConfig)
		s := &Server{
			Handler: func(ctx *RequestCtx) {
				ctx.SetStatusCode(StatusOK)
				ctx.SetBodyString("Hello, TLS!")
			},
		}
		go s.Serve(tlsLn) //nolint:errcheck

		fmt.Fprintln(os.Stdout, ln.Addr().String())
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestAllocationClient_FreshTLSDial_WriteTimeout$")
	cmd.Env = append(os.Environ(), "FASTHTTP_ALLOC_TLS_SERVER_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	addr, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("failed to read server address: %v", err)
	}
	addr = strings.TrimSpace(addr)

	clientTLSConfig := &tls.Config{
		InsecureSkipVerify: true,
	}

	// 1. Measure fresh TLS connection allocations without WriteTimeout (baseline)
	cNoTimeout := &HostClient{
		Addr:      addr,
		IsTLS:     true,
		TLSConfig: clientTLSConfig,
	}

	req := AcquireRequest()
	res := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(res)

	req.SetRequestURI("https://" + addr + "/fresh-tls")
	req.Header.SetConnectionClose()

	// Prevent automatic GC from draining sync.Pool caches mid-measurement during
	// fresh TLS handshakes (a single GC adds ~3 allocs/op over 20 runs).
	runtime.GC()
	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	if err := cNoTimeout.Do(req, res); err != nil {
		t.Fatal(err)
	}

	baseAllocs := measureMinAllocs(20, func() {
		req.Reset()
		res.Reset()
		req.SetRequestURI("https://" + addr + "/fresh-tls")
		req.Header.SetConnectionClose()
		if err := cNoTimeout.Do(req, res); err != nil {
			t.Fatal(err)
		}
	})

	// 2. Measure fresh TLS connection allocations with WriteTimeout set
	cWithTimeout := &HostClient{
		Addr:         addr,
		IsTLS:        true,
		TLSConfig:    clientTLSConfig,
		WriteTimeout: 5 * time.Second,
	}

	if err := cWithTimeout.Do(req, res); err != nil {
		t.Fatal(err)
	}

	timeoutAllocs := measureMinAllocs(20, func() {
		req.Reset()
		res.Reset()
		req.SetRequestURI("https://" + addr + "/fresh-tls")
		req.Header.SetConnectionClose()
		if err := cWithTimeout.Do(req, res); err != nil {
			t.Fatal(err)
		}
	})

	if timeoutAllocs > baseAllocs {
		t.Fatalf("WriteTimeout added allocations on fresh TLS connection: got %f allocs/op with timeout, baseline was %f allocs/op", timeoutAllocs, baseAllocs)
	}
	if baseAllocs > timeoutAllocs {
		t.Fatalf("Do without timeout allocated more than Do with WriteTimeout on fresh TLS connection: got %f allocs/op without timeout, %f allocs/op with timeout", baseAllocs, timeoutAllocs)
	}

	// 3. Measure fresh TLS connection allocations with ReadTimeout set and WriteTimeout unset
	cWithReadTimeout := &HostClient{
		Addr:        addr,
		IsTLS:       true,
		TLSConfig:   clientTLSConfig,
		ReadTimeout: 5 * time.Second,
	}

	if err := cWithReadTimeout.Do(req, res); err != nil {
		t.Fatal(err)
	}

	readTimeoutAllocs := measureMinAllocs(20, func() {
		req.Reset()
		res.Reset()
		req.SetRequestURI("https://" + addr + "/fresh-tls")
		req.Header.SetConnectionClose()
		if err := cWithReadTimeout.Do(req, res); err != nil {
			t.Fatal(err)
		}
	})

	// 4. Measure fresh TLS connection allocations with DoTimeout and WriteTimeout unset
	if err := cNoTimeout.DoTimeout(req, res, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	doTimeoutAllocs := measureMinAllocs(20, func() {
		req.Reset()
		res.Reset()
		req.SetRequestURI("https://" + addr + "/fresh-tls")
		req.Header.SetConnectionClose()
		if err := cNoTimeout.DoTimeout(req, res, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	})

	t.Logf("fresh TLS allocs/op: base=%v writeTimeout=%v readTimeout=%v doTimeout=%v", baseAllocs, timeoutAllocs, readTimeoutAllocs, doTimeoutAllocs)
	if readTimeoutAllocs > baseAllocs {
		t.Fatalf("ReadTimeout without WriteTimeout added allocations on fresh TLS connection: got %f allocs/op with ReadTimeout, baseline was %f allocs/op", readTimeoutAllocs, baseAllocs)
	}
	if doTimeoutAllocs > baseAllocs {
		t.Fatalf("DoTimeout without WriteTimeout added allocations on fresh TLS connection: got %f allocs/op with DoTimeout, baseline was %f allocs/op", doTimeoutAllocs, baseAllocs)
	}

	// 5. Measure AcquireConn fresh TLS connection allocations with WriteTimeout set
	cc, err := cNoTimeout.AcquireConn(0, true)
	if err != nil {
		t.Fatal(err)
	}
	tlsConn, ok := cc.c.(*tls.Conn)
	if !ok {
		cNoTimeout.CloseConn(cc)
		t.Fatalf("expected *tls.Conn, got %T", cc.c)
	}
	if err := tlsConn.Handshake(); err != nil {
		cNoTimeout.CloseConn(cc)
		t.Fatal(err)
	}
	cNoTimeout.CloseConn(cc)

	acquireBaseAllocs := measureMinAllocs(20, func() {
		cc, err := cNoTimeout.AcquireConn(0, true)
		if err != nil {
			t.Fatal(err)
		}
		tlsConn, ok := cc.c.(*tls.Conn)
		if !ok {
			cNoTimeout.CloseConn(cc)
			t.Fatalf("expected *tls.Conn, got %T", cc.c)
		}
		if err := tlsConn.Handshake(); err != nil {
			cNoTimeout.CloseConn(cc)
			t.Fatal(err)
		}
		cNoTimeout.CloseConn(cc)
	})

	cc, err = cWithTimeout.AcquireConn(0, true)
	if err != nil {
		t.Fatal(err)
	}
	cWithTimeout.CloseConn(cc)

	acquireTimeoutAllocs := measureMinAllocs(20, func() {
		cc, err := cWithTimeout.AcquireConn(0, true)
		if err != nil {
			t.Fatal(err)
		}
		cWithTimeout.CloseConn(cc)
	})

	if acquireTimeoutAllocs > acquireBaseAllocs {
		t.Fatalf("AcquireConn with WriteTimeout added allocations on fresh TLS connection: got %f allocs/op with timeout, baseline was %f allocs/op", acquireTimeoutAllocs, acquireBaseAllocs)
	}
}

func TestAllocationClient_WarmedTLSDial_DoTimeout(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestAllocationClient_FreshTLSDial_WriteTimeout$")
	cmd.Env = append(os.Environ(), "FASTHTTP_ALLOC_TLS_SERVER_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	addr, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("failed to read server address: %v", err)
	}
	addr = strings.TrimSpace(addr)

	c := &HostClient{
		Addr:  addr,
		IsTLS: true,
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	req := AcquireRequest()
	res := AcquireResponse()
	defer ReleaseRequest(req)
	defer ReleaseResponse(res)

	url := "https://" + addr + "/warmed-tls"
	req.SetRequestURI(url)
	if err := c.Do(req, res); err != nil {
		t.Fatal(err)
	}

	baseAllocs := testing.AllocsPerRun(50, func() {
		req.Reset()
		res.Reset()
		req.SetRequestURI(url)
		if err := c.Do(req, res); err != nil {
			t.Fatal(err)
		}
	})

	timeoutAllocs := testing.AllocsPerRun(50, func() {
		req.Reset()
		res.Reset()
		req.SetRequestURI(url)
		if err := c.DoTimeout(req, res, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	})

	if timeoutAllocs > baseAllocs {
		t.Fatalf("DoTimeout added allocations on warmed TLS connection: got %f allocs/op with DoTimeout, baseline Do was %f allocs/op", timeoutAllocs, baseAllocs)
	}
	if timeoutAllocs > 1 {
		t.Fatalf("expected at most 1 alloc/op for DoTimeout on warmed TLS connection, got %f", timeoutAllocs)
	}
}

func TestAllocationDiscardRequestStream(t *testing.T) {
	s := Server{
		StreamRequestBody: true,
		Handler:           func(*RequestCtx) {},
	}
	for _, body := range []string{
		"Content-Length: 4\r\n\r\ndata",
		"Transfer-Encoding: chunked\r\n\r\n4\r\ndata\r\n0\r\n\r\n",
	} {
		var rw readWriter
		request := "POST / HTTP/1.1\r\nHost: example.org\r\n" + body
		allocs := testing.AllocsPerRun(100, func() {
			rw.r.WriteString(request)
			if err := s.ServeConn(&rw); err != nil {
				t.Fatal(err)
			}
			rw.w.Reset()
		})
		if allocs != 0 {
			t.Fatalf("discarding %q took %v allocations", body, allocs)
		}
	}
}
