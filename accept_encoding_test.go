package fasthttp

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

func TestRequestHeaderHasAcceptEncodingTokens(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, header, encoding string
		want                   bool
	}{
		{"first", "gzip,br", "gzip", true},
		{"no_space", "br,gzip", "gzip", true},
		{"ows", "br,\t gzip \t,deflate", "gzip", true},
		{"mixed_case", "br,GZip", "gzip", true},
		{"mixed_case_query", "gzip,br", "GZIP", true},
		{"caret_token", "x^codec", "X^CODEC", true},
		{"tilde_token", "x~codec", "X~CODEC", true},
		{"caret_is_not_tilde", "x^codec", "x~codec", false},
		{"tilde_is_not_caret", "x~codec", "x^codec", false},
		{"later_token", "xgzip, gzip", "gzip", true},
		{"later_token_after_prefix", "gzip-extra, gzip", "gzip", true},
		{"suffix_only", "xgzip,br", "gzip", false},
		{"prefix_only", "gzip-extra,br", "gzip", false},
		{"internal_space", "g zip,br", "gzip", false},
		{"absent", "br,deflate", "gzip", false},
		{"empty_header", "", "gzip", false},
		{"quality_unchanged", "gzip;q=0", "gzip", false},
		{"quality_accepted", "gzip;q=0.5", "gzip", true},
		{"quality_one", "br, gzip;q=1.0", "gzip", true},
		{"quality_smallest", "gzip;q=0.001", "gzip", true},
		{"quality_ows", "br, gzip \t; q=0.8", "gzip", true},
		{"quality_upper_case_name", "gzip;Q=0.8", "gzip", true},
		{"quality_zero_decimals", "gzip;q=0.000", "gzip", false},
		{"quality_zero_leading_dot", "gzip;q=.0", "gzip", false},
		{"quality_leading_dot", "gzip;q=.2", "gzip", true},
		{"quality_malformed_weight_ignored", "gzip;q=00", "gzip", true},
		{"quality_zero_ows", "br, gzip ; q=0", "gzip", false},
		{"quality_zero_upper_case_name", "gzip;Q=0.0", "gzip", false},
		{"quality_zero_other_coding", "gzip, br;q=0", "gzip", true},
		{"quality_zero_this_coding", "gzip;q=0, br", "br", true},
		{"quality_zero_then_accepted", "gzip;q=0, gzip", "gzip", true},
		{"quality_zero_then_positive", "gzip;q=0, gzip;q=1", "gzip", true},
		{"quality_zero_then_upper_case", "gzip;q=0, GZIP;Q=0.5", "gzip", true},
		{"quality_prefix_only", "gzip-extra;q=1, br", "gzip", false},
		{"wildcard_unchanged", "*", "gzip", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var h RequestHeader
			h.Set(HeaderAcceptEncoding, tc.header)
			if got := h.HasAcceptEncoding(tc.encoding); got != tc.want {
				t.Errorf("HasAcceptEncoding(%q, %q) = %v, want %v", tc.header, tc.encoding, got, tc.want)
			}
			if got := h.HasAcceptEncodingBytes([]byte(tc.encoding)); got != tc.want {
				t.Errorf("HasAcceptEncodingBytes(%q, %q) = %v, want %v", tc.header, tc.encoding, got, tc.want)
			}
		})
	}
}

func TestRequestHeaderHasAcceptEncodingRepeatedField(t *testing.T) {
	t.Parallel()

	var h RequestHeader
	wire := "GET / HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: deflate\r\nAccept-Encoding: gzip;q=0\r\nAccept-Encoding: br\r\n\r\n"
	if err := h.Read(bufio.NewReader(strings.NewReader(wire))); err != nil {
		t.Fatal(err)
	}
	for encoding, want := range map[string]bool{"deflate": true, "gzip": false, "br": true, "zstd": false} {
		if got := h.HasAcceptEncoding(encoding); got != want {
			t.Errorf("HasAcceptEncoding(%q) = %v, want %v", encoding, got, want)
		}
	}
}

func TestCompressHandlerAcceptEncodingTokens(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("content coding token test ", 100)
	handler := CompressHandler(func(ctx *RequestCtx) {
		ctx.SetBodyString(body)
	})
	for _, acceptEncoding := range []string{"br,gzip", "br,\t GZip \t", "xgzip, gzip", "gzip;q=1.0, identity; q=0.5, *;q=0"} {
		t.Run(acceptEncoding, func(t *testing.T) {
			t.Parallel()

			var ctx RequestCtx
			wire := "GET / HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: " + acceptEncoding + "\r\n\r\n"
			if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(wire))); err != nil {
				t.Fatal(err)
			}
			handler(&ctx)
			var response Response
			if err := response.Read(bufio.NewReader(bytes.NewBufferString(ctx.Response.String()))); err != nil {
				t.Fatal(err)
			}
			if got := string(response.Header.ContentEncoding()); got != "gzip" {
				t.Fatalf("Content-Encoding = %q, want gzip", got)
			}
			decoded, err := response.BodyGunzip()
			if err != nil {
				t.Fatal(err)
			}
			if string(decoded) != body {
				t.Fatal("decompressed response differs from the original body")
			}
		})
	}
}

func TestRequestHeaderHasAcceptEncodingDisableNormalizing(t *testing.T) {
	t.Parallel()

	t.Run("wire_mixed_case_and_repeated", func(t *testing.T) {
		t.Parallel()

		var h RequestHeader
		h.DisableNormalizing()
		wire := "GET / HTTP/1.1\r\nHost: example.com\r\naccept-encoding: deflate\r\nACCEPT-ENCODING: gzip;q=0\r\nAccept-encoding: br;q=0.8\r\n\r\n"
		if err := h.Read(bufio.NewReader(strings.NewReader(wire))); err != nil {
			t.Fatal(err)
		}
		for encoding, want := range map[string]bool{"deflate": true, "gzip": false, "br": true, "zstd": false} {
			if got := h.HasAcceptEncoding(encoding); got != want {
				t.Errorf("HasAcceptEncoding(%q) = %v, want %v", encoding, got, want)
			}
			if got := h.HasAcceptEncodingBytes([]byte(encoding)); got != want {
				t.Errorf("HasAcceptEncodingBytes(%q) = %v, want %v", encoding, got, want)
			}
		}
	})

	t.Run("local_trailer_non_canonical", func(t *testing.T) {
		t.Parallel()

		var h RequestHeader
		h.DisableNormalizing()
		if err := h.SetTrailer("accept-encoding"); err != nil {
			t.Fatal(err)
		}
		h.Add("accept-encoding", "deflate")
		h.Add("accept-encoding", "gzip")
		if !h.HasAcceptEncoding("deflate") {
			t.Error("HasAcceptEncoding(deflate) = false, want true")
		}
		if !h.HasAcceptEncoding("gzip") {
			t.Error("HasAcceptEncoding(gzip) = false, want true")
		}
		if h.HasAcceptEncoding("br") {
			t.Error("HasAcceptEncoding(br) = true, want false")
		}
	})

	t.Run("header_precedence_over_local_trailer", func(t *testing.T) {
		t.Parallel()

		var h RequestHeader
		h.DisableNormalizing()
		h.Set("ACCEPT-ENCODING", "deflate")
		if err := h.SetTrailer("accept-encoding"); err != nil {
			t.Fatal(err)
		}
		h.Set("accept-encoding", "gzip")
		if !h.HasAcceptEncoding("deflate") {
			t.Error("HasAcceptEncoding(deflate) = false, want true")
		}
		if h.HasAcceptEncoding("gzip") {
			t.Error("HasAcceptEncoding(gzip) = true, want false when header section already has accept-encoding")
		}
	})

	t.Run("received_trailer_not_consulted", func(t *testing.T) {
		t.Parallel()

		s := &Server{
			DisableHeaderNamesNormalizing: true,
			Handler: func(ctx *RequestCtx) {
				if ctx.Request.Header.HasAcceptEncoding("gzip") {
					t.Error("HasAcceptEncoding(gzip) = true for received trailer, want false")
				}
			},
		}
		rw := &readWriter{}
		rw.r.WriteString("POST / HTTP/1.1\r\nHost: a\r\nTrailer: accept-encoding\r\nTransfer-Encoding: chunked\r\n\r\n" +
			"1\r\nx\r\n0\r\naccept-encoding: gzip\r\n\r\n")
		if err := s.ServeConn(rw); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCompressHandlerDisableNormalizing(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("disable header normalizing compression test ", 100)
	handler := CompressHandler(func(ctx *RequestCtx) {
		ctx.SetBodyString(body)
	})

	var ctx RequestCtx
	ctx.Request.Header.DisableNormalizing()
	wire := "GET / HTTP/1.1\r\nHost: example.com\r\naccept-encoding: gzip\r\n\r\n"
	if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(wire))); err != nil {
		t.Fatal(err)
	}
	handler(&ctx)

	var response Response
	if err := response.Read(bufio.NewReader(bytes.NewBufferString(ctx.Response.String()))); err != nil {
		t.Fatal(err)
	}
	if got := string(response.Header.ContentEncoding()); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	decoded, err := response.BodyGunzip()
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != body {
		t.Fatal("decompressed response differs from the original body")
	}
}

func BenchmarkRequestHeaderHasAcceptEncodingTokens(b *testing.B) {
	for _, tc := range []struct {
		name, header, encoding string
	}{
		{"first", "gzip, deflate, br", "gzip"},
		{"last", "gzip, deflate, br", "br"},
		{"absent", "gzip, deflate, br", "zstd"},
		{"no_space", "br,gzip", "gzip"},
		{"later_token", "xgzip, gzip", "gzip"},
		{"quality", "br;q=1.0, gzip;q=0.8", "gzip"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var h RequestHeader
			h.Set(HeaderAcceptEncoding, tc.header)
			encoding := []byte(tc.encoding)
			b.ReportAllocs()
			for b.Loop() {
				h.HasAcceptEncodingBytes(encoding)
			}
		})
	}
}
