package fasthttp

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/flate"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zlib"
	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp/stackless"
)

// Supported compression levels.
const (
	CompressNoCompression      = flate.NoCompression
	CompressBestSpeed          = flate.BestSpeed
	CompressBestCompression    = flate.BestCompression
	CompressDefaultCompression = 6  // flate.DefaultCompression
	CompressHuffmanOnly        = -2 // flate.HuffmanOnly
)

func acquireGzipReader(r io.Reader) (*gzip.Reader, error) {
	v := gzipReaderPool.Get()
	if v == nil {
		return gzip.NewReader(r)
	}
	zr := v.(*gzip.Reader) //nolint:forcetypeassert
	if err := zr.Reset(r); err != nil {
		return nil, err
	}
	return zr, nil
}

func releaseGzipReader(zr *gzip.Reader) {
	zr.Close()
	gzipReaderPool.Put(zr)
}

var gzipReaderPool sync.Pool

func acquireFlateReader(r io.Reader) (io.ReadCloser, error) {
	v := flateReaderPool.Get()
	if v == nil {
		zr, err := zlib.NewReader(r)
		if err != nil {
			return nil, err
		}
		return zr, nil
	}
	zr := v.(io.ReadCloser) //nolint:forcetypeassert
	if err := resetFlateReader(zr, r); err != nil {
		return nil, err
	}
	return zr, nil
}

func releaseFlateReader(zr io.ReadCloser) {
	zr.Close()
	flateReaderPool.Put(zr)
}

func resetFlateReader(zr io.ReadCloser, r io.Reader) error {
	zrr, ok := zr.(zlib.Resetter)
	if !ok {
		// sanity check. should only be called with a zlib.Reader
		panic("BUG: zlib.Reader doesn't implement zlib.Resetter???")
	}
	return zrr.Reset(r, nil)
}

var flateReaderPool sync.Pool

func acquireStacklessGzipWriter(w io.Writer, level int) stackless.Writer {
	nLevel := normalizeCompressLevel(level)
	p := stacklessGzipWriterPoolMap[nLevel]
	v := p.Get()
	if v == nil {
		return stackless.NewWriter(w, func(w io.Writer) stackless.Writer {
			return acquireRealGzipWriter(w, level)
		})
	}
	sw := v.(stackless.Writer) //nolint:forcetypeassert
	sw.Reset(w)
	return sw
}

func releaseStacklessGzipWriter(sw stackless.Writer, level int) error {
	err := sw.Close()
	nLevel := normalizeCompressLevel(level)
	p := stacklessGzipWriterPoolMap[nLevel]
	p.Put(sw)
	return err
}

func acquireRealGzipWriter(w io.Writer, level int) *gzip.Writer {
	nLevel := normalizeCompressLevel(level)
	p := realGzipWriterPoolMap[nLevel]
	v := p.Get()
	if v == nil {
		zw, err := gzip.NewWriterLevel(w, level)
		if err != nil {
			// gzip.NewWriterLevel only errors for invalid
			// compression levels. Clamp it to be min or max.
			if level < gzip.HuffmanOnly {
				level = gzip.HuffmanOnly
			} else {
				level = gzip.BestCompression
			}
			zw, _ = gzip.NewWriterLevel(w, level)
		}
		return zw
	}
	zw := v.(*gzip.Writer) //nolint:forcetypeassert
	zw.Reset(w)
	return zw
}

func releaseRealGzipWriter(zw *gzip.Writer, level int) {
	zw.Close()
	nLevel := normalizeCompressLevel(level)
	p := realGzipWriterPoolMap[nLevel]
	p.Put(zw)
}

var (
	stacklessGzipWriterPoolMap = newCompressWriterPoolMap()
	realGzipWriterPoolMap      = newCompressWriterPoolMap()
)

// AppendGzipBytesLevel appends gzipped src to dst using the given
// compression level and returns the resulting dst.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func AppendGzipBytesLevel(dst, src []byte, level int) []byte {
	return appendGzipBytesLevel(dst, src, level, false)
}

// appendGzipBytesLevel is AppendGzipBytesLevel, except that with inline set
// it compresses on the calling goroutine while an inline slot is free.
func appendGzipBytesLevel(dst, src []byte, level int, inline bool) []byte {
	w := &byteSliceWriter{b: dst}
	if !inline || !inlineCompressSlots.run(writeGzipNow, w, src, level) {
		WriteGzipLevel(w, src, level) //nolint:errcheck
	}
	return w.b
}

// AppendGzipBytesLevel appends gzipped src to dst using the given
// compression level and returns the resulting dst.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func AppendGzipBytesLevelStackfull(dst, src []byte, level int) []byte {
	w := &byteSliceWriter{b: dst}
	WriteGzipLevelStackfull(w, src, level) //nolint:errcheck
	return w.b
}

// WriteGzipLevel writes gzipped p to w using the given compression level
// and returns the number of compressed bytes written to w.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func WriteGzipLevel(w io.Writer, p []byte, level int) (int, error) {
	switch w.(type) {
	case *byteSliceWriter,
		*bytes.Buffer,
		*bytebufferpool.ByteBuffer:
		// These writers don't block, so we can just use stacklessWriteGzip
		ctx := &compressCtx{
			w:     w,
			p:     p,
			level: level,
		}
		stacklessWriteGzip(ctx)
		return len(p), nil
	default:
		zw := acquireStacklessGzipWriter(w, level)
		n, err := zw.Write(p)
		if errc := releaseStacklessGzipWriter(zw, level); err == nil {
			err = errc
		}
		return n, err
	}
}

// WriteGzipLevelStackfull writes gzipped p to w using the given compression level
// and returns the number of compressed bytes written to w.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func WriteGzipLevelStackfull(w io.Writer, p []byte, level int) (int, error) {
	zw := acquireRealGzipWriter(w, level)
	n, err := zw.Write(p)
	releaseRealGzipWriter(zw, level)
	return n, err
}

var (
	stacklessWriteGzipOnce sync.Once
	stacklessWriteGzipFunc func(ctx any)
)

func stacklessWriteGzip(ctx any) {
	stacklessWriteGzipOnce.Do(func() {
		stacklessWriteGzipFunc = stackless.NewBlockingFunc(nonblockingWriteGzip)
	})
	stacklessWriteGzipFunc(ctx)
}

func nonblockingWriteGzip(ctxv any) {
	ctx := ctxv.(*compressCtx) //nolint:forcetypeassert
	writeGzipNow(ctx.w, ctx.p, ctx.level)
}

// writeGzipNow gzips p to w, which must not block, on the calling goroutine.
func writeGzipNow(w io.Writer, p []byte, level int) {
	zw := acquireRealGzipWriter(w, level)

	zw.Write(p) //nolint:errcheck // no way to handle this error anyway

	releaseRealGzipWriter(zw, level)
}

// WriteGzip writes gzipped p to w and returns the number of compressed
// bytes written to w.
func WriteGzip(w io.Writer, p []byte) (int, error) {
	return WriteGzipLevel(w, p, CompressDefaultCompression)
}

// WriteGzip writes gzipped p to w and returns the number of compressed
// bytes written to w.
func WriteGzipStackfull(w io.Writer, p []byte) (int, error) {
	return WriteGzipLevelStackfull(w, p, CompressDefaultCompression)
}

// AppendGzipBytes appends gzipped src to dst and returns the resulting dst.
func AppendGzipBytes(dst, src []byte) []byte {
	return AppendGzipBytesLevel(dst, src, CompressDefaultCompression)
}

// AppendGzipBytes appends gzipped src to dst and returns the resulting dst.
func AppendGzipBytesStackfull(dst, src []byte) []byte {
	return AppendGzipBytesLevelStackfull(dst, src, CompressDefaultCompression)
}

// WriteGunzip writes ungzipped p to w and returns the number of uncompressed
// bytes written to w.
func WriteGunzip(w io.Writer, p []byte) (int, error) {
	return writeGunzip(w, p, 0)
}

func writeGunzip(w io.Writer, p []byte, maxBodySize int) (int, error) {
	f := acquireFlateBuffer(nil, p)
	defer f.release()
	return gunzip(w, &f.src, maxBodySize)
}

func gunzip(w io.Writer, r io.Reader, maxBodySize int) (int, error) {
	zr, err := acquireGzipReader(r)
	if err != nil {
		return 0, err
	}
	n, err := copyFlate(w, zr, maxBodySize)
	releaseGzipReader(zr)
	nn := int(n)
	if int64(nn) != n {
		return 0, fmt.Errorf("too much data gunzipped: %d", n)
	}
	return nn, err
}

// AppendGunzipBytes appends gunzipped src to dst and returns the resulting dst.
func AppendGunzipBytes(dst, src []byte) ([]byte, error) {
	return AppendGunzipBytesWithLimit(dst, src, 0)
}

// AppendGunzipBytesWithLimit is like AppendGunzipBytes, but it stops with
// ErrBodyTooLarge when src gunzips to more than maxBodySize bytes. The data
// already in dst doesn't count towards the limit.
//
// The returned dst holds the data that was gunzipped before an error, which is
// at most maxBodySize+1 bytes if the error is ErrBodyTooLarge.
//
// If maxBodySize <= 0, then no limit is applied.
func AppendGunzipBytesWithLimit(dst, src []byte, maxBodySize int) ([]byte, error) {
	f := acquireFlateBuffer(dst, src)
	defer f.release()
	_, err := gunzip(&f.dst, &f.src, maxBodySize)
	return f.dst.b, err
}

// AppendDeflateBytesLevel appends deflated src to dst using the given
// compression level and returns the resulting dst.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func AppendDeflateBytesLevel(dst, src []byte, level int) []byte {
	return appendDeflateBytesLevel(dst, src, level, false)
}

// appendDeflateBytesLevel is AppendDeflateBytesLevel, except that with inline
// set it compresses on the calling goroutine while an inline slot is free.
func appendDeflateBytesLevel(dst, src []byte, level int, inline bool) []byte {
	w := &byteSliceWriter{b: dst}
	if !inline || !inlineCompressSlots.run(writeDeflateNow, w, src, level) {
		WriteDeflateLevel(w, src, level) //nolint:errcheck
	}
	return w.b
}

// AppendDeflateBytesLevelStackfull appends deflated src to dst using the given
// compression level and returns the resulting dst.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func AppendDeflateBytesLevelStackfull(dst, src []byte, level int) []byte {
	w := &byteSliceWriter{b: dst}
	WriteDeflateLevelStackfull(w, src, level) //nolint:errcheck
	return w.b
}

// WriteDeflateLevel writes deflated p to w using the given compression level
// and returns the number of compressed bytes written to w.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func WriteDeflateLevel(w io.Writer, p []byte, level int) (int, error) {
	switch w.(type) {
	case *byteSliceWriter,
		*bytes.Buffer,
		*bytebufferpool.ByteBuffer:
		// These writers don't block, so we can just use stacklessWriteDeflate
		ctx := &compressCtx{
			w:     w,
			p:     p,
			level: level,
		}
		stacklessWriteDeflate(ctx)
		return len(p), nil
	default:
		zw := acquireStacklessDeflateWriter(w, level)
		n, err := zw.Write(p)
		if errc := releaseStacklessDeflateWriter(zw, level); err == nil {
			err = errc
		}
		return n, err
	}
}

// WriteDeflateLevelStackfull writes deflated p to w using the given compression level
// and returns the number of compressed bytes written to w.
//
// Supported compression levels are:
//
//   - CompressNoCompression
//   - CompressBestSpeed
//   - CompressBestCompression
//   - CompressDefaultCompression
//   - CompressHuffmanOnly
func WriteDeflateLevelStackfull(w io.Writer, p []byte, level int) (int, error) {
	zw := acquireRealDeflateWriter(w, level)
	n, err := zw.Write(p)
	releaseRealDeflateWriter(zw, level)
	return n, err
}

var (
	stacklessWriteDeflateOnce sync.Once
	stacklessWriteDeflateFunc func(ctx any)
)

func stacklessWriteDeflate(ctx any) {
	stacklessWriteDeflateOnce.Do(func() {
		stacklessWriteDeflateFunc = stackless.NewBlockingFunc(nonblockingWriteDeflate)
	})
	stacklessWriteDeflateFunc(ctx)
}

func nonblockingWriteDeflate(ctxv any) {
	ctx := ctxv.(*compressCtx) //nolint:forcetypeassert
	writeDeflateNow(ctx.w, ctx.p, ctx.level)
}

// writeDeflateNow deflates p to w, which must not block, on the calling
// goroutine.
func writeDeflateNow(w io.Writer, p []byte, level int) {
	zw := acquireRealDeflateWriter(w, level)

	zw.Write(p) //nolint:errcheck // no way to handle this error anyway

	releaseRealDeflateWriter(zw, level)
}

type compressCtx struct {
	w     io.Writer
	p     []byte
	level int
}

// inlineCompressSlots bounds the compressions that run on the goroutine
// asking for them instead of on a stackless worker, which is how
// CompressHandler compresses for a Server with InlineCompression set.
//
// Handing the work to a worker and waiting for it takes two goroutine
// switches, and on a server with idle Ps each one wakes an OS thread. What
// the workers save is stack, which Server.InlineCompression puts in numbers.
//
// The workers also bound how many compressors are in use at a time, each
// holding about a megabyte of state: every algorithm has its own pool of
// GOMAXPROCS workers. The inline slots, GOMAXPROCS of them shared by gzip,
// deflate and brotli, add at most that many more, and a compression that
// finds them all taken waits for a worker as it would without them, so the
// bound stays O(GOMAXPROCS). Like the worker pools, the number of slots is
// fixed from GOMAXPROCS on first use and doesn't follow later changes to
// it.
var inlineCompressSlots compressSlots

type compressSlots struct {
	once  sync.Once
	limit int64
	inUse atomic.Int64
}

// init sets the number of slots on first use. The worker pools are sized the
// same way: each stacklessWrite function makes its pool, with
// stackless.NewBlockingFunc, the first time it is called.
func (s *compressSlots) init() {
	s.once.Do(func() {
		s.limit = int64(runtime.GOMAXPROCS(-1))
	})
}

// tryAcquire takes a slot if one is free. inUse never exceeds limit.
func (s *compressSlots) tryAcquire() bool {
	s.init()
	for {
		n := s.inUse.Load()
		if n >= s.limit {
			return false
		}
		if s.inUse.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (s *compressSlots) release() {
	s.inUse.Add(-1)
}

// run compresses p to w with compress on the calling goroutine if a slot is
// free, and reports whether it did.
func (s *compressSlots) run(compress func(w io.Writer, p []byte, level int), w io.Writer, p []byte, level int) bool {
	if !s.tryAcquire() {
		return false
	}
	// Deferred, so that a compressor that panics doesn't keep its slot.
	defer s.release()
	compress(w, p, level)
	return true
}

// WriteDeflate writes deflated p to w and returns the number of compressed
// bytes written to w.
func WriteDeflate(w io.Writer, p []byte) (int, error) {
	return WriteDeflateLevel(w, p, CompressDefaultCompression)
}

// WriteDeflateStackfull writes deflated p to w and returns the number of compressed
// bytes written to w.
func WriteDeflateStackfull(w io.Writer, p []byte) (int, error) {
	return WriteDeflateLevelStackfull(w, p, CompressDefaultCompression)
}

// AppendDeflateBytes appends deflated src to dst and returns the resulting dst.
func AppendDeflateBytes(dst, src []byte) []byte {
	return AppendDeflateBytesLevel(dst, src, CompressDefaultCompression)
}

// AppendDeflateBytes appends deflated src to dst and returns the resulting dst.
func AppendDeflateBytesStackfull(dst, src []byte) []byte {
	return AppendDeflateBytesLevelStackfull(dst, src, CompressDefaultCompression)
}

// WriteInflate writes inflated p to w and returns the number of uncompressed
// bytes written to w.
func WriteInflate(w io.Writer, p []byte) (int, error) {
	return writeInflate(w, p, 0)
}

func writeInflate(w io.Writer, p []byte, maxBodySize int) (int, error) {
	f := acquireFlateBuffer(nil, p)
	defer f.release()
	return inflate(w, &f.src, maxBodySize)
}

func inflate(w io.Writer, r io.Reader, maxBodySize int) (int, error) {
	zr, err := acquireFlateReader(r)
	if err != nil {
		return 0, err
	}
	n, err := copyFlate(w, zr, maxBodySize)
	releaseFlateReader(zr)
	nn := int(n)
	if int64(nn) != n {
		return 0, fmt.Errorf("too much data inflated: %d", n)
	}
	return nn, err
}

// AppendInflateBytes appends inflated src to dst and returns the resulting dst.
func AppendInflateBytes(dst, src []byte) ([]byte, error) {
	return AppendInflateBytesWithLimit(dst, src, 0)
}

// AppendInflateBytesWithLimit is like AppendInflateBytes, but it stops with
// ErrBodyTooLarge when src inflates to more than maxBodySize bytes. The data
// already in dst doesn't count towards the limit.
//
// The returned dst holds the data that was inflated before an error, which is
// at most maxBodySize+1 bytes if the error is ErrBodyTooLarge.
//
// If maxBodySize <= 0, then no limit is applied.
func AppendInflateBytesWithLimit(dst, src []byte, maxBodySize int) ([]byte, error) {
	f := acquireFlateBuffer(dst, src)
	defer f.release()
	_, err := inflate(&f.dst, &f.src, maxBodySize)
	return f.dst.b, err
}

// Pool the input and output together. The flate decoder has a fast path
// for *bytes.Reader inputs.
type flateBuffer struct {
	src bytes.Reader
	dst byteSliceWriter
}

var flateBufferPool = sync.Pool{New: func() any { return new(flateBuffer) }}

func acquireFlateBuffer(dst, src []byte) *flateBuffer {
	f := flateBufferPool.Get().(*flateBuffer) //nolint:forcetypeassert
	f.src.Reset(src)
	f.dst.b = dst
	return f
}

func (f *flateBuffer) release() {
	*f = flateBuffer{}
	flateBufferPool.Put(f)
}

// Match flate's largest output chunk to avoid growing dst in small steps.
var flateScratchPool = sync.Pool{New: func() any { return make([]byte, 64*1024) }}

// copyFlate reads directly into spare destination capacity on the append
// path, avoiding the checksum and io.MultiWriter allocations in gzip.Reader.WriteTo.
func copyFlate(w io.Writer, r io.Reader, maxBodySize int) (int64, error) {
	dst, ok := w.(*byteSliceWriter)
	if !ok || maxBodySize > 0 {
		return copyZeroAllocWithLimit(w, r, maxBodySize)
	}

	start := len(dst.b)
	var err error
	for len(dst.b) < cap(dst.b) && err == nil {
		var n int
		n, err = r.Read(dst.b[len(dst.b):cap(dst.b)])
		dst.b = dst.b[:len(dst.b)+n]
	}
	switch err {
	case io.EOF:
		err = nil
	case nil:
		buf := flateScratchPool.Get()
		_, err = copyBuffer(dst, r, buf.([]byte)) //nolint:forcetypeassert
		flateScratchPool.Put(buf)
	}
	return int64(len(dst.b) - start), err
}

type byteSliceWriter struct {
	b []byte
}

func (w *byteSliceWriter) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	return len(p), nil
}

func (w *byteSliceWriter) WriteString(s string) (int, error) {
	w.b = append(w.b, s...)
	return len(s), nil
}

type byteSliceReader struct {
	b []byte
}

func (r *byteSliceReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

func (r *byteSliceReader) ReadByte() (byte, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := r.b[0]
	r.b = r.b[1:]
	return n, nil
}

func acquireStacklessDeflateWriter(w io.Writer, level int) stackless.Writer {
	nLevel := normalizeCompressLevel(level)
	p := stacklessDeflateWriterPoolMap[nLevel]
	v := p.Get()
	if v == nil {
		return stackless.NewWriter(w, func(w io.Writer) stackless.Writer {
			return acquireRealDeflateWriter(w, level)
		})
	}
	sw := v.(stackless.Writer) //nolint:forcetypeassert
	sw.Reset(w)
	return sw
}

func releaseStacklessDeflateWriter(sw stackless.Writer, level int) error {
	err := sw.Close()
	nLevel := normalizeCompressLevel(level)
	p := stacklessDeflateWriterPoolMap[nLevel]
	p.Put(sw)
	return err
}

func acquireRealDeflateWriter(w io.Writer, level int) *zlib.Writer {
	nLevel := normalizeCompressLevel(level)
	p := realDeflateWriterPoolMap[nLevel]
	v := p.Get()
	if v == nil {
		zw, err := zlib.NewWriterLevel(w, level)
		if err != nil {
			// zlib.NewWriterLevel only errors for invalid
			// compression levels. Clamp it to be min or max.
			if level < zlib.HuffmanOnly {
				level = zlib.HuffmanOnly
			} else {
				level = zlib.BestCompression
			}
			zw, _ = zlib.NewWriterLevel(w, level)
		}
		return zw
	}
	zw := v.(*zlib.Writer) //nolint:forcetypeassert
	zw.Reset(w)
	return zw
}

func releaseRealDeflateWriter(zw *zlib.Writer, level int) {
	zw.Close()
	nLevel := normalizeCompressLevel(level)
	p := realDeflateWriterPoolMap[nLevel]
	p.Put(zw)
}

var (
	stacklessDeflateWriterPoolMap = newCompressWriterPoolMap()
	realDeflateWriterPoolMap      = newCompressWriterPoolMap()
)

func newCompressWriterPoolMap() []*sync.Pool {
	// Initialize pools for all the compression levels defined
	// in https://pkg.go.dev/compress/flate#pkg-constants .
	// Compression levels are normalized with normalizeCompressLevel,
	// so the fit [0..11].
	m := make([]*sync.Pool, 0, 12)
	for range 12 {
		m = append(m, &sync.Pool{})
	}
	return m
}

func isFileCompressible(f fs.File, minCompressRatio float64) bool {
	// Try compressing the first 4kb of the file
	// and see if it can be compressed by more than
	// the given minCompressRatio.
	b := bytebufferpool.Get()
	zw := acquireStacklessGzipWriter(b, CompressDefaultCompression)
	lr := &io.LimitedReader{
		R: f,
		N: 4096,
	}
	_, err := copyZeroAlloc(zw, lr)
	_ = releaseStacklessGzipWriter(zw, CompressDefaultCompression)
	seeker, ok := f.(io.Seeker)
	if !ok {
		return false
	}
	seeker.Seek(0, io.SeekStart) //nolint:errcheck
	if err != nil {
		return false
	}

	n := 4096 - lr.N
	zn := len(b.B)
	bytebufferpool.Put(b)
	return float64(zn) < float64(n)*minCompressRatio
}

// normalizes compression level into [0..11], so it could be used as an index
// in *PoolMap.
func normalizeCompressLevel(level int) int {
	// -2 is the lowest compression level - CompressHuffmanOnly
	// 9 is the highest compression level - CompressBestCompression
	if level < -2 || level > 9 {
		level = CompressDefaultCompression
	}
	return level + 2
}
