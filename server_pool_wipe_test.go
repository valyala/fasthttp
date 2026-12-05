package fasthttp

// Package-level note on expected failures:
//
// Tests with "DoesNotDrainSource" or "ClearsBufferedBytes" in their names
// document the intended behavior of wipeReaderPool and releaseReader. The
// current implementation of wipeReaderPool calls io.Copy(io.Discard, r),
// which reads from the underlying source (a live network connection) instead
// of only wiping the in-memory buffer. Those tests fail until
// wipeReaderPool is corrected to wipe the buffered bytes without touching
// the source (for example via Peek + clear, optionally followed by Discard).
//
// The writer-side tests and the pool-reuse sanity tests pass against the
// current implementation and guard against regressions.

import (
	"bufio"
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"
)

// slowReader is an io.Reader that returns one byte per Read call. It forces
// bufio.Reader.Peek to perform exactly n underlying reads for Peek(n),
// which makes the difference between "reads exactly n bytes" and "drains
// the whole source" observable in tests.
type slowReader struct {
	data []byte
	pos  int
}

func (r *slowReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	p[0] = r.data[r.pos]
	r.pos++
	return 1, nil
}

// remaining returns the number of bytes not yet consumed from the source.
func (r *slowReader) remaining() int { return len(r.data) - r.pos }

// bufioWriterBuf returns the full internal buffer of w (the "buf" field),
// independent of w.n. This is needed because the whole point of the fix is
// that Buffered() == 0 alone is insufficient: the backing memory must be
// zeroed too.
func bufioWriterBuf(w *bufio.Writer) []byte {
	return reflect.ValueOf(w).Elem().FieldByName("buf").Bytes()
}

// bufioReaderBuf returns the full internal buffer of r (the "buf" field).
func bufioReaderBuf(r *bufio.Reader) []byte {
	return reflect.ValueOf(r).Elem().FieldByName("buf").Bytes()
}

// bufioReaderRegion returns the currently buffered region of r, i.e. the
// slice buf[r.r:r.w] that holds the bytes Peek/Read will return next.
// The returned slice aliases the internal buffer, so it can be used to
// verify that those bytes were cleared after a wipe.
func bufioReaderRegion(r *bufio.Reader) []byte {
	rv := reflect.ValueOf(r).Elem()
	buf := rv.FieldByName("buf").Bytes()
	rpos := int(rv.FieldByName("r").Int())
	wpos := int(rv.FieldByName("w").Int())
	return buf[rpos:wpos]
}

// sensitiveTestData is the marker stored in writer/reader buffers by tests
// that verify the wipe. It contains a distinct prefix so a Contains check
// cannot be confused with zero bytes.
const sensitiveTestData = "SECRET_PASSWORD_abc123"

// ---------------------------------------------------------------------------
// Direct writer wipe tests
// ---------------------------------------------------------------------------

// TestWipeWriterPoolClearsBuffer verifies that wipeWriterPool zeroes the
// underlying buffer memory, not just the b.n counter. A regression that
// replaces clear(...) with a plain Reset would leave b.n == 0 but keep the
// previous response in memory, and this test would fail.
func TestWipeWriterPoolClearsBuffer(t *testing.T) {
	w := bufio.NewWriterSize(io.Discard, 4096)
	if _, err := w.WriteString(sensitiveTestData); err != nil {
		t.Fatalf("WriteString: %v", err)
	}

	if got := w.Buffered(); got != len(sensitiveTestData) {
		t.Fatalf("precondition: Buffered() = %d, want %d", got, len(sensitiveTestData))
	}
	if !bytes.Contains(bufioWriterBuf(w), []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data not found in writer buffer")
	}

	wipeWriterPool(w)

	if got := w.Buffered(); got != 0 {
		t.Fatalf("after wipe: Buffered() = %d, want 0", got)
	}
	if bytes.Contains(bufioWriterBuf(w), []byte(sensitiveTestData)) {
		t.Fatal("after wipe: sensitive data still present in writer buffer")
	}
}

// TestWipeWriterPoolEmptyWriter ensures wiping an unused writer is a no-op
// and does not panic.
func TestWipeWriterPoolEmptyWriter(t *testing.T) {
	w := bufio.NewWriterSize(io.Discard, 4096)
	wipeWriterPool(w)
	if got := w.Buffered(); got != 0 {
		t.Fatalf("Buffered() = %d, want 0", got)
	}
}

// TestWriterPoolReuseProducesCorrectOutput verifies that a writer returned
// to the pool still produces correct output after a release + Reset cycle.
// This is a sanity check for the fixed implementation, not a regression
// guard: it passes on both the old and the fixed code.
func TestWriterPoolReuseProducesCorrectOutput(t *testing.T) {
	s := &Server{}
	var oldBuf bytes.Buffer
	w := bufio.NewWriterSize(&oldBuf, 4096)
	if _, err := w.WriteString("previous response"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	releaseWriter(s, w)

	var newBuf bytes.Buffer
	w.Reset(&newBuf)
	if _, err := w.WriteString("new response"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	if got, want := newBuf.String(), "new response"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// Direct reader wipe tests
// ---------------------------------------------------------------------------

// TestWipeReaderPoolDoesNotDrainSource asserts that wiping a pooled reader
// does NOT read from the underlying source. The source in real use is a
// live network connection; draining it would consume bytes that belong to
// the next (possibly pipelined) request, or block until a read timeout.
//
// This test FAILS on the current implementation because wipeReaderPool
// calls io.Copy(io.Discard, r). It is expected to pass once the wipe only
// clears the in-memory buffer (Peek + clear + optional Discard) and does
// not touch r.rd.
func TestWipeReaderPoolDoesNotDrainSource(t *testing.T) {
	sr := &slowReader{data: []byte("0123456789ABCDEF")}
	r := bufio.NewReaderSize(sr, 4096)

	if _, err := r.Peek(8); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	before := sr.remaining()
	if before != 8 {
		t.Fatalf("precondition: %d bytes left in source, want 8", before)
	}

	wipeReaderPool(r)

	if got := sr.remaining(); got != before {
		t.Fatalf("wipeReaderPool drained the source: %d -> %d bytes left, want %d",
			before, got, before)
	}
}

// TestWipeReaderPoolClearsBufferedBytes asserts that the buffered bytes
// themselves are zeroed in memory, so sensitive request data does not stay
// in the pool. The buffered region is captured via reflect (buf[r.r:r.w])
// before the wipe and re-examined afterwards.
//
// This test FAILS on the current implementation because Discard only
// advances r.r, and io.Copy reads from the source but does not touch the
// already-buffered region. It is expected to pass once the wipe uses
// Peek + clear on that region.
func TestWipeReaderPoolClearsBufferedBytes(t *testing.T) {
	sr := &slowReader{data: []byte(sensitiveTestData)}
	r := bufio.NewReaderSize(sr, 4096)

	if _, err := r.Peek(len(sensitiveTestData)); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	region := bufioReaderRegion(r)
	if !bytes.Contains(region, []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data not found in reader region")
	}

	wipeReaderPool(r)

	if bytes.Contains(region, []byte(sensitiveTestData)) {
		t.Fatal("sensitive data still present in reader buffer after wipe")
	}
}

// TestWipeReaderPoolEmptyReader ensures wiping an empty reader is a no-op
// and does not panic.
func TestWipeReaderPoolEmptyReader(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader(""), 4096)
	wipeReaderPool(r)
	if got := r.Buffered(); got != 0 {
		t.Fatalf("Buffered() = %d, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// release* regression tests
// ---------------------------------------------------------------------------

// TestReleaseWriterClearsBuffer is a regression test for releaseWriter.
// On the old implementation (releaseWriter == writerPool.Put(w) with no
// wiping) the writer buffer would still contain sensitiveTestData after
// release, and this test would fail.
func TestReleaseWriterClearsBuffer(t *testing.T) {
	s := &Server{}
	w := bufio.NewWriterSize(io.Discard, 4096)
	if _, err := w.WriteString(sensitiveTestData); err != nil {
		t.Fatalf("WriteString: %v", err)
	}

	releaseWriter(s, w)

	if got := w.Buffered(); got != 0 {
		t.Fatalf("writer after release: Buffered() = %d, want 0", got)
	}
	if bytes.Contains(bufioWriterBuf(w), []byte(sensitiveTestData)) {
		t.Fatal("writer after release still contains sensitive data in memory")
	}
}

// TestReleaseReaderDoesNotDrainSource is a regression test for
// releaseReader. Releasing a reader must not consume bytes from the
// underlying connection: those bytes may belong to the next request.
//
// This test FAILS on the current implementation because
// releaseReader -> wipeReaderPool -> io.Copy(io.Discard, r) drains the
// source. It is expected to pass once wipeReaderPool stops reading from
// r.rd.
func TestReleaseReaderDoesNotDrainSource(t *testing.T) {
	s := &Server{}
	sr := &slowReader{data: []byte("0123456789ABCDEF")}
	r := bufio.NewReaderSize(sr, 4096)

	if _, err := r.Peek(8); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	before := sr.remaining()
	if before != 8 {
		t.Fatalf("precondition: %d bytes left in source, want 8", before)
	}

	releaseReader(s, r)

	if got := sr.remaining(); got != before {
		t.Fatalf("releaseReader drained the source: %d -> %d bytes left, want %d",
			before, got, before)
	}
}

// TestReleaseReaderClearsBufferedBytes is a regression test that verifies
// the buffered bytes are zeroed by releaseReader, not only discarded.
//
// This test FAILS on the current implementation (the buffered region is
// left untouched by Discard + io.Copy) and is expected to pass once
// wipeReaderPool clears the region via Peek + clear.
func TestReleaseReaderClearsBufferedBytes(t *testing.T) {
	s := &Server{}
	sr := &slowReader{data: []byte(sensitiveTestData)}
	r := bufio.NewReaderSize(sr, 4096)

	if _, err := r.Peek(len(sensitiveTestData)); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	region := bufioReaderRegion(r)
	if !bytes.Contains(region, []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data not found in reader region")
	}

	releaseReader(s, r)

	if bytes.Contains(region, []byte(sensitiveTestData)) {
		t.Fatal("sensitive data still present in reader buffer after release")
	}
}

// TestReaderPoolReuseReadsNewSource verifies that a reader returned to the
// pool still reads correctly after a release + Reset cycle. This is a
// sanity check for the fixed implementation, not a regression guard.
func TestReaderPoolReuseReadsNewSource(t *testing.T) {
	s := &Server{}
	sr := &slowReader{data: []byte("OLD_DATA_0123456789")}
	r := bufio.NewReaderSize(sr, 4096)
	if _, err := r.Peek(4); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	releaseReader(s, r)

	r.Reset(strings.NewReader("new"))
	got, err := r.Peek(3)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if string(got) != "new" {
		t.Fatalf("got %q, want %q", got, "new")
	}
}
