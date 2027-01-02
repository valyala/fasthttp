package fasthttp

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"maps"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"github.com/valyala/bytebufferpool"

	brotli "github.com/molecule-man/go-brrr"
)

// ServeFileBytesUncompressed returns HTTP response containing file contents
// from the given path.
//
// Directory contents is returned if path points to directory.
//
// ServeFileBytes may be used for saving network traffic when serving files
// with good compression ratio.
//
// See also RequestCtx.SendFileBytes.
//
// WARNING: do not pass any user supplied paths to this function!
// WARNING: if path is based on user input users will be able to request
// any file on your filesystem! Use fasthttp.FS with a sane Root instead.
func ServeFileBytesUncompressed(ctx *RequestCtx, path []byte) {
	ServeFileUncompressed(ctx, b2s(path))
}

// ServeFileUncompressed returns HTTP response containing file contents
// from the given path.
//
// Directory contents is returned if path points to directory.
//
// ServeFile may be used for saving network traffic when serving files
// with good compression ratio.
//
// See also RequestCtx.SendFile.
//
// WARNING: do not pass any user supplied paths to this function!
// WARNING: if path is based on user input users will be able to request
// any file on your filesystem! Use fasthttp.FS with a sane Root instead.
func ServeFileUncompressed(ctx *RequestCtx, path string) {
	ctx.Request.Header.delBytesCaseInsensitive(strAcceptEncoding)
	ServeFile(ctx, path)
}

// ServeFileBytes returns HTTP response containing compressed file contents
// from the given path.
//
// HTTP response may contain uncompressed file contents in the following cases:
//
//   - Missing 'Accept-Encoding: gzip' request header.
//   - No write access to directory containing the file.
//
// Directory contents is returned if path points to directory.
//
// Use ServeFileBytesUncompressed is you don't need serving compressed
// file contents.
//
// See also RequestCtx.SendFileBytes, ServeFileLiteral.
//
// WARNING: do not pass any user supplied paths to this function!
// WARNING: if path is based on user input users will be able to request
// any file on your filesystem! Use fasthttp.FS with a sane Root instead.
func ServeFileBytes(ctx *RequestCtx, path []byte) {
	ServeFile(ctx, b2s(path))
}

// ServeFile returns HTTP response containing compressed file contents
// from the given path.
//
// HTTP response may contain uncompressed file contents in the following cases:
//
//   - Missing 'Accept-Encoding: gzip' request header.
//   - No write access to directory containing the file.
//
// Directory contents is returned if path points to directory.
//
// Use ServeFileUncompressed is you don't need serving compressed file contents.
//
// ServeFile interprets path as a URI path internally. Percent-encoded
// sequences may be decoded, and '?' or '#' may be treated as URI delimiters.
// Use ServeFileLiteral if you need literal path semantics.
//
// See also RequestCtx.SendFile, ServeFileLiteral.
//
// WARNING: do not pass any user supplied paths to this function!
// WARNING: if path is based on user input users will be able to request
// any file on your filesystem! Use fasthttp.FS with a sane Root instead.
func ServeFile(ctx *RequestCtx, path string) {
	rootFSOnce.Do(func() {
		rootFSHandler = rootFS.NewRequestHandler()
	})

	path, ok := normalizeServeFilePath(ctx, path)
	if !ok {
		return
	}
	ctx.Request.SetRequestURI(path)
	rootFSHandler(ctx)
}

// ServeFileLiteral returns HTTP response containing compressed file contents
// from the given path using literal path semantics.
//
// Reserved URI characters in path such as '%', '?' and '#' are preserved
// instead of being interpreted during internal request URI processing.
//
// HTTP response may contain uncompressed file contents in the following cases:
//
//   - Missing 'Accept-Encoding: gzip' request header.
//   - No write access to directory containing the file.
//
// Directory contents is returned if path points to directory.
//
// Use ServeFileUncompressed if you don't need serving compressed file contents.
//
// See also RequestCtx.SendFileLiteral, ServeFile.
//
// WARNING: do not pass any user supplied paths to this function!
// WARNING: if path is based on user input users will be able to request
// any file on your filesystem! Use fasthttp.FS with a sane Root instead.
func ServeFileLiteral(ctx *RequestCtx, path string) {
	rootFSOnce.Do(func() {
		rootFSHandler = rootFS.NewRequestHandler()
	})

	path, ok := normalizeServeFilePath(ctx, path)
	if !ok {
		return
	}
	ctx.Request.SetRequestURIBytes(appendQuotedPath(nil, s2b(path)))
	rootFSHandler(ctx)
}

var (
	rootFSOnce sync.Once
	rootFS     = &FS{
		PathRewrite:        serveFilePathRewrite,
		Root:               "",
		AllowEmptyRoot:     true,
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		AcceptByteRange:    true,
	}
	rootFSHandler RequestHandler
)

// ServeFS returns HTTP response containing compressed file contents from the given fs.FS's path.
//
// HTTP response may contain uncompressed file contents in the following cases:
//
//   - Missing 'Accept-Encoding: gzip' request header.
//   - No write access to directory containing the file.
//
// Directory contents is returned if path points to directory.
//
// ServeFS interprets path as a URI path internally. Percent-encoded
// sequences may be decoded, and '?' or '#' may be treated as URI delimiters.
// Use ServeFSLiteral if you need literal path semantics.
//
// See also ServeFile, ServeFSLiteral.
func ServeFS(ctx *RequestCtx, filesystem fs.FS, path string) {
	serveFS(ctx, filesystem, path, false)
}

// ServeFSLiteral returns HTTP response containing compressed file contents
// from the given fs.FS's path using literal path semantics.
//
// Reserved URI characters in path such as '%', '?' and '#' are preserved
// instead of being interpreted during internal request URI processing.
//
// HTTP response may contain uncompressed file contents in the following cases:
//
//   - Missing 'Accept-Encoding: gzip' request header.
//   - No write access to directory containing the file.
//
// Directory contents is returned if path points to directory.
//
// See also ServeFS, ServeFileLiteral.
func ServeFSLiteral(ctx *RequestCtx, filesystem fs.FS, path string) {
	serveFS(ctx, filesystem, path, true)
}

func serveFS(ctx *RequestCtx, filesystem fs.FS, path string, literal bool) {
	f := &FS{
		FS:                 filesystem,
		Root:               "",
		AllowEmptyRoot:     true,
		GenerateIndexPages: true,
		Compress:           true,
		CompressBrotli:     true,
		CompressZstd:       true,
		AcceptByteRange:    true,
		// This FS serves exactly one request, so its cache can never be hit
		// again. Skipping it drops a cleaner goroutine per call and releases the
		// file when the response body closes instead of at GC time.
		SkipCache: true,
	}
	handler := f.NewRequestHandler()

	if literal {
		ctx.Request.SetRequestURIBytes(appendQuotedPath(nil, s2b(path)))
	} else {
		ctx.Request.SetRequestURI(path)
	}
	handler(ctx)
}

func normalizeServeFilePath(ctx *RequestCtx, path string) (string, bool) {
	if path == "" || !filepath.IsAbs(path) {
		// extend relative path to absolute path
		hasTrailingSlash := path != "" && (path[len(path)-1] == '/' || path[len(path)-1] == '\\')

		var err error
		path = filepath.FromSlash(path)
		if path, err = filepath.Abs(path); err != nil {
			ctx.Logger().Printf("cannot resolve path %q to absolute file path: %v", path, err)
			ctx.Error("Internal Server Error", StatusInternalServerError)
			return "", false
		}
		if hasTrailingSlash {
			path += "/"
		}
	}

	// convert the path to forward slashes regardless the OS in order to set the URI properly
	// the handler will convert back to OS path separator before opening the file
	return filepath.ToSlash(path), true
}

// PathRewriteFunc must return new request path based on arbitrary ctx
// info such as ctx.Path().
//
// Path rewriter is used in FS for translating the current request
// to the local filesystem path relative to FS.Root.
//
// The returned path must not contain '..' path segments due to security reasons,
// since such paths may refer files outside FS.Root.
//
// The returned path may refer to ctx members. For example, ctx.Path().
type PathRewriteFunc func(ctx *RequestCtx) []byte

// NewVHostPathRewriter returns path rewriter, which strips slashesCount
// leading slashes from the path and prepends the path with request's host,
// thus simplifying virtual hosting for static files.
//
// Examples:
//
//   - host=foobar.com, slashesCount=0, original path="/foo/bar".
//     Resulting path: "/foobar.com/foo/bar"
//
//   - host=img.aaa.com, slashesCount=1, original path="/images/123/456.jpg"
//     Resulting path: "/img.aaa.com/123/456.jpg"
func NewVHostPathRewriter(slashesCount int) PathRewriteFunc {
	return func(ctx *RequestCtx) []byte {
		path := ctx.Path()
		clientSlash := pathEndsInSlash(path)
		path = stripLeadingSlashes(path, slashesCount)
		if len(path) == 0 {
			// Only a directory may be served for the host itself. Tell FS
			// when the client didn't send this slash, so that it redirects.
			path = strSlash
			ctx.pathRewriteAddedSlash = !clientSlash
		}
		// Leave parent segments for FS to reject before prepending the host.
		if hasDotDotPathSegment(path) {
			return path
		}
		host := ctx.Host()
		if n := bytes.IndexAny(host, `/\`); n >= 0 {
			host = nil
		}
		if len(host) == 0 || len(bytes.Trim(host, ".")) == 0 {
			host = strInvalidHost
		}
		b := bytebufferpool.Get()
		b.B = append(b.B, '/')
		b.B = appendQuotedPath(b.B, host)
		b.B = appendQuotedPath(b.B, path)
		ctx.URI().SetPathBytes(b.B)
		bytebufferpool.Put(b)

		return ctx.Path()
	}
}

var strInvalidHost = []byte("invalid-host")

// NewPathSlashesStripper returns path rewriter, which strips slashesCount
// leading slashes from the path.
//
// Examples:
//
//   - slashesCount = 0, original path: "/foo/bar", result: "/foo/bar"
//   - slashesCount = 1, original path: "/foo/bar", result: "/bar"
//   - slashesCount = 2, original path: "/foo/bar", result: ""
//
// The returned path rewriter may be used as FS.PathRewrite .
func NewPathSlashesStripper(slashesCount int) PathRewriteFunc {
	return pathSlashesStripper(slashesCount).rewrite
}

type pathSlashesStripper int

func (n pathSlashesStripper) rewrite(ctx *RequestCtx) []byte {
	return stripLeadingSlashes(ctx.Path(), int(n))
}

// NewPathPrefixStripper returns path rewriter, which removes prefixSize bytes
// from the path prefix.
//
// Examples:
//
//   - prefixSize = 0, original path: "/foo/bar", result: "/foo/bar"
//   - prefixSize = 3, original path: "/foo/bar", result: "o/bar"
//   - prefixSize = 7, original path: "/foo/bar", result: "r"
//
// The returned path rewriter may be used as FS.PathRewrite .
func NewPathPrefixStripper(prefixSize int) PathRewriteFunc {
	return pathPrefixStripper(prefixSize).rewrite
}

type pathPrefixStripper int

func (n pathPrefixStripper) rewrite(ctx *RequestCtx) []byte {
	path := ctx.Path()
	if len(path) >= int(n) {
		path = path[n:]
	}
	return path
}

// pathRewriteKeepsURI reports whether f is returned by NewPathSlashesStripper
// or NewPathPrefixStripper, which never change ctx.URI(). Method values of a
// type share one code pointer, also when the constructor is inlined.
func pathRewriteKeepsURI(f PathRewriteFunc) bool {
	p := reflect.ValueOf(f).Pointer()
	return p == reflect.ValueOf(PathRewriteFunc(pathSlashesStripper(0).rewrite)).Pointer() ||
		p == reflect.ValueOf(PathRewriteFunc(pathPrefixStripper(0).rewrite)).Pointer()
}

// FS represents settings for request handler serving static files
// from the local filesystem. On Windows, the default filesystem rejects names
// ending in a space or period to prevent access under an alternate spelling.
//
// It is prohibited copying FS values. Create new values instead.
type FS struct {
	noCopy noCopy

	// FS is filesystem to serve files from. eg: embed.FS os.DirFS
	FS fs.FS

	// Path rewriting function.
	//
	// By default request path is not modified.
	//
	// A request for a directory without a trailing slash is redirected to
	// the scheme, host, path and query FS got, with a slash added to the
	// path, not to the rewritten path. So a PathRewrite mapping exactly
	// /latest to /docs gets /latest/ next and must handle it too. Whether
	// to redirect depends on the path FS got: if it ends with a slash, the
	// directory index is served even if the rewritten path has none.
	PathRewrite PathRewriteFunc

	// PathNotFound fires when file is not found in filesystem
	// this functions tries to replace "Cannot open requested path"
	// server response giving to the programmer the control of server flow.
	//
	// By default PathNotFound returns
	// "Cannot open requested path"
	PathNotFound RequestHandler

	// Suffixes list to add to compressedFileSuffix depending on encoding
	//
	// This value has sense only if Compress is set.
	//
	// FSCompressedFileSuffixes is used by default, and for any encoding
	// missing from the map or set to an empty suffix. If two encodings end up
	// with the same suffix, FSCompressedFileSuffixes is used for all of them.
	CompressedFileSuffixes map[string]string

	// If CleanStop is set, the channel can be closed to stop the cleanup handlers
	// for the FS RequestHandlers created with NewRequestHandler.
	// NEVER close this channel while the handler is still being used!
	CleanStop chan struct{}

	h RequestHandler

	// Path to the root directory to serve files from.
	//
	// Symbolic links under Root are only followed while they stay inside
	// it, see AllowSymlinksOutsideRoot.
	// If Root is a file, its compressed copies are confined to its parent directory.
	Root string

	// Path to the compressed root directory to serve files from. If this value
	// is empty, Root is used.
	//
	// When a separate directory is used, FS writes compressed copies under
	// .fasthttp-<SHA-256 of the normalized Root path>, so distinct root paths can
	// share a cache. Copies in the previous flat layout are regenerated on
	// demand. Give older handlers a separate CompressRoot for each Root
	// and remove their flat caches once those handlers stop using them.
	// Keep a shared cache outside publicly served roots.
	//
	// Compressed copies are confined to CompressRoot (or its parent directory
	// if it is a file) unless it is a whole volume or AllowSymlinksOutsideRoot is set.
	CompressRoot string

	// Suffix to add to the name of cached compressed file.
	//
	// This value has sense only if Compress is set.
	//
	// FSCompressedFileSuffix is used by default.
	CompressedFileSuffix string

	// List of index file names to try opening during directory access.
	//
	// For example:
	//
	//     * index.html
	//     * index.htm
	//     * my-super-index.xml
	//
	// By default the list is empty.
	IndexNames []string

	// Expiration duration for inactive file handlers.
	//
	// Up to 4096 files of up to 8 KiB each are cached in memory rather than
	// as open file handles, so changes to them are served only after their
	// cache entries expire.
	//
	// FSHandlerCacheDuration is used by default.
	CacheDuration time.Duration

	once sync.Once

	// AllowEmptyRoot controls what happens when Root is empty. When false (default) it will default to the
	// current working directory. An empty root is mostly useful when you want to use absolute paths
	// on windows that are on different filesystems. On linux setting your Root to "/" already allows you to use
	// absolute paths on any filesystem.
	AllowEmptyRoot bool

	// AllowSymlinksOutsideRoot makes FS follow symbolic links that lead
	// outside Root, or outside CompressRoot for the compressed copies.
	//
	// By default, when FS serves files from the OS filesystem (FS.FS is nil),
	// every file FS opens, stats or writes for a request is resolved with
	// os.Root, so it stays inside its root directory even if a path component
	// is a symbolic link. Requested files, index files and directory listings
	// are resolved in Root, and the compressed copies FS writes are resolved
	// in CompressRoot. Symbolic links that point outside the root, and
	// absolute symbolic links, are then not followed: requests for paths
	// through them are answered as if the path could not be opened (404,
	// or 403 for an index file). Generated index pages still list such
	// links. Symbolic links that stay inside the root keep working, and
	// Root and CompressRoot themselves may be symbolic links. A Root or
	// CompressRoot that is empty or a whole volume, such as "/", has no
	// directory to confine paths to, so paths in it are used as they are;
	// the other one is still confined.
	//
	// Set this only if Root deliberately links to files elsewhere. Paths are
	// then joined with Root and opened as they are.
	AllowSymlinksOutsideRoot bool

	// Uses brotli encoding and fallbacks to zstd or gzip in responses if set to true, uses zstd or gzip if set to false.
	//
	// This value has sense only if Compress is set.
	//
	// Brotli encoding is disabled by default.
	CompressBrotli bool

	// Uses zstd encoding and fallbacks to gzip in responses if set to true, uses gzip if set to false.
	//
	// This value has sense only if Compress is set.
	//
	// zstd encoding is disabled by default.
	CompressZstd bool

	// Index pages for directories without files matching IndexNames
	// are automatically generated if set.
	//
	// Directory index generation may be quite slow for directories
	// with many files (more than 1K), so it is discouraged enabling
	// index pages' generation for such directories.
	//
	// By default index pages aren't generated.
	GenerateIndexPages bool

	// Transparently compresses responses if set to true.
	//
	// The server tries minimizing CPU usage by caching compressed files.
	// It adds CompressedFileSuffix suffix to the original file name and
	// tries saving the resulting compressed file under the new file name.
	// So it is advisable to give the server write access to Root
	// and to all inner folders in order to minimize CPU usage when serving
	// compressed responses.
	//
	// Transparent compression is disabled by default.
	Compress bool

	// Enables byte range requests if set to true.
	//
	// Byte range requests are disabled by default.
	AcceptByteRange bool

	// Sends a weak ETag header derived from the modification time and size
	// of the served file if set to true. GET and HEAD requests with a matching
	// If-None-Match header get '304 Not Modified' responses, other methods
	// get '412 Precondition Failed'.
	//
	// Files with an unknown modification time, such as files from embed.FS,
	// get no ETag, since a size-only tag cannot reliably detect changes.
	// If-None-Match also honors an ETag already set on the response before FS runs.
	//
	// ETag generation is disabled by default.
	GenerateETag bool

	// KeepHeadersOnError keeps the response headers set before FS when it
	// answers with an error status, such as 403 for a directory without an
	// index or 416 for a range it can't serve, as a PathNotFound handler
	// already gets them. Only the fields that would describe the file or its
	// framing are removed, also as trailers: Content-Type, Content-Encoding,
	// Content-Length, Transfer-Encoding, Content-Range, Content-Location,
	// Content-Language, Content-Disposition, ETag, Last-Modified and the
	// digests Content-Digest, Repr-Digest, Digest and Content-MD5.
	//
	// By default error responses are reset like RequestCtx.Error does, which
	// also drops headers such as Set-Cookie or Vary set before FS.
	KeepHeadersOnError bool

	// SkipCache if true, will cache no file handler.
	//
	// By default is false.
	SkipCache bool
}

// FSCompressedFileSuffix is the suffix FS adds to the original file names
// when trying to store compressed file under the new file name.
// See FS.Compress for details.
const FSCompressedFileSuffix = ".fasthttp.gz"

// FSCompressedFileSuffixes is the suffixes FS adds to the original file names depending on encoding
// when trying to store compressed file under the new file name.
// See FS.Compress for details.
//
// This map is read during FSHandler initialization (which runs in a sync.Once).
// It is not safe for concurrent modification. Set any custom suffixes in an
// init() function or before the first call to FS.NewRequestHandler, and do not
// modify the map afterwards.
var FSCompressedFileSuffixes = map[string]string{
	"gzip": ".fasthttp.gz",
	"br":   ".fasthttp.br",
	"zstd": ".fasthttp.zst",
}

// FSHandlerCacheDuration is the default expiration duration for inactive
// file handlers opened by FS.
const FSHandlerCacheDuration = 10 * time.Second

// FSHandler returns request handler serving static files from
// the given root folder.
//
// stripSlashes indicates how many leading slashes must be stripped
// from requested path before searching requested file in the root folder.
// Examples:
//
//   - stripSlashes = 0, original path: "/foo/bar", result: "/foo/bar"
//   - stripSlashes = 1, original path: "/foo/bar", result: "/bar"
//   - stripSlashes = 2, original path: "/foo/bar", result: ""
//
// The returned request handler automatically generates index pages
// for directories without index.html.
//
// The returned handler caches requested file handles
// for FSHandlerCacheDuration.
// Make sure your program has enough 'max open files' limit aka
// 'ulimit -n' if root folder contains many files.
//
// Do not create multiple request handler instances for the same
// (root, stripSlashes) arguments - just reuse a single instance.
// Otherwise goroutine leak will occur.
func FSHandler(root string, stripSlashes int) RequestHandler {
	fs := &FS{
		Root:               root,
		IndexNames:         []string{"index.html"},
		GenerateIndexPages: true,
		AcceptByteRange:    true,
	}
	if stripSlashes > 0 {
		fs.PathRewrite = NewPathSlashesStripper(stripSlashes)
	}
	return fs.NewRequestHandler()
}

// NewRequestHandler returns new request handler with the given FS settings.
//
// The returned handler caches requested file handles
// for FS.CacheDuration.
// Make sure your program has enough 'max open files' limit aka
// 'ulimit -n' if FS.Root folder contains many files.
//
// Do not create multiple request handlers from a single FS instance -
// just reuse a single request handler.
func (fs *FS) NewRequestHandler() RequestHandler {
	fs.once.Do(fs.initRequestHandler)
	return fs.h
}

func (fs *FS) normalizeRoot(root string) string {
	// fs.FS uses relative paths, that paths are slash-separated on all systems, even Windows.
	if fs.FS == nil {
		// Serve files from the current working directory if Root is empty or if Root is a relative path.
		if (!fs.AllowEmptyRoot && root == "") || (root != "" && !filepath.IsAbs(root)) {
			path, err := os.Getwd()
			if err != nil {
				path = "."
			}
			root = path + "/" + root
		}

		// convert the root directory slashes to the native format
		root = filepath.FromSlash(root)
	} else {
		if root == "" {
			return root
		}

		// Normalize fs.FS roots to slash-separated relative paths.
		root = strings.ReplaceAll(root, "\\", "/")
		root = strings.TrimLeft(root, "/")
		if root == "" {
			return root
		}
		root = path.Clean(root)
		if root == "." {
			return "."
		}
		return root
	}

	// strip trailing slashes from the root path
	for root != "" && root[len(root)-1] == os.PathSeparator {
		root = root[:len(root)-1]
	}
	return root
}

func (fs *FS) initRequestHandler() {
	root := fs.normalizeRoot(fs.Root)

	compressRoot := fs.CompressRoot
	if compressRoot == "" {
		compressRoot = root
	} else {
		compressRoot = fs.normalizeRoot(compressRoot)
	}

	// Start from the defaults and take each suffix the caller set, so a map
	// written before zstd support (gzip and br only) keeps its suffixes.
	compressedFileSuffixes := make(map[string]string, len(FSCompressedFileSuffixes))
	maps.Copy(compressedFileSuffixes, FSCompressedFileSuffixes)
	for encoding, suffix := range fs.CompressedFileSuffixes {
		if suffix != "" {
			compressedFileSuffixes[encoding] = suffix
		}
	}
	if compressedFileSuffixes["br"] == compressedFileSuffixes["gzip"] ||
		compressedFileSuffixes["br"] == compressedFileSuffixes["zstd"] ||
		compressedFileSuffixes["gzip"] == compressedFileSuffixes["zstd"] {
		clear(compressedFileSuffixes)
		maps.Copy(compressedFileSuffixes, FSCompressedFileSuffixes)
	}

	if fs.CompressedFileSuffix != "" {
		compressedFileSuffixes["gzip"] = fs.CompressedFileSuffix
		compressedFileSuffixes["br"] = FSCompressedFileSuffixes["br"]
		compressedFileSuffixes["zstd"] = FSCompressedFileSuffixes["zstd"]
	}

	h := &fsHandler{
		filesystem:             fs.FS,
		root:                   root,
		indexNames:             fs.IndexNames,
		pathRewrite:            fs.PathRewrite,
		pathRewriteKeepsURI:    pathRewriteKeepsURI(fs.PathRewrite),
		generateIndexPages:     fs.GenerateIndexPages,
		compress:               fs.Compress,
		compressBrotli:         fs.CompressBrotli,
		compressZstd:           fs.CompressZstd,
		compressRoot:           compressRoot,
		pathNotFound:           fs.PathNotFound,
		acceptByteRange:        fs.AcceptByteRange,
		generateETag:           fs.GenerateETag,
		keepHeadersOnError:     fs.KeepHeadersOnError,
		skipCache:              fs.SkipCache,
		compressedFileSuffixes: compressedFileSuffixes,
	}

	h.cacheManager = newCacheManager(fs)

	if h.filesystem == nil {
		h.filesystem = newOSFS(root, compressRoot, fs.AllowSymlinksOutsideRoot)
		if fs.Compress && root != compressRoot {
			// A single-file CompressRoot keeps its cache in its parent.
			cacheDir := compressRoot
			if fi, err := os.Stat(compressRoot); err == nil && !fi.IsDir() {
				cacheDir = strings.TrimSuffix(compressRoot, filepath.Base(compressRoot))
			}
			h.compressRoot = compressedCacheDir(root, cacheDir)
		}
	}

	if fs.SkipCache {
		// noopCacheManager.Close is a no-op, so there is nothing to stop.
		fs.h = h.handleRequest
		return
	}

	// Use a >16-byte backing array so the cleanup owner doesn't fall under
	// runtime's tiny pointer-free allocation batching.
	cacheCleaner := make([]byte, 32)
	runtime.AddCleanup(&cacheCleaner[0], cacheManager.Close, h.cacheManager)
	fs.h = func(ctx *RequestCtx) {
		h.handleRequest(ctx)
		// Keep the cleanup owner captured by fs.h and alive until
		// h.handleRequest returns, since its cleanup stops the cache cleaner.
		runtime.KeepAlive(cacheCleaner)
	}
}

type fsHandler struct {
	smallFileReaderPool sync.Pool
	filesystem          fs.FS

	cacheManager cacheManager

	// smallFilesInMemory counts the cached files held in memory, which
	// maxSmallFilesInMemory bounds.
	smallFilesInMemory atomic.Int64

	pathRewrite            PathRewriteFunc
	pathRewriteKeepsURI    bool
	pathNotFound           RequestHandler
	compressedFileSuffixes map[string]string

	root               string
	compressRoot       string
	indexNames         []string
	generateIndexPages bool
	compress           bool
	compressBrotli     bool
	compressZstd       bool
	acceptByteRange    bool
	generateETag       bool
	keepHeadersOnError bool
	skipCache          bool
}

type fsFile struct {
	lastModified time.Time

	t               time.Time
	f               fs.File
	h               *fsHandler
	filename        string // fs.FileInfo.Name() return filename, isn't filepath.
	contentType     string
	dirIndex        []byte // contents of a file served from memory, f is nil then
	lastModifiedStr []byte
	etag            []byte

	bigFiles      []*bigFileReader
	fileReader    *bigFileReader // The reader using f, which only Release closes. Protected by bigFilesLock.
	contentLength int
	readersCount  int // Includes one reference while the file is cached.

	bigFilesLock  sync.Mutex
	cacheBigFiles bool // Protected by bigFilesLock once the file is published.
	compressed    bool

	// inCompressRoot is set for a compressed copy FS wrote to CompressRoot,
	// which reopen opens in CompressRoot rather than in Root.
	inCompressRoot bool

	// countedInMemory is set while the file counts toward its handler's
	// smallFilesInMemory.
	countedInMemory bool

	// servesDir is set for the index of a directory, which a request without the slash is redirected from.
	servesDir bool
}

type fsFileReader interface {
	io.ReadCloser
	io.WriterTo
	UpdateByteRange(startPos, endPos int) error
}

func (ff *fsFile) NewReader() (fsFileReader, error) {
	if ff.isBig() {
		return ff.bigFileReader()
	}
	return ff.smallFileReader(), nil
}

func (ff *fsFile) smallFileReader() *fsSmallFileReader {
	v := ff.h.smallFileReaderPool.Get()
	if v == nil {
		v = &fsSmallFileReader{}
	}
	r := v.(*fsSmallFileReader) //nolint:forcetypeassert
	r.ff = ff
	r.endPos = ff.contentLength
	if r.startPos > 0 {
		panic("bug: fsSmallFileReader with non-nil startPos found in the pool")
	}
	return r
}

// Files bigger than this size are sent with sendfile.
const maxSmallFileSize = 2 * 4096

// maxSmallFilesInMemory bounds how many small files one FS keeps in memory,
// and with that the file contents it holds to 32 MiB. Past it, small files
// are cached as open files and read on every request, so paths an attacker
// can vary, such as letter case on a case-insensitive filesystem, can't make
// it hold file contents without limit.
const maxSmallFilesInMemory = 4096

func (ff *fsFile) isBig() bool {
	if _, ok := ff.h.filesystem.(*osFS); !ok { // fs.FS only uses bigFileReader, memory cache uses fsSmallFileReader
		return ff.f != nil
	}
	return ff.contentLength > maxSmallFileSize && len(ff.dirIndex) == 0
}

// Keep readers for concurrent downloads without retaining a descriptor
// for every request in the largest burst until the file expires.
const maxIdleBigFileReaders = 16

func (ff *fsFile) bigFileReader() (fsFileReader, error) {
	if ff.f == nil {
		return nil, errors.New("bug: ff.f must be non-nil in big file reader")
	}

	var r *bigFileReader

	ff.bigFilesLock.Lock()
	n := len(ff.bigFiles)
	if n > 0 {
		r = ff.bigFiles[n-1]
		ff.bigFiles = ff.bigFiles[:n-1]
	} else if seeker, ok := ff.f.(io.Seeker); ok && ff.fileReader == nil {
		r = &bigFileReader{
			f:  ff.f,
			ff: ff,
		}
		ff.fileReader = r
		// The check whether a file is compressible moves the offset of a file
		// that can't seek. Open such a file again.
		if seekToStart(seeker) != nil {
			r = nil
		}
	}
	ff.bigFilesLock.Unlock()

	if r == nil {
		f, err := ff.reopen()
		if _, ok := ff.f.(io.ReaderAt); ok && ff.contentLength >= 0 {
			// The file may have been removed or replaced since it was cached.
			// Read the version the cached headers describe from ff.f then.
			// smallFileReader can't read a file with a negative size until EOF.
			if err != nil {
				return ff.smallFileReader(), nil //nolint:nilerr
			}
			fileInfo, err := f.Stat()
			if err != nil || !ff.isCachedFile(fileInfo) {
				_ = f.Close()
				return ff.smallFileReader(), nil //nolint:nilerr
			}
		}
		if err != nil {
			return nil, fmt.Errorf("cannot open already opened file: %w", err)
		}
		r = &bigFileReader{
			f:  f,
			ff: ff,
		}
	}

	// The file may have grown since its size was cached. Stop at the cached
	// size, so nothing follows the body the Content-Length announces. A file
	// with a negative size is streamed until EOF.
	r.r = r.f
	if ff.contentLength >= 0 {
		r.lr.R = r.f
		r.lr.N = int64(ff.contentLength)
		r.r = &r.lr
	}
	return r, nil
}

// isCachedFile reports whether info is of the file ff.f has open, not of one
// that replaced it. The file itself may have been written to since.
func (ff *fsFile) isCachedFile(info fs.FileInfo) bool {
	if _, ok := ff.f.(*os.File); ok {
		cached, err := ff.f.Stat()
		return err == nil && os.SameFile(cached, info)
	}
	// os.SameFile only knows the files of the os package.
	return info.Size() == int64(ff.contentLength) && info.ModTime().Equal(ff.lastModified)
}

// reopen opens the file ff serves once more, in the root it was opened in.
func (ff *fsFile) reopen() (fs.File, error) {
	if o, ok := ff.h.filesystem.(*osFS); ok && ff.inCompressRoot {
		f, err := o.compressRoot.open(ff.filename)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	return ff.h.filesystem.Open(ff.filename)
}

func (ff *fsFile) Release() {
	if ff.countedInMemory {
		ff.countedInMemory = false
		ff.h.smallFilesInMemory.Add(-1)
	}
	if ff.f != nil {
		_ = ff.f.Close()
	}
}

// evict closes idle readers before dropping the cache's reference. Active
// readers keep the file alive and close their own handles when done.
func (ff *fsFile) evict() {
	if ff.isBig() {
		ff.bigFilesLock.Lock()
		ff.cacheBigFiles = false
		idle := ff.bigFiles
		ff.bigFiles = nil
		ff.bigFilesLock.Unlock()
		for _, r := range idle {
			if r != ff.fileReader {
				_ = r.f.Close()
			}
		}
	}
	ff.decReadersCount()
}

func (ff *fsFile) decReadersCount() {
	ff.h.cacheManager.DecReadersCount(ff)
}

// bigFileReader attempts to trigger sendfile
// for sending big files over the wire.
type bigFileReader struct {
	f  fs.File
	ff *fsFile
	r  io.Reader
	lr io.LimitedReader
}

func (r *bigFileReader) UpdateByteRange(startPos, endPos int) error {
	seeker, ok := r.f.(io.Seeker)
	if !ok {
		return errors.New("must implement seek")
	}
	if _, err := seeker.Seek(int64(startPos), io.SeekStart); err != nil {
		return err
	}
	r.r = &r.lr
	r.lr.R = r.f
	r.lr.N = int64(endPos - startPos + 1)
	return nil
}

func (r *bigFileReader) Read(p []byte) (int, error) {
	return r.r.Read(p)
}

func (r *bigFileReader) WriteTo(w io.Writer) (int64, error) {
	if rf, ok := w.(io.ReaderFrom); ok {
		// fast path. Send file must be triggered
		return rf.ReadFrom(r.r)
	}

	// slow path
	return copyZeroAlloc(w, r.r)
}

func (r *bigFileReader) Close() error {
	ff := r.ff
	defer ff.decReadersCount()

	seeker, ok := r.f.(io.Seeker)
	if !ok {
		// A non-seekable file was opened just for this request.
		// Close it directly since it can't be reused.
		return r.f.Close()
	}
	err := seekToStart(seeker)
	if err == nil {
		ff.bigFilesLock.Lock()
		// ff.f stays open anyway, so its reader is kept even if the pool is full.
		if ff.cacheBigFiles && (len(ff.bigFiles) < maxIdleBigFileReaders || r == ff.fileReader) {
			ff.bigFiles = append(ff.bigFiles, r)
			ff.bigFilesLock.Unlock()
			return nil
		}
		ff.bigFilesLock.Unlock()
	}
	if r != ff.fileReader {
		_ = r.f.Close()
	}
	return err
}

func seekToStart(seeker io.Seeker) error {
	n, err := seeker.Seek(0, io.SeekStart)
	if err == nil && n != 0 {
		err = errors.New("bug: seek to start returned (non-zero, nil)")
	}
	return err
}

type fsSmallFileReader struct {
	ff       *fsFile
	startPos int
	endPos   int
}

func (r *fsSmallFileReader) Close() error {
	ff := r.ff
	ff.decReadersCount()
	r.ff = nil
	r.startPos = 0
	r.endPos = 0
	ff.h.smallFileReaderPool.Put(r)
	return nil
}

func (r *fsSmallFileReader) UpdateByteRange(startPos, endPos int) error {
	r.startPos = startPos
	r.endPos = endPos + 1
	return nil
}

func (r *fsSmallFileReader) Read(p []byte) (int, error) {
	tailLen := r.endPos - r.startPos
	if tailLen <= 0 {
		return 0, io.EOF
	}
	if len(p) > tailLen {
		p = p[:tailLen]
	}

	ff := r.ff
	if ff.f != nil {
		ra, ok := ff.f.(io.ReaderAt)
		if !ok {
			return 0, errors.New("must implement readat")
		}
		n, err := ra.ReadAt(p, int64(r.startPos))
		r.startPos += n
		return n, err
	}

	n := copy(p, ff.dirIndex[r.startPos:])
	r.startPos += n
	return n, nil
}

func (r *fsSmallFileReader) WriteTo(w io.Writer) (int64, error) {
	ff := r.ff

	var n int
	var err error
	if ff.f == nil {
		b := ff.dirIndex[r.startPos:r.endPos]
		n, err = w.Write(b)
		r.startPos += n
		if err == nil && n != len(b) {
			err = io.ErrShortWrite
		}
		return int64(n), err
	}

	if rf, ok := w.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}

	curPos := r.startPos
	bufv := copyBufPool.Get()
	buf := bufv.([]byte) //nolint:forcetypeassert
	for err == nil {
		tailLen := r.endPos - curPos
		if tailLen <= 0 {
			break
		}
		if len(buf) > tailLen {
			buf = buf[:tailLen]
		}
		ra, ok := ff.f.(io.ReaderAt)
		if !ok {
			return 0, errors.New("must implement readat")
		}
		n, readErr := ra.ReadAt(buf, int64(curPos))
		nw, errw := w.Write(buf[:n])
		curPos += nw
		if errw == nil && nw != n {
			errw = io.ErrShortWrite
		}
		// The destination writer's error takes precedence, including an
		// io.EOF from a pipe writer after a partial copy. It must never be
		// cleared by the source EOF handling below.
		if errw != nil {
			err = errw
			break
		}
		// ReadAt may return data together with io.EOF when the file shrank
		// after its size was cached. That EOF only marks the end of the source:
		// stop here, otherwise curPos stays below endPos and the loop keeps
		// issuing empty writes.
		if readErr == io.EOF {
			break
		}
		err = readErr
	}
	copyBufPool.Put(bufv)

	written := curPos - r.startPos
	r.startPos = curPos
	return int64(written), err
}

type cacheManager interface {
	Close()
	DecReadersCount(ff *fsFile)
	GetFileFromCache(cacheKind CacheKind, path []byte) (*fsFile, bool)
	SetFileToCache(cacheKind CacheKind, path []byte, ff *fsFile) *fsFile
}

var (
	_ cacheManager = (*inMemoryCacheManager)(nil)
	_ cacheManager = (*noopCacheManager)(nil)
)

type CacheKind uint8

const (
	defaultCacheKind CacheKind = iota
	brotliCacheKind
	gzipCacheKind
	zstdCacheKind
)

func newCacheManager(fs *FS) cacheManager {
	if fs.SkipCache {
		return &noopCacheManager{}
	}

	cacheDuration := fs.CacheDuration
	if cacheDuration <= 0 {
		cacheDuration = FSHandlerCacheDuration
	}

	instance := &inMemoryCacheManager{
		cacheDuration: cacheDuration,
		cache:         make(map[string]*fsFile),
		cacheBrotli:   make(map[string]*fsFile),
		cacheGzip:     make(map[string]*fsFile),
		cacheZstd:     make(map[string]*fsFile),
		cleanStop:     make(chan struct{}),
	}

	go instance.handleCleanCache(fs.CleanStop)

	return instance
}

type noopCacheManager struct {
	cacheLock sync.Mutex
}

func (*noopCacheManager) Close() {}

func (n *noopCacheManager) DecReadersCount(ff *fsFile) {
	release := false

	n.cacheLock.Lock()
	ff.readersCount--
	if ff.readersCount < 0 {
		n.cacheLock.Unlock()
		panic("bug: fsFile.readersCount < 0")
	}
	if ff.readersCount == 0 {
		release = true
	}
	n.cacheLock.Unlock()

	if release {
		ff.Release()
	}
}

func (*noopCacheManager) GetFileFromCache(cacheKind CacheKind, path []byte) (*fsFile, bool) {
	return nil, false
}

func (n *noopCacheManager) SetFileToCache(cacheKind CacheKind, path []byte, ff *fsFile) *fsFile {
	n.cacheLock.Lock()
	ff.readersCount++
	n.cacheLock.Unlock()
	return ff
}

type inMemoryCacheManager struct {
	noopCacheManager

	cache         map[string]*fsFile
	cacheBrotli   map[string]*fsFile
	cacheGzip     map[string]*fsFile
	cacheZstd     map[string]*fsFile
	cacheDuration time.Duration
	cleanStop     chan struct{}
	closed        bool
}

func (cm *inMemoryCacheManager) Close() {
	cm.cleanCache(true)
}

func (cm *inMemoryCacheManager) getFsCache(cacheKind CacheKind) map[string]*fsFile {
	fileCache := cm.cache
	switch cacheKind {
	case brotliCacheKind:
		fileCache = cm.cacheBrotli
	case gzipCacheKind:
		fileCache = cm.cacheGzip
	case zstdCacheKind:
		fileCache = cm.cacheZstd
	}

	return fileCache
}

func (cm *inMemoryCacheManager) GetFileFromCache(cacheKind CacheKind, path []byte) (*fsFile, bool) {
	cm.cacheLock.Lock()
	var ff *fsFile
	var ok bool
	if !cm.closed {
		fileCache := cm.getFsCache(cacheKind)
		ff, ok = fileCache[string(path)]
	}
	if ok {
		ff.readersCount++
	}
	cm.cacheLock.Unlock()

	return ff, ok
}

func (cm *inMemoryCacheManager) SetFileToCache(cacheKind CacheKind, path []byte, ff *fsFile) *fsFile {
	cm.cacheLock.Lock()
	if cm.closed {
		ff.readersCount++
		cm.cacheLock.Unlock()
		return ff
	}

	fileCache := cm.getFsCache(cacheKind)
	ff1, ok := fileCache[string(path)]
	if !ok {
		fileCache[string(path)] = ff
		ff.cacheBigFiles = true
		ff.readersCount += 2 // The cache and the first request.
	} else {
		ff1.readersCount++
	}
	cm.cacheLock.Unlock()

	if ok {
		// The file has been already opened by another
		// goroutine, so close the current file and use
		// the file opened by another goroutine instead.
		ff.Release()
		ff = ff1
	}

	return ff
}

func (cm *inMemoryCacheManager) handleCleanCache(cleanStop chan struct{}) {
	t := time.NewTicker(cm.cacheDuration / 2)
	defer t.Stop()

	for {
		select {
		case <-t.C:
			cm.cleanCache(false)
		case <-cm.cleanStop:
			return
		case _, stillOpen := <-cleanStop:
			// Ignore values send on the channel, only stop when it is closed.
			if !stillOpen {
				cm.Close()
				return
			}
		}
	}
}

func (cm *inMemoryCacheManager) cleanCache(closeAll bool) {
	var expired []*fsFile
	cm.cacheLock.Lock()
	if cm.closed {
		cm.cacheLock.Unlock()
		return
	}
	if closeAll {
		cm.closed = true
		close(cm.cleanStop)
	}
	now := time.Now()
	for _, cache := range []map[string]*fsFile{cm.cache, cm.cacheBrotli, cm.cacheGzip, cm.cacheZstd} {
		for k, ff := range cache {
			if closeAll || now.Sub(ff.t) > cm.cacheDuration {
				delete(cache, k)
				expired = append(expired, ff)
			}
		}
	}
	cm.cacheLock.Unlock()

	for _, ff := range expired {
		ff.evict()
	}
}

func (h *fsHandler) pathToFilePath(path []byte, hasTrailingSlash bool) string {
	if hasTrailingSlash {
		path = path[:len(path)-1]
	}
	hasLeadingSlash := len(path) > 0 && path[0] == '/'

	if _, ok := h.filesystem.(*osFS); !ok {
		root := h.root
		if root == "." {
			root = ""
		}
		if len(path) < 1 || (hasLeadingSlash && len(path) == 1) {
			if h.root == "." {
				return "."
			}
			return root
		}

		if root == "" {
			if hasLeadingSlash {
				return string(path[1:])
			}
			return string(path)
		}

		// Use byte buffer pool to avoid string concatenation allocations.
		b := bytebufferpool.Get()
		defer bytebufferpool.Put(b)

		b.B = append(b.B, root...)
		b.B = append(b.B, '/')
		if hasLeadingSlash {
			b.B = append(b.B, path[1:]...)
		} else {
			b.B = append(b.B, path...)
		}

		return string(b.B)
	}

	// Use byte buffer pool to avoid string concatenation allocations
	b := bytebufferpool.Get()
	defer bytebufferpool.Put(b)

	b.B = append(b.B, h.root...)
	if hasLeadingSlash {
		b.B = append(b.B, path...)
	} else {
		if h.root != "" && len(path) > 0 {
			b.B = append(b.B, '/')
		}
		b.B = append(b.B, path...)
	}

	// normalizeRoot takes the separator off "/" and `C:\`. Without it, "" and
	// "C:" name the working directory.
	if len(filepath.VolumeName(b2s(b.B))) == len(b.B) {
		b.B = append(b.B, filepath.Separator)
	}
	return filepath.FromSlash(string(b.B))
}

// Retain the configured path spelling for osRoot.rel, including a leading
// volume separator when the normalized compression root is empty.
func compressedCacheDir(root, compressRoot string) string {
	return fmt.Sprintf("%s%c.fasthttp-%x", compressRoot, os.PathSeparator, sha256.Sum256([]byte(root)))
}

func (h *fsHandler) filePathToCompressed(filePath string) string {
	if h.root == h.compressRoot {
		return filePath
	}
	relative, ok := strings.CutPrefix(filePath, h.root)
	if !ok {
		return filePath
	}
	if relative == "" {
		// The source root itself is a file.
		relative = "/" + filepath.Base(filePath)
	}
	return filepath.FromSlash(h.compressRoot + relative)
}

// selectEncoding pairs the preferred encoding with its cache. The selected
// cache can also hold an uncompressed file if compression wasn't possible.
func (h *fsHandler) selectEncoding(header *RequestHeader) (CacheKind, string) {
	switch {
	case h.compressBrotli && header.HasAcceptEncodingBytes(strBr):
		return brotliCacheKind, "br"
	case h.compressZstd && header.HasAcceptEncodingBytes(strZstd):
		return zstdCacheKind, "zstd"
	case header.HasAcceptEncodingBytes(strGzip):
		return gzipCacheKind, "gzip"
	default:
		return defaultCacheKind, ""
	}
}

func (h *fsHandler) handleRequest(ctx *RequestCtx) {
	// uriSchemeHost, uriPath and uriQuery are the parts of ctx.URI() as FS
	// got it, for a redirect. They stay nil while ctx.URI() keeps them.
	var path, uriSchemeHost, uriPath, uriQuery []byte
	// addedSlash is set when NewVHostPathRewriter ended the path with a slash
	// that the client didn't send.
	var addedSlash bool
	switch {
	case h.pathRewrite == nil:
		path = ctx.Path()
	case h.pathRewriteKeepsURI:
		path = h.pathRewrite(ctx)
	default:
		// PathRewrite may change ctx.URI().
		b := bytebufferpool.Get()
		defer bytebufferpool.Put(b)
		u := ctx.URI()
		b.B = u.appendSchemeHost(b.B)
		n := len(b.B)
		b.B = append(b.B, u.Path()...)
		m := len(b.B)
		b.B = u.appendQueryString(b.B)
		uriSchemeHost, uriPath, uriQuery = b.B[:n], b.B[n:m], b.B[m:]
		ctx.pathRewriteAddedSlash = false
		path = h.pathRewrite(ctx)
		addedSlash = ctx.pathRewriteAddedSlash
	}
	hasTrailingSlash := pathEndsInSlash(path)

	if n := bytes.IndexByte(path, 0); n >= 0 {
		ctx.Logger().Printf("cannot serve path with nil byte at position %d: %q", n, path)
		h.sendError(ctx, "Are you a hacker?", StatusBadRequest)
		return
	}
	// Custom filesystems define their own path syntax.
	if _, ok := h.filesystem.(*osFS); ok && hasWindowsReservedPath(path, h.root == "") {
		ctx.Logger().Printf("cannot serve Windows-reserved path: %q", path)
		h.sendError(ctx, "Forbidden", StatusForbidden)
		return
	}

	// Rewritten paths bypass ctx.Path()'s normalization, so they must be
	// checked for '..' segments here. On Windows also check normalized paths
	// before handing them to a filesystem that accepts both separators.
	// See https://github.com/valyala/fasthttp/issues/1691.
	if h.pathRewrite != nil || filepath.Separator == '\\' {
		if hasDotDotPathSegment(path) {
			ctx.Logger().Printf("cannot serve path with '..' path segment due to security reasons: %q", path)
			h.sendError(ctx, "Internal Server Error", StatusInternalServerError)
			return
		}
	}

	var byteRange []byte
	if ctx.IsGet() || ctx.IsHead() {
		// Range handling is only defined for GET, and HEAD gets the same
		// headers as GET. See https://www.rfc-editor.org/rfc/rfc9110#section-14.2
		byteRange = fsHeader(&ctx.Request.Header, strRange)
	}
	fileCacheKind, fileEncoding := defaultCacheKind, ""
	if len(byteRange) == 0 && h.compress {
		fileCacheKind, fileEncoding = h.selectEncoding(&ctx.Request.Header)
	}

	cacheKey := path
	clientSlash := hasTrailingSlash
	// Only a rewriter can drop the client's slash; the built-in strippers do so
	// only when nothing is left, so other requests skip the second path read.
	if !hasTrailingSlash && h.pathRewrite != nil && (!h.pathRewriteKeepsURI || len(path) == 0) {
		reqPath := uriPath
		if reqPath == nil {
			reqPath = ctx.Path()
		}
		if pathEndsInSlash(reqPath) {
			// Restore the slash in the cache key so requests without it
			// still get a redirect. The cache copies the key on insertion.
			clientSlash = true
			kb := acquireDirCacheKey(path)
			defer bytebufferpool.Put(kb)
			cacheKey = kb.B
		}
	}
	// NewVHostPathRewriter keeps a slash after the host when nothing else is
	// left. Redirect a client that didn't send it, even if the index is cached.
	var ff *fsFile
	var ok bool
	if hasTrailingSlash && addedSlash {
		clientSlash = false
	} else {
		ff, ok = h.cacheManager.GetFileFromCache(fileCacheKind, cacheKey)
	}
	if !ok {
		// Redirect a cached directory without opening it again.
		if !hasTrailingSlash && !clientSlash && len(path) > 0 && h.hasCachedDir(fileCacheKind, path) {
			redirectToDir(ctx, uriSchemeHost, uriPath, uriQuery)
			return
		}
		filePath := h.pathToFilePath(path, hasTrailingSlash)
		mustCompress := fileEncoding != ""

		var redirect bool
		ff, redirect = h.openForRequest(ctx, filePath, fsOpenOptions{
			compress:    mustCompress,
			encoding:    fileEncoding,
			requireDir:  hasTrailingSlash && len(path) > 1,
			clientSlash: clientSlash,
		})
		if redirect {
			redirectToDir(ctx, uriSchemeHost, uriPath, uriQuery)
			return
		}
		if ff == nil {
			return
		}

		if h.generateETag {
			ff.etag = appendFSETag(nil, ff.lastModified, ff.contentLength)
		}

		ff = h.cacheManager.SetFileToCache(fileCacheKind, cacheKey, ff)
	}

	switch h.checkPreconditions(ctx, ff) {
	case StatusPreconditionFailed:
		ff.decReadersCount()
		h.resetResponse(ctx)
		ctx.SetStatusCode(StatusPreconditionFailed)
		return
	case StatusNotModified:
		// NotModified drops trailers, so get the ETag before it.
		etag := fsResponseETag(&ctx.Response.Header, ff)
		ctx.NotModified()
		// The 200 response sets its Vary and ETag below, so add them
		// here as well.
		// See https://www.rfc-editor.org/rfc/rfc9110#section-15.4.5
		if ff.compressed {
			ctx.Response.Header.addVaryBytes(strAcceptEncoding)
		}
		if len(ff.etag) > 0 {
			ctx.Response.Header.SetBytesV(HeaderETag, ff.etag)
		} else if len(etag) > 0 && len(fsResponseETag(&ctx.Response.Header, ff)) == 0 {
			ctx.Response.Header.SetBytesV(HeaderETag, etag)
		}
		ff.decReadersCount()
		return
	}

	r, err := ff.NewReader()
	if err != nil {
		ff.decReadersCount()
		ctx.Logger().Printf("cannot obtain file reader for path=%q: %v", path, err)
		h.sendError(ctx, "Internal Server Error", StatusInternalServerError)
		return
	}

	hdr := &ctx.Response.Header
	if ff.compressed && fileEncoding != "" {
		hdr.SetContentEncoding(fileEncoding)
		hdr.addVaryBytes(strAcceptEncoding)
	}

	statusCode := StatusOK
	contentLength := ff.contentLength
	if h.acceptByteRange {
		hdr.setNonSpecial(strAcceptRanges, strBytes)
		// An empty file has no byte that a Content-Range could name, so Range
		// is ignored for it: some clients send one with every request.
		if contentLength > 0 && isSingleByteRange(byteRange) && fsIfRangeMatch(ctx, ff) {
			startPos, endPos, err := ParseByteRange(byteRange, contentLength)
			if err != nil {
				_ = r.Close()
				ctx.Logger().Printf("cannot parse byte range %q for path=%q: %v", byteRange, path, err)
				h.sendError(ctx, "Range Not Satisfiable", StatusRequestedRangeNotSatisfiable)
				// Tell the client the current length, as RFC 9110 section 15.5.17 asks.
				hdr.Set(HeaderContentRange, "bytes */"+strconv.Itoa(contentLength))
				return
			}

			if err = r.UpdateByteRange(startPos, endPos); err != nil {
				_ = r.Close()
				ctx.Logger().Printf("cannot seek byte range %q for path=%q: %v", byteRange, path, err)
				h.sendError(ctx, "Internal Server Error", StatusInternalServerError)
				return
			}

			hdr.SetContentRange(startPos, endPos, contentLength)
			contentLength = endPos - startPos + 1
			statusCode = StatusPartialContent
		}
	}

	if fsModTimeKnown(ff.lastModified) {
		hdr.setNonSpecial(strLastModified, ff.lastModifiedStr)
	}
	if len(ff.etag) > 0 {
		hdr.SetBytesV(HeaderETag, ff.etag)
	}
	if !ctx.IsHead() {
		ctx.SetBodyStream(r, contentLength)
	} else {
		if err := r.Close(); err != nil {
			ctx.Logger().Printf("cannot close file reader: %v", err)
			h.sendError(ctx, "Internal Server Error", StatusInternalServerError)
			return
		}
		ctx.Response.ResetBody()
		ctx.Response.SkipBody = true
		ctx.Response.Header.SetContentLength(contentLength)
	}
	hdr.noDefaultContentType = true
	if len(hdr.ContentType()) == 0 {
		ctx.SetContentType(ff.contentType)
	}
	ctx.SetStatusCode(statusCode)
}

// sendError is RequestCtx.Error, unless KeepHeadersOnError is set.
func (h *fsHandler) sendError(ctx *RequestCtx, msg string, statusCode int) {
	if !h.keepHeadersOnError {
		ctx.Error(msg, statusCode)
		return
	}
	h.resetResponse(ctx)
	ctx.SetStatusCode(statusCode)
	ctx.SetContentTypeBytes(defaultContentType)
	ctx.SetBodyString(msg)
}

// With KeepHeadersOnError, clear the status line and the fields describing
// the old body. Connection: close stays, whoever set it.
func (h *fsHandler) resetResponse(ctx *RequestCtx) {
	resp := &ctx.Response
	if !h.keepHeadersOnError {
		resp.Reset()
		return
	}
	// Leave the completion callback for the next full Reset.
	resp.ResetBody()
	resp.resetOptionsAndAddrs()

	hdr := &resp.Header
	hdr.statusMessage = hdr.statusMessage[:0]
	hdr.protocol = hdr.protocol[:0]
	hdr.noHTTP11 = false
	hdr.contentType = hdr.contentType[:0]
	hdr.contentEncoding = hdr.contentEncoding[:0]
	hdr.contentLength = 0
	hdr.contentLengthBytes = hdr.contentLengthBytes[:0]
	hdr.h = dropBodyFields(hdr.h)
	hdr.trailerH = dropBodyFields(hdr.trailerH)
	n, local := 0, hdr.localTrailers
	for i := range hdr.trailer {
		if !describesBody(hdr.trailer[i]) {
			hdr.trailer[n], hdr.trailer[i] = hdr.trailer[i], hdr.trailer[n]
			n++
		} else if i < local {
			hdr.localTrailers--
		}
	}
	hdr.trailer = hdr.trailer[:n]
}

// dropBodyFields removes the fields describesBody names in any spelling, as
// normalizing may be disabled, keeping the order of the others, which Del
// does not.
func dropBodyFields(args []argsKV) []argsKV {
	n := 0
	for i := range args {
		if !describesBody(args[i].key) {
			args[n], args[i] = args[i], args[n]
			n++
		}
	}
	return args[:n]
}

// describesBody reports whether key describes the replaced body or its
// framing. Transfer-Encoding is one: SetContentLength would remove it later
// by moving the last field into its place.
func describesBody(key []byte) bool {
	return caseInsensitiveCompare(key, strContentRange) ||
		caseInsensitiveCompare(key, strContentLocation) ||
		caseInsensitiveCompare(key, s2b(HeaderContentLanguage)) ||
		caseInsensitiveCompare(key, s2b(HeaderContentDisposition)) ||
		caseInsensitiveCompare(key, strETag) ||
		caseInsensitiveCompare(key, strLastModified) ||
		caseInsensitiveCompare(key, strTransferEncoding) ||
		caseInsensitiveCompare(key, s2b("Content-Digest")) ||
		caseInsensitiveCompare(key, s2b("Repr-Digest")) ||
		caseInsensitiveCompare(key, s2b("Digest")) ||
		caseInsensitiveCompare(key, s2b("Content-MD5"))
}

func pathEndsInSlash(path []byte) bool {
	return len(path) > 0 && path[len(path)-1] == '/'
}

// acquireDirCacheKey builds the same key for a stripped slash and for
// looking up a cached index. The caller returns it after the last cache use.
func acquireDirCacheKey(path []byte) *bytebufferpool.ByteBuffer {
	b := bytebufferpool.Get()
	b.B = append(append(b.B[:0], path...), '/')
	return b
}

func (h *fsHandler) hasCachedDir(kind CacheKind, path []byte) bool {
	key := acquireDirCacheKey(path)
	ff, ok := h.cacheManager.GetFileFromCache(kind, key.B)
	bytebufferpool.Put(key)
	if !ok {
		return false
	}
	// A rewriter may also have cached a regular file under this key.
	isDir := ff.servesDir
	ff.decReadersCount()
	return isDir
}

// redirectToDir redirects the request for a directory to the same path with
// a trailing slash. uriSchemeHost, uriPath and uriQuery are the parts of
// the request uri FS got, before PathRewrite, or nil if they are still in
// ctx.URI(). The path in the filesystem is never used: the client may be
// unable to request it. FS calls it only when the path FS got has no
// trailing slash.
func redirectToDir(ctx *RequestCtx, uriSchemeHost, uriPath, uriQuery []byte) {
	uriKept := uriPath == nil
	if uriKept {
		uriPath = ctx.Path()
	}
	b := bytebufferpool.Get()
	// Absolute, so that the scheme and host PathRewrite may have put into
	// ctx.URI() are not used.
	b.B = append(b.B, uriSchemeHost...)
	// The paths are decoded: '?', '#' and '%' in a name are no delimiters.
	b.B = appendQuotedPath(b.B, uriPath)
	b.B = append(b.B, '/')
	if uriKept {
		b.B = ctx.URI().appendQueryString(b.B)
	} else {
		b.B = append(b.B, uriQuery...)
	}
	ctx.RedirectBytes(b.B, StatusFound)
	bytebufferpool.Put(b)
}

// fsHeader returns the first matching request field in any spelling,
// skipping received trailers as RequestHeader.Peek does.
func fsHeader(h *RequestHeader, key []byte) []byte {
	if len(h.h) == 0 && len(h.trailerH) == 0 {
		return nil
	}
	for _, fields := range [2][]argsKV{h.h, h.trailerH} {
		for i := range fields {
			kv := &fields[i]
			if !kv.receivedTrailer && caseInsensitiveCompare(kv.key, key) {
				return kv.value
			}
		}
	}
	return nil
}

// fsConditions collects all entity tag fields and the first corresponding
// date field in one pass, regardless of header normalization.
func fsConditions(h *RequestHeader, tagKey, dateKey []byte) ([][]byte, []byte) {
	h.mulHeader = h.mulHeader[:0]
	if len(h.h) == 0 && len(h.trailerH) == 0 {
		return h.mulHeader, nil
	}
	var date *argsKV
	for _, fields := range [2][]argsKV{h.h, h.trailerH} {
		for i := range fields {
			kv := &fields[i]
			if kv.receivedTrailer {
				continue
			}
			if caseInsensitiveCompare(kv.key, tagKey) && (len(kv.value) > 0 || string(tagKey) != HeaderIfMatch) {
				h.mulHeader = append(h.mulHeader, kv.value)
			} else if date == nil && caseInsensitiveCompare(kv.key, dateKey) {
				date = kv
			}
		}
	}
	if date != nil {
		return h.mulHeader, date.value
	}
	return h.mulHeader, nil
}

// checkPreconditions returns StatusOK to continue serving the file, including
// any range request, or the status to send without opening a reader.
// See https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2
func (h *fsHandler) checkPreconditions(ctx *RequestCtx, ff *fsFile) int {
	if !fsFileUnchanged(ctx, ff) {
		return StatusPreconditionFailed
	}

	ifNoneMatch, ifModifiedSince := fsConditions(&ctx.Request.Header, strIfNoneMatch, strIfModifiedSince)
	var etag []byte
	if len(ifNoneMatch) > 0 {
		etag = fsResponseETag(&ctx.Response.Header, ff)
	}
	if len(ifNoneMatch) > 0 && (h.generateETag || len(etag) > 0) {
		// If-Modified-Since is ignored even when If-None-Match doesn't match.
		// See https://www.rfc-editor.org/rfc/rfc9110#section-13.1.3
		if !fsETagMatch(ifNoneMatch, etag, false) {
			return StatusOK
		}
		// Only GET and HEAD get 304, other methods get 412.
		// See https://www.rfc-editor.org/rfc/rfc9110#section-13.1.2
		if !ctx.IsGet() && !ctx.IsHead() {
			return StatusPreconditionFailed
		}
		return StatusNotModified
	}
	if len(ifModifiedSince) > 0 && (ctx.IsGet() || ctx.IsHead()) && fsModTimeKnown(ff.lastModified) {
		t, err := ParseHTTPDate(ifModifiedSince)
		if err == nil && !ff.lastModified.Truncate(time.Second).After(t) {
			return StatusNotModified
		}
	}
	return StatusOK
}

// fsFileUnchanged reports whether ff meets the If-Match and If-Unmodified-Since
// conditions of the request, which apply to every method. If-Match uses the
// strong comparison with the ETag of the 200 response: the generated one, which
// is weak and only matches "*", or else the one already set on the response.
// An empty If-Match is ignored, as in net/http.
// See https://www.rfc-editor.org/rfc/rfc9110#section-13.2.2
func fsFileUnchanged(ctx *RequestCtx, ff *fsFile) bool {
	ifMatch, ifUnmodifiedSince := fsConditions(&ctx.Request.Header, strIfMatch, strIfUnmodifiedSince)
	if len(ifMatch) > 0 {
		// If-Unmodified-Since is ignored when If-Match is present.
		return fsETagMatch(ifMatch, fsResponseETag(&ctx.Response.Header, ff), true)
	}
	if len(ifUnmodifiedSince) == 0 || !fsModTimeKnown(ff.lastModified) {
		return true
	}
	t, err := ParseHTTPDate(ifUnmodifiedSince)
	return err != nil || !ff.lastModified.Truncate(time.Second).After(t)
}

// fsResponseETag returns the ETag a 200 response would send.
// The generated tag takes precedence over the application's ETag in any spelling.
func fsResponseETag(h *ResponseHeader, ff *fsFile) []byte {
	if len(ff.etag) > 0 {
		return ff.etag
	}
	for _, fields := range [2][]argsKV{h.h, h.trailerH} {
		for i := range fields {
			if caseInsensitiveCompare(fields[i].key, strETag) {
				return fields[i].value
			}
		}
	}
	return nil
}

// fsIfRangeMatch reports whether the Range header may be served given
// the If-Range header value. Only a single strong entity tag or a date
// equal to Last-Modified can match.
// See https://www.rfc-editor.org/rfc/rfc9110#section-13.1.5
func fsIfRangeMatch(ctx *RequestCtx, ff *fsFile) bool {
	ifRange := fsHeader(&ctx.Request.Header, strIfRange)
	if len(ifRange) == 0 {
		return true
	}
	if ifRange[0] == '"' {
		tag, rest, ok := nextETag(ifRange)
		return ok && len(rest) == 0 && bytes.Equal(tag, fsResponseETag(&ctx.Response.Header, ff))
	}
	t, err := ParseHTTPDate(ifRange)
	return err == nil && fsModTimeKnown(ff.lastModified) && t.Equal(ff.lastModified.Truncate(time.Second))
}

// fsModTimeKnown reports whether t is a modification time to tell clients
// and to compare their validators against. A filesystem without modification
// times, such as embed.FS, reports the zero time for every file, so that time
// stays the same when the file changes. The Unix epoch counts as unknown too.
func fsModTimeKnown(t time.Time) bool {
	return !t.IsZero() && !t.Equal(time.Unix(0, 0))
}

// appendFSETag appends a weak entity tag built from the hex-encoded
// modification time and size of the served file to dst.
//
// The tag is weak, since the modification time has one second resolution
// and compressed variants of the same file may have equal sizes, so it cannot
// guarantee byte-for-byte equality. It is not appended if the modification
// time is unknown.
func appendFSETag(dst []byte, lastModified time.Time, size int) []byte {
	mtime := lastModified.Unix()
	if mtime <= 0 {
		return dst
	}
	dst = append(dst, `W/"`...)
	dst = strconv.AppendInt(dst, mtime, 16)
	dst = append(dst, '-')
	dst = strconv.AppendInt(dst, int64(size), 16)
	return append(dst, '"')
}

// trimETagLeft skips optional whitespace. Commas may be skipped only
// while looking for the next list element, not when checking its separator.
func trimETagLeft(b []byte, skipCommas bool) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || (skipCommas && b[0] == ',')) {
		b = b[1:]
	}
	return b
}

// fsETagMatch reports whether the given If-Match or If-None-Match header values
// match etag using the strong or the weak comparison. Multiple header lines are
// treated the same as a single comma-separated list. The combined field value
// must be either a lone "*" or a comma-separated list of entity tags. Any
// malformed value counts as no match.
//
// See https://www.rfc-editor.org/rfc/rfc9110#section-8.8.3.2
func fsETagMatch(values [][]byte, etag []byte, strong bool) bool {
	if !strong {
		etag = trimWeakETagPrefix(etag)
	}
	matched, star := false, false
	elements := 0
	for _, v := range values {
		for {
			// Empty list elements are allowed.
			// See https://www.rfc-editor.org/rfc/rfc9110#section-5.6.1.2
			v = trimETagLeft(v, true)
			if len(v) == 0 {
				break
			}
			elements++
			if v[0] == '*' {
				star = true
				v = v[1:]
			} else {
				tag, rest, ok := nextETag(v)
				if !ok {
					return false
				}
				// The tag has no weak prefix, so a weak etag never matches it
				// in the strong comparison.
				if len(etag) > 0 && bytes.Equal(tag, etag) && (!strong || v[0] != 'W') {
					matched = true
				}
				v = rest
			}
			// Elements must be separated by a comma.
			v = trimETagLeft(v, false)
			if len(v) > 0 && v[0] != ',' {
				return false
			}
		}
	}
	if star {
		// "*" is only valid as the whole field value.
		return elements == 1
	}
	return matched
}

// nextETag parses the entity tag at the start of b. It returns the tag
// without the weak prefix and the rest of b. ok is false if b does not start
// with a valid entity tag.
func nextETag(b []byte) (tag, rest []byte, ok bool) {
	b = trimWeakETagPrefix(b)
	if len(b) < 2 || b[0] != '"' {
		return nil, nil, false
	}
	n := bytes.IndexByte(b[1:], '"')
	if n < 0 || !validETagChars(b[1:n+1]) {
		return nil, nil, false
	}
	return b[:n+2], b[n+2:], true
}

// validETagChars reports whether b holds only characters allowed inside
// the quotes of an entity tag.
//
// See https://www.rfc-editor.org/rfc/rfc9110#section-8.8.3
func validETagChars(b []byte) bool {
	for _, c := range b {
		// etagc = "!" / %x23-7E / obs-text
		if c != '!' && (c < 0x23 || c > 0x7e) && c < 0x80 {
			return false
		}
	}
	return true
}

func trimWeakETagPrefix(etag []byte) []byte {
	if len(etag) >= 2 && etag[0] == 'W' && etag[1] == '/' {
		return etag[2:]
	}
	return etag
}

// isSingleByteRange reports whether byteRange asks for a single range in
// bytes, the only kind of Range the FS handler serves. Any other Range is
// ignored and the whole file is sent: RFC 9110, section 14.2 allows a server
// to ignore Range and requires it for a range unit it does not understand.
func isSingleByteRange(byteRange []byte) bool {
	return len(byteRange) > len(strBytes) && byteRange[len(strBytes)] == '=' &&
		caseInsensitiveHasPrefix(byteRange, strBytes) && bytes.IndexByte(byteRange, ',') < 0
}

// ParseByteRange parses 'Range: bytes=...' header value.
//
// Range units are case-insensitive (RFC 9110, section 14.1).
func ParseByteRange(byteRange []byte, contentLength int) (startPos, endPos int, err error) {
	b := byteRange
	if !caseInsensitiveHasPrefix(b, strBytes) {
		return 0, 0, fmt.Errorf("unsupported range units: %q: expecting %q", byteRange, strBytes)
	}

	b = b[len(strBytes):]
	if len(b) == 0 || b[0] != '=' {
		return 0, 0, fmt.Errorf("missing byte range in %q", byteRange)
	}
	b = b[1:]

	n := bytes.IndexByte(b, '-')
	if n < 0 {
		return 0, 0, fmt.Errorf("missing the end position of byte range in %q", byteRange)
	}

	if n == 0 {
		v, err := ParseUint(b[n+1:])
		if err != nil {
			return 0, 0, err
		}
		if contentLength <= 0 {
			return 0, 0, fmt.Errorf("byte range %q is invalid for empty content", byteRange)
		}
		if v == 0 {
			// A suffix range with a zero suffix-length selects no bytes
			// and is unsatisfiable (RFC 9110, section 14.1.1).
			return 0, 0, fmt.Errorf("suffix length in byte range %q must be greater than zero", byteRange)
		}
		startPos := max(contentLength-v, 0)
		return startPos, contentLength - 1, nil
	}

	if startPos, err = ParseUint(b[:n]); err != nil {
		return 0, 0, err
	}
	if startPos >= contentLength {
		return 0, 0, fmt.Errorf("the start position of byte range cannot exceed %d. byte range %q", contentLength-1, byteRange)
	}

	b = b[n+1:]
	if len(b) == 0 {
		return startPos, contentLength - 1, nil
	}

	if endPos, err = ParseUint(b); err != nil {
		return 0, 0, err
	}
	if endPos >= contentLength {
		endPos = contentLength - 1
	}
	if endPos < startPos {
		return 0, 0, fmt.Errorf("the start position of byte range cannot exceed the end position. byte range %q", byteRange)
	}
	return startPos, endPos, nil
}

type fsOpenOptions struct {
	encoding string
	compress bool

	// A rewrite can add or remove a slash. The rewritten path determines
	// what we may open, and the original path determines whether to redirect.
	requireDir  bool
	clientSlash bool
}

// openForRequest opens a file or directory index on a cache miss. A directory
// requested without a slash needs a redirect to the original public URI.
// On other failures the error response has already been written to ctx.
func (h *fsHandler) openForRequest(ctx *RequestCtx, filePath string, opts fsOpenOptions) (ff *fsFile, redirect bool) {
	var err error
	if opts.requireDir {
		// A slash after a name requires a directory even when a compressed
		// copy of a regular file exists. FS.Root itself may be a file.
		var info fs.FileInfo
		info, err = fs.Stat(h.filesystem, filePath)
		if err == nil {
			if info.IsDir() {
				err = errDirIndexRequired
			} else {
				err = fs.ErrNotExist
			}
		}
	} else {
		ff, err = h.openFSFile(filePath, opts.compress, opts.encoding)
		if opts.compress && err == errNoCreatePermission {
			opts.compress = false
			ff, err = h.openUncompressed(ctx, filePath, opts.encoding)
		}
		// A directory Open refuses is still one: ask Stat like the slash branch.
		if err != nil && !errors.Is(err, errDirIndexRequired) && !errors.Is(err, fs.ErrNotExist) {
			if info, statErr := fs.Stat(h.filesystem, filePath); statErr == nil && info.IsDir() {
				err = errDirIndexRequired
			}
		}
	}

	if err == nil {
		return ff, false
	}
	if errors.Is(err, errDirIndexRequired) {
		if !opts.clientSlash {
			return nil, true
		}
		ff, err = h.openIndexFile(ctx, filePath, opts.compress, opts.encoding)
		if err != nil {
			ctx.Logger().Printf("cannot open dir index %q: %v", filePath, err)
			h.sendError(ctx, "Directory index is forbidden", StatusForbidden)
			return nil, false
		}
		ff.servesDir = true
		return ff, false
	}

	ctx.Logger().Printf("cannot open file %q: %v", filePath, err)
	if h.pathNotFound == nil {
		h.sendError(ctx, "Cannot open requested path", StatusNotFound)
	} else {
		ctx.SetStatusCode(StatusNotFound)
		h.pathNotFound(ctx)
	}
	return nil, false
}

// Retry without compression when the compressed copy can't be created.
func (h *fsHandler) openUncompressed(ctx *RequestCtx, filePath, fileEncoding string) (*fsFile, error) {
	ctx.Logger().Printf("insufficient permissions for saving compressed file for %q. Serving uncompressed file. "+
		"Allow write access to the directory with this file in order to improve fasthttp performance", filePath)
	return h.openFSFile(filePath, false, fileEncoding)
}

func (h *fsHandler) openIndexFile(ctx *RequestCtx, dirPath string, mustCompress bool, fileEncoding string) (*fsFile, error) {
	indexDir := dirPath
	_, isOSFS := h.filesystem.(*osFS)
	if isOSFS {
		// A root directory, such as "/" or `C:\`, ends in a separator.
		indexDir = strings.TrimSuffix(dirPath, string(filepath.Separator))
	}
	for _, indexName := range h.indexNames {
		indexFilePath := indexName
		// On an io/fs.FS, the "." root must open "index.html", not "./index.html".
		if dirPath != "" && (isOSFS || dirPath != ".") {
			indexFilePath = indexDir + "/" + indexName
		}

		ff, err := h.openFSFile(indexFilePath, mustCompress, fileEncoding)
		if err == nil {
			return ff, nil
		}
		if mustCompress && err == errNoCreatePermission {
			return h.openUncompressed(ctx, indexFilePath, fileEncoding)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("cannot open file %q: %w", indexFilePath, err)
		}
	}

	if !h.generateIndexPages {
		return nil, fmt.Errorf("cannot access directory without index page: directory %q", dirPath)
	}

	return h.createDirIndex(ctx, dirPath, mustCompress, fileEncoding)
}

var (
	errDirIndexRequired   = errors.New("directory index required")
	errNoCreatePermission = errors.New("no 'create file' permissions")
)

func (h *fsHandler) createDirIndex(ctx *RequestCtx, dirPath string, mustCompress bool, fileEncoding string) (*fsFile, error) {
	w := &bytebufferpool.ByteBuffer{}

	base := ctx.URI()

	// io/fs doesn't support ReadDir with empty path.
	if dirPath == "" {
		dirPath = "."
	}

	basePathEscaped := html.EscapeString(string(base.Path()))
	_, _ = fmt.Fprintf(w, "<html><head><title>%s</title><style>.dir { font-weight: bold }</style></head><body>", basePathEscaped)
	_, _ = fmt.Fprintf(w, "<h1>%s</h1>", basePathEscaped)
	_, _ = fmt.Fprintf(w, "<ul>")

	// The links are percent-encoded paths. A file name is no URI reference:
	// '?', '#' and '%' in it start no query, fragment or escape.
	if len(basePathEscaped) > 1 {
		parentPath := bytes.TrimSuffix(base.Path(), strSlash)
		parentPath = parentPath[:bytes.LastIndexByte(parentPath, '/')+1]
		parentPathEscaped := html.EscapeString(string(appendQuotedPath(nil, parentPath)))
		_, _ = fmt.Fprintf(w, `<li><a href="%s" class="dir">..</a></li>`, parentPathEscaped)
	}

	dirEntries, err := fs.ReadDir(h.filesystem, dirPath)
	if err != nil {
		return nil, err
	}

	fm := make(map[string]fs.FileInfo, len(dirEntries))
	filenames := make([]string, 0, len(dirEntries))
nestedContinue:
	for _, de := range dirEntries {
		name := de.Name()
		for _, cfs := range h.compressedFileSuffixes {
			if strings.HasSuffix(name, cfs) {
				// Do not show compressed files on index page.
				continue nestedContinue
			}
		}
		fi, err := de.Info()
		if err != nil {
			ctx.Logger().Printf("cannot fetch information from dir entry %q: %v, skip", name, err)

			continue nestedContinue
		}

		fm[name] = fi
		filenames = append(filenames, name)
	}

	dirURI := appendQuotedPath(nil, base.Path())
	if dirURI[len(dirURI)-1] != '/' {
		dirURI = append(dirURI, '/')
	}

	var href []byte
	sort.Strings(filenames)
	for _, name := range filenames {
		href = appendQuotedPath(append(href[:0], dirURI...), s2b(name))
		fi := fm[name]
		if fi.IsDir() {
			// A link to a directory without the trailing slash gets a redirect.
			href = append(href, '/')
		}
		pathEscaped := html.EscapeString(string(href))
		auxStr := "dir"
		className := "dir"
		if !fi.IsDir() {
			auxStr = fmt.Sprintf("file, %d bytes", fi.Size())
			className = "file"
		}
		_, _ = fmt.Fprintf(w, `<li><a href="%s" class="%s">%s</a>, %s, last modified %s</li>`,
			pathEscaped, className, html.EscapeString(name), auxStr, fsModTime(fi.ModTime()))
	}

	_, _ = fmt.Fprintf(w, "</ul></body></html>")

	if mustCompress {
		var zbuf bytebufferpool.ByteBuffer
		switch fileEncoding {
		case "br":
			zbuf.B = AppendBrotliBytesLevel(zbuf.B, w.B, CompressDefaultCompression)
		case "gzip":
			zbuf.B = AppendGzipBytesLevel(zbuf.B, w.B, CompressDefaultCompression)
		case "zstd":
			zbuf.B = AppendZstdBytesLevel(zbuf.B, w.B, CompressZstdDefault)
		}
		w = &zbuf
	}

	dirIndex := w.B
	lastModified := time.Now()
	ff := &fsFile{
		h:               h,
		dirIndex:        dirIndex,
		contentType:     "text/html; charset=utf-8",
		contentLength:   len(dirIndex),
		compressed:      mustCompress,
		lastModified:    lastModified,
		lastModifiedStr: AppendHTTPDate(nil, lastModified),

		t: lastModified,
	}
	return ff, nil
}

const (
	fsMinCompressRatio        = 0.8
	fsMaxCompressibleFileSize = 8 * 1024 * 1024
)

func (h *fsHandler) compressAndOpenFSFile(filePath, fileEncoding string) (*fsFile, error) {
	f, err := h.filesystem.Open(filePath)
	if err != nil {
		return nil, err
	}

	fileInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("cannot obtain info for file %q: %w", filePath, err)
	}

	if fileInfo.IsDir() {
		_ = f.Close()
		return nil, errDirIndexRequired
	}

	if strings.HasSuffix(filePath, h.compressedFileSuffixes[fileEncoding]) ||
		fileInfo.Size() > fsMaxCompressibleFileSize ||
		!isFileCompressible(f, fsMinCompressRatio) {
		return h.newFSFile(f, fileInfo, false, filePath, "")
	}

	compressedFilePath := h.filePathToCompressed(filePath)

	o, ok := h.filesystem.(*osFS)
	if !ok {
		return h.newCompressedFSFileCache(f, fileInfo, compressedFilePath, fileEncoding)
	}

	compressedFilePath += h.compressedFileSuffixes[fileEncoding]

	absPath, err := filepath.Abs(compressedFilePath)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("cannot determine absolute path for %q: %v", compressedFilePath, err)
	}

	flock := acquireFileLock(absPath)
	flock.mu.Lock()
	defer func() {
		flock.mu.Unlock()
		releaseFileLock(absPath, flock)
	}()
	return h.compressFileNolock(o.compressRoot, f, fileInfo, filePath, compressedFilePath, fileEncoding)
}

// compressFileNolock writes the compressed copy of f to compressedFilePath
// in cache, the root of the compressed files, and opens it.
func (h *fsHandler) compressFileNolock(
	cache osRoot, f fs.File, fileInfo fs.FileInfo, filePath, compressedFilePath, fileEncoding string,
) (_ *fsFile, resultErr error) {
	// Attempt to open compressed file created by another concurrent
	// goroutine.
	// It is safe opening such a file, since the file creation
	// is guarded by file mutex - see getFileLock call.
	if cached, err := cache.open(compressedFilePath); err == nil {
		cachedInfo, err := cached.Stat()
		if err != nil {
			_ = cached.Close()
			_ = f.Close()
			return nil, fmt.Errorf("cannot obtain info for compressed file %q: %w", compressedFilePath, err)
		}
		if !isCompressedFileStale(fileInfo.ModTime(), cachedInfo.ModTime()) {
			_ = f.Close()
			return h.newCompressedFSFile(cached, cachedInfo, compressedFilePath, fileEncoding)
		}
		// The compressed file became stale. Close it, since Windows may refuse
		// to replace an open file, and re-create it.
		_ = cached.Close()
		// If that fails, for example on a read-only filesystem or because the
		// file is still open elsewhere on Windows, serve the original instead.
		defer func() {
			if resultErr != nil {
				resultErr = errNoCreatePermission
			}
		}()
	} else if !errors.Is(err, fs.ErrNotExist) {
		_ = f.Close()
		return nil, fmt.Errorf("cannot open compressed file %q: %w", compressedFilePath, err)
	}

	if h.compressRoot != h.root {
		if err := cache.mkdirParent(compressedFilePath, 0o750); err != nil {
			_ = f.Close()
			return nil, err
		}
	}

	// Create temporary file, so concurrent goroutines don't use
	// it until it is created.
	zf, tmpFilePath, err := cache.createTemp(compressedFilePath)
	if err != nil {
		_ = f.Close()
		if !errors.Is(err, fs.ErrPermission) {
			return nil, fmt.Errorf("cannot create temporary file for %q: %w", compressedFilePath, err)
		}
		return nil, errNoCreatePermission
	}
	switch fileEncoding {
	case "br":
		zw := acquireStacklessBrotliWriter(zf, CompressDefaultCompression)
		_, err = copyZeroAlloc(zw, f)
		if errf := zw.Flush(); err == nil {
			err = errf
		}
		// Flush can succeed while Close still fails writing the trailer. Keep
		// the first error so the cleanup below never publishes a truncated
		// compressed file.
		if errc := releaseStacklessBrotliWriter(zw, CompressDefaultCompression); err == nil {
			err = errc
		}
	case "gzip":
		zw := acquireStacklessGzipWriter(zf, CompressDefaultCompression)
		_, err = copyZeroAlloc(zw, f)
		if errf := zw.Flush(); err == nil {
			err = errf
		}
		if errc := releaseStacklessGzipWriter(zw, CompressDefaultCompression); err == nil {
			err = errc
		}
	case "zstd":
		zw := acquireStacklessZstdWriter(zf, CompressZstdDefault)
		_, err = copyZeroAlloc(zw, f)
		if errf := zw.Flush(); err == nil {
			err = errf
		}
		if errc := releaseStacklessZstdWriter(zw, CompressZstdDefault); err == nil {
			err = errc
		}
	}
	if errc := zf.Close(); err == nil {
		err = errc
	}
	_ = f.Close()
	if err != nil {
		_ = cache.remove(tmpFilePath)
		return nil, fmt.Errorf("error when compressing file %q to %q: %w", filePath, tmpFilePath, err)
	}
	if err = cache.chtimes(tmpFilePath, time.Now(), fileInfo.ModTime()); err != nil {
		_ = cache.remove(tmpFilePath)
		return nil, fmt.Errorf("cannot change modification time to %v for tmp file %q: %v",
			fileInfo.ModTime(), tmpFilePath, err)
	}
	if err = cache.rename(tmpFilePath, compressedFilePath); err != nil {
		_ = cache.remove(tmpFilePath)
		return nil, fmt.Errorf("cannot move compressed file from %q to %q: %w", tmpFilePath, compressedFilePath, err)
	}
	cached, err := cache.open(compressedFilePath)
	if err != nil {
		return nil, fmt.Errorf("cannot open compressed file %q: %w", compressedFilePath, err)
	}
	cachedInfo, err := cached.Stat()
	if err != nil {
		_ = cached.Close()
		return nil, fmt.Errorf("cannot obtain info for compressed file %q: %w", compressedFilePath, err)
	}
	return h.newCompressedFSFile(cached, cachedInfo, compressedFilePath, fileEncoding)
}

// newCompressedFSFileCache use memory cache compressed files.
func (h *fsHandler) newCompressedFSFileCache(f fs.File, fileInfo fs.FileInfo, filePath, fileEncoding string) (*fsFile, error) {
	var (
		w   = &bytebufferpool.ByteBuffer{}
		err error
	)

	switch fileEncoding {
	case "br":
		zw := acquireStacklessBrotliWriter(w, CompressDefaultCompression)
		_, err = copyZeroAlloc(zw, f)
		if errf := zw.Flush(); err == nil {
			err = errf
		}
		_ = releaseStacklessBrotliWriter(zw, CompressDefaultCompression)
	case "gzip":
		zw := acquireStacklessGzipWriter(w, CompressDefaultCompression)
		_, err = copyZeroAlloc(zw, f)
		if errf := zw.Flush(); err == nil {
			err = errf
		}
		_ = releaseStacklessGzipWriter(zw, CompressDefaultCompression)
	case "zstd":
		zw := acquireStacklessZstdWriter(w, CompressZstdDefault)
		_, err = copyZeroAlloc(zw, f)
		if errf := zw.Flush(); err == nil {
			err = errf
		}
		_ = releaseStacklessZstdWriter(zw, CompressZstdDefault)
	}
	defer func() { _ = f.Close() }()

	if err != nil {
		return nil, fmt.Errorf("error when compressing file %q: %w", filePath, err)
	}

	seeker, ok := f.(io.Seeker)
	if !ok {
		return nil, errors.New("seek is not implemented")
	}
	if _, err = seeker.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	ext := fileExtension(fileInfo.Name(), false, h.compressedFileSuffixes[fileEncoding])
	contentType := mime.TypeByExtension(ext)
	if contentType == "" {
		data, err := readFileHeader(f, false, fileEncoding)
		if err != nil {
			return nil, fmt.Errorf("cannot read header of the file %q: %w", fileInfo.Name(), err)
		}
		contentType = http.DetectContentType(data)
	}

	dirIndex := w.B
	lastModified := fileInfo.ModTime()
	ff := &fsFile{
		h:               h,
		dirIndex:        dirIndex,
		contentType:     contentType,
		contentLength:   len(dirIndex),
		compressed:      true,
		lastModified:    lastModified,
		lastModifiedStr: AppendHTTPDate(nil, lastModified),

		t: time.Now(),
	}

	return ff, nil
}

// newCompressedFSFile uses the compressed copy FS opened from its disk cache.
func (h *fsHandler) newCompressedFSFile(f fs.File, fileInfo fs.FileInfo, filePath, fileEncoding string) (*fsFile, error) {
	ff, err := h.newFSFile(f, fileInfo, true, filePath, fileEncoding)
	if err != nil {
		return nil, err
	}
	ff.inCompressRoot = true
	return ff, nil
}

func (h *fsHandler) openFSFile(filePath string, mustCompress bool, fileEncoding string) (*fsFile, error) {
	_, isOSFS := h.filesystem.(*osFS)
	// The empty path (and "." on an fs.FS) is the root directory, which has no compressed copy.
	mustCompress = mustCompress && filePath != "" && (isOSFS || filePath != ".")
	filePathOriginal := filePath
	if mustCompress {
		filePath += h.compressedFileSuffixes[fileEncoding]
	}
	f, err := h.filesystem.Open(filePath)
	if err != nil {
		if mustCompress && errors.Is(err, fs.ErrNotExist) {
			return h.compressAndOpenFSFile(filePathOriginal, fileEncoding)
		}
		if mustCompress && errors.Is(err, syscall.ENAMETOOLONG) {
			// The name may be too long only because of the suffix. Serve the
			// original uncompressed then.
			return h.openFSFile(filePathOriginal, false, fileEncoding)
		}

		// If the file is not found and the path is empty, let's return errDirIndexRequired error.
		if filePath == "" && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid)) {
			return nil, errDirIndexRequired
		}

		return nil, err
	}

	fileInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("cannot obtain info for file %q: %w", filePath, err)
	}

	if fileInfo.IsDir() {
		_ = f.Close()
		if mustCompress {
			return nil, fmt.Errorf("directory with unexpected suffix found: %q: suffix: %q",
				filePath, h.compressedFileSuffixes[fileEncoding])
		}
		return nil, errDirIndexRequired
	}

	if mustCompress {
		fileInfoOriginal, err := fs.Stat(h.filesystem, filePathOriginal)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("cannot obtain info for original file %q: %w", filePathOriginal, err)
		}
		// A directory replaced the file this is a compressed copy of.
		if fileInfoOriginal.IsDir() {
			_ = f.Close()
			return nil, errDirIndexRequired
		}

		if isCompressedFileStale(fileInfoOriginal.ModTime(), fileInfo.ModTime()) {
			// The compressed file became stale. Re-create it.
			_ = f.Close()
			// Only remove it from the OS filesystem. A custom FS.FS is
			// read-only here, and filePath is relative to it rather than
			// to the working directory.
			if o, ok := h.filesystem.(*osFS); ok {
				_ = o.root.remove(filePath)
			}
			return h.compressAndOpenFSFile(filePathOriginal, fileEncoding)
		}
	}

	return h.newFSFile(f, fileInfo, mustCompress, filePath, fileEncoding)
}

// isCompressedFileStale reports whether a compressed file is older than its original.
//
// The compressed file gets the mod time of the original, but the filesystem
// may drop the nanoseconds. A bigger difference means that the original changed
// after it was compressed, for example since it was still being copied.
func isCompressedFileStale(original, compressed time.Time) bool {
	return original.Sub(compressed) >= time.Microsecond
}

func (h *fsHandler) newFSFile(f fs.File, fileInfo fs.FileInfo, compressed bool, filePath, fileEncoding string) (*fsFile, error) {
	n := fileInfo.Size()
	contentLength := int(n)
	if n != int64(contentLength) {
		_ = f.Close()
		return nil, fmt.Errorf("too big file: %d bytes", n)
	}

	// detect content-type
	ext := fileExtension(fileInfo.Name(), compressed, h.compressedFileSuffixes[fileEncoding])
	contentType := mime.TypeByExtension(ext)
	if contentType == "" {
		data, err := readFileHeader(f, compressed, fileEncoding)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("cannot read header of the file %q: %w", fileInfo.Name(), err)
		}
		contentType = http.DetectContentType(data)
	}

	lastModified := fileInfo.ModTime()
	ff := &fsFile{
		h:               h,
		f:               f,
		filename:        filePath,
		contentType:     contentType,
		contentLength:   contentLength,
		compressed:      compressed,
		lastModified:    lastModified,
		lastModifiedStr: AppendHTTPDate(nil, lastModified),

		t: time.Now(),
	}

	// A small file going into the cache is read into memory once, so the
	// requests it serves don't read the file again and its descriptor isn't
	// held open while cached. ReadAt doesn't depend on the file offset, which
	// content type and compressibility checks may have moved. A negative size,
	// which a non-regular file may report, keeps the file streamed.
	if ra, ok := f.(io.ReaderAt); ok && !h.skipCache &&
		contentLength >= 0 && contentLength <= maxSmallFileSize && h.reserveSmallFileInMemory() {
		data := make([]byte, contentLength)
		n, err := ra.ReadAt(data, 0)
		_ = f.Close()
		if err != nil && err != io.EOF {
			h.smallFilesInMemory.Add(-1)
			return nil, fmt.Errorf("cannot read file %q: %w", filePath, err)
		}
		// A file that shrank since Stat is served as read.
		ff.f = nil
		ff.dirIndex = data[:n]
		ff.contentLength = n
		ff.countedInMemory = true
	}
	return ff, nil
}

// reserveSmallFileInMemory counts one more small file held in memory and
// reports whether it stays within maxSmallFilesInMemory.
func (h *fsHandler) reserveSmallFileInMemory() bool {
	for {
		n := h.smallFilesInMemory.Load()
		if n >= maxSmallFilesInMemory {
			return false
		}
		if h.smallFilesInMemory.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func readFileHeader(f io.Reader, compressed bool, fileEncoding string) ([]byte, error) {
	r := f
	var (
		br  *brotli.Reader
		zr  *gzip.Reader
		zsr *zstd.Decoder
	)
	if compressed {
		var err error
		switch fileEncoding {
		case "br":
			br = acquireBrotliReader(f)
			r = br
		case "gzip":
			if zr, err = acquireGzipReader(f); err != nil {
				return nil, err
			}
			r = zr
		case "zstd":
			if zsr, err = acquireZstdReader(f); err != nil {
				return nil, err
			}
			r = zsr
		}
	}

	lr := &io.LimitedReader{
		R: r,
		N: 512,
	}
	data, err := io.ReadAll(lr)
	// A file without Seek is opened again for every reader, so the part read
	// here isn't missing from the response.
	if seeker, ok := f.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}

	if br != nil {
		releaseBrotliReader(br)
	}

	if zr != nil {
		releaseGzipReader(zr)
	}

	if zsr != nil {
		releaseZstdReader(zsr)
	}

	return data, err
}

func stripLeadingSlashes(path []byte, stripSlashes int) []byte {
	for stripSlashes > 0 && len(path) > 0 {
		if path[0] != '/' {
			// developer sanity-check
			panic("BUG: path must start with slash")
		}
		n := bytes.IndexByte(path[1:], '/')
		if n < 0 {
			path = path[:0]
			break
		}
		path = path[n+1:]
		stripSlashes--
	}
	return path
}

func hasDotDotPathSegment(path []byte) bool {
	segmentStart := 0
	for i, c := range path {
		if c != '/' && (filepath.Separator != '\\' || c != '\\') {
			continue
		}
		if i-segmentStart == 2 && path[segmentStart] == '.' && path[segmentStart+1] == '.' {
			return true
		}
		segmentStart = i + 1
	}
	return len(path)-segmentStart == 2 &&
		path[segmentStart] == '.' &&
		path[segmentStart+1] == '.'
}

func fileExtension(path string, compressed bool, compressedFileSuffix string) string {
	if compressed && strings.HasSuffix(path, compressedFileSuffix) {
		path = path[:len(path)-len(compressedFileSuffix)]
	}
	n := strings.LastIndexByte(path, '.')
	if n < 0 {
		return ""
	}
	return path[n:]
}

// FileLastModified returns last modified time for the file.
func FileLastModified(path string) (time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return zeroTime, err
	}
	fileInfo, err := f.Stat()
	_ = f.Close()
	if err != nil {
		return zeroTime, err
	}
	return fsModTime(fileInfo.ModTime()), nil
}

func fsModTime(t time.Time) time.Time {
	return t.In(time.UTC).Truncate(time.Second)
}

var (
	filesLockMu  sync.Mutex
	filesLockMap = make(map[string]*fileLock)
)

type fileLock struct {
	mu sync.Mutex
	// refs counts goroutines that hold or are waiting on mu.
	refs int
}

func acquireFileLock(absPath string) *fileLock {
	filesLockMu.Lock()
	flock := filesLockMap[absPath]
	if flock == nil {
		flock = &fileLock{}
		filesLockMap[absPath] = flock
	}
	flock.refs++
	filesLockMu.Unlock()
	return flock
}

func releaseFileLock(absPath string, flock *fileLock) {
	filesLockMu.Lock()
	flock.refs--
	if flock.refs == 0 && filesLockMap[absPath] == flock {
		delete(filesLockMap, absPath)
	}
	filesLockMu.Unlock()
}

var _ fs.StatFS = (*osFS)(nil)

// errOutsideRoot is reported for a path outside the root directory it is
// resolved in. Such a path names nothing FS may serve, so it counts as not
// existing.
var errOutsideRoot = fmt.Errorf("path is outside the FS root directory: %w", fs.ErrNotExist)

// osFS is the filesystem FS uses when FS.FS is nil. Its methods take the OS
// paths fsHandler builds from Root and CompressRoot.
//
// The root a path is resolved in depends on what FS does with it, not on
// the path itself. Open and Stat, which FS uses for the requested files,
// index files and directory listings, resolve paths in Root, while the
// compressed copies FS writes are created and opened in CompressRoot. Each
// root is confined on its own, so a CompressRoot inside Root, or one that
// is a whole volume, doesn't change how paths in Root are resolved.
type osFS struct {
	root         osRoot
	compressRoot osRoot
}

// newOSFS returns the osFS for the normalized root and compressRoot.
func newOSFS(root, compressRoot string, allowSymlinksOutsideRoot bool) *osFS {
	return &osFS{
		root:         newOSRoot(root, allowSymlinksOutsideRoot),
		compressRoot: newOSRoot(compressRoot, allowSymlinksOutsideRoot),
	}
}

func (o *osFS) Open(name string) (fs.File, error) {
	f, err := o.root.open(name)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (o *osFS) Stat(name string) (fs.FileInfo, error) {
	return o.root.stat(name)
}

// osRoot resolves paths inside the directory dir with os.Root, so neither
// a ".." component nor a symbolic link can lead outside it. The directory
// is opened for each operation instead of once, so FS keeps following it
// by name, as it did with plain paths, when the directory is replaced or
// dir is a symbolic link that gets switched to another directory.
//
// If dir is empty, paths are used as they are.
type osRoot struct {
	dir  string
	file string // A single-file root, which may itself be a symbolic link.
}

func newOSRoot(dir string, allowSymlinksOutsideRoot bool) osRoot {
	// An empty dir, or one that is only a volume name such as "C:", stands
	// for the whole filesystem (ServeFile serves absolute paths this way),
	// so there is no directory to confine paths to.
	if allowSymlinksOutsideRoot || isWholeFilesystemRoot(dir) {
		return osRoot{}
	}
	if fi, err := os.Stat(dir); err == nil && !fi.IsDir() {
		// Compressed copies and temporary files are siblings of a file root.
		// Preserve the path spelling: filepath.Dir would clean components
		// such as "./", preventing rel from matching the paths FS builds.
		parent := strings.TrimSuffix(dir, filepath.Base(dir))
		for parent != "" && os.IsPathSeparator(parent[len(parent)-1]) {
			parent = parent[:len(parent)-1]
		}
		if isWholeFilesystemRoot(parent) {
			parent = ""
		}
		return osRoot{dir: parent, file: dir}
	}
	return osRoot{dir: dir}
}

func isWholeFilesystemRoot(dir string) bool {
	return dir == "" || dir == filepath.VolumeName(dir)
}

// rel returns name relative to o.dir.
func (o osRoot) rel(name string) (string, error) {
	rest, ok := strings.CutPrefix(name, o.dir)
	if !ok || (rest != "" && !os.IsPathSeparator(rest[0])) {
		return "", &fs.PathError{Op: "open", Path: name, Err: errOutsideRoot}
	}
	// os.Root rejects names starting with a separator.
	for rest != "" && os.IsPathSeparator(rest[0]) {
		rest = rest[1:]
	}
	if rest == "" {
		rest = "."
	}
	return rest, nil
}

// openRoot opens o.dir, and returns name relative to it.
func (o osRoot) openRoot(name string) (*os.Root, string, error) {
	rel, err := o.rel(name)
	if err != nil {
		return nil, "", err
	}
	r, err := os.OpenRoot(o.dir)
	if err != nil {
		return nil, "", err
	}
	return r, rel, nil
}

// open opens the file name. It returns an *os.File, which keeps sendfile
// and the other fast paths for big files.
func (o osRoot) open(name string) (*os.File, error) {
	if o.dir == "" || name == o.file {
		return os.Open(name)
	}
	rel, err := o.rel(name)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		// The root directory itself, which may be a symbolic link.
		return os.Open(name)
	}
	return os.OpenInRoot(o.dir, rel)
}

func (o osRoot) stat(name string) (fs.FileInfo, error) {
	if o.dir == "" || name == o.file {
		return os.Stat(name)
	}
	r, rel, err := o.openRoot(name)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.Stat(rel)
}

// mkdirParent creates the directory the file name goes into, as
// os.MkdirAll(filepath.Dir(name), perm) does.
func (o osRoot) mkdirParent(name string, perm os.FileMode) error {
	if o.dir == "" {
		return os.MkdirAll(filepath.Dir(name), perm)
	}
	// Take the parent of the name relative to its root: filepath.Dir cleans
	// the whole path, and a root such as "/cwd/./cache" built from the
	// relative CompressRoot "./cache" would no longer be its prefix.
	rel, err := o.rel(name)
	if err != nil {
		return err
	}
	// The root comes from the FS configuration and is created as before.
	if err := os.MkdirAll(o.dir, perm); err != nil {
		return err
	}
	parent := filepath.Dir(rel)
	if parent == "." {
		return nil
	}
	r, err := os.OpenRoot(o.dir)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.MkdirAll(parent, perm)
}

// createTemp creates a new file in the directory of name, to be renamed to
// name once it is written, and returns it and its path.
//
// The file gets a random name and is opened with O_EXCL and 0600, so a
// symlink pre-planted at an otherwise predictable temp path can't be
// followed to truncate an arbitrary file, and the cache file isn't left
// group/world-readable. Its base name is short and independent of name's,
// so it doesn't limit how long the compressed file's name may be.
func (o osRoot) createTemp(name string) (*os.File, string, error) {
	// os.Root has no CreateTemp, so do what os.CreateTemp does, with a
	// random part that can't be guessed. The directory is taken from name
	// as it is, since filepath.Dir would clean it and a root such as
	// "/cwd/./cache" would no longer be its prefix.
	tmpName := strings.TrimSuffix(name, filepath.Base(name)) + ".fasthttp-" + rand.Text() + ".tmp"
	const flag = os.O_RDWR | os.O_CREATE | os.O_EXCL
	if o.dir == "" {
		f, err := os.OpenFile(tmpName, flag, 0o600)
		if err != nil {
			return nil, "", err
		}
		return f, tmpName, nil
	}
	r, rel, err := o.openRoot(tmpName)
	if err != nil {
		return nil, "", err
	}
	defer r.Close()
	f, err := r.OpenFile(rel, flag, 0o600)
	if err != nil {
		return nil, "", err
	}
	return f, tmpName, nil
}

func (o osRoot) chtimes(name string, atime, mtime time.Time) error {
	if o.dir == "" {
		return os.Chtimes(name, atime, mtime)
	}
	r, rel, err := o.openRoot(name)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.Chtimes(rel, atime, mtime)
}

func (o osRoot) rename(oldname, newname string) error {
	if o.dir == "" {
		return os.Rename(oldname, newname)
	}
	newRel, err := o.rel(newname)
	if err != nil {
		return err
	}
	r, oldRel, err := o.openRoot(oldname)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.Rename(oldRel, newRel)
}

func (o osRoot) remove(name string) error {
	if o.dir == "" {
		return os.Remove(name)
	}
	r, rel, err := o.openRoot(name)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.Remove(rel)
}
