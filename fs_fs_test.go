package fasthttp

import (
	"archive/zip"
	"bufio"
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/valyala/fasthttp/fasthttputil"
)

//go:embed fasthttputil fs.go README.md testdata examples
var fsTestFilesystem embed.FS

func TestFSServeFileHead(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.Header.SetMethod(MethodHead)
	req.SetRequestURI("http://foobar.com/baz")
	ctx.Init(&req, nil, nil)

	ServeFS(&ctx, fsTestFilesystem, "fs.go")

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

func TestServeFSCreatesNoCacheCleaner(t *testing.T) {
	testFS := fstest.MapFS{
		"index.txt": {Data: []byte("body")},
	}

	runtime.GC()
	before := runtime.NumGoroutine()

	const calls = 25
	for range calls {
		var ctx RequestCtx
		var req Request
		req.SetRequestURI("http://foobar.com/original")
		ctx.Init(&req, nil, TestLogger{t})

		ServeFS(&ctx, testFS, "index.txt")
		if ctx.Response.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code %d. expecting %d", ctx.Response.StatusCode(), StatusOK)
		}
	}

	// ServeFS skips the cache, so the expected delta is 0 without any GC. The
	// slack absorbs unrelated test goroutines dying around the sample.
	if leaked := runtime.NumGoroutine() - before; leaked > 3 {
		t.Fatalf("ServeFS started %d cache cleaner goroutines; expected none", leaked)
	}
}

func TestFSCacheCleanerIsReclaimed(t *testing.T) {
	testFS := fstest.MapFS{
		"index.txt": {Data: []byte("body")},
	}

	runtime.GC()
	before := runtime.NumGoroutine()

	const handlers = 25
	for range handlers {
		h := (&FS{FS: testFS, AllowEmptyRoot: true}).NewRequestHandler()

		var ctx RequestCtx
		var req Request
		req.SetRequestURI("http://foobar.com/index.txt")
		ctx.Init(&req, nil, TestLogger{t})

		h(&ctx)
		if ctx.Response.StatusCode() != StatusOK {
			t.Fatalf("unexpected status code %d. expecting %d", ctx.Response.StatusCode(), StatusOK)
		}
	}

	// A cached FS does start a cleaner, so this one has to wait for the cleanup
	// registered in initRequestHandler to run.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		runtime.Gosched()

		if leaked := runtime.NumGoroutine() - before; leaked <= 3 {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	if leaked := runtime.NumGoroutine() - before; leaked > 3 {
		t.Fatalf("cache cleaners of %d discarded handlers were not reclaimed; %d goroutines left", handlers, leaked)
	}
}

func TestServeFSLiteral(t *testing.T) {
	t.Parallel()

	testFS := fstest.MapFS{
		"space name.txt":     {Data: []byte("space")},
		"hash#name.txt":      {Data: []byte("hash")},
		"percent%61name.txt": {Data: []byte("percent")},
		"query?name.txt":     {Data: []byte("query")},
	}

	for name, file := range testFS {
		t.Run(name, func(t *testing.T) {
			var ctx RequestCtx
			var req Request
			req.SetRequestURI("http://foobar.com/original")
			ctx.Init(&req, nil, nil)

			ServeFSLiteral(&ctx, testFS, name)

			resp := readResponseFromCtx(t, &ctx, false)
			if resp.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d. expecting %d", resp.StatusCode(), StatusOK)
			}
			if !bytes.Equal(resp.Body(), file.Data) {
				t.Fatalf("unexpected body %q. expecting %q", resp.Body(), file.Data)
			}
		})
	}
}

func TestServeFSSpecialCharsNotLiteral(t *testing.T) {
	t.Parallel()

	testFS := fstest.MapFS{
		"hash#name.txt":      {Data: []byte("hash")},
		"percent%61name.txt": {Data: []byte("percent")},
		"query?name.txt":     {Data: []byte("query")},
	}

	for name := range testFS {
		t.Run(name, func(t *testing.T) {
			var ctx RequestCtx
			var req Request
			req.SetRequestURI("http://foobar.com/original")
			ctx.Init(&req, nil, TestLogger{t})

			ServeFS(&ctx, testFS, name)

			resp := readResponseFromCtx(t, &ctx, false)
			if resp.StatusCode() == StatusOK {
				t.Fatalf("ServeFS should fail for special-character path %q without literal mode, but got 200", name)
			}
		})
	}
}

func TestFSServeFileCompressed(t *testing.T) {
	t.Parallel()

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
	ServeFS(&ctx, fsTestFilesystem, "fs.go")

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
		t.Fatalf("unexpected 'Content-Encoding' %q. Expecting %q", string(ce), "br")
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
		t.Fatalf("unexpected body: len=%d. Expected len=%d", len(body), len(expectedBody))
	}

	// should prefer zstd over gzip and ignore unknown encoding
	ctx.Request.Reset()
	ctx.Request.SetRequestURI("http://foobar.com/baz")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, zstd, wompwomp")
	ServeFS(&ctx, fsTestFilesystem, "fs.go")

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
		t.Fatalf("unexpected body: len=%d. Expected len=%d", len(body), len(expectedBody))
	}

	// should prefer gzip and ignore unknown encoding
	ctx.Request.Reset()
	ctx.Request.SetRequestURI("http://foobar.com/baz")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, wompwomp")
	ServeFS(&ctx, fsTestFilesystem, "fs.go")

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
		t.Fatalf("unexpected body: len=%d. Expected len=%d", len(body), len(expectedBody))
	}
}

func TestFSServeFileUncompressed(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, nil)

	var resp Response

	expectedBody, err := getFileContents("/fs.go")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ctx.Request.SetRequestURI("http://foobar.com/baz")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip, zstd, br, wompwomp")
	ServeFileUncompressed(&ctx, "fs.go")

	s := ctx.Response.String()
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err = resp.Read(br); err != nil {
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
}

func TestFSFSByteRangeConcurrent(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:              fsTestFilesystem,
		Root:            "",
		AcceptByteRange: true,
		CleanStop:       stop,
	}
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

func TestFSFSByteRangeSingleThread(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:              fsTestFilesystem,
		Root:            ".",
		AcceptByteRange: true,
		CleanStop:       stop,
	}
	h := fs.NewRequestHandler()

	testFSByteRange(t, h, "/fs.go")
	testFSByteRange(t, h, "/README.md")
}

func TestFSFSCompressConcurrent(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:                 fsTestFilesystem,
		Root:               ".",
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	}
	h := fs.NewRequestHandler()

	concurrency := 4
	ch := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			for range 5 {
				testFSFSCompress(t, h, "/fs.go")
				testFSFSCompress(t, h, "/examples/")
				testFSFSCompress(t, h, "/README.md")
			}
			ch <- struct{}{}
		}()
	}

	for range concurrency {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second * 4)):
			t.Fatalf("timeout")
		}
	}
}

func TestFSFSCompressSingleThread(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:                 fsTestFilesystem,
		Root:               ".",
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	}
	h := fs.NewRequestHandler()

	testFSFSCompress(t, h, "/fs.go")
	testFSFSCompress(t, h, "/examples/")
	testFSFSCompress(t, h, "/README.md")
}

func testFSFSCompress(t *testing.T, h RequestHandler, filePath string) {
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
		t.Fatalf("unexpected 'Content-Encoding' %q. Expecting %q. filePath=%q", string(ce), "br", filePath)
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
		t.Fatalf("unexpected 'Content-Encoding' %q. Expecting %q. filePath=%q", string(ce), "zstd", filePath)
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
		t.Fatalf("unexpected 'Content-Encoding' %q. Expecting %q. filePath=%q", string(ce), "gzip", filePath)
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

func TestFSServeFileContentType(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://foobar.com/baz")
	ctx.Init(&req, nil, nil)

	ServeFS(&ctx, fsTestFilesystem, "testdata/test.png")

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

func TestFSServeFileDirectoryRedirect(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.SetRequestURI("http://foobar.com")
	ctx.Init(&req, nil, nil)

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFS(&ctx, fsTestFilesystem, "fasthttputil")
	if ctx.Response.StatusCode() != StatusFound {
		t.Fatalf("Unexpected status code %d for directory '/fasthttputil' without trailing slash. Expecting %d.", ctx.Response.StatusCode(), StatusFound)
	}

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFS(&ctx, fsTestFilesystem, "fasthttputil/")
	if ctx.Response.StatusCode() != StatusOK {
		t.Fatalf("Unexpected status code %d for directory '/fasthttputil/' with trailing slash. Expecting %d.", ctx.Response.StatusCode(), StatusOK)
	}

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFS(&ctx, fsTestFilesystem, "fs.go")
	if ctx.Response.StatusCode() != StatusOK {
		t.Fatalf("Unexpected status code %d for file '/fs.go'. Expecting %d.", ctx.Response.StatusCode(), StatusOK)
	}
}

var dirTestFilesystem = os.DirFS(".")

func TestDirFSServeFileHead(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.Header.SetMethod(MethodHead)
	req.SetRequestURI("http://foobar.com/baz")
	ctx.Init(&req, nil, nil)

	ServeFS(&ctx, dirTestFilesystem, "fs.go")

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

func TestDirFSServeFileCompressed(t *testing.T) {
	t.Parallel()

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
	ServeFS(&ctx, dirTestFilesystem, "fs.go")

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
		t.Fatalf("unexpected 'Content-Encoding' %q. Expecting %q", string(ce), "br")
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
	ServeFS(&ctx, dirTestFilesystem, "fs.go")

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
	ServeFS(&ctx, dirTestFilesystem, "fs.go")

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

func TestDirFSFSByteRangeConcurrent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}

	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:              dirTestFilesystem,
		Root:            "",
		AcceptByteRange: true,
		CleanStop:       stop,
	}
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

func TestDirFSFSByteRangeSingleThread(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:              dirTestFilesystem,
		Root:            ".",
		AcceptByteRange: true,
		CleanStop:       stop,
	}
	h := fs.NewRequestHandler()

	testFSByteRange(t, h, "/fs.go")
	testFSByteRange(t, h, "/README.md")
}

func TestDirFSFSCompressConcurrent(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:                 dirTestFilesystem,
		Root:               ".",
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	}
	h := fs.NewRequestHandler()

	concurrency := 4
	ch := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			for range 5 {
				testFSFSCompress(t, h, "/fs.go")
				testFSFSCompress(t, h, "/examples/")
				testFSFSCompress(t, h, "/README.md")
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

func TestDirFSFSCompressSingleThread(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		FS:                 dirTestFilesystem,
		Root:               ".",
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		CleanStop:          stop,
	}
	h := fs.NewRequestHandler()

	testFSFSCompress(t, h, "/fs.go")
	testFSFSCompress(t, h, "/examples/")
	testFSFSCompress(t, h, "/README.md")
}

func TestDirFSServeFileContentType(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.Header.SetMethod(MethodGet)
	req.SetRequestURI("http://foobar.com/baz")
	ctx.Init(&req, nil, nil)

	ServeFS(&ctx, dirTestFilesystem, "testdata/test.png")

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

func TestDirFSServeFileDirectoryRedirect(t *testing.T) {
	t.Parallel()

	var ctx RequestCtx
	var req Request
	req.SetRequestURI("http://foobar.com")
	ctx.Init(&req, nil, nil)

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFS(&ctx, dirTestFilesystem, "fasthttputil")
	if ctx.Response.StatusCode() != StatusFound {
		t.Fatalf("Unexpected status code %d for directory '/fasthttputil' without trailing slash. Expecting %d.", ctx.Response.StatusCode(), StatusFound)
	}

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFS(&ctx, dirTestFilesystem, "fasthttputil/")
	if ctx.Response.StatusCode() != StatusOK {
		t.Fatalf("Unexpected status code %d for directory '/fasthttputil/' with trailing slash. Expecting %d.", ctx.Response.StatusCode(), StatusOK)
	}

	ctx.Request.Reset()
	ctx.Response.Reset()
	ServeFS(&ctx, dirTestFilesystem, "fs.go")
	if ctx.Response.StatusCode() != StatusOK {
		t.Fatalf("Unexpected status code %d for file '/fs.go'. Expecting %d.", ctx.Response.StatusCode(), StatusOK)
	}
}

func TestFSFSGenerateIndexOsDirFS(t *testing.T) {
	t.Parallel()

	t.Run("dir fs", func(t *testing.T) {
		t.Parallel()

		fs := &FS{
			FS:                 dirTestFilesystem,
			Root:               ".",
			GenerateIndexPages: true,
		}
		h := fs.NewRequestHandler()

		var ctx RequestCtx
		var req Request
		ctx.Init(&req, nil, nil)

		h(&ctx)

		cases := []string{"/", "//", ""}
		for _, c := range cases {
			ctx.Request.Reset()
			ctx.Response.Reset()

			req.Header.SetMethod(MethodGet)
			req.SetRequestURI("http://foobar.com" + c)
			h(&ctx)

			if ctx.Response.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d for path %q. Expecting %d", ctx.Response.StatusCode(), c, StatusOK)
			}

			if !bytes.Contains(ctx.Response.Body(), []byte("fasthttputil")) {
				t.Fatalf("unexpected body %q. Expecting to contain %q", ctx.Response.Body(), "fasthttputil")
			}

			if !bytes.Contains(ctx.Response.Body(), []byte("fs.go")) {
				t.Fatalf("unexpected body %q. Expecting to contain %q", ctx.Response.Body(), "fs.go")
			}
		}
	})

	t.Run("embed fs", func(t *testing.T) {
		t.Parallel()

		fs := &FS{
			FS:                 fsTestFilesystem,
			Root:               ".",
			GenerateIndexPages: true,
		}
		h := fs.NewRequestHandler()

		var ctx RequestCtx
		var req Request
		ctx.Init(&req, nil, nil)

		h(&ctx)

		cases := []string{"/", "//", ""}
		for _, c := range cases {
			ctx.Request.Reset()
			ctx.Response.Reset()

			req.Header.SetMethod(MethodGet)
			req.SetRequestURI("http://foobar.com" + c)
			h(&ctx)

			if ctx.Response.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d for path %q. Expecting %d", ctx.Response.StatusCode(), c, StatusOK)
			}

			if !bytes.Contains(ctx.Response.Body(), []byte("fasthttputil")) {
				t.Fatalf("unexpected body %q. Expecting to contain %q", ctx.Response.Body(), "fasthttputil")
			}

			if !bytes.Contains(ctx.Response.Body(), []byte("fs.go")) {
				t.Fatalf("unexpected body %q. Expecting to contain %q", ctx.Response.Body(), "fs.go")
			}
		}
	})
}

func TestFSRootEnforcement(t *testing.T) {
	t.Parallel()

	memFS := fstest.MapFS{
		"public/index.html":  {Data: []byte("<h1>Public</h1>")},
		"secret/admin.json":  {Data: []byte(`{"admin": true, "key": "s3cret"}`)},
		"public/nested/info": {Data: []byte("nested")},
	}

	// Skip dirfs subtests on Windows: the FS handler pools open file handles
	// (via bigFileReader) which prevents t.TempDir cleanup.
	// The mapfs subtests exercise the same root enforcement logic.
	var tmpDir string
	if runtime.GOOS != "windows" {
		tmpDir = t.TempDir()
		if err := os.MkdirAll(filepath.Join(tmpDir, "public"), 0o755); err != nil {
			t.Fatalf("cannot create public dir: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(tmpDir, "secret"), 0o755); err != nil {
			t.Fatalf("cannot create secret dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "public", "index.html"), []byte("<h1>Public</h1>"), 0o644); err != nil {
			t.Fatalf("cannot create public index: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "secret", "admin.json"), []byte(`{"admin": true, "key": "s3cret"}`), 0o644); err != nil {
			t.Fatalf("cannot create secret admin file: %v", err)
		}
	}

	type testCase struct {
		name        string
		root        string
		filesystem  fs.FS
		pathRewrite PathRewriteFunc
	}

	cases := make([]testCase, 0, 9)
	for _, root := range []string{"public", "public/", "./public", "/public"} {
		cases = append(cases, testCase{
			name:       "mapfs/" + root,
			root:       root,
			filesystem: memFS,
		})
		if tmpDir != "" {
			cases = append(cases, testCase{
				name:       "dirfs/" + root,
				root:       root,
				filesystem: os.DirFS(tmpDir),
			})
		}
	}

	cases = append(cases, testCase{
		name:       "mapfs/pathrewrite-no-leading-slash",
		root:       "./public/",
		filesystem: memFS,
		pathRewrite: func(ctx *RequestCtx) []byte {
			return bytes.TrimPrefix(ctx.Path(), []byte("/"))
		},
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stop := make(chan struct{})
			defer close(stop)

			fs := &FS{
				Root:           tc.root,
				FS:             tc.filesystem,
				AllowEmptyRoot: true,
				CleanStop:      stop,
				PathRewrite:    tc.pathRewrite,
			}
			h := fs.NewRequestHandler()

			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t: t})

			checkStatus := func(uri string, expected int) {
				ctx.Request.Reset()
				ctx.Response.Reset()
				ctx.Request.SetRequestURI(uri)
				h(&ctx)
				if ctx.Response.StatusCode() != expected {
					t.Fatalf("unexpected status code for %s: %d. Expecting %d", uri, ctx.Response.StatusCode(), expected)
				}
			}

			checkStatus("http://localhost/index.html", StatusOK)
			checkStatus("http://localhost/secret/admin.json", StatusNotFound)
		})
	}
}

func TestHasDotDotPathSegment(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		path     string
		expected bool
	}{
		{path: "", expected: false},
		{path: ".", expected: false},
		{path: "..", expected: true},
		{path: "../secret.txt", expected: true},
		{path: "/../secret.txt", expected: true},
		{path: "nested/../info", expected: true},
		{path: "nested/..", expected: true},
		{path: "nested/..hidden/info", expected: false},
		{path: "nested..", expected: false},
		{path: "/index.html", expected: false},
	}

	if filepath.Separator == '\\' {
		testCases = append(testCases,
			struct {
				path     string
				expected bool
			}{path: `..\secret.txt`, expected: true},
			struct {
				path     string
				expected bool
			}{path: `nested\..\info`, expected: true},
		)
	}

	for _, tc := range testCases {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()

			if got := hasDotDotPathSegment([]byte(tc.path)); got != tc.expected {
				t.Fatalf("unexpected result for %q: got %v expected %v", tc.path, got, tc.expected)
			}
		})
	}
}

func TestFSPathRewriteRejectsDotDotSegments(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	publicDir := filepath.Join(tmpDir, "public")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatalf("cannot create public dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "index.html"), []byte("<h1>Public</h1>"), 0o644); err != nil {
		t.Fatalf("cannot create public index: %v", err)
	}
	secretPath := filepath.Join(tmpDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatalf("cannot create secret file: %v", err)
	}

	type testCase struct {
		name        string
		pathRewrite PathRewriteFunc
		requestURI  string
	}

	testCases := []testCase{
		{
			name:        "prefix-stripper-leading-dotdot",
			pathRewrite: NewPathPrefixStripper(len("/static/")),
			requestURI:  "http://localhost/aaaaaaa../secret.txt",
		},
		{
			name: "custom-leading-dotdot",
			pathRewrite: func(ctx *RequestCtx) []byte {
				return []byte("../secret.txt")
			},
			requestURI: "http://localhost/ignored",
		},
		{
			name: "custom-trailing-dotdot",
			pathRewrite: func(ctx *RequestCtx) []byte {
				return []byte("nested/..")
			},
			requestURI: "http://localhost/ignored",
		},
		{
			name: "custom-exact-dotdot",
			pathRewrite: func(ctx *RequestCtx) []byte {
				return []byte("..")
			},
			requestURI: "http://localhost/ignored",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stop := make(chan struct{})
			defer close(stop)

			fs := &FS{
				Root:           publicDir,
				AllowEmptyRoot: true,
				CleanStop:      stop,
				PathRewrite:    tc.pathRewrite,
			}
			h := fs.NewRequestHandler()

			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t: t})
			ctx.Request.SetRequestURI(tc.requestURI)

			h(&ctx)

			if ctx.Response.StatusCode() != StatusInternalServerError {
				t.Fatalf("unexpected status code for %s: %d. Expecting %d", tc.name, ctx.Response.StatusCode(), StatusInternalServerError)
			}
			if bytes.Contains(ctx.Response.Body(), []byte("TOP_SECRET")) {
				t.Fatalf("unexpected secret disclosure for %s", tc.name)
			}
		})
	}
}

// Windows accepts both slashes as separators. Mixed parent segments must
// stay inside the file server root.
// See https://github.com/valyala/fasthttp/issues/1691.
func TestFSServeRejectsBackslashDotDotSegments(t *testing.T) {
	if filepath.Separator != '\\' {
		t.Skip("backslash path separator is Windows only")
	}
	t.Parallel()

	tmpDir := t.TempDir()
	publicDir := filepath.Join(tmpDir, "public")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatalf("cannot create public dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "index.html"), []byte("<h1>Public</h1>"), 0o644); err != nil {
		t.Fatalf("cannot create public index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "secret.txt"), []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatalf("cannot create secret file: %v", err)
	}

	requestURIs := []string{
		`http://localhost/\../secret.txt`,
		`http://localhost/\../\../secret.txt`,
		`http://localhost/public/\../\../secret.txt`,
	}

	stop := make(chan struct{})
	defer close(stop)

	fs := &FS{
		Root:      publicDir,
		CleanStop: stop,
	}
	h := fs.NewRequestHandler()

	for _, uri := range requestURIs {
		t.Run(uri, func(t *testing.T) {
			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t: t})
			ctx.Request.SetRequestURI(uri)

			h(&ctx)

			if ctx.Response.StatusCode() != StatusNotFound {
				t.Fatalf("unexpected status code for %q: %d. Expecting %d", uri, ctx.Response.StatusCode(), StatusNotFound)
			}
			if bytes.Contains(ctx.Response.Body(), []byte("TOP_SECRET")) {
				t.Fatalf("unexpected secret disclosure for %q", uri)
			}
		})
	}
}

func TestFSGenerateETagFS(t *testing.T) {
	t.Parallel()

	mtime := time.Unix(1700000000, 0)
	testFS := fstest.MapFS{
		"file.txt":     {Data: []byte("body"), ModTime: mtime},
		"no-mtime.txt": {Data: []byte("body")},
	}
	h := (&FS{FS: testFS, AllowEmptyRoot: true, GenerateETag: true, SkipCache: true}).NewRequestHandler()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, TestLogger{t})
	ctx.Request.SetRequestURI("/file.txt")
	h(&ctx)
	expectedETag := `W/"6553f100-4"`
	if etag := string(ctx.Response.Header.Peek(HeaderETag)); etag != expectedETag {
		t.Fatalf("unexpected ETag: %q. Expecting %q", etag, expectedETag)
	}

	// A size-only tag can't detect changes, so no ETag is sent without a modification time.
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.SetRequestURI("/no-mtime.txt")
	h(&ctx)
	if ctx.Response.StatusCode() != StatusOK {
		t.Fatalf("unexpected status code: %d. Expecting %d", ctx.Response.StatusCode(), StatusOK)
	}
	if etag := ctx.Response.Header.Peek(HeaderETag); len(etag) > 0 {
		t.Fatalf("unexpected ETag: %q", etag)
	}
}

func TestFSFSUnknownModTime(t *testing.T) {
	t.Parallel()

	// A filesystem without modification times reports the zero time for every
	// file, embed.FS among them. That is no date to send as Last-Modified or
	// to compare a validator against: it stays the same when the file changes.
	const body = "body"
	testFS := fstest.MapFS{
		"zero.txt":  {Data: []byte(body)},
		"epoch.txt": {Data: []byte(body), ModTime: time.Unix(0, 0)},
	}
	zeroDate := string(AppendHTTPDate(nil, time.Time{}))
	now := string(AppendHTTPDate(nil, time.Now()))

	tests := []struct {
		name   string
		fsys   fs.FS
		path   string
		header string
		value  string
	}{
		{name: "no validator", fsys: testFS, path: "/zero.txt"},
		{name: "If-Modified-Since", fsys: testFS, path: "/zero.txt", header: HeaderIfModifiedSince, value: now},
		{name: "If-Modified-Since with the zero time", fsys: testFS, path: "/zero.txt", header: HeaderIfModifiedSince, value: zeroDate},
		{name: "If-Range with the zero time", fsys: testFS, path: "/zero.txt", header: HeaderIfRange, value: zeroDate},
		{name: "Unix epoch", fsys: testFS, path: "/epoch.txt", header: HeaderIfModifiedSince, value: now},
		{name: "embed.FS", fsys: fsTestFilesystem, path: "/fs.go", header: HeaderIfModifiedSince, value: now},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := (&FS{FS: tt.fsys, AllowEmptyRoot: true, AcceptByteRange: true}).NewRequestHandler()

			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t})
			ctx.Request.SetRequestURI(tt.path)
			if tt.header != "" {
				ctx.Request.Header.Set(tt.header, tt.value)
			}
			if tt.header == HeaderIfRange {
				ctx.Request.Header.Set(HeaderRange, "bytes=0-1")
			}
			h(&ctx)

			resp := readResponseFromCtx(t, &ctx, false)
			if resp.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
			}
			if len(resp.Body()) == 0 {
				t.Fatal("unexpected empty body")
			}
			if lastModified := resp.Header.Peek(HeaderLastModified); len(lastModified) > 0 {
				t.Fatalf("unexpected Last-Modified: %q", lastModified)
			}
		})
	}
}

func TestFSFSOldModTime(t *testing.T) {
	t.Parallel()

	// Only the zero time and the Unix epoch itself mean an unknown
	// modification time. Earlier times and times within the first second
	// after the epoch are valid dates to send and to revalidate against.
	tests := []struct {
		modTime time.Time
		name    string
	}{
		{name: "before the Unix epoch", modTime: time.Date(1969, time.July, 20, 20, 17, 40, 0, time.UTC)},
		{name: "half a second after the Unix epoch", modTime: time.Unix(0, int64(time.Second/2))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			testFS := fstest.MapFS{"file.txt": {Data: []byte("body"), ModTime: tt.modTime}}
			h := (&FS{FS: testFS, AllowEmptyRoot: true}).NewRequestHandler()

			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t})
			ctx.Request.SetRequestURI("/file.txt")
			h(&ctx)

			resp := readResponseFromCtx(t, &ctx, false)
			if resp.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
			}
			lastModified := string(resp.Header.Peek(HeaderLastModified))
			if want := string(AppendHTTPDate(nil, tt.modTime)); lastModified != want {
				t.Fatalf("unexpected Last-Modified %q. Expecting %q", lastModified, want)
			}

			ctx.Init(&Request{}, nil, TestLogger{t})
			ctx.Request.SetRequestURI("/file.txt")
			ctx.Request.Header.Set(HeaderIfModifiedSince, lastModified)
			h(&ctx)

			resp = readResponseFromCtx(t, &ctx, true)
			if resp.StatusCode() != StatusNotModified {
				t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusNotModified)
			}
		})
	}
}

func TestFSFileClosedOnReadHeaderError(t *testing.T) {
	t.Parallel()

	// The original filename has no extension, so FS must detect its content type.
	name := "file" + FSCompressedFileSuffixes["gzip"]
	testFS := fstest.MapFS{name: {Data: []byte("not gzip")}}
	f, err := testFS.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	file := &seekFile{File: f}
	h := &fsHandler{compressedFileSuffixes: FSCompressedFileSuffixes}
	if _, err := h.newCompressedFSFile(file, fi, name, "gzip"); err == nil {
		t.Fatal("expected an error for invalid gzip data")
	}
	if file.closes != 1 {
		t.Fatalf("file closed %d times. Expecting 1", file.closes)
	}
}

func TestFSFSSmallFileServedFromMemory(t *testing.T) {
	t.Parallel()

	body := []byte("small file body")
	testFS := fstest.MapFS{
		"file.txt": {Data: body},
	}

	tests := []struct {
		name          string
		fsys          fs.FS
		inMemory      bool
		contentLength int
	}{
		{name: "read at", fsys: testFS, inMemory: true, contentLength: len(body)},
		// Stat reports more bytes than the file holds, as it does for a file
		// that shrank since.
		{name: "shrunk", fsys: fileWrapFS{FS: testFS, extraSize: 1}, inMemory: true, contentLength: len(body)},
		// Without ReadAt the file keeps being read on every request.
		{name: "no read at", fsys: fileWrapFS{FS: testFS}, inMemory: false, contentLength: len(body)},
		// Size is only a byte count for regular files, other files may
		// report a negative one. Those keep being streamed, chunked.
		{name: "negative size", fsys: fileWrapFS{FS: testFS, extraSize: -int64(len(body)) - 1}, inMemory: false, contentLength: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := (&FS{FS: tt.fsys, AllowEmptyRoot: true}).NewRequestHandler()
			for range 2 {
				var ctx RequestCtx
				ctx.Init(&Request{}, nil, TestLogger{t})
				ctx.Request.SetRequestURI("/file.txt")
				h(&ctx)

				_, inMemory := ctx.Response.bodyStream.(*fsSmallFileReader)
				if inMemory != tt.inMemory {
					t.Fatalf("unexpected body stream %T", ctx.Response.bodyStream)
				}
				resp := readResponseFromCtx(t, &ctx, false)
				if resp.StatusCode() != StatusOK {
					t.Fatalf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
				}
				if resp.Header.ContentLength() != tt.contentLength || !bytes.Equal(resp.Body(), body) {
					t.Fatalf("unexpected response with Content-Length %d and body %q. Expecting %d and %q",
						resp.Header.ContentLength(), resp.Body(), tt.contentLength, body)
				}
			}
		})
	}
}

// TestFSNegativeSizeCompressedFileReplaced checks that a compressed file with
// a negative size is still streamed until EOF when it was replaced.
func TestFSNegativeSizeCompressedFileReplaced(t *testing.T) {
	t.Parallel()

	const name = "file.txt.fasthttp.gz"
	body := []byte("small file body")
	compressed := AppendGzipBytes(nil, body)
	testFS := fstest.MapFS{"file.txt": {Data: body}, name: {Data: compressed}}
	fsys := fileWrapFS{FS: testFS, extraSize: -int64(len(compressed)) - 1}
	h := (&FS{FS: fsys, AllowEmptyRoot: true, Compress: true}).NewRequestHandler()

	// The requests overlap, so the second one opens the file again.
	var ctxs [2]RequestCtx
	for i := range ctxs {
		ctxs[i].Init(&Request{}, nil, TestLogger{t})
		ctxs[i].Request.SetRequestURI("/file.txt")
		ctxs[i].Request.Header.Set(HeaderAcceptEncoding, "gzip")
		h(&ctxs[i])
		testFS[name] = &fstest.MapFile{Data: compressed, ModTime: time.Now()}
	}
	for i := range ctxs {
		resp := readResponseFromCtx(t, &ctxs[i], false)
		got, err := resp.BodyGunzip()
		if err != nil || resp.Header.ContentLength() != -1 || !bytes.Equal(got, body) {
			t.Fatalf("request %d: got Content-Length %d, body %q, error %v, want -1 and %q",
				i, resp.Header.ContentLength(), got, err, body)
		}
	}
}

// fileWrapFS hands out files without a ReadAt method, or, if extraSize is
// set, files whose Stat reports a size extraSize off from what they hold.
type fileWrapFS struct {
	fs.FS

	extraSize int64
}

func (fsys fileWrapFS) Open(name string) (fs.File, error) {
	f, err := fsys.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if fsys.extraSize != 0 {
		return &resizedFile{seekFile: seekFile{File: f}, extraSize: fsys.extraSize}, nil
	}
	return &seekFile{File: f}, nil
}

// trackingFS remembers the files it opened. If noSeek is set, they can only
// be read sequentially.
type trackingFS struct {
	fs.FS

	files  []*seekFile
	noSeek bool
}

func (fsys *trackingFS) Open(name string) (fs.File, error) {
	f, err := fsys.FS.Open(name)
	if err != nil {
		return nil, err
	}
	file := &seekFile{File: f}
	fsys.files = append(fsys.files, file)
	if fsys.noSeek {
		return struct{ fs.File }{file}, nil
	}
	return file, nil
}

func TestServeFSNonSeekableFile(t *testing.T) {
	t.Parallel()

	const body = "hello"
	for _, method := range []string{MethodGet, MethodHead} {
		t.Run(method, func(t *testing.T) {
			fsys := &streamFS{FS: fstest.MapFS{"file.txt": {Data: []byte(body)}}}
			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t: t})
			ctx.Request.Header.SetMethod(method)
			ServeFS(&ctx, fsys, "file.txt")

			var buf bytes.Buffer
			if _, err := ctx.Response.WriteTo(&buf); err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(&buf)
			var resp Response
			resp.SkipBody = method == MethodHead
			if err := resp.Read(br); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode() != StatusOK || resp.Header.ContentLength() != len(body) {
				t.Fatalf("unexpected response headers: %s", &resp.Header)
			}
			if method == MethodHead {
				if br.Buffered()+buf.Len() != 0 {
					t.Fatal("unexpected body after HEAD response")
				}
			} else if got := string(resp.Body()); got != body {
				t.Fatalf("got body %q, want %q", got, body)
			}
		})
	}
}

// Files in a zip archive have no Seek method.
func TestFSZipFileWithoutKnownExtension(t *testing.T) {
	t.Parallel()

	body := "<html>" + strings.Repeat("0123456789", 1000)
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	w, err := zw.Create("page")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(w, body); err != nil {
		t.Fatal(err)
	}
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}
	fsys, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}

	for _, compress := range []bool{false, true} {
		t.Run(fmt.Sprintf("compress=%t", compress), func(t *testing.T) {
			h := (&FS{FS: fsys, Compress: compress, SkipCache: true}).NewRequestHandler()
			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t: t})
			ctx.Request.SetRequestURI("/page")
			ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
			h(&ctx)

			if ctx.Response.StatusCode() != StatusOK {
				t.Fatalf("got status %d, want %d", ctx.Response.StatusCode(), StatusOK)
			}
			if ct := string(ctx.Response.Header.ContentType()); ct != "text/html; charset=utf-8" {
				t.Fatalf("unexpected content type %q", ct)
			}
			if got := string(ctx.Response.Body()); got != body {
				t.Fatalf("got %d bytes, want the %d bytes of the file", len(got), len(body))
			}
		})
	}
}

// TestFSCustomFSOpenFiles checks how often files of a custom FS.FS are opened,
// and that each one is closed exactly once.
func TestFSCustomFSOpenFiles(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("0123456789"), 1000)
	for _, tt := range []struct {
		name      string
		skipCache bool
		noSeek    bool
		opens     int
	}{
		{name: "cached", opens: 1},
		{name: "SkipCache", skipCache: true, opens: 3},
		// The compressibility check has already read from the open file, so
		// it can't serve a request.
		{name: "no seek", noSeek: true, opens: 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := &trackingFS{FS: fstest.MapFS{"big.json": {Data: body}}, noSeek: tt.noSeek}
			cm := newCacheManager(&FS{SkipCache: tt.skipCache})
			h := &fsHandler{
				filesystem:             fsys,
				cacheManager:           cm,
				compress:               tt.noSeek,
				skipCache:              tt.skipCache,
				compressedFileSuffixes: FSCompressedFileSuffixes,
			}
			for range 3 {
				var ctx RequestCtx
				ctx.Init(&Request{}, nil, TestLogger{t: t})
				ctx.Request.SetRequestURI("/big.json")
				ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
				h.handleRequest(&ctx)
				r, ok := ctx.Response.BodyStream().(*bigFileReader)
				if !ok {
					t.Fatalf("unexpected body stream %T", ctx.Response.BodyStream())
				}
				if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, body) {
					t.Fatalf("got %d bytes, error %v, want %d bytes", len(got), err, len(body))
				}
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected Close error %v", err)
				}
			}
			cm.Close()
			if len(fsys.files) != tt.opens {
				t.Errorf("got %d opened files, want %d", len(fsys.files), tt.opens)
			}
			for i, f := range fsys.files {
				if f.closes != 1 {
					t.Errorf("file %d closed %d times, want 1", i, f.closes)
				}
			}
		})
	}
}

// seekFile keeps the Seek method the file readers need and hides ReadAt.
type seekFile struct {
	fs.File

	closes int
}

func (f *seekFile) Seek(offset int64, whence int) (int64, error) {
	return f.File.(io.Seeker).Seek(offset, whence) //nolint:forcetypeassert
}

func (f *seekFile) Close() error {
	f.closes++
	return f.File.Close()
}

type resizedFile struct {
	seekFile

	extraSize int64
}

func (f resizedFile) ReadAt(p []byte, off int64) (int, error) {
	return f.File.(io.ReaderAt).ReadAt(p, off) //nolint:forcetypeassert
}

func (f resizedFile) Stat() (fs.FileInfo, error) {
	fi, err := f.File.Stat()
	if err != nil {
		return nil, err
	}
	return resizedFileInfo{FileInfo: fi, extraSize: f.extraSize}, nil
}

type resizedFileInfo struct {
	fs.FileInfo

	extraSize int64
}

func (fi resizedFileInfo) Size() int64 {
	return fi.FileInfo.Size() + fi.extraSize
}

func TestFSSmallFilesInMemoryLimit(t *testing.T) {
	t.Parallel()

	// On a case-insensitive filesystem one file answers to as many cached
	// paths as its name has letter case variants.
	const name = "abcdefghijklm.txt"
	body := []byte("body")
	fsys := caseInsensitiveFS{fsys: fstest.MapFS{name: {Data: body}}}
	stop := make(chan struct{})
	defer close(stop)
	h := (&FS{FS: fsys, AllowEmptyRoot: true, CleanStop: stop}).NewRequestHandler()

	inMemory := 0
	for i := range maxSmallFilesInMemory + 100 {
		path := []byte("/" + name)
		for j := range 13 {
			if i&(1<<j) != 0 {
				path[1+j] -= 'a' - 'A'
			}
		}
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, TestLogger{t})
		ctx.Request.SetRequestURIBytes(path)
		h(&ctx)
		if _, ok := ctx.Response.bodyStream.(*fsSmallFileReader); ok {
			inMemory++
		}
		if ctx.Response.StatusCode() != StatusOK || !bytes.Equal(ctx.Response.Body(), body) {
			t.Fatalf("unexpected response for %q: status %d, body %q", path, ctx.Response.StatusCode(), ctx.Response.Body())
		}
	}
	if inMemory != maxSmallFilesInMemory {
		t.Fatalf("%d files kept in memory. Expecting %d", inMemory, maxSmallFilesInMemory)
	}
}

func TestFSSmallFilesInMemoryReleased(t *testing.T) {
	t.Parallel()

	testFS := fstest.MapFS{"file.txt": {Data: []byte("body")}}
	h := &fsHandler{filesystem: testFS}
	open := func() *fsFile {
		t.Helper()
		f, err := testFS.Open("file.txt")
		if err != nil {
			t.Fatal(err)
		}
		fi, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		ff, err := h.newFSFile(f, fi, false, "file.txt", "")
		if err != nil {
			t.Fatal(err)
		}
		return ff
	}

	ff := open()
	if ff.f != nil || h.smallFilesInMemory.Load() != 1 {
		t.Fatalf("small file not counted in memory: descriptor open %t, count %d", ff.f != nil, h.smallFilesInMemory.Load())
	}
	ff.Release()
	if n := h.smallFilesInMemory.Load(); n != 0 {
		t.Fatalf("unexpected count %d after release. Expecting 0", n)
	}

	// Past the limit a small file stays open, and releasing it leaves the
	// count alone.
	h.smallFilesInMemory.Store(maxSmallFilesInMemory)
	ff = open()
	if ff.f == nil {
		t.Fatal("small file kept in memory past the limit")
	}
	ff.Release()
	if n := h.smallFilesInMemory.Load(); n != maxSmallFilesInMemory {
		t.Fatalf("unexpected count %d after release. Expecting %d", n, maxSmallFilesInMemory)
	}
}

// caseInsensitiveFS opens names regardless of their letter case, as the
// default filesystems on Windows and macOS do.
type caseInsensitiveFS struct {
	fsys fs.FS
}

func (c caseInsensitiveFS) Open(name string) (fs.File, error) {
	return c.fsys.Open(strings.ToLower(name))
}

// A stale compressed file in a custom fs.FS is compressed again in memory.
// Nothing may be removed from the OS filesystem, where the same relative
// name refers to an unrelated file.
func TestFSFSStaleCompressedFileNotRemovedFromDisk(t *testing.T) {
	t.Chdir(t.TempDir())
	const cachedName = "page.html.fasthttp.gz"
	if err := os.WriteFile(cachedName, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	content := bytes.Repeat([]byte("compressible-data-"), 1000)
	testFS := fstest.MapFS{
		"page.html": {Data: content, ModTime: now},
		cachedName:  {Data: AppendGzipBytes(nil, []byte("stale")), ModTime: now.Add(-time.Hour)},
	}
	h := (&FS{FS: testFS, Compress: true, SkipCache: true}).NewRequestHandler()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, nil)
	ctx.Request.SetRequestURI("/page.html")
	ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
	h(&ctx)

	status, encoding := ctx.Response.StatusCode(), string(ctx.Response.Header.ContentEncoding())
	if status != StatusOK || encoding != "gzip" {
		t.Fatalf("status=%d encoding=%q, want %d gzip", status, encoding, StatusOK)
	}
	body, err := AppendGunzipBytes(nil, ctx.Response.Body())
	if err != nil || !bytes.Equal(body, content) {
		t.Fatalf("served %q (%v), want the file compressed again", body, err)
	}
	if _, err := os.Stat(cachedName); err != nil {
		t.Fatalf("file %q in the working directory was removed: %v", cachedName, err)
	}
}

func TestFSKeepHeadersOnError(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"a.txt":     {Data: []byte("abc"), ModTime: time.Unix(1e9, 0)},
		"dir/b.txt": {Data: []byte("b")},
	}
	streamed := func() fs.FS { return &streamFS{FS: files} }
	type row struct {
		fsys         func() fs.FS
		rewrite      PathRewriteFunc
		name         string
		method       string
		uri          string
		reqHeader    string
		reqValue     string
		root         string
		body         string
		contentRange string
		status       int
		generateETag bool
		acceptRange  bool
	}
	tests := []row{
		{name: "nil byte", uri: "/a%00b", status: StatusBadRequest, body: "Are you a hacker?"},
		{
			name: "parent segment", uri: "/x", rewrite: func(*RequestCtx) []byte { return []byte("/../a.txt") },
			status: StatusInternalServerError, body: "Internal Server Error",
		},
		{name: "directory without index", uri: "/dir/", status: StatusForbidden, body: "Directory index is forbidden"},
		{name: "not found", uri: "/missing", status: StatusNotFound, body: "Cannot open requested path"},
		{
			name: "precondition failed", method: MethodPost, uri: "/a.txt", reqHeader: HeaderIfNoneMatch, reqValue: "*",
			generateETag: true, status: StatusPreconditionFailed,
		},
		{
			name: "file reader", uri: "/a.txt", fsys: func() fs.FS { return &streamFS{FS: files, failReopen: true} },
			status: StatusInternalServerError, body: "Internal Server Error",
		},
		{
			name: "range not satisfiable", uri: "/a.txt", reqHeader: HeaderRange, reqValue: "bytes=10-20", acceptRange: true,
			status: StatusRequestedRangeNotSatisfiable, body: "Range Not Satisfiable", contentRange: "bytes */3",
		},
		{
			name: "range seek", uri: "/a.txt", reqHeader: HeaderRange, reqValue: "bytes=1-1", acceptRange: true, fsys: streamed,
			status: StatusInternalServerError, body: "Internal Server Error",
		},
		{
			name: "head close", method: MethodHead, uri: "/a.txt",
			fsys:   func() fs.FS { return &streamFS{FS: files, failClose: true} },
			status: StatusInternalServerError, body: "Internal Server Error",
		},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests, row{name: "alternate data stream", uri: "/a.txt:s", root: t.TempDir(), status: StatusForbidden, body: "Forbidden"})
	}

	for _, tc := range tests {
		for _, keep := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/keep=%t", tc.name, keep), func(t *testing.T) {
				t.Parallel()

				fsys := fs.FS(files)
				if tc.fsys != nil {
					fsys = tc.fsys()
				}
				if tc.root != "" {
					fsys = nil
				}
				h := (&FS{
					FS: fsys, Root: tc.root, PathRewrite: tc.rewrite, GenerateETag: tc.generateETag,
					AcceptByteRange: tc.acceptRange, KeepHeadersOnError: keep, SkipCache: true,
				}).NewRequestHandler()

				var ctx RequestCtx
				ctx.Init(&Request{}, nil, TestLogger{t: t})
				if tc.method != "" {
					ctx.Request.Header.SetMethod(tc.method)
				}
				ctx.Request.SetRequestURI(tc.uri)
				if tc.reqHeader != "" {
					ctx.Request.Header.Set(tc.reqHeader, tc.reqValue)
				}
				resp := &ctx.Response.Header
				resp.Set("X-Frame-Options", "DENY")
				resp.Set(HeaderVary, "Origin")
				resp.Set(HeaderCacheControl, "private")
				resp.Set(HeaderSetCookie, "session=1")
				resp.Set(HeaderContentType, "application/json")
				resp.Set(HeaderContentEncoding, "gzip")
				resp.Set(HeaderETag, `"caller"`)
				resp.Set(HeaderLastModified, "Mon, 02 Jan 2006 15:04:05 GMT")
				size := 6
				if tc.method == MethodHead {
					size = -1
				}
				ctx.Response.SetBodyStream(strings.NewReader("caller"), size)
				resp.Add(HeaderVia, "1.1 first")
				resp.Add(HeaderVia, "1.1 second")
				h(&ctx)

				if status, body := ctx.Response.StatusCode(), string(ctx.Response.Body()); status != tc.status || body != tc.body {
					t.Fatalf("got %d %q, want %d %q", status, body, tc.status, tc.body)
				}
				for k, v := range map[string]string{"X-Frame-Options": "DENY", HeaderVary: "Origin", HeaderCacheControl: "private"} {
					if kept := string(resp.Peek(k)) == v; kept != keep {
						t.Errorf("%s kept: %t, want %t", k, kept, keep)
					}
				}
				if kept := len(resp.PeekCookie("session")) != 0; kept != keep {
					t.Errorf("cookie kept: %t, want %t", kept, keep)
				}
				if via := resp.PeekAll(HeaderVia); keep && (len(via) != 2 || string(via[0]) != "1.1 first" || string(via[1]) != "1.1 second") {
					t.Errorf("Via %q, want first then second", via)
				}
				// The error body is plain text, whoever set these before.
				if ct := string(resp.ContentType()); ct != "text/plain; charset=utf-8" {
					t.Errorf("Content-Type %q", ct)
				}
				for _, k := range []string{HeaderContentEncoding, HeaderContentLength, HeaderETag, HeaderLastModified} {
					if v := resp.Peek(k); len(v) > 0 {
						t.Errorf("%s %q describes the file, not the error", k, v)
					}
				}
				if cl := resp.ContentLength(); cl != 0 {
					t.Errorf("ContentLength %d is the caller's", cl)
				}
				if cr := string(resp.Peek(HeaderContentRange)); cr != tc.contentRange {
					t.Errorf("Content-Range %q, want %q", cr, tc.contentRange)
				}
			})
		}
	}
}

func TestFSKeepHeadersOnErrorWire(t *testing.T) {
	t.Parallel()

	h := (&FS{FS: fstest.MapFS{}, KeepHeadersOnError: true, SkipCache: true}).NewRequestHandler()
	serve := func(t *testing.T, setup func(*Response)) string {
		t.Helper()
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, TestLogger{t: t})
		ctx.Request.SetRequestURI("/missing")
		// As under Server.NoDefaultContentType: the error names its type anyway.
		ctx.Response.Header.SetNoDefaultContentType(true)
		setup(&ctx.Response)
		h(&ctx)
		s := ctx.Response.String()
		var got Response
		err := got.Read(bufio.NewReader(strings.NewReader(s)))
		if err != nil || !strings.HasPrefix(s, "HTTP/1.1 404 Not Found\r\n") || string(got.Body()) != "Cannot open requested path" ||
			!strings.Contains(s, "\r\nContent-Type: text/plain; charset=utf-8\r\n") {
			t.Fatalf("unexpected response (%v):\n%s", err, s)
		}
		return s
	}

	t.Run("after an upstream HEAD response", func(t *testing.T) {
		t.Parallel()

		s := serve(t, func(resp *Response) {
			br := bufio.NewReader(strings.NewReader("HTTP/1.0 200 Upstream OK\r\nContent-Length: 5\r\nX-Upstream: 1\r\n\r\n"))
			if err := resp.readLimitBody(br, 0, true, false, true); err != nil {
				t.Fatal(err)
			}
			resp.SkipBody = true
			if err := resp.Header.SetTrailer("X-Trace"); err != nil {
				t.Fatal(err)
			}
			resp.Header.Set("X-Trace", "1")
		})
		// Sent as HTTP/1.0 the trailer would be left out.
		if !strings.HasSuffix(s, "\r\n0\r\nX-Trace: 1\r\n\r\n") {
			t.Errorf("trailer not sent:\n%s", s)
		}
	})

	t.Run("after an upstream CONNECT response", func(t *testing.T) {
		t.Parallel()

		var resp *Response
		serve(t, func(r *Response) {
			resp = r
			br := bufio.NewReader(strings.NewReader("HTTP/1.1 200 Connection Established\r\n\r\n"))
			if err := r.readLimitBody(br, 0, false, true, true); err != nil {
				t.Fatal(err)
			}
		})
		// A handler answering 200 after FS, as a fallback does, sends its body.
		resp.SetStatusCode(StatusOK)
		if s := resp.String(); !strings.HasSuffix(s, "\r\n\r\nCannot open requested path") {
			t.Errorf("200 without its body:\n%s", s)
		}
	})

	t.Run("file headers in any spelling", func(t *testing.T) {
		t.Parallel()

		s := serve(t, func(resp *Response) {
			resp.Header.DisableNormalizing()
			resp.Header.Set("etag", `"caller"`)
			resp.Header.Set("last-modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			resp.Header.Set("content-range", "bytes 0-1/3")
		})
		for _, k := range []string{"etag", "last-modified", "content-range"} {
			if strings.Contains(s, "\r\n"+k+":") {
				t.Errorf("%s sent on the error:\n%s", k, s)
			}
		}
	})

	t.Run("order of the other fields", func(t *testing.T) {
		t.Parallel()

		s := serve(t, func(resp *Response) {
			resp.Header.Set(HeaderETag, `"caller"`)
			resp.Header.Add(HeaderVia, "1.1 first")
			resp.Header.Add(HeaderVia, "1.1 second")
		})
		if first, second := strings.Index(s, "\r\nVia: 1.1 first\r\n"), strings.Index(s, "\r\nVia: 1.1 second\r\n"); first < 0 || second < first {
			t.Errorf("Via values out of order:\n%s", s)
		}
	})

	t.Run("order after a streamed body", func(t *testing.T) {
		t.Parallel()

		s := serve(t, func(resp *Response) {
			resp.SetBodyStream(strings.NewReader("file"), -1)
			resp.Header.Add(HeaderVia, "1.1 first")
			resp.Header.Add(HeaderVia, "1.1 second")
		})
		if first, second := strings.Index(s, "\r\nVia: 1.1 first\r\n"), strings.Index(s, "\r\nVia: 1.1 second\r\n"); first < 0 || second < first {
			t.Errorf("Via values out of order:\n%s", s)
		}
	})

	t.Run("file headers as trailers", func(t *testing.T) {
		t.Parallel()

		var h *ResponseHeader
		s := serve(t, func(resp *Response) {
			h = &resp.Header
			if err := resp.Header.SetTrailer("ETag, Last-Modified, X-Trace"); err != nil {
				t.Fatal(err)
			}
			resp.Header.Set(HeaderETag, `"caller"`)
			resp.Header.Set(HeaderLastModified, "Mon, 02 Jan 2006 15:04:05 GMT")
			resp.Header.Set("X-Trace", "1")
		})
		if !strings.Contains(s, "\r\nTrailer: X-Trace\r\n") || !strings.HasSuffix(s, "\r\n0\r\nX-Trace: 1\r\n\r\n") {
			t.Errorf("want only X-Trace announced and sent:\n%s", s)
		}
		// Their names are headers again, X-Trace is still a trailer.
		h.Set(HeaderETag, `"new"`)
		h.Set("X-Trace", "2")
		if got := string(h.TrailerHeader()); got != "X-Trace: 2\r\n\r\n" || !strings.Contains(h.String(), "\r\nEtag: \"new\"\r\n") {
			t.Errorf("trailer section %q, header section %q, want only X-Trace as a trailer", got, h.String())
		}
	})

	t.Run("digest as header", func(t *testing.T) {
		t.Parallel()

		s := serve(t, func(resp *Response) {
			resp.Header.Set("Content-Digest", "sha-256=:caller=:")
			resp.Header.Set("Repr-Digest", "sha-256=:caller=:")
			resp.Header.Set("Digest", "SHA-256=caller")
			resp.Header.Set("Content-MD5", "Y2FsbGVy")
		})
		if strings.Contains(s, "Digest:") || strings.Contains(strings.ToLower(s), "content-md5:") {
			t.Errorf("digest of the replaced body sent:\n%s", s)
		}
	})

	t.Run("digest as trailer", func(t *testing.T) {
		t.Parallel()

		s := serve(t, func(resp *Response) {
			if err := resp.Header.SetTrailer("Content-Digest, Content-MD5, X-Trace"); err != nil {
				t.Fatal(err)
			}
			resp.Header.Set("Content-Digest", "sha-256=:caller=:")
			resp.Header.Set("Content-MD5", "Y2FsbGVy")
			resp.Header.Set("X-Trace", "1")
		})
		if !strings.Contains(s, "\r\nTrailer: X-Trace\r\n") || !strings.HasSuffix(s, "\r\n0\r\nX-Trace: 1\r\n\r\n") {
			t.Errorf("want only X-Trace announced and sent:\n%s", s)
		}
	})

	t.Run("metadata of the replaced body", func(t *testing.T) {
		t.Parallel()

		s := serve(t, func(resp *Response) {
			resp.Header.Set(HeaderContentLocation, "/fr/manual.txt")
			resp.Header.Set(HeaderContentLanguage, "fr")
			resp.Header.Set(HeaderContentDisposition, `attachment; filename="manual.pdf"`)
		})
		for _, k := range []string{HeaderContentLocation, HeaderContentLanguage, HeaderContentDisposition} {
			if strings.Contains(s, "\r\n"+k+":") {
				t.Errorf("%s sent on the error:\n%s", k, s)
			}
		}
	})
}

func TestFSKeepHeadersOnErrorCompletionCallback(t *testing.T) {
	t.Parallel()

	h := (&FS{FS: fstest.MapFS{}, KeepHeadersOnError: true, SkipCache: true}).NewRequestHandler()
	var ctx RequestCtx
	ctx.Init(&Request{}, nil, TestLogger{t: t})
	ctx.Request.SetRequestURI("/missing")
	ctx.Response.SetBodyRaw([]byte("old body"))
	var calls int
	ctx.Response.SetCompletionCallback(func() { calls++ })
	h(&ctx)
	if ctx.Response.StatusCode() != StatusNotFound || calls != 0 {
		t.Fatalf("after FS: status %d, callback called %d times", ctx.Response.StatusCode(), calls)
	}
	ctx.Response.Reset()
	if calls != 1 {
		t.Fatalf("callback called %d times after Reset, want 1", calls)
	}
}

func TestFSKeepHeadersOnErrorReusedByAnotherClient(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	t.Cleanup(func() { ln.Close() })
	go (&Server{Handler: func(ctx *RequestCtx) { ctx.SetBodyString("upstream") }}).Serve(ln) //nolint:errcheck
	dial := func(string) (net.Conn, error) { return ln.Dial() }
	streaming := &HostClient{Addr: "upstream", Dial: dial, StreamResponseBody: true}
	buffered := &HostClient{Addr: "upstream", Dial: dial}
	h := (&FS{FS: fstest.MapFS{}, KeepHeadersOnError: true, SkipCache: true}).NewRequestHandler()

	var ctx RequestCtx
	ctx.Init(&Request{}, nil, TestLogger{t: t})
	ctx.Request.SetRequestURI("http://upstream/")
	if err := streaming.Do(&ctx.Request, &ctx.Response); err != nil || ctx.Response.BodyStream() == nil {
		t.Fatalf("first client: err %v, body stream %v", err, ctx.Response.BodyStream())
	}
	ctx.Response.ImmediateHeaderFlush = true
	ctx.Request.SetRequestURI("/missing")
	h(&ctx)
	resp := &ctx.Response
	if resp.StatusCode() != StatusNotFound || resp.RemoteAddr() != nil || resp.LocalAddr() != nil || resp.ImmediateHeaderFlush {
		t.Fatalf("status %d, remote %v, local %v, immediate flush %v",
			resp.StatusCode(), resp.RemoteAddr(), resp.LocalAddr(), resp.ImmediateHeaderFlush)
	}

	ctx.Request.SetRequestURI("http://upstream/")
	if err := buffered.Do(&ctx.Request, &ctx.Response); err != nil {
		t.Fatal(err)
	}
	if ctx.Response.BodyStream() != nil || string(ctx.Response.Body()) != "upstream" {
		t.Fatalf("second client: body stream %v, body %q", ctx.Response.BodyStream(), ctx.Response.Body())
	}
}

// Not parallel: SetBodySizePoolLimit is global.
func TestFSKeepHeadersOnErrorOversizedBody(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPoolSizeLimit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPoolSizeLimit)
	SetBodySizePoolLimit(-1, 1024)
	t.Cleanup(func() { SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit)) })

	h := (&FS{FS: fstest.MapFS{}, KeepHeadersOnError: true, SkipCache: true}).NewRequestHandler()
	payload := bytes.Repeat([]byte("x"), 2048)
	// Under -race sync.Pool drops a quarter of its puts, so one round may not see a reuse.
	for range 8 {
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, TestLogger{t: t})
		ctx.Request.SetRequestURI("/missing")
		ctx.Response.SetBody(payload)
		oversized := ctx.Response.body
		h(&ctx)
		if ctx.Response.body == oversized {
			t.Fatalf("the %d byte buffer of the discarded body went back to the pool", cap(oversized.B))
		}
	}
}

// streamFS hands out files without Seek and ReadAt, so FS streams them and
// can't seek or rewind them. With failReopen only the first Open succeeds.
type streamFS struct {
	fs.FS

	opened     atomic.Bool
	failReopen bool
	failClose  bool
}

func (f *streamFS) Open(name string) (fs.File, error) {
	if f.failReopen && f.opened.Swap(true) {
		return nil, errors.New("file is gone")
	}
	file, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if f.failClose {
		return closeErrorFile{file}, nil
	}
	return struct{ fs.File }{file}, nil
}

type closeErrorFile struct{ fs.File }

func (f closeErrorFile) Close() error {
	_ = f.File.Close()
	return errors.New("cannot close file")
}

func TestFSFSIndexInDirectoryWithTrailingBackslash(t *testing.T) {
	t.Parallel()

	handler := (&FS{
		FS: fstest.MapFS{
			"docs/index.html":  {Data: []byte("docs")},
			`docs\/index.html`: {Data: []byte("docs with backslash")},
		},
		IndexNames: []string{"index.html"},
	}).NewRequestHandler()

	for uri, want := range map[string]string{
		"/docs/":    "docs",
		"/docs%5C/": "docs with backslash",
	} {
		var ctx RequestCtx
		var req Request
		req.SetRequestURI("http://foobar.com" + uri)
		ctx.Init(&req, nil, TestLogger{t: t})
		handler(&ctx)

		if got := string(ctx.Response.Body()); got != want {
			t.Errorf("%s: unexpected body %q, expected %q", uri, got, want)
		}
	}
}

// TestFSFSRootDirectoryCompressed checks that clients which accept compression
// get the root directory of an fs.FS, whose path is empty, like other clients.
func TestFSFSRootDirectoryCompressed(t *testing.T) {
	t.Parallel()

	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}

	// Files named like the compressed copy of the empty path.
	index := bytes.Repeat([]byte("index "), 100)
	suffixFS := fstest.MapFS{
		"index.html":    {Data: index},
		".fasthttp.gz":  {Data: []byte("not the index")},
		".fasthttp.br":  {Data: []byte("not the index")},
		".fasthttp.zst": {Data: []byte("not the index")},
	}

	tests := []struct {
		fsys       fs.FS
		name       string
		indexNames []string
		want       []byte
	}{
		// os.DirFS refuses an empty path with fs.ErrInvalid, embed.FS with fs.ErrNotExist.
		{name: "dir fs index", fsys: dirTestFilesystem, indexNames: []string{"README.md"}, want: readme},
		{name: "embed fs index", fsys: fsTestFilesystem, indexNames: []string{"README.md"}, want: readme},
		{name: "embed fs listing", fsys: fsTestFilesystem, want: []byte(`href="/README.md"`)},
		{name: "suffix fs index", fsys: suffixFS, indexNames: []string{"index.html"}, want: index},
	}
	for _, tt := range tests {
		for _, encoding := range []string{"", "gzip", "br", "zstd"} {
			t.Run(tt.name+"/"+encoding, func(t *testing.T) {
				t.Parallel()

				h := (&FS{
					FS:                 tt.fsys,
					IndexNames:         tt.indexNames,
					GenerateIndexPages: true,
					Compress:           true,
					CompressBrotli:     true,
					CompressZstd:       true,
				}).NewRequestHandler()

				var ctx RequestCtx
				ctx.Init(&Request{}, nil, TestLogger{t: t})
				ctx.Request.SetRequestURI("http://foobar.com/")
				ctx.Request.Header.Set(HeaderAcceptEncoding, encoding)
				h(&ctx)

				resp := readResponseFromCtx(t, &ctx, false)
				if resp.StatusCode() != StatusOK {
					t.Fatalf("unexpected status code %d, want %d", resp.StatusCode(), StatusOK)
				}
				if got := string(resp.Header.ContentEncoding()); got != encoding {
					t.Fatalf("unexpected Content-Encoding %q, want %q", got, encoding)
				}
				body, err := resp.BodyUncompressed()
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(body, tt.want) {
					t.Fatalf("unexpected body %q, want it to contain %q", body, tt.want)
				}
			})
		}
	}
}

func TestFSFSRootDotIndexAndDirListing(t *testing.T) {
	t.Parallel()

	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}

	indexData := bytes.Repeat([]byte("hello root "), 32)
	mapFS := fstest.MapFS{
		"index.html":     {Data: indexData},
		"..fasthttp.gz":  {Data: []byte("not the root")},
		"..fasthttp.br":  {Data: []byte("not the root")},
		"..fasthttp.zst": {Data: []byte("not the root")},
	}
	noIndexFS := fstest.MapFS{
		"visible.txt": {Data: []byte("file body")},
	}

	tests := []struct {
		name               string
		fsys               fs.FS
		root               string
		indexNames         []string
		generateIndexPages bool
		acceptEncoding     string
		wantContains       []byte
	}{
		{
			name:         "mapfs dot root index",
			fsys:         mapFS,
			root:         ".",
			indexNames:   []string{"index.html"},
			wantContains: indexData,
		},
		{
			name:         "mapfs dot slash root index fallback",
			fsys:         mapFS,
			root:         "./",
			indexNames:   []string{"missing.html", "index.html"},
			wantContains: indexData,
		},
		{
			name:           "mapfs dot root index gzip",
			fsys:           mapFS,
			root:           ".",
			indexNames:     []string{"index.html"},
			acceptEncoding: "gzip",
			wantContains:   indexData,
		},
		{
			name:               "mapfs dot root listing fallback",
			fsys:               noIndexFS,
			root:               ".",
			indexNames:         []string{"index.html"},
			generateIndexPages: true,
			wantContains:       []byte(`href="/visible.txt"`),
		},
		{
			name:               "dirfs dot root listing fallback",
			fsys:               dirTestFilesystem,
			root:               ".",
			indexNames:         []string{"nonexistent-index.html"},
			generateIndexPages: true,
			wantContains:       []byte(`href="/README.md"`),
		},
		{
			name:         "dirfs dot root index",
			fsys:         dirTestFilesystem,
			root:         ".",
			indexNames:   []string{"README.md"},
			wantContains: readme,
		},
		{
			name:         "embedfs dot root index",
			fsys:         fsTestFilesystem,
			root:         ".",
			indexNames:   []string{"README.md"},
			wantContains: readme,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := (&FS{
				FS:                 tt.fsys,
				Root:               tt.root,
				IndexNames:         tt.indexNames,
				GenerateIndexPages: tt.generateIndexPages,
				Compress:           true,
			}).NewRequestHandler()

			var ctx RequestCtx
			ctx.Init(&Request{}, nil, TestLogger{t: t})
			ctx.Request.SetRequestURI("http://foobar.com/")
			if tt.acceptEncoding != "" {
				ctx.Request.Header.Set(HeaderAcceptEncoding, tt.acceptEncoding)
			}
			h(&ctx)

			resp := readResponseFromCtx(t, &ctx, false)
			if resp.StatusCode() != StatusOK {
				t.Fatalf("unexpected status code %d (%q), want %d", resp.StatusCode(), resp.Body(), StatusOK)
			}
			body, err := resp.BodyUncompressed()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(body, tt.wantContains) {
				t.Fatalf("unexpected body %q, want it to contain %q", body, tt.wantContains)
			}
		})
	}
}
