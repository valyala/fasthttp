package fasthttp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"sync"

	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp/stackless"

	brotli "github.com/molecule-man/go-brrr"
)

// Supported compression levels.
const (
	CompressBrotliNoCompression   = 0
	CompressBrotliBestSpeed       = brotli.BestSpeed
	CompressBrotliBestCompression = brotli.BestCompression

	// CompressBrotliDefaultCompression chooses a default brotli compression level comparable to
	// CompressDefaultCompression (gzip 6).
	// See: https://github.com/valyala/fasthttp/issues/798#issuecomment-626293806
	CompressBrotliDefaultCompression = 4
)

func acquireBrotliReader(r io.Reader) *brotli.Reader {
	v := brotliReaderPool.Get()
	if v == nil {
		return brotli.NewReader(r)
	}
	zr := v.(*brotli.Reader) //nolint:forcetypeassert
	zr.Reset(r)
	return zr
}

func releaseBrotliReader(zr *brotli.Reader) {
	brotliReaderPool.Put(zr)
}

var brotliReaderPool sync.Pool

// A reader preserves MaxDecodedBytes across Reset, so limited readers are
// pooled by their limit rounded up to a power of two. The decoder rejects a
// block that declares more than that before allocating it, and the copy
// enforces the exact limit. Unlimited decodes use brotliReaderPool, so they
// never inherit a limit.
var limitedBrotliReaderPools [64]sync.Pool

// acquireLimitedBrotliReader returns a reader for a positive limit and the
// pool to put it back into.
func acquireLimitedBrotliReader(r io.Reader, limit uint64) (*brotli.Reader, *sync.Pool, error) {
	// The largest limit, 1<<63 - 1, rounds up to 1<<63.
	n := bits.Len64(limit - 1)
	p := &limitedBrotliReaderPools[n]
	if v := p.Get(); v != nil {
		zr := v.(*brotli.Reader) //nolint:forcetypeassert
		zr.Reset(r)
		return zr, p, nil
	}
	zr, err := brotli.NewReaderOptions(r, brotli.ReaderOptions{MaxDecodedBytes: uint64(1) << n})
	return zr, p, err
}

func acquireStacklessBrotliWriter(w io.Writer, level int) stackless.Writer {
	nLevel := normalizeBrotliCompressLevel(level)
	p := stacklessBrotliWriterPoolMap[nLevel]
	v := p.Get()
	if v == nil {
		return stackless.NewWriter(w, func(w io.Writer) stackless.Writer {
			return acquireRealBrotliWriter(w, level)
		})
	}
	sw := v.(stackless.Writer) //nolint:forcetypeassert
	sw.Reset(w)
	return sw
}

func releaseStacklessBrotliWriter(sw stackless.Writer, level int) error {
	err := sw.Close()
	nLevel := normalizeBrotliCompressLevel(level)
	p := stacklessBrotliWriterPoolMap[nLevel]
	p.Put(sw)
	return err
}

func acquireRealBrotliWriter(w io.Writer, level int) *brotli.Writer {
	nLevel := normalizeBrotliCompressLevel(level)
	p := realBrotliWriterPoolMap[nLevel]
	v := p.Get()
	if v == nil {
		// nLevel is always in the [0..11] range accepted by brotli.NewWriter,
		// so the error can never be non-nil here.
		zw, _ := brotli.NewWriter(w, nLevel)
		return zw
	}
	zw := v.(*brotli.Writer) //nolint:forcetypeassert
	zw.Reset(w)
	return zw
}

func releaseRealBrotliWriter(zw *brotli.Writer, level int) {
	zw.Close()
	nLevel := normalizeBrotliCompressLevel(level)
	p := realBrotliWriterPoolMap[nLevel]
	p.Put(zw)
}

var (
	stacklessBrotliWriterPoolMap = newCompressWriterPoolMap()
	realBrotliWriterPoolMap      = newCompressWriterPoolMap()
)

// AppendBrotliBytesLevel appends brotlied src to dst using the given
// compression level and returns the resulting dst.
//
// Supported compression levels are:
//
//   - CompressBrotliNoCompression
//   - CompressBrotliBestSpeed
//   - CompressBrotliBestCompression
//   - CompressBrotliDefaultCompression
func AppendBrotliBytesLevel(dst, src []byte, level int) []byte {
	return appendBrotliBytesLevel(dst, src, level, false)
}

// appendBrotliBytesLevel is AppendBrotliBytesLevel, except that with inline
// set it compresses on the calling goroutine while an inline slot is free.
func appendBrotliBytesLevel(dst, src []byte, level int, inline bool) []byte {
	w := &byteSliceWriter{b: dst}
	if !inline || !inlineCompressSlots.run(writeBrotliNow, w, src, level) {
		WriteBrotliLevel(w, src, level) //nolint:errcheck
	}
	return w.b
}

// AppendBrotliBytesLevelStackfull appends brotlied src to dst using the given
// compression level and returns the resulting dst.
//
// Supported compression levels are:
//
//   - CompressBrotliNoCompression
//   - CompressBrotliBestSpeed
//   - CompressBrotliBestCompression
//   - CompressBrotliDefaultCompression
func AppendBrotliBytesLevelStackfull(dst, src []byte, level int) []byte {
	w := &byteSliceWriter{b: dst}
	WriteBrotliLevelStackfull(w, src, level) //nolint:errcheck
	return w.b
}

// WriteBrotliLevel writes brotlied p to w using the given compression level
// and returns the number of compressed bytes written to w.
//
// Supported compression levels are:
//
//   - CompressBrotliNoCompression
//   - CompressBrotliBestSpeed
//   - CompressBrotliBestCompression
//   - CompressBrotliDefaultCompression
func WriteBrotliLevel(w io.Writer, p []byte, level int) (int, error) {
	switch w.(type) {
	case *byteSliceWriter,
		*bytes.Buffer,
		*bytebufferpool.ByteBuffer:
		// These writers don't block, so we can just use stacklessWriteBrotli
		ctx := &compressCtx{
			w:     w,
			p:     p,
			level: level,
		}
		stacklessWriteBrotli(ctx)
		return len(p), nil
	default:
		zw := acquireStacklessBrotliWriter(w, level)
		n, err := zw.Write(p)
		if errc := releaseStacklessBrotliWriter(zw, level); err == nil {
			err = errc
		}
		return n, err
	}
}

// WriteBrotliLevelStackfull writes brotlied p to w using the given compression level
// and returns the number of compressed bytes written to w.
//
// Supported compression levels are:
//
//   - CompressBrotliNoCompression
//   - CompressBrotliBestSpeed
//   - CompressBrotliBestCompression
//   - CompressBrotliDefaultCompression
func WriteBrotliLevelStackfull(w io.Writer, p []byte, level int) (int, error) {
	zw := acquireRealBrotliWriter(w, level)
	n, err := zw.Write(p)
	releaseRealBrotliWriter(zw, level)
	return n, err
}

var (
	stacklessWriteBrotliOnce sync.Once
	stacklessWriteBrotliFunc func(ctx any)
)

func stacklessWriteBrotli(ctx any) {
	stacklessWriteBrotliOnce.Do(func() {
		stacklessWriteBrotliFunc = stackless.NewBlockingFunc(nonblockingWriteBrotli)
	})
	stacklessWriteBrotliFunc(ctx)
}

func nonblockingWriteBrotli(ctxv any) {
	ctx := ctxv.(*compressCtx) //nolint:forcetypeassert
	writeBrotliNow(ctx.w, ctx.p, ctx.level)
}

// writeBrotliNow brotlies p to w, which must not block, on the calling
// goroutine.
func writeBrotliNow(w io.Writer, p []byte, level int) {
	zw := acquireRealBrotliWriter(w, level)

	zw.Write(p) //nolint:errcheck // no way to handle this error anyway

	releaseRealBrotliWriter(zw, level)
}

// WriteBrotli writes brotlied p to w and returns the number of compressed
// bytes written to w.
func WriteBrotli(w io.Writer, p []byte) (int, error) {
	return WriteBrotliLevel(w, p, CompressBrotliDefaultCompression)
}

// WriteBrotliStackfull writes brotlied p to w and returns the number of compressed
// bytes written to w.
func WriteBrotliStackfull(w io.Writer, p []byte) (int, error) {
	return WriteBrotliLevelStackfull(w, p, CompressBrotliDefaultCompression)
}

// AppendBrotliBytes appends brotlied src to dst and returns the resulting dst.
func AppendBrotliBytes(dst, src []byte) []byte {
	return AppendBrotliBytesLevel(dst, src, CompressBrotliDefaultCompression)
}

// AppendBrotliBytesStackfull appends brotlied src to dst and returns the resulting dst.
func AppendBrotliBytesStackfull(dst, src []byte) []byte {
	return AppendBrotliBytesLevelStackfull(dst, src, CompressBrotliDefaultCompression)
}

// WriteUnbrotli writes unbrotlied p to w and returns the number of uncompressed
// bytes written to w.
func WriteUnbrotli(w io.Writer, p []byte) (int, error) {
	return writeUnbrotli(w, p, 0)
}

func writeUnbrotli(w io.Writer, p []byte, maxBodySize int) (int, error) {
	r := newBrotliSliceReader(p)
	var zr *brotli.Reader
	if maxBodySize > 0 {
		var pool *sync.Pool
		var err error
		zr, pool, err = acquireLimitedBrotliReader(r, uint64(maxBodySize))
		if err != nil {
			return 0, err
		}
		defer pool.Put(zr)
	} else {
		zr = acquireBrotliReader(r)
		defer releaseBrotliReader(zr)
	}
	n, err := copyZeroAllocWithLimit(w, zr, maxBodySize)
	if errors.Is(err, brotli.ErrDecodedSizeLimit) {
		err = ErrBodyTooLarge
	}
	nn := int(n)
	if int64(nn) != n {
		return 0, fmt.Errorf("too much data unbrotlied: %d", n)
	}
	if err == nil && r.excessiveInput() {
		return nn, errBrotliExcessiveInput
	}
	return nn, err
}

// AppendUnbrotliBytes appends unbrotlied src to dst and returns the resulting dst.
func AppendUnbrotliBytes(dst, src []byte) ([]byte, error) {
	return AppendUnbrotliBytesWithLimit(dst, src, 0)
}

// AppendUnbrotliBytesWithLimit is like AppendUnbrotliBytes, but it stops with
// ErrBodyTooLarge when src unbrotlies to more than maxBodySize bytes. The data
// already in dst doesn't count towards the limit.
//
// The returned dst holds the data that was unbrotlied before an error, which is
// at most maxBodySize+1 bytes if the error is ErrBodyTooLarge.
//
// If maxBodySize <= 0, then no limit is applied.
func AppendUnbrotliBytesWithLimit(dst, src []byte, maxBodySize int) ([]byte, error) {
	w := &byteSliceWriter{b: dst}
	_, err := writeUnbrotli(w, src, maxBodySize)
	return w.b, err
}

// errBrotliExcessiveInput is returned when a complete brotli stream is followed
// by bytes that aren't part of it. github.com/andybalholm/brotli, the decoder
// fasthttp used before, reported this with the same message; go-brrr ignores
// the trailing bytes, so brotliSliceReader detects them instead.
var errBrotliExcessiveInput = errors.New("brotli: excessive input")

// brotliSliceReader hands the decoder everything but the final byte of b,
// releasing that byte only once the decoder asks for more input. A brotli
// stream is self-terminating and its final byte always carries stream bits, so
// a decoder that succeeds without asking for the held back byte ended before
// the end of b: the leftover is excessive input.
type brotliSliceReader struct {
	b []byte
}

func newBrotliSliceReader(b []byte) *brotliSliceReader {
	return &brotliSliceReader{b: b}
}

func (r *brotliSliceReader) Read(p []byte) (int, error) {
	if len(r.b) > 1 {
		// Always withhold the final byte.
		n := copy(p, r.b[:len(r.b)-1])
		r.b = r.b[n:]
		return n, nil
	}
	if len(r.b) == 1 {
		if len(p) == 0 {
			return 0, nil
		}
		p[0] = r.b[0]
		r.b = r.b[1:]
		return 1, nil
	}
	return 0, io.EOF
}

// excessiveInput is only meaningful once the decoder has reported success:
// a decoder that stopped early hasn't asked for the held back byte either.
func (r *brotliSliceReader) excessiveInput() bool {
	return len(r.b) > 0
}

// normalizes compression level into [0..11], so it could be used as an index
// in *PoolMap.
func normalizeBrotliCompressLevel(level int) int {
	// -2 is the lowest compression level - CompressHuffmanOnly
	// 9 is the highest compression level - CompressBestCompression
	if level < 0 || level > 11 {
		level = CompressBrotliDefaultCompression
	}
	return level
}
