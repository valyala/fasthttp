package fasthttp

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkFSSmallFile serves a cached small file over a pipelined
// connection, from a directory and from an fs.FS. The nocache cases open
// the file for every request.
func BenchmarkFSSmallFile(b *testing.B) {
	body := bytes.Repeat([]byte("a"), 1024)
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), body, 0o600); err != nil {
		b.Fatal(err)
	}
	nested := filepath.Join(dir, "a", "b", "c", "d")
	if err := os.MkdirAll(nested, 0o750); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "file.txt"), body, 0o600); err != nil {
		b.Fatal(err)
	}

	b.Run("dir", func(b *testing.B) {
		benchmarkFSSmallFile(b, &FS{Root: dir}, "/file.txt", len(body))
	})
	b.Run("fs", func(b *testing.B) {
		benchmarkFSSmallFile(b, &FS{FS: os.DirFS(dir), AllowEmptyRoot: true}, "/file.txt", len(body))
	})
	b.Run("dir-pathrewrite", func(b *testing.B) {
		benchmarkFSSmallFile(b, &FS{Root: dir, PathRewrite: NewPathSlashesStripper(1)}, "/static/file.txt", len(body))
	})
	b.Run("dir-nocache", func(b *testing.B) {
		benchmarkFSSmallFile(b, &FS{Root: dir, SkipCache: true}, "/file.txt", len(body))
	})
	b.Run("dir-nocache-nested", func(b *testing.B) {
		benchmarkFSSmallFile(b, &FS{Root: dir, SkipCache: true}, "/a/b/c/d/file.txt", len(body))
	})
}

func benchmarkFSSmallFile(b *testing.B, fs *FS, path string, size int) {
	const depth = 16
	request := "GET " + path + " HTTP/1.1\r\nHost: 127.0.0.1:8081\r\n\r\n"
	batch := make([]byte, 0, depth*len(request))
	for range depth {
		batch = append(batch, request...)
	}
	s := &Server{
		ReadBufferSize:  16384,
		WriteBufferSize: 16384,
		Handler:         fs.NewRequestHandler(),
	}
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	c := &pipelineConn{batch: batch, reqLen: len(request), remaining: b.N}
	if err := s.ServeConn(c); err != nil {
		b.Fatal(err)
	}
	if want := int64(b.N) * int64(size); c.written < want {
		b.Fatalf("short write: %d < %d", c.written, want)
	}
}

// BenchmarkFSDirectoryRedirect redirects a request for a directory without
// its trailing slash once the directory's index is cached.
func BenchmarkFSDirectoryRedirect(b *testing.B) {
	dir := b.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o750); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "index.html"), []byte("docs"), 0o600); err != nil {
		b.Fatal(err)
	}
	h := (&FS{Root: dir, IndexNames: []string{"index.html"}, CacheDuration: time.Hour}).NewRequestHandler()
	var ctx RequestCtx
	var req Request
	req.SetRequestURI("/docs/")
	ctx.Init(&req, nil, nil)
	h(&ctx)
	if ctx.Response.StatusCode() != StatusOK {
		b.Fatalf("unexpected status code %d", ctx.Response.StatusCode())
	}
	req.SetRequestURI("/docs")
	b.ReportAllocs()
	for b.Loop() {
		ctx.Init(&req, nil, nil)
		h(&ctx)
		if ctx.Response.StatusCode() != StatusFound {
			b.Fatalf("unexpected status code %d", ctx.Response.StatusCode())
		}
	}
}
