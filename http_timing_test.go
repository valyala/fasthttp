package fasthttp

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/valyala/bytebufferpool"
)

func BenchmarkBodyUncompressedWithLimitStream(b *testing.B) {
	type message interface {
		SetBodyStream(bodyStream io.Reader, bodySize int)
		BodyUncompressedWithLimit(maxBodySize int) ([]byte, error)
		bodyBuffer() *bytebufferpool.ByteBuffer
	}
	const limit = 1 << 20
	for _, mc := range []struct {
		name string
		m    message
	}{
		{"request", &Request{keepBodyBuffer: true}},
		{"response", &Response{keepBodyBuffer: true}},
	} {
		for _, reader := range []string{"bytes", "plain", "embedded", "nopcloser"} {
			for _, buffer := range []string{"empty", "warm"} {
				for _, size := range []int{1023, 1024, 1025, 4095, 4096, 4097, 64 << 10, limit} {
					b.Run(mc.name+"/"+reader+"/"+buffer+"/"+strconv.Itoa(size), func(b *testing.B) {
						data := make([]byte, size)
						var r bytes.Reader
						var stream io.Reader = &r
						switch reader {
						case "embedded":
							stream = struct{ *bytes.Reader }{&r}
						case "nopcloser":
							stream = io.NopCloser(&r)
						case "plain":
							// Hide Len and WriteTo.
							stream = struct{ io.Reader }{&r}
						}
						mc.m.bodyBuffer().B = make([]byte, 0, size)
						b.SetBytes(int64(size))
						b.ReportAllocs()
						for b.Loop() {
							r.Reset(data)
							mc.m.SetBodyStream(stream, size)
							if buffer == "empty" {
								mc.m.bodyBuffer().B = nil
							}
							body, err := mc.m.BodyUncompressedWithLimit(limit)
							if err != nil || len(body) != size {
								b.Fatalf("got %d bytes and error %v", len(body), err)
							}
						}
					})
				}
			}
		}
	}
}

func BenchmarkRequestWrite(b *testing.B) {
	for _, bc := range []struct {
		name  string
		setup func(req *Request)
	}{
		{"get", func(*Request) {}},
		{"rawBody", func(req *Request) {
			req.Header.SetMethod(MethodPost)
			req.SetBodyString("color=red")
		}},
		{"postArgs", func(req *Request) {
			req.Header.SetMethod(MethodPost)
			req.PostArgs().Set("color", "red")
		}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			var req Request
			req.SetRequestURI("http://example.com/")
			bc.setup(&req)
			w := bufio.NewWriter(io.Discard)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := req.Write(w); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCopyZeroAllocOSFileToBytesBuffer(b *testing.B) {
	r, err := os.Open("./README.md")
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()

	buf := &bytes.Buffer{}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		_, err = copyZeroAlloc(buf, r)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCopyZeroAllocBytesBufferToOSFile(b *testing.B) {
	f, err := os.Open("./README.md")
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()

	buf := &bytes.Buffer{}
	_, err = io.Copy(buf, f)
	if err != nil {
		b.Fatal(err)
	}

	tmp, err := os.CreateTemp(os.TempDir(), "test_*")
	if err != nil {
		b.Fatal(err)
	}
	defer os.Remove(tmp.Name())

	w, err := os.OpenFile(tmp.Name(), os.O_WRONLY, 0o444)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := w.Seek(0, 0)
		if err != nil {
			b.Fatal(err)
		}
		_, err = copyZeroAlloc(w, buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCopyZeroAllocOSFileToStringsBuilder(b *testing.B) {
	r, err := os.Open("./README.md")
	if err != nil {
		b.Fatalf("Failed to open testing file: %v", err)
	}
	defer r.Close()

	w := &strings.Builder{}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.Reset()
		_, err = copyZeroAlloc(w, r)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCopyZeroAllocIOLimitedReaderToOSFile(b *testing.B) {
	f, err := os.Open("./README.md")
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()

	r := io.LimitReader(f, 1024)

	tmp, err := os.CreateTemp(os.TempDir(), "test_*")
	if err != nil {
		b.Fatal(err)
	}
	defer os.Remove(tmp.Name())

	w, err := os.OpenFile(tmp.Name(), os.O_WRONLY, 0o444)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := w.Seek(0, 0)
		if err != nil {
			b.Fatal(err)
		}
		_, err = copyZeroAlloc(w, r)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCopyZeroAllocOSFileToOSFile(b *testing.B) {
	r, err := os.Open("./README.md")
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()

	f, err := os.CreateTemp(os.TempDir(), "test_*")
	if err != nil {
		b.Fatal(err)
	}
	defer os.Remove(f.Name())

	w, err := os.OpenFile(f.Name(), os.O_WRONLY, 0o444)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := w.Seek(0, 0)
		if err != nil {
			b.Fatal(err)
		}
		_, err = copyZeroAlloc(w, r)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCopyZeroAllocOSFileToNetConn(b *testing.B) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}

	addr := ln.Addr().String()
	defer ln.Close()

	done := make(chan struct{})
	defer close(done)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			b.Error(err)
			return
		}
		defer conn.Close()
		for {
			select {
			case <-done:
				return
			default:
				_, err := io.Copy(io.Discard, conn)
				if err != nil {
					b.Error(err)
					return
				}
			}
		}
	}()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()

	file, err := os.Open("./README.md")
	if err != nil {
		b.Fatal(err)
	}
	defer file.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := copyZeroAlloc(conn, file); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCopyZeroAllocNetConnToOSFile(b *testing.B) {
	data, err := os.ReadFile("./README.md")
	if err != nil {
		b.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}

	addr := ln.Addr().String()
	defer ln.Close()

	done := make(chan struct{})
	defer close(done)

	writeDone := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				conn, err := ln.Accept()
				if err != nil {
					b.Error(err)
					return
				}
				_, err = conn.Write(data)
				if err != nil {
					b.Error(err)
				}
				conn.Close()
				writeDone <- struct{}{}
			}
		}
	}()

	tmp, err := os.CreateTemp(os.TempDir(), "test_*")
	if err != nil {
		b.Fatal(err)
	}
	defer os.Remove(tmp.Name())

	file, err := os.OpenFile(tmp.Name(), os.O_WRONLY, 0o444)
	if err != nil {
		b.Fatal(err)
	}
	defer file.Close()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		<-writeDone
		_, err = file.Seek(0, 0)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		_, err = copyZeroAlloc(file, conn)
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		conn, err = net.Dial("tcp", addr)
		if err != nil {
			b.Fatal(err)
		}
	}
}
