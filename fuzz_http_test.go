package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/http/httpguts"
)

const (
	fuzzBodyLimit    = 64 * 1024
	fuzzNextRequest  = "GET /fuzz-next HTTP/1.1\r\nHost: next.example\r\n\r\n"
	fuzzNextResponse = "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nnext"
)

// Fragment transport reads independently of the bufio buffer and body reads.
// The finite reader also makes an attempted read past a message observable
// without leaving a fuzz worker blocked on an open network connection.
type fuzzFragmentReader struct {
	r *bytes.Reader
	n int
}

func (r *fuzzFragmentReader) Read(p []byte) (int, error) {
	return r.r.Read(p[:min(len(p), r.n)])
}

func fuzzReader(data []byte, fragment uint8) *bufio.Reader {
	return bufio.NewReader(&fuzzFragmentReader{r: bytes.NewReader(data), n: int(fragment) + 1})
}

func fuzzRemaining(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fuzzCheckNextMessage(t *testing.T, br *bufio.Reader, response bool) {
	t.Helper()
	next := fuzzNextRequest
	if response {
		next = fuzzNextResponse
	}
	peek, err := br.Peek(len(next))
	if err != nil || string(peek) != next {
		t.Fatalf("wrong message boundary: next bytes=%q err=%v", peek, err)
	}
	if response {
		var resp Response
		defer resp.Reset()
		if err := resp.ReadLimitBody(br, fuzzBodyLimit); err != nil || resp.StatusCode() != StatusOK || string(resp.Body()) != "next" {
			t.Fatalf("parsing next response: status=%d body=%q err=%v", resp.StatusCode(), resp.Body(), err)
		}
	} else {
		var req Request
		defer req.Reset()
		if err := req.ReadLimitBody(br, fuzzBodyLimit); err != nil || string(req.Header.RequestURI()) != "/fuzz-next" ||
			string(req.Header.Host()) != "next.example" || len(req.Body()) != 0 {
			t.Fatalf("parsing next request: target=%q body=%q err=%v", req.Header.RequestURI(), req.Body(), err)
		}
	}
	if _, err := br.Peek(1); err != io.EOF {
		t.Fatalf("next message left unexpected data: %v", err)
	}
}

func FuzzRequestFraming(f *testing.F) {
	for _, s := range []string{
		"POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 3\r\n\r\nabc",
		"POST /?q=new HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 8\r\n\r\nname=new",
		"POST / HTTP/1.1\r\nHost: example.com\r\nExpect: 100-continue\r\nContent-Length: 3\r\n\r\nabc",
		"POST / HTTP/1.1\r\nHost: example.com\r\nExpect: 100-continue\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 3\r\n\r\na=b",
		"POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\nTrailer: X-Fuzz-Trailer\r\n\r\n3;ext=value\r\nabc\r\n0\r\nX-Fuzz-Trailer: done\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\nContent-Length: 3\r\n\r\nabc",
		"POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
		"POST / HTTP/1.0\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
	} {
		f.Add([]byte(s), uint8(7))
	}
	f.Fuzz(func(t *testing.T, data []byte, fragment uint8) {
		if len(data) > fuzzBodyLimit {
			return
		}
		wire := append(bytes.Clone(data), fuzzNextRequest...)
		var previousBody, previousRest []byte
		var previousHeader string
		var previousQueryArgs, previousPostArgs string
		var previousErr error
		var req Request
		defer req.Reset()
		for pass := range 2 {
			if pass == 1 {
				old := "POST /old?stale=query HTTP/1.1\r\nHost: stale.example\r\nCookie: stale=cookie\r\n" +
					"Content-Type: application/x-www-form-urlencoded\r\nX-Stale: header\r\nContent-Length: 8\r\n\r\nold=form"
				if err := req.ReadLimitBody(fuzzReader([]byte(old), fragment), fuzzBodyLimit); err != nil {
					t.Fatal(err)
				}
				_ = req.URI().QueryArgs()
				_ = req.PostArgs()
				for range req.Header.Cookies() {
				}
			}
			br := fuzzReader(wire, fragment)
			err := req.ReadLimitBody(br, fuzzBodyLimit)
			if err == nil && req.MayContinue() {
				if pass == 1 {
					// An ExpectHandler can call PostArgs before the body arrives.
					_ = req.PostArgs()
				}
				err = req.ContinueReadBody(br, fuzzBodyLimit)
			}
			if req.multipartForm != nil {
				return // Multipart materialization is covered by its dedicated target.
			}
			queryArgs := req.URI().QueryArgs().String()
			postArgs := req.PostArgs().String()
			for range req.Header.Cookies() {
			}
			body := bytes.Clone(req.Body())
			rest := fuzzRemaining(t, br)
			header := string(req.Header.Header())
			if pass == 1 {
				if queryArgs != previousQueryArgs || postArgs != previousPostArgs {
					t.Fatalf("reusing request changed arguments: query %q -> %q, post %q -> %q",
						previousQueryArgs, queryArgs, previousPostArgs, postArgs)
				}
				if (err == nil) != (previousErr == nil) || !bytes.Equal(body, previousBody) ||
					!bytes.Equal(rest, previousRest) || header != previousHeader {
					t.Fatal("reusing request changed parsing")
				}
				break
			}
			previousErr, previousBody, previousRest, previousHeader = err, body, rest, header
			previousQueryArgs, previousPostArgs = queryArgs, postArgs
			// ReadLimitBody must reset the previous message, including lazy state.
		}
		if previousErr != nil {
			return
		}
		br := fuzzReader(wire, fragment)
		nr, err := http.ReadRequest(br)
		if err != nil {
			return // Acceptance policies intentionally differ; compare common successes.
		}
		defer nr.Body.Close()
		body, err := io.ReadAll(io.LimitReader(nr.Body, fuzzBodyLimit+1))
		if err != nil || len(body) > fuzzBodyLimit {
			return
		}
		if !bytes.Equal(previousBody, body) || !bytes.Equal(previousRest, fuzzRemaining(t, br)) {
			t.Fatal("fasthttp and net/http disagree on request body or message boundary")
		}
	})
}

func FuzzResponseFraming(f *testing.F) {
	for _, s := range []string{
		"HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nabc",
		"HTTP/1.0 200 \nContent-Length:0\n\n",
		"HTTP/1.1 200 OK\r\nContent-Length : 0\r\n\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding : chunked\r\n\r\n0\r\n\r\n",
		"HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n",
		"HTTP/1.1 204 No Content\r\n\r\n",
		"HTTP/1.1 304 Not Modified\r\nContent-Length: 42\r\n\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: 0\r\nContent-Length: 3\r\n\r\nabc",
	} {
		f.Add([]byte(s), uint8(1), false)
	}
	f.Add([]byte("HTTP/1.0 200 \nContent-Length :0\n\n"), uint8(0), false)
	f.Fuzz(func(t *testing.T, data []byte, fragment uint8, head bool) {
		if len(data) > fuzzBodyLimit {
			return
		}
		wire := append(bytes.Clone(data), fuzzNextResponse...)
		var resp Response
		defer resp.Reset()
		resp.SkipBody = head
		br := fuzzReader(wire, fragment)
		if resp.ReadLimitBody(br, fuzzBodyLimit) != nil {
			return
		}
		body, rest, status := bytes.Clone(resp.Body()), fuzzRemaining(t, br), resp.StatusCode()
		fields := func() [][2]string {
			var values [][2]string
			for k, v := range resp.Header.All() {
				values = append(values, [2]string{string(k), string(v)})
			}
			return values
		}
		header := fields()
		// Populate different state before reuse, as a keep-alive client does.
		resp.SkipBody = false
		old := "HTTP/1.1 201 Created\r\nContent-Type: text/plain\r\nX-Stale: header\r\nContent-Length: 3\r\n\r\nold"
		if err := resp.ReadLimitBody(fuzzReader([]byte(old), fragment), fuzzBodyLimit); err != nil {
			t.Fatal(err)
		}
		resp.SkipBody = head
		br = fuzzReader(wire, fragment)
		if err := resp.ReadLimitBody(br, fuzzBodyLimit); err != nil || status != resp.StatusCode() || !slices.Equal(header, fields()) ||
			!bytes.Equal(body, resp.Body()) || !bytes.Equal(rest, fuzzRemaining(t, br)) {
			t.Fatal("reusing response changed parsing")
		}
		method := MethodGet
		if head {
			method = MethodHead
		}
		br = fuzzReader(wire, fragment)
		var nr *http.Response
		for n := 0; ; n++ {
			var err error
			nr, err = http.ReadResponse(br, &http.Request{Method: method})
			if err != nil {
				return
			}
			// Fasthttp trims spaces before colons, while net/http preserves them
			// in header names. Compare only valid names, including interim responses.
			for key := range nr.Header {
				if !httpguts.ValidHeaderFieldName(key) {
					_ = nr.Body.Close()
					return
				}
			}
			if nr.StatusCode < 100 || nr.StatusCode >= 200 || nr.StatusCode == StatusSwitchingProtocols {
				break
			}
			_ = nr.Body.Close()
			if n >= maxInterimResponses {
				return
			}
		}
		defer nr.Body.Close()
		if nr.ProtoMajor != 1 || nr.ProtoMinor > 1 || nr.StatusCode < 100 {
			return // Restrict the oracle to valid HTTP/1.x response semantics.
		}
		other, err := io.ReadAll(io.LimitReader(nr.Body, fuzzBodyLimit+1))
		if err != nil || len(other) > fuzzBodyLimit {
			return
		}
		otherRest := fuzzRemaining(t, br)
		if status != nr.StatusCode || !bytes.Equal(body, other) || !bytes.Equal(rest, otherRest) {
			t.Fatalf("response framing mismatch: fasthttp status=%d body=%q rest=%q; net/http status=%d body=%q rest=%q",
				status, body, rest, nr.StatusCode, other, otherRest)
		}
	})
}

func fuzzChunkedBody(body []byte, chunkSize int) []byte {
	var wire bytes.Buffer
	for len(body) > 0 {
		n := min(len(body), chunkSize)
		fmt.Fprintf(&wire, "%x;fuzz=value\r\n", n)
		wire.Write(body[:n])
		wire.WriteString("\r\n")
		body = body[n:]
	}
	wire.WriteString("0\r\nX-Fuzz-Trailer: done\r\n\r\n")
	return wire.Bytes()
}

func fuzzReadBodyStream(t *testing.T, r io.Reader, readSize uint8) ([]byte, error) {
	t.Helper()
	buf := make([]byte, int(readSize)+1)
	var body []byte
	for range fuzzBodyLimit + 2 {
		n, err := r.Read(buf)
		if n < 0 || n > len(buf) {
			t.Fatalf("invalid Read count: %d", n)
		}
		body = append(body, buf[:n]...)
		if len(body) > fuzzBodyLimit {
			t.Fatal("stream exceeded generated body bound")
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				for range 2 {
					if n, err := r.Read(buf); n != 0 || err != io.EOF {
						t.Fatalf("stream did not stay at EOF: n=%d err=%v", n, err)
					}
				}
				return body, nil
			}
			return body, err
		}
		if n == 0 {
			t.Fatal("stream made no progress on a finite input")
		}
	}
	t.Fatal("stream did not terminate")
	return nil, nil
}

func FuzzBodyStream(f *testing.F) {
	for _, mode := range []uint8{0, 1, 2, 3, 4, 5, 6, 7} {
		f.Add([]byte("hello streamed world"), mode, uint8(1), uint8(3), uint16(1))
	}
	f.Add([]byte{}, uint8(1), uint8(0), uint8(0), uint16(0))
	f.Add([]byte("0"), uint8(5), uint8(7), uint8(25), uint16(70))
	f.Fuzz(func(t *testing.T, body []byte, mode, fragment, readSize uint8, cut uint16) {
		if len(body) > 16*1024 {
			return
		}
		chunked, expect, truncated := mode&1 != 0, mode&2 != 0, mode&4 != 0
		header := fmt.Sprintf("Content-Length: %d\r\n", len(body))
		encoded := bytes.Clone(body)
		if chunked {
			header = "Transfer-Encoding: chunked\r\nTrailer: X-Fuzz-Trailer\r\n"
			encoded = fuzzChunkedBody(body, int(readSize)+1)
		}
		if truncated && len(encoded) > 0 {
			encoded = encoded[:len(encoded)-1-int(cut)%len(encoded)]
		} else {
			truncated = false
		}
		for _, response := range []bool{false, true} {
			firstLine, suffix := "POST /stream HTTP/1.1\r\nHost: example.com\r\n", fuzzNextRequest
			if response {
				firstLine, suffix = "HTTP/1.1 200 OK\r\n", fuzzNextResponse
			} else if expect {
				firstLine += "Expect: 100-continue\r\n"
			}
			wire := append([]byte(firstLine+header+"\r\n"), encoded...)
			if !truncated {
				wire = append(wire, suffix...)
			}
			var req Request
			var resp Response
			// Check the exact buffered limit and the first byte over it.
			limit := max(1, len(body))
			if !truncated && len(body) > 1 {
				br := fuzzReader(wire, fragment)
				var err error
				if response {
					err = resp.ReadLimitBody(br, limit-1)
				} else {
					err = req.ReadLimitBody(br, limit-1)
					if err == nil && req.MayContinue() {
						err = req.ContinueReadBody(br, limit-1)
					}
				}
				if !errors.Is(err, ErrBodyTooLarge) {
					t.Fatalf("over limit body: response=%v chunked=%v err=%v", response, chunked, err)
				}
			}
			for _, streaming := range []bool{false, true} {
				br := fuzzReader(wire, fragment)
				var got []byte
				var err error
				var trailer []byte
				if response {
					resp.Reset()
					resp.StreamBody = streaming
					err = resp.ReadLimitBody(br, limit)
					if err == nil && streaming {
						got, err = fuzzReadBodyStream(t, resp.BodyStream(), readSize)
					} else {
						got = bytes.Clone(resp.Body())
					}
					trailer = bytes.Clone(resp.Header.Peek("X-Fuzz-Trailer"))
					resp.Reset()
				} else {
					req.Reset()
					if streaming {
						err = req.Header.Read(br)
						if err == nil {
							err = req.ContinueReadBodyStream(br, int(readSize)+1, false)
						}
						if err == nil {
							got, err = fuzzReadBodyStream(t, req.BodyStream(), readSize)
						}
					} else {
						err = req.ReadLimitBody(br, limit)
						if err == nil && req.MayContinue() {
							err = req.ContinueReadBody(br, limit)
						}
						got = bytes.Clone(req.Body())
					}
					if err != nil && (string(req.Header.Host()) != "example.com" || string(req.Header.RequestURI()) != "/stream") {
						t.Fatalf("lost request header after body read failed: host=%q uri=%q err=%v", req.Header.Host(), req.Header.RequestURI(), err)
					}
					trailer = bytes.Clone(req.Header.PeekTrailer("X-Fuzz-Trailer"))
					if req.Header.Peek("X-Fuzz-Trailer") != nil || len(req.Header.PeekAll("X-Fuzz-Trailer")) != 0 {
						t.Fatal("request trailer visible in headers")
					}
					req.Reset()
				}
				if truncated {
					// Only fixed-length request streams can return EOF after a partial body.
					if (chunked || response || !streaming) && err == nil {
						t.Fatalf("accepted truncated body: chunked=%v response=%v streaming=%v", chunked, response, streaming)
					}
					continue
				}
				if err != nil || !bytes.Equal(got, body) {
					t.Fatalf("body mismatch: response=%v streaming=%v err=%v got=%q want=%q", response, streaming, err, got, body)
				}
				if chunked && string(trailer) != "done" {
					t.Fatalf("lost trailer: %q", trailer)
				}
				fuzzCheckNextMessage(t, br, response)
				if streaming {
					fuzzCloseBodyStream(t, wire, response, fragment, readSize)
				}
			}
		}
	})
}

// Cancel a valid stream after a partial read, then use its object and pooled
// reader for a different body. Closing does not promise to drain the original
// connection, so the next body is supplied by a separate finite reader.
func fuzzCloseBodyStream(t *testing.T, wire []byte, response bool, fragment, readSize uint8) {
	t.Helper()
	var req Request
	var resp Response
	defer req.Reset()
	defer resp.Reset()
	br := fuzzReader(wire, fragment)
	var stream io.Reader
	if response {
		resp.StreamBody = true
		if err := resp.ReadLimitBody(br, fuzzBodyLimit); err != nil {
			t.Fatal(err)
		}
		stream = resp.BodyStream()
	} else {
		if err := req.Header.Read(br); err != nil {
			t.Fatal(err)
		}
		if err := req.ContinueReadBodyStream(br, 1, false); err != nil {
			t.Fatal(err)
		}
		stream = req.BodyStream()
	}
	buf := make([]byte, int(readSize)+1)
	if _, err := stream.Read(buf); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if response {
		if err := resp.CloseBodyStream(); err != nil {
			t.Fatal(err)
		}
		resp.Reset()
		resp.StreamBody = true
		if err := resp.ReadLimitBody(fuzzReader([]byte(fuzzNextResponse), fragment), fuzzBodyLimit); err != nil {
			t.Fatal(err)
		}
		stream = resp.BodyStream()
	} else {
		if err := req.CloseBodyStream(); err != nil {
			t.Fatal(err)
		}
		req.Reset()
		br = fuzzReader([]byte("POST /reset HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\nnext"), fragment)
		if err := req.Header.Read(br); err != nil {
			t.Fatal(err)
		}
		if err := req.ContinueReadBodyStream(br, 1, false); err != nil {
			t.Fatal(err)
		}
		stream = req.BodyStream()
	}
	got, err := fuzzReadBodyStream(t, stream, readSize)
	if err != nil || string(got) != "next" {
		t.Fatalf("closing/resetting a stream leaked body state: %q err=%v", got, err)
	}
}

func FuzzRequestTrailer(f *testing.F) {
	for mode := range uint8(4) {
		f.Add("Mixed", "first", mode, uint8(1))
	}
	f.Fuzz(func(t *testing.T, name, value string, mode, fragment uint8) {
		if len(name) > 64 || len(value) > 512 {
			return
		}
		key := "X-Fuzz-" + name
		if !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) {
			return
		}
		value = strings.Trim(value, " \t")
		wire := "POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n"
		if mode&1 != 0 {
			wire += "Trailer: " + key + ", Accept-Encoding\r\n"
		}
		collision := mode&2 != 0
		if collision {
			wire += key + ": upfront\r\n"
		}
		wire += "\r\n1\r\nx\r\n0\r\n" + key + ": " + value + "\r\n" + key + ": second\r\nAccept-Encoding: gzip\r\n\r\n"
		var req Request
		defer req.Reset()
		br := fuzzReader([]byte(wire+fuzzNextRequest), fragment)
		if err := req.ReadLimitBody(br, fuzzBodyLimit); err != nil {
			t.Fatal(err)
		}
		fuzzCheckNextMessage(t, br, false)
		var cp RequestHeader
		req.Header.CopyTo(&cp)
		for _, h := range []*RequestHeader{&req.Header, &cp} {
			if h.HasAcceptEncoding("gzip") || h.Peek(HeaderAcceptEncoding) != nil {
				t.Fatal("received trailer visible as Accept-Encoding")
			}
			if got := h.PeekAllTrailer(key); len(got) != 2 || string(got[0]) != value || string(got[1]) != "second" {
				t.Fatalf("unexpected trailers %q", got)
			}
			if got := h.PeekAll(key); collision && (len(got) != 1 || string(got[0]) != "upfront") || !collision && len(got) != 0 {
				t.Fatalf("unexpected header values %q", got)
			}
			h.Del(HeaderTrailer)
			if h.Peek(HeaderAcceptEncoding) != nil {
				t.Fatal("removing announcement exposed a trailer")
			}
			h.Reset()
			if h.PeekTrailer(key) != nil || h.Peek(key) != nil {
				t.Fatal("reset retained header or trailer")
			}
		}
	})
}

func FuzzHeaderRoundTrip(f *testing.F) {
	for _, disable := range []bool{false, true} {
		f.Add("miXed-Case", "one\ttwo", disable)
		f.Add("foo", "", disable)
	}
	f.Fuzz(func(t *testing.T, name, value string, disable bool) {
		if len(name)+len(value) > 1024 {
			return
		}
		key := "x-" + name
		if !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) {
			return
		}
		value = strings.Trim(value, " \t")
		wantKey := key
		if !disable {
			wantKey = textproto.CanonicalMIMEHeaderKey(key)
		}
		var req, reqCopy RequestHeader
		var resp, respCopy ResponseHeader
		req.SetHost("example.com")
		req.SetRequestURI("/")
		for _, pair := range []struct {
			src, dst fuzzHeader
			copyTo   func()
		}{
			{&req, &reqCopy, func() { req.CopyTo(&reqCopy) }},
			{&resp, &respCopy, func() { resp.CopyTo(&respCopy) }},
		} {
			if disable {
				pair.src.DisableNormalizing()
			}
			pair.src.Add(key, value)
			pair.src.Add(key, "second")
			pair.copyTo()
			pair.src.Set(key, "changed")
			if pair.dst.NormalizingDisabled() != disable {
				t.Fatal("copy lost normalization setting")
			}
			wire := bytes.Clone(pair.dst.Header())
			if !bytes.Contains(wire, []byte("\r\n"+wantKey+": second\r\n")) {
				t.Fatalf("wrong key casing in %q", wire)
			}
			if err := pair.src.Read(bufio.NewReader(bytes.NewReader(wire))); err != nil {
				t.Fatal(err)
			}
			if got := pair.src.PeekAll(key); len(got) != 2 || string(got[0]) != value || string(got[1]) != "second" {
				t.Fatalf("round trip changed %q to %q", wire, got)
			}
		}

		// With special processing disabled even Host and Content-Type are
		// ordinary fields. All must yield each occurrence once, in order.
		req.Reset()
		if disable {
			req.DisableNormalizing()
		}
		req.DisableSpecialHeader()
		req.Set(HeaderHost, "example.com")
		req.Add(key, value)
		req.Set(HeaderContentType, "text/plain")
		req.Add(key, "second")
		req.CopyTo(&reqCopy)
		if !reqCopy.DisableSpecialHeader() {
			t.Fatal("copy lost DisableSpecialHeader")
		}
		want := [][2]string{{HeaderHost, "example.com"}, {wantKey, value}, {HeaderContentType, "text/plain"}, {wantKey, "second"}}
		var got [][2]string
		for k, v := range reqCopy.All() {
			got = append(got, [2]string{string(k), string(v)})
		}
		if !slices.Equal(got, want) {
			t.Fatalf("All with special headers disabled: got %q, want %q", got, want)
		}
	})
}

type fuzzHeader interface {
	DisableNormalizing() bool
	NormalizingDisabled() bool
	Add(string, string)
	Set(string, string)
	Header() []byte
	Read(*bufio.Reader) error
	PeekAll(string) [][]byte
}
