package http2

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func FuzzPriority(f *testing.F) {
	for _, seed := range []string{"", "u=0", "u=7, i", "i=?1, u=3", "u=8", "u=-1", "x=extension"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		parsed, err := parsePriority(value)
		if err != nil {
			return
		}
		if parsed.urgency > 7 {
			t.Fatalf("parsed urgency = %d", parsed.urgency)
		}
		canonical := fmt.Sprintf("u=%d, i=?0", parsed.urgency)
		if parsed.incremental {
			canonical = fmt.Sprintf("u=%d, i=?1", parsed.urgency)
		}
		roundTrip, err := parsePriority(canonical)
		if err != nil || roundTrip != parsed {
			t.Fatalf("canonical priority %q round-trip = (%+v, %v), want %+v", canonical, roundTrip, err, parsed)
		}
	})
}

func FuzzHTTP2ContentLength(f *testing.F) {
	for _, seed := range []string{"0", "1", "18446744073709551615", "-1", "+1", "1, 1", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		got, gotErr := parseContentLength(value)
		want, parseErr := strconv.ParseInt(value, 10, 64)
		valid := value != "" && parseErr == nil && want >= 0 && uint64(want) <= uint64(^uint(0)>>1)
		for i := range len(value) {
			valid = valid && value[i] >= '0' && value[i] <= '9'
		}
		if (gotErr == nil) != valid {
			t.Fatalf("parseContentLength(%q) = (%d, %v), valid=%v", value, got, gotErr, valid)
		}
		if valid && got != want {
			t.Fatalf("parseContentLength(%q) = %d, want %d", value, got, want)
		}
	})
}

func FuzzHPACKHeaders(f *testing.F) {
	f.Add([]byte("value"))
	f.Add([]byte{0, 1, 2, 255})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512 {
			data = data[:512]
		}
		value := hex.EncodeToString(data)
		var encoded bytes.Buffer
		encoder := hpack.NewEncoder(&encoded)
		if err := encoder.WriteField(hpack.HeaderField{Name: "x-probe", Value: value}); err != nil {
			t.Fatal(err)
		}
		if err := encoder.WriteField(hpack.HeaderField{Name: ":path", Value: "/after-regular"}); err != nil {
			t.Fatal(err)
		}
		invalidBlock := bytes.Clone(encoded.Bytes())
		encoded.Reset()
		if err := encoder.WriteField(hpack.HeaderField{Name: "x-probe", Value: value}); err != nil {
			t.Fatal(err)
		}
		probeBlock := bytes.Clone(encoded.Bytes())

		codec := newHeaderCodec(defaultHeaderTableSize, 64<<10)
		_, truncated, invalid, err := codec.decodeComplete(invalidBlock, nil)
		if err != nil || truncated || invalid == nil {
			t.Fatalf("invalid block = (truncated=%v, invalid=%v, err=%v)", truncated, invalid, err)
		}
		fields, truncated, invalid, err := codec.decodeComplete(probeBlock, nil)
		if err != nil || truncated || invalid != nil || len(fields) != 1 || fields[0].Value != value {
			t.Fatalf("probe block = (%+v, truncated=%v, invalid=%v, err=%v)", fields, truncated, invalid, err)
		}
	})
}

func FuzzHPACKRequestHeaders(f *testing.F) {
	var encoded bytes.Buffer
	encoder := hpack.NewEncoder(&encoded)
	for _, field := range []hpack.HeaderField{
		{Name: ":method", Value: "GET"},
		{Name: ":scheme", Value: "https"},
		{Name: ":authority", Value: "example.com"},
		{Name: ":path", Value: "/"},
	} {
		if err := encoder.WriteField(field); err != nil {
			f.Fatal(err)
		}
	}
	f.Add(encoded.Bytes())
	protocolContext := testProtocolContext(f)
	f.Fuzz(func(_ *testing.T, block []byte) {
		codec := newHeaderCodec(defaultHeaderTableSize, 64<<10)
		fieldStorage := acquireIncomingHeaderFields()
		fields, truncated, invalid, err := codec.decodeComplete(block, fieldStorage.fields)
		event := incomingFrame{fields: fields, fieldStorage: fieldStorage}
		defer releaseIncomingFrame(&event)
		if err != nil || truncated || invalid != nil {
			return
		}
		ctx := &fasthttp.RequestCtx{}
		_, _ = populateRequest(ctx, fields, protocolContext, true)
	})
}

// FuzzFrameSequence feeds the event loop's frame handling the frames that
// open no stream: SETTINGS, PING, WINDOW_UPDATE, PRIORITY_UPDATE, GOAWAY, and
// RST_STREAM or DATA for streams that aren't there. A server's reader decodes
// HEADERS itself, on another path; FuzzServerConnection covers that one and
// what follows from a request.
func FuzzFrameSequence(f *testing.F) {
	var seed bytes.Buffer
	framer := xhttp2.NewFramer(&seed, nil)
	if err := framer.WriteSettings(); err != nil {
		f.Fatal(err)
	}
	if err := framer.WritePing(false, [8]byte{1, 2, 3}); err != nil {
		f.Fatal(err)
	}
	f.Add(seed.Bytes())
	f.Fuzz(func(t *testing.T, data []byte) {
		framer := xhttp2.NewFramer(io.Discard, bytes.NewReader(data))
		framer.SetMaxReadFrameSize(1 << 20)
		// The constructor path, with a discard framer and no connection
		// goroutines: every field processFrame reaches is initialized.
		config, err := normalizeServerConfig(&fasthttp.Server{}, &ServerConfig{MaxConcurrentStreams: 8})
		if err != nil {
			t.Fatal(err)
		}
		conn := newServerConn(&fasthttp.ProtocolServerContext{}, nil, &config)
		defer conn.cancel(nil)
		conn.framer = xhttp2.NewFramer(io.Discard, nil)
		for range 32 {
			frame, err := framer.ReadFrame()
			if err != nil {
				return
			}
			if _, ok := frame.(*xhttp2.HeadersFrame); ok {
				return
			}
			event := incomingFrameFromWire(frame)
			if err := conn.processFrame(&event); err != nil {
				releaseIncomingFrame(&event)
				return
			}
			if conn.send.window < 0 || conn.send.window > 1<<31-1 {
				t.Fatalf("peer connection window = %d", conn.send.window)
			}
			// RFC 9218, Section 7.1: live hints plus open streams within the
			// limit.
			liveHints := 0
			for streamID := range conn.priorityUpdates {
				if streamID > conn.lastClientStreamID {
					liveHints++
				}
			}
			if liveHints+int(conn.openStreams) > int(conn.config.maxConcurrentStreams) {
				t.Fatalf("prioritized idle streams %d + open streams %d > %d", liveHints, conn.openStreams, conn.config.maxConcurrentStreams)
			}
			releaseIncomingFrame(&event)
		}
	})
}

// FuzzServerConnection feeds a served connection what a client sends after
// its preface. The bytes reach the server's own frame reader and its event
// loop, so request streams open, their handlers run and their responses are
// written, whatever follows. The connection has to end once the client has
// ended its side.
func FuzzServerConnection(f *testing.F) {
	var block bytes.Buffer
	encoder := hpack.NewEncoder(&block)
	headerBlock := func(method string, extra ...hpack.HeaderField) []byte {
		block.Reset()
		fields := append([]hpack.HeaderField{
			{Name: ":method", Value: method},
			{Name: ":scheme", Value: "http"},
			{Name: ":authority", Value: "example.com"},
			{Name: ":path", Value: "/"},
		}, extra...)
		for _, field := range fields {
			if err := encoder.WriteField(field); err != nil {
				f.Fatal(err)
			}
		}
		return bytes.Clone(block.Bytes())
	}
	frames := func(write func(framer *xhttp2.Framer) error) []byte {
		var wire bytes.Buffer
		framer := xhttp2.NewFramer(&wire, nil)
		if err := framer.WriteSettings(); err != nil {
			f.Fatal(err)
		}
		if err := write(framer); err != nil {
			f.Fatal(err)
		}
		return wire.Bytes()
	}
	// The seed whose request has to reach the handler: what shows that the
	// target opens streams.
	get := frames(func(framer *xhttp2.Framer) error {
		return framer.WriteHeaders(xhttp2.HeadersFrameParam{
			StreamID: 1, BlockFragment: headerBlock(fasthttp.MethodGet), EndStream: true, EndHeaders: true,
		})
	})
	f.Add(get)
	encoder = hpack.NewEncoder(&block)
	f.Add(frames(func(framer *xhttp2.Framer) error {
		post := headerBlock(fasthttp.MethodPost, hpack.HeaderField{Name: "content-length", Value: "5"})
		if err := framer.WriteHeaders(xhttp2.HeadersFrameParam{StreamID: 1, BlockFragment: post[:4]}); err != nil {
			return err
		}
		if err := framer.WriteContinuation(1, true, post[4:]); err != nil {
			return err
		}
		if err := framer.WriteData(1, false, []byte("he")); err != nil {
			return err
		}
		if err := framer.WriteWindowUpdate(1, 1<<16); err != nil {
			return err
		}
		if err := framer.WriteData(1, true, []byte("llo")); err != nil {
			return err
		}
		return framer.WriteRSTStream(3, xhttp2.ErrCodeCancel)
	}))

	var handled atomic.Int64
	testServer := newTestServer(f, &fasthttp.Server{
		StreamRequestBody: true,
		Logger:            log.New(io.Discard, "", 0),
		Handler: func(ctx *fasthttp.RequestCtx) {
			handled.Add(1)
			ctx.SetBody(ctx.PostBody())
		},
	}, ServerConfig{MaxConcurrentStreams: 8, EnablePush: true, EnableExtendedConnect: true})
	addr := testServer.listener.Addr().String()

	f.Fuzz(func(t *testing.T, data []byte) {
		before := handled.Load()
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Skip(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		ended := make(chan error, 1)
		go func() {
			_, err := io.Copy(io.Discard, conn)
			ended <- err
		}()
		// A server that closes on what it read may refuse the rest.
		if _, err := conn.Write(append([]byte(clientPreface), data...)); err == nil {
			_ = conn.(*net.TCPConn).CloseWrite() //nolint:forcetypeassert
		}
		if err := <-ended; isTimeout(err) {
			t.Fatal("the connection wasn't closed after the client had ended its side")
		}
		if bytes.Equal(data, get) && handled.Load() == before {
			t.Fatal("the seed's request didn't reach the handler")
		}
	})
}
