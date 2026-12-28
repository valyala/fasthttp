package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// copyTestReader returns the data in pieces of the given sizes, and whatever
// fits once these are used up. It records the size of the buffer of each Read.
type copyTestReader struct {
	data    []byte
	pieces  []int
	buffers []int
	err     error // returned after the data instead of io.EOF
	withEOF bool  // return the error along with the last bytes
	onRead  func(returned int)

	returned int
}

func (r *copyTestReader) Read(p []byte) (int, error) {
	r.buffers = append(r.buffers, len(p))
	if r.onRead != nil {
		r.onRead(r.returned)
	}
	end := r.err
	if end == nil {
		end = io.EOF
	}
	if len(r.data) == 0 {
		return 0, end
	}
	if len(r.pieces) > 0 {
		p = p[:min(len(p), r.pieces[0])]
		if r.pieces[0] -= len(p); r.pieces[0] == 0 {
			r.pieces = r.pieces[1:]
		}
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	r.returned += n
	if len(r.data) == 0 && r.withEOF {
		return n, end
	}
	return n, nil
}

// copyTestConn records what is written to it, call by call. It hides the
// methods of bytes.Buffer from bufio.Writer.
type copyTestConn struct {
	buf    bytes.Buffer
	writes []int
}

func (c *copyTestConn) Write(p []byte) (int, error) {
	c.writes = append(c.writes, len(p))
	return c.buf.Write(p)
}

func copyTestData(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

// copyTestWrite writes a response with the given body stream of unknown size
// through a bufio.Writer of the given size.
func copyTestWrite(tb testing.TB, stream io.Reader, writerSize int) *copyTestConn {
	tb.Helper()

	c := &copyTestConn{}
	w := bufio.NewWriterSize(c, writerSize)
	var resp Response
	resp.SetBodyStream(stream, -1)
	if err := resp.Write(w); err != nil {
		tb.Fatalf("unexpected error when writing the response: %v", err)
	}
	if err := w.Flush(); err != nil {
		tb.Fatal(err)
	}
	return c
}

func copyTestReadBody(tb testing.TB, wire []byte) []byte {
	tb.Helper()

	var resp Response
	br := bufio.NewReader(bytes.NewReader(wire))
	if err := resp.Read(br); err != nil {
		tb.Fatalf("unexpected error when reading the response: %v", err)
	}
	if n := br.Buffered(); n > 0 {
		tb.Fatalf("%d bytes left after the response", n)
	}
	return resp.Body()
}

// A stream gets a large buffer once it has filled a small one, and only for as
// long as it fills that one too: it may wait for more in the next Read.
func TestBodyStreamBufferSizes(t *testing.T) {
	t.Parallel()

	const small, large = 4096, 32 << 10
	for _, tc := range []struct {
		name   string
		pieces []int
		want   []int
	}{
		{"small events", []int{10, 100, 4095}, []int{small, small, small, small}},
		{"event of the size of the small buffer", []int{small, 10}, []int{small, large, small}},
		{"large event", []int{20000, 10}, []int{small, large, small, small}},
		{"bulk", []int{small + 3*large + 5}, []int{small, large, large, large, large, small}},
		{"bulk after an event", []int{1, small + large, 1}, []int{small, small, large, large, small}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			size := 0
			for _, n := range tc.pieces {
				size += n
			}
			for _, copyTo := range []struct {
				name string
				copy func(r io.Reader) []byte
			}{
				{"response", func(r io.Reader) []byte {
					return copyTestReadBody(t, copyTestWrite(t, r, 8192).buf.Bytes())
				}},
				{"copyZeroAlloc", func(r io.Reader) []byte {
					c := &copyTestConn{}
					if _, err := copyZeroAlloc(c, r); err != nil {
						t.Fatal(err)
					}
					return c.buf.Bytes()
				}},
			} {
				data := copyTestData(size)
				r := &copyTestReader{data: data, pieces: slices.Clone(tc.pieces)}
				if got := copyTo.copy(r); !bytes.Equal(got, data) {
					t.Errorf("%s: unexpected body of %d bytes. Expecting %d bytes", copyTo.name, len(got), len(data))
				}
				if !slices.Equal(r.buffers, tc.want) {
					t.Errorf("%s: read into buffers of %v bytes. Expecting %v", copyTo.name, r.buffers, tc.want)
				}
			}
		})
	}
}

// Every write to a connection is a system call.
func TestBodyStreamWrites(t *testing.T) {
	t.Parallel()

	const size = 1 << 20
	for _, writerSize := range []int{4096, 8192} {
		t.Run(strconv.Itoa(writerSize), func(t *testing.T) {
			t.Parallel()

			data := copyTestData(size)
			c := copyTestWrite(t, &copyTestReader{data: data}, writerSize)
			if got := copyTestReadBody(t, c.buf.Bytes()); !bytes.Equal(got, data) {
				t.Fatalf("unexpected body of %d bytes. Expecting %d", len(got), size)
			}
			if n := len(c.writes); n > 40 {
				t.Errorf("%d writes for a body of %d bytes: %v", n, size, c.writes)
			}
		})
	}
}

// The end of the body needs no write of its own if the stream reports it along
// with the last bytes, as the bodies of net/http do.
func TestBodyStreamEndsWithLastBytes(t *testing.T) {
	t.Parallel()

	data := copyTestData(1000)
	c := copyTestWrite(t, &copyTestReader{data: data, withEOF: true}, 4096)
	if got := copyTestReadBody(t, c.buf.Bytes()); !bytes.Equal(got, data) {
		t.Fatalf("unexpected body of %d bytes. Expecting %d", len(got), len(data))
	}
	if len(c.writes) != 1 {
		t.Errorf("unexpected writes %v for a small response. Expecting one", c.writes)
	}
}

// What a stream has returned must be on its way before it is asked for more,
// since that may take long.
func TestBodyStreamSentBeforeNextRead(t *testing.T) {
	t.Parallel()

	data := copyTestData(300000)
	for _, writerSize := range []int{4096, 8192, 64 << 10} {
		c := &copyTestConn{}
		r := &copyTestReader{
			data:   data,
			pieces: []int{1, 4095, 4096, 4097, 100, 40000, 3, 32768, 4096 + 32768, 10},
		}
		r.onRead = func(returned int) {
			if returned == 0 {
				return
			}
			br := bufio.NewReader(bytes.NewReader(c.buf.Bytes()))
			var h ResponseHeader
			if err := h.Read(br); err != nil {
				t.Fatalf("writer of %d bytes: unexpected error when reading the header: %v", writerSize, err)
			}
			sent := 0
			for br.Buffered() > 0 || sent == 0 {
				var excess int
				n, err := parseChunkSize(br, &excess)
				if err != nil {
					t.Fatalf("writer of %d bytes: unexpected error after %d bytes of the body: %v", writerSize, sent, err)
				}
				if _, err := br.Discard(n + len(strCRLF)); err != nil {
					t.Fatalf("writer of %d bytes: a chunk of %d bytes was sent in part: %v", writerSize, n, err)
				}
				sent += n
				if _, err := br.Peek(1); err != nil {
					break
				}
			}
			if sent != returned {
				t.Fatalf("writer of %d bytes: %d bytes of the body were sent. Expecting %d", writerSize, sent, returned)
			}
		}
		w := bufio.NewWriterSize(c, writerSize)
		var resp Response
		resp.SetBodyStream(r, -1)
		if err := resp.Write(w); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBodyStreamAnyPieces(t *testing.T) {
	t.Parallel()

	rnd := rand.New(rand.NewSource(1))
	sizes := []int{0, 1, 4095, 4096, 4097, 8192, 32767, 32768, 32769, 4096 + 32768, 4096 + 32768 + 1, 100000}
	for range 300 {
		data := copyTestData(sizes[rnd.Intn(len(sizes))])
		var pieces []int
		for n := len(data); n > 0; {
			piece := min(n, []int{1 + rnd.Intn(10), 1 + rnd.Intn(5000), 4096, 1 + rnd.Intn(70000), 32768}[rnd.Intn(5)])
			pieces = append(pieces, piece)
			n -= piece
		}
		withEOF := rnd.Intn(2) == 0
		reader := func() *copyTestReader {
			return &copyTestReader{data: data, pieces: slices.Clone(pieces), withEOF: withEOF}
		}
		writerSize := []int{16, 4096, 8192, 64 << 10}[rnd.Intn(4)]

		c := copyTestWrite(t, reader(), writerSize)
		if got := copyTestReadBody(t, c.buf.Bytes()); !bytes.Equal(got, data) {
			t.Fatalf("response with a writer of %d bytes: unexpected body of %d bytes for pieces of %v", writerSize, len(got), pieces)
		}

		var req Request
		req.Header.SetMethod(MethodPost)
		req.SetRequestURI("http://example.com/")
		req.SetBodyStream(reader(), -1)
		var wire bytes.Buffer
		w := bufio.NewWriterSize(&wire, writerSize)
		if err := req.Write(w); err != nil {
			t.Fatal(err)
		}
		w.Flush()
		var got Request
		if err := got.Read(bufio.NewReader(&wire)); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Body(), data) {
			t.Fatalf("request with a writer of %d bytes: unexpected body of %d bytes for pieces of %v", writerSize, len(got.Body()), pieces)
		}
	}
}

func TestBodyStreamFails(t *testing.T) {
	t.Parallel()

	errRead := errors.New("read error")
	for _, withEOF := range []bool{false, true} {
		for _, size := range []int{0, 100, 4096, 50000} {
			data := copyTestData(size)
			c := &copyTestConn{}
			w := bufio.NewWriter(c)
			var resp Response
			resp.SetBodyStream(&copyTestReader{data: data, err: errRead, withEOF: withEOF}, -1)
			if err := resp.Write(w); !errors.Is(err, errRead) {
				t.Fatalf("unexpected error %v. Expecting %v", err, errRead)
			}
			// What was read before is sent, but not the end of the body.
			if c.buf.Len() < size {
				t.Fatalf("%d bytes were sent of %d that were read before the error", c.buf.Len(), size)
			}
			w.Flush()
			err := resp.Read(bufio.NewReader(&c.buf))
			if err == nil {
				t.Fatalf("a body of %d bytes that failed looks complete", size)
			}
		}
	}

	errWrite := errors.New("write error")
	for _, writes := range []int{1, 2, 5} {
		var resp Response
		resp.SetBodyStream(&copyTestReader{data: copyTestData(1 << 20)}, -1)
		w := bufio.NewWriter(&copyTestFailingConn{writes: writes, err: errWrite})
		if err := resp.Write(w); !errors.Is(err, errWrite) {
			t.Fatalf("unexpected error %v. Expecting %v", err, errWrite)
		}
	}
}

type copyTestFailingConn struct {
	writes int
	err    error
}

func (c *copyTestFailingConn) Write(p []byte) (int, error) {
	if c.writes == 0 {
		return 0, c.err
	}
	c.writes--
	return len(p), nil
}

// Not parallel: it measures allocations.
func TestSizedBodyStreamAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector")
	}
	const (
		size     = 256 << 10
		requests = 50
	)
	data := copyTestData(size)
	addr := serveIdleTestListener(t, &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetBodyStream(&copyTestReader{data: data, buffers: make([]int, 0, 16)}, size)
		},
	}, listenIdleTest(t, "tcp4"))
	c := dialIdleTest(t, addr)
	br := bufio.NewReader(c)
	var resp Response
	resp.KeepBodyBuffer = true
	roundTrip := func() {
		if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		if err := resp.Read(br); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(resp.Body(), data) {
			t.Fatalf("unexpected body of %d bytes. Expecting %d", len(resp.Body()), size)
		}
	}
	for range 5 {
		roundTrip()
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range requests {
		roundTrip()
	}
	runtime.ReadMemStats(&after)
	// net.TCPConn.ReadFrom would allocate a buffer of 32 KiB for each.
	if got := (after.TotalAlloc - before.TotalAlloc) / requests; got > 8<<10 {
		t.Errorf("%d bytes allocated per response with a body stream", got)
	}
}

// copyTestReaderFrom is a connection with a ReadFrom, like net.TCPConn. It
// records what the io.LimitedReader that it reads from is for.
type copyTestReaderFrom struct {
	bytes.Buffer

	src io.Reader
}

func (c *copyTestReaderFrom) ReadFrom(r io.Reader) (int64, error) {
	if lr, ok := r.(*io.LimitedReader); ok {
		c.src = lr.R
	}
	return io.Copy(&c.Buffer, r)
}

// net.TCPConn.ReadFrom sends files and sockets without copying them through
// the process. It recognizes them by their descriptor, inside of at most one
// io.LimitedReader.
func TestSizedBodyStreamKeepsZeroCopy(t *testing.T) {
	t.Parallel()

	const size = 100000
	data := copyTestData(size)
	name := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	open := func() *os.File {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	conn, peer := idleTestConnPair(t, "tcp4")
	go peer.Write(data) //nolint:errcheck

	for _, tc := range []struct {
		name   string
		stream io.Reader
	}{
		{"file", open()},
		{"wrapped file", struct{ *os.File }{open()}},
		{"limited file", &io.LimitedReader{R: open(), N: size}},
		{"socket", &io.LimitedReader{R: conn, N: size}},
	} {
		c := &copyTestReaderFrom{}
		w := bufio.NewWriter(c)
		var resp Response
		resp.SetBodyStream(tc.stream, size)
		if err := resp.Write(w); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		if !bytes.HasSuffix(c.Bytes(), data) {
			t.Errorf("%s: unexpected body", tc.name)
		}
		if _, ok := c.src.(syscall.Conn); !ok {
			t.Errorf("%s: the connection read from a %T, which has no descriptor", tc.name, c.src)
		}
	}
}

// A stream that has less than a buffer to send at a time must not wait for more.
func TestServerBodyStreamEvents(t *testing.T) {
	t.Parallel()

	events := make(chan []byte)
	addr := serveIdleTestListener(t, &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.SetBodyStream(copyTestEvents(events), -1)
		},
	}, listenIdleTest(t, "tcp4"))
	c := dialIdleTest(t, addr)
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.SetReadDeadline(time.Now().Add(testTimeout(10 * time.Second))); err != nil {
		t.Fatal(err)
	}
	resp := Response{StreamBody: true}
	br := bufio.NewReader(c)
	for i, size := range []int{1, 4096, 10, 20000, 4096 + 32768, 5} {
		event := copyTestData(size)
		go func() { events <- event }()
		if i == 0 {
			// The header comes with the first event.
			if err := resp.Read(br); err != nil {
				t.Fatal(err)
			}
		}
		got := make([]byte, size)
		if _, err := io.ReadFull(resp.BodyStream(), got); err != nil {
			t.Fatalf("event of %d bytes: %v", size, err)
		}
		if !bytes.Equal(got, event) {
			t.Fatalf("unexpected event of %d bytes", size)
		}
	}
	close(events)
	if n, err := resp.BodyStream().Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("unexpected result at the end of the body: %d, %v", n, err)
	}
}

// copyTestEvents returns a stream that waits for the events of ch.
func copyTestEvents(ch <-chan []byte) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		for event := range ch {
			pw.Write(event) //nolint:errcheck
		}
		pw.Close()
	}()
	return pr
}
