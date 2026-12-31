package http2

import (
	"errors"
	"fmt"
	"math"

	"golang.org/x/net/http/httpguts"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

const (
	maxCachedHeaderNames  = 128
	maxCachedHeaderValues = 256
	// A name or a value up to this length is cached in a map, where each
	// kind holds 16 KiB at most, a name with its lowercase form: ordinary
	// header fields are found there, and strings that differ in every
	// message, which fill a cache without being found in it again, don't
	// amount to much.
	maxCachedHeaderStringSize = 64
	// A longer value, up to maxCachedHeaderValueSize, is one of the few
	// cachedLongValues the cache keeps.
	maxCachedHeaderValueSize = 4 << 10
	cachedLongValues         = 8
	maxContinuationFrames    = 64
)

// headerStringCache has the strings of a connection's header fields, for a
// message not to allocate the ones the messages before it had.
type headerStringCache struct {
	names  map[string]string
	values map[string]string

	// long has the longer values. One that every message has, a policy or
	// a user agent, stays in it: longUsed marks the ones that were found
	// since longHand last passed them, and those are kept. Values that are
	// never found again, a nonce or a signed URL, take each other's places,
	// so the cache never holds more than these few.
	long     [cachedLongValues]string
	longUsed uint8
	longHand uint8
}

func (c *headerStringCache) name(name []byte) string {
	if cached, ok := c.names[string(name)]; ok {
		return cached
	}
	original := string(name)
	lower := asciiLower(original)
	if len(original) > maxCachedHeaderStringSize {
		return lower
	}
	if c.names == nil {
		c.names = make(map[string]string, 16)
	} else if len(c.names) >= maxCachedHeaderNames {
		clear(c.names)
	}
	c.names[original] = lower
	return lower
}

func (c *headerStringCache) value(value []byte, sensitive bool) string {
	if sensitive || len(value) > maxCachedHeaderValueSize {
		return string(value)
	}
	if len(value) > maxCachedHeaderStringSize {
		return c.longValue(value)
	}
	if cached, ok := c.values[string(value)]; ok {
		return cached
	}
	stable := string(value)
	if c.values == nil {
		c.values = make(map[string]string, 32)
	} else if len(c.values) >= maxCachedHeaderValues {
		clear(c.values)
	}
	c.values[stable] = stable
	return stable
}

func (c *headerStringCache) longValue(value []byte) string {
	for i := range c.long {
		if c.long[i] == string(value) {
			c.longUsed |= 1 << i
			return c.long[i]
		}
	}
	stable := string(value)
	for {
		i := c.longHand % cachedLongValues
		c.longHand++
		if c.longUsed&(1<<i) == 0 {
			c.long[i] = stable
			return stable
		}
		// It gets one more round to be found in.
		c.longUsed &^= 1 << i
	}
}

// asciiLower lowers ASCII letters only: a non-ASCII byte is never valid in a
// field name and must reach validation unchanged.
func asciiLower(s string) string {
	for i := range len(s) {
		if c := s[i]; 'A' <= c && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if 'A' <= b[j] && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

type headerBlockFrame interface {
	HeaderBlockFragment() []byte
	HeadersEnded() bool
}

// headerCodec owns the connection-scoped HPACK decoder. It decodes into
// caller-provided pooled storage instead of having x/net's Framer build a
// MetaHeadersFrame per message.
type headerCodec struct {
	decoder *hpack.Decoder

	fields      []hpack.HeaderField
	remaining   uint64
	truncated   bool
	invalid     error
	sawRegular  bool
	maxListSize uint64

	// declaredCapacity is the dynamic table size the peer's encoder last
	// declared (RFC 7541, Section 6.3), 4096 until it declares one. After an
	// acknowledged reduction below it, updateRequired demands that the next
	// block begin with a size update of at most requiredUpdateMax (RFC 9113,
	// Section 4.3.1); zero is a valid maximum, hence the flag.
	declaredCapacity  uint32
	requiredUpdateMax uint32
	updateRequired    bool
	prefix            sizeUpdatePrefix
}

// sizeUpdatePrefix parses the dynamic table size updates that lead a block,
// across fragments: the integer of one may span HEADERS and CONTINUATION.
type sizeUpdatePrefix struct {
	done      bool
	checked   bool
	sawUpdate bool
	first     uint32
	inInteger bool
	value     uint64
	shift     uint
}

func newHeaderCodec(maxTableSize, maxListSize uint32) *headerCodec {
	codec := &headerCodec{maxListSize: uint64(maxListSize), declaredCapacity: defaultHeaderTableSize}
	codec.decoder = hpack.NewDecoder(maxTableSize, codec.emit)
	codec.decoder.SetAllowedMaxDynamicTableSize(maxTableSize)
	// A string longer than this ends the connection with the decoder, so the
	// bound is the longest string a block can hold and not the list size: a
	// block is at most twice the list size, and Huffman coding puts a byte
	// in five bits at best. A value that alone exceeds the list is then
	// skipped like any field past it, and only its stream fails.
	codec.decoder.SetMaxStringLength(int(min(2*codec.maxListSize*8/5+1, math.MaxInt32))) // #nosec G115
	return codec
}

// setMaxTableSize applies an acknowledged SETTINGS_HEADER_TABLE_SIZE: the
// peer's updates may not exceed size, and once size is below the capacity
// the peer declared, its next block must begin with an update to at most
// size. The update itself resizes the table and evicts.
func (c *headerCodec) setMaxTableSize(size uint32) {
	c.decoder.SetAllowedMaxDynamicTableSize(size)
	if size < c.declaredCapacity {
		c.updateRequired = true
		c.requiredUpdateMax = size
	}
}

// write feeds fragment to the decoder. While the block is still in its
// leading dynamic table size updates, across fragments if an integer spans
// them, it follows them: for the size the peer declares, which the block's
// first update has to meet after a reduction, and to close the decoder after
// each. The decoder takes a second update at the start of a block for one
// that follows a field unless its table is empty, and so refuses the
// smallest size followed by the final one, which RFC 7541, Section 4.2 has a
// peer send; closed in between, it starts on each as on a block's first. It
// reports false for a block that is malformed, which fails the connection.
func (c *headerCodec) write(fragment []byte) bool {
	p := &c.prefix
	start := 0
	for i := 0; !p.done && i < len(fragment); i++ {
		b := fragment[i]
		switch {
		case p.inInteger:
			// As the decoder reads it (RFC 7541, Section 5.1): zero
			// continuation groups are accepted; the decoder rejects an integer
			// past 63 bits.
			p.value += uint64(b&0x7f) << p.shift
			if b&0x80 != 0 {
				p.shift += 7
				if p.shift >= 63 {
					p.done = true
				}
				continue
			}
			p.inInteger = false
		case b&0xe0 != 0x20:
			p.done = true
			continue
		default:
			p.value = uint64(b & 0x1f)
			if p.value == 0x1f {
				p.inInteger = true
				p.shift = 0
				continue
			}
		}
		// An update is complete with this byte.
		c.recordSizeUpdate(p.value)
		if _, err := c.decoder.Write(fragment[start : i+1]); err != nil || c.decoder.Close() != nil {
			return false
		}
		start = i + 1
	}
	if p.done && !p.checked {
		p.checked = true
		if !c.checkSizeUpdate() {
			return false
		}
	}
	_, err := c.decoder.Write(fragment[start:])
	return err == nil
}

func (c *headerCodec) recordSizeUpdate(value uint64) {
	size := uint32(min(value, math.MaxUint32)) // #nosec G115
	c.declaredCapacity = size
	if !c.prefix.sawUpdate {
		c.prefix.sawUpdate = true
		c.prefix.first = size
	}
}

// checkSizeUpdate runs once the block's leading updates are known.
func (c *headerCodec) checkSizeUpdate() bool {
	if !c.updateRequired {
		return true
	}
	c.updateRequired = false
	return c.prefix.sawUpdate && c.prefix.first <= c.requiredUpdateMax
}

// decode consumes one header block, CONTINUATIONs included, even when invalid,
// to keep the HPACK table in sync (RFC 9113, Section 4.3). invalid poisons one
// stream; err is fatal to the connection.
func (c *headerCodec) decode(
	framer *xhttp2.Framer,
	streamID uint32,
	first headerBlockFrame,
	fields []hpack.HeaderField,
) (decoded []hpack.HeaderField, truncated bool, invalid, err error) {
	c.fields = fields
	c.remaining = c.maxListSize
	c.truncated = false
	c.invalid = nil
	c.sawRegular = false
	c.prefix = sizeUpdatePrefix{}
	c.decoder.SetEmitEnabled(true)
	compressedLimit := 2 * c.maxListSize
	compressedBytes := uint64(0)
	continuations := 0

	current := first
	for {
		fragment := current.HeaderBlockFragment()
		fragmentSize := uint64(len(fragment))
		if fragmentSize > compressedLimit-compressedBytes {
			return c.failBlock(xhttp2.ConnectionError(xhttp2.ErrCodeProtocol))
		}
		compressedBytes += fragmentSize
		if !c.write(fragment) {
			return c.failBlock(xhttp2.ConnectionError(xhttp2.ErrCodeCompression))
		}
		if current.HeadersEnded() {
			break
		}
		if continuations >= maxContinuationFrames {
			return c.failBlock(xhttp2.ConnectionError(xhttp2.ErrCodeEnhanceYourCalm))
		}
		continuations++
		frame, err := framer.ReadFrame()
		if err != nil {
			return c.failBlock(err)
		}
		continuation, ok := frame.(*xhttp2.ContinuationFrame)
		if !ok || continuation.StreamID != streamID {
			return c.failBlock(xhttp2.ConnectionError(xhttp2.ErrCodeProtocol))
		}
		current = continuation
	}
	if err := c.decoder.Close(); err != nil {
		return c.failBlock(xhttp2.ConnectionError(xhttp2.ErrCodeCompression))
	}
	// A block that ends within its prefix, the empty one included.
	if !c.prefix.done && !c.checkSizeUpdate() {
		return c.failBlock(xhttp2.ConnectionError(xhttp2.ErrCodeCompression))
	}
	decoded, truncated, invalid = c.fields, c.truncated, c.invalid
	c.resetBlock()
	return decoded, truncated, invalid, nil
}

// failBlock abandons the block with cause, which is fatal to the connection,
// and hands the field storage back.
func (c *headerCodec) failBlock(cause error) (decoded []hpack.HeaderField, truncated bool, invalid, err error) {
	decoded = c.fields
	c.resetBlock()
	return decoded, false, nil, cause
}

func (c *headerCodec) emit(field hpack.HeaderField) {
	if !httpguts.ValidHeaderFieldValue(field.Value) || hasEdgeWhitespace(field.Value) {
		c.invalid = fmt.Errorf("http2: invalid value for header %q", field.Name)
		c.decoder.SetEmitEnabled(false)
		return
	}
	pseudo := field.IsPseudo()
	if pseudo {
		if c.sawRegular {
			c.invalid = errors.New("http2: pseudo-header after regular header")
			c.decoder.SetEmitEnabled(false)
			return
		}
	} else {
		c.sawRegular = true
		if !validWireHeaderName(field.Name) {
			c.invalid = fmt.Errorf("http2: invalid header name %q", field.Name)
			c.decoder.SetEmitEnabled(false)
			return
		}
	}
	fieldSize := uint64(len(field.Name) + len(field.Value) + 32)
	if fieldSize > c.remaining {
		c.remaining = 0
		c.truncated = true
		c.decoder.SetEmitEnabled(false)
		return
	}
	c.remaining -= fieldSize
	c.fields = append(c.fields, field)
}

func (c *headerCodec) resetBlock() {
	c.fields = nil
	c.invalid = nil
}

// hasEdgeWhitespace reports whether value has the leading or trailing SP/HTAB
// that RFC 9113, Section 8.2.1 forbids and httpguts.ValidHeaderFieldValue
// allows.
func hasEdgeWhitespace(value string) bool {
	if value == "" {
		return false
	}
	first, last := value[0], value[len(value)-1]
	return first == ' ' || first == '\t' || last == ' ' || last == '\t'
}

func validWireHeaderName(name string) bool {
	if !httpguts.ValidHeaderFieldName(name) {
		return false
	}
	for i := range len(name) {
		if name[i] >= 'A' && name[i] <= 'Z' {
			return false
		}
	}
	return true
}
