package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestResponseCompletionCallbackReset(t *testing.T) {
	t.Parallel()

	var resp Response
	var calls int
	resp.SetBodyRaw([]byte("body"))
	resp.SetCompletionCallback(func() {
		calls++
		if len(resp.Body()) != 0 {
			t.Errorf("body %q still set when the callback runs", resp.Body())
		}
	})
	if calls != 0 {
		t.Fatalf("callback called %d times before Reset", calls)
	}

	resp.Reset()
	if calls != 1 {
		t.Fatalf("callback called %d times after Reset, want 1", calls)
	}
	resp.Reset()
	if calls != 1 {
		t.Fatalf("callback called %d times after a second Reset, want 1", calls)
	}

	resp.SetCompletionCallback(func() { t.Error("removed callback called") })
	resp.SetCompletionCallback(nil)
	resp.Reset()

	var first, second int
	resp.SetCompletionCallback(func() { first++ })
	resp.SetCompletionCallback(func() { second++ })
	resp.Reset()
	if first != 0 || second != 1 {
		t.Fatalf("replaced callback: got first=%d second=%d, want 0 and 1", first, second)
	}
}

func TestResponseCompletionCallbackReleaseResponse(t *testing.T) {
	t.Parallel()

	resp := AcquireResponse()
	var calls int
	resp.SetBodyRaw([]byte("body"))
	resp.SetCompletionCallback(func() { calls++ })
	ReleaseResponse(resp)
	if calls != 1 {
		t.Fatalf("callback called %d times after ReleaseResponse, want 1", calls)
	}
}

func TestResponseCompletionCallbackCopyTo(t *testing.T) {
	t.Parallel()

	var src, dst Response
	var srcCalls, dstCalls int
	src.SetBodyRaw([]byte("body"))
	src.SetCompletionCallback(func() { srcCalls++ })
	dst.SetCompletionCallback(func() { dstCalls++ })

	// CopyTo replaces the destination, so the destination's callback runs.
	src.CopyTo(&dst)
	if dstCalls != 1 {
		t.Fatalf("destination callback called %d times by CopyTo, want 1", dstCalls)
	}
	if string(dst.Body()) != "body" {
		t.Fatalf("unexpected body %q", dst.Body())
	}

	// The source's callback isn't copied.
	dst.Reset()
	if srcCalls != 0 {
		t.Fatalf("source callback called %d times by the destination's Reset", srcCalls)
	}
	src.Reset()
	if srcCalls != 1 {
		t.Fatalf("source callback called %d times, want 1", srcCalls)
	}
}

func TestServerCompletionCallbackAfterWrite(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			n, err := strconv.Atoi(string(ctx.QueryArgs().Peek("n")))
			if err != nil {
				ctx.Error(err.Error(), StatusBadRequest)
				return
			}
			body := bytes.Repeat([]byte("x"), n)
			ctx.Response.SetBodyRaw(body)
			ctx.Response.SetCompletionCallback(func() {
				// Overwrite the buffer as a caller reusing it would. If the
				// server still had to send it, the client would see this.
				for i := range body {
					body[i] = 'z'
				}
				calls.Add(1)
			})
		},
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.Serve(ln) }()
	defer func() {
		if err := s.Shutdown(); err != nil {
			t.Error(err)
		}
		if err := <-serveErr; err != nil {
			t.Error(err)
		}
	}()

	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// Below and above the write buffer size, pipelined so that a response can
	// still be buffered when the server moves on to the next request.
	sizes := []int{10, 100, 64 * 1024, 10, 1 << 20, 1}
	var reqs bytes.Buffer
	for _, n := range sizes {
		fmt.Fprintf(&reqs, "GET /?n=%d HTTP/1.1\r\nHost: example.com\r\n\r\n", n)
	}
	if _, err := c.Write(reqs.Bytes()); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(c)
	var resp Response
	for _, n := range sizes {
		if err := resp.Read(br); err != nil {
			t.Fatalf("size %d: %v", n, err)
		}
		if resp.StatusCode() != StatusOK {
			t.Fatalf("size %d: unexpected status %d", n, resp.StatusCode())
		}
		if want := bytes.Repeat([]byte("x"), n); !bytes.Equal(resp.Body(), want) {
			t.Fatalf("size %d: body changed by the callback before it was sent", n)
		}
	}

	// The callback of the last response runs once the server has written it,
	// which may be just after the client has read it.
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() != int32(len(sizes)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := calls.Load(); got != int32(len(sizes)) {
		t.Fatalf("callback called %d times, want %d", got, len(sizes))
	}
}

type failingWriteConn struct {
	readWriter
}

func (c *failingWriteConn) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestServerCompletionCallbackWriteError(t *testing.T) {
	t.Parallel()

	var calls int
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Response.SetBodyRaw([]byte("body"))
			ctx.Response.SetCompletionCallback(func() { calls++ })
		},
	}

	rw := &failingWriteConn{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if err := s.ServeConn(rw); err == nil {
		t.Fatal("expected a write error")
	}
	if calls != 1 {
		t.Fatalf("callback called %d times, want 1", calls)
	}
}

func TestServerCompletionCallbackError(t *testing.T) {
	t.Parallel()

	var calls int
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			ctx.Response.SetBodyRaw([]byte("body"))
			ctx.Response.SetCompletionCallback(func() { calls++ })
			// Error replaces the response, so the raw body is dropped here.
			ctx.Error("failed", StatusInternalServerError)
			if calls != 1 {
				t.Errorf("callback called %d times by Error, want 1", calls)
			}
		},
	}

	rw := &readWriter{}
	rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if err := s.ServeConn(rw); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("callback called %d times, want 1", calls)
	}
	if !bytes.Contains(rw.w.Bytes(), []byte("failed")) {
		t.Fatalf("unexpected response %q", rw.w.Bytes())
	}
}
