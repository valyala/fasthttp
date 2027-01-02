package fasthttp

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"testing"
)

var swarTestFills = []byte{0x00, 0x01, 0x1f, 0x20, 0x40, 0x41, 0x5a, 0x5b, 0x7e, 0x7f, 0x80, 0xff}

// swarTestWords calls f with every word that has c in lane pos and fill in
// the other lanes, for every byte value c, lane pos and fill in swarTestFills.
func swarTestWords(t *testing.T, f func(word [8]byte, w uint64)) {
	t.Helper()

	for _, fill := range swarTestFills {
		for pos := range 8 {
			for c := range 256 {
				var word [8]byte
				for i := range word {
					word[i] = fill
				}
				word[pos] = byte(c)
				f(word, loadWord(word[:]))
			}
		}
	}
}

func TestAnyByteBelow(t *testing.T) {
	t.Parallel()

	for _, n := range []byte{1, 0x09, 0x20, 0x7f, 0x80} {
		swarTestWords(t, func(word [8]byte, w uint64) {
			exp := false
			for _, c := range word {
				if c < n {
					exp = true
				}
			}
			if got := anyByteBelow(w, n); got != exp {
				t.Fatalf("unexpected anyByteBelow(%q, %#x): %v. Expecting %v", word[:], n, got, exp)
			}
		})
	}
}

func TestAnyByteEqual(t *testing.T) {
	t.Parallel()

	for _, e := range []byte{0x00, 0x09, 0x41, 0x7f, 0x80, 0xff} {
		swarTestWords(t, func(word [8]byte, w uint64) {
			exp := false
			for _, c := range word {
				if c == e {
					exp = true
				}
			}
			if got := anyByteEqual(w, e); got != exp {
				t.Fatalf("unexpected anyByteEqual(%q, %#x): %v. Expecting %v", word[:], e, got, exp)
			}
		})
	}
}

func TestAnyByteIsCTL(t *testing.T) {
	t.Parallel()

	swarTestWords(t, func(word [8]byte, w uint64) {
		exp := false
		for _, c := range word {
			if c < 0x20 || c == 0x7f {
				exp = true
			}
		}
		if got := anyByteIsCTL(w); got != exp {
			t.Fatalf("unexpected anyByteIsCTL(%q): %v. Expecting %v", word[:], got, exp)
		}
	})
}

func TestAnyCookieValueStop(t *testing.T) {
	t.Parallel()

	swarTestWords(t, func(word [8]byte, w uint64) {
		exp := false
		for _, c := range word {
			if c == '"' || c == ';' || c == '\\' {
				exp = true
			}
		}
		if got := anyCookieValueStop(w); got != exp {
			t.Fatalf("unexpected anyCookieValueStop(%q): %v. Expecting %v", word[:], got, exp)
		}
	})
}

func TestLowercaseWord(t *testing.T) {
	t.Parallel()

	swarTestWords(t, func(word [8]byte, w uint64) {
		var exp [8]byte
		for i, c := range word {
			exp[i] = toLowerTable[c]
		}
		var got [8]byte
		storeWord(got[:], lowercaseWord(w))
		if got != exp {
			t.Fatalf("unexpected lowercaseWord(%q): %q. Expecting %q", word[:], got[:], exp[:])
		}
	})
}

// canonicalizeHeaderKeyRef is the byte loop that canonicalizeHeaderKey
// replaced, kept as its reference.
func canonicalizeHeaderKeyRef(b []byte) {
	upper := true
	for i, c := range b {
		if upper {
			c = toUpperTable[c]
		} else {
			c = toLowerTable[c]
		}
		upper = c == '-'
		b[i] = c
	}
}

func TestCanonicalHeaderKeyWord(t *testing.T) {
	t.Parallel()

	for _, fill := range []byte{'a', 'A', '-', 0xc1, '0'} {
		for _, prev := range []byte{'x', '-'} {
			swarTestWords(t, func(word [8]byte, w uint64) {
				// The word as the second half of a key whose first half
				// ends in prev, so that lane 0 follows prev.
				key := append([]byte{fill, prev}, word[:]...)
				canonicalizeHeaderKeyRef(key)
				var after uint64
				if prev == '-' {
					after = 0x80
				}
				var got [8]byte
				storeWord(got[:], canonicalHeaderKeyWord(w, after))
				if !bytes.Equal(got[:], key[2:]) {
					t.Fatalf("unexpected canonicalHeaderKeyWord(%q, %#x): %q. Expecting %q", word[:], after, got[:], key[2:])
				}
			})
		}
	}
}

// swarKeyAlphabet weighs the bytes that canonicalization treats specially.
const swarKeyAlphabet = "aAzZ--@[`{0_. \x00\x7f\x80\xc1\xe1\xfa\xff"

func TestCanonicalizeHeaderKey(t *testing.T) {
	t.Parallel()

	rnd := rand.New(rand.NewPCG(1, 2))
	for n := range 41 {
		for range 2000 {
			src := make([]byte, n)
			for i := range src {
				if rnd.IntN(4) == 0 {
					src[i] = byte(rnd.IntN(256))
				} else {
					src[i] = swarKeyAlphabet[rnd.IntN(len(swarKeyAlphabet))]
				}
			}
			checkCanonicalizeHeaderKey(t, src)
		}
	}
	for _, s := range []string{
		"", "a", "-", "a-b", "-a-", "host", "HOST", "x-Y", "content-type", "CONTENT-LENGTH",
		"aaaaaaa-b", "aaaaaaaa-b", "aaaaaaa--bbbbbbbb", "x-forwarded-for", "sec-ch-ua-platform",
	} {
		checkCanonicalizeHeaderKey(t, []byte(s))
	}

	// The helper leaves its input as it was: FuzzCanonicalizeHeaderKey
	// passes it the fuzz engine's own bytes.
	src := []byte("content-type")
	checkCanonicalizeHeaderKey(t, src)
	if string(src) != "content-type" {
		t.Fatalf("checkCanonicalizeHeaderKey changed its input to %q", src)
	}
}

func checkCanonicalizeHeaderKey(t *testing.T, src []byte) {
	t.Helper()

	exp := append([]byte(nil), src...)
	canonicalizeHeaderKeyRef(exp)

	// Into a separate dst, whose bytes must all be written.
	dst := bytes.Repeat([]byte{'#'}, len(src)+1)
	orig := append([]byte(nil), src...)
	canonicalizeHeaderKey(dst[:len(src)], src)
	if !bytes.Equal(dst[:len(src)], exp) || dst[len(src)] != '#' {
		t.Fatalf("unexpected canonicalizeHeaderKey(dst, %q): %q. Expecting %q", orig, dst, exp)
	}
	if !bytes.Equal(src, orig) {
		t.Fatalf("canonicalizeHeaderKey changed its source %q to %q", orig, src)
	}

	// In place, on the copy: src may belong to the fuzz engine, which
	// forbids changing it.
	canonicalizeHeaderKey(orig, orig)
	if !bytes.Equal(orig, exp) {
		t.Fatalf("unexpected in-place canonicalizeHeaderKey(%q): %q. Expecting %q", src, orig, exp)
	}
}

func FuzzCanonicalizeHeaderKey(f *testing.F) {
	for _, s := range []string{"", "content-type", "X-FORWARDED-FOR", "a-b-c-d-e-f-g-h-i", "\xc1-\xe1a"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, src []byte) {
		checkCanonicalizeHeaderKey(t, src)
	})
}

// scanValueLineRef is the scanValueLine that the controlLanes scan replaced,
// kept as its reference.
func scanValueLineRef(b []byte) (lf int, valid bool) {
	valid = true
	i := 0
	for ; i+8 <= len(b); i += 8 {
		if !anyByteIsCTL(loadWord(b[i:])) {
			continue
		}
		for j := i; j < i+8; j++ {
			switch c := b[j]; {
			case c == '\n':
				return j, valid
			case c == '\r':
				if j+1 < len(b) && b[j+1] == '\n' {
					return j + 1, valid
				}
				valid = false
			case validHeaderValueByteTable[c] == 0:
				valid = false
			}
		}
	}
	for ; i < len(b); i++ {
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

// swarValueAlphabet weighs the bytes that value scanning treats specially.
const swarValueAlphabet = "ab \t\r\n\r\n\x00\x01\x1f\x7f\x80\xff:"

func TestScanValueLine(t *testing.T) {
	t.Parallel()

	rnd := rand.New(rand.NewPCG(3, 4))
	for n := range 41 {
		for range 3000 {
			b := make([]byte, n)
			for i := range b {
				switch rnd.IntN(8) {
				case 0:
					b[i] = byte(rnd.IntN(256))
				case 1, 2:
					b[i] = swarValueAlphabet[rnd.IntN(len(swarValueAlphabet))]
				default:
					b[i] = byte('a' + rnd.IntN(26))
				}
			}
			checkScanValueLine(t, b)
		}
	}
	for _, s := range []string{
		"", "\n", "\r", "\r\n", "foo\r\n", "foo\r", "foo\rbar\r\n", "a\tb\r\n", "aaaaaaa\r\n", "aaaaaaaa\r\n",
		"aaaaaaa\rx\n", "\x7f\r\n", "\x80\xff\r\n", "aaaaaaaaaaaaaaa\r", "aaaaaaaaaaaaaaa\n",
	} {
		checkScanValueLine(t, []byte(s))
	}
}

func checkScanValueLine(t *testing.T, b []byte) {
	t.Helper()

	lf, valid := scanValueLine(b)
	expLF, expValid := scanValueLineRef(b)
	if lf != expLF || valid != expValid {
		t.Fatalf("unexpected scanValueLine(%q): %d, %v. Expecting %d, %v", b, lf, valid, expLF, expValid)
	}
}

func FuzzScanValueLine(f *testing.F) {
	for _, s := range []string{"", "foo\r\n", "a\tb\rc\r\n", "\x7f\x80\r\n\r\n", "aaaaaaaaaaaaaaaa\n"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		checkScanValueLine(t, b)
	})
}

// caseInsensitiveCompareRef is the byte loop that caseInsensitiveCompare
// replaced, kept as its reference.
func caseInsensitiveCompareRef(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if toLowerTable[a[i]] != toLowerTable[b[i]] {
			return false
		}
	}
	return true
}

func TestFoldEqualWords(t *testing.T) {
	t.Parallel()

	for _, fills := range [][2]byte{{'a', 'a'}, {'A', 'a'}, {'-', '-'}, {0xc1, 0xc1}} {
		for _, pos := range []int{0, 3, 7} {
			for c1 := range 256 {
				for c2 := range 256 {
					var x, y [8]byte
					for i := range x {
						x[i], y[i] = fills[0], fills[1]
					}
					x[pos], y[pos] = byte(c1), byte(c2)
					exp := caseInsensitiveCompareRef(x[:], y[:])
					if got := foldEqualWords(loadWord(x[:]), loadWord(y[:])); got != exp {
						t.Fatalf("unexpected foldEqualWords(%q, %q): %v. Expecting %v", x[:], y[:], got, exp)
					}
				}
			}
		}
	}
}

// swarFoldAlphabet weighs the bytes that differ from a letter or from each
// other in the case bit alone.
const swarFoldAlphabet = "aAzZ@`[{^~-0\x01\x7f\x80\xc1\xe1\xff"

func TestCaseInsensitiveCompare(t *testing.T) {
	t.Parallel()

	rnd := rand.New(rand.NewPCG(7, 8))
	for n := range 41 {
		for range 3000 {
			a := make([]byte, n)
			for i := range a {
				a[i] = swarFoldAlphabet[rnd.IntN(len(swarFoldAlphabet))]
			}
			b := bytes.Clone(a)
			for range rnd.IntN(3) {
				if n > 0 {
					i := rnd.IntN(n)
					switch rnd.IntN(3) {
					case 0:
						b[i] ^= 0x20
					case 1:
						b[i] = swarFoldAlphabet[rnd.IntN(len(swarFoldAlphabet))]
					default:
						b[i] = byte(rnd.IntN(256))
					}
				}
			}
			checkCaseInsensitiveCompare(t, a, b)
		}
	}
}

func checkCaseInsensitiveCompare(t *testing.T, a, b []byte) {
	t.Helper()

	if got, exp := caseInsensitiveCompare(a, b), caseInsensitiveCompareRef(a, b); got != exp {
		t.Fatalf("unexpected caseInsensitiveCompare(%q, %q): %v. Expecting %v", a, b, got, exp)
	}
	for _, p := range [][]byte{b, b[:len(b)/2]} {
		exp := len(a) >= len(p) && caseInsensitiveCompareRef(a[:len(p)], p)
		if got := caseInsensitiveHasPrefix(a, p); got != exp {
			t.Fatalf("unexpected caseInsensitiveHasPrefix(%q, %q): %v. Expecting %v", a, p, got, exp)
		}
	}
}

func FuzzCaseInsensitiveCompare(f *testing.F) {
	f.Add([]byte("Content-Type"), []byte("content-type"))
	f.Add([]byte("@[`{"), []byte("`{@["))
	f.Add([]byte("\xc1\xe1"), []byte("\xe1\xc1"))
	f.Fuzz(func(t *testing.T, a, b []byte) {
		checkCaseInsensitiveCompare(t, a, b)
		// Equal-length pairs are rare in random input: also compare a with
		// a copy of itself that has some case bits flipped.
		c := bytes.Clone(a)
		for i := range c {
			if i%3 == 0 {
				c[i] ^= 0x20
			}
		}
		checkCaseInsensitiveCompare(t, a, c)
	})
}

// nextRef is headerScanner.next as it was before its key scan went a word at
// a time, kept as the reference for the whole scan.
func (s *headerScanner) nextRef() bool {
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

// checkHeaderScanner runs the scanner and its reference over data and fails
// at the first step where they differ in anything they report.
func checkHeaderScanner(t *testing.T, data []byte, request bool) {
	t.Helper()

	var s, ref headerScanner
	s.b = bytes.Clone(data) // folding rewrites the buffer
	ref.b = bytes.Clone(data)
	s.request, ref.request = request, request
	var raw, rawRef []byte
	s.raw, ref.raw = &raw, &rawRef
	for step := 0; ; step++ {
		ok, okRef := s.next(), ref.nextRef()
		if ok != okRef || s.r != ref.r || !bytes.Equal(s.key, ref.key) ||
			!bytes.Equal(s.value, ref.value) || s.keyHasSpace != ref.keyHasSpace ||
			s.valueValid != ref.valueValid || fmt.Sprint(s.err) != fmt.Sprint(ref.err) ||
			s.rawSaved != ref.rawSaved || !bytes.Equal(raw, rawRef) {
			t.Fatalf("headerScanner differs from its reference at step %d of %q:\n"+
				"got  %v r=%d key=%q value=%q space=%v valid=%v err=%v\n"+
				"want %v r=%d key=%q value=%q space=%v valid=%v err=%v",
				step, data, ok, s.r, s.key, s.value, s.keyHasSpace, s.valueValid, s.err,
				okRef, ref.r, ref.key, ref.value, ref.keyHasSpace, ref.valueValid, ref.err)
		}
		if !ok {
			return
		}
	}
}

// swarScannerAlphabet weighs the bytes that header scanning treats specially.
const swarScannerAlphabet = "aZ9-_: \t\r\n\r\n:\x00\x7f\x80\xff"

func TestHeaderScannerMatchesReference(t *testing.T) {
	t.Parallel()

	rnd := rand.New(rand.NewPCG(5, 6))
	for range 20000 {
		var data []byte
		for range 1 + rnd.IntN(4) {
			kl := rnd.IntN(20)
			for range kl {
				if rnd.IntN(10) == 0 {
					data = append(data, swarScannerAlphabet[rnd.IntN(len(swarScannerAlphabet))])
				} else {
					data = append(data, "abcXYZ019-"[rnd.IntN(10)])
				}
			}
			data = append(data, ':', ' ')
			for range rnd.IntN(24) {
				if rnd.IntN(6) == 0 {
					data = append(data, swarScannerAlphabet[rnd.IntN(len(swarScannerAlphabet))])
				} else {
					data = append(data, byte('a'+rnd.IntN(26)))
				}
			}
			data = append(data, "\r\n"...)
		}
		if rnd.IntN(4) != 0 {
			data = append(data, "\r\n"...)
		}
		checkHeaderScanner(t, data, rnd.IntN(2) == 0)
	}
}

func FuzzHeaderScannerMatchesReference(f *testing.F) {
	f.Add([]byte("Host: example.com\r\nUser-Agent: Go-http-client/1.1\r\nAccept-Encoding: gzip, deflate\r\n\r\n"), true)
	f.Add([]byte("Content-Type: text/html\r\nX Y: z\r\nFolded: a\r\n b\r\n\r\n"), false)
	f.Add([]byte("Accept-Language-Long-Key-Name: v\r\n:bad\r\n\r\n"), true)
	f.Fuzz(func(t *testing.T, data []byte, request bool) {
		checkHeaderScanner(t, data, request)
	})
}

func TestMatchByteMask(t *testing.T) {
	t.Parallel()

	for _, e := range []byte{0x00, ':', '-', 0x7f, 0x80, 0xff} {
		swarTestWords(t, func(word [8]byte, w uint64) {
			var exp uint64
			for i, c := range word {
				if c == e {
					exp |= 0x80 << (8 * i)
				}
			}
			if got := matchByteMask(w, e); got != exp {
				t.Fatalf("unexpected matchByteMask(%q, %#x): %#x. Expecting %#x", word[:], e, got, exp)
			}
		})
	}
}

func TestInvalidHeaderValueLanes(t *testing.T) {
	t.Parallel()

	swarTestWords(t, func(word [8]byte, w uint64) {
		var exp uint64
		for i, c := range word {
			if (c < 0x20 && c != '\t') || c == 0x7f {
				exp |= 0x80 << (8 * i)
			}
		}
		if got := invalidHeaderValueLanes(w); got != exp {
			t.Fatalf("unexpected invalidHeaderValueLanes(%q): %#x. Expecting %#x", word[:], got, exp)
		}
	})
}

func TestHeaderKeyLanes(t *testing.T) {
	t.Parallel()

	swarTestWords(t, func(word [8]byte, w uint64) {
		var exp uint64
		for i, c := range word {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' {
				exp |= 0x80 << (8 * i)
			}
		}
		if got := headerKeyLanes(w); got != exp {
			t.Fatalf("unexpected headerKeyLanes(%q): %#x. Expecting %#x", word[:], got, exp)
		}
	})
}

func TestArgEscapeMask(t *testing.T) {
	t.Parallel()

	swarTestWords(t, func(word [8]byte, w uint64) {
		want := bytes.IndexAny(word[:], "%+")
		if want < 0 {
			want = len(word)
		}
		if got := bits.TrailingZeros64(argEscapeMask(w)) >> 3; got != want {
			t.Fatalf("first escape in %q at %d, want %d", word, got, want)
		}
	})
}

func TestReplacePlusWord(t *testing.T) {
	t.Parallel()

	swarTestWords(t, func(word [8]byte, w uint64) {
		var exp [8]byte
		for i, c := range word {
			if c == '+' {
				exp[i] = ' '
			} else {
				exp[i] = c
			}
		}
		var got [8]byte
		storeWord(got[:], replacePlusWord(w))
		if got != exp {
			t.Fatalf("unexpected replacePlusWord(%q): %q. Expecting %q", word[:], got[:], exp[:])
		}
	})
}

// decodeArgRef is the byte-by-byte loop that the word-at-a-time decoder in
// args.go replaced, kept as its reference.
func decodeArgRef(dst, src []byte) []byte {
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch c {
		case '%':
			if i+2 >= len(src) {
				return append(dst, src[i:]...)
			}
			x1 := hex2intTable[src[i+1]]
			x2 := hex2intTable[src[i+2]]
			if x1 == 16 || x2 == 16 {
				dst = append(dst, '%')
			} else {
				dst = append(dst, x1<<4|x2)
				i += 2
			}
		case '+':
			dst = append(dst, ' ')
		default:
			dst = append(dst, c)
		}
	}
	return dst
}

func checkDecodeArgMatchesReference(t *testing.T, src []byte) {
	t.Helper()

	want := decodeArgRef(nil, src)

	firstIdx := -1
	for i, c := range src {
		if c == '%' || c == '+' {
			firstIdx = i
			break
		}
	}

	// Copy src before passing so fuzz inputs are never mutated and we verify
	// input immutability when dst != src.
	in := append([]byte(nil), src...)

	if got := decodeArgAppend(nil, in); !bytes.Equal(got, want) {
		t.Fatalf("decodeArgAppend(nil, %q) = %q, want %q", src, got, want)
	}
	if got := decodeArgAppendAt(nil, in, firstIdx); !bytes.Equal(got, want) {
		t.Fatalf("decodeArgAppendAt(nil, %q, %d) = %q, want %q", src, firstIdx, got, want)
	}
	if !bytes.Equal(in, src) {
		t.Fatalf("decoder mutated input slice: got %q, want %q", in, src)
	}

	// Exact-capacity dst: cap(dst) == len(want) < len(src) must reuse dst
	// without allocating when the decoded output fits (e.g. %XX shrinkage).
	exactBuf := make([]byte, 0, len(want))
	gotExact := decodeArgAppend(exactBuf, in)
	if !bytes.Equal(gotExact, want) {
		t.Fatalf("decodeArgAppend(exactCap, %q) = %q, want %q", src, gotExact, want)
	}
	if len(want) > 0 && &gotExact[0] != &exactBuf[:1][0] {
		t.Fatalf("decodeArgAppend(exactCap, %q) reallocated dst despite decoded len %d <= cap %d", src, len(want), cap(exactBuf))
	}

	// Non-empty dst prefix: pre-allocated, exact-decoded-cap, and tight-cap (forces slices.Grow).
	prefix := []byte("/p:")
	wantPref := append(append([]byte(nil), prefix...), want...)
	if got := decodeArgAppend(append(make([]byte, 0, len(prefix)+len(in)+8), prefix...), in); !bytes.Equal(got, wantPref) {
		t.Fatalf("decodeArgAppend(prefix, %q) = %q, want %q", src, got, wantPref)
	}
	exactPref := append(make([]byte, 0, len(wantPref)), prefix...)
	gotExactPref := decodeArgAppend(exactPref, in)
	if !bytes.Equal(gotExactPref, wantPref) {
		t.Fatalf("decodeArgAppend(exactPref, %q) = %q, want %q", src, gotExactPref, wantPref)
	}
	if &gotExactPref[0] != &exactPref[0] {
		t.Fatalf("decodeArgAppend(exactPref, %q) reallocated dst despite decoded len %d <= cap %d", src, len(wantPref), cap(exactPref))
	}
	tightPref := append([]byte(nil), prefix...)
	tightPref = tightPref[:len(prefix):len(prefix)]
	if got := decodeArgAppend(tightPref, in); !bytes.Equal(got, wantPref) {
		t.Fatalf("decodeArgAppend(tightPrefix, %q) = %q, want %q", src, got, wantPref)
	}

	// In-place decoding (dst aliases src[:0]).
	inPlace := append([]byte(nil), src...)
	if got := decodeArgAppend(inPlace[:0], inPlace); !bytes.Equal(got, want) {
		t.Fatalf("in-place decodeArgAppend(%q) = %q, want %q", src, got, want)
	}
	inPlace = append(inPlace[:0], src...)
	if got := decodeArgAppendAt(inPlace[:0], inPlace, firstIdx); !bytes.Equal(got, want) {
		t.Fatalf("in-place decodeArgAppendAt(%q, %d) = %q, want %q", src, firstIdx, got, want)
	}

	// Prefix-aliased overlap: dst = buf[:k], src = buf[k:].
	if len(src) > 0 {
		for _, k := range []int{1, 3} {
			buf := make([]byte, k+len(src))
			for j := range k {
				buf[j] = '/'
			}
			copy(buf[k:], src)
			wantAlias := append(append([]byte(nil), buf[:k]...), want...)
			if got := decodeArgAppend(buf[:k], buf[k:]); !bytes.Equal(got, wantAlias) {
				t.Fatalf("prefix-alias(k=%d) decodeArgAppend(%q) = %q, want %q", k, src, got, wantAlias)
			}
		}
	}
}

// swarDecodeAlphabet weighs '%' and '+' so random samples exercise escape runs
// and boundary positions heavily.
const swarDecodeAlphabet = "ab09AFaf%+/%20+z\x00\xff"

func TestDecodeArgMatchesReference(t *testing.T) {
	t.Parallel()

	// Exact nil preservation on empty inputs.
	if got := decodeArgAppend(nil, nil); got != nil {
		t.Fatalf("decodeArgAppend(nil, nil) = %#v, want nil", got)
	}
	if got := decodeArgAppend(nil, []byte{}); got != nil {
		t.Fatalf("decodeArgAppend(nil, []byte{}) = %#v, want nil", got)
	}
	if got := decodeArgAppendAt(nil, []byte("abc"), 3); string(got) != "abc" {
		t.Fatalf("decodeArgAppendAt(nil, \"abc\", 3) = %q, want \"abc\"", got)
	}

	// Both of the first two words contain an escape. The earlier word
	// wins even when its escape is in a higher lane.
	checkDecodeArgMatchesReference(t, []byte("abcdefg+%20abcdef"))
	checkDecodeArgMatchesReference(t, []byte("abcdefg%+abcdefgh"))

	// Exercise every possible first escape, including the overlap between
	// the last two words and the transition to the long-input scan.
	for n := 7; n <= 33; n++ {
		b := bytes.Repeat([]byte("a"), n)
		checkDecodeArgMatchesReference(t, b)
		for i := range b {
			b[i] = '+'
			checkDecodeArgMatchesReference(t, b)
			b[i] = '%'
			checkDecodeArgMatchesReference(t, b)
			b[i] = 'a'
		}
	}

	// Deterministic cases covering every branch of decodeArgAppend for len >= 32:
	// plain ASCII, '+'-only at key offsets, and '%' with/without earlier '+'.
	longPlain := bytes.Repeat([]byte("abcdefgh"), 6) // 48 B, no '%' or '+'
	checkDecodeArgMatchesReference(t, longPlain)
	for _, pos := range []int{0, 1, 7, 8, 9, 31, 32, 47} {
		b := append([]byte(nil), longPlain...)
		b[pos] = '+'
		checkDecodeArgMatchesReference(t, b)

		b2 := append([]byte(nil), longPlain...)
		b2[pos] = '%'
		if pos+2 < len(b2) {
			b2[pos+1], b2[pos+2] = '2', '0'
		}
		checkDecodeArgMatchesReference(t, b2)

		if pos > 0 {
			b3 := append([]byte(nil), b2...)
			b3[pos-1] = '+'
			checkDecodeArgMatchesReference(t, b3)
			b4 := append([]byte(nil), b2...)
			b4[0] = '+'
			checkDecodeArgMatchesReference(t, b4)
		}
		if pos+3 < len(b2) {
			b5 := append([]byte(nil), b2...)
			b5[pos+3] = '+'
			checkDecodeArgMatchesReference(t, b5)
		}
	}

	// An in-place word store past the first '%' would turn the final '+' into a space.
	for _, n := range []int{6, 14, 22} {
		checkDecodeArgMatchesReference(t, []byte("+abcdefghijklmnopqrstu"[:n]+"%+"))
	}

	// Vary the escape position across word boundaries. Decode '+' in the
	// literal prefix, but leave the trailing incomplete escape "%+" intact.
	for n := range 24 {
		src := []byte("%20" + "a+b+c+d+e+f+g+h+i+j+k+l+"[:n] + "%2Babcdefgh%+")
		checkDecodeArgMatchesReference(t, src)
	}

	rnd := rand.New(rand.NewPCG(7, 8))
	for length := range 48 {
		for range 80 {
			b := make([]byte, length)
			for i := range b {
				b[i] = swarDecodeAlphabet[rnd.IntN(len(swarDecodeAlphabet))]
			}
			checkDecodeArgMatchesReference(t, b)
		}
	}
}

func FuzzDecodeArgMatchesReference(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("plain_ascii_string_without_escapes_0123456789"))
	f.Add([]byte("hello+world%20%3A%2F%2Fexample.com"))
	f.Add([]byte("%%20%%%2g%g2%2%a%21a%+"))
	f.Add([]byte("D0%B4%20%D0%B0%D0%B2%D0%BB%D0%B4%D1%84%D1%8B%D0%B0%D0%BE"))
	f.Fuzz(func(t *testing.T, data []byte) {
		checkDecodeArgMatchesReference(t, data)
	})
}
