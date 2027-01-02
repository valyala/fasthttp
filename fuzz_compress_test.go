package fasthttp

import (
	"bytes"
	"errors"
	"testing"
)

func fuzzCompress(codec uint8, data []byte, level int) (string, []byte) {
	switch codec % 4 {
	case 0:
		return "gzip", AppendGzipBytesLevel(nil, data, level)
	case 1:
		return "deflate", AppendDeflateBytesLevel(nil, data, level)
	case 2:
		return "br", AppendBrotliBytesLevel(nil, data, level)
	default:
		return "zstd", AppendZstdBytesLevel(nil, data, level)
	}
}

func FuzzBodyDecompression(f *testing.F) {
	for codec := range uint8(4) {
		_, data := fuzzCompress(codec, bytes.Repeat([]byte("compressible body"), 100), 1)
		f.Add(data, codec, uint16(64))
		f.Add(data[:len(data)/2], codec, uint16(4096))
		f.Add([]byte{}, codec, uint16(1))
	}
	// A malformed deflate stream can hit the size limit before reporting corruption.
	malformedDeflate := append([]byte{0x78, 0x01, 0x62, 0x41, 0, 0, 0x37}, make([]byte, 3170)...)
	f.Add(append(malformedDeflate, 'A'), uint8(1), uint16(252))
	f.Add([]byte("x-gzip"), uint8(4), uint16(10))
	f.Fuzz(func(t *testing.T, data []byte, codec uint8, limit uint16) {
		if len(data) > 16*1024 {
			return
		}
		// Levels outside of what the codecs support share a pooled writer with
		// the nearest level.
		encoding, valid := fuzzCompress(codec, data, int(limit%16)-4)
		fuzzAppendDecompressed(t, codec, valid, data, int(limit))
		if encoding == "gzip" && codec&4 != 0 {
			encoding = "X-Gzip" // An alias of gzip, see RFC 9110 section 8.4.1.3.
		}
		maxSize := int(limit) + 1 // Never invoke an unlimited decoder on fuzz input.
		var req Request
		var resp Response
		defer req.Reset()
		defer resp.Reset()
		req.Header.SetContentEncoding(encoding)
		resp.Header.SetContentEncoding(encoding)
		req.SetBody(data)
		got, err := req.BodyUncompressedWithLimit(maxSize)
		got = bytes.Clone(got)
		if len(data) == 0 && (err != nil || len(got) != 0) {
			t.Fatalf("%s empty request: %q, %v", encoding, got, err)
		}
		if err == nil && len(got) > maxSize {
			t.Fatalf("%s decoder exceeded limit: %d > %d", encoding, len(got), maxSize)
		}
		// Alternate the limits and exercise both public request/response paths.
		// Valid streams must still decode after a malformed or limited stream.
		for _, n := range []int{1, max(1, len(data)), maxSize, len(data) + 1} {
			resp.SetBody(valid)
			body, decodeErr := resp.BodyUncompressedWithLimit(n)
			if len(data) > n {
				if !errors.Is(decodeErr, ErrBodyTooLarge) {
					t.Fatalf("%s: expected body limit error, got %v", encoding, decodeErr)
				}
			} else if decodeErr != nil || !bytes.Equal(body, data) {
				t.Fatalf("%s round trip after decoder reuse: err=%v", encoding, decodeErr)
			}
			fuzzUnencodedLimit(t, data, n)
		}
		resp.SetBody(data)
		again, againErr := resp.BodyUncompressedWithLimit(maxSize)
		// For malformed input, the decoder may reach the size limit or a corrupt
		// section first. Both paths must reject it; successful results must match.
		if (err == nil) != (againErr == nil) || (err == nil && !bytes.Equal(got, again)) {
			t.Fatalf("%s pooled request/response decoding changed result: %v vs %v", encoding, err, againErr)
		}
	})
}

// The limit also applies to a body that has no encoding to remove.
func fuzzUnencodedLimit(t *testing.T, data []byte, limit int) {
	t.Helper()
	var req Request
	var resp Response
	defer req.Reset()
	defer resp.Reset()
	for _, stream := range []bool{false, true} {
		if stream {
			req.SetBodyStream(bytes.NewReader(data), -1)
			resp.SetBodyStream(bytes.NewReader(data), len(data))
		} else {
			req.SetBody(data)
			resp.SetBody(data)
		}
		for _, uncompressed := range []func(int) ([]byte, error){req.BodyUncompressedWithLimit, resp.BodyUncompressedWithLimit} {
			body, err := uncompressed(limit)
			if len(data) > limit {
				if !errors.Is(err, ErrBodyTooLarge) {
					t.Fatalf("stream=%v: %d bytes with limit %d: %v", stream, len(data), limit, err)
				}
			} else if err != nil || !bytes.Equal(body, data) {
				t.Fatalf("stream=%v: got %q, %v, want %q", stream, body, err, data)
			}
		}
	}
}

// Without a limit gzip and deflate are read directly into the spare capacity
// of dst. Whatever its size, dst must keep its prefix and gain only the body.
func fuzzAppendDecompressed(t *testing.T, codec uint8, valid, want []byte, spare int) {
	t.Helper()
	var decode func(dst, src []byte) ([]byte, error)
	switch codec % 4 {
	case 0:
		decode = AppendGunzipBytes
	case 1:
		decode = AppendInflateBytes
	default:
		return
	}
	const prefix = "prefix"
	for _, n := range []int{0, spare, len(want), len(want) + 1} {
		dst := append(make([]byte, 0, len(prefix)+n), prefix...)
		got, err := decode(dst, valid)
		if err != nil || string(got[:len(prefix)]) != prefix || !bytes.Equal(got[len(prefix):], want) {
			t.Fatalf("codec %d with %d spare bytes: err=%v got=%q want=%q", codec%4, n, err, got, want)
		}
		got, err = decode(dst, valid[:len(valid)-1])
		if err == nil || !bytes.HasPrefix(got, []byte(prefix)) {
			t.Fatalf("codec %d with %d spare bytes: truncated stream gave %q, %v", codec%4, n, got, err)
		}
	}
}
