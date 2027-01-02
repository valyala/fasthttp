package fasthttp

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

// slowReader returns one byte per Read call. Only for tests that need
// Peek(n) to perform exactly n underlying reads. NOT suitable for tests
// checking "consumed bytes in the buffer": with a one-byte source, fill
// wraps around to buf[0], overwriting earlier consumed bytes. Use
// strings.NewReader / io.MultiReader for those.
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

func (r *slowReader) remaining() int { return len(r.data) - r.pos }

// readerSpy captures the backing buffer of the bufio.Reader created over
// it. bufio passes its internal buffer to the source's Read; the first fill
// starts at offset 0, so p[:cap(p)] is the whole backing array. Keeping the
// widest slice seen gives a live view of the reader's memory using only the
// public API — no unsafe, no reflect, no dependence on bufio's layout.
type readerSpy struct {
	src io.Reader
	buf []byte
}

func (s *readerSpy) Read(p []byte) (int, error) {
	if cap(p) > cap(s.buf) {
		s.buf = p[:cap(p)]
	}
	return s.src.Read(p)
}

// writerBacking returns a live view of the writer's whole backing array.
// Call it before anything is written: with n == 0, AvailableBuffer's
// capacity covers buf[0:]. AvailableBuffer itself is zero-length (meant
// for append), so reslice to cap. Reset never reallocates the buffer, so
// the view stays valid across writes, flushes and wipes.
func writerBacking(w *bufio.Writer) []byte {
	buf := w.AvailableBuffer()
	return buf[:cap(buf)]
}

const sensitiveTestData = "SECRET_PASSWORD_abc123"

const sampleRequest = "GET /path HTTP/1.1\r\nHost: example.com\r\n\r\n"

func readFullRequest(t *testing.T, r *bufio.Reader) {
	t.Helper()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("ReadString: %v", err)
		}
		if line == "\r\n" {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Writer wipe tests
// ---------------------------------------------------------------------------

func TestWipeWriterPoolClearsBuffer(t *testing.T) {
	w := bufio.NewWriterSize(io.Discard, 4096)
	backing := writerBacking(w)
	if _, err := w.WriteString(sensitiveTestData); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if got := w.Buffered(); got != len(sensitiveTestData) {
		t.Fatalf("precondition: Buffered() = %d, want %d", got, len(sensitiveTestData))
	}
	if !bytes.Contains(backing, []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data not found in writer buffer")
	}
	wipeWriterPool(w)
	if got := w.Buffered(); got != 0 {
		t.Fatalf("after wipe: Buffered() = %d, want 0", got)
	}
	if bytes.Contains(backing, []byte(sensitiveTestData)) {
		t.Fatal("after wipe: sensitive data still present in writer buffer")
	}
}

// TestWipeWriterPoolClearsEarlierBytes covers a previous successful Flush
// leaving bytes in buf[0:old_n] while the current Buffered() is smaller.
// The wipe must clear the whole buffer, not just buf[:n].
func TestWipeWriterPoolClearsEarlierBytes(t *testing.T) {
	var dst bytes.Buffer
	w := bufio.NewWriterSize(&dst, 4096)
	backing := writerBacking(w)
	if _, err := w.WriteString(sensitiveTestData); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if !bytes.Contains(backing, []byte(sensitiveTestData)) {
		t.Fatal("precondition: flushed bytes not found in backing buffer")
	}
	if _, err := w.WriteString("small"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if got := w.Buffered(); got != 5 {
		t.Fatalf("precondition: Buffered() = %d, want 5", got)
	}
	wipeWriterPool(w)
	if got := w.Buffered(); got != 0 {
		t.Fatalf("after wipe: Buffered() = %d, want 0", got)
	}
	if bytes.Contains(backing, []byte(sensitiveTestData)) {
		t.Fatal("bytes from an earlier flushed response still present after wipe")
	}
	if bytes.Contains(backing, []byte("small")) {
		t.Fatal("current response bytes still present after wipe")
	}
}

func TestWipeWriterPoolEmptyWriter(t *testing.T) {
	w := bufio.NewWriterSize(io.Discard, 4096)
	wipeWriterPool(w)
	if got := w.Buffered(); got != 0 {
		t.Fatalf("Buffered() = %d, want 0", got)
	}
}

// TestWipeWriterPoolAfterFlush asserts a successful Flush does not exempt
// the writer from the wipe: Buffered() is zero, but the flushed response
// still lives in the backing array and must be cleared before pooling.
func TestWipeWriterPoolAfterFlush(t *testing.T) {
	var dst bytes.Buffer
	w := bufio.NewWriterSize(&dst, 4096)
	backing := writerBacking(w)
	if _, err := w.WriteString(sensitiveTestData); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := w.Buffered(); got != 0 {
		t.Fatalf("precondition: Buffered() = %d, want 0", got)
	}
	if !bytes.Contains(backing, []byte(sensitiveTestData)) {
		t.Fatal("precondition: flushed bytes not found in backing buffer")
	}
	wipeWriterPool(w)
	if bytes.Contains(backing, []byte(sensitiveTestData)) {
		t.Fatal("flushed response still present in writer buffer after wipe")
	}
}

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
// Reader wipe tests
// ---------------------------------------------------------------------------

// TestWipeReaderPoolDoesNotDrainSource asserts wiping does NOT read from the
// underlying source: in real use it is a live connection; draining it would
// consume the next (possibly pipelined) request or block until a timeout.
func TestWipeReaderPoolDoesNotDrainSource(t *testing.T) {
	sr := &slowReader{data: []byte("0123456789ABCDEF")}
	r := bufio.NewReaderSize(&readerSpy{src: sr}, 4096)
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

func TestWipeReaderPoolClearsUnreadBytes(t *testing.T) {
	spy := &readerSpy{src: &slowReader{data: []byte(sensitiveTestData)}}
	r := bufio.NewReaderSize(spy, 4096)
	if _, err := r.Peek(len(sensitiveTestData)); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if !bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data not found in reader buffer")
	}
	wipeReaderPool(r)
	if bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("sensitive data still present in reader buffer after wipe")
	}
}

// TestWipeReaderPoolClearsConsumedBytes: after a request is fully read,
// Buffered() == 0 but the headers still live in buf[0:r].
func TestWipeReaderPoolClearsConsumedBytes(t *testing.T) {
	spy := &readerSpy{src: strings.NewReader(sampleRequest)}
	r := bufio.NewReaderSize(spy, 4096)
	readFullRequest(t, r)
	if got := r.Buffered(); got != 0 {
		t.Fatalf("precondition: Buffered() = %d, want 0", got)
	}
	if !bytes.Contains(spy.buf, []byte("GET /path HTTP/1.1")) {
		t.Fatal("precondition: consumed request line not found in backing buffer")
	}
	wipeReaderPool(r)
	if bytes.Contains(spy.buf, []byte("GET /path HTTP/1.1")) {
		t.Fatal("consumed request line still present in reader buffer after wipe")
	}
}

// TestWipeReaderPoolClearsBytesFromEarlierReads reproduces the review
// scenario: headers arrive in one fill, then a one-byte body in a second
// fill that wraps around to buf[0]. After both reads r == w == 1, but the
// header bytes from the first fill still occupy buf[1:]. Clearing buf[:w]
// misses them; clearing the whole backing array does not.
func TestWipeReaderPoolClearsBytesFromEarlierReads(t *testing.T) {
	const reqHeaders = "POST / HTTP/1.1\r\nAuthorization: Bearer " + sensitiveTestData + "\r\n\r\n"
	spy := &readerSpy{src: io.MultiReader(
		strings.NewReader(reqHeaders),
		strings.NewReader("X"),
	)}
	r := bufio.NewReaderSize(spy, 4096)
	readFullRequest(t, r)
	body := make([]byte, 1)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatalf("ReadFull body: %v", err)
	}
	if got := r.Buffered(); got != 0 {
		t.Fatalf("precondition: Buffered() = %d, want 0", got)
	}
	if !bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data from the earlier fill not found in backing buffer")
	}
	wipeReaderPool(r)
	if bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("sensitive data from an earlier fill still present in reader buffer after wipe")
	}
}

func TestWipeReaderPoolEmptyReader(t *testing.T) {
	r := bufio.NewReaderSize(&readerSpy{src: strings.NewReader("")}, 4096)
	wipeReaderPool(r)
	if got := r.Buffered(); got != 0 {
		t.Fatalf("Buffered() = %d, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// release* regression tests
// ---------------------------------------------------------------------------

func TestReleaseWriterClearsBuffer(t *testing.T) {
	s := &Server{}
	w := bufio.NewWriterSize(io.Discard, 4096)
	backing := writerBacking(w)
	if _, err := w.WriteString(sensitiveTestData); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	releaseWriter(s, w)
	if got := w.Buffered(); got != 0 {
		t.Fatalf("writer after release: Buffered() = %d, want 0", got)
	}
	if bytes.Contains(backing, []byte(sensitiveTestData)) {
		t.Fatal("writer after release still contains sensitive data in memory")
	}
}

func TestReleaseReaderDoesNotDrainSource(t *testing.T) {
	s := &Server{}
	sr := &slowReader{data: []byte("0123456789ABCDEF")}
	r := bufio.NewReaderSize(&readerSpy{src: sr}, 4096)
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

func TestReleaseReaderClearsBufferedBytes(t *testing.T) {
	s := &Server{}
	spy := &readerSpy{src: &slowReader{data: []byte(sensitiveTestData)}}
	r := bufio.NewReaderSize(spy, 4096)
	if _, err := r.Peek(len(sensitiveTestData)); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if !bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data not found in reader buffer")
	}
	releaseReader(s, r)
	if bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("sensitive data still present in reader buffer after release")
	}
}

func TestReleaseReaderClearsConsumedBytes(t *testing.T) {
	s := &Server{}
	spy := &readerSpy{src: strings.NewReader(sampleRequest)}
	r := bufio.NewReaderSize(spy, 4096)
	readFullRequest(t, r)
	if got := r.Buffered(); got != 0 {
		t.Fatalf("precondition: Buffered() = %d, want 0", got)
	}
	if !bytes.Contains(spy.buf, []byte("GET /path HTTP/1.1")) {
		t.Fatal("precondition: consumed request line not found in backing buffer")
	}
	releaseReader(s, r)
	if bytes.Contains(spy.buf, []byte("GET /path HTTP/1.1")) {
		t.Fatal("consumed request line still present in reader buffer after release")
	}
}

func TestReleaseReaderClearsBytesFromEarlierReads(t *testing.T) {
	s := &Server{}
	const reqHeaders = "POST / HTTP/1.1\r\nAuthorization: Bearer " + sensitiveTestData + "\r\n\r\n"
	spy := &readerSpy{src: io.MultiReader(
		strings.NewReader(reqHeaders),
		strings.NewReader("X"),
	)}
	r := bufio.NewReaderSize(spy, 4096)
	readFullRequest(t, r)
	body := make([]byte, 1)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatalf("ReadFull body: %v", err)
	}
	if got := r.Buffered(); got != 0 {
		t.Fatalf("precondition: Buffered() = %d, want 0", got)
	}
	if !bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("precondition: sensitive data from the earlier fill not found in backing buffer")
	}
	releaseReader(s, r)
	if bytes.Contains(spy.buf, []byte(sensitiveTestData)) {
		t.Fatal("sensitive data from an earlier fill still present after release")
	}
}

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
