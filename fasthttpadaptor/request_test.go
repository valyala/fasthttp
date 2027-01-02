package fasthttpadaptor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

func TestConvertRequestPreservesDuplicateHeaders(t *testing.T) {
	var ctx fasthttp.RequestCtx
	var req fasthttp.Request

	req.Header.SetMethod("GET")
	req.SetRequestURI("/")
	req.Header.SetHost("example.com")
	req.Header.Add("X-Forwarded-For", "10.0.0.1")
	req.Header.Add("X-Forwarded-For", "203.0.113.7")
	ctx.Init(&req, nil, nil)

	var r http.Request
	if err := ConvertRequest(&ctx, &r, true); err != nil {
		t.Fatalf("ConvertRequest returned error: %v", err)
	}

	got := r.Header.Values("X-Forwarded-For")
	want := []string{"10.0.0.1", "203.0.113.7"}
	if len(got) != len(want) {
		t.Fatalf("X-Forwarded-For = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("X-Forwarded-For = %q, want %q", got, want)
		}
	}
}

func TestConvertRequestStringsSurviveReuse(t *testing.T) {
	var ctx fasthttp.RequestCtx
	read := func(raw string) {
		t.Helper()
		ctx.Request.Reset()
		if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
			t.Fatal(err)
		}
	}

	read("POST /one?q=one HTTP/1.1\r\nHost: one.example\r\nAuthorization: first\r\nContent-Length: 0\r\n\r\n")
	var r http.Request
	if err := ConvertRequest(&ctx, &r, true); err != nil {
		t.Fatal(err)
	}

	authorization := r.Header.Get("Authorization")

	// Reuse the same buffers for a different request.
	read("HEAD /two?q=two HTTP/1.0\r\nHost: two.example\r\nX-Other: other\r\n\r\n")
	_ = ctx.Host()

	if r.Method != "POST" || r.Proto != "HTTP/1.1" || r.Host != "one.example" {
		t.Errorf("method %q, protocol %q, host %q", r.Method, r.Proto, r.Host)
	}
	if r.RequestURI != "/one?q=one" || r.URL.Path != "/one" || r.URL.RawQuery != "q=one" {
		t.Errorf("request URI %q, URL %q", r.RequestURI, r.URL)
	}
	if authorization != "first" {
		t.Errorf("retained Authorization = %q, want first", authorization)
	}
	if got := r.Header.Get("Authorization"); got != "first" {
		t.Errorf("Authorization = %q, want first", got)
	}
}

func TestConvertRequestClose(t *testing.T) {
	var r http.Request
	for _, tc := range []struct {
		proto, connection string
		wantClose         bool
	}{
		{"HTTP/1.1", "TE, close", true},
		{"HTTP/1.1", "", false},
		{"HTTP/1.0", "", true},
		{"HTTP/1.0", "keep-alive", false},
	} {
		raw := "GET / " + tc.proto + "\r\nHost: example.com\r\n"
		if tc.connection != "" {
			raw += "Connection: " + tc.connection + "\r\n"
		}
		var ctx fasthttp.RequestCtx
		if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw + "\r\n"))); err != nil {
			t.Fatal(err)
		}
		for _, forServer := range []bool{true, false} {
			if err := ConvertRequest(&ctx, &r, forServer); err != nil {
				t.Fatal(err)
			}
			if r.Close != tc.wantClose {
				t.Errorf("%s Connection %q, forServer=%t: Close = %t, want %t", tc.proto, tc.connection, forServer, r.Close, tc.wantClose)
			}
		}
	}
}

func TestConvertRequestTarget(t *testing.T) {
	for _, tc := range []struct {
		method, target, host, path, query string
	}{
		{"GET", "/public#/../internal/file", "files.example", "/public", ""},
		{"GET", "/p?x=1#&admin=1", "files.example", "/p", "x=1"},
		{"GET", "/p%23x?value=%23", "files.example", "/p#x", "value=%23"},
		{"GET", "http://files.example/p#frag", "files.example", "/p", ""},
		{"GET", "//internal/report.txt?x=://", "", "/report.txt", "x=://"},
		{"CONNECT", "x:/admin/users?id=1", "files.example", "/x:/admin/users", "id=1"},
		{"CONNECT", "example.com:443", "example.com:443", "", ""},
		{"CONNECT", "127.0.0.1:443", "127.0.0.1:443", "", ""},
		{"CONNECT", "[::1]:443?x=1", "[::1]:443", "", "x=1"},
		{"CONNECT", "www.example.com:80", "www.example.com", "", ""},
		{"CONNECT", "www.example.com:80", "other.example", "", ""},
		{"CONNECT", "[::1]:443", "[::1]", "", ""},
		{"CONNECT", "/p", "www.example.com", "/p", ""},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.Header.SetHost(tc.host)
			ctx.Request.SetRequestURI(tc.target)
			var r http.Request
			if err := ConvertRequest(&ctx, &r, true); err != nil {
				t.Fatal(err)
			}
			if r.URL.Path != tc.path || r.URL.RawQuery != tc.query || r.RequestURI != tc.target {
				t.Fatalf("path %q, query %q, request URI %q", r.URL.Path, r.URL.RawQuery, r.RequestURI)
			}
			if tc.method == "CONNECT" && r.URL.Scheme != "" {
				t.Errorf("unexpected scheme %q for CONNECT path", r.URL.Scheme)
			}
			// net/http puts an authority-form target in URL.Host and Host.
			if authority, _, _ := strings.Cut(tc.target, "?"); tc.path == "" && (r.URL.Host != authority || r.Host != authority) {
				t.Errorf("host %q, URL host %q for CONNECT authority, want %q", r.Host, r.URL.Host, authority)
			}
			if tc.path != "" && tc.host != "" && r.Host != tc.host {
				t.Errorf("host %q, want %q", r.Host, tc.host)
			}
		})
	}
}

func BenchmarkConvertRequest(b *testing.B) {
	var httpReq http.Request

	ctx := &fasthttp.RequestCtx{
		Request: fasthttp.Request{
			Header:        fasthttp.RequestHeader{},
			UseHostHeader: false,
		},
	}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.Header.Set("x", "test")
	ctx.Request.Header.Set("y", "test")
	ctx.Request.SetRequestURI("/test")
	ctx.Request.SetHost("test")
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_ = ConvertRequest(ctx, &httpReq, true)
	}
}

func BenchmarkConvertNetHTTPRequestToFastHTTPRequest(b *testing.B) {
	httpReq := http.Request{
		Method:     "GET",
		RequestURI: "/test",
		Host:       "test",
		Header: http.Header{
			"X": []string{"test"},
			"Y": []string{"test"},
		},
	}

	var req fasthttp.Request

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req.Reset()
		ConvertNetHTTPRequestToFastHTTPRequest(&httpReq, &req)
	}
}

type closeTrackingReader struct {
	io.Reader

	closed *bool
}

func (r *closeTrackingReader) Close() error {
	*r.closed = true
	return nil
}

func TestConvertNetHTTPRequestToFastHTTPRequest(t *testing.T) {
	t.Parallel()

	t.Run("literal hash in request target", func(t *testing.T) {
		const target = "/p#x?q=a#b&escaped=%23"
		const want = "/p%23x?q=a%23b&escaped=%23"
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"GET " + target + " HTTP/1.1\r\nHost: example.com\r\n\r\n")))
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range []string{target, ""} {
			r.RequestURI = raw
			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
			if got := string(req.Header.RequestURI()); got != want {
				t.Errorf("RequestURI %q: header target %q, want %q", raw, got, want)
			}
			if got := string(req.URI().RequestURI()); got != want {
				t.Errorf("RequestURI %q: parsed target %q, want %q", raw, got, want)
			}
		}
	})

	t.Run("basic conversion", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/test/path?query=1",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Header.Method()) != "POST" {
			t.Errorf("expected method POST, got %s", req.Header.Method())
		}
		if string(req.Header.RequestURI()) != "/test/path?query=1" {
			t.Errorf("expected URI /test/path?query=1, got %s", req.Header.RequestURI())
		}
		if string(req.Header.Protocol()) != "HTTP/1.1" {
			t.Errorf("expected protocol HTTP/1.1, got %s", req.Header.Protocol())
		}
		if string(req.Host()) != "example.com" {
			t.Errorf("expected host example.com, got %s", req.Host())
		}
	})

	t.Run("URL fallback when RequestURI is empty", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "",
			URL: &url.URL{
				Path:     "/fallback/path",
				RawQuery: "foo=bar",
			},
			Proto:  "HTTP/1.1",
			Host:   "fallback.com",
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Header.RequestURI()) != "/fallback/path?foo=bar" {
			t.Errorf("expected URI /fallback/path?foo=bar, got %s", req.Header.RequestURI())
		}
	})

	t.Run("CONNECT request keeps its authority-form target", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.NewRequest("CONNECT", "http://example.com:443", http.NoBody)
		if err != nil {
			t.Fatalf("unexpected error building request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		// The request line net/http writes for the same request. The
		// origin-form "/" that r.URL.RequestURI returns for the empty path
		// such a URL carries would name no authority to tunnel to.
		if !strings.HasPrefix(wire, "CONNECT example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected an authority-form request line, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Host: example.com:443\r\n") {
			t.Errorf("expected the authority as the host, got:\n%s", wire)
		}
	})

	t.Run("CONNECT request with a scheme keeps its authority-form target", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.NewRequest("CONNECT", "https://example.com:443", http.NoBody)
		if err != nil {
			t.Fatalf("unexpected error building request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// The scheme makes the conversion parse the URI, which must not turn
		// the authority into a path.
		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected an authority-form request line, got:\n%s", wire)
		}
	})

	t.Run("CONNECT request read from the wire keeps its authority-form target", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")))
		if err != nil {
			t.Fatalf("unexpected error reading request: %v", err)
		}
		httpReq.TLS = &tls.ConnectionState{}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected an authority-form request line, got:\n%s", wire)
		}
	})

	t.Run("CONNECT request with a path keeps its origin-form target", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.NewRequest("CONNECT", "http://example.com:443/tunnel", http.NoBody)
		if err != nil {
			t.Fatalf("unexpected error building request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// Only a target without a path is authority-form, like in net/http.
		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT /tunnel HTTP/1.1\r\n") {
			t.Errorf("expected an origin-form request line, got:\n%s", wire)
		}
	})

	t.Run("CONNECT authority-form target credentials become Basic authorization", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"CONNECT url-user:url-pass@example.com:443 HTTP/1.1\r\n" +
				"Host: example.com:443\r\n\r\n")))
		if err != nil {
			t.Fatalf("unexpected error reading request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// The authority to tunnel to survives, without the credentials a
		// request target must not carry.
		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected a sanitized authority-form request line, got:\n%s", wire)
		}
		// base64("url-user:url-pass"), the same credentials net/http.Client would send.
		if !strings.Contains(wire, "Authorization: Basic dXJsLXVzZXI6dXJsLXBhc3M=\r\n") {
			t.Errorf("expected Basic credentials on the wire, got:\n%s", wire)
		}
		if strings.Contains(wire, "url-user:url-pass@") {
			t.Errorf("expected no userinfo in the request target, got:\n%s", wire)
		}
	})

	t.Run("explicit Authorization header wins over CONNECT authority-form target credentials", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"CONNECT url-user:url-pass@example.com:443 HTTP/1.1\r\n" +
				"Host: example.com:443\r\n" +
				"Authorization: Bearer explicit-token\r\n\r\n")))
		if err != nil {
			t.Fatalf("unexpected error reading request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected a sanitized authority-form request line, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Authorization: Bearer explicit-token\r\n") {
			t.Errorf("expected the explicit Authorization header on the wire, got:\n%s", wire)
		}
		if strings.Contains(wire, "url-user") || strings.Contains(wire, "url-pass") || strings.Contains(wire, "Basic") {
			t.Errorf("expected no URL credentials on the wire, got:\n%s", wire)
		}
	})

	t.Run("CONNECT absolute-form target credentials keep the origin-form request line", func(t *testing.T) {
		t.Parallel()
		// net/http parses every non-origin-form CONNECT target as an
		// authority, so an absolute-form one only reaches the conversion
		// from a hand-built request.
		httpReq := &http.Request{
			Method:     http.MethodConnect,
			RequestURI: "http://url-user:url-pass@example.com:443/tunnel",
			URL: &url.URL{
				Scheme: "http",
				User:   url.UserPassword("url-user", "url-pass"),
				Host:   "example.com:443",
				Path:   "/tunnel",
			},
			Host:   "example.com:443",
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// An absolute-form target has an origin form to fall back to, so the
		// authority-form restoration must not claim it.
		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT /tunnel HTTP/1.1\r\n") {
			t.Errorf("expected an origin-form request line, got:\n%s", wire)
		}
		// base64("url-user:url-pass"), the same credentials net/http.Client would send.
		if !strings.Contains(wire, "Authorization: Basic dXJsLXVzZXI6dXJsLXBhc3M=\r\n") {
			t.Errorf("expected Basic credentials on the wire, got:\n%s", wire)
		}
		if strings.Contains(wire, "url-user:url-pass@") {
			t.Errorf("expected no userinfo in the request target, got:\n%s", wire)
		}
	})

	t.Run("CONNECT authority-form target without credentials keeps its userinfo-free target", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"CONNECT [::1]:443 HTTP/1.1\r\nHost: [::1]:443\r\n\r\n")))
		if err != nil {
			t.Fatalf("unexpected error reading request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT [::1]:443 HTTP/1.1\r\n") {
			t.Errorf("expected an authority-form request line, got:\n%s", wire)
		}
	})

	t.Run("CONNECT opaque target is used as it is", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method: http.MethodConnect,
			URL:    &url.URL{Scheme: "https", Opaque: "//example.com:443"},
			Host:   "example.com:443",
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// net/http writes an opaque CONNECT target verbatim, where
		// r.URL.RequestURI would turn it into the scheme-prefixed
		// "https://example.com:443".
		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT //example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected the opaque request target, got:\n%s", wire)
		}
	})

	t.Run("CONNECT opaque target drops the query", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method: http.MethodConnect,
			URL:    &url.URL{Scheme: "https", Opaque: "//example.com:443", RawQuery: "a=b"},
			Host:   "example.com:443",
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// An authority to tunnel to carries no query, and net/http appends
		// none to an opaque target either.
		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT //example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected the opaque request target without a query, got:\n%s", wire)
		}
	})

	t.Run("CONNECT opaque authority target is used as it is", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method: http.MethodConnect,
			URL:    &url.URL{Scheme: "https", Opaque: "example.com:443"},
			Host:   "example.com:443",
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "CONNECT example.com:443 HTTP/1.1\r\n") {
			t.Errorf("expected the opaque request target, got:\n%s", wire)
		}
	})

	connectTargetCases := []struct {
		name    string
		request func() (*http.Request, error)
		target  string
	}{
		{
			name: "authority-form target read from the wire",
			request: func() (*http.Request, error) {
				return http.ReadRequest(bufio.NewReader(strings.NewReader(
					"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")))
			},
			target: "example.com:443",
		},
		{
			name: "authority-form target read over TLS",
			request: func() (*http.Request, error) {
				r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
					"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")))
				if r != nil {
					r.TLS = &tls.ConnectionState{}
				}
				return r, err
			},
			target: "example.com:443",
		},
		{
			name: "authority-form target with credentials",
			request: func() (*http.Request, error) {
				return http.ReadRequest(bufio.NewReader(strings.NewReader(
					"CONNECT url-user:url-pass@example.com:443 HTTP/1.1\r\n" +
						"Host: example.com:443\r\n\r\n")))
			},
			target: "example.com:443",
		},
		{
			name: "URL without a path",
			request: func() (*http.Request, error) {
				return http.NewRequest(http.MethodConnect, "http://example.com:443", http.NoBody)
			},
			target: "example.com:443",
		},
		{
			name: "URL with a scheme and without a path",
			request: func() (*http.Request, error) {
				return http.NewRequest(http.MethodConnect, "https://example.com:443", http.NoBody)
			},
			target: "example.com:443",
		},
		{
			name: "opaque target",
			request: func() (*http.Request, error) {
				return &http.Request{
					Method: http.MethodConnect,
					URL:    &url.URL{Scheme: "https", Opaque: "//example.com:443"},
					Host:   "example.com:443",
					Header: http.Header{},
				}, nil
			},
			target: "//example.com:443",
		},
		{
			name: "opaque authority target",
			request: func() (*http.Request, error) {
				return &http.Request{
					Method: http.MethodConnect,
					URL:    &url.URL{Scheme: "https", Opaque: "example.com:443"},
					Host:   "example.com:443",
					Header: http.Header{},
				}, nil
			},
			target: "example.com:443",
		},
	}
	for _, tc := range connectTargetCases {
		t.Run("CONNECT "+tc.name+" survives URI access", func(t *testing.T) {
			t.Parallel()
			httpReq, err := tc.request()
			if err != nil {
				t.Fatalf("unexpected error building request: %v", err)
			}

			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

			// fasthttp.Client.Do and HostClient.Do access the URI before
			// writing, which makes Write rebuild the target from the parsed
			// URI.
			req.URI()

			var buf bytes.Buffer
			bw := bufio.NewWriter(&buf)
			if err := req.Write(bw); err != nil {
				t.Fatalf("unexpected error writing request: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("unexpected error flushing request: %v", err)
			}

			wire := buf.String()
			if want := "CONNECT " + tc.target + " HTTP/1.1\r\n"; !strings.HasPrefix(wire, want) {
				t.Errorf("expected request line %q, got:\n%s", want, wire)
			}
		})
	}

	schemeSeparatorCases := []struct {
		name    string
		request func() (*http.Request, error)
		target  string
	}{
		{
			name: "query of a URL",
			request: func() (*http.Request, error) {
				return http.NewRequest(http.MethodGet, "https://example.com/?next=http://other.example/", http.NoBody)
			},
			target: "/?next=http://other.example/",
		},
		{
			name: "path of a URL",
			request: func() (*http.Request, error) {
				return http.NewRequest(http.MethodGet, "https://example.com/redirect/http://other.example/", http.NoBody)
			},
			target: "/redirect/http://other.example/",
		},
		{
			name: "query of a target read over TLS",
			request: func() (*http.Request, error) {
				r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
					"GET /?next=http://other.example/ HTTP/1.1\r\nHost: example.com\r\n\r\n")))
				if r != nil {
					r.TLS = &tls.ConnectionState{}
				}
				return r, err
			},
			target: "/?next=http://other.example/",
		},
		{
			name: "path of a target read over TLS",
			request: func() (*http.Request, error) {
				r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
					"GET /redirect/http://other.example/ HTTP/1.1\r\nHost: example.com\r\n\r\n")))
				if r != nil {
					r.TLS = &tls.ConnectionState{}
				}
				return r, err
			},
			target: "/redirect/http://other.example/",
		},
	}
	for _, tc := range schemeSeparatorCases {
		t.Run("origin-form target with a scheme separator in the "+tc.name+" keeps the https scheme", func(t *testing.T) {
			t.Parallel()
			httpReq, err := tc.request()
			if err != nil {
				t.Fatalf("unexpected error building request: %v", err)
			}

			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

			// Only a scheme at the start makes a target absolute-form, so
			// the origin-form target is not restored after the scheme is
			// set, which would reparse the URI and drop the https scheme
			// fasthttp.Client.Do selects the transport with.
			if got := string(req.Header.RequestURI()); got != tc.target {
				t.Errorf("expected request target %q, got %q", tc.target, got)
			}
			if got := string(req.URI().Scheme()); got != "https" {
				t.Errorf("expected scheme https, got %q", got)
			}
			if got := string(req.URI().Host()); got != "example.com" {
				t.Errorf("expected host example.com, got %q", got)
			}
		})
	}

	t.Run("absolute-form target is rebuilt in origin-form after URI access", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"GET http://example.com/path?a=b HTTP/1.1\r\n\r\n")))
		if err != nil {
			t.Fatalf("unexpected error reading request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		// fasthttp.Client and HostClient send the request to the host of
		// the URI itself, where the origin-form is the one to use.
		req.URI()

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "GET /path?a=b HTTP/1.1\r\n") {
			t.Errorf("expected an origin-form request line, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Host: example.com\r\n") {
			t.Errorf("expected the authority as the host, got:\n%s", wire)
		}
	})

	for _, tc := range []struct {
		name                   string
		disablePathNormalizing bool
		want                   string
	}{
		{name: "normalizes the path", want: "GET /a/b HTTP/1.1\r\n"},
		{name: "keeps the path with path normalization disabled", disablePathNormalizing: true, want: "GET /a//b HTTP/1.1\r\n"},
	} {
		t.Run("URI parsed by the conversion "+tc.name, func(t *testing.T) {
			t.Parallel()
			httpReq, err := http.NewRequest(http.MethodGet, "https://example.com/a//b", http.NoBody)
			if err != nil {
				t.Fatalf("unexpected error building request: %v", err)
			}

			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

			// Setting the https scheme parses the URI, so Write rebuilds
			// the target from it.
			req.URI().DisablePathNormalizing = tc.disablePathNormalizing

			var buf bytes.Buffer
			bw := bufio.NewWriter(&buf)
			if err := req.Write(bw); err != nil {
				t.Fatalf("unexpected error writing request: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("unexpected error flushing request: %v", err)
			}

			if wire := buf.String(); !strings.HasPrefix(wire, tc.want) {
				t.Errorf("expected request line %q, got:\n%s", tc.want, wire)
			}
		})
	}

	t.Run("URL host fallback when Host is empty", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			URL: &url.URL{
				Host: "url-host.com",
				Path: "/",
			},
			Proto:  "HTTP/1.1",
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Host()) != "url-host.com" {
			t.Errorf("expected host url-host.com, got %s", req.Host())
		}
	})

	t.Run("Host field wins over Host header", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "canonical.example",
			Header: http.Header{
				"Host": []string{"other.example"},
			},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Host()) != "canonical.example" {
			t.Errorf("expected host canonical.example, got %s", req.Host())
		}
	})

	t.Run("scheme from URL", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method: "GET",
			URL: &url.URL{
				Scheme: "https",
				Host:   "example.com",
				Path:   "/secure",
			},
			Proto:  "HTTP/1.1",
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.URI().Scheme()) != "https" {
			t.Errorf("expected scheme https, got %s", req.URI().Scheme())
		}
		if string(req.Host()) != "example.com" {
			t.Errorf("expected host example.com, got %s", req.Host())
		}
	})

	t.Run("scheme from TLS connection state", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			TLS:        &tls.ConnectionState{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.URI().Scheme()) != "https" {
			t.Errorf("expected scheme https, got %s", req.URI().Scheme())
		}
	})

	t.Run("HTTP/2 protocol is normalized to HTTP/1.1", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/2.0",
			ProtoMajor: 2,
			Host:       "example.com",
			Header:     http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Header.Protocol()) != "HTTP/1.1" {
			t.Errorf("expected protocol HTTP/1.1, got %s", req.Header.Protocol())
		}
		if !req.Header.IsHTTP11() {
			t.Error("expected IsHTTP11 to be true")
		}
	})

	t.Run("HTTP/2 protocol without minor version is normalized", func(t *testing.T) {
		t.Parallel()
		// ConvertRequest produces exactly this protocol and major version.
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/2",
			ProtoMajor: 2,
			Host:       "example.com",
			Header:     http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Header.Protocol()) != "HTTP/1.1" {
			t.Errorf("expected protocol HTTP/1.1, got %s", req.Header.Protocol())
		}
	})

	t.Run("HTTP/1.0 protocol is kept", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.0",
			ProtoMajor: 1,
			Host:       "example.com",
			Header:     http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Header.Protocol()) != "HTTP/1.0" {
			t.Errorf("expected protocol HTTP/1.0, got %s", req.Header.Protocol())
		}
	})

	t.Run("HTTP/1.0 request with unknown-length body is normalized to HTTP/1.1", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.0",
			ProtoMajor:    1,
			ProtoMinor:    0,
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("data")),
			ContentLength: 0,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "POST / HTTP/1.1\r\n") {
			t.Errorf("expected an HTTP/1.1 request line, since chunked framing does not exist in HTTP/1.0, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Transfer-Encoding: chunked\r\n") {
			t.Errorf("expected a chunked body, got:\n%s", wire)
		}
		if !strings.HasSuffix(wire, "\r\n\r\n4\r\ndata\r\n0\r\n\r\n") {
			t.Errorf("expected a chunked body encoding, got:\n%s", wire)
		}
	})

	t.Run("HTTP/1.0 request with trailers is normalized to HTTP/1.1", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.0",
			ProtoMajor:    1,
			ProtoMinor:    0,
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("data")),
			ContentLength: 4,
			Trailer: http.Header{
				"X-Final": []string{"done"},
			},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "POST / HTTP/1.1\r\n") {
			t.Errorf("expected an HTTP/1.1 request line, since trailers need chunked framing, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Transfer-Encoding: chunked\r\n") {
			t.Errorf("expected a chunked body, got:\n%s", wire)
		}
		if !strings.HasSuffix(wire, "\r\n\r\n4\r\ndata\r\n0\r\nX-Final: done\r\n\r\n") {
			t.Errorf("expected trailers after the chunked body, got:\n%s", wire)
		}
	})

	t.Run("HTTP/1.0 request with known-length body keeps its protocol", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.0",
			ProtoMajor:    1,
			ProtoMinor:    0,
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("data")),
			ContentLength: 4,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "POST / HTTP/1.0\r\n") {
			t.Errorf("expected the HTTP/1.0 request line to be kept, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Content-Length: 4\r\n") {
			t.Errorf("expected a Content-Length header, got:\n%s", wire)
		}
		if strings.Contains(wire, "Transfer-Encoding") {
			t.Errorf("expected no Transfer-Encoding header, got:\n%s", wire)
		}
	})

	t.Run("single header", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header: http.Header{
				"X-Custom-Header": []string{"custom-value"},
			},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Header.Peek("X-Custom-Header")) != "custom-value" {
			t.Errorf("expected header value custom-value, got %s", req.Header.Peek("X-Custom-Header"))
		}
	})

	t.Run("multiple header values", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header: http.Header{
				"Accept": []string{"text/html", "application/json", "text/plain"},
			},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		values := req.Header.PeekAll("Accept")
		if len(values) != 3 {
			t.Errorf("expected 3 Accept header values, got %d", len(values))
		}
	})

	t.Run("close overrides copied connection header", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header: http.Header{
				"Connection": []string{"keep-alive"},
			},
			Close: true,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if !req.Header.ConnectionClose() {
			t.Error("expected connection close to be set")
		}

		var connValues []string
		for k, v := range req.Header.All() {
			if strings.EqualFold(string(k), fasthttp.HeaderConnection) {
				connValues = append(connValues, string(v))
			}
		}
		if len(connValues) != 1 || connValues[0] != "close" {
			t.Errorf("expected a single Connection: close header, got %v", connValues)
		}
	})

	t.Run("request body", func(t *testing.T) {
		t.Parallel()
		bodyContent := []byte("test body content")
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(bytes.NewReader(bodyContent)),
			ContentLength: int64(len(bodyContent)),
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != len(bodyContent) {
			t.Errorf("expected content length %d, got %d", len(bodyContent), req.Header.ContentLength())
		}
		if !bytes.Equal(req.Body(), bodyContent) {
			t.Errorf("expected body %q, got %q", bodyContent, req.Body())
		}
	})

	t.Run("nil body", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Body:       nil,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if len(req.Body()) != 0 {
			t.Errorf("expected empty body, got %q", req.Body())
		}
	})

	t.Run("NoBody keeps zero content length", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "GET",
			RequestURI:    "/",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          http.NoBody,
			ContentLength: 0,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != 0 {
			t.Errorf("expected content length 0, got %d", req.Header.ContentLength())
		}
		if len(req.Body()) != 0 {
			t.Errorf("expected empty body, got %q", req.Body())
		}
	})

	t.Run("zero content length with body means unknown", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("data")),
			ContentLength: 0,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != -1 {
			t.Errorf("expected content length -1, got %d", req.Header.ContentLength())
		}
		if string(req.Body()) != "data" {
			t.Errorf("expected body data, got %q", req.Body())
		}
	})

	t.Run("negative content length means unknown", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("streamed")),
			ContentLength: -1,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != -1 {
			t.Errorf("expected content length -1, got %d", req.Header.ContentLength())
		}
		if string(req.Header.Peek(fasthttp.HeaderTransferEncoding)) != "chunked" {
			t.Errorf("expected chunked transfer encoding, got %q", req.Header.Peek(fasthttp.HeaderTransferEncoding))
		}
	})

	t.Run("content length larger than max int means unknown", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("big")),
			ContentLength: math.MaxInt64,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != -1 {
			t.Errorf("expected content length -1, got %d", req.Header.ContentLength())
		}
	})

	t.Run("Content-Length header entry is ignored", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header: http.Header{
				"Content-Length": []string{"42"},
			},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != 0 {
			t.Errorf("expected content length 0, got %d", req.Header.ContentLength())
		}
		if len(req.Header.Peek(fasthttp.HeaderContentLength)) != 0 {
			t.Errorf("expected no Content-Length header, got %q", req.Header.Peek(fasthttp.HeaderContentLength))
		}

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}
		if strings.Contains(buf.String(), "Content-Length") {
			t.Errorf("expected no Content-Length on the wire, got:\n%s", buf.String())
		}
	})

	t.Run("chunked TransferEncoding overrides ContentLength", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:           "POST",
			RequestURI:       "/",
			Proto:            "HTTP/1.1",
			Host:             "example.com",
			Header:           http.Header{},
			Body:             io.NopCloser(strings.NewReader("data")),
			ContentLength:    4,
			TransferEncoding: []string{"chunked"},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != -1 {
			t.Errorf("expected content length -1, got %d", req.Header.ContentLength())
		}

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}
		if !strings.Contains(buf.String(), "Transfer-Encoding: chunked") {
			t.Errorf("expected chunked framing on the wire, got:\n%s", buf.String())
		}
		if strings.Contains(buf.String(), "Content-Length") {
			t.Errorf("expected no Content-Length on the wire, got:\n%s", buf.String())
		}

		var parsed fasthttp.Request
		if err := parsed.Read(bufio.NewReader(bytes.NewReader(buf.Bytes()))); err != nil {
			t.Fatalf("unexpected error reading request back: %v", err)
		}
		if string(parsed.Body()) != "data" {
			t.Errorf("expected body data, got %q", parsed.Body())
		}
	})

	t.Run("Transfer-Encoding header entry is ignored", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header: http.Header{
				"Transfer-Encoding": []string{"chunked"},
			},
			Body:          io.NopCloser(strings.NewReader("data")),
			ContentLength: 4,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != 4 {
			t.Errorf("expected content length 4, got %d", req.Header.ContentLength())
		}
		if len(req.Header.Peek(fasthttp.HeaderTransferEncoding)) != 0 {
			t.Errorf("expected no transfer encoding, got %q", req.Header.Peek(fasthttp.HeaderTransferEncoding))
		}
	})

	t.Run("Trailer header entry is ignored", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header: http.Header{
				"Trailer": []string{"X-Foo"},
			},
			Body:          io.NopCloser(strings.NewReader("data")),
			ContentLength: 4,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if len(req.Header.Peek(fasthttp.HeaderTrailer)) != 0 {
			t.Errorf("expected no trailer announcement, got %q", req.Header.Peek(fasthttp.HeaderTrailer))
		}
		if req.Header.ContentLength() != 4 {
			t.Errorf("expected content length 4, got %d", req.Header.ContentLength())
		}
	})

	t.Run("trailers with known content length force chunked", func(t *testing.T) {
		t.Parallel()
		// HTTP/2 requests can carry both a known content length and
		// trailers; HTTP/1.x can only transport the trailers after a
		// chunked body.
		bodyContent := "data"
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Trailer: http.Header{
				"X-Checksum": []string{"abc123"},
			},
			Body:          io.NopCloser(strings.NewReader(bodyContent)),
			ContentLength: int64(len(bodyContent)),
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if req.Header.ContentLength() != -1 {
			t.Errorf("expected content length -1, got %d", req.Header.ContentLength())
		}

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		var parsed fasthttp.Request
		if err := parsed.Read(bufio.NewReader(bytes.NewReader(buf.Bytes()))); err != nil {
			t.Fatalf("unexpected error reading request back: %v", err)
		}
		if string(parsed.Body()) != bodyContent {
			t.Errorf("expected body %q, got %q", bodyContent, parsed.Body())
		}
		if string(parsed.Header.PeekTrailer("X-Checksum")) != "abc123" {
			t.Errorf("expected trailer value abc123, got %q", parsed.Header.PeekTrailer("X-Checksum"))
		}
	})

	t.Run("trailers without body are dropped", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Trailer: http.Header{
				"X-Checksum": []string{"abc123"},
			},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if len(req.Header.Peek(fasthttp.HeaderTrailer)) != 0 {
			t.Errorf("expected no trailer announcement, got %q", req.Header.Peek(fasthttp.HeaderTrailer))
		}
	})

	t.Run("connection close", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Close:      true,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if !req.Header.ConnectionClose() {
			t.Error("expected connection close to be set")
		}
	})

	t.Run("trailers", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Trailer: http.Header{
				"X-Checksum":     []string{"abc123"},
				"Content-Length": []string{"42"}, // forbidden trailer, must be skipped
			},
			Body:          io.NopCloser(strings.NewReader("body")),
			ContentLength: -1,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		trailer := string(req.Header.TrailerHeader())
		if !strings.Contains(trailer, "X-Checksum: abc123") {
			t.Errorf("expected trailer X-Checksum: abc123, got %q", trailer)
		}
		if strings.Contains(trailer, "Content-Length") {
			t.Errorf("expected forbidden trailer Content-Length to be skipped, got %q", trailer)
		}
	})

	t.Run("multiple trailer values are joined", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Trailer: http.Header{
				"X-Tag": []string{"a", "b"},
			},
			Body:          io.NopCloser(strings.NewReader("body")),
			ContentLength: -1,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		trailer := string(req.Header.TrailerHeader())
		if !strings.Contains(trailer, "X-Tag: a, b") {
			t.Errorf("expected trailer X-Tag: a, b, got %q", trailer)
		}
	})

	t.Run("write round trip with chunked body and trailer", func(t *testing.T) {
		t.Parallel()
		bodyContent := "chunked body content"
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/upload",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Trailer: http.Header{
				"X-Checksum": []string{"abc123"},
			},
			ContentLength: -1,
			Body:          io.NopCloser(strings.NewReader(bodyContent)),
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		var parsed fasthttp.Request
		if err := parsed.Read(bufio.NewReader(bytes.NewReader(buf.Bytes()))); err != nil {
			t.Fatalf("unexpected error reading request back: %v", err)
		}

		if string(parsed.Body()) != bodyContent {
			t.Errorf("expected body %q, got %q", bodyContent, parsed.Body())
		}
		if string(parsed.Header.PeekTrailer("X-Checksum")) != "abc123" {
			t.Errorf("expected trailer value abc123, got %q", parsed.Header.PeekTrailer("X-Checksum"))
		}
	})

	t.Run("trailer values from http.ReadRequest are synced at EOF", func(t *testing.T) {
		t.Parallel()
		raw := "POST /upload HTTP/1.1\r\n" +
			"Host: example.com\r\n" +
			"Transfer-Encoding: chunked\r\n" +
			"Trailer: X-Final\r\n" +
			"\r\n" +
			"4\r\ndata\r\n0\r\nX-Final: done\r\n\r\n"
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
		if err != nil {
			t.Fatalf("unexpected error reading raw request: %v", err)
		}
		if got := httpReq.Trailer.Get("X-Final"); got != "" {
			t.Fatalf("expected empty trailer value before the body is read, got %q", got)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		var parsed fasthttp.Request
		if err := parsed.Read(bufio.NewReader(bytes.NewReader(buf.Bytes()))); err != nil {
			t.Fatalf("unexpected error reading request back: %v", err)
		}
		if string(parsed.Body()) != "data" {
			t.Errorf("expected body data, got %q", parsed.Body())
		}
		if string(parsed.Header.PeekTrailer("X-Final")) != "done" {
			t.Errorf("expected trailer value done, got %q", parsed.Header.PeekTrailer("X-Final"))
		}
	})

	t.Run("trailer does not replace a header", func(t *testing.T) {
		t.Parallel()
		// The empty value and the key's spelling must not make a difference.
		for _, tc := range []struct {
			key, value         string
			disableNormalizing bool
		}{
			{"X-User", "alice", false},
			{"X-User", "", false},
			{"x-user", "alice", false},
			{"x-user", "alice", true},
		} {
			httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: a\r\n" +
				"Transfer-Encoding: chunked\r\nTrailer: X-User, X-Sum\r\n\r\n" +
				"4\r\ndata\r\n0\r\nX-User: admin\r\nX-Sum: 1\r\n\r\n")))
			if err != nil {
				t.Fatal(err)
			}
			httpReq.Header = http.Header{tc.key: {tc.value}}

			var req fasthttp.Request
			if tc.disableNormalizing {
				req.Header.DisableNormalizing()
			}
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)
			var buf bytes.Buffer
			bw := bufio.NewWriter(&buf)
			if err := req.Write(bw); err != nil {
				t.Fatal(err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatal(err)
			}

			got, err := http.ReadRequest(bufio.NewReader(&buf))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, got.Body); err != nil {
				t.Fatal(err)
			}
			if v := got.Header["X-User"]; !slices.Equal(v, []string{tc.value}) {
				t.Errorf("%v: got header %q, want %q", tc, v, tc.value)
			}
			if v, ok := got.Trailer["X-User"]; ok {
				t.Errorf("%v: got trailer X-User %q, want none", tc, v)
			}
			if v := got.Trailer.Get("X-Sum"); v != "1" {
				t.Errorf("%v: got trailer X-Sum %q, want 1", tc, v)
			}
		}
	})

	t.Run("trailer does not replace a header set after the conversion", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name     string
			set      func(req *fasthttp.Request)
			header   []string // X-User of the header section
			trailer  []string // X-User of the trailer section
			keepsSum bool
		}{
			{"Set", func(req *fasthttp.Request) {
				req.Header.Set("X-User", "alice")
			}, []string{"alice"}, nil, true},
			{"Add", func(req *fasthttp.Request) {
				req.Header.Add("X-User", "alice")
				req.Header.Add("X-User", "bob")
			}, []string{"alice", "bob"}, nil, true},
			{"Set without normalizing", func(req *fasthttp.Request) {
				req.Header.DisableNormalizing()
				req.Header.Set("x-user", "alice")
			}, []string{"alice"}, nil, true},
			{"Set after the body", func(req *fasthttp.Request) {
				req.Body()
				req.Header.Set("X-User", "alice")
				if v := req.Header.PeekAll("X-User"); len(v) != 1 || string(v[0]) != "alice" {
					t.Errorf("got %q, want alice", v)
				}
			}, []string{"alice"}, []string{"admin"}, true},
			{"announced", func(req *fasthttp.Request) {
				if err := req.Header.AddTrailer("X-User"); err != nil {
					t.Error(err)
				}
				req.Header.Set("X-User", "alice")
			}, nil, []string{"alice"}, true},
			{"no trailers", func(req *fasthttp.Request) {
				req.Body()
				req.Header.Del("Trailer")
			}, nil, nil, false},
			{"no trailers before the body", func(req *fasthttp.Request) {
				req.Header.Del("Trailer")
				req.Body()
			}, nil, nil, false},
		} {
			httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: a\r\n" +
				"Transfer-Encoding: chunked\r\nTrailer: X-User, X-Sum\r\n\r\n" +
				"4\r\ndata\r\n0\r\nX-User: admin\r\nX-Sum: 1\r\n\r\n")))
			if err != nil {
				t.Fatal(err)
			}
			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)
			tc.set(&req)
			var buf bytes.Buffer
			bw := bufio.NewWriter(&buf)
			if err := req.Write(bw); err != nil {
				t.Fatal(err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatal(err)
			}

			got, err := http.ReadRequest(bufio.NewReader(&buf))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, got.Body); err != nil {
				t.Fatal(err)
			}
			if v := got.Header["X-User"]; !slices.Equal(v, tc.header) {
				t.Errorf("%s: got header %q, want %q", tc.name, v, tc.header)
			}
			if v := got.Trailer["X-User"]; !slices.Equal(v, tc.trailer) {
				t.Errorf("%s: got trailer X-User %q, want %q", tc.name, v, tc.trailer)
			}
			if v := got.Trailer.Get("X-Sum"); (v == "1") != tc.keepsSum {
				t.Errorf("%s: got trailer X-Sum %q", tc.name, v)
			}
		}
	})

	t.Run("header getters skip converted trailers", func(t *testing.T) {
		t.Parallel()
		var req, dst fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(&http.Request{
			Method:  http.MethodPost,
			Body:    io.NopCloser(strings.NewReader("data")),
			Trailer: http.Header{"X-Sum": {"1"}, "User-Agent": {"client"}},
		}, &req)
		req.CopyTo(&dst)
		for _, h := range []*fasthttp.RequestHeader{&req.Header, &dst.Header} {
			for key, want := range map[string]string{"X-Sum": "1", "User-Agent": "client"} {
				if v := h.Peek(key); v != nil {
					t.Errorf("Peek(%q) = %q, want none", key, v)
				}
				if v := h.PeekAll(key); len(v) != 0 {
					t.Errorf("PeekAll(%q) = %q, want none", key, v)
				}
				if v := h.PeekTrailer(key); string(v) != want {
					t.Errorf("PeekTrailer(%q) = %q, want %q", key, v, want)
				}
			}
		}
	})

	t.Run("materialized body writes synced trailer values", func(t *testing.T) {
		t.Parallel()
		raw := "POST /upload HTTP/1.1\r\n" +
			"Host: example.com\r\n" +
			"Transfer-Encoding: chunked\r\n" +
			"Trailer: X-Final\r\n" +
			"\r\n" +
			"4\r\ndata\r\n0\r\nX-Final: done\r\n\r\n"
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
		if err != nil {
			t.Fatalf("unexpected error reading raw request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		if string(req.Body()) != "data" {
			t.Errorf("expected body data, got %q", req.Body())
		}
		if v := req.Header.Peek("X-Final"); v != nil {
			t.Errorf("Peek returned a trailer after EOF: %q", v)
		}
		if v := req.Header.PeekAll("X-Final"); len(v) != 0 {
			t.Errorf("PeekAll returned a trailer after EOF: %q", v)
		}
		if string(req.Header.PeekTrailer("X-Final")) != "done" {
			t.Errorf("expected trailer value done, got %q", req.Header.PeekTrailer("X-Final"))
		}

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		var parsed fasthttp.Request
		if err := parsed.Read(bufio.NewReader(bytes.NewReader(buf.Bytes()))); err != nil {
			t.Fatalf("unexpected error reading request back: %v", err)
		}
		if string(parsed.Body()) != "data" {
			t.Errorf("expected body data, got %q", parsed.Body())
		}
		if string(parsed.Header.PeekTrailer("X-Final")) != "done" {
			t.Errorf("expected trailer value done, got %q", parsed.Header.PeekTrailer("X-Final"))
		}
	})

	t.Run("attached body with trailers is closed after write", func(t *testing.T) {
		t.Parallel()
		closed := false
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Trailer: http.Header{
				"X-Checksum": []string{"abc123"},
			},
			Body:          &closeTrackingReader{Reader: strings.NewReader("data"), closed: &closed},
			ContentLength: -1,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		if !closed {
			t.Error("expected the attached body to be closed after write")
		}
	})

	t.Run("explicit Authorization header wins over URL credentials", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			URL: &url.URL{
				Path: "/",
				User: url.UserPassword("user", "pass"),
			},
			Header: http.Header{
				"Authorization": []string{"Bearer explicit-token"},
			},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		if !strings.Contains(buf.String(), "Authorization: Bearer explicit-token\r\n") {
			t.Errorf("expected the explicit Authorization header on the wire, got:\n%s", buf.String())
		}
		if strings.Contains(buf.String(), "Basic") {
			t.Errorf("expected no Basic credentials on the wire, got:\n%s", buf.String())
		}
	})

	t.Run("URL credentials become Basic authorization", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			URL: &url.URL{
				Path: "/",
				User: url.UserPassword("user", "pass"),
			},
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// base64("user:pass"), the same credentials net/http.Client would send.
		if !strings.Contains(buf.String(), "Authorization: Basic dXNlcjpwYXNz\r\n") {
			t.Errorf("expected Basic credentials on the wire, got:\n%s", buf.String())
		}
	})

	for _, scheme := range []string{"https", "http"} {
		t.Run("absolute-form "+scheme+" target keeps its absolute-form request line", func(t *testing.T) {
			t.Parallel()
			httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
				"GET " + scheme + "://example.com/path?a=b HTTP/1.1\r\n\r\n")))
			if err != nil {
				t.Fatalf("unexpected error reading request: %v", err)
			}

			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

			var buf bytes.Buffer
			bw := bufio.NewWriter(&buf)
			if err := req.Write(bw); err != nil {
				t.Fatalf("unexpected error writing request: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("unexpected error flushing request: %v", err)
			}

			// The target a request addressed to a proxy carries survives
			// whatever its scheme: only a non-http scheme is set on the URI,
			// and a parsed URI would rewrite the request line in origin-form.
			wire := buf.String()
			want := "GET " + scheme + "://example.com/path?a=b HTTP/1.1\r\n"
			if !strings.HasPrefix(wire, want) {
				t.Errorf("expected an absolute-form request line, got:\n%s", wire)
			}
		})

		t.Run("opaque "+scheme+" target is used as it is", func(t *testing.T) {
			t.Parallel()
			httpReq := &http.Request{
				Method: http.MethodGet,
				URL:    &url.URL{Scheme: scheme, Opaque: "//example.com/path", RawQuery: "a=b"},
				Host:   "example.com",
				Header: http.Header{},
			}

			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

			var buf bytes.Buffer
			bw := bufio.NewWriter(&buf)
			if err := req.Write(bw); err != nil {
				t.Fatalf("unexpected error writing request: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("unexpected error flushing request: %v", err)
			}

			// The request line net/http writes for the same request.
			wire := buf.String()
			want := "GET " + scheme + "://example.com/path?a=b HTTP/1.1\r\n"
			if !strings.HasPrefix(wire, want) {
				t.Errorf("expected the opaque request target, got:\n%s", wire)
			}
		})
	}

	for _, scheme := range []string{"https", "http"} {
		t.Run("explicit Authorization header wins over absolute-form "+scheme+" target credentials", func(t *testing.T) {
			t.Parallel()
			httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
				"GET " + scheme + "://url-user:url-pass@example.com/ HTTP/1.1\r\n" +
					"Authorization: Bearer explicit-token\r\n\r\n")))
			if err != nil {
				t.Fatalf("unexpected error reading request: %v", err)
			}

			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

			var buf bytes.Buffer
			bw := bufio.NewWriter(&buf)
			if err := req.Write(bw); err != nil {
				t.Fatalf("unexpected error writing request: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("unexpected error flushing request: %v", err)
			}

			wire := buf.String()
			if !strings.HasPrefix(wire, "GET / HTTP/1.1\r\n") {
				t.Errorf("expected an origin-form request line, got:\n%s", wire)
			}
			if !strings.Contains(wire, "Authorization: Bearer explicit-token\r\n") {
				t.Errorf("expected the explicit Authorization header on the wire, got:\n%s", wire)
			}
			if strings.Contains(wire, "url-user") || strings.Contains(wire, "url-pass") || strings.Contains(wire, "Basic") {
				t.Errorf("expected no URL credentials on the wire, got:\n%s", wire)
			}
		})
	}

	t.Run("absolute-form target credentials become Basic authorization", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"GET http://url-user:url-pass@example.com/ HTTP/1.1\r\n\r\n")))
		if err != nil {
			t.Fatalf("unexpected error reading request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "GET / HTTP/1.1\r\n") {
			t.Errorf("expected an origin-form request line, got:\n%s", wire)
		}
		// base64("url-user:url-pass"), the same credentials net/http.Client would send.
		if !strings.Contains(wire, "Authorization: Basic dXJsLXVzZXI6dXJsLXBhc3M=\r\n") {
			t.Errorf("expected Basic credentials on the wire, got:\n%s", wire)
		}
		if strings.Contains(wire, "url-user:url-pass@") {
			t.Errorf("expected no userinfo in the request target, got:\n%s", wire)
		}
	})

	t.Run("URL credentials with an empty username become Basic authorization", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "GET",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			URL: &url.URL{
				Path: "/",
				User: url.UserPassword("", "secret"),
			},
			Header: http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		// base64(":secret"), the same credentials net/http.Client would send.
		if !strings.Contains(buf.String(), "Authorization: Basic OnNlY3JldA==\r\n") {
			t.Errorf("expected Basic credentials on the wire, got:\n%s", buf.String())
		}
	})

	t.Run("absolute-form target credentials with an empty username become Basic authorization", func(t *testing.T) {
		t.Parallel()
		httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"GET http://:secret@example.com/ HTTP/1.1\r\n\r\n")))
		if err != nil {
			t.Fatalf("unexpected error reading request: %v", err)
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasPrefix(wire, "GET / HTTP/1.1\r\n") {
			t.Errorf("expected an origin-form request line, got:\n%s", wire)
		}
		// base64(":secret"), the same credentials net/http.Client would send.
		if !strings.Contains(wire, "Authorization: Basic OnNlY3JldA==\r\n") {
			t.Errorf("expected Basic credentials on the wire, got:\n%s", wire)
		}
		if strings.Contains(wire, ":secret@") {
			t.Errorf("expected no userinfo in the request target, got:\n%s", wire)
		}
	})

	t.Run("no Content-Type is added for a body without one", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			URL:           &url.URL{Path: "/"},
			Header:        http.Header{},
			ContentLength: 4,
			Body:          io.NopCloser(strings.NewReader("data")),
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		if strings.Contains(buf.String(), "Content-Type:") {
			t.Errorf("expected no Content-Type header on the wire, got:\n%s", buf.String())
		}
	})

	t.Run("no Content-Type is added for a bodiless request", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			URL:        &url.URL{Path: "/"},
			Header:     http.Header{},
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		if strings.Contains(buf.String(), "Content-Type:") {
			t.Errorf("expected no Content-Type header on the wire, got:\n%s", buf.String())
		}
	})

	t.Run("explicit Content-Type is preserved", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			URL:        &url.URL{Path: "/"},
			Header: http.Header{
				"Content-Type": []string{"text/plain"},
			},
			ContentLength: 4,
			Body:          io.NopCloser(strings.NewReader("data")),
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		if !strings.Contains(buf.String(), "Content-Type: text/plain\r\n") {
			t.Errorf("expected the explicit Content-Type header on the wire, got:\n%s", buf.String())
		}
	})

	t.Run("body longer than content length is not written past the boundary", func(t *testing.T) {
		t.Parallel()
		closed := false
		httpReq := &http.Request{
			Method:     "POST",
			RequestURI: "/upload",
			Proto:      "HTTP/1.1",
			Host:       "example.com",
			Header:     http.Header{},
			Body: &closeTrackingReader{
				Reader: strings.NewReader("dataGET /smuggled HTTP/1.1\r\nHost: example.com\r\n\r\n"),
				closed: &closed,
			},
			ContentLength: 4,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		err := req.Write(bw)
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		if !errors.Is(err, errBodyTooLong) {
			t.Errorf("expected the write to report a too long body, got: %v", err)
		}

		wire := buf.String()
		if strings.Contains(wire, "smuggled") {
			t.Errorf("expected no data past the declared body boundary, got:\n%s", wire)
		}
		if !strings.HasSuffix(wire, "\r\n\r\ndata") {
			t.Errorf("expected the body to be truncated to the declared length, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Content-Length: 4\r\n") {
			t.Errorf("expected the declared content length on the wire, got:\n%s", wire)
		}
		if !closed {
			t.Error("expected the attached body to be closed after write")
		}
	})

	t.Run("body matching content length is written in full", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/upload",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("data")),
			ContentLength: 4,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error writing request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error flushing request: %v", err)
		}

		wire := buf.String()
		if !strings.HasSuffix(wire, "\r\n\r\ndata") {
			t.Errorf("expected the whole body on the wire, got:\n%s", wire)
		}
		if !strings.Contains(wire, "Content-Length: 4\r\n") {
			t.Errorf("expected the declared content length on the wire, got:\n%s", wire)
		}
	})

	t.Run("body shorter than content length fails", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/upload",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader("da")),
			ContentLength: 4,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err == nil {
			t.Error("expected an error when the body is shorter than the content length")
		}
	})

	t.Run("body read error", func(t *testing.T) {
		t.Parallel()
		httpReq := &http.Request{
			Method:        "POST",
			RequestURI:    "/",
			Proto:         "HTTP/1.1",
			Host:          "example.com",
			Header:        http.Header{},
			Body:          io.NopCloser(iotest.ErrReader(errors.New("read error"))),
			ContentLength: 10,
		}

		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

		_, err := io.ReadAll(req.BodyStream())
		if err == nil {
			t.Fatal("expected error when reading body stream, got nil")
		}
	})
}

func TestConvertNetHTTPRequestToFastHTTPRequestConnectThroughHostClient(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	targetCh := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			t.Errorf("unexpected error accepting connection: %v", err)
			return
		}
		defer c.Close()
		r, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			t.Errorf("unexpected error reading request: %v", err)
			return
		}
		targetCh <- r.RequestURI
		if _, err := c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")); err != nil {
			t.Errorf("unexpected error writing response: %v", err)
		}
	}()

	httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
		"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")))
	if err != nil {
		t.Fatalf("unexpected error reading request: %v", err)
	}

	var req fasthttp.Request
	ConvertNetHTTPRequestToFastHTTPRequest(httpReq, &req)

	// HostClient.Do accesses the URI and resets its path normalization
	// before writing the request.
	c := &fasthttp.HostClient{
		Addr: "example.com:443",
		Dial: func(string) (net.Conn, error) { return ln.Dial() },
	}
	var resp fasthttp.Response
	if err := c.DoTimeout(&req, &resp, 5*time.Second); err != nil {
		t.Fatalf("unexpected error doing request: %v", err)
	}

	select {
	case target := <-targetCh:
		if target != "example.com:443" {
			t.Errorf("expected the authority-form target example.com:443, got %q", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
	}
}

func TestConvertRequestProtocolVersion(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		protocol, wantProto  string
		wantMajor, wantMinor int
	}{
		{"HTTP/2", "HTTP/2.0", 2, 0},
		{"HTTP/1.0", "HTTP/1.0", 1, 0},
		{"HTTP/1.1", "HTTP/1.1", 1, 1},
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodGet)
		ctx.Request.SetRequestURI("/")
		ctx.Request.Header.SetHost("example.com")
		ctx.Request.Header.SetProtocol(tc.protocol)

		var r http.Request
		if err := ConvertRequest(ctx, &r, true); err != nil {
			t.Fatalf("ConvertRequest(%s) error: %v", tc.protocol, err)
		}
		if r.Proto != tc.wantProto || r.ProtoMajor != tc.wantMajor || r.ProtoMinor != tc.wantMinor {
			t.Errorf("%s -> %q %d.%d, want %q %d.%d",
				tc.protocol, r.Proto, r.ProtoMajor, r.ProtoMinor, tc.wantProto, tc.wantMajor, tc.wantMinor)
		}
	}
}

func TestConvertRequestCarriesTrailers(t *testing.T) {
	t.Parallel()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.SetHost("example.com")
	ctx.Request.SetBodyString("body")
	if err := ctx.Request.Header.SetTrailer("Foo"); err != nil {
		t.Fatalf("SetTrailer() error: %v", err)
	}
	ctx.Request.Header.Add("Foo", "one")
	ctx.Request.Header.Add("Foo", "two")

	var r http.Request
	if err := ConvertRequest(ctx, &r, true); err != nil {
		t.Fatalf("ConvertRequest() error: %v", err)
	}
	got := r.Trailer.Values("Foo")
	if len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Errorf("Trailer[Foo] = %q, want [one two]", got)
	}
	if v := r.Header.Values("Trailer"); v != nil {
		t.Errorf("Header[Trailer] = %q, want the announcement out of the header map", v)
	}
	if v := r.Header.Values("Foo"); v != nil {
		t.Errorf("Header[Foo] = %q, want announced trailers out of the header map", v)
	}
}

func TestConvertRequestResetsDestinationOnReuse(t *testing.T) {
	t.Parallel()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.SetHost("example.com")
	if err := ctx.Request.Header.SetTrailer("X-T"); err != nil {
		t.Fatal(err)
	}
	ctx.Request.Header.Set("X-T", "first")
	ctx.Request.Header.SetContentType("application/x-www-form-urlencoded")
	ctx.Request.SetBodyString("user=first")

	r := new(http.Request).WithContext(t.Context())
	if err := ConvertRequest(ctx, r, true); err != nil {
		t.Fatal(err)
	}
	if got := r.Trailer.Get("X-T"); got != "first" {
		t.Fatalf("Trailer[X-T] = %q, want first", got)
	}

	if got := r.PostFormValue("user"); got != "first" {
		t.Fatalf("PostFormValue(user) = %q, want first", got)
	}
	r.SetPathValue("id", "first")

	plain := &fasthttp.RequestCtx{}
	plain.Request.Header.SetMethod(fasthttp.MethodGet)
	plain.Request.SetRequestURI("/?user=second")
	plain.Request.Header.SetHost("example.com")
	if err := ConvertRequest(plain, r, false); err != nil {
		t.Fatal(err)
	}
	if got := r.FormValue("user"); got != "second" {
		t.Errorf("FormValue(user) = %q, want second", got)
	}
	if got := r.PostFormValue("user"); got != "" {
		t.Errorf("PostFormValue(user) = %q, want empty", got)
	}
	if r.PathValue("id") != "" || r.RequestURI != "" {
		t.Errorf("outgoing request retained path value %q or RequestURI %q", r.PathValue("id"), r.RequestURI)
	}
	if r.Context() != t.Context() {
		t.Error("caller context lost on reuse")
	}
	if r.Trailer != nil {
		t.Fatalf("Trailer = %v after a trailer-free request, want nil", r.Trailer)
	}
}

// An unannounced field from the trailer section still lands in Request.Trailer.
func TestConvertRequestCarriesUnannouncedTrailer(t *testing.T) {
	t.Parallel()

	raw := "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n" +
		"4\r\nbody\r\n0\r\nX-Late: v\r\n\r\n"
	ctx := &fasthttp.RequestCtx{}
	if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		t.Fatalf("Read() error: %v", err)
	}

	var r http.Request
	if err := ConvertRequest(ctx, &r, true); err != nil {
		t.Fatal(err)
	}
	if got := r.Trailer.Get("X-Late"); got != "v" {
		t.Fatalf("Trailer[X-Late] = %q, want v", got)
	}
	if v := r.Header.Values("X-Late"); v != nil {
		t.Fatalf("Header[X-Late] = %q, want the trailer out of the header map", v)
	}
}

func BenchmarkConvertRequestTrailers(b *testing.B) {
	raw := "POST /test HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n" +
		"4\r\nbody\r\n0\r\nX-A: one\r\nX-B: two\r\n\r\n"
	ctx := &fasthttp.RequestCtx{}
	if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		b.Fatal(err)
	}
	var httpReq http.Request
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = ConvertRequest(ctx, &httpReq, true)
	}
}

// A User-Agent received only as a trailer reaches Request.Trailer, not
// Request.Header.
func TestConvertRequestSpecialTrailerStaysOutOfHeader(t *testing.T) {
	t.Parallel()

	ctx := &fasthttp.RequestCtx{}
	err := ctx.Request.Read(bufio.NewReader(strings.NewReader(
		"GET / HTTP/1.1\r\nHost: a\r\nTrailer: User-Agent\r\nTransfer-Encoding: chunked\r\n\r\n0\r\nUser-Agent: late\r\n\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	var r http.Request
	if err := ConvertRequest(ctx, &r, true); err != nil {
		t.Fatalf("ConvertRequest() error: %v", err)
	}
	if v := r.Header.Values("User-Agent"); v != nil {
		t.Errorf("Header[User-Agent] = %q, want it out of the header map", v)
	}
	if got := r.Trailer.Values("User-Agent"); len(got) != 1 || got[0] != "late" {
		t.Errorf("Trailer[User-Agent] = %q, want [late]", got)
	}
}

// A converted outgoing request with trailers is written chunked, the only
// framing net/http sends trailers with.
func TestConvertRequestOutgoingTrailersAreChunked(t *testing.T) {
	t.Parallel()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("http://example.com/")
	ctx.Request.SetBodyString("body")
	if err := ctx.Request.Header.SetTrailer("X-Sum"); err != nil {
		t.Fatal(err)
	}
	ctx.Request.Header.Set("X-Sum", "123")

	var r http.Request
	if err := ConvertRequest(ctx, &r, false); err != nil {
		t.Fatalf("ConvertRequest() error: %v", err)
	}
	var buf bytes.Buffer
	if err := r.Write(&buf); err != nil {
		t.Fatalf("Write() error: %v", err)
	}
	wire := buf.String()
	if !strings.Contains(wire, "Transfer-Encoding: chunked\r\n") || !strings.HasSuffix(wire, "0\r\nX-Sum: 123\r\n\r\n") {
		t.Fatalf("wire = %q, want a chunked body followed by the trailer", wire)
	}
}

// parseOriginForm parses a target as url.ParseRequestURI does, or not at all.
func FuzzParseOriginForm(f *testing.F) {
	for _, target := range []string{
		"/", "/a/b.c", "/a?b=c", "/a?", "/a??", "/?", "//a/b", "/a%2Fb", "/a%", "/a b", "/a\tb",
		"/a?b c", "/a?b\x00c", "/a?b\x7fc", "/a\x7f", "/über", "/a?q=ü", "/-_.~$&+,:;=@", "/a!b", "/a*b",
		"/a[b]", "/a\"b", "/a\\b", "/a?b#c", "/a#b", "*", "", "a/b", "http://example.com/a?b", "/a?b=%zz",
	} {
		f.Add(target)
	}
	f.Fuzz(func(t *testing.T, target string) {
		got := parseOriginForm(target)
		if got == nil {
			return
		}
		want, err := url.ParseRequestURI(target)
		if err != nil {
			t.Fatalf("parseOriginForm(%q) accepted a target url.ParseRequestURI refuses: %v", target, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseOriginForm(%q) = %#v, want %#v", target, *got, *want)
		}
	})
}

// appendTCPAddr spells an address as its String method does, or not at all.
func TestAppendTCPAddr(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		addr net.Addr
		ok   bool
	}{
		{&net.TCPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 54321}, true},
		{&net.TCPAddr{IP: net.IPv4(203, 0, 113, 7).To4(), Port: 65535}, true},
		{&net.TCPAddr{IP: net.ParseIP("2001:db8::8a2e:370:7334")}, true},
		{&net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 80}, true},
		{&net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 80, Zone: "eth0"}, false},
		{&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: -1}, false},
		{&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 65536}, false},
		{&net.TCPAddr{Port: 80}, false},
		{(*net.TCPAddr)(nil), false},
		{&net.UnixAddr{Name: "/tmp/sock", Net: "unix"}, false},
	} {
		want := ""
		if tc.ok {
			want = tc.addr.String()
		}
		if got, ok := appendTCPAddr(nil, tc.addr); string(got) != want || ok != tc.ok {
			t.Errorf("appendTCPAddr(%#v) = (%q, %v), want (%q, %v)", tc.addr, got, ok, want, tc.ok)
		}
	}
}

type convertContextKey struct{}

// A reused request keeps its context and its header map, and nothing else of
// the request it held before.
func TestConvertRequestResetsReusedRequest(t *testing.T) {
	t.Parallel()

	for _, base := range []context.Context{
		context.Background(),
		context.WithValue(context.Background(), convertContextKey{}, "v"),
	} {
		var ctx fasthttp.RequestCtx
		ctx.Request.SetRequestURI("/first?a=1")
		ctx.Request.Header.Set("X-First", "1")
		ctx.Request.Header.Set(fasthttp.HeaderTransferEncoding, "gzip")
		r := new(http.Request).WithContext(base)
		if err := ConvertRequest(&ctx, r, true); err != nil {
			t.Fatal(err)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		r.SetPathValue("id", "42")
		header := r.Header

		ctx.Request.Reset()
		ctx.Request.SetRequestURI("/second")
		ctx.Request.Header.Set("X-Second", "2")
		if err := ConvertRequest(&ctx, r, true); err != nil {
			t.Fatal(err)
		}
		if r.Context() != base {
			t.Errorf("Context() = %v, want the context of the reused request", r.Context())
		}
		if r.Form != nil || r.PathValue("id") != "" || len(r.TransferEncoding) != 0 {
			t.Errorf("form %v, path value %q, transfer encoding %q left from the request before", r.Form, r.PathValue("id"), r.TransferEncoding)
		}
		if want := (http.Header{"X-Second": {"2"}}); !reflect.DeepEqual(r.Header, want) || !reflect.DeepEqual(header, want) {
			t.Errorf("Header = %v in the same map = %v, want %v in both", r.Header, header, want)
		}
	}
}

// A server request without a body has http.NoBody, as net/http's server sets
// it. A client request keeps a body of length zero, which net/http writes as
// it did before.
func TestConvertRequestEmptyBody(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("http://example.com/")
	var r http.Request
	if err := ConvertRequest(&ctx, &r, true); err != nil {
		t.Fatal(err)
	}
	if r.Body != http.NoBody || r.ContentLength != 0 {
		t.Errorf("server request: body %T, length %d, want http.NoBody", r.Body, r.ContentLength)
	}
	if err := ConvertRequest(&ctx, &r, false); err != nil {
		t.Fatal(err)
	}
	if r.Body == nil || r.Body == http.NoBody {
		t.Errorf("client request: body %v, want a reader", r.Body)
	}
	if b, err := io.ReadAll(r.Body); err != nil || len(b) != 0 {
		t.Errorf("client request: read %q, %v", b, err)
	}
}

// A common header name is stored as it is, so it has to be spelled the way
// net/http spells it.
func TestCommonHeaderNamesAreCanonical(t *testing.T) {
	t.Parallel()

	for _, name := range commonHeaderNames {
		if got := commonHeaderKey([]byte(name)); got != http.CanonicalHeaderKey(name) {
			t.Errorf("commonHeaderKey(%q) = %q, want %q", name, got, http.CanonicalHeaderKey(name))
		}
		if got := commonHeaderKey([]byte(strings.ToLower(name))); got != "" {
			t.Errorf("commonHeaderKey(%q) = %q, want none", strings.ToLower(name), got)
		}
	}
}

func FuzzCanonicalHeaderKey(f *testing.F) {
	for _, key := range []string{"X-Custom", "x-custom", "X-custom", "Content-MD5", "X Y", ""} {
		f.Add(key)
	}
	f.Fuzz(func(t *testing.T, key string) {
		if got, want := canonicalHeaderKey(key), http.CanonicalHeaderKey(key); got != want {
			t.Fatalf("canonicalHeaderKey(%q) = %q, want %q", key, got, want)
		}
	})
}

// The header map is what net/http's Header.Add builds of the same lines:
// with common and other names, names that repeat, and names fasthttp did not
// normalize.
func TestConvertRequestHeaderMatchesAdd(t *testing.T) {
	t.Parallel()

	type line struct{ key, value string }
	for name, tc := range map[string]struct {
		lines     []line
		normalize bool
	}{
		"common":          {[]line{{"Accept", "*/*"}, {"Accept-Language", "en"}, {"X-Request-Id", "1"}, {"Referer", "r"}}, true},
		"custom":          {[]line{{"X-One", "1"}, {"X-Two", "2"}, {"X_three", "3"}}, true},
		"repeated":        {[]line{{"X-A", "1"}, {"Accept", "a"}, {"X-A", "2"}, {"X-B", "3"}, {"Accept", "b"}, {"X-A", "4"}}, true},
		"repeated in row": {[]line{{"Via", "1"}, {"Via", "2"}, {"Via", "3"}, {"X-A", "4"}, {"Via", "5"}}, true},
		"not normalized":  {[]line{{"x-lower", "1"}, {"X-UPPER", "2"}, {"accept", "3"}, {"X-Mixed-case", "4"}, {"x y", "5"}}, false},
		"folded together": {[]line{{"x-a", "1"}, {"X-A", "2"}, {"X-a", "3"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var ctx fasthttp.RequestCtx
			if !tc.normalize {
				ctx.Request.Header.DisableNormalizing()
			}
			ctx.Request.SetRequestURI("/")
			ctx.Request.Header.SetHost("example.com")
			want := http.Header{"Host": {"example.com"}}
			for _, l := range tc.lines {
				ctx.Request.Header.Add(l.key, l.value)
				want.Add(l.key, l.value)
			}
			// Into a new request and into one that is reused.
			var reused http.Request
			for range 2 {
				for _, r := range []*http.Request{new(http.Request), &reused} {
					if err := ConvertRequest(&ctx, r, true); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(r.Header, want) {
						t.Fatalf("Header = %v, want %v", r.Header, want)
					}
				}
			}
		})
	}
}

// A Transfer-Encoding that was received is in Request.TransferEncoding and not
// in the header map, and neither is the announcement of trailers.
func TestConvertRequestTransferEncoding(t *testing.T) {
	t.Parallel()

	raw := "POST / HTTP/1.1\r\nHost: a\r\nX-A: 1\r\nTransfer-Encoding: chunked\r\nTrailer: X-T\r\nX-A: 2\r\n\r\n4\r\nbody\r\n0\r\nX-T: t\r\n\r\n"
	var ctx fasthttp.RequestCtx
	if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		t.Fatal(err)
	}
	var r http.Request
	for range 2 { // into a new request, and into one that is reused
		if err := ConvertRequest(&ctx, &r, true); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.TransferEncoding, []string{"chunked"}) {
			t.Errorf("TransferEncoding = %q, want [chunked]", r.TransferEncoding)
		}
		if want := (http.Header{"Host": {"a"}, "X-A": {"1", "2"}}); !reflect.DeepEqual(r.Header, want) {
			t.Errorf("Header = %v, want %v", r.Header, want)
		}
	}
}

// The target of a request that has only a URL is what net/http writes for it,
// URL.RequestURI with any "#" escaped, whichever way it is put together.
func TestConvertNetHTTPRequestTargetMatchesRequestURI(t *testing.T) {
	t.Parallel()

	for _, u := range []*url.URL{
		{Path: "/"},
		{Path: "/a/b.c", RawQuery: "x=1&y=2"},
		{Path: "/a", RawQuery: "b#c"},
		{Path: "/a b", RawQuery: "c"},
		{Path: "/a%b", RawQuery: "c"},
		{Path: "/a/b", RawPath: "/a%2Fb", RawQuery: "c"},
		{Path: "/a", ForceQuery: true},
		{Path: "", RawQuery: "b"},
		{Path: "a/b", RawQuery: "c"},
		{Path: "*", RawQuery: "c"},
		{Opaque: "opaque", Path: "/a", RawQuery: "b"},
		{Path: "/-_.~$&+,:;=@", RawQuery: "-_.~$&+,:;=@/?ü"},
		{Path: "/a", RawQuery: strings.Repeat("b", maxStackTarget)},
	} {
		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(&http.Request{Method: http.MethodGet, URL: u, Host: "example.com"}, &req)
		want := strings.ReplaceAll(u.RequestURI(), "#", "%23")
		if got := string(req.Header.RequestURI()); got != want {
			t.Errorf("%#v: target %q, want %q", *u, got, want)
		}
	}
}

func TestConvertNetHTTPRequestTargetAuthority(t *testing.T) {
	t.Parallel()

	check := func(t *testing.T, r *http.Request, wantHost, wantRequestURI string) {
		t.Helper()
		var req fasthttp.Request
		ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
		if wantHost == "" && len(req.Header.Host()) != 0 {
			t.Errorf("unexpected host %q", req.Header.Host())
		}
		if wantHost == "" && len(req.URI().Host()) != 0 {
			t.Errorf("unexpected uri host %q", req.URI().Host())
		}
		if wantHost != "" && string(req.Header.Host()) != wantHost {
			t.Errorf("unexpected host %q, want %q", req.Header.Host(), wantHost)
		}
		if string(req.Header.RequestURI()) != wantRequestURI {
			t.Errorf("unexpected request uri %q, want %q", req.Header.RequestURI(), wantRequestURI)
		}
	}

	for _, tc := range []struct{ raw, wantHost, wantRequestURI string }{
		// An '@' after the authority.
		{"CONNECT a.example:443/@b.example:22 HTTP/1.1\r\nHost: a.example:443\r\n\r\n", "a.example:443", "a.example:443/@b.example:22"},
		{"CONNECT a.example:443?@b.example:22 HTTP/1.1\r\nHost: a.example:443\r\n\r\n", "a.example:443", "a.example:443?@b.example:22"},
		{"CONNECT user:pass@a.example:443/@b.example:22 HTTP/1.1\r\nHost: a.example:443\r\n\r\n", "a.example:443", "a.example:443/@b.example:22"},
		// A path that starts with two slashes.
		{"GET //x/admin HTTP/1.0\r\n\r\n", "", "/x/admin"},
		{"GET ///x/admin?a=//b HTTP/1.0\r\n\r\n", "", "/x/admin?a=//b"},
		{"GET //x/admin HTTP/1.1\r\nHost: a.example\r\n\r\n", "a.example", "//x/admin"},
	} {
		t.Run(strings.SplitN(tc.raw, " HTTP/", 2)[0], func(t *testing.T) {
			r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(tc.raw)))
			if err != nil {
				t.Fatal(err)
			}
			check(t, r, tc.wantHost, tc.wantRequestURI)
		})
	}

	t.Run("without RequestURI", func(t *testing.T) {
		check(t, &http.Request{Method: "GET", URL: &url.URL{Path: "//x/admin"}}, "", "/x/admin")
		check(t, &http.Request{Method: "GET", URL: &url.URL{Path: "//x/admin", RawQuery: "a=b"}}, "", "/x/admin?a=b")
	})
}

func TestIsFramingHeader(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		"Host": true, "content-length": true, "Transfer-ENCODING": true, "trailer": true,
		"": false, "Hosts": false, "Date": false, "Traile-": false, "Content-Lengtx": false, "Transfer-Encodinx": false,
	} {
		if got := isFramingHeader(name); got != want {
			t.Errorf("isFramingHeader(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestStreamedRequestBodyError(t *testing.T) {
	t.Parallel()

	type result struct {
		copied        string
		err, copyErr  error
		contentLength int64
	}
	large := strings.Repeat("x", 20000)
	for _, tc := range []struct {
		name, header, sent, want string
		contentLength            int64
		wantErr                  bool
	}{
		{"fixed length", "Content-Length: 5", "hello", "hello", 5, false},
		{"fixed length cut short", "Content-Length: 30000", large, large, 30000, true},
		{"chunked", "Transfer-Encoding: chunked", "5\r\nhello\r\n0\r\n\r\n", "hello", 5, false},
		{"chunked cut short", "Transfer-Encoding: chunked", "5\r\nhello\r\n", "", -1, true},
		{"broken chunk", "Transfer-Encoding: chunked", "5\r\nhello\r\nzz\r\n", "", -1, true},
	} {
		for _, converted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ConvertRequest %v", tc.name, converted), func(t *testing.T) {
				results := make(chan result, 1)
				read := func(r *http.Request) {
					var res result
					res.contentLength = r.ContentLength
					// Read half of the body and copy the rest.
					half := make([]byte, len(tc.want)/2)
					_, _ = io.ReadFull(r.Body, half)
					var b bytes.Buffer
					_, res.copyErr = io.Copy(&b, r.Body)
					res.copied = string(half) + b.String()
					_, res.err = r.Body.Read(make([]byte, 1))
					results <- res
				}
				handler := NewFastHTTPHandlerFunc(func(_ http.ResponseWriter, r *http.Request) { read(r) })
				if converted {
					handler = func(ctx *fasthttp.RequestCtx) {
						var r http.Request
						if err := ConvertRequest(ctx, &r, true); err != nil {
							t.Error(err)
						}
						read(&r)
					}
				}
				ln := fasthttputil.NewInmemoryListener()
				s := &fasthttp.Server{Handler: handler, StreamRequestBody: true, Logger: log.New(io.Discard, "", 0)}
				go s.Serve(ln) //nolint:errcheck
				defer ln.Close()
				c, err := ln.Dial()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := c.Write([]byte("POST / HTTP/1.1\r\nHost: h\r\n" + tc.header + "\r\n\r\n" + tc.sent)); err != nil {
					t.Fatal(err)
				}
				c.Close()
				select {
				case res := <-results:
					if res.copied != tc.want {
						t.Errorf("got %d bytes, want %d", len(res.copied), len(tc.want))
					}
					if res.contentLength != tc.contentLength {
						t.Errorf("got content length %d, want %d", res.contentLength, tc.contentLength)
					}
					if (res.copyErr != nil) != tc.wantErr {
						t.Errorf("unexpected copy error: %v", res.copyErr)
					}
					if (res.err != io.EOF) != tc.wantErr || res.err == nil {
						t.Errorf("unexpected read error: %v", res.err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("timeout")
				}
			})
		}
	}
}

// Trailers that follow an empty body survive the conversion to net/http and
// back: a handler that forwards such a request passes them on.
func TestConvertRequestEmptyBodyKeepsTrailers(t *testing.T) {
	t.Parallel()

	for _, announcement := range []string{"Trailer: X-Result\r\n", ""} {
		raw := "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n" + announcement + "\r\n0\r\nX-Result: done\r\n\r\n"
		var ctx fasthttp.RequestCtx
		if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		NewFastHTTPHandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			var req fasthttp.Request
			ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
			w := bufio.NewWriter(&wire)
			if err := errors.Join(req.Write(w), w.Flush()); err != nil {
				t.Error(err)
			}
		})(&ctx)
		got, err := http.ReadRequest(bufio.NewReader(&wire))
		if err != nil {
			t.Fatal(err)
		}
		if body, err := io.ReadAll(got.Body); err != nil || len(body) != 0 {
			t.Errorf("body = %q, %v, want an empty one", body, err)
		}
		if value := got.Trailer.Get("X-Result"); value != "done" {
			t.Errorf("announced with %q: trailer = %q, want %q", announcement, value, "done")
		}
	}
}
