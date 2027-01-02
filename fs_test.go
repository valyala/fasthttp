package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"io"
	iofs "io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

type TestLogger struct {
	t *testing.T
}

func (t TestLogger) Printf(format string, args ...any) {
	t.t.Logf(format, args...)
}

func readResponseFromCtx(t *testing.T, ctx *RequestCtx, skipBody bool) *Response {
	t.Helper()

	resp := &Response{}
	resp.SkipBody = skipBody
	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return resp
}

func TestNewVHostPathRewriter(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.Header.SetHost("foobar.com")
	req.SetRequestURI("/foo/bar/baz")
	ctx.Init(&req, nil, nil)

	f := NewVHostPathRewriter(0)
	path := f(&ctx)
	expectedPath := "/foobar.com/foo/bar/baz"
	if string(path) != expectedPath {
		t.Fatalf("unexpected path %q. Expecting %q", path, expectedPath)
	}

	ctx.Request.Reset()
	ctx.Request.SetRequestURI("https://aaa.bbb.cc/one/two/three/four?asdf=dsf")
	f = NewVHostPathRewriter(2)
	path = f(&ctx)
	expectedPath = "/aaa.bbb.cc/three/four"
	if string(path) != expectedPath {
		t.Fatalf("unexpected path %q. Expecting %q", path, expectedPath)
	}

	ctx.Request.Reset()
	ctx.Request.SetRequestURI("https://aaa.bbb.cc/one")
	if path := f(&ctx); string(path) != "/aaa.bbb.cc/" {
		t.Fatalf("fully stripped path = %q, want /aaa.bbb.cc/", path)
	}
}

func TestNewVHostPathRewriterMaliciousHost(t *testing.T) {
	t.Parallel()

	for _, host := range []string{"/../../../etc/passwd", `..\..\etc\passwd`} {
		var ctx RequestCtx
		var req Request
		req.Header.SetHost(host)
		req.SetRequestURI("/foo/bar/baz")
		ctx.Init(&req, nil, nil)

		f := NewVHostPathRewriter(0)
		path := f(&ctx)
		expectedPath := "/invalid-host/foo/bar/baz"
		if string(path) != expectedPath {
			t.Fatalf("unexpected path %q for host %q. Expecting %q", path, host, expectedPath)
		}
	}
}

func TestNewVHostPathRewriterEndToEnd(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	vhostRoot := filepath.Join(root, "example.com")
	if err := os.MkdirAll(filepath.Join(vhostRoot, "%2e%2e"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"root-private.txt":                    "ROOT-PRIVATE-MARKER",
		"example.com/public.txt":              "PUBLIC-MARKER",
		"example.com/index.html":              "INDEX-MARKER",
		"example.com/%2e%2e/literal-name.txt": "LITERAL-NAME-MARKER",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	stop := make(chan struct{})
	defer close(stop)
	fs := &FS{
		Root:        root,
		PathRewrite: NewVHostPathRewriter(0),
		CleanStop:   stop,
	}
	server := &Server{Handler: fs.NewRequestHandler(), Logger: TestLogger{t}}
	// A PathRewrite that wraps the rewriter gets the same redirect.
	mountRewrite := NewVHostPathRewriter(1)
	mountFS := &FS{
		Root:        root,
		PathRewrite: func(ctx *RequestCtx) []byte { return mountRewrite(ctx) },
		IndexNames:  []string{"index.html"},
		CleanStop:   stop,
	}
	mountServer := &Server{Handler: mountFS.NewRequestHandler(), Logger: TestLogger{t}}

	for _, tc := range []struct {
		name         string
		host         string
		path         string
		wantStatus   int
		wantBody     string
		mount        bool
		wantLocation string
	}{
		{"normal vhost file", "example.com", "/public.txt", StatusOK, "PUBLIC-MARKER", false, ""},
		{"root file is isolated", "example.com", "/root-private.txt", StatusNotFound, "Cannot open requested path", false, ""},
		{"host names a root file", "root-private.txt", "/", StatusNotFound, "Cannot open requested path", false, ""},
		{"slash after a public file", "example.com", "/public.txt/", StatusNotFound, "Cannot open requested path", false, ""},
		{"dot host", ".", "/root-private.txt", StatusNotFound, "Cannot open requested path", false, ""},
		{"double dot host", "..", "/root-private.txt", StatusNotFound, "Cannot open requested path", false, ""},
		{"encoded dot host", "%252e", "/root-private.txt", StatusNotFound, "Cannot open requested path", false, ""},
		{"encoded parent path", "example.com", "/%252e%252e/root-private.txt", StatusNotFound, "Cannot open requested path", false, ""},
		{"nested encoded parent path", "example.com", "/safe/%252e%252e/%252e%252e/root-private.txt", StatusNotFound, "Cannot open requested path", false, ""},
		{"backslash parent path", "example.com", "/a/..%5c../root-private.txt", StatusNotFound, "Cannot open requested path", false, ""},
		{"literal encoded name", "example.com", "/%252e%252e/literal-name.txt", StatusOK, "LITERAL-NAME-MARKER", false, ""},
		{"mount point without slash", "example.com", "/static?q=1", StatusFound, "", true, "http://example.com/static/?q=1"},
		{"mount point with slash", "example.com", "/static/", StatusOK, "INDEX-MARKER", true, ""},
		{"mount root", "example.com", "/", StatusOK, "INDEX-MARKER", true, ""},
		{"cached mount point without slash", "example.com", "/static", StatusFound, "", true, "http://example.com/static/"},
		{"mount host names a root file", "root-private.txt", "/static", StatusNotFound, "Cannot open requested path", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw := &readWriter{}
			fmt.Fprintf(&rw.r, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", tc.path, tc.host)
			s := server
			if tc.mount {
				s = mountServer
			}
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("ServeConn() error: %v", err)
			}

			var response Response
			if err := response.Read(bufio.NewReader(&rw.w)); err != nil {
				t.Fatalf("Response.Read() error: %v", err)
			}
			if got := response.StatusCode(); got != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %q", got, tc.wantStatus, response.Body())
			}
			if got := string(response.Header.Peek(HeaderLocation)); got != tc.wantLocation {
				t.Fatalf("Location = %q, want %q", got, tc.wantLocation)
			}
			if got := string(response.Body()); tc.wantLocation == "" && got != tc.wantBody {
				t.Fatalf("body = %q, want %q", got, tc.wantBody)
			}
		})
	}
}

func testPathNotFound(t *testing.T, pathNotFoundFunc RequestHandler) {
	t.Helper()

	var ctx RequestCtx
	var req Request
	req.SetRequestURI("http//some.url/file")
	ctx.Init(&req, nil, TestLogger{t: t})

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		Root:         "./",
		PathNotFound: pathNotFoundFunc,
		CleanStop:    stop,
	}
	fs.NewRequestHandler()(&ctx)

	if pathNotFoundFunc == nil {
		// different to ...
		if !bytes.Equal(ctx.Response.Body(),
			[]byte("Cannot open requested path")) {
			t.Fatalf("response defers. Response: %q", ctx.Response.Body())
		}
	} else {
		// Equals to ...
		if bytes.Equal(ctx.Response.Body(),
			[]byte("Cannot open requested path")) {
			t.Fatalf("response defers. Response: %q", ctx.Response.Body())
		}
	}
}

func TestPathNotFound(t *testing.T) {
	t.Parallel()

	testPathNotFound(t, nil)
}

func TestPathNotFoundFunc(t *testing.T) {
	t.Parallel()

	testPathNotFound(t, func(ctx *RequestCtx) {
		ctx.WriteString("Not found hehe") //nolint:errcheck
	})
}

// A missing file and a directory without an index have separate error paths.
// Only the former goes through PathNotFound.
func TestFSPathNotFoundForDirectories(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path      string
		status    int
		wantCalls int
	}{
		{"/missing", StatusNotFound, 1},
		{"/file.txt/", StatusNotFound, 1},
		{"/docs", StatusFound, 0},
		{"/docs/", StatusForbidden, 0},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var calls int
			h := (&FS{
				FS: fstest.MapFS{
					"file.txt":   {Data: []byte("file")},
					"docs/a.txt": {Data: []byte("a")},
				},
				SkipCache: true,
				PathNotFound: func(ctx *RequestCtx) {
					calls++
					if got := ctx.Response.StatusCode(); got != StatusNotFound {
						t.Errorf("status in PathNotFound = %d", got)
					}
					ctx.SetBodyString("custom")
				},
			}).NewRequestHandler()
			resp := fsRootTestGet(t, h, tc.path, "", "")
			if resp.status != tc.status || calls != tc.wantCalls {
				t.Fatalf("status %d, PathNotFound called %d times", resp.status, calls)
			}
			if tc.wantCalls != 0 && resp.body != "custom" {
				t.Fatalf("PathNotFound body replaced by %q", resp.body)
			}
		})
	}
}

func TestServeFileHead(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	var ctx RequestCtx
	var req Request
	req.Header.SetMethod(MethodHead)
	req.SetRequestURI("http://foobar.com/baz")
	ctx.Init(&req, nil, nil)

	ServeFile(&ctx, "fs.go")

	var resp Response
	resp.SkipBody = true
	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ce := resp.Header.ContentEncoding()
	if len(ce) > 0 {
		t.Fatalf("Unexpected 'Content-Encoding' %q", ce)
	}

	body := resp.Body()
	if len(body) > 0 {
		t.Fatalf("unexpected response body %q. Expecting empty body", body)
	}

	expectedBody, err := getFileContents("/fs.go")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	contentLength := resp.Header.ContentLength()
	if contentLength != len(expectedBody) {
		t.Fatalf("unexpected Content-Length: %d. expecting %d", contentLength, len(expectedBody))
	}
}

func TestServeFileLiteral(t *testing.T) {
	// Skip on Windows: the global rootFS handler caches open file handles,
	// which prevents t.TempDir cleanup. TestServeFSLiteral (using MapFS)
	// provides coverage on Windows.
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	t.Parallel()

	testCases := []string{
		"space name.txt",
		"hash#name.txt",
		"percent%61name.txt",
		"query?name.txt",
	}

	for _, name := range testCases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			filePath := filepath.Join(dir, name)
			expectedBody := []byte("body:" + name)
			if err := os.WriteFile(filePath, expectedBody, 0o644); err != nil {
				t.Fatalf("cannot create %q: %v", filePath, err)
			}

			var ctx RequestCtx
			var req Request
			req.SetRequestURI("http://foobar.com/original")
			ctx.Init(&req, nil, nil)

			ServeFileLiteral(&ctx, filePath)

			resp := readResponseFromCtx(t, &ctx, false)
			if resp.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d. expecting %d", resp.StatusCode(), StatusOK)
			}
			if !bytes.Equal(resp.Body(), expectedBody) {
				t.Fatalf("unexpected body %q. expecting %q", resp.Body(), expectedBody)
			}
		})
	}
}

func TestServeFileSpecialCharsNotLiteral(t *testing.T) {
	// Skip on Windows: the global rootFS handler caches open file handles,
	// which prevents t.TempDir cleanup. TestServeFSSpecialCharsNotLiteral
	// provides coverage on Windows.
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	t.Parallel()

	testCases := []string{
		"hash#name.txt",
		"percent%61name.txt",
		"query?name.txt",
	}

	for _, name := range testCases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			filePath := filepath.Join(dir, name)
			if err := os.WriteFile(filePath, []byte("body"), 0o644); err != nil {
				t.Fatalf("cannot create %q: %v", filePath, err)
			}

			var ctx RequestCtx
			var req Request
			req.SetRequestURI("http://foobar.com/original")
			ctx.Init(&req, nil, TestLogger{t})

			ServeFile(&ctx, filePath)

			resp := readResponseFromCtx(t, &ctx, false)
			if resp.StatusCode() == StatusOK {
				t.Fatalf("ServeFile should fail for special-character path %q without literal mode, but got 200", name)
			}
		})
	}
}

func TestServeFileSmallNoReadFrom(t *testing.T) {
	t.Parallel()

	expectedStr := "hello, world!"
	tempFile := filepath.Join(t.TempDir(), "hello")

	if err := os.WriteFile(tempFile, []byte(expectedStr), 0o666); err != nil {
		t.Fatal(err)
	}

	var ctx RequestCtx
	var req Request
	req.SetRequestURI("http://foobar.com/baz")
	ctx.Init(&req, nil, nil)

	ServeFile(&ctx, tempFile)

	reader, ok := ctx.Response.bodyStream.(*fsSmallFileReader)
	if !ok {
		t.Fatal("expected fsSmallFileReader")
	}
	defer reader.ff.Release()

	buf := bytes.NewBuffer(nil)

	n, err := reader.WriteTo(pureWriter{w: buf})
	if err != nil {
		t.Fatal(err)
	}

	if n != int64(len(expectedStr)) {
		t.Fatalf("expected %d bytes, got %d bytes", len(expectedStr), n)
	}

	body := buf.String()
	if body != expectedStr {
		t.Fatalf("expected '%q'", expectedStr)
	}
}

type pureWriter struct {
	w io.Writer
}

func (pw pureWriter) Write(p []byte) (nn int, err error) {
	return pw.w.Write(p)
}

func TestFSSmallFileServedFromMemory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	small := []byte("small file body")
	smallPath := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(smallPath, small, 0o600); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("b"), maxSmallFileSize+1)
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), big, 0o600); err != nil {
		t.Fatal(err)
	}

	// Closing stop releases the cached big file, whose open handles would
	// otherwise keep t.TempDir cleanup from removing it on Windows.
	stop := make(chan struct{})
	defer close(stop)

	h := (&FS{Root: dir, AcceptByteRange: true, CleanStop: stop}).NewRequestHandler()

	serve := func(path, byteRange string) (*fsFile, *Response) {
		t.Helper()
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, TestLogger{t})
		ctx.Request.SetRequestURI(path)
		if byteRange != "" {
			ctx.Request.Header.Set(HeaderRange, byteRange)
		}
		h(&ctx)
		var ff *fsFile
		switch r := ctx.Response.bodyStream.(type) {
		case *fsSmallFileReader:
			ff = r.ff
		case *bigFileReader:
			ff = r.ff
		default:
			t.Fatalf("unexpected body stream %T for %q", r, path)
		}
		return ff, readResponseFromCtx(t, &ctx, false)
	}

	// The first request caches the file, the second one is served from the cache.
	for range 2 {
		ff, resp := serve("/small.txt", "")
		if ff.f != nil {
			t.Fatal("cached small file must not keep its descriptor open")
		}
		if !bytes.Equal(resp.Body(), small) {
			t.Fatalf("unexpected body %q. Expecting %q", resp.Body(), small)
		}
	}

	_, resp := serve("/small.txt", "bytes=6-9")
	if resp.StatusCode() != StatusPartialContent {
		t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusPartialContent)
	}
	if string(resp.Body()) != "file" {
		t.Fatalf("unexpected body %q. Expecting %q", resp.Body(), "file")
	}

	// The cached copy keeps the response consistent with the cached
	// Content-Length while the file shrinks on disk.
	if err := os.WriteFile(smallPath, small[:5], 0o600); err != nil {
		t.Fatal(err)
	}
	_, resp = serve("/small.txt", "")
	if resp.Header.ContentLength() != len(small) || !bytes.Equal(resp.Body(), small) {
		t.Fatalf("unexpected response with Content-Length %d and body %q. Expecting the cached %q",
			resp.Header.ContentLength(), resp.Body(), small)
	}

	ff, resp := serve("/big.txt", "")
	if ff.f == nil {
		t.Fatal("big file must be read from its descriptor")
	}
	if !bytes.Equal(resp.Body(), big) {
		t.Fatalf("unexpected body of %d bytes. Expecting %d bytes", len(resp.Body()), len(big))
	}
}

func TestFSBigFileIdleReaders(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	body := bytes.Repeat([]byte("x"), maxSmallFileSize+1)
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	// Run the cache sweep explicitly while two responses are still open.
	cm := &inMemoryCacheManager{cache: make(map[string]*fsFile), cleanStop: make(chan struct{})}
	defer cm.Close()
	h := fsHandler{filesystem: os.DirFS(dir), cacheManager: cm}
	readers := make([]*bigFileReader, maxIdleBigFileReaders+3)
	for i := range readers {
		var ctx RequestCtx
		ctx.Request.SetRequestURI("/big.txt")
		h.handleRequest(&ctx)
		r, ok := ctx.Response.BodyStream().(*bigFileReader)
		if !ok {
			t.Fatalf("unexpected body stream %T", ctx.Response.BodyStream())
		}
		readers[i] = r
	}
	active, last := readers[0], readers[1]
	for _, r := range readers[2:] {
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	checkClosed := func(f iofs.File) {
		t.Helper()
		var b [1]byte
		if _, err := f.Read(b[:]); !errors.Is(err, os.ErrClosed) {
			t.Errorf("Read after release: %v, want a closed file", err)
		}
	}
	checkClosed(readers[len(readers)-1].f)

	// The first reader uses the file the cache entry holds open. It is kept
	// even though the pool is full, and handed out again.
	if active.f != active.ff.f {
		t.Fatal("the first reader must use the already open file")
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	if r, err := active.ff.NewReader(); err != nil || r != io.Reader(active) {
		t.Fatalf("got reader %p, %v, want the first reader %p", r, err, active)
	}
	active.ff.readersCount++

	active.ff.t = time.Time{}
	cm.cleanCache(false)
	checkClosed(readers[2].f)
	if err := last.Close(); err != nil {
		t.Fatal(err)
	}
	checkClosed(last.f)
	if got, err := io.ReadAll(active); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("active reader returned %d bytes, %v", len(got), err)
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	checkClosed(active.f)
	checkClosed(active.ff.f)
}

// TestFSBigFileReusesOpenFile checks that requests which don't overlap read a
// big file from the descriptor FS already has open.
func TestFSBigFileReusesOpenFile(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("compressible-data-"), 32*maxSmallFileSize)
	// Closing stop releases the cached files, whose open handles would
	// otherwise keep t.TempDir cleanup from removing them on Windows.
	stop := make(chan struct{})
	defer close(stop)
	for _, skipCache := range []bool{false, true} {
		for _, compress := range []bool{false, true} {
			root, compressRoot := t.TempDir(), t.TempDir()
			fsRootTestWriteFiles(t, root, map[string][]byte{"big.txt": body})
			h := (&FS{
				Root:         root,
				CompressRoot: compressRoot,
				Compress:     compress,
				SkipCache:    skipCache,
				CleanStop:    stop,
			}).NewRequestHandler()

			var files [3]iofs.File
			for i := range files {
				var ctx RequestCtx
				ctx.Init(&Request{}, nil, TestLogger{t: t})
				ctx.Request.SetRequestURI("/big.txt")
				ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
				h(&ctx)
				r, ok := ctx.Response.BodyStream().(*bigFileReader)
				if !ok {
					t.Fatalf("skipCache=%v compress=%v: unexpected body stream %T", skipCache, compress, ctx.Response.BodyStream())
				}
				// Sendfile needs an *os.File.
				if _, ok := r.f.(*os.File); !ok || r.f != r.ff.f || r.ff.inCompressRoot != compress {
					t.Fatalf("skipCache=%v compress=%v: the reader doesn't use the already open file", skipCache, compress)
				}
				files[i] = r.f
				got, err := ctx.Response.BodyUncompressed()
				if err != nil || !bytes.Equal(got, body) {
					t.Fatalf("skipCache=%v compress=%v: got %d bytes, error %v, want %d bytes", skipCache, compress, len(got), err, len(body))
				}
				_, err = r.f.(io.ReaderAt).ReadAt(make([]byte, 1), 0) //nolint:forcetypeassert
				if closed := errors.Is(err, os.ErrClosed); closed != skipCache {
					t.Fatalf("skipCache=%v compress=%v: ReadAt after the response returned %v", skipCache, compress, err)
				}
			}
			if !skipCache && (files[0] != files[1] || files[1] != files[2]) {
				t.Fatalf("compress=%v: cached file opened again", compress)
			}
		}
	}
}

// TestFSBigFileReplacedAfterCached checks that overlapping requests get the
// cached version of a big file after it was replaced, also by a file of the same
// size and modification time, and after it was removed.
func TestFSBigFileReplacedAfterCached(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "big.txt")
	oldBody := bytes.Repeat([]byte("a"), 2*maxSmallFileSize)
	fsRootTestWriteFiles(t, dir, map[string][]byte{
		"big.txt":    oldBody,
		"same.txt":   bytes.Repeat([]byte("b"), len(oldBody)),
		"longer.txt": bytes.Repeat([]byte("c"), 3*maxSmallFileSize),
	})
	mtime := time.Now()
	for _, name := range []string{"big.txt", "same.txt"} {
		if err := os.Chtimes(filepath.Join(dir, name), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	// Closing stop releases the cached file, whose open handles would
	// otherwise keep t.TempDir cleanup from removing it on Windows.
	stop := make(chan struct{})
	defer close(stop)
	h := (&FS{Root: dir, CleanStop: stop}).NewRequestHandler()

	var ctxs [4]RequestCtx
	for i := range ctxs {
		ctxs[i].Init(&Request{}, nil, TestLogger{t: t})
		ctxs[i].Request.SetRequestURI("/big.txt")
		h(&ctxs[i])

		var err error
		switch i {
		case 0:
			err = os.Rename(filepath.Join(dir, "same.txt"), path)
		case 1:
			err = os.Rename(filepath.Join(dir, "longer.txt"), path)
		case 2:
			err = os.Remove(path)
		}
		if err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot replace or remove an open file: %v", err)
			}
			t.Fatal(err)
		}
	}
	for i := range ctxs {
		resp := readResponseFromCtx(t, &ctxs[i], false)
		if resp.StatusCode() != StatusOK || !bytes.Equal(resp.Body(), oldBody) {
			t.Fatalf("request %d: got status %d and %d bytes, want the cached file", i, resp.StatusCode(), len(resp.Body()))
		}
	}
}

func TestFSBigFileGrownAfterCached(t *testing.T) {
	t.Parallel()

	big := bytes.Repeat([]byte("b"), 2*maxSmallFileSize)

	tests := []struct {
		fs   func(dir string) *FS
		name string
	}{
		{name: "root", fs: func(dir string) *FS { return &FS{Root: dir} }},
		{name: "dir fs", fs: func(dir string) *FS { return &FS{FS: os.DirFS(dir), AllowEmptyRoot: true} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			bigPath := filepath.Join(dir, "big.txt")
			if err := os.WriteFile(bigPath, big, 0o600); err != nil {
				t.Fatal(err)
			}

			// Closing stop releases the cached big file, whose open handles would
			// otherwise keep t.TempDir cleanup from removing it on Windows.
			stop := make(chan struct{})
			defer close(stop)

			fs := tt.fs(dir)
			fs.CleanStop = stop
			h := fs.NewRequestHandler()

			serve := func() *RequestCtx {
				t.Helper()
				ctx := &RequestCtx{}
				ctx.Init(&Request{}, nil, TestLogger{t})
				ctx.Request.SetRequestURI("/big.txt")
				h(ctx)
				if _, ok := ctx.Response.bodyStream.(*bigFileReader); !ok {
					t.Fatalf("unexpected body stream %T. Expecting *bigFileReader", ctx.Response.bodyStream)
				}
				return ctx
			}
			// writtenBody returns everything the response writes after its header.
			writtenBody := func(ctx *RequestCtx) []byte {
				t.Helper()
				var buf bytes.Buffer
				bw := bufio.NewWriter(&buf)
				if err := ctx.Response.Write(bw); err != nil {
					t.Fatalf("unexpected error when writing response: %v", err)
				}
				if err := bw.Flush(); err != nil {
					t.Fatalf("unexpected error when flushing response: %v", err)
				}
				_, body, _ := bytes.Cut(buf.Bytes(), []byte("\r\n\r\n"))
				return body
			}

			// The first request caches the file together with its size.
			if body := writtenBody(serve()); !bytes.Equal(body, big) {
				t.Fatalf("unexpected body of %d bytes. Expecting %d bytes", len(body), len(big))
			}

			f, err := os.OpenFile(bigPath, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi"); err != nil {
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}

			// One request reuses the reader of the first one, the other one has
			// to open the file again. Neither may write what was appended after
			// the body the cached Content-Length announces.
			for _, ctx := range []*RequestCtx{serve(), serve()} {
				body := writtenBody(ctx)
				if ctx.Response.Header.ContentLength() != len(big) || !bytes.Equal(body, big) {
					t.Fatalf("wrote a body of %d bytes with Content-Length %d. Expecting the cached %d bytes",
						len(body), ctx.Response.Header.ContentLength(), len(big))
				}
			}
		})
	}
}

func TestFSSkipCacheSmallFileNoReadFrom(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	expectedStr := "hello, world!"
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte(expectedStr), 0o600); err != nil {
		t.Fatal(err)
	}
	h := (&FS{Root: dir, SkipCache: true}).NewRequestHandler()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, TestLogger{t})
	ctx.Request.SetRequestURI("/hello.txt")
	h(&ctx)

	// Without the cache the file is read on each request, not kept in memory.
	reader, ok := ctx.Response.bodyStream.(*fsSmallFileReader)
	if !ok {
		t.Fatalf("unexpected body stream %T. Expecting *fsSmallFileReader", ctx.Response.bodyStream)
	}
	if reader.ff.f == nil {
		t.Fatal("uncached small file must be read from its descriptor")
	}
	defer reader.Close()

	var buf bytes.Buffer
	n, err := reader.WriteTo(pureWriter{w: &buf})
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(expectedStr)) || buf.String() != expectedStr {
		t.Fatalf("unexpected body %q (%d bytes). Expecting %q", buf.String(), n, expectedStr)
	}
}

func TestFSSmallFileStreamEOFAfterWriteTo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	body := []byte("small file body")
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		fs        *FS
		name      string
		path      string
		byteRange string
		want      string // only the length is checked if empty
	}{
		{name: "root", fs: &FS{Root: dir}, path: "/small.txt", want: string(body)},
		{name: "root range", fs: &FS{Root: dir, AcceptByteRange: true}, path: "/small.txt", byteRange: "bytes=6-9", want: "file"},
		{name: "dir fs", fs: &FS{FS: os.DirFS(dir), AllowEmptyRoot: true}, path: "/small.txt", want: string(body)},
		{name: "skip cache", fs: &FS{Root: dir, SkipCache: true}, path: "/small.txt", want: string(body)},
		{
			name: "skip cache range", fs: &FS{Root: dir, AcceptByteRange: true, SkipCache: true},
			path: "/small.txt", byteRange: "bytes=6-9", want: "file",
		},
		{name: "directory index", fs: &FS{Root: dir, GenerateIndexPages: true}, path: "/"},
	}
	for _, tt := range tests {
		h := tt.fs.NewRequestHandler()
		for _, readFrom := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/read from %t", tt.name, readFrom), func(t *testing.T) {
				var ctx RequestCtx
				ctx.Init(&Request{}, nil, TestLogger{t})
				ctx.Request.SetRequestURI(tt.path)
				if tt.byteRange != "" {
					ctx.Request.Header.Set(HeaderRange, tt.byteRange)
				}
				h(&ctx)
				defer func() {
					if err := ctx.Response.CloseBodyStream(); err != nil {
						t.Error(err)
					}
				}()

				stream := ctx.Response.BodyStream()
				if _, ok := stream.(*fsSmallFileReader); !ok {
					t.Fatalf("unexpected body stream %T. Expecting *fsSmallFileReader", stream)
				}
				var buf bytes.Buffer
				var w io.Writer = &buf
				if !readFrom {
					w = pureWriter{w: &buf}
				}
				// io.Copy hands the writer to the stream's WriteTo.
				n, err := io.Copy(w, stream)
				if err != nil {
					t.Fatal(err)
				}
				if n != int64(ctx.Response.Header.ContentLength()) || n != int64(buf.Len()) ||
					(tt.want != "" && buf.String() != tt.want) {
					t.Fatalf("copied %d bytes %q with Content-Length %d. Expecting %q",
						n, buf.Bytes(), ctx.Response.Header.ContentLength(), tt.want)
				}

				// The copy consumed the stream, so reading it again finds EOF.
				if n, err := stream.Read(make([]byte, 64)); n != 0 || err != io.EOF {
					t.Fatalf("read %d bytes with error %v after the copy. Expecting 0 bytes and EOF", n, err)
				}
			})
		}
	}
}

func TestServeFileCompressed(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, nil)

	var resp Response

	expectedBody, err := getFileContents("/fs.go")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// should prefer brotli over zstd, gzip and ignore unknown encoding
	ctx.Request.SetRequestURI("http://foobar.com/baz")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, zstd, br, wompwomp")
	ServeFile(&ctx, "fs.go")

	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err = resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}

	ce := resp.Header.ContentEncoding()
	if string(ce) != "br" {
		t.Fatalf("unexpected 'Content-Encoding': %q. Expecting %q", string(ce), "br")
	}

	vary := resp.Header.PeekBytes(strVary)
	if !bytes.Equal(vary, strAcceptEncoding) {
		t.Fatalf("unexpected 'Vary': %q. Expecting %q", string(vary), HeaderAcceptEncoding)
	}

	body, err := resp.BodyUnbrotli()
	if err != nil {
		t.Fatalf("unexpected error on unbrotli response body: %v", err)
	}
	if !bytes.Equal(body, expectedBody) {
		t.Fatalf("unexpected body: len=%d. Expecting len=%d", len(body), len(expectedBody))
	}

	// should prefer zstd over gzip and ignore unknown encoding
	ctx.Request.Reset()
	ctx.Request.SetRequestURI("http://foobar.com/baz")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, zstd, wompwomp")
	ServeFile(&ctx, "fs.go")

	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err = resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}

	ce = resp.Header.ContentEncoding()
	if string(ce) != "zstd" {
		t.Fatalf("unexpected 'Content-Encoding' %q. Expecting %q", string(ce), "zstd")
	}

	vary = resp.Header.PeekBytes(strVary)
	if !bytes.Equal(vary, strAcceptEncoding) {
		t.Fatalf("unexpected 'Vary': %q. Expecting %q", string(vary), HeaderAcceptEncoding)
	}

	body, err = resp.BodyUnzstd()
	if err != nil {
		t.Fatalf("unexpected error on unzstd response body: %v", err)
	}
	if !bytes.Equal(body, expectedBody) {
		t.Fatalf("unexpected body: len=%d. Expecting len=%d", len(body), len(expectedBody))
	}

	// should prefer gzip and ignore unknown encoding
	ctx.Request.Reset()
	ctx.Request.SetRequestURI("http://foobar.com/baz")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, wompwomp")
	ServeFile(&ctx, "fs.go")

	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err = resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}

	ce = resp.Header.ContentEncoding()
	if string(ce) != "gzip" {
		t.Fatalf("unexpected 'Content-Encoding' %q. Expecting %q", string(ce), "gzip")
	}

	vary = resp.Header.PeekBytes(strVary)
	if !bytes.Equal(vary, strAcceptEncoding) {
		t.Fatalf("unexpected 'Vary': %q. Expecting %q", string(vary), HeaderAcceptEncoding)
	}

	body, err = resp.BodyGunzip()
	if err != nil {
		t.Fatalf("unexpected error on gunzip response body: %v", err)
	}
	if !bytes.Equal(body, expectedBody) {
		t.Fatalf("unexpected body: len=%d. Expecting len=%d", len(body), len(expectedBody))
	}
}

func TestServeFileUncompressed(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	expectedBody, err := getFileContents("/fs.go")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, tc := range []struct {
		name  string
		setup func(*RequestHeader)
	}{
		{
			name: "normalized",
			setup: func(h *RequestHeader) {
				h.Set(HeaderAcceptEncoding, "gzip, zstd, br, wompwomp")
			},
		},
		{
			name: "disable_normalizing",
			setup: func(h *RequestHeader) {
				h.DisableNormalizing()
				h.Add("accept-encoding", "gzip, zstd")
				h.Add("ACCEPT-ENCODING", "br")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctx RequestCtx
			ctx.Init(&Request{}, nil, nil)

			var resp Response

			ctx.Request.SetRequestURI("http://foobar.com/baz")
			tc.setup(&ctx.Request.Header)
			ServeFileUncompressed(&ctx, "fs.go")

			s := ctx.Response.String()
			br := bufio.NewReader(bytes.NewBufferString(s))
			if err := resp.Read(br); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
			}

			ce := resp.Header.ContentEncoding()
			if len(ce) > 0 {
				t.Fatalf("unexpected 'Content-Encoding': %q. Expecting \"\"", string(ce))
			}

			vary := resp.Header.PeekBytes(strVary)
			if len(vary) > 0 {
				t.Fatalf("unexpected 'Vary': %q. Expecting \"\"", string(vary))
			}

			body := resp.Body()
			if !bytes.Equal(body, expectedBody) {
				t.Fatalf("unexpected body: len=%d. Expecting len=%d", len(body), len(expectedBody))
			}
		})
	}
}

func TestFSByteRangeConcurrent(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	stop := make(chan struct{})
	defer close(stop)

	runFSByteRangeConcurrent(t, &FS{
		Root:            ".",
		AcceptByteRange: true,
		CleanStop:       stop,
	})
}

func TestFSByteRangeConcurrentSkipCache(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	stop := make(chan struct{})
	defer close(stop)

	runFSByteRangeConcurrent(t, &FS{
		Root:            ".",
		SkipCache:       true,
		AcceptByteRange: true,
		CleanStop:       stop,
	})
}

func runFSByteRangeConcurrent(t *testing.T, fs *FS) {
	t.Helper()

	h := fs.NewRequestHandler()

	concurrency := 10
	ch := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			for range 5 {
				testFSByteRange(t, h, "/fs.go")
				testFSByteRange(t, h, "/README.md")
			}
			ch <- struct{}{}
		}()
	}

	for range concurrency {
		select {
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		case <-ch:
		}
	}
}

func TestFSByteRangeSingleThread(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	stop := make(chan struct{})
	defer close(stop)

	runFSByteRangeSingleThread(t, &FS{
		Root:            ".",
		AcceptByteRange: true,
		CleanStop:       stop,
	})
}

func TestFSByteRangeSingleThreadSkipCache(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	stop := make(chan struct{})
	defer close(stop)

	runFSByteRangeSingleThread(t, &FS{
		Root:            ".",
		AcceptByteRange: true,
		SkipCache:       true,
		CleanStop:       stop,
	})
}

func runFSByteRangeSingleThread(t *testing.T, fs *FS) {
	t.Helper()

	h := fs.NewRequestHandler()

	testFSByteRange(t, h, "/fs.go")
	testFSByteRange(t, h, "/README.md")
}

func TestFSByteRangeIgnoreUnsupported(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	body := []byte("0123456789")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		Root:            dir,
		AcceptByteRange: true,
		CleanStop:       stop,
	}
	h := fs.NewRequestHandler()

	// Neither an unknown range unit nor multiple ranges can be served, so
	// the Range header must be ignored rather than answered with a 416.
	for _, byteRange := range []string{
		"items=0-4",
		"bytes=0-1,4-5",
		"bytes=0-1, 4-5",
	} {
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, nil)
		ctx.Request.SetRequestURI("/file.txt")
		ctx.Request.Header.Set(HeaderRange, byteRange)
		h(&ctx)

		resp := readResponseFromCtx(t, &ctx, false)
		if resp.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code for %q: %d. Expecting %d", byteRange, resp.StatusCode(), StatusOK)
		}
		if cr := resp.Header.Peek(HeaderContentRange); len(cr) > 0 {
			t.Fatalf("unexpected Content-Range for %q: %q", byteRange, cr)
		}
		if !bytes.Equal(resp.Body(), body) {
			t.Fatalf("unexpected body for %q: %q. Expecting %q", byteRange, resp.Body(), body)
		}
	}
}

func TestFSByteRangeEmptyFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o600); err != nil {
		t.Fatalf("cannot create empty test file: %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		Root:            dir,
		AcceptByteRange: true,
		CleanStop:       stop,
	}
	h := fs.NewRequestHandler()

	// No byte of an empty file can be named in a Content-Range, so the Range
	// header must be ignored rather than answered with a 416.
	for _, method := range []string{MethodGet, MethodHead} {
		for _, byteRange := range []string{"bytes=0-", "bytes=0-1023", "bytes=-5"} {
			var ctx RequestCtx
			ctx.Init(&Request{}, nil, nil)
			ctx.Request.Header.SetMethod(method)
			ctx.Request.SetRequestURI("/empty.txt")
			ctx.Request.Header.Set(HeaderRange, byteRange)
			h(&ctx)

			resp := readResponseFromCtx(t, &ctx, method == MethodHead)
			if resp.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code for %s %q: %d. Expecting %d", method, byteRange, resp.StatusCode(), StatusOK)
			}
			if cr := resp.Header.Peek(HeaderContentRange); len(cr) > 0 {
				t.Fatalf("unexpected Content-Range for %s %q: %q", method, byteRange, cr)
			}
			if n := resp.Header.ContentLength(); n != 0 {
				t.Fatalf("unexpected Content-Length for %s %q: %d. Expecting 0", method, byteRange, n)
			}
		}
	}
}

func TestFSByteRangeUnsatisfiableContentRange(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("0123456789"), 0o600); err != nil {
		t.Fatalf("cannot create test file: %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		Root:            dir,
		AcceptByteRange: true,
		CleanStop:       stop,
	}
	h := fs.NewRequestHandler()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, nil)
	ctx.Request.SetRequestURI("/a.txt")
	ctx.Request.Header.Set(HeaderRange, "bytes=10-")
	h(&ctx)

	resp := readResponseFromCtx(t, &ctx, false)
	if resp.StatusCode() != StatusRequestedRangeNotSatisfiable {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusRequestedRangeNotSatisfiable)
	}
	if cr := string(resp.Header.Peek(HeaderContentRange)); cr != "bytes */10" {
		t.Fatalf("unexpected Content-Range: %q. Expecting %q", cr, "bytes */10")
	}
}

func TestFSByteRangeIfRange(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "file.txt")
	body := []byte("0123456789")
	if err := os.WriteFile(filePath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1700000000, 0)
	if err := os.Chtimes(filePath, mtime, mtime); err != nil {
		t.Fatalf("cannot set modification time: %v", err)
	}
	etag := fmt.Sprintf(`W/"%x-%x"`, mtime.Unix(), len(body))

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		Root:            dir,
		AcceptByteRange: true,
		GenerateETag:    true,
		CleanStop:       stop,
	}
	h := fs.NewRequestHandler()

	// The Range header is only served when the If-Range validator matches,
	// otherwise the whole file is sent.
	for _, tc := range []struct {
		name           string
		byteRange      string
		ifRange        string
		expectedStatus int
	}{
		{"no If-Range", "bytes=2-4", "", StatusPartialContent},
		{"mixed-case range unit", "ByTeS=2-4", "", StatusPartialContent},
		{"Last-Modified", "bytes=2-4", string(AppendHTTPDate(nil, mtime)), StatusPartialContent},
		{"Last-Modified in RFC 850 format", "bytes=2-4", mtime.UTC().Format("Monday, 02-Jan-06 15:04:05 GMT"), StatusPartialContent},
		{"older date", "bytes=2-4", string(AppendHTTPDate(nil, mtime.Add(-time.Hour))), StatusOK},
		{"newer date", "bytes=2-4", string(AppendHTTPDate(nil, mtime.Add(time.Hour))), StatusOK},
		{"weak ETag", "bytes=2-4", etag, StatusOK},
		{"strong form of the ETag", "bytes=2-4", strings.TrimPrefix(etag, "W/"), StatusOK},
		{"malformed", "bytes=2-4", "foo", StatusOK},
		{"unsatisfiable range with stale date", "bytes=20-30", string(AppendHTTPDate(nil, mtime.Add(-time.Hour))), StatusOK},
	} {
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, nil)
		ctx.Request.SetRequestURI("/file.txt")
		ctx.Request.Header.Set(HeaderRange, tc.byteRange)
		if tc.ifRange != "" {
			ctx.Request.Header.Set(HeaderIfRange, tc.ifRange)
		}
		h(&ctx)

		resp := readResponseFromCtx(t, &ctx, false)
		if resp.StatusCode() != tc.expectedStatus {
			t.Fatalf("%s: unexpected status code: %d. Expecting %d", tc.name, resp.StatusCode(), tc.expectedStatus)
		}
		expectedBody := body
		if tc.expectedStatus == StatusPartialContent {
			expectedBody = body[2:5]
		} else if cr := resp.Header.Peek(HeaderContentRange); len(cr) > 0 {
			t.Fatalf("%s: unexpected Content-Range: %q", tc.name, cr)
		}
		if !bytes.Equal(resp.Body(), expectedBody) {
			t.Fatalf("%s: unexpected body: %q. Expecting %q", tc.name, resp.Body(), expectedBody)
		}
	}
}

func TestFSIfMatchIfUnmodifiedSince(t *testing.T) {
	t.Parallel()

	body := []byte("0123456789")
	mtime := time.Unix(1700000000, 5e8)
	fsys := fstest.MapFS{
		"file.txt":   {Data: body, ModTime: mtime},
		"notime.txt": {Data: body},
	}
	etag := fmt.Sprintf(`W/"%x-%x"`, mtime.Unix(), len(body))
	same := string(AppendHTTPDate(nil, mtime))
	older := string(AppendHTTPDate(nil, mtime.Add(-time.Hour)))
	newer := string(AppendHTTPDate(nil, mtime.Add(time.Hour)))

	stop := make(chan struct{})
	defer close(stop)

	handler := func(generateETag bool) RequestHandler {
		return (&FS{
			FS:              fsys,
			AcceptByteRange: true,
			GenerateETag:    generateETag,
			CleanStop:       stop,
		}).NewRequestHandler()
	}
	h, hETag := handler(false), handler(true)
	withETag := func(etag string, next RequestHandler) RequestHandler {
		return func(ctx *RequestCtx) {
			ctx.Response.Header.Set(HeaderETag, etag)
			next(ctx)
		}
	}
	hAppETag, hAppWeakETag := withETag(`"x"`, h), withETag(`W/"x"`, h)

	type headers map[string]string
	for _, tc := range []struct {
		name           string
		h              RequestHandler
		path           string
		method         string
		headers        headers
		expectedStatus int
	}{
		{"same date", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: same}, StatusOK},
		{"newer date", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: newer}, StatusOK},
		{"older date", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: older}, StatusPreconditionFailed},
		{"older date with HEAD", h, "/file.txt", MethodHead, headers{HeaderIfUnmodifiedSince: older}, StatusPreconditionFailed},
		{"older date with POST", h, "/file.txt", MethodPost, headers{HeaderIfUnmodifiedSince: older}, StatusPreconditionFailed},
		{"malformed date", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: "foo"}, StatusOK},
		{"unknown modification time", h, "/notime.txt", MethodGet, headers{HeaderIfUnmodifiedSince: older}, StatusOK},
		{"range with same date", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: same, HeaderRange: "bytes=2-4"}, StatusPartialContent},
		{"range with older date", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: older, HeaderRange: "bytes=2-4"}, StatusPreconditionFailed},
		{"unsatisfiable range with older date", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: older, HeaderRange: "bytes=20-30"}, StatusPreconditionFailed},
		{"before If-Modified-Since", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: older, HeaderIfModifiedSince: newer}, StatusPreconditionFailed},
		{"If-Modified-Since after a met condition", h, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: same, HeaderIfModifiedSince: same}, StatusNotModified},
		{"before If-None-Match", hETag, "/file.txt", MethodGet, headers{HeaderIfUnmodifiedSince: older, HeaderIfNoneMatch: etag}, StatusPreconditionFailed},
		{"failed If-Match before If-None-Match", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"other"`, HeaderIfNoneMatch: "*"}, StatusPreconditionFailed},
		{"If-None-Match after a met If-Match", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: "*", HeaderIfNoneMatch: etag}, StatusNotModified},

		{"If-Match any", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: "*"}, StatusOK},
		{"If-Match any, unknown modification time", hETag, "/notime.txt", MethodGet, headers{HeaderIfMatch: "*"}, StatusOK},
		{"If-Match weak ETag", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: etag}, StatusPreconditionFailed},
		{"If-Match strong form of the ETag", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: strings.TrimPrefix(etag, "W/")}, StatusPreconditionFailed},
		{"If-Match malformed", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: "foo"}, StatusPreconditionFailed},
		{"If-Match with a range", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"other"`, HeaderRange: "bytes=2-4"}, StatusPreconditionFailed},
		{"If-Match overrides an older date", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: "*", HeaderIfUnmodifiedSince: older}, StatusOK},
		{"If-Match overrides the same date", hETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"other"`, HeaderIfUnmodifiedSince: same}, StatusPreconditionFailed},
		{"If-Match without GenerateETag", h, "/file.txt", MethodGet, headers{HeaderIfMatch: `"other"`}, StatusPreconditionFailed},
		{"If-Match any without GenerateETag", h, "/file.txt", MethodGet, headers{HeaderIfMatch: "*"}, StatusOK},
		{"range with If-Match and an older date without GenerateETag", h, "/file.txt", MethodGet, headers{HeaderIfMatch: `"other"`, HeaderIfUnmodifiedSince: older, HeaderRange: "bytes=5-"}, StatusPreconditionFailed},
		{"If-Match ETag of the application", hAppETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"x"`}, StatusOK},
		{"If-Match list with the ETag of the application", hAppETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `W/"x", "y", "x"`}, StatusOK},
		{"range with If-Match ETag of the application", hAppETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"x"`, HeaderRange: "bytes=2-4"}, StatusPartialContent},
		{"range with If-Match weak form of the application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `W/"x"`, HeaderRange: "bytes=2-4"}, StatusPreconditionFailed},
		{"range with If-Match other than the application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"y"`, HeaderRange: "bytes=2-4"}, StatusPreconditionFailed},
		{"If-Match weak application ETag", hAppWeakETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `W/"x"`}, StatusPreconditionFailed},
		{"If-Match strong form of the weak application ETag", hAppWeakETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"x"`}, StatusPreconditionFailed},
		{"If-Match application ETag replaced by FS", withETag(`"x"`, hETag), "/file.txt", MethodGet, headers{HeaderIfMatch: `"x"`}, StatusPreconditionFailed},
		{"If-Match application ETag kept with an unknown modification time", withETag(`"x"`, hETag), "/notime.txt", MethodGet, headers{HeaderIfMatch: `"x"`}, StatusOK},
		{"empty If-Match", h, "/file.txt", MethodGet, headers{HeaderIfMatch: ""}, StatusOK},
		{"empty If-Match with an older date", h, "/file.txt", MethodGet, headers{HeaderIfMatch: "", HeaderIfUnmodifiedSince: older}, StatusPreconditionFailed},

		{"If-Range with application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfRange: `"x"`, HeaderRange: "bytes=2-4"}, StatusPartialContent},
		{"If-Range with different ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfRange: `"y"`, HeaderRange: "bytes=2-4"}, StatusOK},
		{"If-Range with a list of ETags", hAppETag, "/file.txt", MethodGet, headers{HeaderIfRange: `"x", "y"`, HeaderRange: "bytes=2-4"}, StatusOK},
		{"If-Range with a wildcard", hAppETag, "/file.txt", MethodGet, headers{HeaderIfRange: "*", HeaderRange: "bytes=2-4"}, StatusOK},
		{"If-Range with weak validator", hAppETag, "/file.txt", MethodGet, headers{HeaderIfRange: `W/"x"`, HeaderRange: "bytes=2-4"}, StatusOK},
		{"If-Range with weak application ETag", hAppWeakETag, "/file.txt", MethodGet, headers{HeaderIfRange: `"x"`, HeaderRange: "bytes=2-4"}, StatusOK},
		{"If-Range with application ETag replaced by FS", withETag(`"x"`, hETag), "/file.txt", MethodGet, headers{HeaderIfRange: `"x"`, HeaderRange: "bytes=2-4"}, StatusOK},
		{"If-Range with application ETag kept without a modification time", withETag(`"x"`, hETag), "/notime.txt", MethodGet, headers{HeaderIfRange: `"x"`, HeaderRange: "bytes=2-4"}, StatusPartialContent},

		{"If-None-Match ETag of the application", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `"x"`}, StatusNotModified},
		{"If-None-Match ETag of the application with HEAD", hAppETag, "/file.txt", MethodHead, headers{HeaderIfNoneMatch: `"x"`}, StatusNotModified},
		{"If-None-Match ETag of the application with POST", hAppETag, "/file.txt", MethodPost, headers{HeaderIfNoneMatch: `"x"`}, StatusPreconditionFailed},
		{"If-None-Match ETag of the application with PUT", hAppETag, "/file.txt", MethodPut, headers{HeaderIfNoneMatch: `"x"`}, StatusPreconditionFailed},
		{"If-None-Match weak form of the application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `W/"x"`}, StatusNotModified},
		{"If-None-Match list with the application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `"y", W/"x"`}, StatusNotModified},
		{"If-None-Match any with the application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: "*"}, StatusNotModified},
		{"If-None-Match any with the application ETag and POST", hAppETag, "/file.txt", MethodPost, headers{HeaderIfNoneMatch: "*"}, StatusPreconditionFailed},
		{"If-None-Match weak application ETag", hAppWeakETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `"x"`}, StatusNotModified},
		{"If-None-Match weak application ETag with weak validator", hAppWeakETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `W/"x"`}, StatusNotModified},
		{"If-None-Match other than the application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `"y"`}, StatusOK},
		{"If-None-Match other than the application ETag overrides If-Modified-Since", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `"y"`, HeaderIfModifiedSince: newer}, StatusOK},
		{"If-None-Match application ETag with range", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `"x"`, HeaderRange: "bytes=2-4"}, StatusNotModified},
		{"If-None-Match malformed with the application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: "foo"}, StatusOK},
		{"If-None-Match application ETag replaced by FS", withETag(`"x"`, hETag), "/file.txt", MethodGet, headers{HeaderIfNoneMatch: `"x"`}, StatusOK},
		{"If-None-Match generated ETag replaces application ETag", withETag(`"x"`, hETag), "/file.txt", MethodGet, headers{HeaderIfNoneMatch: etag}, StatusNotModified},
		{"If-None-Match application ETag kept with an unknown modification time", withETag(`"x"`, hETag), "/notime.txt", MethodGet, headers{HeaderIfNoneMatch: `"x"`}, StatusNotModified},
		{"empty If-None-Match with application ETag overrides If-Modified-Since", hAppETag, "/file.txt", MethodGet, headers{HeaderIfNoneMatch: "", HeaderIfModifiedSince: newer}, StatusOK},
		{"If-Match evaluated before If-None-Match with application ETag", hAppETag, "/file.txt", MethodGet, headers{HeaderIfMatch: `"other"`, HeaderIfNoneMatch: `"x"`}, StatusPreconditionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := testFSETagRequest(t, tc.h, func(req *Request) {
				req.SetRequestURI(tc.path)
				req.Header.SetMethod(tc.method)
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}
			})
			if resp.StatusCode() != tc.expectedStatus {
				t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), tc.expectedStatus)
			}
			var expectedBody []byte
			switch tc.expectedStatus {
			case StatusOK:
				expectedBody = body
			case StatusPartialContent:
				expectedBody = body[2:5]
			}
			if !bytes.Equal(resp.Body(), expectedBody) {
				t.Fatalf("unexpected body: %q. Expecting %q", resp.Body(), expectedBody)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		h       RequestHandler
		headers headers
		want    int
	}{
		{"lowercase If-Match", h, headers{"if-match": `"other"`}, StatusPreconditionFailed},
		{"lowercase If-Unmodified-Since", h, headers{"if-unmodified-since": older}, StatusPreconditionFailed},
		{"lowercase If-Range", h, headers{HeaderRange: "bytes=2-4", "if-range": older}, StatusOK},
		{"lowercase If-Range with mixed case ETag", h, headers{"range": "bytes=2-4", "if-range": `"x"`}, StatusPartialContent},
		{"lowercase If-Modified-Since", h, headers{"if-modified-since": same}, StatusNotModified},
		{"lowercase If-None-Match", hETag, headers{"if-none-match": etag}, StatusNotModified},
		{"multiple If-None-Match lines", hETag, headers{HeaderIfNoneMatch: `"other"`, "IF-NONE-MATCH": etag}, StatusNotModified},
		{"lowercase If-None-Match with mixed case ETag", h, headers{"if-none-match": `"x"`}, StatusNotModified},
		{"multiple If-None-Match lines with mixed case ETag", h, headers{HeaderIfNoneMatch: `"other"`, "IF-NONE-MATCH": `"x"`}, StatusNotModified},
		{"mixed case ETag", h, headers{"range": "bytes=2-4", HeaderIfMatch: `"x"`}, StatusPartialContent},
		{"multiple If-Match lines", h, headers{HeaderRange: "bytes=2-4", HeaderIfMatch: `"other"`, "IF-MATCH": `"x"`}, StatusPartialContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := testFSETagRequest(t, func(ctx *RequestCtx) {
				ctx.Response.Header.DisableNormalizing()
				ctx.Response.Header.Set("Etag", `"x"`)
				tc.h(ctx)
			}, func(req *Request) {
				req.Header.DisableNormalizing()
				for k, v := range tc.headers {
					req.Header.Add(k, v)
				}
			})
			if resp.StatusCode() != tc.want {
				t.Fatalf("got status %d, want %d", resp.StatusCode(), tc.want)
			}
		})
	}

	t.Run("locally set validator in the trailer section", func(t *testing.T) {
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, nil)
		defer ctx.Response.Reset()
		ctx.Request.SetRequestURI("/file.txt")
		if err := ctx.Request.Header.SetTrailer(HeaderIfNoneMatch); err != nil {
			t.Fatal(err)
		}
		ctx.Request.Header.Set(HeaderIfNoneMatch, etag)
		if len(ctx.Request.Header.h) != 0 || len(ctx.Request.Header.trailerH) == 0 {
			t.Fatal("expected the validator only in the trailer section")
		}
		hETag(&ctx)
		if got := ctx.Response.StatusCode(); got != StatusNotModified {
			t.Fatalf("status = %d, want 304", got)
		}
	})
}

func TestFSByteRangeWithCompression(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)
	h := (&FS{
		FS:              fstest.MapFS{"file.txt": {Data: bytes.Repeat([]byte("0123456789"), 100)}},
		Compress:        true,
		AcceptByteRange: true,
		CleanStop:       stop,
	}).NewRequestHandler()

	// A range still selects the original file when a gzip copy is cached.
	full := fsRootTestGet(t, h, "/file.txt", "gzip", "")
	if full.status != StatusOK || full.contentEncoding != "gzip" {
		t.Fatalf("full response: status %d, encoding %q", full.status, full.contentEncoding)
	}
	partial := fsRootTestGet(t, h, "/file.txt", "gzip", "bytes=2-4")
	if partial.status != StatusPartialContent || partial.contentEncoding != "" || partial.body != "234" {
		t.Fatalf("range response: status %d, encoding %q, body %q", partial.status, partial.contentEncoding, partial.body)
	}
}

func TestFSByteRangeMethods(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	body := []byte("0123456789")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		Root:            dir,
		AcceptByteRange: true,
		CleanStop:       stop,
	}
	h := fs.NewRequestHandler()

	// Range is ignored for methods other than GET and HEAD.
	for _, tc := range []struct {
		method         string
		expectedStatus int
	}{
		{MethodGet, StatusPartialContent},
		{MethodHead, StatusPartialContent},
		{MethodPost, StatusOK},
		{MethodPut, StatusOK},
		{MethodDelete, StatusOK},
	} {
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, nil)
		ctx.Request.Header.SetMethod(tc.method)
		ctx.Request.SetRequestURI("/file.txt")
		ctx.Request.Header.Set(HeaderRange, "bytes=2-4")
		h(&ctx)

		isHead := tc.method == MethodHead
		resp := readResponseFromCtx(t, &ctx, isHead)
		if resp.StatusCode() != tc.expectedStatus {
			t.Fatalf("%s: unexpected status code: %d. Expecting %d", tc.method, resp.StatusCode(), tc.expectedStatus)
		}
		expectedBody := body
		if tc.expectedStatus == StatusPartialContent {
			expectedBody = body[2:5]
		} else if cr := resp.Header.Peek(HeaderContentRange); len(cr) > 0 {
			t.Fatalf("%s: unexpected Content-Range: %q", tc.method, cr)
		}
		if isHead {
			if resp.Header.ContentLength() != len(expectedBody) {
				t.Fatalf("%s: unexpected Content-Length: %d. Expecting %d", tc.method, resp.Header.ContentLength(), len(expectedBody))
			}
		} else if !bytes.Equal(resp.Body(), expectedBody) {
			t.Fatalf("%s: unexpected body: %q. Expecting %q", tc.method, resp.Body(), expectedBody)
		}
	}
}

func testFSByteRange(t *testing.T, h RequestHandler, filePath string) {
	t.Helper()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, nil)

	expectedBody, err := getFileContents(filePath)
	if err != nil {
		t.Fatalf("cannot read file %q: %v", filePath, err)
	}

	fileSize := len(expectedBody)
	startPos := rand.Intn(fileSize)
	endPos := rand.Intn(fileSize)
	if endPos < startPos {
		startPos, endPos = endPos, startPos
	}

	ctx.Request.SetRequestURI(filePath)
	ctx.Request.Header.SetByteRange(startPos, endPos)
	h(&ctx)

	var resp Response
	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v. filePath=%q", err, filePath)
	}
	if resp.StatusCode() != StatusPartialContent {
		t.Fatalf("unexpected status code: %d. Expecting %d. filePath=%q", resp.StatusCode(), StatusPartialContent, filePath)
	}
	cr := resp.Header.Peek(HeaderContentRange)

	expectedCR := fmt.Sprintf("bytes %d-%d/%d", startPos, endPos, fileSize)
	if string(cr) != expectedCR {
		t.Fatalf("unexpected content-range %q. Expecting %q. filePath=%q", cr, expectedCR, filePath)
	}
	body := resp.Body()
	bodySize := endPos - startPos + 1
	if len(body) != bodySize {
		t.Fatalf("unexpected body size %d. Expecting %d. filePath=%q, startPos=%d, endPos=%d",
			len(body), bodySize, filePath, startPos, endPos)
	}

	expectedBody = expectedBody[startPos : endPos+1]
	if !bytes.Equal(body, expectedBody) {
		t.Fatalf("unexpected body %q. Expecting %q. filePath=%q, startPos=%d, endPos=%d",
			body, expectedBody, filePath, startPos, endPos)
	}
}

func getFileContents(path string) ([]byte, error) {
	path = "." + path
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func TestParseByteRangeSuccess(t *testing.T) {
	t.Parallel()

	testParseByteRangeSuccess(t, "bytes=0-0", 1, 0, 0)
	testParseByteRangeSuccess(t, "BYTES=-3", 10, 7, 9)
	testParseByteRangeSuccess(t, "bytes=1234-6789", 6790, 1234, 6789)

	testParseByteRangeSuccess(t, "bytes=123-", 456, 123, 455)
	testParseByteRangeSuccess(t, "bytes=-1", 1, 0, 0)
	testParseByteRangeSuccess(t, "bytes=-123", 456, 333, 455)

	// End position exceeding content-length. It should be updated to content-length-1.
	// See https://www.w3.org/Protocols/rfc2616/rfc2616-sec14.html#sec14.35
	testParseByteRangeSuccess(t, "bytes=1-2345", 234, 1, 233)
	testParseByteRangeSuccess(t, "bytes=0-2345", 2345, 0, 2344)

	// Start position overflow. Whole range must be returned.
	// See https://www.w3.org/Protocols/rfc2616/rfc2616-sec14.html#sec14.35
	testParseByteRangeSuccess(t, "bytes=-567", 56, 0, 55)
}

func testParseByteRangeSuccess(t *testing.T, v string, contentLength, startPos, endPos int) {
	t.Helper()

	startPos1, endPos1, err := ParseByteRange([]byte(v), contentLength)
	if err != nil {
		t.Fatalf("unexpected error: %v. v=%q, contentLength=%d", err, v, contentLength)
	}
	if startPos1 != startPos {
		t.Fatalf("unexpected startPos=%d. Expecting %d. v=%q, contentLength=%d", startPos1, startPos, v, contentLength)
	}
	if endPos1 != endPos {
		t.Fatalf("unexpected endPos=%d. Expecting %d. v=%q, contentLength=%d", endPos1, endPos, v, contentLength)
	}
}

func TestParseByteRangeError(t *testing.T) {
	t.Parallel()

	// invalid value
	testParseByteRangeError(t, "asdfasdfas", 1234)

	// invalid units
	testParseByteRangeError(t, "foobar=1-34", 600)

	// missing '-'
	testParseByteRangeError(t, "bytes=1234", 1235)

	// non-numeric range
	testParseByteRangeError(t, "bytes=foobar", 123)
	testParseByteRangeError(t, "bytes=1-foobar", 123)
	testParseByteRangeError(t, "bytes=df-344", 545)

	// multiple byte ranges
	testParseByteRangeError(t, "bytes=1-2,4-6", 123)

	// byte range exceeding contentLength
	testParseByteRangeError(t, "bytes=123-", 12)

	// suffix byte range for empty content
	testParseByteRangeError(t, "bytes=-5", 0)

	// zero-length suffix byte range
	testParseByteRangeError(t, "bytes=-0", 10)

	// startPos exceeding endPos
	testParseByteRangeError(t, "bytes=123-34", 1234)
}

func testParseByteRangeError(t *testing.T, v string, contentLength int) {
	t.Helper()

	_, _, err := ParseByteRange([]byte(v), contentLength)
	if err == nil {
		t.Fatalf("expecting error when parsing byte range %q", v)
	}
}

func TestFSCompressConcurrent(t *testing.T) {
	// Don't run this test on Windows, the Windows GitHub actions are too slow and timeout too often.
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	// This test can't run parallel as files in / might be changed by other tests.
	stop := make(chan struct{})
	defer close(stop)

	runFSCompressConcurrent(t, &FS{
		Root:               ".",
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	})
}

func TestFSCompressConcurrentSkipCache(t *testing.T) {
	// Don't run this test on Windows, the Windows GitHub actions are too slow and timeout too often.
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	// This test can't run parallel as files in / might be changed by other tests.
	stop := make(chan struct{})
	defer close(stop)

	runFSCompressConcurrent(t, &FS{
		Root:               ".",
		GenerateIndexPages: true,
		SkipCache:          true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	})
}

func runFSCompressConcurrent(t *testing.T, fs *FS) {
	t.Helper()

	h := fs.NewRequestHandler()

	concurrency := 4
	ch := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			for range 5 {
				testFSCompress(t, h, "/fs.go")
				testFSCompress(t, h, "/examples/")
				testFSCompress(t, h, "/README.md")
			}
			ch <- struct{}{}
		}()
	}

	for range concurrency {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second * 2)):
			t.Fatalf("timeout")
		}
	}
}

func TestFSCompressSingleThread(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	stop := make(chan struct{})
	defer close(stop)

	runFSCompressSingleThread(t, &FS{
		Root:               ".",
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	})
}

func TestFSCompressSingleThreadSkipCache(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	stop := make(chan struct{})
	defer close(stop)

	runFSCompressSingleThread(t, &FS{
		Root:               ".",
		GenerateIndexPages: true,
		SkipCache:          true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	})
}

func TestFSDirIndexLinks(t *testing.T) {
	t.Parallel()

	// '#', '?' and '%' are ordinary characters in a file name. Left as they
	// are in a link, they start a fragment, a query or an escape.
	files := map[string]string{
		"Track #1.txt":             "track",
		"100%.txt":                 "percent",
		"a%41.txt":                 "escape",
		"C# notes/x.txt":           "nested",
		"C# notes/50% off/y z.txt": "deeper",
	}
	if runtime.GOOS != "windows" {
		files["what?.txt"] = "query"
	}
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := (&FS{Root: dir, GenerateIndexPages: true}).NewRequestHandler()

	get := func(uri string) string {
		t.Helper()

		var ctx RequestCtx
		ctx.Init(&Request{}, nil, TestLogger{t})
		ctx.Request.SetRequestURI(uri)
		h(&ctx)
		resp := readResponseFromCtx(t, &ctx, false)
		if resp.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code %d for %q. Expecting %d", resp.StatusCode(), uri, StatusOK)
		}
		return string(resp.Body())
	}
	// link returns where the link with the given text on the index page at uri leads.
	link := func(uri, text string) string {
		t.Helper()

		page := get(uri)
		end := strings.Index(page, `">`+html.EscapeString(text)+"</a>")
		start := strings.LastIndex(page[:max(end, 0)], `<a href="`)
		if end < 0 || start < 0 {
			t.Fatalf("cannot find the link %q on the index page at %q: %q", text, uri, page)
		}
		href, _, _ := strings.Cut(page[start+len(`<a href="`):end], `"`)
		return html.UnescapeString(href)
	}

	// Every file is reached by following the links from the root exactly
	// as they are, without a redirect on the way.
	for name, body := range files {
		uri := "/"
		for segment := range strings.SplitSeq(name, "/") {
			uri = link(uri, segment)
		}
		if got := get(uri); got != body {
			t.Fatalf("unexpected body %q behind the links to %q, which end at %q. Expecting %q", got, name, uri, body)
		}
	}

	// The link to the parent leads one directory up.
	if href := link("/C%23%20notes/50%25%20off/", ".."); href != "/C%23%20notes/" {
		t.Fatalf("unexpected parent link %q. Expecting %q", href, "/C%23%20notes/")
	}
	if href := link("/C%23%20notes/", ".."); href != "/" {
		t.Fatalf("unexpected parent link %q. Expecting %q", href, "/")
	}
}

func TestFSCompressTmpFileSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs extra privileges on Windows")
	}

	dir := t.TempDir()
	served := filepath.Join(dir, "index.html")
	if err := os.WriteFile(served, bytes.Repeat([]byte("compressible-data-"), 1000), 0o644); err != nil {
		t.Fatal(err)
	}

	victimDir := t.TempDir()
	victim := filepath.Join(victimDir, "victim.txt")
	const original = "victim-original-content"
	if err := os.WriteFile(victim, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	// Plant a symlink at the temp path the compressor is about to write.
	if err := os.Symlink(victim, served+".fasthttp.gz.tmp"); err != nil {
		t.Fatal(err)
	}

	h := (&FS{Root: dir, Compress: true}).NewRequestHandler()

	var ctx RequestCtx
	var req Request
	req.SetRequestURI("/index.html")
	req.Header.SetMethod(MethodGet)
	req.Header.Set(HeaderAcceptEncoding, "gzip")
	ctx.Init(&req, nil, nil)
	h(&ctx)

	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("victim file was overwritten through the temp-path symlink: %q", got)
	}
}

func TestFileLockRefCountUsesPathLock(t *testing.T) {
	path := "/tmp/" + t.Name()
	otherPath := path + "-other"
	t.Cleanup(func() {
		filesLockMu.Lock()
		delete(filesLockMap, path)
		delete(filesLockMap, otherPath)
		filesLockMu.Unlock()
	})

	firstLock := acquireFileLock(path)
	secondLock := acquireFileLock(path)
	if firstLock != secondLock {
		t.Fatalf("same path must return same lock")
	}

	otherLock := acquireFileLock(otherPath)
	if firstLock == otherLock {
		t.Fatalf("different paths must not share locks")
	}

	releaseFileLock(path, firstLock)
	filesLockMu.Lock()
	remainingRefs := 0
	if lock := filesLockMap[path]; lock != nil {
		remainingRefs = lock.refs
	}
	filesLockMu.Unlock()
	if remainingRefs != 1 {
		t.Fatalf("unexpected remaining refs %d. Expecting 1", remainingRefs)
	}

	releaseFileLock(path, secondLock)
	filesLockMu.Lock()
	_, ok := filesLockMap[path]
	filesLockMu.Unlock()
	if ok {
		t.Fatalf("lock was not removed")
	}

	releaseFileLock(otherPath, otherLock)
	filesLockMu.Lock()
	_, ok = filesLockMap[otherPath]
	filesLockMu.Unlock()
	if ok {
		t.Fatalf("other lock was not removed")
	}
}

func TestFileLockWaiterKeepsEntry(t *testing.T) {
	path := "/tmp/" + t.Name()
	t.Cleanup(func() {
		filesLockMu.Lock()
		delete(filesLockMap, path)
		filesLockMu.Unlock()
	})

	firstLock := acquireFileLock(path)
	firstLock.mu.Lock()
	waiterReady := make(chan *fileLock, 1)
	waiterDone := make(chan struct{})
	go func() {
		waitingLock := acquireFileLock(path)
		waiterReady <- waitingLock
		waitingLock.mu.Lock()
		defer close(waiterDone)
		defer releaseFileLock(path, waitingLock)
		defer waitingLock.mu.Unlock()
	}()

	waitingLock := <-waiterReady
	filesLockMu.Lock()
	currentLock := filesLockMap[path]
	currentRefs := 0
	if currentLock != nil {
		currentRefs = currentLock.refs
	}
	filesLockMu.Unlock()
	if waitingLock != firstLock {
		t.Errorf("waiter used different lock")
	}
	if currentLock != firstLock {
		t.Errorf("map entry changed while lock had a waiter")
	}
	if currentRefs != 2 {
		t.Errorf("unexpected refs %d. Expecting 2", currentRefs)
	}

	firstLock.mu.Unlock()
	releaseFileLock(path, firstLock)
	<-waiterDone

	filesLockMu.Lock()
	_, ok := filesLockMap[path]
	filesLockMu.Unlock()
	if ok {
		t.Fatalf("lock was not removed")
	}
}

func runFSCompressSingleThread(t *testing.T, fs *FS) {
	t.Helper()

	h := fs.NewRequestHandler()

	testFSCompress(t, h, "/fs.go")
	testFSCompress(t, h, "/")
	testFSCompress(t, h, "/README.md")
}

// errReadFile is an fs.File whose Read always fails, used to force the
// compression step in compressFileNolock to return an error.
type errReadFile struct {
	fi iofs.FileInfo
}

func (f *errReadFile) Stat() (iofs.FileInfo, error) { return f.fi, nil }
func (f *errReadFile) Read([]byte) (int, error)     { return 0, errors.New("forced read error") }
func (f *errReadFile) Close() error                 { return nil }

func TestFSCompressFileRoot(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "index.html")
	body := strings.Repeat("<p>hello</p>", 200)
	if err := os.WriteFile(root, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	h := (&FS{Root: root, Compress: true, SkipCache: true}).NewRequestHandler()
	for _, encoding := range []string{"", "gzip", "gzip"} {
		resp := fsRootTestGet(t, h, "/", encoding, "")
		if resp.status != StatusOK || resp.contentEncoding != encoding {
			t.Fatalf("encoding %q: status=%d content-encoding=%q", encoding, resp.status, resp.contentEncoding)
		}
		got := []byte(resp.body)
		if encoding == "gzip" {
			var err error
			got, err = AppendGunzipBytes(nil, got)
			if err != nil {
				t.Fatal(err)
			}
		}
		if string(got) != body {
			t.Fatal("response body differs from the root file")
		}
	}
}

func TestFSCompressTmpFileRemovedOnError(t *testing.T) {
	t.Parallel()

	// Use this test file as the source for a valid fs.FileInfo.
	fi, err := os.Stat("fs_test.go")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	h := &fsHandler{}
	for _, confined := range []bool{false, true} {
		dir := t.TempDir()
		cache := osRoot{}
		if confined {
			cache = newOSRoot(dir, false)
		}
		compressedFilePath := filepath.Join(dir, "out.gz")

		_, err = h.compressFileNolock(
			cache, &errReadFile{fi: fi}, fi, "fs_test.go", compressedFilePath, "gzip")
		if err == nil {
			t.Fatalf("expecting error when compression fails")
		}

		// The temporary file has a random name, so nothing may be left.
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("confined=%v: temporary file %q must be removed on compression error", confined, entries[0].Name())
		}

		// The original is served if a stale copy can't be replaced.
		if err := os.WriteFile(compressedFilePath, AppendGzipBytes(nil, []byte("stale")), 0o600); err != nil {
			t.Fatal(err)
		}
		old := fi.ModTime().Add(-time.Hour)
		if err := os.Chtimes(compressedFilePath, old, old); err != nil {
			t.Fatal(err)
		}
		_, err = h.compressFileNolock(
			cache, &errReadFile{fi: fi}, fi, "fs_test.go", compressedFilePath, "gzip")
		if err != errNoCreatePermission {
			t.Fatalf("confined=%v: got error %v, want %v", confined, err, errNoCreatePermission)
		}
	}
}

// TestFSCompressLongFileName checks that the temporary file for a compressed
// copy doesn't shorten the file names FS can compress: every file whose
// compressed copy has a valid name gets compressed.
func TestFSCompressLongFileName(t *testing.T) {
	t.Parallel()

	compressible := bytes.Repeat([]byte("compressible-data-"), 1000)
	// A 225-byte name, and the longest name whose compressed copies, with
	// suffixes of up to 13 bytes, fit in the 255-byte name limit of common
	// filesystems.
	names := []string{strings.Repeat("a", 221) + ".txt", strings.Repeat("b", 238) + ".txt"}
	encodings := []struct{ encoding, suffix string }{
		{encoding: "gzip", suffix: ".fasthttp.gz"},
		{encoding: "br", suffix: ".fasthttp.br"},
		{encoding: "zstd", suffix: ".fasthttp.zst"},
	}
	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		root := t.TempDir()
		for _, name := range names {
			fsRootTestWriteFiles(t, root, map[string][]byte{name: compressible})
		}
		h := (&FS{
			Root:                     root,
			Compress:                 true,
			CompressBrotli:           true,
			CompressZstd:             true,
			SkipCache:                true,
			AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
		}).NewRequestHandler()

		for _, name := range names {
			for _, enc := range encodings {
				resp := fsRootTestGet(t, h, "/"+name, enc.encoding, "")
				if resp.status != StatusOK || resp.contentEncoding != enc.encoding {
					t.Errorf("AllowSymlinksOutsideRoot=%v, %d-byte name, %s: status=%d encoding=%q body=%q",
						allowSymlinksOutsideRoot, len(name), enc.encoding, resp.status, resp.contentEncoding, resp.body)
					continue
				}
				var body []byte
				var err error
				switch enc.encoding {
				case "gzip":
					body, err = AppendGunzipBytes(nil, []byte(resp.body))
				case "br":
					body, err = AppendUnbrotliBytes(nil, []byte(resp.body))
				case "zstd":
					body, err = AppendUnzstdBytes(nil, []byte(resp.body))
				}
				if err != nil || !bytes.Equal(body, compressible) {
					t.Errorf("AllowSymlinksOutsideRoot=%v, %d-byte name, %s: body doesn't decode to the file: %v",
						allowSymlinksOutsideRoot, len(name), enc.encoding, err)
				}
				if _, err := os.Stat(filepath.Join(root, name+enc.suffix)); err != nil {
					t.Errorf("AllowSymlinksOutsideRoot=%v, %d-byte name, %s: compressed file wasn't written: %v",
						allowSymlinksOutsideRoot, len(name), enc.encoding, err)
				}
			}
		}

		// Only the files and their compressed copies are left.
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if want := len(names) * (1 + len(encodings)); len(entries) != want {
			got := make([]string, 0, len(entries))
			for _, e := range entries {
				got = append(got, e.Name())
			}
			t.Errorf("AllowSymlinksOutsideRoot=%v: %d files in Root, want %d: %q",
				allowSymlinksOutsideRoot, len(entries), want, got)
		}
	}
}

// TestFSCompressTooLongFileName checks that a file is served uncompressed if
// its name is valid but the name of its compressed copy would be too long.
func TestFSCompressTooLongFileName(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a different error for a name that is too long")
	}

	// Names of 255 and 254 bytes. Common filesystems allow 255 bytes, but
	// macOS counts characters, so the second name isn't too long there.
	names := []string{strings.Repeat("a", 251) + ".txt"}
	if runtime.GOOS != "darwin" {
		names = append(names, strings.Repeat("ф", 125)+".txt")
	}
	body := bytes.Repeat([]byte("compressible-data-"), 1000)
	root := t.TempDir()
	fsRootTestWriteFiles(t, root, map[string][]byte{"dir/" + names[0]: body})
	for _, name := range names {
		fsRootTestWriteFiles(t, root, map[string][]byte{name: body})
	}

	for name, fs := range map[string]*FS{
		"Root":                     {Root: root},
		"AllowSymlinksOutsideRoot": {Root: root, AllowSymlinksOutsideRoot: true},
		"CompressRoot":             {Root: root, CompressRoot: t.TempDir()},
		"DirFS":                    {FS: os.DirFS(root)},
	} {
		fs.IndexNames = names[:1]
		fs.Compress = true
		fs.CompressBrotli = true
		fs.CompressZstd = true
		h := fs.NewRequestHandler()

		// The last path is a directory with an index file.
		for _, path := range slices.Concat(names, []string{"dir/"}) {
			for _, encoding := range []string{"gzip", "br", "zstd"} {
				resp := fsRootTestGet(t, h, "/"+path, encoding, "")
				if resp.status != StatusOK || resp.contentEncoding != "" {
					t.Errorf("%s, %.8q, %s: status=%d content-encoding=%q",
						name, path, encoding, resp.status, resp.contentEncoding)
				} else if resp.body != string(body) {
					t.Errorf("%s, %.8q, %s: response body differs from the file", name, path, encoding)
				}
			}
		}
	}
}

func testFSCompress(t *testing.T, h RequestHandler, filePath string) {
	t.Helper()

	// File locking is flaky on Windows.
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, nil)

	var resp Response

	// get uncompressed
	ctx.Request.SetRequestURI(filePath)
	h(&ctx)

	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}

	ce := resp.Header.ContentEncoding()
	if len(ce) > 0 {
		t.Fatalf("unexpected 'Content-Encoding': %q. Expecting \"\"", string(ce))
	}

	vary := resp.Header.PeekBytes(strVary)
	if len(vary) > 0 {
		t.Fatalf("unexpected 'Vary': %q. Expecting \"\"", string(vary))
	}

	expectedBody := bytes.Clone(resp.Body())

	// should prefer brotli over zstd, gzip and ignore unknown encoding
	ctx.Request.Reset()
	ctx.Request.SetRequestURI(filePath)
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, zstd, br, wompwomp")
	h(&ctx)

	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v. filePath=%q", err, filePath)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d. filePath=%q", resp.StatusCode(), StatusOK, filePath)
	}

	ce = resp.Header.ContentEncoding()
	if string(ce) != "br" {
		t.Fatalf("unexpected 'Content-Encoding': %q. Expecting %q. filePath=%q", string(ce), "br", filePath)
	}

	vary = resp.Header.PeekBytes(strVary)
	if !bytes.Equal(vary, strAcceptEncoding) {
		t.Fatalf("unexpected 'Vary': %q. Expecting %q", string(vary), HeaderAcceptEncoding)
	}

	body, err := resp.BodyUnbrotli()
	if err != nil {
		t.Fatalf("unexpected error on unbrotli response body: %v. filePath=%q", err, filePath)
	}
	if !bytes.Equal(body, expectedBody) {
		t.Fatalf("unexpected body: len=%d. Expecting len=%d. filePath=%q", len(body), len(expectedBody), filePath)
	}

	// should prefer zstd over gzip and ignore unknown encoding
	ctx.Request.Reset()
	ctx.Request.SetRequestURI(filePath)
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, zstd, wompwomp")
	h(&ctx)

	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err = resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v. filePath=%q", err, filePath)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d. filePath=%q", resp.StatusCode(), StatusOK, filePath)
	}

	ce = resp.Header.ContentEncoding()
	if string(ce) != "zstd" {
		t.Fatalf("unexpected 'Content-Encoding': %q. Expecting %q. filePath=%q", string(ce), "zstd", filePath)
	}

	vary = resp.Header.PeekBytes(strVary)
	if !bytes.Equal(vary, strAcceptEncoding) {
		t.Fatalf("unexpected 'Vary': %q. Expecting %q", string(vary), HeaderAcceptEncoding)
	}

	body, err = resp.BodyUnzstd()
	if err != nil {
		t.Fatalf("unexpected error on unzstd response body: %v. filePath=%q", err, filePath)
	}
	if !bytes.Equal(body, expectedBody) {
		t.Fatalf("unexpected body: len=%d. Expecting len=%d. filePath=%q", len(body), len(expectedBody), filePath)
	}

	// should prefer gzip and ignore unknown encoding
	ctx.Request.Reset()
	ctx.Request.SetRequestURI(filePath)
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, wompwomp")
	h(&ctx)

	s = ctx.Response.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err = resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v. filePath=%q", err, filePath)
	}
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d. filePath=%q", resp.StatusCode(), StatusOK, filePath)
	}

	ce = resp.Header.ContentEncoding()
	if string(ce) != "gzip" {
		t.Fatalf("unexpected 'Content-Encoding': %q. Expecting %q. filePath=%q", string(ce), "gzip", filePath)
	}

	vary = resp.Header.PeekBytes(strVary)
	if !bytes.Equal(vary, strAcceptEncoding) {
		t.Fatalf("unexpected 'Vary': %q. Expecting %q", string(vary), HeaderAcceptEncoding)
	}

	body, err = resp.BodyGunzip()
	if err != nil {
		t.Fatalf("unexpected error on gunzip response body: %v. filePath=%q", err, filePath)
	}
	if !bytes.Equal(body, expectedBody) {
		t.Fatalf("unexpected body: len=%d. Expecting len=%d. filePath=%q", len(body), len(expectedBody), filePath)
	}
}

func TestFSHandlerSingleThread(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	requestHandler := FSHandler(".", 0)

	f, err := os.Open(".")
	if err != nil {
		t.Fatalf("cannot open cwd: %v", err)
	}

	filenames, err := f.Readdirnames(0)
	f.Close()
	if err != nil {
		t.Fatalf("cannot read dirnames in cwd: %v", err)
	}
	sort.Strings(filenames)

	for range 3 {
		fsHandlerTest(t, requestHandler, filenames)
	}
}

func TestFSHandlerConcurrent(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	requestHandler := FSHandler(".", 0)

	f, err := os.Open(".")
	if err != nil {
		t.Fatalf("cannot open cwd: %v", err)
	}

	filenames, err := f.Readdirnames(0)
	f.Close()
	if err != nil {
		t.Fatalf("cannot read dirnames in cwd: %v", err)
	}
	sort.Strings(filenames)

	concurrency := 10
	ch := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			for range 3 {
				fsHandlerTest(t, requestHandler, filenames)
			}
			ch <- struct{}{}
		}()
	}

	for range concurrency {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}
}

func fsHandlerTest(t *testing.T, requestHandler RequestHandler, filenames []string) {
	var ctx RequestCtx
	var req Request
	ctx.Init(&req, nil, defaultLogger)
	ctx.Request.Header.SetHost("foobar.com")

	filesTested := 0
	for _, name := range filenames {
		f, err := os.Open(name)
		if err != nil {
			t.Fatalf("cannot open file %q: %v", name, err)
		}
		stat, err := f.Stat()
		if err != nil {
			t.Fatalf("cannot get file stat %q: %v", name, err)
		}
		if stat.IsDir() {
			f.Close()
			continue
		}
		data, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			t.Fatalf("cannot read file contents %q: %v", name, err)
		}

		ctx.URI().Update(name)
		requestHandler(&ctx)
		if ctx.Response.bodyStream == nil {
			t.Fatalf("response body stream must be non-empty")
		}
		body, err := io.ReadAll(ctx.Response.bodyStream)
		if err != nil {
			t.Fatalf("error when reading response body stream: %v", err)
		}
		if !bytes.Equal(body, data) {
			t.Fatalf("unexpected body returned: %q. Expecting %q", body, data)
		}
		filesTested++
		if filesTested >= 10 {
			break
		}
	}

	// verify index page generation
	ctx.URI().Update("/")
	requestHandler(&ctx)
	if ctx.Response.bodyStream == nil {
		t.Fatalf("response body stream must be non-empty")
	}
	body, err := io.ReadAll(ctx.Response.bodyStream)
	if err != nil {
		t.Fatalf("error when reading response body stream: %v", err)
	}
	if len(body) == 0 {
		t.Fatalf("index page must be non-empty")
	}
}

func TestStripPathSlashes(t *testing.T) {
	t.Parallel()

	testStripPathSlashes(t, "", 0, "")
	testStripPathSlashes(t, "", 10, "")
	testStripPathSlashes(t, "/", 1, "")
	testStripPathSlashes(t, "/", 10, "")
	testStripPathSlashes(t, "/foo/bar/baz", 0, "/foo/bar/baz")
	testStripPathSlashes(t, "/foo/bar/baz", 1, "/bar/baz")
	testStripPathSlashes(t, "/foo/bar/baz", 2, "/baz")
	testStripPathSlashes(t, "/foo/bar/baz", 3, "")
	testStripPathSlashes(t, "/foo/bar/baz", 10, "")
}

func testStripPathSlashes(t *testing.T, path string, stripSlashes int, expectedPath string) {
	t.Helper()

	s := stripLeadingSlashes([]byte(path), stripSlashes)
	if string(s) != expectedPath {
		t.Fatalf("unexpected path after stripping %q with stripSlashes=%d: %q. Expecting %q", path, stripSlashes, s, expectedPath)
	}
}

func TestFileExtension(t *testing.T) {
	t.Parallel()

	testFileExtension(t, "foo.bar", false, "zzz", ".bar")
	testFileExtension(t, "foobar", false, "zzz", "")
	testFileExtension(t, "foo.bar.baz", false, "zzz", ".baz")
	testFileExtension(t, "", false, "zzz", "")
	testFileExtension(t, "/a/b/c.d/efg.jpg", false, ".zzz", ".jpg")

	testFileExtension(t, "foo.bar", true, ".zzz", ".bar")
	testFileExtension(t, "foobar.zzz", true, ".zzz", "")
	testFileExtension(t, "foo.bar.baz.fasthttp.gz", true, ".fasthttp.gz", ".baz")
	testFileExtension(t, "", true, ".zzz", "")
	testFileExtension(t, "/a/b/c.d/efg.jpg.xxx", true, ".xxx", ".jpg")
}

func testFileExtension(t *testing.T, path string, compressed bool, compressedFileSuffix, expectedExt string) {
	t.Helper()

	ext := fileExtension(path, compressed, compressedFileSuffix)
	if ext != expectedExt {
		t.Fatalf("unexpected file extension for file %q: %q. Expecting %q", path, ext, expectedExt)
	}
}

func TestServeFileContentType(t *testing.T) {
	// This test can't run parallel as files in / might be changed by other tests.

	var ctx RequestCtx
	var req Request
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://foobar.com/baz")
	ctx.Init(&req, nil, nil)

	ServeFile(&ctx, "testdata/test.png")

	var resp Response
	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := []byte("image/png")
	if !bytes.Equal(resp.Header.ContentType(), expected) {
		t.Fatalf("Unexpected Content-Type, expected: %q got %q", expected, resp.Header.ContentType())
	}
}

func TestFSDirectoryRedirect(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, name := range []string{"docs/C# notes", "example.com/docs", "other.example/docs"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(name)), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name        string
		pathRewrite PathRewriteFunc
		handler     func(ctx *RequestCtx)
		uri         string
		location    string
	}{
		{name: "plain", uri: "/docs", location: "http://example.com/docs/"},
		{name: "query string", uri: "/docs?a=b&c", location: "http://example.com/docs/?a=b&c"},
		{name: "fragment", uri: "/docs#top", location: "http://example.com/docs/"},
		{name: "escaped name", uri: "/docs/C%23%20notes", location: "http://example.com/docs/C%23%20notes/"},
		{name: "not normalized", uri: "/docs//./C%23%20notes", location: "http://example.com/docs/C%23%20notes/"},
		// A path, not the host to redirect to.
		{name: "two leading slashes", uri: "//other.example/docs", location: "http://example.com/other.example/docs/"},
		{
			name:        "stripped slashes",
			pathRewrite: NewPathSlashesStripper(1),
			uri:         "/static/docs",
			location:    "http://example.com/static/docs/",
		},
		{
			name:        "absolute form",
			pathRewrite: NewPathSlashesStripper(1),
			uri:         "http://example.com/static/docs?sort=name",
			location:    "http://example.com/static/docs/?sort=name",
		},
		// A handler before FS may change the path. The redirect goes to the
		// changed path: the original one may lead nowhere with a slash.
		{
			name: "path set by a handler",
			handler: func(ctx *RequestCtx) {
				if string(ctx.Path()) == "/latest" {
					ctx.URI().SetPath("/docs")
				}
			},
			uri:      "/latest?a=b",
			location: "http://example.com/docs/?a=b",
		},
		// The query goes out as the handlers before FS left it.
		{
			name:     "query args changed by a handler",
			handler:  changeQueryArgs,
			uri:      "/docs?token=secret&sort=old",
			location: "http://example.com/docs/?sort=new",
		},
		{
			name:        "query args changed, stripped slashes",
			handler:     changeQueryArgs,
			pathRewrite: NewPathSlashesStripper(1),
			uri:         "/static/docs?token=secret&sort=old",
			location:    "http://example.com/static/docs/?sort=new",
		},
		// What PathRewrite puts into ctx.URI() is not for the client.
		{
			name:        "query set by PathRewrite",
			pathRewrite: setInternalQuery,
			uri:         "/docs",
			location:    "http://example.com/docs/",
		},
		{
			name:        "query replaced by PathRewrite",
			pathRewrite: setInternalQuery,
			uri:         "/docs?sort=old",
			location:    "http://example.com/docs/?sort=old",
		},
		{
			name:        "query args changed, query replaced by PathRewrite",
			handler:     changeQueryArgs,
			pathRewrite: setInternalQuery,
			uri:         "/docs?token=secret&sort=old",
			location:    "http://example.com/docs/?sort=new",
		},
		// PathRewrite may point ctx.URI() to another host.
		{
			name:        "host set by PathRewrite",
			pathRewrite: setInternalHost,
			uri:         "https://public.example/static/docs?token=secret",
			location:    "https://public.example/static/docs/?token=secret",
		},
		{
			name:        "stripped prefix",
			pathRewrite: NewPathPrefixStripper(len("/static")),
			uri:         "/static/docs/C%23%20notes?a=b",
			location:    "http://example.com/static/docs/C%23%20notes/?a=b",
		},
		{
			name:        "virtual host",
			pathRewrite: NewVHostPathRewriter(0),
			uri:         "/docs",
			location:    "http://example.com/docs/",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsHandler := (&FS{Root: dir, GenerateIndexPages: true, PathRewrite: tt.pathRewrite}).NewRequestHandler()
			h := func(ctx *RequestCtx) {
				if tt.handler != nil {
					tt.handler(ctx)
				}
				fsHandler(ctx)
			}

			var ctx RequestCtx
			var req Request
			req.Header.SetHost("example.com")
			req.SetRequestURI(tt.uri)
			ctx.Init(&req, nil, TestLogger{t})
			h(&ctx)
			if ctx.Response.StatusCode() != StatusFound {
				t.Fatalf("unexpected status code %d. Expecting %d", ctx.Response.StatusCode(), StatusFound)
			}
			location := string(ctx.Response.Header.Peek(HeaderLocation))
			if location != tt.location {
				t.Fatalf("unexpected Location %q. Expecting %q", location, tt.location)
			}

			// The redirect leads to the index page of the directory.
			ctx.Request.Reset()
			ctx.Response.Reset()
			ctx.Request.SetRequestURI(location)
			h(&ctx)
			if ctx.Response.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d for %q. Expecting %d", ctx.Response.StatusCode(), location, StatusOK)
			}

			// A cached index must redirect to the same public URI even when
			// PathRewrite changes the host, path or query.
			ctx.Response.Reset()
			ctx.Init(&req, nil, TestLogger{t})
			h(&ctx)
			if got := string(ctx.Response.Header.Peek(HeaderLocation)); ctx.Response.StatusCode() != StatusFound || got != tt.location {
				t.Fatalf("cached directory: got %d %q, want %d %q", ctx.Response.StatusCode(), got, StatusFound, tt.location)
			}
		})
	}
}

// A PathRewrite may take off the trailing slash the client sent. FS must
// not redirect then: the path it would redirect to is not the client's.
func TestFSDirectoryTrimmedSlash(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, name := range []string{".attacker.example", "docs"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"docs/index.html", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte("docs"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	opened := &countingFS{FS: os.DirFS(dir)}
	h := (&FS{
		FS:                 opened,
		AllowEmptyRoot:     true,
		GenerateIndexPages: true,
		IndexNames:         []string{"index.html"},
		PathRewrite: func(ctx *RequestCtx) []byte {
			return bytes.Trim(ctx.Path(), "/")
		},
	}).NewRequestHandler()

	get := func(uri string) *Response {
		var ctx RequestCtx
		var req Request
		req.SetRequestURI(uri)
		ctx.Init(&req, nil, TestLogger{t})
		h(&ctx)
		var resp Response
		ctx.Response.CopyTo(&resp)
		return &resp
	}

	// Twice: the second answer may come from the cache.
	for range 2 {
		for _, uri := range []string{
			"http://public.example/.attacker.example/?token=secret",
			"http://public.example/docs/?token=secret",
			// Cached under the slash as well, but a file: no redirect without it.
			"http://public.example/notes.txt/",
			"http://public.example/notes.txt",
		} {
			resp := get(uri)
			if resp.StatusCode() != StatusOK {
				t.Fatalf("%s: unexpected status code %d, Location %q. Expecting %d",
					uri, resp.StatusCode(), resp.Header.Peek(HeaderLocation), StatusOK)
			}
		}
		// Without the slash the client still gets the redirect.
		resp := get("http://public.example/docs?token=secret")
		if resp.StatusCode() != StatusFound {
			t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusFound)
		}
		if location := string(resp.Header.Peek(HeaderLocation)); location != "http://public.example/docs/?token=secret" {
			t.Fatalf("unexpected Location %q", location)
		}
	}

	// Warmed: the index comes from the cache, the filesystem is not opened again.
	before := opened.opens.Load()
	resp := get("http://public.example/docs/?token=secret")
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code %d", resp.StatusCode())
	}
	if n := opened.opens.Load() - before; n != 0 {
		t.Fatalf("a cached directory request opened the filesystem %d times", n)
	}
	resp = get("http://public.example/docs?token=secret")
	if resp.StatusCode() != StatusFound {
		t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusFound)
	}
	if n := opened.opens.Load() - before; n != 0 {
		t.Fatalf("redirecting a cached directory opened the filesystem %d times", n)
	}
}

// TestFSDirectoryRedirectInBothOrders checks that /docs is redirected whether
// or not /docs/ was served first.
func TestFSDirectoryRedirectInBothOrders(t *testing.T) {
	t.Parallel()

	gz := "docs" + FSCompressedFileSuffixes["gzip"]
	for _, tc := range []struct {
		name     string
		stale    string
		encoding string
		link     bool
		denied   bool
	}{
		{name: "stale compressed file", stale: gz, encoding: "gzip"},
		{name: "compressed path is a directory", stale: gz + "/old.txt", encoding: "gzip"},
		{name: "compressed path links out of Root", link: true, encoding: "gzip"},
		{name: "directory that cannot be opened", denied: true},
		{name: "gzip directory that cannot be opened", denied: true, encoding: "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.link && runtime.GOOS == "windows" {
				t.Skip("creating symlinks needs extra privileges on Windows")
			}
			dir := t.TempDir()
			files := map[string][]byte{
				"docs/index.html": []byte(strings.Repeat("<p>docs</p>", 200)),
				"notes.txt":       []byte("notes"),
			}
			if tc.stale != "" {
				files[tc.stale] = AppendGzipBytes(nil, []byte("old file"))
			}
			fsRootTestWriteFiles(t, dir, files)
			// FS cannot open a link that leaves Root.
			if tc.link {
				if err := os.Symlink(t.TempDir(), filepath.Join(dir, gz)); err != nil {
					t.Fatal(err)
				}
			}
			fs := &FS{Root: dir, Compress: true, IndexNames: []string{"index.html"}}
			if tc.denied {
				dirFS, ok := os.DirFS(dir).(iofs.StatFS)
				if !ok {
					t.Fatal("os.DirFS does not implement fs.StatFS")
				}
				fs = &FS{FS: deniedFS{dirFS}, Compress: true, IndexNames: []string{"index.html"}}
			}
			h := fs.NewRequestHandler()
			// A redirect caches nothing, so the last /docs sees /docs/ served first.
			for _, path := range []string{"/docs", "/docs/", "/docs"} {
				want := StatusFound
				if strings.HasSuffix(path, "/") {
					want = StatusOK
				}
				if resp := fsRootTestGet(t, h, path, tc.encoding, ""); resp.status != want {
					t.Fatalf("%s: unexpected status code %d. Expecting %d", path, resp.status, want)
				}
			}
			// A file that cannot be opened is not taken for a directory.
			if tc.denied {
				if resp := fsRootTestGet(t, h, "/notes.txt", tc.encoding, ""); resp.status != StatusNotFound {
					t.Fatalf("/notes.txt: unexpected status code %d. Expecting %d", resp.status, StatusNotFound)
				}
			}
		})
	}
}

// deniedFS refuses to open docs and notes.txt but still stats them.
type deniedFS struct {
	iofs.StatFS
}

func (d deniedFS) Open(name string) (iofs.File, error) {
	if name == "docs" || name == "notes.txt" {
		return nil, &iofs.PathError{Op: "open", Path: name, Err: iofs.ErrPermission}
	}
	return d.StatFS.Open(name)
}

// countingFS counts Open calls, to tell a cache hit from a reopened file.
type countingFS struct {
	iofs.FS

	opens atomic.Int64
}

func (c *countingFS) Open(name string) (iofs.File, error) {
	c.opens.Add(1)
	return c.FS.Open(name)
}

func changeQueryArgs(ctx *RequestCtx) {
	ctx.QueryArgs().Del("token")
	ctx.QueryArgs().Set("sort", "new")
}

func setInternalHost(ctx *RequestCtx) []byte {
	ctx.URI().Update("https://storage.example" + strings.TrimPrefix(string(ctx.Path()), "/static"))
	return ctx.Path()
}

func setInternalQuery(ctx *RequestCtx) []byte {
	ctx.URI().Update(string(ctx.Path()) + "?view=internal")
	return ctx.Path()
}

func TestPathRewriteKeepsURI(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		f    PathRewriteFunc
		want bool
	}{
		{name: "nil", f: nil, want: false},
		{name: "slashes stripper", f: NewPathSlashesStripper(1), want: true},
		{name: "prefix stripper", f: NewPathPrefixStripper(3), want: true},
		{name: "virtual host", f: NewVHostPathRewriter(0), want: false},
		{name: "custom", f: setInternalQuery, want: false},
	} {
		if got := pathRewriteKeepsURI(tt.f); got != tt.want {
			t.Errorf("%s: pathRewriteKeepsURI() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestServeFileDirectoryRedirect(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	var ctx RequestCtx
	var req Request
	req.SetRequestURI("http://foobar.com")
	ctx.Init(&req, nil, nil)

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFile(&ctx, "fasthttputil")
	if ctx.Response.StatusCode() != StatusFound {
		t.Fatalf("Unexpected status code %d for directory '/fasthttputil' without trailing slash. Expecting %d.", ctx.Response.StatusCode(), StatusFound)
	}

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFile(&ctx, "fasthttputil/")
	if ctx.Response.StatusCode() != StatusOK {
		t.Fatalf("Unexpected status code %d for directory '/fasthttputil/' with trailing slash. Expecting %d.", ctx.Response.StatusCode(), StatusOK)
	}

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFile(&ctx, "fs.go")
	if ctx.Response.StatusCode() != StatusOK {
		t.Fatalf("Unexpected status code %d for file '/fs.go'. Expecting %d.", ctx.Response.StatusCode(), StatusOK)
	}
}

func TestFileCacheForZstd(t *testing.T) {
	f, err := os.CreateTemp(os.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("1"), 1000)
	changedData := bytes.Repeat([]byte("2"), 1000)
	_, err = f.Write(data)
	if err != nil {
		t.Fatal(err)
	}
	err = f.Sync()
	if err != nil {
		t.Fatal(err)
	}
	fs := FS{Root: os.TempDir(), Compress: true, CompressZstd: true, CacheDuration: time.Second * 60}
	h := fs.NewRequestHandler()
	var ctx RequestCtx
	var req Request
	req.Header.Set("Accept-Encoding", "zstd")
	req.SetRequestURI("http://foobar.com/" + strings.TrimPrefix(f.Name(), os.TempDir()))
	ctx.Init(&req, nil, nil)
	h(&ctx)
	if !bytes.Equal(ctx.Response.Header.ContentEncoding(), []byte("zstd")) {
		t.Fatalf("Unexpected 'Content-Encoding' %q. Expecting %q", ctx.Response.Header.ContentEncoding(), "zstd")
	}
	ctx.Response.Reset()
	_, err = f.Seek(0, io.SeekStart)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(changedData)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	h(&ctx)
	if !bytes.Equal(ctx.Response.Header.ContentEncoding(), []byte("zstd")) {
		t.Fatalf("Unexpected 'Content-Encoding' %q. Expecting %q", ctx.Response.Header.ContentEncoding(), "zstd")
	}
	d, err := acquireZstdReader(strings.NewReader(string(ctx.Response.Body())))
	if err != nil {
		t.Fatalf("invalid zstd reader")
	}
	plainText, err := io.ReadAll(d)
	d.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plainText, data) {
		t.Fatalf("Unexpected response body %q. Expecting %q . Zstd cache doesn't work", plainText, data)
	}
	ctx.Request.Header.Del("Accept-Encoding")
	ctx.Response.Reset()
	h(&ctx)
	if !bytes.Equal(ctx.Response.Header.ContentEncoding(), []byte("")) {
		t.Fatalf("Unexpected 'Content-Encoding' %q. Expecting %q", ctx.Response.Header.ContentEncoding(), "")
	}
	if !bytes.Equal(ctx.Response.Body(), changedData) {
		t.Fatalf("Unexpected response body %q. Expecting %q", ctx.Response.Body(), data)
	}
}

func TestFSGenerateETag(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "file.txt")
	body := strings.Repeat("fasthttp etag test body\n", 100)
	if err := os.WriteFile(filePath, []byte(body), 0o600); err != nil {
		t.Fatalf("cannot create test file: %v", err)
	}
	mtime := time.Unix(1700000000, 0)
	if err := os.Chtimes(filePath, mtime, mtime); err != nil {
		t.Fatalf("cannot set modification time: %v", err)
	}
	expectedETag := fmt.Sprintf(`W/"%x-%x"`, mtime.Unix(), len(body))

	stop := make(chan struct{})
	defer close(stop)

	h := (&FS{
		Root:            dir,
		AcceptByteRange: true,
		GenerateETag:    true,
		CleanStop:       stop,
	}).NewRequestHandler()

	resp := testFSETagRequest(t, h, nil)
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
	if etag := string(resp.Header.Peek(HeaderETag)); etag != expectedETag {
		t.Fatalf("unexpected ETag: %q. Expecting %q", etag, expectedETag)
	}
	if string(resp.Body()) != body {
		t.Fatalf("unexpected body: %q. Expecting %q", resp.Body(), body)
	}

	for _, tc := range []struct {
		name            string
		ifNoneMatch     string
		ifModifiedSince string
		expectedStatus  int
	}{
		{"exact", expectedETag, "", StatusNotModified},
		{"strong form", strings.TrimPrefix(expectedETag, "W/"), "", StatusNotModified},
		{"list", `"foo", W/"bar",` + expectedETag, "", StatusNotModified},
		{"list without spaces", `"foo",` + expectedETag + `,"bar"`, "", StatusNotModified},
		{"any", "*", "", StatusNotModified},
		{"mismatch", `W/"0-0"`, "", StatusOK},
		{"prefix mismatch", strings.TrimSuffix(expectedETag, `"`) + `0"`, "", StatusOK},
		{"list with special characters", `"a!#$%~", ` + expectedETag, "", StatusNotModified},
		{"malformed", "foo", "", StatusOK},
		{"unterminated", `"foo`, "", StatusOK},
		// A malformed entity tag stops the scan of the whole field value.
		{"space in tag", `"bad tag", ` + expectedETag, "", StatusOK},
		{"space in tag after match", expectedETag + `, "bad tag"`, "", StatusOK},
		{"control character in tag", "\"bad\x01tag\", " + expectedETag, "", StatusOK},
		{"del character in tag", "\"bad\x7ftag\", " + expectedETag, "", StatusOK},
		{"missing quotes in list", `foo, ` + expectedETag, "", StatusOK},
		{"unterminated in list", `"foo, ` + expectedETag, "", StatusOK},
		// Entity tags must be separated by commas.
		{"missing comma", `"other"` + expectedETag, "", StatusOK},
		{"missing comma with space", `"other" ` + expectedETag, "", StatusOK},
		{"missing comma after match", expectedETag + ` "other"`, "", StatusOK},
		{"trailing garbage after match", expectedETag + `x`, "", StatusOK},
		{"tab before and after tag", "\t,\t" + expectedETag + "\t,\t", "", StatusNotModified},
		{"tab without comma", expectedETag + "\t\"other\"", "", StatusOK},
		{"empty list elements", ` , ` + expectedETag + ` ,, "other" , `, "", StatusNotModified},
		// "*" is only valid as the whole field value.
		{"any with whitespace", " * ", "", StatusNotModified},
		{"any with empty list elements", ", *,", "", StatusNotModified},
		{"any with garbage", "*garbage", "", StatusOK},
		{"any with malformed tag", `*, "bad tag"`, "", StatusOK},
		{"any with tag", `*, ` + expectedETag, "", StatusOK},
		{"tag with any", expectedETag + `, *`, "", StatusOK},
		{"precedence over not modified since", `"foo"`, string(AppendHTTPDate(nil, mtime.Add(time.Hour))), StatusOK},
		{"precedence over modified since", expectedETag, string(AppendHTTPDate(nil, mtime.Add(-time.Hour))), StatusNotModified},
	} {
		resp := testFSETagRequest(t, h, func(req *Request) {
			if tc.ifNoneMatch != "" {
				req.Header.Set(HeaderIfNoneMatch, tc.ifNoneMatch)
			}
			if tc.ifModifiedSince != "" {
				req.Header.Set(HeaderIfModifiedSince, tc.ifModifiedSince)
			}
		})
		if resp.StatusCode() != tc.expectedStatus {
			t.Fatalf("%s: unexpected status code: %d. Expecting %d", tc.name, resp.StatusCode(), tc.expectedStatus)
		}
		if etag := string(resp.Header.Peek(HeaderETag)); etag != expectedETag {
			t.Fatalf("%s: unexpected ETag: %q. Expecting %q", tc.name, etag, expectedETag)
		}
		if tc.expectedStatus == StatusNotModified && len(resp.Body()) > 0 {
			t.Fatalf("%s: unexpected body for 304 response: %q", tc.name, resp.Body())
		}
	}

	// Byte range responses carry the ETag of the whole file.
	resp = testFSETagRequest(t, h, func(req *Request) {
		req.Header.SetByteRange(0, 9)
	})
	if resp.StatusCode() != StatusPartialContent {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusPartialContent)
	}
	if etag := string(resp.Header.Peek(HeaderETag)); etag != expectedETag {
		t.Fatalf("unexpected ETag: %q. Expecting %q", etag, expectedETag)
	}
	resp = testFSETagRequest(t, h, func(req *Request) {
		req.Header.SetByteRange(0, 9)
		req.Header.Set(HeaderIfNoneMatch, expectedETag)
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}

	// Only GET and HEAD get 304 for a matching If-None-Match, other methods get 412.
	for _, tc := range []struct {
		method         string
		ifNoneMatch    string
		expectedStatus int
	}{
		{MethodGet, expectedETag, StatusNotModified},
		{MethodHead, expectedETag, StatusNotModified},
		{MethodGet, "*", StatusNotModified},
		{MethodHead, "*", StatusNotModified},
		{MethodPost, expectedETag, StatusPreconditionFailed},
		{MethodPut, "*", StatusPreconditionFailed},
		{MethodPost, `"foo"`, StatusOK},
		{MethodPost, `"bad tag", ` + expectedETag, StatusOK},
		{MethodPut, `"bad tag", *`, StatusOK},
	} {
		resp := testFSETagRequest(t, h, func(req *Request) {
			req.Header.SetMethod(tc.method)
			req.Header.Set(HeaderIfNoneMatch, tc.ifNoneMatch)
		})
		if resp.StatusCode() != tc.expectedStatus {
			t.Fatalf("%s %s: unexpected status code: %d. Expecting %d", tc.method, tc.ifNoneMatch, resp.StatusCode(), tc.expectedStatus)
		}
		if tc.expectedStatus != StatusOK && len(resp.Body()) > 0 {
			t.Fatalf("%s %s: unexpected body: %q", tc.method, tc.ifNoneMatch, resp.Body())
		}
	}

	// Multiple If-None-Match headers are combined like a single comma-separated one.
	resp = testFSETagRequest(t, h, func(req *Request) {
		req.Header.Add(HeaderIfNoneMatch, `"other"`)
		req.Header.Add(HeaderIfNoneMatch, expectedETag)
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
	resp = testFSETagRequest(t, h, func(req *Request) {
		req.Header.Add(HeaderIfNoneMatch, `"other"`)
		req.Header.Add(HeaderIfNoneMatch, `"another"`)
	})
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}

	// A malformed value in any of the header lines counts as no match.
	for _, tc := range [][2]string{
		{`"bad tag"`, expectedETag},
		{expectedETag, `"bad tag"`},
		{`"other"`, `"bad tag", ` + expectedETag},
		{`"bad tag"`, "*"},
		{`"other"`, "*"},
		{"*", expectedETag},
		{"*", "*"},
		{`"other"`, expectedETag + ` "another"`},
	} {
		resp := testFSETagRequest(t, h, func(req *Request) {
			req.Header.Add(HeaderIfNoneMatch, tc[0])
			req.Header.Add(HeaderIfNoneMatch, tc[1])
		})
		if resp.StatusCode() != StatusOK {
			t.Fatalf("%q, %q: unexpected status code: %d. Expecting %d", tc[0], tc[1], resp.StatusCode(), StatusOK)
		}
	}
}

func TestFSGenerateETagDisabled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("body"), 0o600); err != nil {
		t.Fatalf("cannot create test file: %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)

	h := (&FS{
		Root:      dir,
		CleanStop: stop,
	}).NewRequestHandler()

	resp := testFSETagRequest(t, h, nil)
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
	if etag := resp.Header.Peek(HeaderETag); len(etag) > 0 {
		t.Fatalf("unexpected ETag: %q", etag)
	}

	// If-None-Match must not affect responses and must not override If-Modified-Since.
	resp = testFSETagRequest(t, h, func(req *Request) {
		req.Header.Set(HeaderIfNoneMatch, "*")
	})
	if resp.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusOK)
	}
	resp = testFSETagRequest(t, h, func(req *Request) {
		req.Header.Set(HeaderIfNoneMatch, `"foo"`)
		req.Header.Set(HeaderIfModifiedSince, string(AppendHTTPDate(nil, time.Now().Add(time.Hour))))
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
}

func TestFSIfNoneMatchApplicationETagHeaders(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"file.txt":   {Data: []byte("body"), ModTime: time.Unix(1700000000, 0)},
		"notime.txt": {Data: []byte("body")},
	}

	stop := make(chan struct{})
	defer close(stop)

	base := (&FS{
		FS:        fsys,
		CleanStop: stop,
	}).NewRequestHandler()

	withAppETag := func(ctx *RequestCtx) {
		ctx.Response.Header.Set(HeaderETag, `"app-v1"`)
		base(ctx)
	}

	// 304 Not Modified preserves the application ETag.
	resp := testFSETagRequest(t, withAppETag, func(req *Request) {
		req.Header.Set(HeaderIfNoneMatch, `"app-v1"`)
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
	if got := string(resp.Header.Peek(HeaderETag)); got != `"app-v1"` {
		t.Fatalf("unexpected ETag on 304: %q. Expecting %q", got, `"app-v1"`)
	}
	if len(resp.Body()) != 0 {
		t.Fatalf("unexpected body on 304: %q", resp.Body())
	}

	// 304 Not Modified preserves the application ETag when GenerateETag is enabled
	// and the file has an unknown modification time.
	withGenETag := (&FS{
		FS:           fsys,
		GenerateETag: true,
		CleanStop:    stop,
	}).NewRequestHandler()
	resp = testFSETagRequest(t, func(ctx *RequestCtx) {
		ctx.Response.Header.Set(HeaderETag, `"app-v1"`)
		withGenETag(ctx)
	}, func(req *Request) {
		req.SetRequestURI("/notime.txt")
		req.Header.Set(HeaderIfNoneMatch, `"app-v1"`)
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code on unknown modtime: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
	if got := string(resp.Header.Peek(HeaderETag)); got != `"app-v1"` {
		t.Fatalf("unexpected ETag on 304 with unknown modtime: %q. Expecting %q", got, `"app-v1"`)
	}

	// 412 Precondition Failed drops the application ETag even with KeepHeadersOnError.
	keepHeaders := (&FS{
		FS:                 fsys,
		KeepHeadersOnError: true,
		CleanStop:          stop,
	}).NewRequestHandler()
	resp = testFSETagRequest(t, func(ctx *RequestCtx) {
		ctx.Response.Header.Set("X-Custom", "kept")
		ctx.Response.Header.Set(HeaderETag, `"app-v1"`)
		keepHeaders(ctx)
	}, func(req *Request) {
		req.Header.SetMethod(MethodPost)
		req.Header.Set(HeaderIfNoneMatch, `"app-v1"`)
	})
	if resp.StatusCode() != StatusPreconditionFailed {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusPreconditionFailed)
	}
	if got := resp.Header.Peek(HeaderETag); len(got) != 0 {
		t.Fatalf("unexpected ETag on 412: %q", got)
	}
	if got := string(resp.Header.Peek("X-Custom")); got != "kept" {
		t.Fatalf("unexpected X-Custom on 412: %q. Expecting %q", got, "kept")
	}

	// Mixed-case ETag with DisableNormalizing is preserved once with its original key.
	var mixedCtx RequestCtx
	mixedCtx.Init(&Request{}, nil, nil)
	mixedCtx.Request.SetRequestURI("/file.txt")
	mixedCtx.Request.Header.DisableNormalizing()
	mixedCtx.Request.Header.Set("if-none-match", `"app-v1"`)
	mixedCtx.Response.Header.DisableNormalizing()
	mixedCtx.Response.Header.Set("eTaG", `"app-v1"`)
	base(&mixedCtx)
	if mixedCtx.Response.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", mixedCtx.Response.StatusCode(), StatusNotModified)
	}
	var etagCount int
	var etagKey, etagVal string
	for k, v := range mixedCtx.Response.Header.All() {
		if caseInsensitiveCompare(k, strETag) {
			etagCount++
			etagKey = string(k)
			etagVal = string(v)
		}
	}
	if etagCount != 1 || etagKey != "eTaG" || etagVal != `"app-v1"` {
		t.Fatalf("unexpected ETag headers on 304 with DisableNormalizing: count=%d key=%q val=%q", etagCount, etagKey, etagVal)
	}

	// Trailer-only application ETag matched by If-None-Match is emitted on 304.
	withTrailerETag := func(ctx *RequestCtx) {
		if err := ctx.Response.Header.SetTrailer(HeaderETag); err != nil {
			t.Errorf("SetTrailer failed: %v", err)
			return
		}
		ctx.Response.Header.Set(HeaderETag, `"trailer-v1"`)
		base(ctx)
	}
	resp = testFSETagRequest(t, withTrailerETag, func(req *Request) {
		req.Header.Set(HeaderIfNoneMatch, `"trailer-v1"`)
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code for trailer ETag: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
	if got := string(resp.Header.Peek(HeaderETag)); got != `"trailer-v1"` {
		t.Fatalf("unexpected ETag on 304 for trailer ETag: %q. Expecting %q", got, `"trailer-v1"`)
	}
}

func TestFSIfModifiedSinceMethods(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	body := []byte("body")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), body, 0o600); err != nil {
		t.Fatalf("cannot create test file: %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)

	h := (&FS{
		Root:      dir,
		CleanStop: stop,
	}).NewRequestHandler()

	// If-Modified-Since is ignored for methods other than GET and HEAD.
	ifModifiedSince := string(AppendHTTPDate(nil, time.Now().Add(time.Hour)))
	for _, tc := range []struct {
		method         string
		expectedStatus int
	}{
		{MethodGet, StatusNotModified},
		{MethodHead, StatusNotModified},
		{MethodPost, StatusOK},
		{MethodPut, StatusOK},
		{MethodDelete, StatusOK},
	} {
		resp := testFSETagRequest(t, h, func(req *Request) {
			req.Header.SetMethod(tc.method)
			req.Header.Set(HeaderIfModifiedSince, ifModifiedSince)
		})
		if resp.StatusCode() != tc.expectedStatus {
			t.Fatalf("%s: unexpected status code: %d. Expecting %d", tc.method, resp.StatusCode(), tc.expectedStatus)
		}
		if tc.expectedStatus == StatusOK && !bytes.Equal(resp.Body(), body) {
			t.Fatalf("%s: unexpected body: %q. Expecting %q", tc.method, resp.Body(), body)
		}
	}
}

func TestFSGenerateETagCompress(t *testing.T) {
	t.Parallel()

	// File locking is flaky on Windows.
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	dir := t.TempDir()
	filePath := filepath.Join(dir, "file.txt")
	body := strings.Repeat("fasthttp etag compress test body\n", 1000)
	if err := os.WriteFile(filePath, []byte(body), 0o600); err != nil {
		t.Fatalf("cannot create test file: %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)

	h := (&FS{
		Root:         dir,
		Compress:     true,
		GenerateETag: true,
		CleanStop:    stop,
	}).NewRequestHandler()

	resp := testFSETagRequest(t, h, nil)
	plainETag := string(resp.Header.Peek(HeaderETag))
	if plainETag == "" {
		t.Fatal("missing ETag for uncompressed response")
	}

	acceptGzip := func(req *Request) {
		req.Header.Set(HeaderAcceptEncoding, "gzip")
	}
	resp = testFSETagRequest(t, h, acceptGzip)
	if string(resp.Header.ContentEncoding()) != "gzip" {
		t.Fatalf("unexpected Content-Encoding: %q. Expecting %q", resp.Header.ContentEncoding(), "gzip")
	}
	gzipETag := string(resp.Header.Peek(HeaderETag))
	if gzipETag == "" || gzipETag == plainETag {
		t.Fatalf("unexpected ETag for gzip response: %q. Expecting a non-empty tag different from %q", gzipETag, plainETag)
	}

	resp = testFSETagRequest(t, h, func(req *Request) {
		acceptGzip(req)
		req.Header.Set(HeaderIfNoneMatch, gzipETag)
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
	if etag := string(resp.Header.Peek(HeaderETag)); etag != gzipETag {
		t.Fatalf("unexpected ETag: %q. Expecting %q", etag, gzipETag)
	}
	// A 304 must include the Vary header the 200 response would include.
	if vary := string(resp.Header.Peek(HeaderVary)); vary != HeaderAcceptEncoding {
		t.Fatalf("unexpected Vary: %q. Expecting %q", vary, HeaderAcceptEncoding)
	}

	resp = testFSETagRequest(t, h, func(req *Request) {
		req.Header.Set(HeaderIfNoneMatch, plainETag)
	})
	if resp.StatusCode() != StatusNotModified {
		t.Fatalf("unexpected status code: %d. Expecting %d", resp.StatusCode(), StatusNotModified)
	}
	if vary := resp.Header.Peek(HeaderVary); len(vary) > 0 {
		t.Fatalf("unexpected Vary for uncompressed 304 response: %q", vary)
	}
}

func TestFSNotModifiedKeepsHandlerHeaders(t *testing.T) {
	t.Parallel()

	// File locking is flaky on Windows.
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	dir := t.TempDir()
	body := strings.Repeat("fasthttp not modified test body\n", 1000)
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(body), 0o600); err != nil {
		t.Fatalf("cannot create test file: %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)

	fsHandler := (&FS{
		Root:         dir,
		Compress:     true,
		GenerateETag: true,
		CleanStop:    stop,
	}).NewRequestHandler()
	acceptGzip := func(req *Request) {
		req.Header.Set(HeaderAcceptEncoding, "gzip")
	}

	for _, disableNormalizing := range []bool{false, true} {
		t.Run(fmt.Sprintf("disableNormalizing=%t", disableNormalizing), func(t *testing.T) {
			h := func(ctx *RequestCtx) {
				if disableNormalizing {
					ctx.Response.Header.DisableNormalizing()
				}
				ctx.Response.Header.Set(HeaderCacheControl, "no-cache")
				ctx.Response.Header.Set(HeaderVary, "Origin")
				ctx.Response.Header.Set(HeaderETag, `"handler"`)
				fsHandler(ctx)
			}

			ok := testFSETagRequest(t, h, acceptGzip)
			notModified := testFSETagRequest(t, h, func(req *Request) {
				acceptGzip(req)
				req.Header.SetBytesV(HeaderIfNoneMatch, ok.Header.Peek(HeaderETag))
			})
			if notModified.StatusCode() != StatusNotModified {
				t.Fatalf("unexpected status code: %d. Expecting %d", notModified.StatusCode(), StatusNotModified)
			}
			// The 304 carries the same lines as the 200, without duplicates.
			for name, want := range map[string]string{
				HeaderCacheControl: "no-cache",
				HeaderVary:         "Origin,Accept-Encoding",
				HeaderETag:         string(ok.Header.Peek(HeaderETag)),
			} {
				for _, resp := range []*Response{ok, notModified} {
					if got := resp.Header.PeekAll(name); len(got) != 1 || string(got[0]) != want {
						t.Fatalf("unexpected %s in %d response: %q. Expecting %q", name, resp.StatusCode(), got, want)
					}
				}
			}
		})
	}
}

func testFSETagRequest(t *testing.T, h RequestHandler, prepare func(req *Request)) *Response {
	t.Helper()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, nil)
	ctx.Request.SetRequestURI("/file.txt")
	if prepare != nil {
		prepare(&ctx.Request)
	}
	h(&ctx)
	return readResponseFromCtx(t, &ctx, false)
}

// fsRootTestResponse holds the parts of an FS response that must not depend
// on whether FS confines file access to Root.
type fsRootTestResponse struct {
	contentType     string
	contentEncoding string
	contentRange    string
	location        string
	body            string
	status          int
	contentLength   int
}

func fsRootTestGet(t *testing.T, h RequestHandler, path, acceptEncoding, byteRange string) fsRootTestResponse {
	t.Helper()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, TestLogger{t: t})
	ctx.Request.SetRequestURI(path)
	if acceptEncoding != "" {
		ctx.Request.Header.Set(HeaderAcceptEncoding, acceptEncoding)
	}
	if byteRange != "" {
		ctx.Request.Header.Set(HeaderRange, byteRange)
	}
	h(&ctx)

	hdr := &ctx.Response.Header
	return fsRootTestResponse{
		status:          ctx.Response.StatusCode(),
		contentLength:   hdr.ContentLength(),
		contentType:     string(hdr.ContentType()),
		contentEncoding: string(hdr.ContentEncoding()),
		contentRange:    string(hdr.Peek(HeaderContentRange)),
		location:        string(hdr.Peek(HeaderLocation)),
		body:            string(ctx.Response.Body()),
	}
}

func fsRootTestWriteFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()

	for name, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFSRootServesLikeUnconfined checks that opening files through os.Root
// doesn't change the responses to ordinary requests.
func TestFSRootServesLikeUnconfined(t *testing.T) {
	t.Parallel()

	// Random numbers compress to under half their size, so the compressed
	// copy of big.txt is a big file too, which is opened again to be read.
	var bigText []byte
	rnd := rand.New(rand.NewSource(1))
	for len(bigText) < 16*maxSmallFileSize {
		bigText = fmt.Appendf(bigText, "%d ", rnd.Intn(100))
	}
	files := map[string][]byte{
		"index.html":         []byte("<p>root index</p>"),
		"big.bin":            bytes.Repeat([]byte("0123456789"), 2*maxSmallFileSize),
		"big.txt":            bigText,
		"app.js":             bytes.Repeat([]byte("compressible-data-"), 1000),
		"sub/index.html":     []byte("<p>sub index</p>"),
		"sub/style.css":      []byte("body{}"),
		"sub/deep/data.json": []byte(`{"a":1}`),
		"listing/a.txt":      []byte("a"),
		"listing/b.txt":      []byte("bb"),
	}
	requests := []struct {
		path           string
		acceptEncoding string
		byteRange      string
	}{
		{path: "/"},
		{path: "/", acceptEncoding: "gzip"},
		{path: "/sub/", acceptEncoding: "br"},
		{path: "/index.html"},
		{path: "/big.bin"},
		{path: "/big.bin", byteRange: "bytes=100-299"},
		{path: "/big.bin", byteRange: "bytes=-50"},
		{path: "/big.txt", acceptEncoding: "gzip"},
		{path: "/big.txt", acceptEncoding: "br"},
		{path: "/app.js", acceptEncoding: "gzip"},
		{path: "/app.js", acceptEncoding: "br"},
		{path: "/app.js", acceptEncoding: "zstd"},
		{path: "/sub"},
		{path: "/sub/"},
		{path: "/sub/style.css"},
		{path: "/sub/style.css", acceptEncoding: "gzip"},
		{path: "/sub/deep/data.json"},
		{path: "/listing/"},
		{path: "/listing/", acceptEncoding: "gzip"},
		{path: "/missing.txt"},
		{path: "/sub/missing/"},
	}

	// The compressed files go to Root itself, to a sibling whose name starts
	// with the name of Root, or to a directory inside Root.
	for _, cacheName := range []string{"", "www-cache", filepath.Join("www", "cache")} {
		base := t.TempDir()
		root := filepath.Join(base, "www")
		fsRootTestWriteFiles(t, root, files)

		cacheDir := root
		compressRoot := ""
		if cacheName != "" {
			compressRoot = filepath.Join(base, cacheName)
			cacheDir = compressedCacheDir(root, compressRoot)
		}

		newHandler := func(allowSymlinksOutsideRoot bool) RequestHandler {
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			fs := &FS{
				Root:                     root,
				CompressRoot:             compressRoot,
				IndexNames:               []string{"index.html"},
				GenerateIndexPages:       true,
				AcceptByteRange:          true,
				Compress:                 true,
				CompressBrotli:           true,
				CompressZstd:             true,
				CleanStop:                stop,
				AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
			}
			return fs.NewRequestHandler()
		}
		// The confined handler runs first, so it is the one that writes
		// the compressed files.
		confined := newHandler(false)
		unconfined := newHandler(true)

		for _, req := range requests {
			got := fsRootTestGet(t, confined, req.path, req.acceptEncoding, req.byteRange)
			want := fsRootTestGet(t, unconfined, req.path, req.acceptEncoding, req.byteRange)
			if got != want {
				t.Fatalf("CompressRoot=%q, request %+v:\ngot  %+v\nwant %+v", compressRoot, req, got, want)
			}
		}

		for _, name := range []string{"app.js.fasthttp.gz", "app.js.fasthttp.br", "app.js.fasthttp.zst", "big.txt.fasthttp.gz"} {
			if _, err := os.Stat(filepath.Join(cacheDir, name)); err != nil {
				t.Errorf("compressed file wasn't written to %q: %v", cacheDir, err)
			}
		}
	}
}

// Relative roots such as "./www" are joined with the working directory
// without cleaning, so the paths FS builds from them keep the "." or ".."
// components. Compressed files must still be written under CompressRoot.
func TestFSRootRelativeRoots(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	if err := os.Mkdir(work, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	compressible := bytes.Repeat([]byte("compressible-data-"), 1000)
	for _, roots := range []struct{ root, compressRoot string }{
		{root: "./www", compressRoot: "./cache"},
		{root: "../www", compressRoot: "../cache"},
		{root: "www-same", compressRoot: "./www-same"},
	} {
		fsRootTestWriteFiles(t, roots.root, map[string][]byte{
			"app.js":          compressible,
			"sub/deep/app.js": compressible,
			"index.html":      compressible,
		})

		newHandler := func(allowSymlinksOutsideRoot bool) RequestHandler {
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			fs := &FS{
				Root:                     roots.root,
				CompressRoot:             roots.compressRoot,
				IndexNames:               []string{"index.html"},
				Compress:                 true,
				CompressBrotli:           true,
				CleanStop:                stop,
				AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
			}
			return fs.NewRequestHandler()
		}
		confined := newHandler(false)
		unconfined := newHandler(true)

		for _, req := range []struct{ path, acceptEncoding string }{
			{path: "/app.js", acceptEncoding: "gzip"},
			{path: "/sub/deep/app.js", acceptEncoding: "br"},
			{path: "/", acceptEncoding: "gzip"},
			{path: "/index.html"},
		} {
			got := fsRootTestGet(t, confined, req.path, req.acceptEncoding, "")
			want := fsRootTestGet(t, unconfined, req.path, req.acceptEncoding, "")
			if got.status != want.status || got.contentEncoding != want.contentEncoding || got.body != want.body {
				t.Fatalf("Root=%q CompressRoot=%q, request %+v: got status=%d encoding=%q, want status=%d encoding=%q",
					roots.root, roots.compressRoot, req, got.status, got.contentEncoding, want.status, want.contentEncoding)
			}
			if req.acceptEncoding != "" && got.contentEncoding != req.acceptEncoding {
				t.Fatalf("Root=%q CompressRoot=%q, request %+v: Content-Encoding %q, want %q",
					roots.root, roots.compressRoot, req, got.contentEncoding, req.acceptEncoding)
			}
		}
		fs := &FS{}
		cacheDir := compressedCacheDir(fs.normalizeRoot(roots.root), fs.normalizeRoot(roots.compressRoot))
		for _, name := range []string{"app.js.fasthttp.gz", filepath.Join("sub", "deep", "app.js.fasthttp.br")} {
			if _, err := os.Stat(filepath.Join(cacheDir, name)); err != nil {
				t.Errorf("compressed file wasn't written under CompressRoot %q: %v", roots.compressRoot, err)
			}
		}
	}
}

func TestFSRootSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs extra privileges on Windows")
	}
	t.Parallel()

	base := t.TempDir()
	realRoot := filepath.Join(base, "real-root")
	outside := filepath.Join(base, "outside")
	fsRootTestWriteFiles(t, realRoot, map[string][]byte{
		"public.txt": []byte("public"),
		"sub/a.txt":  []byte("sub-a"),
	})
	fsRootTestWriteFiles(t, outside, map[string][]byte{
		"secret.txt": []byte("outside-root"),
	})
	for _, link := range []struct{ target, name string }{
		// Symlinks that stay within the root keep working.
		{"public.txt", "relative-link.txt"},
		{"sub", "relative-dir"},
		{"../public.txt", "sub/parent-link.txt"},
		// Symlinks that leave the root.
		{filepath.Join(outside, "secret.txt"), "file-link.txt"},
		{outside, "dir-link"},
		{"../outside/secret.txt", "relative-escape.txt"},
	} {
		if err := os.Symlink(link.target, filepath.Join(realRoot, link.name)); err != nil {
			t.Fatal(err)
		}
	}
	// Root itself may be a symlink.
	root := filepath.Join(base, "root-link")
	if err := os.Symlink(realRoot, root); err != nil {
		t.Fatal(err)
	}

	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		h := (&FS{
			Root:                     root,
			GenerateIndexPages:       true,
			SkipCache:                true,
			AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
		}).NewRequestHandler()

		for path, body := range map[string]string{
			"/public.txt":          "public",
			"/relative-link.txt":   "public",
			"/relative-dir/a.txt":  "sub-a",
			"/sub/parent-link.txt": "public",
		} {
			resp := fsRootTestGet(t, h, path, "", "")
			if resp.status != StatusOK || resp.body != body {
				t.Fatalf("AllowSymlinksOutsideRoot=%v, %s: status=%d body=%q, want %d %q",
					allowSymlinksOutsideRoot, path, resp.status, resp.body, StatusOK, body)
			}
		}

		for _, path := range []string{"/file-link.txt", "/dir-link/secret.txt", "/relative-escape.txt"} {
			resp := fsRootTestGet(t, h, path, "", "")
			if allowSymlinksOutsideRoot {
				if resp.status != StatusOK || resp.body != "outside-root" {
					t.Fatalf("AllowSymlinksOutsideRoot=true, %s: status=%d body=%q, want the linked file",
						path, resp.status, resp.body)
				}
				continue
			}
			if resp.status != StatusNotFound || strings.Contains(resp.body, "outside-root") {
				t.Fatalf("%s: status=%d body=%q, want %d without the file outside Root",
					path, resp.status, resp.body, StatusNotFound)
			}
		}

		resp := fsRootTestGet(t, h, "/dir-link/", "", "")
		if strings.Contains(resp.body, "secret.txt") != allowSymlinksOutsideRoot {
			t.Fatalf("AllowSymlinksOutsideRoot=%v, index of a linked directory outside Root: status=%d body=%q",
				allowSymlinksOutsideRoot, resp.status, resp.body)
		}
	}
}

func TestFSRootCompressedFilesStayInRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs extra privileges on Windows")
	}
	t.Parallel()

	compressible := bytes.Repeat([]byte("compressible-data-"), 1000)
	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		root := t.TempDir()
		compressRoot := t.TempDir()
		outside := t.TempDir()
		fsRootTestWriteFiles(t, root, map[string][]byte{"sub/page.html": compressible})
		fsRootTestWriteFiles(t, outside, map[string][]byte{
			"linked/page.html": compressible,
			"cache/.keep":      nil,
		})
		// A directory under Root links to a directory outside it, and so does
		// the directory under CompressRoot that the compressed copy of
		// sub/page.html goes to.
		if err := os.Symlink(filepath.Join(outside, "linked"), filepath.Join(root, "linked")); err != nil {
			t.Fatal(err)
		}
		cacheDir := compressedCacheDir(root, compressRoot)
		if err := os.MkdirAll(cacheDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "cache"), filepath.Join(cacheDir, "sub")); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			compressRoot string
			path         string
			written      string
		}{
			{path: "/linked/page.html", written: filepath.Join(outside, "linked", "page.html.fasthttp.gz")},
			{compressRoot: compressRoot, path: "/sub/page.html", written: filepath.Join(outside, "cache", "page.html.fasthttp.gz")},
		} {
			h := (&FS{
				Root:                     root,
				CompressRoot:             tc.compressRoot,
				Compress:                 true,
				SkipCache:                true,
				AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
			}).NewRequestHandler()
			resp := fsRootTestGet(t, h, tc.path, "gzip", "")

			_, err := os.Stat(tc.written)
			if allowSymlinksOutsideRoot {
				if err != nil || resp.status != StatusOK || resp.contentEncoding != "gzip" {
					t.Fatalf("AllowSymlinksOutsideRoot=true, %s: status=%d encoding=%q, stat %q: %v",
						tc.path, resp.status, resp.contentEncoding, tc.written, err)
				}
				continue
			}
			if !errors.Is(err, iofs.ErrNotExist) {
				t.Fatalf("%s: compressed file written through a symlink that leaves the root to %q (stat error %v)",
					tc.path, tc.written, err)
			}
			if resp.status == StatusOK && resp.contentEncoding == "gzip" {
				t.Fatalf("%s: served a compressed file through a symlink that leaves the root", tc.path)
			}
		}
	}
}

// TestFSRootCompressRootInsideRoot checks that a CompressRoot inside Root
// only applies to the compressed files FS writes: requested files under it
// are still resolved in Root.
func TestFSRootCompressRootInsideRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs extra privileges on Windows")
	}
	t.Parallel()

	compressible := bytes.Repeat([]byte("compressible-data-"), 1000)
	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		newHandler := func(root string) RequestHandler {
			return (&FS{
				Root:                     root,
				CompressRoot:             filepath.Join(root, "cache"),
				Compress:                 true,
				SkipCache:                true,
				AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
			}).NewRequestHandler()
		}

		// A symlink in the cache directory to a file elsewhere in Root.
		root := filepath.Join(t.TempDir(), "www")
		fsRootTestWriteFiles(t, root, map[string][]byte{"public.txt": []byte("public")})
		if err := os.Mkdir(filepath.Join(root, "cache"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..", "public.txt"), filepath.Join(root, "cache", "link.txt")); err != nil {
			t.Fatal(err)
		}
		resp := fsRootTestGet(t, newHandler(root), "/cache/link.txt", "", "")
		if resp.status != StatusOK || resp.body != "public" {
			t.Errorf("AllowSymlinksOutsideRoot=%v, /cache/link.txt: status=%d body=%q, want %d %q",
				allowSymlinksOutsideRoot, resp.status, resp.body, StatusOK, "public")
		}

		// A cache directory that is a symlink to a directory outside Root.
		base := t.TempDir()
		root = filepath.Join(base, "www")
		outside := filepath.Join(base, "outside")
		fsRootTestWriteFiles(t, root, map[string][]byte{"app.js": compressible})
		fsRootTestWriteFiles(t, outside, map[string][]byte{"secret.txt": []byte("outside-root")})
		if err := os.Symlink(filepath.Join("..", "outside"), filepath.Join(root, "cache")); err != nil {
			t.Fatal(err)
		}
		h := newHandler(root)
		resp = fsRootTestGet(t, h, "/cache/secret.txt", "", "")
		if allowSymlinksOutsideRoot {
			if resp.status != StatusOK || resp.body != "outside-root" {
				t.Errorf("AllowSymlinksOutsideRoot=true, /cache/secret.txt: status=%d body=%q, want the linked file",
					resp.status, resp.body)
			}
		} else if resp.status != StatusNotFound || strings.Contains(resp.body, "outside-root") {
			t.Errorf("/cache/secret.txt: status=%d body=%q, want %d without the file outside Root",
				resp.status, resp.body, StatusNotFound)
		}
		// CompressRoot itself may be a symlink, like Root, so the compressed
		// files still go to the directory it links to.
		resp = fsRootTestGet(t, h, "/app.js", "gzip", "")
		if resp.status != StatusOK || resp.contentEncoding != "gzip" {
			t.Errorf("AllowSymlinksOutsideRoot=%v, /app.js: status=%d encoding=%q, want %d gzip",
				allowSymlinksOutsideRoot, resp.status, resp.contentEncoding, StatusOK)
		}
		if _, err := os.Stat(filepath.Join(compressedCacheDir(root, outside), "app.js.fasthttp.gz")); err != nil {
			t.Errorf("AllowSymlinksOutsideRoot=%v: compressed file wasn't written to CompressRoot: %v",
				allowSymlinksOutsideRoot, err)
		}
	}
}

// TestFSRootWholeVolumeCompressRoot checks that a CompressRoot that is a
// whole volume, which has no directory to confine paths to, doesn't stop
// FS from confining the paths in Root.
func TestFSRootWholeVolumeCompressRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs extra privileges on Windows")
	}
	t.Parallel()

	base := t.TempDir()
	root := filepath.Join(base, "www")
	outside := filepath.Join(base, "outside")
	fsRootTestWriteFiles(t, root, map[string][]byte{"public.txt": []byte("public")})
	fsRootTestWriteFiles(t, outside, map[string][]byte{"secret.txt": []byte("outside-root")})
	if err := os.Symlink(filepath.Join("..", "outside", "secret.txt"), filepath.Join(root, "file-link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "outside"), filepath.Join(root, "dir-link")); err != nil {
		t.Fatal(err)
	}

	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		h := (&FS{
			Root:                     root,
			CompressRoot:             filepath.VolumeName(base) + string(filepath.Separator),
			SkipCache:                true,
			AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
		}).NewRequestHandler()

		if resp := fsRootTestGet(t, h, "/public.txt", "", ""); resp.status != StatusOK || resp.body != "public" {
			t.Errorf("AllowSymlinksOutsideRoot=%v, /public.txt: status=%d body=%q",
				allowSymlinksOutsideRoot, resp.status, resp.body)
		}
		for _, path := range []string{"/file-link.txt", "/dir-link/secret.txt"} {
			resp := fsRootTestGet(t, h, path, "", "")
			if allowSymlinksOutsideRoot {
				if resp.status != StatusOK || resp.body != "outside-root" {
					t.Errorf("AllowSymlinksOutsideRoot=true, %s: status=%d body=%q, want the linked file",
						path, resp.status, resp.body)
				}
				continue
			}
			if resp.status != StatusNotFound || strings.Contains(resp.body, "outside-root") {
				t.Errorf("%s: status=%d body=%q, want %d without the file outside Root",
					path, resp.status, resp.body, StatusNotFound)
			}
		}
	}
}

// Two handlers with the same relative filename and modification time must
// serve their own source when they share the on-disk compression directory.
func TestFSSharedCompressRoot(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"directory", "file"} {
		t.Run(kind, func(t *testing.T) {
			cache := t.TempDir()
			path := "/page.txt"
			if kind == "file" {
				cache = filepath.Join(cache, "cache")
				if err := os.WriteFile(cache, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				path = "/"
			}
			mtime := time.Unix(1700000000, 0)
			for _, content := range []string{"private", "public"} {
				root := t.TempDir()
				file := filepath.Join(root, "page.txt")
				body := bytes.Repeat([]byte(content), 1000)
				if err := os.WriteFile(file, body, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, mtime, mtime); err != nil {
					t.Fatal(err)
				}
				if kind == "file" {
					root = file
				}
				handler := (&FS{
					Root: root, CompressRoot: cache, Compress: true, SkipCache: true,
				}).NewRequestHandler()
				resp := fsRootTestGet(t, handler, path, "gzip", "")
				if resp.status != StatusOK || resp.contentEncoding != "gzip" {
					t.Fatalf("status=%d encoding=%q, want 200 gzip", resp.status, resp.contentEncoding)
				}
				decoded, err := AppendGunzipBytes(nil, []byte(resp.body))
				if err != nil || !bytes.Equal(decoded, body) {
					t.Fatalf("response does not match %s (gunzip error %v)", file, err)
				}
			}
		})
	}
}

// TestFSRootStaleCompressedFiles checks that with a separate CompressRoot a
// stale precompressed file next to its original in Root is removed, and a
// stale compressed copy in CompressRoot is replaced.
func TestFSRootStaleCompressedFiles(t *testing.T) {
	t.Parallel()

	compressible := bytes.Repeat([]byte("compressible-data-"), 1000)
	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		base := t.TempDir()
		root := filepath.Join(base, "www")
		compressRoot := filepath.Join(base, "cache")
		stale := filepath.Join(root, "app.js.fasthttp.gz")
		fsRootTestWriteFiles(t, root, map[string][]byte{
			"app.js":             compressible,
			"app.js.fasthttp.gz": AppendGzipBytes(nil, []byte("stale")),
		})
		cacheDir := compressedCacheDir(root, compressRoot)
		cached := filepath.Join(cacheDir, "app.js.fasthttp.gz")
		fsRootTestWriteFiles(t, cacheDir, map[string][]byte{
			"app.js.fasthttp.gz": AppendGzipBytes(nil, []byte("stale cache")),
		})
		old := time.Now().Add(-time.Hour)
		for _, path := range []string{stale, cached} {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}

		h := (&FS{
			Root:                     root,
			CompressRoot:             compressRoot,
			Compress:                 true,
			SkipCache:                true,
			AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
		}).NewRequestHandler()
		resp := fsRootTestGet(t, h, "/app.js", "gzip", "")
		body, err := AppendGunzipBytes(nil, []byte(resp.body))
		if resp.status != StatusOK || resp.contentEncoding != "gzip" || err != nil || !bytes.Equal(body, compressible) {
			t.Errorf("AllowSymlinksOutsideRoot=%v, /app.js: status=%d encoding=%q, gunzip error %v, want the file compressed again",
				allowSymlinksOutsideRoot, resp.status, resp.contentEncoding, err)
		}
		if _, err := os.Stat(stale); !errors.Is(err, iofs.ErrNotExist) {
			t.Errorf("AllowSymlinksOutsideRoot=%v: stale compressed file in Root wasn't removed (stat error %v)",
				allowSymlinksOutsideRoot, err)
		}
		if data, err := os.ReadFile(cached); err != nil || string(data) != resp.body {
			t.Errorf("AllowSymlinksOutsideRoot=%v: compressed file wasn't written to CompressRoot (read error %v)",
				allowSymlinksOutsideRoot, err)
		}
	}
}

// TestFSCompressedWhileCopied checks that a file compressed while it was still
// being copied is compressed again, even if the copy ended within a second.
func TestFSCompressedWhileCopied(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	full := bytes.Repeat([]byte("compressible-data-"), 1000)
	h := (&FS{Root: root, Compress: true, SkipCache: true}).NewRequestHandler()

	mtime := time.Now().Truncate(time.Second)
	for _, content := range [][]byte{full[:len(full)/2], full} {
		fsRootTestWriteFiles(t, root, map[string][]byte{"app.js": content})
		if err := os.Chtimes(filepath.Join(root, "app.js"), mtime, mtime); err != nil {
			t.Fatal(err)
		}
		resp := fsRootTestGet(t, h, "/app.js", "gzip", "")
		body, err := AppendGunzipBytes(nil, []byte(resp.body))
		if err != nil || !bytes.Equal(body, content) {
			t.Fatalf("got %d bytes (gunzip error %v), want the %d bytes of the file", len(body), err, len(content))
		}
		mtime = mtime.Add(500 * time.Millisecond)
	}
}

// TestFSStaleCompressedFileInvalid checks that a stale copy which can't be
// decompressed is replaced, even if the content type must be detected.
func TestFSStaleCompressedFileInvalid(t *testing.T) {
	t.Parallel()

	root, compressRoot := t.TempDir(), t.TempDir()
	compressible := bytes.Repeat([]byte("compressible-data-"), 1000)
	fsRootTestWriteFiles(t, root, map[string][]byte{"noext": compressible})
	cacheDir := compressedCacheDir(root, compressRoot)
	cached := filepath.Join(cacheDir, "noext.fasthttp.gz")
	fsRootTestWriteFiles(t, cacheDir, map[string][]byte{"noext.fasthttp.gz": []byte("invalid gzip header")})
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(cached, old, old); err != nil {
		t.Fatal(err)
	}

	h := (&FS{Root: root, CompressRoot: compressRoot, Compress: true, SkipCache: true}).NewRequestHandler()
	resp := fsRootTestGet(t, h, "/noext", "gzip", "")
	if resp.status != StatusOK || resp.contentEncoding != "gzip" {
		t.Fatalf("status=%d encoding=%q, want a gzip response", resp.status, resp.contentEncoding)
	}
	if body, err := AppendGunzipBytes(nil, []byte(resp.body)); err != nil || !bytes.Equal(body, compressible) {
		t.Fatalf("unexpected body (gunzip error %v)", err)
	}
	if data, err := os.ReadFile(cached); err != nil || string(data) != resp.body {
		t.Fatalf("the stale copy wasn't replaced (read error %v)", err)
	}
}

// TestFSCompressedFileReplacedByOtherHandler checks that a handler keeps
// serving the version of a big compressed file it has cached after another
// handler replaced the file with a bigger one, and after the file is removed.
func TestFSCompressedFileReplacedByOtherHandler(t *testing.T) {
	t.Parallel()

	// Random numbers compress to under half their size.
	var newBody []byte
	rnd := rand.New(rand.NewSource(1))
	for len(newBody) < 16*maxSmallFileSize {
		newBody = fmt.Appendf(newBody, "%d ", rnd.Intn(100))
	}
	oldBody := newBody[:len(newBody)/2]

	for _, separate := range []bool{true, false} {
		root := t.TempDir()
		compressRoot, cacheDir := root, root
		if separate {
			compressRoot = t.TempDir()
			cacheDir = compressedCacheDir(root, compressRoot)
		}
		fsRootTestWriteFiles(t, root, map[string][]byte{"big.txt": oldBody})
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(root, "big.txt"), old, old); err != nil {
			t.Fatal(err)
		}
		// Closing stop releases the cached files, whose open handles would
		// otherwise keep t.TempDir cleanup from removing them on Windows.
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		newHandler := func() RequestHandler {
			return (&FS{Root: root, CompressRoot: compressRoot, Compress: true, CleanStop: stop}).NewRequestHandler()
		}
		get := func(h RequestHandler) *Response {
			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t: t})
			ctx.Request.SetRequestURI("/big.txt")
			ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
			h(&ctx)
			return &ctx.Response
		}
		check := func(resp *Response, want []byte) {
			t.Helper()
			var buf bytes.Buffer
			if _, err := resp.WriteTo(&buf); err != nil {
				t.Fatal(err)
			}
			var got Response
			if err := got.Read(bufio.NewReader(&buf)); err != nil {
				t.Fatal(err)
			}
			body, err := got.BodyUncompressed()
			if err != nil || !bytes.Equal(body, want) {
				t.Fatalf("got %d bytes, error %v, want %d bytes", len(body), err, len(want))
			}
		}

		if !separate {
			// Let h1 find the compressed file in Root rather than create it.
			check(get(newHandler()), oldBody)
		}
		h1, h2 := newHandler(), newHandler()
		inUse := get(h1)
		if r, ok := inUse.BodyStream().(*bigFileReader); !ok || r.ff.inCompressRoot != separate {
			t.Fatalf("separate=%v: unexpected body stream %T", separate, inUse.BodyStream())
		}
		inUseBody := make([]byte, maxSmallFileSize/2)
		if _, err := io.ReadFull(inUse.BodyStream(), inUseBody); err != nil {
			t.Fatal(err)
		}

		fsRootTestWriteFiles(t, root, map[string][]byte{"big.txt": newBody})
		// Windows may refuse to replace the open copy. The original is served then.
		check(get(h2), newBody)

		// The first reader is halfway through the file, so h1 needs another one.
		// That one must not move the offset of the first.
		check(get(h1), oldBody)
		inUseBody, err := io.ReadAll(io.MultiReader(bytes.NewReader(inUseBody), inUse.BodyStream()))
		if err != nil {
			t.Fatal(err)
		}
		inUseBody, err = AppendGunzipBytes(nil, inUseBody)
		if err != nil || !bytes.Equal(inUseBody, oldBody) {
			t.Fatalf("got %d bytes, error %v, want %d bytes", len(inUseBody), err, len(oldBody))
		}
		if err := inUse.CloseBodyStream(); err != nil {
			t.Fatal(err)
		}
		check(get(h1), oldBody)

		// Windows may refuse to remove the open file. It can be opened again then.
		inUse = get(h1)
		_ = os.Remove(filepath.Join(cacheDir, "big.txt.fasthttp.gz"))
		check(get(h1), oldBody)
		if err := inUse.CloseBodyStream(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFSStaleCompressedFileInUse checks that requests get the current contents
// while the stale compressed copy is open elsewhere. Windows may refuse to
// replace it then, and the original is served.
func TestFSStaleCompressedFileInUse(t *testing.T) {
	t.Parallel()

	compressible := bytes.Repeat([]byte("compressible-data-"), 1000)
	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		root, compressRoot := t.TempDir(), t.TempDir()
		fsRootTestWriteFiles(t, root, map[string][]byte{"app.js": compressible})
		cacheDir := compressedCacheDir(root, compressRoot)
		cached := filepath.Join(cacheDir, "app.js.fasthttp.gz")
		staleData := AppendGzipBytes(nil, []byte("stale cache"))
		fsRootTestWriteFiles(t, cacheDir, map[string][]byte{"app.js.fasthttp.gz": staleData})
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(cached, old, old); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(cached)
		if err != nil {
			t.Fatal(err)
		}

		h := (&FS{
			Root:                     root,
			CompressRoot:             compressRoot,
			Compress:                 true,
			SkipCache:                true,
			AllowSymlinksOutsideRoot: allowSymlinksOutsideRoot,
		}).NewRequestHandler()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				resp := fsRootTestGet(t, h, "/app.js", "gzip", "")
				body, err := []byte(resp.body), error(nil)
				if resp.contentEncoding == "gzip" {
					body, err = AppendGunzipBytes(nil, body)
				}
				if resp.status != StatusOK || err != nil || !bytes.Equal(body, compressible) {
					t.Errorf("AllowSymlinksOutsideRoot=%v: status=%d encoding=%q, gunzip error %v, want the current contents",
						allowSymlinksOutsideRoot, resp.status, resp.contentEncoding, err)
				}
			})
		}
		wg.Wait()

		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil || !bytes.Equal(data, staleData) {
			t.Errorf("AllowSymlinksOutsideRoot=%v: the open stale copy changed (read error %v)", allowSymlinksOutsideRoot, err)
		}
	}
}

func TestOSFSRoots(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	root := filepath.Join(base, "www")
	compressRoot := filepath.Join(base, "www-cache")
	sep := string(filepath.Separator)

	for _, tc := range []struct {
		name    string
		wantRel string // empty for a name outside root
	}{
		{name: root, wantRel: "."},
		{name: root + sep + "a.txt", wantRel: "a.txt"},
		{name: root + sep + sep + "a" + sep + "b.txt", wantRel: "a" + sep + "b.txt"},
		{name: root + "/index.html", wantRel: "index.html"},
		// A sibling whose name starts with the name of root.
		{name: compressRoot + sep + "a.txt"},
		{name: base + sep + "a.txt"},
		{name: root + ".fasthttp.gz"},
	} {
		rel, err := newOSRoot(root, false).rel(tc.name)
		if tc.wantRel == "" {
			if !errors.Is(err, iofs.ErrNotExist) {
				t.Fatalf("root %q, %q: got %q and %v, want an error for a path outside the root", root, tc.name, rel, err)
			}
			continue
		}
		if err != nil || rel != tc.wantRel {
			t.Fatalf("root %q, %q: got %q and %v, want %q", root, tc.name, rel, err, tc.wantRel)
		}
	}

	// Root and CompressRoot are confined independently of each other, and a
	// root that is empty or a whole volume isn't confined.
	volume := filepath.VolumeName(base)
	nested := filepath.Join(root, "cache")
	for _, tc := range []struct {
		root                     string
		compressRoot             string
		wantRoot                 string
		wantCompressRoot         string
		allowSymlinksOutsideRoot bool
	}{
		{root: root, compressRoot: root, wantRoot: root, wantCompressRoot: root},
		{root: root, compressRoot: compressRoot, wantRoot: root, wantCompressRoot: compressRoot},
		{root: root, compressRoot: nested, wantRoot: root, wantCompressRoot: nested},
		{root: nested, compressRoot: root, wantRoot: nested, wantCompressRoot: root},
		{root: root, compressRoot: "", wantRoot: root},
		{root: root, compressRoot: volume, wantRoot: root},
		{root: "", compressRoot: compressRoot, wantCompressRoot: compressRoot},
		{root: volume, compressRoot: compressRoot, wantCompressRoot: compressRoot},
		{root: "", compressRoot: ""},
		{root: root, compressRoot: compressRoot, allowSymlinksOutsideRoot: true},
	} {
		o := newOSFS(tc.root, tc.compressRoot, tc.allowSymlinksOutsideRoot)
		if o.root.dir != tc.wantRoot || o.compressRoot.dir != tc.wantCompressRoot {
			t.Fatalf("newOSFS(%q, %q, %v) confines paths to %q and %q, want %q and %q",
				tc.root, tc.compressRoot, tc.allowSymlinksOutsideRoot,
				o.root.dir, o.compressRoot.dir, tc.wantRoot, tc.wantCompressRoot)
		}
	}
}

// bigFileReader only gets sendfile when the file it reads is an *os.File.
func TestOSFSOpenReturnsOSFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	name := filepath.Join(root, "big.bin")
	if err := os.WriteFile(name, bytes.Repeat([]byte("x"), 2*maxSmallFileSize), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, allowSymlinksOutsideRoot := range []bool{false, true} {
		f, err := newOSFS(root, root, allowSymlinksOutsideRoot).Open(name)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := f.(*os.File)
		_ = f.Close()
		if !ok {
			t.Fatalf("AllowSymlinksOutsideRoot=%v: Open returned %T, want *os.File", allowSymlinksOutsideRoot, f)
		}
	}
}

func TestFSStripperTrimsToEmptyDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := (&FS{
		FS:             os.DirFS(dir),
		AllowEmptyRoot: true,
		IndexNames:     []string{"index.html"},
		PathRewrite:    NewPathSlashesStripper(2),
	}).NewRequestHandler()

	// Twice: the second answer comes from the cache.
	for range 2 {
		var ctx RequestCtx
		var req Request
		req.SetRequestURI("http://example.com/a/b/")
		ctx.Init(&req, nil, TestLogger{t})
		h(&ctx)
		if ctx.Response.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code %d, Location %q", ctx.Response.StatusCode(), ctx.Response.Header.Peek(HeaderLocation))
		}
	}
}

// shortWriter accepts at most n bytes and reports no error.
type shortWriter struct{ n int }

type errorWriter struct {
	n   int
	err error
}

func (w *errorWriter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		p = p[:w.n]
	}
	return len(p), w.err
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		p = p[:w.n]
	}
	return len(p), nil
}

func TestFSSmallFileWriteToShortWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	body := []byte("small file body for short write")
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		fs   *FS
	}{
		{name: "cached", fs: &FS{Root: dir}},
		{name: "skip cache", fs: &FS{Root: dir, SkipCache: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := tt.fs.NewRequestHandler()
			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t})
			ctx.Request.SetRequestURI("/small.txt")
			h(&ctx)
			defer func() {
				if err := ctx.Response.CloseBodyStream(); err != nil {
					t.Error(err)
				}
			}()

			stream := ctx.Response.BodyStream()
			r, ok := stream.(*fsSmallFileReader)
			if !ok {
				t.Fatalf("unexpected body stream %T. Expecting *fsSmallFileReader", stream)
			}

			w := &shortWriter{n: 4}
			n, err := r.WriteTo(w)
			if n != 4 {
				t.Errorf("wrote %d bytes, want 4", n)
			}
			if err != io.ErrShortWrite {
				t.Errorf("got %v, want io.ErrShortWrite", err)
			}
			if r.startPos != 4 {
				t.Errorf("startPos = %d, want 4", r.startPos)
			}
		})
	}
}

func TestFSSmallFileWriteToPreservesWriterError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("small file body"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := (&FS{Root: dir}).NewRequestHandler()
	var ctx RequestCtx
	ctx.Init(&Request{}, nil, TestLogger{t})
	ctx.Request.SetRequestURI("/small.txt")
	h(&ctx)
	defer func() {
		if err := ctx.Response.CloseBodyStream(); err != nil {
			t.Error(err)
		}
	}()

	r := ctx.Response.BodyStream().(*fsSmallFileReader) //nolint:forcetypeassert
	want := errors.New("write failed")
	w := &errorWriter{n: 4, err: want}
	if _, err := r.WriteTo(w); err != want {
		t.Errorf("got %v, want %v", err, want)
	}
}

// dataAndEOFFile returns data and io.EOF in the same ReadAt call. os.File
// does this when the file shrinks after its size was cached, so the loop in
// fsSmallFileReader.WriteTo must still honor the destination writer's error.
type dataAndEOFFile struct {
	data []byte
}

func (f *dataAndEOFFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	return n, io.EOF
}

func (f *dataAndEOFFile) Read(p []byte) (int, error)   { return 0, io.EOF }
func (f *dataAndEOFFile) Close() error                 { return nil }
func (f *dataAndEOFFile) Stat() (iofs.FileInfo, error) { return nil, errors.New("unused") }

var errTooManyWrites = errors.New("too many writes")

// plainWriter only implements io.Writer. bytes.Buffer implements io.ReaderFrom,
// which would bypass the ReadAt loop under test. The write count also bounds
// that loop so a regression fails instead of spinning on empty writes forever.
type plainWriter struct {
	b     bytes.Buffer
	calls int
}

func (w *plainWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > 3 {
		return 0, errTooManyWrites
	}
	return w.b.Write(p)
}

func TestFSSmallFileWriteToDataAndEOFShortWrite(t *testing.T) {
	ff := &fsFile{
		f:             &dataAndEOFFile{data: []byte("small file")},
		contentLength: 10,
	}
	r := &fsSmallFileReader{ff: ff}
	r.startPos = 0
	r.endPos = ff.contentLength

	w := &shortWriter{n: 4}
	n, err := r.WriteTo(w)
	if n != 4 {
		t.Errorf("wrote %d bytes, want 4", n)
	}
	if !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("got %v, want io.ErrShortWrite", err)
	}
	if r.startPos != 4 {
		t.Errorf("startPos = %d, want 4", r.startPos)
	}
}

func TestFSSmallFileWriteToDataAndEOFPreservesWriterError(t *testing.T) {
	ff := &fsFile{
		f:             &dataAndEOFFile{data: []byte("small file")},
		contentLength: 10,
	}
	r := &fsSmallFileReader{ff: ff}
	r.endPos = ff.contentLength

	want := errors.New("write failed")
	w := &errorWriter{n: 4, err: want}
	_, err := r.WriteTo(w)
	if !errors.Is(err, want) {
		t.Errorf("got %v, want the original writer error", err)
	}
	if errors.Is(err, io.ErrShortWrite) {
		t.Errorf("original writer error was replaced: %v", err)
	}
}

// dataAndEOFFile can also stand in for an io.PipeReader: ReadAt returns data
// together with io.EOF, and the destination writer may return io.EOF after a
// partial write (CloseWithError(io.EOF)). Only the EOF originating from ReadAt
// may be cleared; an EOF returned by the writer must reach the caller so a
// partially copied file is not reported as a clean success.
func TestFSSmallFileWriteToKeepsWriterEOF(t *testing.T) {
	ff := &fsFile{
		f:             &dataAndEOFFile{data: []byte("small file")},
		contentLength: 10,
	}
	r := &fsSmallFileReader{ff: ff}
	r.endPos = ff.contentLength

	w := &errorWriter{n: 4, err: io.EOF}
	n, err := r.WriteTo(w)
	if n != 4 {
		t.Errorf("wrote %d bytes, want 4", n)
	}
	if err != io.EOF {
		t.Errorf("got %v, want io.EOF from the destination writer", err)
	}
	if r.startPos != 4 {
		t.Errorf("startPos = %d, want 4", r.startPos)
	}
}

// A clean copy must still report success when the cached endPos is past the
// end of a file that shrank: the io.EOF from ReadAt is not an error to the
// caller, and the loop must stop instead of issuing empty writes forever.
// Use a destination that only implements io.Writer: bytes.Buffer implements
// io.ReaderFrom, which bypasses this loop entirely.
func TestFSSmallFileWriteToClearsReadAtEOF(t *testing.T) {
	ff := &fsFile{
		f:             &dataAndEOFFile{data: []byte("small file")},
		contentLength: 10,
	}
	r := &fsSmallFileReader{ff: ff}
	r.endPos = 20 // stale cached size; the file now holds only 10 bytes

	w := &plainWriter{}
	n, err := r.WriteTo(w)
	if err != nil {
		t.Errorf("got %v, want nil after a complete copy", err)
	}
	if n != 10 || w.b.String() != "small file" {
		t.Errorf("wrote %d bytes %q, want 10 bytes %q", n, w.b.String(), "small file")
	}
	if w.calls != 1 {
		t.Errorf("destination was written %d times, want 1 (no empty writes after source EOF)", w.calls)
	}
	if r.startPos != 10 {
		t.Errorf("startPos = %d, want 10", r.startPos)
	}
}

func TestFSCompressedFileSuffixesWithoutZstd(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	original := []byte(strings.Repeat("original file content ", 100))
	precompressed := []byte(strings.Repeat("precompressed sibling ", 100))
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt.gz"), AppendGzipBytes(nil, precompressed), 0o600); err != nil {
		t.Fatal(err)
	}

	// A map written before zstd support was added.
	fs := &FS{
		Root:     dir,
		Compress: true,
		CompressedFileSuffixes: map[string]string{
			"gzip": ".gz",
			"br":   ".br",
		},
	}
	h := fs.NewRequestHandler()

	var ctx RequestCtx
	ctx.Request.SetRequestURI("/a.txt")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
	h(&ctx)

	if ce := string(ctx.Response.Header.ContentEncoding()); ce != "gzip" {
		t.Fatalf("unexpected Content-Encoding %q", ce)
	}
	body, err := ctx.Response.BodyGunzip()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, precompressed) {
		t.Fatalf("served %q..., want the a.txt.gz sibling", body[:22])
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt"+FSCompressedFileSuffixes["gzip"])); err == nil {
		t.Fatal("FS wrote its own compressed copy instead of using the .gz suffix")
	}
}

func TestFSCompressedFileSuffixesGlobalWithoutZstd(t *testing.T) {
	// Not parallel: it changes the global FSCompressedFileSuffixes.
	saved := FSCompressedFileSuffixes
	FSCompressedFileSuffixes = map[string]string{
		"gzip": ".fasthttp.gz",
		"br":   ".fasthttp.br",
	}
	defer func() { FSCompressedFileSuffixes = saved }()

	dir := t.TempDir()
	original := []byte(strings.Repeat("original file content ", 100))
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), original, 0o600); err != nil {
		t.Fatal(err)
	}

	fs := &FS{
		Root:         dir,
		Compress:     true,
		CompressZstd: true,
		CompressedFileSuffixes: map[string]string{
			"gzip": ".fasthttp.gz",
			"br":   ".fasthttp.br",
			"zstd": ".fasthttp.zst",
		},
	}
	h := fs.NewRequestHandler()

	var ctx RequestCtx
	ctx.Request.SetRequestURI("/a.txt")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "zstd")
	h(&ctx)

	if ce := string(ctx.Response.Header.ContentEncoding()); ce != "zstd" {
		t.Fatalf("unexpected Content-Encoding %q", ce)
	}
	body, err := ctx.Response.BodyUnzstd()
	if err != nil {
		t.Fatalf("cannot decompress the zstd response: %v", err)
	}
	if !bytes.Equal(body, original) {
		t.Fatalf("decompressed body differs from a.txt")
	}
}

func TestFSCompressedFileSuffixesCollisionDropsExtraKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "document.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	// gzip and br collide, so the defaults replace the whole map,
	// including the unknown "other" key.
	fs := &FS{
		Root:               dir,
		GenerateIndexPages: true,
		CompressedFileSuffixes: map[string]string{
			"gzip":  ".gz",
			"br":    ".gz",
			"other": ".txt",
		},
	}
	h := fs.NewRequestHandler()

	var ctx RequestCtx
	ctx.Request.SetRequestURI("/")
	h(&ctx)

	if sc := ctx.Response.StatusCode(); sc != StatusOK {
		t.Fatalf("unexpected status code %d", sc)
	}
	if !bytes.Contains(ctx.Response.Body(), []byte("document.txt")) {
		t.Fatalf("document.txt missing from the directory index:\n%s", ctx.Response.Body())
	}
}

func TestFSFilesystemRootDirectory(t *testing.T) {
	// This test can't run parallel as it changes the working directory.
	t.Chdir(t.TempDir())
	const name = "only-in-cwd.txt"
	if err := os.WriteFile(name, []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// "/", or a drive root such as `C:\` on Windows.
	root := filepath.VolumeName(cwd) + string(filepath.Separator)

	// The index name exists in the working directory only, so the root gets a
	// generated listing.
	newHandler := func(fs *FS) RequestHandler {
		fs.IndexNames = []string{name}
		fs.GenerateIndexPages = true
		fs.SkipCache = true
		return fs.NewRequestHandler()
	}

	for desc, handler := range map[string]RequestHandler{
		"root":       newHandler(&FS{Root: root}),
		"empty root": newHandler(&FS{AllowEmptyRoot: true}),
		"ServeFile":  func(ctx *RequestCtx) { ServeFile(ctx, root) },
	} {
		var ctx RequestCtx
		var req Request
		req.SetRequestURI("http://foobar.com/")
		ctx.Init(&req, nil, TestLogger{t: t})
		handler(&ctx)

		if sc := ctx.Response.StatusCode(); sc != StatusOK {
			t.Errorf("%s: unexpected status code %d", desc, sc)
		}
		if bytes.Contains(ctx.Response.Body(), []byte(name)) {
			t.Errorf("%s: served the working directory instead of the root:\n%s", desc, ctx.Response.Body())
		}
	}
}
