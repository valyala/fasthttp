package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp/fasthttputil"
)

func TestStreamingPipeline(t *testing.T) {
	t.Parallel()

	reqS := strings.ReplaceAll(`POST /one HTTP/1.1
Host: example.com
Content-Length: 10

aaaaaaaaaa
POST /chunked HTTP/1.1
Host: example.com
Transfer-Encoding: chunked

a
aaaaaaaaaa
0

POST /two HTTP/1.1
Host: example.com
Content-Length: 10

aaaaaaaaaa`, "\n", "\r\n")

	ln := fasthttputil.NewInmemoryListener()

	var firstBuffer *byte
	s := &Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			var body string
			expected := "aaaaaaaaaa"
			if string(ctx.Path()) == "/one" {
				body = string(ctx.PostBody())
				firstBuffer = &ctx.Request.body.B[0]
			} else {
				// The chunked request should leave the prefetch buffer for /two.
				if string(ctx.Path()) == "/two" && &ctx.Request.body.B[0] != firstBuffer {
					t.Error("prefetch buffer was replaced after a chunked request")
				}
				all, err := io.ReadAll(ctx.RequestBodyStream())
				if err != nil {
					t.Error(err)
				}
				body = string(all)
			}
			if body != expected {
				t.Errorf("expected %q got %q", expected, body)
			}
		},
	}

	ch := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(ch)
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte(reqS)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var resp Response
	br := bufio.NewReader(conn)
	respCh := make(chan struct{})
	go func() {
		for range 3 {
			if err := resp.Read(br); err != nil {
				t.Errorf("error when reading response: %v", err)
			}
			if resp.StatusCode() != StatusOK {
				t.Errorf("unexpected status code %d. Expecting %d", resp.StatusCode(), StatusOK)
			}
		}
		close(respCh)
	}()

	select {
	case <-respCh:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout")
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("error when closing listener: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when waiting for the server to stop")
	}
}

func getChunkedTestEnv(t testing.TB) (*fasthttputil.InmemoryListener, []byte) {
	body := createFixedBody(128 * 1024)
	chunkedBody := createChunkedBody(body, nil, true)

	testHandler := func(ctx *RequestCtx) {
		bodyBytes, err := io.ReadAll(ctx.RequestBodyStream())
		if err != nil {
			t.Logf("io read returned err=%v", err)
			t.Error("unexpected error while reading request body stream")
		}

		if !bytes.Equal(body, bodyBytes) {
			t.Errorf("unexpected request body, expected %q, got %q", body, bodyBytes)
		}
	}
	s := &Server{
		Handler:            testHandler,
		StreamRequestBody:  true,
		MaxRequestBodySize: 1, // easier to test with small limit
	}

	ln := fasthttputil.NewInmemoryListener()

	go func() {
		err := s.Serve(ln)
		if err != nil {
			t.Errorf("could not serve listener: %v", err)
		}
	}()

	req := Request{}
	req.Header.SetHost("localhost")
	req.Header.SetMethod("POST")
	req.Header.Set("transfer-encoding", "chunked")
	req.Header.SetContentLength(-1)

	formattedRequest := req.Header.Header()
	formattedRequest = append(formattedRequest, chunkedBody...)

	return ln, formattedRequest
}

func TestRequestStreamChunkedWithTrailer(t *testing.T) {
	t.Parallel()

	body := createFixedBody(10)
	expectedTrailer := map[string]string{
		"Foo": "footest",
		"Bar": "bartest",
	}
	chunkedBody := createChunkedBody(body, expectedTrailer, true)
	req := fmt.Sprintf(strings.ReplaceAll(`POST / HTTP/1.1
Host: example.com
Transfer-Encoding: chunked
Trailer: Foo, Bar

%s
`, "\n", "\r\n"), chunkedBody)

	ln := fasthttputil.NewInmemoryListener()
	ch := make(chan struct{})
	s := &Server{
		StreamRequestBody: true,
		Handler: func(ctx *RequestCtx) {
			all, err := io.ReadAll(ctx.RequestBodyStream())
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if !bytes.Equal(all, body) {
				t.Errorf("unexpected body %q. Expecting %q", all, body)
			}

			for k, v := range expectedTrailer {
				r := ctx.Request.Header.PeekTrailer(k)
				if string(r) != v {
					t.Errorf("unexpected trailer %q. Expecting %q. Got %q", k, v, r)
				}
			}
			close(ch)
		},
	}

	ch2 := make(chan struct{})
	go func() {
		if err := s.Serve(ln); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		close(ch2)
	}()

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = conn.Write([]byte(req)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("error when closing listener: %v", err)
	}

	select {
	case <-ch:
		select {
		case <-ch2:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("timeout when waiting for the server to stop")
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("timeout when waiting for the request to be processed")
	}
}

func TestRequestStream(t *testing.T) {
	t.Parallel()

	ln, formattedRequest := getChunkedTestEnv(t)

	c, err := ln.Dial()
	if err != nil {
		t.Errorf("unexpected error while dialing: %v", err)
	}
	if _, err = c.Write(formattedRequest); err != nil {
		t.Errorf("unexpected error while writing request: %v", err)
	}

	br := bufio.NewReader(c)
	var respH ResponseHeader
	if err = respH.Read(br); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func BenchmarkRequestStreamE2E(b *testing.B) {
	ln, formattedRequest := getChunkedTestEnv(b)

	wg := &sync.WaitGroup{}
	wg.Add(4)
	for range 4 {
		go func(wg *sync.WaitGroup) {
			for i := 0; i < b.N/4; i++ {
				c, err := ln.Dial()
				if err != nil {
					b.Errorf("unexpected error while dialing: %v", err)
				}
				if _, err = c.Write(formattedRequest); err != nil {
					b.Errorf("unexpected error while writing request: %v", err)
				}

				br := bufio.NewReaderSize(c, 128)
				var respH ResponseHeader
				if err = respH.Read(br); err != nil {
					b.Errorf("unexpected error: %v", err)
				}
				c.Close()
			}
			wg.Done()
		}(wg)
	}

	wg.Wait()
}

// TestRequestStreamStaysAtEOF verifies that a chunked requestStream keeps
// returning io.EOF once the terminating chunk has been consumed.
//
// Without a terminal state, a second Read re-enters parseChunkSize and waits for
// another chunk header that is never coming. On a keep-alive connection, which
// stays open after the response body ends, that read blocks for as long as the
// peer holds the socket open. Any caller that reads a streamed body to EOF and
// then reads again - draining before release is the common case - parks a
// goroutine and never releases the connection.
func TestRequestStreamStaysAtEOF(t *testing.T) {
	t.Parallel()

	body := createFixedBody(10)
	chunked := createChunkedBody(body, nil, true)

	// A pipe that is never closed models a keep-alive connection: the body ends,
	// but the peer keeps the socket open and sends nothing more.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(chunked)
	}()
	t.Cleanup(func() { _ = pr.Close() })

	var h ResponseHeader
	h.SetContentLength(-1)

	bb := bytebufferpool.Get()
	defer bytebufferpool.Put(bb)
	rs := acquireRequestStream(bb, bufio.NewReader(pr), &h)
	defer releaseRequestStream(rs)

	// A chunked stream can overflow totalBytesRead after 2 GiB on 32-bit systems.
	rs.totalBytesRead = math.MaxInt
	got, err := io.ReadAll(rs)
	if err != nil {
		t.Fatalf("unexpected error reading body: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("unexpected body %q. Expecting %q", got, body)
	}

	done := make(chan error, 1)
	go func() {
		_, readErr := rs.Read(make([]byte, 1))
		done <- readErr
	}()

	select {
	case readErr := <-done:
		if !errors.Is(readErr, io.EOF) {
			t.Fatalf("unexpected error on read after EOF: %v. Expecting io.EOF", readErr)
		}
	case <-time.After(time.Second):
		t.Fatal("Read after EOF blocked waiting for another chunk header")
	}
}

func TestRequestStreamChunkedTruncatedAtChunkBoundary(t *testing.T) {
	t.Parallel()

	// The peer sends a complete chunk, then closes before the last chunk.
	var h ResponseHeader
	h.SetContentLength(-1)

	bb := bytebufferpool.Get()
	defer bytebufferpool.Put(bb)
	rs := acquireRequestStream(bb, bufio.NewReader(strings.NewReader("5\r\nhello\r\n")), &h)
	defer releaseRequestStream(rs)

	got, err := io.ReadAll(rs)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("unexpected error: %v. Expecting %v", err, io.ErrUnexpectedEOF)
	}
	if string(got) != "hello" {
		t.Fatalf("unexpected body %q. Expecting %q", got, "hello")
	}
}

func TestBodyStreamTruncatedChunkFraming(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, want string
		brokenChunk      bool
	}{
		{"missing first chunk", "", "", false},
		{"missing next chunk", "3\r\nabc\r\n", "abc", false},
		{"missing trailer terminator", "3\r\nabc\r\n0\r\n", "abc", true},
		{"unterminated trailer", "3\r\nabc\r\n0\r\nX-Test: value", "abc", true},
		{"missing blank line after trailer", "3\r\nabc\r\n0\r\nX-Test: value\r\n", "abc", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, response := range []bool{false, true} {
				t.Run(fmt.Sprintf("response=%v", response), func(t *testing.T) {
					var req Request
					var resp Response
					defer req.Reset()
					defer resp.Reset()
					var stream io.Reader
					const header = "Transfer-Encoding: chunked\r\nTrailer: X-Test\r\n\r\n"
					if response {
						resp.StreamBody = true
						if err := resp.Read(bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\n" + header + tc.body))); err != nil {
							t.Fatal(err)
						}
						stream = resp.BodyStream()
					} else {
						br := bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: example.com\r\n" + header + tc.body))
						if err := req.Header.Read(br); err != nil {
							t.Fatal(err)
						}
						if err := req.ContinueReadBodyStream(br, 1, false); err != nil {
							t.Fatal(err)
						}
						stream = req.BodyStream()
					}
					got, err := io.ReadAll(stream)
					if tc.brokenChunk {
						var broken ErrBrokenChunk
						if !errors.As(err, &broken) || !errors.Is(broken.error, io.ErrUnexpectedEOF) {
							t.Fatalf("got %v, want ErrBrokenChunk containing io.ErrUnexpectedEOF", err)
						}
					} else if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
					}
					if string(got) != tc.want {
						t.Fatalf("got body %q, want %q", got, tc.want)
					}
				})
			}
		})
	}
}

// The reader of a stream can return the end together with the last bytes of the
// body. A Read of no bytes mustn't get there while some of them are left that
// were read ahead. The stream itself ends with its last bytes as well.
func TestRequestStreamZeroLengthRead(t *testing.T) {
	t.Parallel()

	const body = "abc"
	check := func(stream io.Reader) {
		var got []byte
		for _, size := range []int{0, 1, 0, 2} {
			b := make([]byte, size)
			n, err := stream.Read(b)
			got = append(got, b[:n]...)
			var want error
			if string(got) == body {
				want = io.EOF
			}
			if err != want {
				t.Errorf("error %v after %q. Expecting %v", err, got, want)
				return
			}
		}
		if string(got) != body {
			t.Errorf("read %q. Expecting %q", got, body)
		}
	}

	var req Request
	req.Header.SetContentLength(len(body))
	br := bufio.NewReader(iotest.DataErrReader(strings.NewReader(body)))
	if err := req.ContinueReadBodyStream(br, len(body)); err != nil {
		t.Fatal(err)
	}
	check(req.BodyStream())

	handled := false
	s := &Server{StreamRequestBody: true, Handler: func(ctx *RequestCtx) {
		handled = true
		check(ctx.RequestBodyStream())
	}}
	request := "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 3\r\n\r\n" + body
	if err := s.ServeConn(&readerConn{in: iotest.DataErrReader(strings.NewReader(request))}); err != nil {
		t.Fatal(err)
	}
	if !handled {
		t.Fatal("the handler didn't run")
	}
}

// readerConn is a connection whose input comes from in.
type readerConn struct {
	readWriter

	in io.Reader
}

func (c *readerConn) Read(b []byte) (int, error) {
	return c.in.Read(b)
}

// Small reads of what was read ahead, by a caller of ContinueReadBodyStream and
// by a server's handler.
func BenchmarkRequestStreamSmallReads(b *testing.B) {
	const size = 8 * 1024
	body := strings.Repeat("a", size)
	for _, bc := range []struct {
		name string
		mode requestBodyMode
	}{
		{"ContinueReadBodyStream", streamRequestBody},
		{"Server", streamServerRequestBody},
	} {
		b.Run(bc.name, func(b *testing.B) {
			var req Request
			req.Header.SetContentLength(size)
			src := strings.NewReader("")
			br := bufio.NewReader(src)
			p := make([]byte, 128)
			b.ReportAllocs()
			for b.Loop() {
				src.Reset(body)
				br.Reset(src)
				if err := req.continueReadBody(br, size, false, bc.mode); err != nil {
					b.Fatal(err)
				}
				stream := req.BodyStream()
				n := 0
				for {
					m, err := stream.Read(p)
					n += m
					if err != nil {
						break
					}
				}
				if n != size {
					b.Fatalf("read %d bytes. Expecting %d", n, size)
				}
				if bc.mode == streamServerRequestBody {
					releaseRequestStream(stream.(*requestStream)) //nolint:forcetypeassert
				}
			}
		})
	}
}

func TestRequestStreamDiscard(t *testing.T) {
	t.Parallel()

	const limit = maxUnreadStreamBodySize
	const next = "next"
	for _, tc := range []struct {
		name                   string
		size, prefix, consumed int
		chunked                bool
	}{
		{"prefetched", 4, 4, 1, false},
		{"partly prefetched", 8, 4, 1, false},
		{"beyond prefetch", 8, 4, 5, false},
		{"fixed at limit", limit + 1, 4, 1, false},
		{"fixed over limit", limit + 1, 4, 0, false},
		{"chunked at limit", limit, 0, 0, true},
		{"chunked over limit", limit + 2, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h RequestHeader
			body := strings.Repeat("x", tc.size)
			wire := body[tc.prefix:]
			rs := &requestStream{header: &h, contentLength: tc.size}
			if tc.chunked {
				rs.contentLength = -1
				wire = fmt.Sprintf("%x\r\n%s\r\n0\r\nX-End: done\r\n\r\n", tc.size, body)
			}
			rs.reader = bufio.NewReader(strings.NewReader(wire + next))
			rs.prefetchedBytes.Reset([]byte(body[:tc.prefix]))
			if _, err := io.ReadFull(rs, make([]byte, tc.consumed)); err != nil {
				t.Fatal(err)
			}
			if tc.size-tc.consumed > limit {
				if rs.discard() {
					t.Fatal("discard accepted an oversized body")
				}
				want := tc.consumed
				if tc.chunked {
					want += limit + 1
				}
				if rs.totalBytesRead != want {
					t.Fatalf("read %d bytes, want %d", rs.totalBytesRead, want)
				}
				return
			}
			if !rs.discard() || rs.totalBytesRead != tc.size || !rs.eof {
				t.Fatalf("did not finish the body: read %d bytes, EOF %t", rs.totalBytesRead, rs.eof)
			}
			if tc.chunked && string(h.PeekTrailer("X-End")) != "done" {
				t.Fatal("missing trailer")
			}
			if rest, err := io.ReadAll(rs.reader); err != nil || string(rest) != next {
				t.Fatalf("remaining input %q, error %v", rest, err)
			}
		})
	}
}
