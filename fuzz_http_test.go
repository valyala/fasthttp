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
			if err == nil {
				fuzzCheckHoldsBytes(t, &req)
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

// What the getters return is reused with the request, unlike a copy of it.
func fuzzCheckHoldsBytes(t *testing.T, req *Request) {
	t.Helper()
	check := func(name string, b []byte) {
		if len(b) != 0 && (!req.HoldsBytes(b) || !req.HoldsBytes(b[len(b)-1:]) || req.HoldsBytes(bytes.Clone(b))) {
			t.Fatalf("HoldsBytes is wrong for %s %q", name, b)
		}
	}
	check("body", req.Body())
	check("host", req.Header.Host())
	check("request URI", req.Header.RequestURI())
	for _, args := range []*Args{req.URI().QueryArgs(), req.PostArgs()} {
		for k, v := range args.All() {
			check("argument name", k)
			check("argument value", v)
		}
	}
	for _, v := range req.Header.Cookies() {
		check("cookie", v)
	}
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
	for _, mode := range []uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 12, 13} {
		f.Add([]byte("hello streamed world"), mode, uint8(1), uint8(3), uint16(1))
	}
	f.Add([]byte{}, uint8(1), uint8(0), uint8(0), uint16(0))
	f.Add([]byte("0"), uint8(5), uint8(7), uint8(25), uint16(70))
	f.Fuzz(func(t *testing.T, body []byte, mode, fragment, readSize uint8, cut uint16) {
		if len(body) > 16*1024 {
			return
		}
		chunked, expect, truncated := mode&1 != 0, mode&2 != 0, mode&4 != 0
		conditional := mode&8 != 0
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
					if conditional {
						resp.StreamBody = true
						resp.StreamBodyIf = func(*ResponseHeader) bool { return false }
					}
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
					resp.StreamBody = streaming || conditional
					if conditional {
						resp.StreamBodyIf = func(*ResponseHeader) bool { return streaming }
					}
					err = resp.ReadLimitBody(br, limit)
					if err == nil && resp.IsBodyStream() != streaming {
						t.Fatalf("unexpected response stream: streaming=%v conditional=%v", streaming, conditional)
					}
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
					if !chunked && !response && streaming {
						fuzzTruncatedStreamBody(t, wire, encoded, fragment, readSize)
					}
					if err == nil {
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

// Body can't report that the peer stopped sending, so it keeps what arrived.
func fuzzTruncatedStreamBody(t *testing.T, wire, received []byte, fragment, readSize uint8) {
	t.Helper()
	var req Request
	defer req.Reset()
	br := fuzzReader(wire, fragment)
	if err := req.Header.Read(br); err != nil {
		t.Fatal(err)
	}
	if req.ContinueReadBodyStream(br, int(readSize)+1, false) != nil {
		return // The body ended in the part that is read ahead.
	}
	if got := req.Body(); !bytes.Equal(got, received) {
		t.Fatalf("truncated body: got %q, want %q", got, received)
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
			// A name the peer announced or sent doesn't redirect the setters.
			h.Set(key, "local")
			if got := h.PeekAll(key); len(got) != 1 || string(got[0]) != "local" {
				t.Fatalf("header set under a received trailer name is %q", got)
			}
			if got := h.PeekAllTrailer(key); len(got) != 2 || string(got[0]) != value || string(got[1]) != "second" {
				t.Fatalf("setting a header changed the received trailers to %q", got)
			}
			if mode&1 != 0 {
				want := "\r\nTrailer: " + textproto.CanonicalMIMEHeaderKey(key) + ", Accept-Encoding\r\n"
				if header := h.Header(); !bytes.Contains(header, []byte(want)) {
					t.Fatalf("missing %q in %q", want, header)
				}
			}
			h.Del(HeaderTrailer)
			if h.Peek(HeaderAcceptEncoding) != nil {
				t.Fatal("removing announcement exposed a trailer")
			}
			// Once it is announced here the header value moves to the trailers.
			if err := h.SetTrailer(key); err != nil {
				t.Fatal(err)
			}
			if got := h.TrailerHeader(); !bytes.Contains(got, []byte(": local\r\n")) {
				t.Fatalf("announced value missing from trailers %q", got)
			}
			if got := h.Header(); bytes.Contains(got, []byte(": local\r\n")) {
				t.Fatalf("announced value still in header %q", got)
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

// Whatever the application passes to a setter, it must stay one field without
// control bytes, or its value can add headers or end the message.
func FuzzHeaderSetterControlBytes(f *testing.F) {
	for op := range uint8(4) {
		f.Add("name", "a\r\nX-Injected: b", op, false)
		f.Add("name\r\nX-Injected: b\r\n\r\n", "value", op, true)
		f.Add("a\x00b", strings.Repeat("long value", 10)+"\x7f\n\x01", op, true)
	}
	f.Fuzz(func(t *testing.T, name, value string, op uint8, disable bool) {
		if len(name)+len(value) > 1024 {
			return
		}
		key := "X-" + name
		for _, h := range []fuzzAliasHeader{&RequestHeader{}, &ResponseHeader{}} {
			if disable {
				h.DisableNormalizing()
			}
			before := bytes.Count(h.Header(), []byte("\r\n"))
			switch op % 4 {
			case 0:
				h.Set(key, value)
			case 1:
				h.Add(key, value)
			case 2:
				h.SetBytesK([]byte(key), value)
			default:
				h.SetCanonical([]byte(key), []byte(value))
			}
			lines := strings.Split(string(h.Header()), "\r\n")
			if len(lines) != before+2 || lines[len(lines)-1] != "" || lines[len(lines)-2] != "" {
				t.Fatalf("%T: %q: %q made %q", h, key, value, lines)
			}
			for _, line := range lines {
				if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
					t.Fatalf("%T: control byte in %q", h, line)
				}
			}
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

// How the transport splits a message must not change what is parsed.
func FuzzHeaderFragmentation(f *testing.F) {
	for _, s := range []string{
		"X-A: 1\r\nX-B: 2\r\n\r\nrest", "\r\nrest", "\nrest", "X-A: 1\n\nrest", "X-A: 1\r\n", "bad line\r\n\r\n", "X-A: 1\r\n folded\r\n\r\n",
		"X-A: 1\r\n\nGET / HTTP/1.1\r\n\r\n",
	} {
		f.Add([]byte(s), uint8(0), uint8(0))
		f.Add([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n"+s), uint8(1), uint8(0))
		f.Add([]byte("HTTP/1.1 200 OK\r\n"+s), uint8(2), uint8(3))
	}
	f.Fuzz(func(t *testing.T, data []byte, kind, fragment uint8) {
		if len(data) >= defaultReadBufferSize {
			return
		}
		parse := func(br *bufio.Reader) (string, string, error) {
			var req RequestHeader
			var resp ResponseHeader
			var err error
			switch kind % 3 {
			case 0:
				err = req.ReadTrailer(br)
			case 1:
				err = req.Read(br)
			default:
				err = resp.Read(br)
			}
			if err != nil {
				return "", "", err
			}
			var fields strings.Builder
			for k, v := range req.All() {
				fmt.Fprintf(&fields, "%q: %q\n", k, v)
			}
			for k, v := range resp.All() {
				if string(k) != HeaderDate {
					fmt.Fprintf(&fields, "%q: %q\n", k, v)
				}
			}
			for name := range req.Trailers() {
				fmt.Fprintf(&fields, "trailer %q: %q\n", name, req.PeekAllTrailer(string(name)))
			}
			fmt.Fprintf(&fields, "%s %s %d", req.Method(), req.RequestURI(), resp.StatusCode())
			return fields.String(), string(fuzzRemaining(t, br)), nil
		}
		fields, rest, err := parse(bufio.NewReader(bytes.NewReader(data)))
		gotFields, gotRest, gotErr := parse(fuzzReader(data, fragment))
		if (err == nil) != (gotErr == nil) || fields != gotFields || rest != gotRest {
			t.Fatalf("whole: %s rest=%q err=%v\nfragments: %s rest=%q err=%v", fields, rest, err, gotFields, gotRest, gotErr)
		}
		// Request fields may only end where a proxy that insists on CRLFCRLF
		// sees their end too, or a client can hide another request from it.
		// Without fields the request line or last chunk comes before the CRLF.
		read := string(data[:len(data)-len(rest)])
		if kind%3 == 1 {
			_, read, _ = strings.Cut(strings.TrimLeft(read, "\r\n"), "\n")
		}
		if err == nil && kind%3 != 2 && read != "\r\n" && !strings.HasSuffix(read, "\r\n\r\n") {
			t.Fatalf("request section ended after %q", read)
		}
	})
}

// An argument of a setter can be in the header's own storage: in what Header
// returned, or in a value that a getter returned, even one that is removed by
// now. The setter must act as if it was passed a copy.
func FuzzHeaderSetterAliasing(f *testing.F) {
	for op := range uint8(5) {
		for pick := range uint8(24) {
			f.Add([]byte("\x00\x08\x19\x2a\x03\x24\x15"), "X-B, X-A", op, pick, uint8(2), uint8(8))
		}
	}
	f.Add([]byte("\x01\x0b"), "names=X-A, X-B, "+strings.Repeat("x", 70), uint8(3), uint8(5), uint8(6), uint8(90))
	f.Fuzz(func(t *testing.T, steps []byte, value string, op, pick, from, size uint8) {
		if len(steps) > 32 || len(value) > 256 {
			return
		}
		for _, newHeader := range []func() fuzzAliasHeader{
			func() fuzzAliasHeader { return &RequestHeader{} },
			func() fuzzAliasHeader { return &ResponseHeader{} },
		} {
			// Both headers go through the same steps, so only the storage of
			// the last argument differs.
			own, want := newHeader(), newHeader()
			borrowed := fuzzAliasSteps(own, steps, value)
			fuzzAliasSteps(want, steps, value)
			if len(borrowed) == 0 {
				return
			}
			arg := borrowed[int(pick)%len(borrowed)]
			arg = arg[min(int(from), len(arg)):]
			arg = arg[:min(int(size), len(arg))]
			passed := bytes.Clone(arg)
			ownErr, wantErr := fuzzAliasSet(own, op, arg, value), fuzzAliasSet(want, op, passed, value)
			if (ownErr == nil) != (wantErr == nil) || !bytes.Equal(own.Header(), want.Header()) ||
				!bytes.Equal(own.TrailerHeader(), want.TrailerHeader()) {
				t.Fatalf("%T op %d with its own bytes %q: %v\n%q\n%q\nwith a copy: %v\n%q\n%q", own, op%5, passed,
					ownErr, own.Header(), own.TrailerHeader(), wantErr, want.Header(), want.TrailerHeader())
			}
		}
	})
}

type fuzzAliasHeader interface {
	fuzzHeader

	Del(key string)
	SetBytesK(key []byte, value string)
	SetCanonical(key, value []byte)
	AddTrailer(trailer string) error
	AddTrailerBytes(trailer []byte) error
	SetTrailerBytes(trailer []byte) error
	PeekAllTrailer(key string) [][]byte
	TrailerHeader() []byte
}

func fuzzAliasSteps(h fuzzAliasHeader, steps []byte, value string) (borrowed [][]byte) {
	names := []string{"X-A", "X-B", "X-Names", HeaderServer, HeaderUserAgent, HeaderVary, HeaderCookie, "X-" + strings.Repeat("a", 70)}
	if resp, ok := h.(*ResponseHeader); ok {
		resp.noDefaultDate = true // Both headers must serialize the same.
	}
	for i, step := range steps {
		name := names[step&7]
		switch step >> 3 % 5 {
		case 0:
			h.Set(name, value)
		case 1:
			h.Add(name, value[:len(value)*(i%4)/4])
		case 2:
			h.Del(name)
		case 3:
			_ = h.AddTrailer(name)
		default:
			h.Set(name, strings.Repeat("y", len(value)))
		}
		borrowed = append(borrowed, h.PeekAll(name)...)
		borrowed = append(borrowed, h.PeekAllTrailer(name)...)
	}
	return append(borrowed, h.Header())
}

func fuzzAliasSet(h fuzzAliasHeader, op uint8, arg []byte, value string) error {
	switch op % 5 {
	case 0:
		h.SetBytesK(arg, value)
	case 1:
		h.SetCanonical(arg, []byte(value))
	case 2:
		return h.AddTrailerBytes(arg)
	case 3:
		return h.SetTrailerBytes(arg)
	default:
		if req, ok := h.(*RequestHeader); ok {
			req.SetMultipartFormBoundaryBytes(arg)
		}
	}
	return nil
}

// PostArgs must follow the body through every way of changing it.
func FuzzRequestPostArgs(f *testing.F) {
	f.Add([]byte("\x80\x81\x82\x83\x84\x85\x86\x87\x88\x89"), "a=1&b=%20c")
	f.Add([]byte("\x80\x04\x83"), "a&b=&=c")
	f.Add([]byte("\x80\x8a\x83\x06\x8a"), "a=1&b=2")
	f.Fuzz(func(t *testing.T, steps []byte, form string) {
		if len(steps) > 32 || len(form) > 1024 {
			return
		}
		var req, other Request
		defer req.Reset()
		defer other.Reset()
		req.Header.SetMethod(MethodPost)
		req.Header.SetContentType("application/x-www-form-urlencoded")
		want := ""
		for i, step := range steps {
			part := form[len(form)*(i%4)/4:]
			op := step & 0x7f % 11
			if req.IsBodyStream() {
				switch op {
				case 2, 3:
					want = "" // Appending drops a stream.
				case 8, 9, 10:
					continue // ReadBody, CopyTo and ReleaseBody don't replace a stream.
				}
			}
			switch op {
			case 0:
				req.SetBody([]byte(part))
				want = part
			case 1:
				req.SetBodyString(part)
				want = part
			case 2:
				req.AppendBody([]byte(part))
				want += part
			case 3:
				req.AppendBodyString(part)
				want += part
			case 4:
				if old := string(req.SwapBody([]byte(part))); old != want {
					t.Fatalf("SwapBody returned %q, want %q", old, want)
				}
				want = part
			case 5:
				req.ResetBody()
				want = ""
			case 6:
				req.SetBodyRaw([]byte(part))
				want = part
			case 7:
				req.SetBodyStream(strings.NewReader(part), len(part))
				want = part
			case 8:
				if err := req.ReadBody(bufio.NewReader(strings.NewReader(part)), len(part), 0); err != nil {
					t.Fatal(err)
				}
				want = part
			case 10:
				req.ReleaseBody(0)
				want = ""
			default:
				req.CopyTo(&other)
				other.CopyTo(&req)
			}
			if step&0x80 == 0 {
				continue
			}
			var args Args
			args.Parse(want)
			if got := req.PostArgs().String(); got != args.String() {
				t.Fatalf("step %d: PostArgs is %q for the body %q, want %q", i, got, want, args.String())
			}
			if got := string(req.Body()); got != want {
				t.Fatalf("step %d: body is %q, want %q", i, got, want)
			}
		}
	})
}
