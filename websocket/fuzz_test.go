package websocket

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"slices"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/valyala/fasthttp"
)

// fuzzConn feeds the fuzz input to a Conn and optionally records writes.
type fuzzConn struct {
	nopConn

	r *bytes.Reader
	w *bytes.Buffer
}

func (c *fuzzConn) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *fuzzConn) Write(p []byte) (int, error) {
	if c.w != nil {
		return c.w.Write(p)
	}
	return len(p), nil
}
func (c *fuzzConn) Close() error { return nil }

func FuzzFrames(f *testing.F) {
	f.Add(appendFrame(nil, opText, true, true, []byte("hello")), false)
	f.Add(appendFrame(appendFrame(nil, opBinary, false, true, []byte{1}), opContinuation, true, true, []byte{2}), false)
	f.Add(appendFrame(appendFrame(nil, opPing, true, true, []byte("p")), opText, true, true, []byte("after ping")), false)
	f.Add(appendFrame(nil, opClose, true, true, []byte{3, 0xe8}), false)
	f.Add(appendFrame(nil, opText, true, false, []byte("unmasked for a client")), true)
	f.Add([]byte{0x80 | opText, 0x80 | 127, 0x80, 0, 0, 0, 0, 0, 0, 0}, false)
	f.Add(appendFrame(nil, opText|rsv1, true, true, []byte{0xf2, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0x00}), false)
	f.Add(appendFrame(appendFrame(nil, opBinary|rsv1, false, true, []byte{0xf2, 0x48}), opContinuation, true, true, []byte{0xcd, 0xc9, 0xc9, 0x07, 0x00}), false)
	f.Add(appendFrame(appendFrame(nil, opPong, true, true, nil), opPing, true, true, bytes.Repeat([]byte("p"), maxControlPayload)), false)
	// A message that grows a decompressor's window, then one that is both invalid
	// and cut off after more than a fresh window holds.
	deflated := func(p []byte) []byte {
		var wire bytes.Buffer
		c := newConn(&fuzzConn{w: &wire}, nil, true, "", connConfig{deflate: newDeflateConfig(false, false, 0, 1)})
		defer func() { _ = c.CloseNow() }()
		if err := c.Write(context.Background(), MessageText, p); err != nil {
			f.Fatal(err)
		}
		return wire.Bytes()
	}
	f.Add(deflated(bytes.Repeat([]byte("a"), 40000)), false)
	cutOff := deflated(bytes.Repeat([]byte{0xff}, 40000))
	cutOff[0] &^= 0x80 // The final fragment never comes.
	f.Add(cutOff, false)
	f.Fuzz(func(t *testing.T, data []byte, client bool) {
		read := func(cfg connConfig) (messages [][]byte, written string, err error) {
			// A pooled decompressor that has grown its window returns output later
			// than a new one, which decides whether invalid data or the end of the
			// input is noticed first. Start every read without one. Getting until
			// the pool is empty isn't enough: Get can't see other Ps' private slots.
			flateReaders = sync.Pool{}
			cfg.maxMessageSize = 1 << 16
			cfg.deflate = newDeflateConfig(true, true, 0, 0)
			fc := &fuzzConn{r: bytes.NewReader(data), w: &bytes.Buffer{}}
			c := newConn(fc, fc, client, "", cfg)
			defer func() { _ = c.CloseNow() }()
			for {
				_, p, err := c.Read(context.Background())
				if err != nil {
					return messages, fc.w.String(), err
				}
				messages = append(messages, bytes.Clone(p))
			}
		}
		messages, written, err := read(connConfig{})
		// The callbacks only observe: they must not change what is read,
		// answered or reported.
		pings := 0
		observe := func(_ context.Context, p []byte) {
			if len(p) > maxControlPayload || cap(p) != len(p) {
				t.Fatalf("control payload has length %d and capacity %d", len(p), cap(p))
			}
		}
		gotMessages, gotWritten, gotErr := read(connConfig{
			onPing: func(ctx context.Context, p []byte) { pings++; observe(ctx, p) },
			onPong: observe,
		})
		if !slices.EqualFunc(messages, gotMessages, bytes.Equal) || err.Error() != gotErr.Error() {
			t.Fatalf("callbacks changed reading: %q, %v; without %q, %v", gotMessages, gotErr, messages, err)
		}
		// A client masks its frames with random keys.
		if len(written) != len(gotWritten) || !client && written != gotWritten {
			t.Fatalf("callbacks changed the replies: %q, without %q", gotWritten, written)
		}
		if pings > len(gotWritten)/2 {
			t.Fatalf("%d pings reported, but only %d bytes of replies", pings, len(gotWritten))
		}
	})
}

func FuzzUTF8State(f *testing.F) {
	f.Add([]byte("héllo"), uint8(2))
	f.Add([]byte{0xe2, 0x82, 0xac}, uint8(1))
	f.Fuzz(func(t *testing.T, data []byte, chunk uint8) {
		size := int(chunk%7) + 1
		var s utf8State
		ok := true
		for i := 0; i < len(data) && ok; i += size {
			ok = s.feed(data[i:min(i+size, len(data))])
		}
		if got, want := ok && s.done(), utf8.Valid(data); got != want {
			t.Fatalf("%v chunk %d: got %v, want %v", data, size, got, want)
		}
	})
}

func FuzzWebSocketRoundTrip(f *testing.F) {
	for mode := range uint8(8) {
		f.Add(bytes.Repeat([]byte("héllo"), writeChunkSize/6+1), mode, uint16(3))
	}
	f.Add([]byte{}, uint8(0), uint16(0))
	f.Add([]byte{0xff}, uint8(1), uint16(1))
	large := make([]byte, 1<<16)
	noise(large)
	f.Add(large, uint8(7), uint16(32768))
	f.Fuzz(func(t *testing.T, data []byte, mode uint8, split uint16) {
		if len(data) > 1<<16 {
			return
		}
		client := mode&1 != 0
		// Both compressed and decoded sizes count. Incompressible data can grow.
		var cfg connConfig
		if mode&2 != 0 {
			takeover := mode&4 != 0
			cfg.deflate = newDeflateConfig(takeover, takeover, 0, 1)
		}
		var wire bytes.Buffer
		out := newConn(&fuzzConn{w: &wire}, nil, client, "", cfg)
		defer func() { _ = out.CloseNow() }()
		in := newConn(&fuzzConn{}, &wire, !client, "", cfg)
		defer func() { _ = in.CloseNow() }()
		ctx := context.Background()
		typ := MessageBinary
		if utf8.Valid(data) {
			typ = MessageText
		}
		// Use the same connection for both messages to exercise context takeover.
		if err := out.Write(ctx, typ, data); err != nil {
			t.Fatal(err)
		}
		got, p, err := in.Read(ctx)
		if err != nil || got != typ || !bytes.Equal(p, data) {
			t.Fatalf("Read: type=%v size=%d err=%v", got, len(p), err)
		}
		w, err := out.Writer(ctx, typ)
		if err != nil {
			t.Fatal(err)
		}
		n := int(split) % (len(data) + 1)
		for _, part := range [][]byte{data[:n], data[n:]} {
			if written, err := w.Write(part); err != nil || written != len(part) {
				t.Fatalf("Write: n=%d err=%v", written, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		got, r, err := in.Reader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		p, err = io.ReadAll(io.LimitReader(r, int64(len(data))+1))
		if err != nil || got != typ || !bytes.Equal(p, data) || wire.Len() != 0 {
			t.Fatalf("Reader: type=%v size=%d remaining=%d err=%v", got, len(p), wire.Len(), err)
		}

		// A message that is cut off fails, and yields nothing that wasn't sent.
		if err := out.Write(ctx, typ, data); err != nil {
			t.Fatal(err)
		}
		wire.Truncate(int(split) % wire.Len())
		if _, r, err = in.Reader(ctx); err != nil {
			return
		}
		if p, err = io.ReadAll(r); err == nil || !bytes.HasPrefix(data, p) {
			t.Fatalf("truncated message: size=%d of %d err=%v", len(p), len(data), err)
		}
	})
}

func FuzzWebSocketHandshake(f *testing.F) {
	for _, ext := range []string{"", deflateOffer(CompressionContextTakeover), deflateOffer(CompressionNoContextTakeover), "permessage-deflate; server_max_window_bits=12", "other, permessage-deflate", ";"} {
		f.Add("chat", ext)
	}
	f.Fuzz(func(t *testing.T, data, ext string) {
		if len(data)+len(ext) > 1024 {
			return
		}
		var ctx fasthttp.RequestCtx
		defer ctx.Request.Reset()
		defer ctx.Response.Reset()
		h := &ctx.Request.Header
		h.SetHost("example.org")
		h.Set("Connection", "keep-alive, Upgrade")
		h.Set("Upgrade", "websocket")
		h.Set("Sec-WebSocket-Version", "13")
		h.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		protocol := "chat-" + base64.RawURLEncoding.EncodeToString([]byte(data))
		h.Set("Sec-WebSocket-Protocol", "fallback, "+protocol)
		if ext != "" {
			h.Set("Sec-WebSocket-Extensions", ext)
		}
		opts := AcceptOptions{Subprotocols: []string{protocol, "fallback"}, CompressionMode: CompressionContextTakeover}
		if err := Accept(&ctx, &opts, func(*Conn) {}); err != nil {
			if ext == "" || ext == deflateOffer(opts.CompressionMode) || ctx.Response.StatusCode() != fasthttp.StatusBadRequest || ctx.Hijacked() {
				t.Fatal(err)
			}
			return
		}
		resp := &ctx.Response.Header
		if !ctx.Hijacked() || resp.StatusCode() != fasthttp.StatusSwitchingProtocols ||
			string(resp.Peek("Sec-WebSocket-Accept")) != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" || string(resp.Peek("Sec-WebSocket-Protocol")) != protocol {
			t.Fatalf("unexpected handshake %q", resp.Header())
		}
		selected := resp.PeekAll("Sec-WebSocket-Extensions")
		cfg, err := acceptDeflate(opts.CompressionMode, 0, selected)
		if err != nil || ext == "" && cfg.enabled || ext == deflateOffer(opts.CompressionMode) && !cfg.enabled {
			t.Fatalf("offer %q, response %q: %v", ext, selected, err)
		}
	})
}
