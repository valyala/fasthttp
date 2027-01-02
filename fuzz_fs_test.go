package fasthttp

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// Check every attempted file access, including nonexistent filenames, without
// filesystem I/O, cache goroutines, or directory listings in the fuzz loop.
type fuzzContainedFS struct {
	t *testing.T
}

func (f fuzzContainedFS) Open(name string) (fs.File, error) {
	clean := path.Clean(name)
	if clean != "public" && !strings.HasPrefix(clean, "public/") {
		f.t.Fatalf("file handler escaped its root: %q", name)
	}
	// On Windows, account for the separators used by the native filesystem.
	native := filepath.Clean(filepath.FromSlash(name))
	rel, err := filepath.Rel("public", native)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		f.t.Fatalf("file handler escaped native root: %q", name)
	}
	return nil, fs.ErrNotExist
}

type fuzzDiscardLogger struct{}

func (fuzzDiscardLogger) Printf(string, ...any) {}

func FuzzFSPathContainment(f *testing.F) {
	for _, s := range []string{"/public.txt", "/a/../../secret", "../secret", "/%2e%2e/secret", "/%252e%252e/secret", `/a\..\..\secret`, `/a\../secret`, "/a\x00b", "/public.txt:secret"} {
		f.Add(s, uint8(0))
		f.Add(s, uint8(1))
		f.Add(s, uint8(2))
		f.Add(s, uint8(7))
	}
	f.Fuzz(func(t *testing.T, target string, mode uint8) {
		if len(target) > defaultReadBufferSize {
			return
		}
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, fuzzDiscardLogger{})
		defer ctx.Request.Reset()
		defer ctx.Response.Reset()
		ctx.Request.SetRequestURI("http://example.com/" + strings.TrimLeft(target, "/"))
		files := FS{Root: "public", FS: fuzzContainedFS{t: t}, SkipCache: true}
		switch mode % 4 {
		case 1:
			files.PathRewrite = func(*RequestCtx) []byte { return []byte(target) }
		case 2:
			files.PathRewrite = NewPathPrefixStripper(len(target) / 2)
		case 3:
			files.PathRewrite = NewPathSlashesStripper(int(mode / 4))
		}
		files.NewRequestHandler()(&ctx)
	})
}

// Vhost isolation is stricter than containment in the shared filesystem root.
type fuzzVHostFS struct {
	t    *testing.T
	host string
}

func (f fuzzVHostFS) Open(name string) (fs.File, error) {
	root := "public/" + f.host
	clean := path.Clean(name)
	native := filepath.Clean(filepath.FromSlash(name))
	rel, err := filepath.Rel(filepath.FromSlash(root), native)
	if (clean != root && !strings.HasPrefix(clean, root+"/")) || err != nil ||
		rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		f.t.Fatalf("file handler escaped vhost %q: %q", f.host, name)
	}
	return nil, fs.ErrNotExist
}

func FuzzFSVHostIsolation(f *testing.F) {
	hosts := []string{"example.com", "other.example", ".", "..", `bad\host`, "bad/host", "...", "example.com:8080", "[::1]", "%2e%2e", "a..b"}
	for _, target := range []string{"/public.txt", "/../other.example/private", "/%252e%252e/private", "/safe/%252e%252e/%252e%252e/private", `/a/..%5c../private`, `/a\..\..\private`, "/%00/private"} {
		for host := range uint8(len(hosts)) {
			f.Add(target, host, uint8(0))
		}
	}
	f.Fuzz(func(t *testing.T, target string, hostMode, strip uint8) {
		if len(target) > defaultReadBufferSize {
			return
		}
		host := hosts[int(hostMode)%len(hosts)]
		expectedHost := host
		if strings.ContainsAny(host, `/\`) || strings.Trim(host, ".") == "" {
			expectedHost = "invalid-host"
		}
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, fuzzDiscardLogger{})
		defer ctx.Request.Reset()
		defer ctx.Response.Reset()
		// Set the path separately so fuzz data cannot replace the selected authority.
		ctx.Request.SetRequestURI("http://example.com/")
		ctx.URI().SetHost(host)
		ctx.URI().SetPath(target)
		files := FS{
			Root:        "public",
			FS:          fuzzVHostFS{t: t, host: expectedHost},
			SkipCache:   true,
			PathRewrite: NewVHostPathRewriter(int(strip) % 4),
		}
		files.NewRequestHandler()(&ctx)
	})
}

// Compare the preconditions with http.ServeContent. The oracle gets the tags
// of all lines as one list, since net/http only looks at the first line.
func FuzzFSPreconditions(f *testing.F) {
	const day = 24 * 60 * 60
	for flags := range uint8(32) {
		f.Add(flags, uint8(1), uint8(0), int32(0), int32(0), int32(0))
		f.Add(flags, uint8(0), uint8(6), int32(-day), int32(day), int32(1))
	}
	f.Add(uint8(0), uint8(0), uint8(0), int32(-day), int32(0), int32(0))
	f.Add(uint8(0), uint8(0), uint8(0), int32(0), int32(-day), int32(0))
	mtime := time.Unix(1700000000, 5e8)
	// Flag 64 selects an empty file, which has no satisfiable range.
	for flags := range uint8(8) {
		f.Add(flags|32|64, uint8(0), flags<<2, int32(0), int32(0), int32(1))
	}
	files := func(generateETag bool) RequestHandler {
		return (&FS{
			FS: fstest.MapFS{
				"file.txt":  {Data: []byte("0123456789"), ModTime: mtime},
				"empty.txt": {ModTime: mtime},
			},
			SkipCache:       true,
			AcceptByteRange: true,
			GenerateETag:    generateETag,
		}).NewRequestHandler()
	}
	plain, tagged := files(false), files(true)
	f.Fuzz(func(t *testing.T, flags, match, noneMatch uint8, unmodified, modified, ifRange int32) {
		generateETag, lower, split := flags&1 != 0, flags&2 != 0, flags&4 != 0
		method := []string{MethodGet, MethodHead, MethodPost, MethodGet}[flags>>3&3]
		name, body := "file.txt", "0123456789"
		if flags&64 != 0 {
			name, body = "empty.txt", ""
		}
		handler, etag := plain, `"x"`
		if generateETag {
			handler, etag = tagged, string(appendFSETag(nil, mtime, len(body)))
		}
		var ctx RequestCtx
		ctx.Init(&Request{}, nil, fuzzDiscardLogger{})
		defer ctx.Request.Reset()
		defer ctx.Response.Reset()
		h := &ctx.Request.Header
		if lower {
			h.DisableNormalizing()
		}
		ctx.Request.SetRequestURI("http://example.com/" + name)
		h.SetMethod(method)
		r := httptest.NewRequest(method, "/"+name, http.NoBody)
		add := func(key string, values ...string) {
			if len(values) == 0 {
				return
			}
			r.Header.Set(key, strings.Join(values, ", "))
			if lower {
				key = strings.ToLower(key)
			}
			if split {
				for _, v := range values {
					h.Add(key, v)
				}
			} else {
				h.Add(key, strings.Join(values, ", "))
			}
		}
		tags := func(mask uint8) (list []string) {
			if mask == 0xff {
				return []string{"*"}
			}
			for i, tag := range []string{etag, strings.TrimPrefix(etag, "W/"), `"other"`, `W/"other"`, `W/"x"`, `"a,b"`} {
				if mask>>i&1 != 0 {
					list = append(list, tag)
				}
			}
			return list
		}
		date := func(key string, offset int32) {
			if offset != 0 {
				// An offset of one second is sent as the same time.
				add(key, string(AppendHTTPDate(nil, mtime.Add(time.Duration(offset-1)*time.Second))))
			}
		}
		add(HeaderIfMatch, tags(match)...)
		add(HeaderIfNoneMatch, tags(noneMatch)...)
		date(HeaderIfUnmodifiedSince, unmodified)
		date(HeaderIfModifiedSince, modified)
		if flags&32 != 0 && method != MethodPost { // FS only serves ranges to GET and HEAD.
			add(HeaderRange, "bytes=2-4")
			date(HeaderIfRange, ifRange)
		}

		if !generateETag {
			ctx.Response.Header.Set(HeaderETag, etag)
		}
		handler(&ctx)
		w := httptest.NewRecorder()
		w.Header().Set(HeaderETag, etag)
		http.ServeContent(w, r, name, mtime, strings.NewReader(body))

		if got := ctx.Response.StatusCode(); got != w.Code {
			t.Fatalf("status %d, net/http has %d for %v %v", got, w.Code, method, r.Header)
		}
		if got := string(ctx.Response.Body()); method == MethodGet && got != w.Body.String() {
			t.Fatalf("body %q, net/http has %q for %v", got, w.Body, r.Header)
		}
	})
}
