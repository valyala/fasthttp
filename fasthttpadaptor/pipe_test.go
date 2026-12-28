package fasthttpadaptor

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/valyala/fasthttp"
)

// A handler that has flushed can write and then wait for the client to react:
// all it wrote arrives without another Flush.
func TestHandlerWritesAfterFlushArrive(t *testing.T) {
	t.Parallel()

	// Every character is a write, and every dot a Flush.
	for _, before := range []string{"", "a.b.c.", "a1;.b2;."} {
		for _, writes := range []struct{ count, size int }{
			{1, 10}, {2, 10}, {3, 10}, {100, 10}, {10, 10_000}, {2, bufferSize}, {3, bufferSize - 1},
		} {
			t.Run(fmt.Sprintf("%d of %d bytes after %q", writes.count, writes.size, before), func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					pieces := make([]string, writes.count)
					for i := range pieces {
						pieces[i] = strings.Repeat(string(rune('0'+i)), writes.size)
					}
					want := strings.ReplaceAll(before, ".", "") + strings.Join(pieces, "")

					reacted := make(chan struct{})
					s := &fasthttp.Server{NoDefaultDate: true, Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						_ = http.NewResponseController(w).Flush()
						for _, c := range before {
							if c == '.' {
								_ = http.NewResponseController(w).Flush()
							} else {
								_, _ = io.WriteString(w, string(c))
							}
						}
						time.Sleep(time.Millisecond) // until nothing of these is left to do
						for _, piece := range pieces {
							_, _ = io.WriteString(w, piece)
						}
						<-reacted
					})}
					client, server := net.Pipe()
					served := make(chan struct{})
					go func() {
						defer close(served)
						_ = s.ServeConn(server)
					}()
					if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
					// The clock of the test goes on only when nothing else can.
					_ = client.SetReadDeadline(time.Now().Add(time.Second))
					resp, err := http.ReadResponse(bufio.NewReader(client), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					got := make([]byte, len(want))
					if n, err := io.ReadFull(resp.Body, got); err != nil || string(got) != want {
						t.Errorf("the client got %d of %d bytes (%v) while the handler waits for it: %.40q", n, len(want), err, got[:n])
					}
					close(reacted)
					_ = client.Close()
					<-served
				})
			})
		}
	}
}

// gatherOnly has p gather the first write, too, and leave the buffer to the
// Flush, so that a test need not race with the goroutine.
func gatherOnly(p *pipeWriter) {
	p.several, p.delivering = true, true
}

// The first write after a Flush is gathered only if the event before was
// written in several.
func TestPipeWriterGathers(t *testing.T) {
	t.Parallel()

	r, p := newPipe()
	p.delivering = true // nothing but a Flush empties the buffer
	go func() { _, _ = io.Copy(io.Discard, r) }()
	write := func(gathered bool) {
		t.Helper()
		if _, err := p.Write([]byte("event")); err != nil {
			t.Fatal(err)
		}
		if got := p.buf != nil; got != gathered {
			t.Errorf("write %d was gathered: %v, want %v", p.writes, got, gathered)
		}
	}
	write(false)
	p.Flush()
	write(false)
	write(true)
	p.Flush()
	p.Flush() // without a write in between, this changes nothing
	write(true)
	p.Flush()
	write(false)
	_ = p.Close()
}

// An empty write, as from fmt.Fprintf(w, "%s", ""), must not count toward
// gathering the writes after a Flush, nor allocate a buffer for them.
func TestPipeWriterEmptyWriteDoesNotGather(t *testing.T) {
	t.Parallel()

	for _, afterSingle := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			r, p := newPipe()
			p.delivering = true // nothing but a Flush empties the buffer
			copied := make(chan struct{})
			go func() {
				defer close(copied)
				_, _ = io.Copy(io.Discard, r)
			}()
			if _, err := p.Write([]byte("first")); err != nil {
				t.Fatal(err)
			}
			_ = p.Flush()
			if !afterSingle {
				if _, err := p.Write([]byte("batched1")); err != nil {
					t.Fatal(err)
				}
				if _, err := p.Write([]byte("batched2")); err != nil {
					t.Fatal(err)
				}
				_ = p.Flush() // several writes before this Flush
			}
			writes, several := p.writes, p.several
			for _, empty := range [][]byte{nil, {}} {
				if n, err := p.Write(empty); n != 0 || err != nil {
					t.Errorf("Write(%v) = (%d, %v), want (0, nil)", empty, n, err)
				}
			}
			if p.writes != writes || p.several != several || p.buf != nil {
				t.Errorf("empty writes changed the stream state to writes=%d several=%v buffered=%v, want writes=%d several=%v unbuffered",
					p.writes, p.several, p.buf != nil, writes, several)
			}
			if _, err := p.Write([]byte("next")); err != nil {
				t.Fatal(err)
			}
			if got := p.buf != nil; got != !afterSingle {
				t.Errorf("write after empty writes was gathered: %v, want %v", got, !afterSingle)
			}
			_ = p.Close()
			<-copied
			_ = r.Close()
		})
	}
}

// Like net/http, an empty write returns without writing to the pipe, so it
// neither waits for the server to read nor reaches a closed pipe's reader.
func TestPipeWriterEmptyWriteDoesNotTouchPipe(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r, p := newPipe()
		written := make(chan error, 1)
		go func() {
			_, err := p.Write(nil)
			written <- err
		}()
		synctest.Wait()
		select {
		case err := <-written:
			if err != nil {
				t.Errorf("Write(nil) = %v, want nil", err)
			}
		default:
			t.Error("Write(nil) waited for the server to read")
		}
		_ = r.Close()
		_ = p.Close()
		if n, err := p.Write(nil); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Write(nil) after close = (%d, %v), want (0, io.ErrClosedPipe)", n, err)
		}
	})
}

// What was written before the end is read before it, and nothing after it.
func TestPipeWriterClose(t *testing.T) {
	t.Parallel()

	for _, end := range []error{nil, io.ErrUnexpectedEOF} {
		r, p := newPipe()
		gatherOnly(p)
		if _, err := p.Write([]byte("the end")); err != nil {
			t.Fatal(err)
		}
		go func() {
			_ = p.CloseWithError(end)
			_ = p.Close() // the first end stays
		}()
		got, err := io.ReadAll(r)
		if string(got) != "the end" || !errors.Is(err, end) {
			t.Errorf("read %q, %v, want %q, %v", got, err, "the end", end)
		}
		if n, err := p.Write([]byte("late")); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Write after the end = (%d, %v), want io.ErrClosedPipe", n, err)
		}
		p.Flush()
		if p.buf != nil {
			t.Error("the stream keeps a buffer after its end")
		}
	}
}

// When the server stops reading, as it does once the client is gone, a write
// that waits for it ends, and every write from then on fails.
func TestPipeWriterServerIsDone(t *testing.T) {
	t.Parallel()

	for _, size := range []int{1000, 2 * bufferSize} {
		synctest.Test(t, func(t *testing.T) {
			r, p := newPipe()
			gatherOnly(p)
			for range bufferSize / size {
				if _, err := p.Write(make([]byte, size)); err != nil {
					t.Fatalf("there was room for %d bytes: %v", size, err)
				}
			}
			written := make(chan error, 1)
			go func() {
				_, err := p.Write(make([]byte, size))
				written <- err
			}()
			synctest.Wait()
			select {
			case err := <-written:
				t.Fatalf("a write of %d bytes did not wait for the server: %v", size, err)
			default:
			}
			_ = r.Close()
			if err := <-written; !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("Write = %v, want io.ErrClosedPipe", err)
			}
			if n, err := p.Write([]byte("late")); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("the next Write = (%d, %v), want io.ErrClosedPipe", n, err)
			}
		})
	}
}

// When the server gives up in the middle of the last write, the Flush after it
// fails, whether that hands the write over or the goroutine has done so before.
func TestHandlerFlushReportsFailedWrite(t *testing.T) {
	t.Parallel()

	for _, wait := range []time.Duration{0, time.Second} {
		synctest.Test(t, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			done := make(chan struct{})
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				defer close(done)
				rc := http.NewResponseController(w)
				if err := rc.Flush(); err != nil {
					t.Errorf("Flush = %v while the server reads", err)
				}
				_, _ = io.WriteString(w, "A")
				_, _ = io.WriteString(w, "1234567890")
				time.Sleep(wait) // for the goroutine to go first
				if err := rc.Flush(); !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("Flush after %v = %v, want io.ErrClosedPipe", wait, err)
				}
			})(&ctx)
			if _, err := io.ReadFull(ctx.Response.BodyStream(), make([]byte, len("A1"))); err != nil {
				t.Fatal(err)
			}
			_ = ctx.Response.CloseBodyStream()
			<-done
		})
	}
}

// The server reads as much at once as there is, up to bufferSize, but waits for
// the next event with a small buffer, whatever the size of the last one, and
// the stream keeps none of its own meanwhile.
func TestHandlerStreamChunks(t *testing.T) {
	t.Parallel()

	const small, large = smallBufferSize, bufferSize
	// The first event is written before the first Flush, and there at once.
	for event, chunks := range map[int][]int{
		0:         nil,
		1:         {1, 1},
		small:     {small, small},
		2 * small: {2 * small, small, small},
		3 * large: {large, large, large, small, large, large, large - small},
	} {
		synctest.Test(t, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				rc := http.NewResponseController(w)
				for _, size := range []int{event, event, large} {
					_, _ = w.Write(make([]byte, size))
					_ = rc.Flush()
					synctest.Wait() // until the server waits for more
					if w, _ := w.(*writer); w.bufPool != nil || w.pw.buf != nil {
						t.Errorf("the stream keeps a buffer after an event of %d bytes", size)
					}
				}
			})(&ctx)
			var got []int
			if err := ctx.Response.BodyWriteTo(writerFunc(func(p []byte) (int, error) {
				got = append(got, len(p))
				return len(p), nil
			})); err != nil {
				t.Fatal(err)
			}
			if want := slices.Concat(chunks, []int{small, large - small}); !slices.Equal(got, want) {
				t.Errorf("events of %d, %d and %d bytes were sent in chunks of %v, want %v", event, event, large, got, want)
			}
		})
	}
}

// WriteTo ends with an error if the destination did not take everything, or if
// the handler did not return.
func TestStreamBodyWriteToError(t *testing.T) {
	t.Parallel()

	gone := errors.New("the client is gone")
	for name, tc := range map[string]struct {
		dst  writerFunc
		n    int64
		want error
	}{
		"write error": {func([]byte) (int, error) { return 1, gone }, 1, gone},
		"end of file": {func([]byte) (int, error) { return 0, io.EOF }, 0, io.EOF},
		"short write": {func(p []byte) (int, error) { return len(p) - 1, nil }, 4, io.ErrShortWrite},
		"panic":       {func(p []byte) (int, error) { return len(p), nil }, 5, io.ErrUnexpectedEOF},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := acquireWriter(&fasthttp.RequestCtx{})
			w.pr, w.pw = newPipe()
			b := &streamBody{w: w}
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				_, _ = w.pw.Write([]byte("event"))
				_ = w.pw.CloseWithError(io.ErrUnexpectedEOF)
			}()
			if n, err := b.WriteTo(tc.dst); n != tc.n || !errors.Is(err, tc.want) {
				t.Errorf("WriteTo = (%d, %v), want (%d, %v)", n, err, tc.n, tc.want)
			}
			_ = b.Close()
			<-ended
		})
	}
}

// A handler that flushes its events gets at most one ahead of a client that
// stopped reading. So it notices when the server gives up on the connection,
// although it moves the write deadline along with every event.
func TestHandlerFlushNoticesStalledClient(t *testing.T) {
	t.Parallel()

	for _, pieces := range []int{1, 3} {
		synctest.Test(t, func(t *testing.T) {
			const (
				timeout  = 200 * time.Millisecond
				interval = 20 * time.Millisecond
				read     = 2 // events, before the client stops
			)
			var flushed atomic.Int32
			failed := make(chan struct{})
			s := &fasthttp.Server{NoDefaultDate: true, Logger: &logRecorder{}, Handler: NewFastHTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				rc := http.NewResponseController(w)
				_ = http.NewResponseController(w).Flush()
				for {
					// This fails, too, once the server has given up.
					_ = rc.SetWriteDeadline(time.Now().Add(timeout))
					for range pieces {
						if _, err := io.WriteString(w, "piece;"); err != nil {
							close(failed)
							return
						}
					}
					_ = http.NewResponseController(w).Flush()
					flushed.Add(1)
					time.Sleep(interval)
				}
			})}
			client, server := net.Pipe()
			served := make(chan struct{})
			go func() {
				defer close(served)
				_ = s.ServeConn(server) // its error is the deadline of the connection
			}()
			if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(client), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if _, err := io.ReadFull(resp.Body, make([]byte, read*pieces*len("piece;"))); err != nil {
				t.Fatal(err)
			}
			stalled := time.Now()
			time.Sleep(timeout / 2)
			if n := flushed.Load(); n > read+1 {
				t.Errorf("%d events of %d writes were flushed while the client has read %d", n, pieces, read)
			}
			<-failed
			// The deadline is moved for the event that the server takes and for the
			// one that waits for the server, and the write of the next one fails.
			if elapsed, limit := time.Since(stalled), timeout+3*interval; elapsed > limit {
				t.Errorf("the handler that flushes %d writes noticed after %v, want at most %v", pieces, elapsed, limit)
			}
			_ = client.Close()
			<-served
		})
	}
}
