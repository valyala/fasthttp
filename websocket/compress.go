package websocket

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"sync"

	"github.com/klauspost/compress/flate"
)

// CompressionMode selects how permessage-deflate (RFC 7692) is used.
type CompressionMode int

const (
	// CompressionDisabled neither offers nor accepts compression.
	CompressionDisabled CompressionMode = iota

	// CompressionNoContextTakeover compresses each message on its own, with
	// compressors and decompressors taken from pools, so a connection holds
	// no compression state between messages. Small messages gain little.
	CompressionNoContextTakeover

	// CompressionContextTakeover lets messages refer back to earlier ones,
	// which compresses streams of similar small messages well. A connection
	// keeps the last 4 KiB it compressed and the last 32 KiB it decompressed
	// as dictionaries, in buffers that grow with the traffic to twice that
	// size; the compressors themselves stay pooled. The peer may still decline
	// context takeover for either direction.
	CompressionContextTakeover
)

const (
	rsv1 = 0x40

	deflateThreshold        = 512
	deflateContextThreshold = 128
	deflateDict             = 4 << 10  // Our context: what a message may refer back to.
	deflateWindow           = 32 << 10 // The peer's context.
	deflateReadAhead        = 4 << 10
)

var (
	// deflateTail is the sync marker left off the end of a message's compressed
	// data on the wire; inflateTail restores it and ends the stream.
	deflateTail = []byte{0, 0, 0xff, 0xff}
	inflateTail = []byte{0, 0, 0xff, 0xff, 1, 0, 0, 0xff, 0xff}
)

// deflateConfig is the negotiated use of permessage-deflate.
type deflateConfig struct {
	threshold    int
	writeBits    int // The window bits the peer limited our compressor to; 0 means the default.
	enabled      bool
	readContext  bool // The peer keeps its window across messages.
	writeContext bool // We keep ours.
}

func newDeflateConfig(readContext, writeContext bool, writeBits, threshold int) deflateConfig {
	cfg := deflateConfig{enabled: true, readContext: readContext, writeContext: writeContext, threshold: threshold}
	if threshold <= 0 {
		cfg.threshold = deflateThreshold
		if writeContext {
			cfg.threshold = deflateContextThreshold
		}
	}
	if writeBits != 0 && writeBits < 15 {
		cfg.writeBits = writeBits
	}
	return cfg
}

// deflateParams are the parameters of one permessage-deflate item.
type deflateParams struct {
	serverBits, clientBits   int // 0 when absent; clientBits is -1 when present without a value.
	serverNoCtx, clientNoCtx bool
}

// parseDeflate parses the parameters of a permessage-deflate item, which must
// not repeat. client_max_window_bits needs a value in a response.
func parseDeflate(params []byte, response bool) (p deflateParams, ok bool) {
	for len(params) > 0 {
		var param []byte
		param, params, _ = bytes.Cut(params, []byte{';'})
		key, val, hasVal := bytes.Cut(param, []byte{'='})
		key, val = trimHTTPSpace(key), unquote(trimHTTPSpace(val))
		switch {
		case equalFoldASCII(key, "server_no_context_takeover") && !hasVal && !p.serverNoCtx:
			p.serverNoCtx = true
		case equalFoldASCII(key, "client_no_context_takeover") && !hasVal && !p.clientNoCtx:
			p.clientNoCtx = true
		case equalFoldASCII(key, "server_max_window_bits") && p.serverBits == 0 && windowBits(val) != 0:
			p.serverBits = windowBits(val)
		case equalFoldASCII(key, "client_max_window_bits") && p.clientBits == 0 && !hasVal && !response:
			p.clientBits = -1
		case equalFoldASCII(key, "client_max_window_bits") && p.clientBits == 0 && windowBits(val) != 0:
			p.clientBits = windowBits(val)
		default:
			return p, false
		}
	}
	return p, true
}

// windowBits parses a window size of 8 to 15, or returns 0.
func windowBits(v []byte) int {
	switch {
	case len(v) == 1 && (v[0] == '8' || v[0] == '9'):
		return int(v[0] - '0')
	case len(v) == 2 && v[0] == '1' && '0' <= v[1] && v[1] <= '5':
		return 10 + int(v[1]-'0')
	}
	return 0
}

// unquote returns the value of a quoted-string, resolving quoted pairs.
func unquote(b []byte) []byte {
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		return b
	}
	b = b[1 : len(b)-1]
	if bytes.IndexByte(b, '\\') < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' && i+1 < len(b) {
			i++
		}
		out = append(out, b[i])
	}
	return out
}

// deflateItems calls fn with the parameters of each item of the extension
// lists in values until it returns true, and reports whether one did.
func deflateItems(values [][]byte, fn func(name, params []byte) bool) bool {
	for _, v := range values {
		for item, rest, ok := nextToken(v); ok; item, rest, ok = nextToken(rest) {
			name, params, _ := bytes.Cut(item, []byte{';'})
			if fn(trimHTTPSpace(name), params) {
				return true
			}
		}
	}
	return false
}

// negotiateDeflate accepts the first usable permessage-deflate offer: it
// appends the response value to dst and returns the configuration.
func negotiateDeflate(mode CompressionMode, threshold int, offers [][]byte, dst []byte) ([]byte, deflateConfig) {
	var cfg deflateConfig
	if mode == CompressionDisabled {
		return nil, cfg
	}
	deflateItems(offers, func(name, params []byte) bool {
		p, ok := parseDeflate(params, false)
		if !equalFoldASCII(name, "permessage-deflate") || !ok {
			return false
		}
		noCtx := mode == CompressionNoContextTakeover
		cfg = newDeflateConfig(!p.clientNoCtx && !noCtx, !p.serverNoCtx && !noCtx, p.serverBits, threshold)
		dst = append(dst, "permessage-deflate"...)
		if !cfg.writeContext {
			dst = append(dst, "; server_no_context_takeover"...)
		}
		if !cfg.readContext {
			dst = append(dst, "; client_no_context_takeover"...)
		}
		if p.serverBits != 0 {
			dst = strconv.AppendInt(append(dst, "; server_max_window_bits="...), int64(p.serverBits), 10)
		}
		return true
	})
	if !cfg.enabled {
		return nil, cfg
	}
	return dst, cfg
}

// deflateOffer returns the extension a client offers for mode.
func deflateOffer(mode CompressionMode) string {
	switch mode {
	case CompressionNoContextTakeover:
		return "permessage-deflate; client_no_context_takeover; server_no_context_takeover; client_max_window_bits"
	case CompressionContextTakeover:
		return "permessage-deflate; client_max_window_bits"
	}
	return ""
}

var errBadExtension = errors.New("websocket: server selected an unacceptable extension")

// acceptDeflate interprets the extensions a server selected in response to
// deflateOffer(mode).
func acceptDeflate(mode CompressionMode, threshold int, values [][]byte) (deflateConfig, error) {
	var cfg deflateConfig
	n := 0
	bad := deflateItems(values, func(name, params []byte) bool {
		n++
		p, ok := parseDeflate(params, true)
		noCtx := mode == CompressionNoContextTakeover
		if n > 1 || mode == CompressionDisabled || !equalFoldASCII(name, "permessage-deflate") || !ok || (noCtx && !p.serverNoCtx) {
			return true
		}
		cfg = newDeflateConfig(!p.serverNoCtx, !p.clientNoCtx && !noCtx, p.clientBits, threshold)
		return false
	})
	if bad || (n == 0 && len(values) > 0) {
		return deflateConfig{}, errBadExtension
	}
	return cfg, nil
}

var (
	flateWriters [8]sync.Pool // *flate.Writer by window bits 8 to 14; the last pool holds the default window.
	decoders     sync.Pool    // *decoder.
)

// deflater compresses outgoing messages; it is the compressor's destination.
// The compressor is held from the first chunk of a message to its last; the
// dictionary only grows by what was sent, under frameMu.
type deflater struct {
	fw   *flate.Writer
	dst  *buffer
	dict []byte // Our context, the last deflateDict bytes sent, with room to slide.
	size int    // The length of the chunk being compressed.
	fed  int    // How much of it the compressor has been given.
}

func (d *deflater) Write(p []byte) (int, error) {
	if n := len(d.dst.b) + len(p); n > cap(d.dst.b) {
		pooled := n <= maxPooled
		if d.fed > 0 {
			// What the input so far came to extrapolates to the rest of it.
			n = max(n, int(float64(n)*float64(d.size)/float64(d.fed)))
		}
		if pooled {
			n = min(n, maxPooled)
		} else {
			// Past the pool nothing rounds a buffer up: a margin, at least
			// twice the size, up to what input that does not compress needs.
			n = max(n, min(max(n+n>>6, 2*cap(d.dst.b)), maxFrameHeader+d.size+d.size>>6))
		}
		g := getBuf(n)
		g.b = append(g.b, d.dst.b...)
		d.dst.b, g.b = g.b, d.dst.b
		putBuf(g)
	}
	d.dst.b = append(d.dst.b, p...)
	return len(p), nil
}

// compress appends payload compressed to out. The last chunk of a message
// ends with a sync marker, which is dropped (RFC 7692 section 7.2.1).
func (c *Conn) compress(out *buffer, payload []byte, final bool) {
	d := &c.def
	cfg := &c.cfg.deflate
	if d.fw == nil {
		d.fw = getFlateWriter(cfg.writeBits)
		var dict []byte
		if cfg.writeContext && cfg.writeBits == 0 {
			dict = lastN(d.dict, deflateDict)
		}
		d.fw.ResetDict(d, dict)
	}
	d.dst, d.size, d.fed = out, len(payload), 0
	for len(payload) > 0 {
		n := min(len(payload), readChunkSize) // About a block of the compressor.
		d.fed += n
		_, _ = d.fw.Write(payload[:n])
		payload = payload[n:]
	}
	_ = d.fw.Flush()
	d.dst = nil
	if final {
		out.b = out.b[:len(out.b)-len(deflateTail)]
	}
}

// compressed accounts for a compressed chunk: a sent one enters the
// dictionary, and the compressor is released after the last chunk or a
// failure.
func (c *Conn) compressed(payload []byte, final, sent bool) {
	d := &c.def
	cfg := &c.cfg.deflate
	if sent && cfg.writeContext && cfg.writeBits == 0 {
		d.dict = slide(d.dict, payload, deflateDict)
	}
	if sent && !final {
		return
	}
	d.fw.ResetDict(io.Discard, nil) // Reset alone keeps the dictionary.
	flateWriters[flatePool(cfg.writeBits)].Put(d.fw)
	d.fw = nil
}

func flatePool(bits int) int {
	if bits == 0 {
		return len(flateWriters) - 1
	}
	return bits - 8
}

// getFlateWriter returns a pooled compressor for a window of 1<<bits bytes,
// bits being 8 to 14, or for the default window when bits is 0.
func getFlateWriter(bits int) *flate.Writer {
	if w, ok := flateWriters[flatePool(bits)].Get().(*flate.Writer); ok {
		return w
	}
	if bits != 0 {
		w, _ := flate.NewWriterWindow(io.Discard, 1<<bits)
		return w
	}
	w, _ := flate.NewWriter(io.Discard, flate.BestSpeed)
	return w
}

// slide appends p to window, which keeps at least its last size bytes and is
// compacted once it holds twice that, so that bytes are copied twice at most.
func slide(window, p []byte, size int) []byte {
	if len(p) >= size {
		return append(window[:0], p[len(p)-size:]...)
	}
	if len(window)+len(p) > 2*size {
		window = window[:copy(window, window[len(window)+len(p)-size:])]
	}
	return append(window, p...)
}

func lastN(b []byte, n int) []byte {
	return b[max(0, len(b)-n):]
}

// decoder is a decompressor and the buffer it reads through: flate decodes from
// a *bufio.Reader without a call for each byte.
type decoder struct {
	fr io.ReadCloser
	br *bufio.Reader
}

// inflater decompresses incoming messages. It is the decompressor's source,
// serving the frames of the current message and then inflateTail.
type inflater struct {
	c    *Conn
	ctx  context.Context //nolint:containedctx // Of the read call feeding the decompressor.
	err  error           // The transport error that ended a Read, if any.
	dec  *decoder        // Pooled; nil between messages.
	win  *buffer         // The peer's context: the last deflateWindow bytes inflated, with room to slide. Nil when empty.
	tail int             // How much of inflateTail is left to serve.
	one  [1]byte         // Where readInflated probes for the end of a message.

	remembered int // How much of a message that Read gathers is in win.
}

// Read reads from one frame at a time.
func (s *inflater) Read(p []byte) (int, error) {
	c := s.c
	rd := &c.rd
	for rd.left == 0 {
		if rd.fin {
			if s.tail == 0 {
				return 0, io.EOF
			}
			n := copy(p, inflateTail[len(inflateTail)-s.tail:])
			s.tail -= n
			return n, nil
		}
		if err := c.nextFrame(s.ctx); err != nil {
			s.err = err
			return 0, err
		}
	}
	p = p[:min(int(rd.left), len(p))] // #nosec G115
	if err := c.readFrameInto(s.ctx, p); err != nil {
		s.err = err
		return 0, err
	}
	return len(p), nil
}

// more reports whether the message has bytes the decompressor has not read.
// After a final block they are further blocks, or what is left of inflateTail,
// which decodes to nothing; the tail is not served to a message that ends
// with a final block.
func (s *inflater) more() bool {
	rd := &s.c.rd
	return s.dec.br.Buffered() > 0 || rd.left > 0 || !rd.fin
}

// remember adds p, output of the current message, to the peer's context. The
// buffer grows as the context does, to the two windows that slide needs.
func (s *inflater) remember(p []byte) {
	if len(p) == 0 {
		return
	}
	if s.win == nil {
		s.win = getBuf(min(len(p), 2*deflateWindow))
	}
	if n := len(s.win.b) + len(p); n > cap(s.win.b) && cap(s.win.b) < 2*deflateWindow {
		g := getBuf(min(n, 2*deflateWindow))
		g.b = append(g.b, s.win.b...)
		putBuf(s.win)
		s.win = g
	}
	s.win.b = slide(s.win.b, p, deflateWindow)
}

// inflatedSize extrapolates what the message comes to from the n bytes its
// compressed data has yielded so far, as far as the current frame announces.
func (c *Conn) inflatedSize(n int) int {
	s, rd := &c.inf, &c.rd
	used := rd.msgLen - s.dec.br.Buffered()
	if used <= 0 {
		return c.cfg.maxMessageSize
	}
	est := float64(n) * (float64(rd.msgLen) + float64(rd.left)) / float64(used)
	return int(min(est, float64(c.cfg.maxMessageSize)))
}

// beginInflate sets up the decompressor for the compressed message whose
// first frame header was just read. The window is kept across messages only
// with context takeover.
func (c *Conn) beginInflate(ctx context.Context) {
	s := &c.inf
	s.c, s.ctx, s.err, s.tail, s.remembered = c, ctx, nil, len(inflateTail), 0
	if dec, ok := decoders.Get().(*decoder); ok {
		s.dec = dec
	} else {
		br := bufio.NewReaderSize(nil, deflateReadAhead)
		s.dec = &decoder{fr: flate.NewReader(br), br: br}
	}
	s.dec.br.Reset(s)
	s.reset()
	c.rd.inflated = 0
}

// reset starts the decompressor over on the same source with the context so
// far, as after a final block inside a message.
func (s *inflater) reset() {
	var dict []byte
	if s.win != nil {
		dict = lastN(s.win.b, deflateWindow)
	}
	_ = s.dec.fr.(flate.Resetter).Reset(s.dec.br, dict) //nolint:forcetypeassert // flate readers implement Resetter.
}

func (c *Conn) endInflate() {
	c.inf.releaseDecoder()
	if !c.cfg.deflate.readContext {
		c.inf.releaseWindow()
	}
}

func (s *inflater) releaseDecoder() {
	if s.dec != nil {
		s.dec.br.Reset(nil)
		decoders.Put(s.dec)
		s.dec, s.ctx = nil, nil
	}
}

func (s *inflater) releaseWindow() {
	if s.win != nil {
		putBuf(s.win)
		s.win = nil
	}
}

// inflateNext is inflate for a caller that does not gather the message: what it
// reads is remembered at once.
func (c *Conn) inflateNext(ctx context.Context, p []byte) (int, error) {
	n, err := c.inflate(ctx, p, nil)
	c.inf.remember(p[:n])
	return n, err
}

// inflate reads decompressed bytes of the current message into p, checking
// them as consumed does. The caller remembers them once the message is
// complete; msg is what it has so far. io.EOF ends the message; any other
// error has closed the connection.
func (c *Conn) inflate(ctx context.Context, p, msg []byte) (int, error) {
	s := &c.inf
	rd := &c.rd
	s.ctx = ctx
	if len(p) == 0 {
		return 0, nil
	}
	for {
		n, err := s.dec.fr.Read(p)
		// The decompressor flushes its output when the source fails; the read has failed all the same.
		if s.err != nil {
			return 0, c.fatal(ctx, s.err)
		}
		if n > 0 {
			rd.inflated += n
			if rd.inflated > c.cfg.maxMessageSize {
				return 0, c.fail(ctx, StatusMessageTooBig, "message too big")
			}
			if rd.msgType == MessageText && !rd.utf8.feed(p[:n]) {
				return 0, c.fail(ctx, StatusInvalidFramePayloadData, "invalid UTF-8")
			}
			return n, nil
		}
		switch {
		case err == nil:
			continue
		case c.isClosed():
			return 0, c.closedErr()
		case err == io.EOF && s.more(): // A final block inside the message.
			if len(msg) > s.remembered {
				s.remember(msg[s.remembered:])
				s.remembered = len(msg)
			}
			s.reset()
		case err == io.EOF:
			c.endInflate()
			return 0, io.EOF
		default:
			return 0, c.fail(ctx, StatusInvalidFramePayloadData, "bad DEFLATE data")
		}
	}
}
