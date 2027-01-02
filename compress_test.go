package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var compressTestcases = func() []string {
	a := make([]string, 0, 4)
	a = append(a,
		"",
		"foobar",
		"выфаодлодл одлфываыв sd2 k34",
	)
	bigS := createFixedBody(1e4)
	a = append(a, string(bigS))
	return a
}()

func TestGzipBytesSerial(t *testing.T) {
	t.Parallel()

	if err := testGzipBytes(); err != nil {
		t.Fatal(err)
	}
}

func TestGzipBytesConcurrent(t *testing.T) {
	t.Parallel()

	if err := testConcurrent(10, testGzipBytes); err != nil {
		t.Fatal(err)
	}
}

func TestDeflateBytesSerial(t *testing.T) {
	t.Parallel()

	if err := testDeflateBytes(); err != nil {
		t.Fatal(err)
	}
}

func TestDeflateBytesConcurrent(t *testing.T) {
	t.Parallel()

	if err := testConcurrent(10, testDeflateBytes); err != nil {
		t.Fatal(err)
	}
}

func testGzipBytes() error {
	for _, s := range compressTestcases {
		if err := testGzipBytesSingleCase(s); err != nil {
			return err
		}
	}
	return nil
}

func testDeflateBytes() error {
	for _, s := range compressTestcases {
		if err := testDeflateBytesSingleCase(s); err != nil {
			return err
		}
	}
	return nil
}

func testGzipBytesSingleCase(s string) error {
	prefix := []byte("foobar")
	gzippedS := AppendGzipBytes(prefix, []byte(s))
	if !bytes.Equal(gzippedS[:len(prefix)], prefix) {
		return fmt.Errorf("unexpected prefix when compressing %q: %q. Expecting %q", s, gzippedS[:len(prefix)], prefix)
	}

	gunzippedS, err := AppendGunzipBytes(prefix, gzippedS[len(prefix):])
	if err != nil {
		return fmt.Errorf("unexpected error when uncompressing %q: %w", s, err)
	}
	if !bytes.Equal(gunzippedS[:len(prefix)], prefix) {
		return fmt.Errorf("unexpected prefix when uncompressing %q: %q. Expecting %q", s, gunzippedS[:len(prefix)], prefix)
	}
	gunzippedS = gunzippedS[len(prefix):]
	if string(gunzippedS) != s {
		return fmt.Errorf("unexpected uncompressed string %q. Expecting %q", gunzippedS, s)
	}
	return nil
}

func testDeflateBytesSingleCase(s string) error {
	prefix := []byte("foobar")
	deflatedS := AppendDeflateBytes(prefix, []byte(s))
	if !bytes.Equal(deflatedS[:len(prefix)], prefix) {
		return fmt.Errorf("unexpected prefix when compressing %q: %q. Expecting %q", s, deflatedS[:len(prefix)], prefix)
	}

	inflatedS, err := AppendInflateBytes(prefix, deflatedS[len(prefix):])
	if err != nil {
		return fmt.Errorf("unexpected error when uncompressing %q: %w", s, err)
	}
	if !bytes.Equal(inflatedS[:len(prefix)], prefix) {
		return fmt.Errorf("unexpected prefix when uncompressing %q: %q. Expecting %q", s, inflatedS[:len(prefix)], prefix)
	}
	inflatedS = inflatedS[len(prefix):]
	if string(inflatedS) != s {
		return fmt.Errorf("unexpected uncompressed string %q. Expecting %q", inflatedS, s)
	}
	return nil
}

func TestAppendGunzipBytesMultipleMembers(t *testing.T) {
	t.Parallel()

	first := AppendGzipBytes(nil, compressBenchBody)
	src := AppendGzipBytes(first, []byte("second"))
	want := append([]byte("prefix"), compressBenchBody...)
	want = append(want, "second"...)

	// A truncated trailer must report an error after returning the decoded
	// bytes. The next decode can reuse the same reader and writer.
	dst := append(make([]byte, 0, 16), "prefix"...)
	got, err := AppendGunzipBytes(dst, src[:len(src)-1])
	if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(got, want) {
		t.Fatalf("truncated trailer: got %d bytes, err %v", len(got), err)
	}
	got, err = AppendGunzipBytes(got[:len("prefix")], src)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("complete stream: got %d bytes, err %v", len(got), err)
	}
}

func TestGzipCompressSerial(t *testing.T) {
	t.Parallel()

	if err := testGzipCompress(); err != nil {
		t.Fatal(err)
	}
}

func TestGzipCompressConcurrent(t *testing.T) {
	t.Parallel()

	if err := testConcurrent(10, testGzipCompress); err != nil {
		t.Fatal(err)
	}
}

func TestFlateCompressSerial(t *testing.T) {
	t.Parallel()

	if err := testFlateCompress(); err != nil {
		t.Fatal(err)
	}
}

func TestFlateCompressConcurrent(t *testing.T) {
	t.Parallel()

	if err := testConcurrent(10, testFlateCompress); err != nil {
		t.Fatal(err)
	}
}

func testGzipCompress() error {
	for _, s := range compressTestcases {
		if err := testGzipCompressSingleCase(s); err != nil {
			return err
		}
	}
	return nil
}

func testFlateCompress() error {
	for _, s := range compressTestcases {
		if err := testFlateCompressSingleCase(s); err != nil {
			return err
		}
	}
	return nil
}

func testGzipCompressSingleCase(s string) error {
	var buf bytes.Buffer
	zw := acquireStacklessGzipWriter(&buf, CompressDefaultCompression)
	if _, err := zw.Write([]byte(s)); err != nil {
		return fmt.Errorf("unexpected error: %w. s=%q", err, s)
	}
	_ = releaseStacklessGzipWriter(zw, CompressDefaultCompression)

	zr, err := acquireGzipReader(&buf)
	if err != nil {
		return fmt.Errorf("unexpected error: %w. s=%q", err, s)
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		return fmt.Errorf("unexpected error: %w. s=%q", err, s)
	}
	if string(body) != s {
		return fmt.Errorf("unexpected string after decompression: %q. Expecting %q", body, s)
	}
	releaseGzipReader(zr)
	return nil
}

func testFlateCompressSingleCase(s string) error {
	var buf bytes.Buffer
	zw := acquireStacklessDeflateWriter(&buf, CompressDefaultCompression)
	if _, err := zw.Write([]byte(s)); err != nil {
		return fmt.Errorf("unexpected error: %w. s=%q", err, s)
	}
	_ = releaseStacklessDeflateWriter(zw, CompressDefaultCompression)

	zr, err := acquireFlateReader(&buf)
	if err != nil {
		return fmt.Errorf("unexpected error: %w. s=%q", err, s)
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		return fmt.Errorf("unexpected error: %w. s=%q", err, s)
	}
	if string(body) != s {
		return fmt.Errorf("unexpected string after decompression: %q. Expecting %q", body, s)
	}
	releaseFlateReader(zr)
	return nil
}

func testConcurrent(concurrency int, f func() error) error {
	ch := make(chan error, concurrency)
	for i := range concurrency {
		go func(idx int) {
			err := f()
			if err != nil {
				ch <- fmt.Errorf("error in goroutine %d: %w", idx, err)
				return
			}
			ch <- nil
		}(i)
	}
	for range concurrency {
		select {
		case err := <-ch:
			if err != nil {
				return err
			}
		case <-time.After(testTimeout(time.Second)):
			return errors.New("timeout")
		}
	}
	return nil
}

var withLimitCodecs = []struct {
	name      string
	compress  func(dst, src []byte) []byte
	withLimit func(dst, src []byte, maxBodySize int) ([]byte, error)
}{
	{"gzip", AppendGzipBytes, AppendGunzipBytesWithLimit},
	{"deflate", AppendDeflateBytes, AppendInflateBytesWithLimit},
	{"brotli", AppendBrotliBytes, AppendUnbrotliBytesWithLimit},
	{"zstd", AppendZstdBytes, AppendUnzstdBytesWithLimit},
}

func TestAppendUncompressBytesWithLimit(t *testing.T) {
	t.Parallel()

	data := bytes.Repeat([]byte("hello, world! "), 1000)
	prefix := []byte("prefix:")

	for _, codec := range withLimitCodecs {
		t.Run(codec.name, func(t *testing.T) {
			t.Parallel()

			compressed := codec.compress(nil, data)

			// Without a limit, or with one that isn't reached, the data is
			// appended to dst whole.
			for _, maxBodySize := range []int{0, -1, len(data), len(data) + 1, 10 * len(data), math.MaxInt - 1, math.MaxInt} {
				got, err := codec.withLimit(nil, compressed, maxBodySize)
				if err != nil {
					t.Fatalf("unexpected error with the limit %d: %v", maxBodySize, err)
				}
				if !bytes.Equal(got, data) {
					t.Fatalf("unexpected data with the limit %d: %d bytes. Expecting %d bytes", maxBodySize, len(got), len(data))
				}

				got, err = codec.withLimit(append([]byte(nil), prefix...), compressed, maxBodySize)
				if err != nil {
					t.Fatalf("unexpected error with the limit %d and a prefix: %v", maxBodySize, err)
				}
				if !bytes.Equal(got, append(append([]byte(nil), prefix...), data...)) {
					t.Fatalf("unexpected data with the limit %d and a prefix: %d bytes", maxBodySize, len(got))
				}
			}

			// One byte over the limit is too much, and so is far over it. The
			// prefix of dst doesn't count towards the limit and stays in the
			// result, and no more than a byte over the limit is decoded.
			for _, maxBodySize := range []int{len(data) - 1, len(data) / 2, 1} {
				got, err := codec.withLimit(append([]byte(nil), prefix...), compressed, maxBodySize)
				if !errors.Is(err, ErrBodyTooLarge) {
					t.Fatalf("unexpected error %v with the limit %d. Expecting %v", err, maxBodySize, ErrBodyTooLarge)
				}
				if !bytes.HasPrefix(got, prefix) {
					t.Fatalf("the result lost dst with the limit %d: %q", maxBodySize, got[:min(len(got), 20)])
				}
				if extra := len(got) - len(prefix); extra > maxBodySize+1 {
					t.Fatalf("%d bytes were appended with the limit %d", extra, maxBodySize)
				}
			}

			// Data that isn't compressed fails the way it always did.
			if _, err := codec.withLimit(nil, []byte("not compressed data"), len(data)); err == nil || errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("unexpected error %v for data that isn't %s. Expecting a decoding error", err, codec.name)
			}
		})
	}
}

// A small input can expand to something huge. The limit has to be what stops
// it, not what is left of the memory.
func TestAppendUncompressBytesWithLimitBomb(t *testing.T) {
	t.Parallel()

	data := make([]byte, 8<<20)
	const maxBodySize = 64 << 10

	for _, codec := range withLimitCodecs {
		t.Run(codec.name, func(t *testing.T) {
			t.Parallel()

			compressed := codec.compress(nil, data)
			if len(compressed) > len(data)/100 {
				t.Fatalf("the test data should compress well: %d bytes", len(compressed))
			}
			got, err := codec.withLimit(nil, compressed, maxBodySize)
			if !errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("unexpected error %v. Expecting %v", err, ErrBodyTooLarge)
			}
			if len(got) > maxBodySize+1 {
				t.Fatalf("%d bytes were decoded with the limit %d", len(got), maxBodySize)
			}
		})
	}
}

func TestCompressSlots(t *testing.T) {
	t.Parallel()

	s := compressSlots{limit: 2}
	s.once.Do(func() {})
	for range 2 {
		if !s.tryAcquire() {
			t.Fatal("cannot take a free slot")
		}
	}
	if s.tryAcquire() {
		t.Fatal("took a slot beyond the limit")
	}
	s.release()
	if !s.tryAcquire() {
		t.Fatal("cannot take a released slot")
	}
	if n := s.inUse.Load(); n != 2 {
		t.Fatalf("%d slots in use, want 2", n)
	}
}

var takeInlineCompressSlotsMu sync.Mutex

// takeInlineCompressSlots holds every inline compression slot until the
// returned function is called, so that compressions in the meantime go to
// the stackless workers. It waits for the slots that compressions running
// elsewhere hold, and fails the test if they aren't given back in time,
// which a slot that was never released isn't.
func takeInlineCompressSlots(t *testing.T) (release func()) {
	t.Helper()

	takeInlineCompressSlotsMu.Lock()
	inlineCompressSlots.init()
	limit := inlineCompressSlots.limit
	deadline := time.Now().Add(testTimeout(10 * time.Second))
	held := int64(0)
	for held < limit {
		if inlineCompressSlots.tryAcquire() {
			held++
			continue
		}
		if time.Now().After(deadline) {
			for range held {
				inlineCompressSlots.release()
			}
			takeInlineCompressSlotsMu.Unlock()
			t.Fatalf("%d of %d inline compression slots are still in use", limit-held, limit)
		}
		runtime.Gosched()
	}
	return func() {
		for range held {
			inlineCompressSlots.release()
		}
		takeInlineCompressSlotsMu.Unlock()
	}
}

// inlineCodecs are the algorithms that can compress on the calling goroutine.
var inlineCodecs = []struct {
	name     string
	level    int
	fastest  int
	compress func(dst, src []byte, level int, inline bool) []byte
	exported func(dst, src []byte, level int) []byte
	now      func(w io.Writer, p []byte, level int)
	decode   func(dst, src []byte) ([]byte, error)
}{
	{
		"gzip", CompressDefaultCompression, CompressBestSpeed,
		appendGzipBytesLevel, AppendGzipBytesLevel, writeGzipNow, AppendGunzipBytes,
	},
	{
		"deflate", CompressDefaultCompression, CompressBestSpeed,
		appendDeflateBytesLevel, AppendDeflateBytesLevel, writeDeflateNow, AppendInflateBytes,
	},
	{
		"brotli", CompressBrotliDefaultCompression, CompressBrotliBestSpeed,
		appendBrotliBytesLevel, AppendBrotliBytesLevel, writeBrotliNow, AppendUnbrotliBytes,
	},
}

func TestCompressInlineMatchesStackless(t *testing.T) {
	t.Parallel()

	for _, level := range []int{
		CompressHuffmanOnly, CompressNoCompression, CompressBestSpeed, 2, 3, 4, 5,
		CompressDefaultCompression, 7, 8, CompressBestCompression,
	} {
		for _, s := range compressTestcases {
			src := []byte(s)

			var inlineGz, workerGz byteSliceWriter
			writeGzipNow(&inlineGz, src, level)
			stacklessWriteGzip(&compressCtx{w: &workerGz, p: src, level: level})
			if !bytes.Equal(inlineGz.b, workerGz.b) {
				t.Fatalf("level %d: gzip inline and on a worker differ for %d bytes", level, len(src))
			}

			var inlineDf, workerDf byteSliceWriter
			writeDeflateNow(&inlineDf, src, level)
			stacklessWriteDeflate(&compressCtx{w: &workerDf, p: src, level: level})
			if !bytes.Equal(inlineDf.b, workerDf.b) {
				t.Fatalf("level %d: deflate inline and on a worker differ for %d bytes", level, len(src))
			}
		}
	}
	for level := CompressBrotliNoCompression; level <= CompressBrotliBestCompression; level++ {
		for _, s := range compressTestcases {
			src := []byte(s)

			var inlineBr, workerBr byteSliceWriter
			writeBrotliNow(&inlineBr, src, level)
			stacklessWriteBrotli(&compressCtx{w: &workerBr, p: src, level: level})
			if !bytes.Equal(inlineBr.b, workerBr.b) {
				t.Fatalf("level %d: brotli inline and on a worker differ for %d bytes", level, len(src))
			}
		}
	}
}

// countStacklessDispatch counts the compressions handed to the stackless
// workers of gzip, deflate, brotli and zstd until the test ends. It replaces
// package-level functions every compression reads, so a test calling it must
// not run in parallel.
func countStacklessDispatch(t *testing.T) *atomic.Int64 {
	var n atomic.Int64
	// Each dispatch function is made on first use. Make them now, so that a
	// first use later doesn't replace the counting ones.
	AppendGzipBytesLevel(nil, nil, CompressBestSpeed)
	AppendDeflateBytesLevel(nil, nil, CompressBestSpeed)
	AppendBrotliBytesLevel(nil, nil, CompressBrotliBestSpeed)
	AppendZstdBytesLevel(nil, nil, CompressZstdBestSpeed)
	dispatch := []*func(ctx any){
		&stacklessWriteGzipFunc, &stacklessWriteDeflateFunc, &stacklessWriteBrotliFunc, &stacklessWriteZstdFunc,
	}
	for _, f := range dispatch {
		orig := *f
		t.Cleanup(func() { *f = orig })
		*f = func(ctx any) {
			n.Add(1)
			orig(ctx)
		}
	}
	return &n
}

// TestCompressInlineDispatch doesn't run in parallel, as it calls
// countStacklessDispatch.
func TestCompressInlineDispatch(t *testing.T) {
	src := createFixedBody(1e4)
	dispatched := countStacklessDispatch(t)

	for _, c := range inlineCodecs {
		var want byteSliceWriter
		c.now(&want, src, c.level)
		// check fails unless the compression that made got handed
		// wantDispatched compressions to the workers since the count was n.
		check := func(what string, got []byte, n, wantDispatched int64) {
			t.Helper()
			if d := dispatched.Load() - n; d != wantDispatched {
				t.Fatalf("%s %s: handed %d compressions to the stackless workers, want %d", c.name, what, d, wantDispatched)
			}
			if !bytes.Equal(got, want.b) {
				t.Fatalf("%s %s: unexpected output", c.name, what)
			}
		}

		// Without inline every compression goes to the workers, with every
		// slot free too. The exported function is that.
		n := dispatched.Load()
		check("exported", c.exported(nil, src, c.level), n, 1)
		n = dispatched.Load()
		check("without inline", c.compress(nil, src, c.level, false), n, 1)

		// With inline a free slot keeps the compression on the calling
		// goroutine.
		n = dispatched.Load()
		check("inline with a free slot", c.compress(nil, src, c.level, true), n, 0)

		// With every slot taken it goes to the workers instead.
		n = dispatched.Load()
		release := takeInlineCompressSlots(t)
		got := c.compress(nil, src, c.level, true)
		release()
		check("inline with every slot taken", got, n, 1)
	}

	// The exported functions and methods compress on the workers whatever
	// the slots, as they did before there were any.
	var buf bytes.Buffer
	bw := bufio.NewWriter(io.Discard)
	withResponse := func(write func(resp *Response) error) error {
		var resp Response
		resp.SetBody(src)
		return write(&resp)
	}
	for _, e := range []struct {
		name string
		call func() error
	}{
		{"AppendGzipBytes", func() error { AppendGzipBytes(nil, src); return nil }},
		{"WriteGzip", func() error { _, err := WriteGzip(&buf, src); return err }},
		{"WriteGzipLevel", func() error { _, err := WriteGzipLevel(&buf, src, CompressBestSpeed); return err }},
		{"AppendDeflateBytes", func() error { AppendDeflateBytes(nil, src); return nil }},
		{"WriteDeflate", func() error { _, err := WriteDeflate(&buf, src); return err }},
		{"WriteDeflateLevel", func() error { _, err := WriteDeflateLevel(&buf, src, CompressBestSpeed); return err }},
		{"AppendBrotliBytes", func() error { AppendBrotliBytes(nil, src); return nil }},
		{"WriteBrotli", func() error { _, err := WriteBrotli(&buf, src); return err }},
		{"WriteBrotliLevel", func() error { _, err := WriteBrotliLevel(&buf, src, CompressBrotliBestSpeed); return err }},
		{"Response.WriteGzip", func() error {
			return withResponse(func(resp *Response) error { return resp.WriteGzip(bw) })
		}},
		{"Response.WriteGzipLevel", func() error {
			return withResponse(func(resp *Response) error { return resp.WriteGzipLevel(bw, CompressBestSpeed) })
		}},
		{"Response.WriteDeflate", func() error {
			return withResponse(func(resp *Response) error { return resp.WriteDeflate(bw) })
		}},
		{"Response.WriteDeflateLevel", func() error {
			return withResponse(func(resp *Response) error { return resp.WriteDeflateLevel(bw, CompressBestSpeed) })
		}},
	} {
		n := dispatched.Load()
		if err := e.call(); err != nil {
			t.Fatalf("%s: %v", e.name, err)
		}
		if d := dispatched.Load() - n; d != 1 {
			t.Fatalf("%s handed %d compressions to the stackless workers, want 1", e.name, d)
		}
	}
}

// TestCompressHandlerInlineCompression doesn't run in parallel, as it calls
// countStacklessDispatch.
func TestCompressHandlerInlineCompression(t *testing.T) {
	body := createFixedBody(1e4)
	dispatched := countStacklessDispatch(t)
	h := func(ctx *RequestCtx) {
		ctx.SetBody(body)
	}
	decode := map[string]func(resp *Response) ([]byte, error){
		"gzip":    (*Response).BodyGunzip,
		"deflate": (*Response).BodyInflate,
		"br":      (*Response).BodyUnbrotli,
		"zstd":    (*Response).BodyUnzstd,
	}
	// The encodings a server with InlineCompression set compresses on the
	// serving goroutine.
	inlined := map[string]bool{"gzip": true, "deflate": true, "br": true}

	for _, hc := range []struct {
		name      string
		h         RequestHandler
		encodings []string
	}{
		{
			"CompressHandlerLevel", CompressHandlerLevel(h, CompressDefaultCompression),
			[]string{"gzip", "deflate", "zstd"},
		},
		{
			"CompressHandlerBrotliLevel", CompressHandlerBrotliLevel(h, CompressBrotliDefaultCompression, CompressDefaultCompression),
			[]string{"gzip", "deflate", "br", "zstd"},
		},
	} {
		for _, encoding := range hc.encodings {
			for _, inline := range []bool{false, true} {
				name := fmt.Sprintf("%s, %s, InlineCompression %v", hc.name, encoding, inline)
				s := &Server{Handler: hc.h, InlineCompression: inline}
				rw := &readWriter{}
				rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: " + encoding + "\r\n\r\n")
				n := dispatched.Load()
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				want := int64(1)
				if inline && inlined[encoding] {
					want = 0
				}
				if d := dispatched.Load() - n; d != want {
					t.Fatalf("%s: handed %d compressions to the stackless workers, want %d", name, d, want)
				}

				var resp Response
				if err := resp.Read(bufio.NewReader(&rw.w)); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if ce := string(resp.Header.ContentEncoding()); ce != encoding {
					t.Fatalf("%s: Content-Encoding %q", name, ce)
				}
				if got, err := decode[encoding](&resp); err != nil || !bytes.Equal(got, body) {
					t.Fatalf("%s: the response doesn't decode to the body: %v", name, err)
				}
			}
		}

		// A context that no server serves is compressed by the workers.
		var ctx RequestCtx
		ctx.Request.Header.Set(HeaderAcceptEncoding, "gzip")
		n := dispatched.Load()
		hc.h(&ctx)
		if d := dispatched.Load() - n; d != 1 {
			t.Fatalf("%s without a server: handed %d compressions to the stackless workers, want 1", hc.name, d)
		}
	}
}

func TestInlineCompressSlotsBound(t *testing.T) {
	t.Parallel()

	inlineCompressSlots.init()
	limit := inlineCompressSlots.limit
	src := createFixedBody(1e4)

	// A slot released twice would let more than limit compressions run
	// inline without inUse ever exceeding limit, so the lowest count is
	// sampled too: it must never go below zero.
	type bounds struct{ lowest, highest int64 }
	stop := make(chan struct{})
	sampled := make(chan bounds)
	go func() {
		var b bounds
		for {
			select {
			case <-stop:
				sampled <- b
				return
			default:
			}
			n := inlineCompressSlots.inUse.Load()
			b.lowest, b.highest = min(b.lowest, n), max(b.highest, n)
			runtime.Gosched()
		}
	}()

	var wg sync.WaitGroup
	var failures atomic.Int64
	for range 4 * max(limit, 2) {
		wg.Go(func() {
			for range 20 {
				for _, c := range inlineCodecs {
					compressed := c.compress(nil, src, c.fastest, true)
					if got, err := c.decode(nil, compressed); err != nil || !bytes.Equal(got, src) {
						failures.Add(1)
					}
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	b := <-sampled
	if lowest := min(b.lowest, inlineCompressSlots.inUse.Load()); lowest < 0 {
		t.Fatalf("%d inline compression slots in use, want at least 0", lowest)
	}
	if b.highest > limit {
		t.Fatalf("%d inline compressions at once, want at most %d", b.highest, limit)
	}
	if n := failures.Load(); n > 0 {
		t.Fatalf("%d compressions don't decompress to their input", n)
	}
}

// TestCompressInvalidLevelDoesNotPoisonDefaultPool drains and checks shared
// compression writer pools, so it must not run in parallel.
func TestCompressInvalidLevelDoesNotPoisonDefaultPool(t *testing.T) {
	src := bytes.Repeat([]byte("abcd1234efgh5678"), 512)

	drain := func(pools []*sync.Pool, level int) {
		p := pools[normalizeCompressLevel(level)]
		for p.Get() != nil {
		}
	}

	var wantGz byteSliceWriter
	drain(realGzipWriterPoolMap, CompressDefaultCompression)
	writeGzipNow(&wantGz, src, CompressDefaultCompression)

	var wantDf byteSliceWriter
	drain(realDeflateWriterPoolMap, CompressDefaultCompression)
	writeDeflateNow(&wantDf, src, CompressDefaultCompression)

	var wantStacklessGz bytes.Buffer
	drain(stacklessGzipWriterPoolMap, CompressDefaultCompression)
	if _, err := WriteGzipLevel(struct{ io.Writer }{&wantStacklessGz}, src, CompressDefaultCompression); err != nil {
		t.Fatalf("WriteGzipLevel(default) failed: %v", err)
	}

	var wantStacklessDf bytes.Buffer
	drain(stacklessDeflateWriterPoolMap, CompressDefaultCompression)
	if _, err := WriteDeflateLevel(struct{ io.Writer }{&wantStacklessDf}, src, CompressDefaultCompression); err != nil {
		t.Fatalf("WriteDeflateLevel(default) failed: %v", err)
	}

	for _, badLevel := range []int{-10, 100} {
		t.Run(fmt.Sprintf("level_%d", badLevel), func(t *testing.T) {
			drain(realGzipWriterPoolMap, CompressDefaultCompression)
			var discardGz, gotGz byteSliceWriter
			writeGzipNow(&discardGz, src, badLevel)
			if !bytes.Equal(discardGz.b, wantGz.b) {
				t.Fatalf("writeGzipNow(level=%d) produced %d bytes, want default-level %d bytes",
					badLevel, len(discardGz.b), len(wantGz.b))
			}
			writeGzipNow(&gotGz, src, CompressDefaultCompression)
			if !bytes.Equal(gotGz.b, wantGz.b) {
				t.Fatalf("writeGzipNow(default) after level=%d produced %d bytes, want %d bytes",
					badLevel, len(gotGz.b), len(wantGz.b))
			}

			drain(realDeflateWriterPoolMap, CompressDefaultCompression)
			var discardDf, gotDf byteSliceWriter
			writeDeflateNow(&discardDf, src, badLevel)
			if !bytes.Equal(discardDf.b, wantDf.b) {
				t.Fatalf("writeDeflateNow(level=%d) produced %d bytes, want default-level %d bytes",
					badLevel, len(discardDf.b), len(wantDf.b))
			}
			writeDeflateNow(&gotDf, src, CompressDefaultCompression)
			if !bytes.Equal(gotDf.b, wantDf.b) {
				t.Fatalf("writeDeflateNow(default) after level=%d produced %d bytes, want %d bytes",
					badLevel, len(gotDf.b), len(wantDf.b))
			}

			drain(stacklessGzipWriterPoolMap, CompressDefaultCompression)
			var discardStacklessGz, gotStacklessGz bytes.Buffer
			if _, err := WriteGzipLevel(struct{ io.Writer }{&discardStacklessGz}, src, badLevel); err != nil {
				t.Fatalf("WriteGzipLevel(level=%d) failed: %v", badLevel, err)
			}
			if !bytes.Equal(discardStacklessGz.Bytes(), wantStacklessGz.Bytes()) {
				t.Fatalf("WriteGzipLevel(level=%d) produced %d bytes, want default-level %d bytes",
					badLevel, discardStacklessGz.Len(), wantStacklessGz.Len())
			}
			if _, err := WriteGzipLevel(struct{ io.Writer }{&gotStacklessGz}, src, CompressDefaultCompression); err != nil {
				t.Fatalf("WriteGzipLevel(default) after level=%d failed: %v", badLevel, err)
			}
			if !bytes.Equal(gotStacklessGz.Bytes(), wantStacklessGz.Bytes()) {
				t.Fatalf("WriteGzipLevel(default) after level=%d produced %d bytes, want %d bytes",
					badLevel, gotStacklessGz.Len(), wantStacklessGz.Len())
			}

			drain(stacklessDeflateWriterPoolMap, CompressDefaultCompression)
			var discardStacklessDf, gotStacklessDf bytes.Buffer
			if _, err := WriteDeflateLevel(struct{ io.Writer }{&discardStacklessDf}, src, badLevel); err != nil {
				t.Fatalf("WriteDeflateLevel(level=%d) failed: %v", badLevel, err)
			}
			if !bytes.Equal(discardStacklessDf.Bytes(), wantStacklessDf.Bytes()) {
				t.Fatalf("WriteDeflateLevel(level=%d) produced %d bytes, want default-level %d bytes",
					badLevel, discardStacklessDf.Len(), wantStacklessDf.Len())
			}
			if _, err := WriteDeflateLevel(struct{ io.Writer }{&gotStacklessDf}, src, CompressDefaultCompression); err != nil {
				t.Fatalf("WriteDeflateLevel(default) after level=%d failed: %v", badLevel, err)
			}
			if !bytes.Equal(gotStacklessDf.Bytes(), wantStacklessDf.Bytes()) {
				t.Fatalf("WriteDeflateLevel(default) after level=%d produced %d bytes, want %d bytes",
					badLevel, gotStacklessDf.Len(), wantStacklessDf.Len())
			}
		})
	}
}

// compressBenchBody is about 6 KB of JSON shaped like an API listing:
// records with ids, names, prices, timestamps and free text, varied enough
// not to compress like one string repeated.
var compressBenchBody = func() []byte {
	words := strings.Fields("alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo lima mike " +
		"november oscar papa quebec romeo sierra tango uniform victor whiskey xray yankee zulu widget gadget " +
		"sprocket bracket flange gasket bearing spindle rotor stator housing coupling valve nozzle")
	x := uint32(1)
	next := func() int {
		x = x*1664525 + 1013904223
		return int(x >> 8)
	}
	b := []byte{'['}
	for i := 0; len(b) < 6000; i++ {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"id":"`...)
		b = strconv.AppendInt(b, int64(next()), 16)
		b = append(b, `","name":"`...)
		b = append(b, words[next()%len(words)]...)
		b = append(b, ' ')
		b = append(b, words[next()%len(words)]...)
		b = append(b, `","price":`...)
		b = strconv.AppendInt(b, int64(next()%100000), 10)
		b = append(b, `,"created":"2026-`...)
		b = strconv.AppendInt(b, int64(1+next()%12), 10)
		b = append(b, '-')
		b = strconv.AppendInt(b, int64(1+next()%28), 10)
		b = append(b, `","description":"`...)
		for j := 3 + next()%8; j > 0; j-- {
			b = append(b, words[next()%len(words)]...)
			b = append(b, ' ')
		}
		b = append(b, `"}`...)
	}
	return append(b, ']')
}()

type compressBenchLevel struct {
	name  string
	level int
}

var flateBenchLevels = []compressBenchLevel{
	{"speed", CompressBestSpeed},
	{"default", CompressDefaultCompression},
}

// benchmarkCompress measures compress on the stackless workers, which is
// what the exported Append functions do, and on the calling goroutine, as a
// Server with InlineCompression set has CompressHandler do it.
func benchmarkCompress(b *testing.B, levels []compressBenchLevel, compress func(dst, src []byte, level int, inline bool) []byte) {
	for _, lc := range levels {
		for _, mode := range []struct {
			name   string
			inline bool
		}{
			{"workers", false},
			{"inline", true},
		} {
			b.Run(lc.name+"/"+mode.name+"/serial", func(b *testing.B) {
				b.SetBytes(int64(len(compressBenchBody)))
				b.ReportAllocs()
				var dst []byte
				for b.Loop() {
					dst = compress(dst[:0], compressBenchBody, lc.level, mode.inline)
				}
			})
			b.Run(lc.name+"/"+mode.name+"/parallel", func(b *testing.B) {
				b.SetBytes(int64(len(compressBenchBody)))
				b.ReportAllocs()
				b.RunParallel(func(pb *testing.PB) {
					var dst []byte
					for pb.Next() {
						dst = compress(dst[:0], compressBenchBody, lc.level, mode.inline)
					}
				})
			})
		}
	}
}

func BenchmarkAppendGzipBytesLevel(b *testing.B) {
	benchmarkCompress(b, flateBenchLevels, appendGzipBytesLevel)
}

func BenchmarkAppendDeflateBytesLevel(b *testing.B) {
	benchmarkCompress(b, flateBenchLevels, appendDeflateBytesLevel)
}
