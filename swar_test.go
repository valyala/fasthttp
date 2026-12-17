package fasthttp

import (
	"bytes"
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

	// In place.
	canonicalizeHeaderKey(src, src)
	if !bytes.Equal(src, exp) {
		t.Fatalf("unexpected in-place canonicalizeHeaderKey(%q): %q. Expecting %q", orig, src, exp)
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
