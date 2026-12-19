package websocket

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
)

var benchSizes = []int{64, 4 << 10, 64 << 10, 1 << 20}

func benchServer(b *testing.B, h func(*Conn)) string {
	return startServerWith(b, nil, h, func(*fasthttp.Server) {}).addr
}

// BenchmarkEcho sends a message to an echoing fasthttp server over loopback
// TCP and reads it back.
func BenchmarkEcho(b *testing.B) {
	for _, n := range benchSizes {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			c, err := Dial(b.Context(), "ws://"+benchServer(b, echo)+"/", nil)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = c.CloseNow() }()
			msg := make([]byte, n)
			ctx := context.Background()
			b.SetBytes(int64(n))
			b.ReportAllocs()
			for b.Loop() {
				if err := c.Write(ctx, MessageBinary, msg); err != nil {
					b.Fatal(err)
				}
				if _, _, err := c.Read(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkEchoDeflate echoes compressible messages with permessage-deflate.
func BenchmarkEchoDeflate(b *testing.B) {
	for _, mode := range []CompressionMode{CompressionNoContextTakeover, CompressionContextTakeover} {
		for _, n := range []int{512, 4 << 10, 64 << 10} {
			b.Run(map[CompressionMode]string{CompressionNoContextTakeover: "nocontext", CompressionContextTakeover: "context"}[mode]+"/"+strconv.Itoa(n), func(b *testing.B) {
				addr := startServerWith(b, &AcceptOptions{CompressionMode: mode}, echo, func(*fasthttp.Server) {}).addr
				c, err := Dial(b.Context(), "ws://"+addr+"/", &DialOptions{CompressionMode: mode})
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = c.CloseNow() }()
				pattern := []byte("{\"event\":\"tick\",\"price\":12345} ")
				msg := bytes.Repeat(pattern, n/len(pattern)+1)[:n]
				ctx := context.Background()
				b.SetBytes(int64(len(msg)))
				b.ReportAllocs()
				for b.Loop() {
					if err := c.Write(ctx, MessageText, msg); err != nil {
						b.Fatal(err)
					}
					if _, _, err := c.Read(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkEchoMixed alternates small and large messages on one connection,
// which a pool calibrated on the common size would penalize.
func BenchmarkEchoMixed(b *testing.B) {
	c, err := Dial(b.Context(), "ws://"+benchServer(b, echo)+"/", nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	small, large := make([]byte, 64), make([]byte, 64<<10)
	ctx := context.Background()
	b.SetBytes(int64(len(small) + len(large)))
	b.ReportAllocs()
	for b.Loop() {
		for _, msg := range [][]byte{small, large} {
			if err := c.Write(ctx, MessageBinary, msg); err != nil {
				b.Fatal(err)
			}
			if _, _, err := c.Read(ctx); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkWrite measures Write over loopback TCP to a peer that discards,
// from the server (unmasked) and the client (masked) side.
func BenchmarkWrite(b *testing.B) {
	for _, client := range []bool{false, true} {
		for _, n := range benchSizes {
			b.Run(map[bool]string{false: "server", true: "client"}[client]+"/"+strconv.Itoa(n), func(b *testing.B) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					b.Fatal(err)
				}
				defer ln.Close()
				go func() {
					peer, err := ln.Accept()
					if err == nil {
						_, _ = io.Copy(io.Discard, peer)
					}
				}()
				nc, err := net.Dial("tcp", ln.Addr().String())
				if err != nil {
					b.Fatal(err)
				}
				c := newConn(nc, nc, client, "", connConfig{})
				defer func() { _ = c.CloseNow() }()
				msg := make([]byte, n)
				ctx := context.Background()
				b.SetBytes(int64(n))
				b.ReportAllocs()
				for b.Loop() {
					if err := c.Write(ctx, MessageBinary, msg); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkWriteDeflate compresses messages for a peer that discards them.
// Noise does not compress; past the pool its output has no pooled buffer.
func BenchmarkWriteDeflate(b *testing.B) {
	for _, kind := range []string{"text", "noise"} {
		for _, n := range []int{64 << 10, 1 << 20, maxPooled + maxPooled/4} {
			b.Run(kind+"/"+strconv.Itoa(n), func(b *testing.B) {
				pattern := []byte("{\"event\":\"tick\",\"price\":12345} ")
				msg := bytes.Repeat(pattern, n/len(pattern)+1)[:n]
				if kind == "noise" {
					noise(msg)
				}
				nc := &fuzzConn{}
				c := newConn(nc, nc, false, "", connConfig{deflate: newDeflateConfig(true, true, 0, 0)})
				ctx := context.Background()
				b.SetBytes(int64(n))
				b.ReportAllocs()
				for b.Loop() {
					if err := c.Write(ctx, MessageBinary, msg); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// noise fills p with bytes that do not compress.
func noise(p []byte) {
	x := uint64(88172645463325252)
	for i := range p {
		if i%8 == 0 {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
		}
		p[i] = byte(x >> (i % 8 * 8))
	}
}

// repeatReader serves the same bytes over and over.
type repeatReader struct {
	b   []byte
	off int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	n := copy(p, r.b[r.off:])
	if r.off += n; r.off == len(r.b) {
		r.off = 0
	}
	return n, nil
}

// nopConn is a net.Conn whose deadlines do nothing; the data comes from
// elsewhere.
type nopConn struct{ net.Conn }

func (nopConn) SetDeadline(time.Time) error      { return nil }
func (nopConn) SetReadDeadline(time.Time) error  { return nil }
func (nopConn) SetWriteDeadline(time.Time) error { return nil }

// BenchmarkRead parses masked frames from memory, which isolates the frame
// path from the network.
func BenchmarkRead(b *testing.B) {
	for _, n := range benchSizes {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			frame := appendFrame(nil, opBinary, true, true, make([]byte, n))
			c := newConn(nopConn{}, &repeatReader{b: frame}, false, "", connConfig{})
			ctx := context.Background()
			b.SetBytes(int64(n))
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := c.Read(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkReadPing reads a message after a ping, without and with the ping
// and pong callbacks set.
func BenchmarkReadPing(b *testing.B) {
	frames := appendFrame(nil, opPing, true, true, []byte("ping"))
	frames = appendFrame(frames, opText, true, true, []byte("m"))
	nop := func(context.Context, []byte) {}
	for _, bc := range []struct {
		name string
		cfg  connConfig
	}{{"nil", connConfig{}}, {"callbacks", connConfig{onPing: nop, onPong: nop}}} {
		b.Run(bc.name, func(b *testing.B) {
			c := newConn(&fuzzConn{}, &repeatReader{b: frames}, false, "", bc.cfg)
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := c.Read(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkMask(b *testing.B) {
	for _, n := range []int{64, 4 << 10, 64 << 10} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			buf := make([]byte, n)
			b.SetBytes(int64(n))
			for b.Loop() {
				maskBytes([4]byte{1, 2, 3, 4}, 0, buf)
			}
		})
	}
}
