package fasthttp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"math/bits"
	"slices"
	"sync"
)

const (
	argsNoValue  = true
	argsHasValue = false
)

// AcquireArgs returns an empty Args object from the pool.
//
// The returned Args may be returned to the pool with ReleaseArgs
// when no longer needed. This allows reducing GC load.
func AcquireArgs() *Args {
	return argsPool.Get().(*Args) //nolint:forcetypeassert
}

// ReleaseArgs returns the object acquired via AcquireArgs to the pool.
//
// Do not access the released Args object, otherwise data races may occur.
func ReleaseArgs(a *Args) {
	a.Reset()
	argsPool.Put(a)
}

var argsPool = &sync.Pool{
	New: func() any {
		return &Args{}
	},
}

// Args represents query arguments.
//
// It is forbidden copying Args instances. Create new instances instead
// and use CopyTo().
//
// Args instance MUST NOT be used from concurrently running goroutines.
type Args struct {
	noCopy noCopy

	args []argsKV
	buf  []byte
}

type argsKV struct {
	key             []byte
	value           []byte
	noValue         bool
	receivedTrailer bool // Parsed request trailers stay out of the header section.
}

// Reset clears query args.
func (a *Args) Reset() {
	a.args = a.args[:0]
}

// CopyTo copies all args to dst.
func (a *Args) CopyTo(dst *Args) {
	dst.args = copyArgs(dst.args, a.args)
}

// All returns an iterator over key-value pairs from args.
//
// The key and value may invalid outside the iteration loop.
// Make copies if you need to use them after the loop ends.
//
// Making modifications to the Args during the iteration loop leads to undefined
// behavior and can cause panics.
func (a *Args) All() iter.Seq2[[]byte, []byte] {
	return func(yield func([]byte, []byte) bool) {
		for i := range a.args {
			if !yield(a.args[i].key, a.args[i].value) {
				break
			}
		}
	}
}

// VisitAll calls f for each existing arg.
//
// f must not retain references to key and value after returning.
// Make key and/or value copies if you need storing them after returning.
//
// Deprecated: Use All instead.
func (a *Args) VisitAll(f func(key, value []byte)) {
	a.All()(func(key, value []byte) bool {
		f(key, value)
		return true
	})
}

// Len returns the number of query args.
func (a *Args) Len() int {
	return len(a.args)
}

// Parse parses the given string containing query args.
func (a *Args) Parse(s string) {
	a.buf = append(a.buf[:0], s...)
	a.ParseBytes(a.buf)
}

// ParseBytes parses the given b containing query args.
func (a *Args) ParseBytes(b []byte) {
	a.Reset()

	var s argsScanner
	s.b = b

	var kv *argsKV
	a.args, kv = allocArg(a.args)
	for s.next(kv) {
		if len(kv.key) > 0 || len(kv.value) > 0 {
			a.args, kv = allocArg(a.args)
		}
	}
	a.args = releaseArg(a.args)
}

// String returns string representation of query args.
func (a *Args) String() string {
	return string(a.QueryString())
}

// QueryString returns query string for the args.
//
// The returned value is valid until the Args is reused or released (ReleaseArgs).
// Do not store references to the returned value. Make copies instead.
func (a *Args) QueryString() []byte {
	a.buf = a.AppendBytes(a.buf[:0])
	return a.buf
}

// Sort sorts Args by key and then value using 'f' as comparison function.
//
// f must return a negative value, zero, or a positive value when x is less
// than, equal to, or greater than y, respectively.
// For example args.Sort(bytes.Compare).
func (a *Args) Sort(f func(x, y []byte) int) {
	slices.SortStableFunc(a.args, func(x, y argsKV) int {
		n := f(x.key, y.key)
		if n == 0 {
			return f(x.value, y.value)
		}
		return n
	})
}

// SortKeys sorts Args by key only using 'f' as comparison function.
//
// f must return a negative value, zero, or a positive value when x is less
// than, equal to, or greater than y, respectively.
// For example args.SortKeys(bytes.Compare).
func (a *Args) SortKeys(f func(x, y []byte) int) {
	slices.SortStableFunc(a.args, func(x, y argsKV) int {
		return f(x.key, y.key)
	})
}

// AppendBytes appends query string to dst and returns the extended dst.
func (a *Args) AppendBytes(dst []byte) []byte {
	args := a.args
	for i, n := 0, len(args); i < n; i++ {
		kv := &args[i]
		dst = AppendQuotedArg(dst, kv.key)
		if !kv.noValue {
			dst = append(dst, '=')
			if len(kv.value) > 0 {
				dst = AppendQuotedArg(dst, kv.value)
			}
		}
		if i+1 < n {
			dst = append(dst, '&')
		}
	}
	return dst
}

// WriteTo writes query string to w.
//
// WriteTo implements io.WriterTo interface.
func (a *Args) WriteTo(w io.Writer) (int64, error) {
	b := a.QueryString()
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	return int64(n), err
}

// Del deletes argument with the given key from query args.
func (a *Args) Del(key string) {
	a.args = delAllArgs(a.args, key)
}

// DelBytes deletes argument with the given key from query args.
func (a *Args) DelBytes(key []byte) {
	a.args = delAllArgs(a.args, b2s(key))
}

// Add adds 'key=value' argument.
//
// Multiple values for the same key may be added.
func (a *Args) Add(key, value string) {
	a.args = appendArg(a.args, key, value, argsHasValue)
}

// AddBytesK adds 'key=value' argument.
//
// Multiple values for the same key may be added.
func (a *Args) AddBytesK(key []byte, value string) {
	a.args = appendArg(a.args, b2s(key), value, argsHasValue)
}

// AddBytesV adds 'key=value' argument.
//
// Multiple values for the same key may be added.
func (a *Args) AddBytesV(key string, value []byte) {
	a.args = appendArg(a.args, key, b2s(value), argsHasValue)
}

// AddBytesKV adds 'key=value' argument.
//
// Multiple values for the same key may be added.
func (a *Args) AddBytesKV(key, value []byte) {
	a.args = appendArg(a.args, b2s(key), b2s(value), argsHasValue)
}

// AddNoValue adds only 'key' as argument without the '='.
//
// Multiple values for the same key may be added.
func (a *Args) AddNoValue(key string) {
	a.args = appendArg(a.args, key, "", argsNoValue)
}

// AddBytesKNoValue adds only 'key' as argument without the '='.
//
// Multiple values for the same key may be added.
func (a *Args) AddBytesKNoValue(key []byte) {
	a.args = appendArg(a.args, b2s(key), "", argsNoValue)
}

// Set replaces all values for key with the given value.
func (a *Args) Set(key, value string) {
	a.args = setArg(a.args, key, value, argsHasValue)
}

// SetBytesK sets 'key=value' argument.
func (a *Args) SetBytesK(key []byte, value string) {
	a.args = setArg(a.args, b2s(key), value, argsHasValue)
}

// SetBytesV sets 'key=value' argument.
func (a *Args) SetBytesV(key string, value []byte) {
	a.args = setArg(a.args, key, b2s(value), argsHasValue)
}

// SetBytesKV sets 'key=value' argument.
func (a *Args) SetBytesKV(key, value []byte) {
	a.args = setArgBytes(a.args, key, value, argsHasValue)
}

// SetNoValue sets only 'key' as argument without the '='.
//
// Only key in argument, like key1&key2.
func (a *Args) SetNoValue(key string) {
	a.args = setArg(a.args, key, "", argsNoValue)
}

// SetBytesKNoValue sets 'key' argument.
func (a *Args) SetBytesKNoValue(key []byte) {
	a.args = setArg(a.args, b2s(key), "", argsNoValue)
}

// Peek returns query arg value for the given key.
//
// The returned value is valid until the Args is reused or released (ReleaseArgs).
// Do not store references to the returned value. Make copies instead.
func (a *Args) Peek(key string) []byte {
	return peekArgStr(a.args, key)
}

// PeekBytes returns query arg value for the given key.
//
// The returned value is valid until the Args is reused or released (ReleaseArgs).
// Do not store references to the returned value. Make copies instead.
func (a *Args) PeekBytes(key []byte) []byte {
	return peekArgBytes(a.args, key)
}

// PeekMulti returns all the arg values for the given key.
func (a *Args) PeekMulti(key string) [][]byte {
	var values [][]byte
	for k, v := range a.All() {
		if string(k) == key {
			values = append(values, v)
		}
	}
	return values
}

// PeekMultiBytes returns all the arg values for the given key.
func (a *Args) PeekMultiBytes(key []byte) [][]byte {
	return a.PeekMulti(b2s(key))
}

// Has returns true if the given key exists in Args.
func (a *Args) Has(key string) bool {
	return hasArg(a.args, key)
}

// HasBytes returns true if the given key exists in Args.
func (a *Args) HasBytes(key []byte) bool {
	return hasArg(a.args, b2s(key))
}

// ErrNoArgValue is returned when Args value with the given key is missing.
var ErrNoArgValue = errors.New("fasthttp: no args value for the given key")

// GetUint returns uint value for the given key.
func (a *Args) GetUint(key string) (int, error) {
	value := a.Peek(key)
	if len(value) == 0 {
		return -1, ErrNoArgValue
	}
	return ParseUint(value)
}

// SetUint sets uint value for the given key.
func (a *Args) SetUint(key string, value int) {
	a.buf = AppendUint(a.buf[:0], value)
	a.SetBytesV(key, a.buf)
}

// SetUintBytes sets uint value for the given key.
func (a *Args) SetUintBytes(key []byte, value int) {
	a.SetUint(b2s(key), value)
}

// GetUintOrZero returns uint value for the given key.
//
// Zero (0) is returned on error.
func (a *Args) GetUintOrZero(key string) int {
	n, err := a.GetUint(key)
	if err != nil {
		n = 0
	}
	return n
}

// GetUfloat returns ufloat value for the given key.
func (a *Args) GetUfloat(key string) (float64, error) {
	value := a.Peek(key)
	if len(value) == 0 {
		return -1, ErrNoArgValue
	}
	return ParseUfloat(value)
}

// GetUfloatOrZero returns ufloat value for the given key.
//
// Zero (0) is returned on error.
func (a *Args) GetUfloatOrZero(key string) float64 {
	f, err := a.GetUfloat(key)
	if err != nil {
		f = 0
	}
	return f
}

// GetBool returns boolean value for the given key.
//
// true is returned for "1", "t", "T", "true", "TRUE", "True", "y", "yes", "Y", "YES", "Yes",
// otherwise false is returned.
func (a *Args) GetBool(key string) bool {
	switch string(a.Peek(key)) {
	// Support the same true cases as strconv.ParseBool
	// See: https://github.com/golang/go/blob/4e1b11e2c9bdb0ddea1141eed487be1a626ff5be/src/strconv/atob.go#L12
	// and Y and Yes versions.
	case "1", "t", "T", "true", "TRUE", "True", "y", "yes", "Y", "YES", "Yes":
		return true
	default:
		return false
	}
}

func copyArgs(dst, src []argsKV) []argsKV {
	dst = resizeArgs(dst, len(src))
	for i := range src {
		copyArg(&dst[i], &src[i])
	}
	return dst
}

// copyArgsSize is copyArgs that also returns the number of bytes copied.
func copyArgsSize(dst, src []argsKV) ([]argsKV, int) {
	dst = resizeArgs(dst, len(src))
	size := 0
	for i := range src {
		copyArg(&dst[i], &src[i])
		size += len(src[i].key) + len(src[i].value)
	}
	return dst, size
}

// resizeArgs returns dst with n args, keeping the buffers of all its args.
func resizeArgs(dst []argsKV, n int) []argsKV {
	if cap(dst) < n {
		tmp := make([]argsKV, n)
		dstLen := len(dst)
		dst = dst[:cap(dst)] // copy all of dst.
		copy(tmp, dst)
		for i := dstLen; i < len(tmp); i++ {
			// Make sure nothing is nil.
			tmp[i].key = []byte{}
			tmp[i].value = []byte{}
		}
		dst = tmp
	}
	return dst[:n]
}

func copyArg(dst, src *argsKV) {
	dst.key = append(dst.key[:0], src.key...)
	if src.noValue {
		dst.value = dst.value[:0]
	} else {
		dst.value = append(dst.value[:0], src.value...)
	}
	dst.noValue = src.noValue
	dst.receivedTrailer = src.receivedTrailer
}

func delAllArgs(args []argsKV, key string) []argsKV {
	for i := range args {
		if key != string(args[i].key) {
			continue
		}
		write := i
		for read := i + 1; read < len(args); read++ {
			if key != string(args[read].key) {
				// Keep the removed entries' buffers available for reuse.
				args[write], args[read] = args[read], args[write]
				write++
			}
		}
		return args[:write]
	}
	return args
}

func delAllArgsCaseInsensitive(args []argsKV, key []byte) []argsKV {
	for i := range args {
		if !caseInsensitiveCompare(args[i].key, key) {
			continue
		}
		write := i
		for read := i + 1; read < len(args); read++ {
			if !caseInsensitiveCompare(args[read].key, key) {
				// Keep the removed entries' buffers available for reuse.
				args[write], args[read] = args[read], args[write]
				write++
			}
		}
		return args[:write]
	}
	return args
}

func setArgBytes(h []argsKV, key, value []byte, noValue bool) []argsKV {
	return setArg(h, b2s(key), b2s(value), noValue)
}

func setArgBytesCaseInsensitive(h []argsKV, key, value []byte) []argsKV {
	for i := range h {
		kv := &h[i]
		if caseInsensitiveCompare(kv.key, key) {
			kv.key = append(kv.key[:0], key...)
			kv.value = append(kv.value[:0], value...)
			kv.noValue = argsHasValue
			kv.receivedTrailer = false
			tail := delAllArgsCaseInsensitive(h[i+1:], key)
			return h[:i+1+len(tail)]
		}
	}
	return appendArgBytes(h, key, value, argsHasValue)
}

func setArg(h []argsKV, key, value string, noValue bool) []argsKV {
	n := len(h)
	for i := range n {
		kv := &h[i]
		if key == string(kv.key) {
			if noValue {
				kv.value = kv.value[:0]
			} else {
				kv.value = append(kv.value[:0], value...)
			}
			kv.noValue = noValue
			kv.receivedTrailer = false
			tail := delAllArgs(h[i+1:], b2s(kv.key))
			return h[:i+1+len(tail)]
		}
	}
	return appendArg(h, key, value, noValue)
}

func appendArgBytes(h []argsKV, key, value []byte, noValue bool) []argsKV {
	return appendArg(h, b2s(key), b2s(value), noValue)
}

// appendArgNormalized stores a parsed header field, canonicalizing the key
// while it is copied so the source bytes stay untouched.
func appendArgNormalized(args []argsKV, key, value []byte, disableNormalizing bool) []argsKV {
	var kv *argsKV
	args, kv = allocArg(args)
	if disableNormalizing {
		kv.key = append(kv.key[:0], key...)
	} else {
		// Grown as append would, but not copied: canonicalizeHeaderKey
		// writes every byte.
		kv.key = slices.Grow(kv.key[:0], len(key))[:len(key)]
		canonicalizeHeaderKey(kv.key, key)
	}
	kv.value = append(kv.value[:0], value...)
	kv.noValue = argsHasValue
	kv.receivedTrailer = false
	return args
}

func appendArg(args []argsKV, key, value string, noValue bool) []argsKV {
	var kv *argsKV
	args, kv = allocArg(args)
	kv.key = append(kv.key[:0], key...)
	if noValue {
		kv.value = kv.value[:0]
	} else {
		kv.value = append(kv.value[:0], value...)
	}
	kv.noValue = noValue
	kv.receivedTrailer = false
	return args
}

func allocArg(h []argsKV) ([]argsKV, *argsKV) {
	n := len(h)
	if cap(h) > n {
		h = h[:n+1]
	} else {
		h = append(h, argsKV{
			value: []byte{},
		})
	}
	return h, &h[n]
}

func releaseArg(h []argsKV) []argsKV {
	return h[:len(h)-1]
}

func hasArg(h []argsKV, key string) bool {
	for i, n := 0, len(h); i < n; i++ {
		kv := &h[i]
		if key == string(kv.key) {
			return true
		}
	}
	return false
}

func peekArgBytes(h []argsKV, k []byte) []byte {
	for i, n := 0, len(h); i < n; i++ {
		kv := &h[i]
		if bytes.Equal(kv.key, k) {
			return kv.value
		}
	}
	return nil
}

func peekArgBytesCaseInsensitive(h []argsKV, k []byte) []byte {
	for i := range h {
		kv := &h[i]
		if caseInsensitiveCompare(kv.key, k) {
			return kv.value
		}
	}
	return nil
}

func peekArgStr(h []argsKV, k string) []byte {
	for i, n := 0, len(h); i < n; i++ {
		kv := &h[i]
		if string(kv.key) == k {
			return kv.value
		}
	}
	return nil
}

func peekArgStrExists(h []argsKV, k string) ([]byte, bool) {
	for i, n := 0, len(h); i < n; i++ {
		kv := &h[i]
		if string(kv.key) == k {
			return kv.value, true
		}
	}
	return nil, false
}

type argsScanner struct {
	b []byte
}

func (s *argsScanner) next(kv *argsKV) bool {
	if len(s.b) == 0 {
		return false
	}
	kv.noValue = argsHasValue

	isKey := true
	k := 0
	// esc is where the first '%' or '+' of the key or value being scanned
	// sits, relative to its start, so decoding needn't search for it again.
	esc := -1
	for i, c := range s.b {
		t := argsScanTable[c]
		if t == 0 {
			// Neither a separator nor an escape, as most bytes are.
			continue
		}
		switch t {
		case '%': // '%' or '+'
			if esc < 0 {
				esc = i - k
			}
		case '=':
			if isKey {
				isKey = false
				kv.key = decodeArgAppendAt(kv.key[:0], s.b[:i], esc)
				k = i + 1
				esc = -1
			}
		default: // '&'
			if isKey {
				kv.key = decodeArgAppendAt(kv.key[:0], s.b[:i], esc)
				kv.value = kv.value[:0]
				kv.noValue = argsNoValue
			} else {
				kv.value = decodeArgAppendAt(kv.value[:0], s.b[k:i], esc)
			}
			s.b = s.b[i+1:]
			return true
		}
	}

	if isKey {
		kv.key = decodeArgAppendAt(kv.key[:0], s.b, esc)
		kv.value = kv.value[:0]
		kv.noValue = argsNoValue
	} else {
		kv.value = decodeArgAppendAt(kv.value[:0], s.b[k:], esc)
	}
	s.b = s.b[len(s.b):]
	return true
}

func decodeArgAppend(dst, src []byte) []byte {
	if len(src) < 8 {
		for i, c := range src {
			if c == '%' || c == '+' {
				return decodeArgAppendSlow(dst, src, i)
			}
		}
		return append(dst, src...)
	}
	if len(src) < 32 {
		last := len(src) - 8
		i := 0
		// Test the first two words together, but keep their positions
		// separate so the first escape in src wins.
		if len(src) > 16 {
			a := argEscapeMask(loadWord(src))
			b := argEscapeMask(loadWord(src[8:]))
			if a|b != 0 {
				if a != 0 {
					return decodeArgAppendSlow(dst, src, bits.TrailingZeros64(a)>>3)
				}
				return decodeArgAppendSlow(dst, src, 8+(bits.TrailingZeros64(b)>>3))
			}
			i = 16
		}
		if i < last {
			if m := argEscapeMask(loadWord(src[i:])); m != 0 {
				return decodeArgAppendSlow(dst, src, i+(bits.TrailingZeros64(m)>>3))
			}
		}
		// Overlapping bytes were checked above and contain neither escape.
		if m := argEscapeMask(loadWord(src[last:])); m != 0 {
			return decodeArgAppendSlow(dst, src, last+(bits.TrailingZeros64(m)>>3))
		}
		return append(dst, src...)
	}

	idxPercent := bytes.IndexByte(src, '%')
	if idxPercent < 0 {
		if idxPlus := bytes.IndexByte(src, '+'); idxPlus >= 0 {
			return decodeArgAppendSlow(dst, src, idxPlus)
		}
		return append(dst, src...)
	}
	if idxPercent > 0 {
		if idxPercent <= 8 {
			if m := matchByteMask(loadWord(src), '+'); m != 0 {
				if idxPlus := bits.TrailingZeros64(m) >> 3; idxPlus < idxPercent {
					return decodeArgAppendSlow(dst, src, idxPlus)
				}
			}
		} else if idxPlus := bytes.IndexByte(src[:idxPercent], '+'); idxPlus >= 0 {
			return decodeArgAppendSlow(dst, src, idxPlus)
		}
	}
	return decodeArgAppendSlow(dst, src, idxPercent)
}

// decodeArgAppendAt is decodeArgAppend for a src whose first '%' or '+' is
// known to be at idx, or which has none if idx is negative.
// The slow path is kept out of line so the plain-text fast path inlines into
// argsScanner.next.
func decodeArgAppendAt(dst, src []byte, idx int) []byte {
	if idx < 0 || idx >= len(src) {
		// fast path: src doesn't contain encoded chars
		return append(dst, src...)
	}
	return decodeArgAppendSlow(dst, src, idx)
}

// decodeArgAppendSlow decodes src starting at idx (0 <= idx < len(src)),
// reusing dst without growing it unless the decoded output exceeds cap(dst).
func decodeArgAppendSlow(dst, src []byte, idx int) []byte {
	if idx > 0 {
		dst = append(dst, src[:idx]...)
	}
	n := uint(len(src))
	i := uint(idx)
	for {
		out := dst[:cap(dst)]
		w := uint(len(dst))
		lim := uint(len(out))
		for i < n && w < lim {
			stop := n
			if rem := lim - w; rem < n-i {
				stop = i + rem
			}
		decode:
			for i < stop {
				c := src[i]
				// Consume consecutive escapes without entering the literal loop.
				for c == '%' {
					if i+2 >= n {
						return append(out[:w], src[i:]...)
					}
					x2 := hex2intTable[src[i+2]]
					x1 := hex2intTable[src[i+1]]
					if x1|x2 >= 16 {
						out[w] = '%'
						w++
						i++
					} else {
						out[w] = x1<<4 | x2
						w++
						i += 3
					}

					if i >= stop {
						continue decode
					}
					c = src[i]
				}
				if i+8 > stop || src[i+1] == '%' {
					out[w] = unquotePlus(c)
					w++
					i++
					continue
				}
				// For short runs avoid the word scan. The first two bytes are literal.
				if src[i+2] == '%' || src[i+3] == '%' {
					out[w] = unquotePlus(c)
					out[w+1] = unquotePlus(src[i+1])
					w += 2
					i += 2
					if src[i] != '%' {
						out[w] = unquotePlus(src[i])
						w++
						i++
					}
					continue
				}
				if src[i+4] == '%' || src[i+5] == '%' {
					out[w] = unquotePlus(c)
					out[w+1] = unquotePlus(src[i+1])
					out[w+2] = unquotePlus(src[i+2])
					out[w+3] = unquotePlus(src[i+3])
					i += 4
					w += 4
					if src[i] != '%' {
						out[w] = unquotePlus(src[i])
						w++
						i++
					}
					continue
				}
				for i+8 <= stop {
					word := loadWord(src[i:])
					m := matchByteMask(word, '%')
					if m != 0 {
						// Copy only the prefix before the first '%'. In-place
						// decoding must leave the rest of the input untouched.
						size := uint(bits.TrailingZeros64(m) >> 3)
						word = replacePlusWord(word)
						if size >= 4 {
							// Two overlapping stores cover exactly the 4–7 literal bytes.
							shift := (size - 4) * 8
							binary.LittleEndian.PutUint32(out[w:], uint32(word&0xffffffff))
							binary.LittleEndian.PutUint32(out[w+size-4:], uint32(word>>shift&0xffffffff))
						} else {
							for j := range size {
								out[w+j] = byte(word & 255)
								word >>= 8
							}
						}
						i += size
						w += size
						break
					}
					storeWord(out[w:], replacePlusWord(word))
					i += 8
					w += 8
				}
			}
		}
		dst = out[:w]
		if i >= n {
			return dst
		}
		// At least ceil((n-i)/3) decoded bytes remain since every '%XX' yields 1 byte.
		dst = slices.Grow(dst, int((n-i+2)/3))
	}
}

func unquotePlus(c byte) byte {
	if c == '+' {
		return ' '
	}
	return c
}

// decodeArgAppendNoPlus is almost identical to decodeArgAppend, but it doesn't
// substitute '+' with ' '.
//
// The function is copy-pasted from decodeArgAppend due to the performance
// reasons only.
func decodeArgAppendNoPlus(dst, src []byte) []byte {
	idx := bytes.IndexByte(src, '%')
	if idx < 0 {
		// fast path: src doesn't contain encoded chars
		return append(dst, src...)
	}
	dst = append(dst, src[:idx]...)

	// slow path
	for i := uint(idx); i < uint(len(src)); i++ {
		c := src[i]
		if c == '%' {
			end := i + 3
			if end > uint(len(src)) {
				return append(dst, src[i:]...)
			}
			chunk := src[i:end]
			x2 := hex2intTable[chunk[2]]
			x1 := hex2intTable[chunk[1]]
			if x1 == 16 || x2 == 16 {
				dst = append(dst, '%')
			} else {
				dst = append(dst, x1<<4|x2)
				i += 2
			}
		} else {
			dst = append(dst, c)
		}
	}
	return dst
}

func peekAllArgBytesToDst(dst [][]byte, h []argsKV, k []byte) [][]byte {
	for i, n := 0, len(h); i < n; i++ {
		kv := &h[i]
		if bytes.Equal(kv.key, k) {
			dst = append(dst, kv.value)
		}
	}
	return dst
}
