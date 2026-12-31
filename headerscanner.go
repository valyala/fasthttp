package fasthttp

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
)

type headerScanner struct {
	initialized bool
	request     bool // apply request header termination rules
	secure      bool // keep header bytes out of errors (SecureErrorLogMessage)

	b []byte
	r int

	key   []byte
	value []byte

	// keyHasSpace reports whether key contains a space that survives
	// trailing-whitespace trimming; such keys must not be canonicalized.
	keyHasSpace bool

	// valueValid reports whether value holds only valid header value bytes;
	// the scan that finds the line end checks them on the way.
	valueValid bool

	// raw, when set, receives the wire bytes of b up to r before a fold
	// overwrites them; rawSaved is the secured watermark. Folding joins
	// continuation lines in place, which is the one operation that rewrites
	// b, so everything before rawSaved plus everything after it that a fold
	// never touched reassembles the exact wire bytes.
	raw      *[]byte
	rawSaved int

	// blockEnd memoizes the end of the header block; b does not change
	// during a scan, so the terminator is searched for at most once.
	blockEnd int

	err error
}

var (
	errInvalidRequestHeaderTerminator = errors.New("invalid request header terminator: expected CRLFCRLF")
	errHeaderMissingColon             = errors.New("malformed mime header: missing colon")
	errMalformedHeaderLine            = errors.New("malformed mime header line")
)

func (s *headerScanner) next() bool {
	if !s.initialized {
		if bytes.HasPrefix(s.b, strCRLF) {
			s.r = 2
			return false
		}
		if len(s.b) > 0 && (s.b[0] == ' ' || s.b[0] == '\t') {
			s.err = errors.New("invalid headers, headers cannot start with space or tab")
			return false
		}
		s.initialized = true
	}

	// One pass finds the colon, validates the key and tracks folding-relevant
	// spaces; anything unusual falls back to the line-oriented reader.
	b := s.b
	r := s.r
	if r >= len(b) {
		s.err = ErrNeedMore
		return false
	}
	switch b[r] {
	case '\r':
		if r+1 >= len(b) {
			s.err = ErrNeedMore
			return false
		}
		if b[r+1] == '\n' {
			if r >= 2 && b[r-1] == '\n' && b[r-2] == '\r' {
				s.r = r + 2
				return false
			}
			return s.endMixedLineBlock(r + 2)
		}
	case '\n':
		return s.endMixedLineBlock(r + 1)
	}
	i := r
	seenSpace := false
	innerSpace := false
	// Eight bytes at a time while the key is letters, digits and '-', as
	// nearly every key is: a word whose lanes before its first colon all
	// hold those ends the key at that colon, where the loop below then stops
	// at once. A word with any other byte, a space included, is left to that
	// loop from its start.
	for i <= len(b)-8 {
		w := loadWord(b[i : i+8])
		key := headerKeyLanes(w)
		if colon := matchByteMask(w, ':'); colon != 0 {
			if first := colon & -colon; (first-1)&highBits&^key == 0 {
				i += bits.TrailingZeros64(first) >> 3
			}
			break
		}
		if key != highBits {
			break
		}
		i += 8
	}
	for {
		if i >= len(b) {
			s.err = ErrNeedMore
			return false
		}
		c := b[i]
		if c == ':' {
			break
		}
		if validHeaderFieldByte(c) {
			if seenSpace {
				innerSpace = true
			}
			i++
			continue
		}
		if c == ' ' {
			seenSpace = true
			i++
			continue
		}
		return s.failLine(r)
	}
	if i == r {
		return s.failLine(r)
	}
	colon := i
	i++
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	valStart := i
	j, valueValid := scanValueLine(b[i:])
	if j < 0 {
		s.err = ErrNeedMore
		return false
	}
	lineEnd := i + j
	valEnd := lineEnd
	if valEnd > valStart && b[valEnd-1] == '\r' {
		valEnd--
	}
	for valEnd > valStart && (b[valEnd-1] == ' ' || b[valEnd-1] == '\t') {
		valEnd--
	}
	nr := lineEnd + 1
	if nr >= len(b) {
		s.err = ErrNeedMore
		return false
	}
	if c := b[nr]; c == ' ' || c == '\t' {
		return s.nextFolded()
	}
	s.r = nr
	s.key = b[r:colon]
	s.value = b[valStart:valEnd]
	s.keyHasSpace = innerSpace
	s.valueValid = valueValid
	return true
}

// endMixedLineBlock handles a blank line without a CRLFCRLF at the boundary.
func (s *headerScanner) endMixedLineBlock(end int) bool {
	switch {
	case s.request:
		s.err = errInvalidRequestHeaderTerminator
	case s.blockComplete():
		s.r = end
	default:
		s.err = ErrNeedMore
	}
	return false
}

// requestHeaderBlockEnd finds the first blank line, including invalid
// terminators, so parsing can decide at that boundary. On a retry, start
// skips bytes already searched for LF. The bytes before each LF determine
// whether the line is blank, even if they arrived in an earlier read.
func requestHeaderBlockEnd(b []byte, start int) int {
	// With one new byte, only a newline can end the block.
	if start == len(b)-1 && b[start] != '\n' {
		return 0
	}
	for start < len(b) {
		i := bytes.IndexByte(b[start:], '\n')
		if i < 0 {
			break
		}
		start += i + 1
		lineEnd := start - 1
		if lineEnd > 0 && b[lineEnd-1] == '\r' {
			lineEnd--
		}
		if lineEnd == 0 || b[lineEnd-1] == '\n' {
			return start
		}
	}
	return 0
}

// blockComplete reports whether parsing can reach the end of the header block.
// The search runs at most once per scan: b is fixed for its duration, and a
// fold only ever rewrites bytes it has already consumed.
func (s *headerScanner) blockComplete() bool {
	if s.blockEnd != 0 {
		return true
	}
	if s.request {
		s.blockEnd = requestHeaderBlockEnd(s.b, 0)
		return s.blockEnd != 0
	}
	i := bytes.Index(s.b, strCRLFCRLF)
	if i < 0 {
		return false
	}
	s.blockEnd = i + len(strCRLFCRLF)
	return true
}

// failLine reports a bad header line with the same errors the line reader
// would produce, waiting for the full line first.
func (s *headerScanner) failLine(r int) bool {
	end := bytes.IndexByte(s.b[r:], '\n')
	if end < 0 {
		s.err = ErrNeedMore
		return false
	}
	line := s.b[r : r+end]
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	s.err = s.malformedLineError(line, bytes.IndexByte(line, ':') >= 0)
	return false
}

// malformedLineError reports a bad header line, without its bytes in secure
// mode.
func (s *headerScanner) malformedLineError(line []byte, hasColon bool) error {
	switch {
	case !hasColon && s.secure:
		return errHeaderMissingColon
	case !hasColon:
		return fmt.Errorf("%w: %q", errHeaderMissingColon, line)
	case s.secure:
		return errMalformedHeaderLine
	default:
		return fmt.Errorf("%w: %q", errMalformedHeaderLine, trim(line))
	}
}

// nextFolded handles a header with continuation lines.
func (s *headerScanner) nextFolded() bool {
	kv, colon, err := s.readContinuedLineSlice()
	if len(kv) == 0 {
		s.err = err
		return false
	}

	k, v := kv[:colon], kv[colon+1:]
	for len(v) > 0 && (v[0] == ' ' || v[0] == '\t') {
		v = v[1:]
	}

	s.key = k
	s.value = v
	s.valueValid = true
	for _, c := range skipCleanWords(v) {
		if !validHeaderValueByte(c) {
			s.valueValid = false
			break
		}
	}

	return true
}

// readLine returns the next line without its \n and a possible preceding \r.
// ok is false when b holds no complete line yet. crlf reports a \r\n ending,
// which is what makes an empty line a valid block terminator.
func (s *headerScanner) readLine() (line []byte, crlf, ok bool) {
	i := bytes.IndexByte(s.b[s.r:], '\n')
	if i < 0 {
		return nil, false, false
	}
	line = s.b[s.r : s.r+i]
	s.r += i + 1
	if i > 0 && line[i-1] == '\r' {
		return line[:i-1], true, true
	}
	return line, false, true
}

// readContinuedLineSlice reads the next header line, joining continuation
// lines into joined. It also returns the position of the first colon: the
// line can never start with a space or tab (the scanner rejects that for the
// first line and joins such lines into the previous header), so trimming it
// doesn't shift the colon. A nil line with a nil error is the block end.
func (s *headerScanner) readContinuedLineSlice() ([]byte, int, error) {
	line, crlf, ok := s.readLine()
	if !ok {
		return nil, -1, ErrNeedMore
	}
	if len(line) == 0 {
		if !crlf && !s.blockComplete() {
			return nil, -1, ErrNeedMore
		}
		return nil, -1, nil
	}

	colon, innerSpace, valid := scanHeaderKey(line)
	if !valid {
		return nil, -1, s.malformedLineError(line, colon >= 0)
	}
	s.keyHasSpace = innerSpace

	// The next byte decides whether a continuation follows; without it the
	// header cannot be finalized yet.
	if s.r >= len(s.b) {
		return nil, -1, ErrNeedMore
	}
	if c := s.b[s.r]; c != ' ' && c != '\t' {
		return trim(line), colon, nil
	}

	// A fold rewrites b, so a retry with more data cannot reparse it; the
	// whole block must be present before joining starts.
	if !s.blockComplete() {
		return nil, -1, ErrNeedMore
	}

	// Join continuation lines in place; the joined value only ever grows
	// over bytes of its own already-consumed lines.
	s.secureRaw()
	mline := trim(line)
	for {
		skipped, err := s.skipSpace()
		if err != nil {
			return nil, -1, err
		}
		if !skipped {
			break
		}
		line, _, ok := s.readLine()
		if !ok {
			return nil, -1, ErrNeedMore
		}
		s.secureRaw()
		mline = append(mline, ' ')
		mline = append(mline, trim(line)...)
	}
	return mline, colon, nil
}

// secureRaw copies the not-yet-secured wire bytes below the read position
// into raw before a fold overwrites them.
func (s *headerScanner) secureRaw() {
	if s.raw == nil {
		return
	}
	if cap(*s.raw) < s.r {
		// Every later fold appends into this buffer too, so grow ahead of
		// the block instead of once per continuation. The bound follows the
		// bytes consumed so far, never the rest of the buffer.
		grown := make([]byte, len(*s.raw), 2*s.r)
		copy(grown, *s.raw)
		*s.raw = grown
	}
	*s.raw = append(*s.raw, s.b[s.rawSaved:s.r]...)
	s.rawSaved = s.r
}

// skipSpace skips one or multiple spaces and tabs in b.
func (s *headerScanner) skipSpace() (bool, error) {
	skipped := false
	for {
		if s.r >= len(s.b) {
			return false, ErrNeedMore
		}
		c := s.b[s.r]
		if c != ' ' && c != '\t' {
			break
		}
		s.r++
		skipped = true
	}
	return skipped, nil
}

// trim returns s with leading and trailing spaces and tabs removed.
// It does not assume Unicode or UTF-8.
func trim(s []byte) []byte {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	n := len(s)
	for n > i && (s[n-1] == ' ' || s[n-1] == '\t') {
		n--
	}
	return s[i:n]
}

func trimTrailingSpace(s []byte) []byte {
	for len(s) > 0 {
		c := s[len(s)-1]
		if c != ' ' && c != '\t' {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}

// scanValueLine returns the index of the LF ending a header value line and
// reports whether every byte before it is a valid header value byte. Eight
// bytes at a time: the only bytes needing a look are control characters,
// which controlLanes flags exactly, so the scan goes straight to each of
// them, the CR of the line end most of all, instead of through the word
// byte by byte. TAB is the one control character a value may carry.
func scanValueLine(b []byte) (lf int, valid bool) {
	valid = true
	n := len(b)
	i := 0
	for ; i <= n-8; i += 8 {
		for m := controlLanes(loadWord(b[i : i+8])); m != 0; m &= m - 1 {
			j := i + bits.TrailingZeros64(m)>>3
			switch b[j] {
			case '\n':
				return j, valid
			case '\r':
				if j+1 < n && b[j+1] == '\n' {
					return j + 1, valid
				}
				valid = false
			case '\t':
				// A valid value byte, though a control character.
			default:
				valid = false
			}
		}
	}
	for ; i < n; i++ {
		switch c := b[i]; {
		case c == '\n':
			return i, valid
		case c == '\r':
			if i+1 < len(b) && b[i+1] == '\n' {
				return i + 1, valid
			}
			valid = false
		case validHeaderValueByteTable[c] == 0:
			valid = false
		}
	}
	return -1, valid
}

// scanHeaderKey returns the position of the colon ending the header key in
// line and whether the key is valid. A key may contain spaces (see
// https://github.com/valyala/fasthttp/issues/1917); innerSpace reports a
// space that survives trailing-whitespace trimming, such a key is accepted
// but must not be canonicalized. When the key is invalid, colon is -1 if
// line has no colon at all.
func scanHeaderKey(line []byte) (colon int, innerSpace, valid bool) {
	seenSpace := false
	for i, c := range line {
		if validHeaderFieldByte(c) {
			continue
		}
		switch c {
		case ':':
			if i == 0 {
				return 0, false, false
			}
			if seenSpace {
				key := line[:i]
				innerSpace = bytes.IndexByte(key, ' ') < len(trimTrailingSpace(key))
			}
			return i, innerSpace, true
		case ' ':
			seenSpace = true
		default:
			return bytes.IndexByte(line, ':'), false, false
		}
	}
	return -1, false, false
}
