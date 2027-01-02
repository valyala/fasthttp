package fasthttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unsafe"

	"github.com/valyala/bytebufferpool"
)

func TestInvalidTrailers(t *testing.T) {
	t.Parallel()

	// The scanner rejects the unknown transfer-encoding as soon as its line
	// is complete instead of waiting for the header block terminator.
	if err := (&Response{}).Read(bufio.NewReader(strings.NewReader("HTTP/1.1 200\r\nTransfer-Encoding:\xff\n\n0\r\n0"))); err == nil || !strings.Contains(err.Error(), "unsupported transfer-encoding") {
		t.Errorf("%#v", err)
	}
	if err := (&Response{}).Read(bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\nTRaILeR:,\r\n\r\n"))); !errors.Is(err, ErrBadTrailer) {
		t.Error(err)
	}
	if err := (&Response{}).Read(bufio.NewReader(strings.NewReader("TRaILeR:,\r\n\r\n"))); !strings.Contains(err.Error(), "cannot find whitespace in the first line of response") {
		t.Error(err)
	}
}

func TestResponseEmptyTransferEncodingError(t *testing.T) {
	t.Parallel()

	var r Response

	response := "HTTP/1.1 200 OK\r\nContent-Type: aaa\r\nTransfer-Encoding: \r\nContent-Length: 9\r\n\r\nSome body"
	br := bufio.NewReader(bytes.NewBufferString(response))
	if err := r.Read(br); err == nil {
		t.Fatal("expected an error")
	}
	expectNetHTTPReadResponseError(t, response, "net/http accepted response with empty Transfer-Encoding")
}

func expectNetHTTPReadResponseError(t *testing.T, response, msg string) {
	t.Helper()

	resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(response)), nil)
	if resp != nil && resp.Body != nil {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Fatalf("cannot close response body: %v", closeErr)
		}
	}
	if err == nil {
		t.Fatal(msg)
	}
}

// Don't send the fragment/hash/# part of a URL to the server.
func TestFragmentInURIRequest(t *testing.T) {
	t.Parallel()

	var req Request
	req.SetRequestURI("https://docs.gitlab.com/ee/user/project/integrations/webhooks.html#events")

	var b bytes.Buffer
	req.WriteTo(&b) //nolint:errcheck
	got := b.String()
	expected := "GET /ee/user/project/integrations/webhooks.html HTTP/1.1\r\nHost: docs.gitlab.com\r\n\r\n"

	if got != expected {
		t.Errorf("got %q expected %q", got, expected)
	}
}

func TestIssue875(t *testing.T) {
	t.Parallel()

	type testcase struct {
		uri              string
		expectedRedirect string
		expectedLocation string
	}

	testcases := []testcase{
		{
			uri:              `http://localhost:3000/?redirect=foo%0d%0aSet-Cookie:%20SESSIONID=MaliciousValue%0d%0a`,
			expectedRedirect: "foo\r\nSet-Cookie: SESSIONID=MaliciousValue\r\n",
			expectedLocation: "Location: foo  Set-Cookie: SESSIONID=MaliciousValue",
		},
		{
			uri:              `http://localhost:3000/?redirect=foo%0dSet-Cookie:%20SESSIONID=MaliciousValue%0d%0a`,
			expectedRedirect: "foo\rSet-Cookie: SESSIONID=MaliciousValue\r\n",
			expectedLocation: "Location: foo Set-Cookie: SESSIONID=MaliciousValue",
		},
		{
			uri:              `http://localhost:3000/?redirect=foo%0aSet-Cookie:%20SESSIONID=MaliciousValue%0d%0a`,
			expectedRedirect: "foo\nSet-Cookie: SESSIONID=MaliciousValue\r\n",
			expectedLocation: "Location: foo Set-Cookie: SESSIONID=MaliciousValue",
		},
	}

	for i, tcase := range testcases {
		caseName := strconv.FormatInt(int64(i), 10)
		t.Run(caseName, func(subT *testing.T) {
			ctx := &RequestCtx{
				Request:  Request{},
				Response: Response{},
			}
			ctx.Request.SetRequestURI(tcase.uri)

			q := string(ctx.QueryArgs().Peek("redirect"))
			if q != tcase.expectedRedirect {
				subT.Errorf("unexpected redirect query value, got: %+v", q)
			}
			ctx.Response.Header.Set("Location", q)

			if !strings.Contains(ctx.Response.String(), tcase.expectedLocation) {
				subT.Errorf("invalid escaping, got\n%q", ctx.Response.String())
			}
		})
	}
}

func TestRequestCopyTo(t *testing.T) {
	t.Parallel()

	var req Request

	// empty copy
	testRequestCopyTo(t, &req)

	// init
	expectedContentType := "application/x-www-form-urlencoded; charset=UTF-8"
	expectedHost := "test.com"
	expectedBody := "0123=56789"
	s := fmt.Sprintf("POST / HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
		expectedHost, expectedContentType, len(expectedBody), expectedBody)
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := req.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	req.DisableRedirectPathNormalizing = true
	req.SetTimeout(5 * time.Second)
	testRequestCopyTo(t, &req)
}

// A request with special headers disabled is written from its fields alone,
// and so is its copy: nothing is added for Host, Content-Type and
// Content-Length next to the fields that are set.
func TestRequestCopyToDisableSpecialHeader(t *testing.T) {
	t.Parallel()

	var req Request
	req.Header.DisableSpecialHeader()
	req.Header.SetMethod(MethodPost)
	req.SetRequestURI("http://example.com/path")
	req.Header.Set(HeaderHost, "origin.example")
	req.Header.Set(HeaderContentType, "text/plain")
	req.Header.Set(HeaderContentLength, "2")
	req.SetBodyString("hi")

	var dst Request
	req.CopyTo(&dst)
	if got, want := dst.String(), req.String(); got != want {
		t.Fatalf("the copy is written as %q, want %q", got, want)
	}
	if got, want := dst.Header.Host(), req.Header.Host(); !bytes.Equal(got, want) {
		t.Fatalf("the copy has the host %q, want %q", got, want)
	}
	if !dst.Header.EnableSpecialHeader() {
		t.Fatal("RequestHeader.CopyTo must copy the DisableSpecialHeader setting")
	}
}

func TestRequestCopyToMultipartForm(t *testing.T) {
	t.Parallel()

	const body = "--foobar\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n" +
		"--foobar\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\nfile content\r\n" +
		"--foobar--\r\n"
	raw := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: test.com\r\nContent-Type: multipart/form-data; boundary=foobar\r\nContent-Length: %d\r\n\r\n%s",
		len(body), body)

	tests := []struct {
		// read puts the request in the state where its body is only a parsed
		// multipart form, which is what the server leaves it in.
		read func(t *testing.T, req *Request)
		name string
	}{
		{
			name: "parsed while reading",
			read: func(t *testing.T, req *Request) {
				if err := req.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			},
		},
		{
			// What a server with StreamRequestBody does: a form of known size is
			// parsed ahead of the handler there too.
			name: "parsed while reading with a body stream",
			read: func(t *testing.T, req *Request) {
				br := bufio.NewReader(strings.NewReader(raw))
				if err := req.Header.Read(br); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if err := req.ContinueReadBodyStream(br, 1<<20); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var req Request
			tt.read(t, &req)
			defer req.RemoveMultipartFormFiles()
			if !req.onlyMultipartForm() {
				t.Fatal("expecting a request with nothing of its body left but the parsed form")
			}

			var dst Request
			req.CopyTo(&dst)
			defer dst.RemoveMultipartFormFiles()

			if got, want := dst.Body(), req.Body(); len(got) == 0 || !bytes.Equal(got, want) {
				t.Fatalf("unexpected body of the copy %q. Expecting %q", got, want)
			}
			if got, want := dst.String(), req.String(); got != want {
				t.Fatalf("unexpected copy:\n%q\nExpecting:\n%q", got, want)
			}

			// The copy holds the body, not the form: it parses its own.
			if dst.multipartForm != nil {
				t.Fatal("the copy shares the multipart form of the original")
			}
			f, err := dst.MultipartForm()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := f.Value["field"]; len(got) != 1 || got[0] != "value" {
				t.Fatalf("unexpected field %q. Expecting %q", got, "value")
			}
			files := f.File["file"]
			if len(files) != 1 || files[0].Filename != "a.txt" {
				t.Fatalf("unexpected files %v", files)
			}
			fh, err := files[0].Open()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			defer fh.Close()
			content, err := io.ReadAll(fh)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(content) != "file content" {
				t.Fatalf("unexpected file content %q. Expecting %q", content, "file content")
			}

			// Dropping the form of the copy leaves the original alone.
			dst.RemoveMultipartFormFiles()
			if req.multipartForm == nil || len(req.Body()) == 0 {
				t.Fatal("removing the form of the copy changed the original")
			}
		})
	}
}

// A form whose parts can't be read back has no body to copy. The copy must
// end up without one, not with whatever the failed attempt wrote.
func TestRequestCopyToMultipartFormUnreadableFile(t *testing.T) {
	t.Parallel()

	var req Request
	req.multipartFormBoundary = "foobar"
	req.multipartForm = &multipart.Form{
		Value: map[string][]string{"field": {"value"}},
		File: map[string][]*multipart.FileHeader{
			// There is no content behind it, so opening it fails.
			"file": {{Filename: "gone.txt", Header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="gone.txt"`}}}},
		},
	}
	if !req.onlyMultipartForm() {
		t.Fatal("expecting a request with nothing of its body left but the parsed form")
	}

	var dst Request
	dst.SetBodyString("previous body")
	req.CopyTo(&dst)
	if got := dst.Body(); len(got) != 0 {
		t.Fatalf("unexpected body of the copy %q. Expecting none", got)
	}
}

// A body that was kept next to its form is copied as it is, the form is
// parsed again by the copy when it is asked for.
func TestRequestCopyToMultipartFormFromBody(t *testing.T) {
	t.Parallel()

	const body = "--foobar\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n--foobar--\r\n"

	var req Request
	req.Header.SetContentType("multipart/form-data; boundary=foobar")
	req.SetBodyString(body)
	if _, err := req.MultipartForm(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer req.RemoveMultipartFormFiles()
	if req.onlyMultipartForm() {
		t.Fatal("expecting the body to be kept")
	}

	var dst Request
	req.CopyTo(&dst)
	defer dst.RemoveMultipartFormFiles()
	if got := string(dst.Body()); got != body {
		t.Fatalf("unexpected body of the copy %q. Expecting %q", got, body)
	}
	f, err := dst.MultipartForm()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := f.Value["field"]; len(got) != 1 || got[0] != "value" {
		t.Fatalf("unexpected field %q. Expecting %q", got, "value")
	}
}

func TestResponseCopyTo(t *testing.T) {
	t.Parallel()

	var resp Response

	// empty copy
	testResponseCopyTo(t, &resp)

	// init resp
	resp.laddr = zeroTCPAddr
	resp.SkipBody = true
	resp.Header.SetStatusCode(200)
	resp.SetBodyString("test")
	testResponseCopyTo(t, &resp)
}

func testRequestCopyTo(t *testing.T, src *Request) {
	var dst Request
	src.CopyTo(&dst)

	if got, want := dst.GetTimeOut(), src.GetTimeOut(); got != want {
		t.Fatalf("copied request timeout = %v, want %v", got, want)
	}

	// Compare serialized representations.
	if src.String() != dst.String() ||
		!bytes.Equal(src.Body(), dst.Body()) ||
		src.DisableRedirectPathNormalizing != dst.DisableRedirectPathNormalizing {
		t.Fatalf("RequestCopyTo fail, src: \n%+v\ndst: \n%+v\n", src, &dst)
	}
}

func testResponseCopyTo(t *testing.T, src *Response) {
	var dst Response
	src.CopyTo(&dst)

	if !reflect.DeepEqual(&src.Header, &dst.Header) ||
		!bytes.Equal(src.Body(), dst.Body()) ||
		src.SkipBody != dst.SkipBody ||
		!reflect.DeepEqual(src.raddr, dst.raddr) ||
		!reflect.DeepEqual(src.laddr, dst.laddr) {
		t.Fatalf("ResponseCopyTo fail, src: \n%+v\ndst: \n%+v\n", src, &dst)
	}
}

func TestRequestBodyStreamWithTrailer(t *testing.T) {
	t.Parallel()

	testRequestBodyStreamWithTrailer(t, nil, false)

	body := createFixedBody(1e5)
	testRequestBodyStreamWithTrailer(t, body, false)
	testRequestBodyStreamWithTrailer(t, body, true)
}

func testRequestBodyStreamWithTrailer(t *testing.T, body []byte, disableNormalizing bool) {
	expectedTrailer := map[string]string{
		"foo": "testfoo",
		"bar": "testbar",
	}

	var req1 Request
	req1.Header.disableNormalizing = disableNormalizing
	req1.SetHost("google.com")
	req1.SetBodyStream(bytes.NewBuffer(body), -1)
	for k, v := range expectedTrailer {
		err := req1.Header.AddTrailer(k)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		req1.Header.Set(k, v)
	}

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := req1.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req2 Request
	req2.Header.disableNormalizing = disableNormalizing
	br := bufio.NewReader(w)
	if err := req2.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	reqBody := req2.Body()
	if !bytes.Equal(reqBody, body) {
		t.Fatalf("unexpected body: %q. Expecting %q", reqBody, body)
	}

	for k, v := range expectedTrailer {
		kBytes := []byte(k)
		normalizeHeaderKey(kBytes, disableNormalizing)
		r := req2.Header.PeekTrailer(k)
		if string(r) != v {
			t.Fatalf("unexpected trailer header %q: %q. Expecting %q", kBytes, r, v)
		}
	}
}

func TestResponseBodyStreamWithTrailer(t *testing.T) {
	t.Parallel()

	testResponseBodyStreamWithTrailer(t, nil, false)

	body := createFixedBody(1e5)
	testResponseBodyStreamWithTrailer(t, body, false)
	testResponseBodyStreamWithTrailer(t, body, true)
}

func testResponseBodyStreamWithTrailer(t *testing.T, body []byte, disableNormalizing bool) {
	expectedTrailer := map[string]string{
		"foo": "testfoo",
		"bar": "testbar",
	}
	var resp1 Response
	resp1.Header.disableNormalizing = disableNormalizing
	resp1.SetBodyStream(bytes.NewReader(body), -1)
	for k, v := range expectedTrailer {
		err := resp1.Header.AddTrailer(k)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		resp1.Header.Set(k, v)
	}

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := resp1.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var resp2 Response
	resp2.Header.disableNormalizing = disableNormalizing
	br := bufio.NewReader(w)
	if err := resp2.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	respBody := resp2.Body()
	if !bytes.Equal(respBody, body) {
		t.Fatalf("unexpected body: %q. Expecting %q", respBody, body)
	}

	for k, v := range expectedTrailer {
		kBytes := []byte(k)
		normalizeHeaderKey(kBytes, disableNormalizing)
		r := resp2.Header.Peek(k)
		if string(r) != v {
			t.Fatalf("unexpected trailer header %q: %q. Expecting %q", kBytes, r, v)
		}
	}
}

func TestRequestBufferedBodyWithTrailer(t *testing.T) {
	t.Parallel()

	for _, body := range []string{"", "data"} {
		var req1 Request
		req1.Header.SetMethod(MethodPost)
		req1.SetRequestURI("http://example.com/upload")
		req1.SetBodyString(body)
		if err := req1.Header.AddTrailer("Foo"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		req1.Header.Set("Foo", "testfoo")

		w := &bytes.Buffer{}
		bw := bufio.NewWriter(w)
		if err := req1.Write(bw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		wire := w.String()
		if !strings.Contains(wire, "Transfer-Encoding: chunked\r\n") {
			t.Fatalf("expected chunked transfer encoding, got:\n%q", wire)
		}
		if strings.Contains(wire, "Content-Length:") {
			t.Fatalf("expected no content length, got:\n%q", wire)
		}
		if !strings.Contains(wire, "Trailer: Foo\r\n") {
			t.Fatalf("expected the Trailer header, got:\n%q", wire)
		}
		if !strings.HasSuffix(wire, "0\r\nFoo: testfoo\r\n\r\n") {
			t.Fatalf("expected the trailer after the last chunk, got:\n%q", wire)
		}

		var req2 Request
		if err := req2.Read(bufio.NewReader(w)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(req2.Body()) != body {
			t.Fatalf("unexpected body: %q. Expecting %q", req2.Body(), body)
		}
		if got := string(req2.Header.PeekTrailer("Foo")); got != "testfoo" {
			t.Fatalf("unexpected trailer header %q. Expecting %q", got, "testfoo")
		}
	}
}

func TestResponseBufferedBodyWithTrailer(t *testing.T) {
	t.Parallel()

	for _, body := range []string{"", "data"} {
		var resp1 Response
		resp1.SetBodyString(body)
		if err := resp1.Header.AddTrailer("Foo"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		resp1.Header.Set("Foo", "testfoo")

		w := &bytes.Buffer{}
		bw := bufio.NewWriter(w)
		if err := resp1.Write(bw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		wire := w.String()
		if !strings.Contains(wire, "Transfer-Encoding: chunked\r\n") {
			t.Fatalf("expected chunked transfer encoding, got:\n%q", wire)
		}
		if strings.Contains(wire, "Content-Length:") {
			t.Fatalf("expected no content length, got:\n%q", wire)
		}
		if !strings.Contains(wire, "Trailer: Foo\r\n") {
			t.Fatalf("expected the Trailer header, got:\n%q", wire)
		}
		if !strings.HasSuffix(wire, "0\r\nFoo: testfoo\r\n\r\n") {
			t.Fatalf("expected the trailer after the last chunk, got:\n%q", wire)
		}

		var resp2 Response
		if err := resp2.Read(bufio.NewReader(w)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(resp2.Body()) != body {
			t.Fatalf("unexpected body: %q. Expecting %q", resp2.Body(), body)
		}
		if got := string(resp2.Header.Peek("Foo")); got != "testfoo" {
			t.Fatalf("unexpected trailer header %q. Expecting %q", got, "testfoo")
		}
	}
}

func TestRequestBufferedBodyWithTrailerContentType(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		body        string
		contentType string
		noDefault   bool
		expected    string
	}{
		// Switching to chunked encoding must keep the default
		// Content-Type that a Content-Length framed body gets.
		{name: "default", body: "data", expected: "application/octet-stream"},
		{name: "explicit", body: "data", contentType: "text/plain", expected: "text/plain"},
		{name: "no default", body: "data", noDefault: true, expected: ""},
		{name: "empty body", body: "", expected: ""},
	} {
		var req1 Request
		req1.Header.SetMethod(MethodPost)
		req1.SetRequestURI("http://example.com/upload")
		req1.SetBodyString(tc.body)
		if tc.contentType != "" {
			req1.Header.SetContentType(tc.contentType)
		}
		req1.Header.SetNoDefaultContentType(tc.noDefault)
		if err := req1.Header.AddTrailer("Foo"); err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		req1.Header.Set("Foo", "testfoo")

		w := &bytes.Buffer{}
		bw := bufio.NewWriter(w)
		if err := req1.Write(bw); err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}

		wire := w.String()
		if !strings.Contains(wire, "Transfer-Encoding: chunked\r\n") {
			t.Fatalf("%s: expected chunked transfer encoding, got:\n%q", tc.name, wire)
		}
		if tc.expected == "" {
			if strings.Contains(wire, "Content-Type:") {
				t.Fatalf("%s: expected no content type, got:\n%q", tc.name, wire)
			}
			continue
		}
		if !strings.Contains(wire, "Content-Type: "+tc.expected+"\r\n") {
			t.Fatalf("%s: expected content type %q, got:\n%q", tc.name, tc.expected, wire)
		}

		var req2 Request
		if err := req2.Read(bufio.NewReader(w)); err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if got := string(req2.Header.ContentType()); got != tc.expected {
			t.Fatalf("%s: unexpected content type %q. Expecting %q", tc.name, got, tc.expected)
		}
	}
}

func TestResponseBufferedBodyWithTrailerSkipBody(t *testing.T) {
	t.Parallel()

	var resp Response
	resp.SkipBody = true
	resp.SetBodyString("data")
	if err := resp.Header.AddTrailer("Foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp.Header.Set("Foo", "testfoo")

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := resp.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wire := w.String()
	if strings.Contains(wire, "Transfer-Encoding: chunked\r\n") {
		t.Fatalf("expected no chunked transfer encoding without a sent body, got:\n%q", wire)
	}
	if !strings.HasSuffix(wire, "\r\n\r\n") || strings.HasSuffix(wire, "Foo: testfoo\r\n\r\n") {
		t.Fatalf("expected no body and no trailer values on the wire, got:\n%q", wire)
	}
}

func TestRequestBufferedBodyWithTrailerHTTP10(t *testing.T) {
	t.Parallel()

	var req1 Request
	req1.Header.SetMethod(MethodPost)
	req1.Header.SetProtocol("HTTP/1.0")
	req1.SetRequestURI("http://example.com/upload")
	req1.SetBodyString("data")
	if err := req1.Header.AddTrailer("Foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	req1.Header.Set("Foo", "testfoo")

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := req1.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// HTTP/1.0 doesn't support chunked encoding, so the body keeps
	// Content-Length framing.
	wire := w.String()
	if !strings.HasPrefix(wire, "POST /upload HTTP/1.0\r\n") {
		t.Fatalf("unexpected request line, got:\n%q", wire)
	}
	if strings.Contains(wire, "Transfer-Encoding:") {
		t.Fatalf("expected no transfer encoding for HTTP/1.0, got:\n%q", wire)
	}
	if !strings.Contains(wire, "Content-Length: 4\r\n") {
		t.Fatalf("expected content length, got:\n%q", wire)
	}
	if !strings.HasSuffix(wire, "\r\n\r\ndata") {
		t.Fatalf("expected a plain body, got:\n%q", wire)
	}

	var req2 Request
	if err := req2.Read(bufio.NewReader(w)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(req2.Body()) != "data" {
		t.Fatalf("unexpected body: %q. Expecting %q", req2.Body(), "data")
	}
}

func TestResponseBufferedBodyWithTrailerHTTP10(t *testing.T) {
	t.Parallel()

	// Only parsing marks a ResponseHeader as HTTP/1.0, so start from a
	// parsed HTTP/1.0 response, like a proxy forwarding an upstream response.
	var resp1 Response
	br := bufio.NewReader(strings.NewReader("HTTP/1.0 200 OK\r\nContent-Length: 4\r\n\r\ndata"))
	if err := resp1.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp1.Header.IsHTTP11() {
		t.Fatal("expected an HTTP/1.0 response header")
	}
	if err := resp1.Header.AddTrailer("Foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp1.Header.Set("Foo", "testfoo")

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := resp1.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wire := w.String()
	if !strings.HasPrefix(wire, "HTTP/1.0 200 OK\r\n") {
		t.Fatalf("unexpected status line, got:\n%q", wire)
	}
	if strings.Contains(wire, "Transfer-Encoding:") {
		t.Fatalf("expected no transfer encoding for HTTP/1.0, got:\n%q", wire)
	}
	if !strings.Contains(wire, "Content-Length: 4\r\n") {
		t.Fatalf("expected content length, got:\n%q", wire)
	}
	if !strings.HasSuffix(wire, "\r\n\r\ndata") {
		t.Fatalf("expected a plain body, got:\n%q", wire)
	}

	var resp2 Response
	if err := resp2.Read(bufio.NewReader(w)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(resp2.Body()) != "data" {
		t.Fatalf("unexpected body: %q. Expecting %q", resp2.Body(), "data")
	}
}

// writeCounter counts the writes reaching the underlying writer, which is
// how often a bufio.Writer wrapping it was flushed.
type writeCounter struct {
	n int
}

func (wc *writeCounter) Write(p []byte) (int, error) {
	wc.n++
	return len(p), nil
}

func TestRequestBufferedBodyWithTrailerNoFlush(t *testing.T) {
	t.Parallel()

	var req Request
	req.Header.SetMethod(MethodPost)
	req.SetRequestURI("http://example.com/upload")
	req.SetBodyString("data")
	if err := req.Header.AddTrailer("Foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	req.Header.Set("Foo", "testfoo")

	var wc writeCounter
	bw := bufio.NewWriter(&wc)
	if err := req.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wc.n != 0 {
		t.Fatalf("Write flushed %d times, expecting none", wc.n)
	}
	if bw.Buffered() == 0 {
		t.Fatal("expected the request to be buffered")
	}
}

func TestResponseBufferedBodyWithTrailerNoFlush(t *testing.T) {
	t.Parallel()

	var resp Response
	resp.SetBodyString("data")
	if err := resp.Header.AddTrailer("Foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp.Header.Set("Foo", "testfoo")

	var wc writeCounter
	bw := bufio.NewWriter(&wc)
	if err := resp.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wc.n != 0 {
		t.Fatalf("Write flushed %d times, expecting none", wc.n)
	}
	if bw.Buffered() == 0 {
		t.Fatal("expected the response to be buffered")
	}
}

// The last chunk stays buffered with the trailer section that follows it,
// through both the Read and the WriteTo framing paths.
func TestResponseBodyStreamLastChunkNoFlush(t *testing.T) {
	t.Parallel()

	for _, body := range []io.Reader{strings.NewReader("data"), bytes.NewReader([]byte("data"))} {
		var resp Response
		resp.SetBodyStream(body, -1)

		var wc writeCounter
		bw := bufio.NewWriter(&wc)
		if err := resp.Write(bw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if wc.n != 1 {
			t.Fatalf("%T: Write flushed %d times, expecting only the data chunk", body, wc.n)
		}
		if got := bw.Buffered(); got != len("0\r\n\r\n") {
			t.Fatalf("%T: %d bytes left buffered, expecting the last chunk and the trailer section", body, got)
		}
	}
}

func TestResponseBodyStreamDeflate(t *testing.T) {
	t.Parallel()

	body := createFixedBody(1e5)

	// Verifies https://github.com/valyala/fasthttp/issues/176
	// when Content-Length is explicitly set.
	testResponseBodyStreamDeflate(t, body, len(body))

	// Verifies that 'transfer-encoding: chunked' works as expected.
	testResponseBodyStreamDeflate(t, body, -1)
}

func TestResponseBodyStreamGzip(t *testing.T) {
	t.Parallel()

	body := createFixedBody(1e5)

	// Verifies https://github.com/valyala/fasthttp/issues/176
	// when Content-Length is explicitly set.
	testResponseBodyStreamGzip(t, body, len(body))

	// Verifies that 'transfer-encoding: chunked' works as expected.
	testResponseBodyStreamGzip(t, body, -1)
}

func testResponseBodyStreamDeflate(t *testing.T, body []byte, bodySize int) {
	var r Response
	r.SetBodyStream(bytes.NewReader(body), bodySize)

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := r.WriteDeflate(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var resp Response
	br := bufio.NewReader(w)
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	respBody, err := resp.BodyInflate()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(respBody, body) {
		t.Fatalf("unexpected body: %q. Expecting %q", respBody, body)
	}
	// check for invalid
	resp.SetBodyRaw([]byte("invalid"))
	_, errDeflate := resp.BodyInflate()
	if errDeflate == nil || errDeflate.Error() != "zlib: invalid header" {
		t.Fatalf("expected error: 'zlib: invalid header' but was %v", errDeflate)
	}
}

func testResponseBodyStreamGzip(t *testing.T, body []byte, bodySize int) {
	var r Response
	r.SetBodyStream(bytes.NewReader(body), bodySize)

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := r.WriteGzip(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var resp Response
	br := bufio.NewReader(w)
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	respBody, err := resp.BodyGunzip()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(respBody, body) {
		t.Fatalf("unexpected body: %q. Expecting %q", respBody, body)
	}
	// check for invalid
	resp.SetBodyRaw([]byte("invalid"))
	_, errUnzip := resp.BodyGunzip()
	if errUnzip == nil || errUnzip.Error() != "unexpected EOF" {
		t.Fatalf("expected error: 'unexpected EOF' but was %v", errUnzip)
	}
}

func TestResponseWriteGzipNilBody(t *testing.T) {
	t.Parallel()

	var r Response
	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := r.WriteGzip(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResponseWriteDeflateNilBody(t *testing.T) {
	t.Parallel()

	var r Response
	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := r.WriteDeflate(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResponseBodyUncompressed(t *testing.T) {
	body := "body"
	var r Response
	r.SetBodyStream(bytes.NewReader([]byte(body)), len(body))

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	if err := r.WriteDeflate(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var resp Response
	br := bufio.NewReader(w)
	if err := resp.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ce := resp.Header.ContentEncoding()
	if string(ce) != "deflate" {
		t.Fatalf("unexpected Content-Encoding: %s", ce)
	}
	respBody, err := resp.BodyUncompressed()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(respBody) != body {
		t.Fatalf("unexpected body: %q. Expecting %q", respBody, body)
	}

	// check for invalid encoding
	resp.Header.SetContentEncoding("invalid")
	_, decodeErr := resp.BodyUncompressed()
	if decodeErr != ErrContentEncodingUnsupported {
		t.Fatalf("unexpected error: %v", decodeErr)
	}
}

func TestBodyUncompressedEmptyBody(t *testing.T) {
	t.Parallel()

	for _, ce := range []string{"gzip", "deflate", "br", "zstd"} {
		t.Run(ce, func(t *testing.T) {
			var req Request
			req.Header.SetContentEncoding(ce)
			b, err := req.BodyUncompressed()
			if err != nil || len(b) != 0 {
				t.Fatalf("request: unexpected body %q, error %v", b, err)
			}

			// The response to a HEAD request has the headers of a GET but no body.
			var resp Response
			resp.SkipBody = true
			s := "HTTP/1.1 200 OK\r\nContent-Encoding: " + ce + "\r\nContent-Length: 1234\r\n\r\n"
			if err := resp.Read(bufio.NewReader(strings.NewReader(s))); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			b, err = resp.BodyUncompressed()
			if err != nil || len(b) != 0 {
				t.Fatalf("response: unexpected body %q, error %v", b, err)
			}

			// 204 and 304 responses have no body.
			for _, status := range []string{"204 No Content", "304 Not Modified"} {
				var resp Response
				s := "HTTP/1.1 " + status + "\r\nContent-Encoding: " + ce + "\r\n\r\n"
				if err := resp.Read(bufio.NewReader(strings.NewReader(s))); err != nil {
					t.Fatalf("%s: unexpected error: %v", status, err)
				}
				b, err = resp.BodyUncompressed()
				if err != nil || len(b) != 0 {
					t.Fatalf("%s: unexpected body %q, error %v", status, b, err)
				}
			}
		})
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += n
	return n, err
}

func TestBodyUncompressedUnsupportedEncodingSkipsStream(t *testing.T) {
	t.Parallel()

	const size = 1 << 20

	var req Request
	req.Header.SetContentEncoding("unknown")
	reqStream := &countingReader{r: bytes.NewReader(make([]byte, size))}
	req.SetBodyStream(reqStream, size)
	if _, err := req.BodyUncompressedWithLimit(16); err != ErrContentEncodingUnsupported {
		t.Fatalf("request: unexpected error %v, expected %v", err, ErrContentEncodingUnsupported)
	}
	if reqStream.n != 0 {
		t.Fatalf("request: read %d bytes of the body stream, expected 0", reqStream.n)
	}

	var resp Response
	resp.Header.SetContentEncoding("unknown")
	respStream := &countingReader{r: bytes.NewReader(make([]byte, size))}
	resp.SetBodyStream(respStream, size)
	if _, err := resp.BodyUncompressedWithLimit(16); err != ErrContentEncodingUnsupported {
		t.Fatalf("response: unexpected error %v, expected %v", err, ErrContentEncodingUnsupported)
	}
	if respStream.n != 0 {
		t.Fatalf("response: read %d bytes of the body stream, expected 0", respStream.n)
	}
}

func TestBodyUncompressedContentEncodingCase(t *testing.T) {
	t.Parallel()

	body := []byte("body")
	testCases := []struct {
		encoding string
		encoded  []byte
	}{
		{encoding: "GZIP", encoded: AppendGzipBytes(nil, body)},
		{encoding: "x-gzip", encoded: AppendGzipBytes(nil, body)},
		{encoding: "X-GZIP", encoded: AppendGzipBytes(nil, body)},
		{encoding: "Deflate", encoded: AppendDeflateBytes(nil, body)},
		{encoding: "BR", encoded: AppendBrotliBytes(nil, body)},
		{encoding: "Zstd", encoded: AppendZstdBytes(nil, body)},
	}

	for _, tc := range testCases {
		t.Run(tc.encoding, func(t *testing.T) {
			var req Request
			req.Header.SetContentEncoding(tc.encoding)
			req.SetBodyRaw(tc.encoded)
			b, err := req.BodyUncompressed()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(b, body) {
				t.Fatalf("unexpected body: %q. Expecting %q", b, body)
			}

			var resp Response
			resp.Header.SetContentEncoding(tc.encoding)
			resp.SetBodyRaw(tc.encoded)
			b, err = resp.BodyUncompressed()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(b, body) {
				t.Fatalf("unexpected body: %q. Expecting %q", b, body)
			}
		})
	}
}

func TestBodyDecodeWithLimitTooLarge(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("a"), 2*1024)
	maxBodySize := 1024

	testCases := []struct {
		name     string
		encoding string
		encode   func([]byte) []byte
	}{
		{
			name:     "gzip",
			encoding: "gzip",
			encode: func(src []byte) []byte {
				return AppendGzipBytes(nil, src)
			},
		},
		{
			name:     "deflate",
			encoding: "deflate",
			encode: func(src []byte) []byte {
				return AppendDeflateBytes(nil, src)
			},
		},
		{
			name:     "brotli",
			encoding: "br",
			encode: func(src []byte) []byte {
				return AppendBrotliBytes(nil, src)
			},
		},
		{
			name:     "zstd",
			encoding: "zstd",
			encode: func(src []byte) []byte {
				return AppendZstdBytes(nil, src)
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name+"/request uncompressed", func(t *testing.T) {
			var req Request
			req.Header.SetContentEncoding(testCase.encoding)
			req.SetBodyRaw(testCase.encode(body))
			_, err := req.BodyUncompressedWithLimit(maxBodySize)
			if !errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("unexpected error: %v", err)
			}
		})

		t.Run(testCase.name+"/response uncompressed", func(t *testing.T) {
			var resp Response
			resp.Header.SetContentEncoding(testCase.encoding)
			resp.SetBodyRaw(testCase.encode(body))
			_, err := resp.BodyUncompressedWithLimit(maxBodySize)
			if !errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestBodyDecodeWithLimitStream(t *testing.T) {
	t.Parallel()

	type message interface {
		SetBodyStream(bodyStream io.Reader, bodySize int)
		IsBodyStream() bool
		BodyGunzipWithLimit(maxBodySize int) ([]byte, error)
		BodyInflateWithLimit(maxBodySize int) ([]byte, error)
		BodyUnbrotliWithLimit(maxBodySize int) ([]byte, error)
		BodyUnzstdWithLimit(maxBodySize int) ([]byte, error)
		BodyUncompressedWithLimit(maxBodySize int) ([]byte, error)
	}
	// Random data doesn't compress, so the compressed body exceeds the limit.
	body := make([]byte, 200<<10)
	rand.New(rand.NewSource(1)).Read(body)

	for _, tc := range []struct {
		encoding string
		encode   func(dst, src []byte) []byte
		decode   func(m message) func(int) ([]byte, error)
	}{
		{"gzip", AppendGzipBytes, func(m message) func(int) ([]byte, error) { return m.BodyGunzipWithLimit }},
		{"deflate", AppendDeflateBytes, func(m message) func(int) ([]byte, error) { return m.BodyInflateWithLimit }},
		{"br", AppendBrotliBytes, func(m message) func(int) ([]byte, error) { return m.BodyUnbrotliWithLimit }},
		{"zstd", AppendZstdBytes, func(m message) func(int) ([]byte, error) { return m.BodyUnzstdWithLimit }},
	} {
		for _, kind := range []string{"request", "response"} {
			for _, uncompressed := range []bool{false, true} {
				newMessage := func() (message, func(int) ([]byte, error)) {
					var m message
					if kind == "request" {
						req := new(Request)
						req.Header.SetContentEncoding(tc.encoding)
						m = req
					} else {
						resp := new(Response)
						resp.Header.SetContentEncoding(tc.encoding)
						m = resp
					}
					if uncompressed {
						return m, m.BodyUncompressedWithLimit
					}
					return m, tc.decode(m)
				}
				name := fmt.Sprintf("%s %s, BodyUncompressedWithLimit %v", tc.encoding, kind, uncompressed)

				m, decode := newMessage()
				m.SetBodyStream(bytes.NewReader(tc.encode(nil, body)), -1)
				// The second call decodes the buffered body again.
				for range 2 {
					if got, err := decode(len(body)); err != nil || !bytes.Equal(got, body) {
						t.Errorf("%s: got %d bytes and %v, want the body", name, len(got), err)
					}
				}

				m, decode = newMessage()
				endless := &io.LimitedReader{R: bodyReadFunc(func(p []byte) (int, error) { return len(p), nil }), N: 8 << 20}
				m.SetBodyStream(endless, -1)
				if got, err := decode(1024); !errors.Is(err, ErrBodyTooLarge) || got != nil {
					t.Errorf("%s: got %d bytes and %v, want ErrBodyTooLarge", name, len(got), err)
				}
				if read := 8<<20 - endless.N; read > 256<<10 {
					t.Errorf("%s: read %d bytes of a body limited to 1024", name, read)
				}
				if m.IsBodyStream() {
					t.Errorf("%s: the stream is still open", name)
				}
			}
		}
	}
}

func TestRequestMultipartFormWithLimitGzip(t *testing.T) {
	t.Parallel()

	var formBodyBuffer bytes.Buffer
	mw := multipart.NewWriter(&formBodyBuffer)
	if err := mw.WriteField("foo", strings.Repeat("a", 8*1024)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	boundary := mw.Boundary()
	if err := mw.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	formBody := formBodyBuffer.Bytes()
	gzippedBody := AppendGzipBytes(nil, formBody)

	t.Run("buffered too large", func(t *testing.T) {
		var req Request
		req.Header.SetMultipartFormBoundary(boundary)
		req.Header.SetContentEncoding("gzip")
		req.SetBodyRaw(gzippedBody)

		_, err := req.MultipartFormWithLimit(len(formBody) - 1)
		if !errors.Is(err, ErrBodyTooLarge) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("streamed too large", func(t *testing.T) {
		var req Request
		req.Header.SetMultipartFormBoundary(boundary)
		req.Header.SetContentEncoding("gzip")
		req.SetBodyStream(bytes.NewReader(gzippedBody), len(gzippedBody))

		_, err := req.MultipartFormWithLimit(len(formBody) - 1)
		if !errors.Is(err, ErrBodyTooLarge) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("buffered success", func(t *testing.T) {
		var req Request
		req.Header.SetMultipartFormBoundary(boundary)
		req.Header.SetContentEncoding("gzip")
		req.SetBodyRaw(gzippedBody)

		f, err := req.MultipartFormWithLimit(len(formBody))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer req.RemoveMultipartFormFiles()

		vv := f.Value["foo"]
		if len(vv) != 1 {
			t.Fatalf("unexpected values count: %d", len(vv))
		}
		if vv[0] != strings.Repeat("a", 8*1024) {
			t.Fatalf("unexpected value length: %d", len(vv[0]))
		}
	})

	t.Run("uppercase content-encoding", func(t *testing.T) {
		var req Request
		req.Header.SetMultipartFormBoundary(boundary)
		req.Header.SetContentEncoding("GZIP")
		req.SetBodyRaw(gzippedBody)

		f, err := req.MultipartFormWithLimit(len(formBody))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer req.RemoveMultipartFormFiles()

		if vv := f.Value["foo"]; len(vv) != 1 || vv[0] != strings.Repeat("a", 8*1024) {
			t.Fatalf("unexpected values: %d", len(vv))
		}
	})

	for _, tc := range []struct {
		name     string
		encoding string
		streamed bool
	}{
		{name: "buffered x-gzip", encoding: "x-gzip"},
		{name: "streamed X-GZIP", encoding: "X-GZIP", streamed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			req.Header.SetMultipartFormBoundary(boundary)
			req.Header.SetContentEncoding(tc.encoding)
			if tc.streamed {
				req.SetBodyStream(bytes.NewReader(gzippedBody), len(gzippedBody))
			} else {
				req.SetBodyRaw(gzippedBody)
			}
			f, err := req.MultipartFormWithLimit(len(formBody))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			defer req.RemoveMultipartFormFiles()
			if vv := f.Value["foo"]; len(vv) != 1 || vv[0] != strings.Repeat("a", 8*1024) {
				t.Fatalf("unexpected values: %d", len(vv))
			}
		})
	}

	t.Run("streamed uppercase content-encoding", func(t *testing.T) {
		var req Request
		req.Header.SetMultipartFormBoundary(boundary)
		req.Header.SetContentEncoding("GZIP")
		req.SetBodyStream(bytes.NewReader(gzippedBody), len(gzippedBody))

		f, err := req.MultipartFormWithLimit(len(formBody))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer req.RemoveMultipartFormFiles()

		if vv := f.Value["foo"]; len(vv) != 1 || vv[0] != strings.Repeat("a", 8*1024) {
			t.Fatalf("unexpected values: %d", len(vv))
		}

		// The form is what is left of the gzipped stream, so the request is
		// written from it, without the Content-Encoding.
		req.Header.SetMethod(MethodPost)
		req.SetRequestURI("http://example.org/")
		var wire bytes.Buffer
		if _, err := req.WriteTo(&wire); err != nil {
			t.Fatal(err)
		}
		forwarded, err := http.ReadRequest(bufio.NewReader(&wire))
		if err != nil {
			t.Fatal(err)
		}
		defer forwarded.Body.Close()
		if ce, n := forwarded.Header.Get("Content-Encoding"), len(forwarded.FormValue("foo")); ce != "" || n != 8*1024 {
			t.Fatalf("net/http read Content-Encoding %q and %d bytes of foo", ce, n)
		}
	})
}

func TestBodyUncompressedWithLimitNoEncoding(t *testing.T) {
	t.Parallel()

	type message interface {
		SetBody(body []byte)
		SetBodyRaw(body []byte)
		SetBodyStream(bodyStream io.Reader, bodySize int)
		BodyUncompressedWithLimit(maxBodySize int) ([]byte, error)
		bodyBuffer() *bytebufferpool.ByteBuffer
	}
	const body = "0123456789"
	for name, newMessage := range map[string]func() message{
		"request":  func() message { return new(Request) },
		"response": func() message { return new(Response) },
	} {
		m := newMessage()
		m.SetBodyStream(bodyReadFunc(func(p []byte) (int, error) {
			return copy(p, body), errors.New("oops")
		}), -1)
		// A small pooled buffer would end the read before the limit.
		m.bodyBuffer().B = nil
		if got, err := m.BodyUncompressedWithLimit(len(body) - 1); err != ErrBodyTooLarge || got != nil {
			t.Errorf("%s, data and error in the same read: got %q and %v, want ErrBodyTooLarge", name, got, err)
		}

		for _, kind := range []string{"buffer", "raw", "stream", "wrapped"} {
			for _, limit := range []int{-1, 0, 1, len(body) - 1, len(body), math.MaxInt} {
				m := newMessage()
				// Reading a stream must end shortly after the limit.
				stream := &io.LimitedReader{R: strings.NewReader(body + strings.Repeat("x", 1<<20)), N: int64(len(body))}
				tooLarge := limit > 0 && limit < len(body)
				switch kind {
				case "buffer":
					m.SetBody([]byte(body))
				case "raw":
					m.SetBodyRaw([]byte(body))
				case "wrapped":
					// The second write can push the total past the limit.
					stream := io.MultiReader(strings.NewReader(body[:5]), strings.NewReader(body[5:]))
					m.SetBodyStream(io.NopCloser(stream), -1)
				case "stream":
					if tooLarge {
						stream.N = 1 << 20
					}
					m.SetBodyStream(stream, -1)
				}
				got, err := m.BodyUncompressedWithLimit(limit)
				if tooLarge {
					if err != ErrBodyTooLarge || got != nil {
						t.Errorf("%s %s, limit %d: got %d bytes and error %v, want ErrBodyTooLarge", name, kind, limit, len(got), err)
					}
					if kind == "stream" && stream.N < 1<<20-64<<10 {
						t.Errorf("%s, limit %d: read %d bytes of the stream", name, limit, 1<<20-stream.N)
					}
				} else if err != nil || string(got) != body {
					t.Errorf("%s %s, limit %d: got %q and error %v, want %q", name, kind, limit, got, err, body)
				}
			}
		}
	}
}

// lenBodyStream is a closable body stream with any Len.
type lenBodyStream struct {
	io.Reader

	n      int
	closed bool
}

func (s *lenBodyStream) Len() int { return s.n }

func (s *lenBodyStream) Close() error {
	s.closed = true
	return nil
}

func TestBodyUncompressedWithLimitStreamGrowth(t *testing.T) {
	t.Parallel()

	type message interface {
		SetBodyStream(bodyStream io.Reader, bodySize int)
		BodyUncompressedWithLimit(maxBodySize int) ([]byte, error)
		bodyBuffer() *bytebufferpool.ByteBuffer
	}
	data := make([]byte, 64<<10+1)
	for i := range data {
		data[i] = byte(i % 251)
	}
	for name, m := range map[string]message{"request": new(Request), "response": new(Response)} {
		// An arbitrary Len must not cause a huge allocation for a one-byte body.
		m.SetBodyStream(&lenBodyStream{Reader: strings.NewReader("a"), n: math.MaxInt - 1}, -1)
		m.bodyBuffer().B = nil
		if got, err := m.BodyUncompressedWithLimit(math.MaxInt); err != nil || string(got) != "a" {
			t.Fatalf("%s: got %q and error %v, want a", name, got, err)
		}

		for _, size := range []int{1023, 1024, 1025, 4095, 4096, 4097, 64 << 10} {
			// Len is only a hint, a wrong one must not matter.
			for _, hint := range []int{math.MinInt, 0, size, math.MaxInt} {
				for _, bufSize := range []int{0, size - 1, size, size + 1} {
					for _, tooLarge := range []bool{false, true} {
						body := data[:size]
						if tooLarge {
							body = data[:size+1]
						}
						// The last read returns data and io.EOF.
						src := bytes.NewReader(body)
						stream := &lenBodyStream{Reader: iotest.DataErrReader(src), n: hint}
						m.SetBodyStream(stream, -1)
						m.bodyBuffer().B = make([]byte, 0, bufSize)
						got, err := m.BodyUncompressedWithLimit(size)
						desc := fmt.Sprintf("%s, size %d, Len %d, buffer %d", name, size, hint, bufSize)
						if tooLarge {
							if err != ErrBodyTooLarge || got != nil {
								t.Fatalf("%s: got %d bytes and error %v, want ErrBodyTooLarge", desc, len(got), err)
							}
						} else if err != nil || !bytes.Equal(got, body) {
							t.Fatalf("%s: got %d bytes and error %v", desc, len(got), err)
						}
						if !stream.closed {
							t.Fatalf("%s: the stream is not closed", desc)
						}
						// Allow for rounding up to an allocation size class.
						if c := cap(m.bodyBuffer().B); c > 2*size {
							t.Fatalf("%s: the buffer grew to %d bytes", desc, c)
						}
					}
				}
			}
		}
	}
}

func TestBodyUncompressedNonCanonicalHeaderName(t *testing.T) {
	t.Parallel()

	body := []byte("hello compressed world")
	testCases := []struct {
		headerName string
		encoding   string
		encoded    []byte
	}{
		{headerName: "content-encoding", encoding: "gzip", encoded: AppendGzipBytes(nil, body)},
		{headerName: "CONTENT-ENCODING", encoding: "x-gzip", encoded: AppendGzipBytes(nil, body)},
		{headerName: "Content-encoding", encoding: "deflate", encoded: AppendDeflateBytes(nil, body)},
		{headerName: "content-encoding", encoding: "br", encoded: AppendBrotliBytes(nil, body)},
		{headerName: "CONTENT-ENCODING", encoding: "zstd", encoded: AppendZstdBytes(nil, body)},
	}

	for _, tc := range testCases {
		t.Run(tc.headerName+"/"+tc.encoding, func(t *testing.T) {
			var req Request
			req.Header.DisableNormalizing()
			req.Header.Set(tc.headerName, tc.encoding)
			req.SetBodyRaw(tc.encoded)

			b, err := req.BodyUncompressed()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(b, body) {
				t.Fatalf("BodyUncompressed() = %q, want %q", b, body)
			}

			if _, err = req.BodyUncompressedWithLimit(len(body) - 1); !errors.Is(err, ErrBodyTooLarge) {
				t.Fatalf("BodyUncompressedWithLimit error = %v, want %v", err, ErrBodyTooLarge)
			}
		})
	}

	t.Run("unsupported_encoding", func(t *testing.T) {
		var req Request
		req.Header.DisableNormalizing()
		req.Header.Set("content-encoding", "unknown")
		req.SetBodyRaw(body)

		if _, err := req.BodyUncompressed(); !errors.Is(err, ErrContentEncodingUnsupported) {
			t.Fatalf("BodyUncompressed() error = %v, want %v", err, ErrContentEncodingUnsupported)
		}
	})
}

func TestRequestMultipartFormNonCanonicalContentEncoding(t *testing.T) {
	t.Parallel()

	var formBodyBuffer bytes.Buffer
	mw := multipart.NewWriter(&formBodyBuffer)
	if err := mw.WriteField("foo", "bar"); err != nil {
		t.Fatal(err)
	}
	boundary := mw.Boundary()
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	formBody := formBodyBuffer.Bytes()
	gzippedBody := AppendGzipBytes(nil, formBody)

	buildWire := func(contentType, headerName, encoding string, body []byte) []byte {
		var buf bytes.Buffer
		fmt.Fprintf(&buf, "POST /upload HTTP/1.1\r\nHost: example.com\r\ncontent-type: %s\r\n%s: %s\r\nContent-Length: %d\r\n\r\n",
			contentType, headerName, encoding, len(body))
		buf.Write(body)
		return buf.Bytes()
	}

	t.Run("read_buffered_skips_preparse_and_decodes", func(t *testing.T) {
		t.Parallel()

		wire := buildWire("multipart/form-data; boundary="+boundary, "content-encoding", "gzip", gzippedBody)
		var req Request
		req.Header.DisableNormalizing()
		if err := req.Read(bufio.NewReader(bytes.NewReader(wire))); err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		f, err := req.MultipartFormWithLimit(len(formBody))
		if err != nil {
			t.Fatalf("MultipartFormWithLimit failed: %v", err)
		}
		defer req.RemoveMultipartFormFiles()
		if vv := f.Value["foo"]; len(vv) != 1 || vv[0] != "bar" {
			t.Fatalf("unexpected form values: %v", vv)
		}
	})

	t.Run("unsupported_encoding_rejected", func(t *testing.T) {
		t.Parallel()

		wire := buildWire("multipart/form-data; boundary="+boundary, "CONTENT-ENCODING", "br", AppendBrotliBytes(nil, formBody))
		var req Request
		req.Header.DisableNormalizing()
		if err := req.Read(bufio.NewReader(bytes.NewReader(wire))); err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if _, err := req.MultipartForm(); err == nil || !strings.Contains(err.Error(), "unsupported content-encoding") {
			t.Fatalf("MultipartForm error = %v, want unsupported content-encoding", err)
		}
	})

	t.Run("streamed_non_writable_boundary_stays_streamed_and_strips_header", func(t *testing.T) {
		t.Parallel()

		rawForm := "--a;b\r\nContent-Disposition: form-data; name=\"foo\"\r\n\r\nbar\r\n--a;b--\r\n"
		gzippedRaw := AppendGzipBytes(nil, []byte(rawForm))
		wire := buildWire(`multipart/form-data; boundary="a;b"`, "content-encoding", "gzip", gzippedRaw)

		var req Request
		req.Header.DisableNormalizing()
		br := bufio.NewReader(bytes.NewReader(wire))
		if err := req.Header.Read(br); err != nil {
			t.Fatalf("Header.Read failed: %v", err)
		}
		if err := req.ContinueReadBodyStream(br, 1024*1024); err != nil {
			t.Fatalf("ContinueReadBodyStream failed: %v", err)
		}
		if !req.IsBodyStream() {
			t.Fatal("expected gzipped multipart request to remain a body stream")
		}
		f, err := req.MultipartForm()
		if err != nil {
			t.Fatalf("MultipartForm failed: %v", err)
		}
		defer req.RemoveMultipartFormFiles()
		if vv := f.Value["foo"]; len(vv) != 1 || vv[0] != "bar" {
			t.Fatalf("unexpected form values: %v", vv)
		}
		if ce := req.Header.ContentEncoding(); len(ce) != 0 {
			t.Fatalf("ContentEncoding() after streamed MultipartForm = %q, want empty", ce)
		}
		if ce := req.Header.Peek("content-encoding"); len(ce) != 0 {
			t.Fatalf("Peek(content-encoding) after streamed MultipartForm = %q, want empty", ce)
		}
	})

	for _, tc := range []struct {
		name       string
		streamBody bool
	}{
		{name: "server_buffered", streamBody: false},
		{name: "server_streamed", streamBody: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := &Server{
				DisableHeaderNamesNormalizing: true,
				StreamRequestBody:             tc.streamBody,
				Handler: func(ctx *RequestCtx) {
					f, err := ctx.MultipartForm()
					if err != nil {
						ctx.Error(err.Error(), StatusBadRequest)
						return
					}
					if tc.streamBody {
						if ce := ctx.Request.Header.Peek("content-encoding"); len(ce) != 0 {
							ctx.Error("stale content-encoding: "+string(ce), StatusInternalServerError)
							return
						}
						var forwarded bytes.Buffer
						if _, err := ctx.Request.WriteTo(&forwarded); err != nil {
							ctx.Error(err.Error(), StatusInternalServerError)
							return
						}
						parsed, err := http.ReadRequest(bufio.NewReader(&forwarded))
						if err != nil {
							ctx.Error(err.Error(), StatusInternalServerError)
							return
						}
						defer parsed.Body.Close()
						if ce := parsed.Header.Get("Content-Encoding"); ce != "" {
							ctx.Error("forwarded Content-Encoding: "+ce, StatusInternalServerError)
							return
						}
						if got := parsed.FormValue("foo"); got != "bar" {
							ctx.Error("forwarded foo: "+got, StatusInternalServerError)
							return
						}
					}
					if vv := f.Value["foo"]; len(vv) != 1 || vv[0] != "bar" {
						ctx.Error("unexpected value", StatusInternalServerError)
						return
					}
					ctx.SetBodyString("ok")
				},
			}

			rw := &readWriter{}
			rw.r.Write(buildWire("multipart/form-data; boundary="+boundary, "content-encoding", "gzip", gzippedBody))
			if err := s.ServeConn(rw); err != nil {
				t.Fatalf("ServeConn failed: %v", err)
			}
			var resp Response
			if err := resp.Read(bufio.NewReader(&rw.w)); err != nil {
				t.Fatalf("Response.Read failed: %v", err)
			}
			if resp.StatusCode() != StatusOK || string(resp.Body()) != "ok" {
				t.Fatalf("got status %d body %q, want 200 %q", resp.StatusCode(), resp.Body(), "ok")
			}
		})
	}
}

func TestResponseSwapBodySerial(t *testing.T) {
	t.Parallel()

	testResponseSwapBody(t)
}

func TestResponseSwapBodyConcurrent(t *testing.T) {
	t.Parallel()

	ch := make(chan struct{})
	for range 10 {
		go func() {
			testResponseSwapBody(t)
			ch <- struct{}{}
		}()
	}

	for range 10 {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}
}

func testResponseSwapBody(t *testing.T) {
	var b []byte
	r := AcquireResponse()
	for range 20 {
		bOrig := r.Body()
		b = r.SwapBody(b)
		if !bytes.Equal(bOrig, b) {
			t.Fatalf("unexpected body returned: %q. Expecting %q", b, bOrig)
		}
		r.AppendBodyString("foobar")
	}

	s := "aaaabbbbcccc"
	b = b[:0]
	for range 10 {
		r.SetBodyStream(bytes.NewBufferString(s), len(s))
		b = r.SwapBody(b)
		if string(b) != s {
			t.Fatalf("unexpected body returned: %q. Expecting %q", b, s)
		}
		b = r.SwapBody(b)
		if len(b) > 0 {
			t.Fatalf("unexpected body with non-zero size returned: %q", b)
		}
	}
	ReleaseResponse(r)
}

func TestRequestSwapBodySerial(t *testing.T) {
	t.Parallel()

	testRequestSwapBody(t)
}

func TestRequestSwapBodyConcurrent(t *testing.T) {
	t.Parallel()

	ch := make(chan struct{})
	for range 10 {
		go func() {
			testRequestSwapBody(t)
			ch <- struct{}{}
		}()
	}

	for range 10 {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}
}

func testRequestSwapBody(t *testing.T) {
	var b []byte
	r := AcquireRequest()
	for range 20 {
		bOrig := r.Body()
		b = r.SwapBody(b)
		if !bytes.Equal(bOrig, b) {
			t.Fatalf("unexpected body returned: %q. Expecting %q", b, bOrig)
		}
		r.AppendBodyString("foobar")
	}

	s := "aaaabbbbcccc"
	b = b[:0]
	for range 10 {
		r.SetBodyStream(bytes.NewBufferString(s), len(s))
		b = r.SwapBody(b)
		if string(b) != s {
			t.Fatalf("unexpected body returned: %q. Expecting %q", b, s)
		}
		b = r.SwapBody(b)
		if len(b) > 0 {
			t.Fatalf("unexpected body with non-zero size returned: %q", b)
		}
	}
	ReleaseRequest(r)
}

// A pre-parsed multipart form is the request body, so SwapBody must return it
// and drop it like any other old body.
func TestRequestSwapBodyMultipartForm(t *testing.T) {
	t.Parallel()

	const body = "--foobar\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue\r\n--foobar--\r\n"
	raw := "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Type: multipart/form-data; boundary=foobar\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body

	for _, newBody := range []string{"new body", ""} {
		var req Request
		if err := req.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !req.onlyMultipartForm() {
			t.Fatal("expecting a pre-parsed multipart form")
		}

		if got := string(req.SwapBody([]byte(newBody))); got != body {
			t.Fatalf("unexpected old body %q. Expecting %q", got, body)
		}
		if got := string(req.Body()); got != newBody {
			t.Fatalf("unexpected body %q. Expecting %q", got, newBody)
		}
		if req.multipartForm != nil {
			t.Fatal("expecting the old multipart form to be dropped")
		}
	}
}

func TestRequestHostFromRequestURI(t *testing.T) {
	t.Parallel()

	hExpected := "foobar.com"
	var req Request
	req.SetRequestURI("http://proxy-host:123/foobar?baz")
	req.SetHost(hExpected)
	h := req.Host()
	if string(h) != hExpected {
		t.Fatalf("unexpected host set: %q. Expecting %q", h, hExpected)
	}
}

func TestRequestHostFromHeader(t *testing.T) {
	t.Parallel()

	hExpected := "foobar.com"
	var req Request
	req.Header.SetHost(hExpected)
	h := req.Host()
	if string(h) != hExpected {
		t.Fatalf("unexpected host set: %q. Expecting %q", h, hExpected)
	}
}

func TestRequestWriteHostWithoutIPv6Zone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ uri, host, uriHost string }{
		{"http://[fe80::1%25en0]/foo", "[fe80::1]", "[fe80::1%en0]"},
		{"http://[fe80::1%25en0]:8080/foo", "[fe80::1]:8080", "[fe80::1%en0]:8080"},
		{"http://[fe80::1%25%5Den0]:8080/foo", "[fe80::1]:8080", "[fe80::1%]en0]:8080"},
		{"http://[2001:db8::1]:8080/foo", "[2001:db8::1]:8080", "[2001:db8::1]:8080"},
		{"http://example.com/foo", "example.com", "example.com"},
	} {
		var req Request
		req.SetRequestURI(tc.uri)
		s := req.String()
		if !strings.Contains(s, "\r\nHost: "+tc.host+"\r\n") {
			t.Fatalf("unexpected request for %q. Expecting Host %q:\n%s", tc.uri, tc.host, s)
		}
		// The zone stays in the uri and in the header, only the written
		// Host line leaves it out.
		if got := string(req.URI().Host()); got != tc.uriHost {
			t.Fatalf("unexpected uri host %q for %q. Expecting %q", got, tc.uri, tc.uriHost)
		}
		if got := string(req.Header.Host()); got != tc.uriHost {
			t.Fatalf("unexpected Host header %q for %q. Expecting %q", got, tc.uri, tc.uriHost)
		}
	}

	var h RequestHeader
	h.SetHost("[fe80::1%en0]:8080")
	if s := h.String(); !strings.Contains(s, "\r\nHost: [fe80::1]:8080\r\n") {
		t.Fatalf("unexpected header for SetHost with a zone:\n%s", s)
	}
}

func TestRequestContentTypeWithCharsetIssue100(t *testing.T) {
	t.Parallel()

	expectedContentType := "application/x-www-form-urlencoded; charset=UTF-8"
	expectedBody := "0123=56789"
	s := fmt.Sprintf("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
		expectedContentType, len(expectedBody), expectedBody)

	br := bufio.NewReader(bytes.NewBufferString(s))
	var r Request
	if err := r.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	body := r.Body()
	if string(body) != expectedBody {
		t.Fatalf("unexpected body %q. Expecting %q", body, expectedBody)
	}
	ct := r.Header.ContentType()
	if string(ct) != expectedContentType {
		t.Fatalf("unexpected content-type %q. Expecting %q", ct, expectedContentType)
	}
	args := r.PostArgs()
	if args.Len() != 1 {
		t.Fatalf("unexpected number of POST args: %d. Expecting 1", args.Len())
	}
	av := args.Peek("0123")
	if string(av) != "56789" {
		t.Fatalf("unexpected POST arg value: %q. Expecting %q", av, "56789")
	}
}

func TestRequestReadMultipartFormWithFile(t *testing.T) {
	t.Parallel()

	b := strings.ReplaceAll(`------WebKitFormBoundaryJwfATyF8tmxSJnLg
Content-Disposition: form-data; name="f1"

value1
------WebKitFormBoundaryJwfATyF8tmxSJnLg
Content-Disposition: form-data; name="fileaaa"; filename="TODO"
Content-Type: application/octet-stream

- SessionClient with referer and cookies support.
- Client with requests' pipelining support.
- ProxyHandler similar to FSHandler.
- WebSockets. See https://tools.ietf.org/html/rfc6455 .
- HTTP/2.0. See https://tools.ietf.org/html/rfc7540 .

------WebKitFormBoundaryJwfATyF8tmxSJnLg--
`, "\n", "\r\n")

	s := fmt.Sprintf(strings.ReplaceAll(`POST /upload HTTP/1.1
Host: localhost:10000
Content-Length: %d
Content-Type: multipart/form-data; boundary=----WebKitFormBoundaryJwfATyF8tmxSJnLg

%stailfoobar`, "\n", "\r\n"), len(b), b)

	br := bufio.NewReader(bytes.NewBufferString(s))

	var r Request
	if err := r.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tail, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(tail) != "tailfoobar" {
		t.Fatalf("unexpected tail %q. Expecting %q", tail, "tailfoobar")
	}

	f, err := r.MultipartForm()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer r.RemoveMultipartFormFiles()

	// verify values
	if len(f.Value) != 1 {
		t.Fatalf("unexpected number of values in multipart form: %d. Expecting 1", len(f.Value))
	}
	for k, vv := range f.Value {
		if k != "f1" {
			t.Fatalf("unexpected value name %q. Expecting %q", k, "f1")
		}
		if len(vv) != 1 {
			t.Fatalf("unexpected number of values %d. Expecting 1", len(vv))
		}
		v := vv[0]
		if v != "value1" {
			t.Fatalf("unexpected value %q. Expecting %q", v, "value1")
		}
	}

	// verify files
	if len(f.File) != 1 {
		t.Fatalf("unexpected number of file values in multipart form: %d. Expecting 1", len(f.File))
	}
	for k, vv := range f.File {
		if k != "fileaaa" {
			t.Fatalf("unexpected file value name %q. Expecting %q", k, "fileaaa")
		}
		if len(vv) != 1 {
			t.Fatalf("unexpected number of file values %d. Expecting 1", len(vv))
		}
		v := vv[0]
		if v.Filename != "TODO" {
			t.Fatalf("unexpected filename %q. Expecting %q", v.Filename, "TODO")
		}
		ct := v.Header.Get("Content-Type")
		if ct != "application/octet-stream" {
			t.Fatalf("unexpected content-type %q. Expecting %q", ct, "application/octet-stream")
		}
	}
}

func TestRequestSetURI(t *testing.T) {
	t.Parallel()

	var r Request

	uri := "/foo/bar?baz"
	u := &URI{}
	u.Parse(nil, []byte(uri)) //nolint:errcheck
	// Set request uri via SetURI()
	r.SetURI(u) // copies URI
	// modifying an original URI struct doesn't affect stored URI inside of request
	u.SetPath("newPath")
	if string(r.RequestURI()) != uri {
		t.Fatalf("unexpected request uri %q. Expecting %q", r.RequestURI(), uri)
	}

	// Set request uri to nil just resets the URI
	r.Reset()
	uri = "/"
	r.SetURI(nil)
	if string(r.RequestURI()) != uri {
		t.Fatalf("unexpected request uri %q. Expecting %q", r.RequestURI(), uri)
	}
}

func TestRequestRequestURI(t *testing.T) {
	t.Parallel()

	var r Request

	// Set request uri via SetRequestURI()
	uri := "/foo/bar?baz"
	r.SetRequestURI(uri)
	if string(r.RequestURI()) != uri {
		t.Fatalf("unexpected request uri %q. Expecting %q", r.RequestURI(), uri)
	}

	// Set request uri via Request.URI().Update()
	r.Reset()
	uri = "/aa/bbb?ccc=sdfsdf"
	r.URI().Update(uri)
	if string(r.RequestURI()) != uri {
		t.Fatalf("unexpected request uri %q. Expecting %q", r.RequestURI(), uri)
	}

	// update query args in the request uri
	qa := r.URI().QueryArgs()
	qa.Reset()
	qa.Set("foo", "bar")
	uri = "/aa/bbb?foo=bar"
	if string(r.RequestURI()) != uri {
		t.Fatalf("unexpected request uri %q. Expecting %q", r.RequestURI(), uri)
	}
}

func TestRequestUpdateURI(t *testing.T) {
	t.Parallel()

	var r Request
	r.Header.SetHost("aaa.bbb")
	r.SetRequestURI("/lkjkl/kjl")

	// Modify request uri and host via URI() object and make sure
	// the requestURI and Host header are properly updated
	u := r.URI()
	u.SetPath("/123/432.html")
	u.SetHost("foobar.com")
	a := u.QueryArgs()
	a.Set("aaa", "bcse")

	s := r.String()
	if !strings.HasPrefix(s, "GET /123/432.html?aaa=bcse") {
		t.Fatalf("cannot find %q in %q", "GET /123/432.html?aaa=bcse", s)
	}
	if !strings.Contains(s, "\r\nHost: foobar.com\r\n") {
		t.Fatalf("cannot find %q in %q", "\r\nHost: foobar.com\r\n", s)
	}
}

func TestUseHostHeader(t *testing.T) {
	t.Parallel()

	var r Request
	r.UseHostHeader = true
	r.Header.SetHost("aaa.bbb")
	r.SetRequestURI("/lkjkl/kjl")

	// Modify request uri and host via URI() object and make sure
	// the requestURI and Host header are properly updated
	u := r.URI()
	u.SetPath("/123/432.html")
	u.SetHost("foobar.com")
	a := u.QueryArgs()
	a.Set("aaa", "bcse")

	s := r.String()
	if !strings.HasPrefix(s, "GET /123/432.html?aaa=bcse") {
		t.Fatalf("cannot find %q in %q", "GET /123/432.html?aaa=bcse", s)
	}
	if !strings.Contains(s, "\r\nHost: aaa.bbb\r\n") {
		t.Fatalf("cannot find %q in %q", "\r\nHost: aaa.bbb\r\n", s)
	}
}

func TestUseHostHeader2(t *testing.T) {
	t.Parallel()
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "SomeHost" {
			http.Error(w, fmt.Sprintf("Expected Host header to be '%q', but got '%q'", "SomeHost", r.Host), http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer testServer.Close()

	client := &Client{}
	req := AcquireRequest()
	defer ReleaseRequest(req)
	resp := AcquireResponse()
	defer ReleaseResponse(resp)

	req.SetRequestURI(testServer.URL)
	req.UseHostHeader = true
	req.Header.SetHost("SomeHost")
	if err := client.DoTimeout(req, resp, 1*time.Second); err != nil {
		t.Fatalf("DoTimeout returned an error '%v'", err)
	}
	if resp.StatusCode() != http.StatusOK {
		t.Fatalf("DoTimeout: %v", resp.body)
	}
	if err := client.Do(req, resp); err != nil {
		t.Fatalf("DoTimeout returned an error '%v'", err)
	}
	if resp.StatusCode() != http.StatusOK {
		t.Fatalf("Do: %q", resp.body)
	}
}

func TestUseHostHeaderAfterRelease(t *testing.T) {
	t.Parallel()
	req := AcquireRequest()
	req.UseHostHeader = true
	ReleaseRequest(req)

	req = AcquireRequest()
	defer ReleaseRequest(req)
	if req.UseHostHeader {
		t.Fatalf("UseHostHeader was not released in ReleaseRequest()")
	}
}

func TestRequestBodyStreamMultipleBodyCalls(t *testing.T) {
	t.Parallel()

	var r Request

	s := "foobar baz abc"
	if r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	r.SetBodyStream(bytes.NewBufferString(s), len(s))
	if !r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}
	for i := range 10 {
		body := r.Body()
		if string(body) != s {
			t.Fatalf("unexpected body %q. Expecting %q. iteration %d", body, s, i)
		}
	}
}

func TestResponseBodyStreamMultipleBodyCalls(t *testing.T) {
	t.Parallel()

	var r Response

	s := "foobar baz abc"
	if r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	r.SetBodyStream(bytes.NewBufferString(s), len(s))
	if !r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}
	for i := range 10 {
		body := r.Body()
		if string(body) != s {
			t.Fatalf("unexpected body %q. Expecting %q. iteration %d", body, s, i)
		}
	}
}

func TestRequestBodyWriteToPlain(t *testing.T) {
	t.Parallel()

	var r Request

	expectedS := "foobarbaz"
	r.AppendBodyString(expectedS)

	testBodyWriteTo(t, &r, expectedS, true)
}

func TestResponseBodyWriteToPlain(t *testing.T) {
	t.Parallel()

	var r Response

	expectedS := "foobarbaz"
	r.AppendBodyString(expectedS)

	testBodyWriteTo(t, &r, expectedS, true)
}

func TestResponseBodyWriteToStream(t *testing.T) {
	t.Parallel()

	var r Response

	expectedS := "aaabbbccc"
	buf := bytes.NewBufferString(expectedS)
	if r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	r.SetBodyStream(buf, len(expectedS))
	if !r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}

	testBodyWriteTo(t, &r, expectedS, false)
}

func TestRequestBodyWriteToMultipart(t *testing.T) {
	t.Parallel()

	expectedS := "--foobar\r\nContent-Disposition: form-data; name=\"key_0\"\r\n\r\nvalue_0\r\n--foobar--\r\n"
	s := fmt.Sprintf("POST / HTTP/1.1\r\nHost: aaa\r\nContent-Type: multipart/form-data; boundary=foobar\r\nContent-Length: %d\r\n\r\n%s",
		len(expectedS), expectedS)

	var r Request
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := r.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	testBodyWriteTo(t, &r, expectedS, true)
}

type bodyWriterTo interface {
	BodyWriteTo(io.Writer) error
	Body() []byte
}

func testBodyWriteTo(t *testing.T, bw bodyWriterTo, expectedS string, isRetainedBody bool) {
	var buf bytebufferpool.ByteBuffer
	if err := bw.BodyWriteTo(&buf); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	s := buf.B
	if string(s) != expectedS {
		t.Fatalf("unexpected result %q. Expecting %q", s, expectedS)
	}

	body := bw.Body()
	if isRetainedBody {
		if string(body) != expectedS {
			t.Fatalf("unexpected body %q. Expecting %q", body, expectedS)
		}
	} else {
		if len(body) > 0 {
			t.Fatalf("unexpected non-zero body after BodyWriteTo: %q", body)
		}
	}
}

func TestRequestReadEOF(t *testing.T) {
	t.Parallel()

	var r Request

	br := bufio.NewReader(&bytes.Buffer{})
	err := r.Read(br)
	if err == nil {
		t.Fatalf("expecting error")
	}
	if err != io.EOF {
		t.Fatalf("unexpected error: %v. Expecting %v", err, io.EOF)
	}

	// incomplete request mustn't return io.EOF
	br = bufio.NewReader(bytes.NewBufferString("POST / HTTP/1.1\r\nContent-Type: aa\r\nContent-Length: 1234\r\n\r\nIncomplete body"))
	err = r.Read(br)
	if err == nil {
		t.Fatalf("expecting error")
	}
	if err == io.EOF {
		t.Fatalf("expecting non-EOF error")
	}
}

func TestResponseReadEOF(t *testing.T) {
	t.Parallel()

	var r Response

	br := bufio.NewReader(&bytes.Buffer{})
	err := r.Read(br)
	if err == nil {
		t.Fatalf("expecting error")
	}
	if err != io.EOF {
		t.Fatalf("unexpected error: %v. Expecting %v", err, io.EOF)
	}

	// incomplete response mustn't return io.EOF
	br = bufio.NewReader(bytes.NewBufferString("HTTP/1.1 200 OK\r\nContent-Type: aaa\r\nContent-Length: 123\r\n\r\nIncomplete body"))
	err = r.Read(br)
	if err == nil {
		t.Fatalf("expecting error")
	}
	if err == io.EOF {
		t.Fatalf("expecting non-EOF error")
	}
}

func TestRequestReadNoBody(t *testing.T) {
	t.Parallel()

	var r Request

	br := bufio.NewReader(bytes.NewBufferString("GET / HTTP/1.1\r\nHost: foobar\r\n\r\n"))
	err := r.Read(br)
	r.SetHost("foobar")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s := r.String()
	if strings.Contains(s, "Content-Length: ") {
		t.Fatalf("unexpected Content-Length")
	}
}

func TestRequestReadNoBodyStreaming(t *testing.T) {
	t.Parallel()

	var r Request

	r.Header.contentLength = -2

	br := bufio.NewReader(bytes.NewBufferString("GET / HTTP/1.1\r\n\r\n"))
	err := r.ContinueReadBodyStream(br, 0)
	r.SetHost("foobar")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s := r.String()
	if strings.Contains(s, "Content-Length: ") {
		t.Fatalf("unexpected Content-Length")
	}
}

func TestResponseWriteTo(t *testing.T) {
	t.Parallel()

	var r Response

	r.SetBodyString("foobar")

	s := r.String()
	var buf bytebufferpool.ByteBuffer
	n, err := r.WriteTo(&buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != int64(len(s)) {
		t.Fatalf("unexpected response length %d. Expecting %d", n, len(s))
	}
	if string(buf.B) != s {
		t.Fatalf("unexpected response %q. Expecting %q", buf.B, s)
	}
}

func TestRequestWriteTo(t *testing.T) {
	t.Parallel()

	var r Request

	r.SetRequestURI("http://foobar.com/aaa/bbb")

	s := r.String()
	var buf bytebufferpool.ByteBuffer
	n, err := r.WriteTo(&buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != int64(len(s)) {
		t.Fatalf("unexpected request length %d. Expecting %d", n, len(s))
	}
	if string(buf.B) != s {
		t.Fatalf("unexpected request %q. Expecting %q", buf.B, s)
	}
}

func TestWriteToAfterShortWrite(t *testing.T) {
	t.Parallel()

	// A small message fails at Flush, a large one during Write.
	var resp Response
	if n, err := resp.WriteTo(&shortWriter{n: 3}); n != 3 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short flush returned (%d, %v), want (3, io.ErrShortWrite)", n, err)
	}
	resp.SetBodyRaw(make([]byte, 8192))
	if n, err := resp.WriteTo(&errorWriter{n: 5, err: io.ErrClosedPipe}); n != 5 || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("failed write returned (%d, %v), want (5, io.ErrClosedPipe)", n, err)
	}

	// A subsequent request must start with a clean buffer and byte count.
	var req Request
	req.SetRequestURI("http://example.com/")
	var dst bytes.Buffer
	n, err := req.WriteTo(&dst)
	if err != nil || n != int64(dst.Len()) || dst.String() != req.String() {
		t.Fatalf("unexpected request after failed writes: (%d, %v), %q", n, err, dst.Bytes())
	}
}

// A response without a body has no trailer section either.
func TestResponseWriteSkipBodyOmitsTrailer(t *testing.T) {
	t.Parallel()

	var resp Response
	resp.SkipBody = true
	if err := resp.Header.AddTrailer("X-Sum"); err != nil {
		t.Fatal(err)
	}
	resp.Header.Set("X-Sum", "1")
	resp.SetBodyStream(strings.NewReader("abc"), -1)

	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	if err := resp.Write(bw); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if wire := buf.String(); !strings.HasSuffix(wire, "Trailer: X-Sum\r\n\r\n") || strings.Contains(wire, "X-Sum: 1") {
		t.Fatalf("wire = %q, want the headers alone", wire)
	}
}

// Response.Read doesn't know the request method, so SkipBody may mark a HEAD
// response. It has no body, so the connection stays reusable.
func TestResponseReadSkipBodyConnectionUpgradeKeepsConnection(t *testing.T) {
	t.Parallel()

	for _, read := range []func(*Response, *bufio.Reader) error{
		(*Response).Read,
		func(resp *Response, br *bufio.Reader) error { return resp.ReadLimitBody(br, 1024) },
	} {
		var resp Response
		resp.SkipBody = true
		br := bufio.NewReader(bytes.NewBufferString("HTTP/1.1 200 OK\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"))
		if err := read(&resp, br); err != nil {
			t.Fatal(err)
		}
		if resp.ConnectionClose() {
			t.Fatal("unexpected 'Connection: close' on a HEAD response read with SkipBody")
		}
	}
}

func TestResponseSkipBody(t *testing.T) {
	t.Parallel()

	var r Response

	// set StatusNotModified
	r.Header.SetStatusCode(StatusNotModified)
	r.SetBodyString("foobar")
	s := r.String()
	if strings.Contains(s, "\r\n\r\nfoobar") {
		t.Fatalf("unexpected non-zero body in response %q", s)
	}
	if strings.Contains(s, "Content-Length: ") {
		t.Fatalf("unexpected content-length in response %q", s)
	}
	if strings.Contains(s, "Content-Type: ") {
		t.Fatalf("unexpected content-type in response %q", s)
	}

	// set StatusNoContent
	r.Header.SetStatusCode(StatusNoContent)
	r.SetBodyString("foobar")
	s = r.String()
	if strings.Contains(s, "\r\n\r\nfoobar") {
		t.Fatalf("unexpected non-zero body in response %q", s)
	}
	if strings.Contains(s, "Content-Length: ") {
		t.Fatalf("unexpected content-length in response %q", s)
	}
	if strings.Contains(s, "Content-Type: ") {
		t.Fatalf("unexpected content-type in response %q", s)
	}

	// set StatusNoContent with statusMessage
	r.Header.SetStatusCode(StatusNoContent)
	r.Header.SetStatusMessage([]byte("NC"))
	r.SetBodyString("foobar")
	s = r.String()
	if strings.Contains(s, "\r\n\r\nfoobar") {
		t.Fatalf("unexpected non-zero body in response %q", s)
	}
	if strings.Contains(s, "Content-Length: ") {
		t.Fatalf("unexpected content-length in response %q", s)
	}
	if strings.Contains(s, "Content-Type: ") {
		t.Fatalf("unexpected content-type in response %q", s)
	}
	if !strings.HasPrefix(s, "HTTP/1.1 204 NC\r\n") {
		t.Fatalf("expecting non-default status line in response %q", s)
	}

	// explicitly skip body
	r.Header.SetStatusCode(StatusOK)
	r.SkipBody = true
	r.SetBodyString("foobar")
	s = r.String()
	if strings.Contains(s, "\r\n\r\nfoobar") {
		t.Fatalf("unexpected non-zero body in response %q", s)
	}
	if !strings.Contains(s, "Content-Length: 6\r\n") {
		t.Fatalf("expecting content-length in response %q", s)
	}
	if !strings.Contains(s, "Content-Type: ") {
		t.Fatalf("expecting content-type in response %q", s)
	}
}

func TestRequestNoContentLength(t *testing.T) {
	t.Parallel()

	var r Request

	r.Header.SetMethod(MethodHead)
	r.Header.SetHost("foobar")

	s := r.String()
	if strings.Contains(s, "Content-Length: ") {
		t.Fatalf("unexpected content-length in HEAD request %q", s)
	}

	for _, method := range []string{MethodGet, MethodHead} {
		for _, length := range []int{32, -1} {
			r.Header.SetMethod(method)
			r.Header.SetContentLength(length)
			wire := r.String() + "GET /next HTTP/1.1\r\nHost: foobar\r\n\r\n"
			br := bufio.NewReader(strings.NewReader(wire))
			var parsed Request
			if err := parsed.Read(br); err != nil || len(parsed.Body()) != 0 {
				t.Fatalf("%s with previous length %d: body %q, err %v", method, length, parsed.Body(), err)
			}
			if err := parsed.Read(br); err != nil || string(parsed.Header.RequestURI()) != "/next" {
				t.Fatalf("reading next request: uri %q, err %v", parsed.Header.RequestURI(), err)
			}
		}
	}

	r.Header.SetMethod(MethodPost)
	fmt.Fprintf(r.BodyWriter(), "foobar body")
	s = r.String()
	if !strings.Contains(s, "Content-Length: ") {
		t.Fatalf("missing content-length header in non-GET request %q", s)
	}
}

func TestRequestReadGzippedBody(t *testing.T) {
	t.Parallel()

	var r Request

	bodyOriginal := "foo bar baz compress me better!"
	body := AppendGzipBytes(nil, []byte(bodyOriginal))
	s := fmt.Sprintf("POST /foobar HTTP/1.1\r\nHost: example.com\r\nContent-Type: foo/bar\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n%s",
		len(body), body)
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := r.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if string(r.Header.ContentEncoding()) != "gzip" {
		t.Fatalf("unexpected content-encoding: %q. Expecting %q", r.Header.ContentEncoding(), "gzip")
	}
	if r.Header.ContentLength() != len(body) {
		t.Fatalf("unexpected content-length: %d. Expecting %d", r.Header.ContentLength(), len(body))
	}
	if !bytes.Equal(r.Body(), body) {
		t.Fatalf("unexpected body: %q. Expecting %q", r.Body(), body)
	}

	bodyGunzipped, err := AppendGunzipBytes(nil, r.Body())
	if err != nil {
		t.Fatalf("unexpected error when uncompressing data: %v", err)
	}
	if string(bodyGunzipped) != bodyOriginal {
		t.Fatalf("unexpected uncompressed body %q. Expecting %q", bodyGunzipped, bodyOriginal)
	}
}

func TestRequestReadPostNoBody(t *testing.T) {
	t.Parallel()

	var r Request

	s := "POST /foo/bar HTTP/1.1\r\nHost: example.com\r\nContent-Type: aaa/bbb\r\n\r\naaaa"
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := r.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if string(r.Header.RequestURI()) != "/foo/bar" {
		t.Fatalf("unexpected request uri %q. Expecting %q", r.Header.RequestURI(), "/foo/bar")
	}
	if string(r.Header.ContentType()) != "aaa/bbb" {
		t.Fatalf("unexpected content-type %q. Expecting %q", r.Header.ContentType(), "aaa/bbb")
	}
	if len(r.Body()) != 0 {
		t.Fatalf("unexpected body found %q. Expecting empty body", r.Body())
	}
	if r.Header.ContentLength() != 0 {
		t.Fatalf("unexpected content-length: %d. Expecting 0", r.Header.ContentLength())
	}

	tail, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(tail) != "aaaa" {
		t.Fatalf("unexpected tail %q. Expecting %q", tail, "aaaa")
	}
}

func TestRequestContinueReadBody(t *testing.T) {
	t.Parallel()

	s := "PUT /foo/bar HTTP/1.1\r\nHost: example.com\r\nExpect: 100-continue\r\nContent-Length: 5\r\nContent-Type: foo/bar\r\n\r\nabcdef4343"
	br := bufio.NewReader(bytes.NewBufferString(s))

	var r Request
	if err := r.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !r.MayContinue() {
		t.Fatalf("MayContinue must return true")
	}

	if err := r.ContinueReadBody(br, 0, true); err != nil {
		t.Fatalf("error when reading request body: %v", err)
	}
	body := r.Body()
	if string(body) != "abcde" {
		t.Fatalf("unexpected body %q. Expecting %q", body, "abcde")
	}

	tail, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(tail) != "f4343" {
		t.Fatalf("unexpected tail %q. Expecting %q", tail, "f4343")
	}
}

// Continuing after Expect can finish before a body buffer is filled.
// Arguments set while deciding whether to continue must still be dropped.
func TestRequestContinueReadBodyResetsPostArgs(t *testing.T) {
	t.Parallel()

	const head = "POST / HTTP/1.1\r\nHost: example.com\r\nExpect: 100-continue\r\n"
	const next = "GET /next HTTP/1.1\r\nHost: example.com\r\n\r\n"
	const form = "--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nnew\r\n--x--\r\n"
	formHeaders := fmt.Sprintf("Content-Type: multipart/form-data; boundary=x\r\nContent-Length: %d\r\n", len(form))
	for _, tc := range []struct {
		name, headers, body string
		limit               int
	}{
		{name: "no framing"},
		{name: "multipart", headers: formHeaders, body: form},
		{name: "over limit", headers: formHeaders, body: form, limit: 4},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var req Request
				defer req.Reset()
				br := bufio.NewReader(strings.NewReader(head + tc.headers + "\r\n" + tc.body + next))
				if err := req.Read(br); err != nil {
					t.Fatal(err)
				}
				req.PostArgs().Set("old", "value")

				read := req.ContinueReadBody
				if stream {
					read = req.ContinueReadBodyStream
				}
				err := read(br, tc.limit)
				wantTail := next
				if tc.limit > 0 && !stream {
					if !errors.Is(err, ErrBodyTooLarge) {
						t.Fatalf("got %v, want ErrBodyTooLarge", err)
					}
					wantTail = tc.body + next
				} else if err != nil {
					t.Fatal(err)
				}
				if got := req.PostArgs().String(); got != "" {
					t.Fatalf("stale post args %q", got)
				}
				if wantStream := tc.limit > 0 && stream; req.IsBodyStream() != wantStream {
					t.Fatalf("IsBodyStream() = %t, want %t", req.IsBodyStream(), wantStream)
				}
				if req.IsBodyStream() && string(req.Body()) != tc.body {
					t.Fatal("expected the full body on the stream")
				}
				if tail, err := io.ReadAll(br); err != nil || string(tail) != wantTail {
					t.Fatalf("unread input %q, %v, want %q", tail, err, wantTail)
				}
			})
		}
	}
}

func TestRequestReadKeepsHeaderWhenBodyFails(t *testing.T) {
	t.Parallel()

	s := "POST /widgets HTTP/1.1\r\nHost: example.com\r\nContent-Length: 10\r\n\r\nabc"
	var r Request
	if err := r.Read(bufio.NewReader(strings.NewReader(s))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("unexpected error: %v. Expecting %v", err, io.ErrUnexpectedEOF)
	}
	if string(r.Header.Method()) != MethodPost || string(r.RequestURI()) != "/widgets" || string(r.Host()) != "example.com" {
		t.Fatalf("got %s %s on host %q. Expecting POST /widgets on host %q", r.Header.Method(), r.RequestURI(), r.Host(), "example.com")
	}
	if len(r.Body()) != 0 {
		t.Fatalf("unexpected body %q left from the failed read", r.Body())
	}
}

func TestRequestReadBodyKeepsContentLengthWhenBodyFails(t *testing.T) {
	t.Parallel()

	br := bufio.NewReader(strings.NewReader("POST /widgets HTTP/1.1\r\nHost: example.com\r\n\r\n" + strings.Repeat("x", 50)))
	var r Request
	if err := r.Header.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	contentLength := r.Header.ContentLength()
	if err := r.ReadBody(br, -2, 10); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("unexpected error: %v. Expecting %v", err, ErrBodyTooLarge)
	}
	if got := r.Header.ContentLength(); got != contentLength {
		t.Fatalf("Content-Length is %d after the failed read. Expecting %d, as it was", got, contentLength)
	}
}

func TestRequestMultipartFormAfterReadBody(t *testing.T) {
	t.Parallel()

	const (
		start = "--x\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\n"
		end   = "\r\n--x--\r\n"
		old   = start + "old" + end
		body  = start + "new" + end
	)
	for _, tt := range []struct {
		name string
		read func(*Request, *bufio.Reader) error
	}{
		{"ReadBody", func(r *Request, br *bufio.Reader) error { return r.ReadBody(br, len(body), 0) }},
		{"ContinueReadBody", func(r *Request, br *bufio.Reader) error { return r.ContinueReadBody(br, 0, false) }},
		{"ContinueReadBodyStream", func(r *Request, br *bufio.Reader) error { return r.ContinueReadBodyStream(br, 1) }},
		{"preparsed", func(r *Request, br *bufio.Reader) error { return r.ContinueReadBody(br, 0) }},
		{"preparsed stream", func(r *Request, br *bufio.Reader) error { return r.ContinueReadBodyStream(br, 1024) }},
	} {
		for _, previous := range []string{"buffered", "raw", "form only"} {
			t.Run(tt.name+"/"+previous, func(t *testing.T) {
				var req Request
				defer req.Reset()
				req.Header.SetContentType("multipart/form-data; boundary=x")
				req.Header.SetContentLength(len(body))
				req.Header.Set(HeaderExpect, "100-continue")
				switch previous {
				case "buffered":
					req.SetBodyString(old)
				case "raw":
					req.SetBodyRaw([]byte(old))
				case "form only":
					req.SetBodyStream(strings.NewReader(old), len(old))
				}
				if _, err := req.MultipartForm(); err != nil {
					t.Fatal(err)
				}

				if err := tt.read(&req, bufio.NewReader(strings.NewReader(body))); err != nil {
					t.Fatal(err)
				}
				form, err := req.MultipartForm()
				if err != nil {
					t.Fatal(err)
				}
				if got := form.Value["field"]; len(got) != 1 || got[0] != "new" {
					t.Fatalf("form field = %q, want new", got)
				}
				if got := string(req.Body()); got != body {
					t.Fatalf("body = %q, want %q", got, body)
				}
			})
		}
	}
}

func TestRequestContinueReadBodyMultipartReplacesStream(t *testing.T) {
	t.Parallel()

	const (
		start = "--x\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\n"
		end   = "\r\n--x--\r\n"
		old   = start + "old" + end
		body  = start + "new" + end
	)

	for _, tc := range []struct {
		name       string
		previous   string
		fromStream bool
	}{
		{"unread stream", old, false},
		{"read from stream", body, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			req.Header.SetHost("example.org")
			req.Header.SetMethod(MethodPost)
			req.Header.SetMultipartFormBoundary("x")
			req.Header.Set(HeaderExpect, "100-continue")
			var closes int
			src := strings.NewReader(tc.previous)
			req.SetBodyStream(&closeHookReader{Reader: src, close: func() {
				closes++
				src.Reset("")
			}}, len(tc.previous))

			var input io.Reader = strings.NewReader(body)
			if tc.fromStream {
				input = req.BodyStream()
			}
			r := bufio.NewReaderSize(input, 16)
			if err := req.ContinueReadBody(r, 1); !errors.Is(err, ErrBodyTooLarge) || closes != 0 {
				t.Fatalf("rejected body: err=%v, closes=%d", err, closes)
			}
			if err := req.ContinueReadBody(r, 0); err != nil {
				t.Fatal(err)
			}
			if req.IsBodyStream() || closes != 1 {
				t.Errorf("after replacement: stream=%t, closes=%d", req.IsBodyStream(), closes)
			}

			// Write before any access that could consume the old stream.
			var wire bytes.Buffer
			w := bufio.NewWriter(&wire)
			if err := req.Write(w); err != nil {
				t.Fatal(err)
			}
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			if _, got, ok := strings.Cut(wire.String(), "\r\n\r\n"); !ok || got != body {
				t.Fatalf("wrote body %q, want %q", got, body)
			}
			req.Reset()
			if closes != 1 {
				t.Fatalf("old stream closed %d times, want 1", closes)
			}
		})
	}
}

func TestRequestContinueReadBodyMultipartContentType(t *testing.T) {
	t.Parallel()

	const wire = "--x\r\nContent-Disposition: form-data; name=\"color\"\r\n\r\nred\r\n--x--\r\n"
	for _, raw := range []bool{false, true} {
		var req Request
		if raw {
			req.Header.DisableSpecialHeader()
		}
		req.Header.Set(HeaderContentLength, strconv.Itoa(len(wire)))
		req.Header.Set(HeaderContentType, "Multipart/Form-Data; boundary=x")
		if err := req.ContinueReadBody(bufio.NewReader(strings.NewReader(wire)), 0); err != nil {
			t.Fatal(err)
		}
		if req.multipartForm == nil || len(req.multipartForm.Value["color"]) != 1 || req.multipartForm.Value["color"][0] != "red" {
			t.Fatalf("raw=%t: form was not pre-parsed", raw)
		}
		req.Reset()
	}
}

func TestRequestMultipartFileAfterContinueReadBody(t *testing.T) {
	t.Parallel()

	// The stream parser keeps at most 8 KiB of file data in memory.
	old := "--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"old.txt\"\r\n\r\n" +
		strings.Repeat("x", 16*1024) + "\r\n--x--\r\n"
	var req Request
	defer req.Reset()
	req.Header.SetMultipartFormBoundary("x")
	req.SetBodyStream(strings.NewReader(old), len(old))
	form, err := req.MultipartForm()
	if err != nil {
		t.Fatal(err)
	}
	defer form.RemoveAll() //nolint:errcheck
	file := form.File["f"][0]

	const next = "--x\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nnew\r\n--x--\r\n"
	req.Header.SetContentLength(len(next))
	br := bufio.NewReader(strings.NewReader(next))
	if err := req.ContinueReadBody(br, 1); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("got %v, want ErrBodyTooLarge", err)
	}
	f, err := file.Open()
	if err != nil {
		t.Fatalf("rejecting the new body removed the old file: %v", err)
	}
	f.Close()

	if err := req.ContinueReadBody(br, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := file.Open(); err == nil {
		f.Close()
		t.Fatal("replacing the form left its temporary file behind")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestRequestBodyFailureResetsPostArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		read func(req *Request, br *bufio.Reader) error
		name string
	}{
		{
			name: "read",
			read: func(req *Request, br *bufio.Reader) error { return req.ReadBody(br, 10, 1024) },
		},
		{
			name: "stream",
			read: func(req *Request, br *bufio.Reader) error { return req.ContinueReadBodyStream(br, 1024) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var req Request
			req.Header.SetMethod(MethodPost)
			req.Header.SetContentTypeBytes(strPostArgsContentType)
			req.Header.SetContentLength(10)
			req.SetBodyString("a=old")
			if got := string(req.PostArgs().Peek("a")); got != "old" {
				t.Fatalf("got a=%q before the read. Expecting %q", got, "old")
			}

			err := tt.read(&req, bufio.NewReader(strings.NewReader("a=n")))
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("unexpected error: %v. Expecting %v", err, io.ErrUnexpectedEOF)
			}
			if len(req.Body()) != 0 {
				t.Fatalf("unexpected body %q left after the failed read", req.Body())
			}
			if req.parsedPostArgs {
				t.Fatal("the post args still count as parsed after the failed read")
			}
			if got := req.PostArgs().String(); got != "" {
				t.Fatalf("unexpected post args %q left after the failed read", got)
			}
		})
	}
}

// Not parallel: SetBodySizePoolLimit is global.
func TestRequestBodyFailureAppliesPoolSizeLimit(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	SetBodySizePoolLimit(1024, int(oldResponseLimit))
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	// The body buffer is sized to the claimed length before the body is read.
	const head = "POST /widgets HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4096\r\n\r\nabc"
	tests := []struct {
		read func(req *Request, br *bufio.Reader) error
		name string
	}{
		{
			name: "read",
			read: func(req *Request, br *bufio.Reader) error { return req.Read(br) },
		},
		{
			name: "stream",
			read: func(req *Request, br *bufio.Reader) error {
				if err := req.Header.Read(br); err != nil {
					return err
				}
				return req.ContinueReadBodyStream(br, 8*1024)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req Request
			// As a Server without ReduceMemoryUsage sets it.
			req.keepBodyBuffer = true
			err := tt.read(&req, bufio.NewReader(strings.NewReader(head)))
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("unexpected error: %v. Expecting %v", err, io.ErrUnexpectedEOF)
			}
			if req.body != nil {
				t.Fatalf("a body buffer of %d bytes outlived the failed read. Expecting the 1024-byte pool size limit to release it", cap(req.body.B))
			}
			if string(req.Header.Method()) != MethodPost {
				t.Fatalf("got method %q after the failed read. Expecting %q", req.Header.Method(), MethodPost)
			}
		})
	}
}

func TestRequestContinueReadBodyDisablePrereadMultipartForm(t *testing.T) {
	t.Parallel()

	var w bytes.Buffer
	mw := multipart.NewWriter(&w)
	for i := range 10 {
		k := fmt.Sprintf("key_%d", i)
		v := fmt.Sprintf("value_%d", i)
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	boundary := mw.Boundary()
	if err := mw.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	formData := w.Bytes()

	s := fmt.Sprintf("POST / HTTP/1.1\r\nHost: aaa\r\nContent-Type: multipart/form-data; boundary=%s\r\nContent-Length: %d\r\n\r\n%s",
		boundary, len(formData), formData)
	br := bufio.NewReader(bytes.NewBufferString(s))

	var r Request

	if err := r.Header.Read(br); err != nil {
		t.Fatalf("unexpected error reading headers: %v", err)
	}

	if err := r.readLimitBody(br, 10000, false, false); err != nil {
		t.Fatalf("unexpected error reading body: %v", err)
	}

	if r.multipartForm != nil {
		t.Fatalf("The multipartForm of the Request must be nil")
	}

	if !bytes.Equal(formData, r.Body()) {
		t.Fatalf("The body given must equal the body in the Request")
	}
}

func TestRequestMayContinue(t *testing.T) {
	t.Parallel()

	var r Request
	if r.MayContinue() {
		t.Fatalf("MayContinue on empty request must return false")
	}

	r.Header.Set("Expect", "123sdfds")
	if r.MayContinue() {
		t.Fatalf("MayContinue on invalid Expect header must return false")
	}

	r.Header.Set("Expect", "100-continue")
	if !r.MayContinue() {
		t.Fatalf("MayContinue on 'Expect: 100-continue' header must return true")
	}

	// The Expect field value is case-insensitive (RFC 9110, section 10.1.1).
	r.Header.Set("Expect", "100-Continue")
	if !r.MayContinue() {
		t.Fatalf("MayContinue on 'Expect: 100-Continue' header must return true")
	}

	// The expectation is ignored in HTTP/1.0 requests (RFC 9110, section 10.1.1).
	r.Header.SetProtocol("HTTP/1.0")
	if r.MayContinue() {
		t.Fatalf("MayContinue on an HTTP/1.0 request must return false")
	}
}

func TestResponseGzipStream(t *testing.T) {
	t.Parallel()

	var r Response
	if r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	r.SetBodyStreamWriter(func(w *bufio.Writer) {
		fmt.Fprintf(w, "foo")
		w.Flush()
		time.Sleep(time.Millisecond)
		_, _ = w.WriteString("barbaz")
		_ = w.Flush()
		time.Sleep(time.Millisecond)
		_, _ = fmt.Fprintf(w, "1234")
		if err := w.Flush(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	if !r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}
	testResponseGzipExt(t, &r, "foobarbaz1234")
}

func TestResponseDeflateStream(t *testing.T) {
	t.Parallel()

	var r Response
	if r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	r.SetBodyStreamWriter(func(w *bufio.Writer) {
		_, _ = w.WriteString("foo")
		_ = w.Flush()
		_, _ = fmt.Fprintf(w, "barbaz")
		_ = w.Flush()
		_, _ = w.WriteString("1234")
		if err := w.Flush(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	if !r.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}
	testResponseDeflateExt(t, &r, "foobarbaz1234")
}

func TestResponseDeflate(t *testing.T) {
	t.Parallel()

	for _, s := range compressTestcases {
		testResponseDeflate(t, s)
	}
}

func TestResponseGzip(t *testing.T) {
	t.Parallel()

	for _, s := range compressTestcases {
		testResponseGzip(t, s)
	}
}

func testResponseDeflate(t *testing.T, s string) {
	var r Response
	r.SetBodyString(s)
	testResponseDeflateExt(t, &r, s)

	// make sure the uncompressible Content-Type isn't compressed
	r.Reset()
	r.Header.SetContentType("image/jpeg")
	r.SetBodyString(s)
	testResponseDeflateExt(t, &r, s)
}

func testResponseDeflateExt(t *testing.T, r *Response, s string) {
	isCompressible := isCompressibleResponse(r, s)

	var buf bytes.Buffer
	var err error
	bw := bufio.NewWriter(&buf)
	if err = r.WriteDeflate(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err = bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var r1 Response
	br := bufio.NewReader(&buf)
	if err = r1.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ce := r1.Header.ContentEncoding()
	var body []byte
	if isCompressible {
		if string(ce) != "deflate" {
			t.Fatalf("unexpected Content-Encoding %q. Expecting %q. len(s)=%d, Content-Type: %q",
				ce, "deflate", len(s), r.Header.ContentType())
		}
		body, err = r1.BodyInflate()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	} else {
		if len(ce) > 0 {
			t.Fatalf("expecting empty Content-Encoding. Got %q", ce)
		}
		body = r1.Body()
	}
	if string(body) != s {
		t.Fatalf("unexpected body %q. Expecting %q", body, s)
	}
}

func testResponseGzip(t *testing.T, s string) {
	var r Response
	r.SetBodyString(s)
	testResponseGzipExt(t, &r, s)

	// make sure the uncompressible Content-Type isn't compressed
	r.Reset()
	r.Header.SetContentType("image/jpeg")
	r.SetBodyString(s)
	testResponseGzipExt(t, &r, s)
}

func testResponseGzipExt(t *testing.T, r *Response, s string) {
	isCompressible := isCompressibleResponse(r, s)

	var buf bytes.Buffer
	var err error
	bw := bufio.NewWriter(&buf)
	if err = r.WriteGzip(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err = bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var r1 Response
	br := bufio.NewReader(&buf)
	if err = r1.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ce := r1.Header.ContentEncoding()
	var body []byte
	if isCompressible {
		if string(ce) != "gzip" {
			t.Fatalf("unexpected Content-Encoding %q. Expecting %q. len(s)=%d, Content-Type: %q",
				ce, "gzip", len(s), r.Header.ContentType())
		}
		body, err = r1.BodyGunzip()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	} else {
		if len(ce) > 0 {
			t.Fatalf("Expecting empty Content-Encoding. Got %q", ce)
		}
		body = r1.Body()
	}
	if string(body) != s {
		t.Fatalf("unexpected body %q. Expecting %q", body, s)
	}
}

func isCompressibleResponse(r *Response, s string) bool {
	isCompressible := r.Header.isCompressibleContentType()
	if isCompressible && len(s) < minCompressLen && !r.IsBodyStream() {
		isCompressible = false
	}
	return isCompressible
}

func TestRequestMultipartForm(t *testing.T) {
	t.Parallel()

	var w bytes.Buffer
	mw := multipart.NewWriter(&w)
	for i := range 10 {
		k := fmt.Sprintf("key_%d", i)
		v := fmt.Sprintf("value_%d", i)
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	boundary := mw.Boundary()
	if err := mw.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	formData := w.Bytes()
	for range 5 {
		formData = testRequestMultipartForm(t, boundary, formData, 10)
	}

	// verify request unmarshaling / marshaling
	s := "POST / HTTP/1.1\r\nHost: aaa\r\nContent-Type: multipart/form-data; boundary=foobar\r\nContent-Length: 213\r\n\r\n--foobar\r\nContent-Disposition: form-data; name=\"key_0\"\r\n\r\nvalue_0\r\n--foobar\r\nContent-Disposition: form-data; name=\"key_1\"\r\n\r\nvalue_1\r\n--foobar\r\nContent-Disposition: form-data; name=\"key_2\"\r\n\r\nvalue_2\r\n--foobar--\r\n"

	var req Request
	br := bufio.NewReader(bytes.NewBufferString(s))
	if err := req.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	s = req.String()
	br = bufio.NewReader(bytes.NewBufferString(s))
	if err := req.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	testRequestMultipartForm(t, "foobar", req.Body(), 3)
}

func TestRequestMultipartFormMediaTypeCase(t *testing.T) {
	t.Parallel()

	body := "--foobar\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nvalue\r\n--foobar--\r\n"

	for _, contentType := range []string{
		"Multipart/Form-Data; boundary=foobar",
		"multipart/form-data; Boundary=foobar",
		"MULTIPART/FORM-DATA; BOUNDARY=foobar",
	} {
		t.Run(contentType, func(t *testing.T) {
			s := fmt.Sprintf("POST / HTTP/1.1\r\nHost: aaa\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
				contentType, len(body), body)

			for _, preParse := range []bool{true, false} {
				var req Request
				br := bufio.NewReader(strings.NewReader(s))
				if err := req.Header.Read(br); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if err := req.ContinueReadBody(br, 0, preParse); err != nil {
					t.Fatalf("preParse=%v: unexpected error: %v", preParse, err)
				}
				f, err := req.MultipartForm()
				if err != nil {
					t.Fatalf("preParse=%v: unexpected error: %v", preParse, err)
				}
				if vv := f.Value["key"]; len(vv) != 1 || vv[0] != "value" {
					t.Fatalf("preParse=%v: unexpected values %q", preParse, vv)
				}
				req.RemoveMultipartFormFiles()
			}

			if !hasMediaType([]byte(contentType), strMultipartFormData) {
				t.Fatalf("hasMediaType(%q, multipart/form-data) = false; want true", contentType)
			}
		})
	}
}

func TestRequestMultipartFormOptionalWhitespace(t *testing.T) {
	t.Parallel()

	body := "--foobar\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nvalue\r\n--foobar--\r\n"

	for _, contentType := range []string{
		"multipart/form-data ; boundary=foobar",
		"multipart/form-data;\tboundary=foobar",
		"multipart/form-data; boundary=foobar ; charset=utf-8",
	} {
		t.Run(contentType, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				var req Request
				req.Header.SetContentType(contentType)
				if stream {
					req.SetBodyStream(strings.NewReader(body), len(body))
				} else {
					req.SetBodyString(body)
				}
				f, err := req.MultipartForm()
				if err != nil {
					t.Fatalf("stream=%v: unexpected error: %v", stream, err)
				}
				if vv := f.Value["key"]; len(vv) != 1 || vv[0] != "value" {
					t.Fatalf("stream=%v: unexpected values %q", stream, vv)
				}
				req.RemoveMultipartFormFiles()
			}

			if !hasMediaType([]byte(contentType), strMultipartFormData) {
				t.Fatalf("hasMediaType(%q, multipart/form-data) = false; want true", contentType)
			}
		})
	}
}

// The reader is let read one byte more than the limit, to tell a body that is
// the limit long from a longer one. That byte can't be added to the largest
// limit without overflowing, which made every body too large.
func TestCopyZeroAllocWithLimit(t *testing.T) {
	t.Parallel()

	const body = "hello"
	for _, tc := range []struct {
		limit int
		// tooLarge says that the body is over the limit.
		tooLarge bool
	}{
		// No limit.
		{limit: 0},
		{limit: -1},
		// A limit that the body doesn't exceed.
		{limit: len(body)},
		{limit: len(body) + 1},
		{limit: math.MaxInt32},
		{limit: math.MaxInt - 1},
		{limit: math.MaxInt},
		// A limit that it does.
		{limit: 1, tooLarge: true},
		{limit: len(body) - 1, tooLarge: true},
	} {
		t.Run(strconv.Itoa(tc.limit), func(t *testing.T) {
			t.Parallel()

			var dst bytes.Buffer
			n, err := copyZeroAllocWithLimit(&dst, strings.NewReader(body), tc.limit)
			if tc.tooLarge {
				if !errors.Is(err, ErrBodyTooLarge) {
					t.Fatalf("unexpected error %v. Expecting %v", err, ErrBodyTooLarge)
				}
				// Not more than one byte over the limit is read.
				if n != int64(tc.limit)+1 {
					t.Fatalf("unexpected number of bytes %d. Expecting %d", n, tc.limit+1)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if n != int64(len(body)) || dst.String() != body {
				t.Fatalf("unexpected copy %q of %d bytes. Expecting %q", dst.Bytes(), n, body)
			}

			// An empty body is no more than any limit.
			dst.Reset()
			if n, err = copyZeroAllocWithLimit(&dst, strings.NewReader(""), tc.limit); err != nil || n != 0 {
				t.Fatalf("unexpected result for an empty body: %d bytes and error %v", n, err)
			}
		})
	}
}

func TestRequestMultipartFormBoundaryForwarding(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		params   string
		boundary string // What mime.ParseMediaType reads from the forwarded Content-Type.
		readForm bool
	}{
		{"boundary=back; boundary*=utf-8''front", "front", false},
		{"boundary=back; BOUNDARY*0=fro; boundary*1=nt", "front", false},
		{"\u00a0boundary*0=front; boundary=back", "front", false},
		{"boundary= front", "front", false},
		{"boundary=front; boundary*hint=back; boundary*1=back", "front", true},
		{"boundary2=1; boundary=front", "front", true},
		{`boundary="foo;bar"`, "foo;bar", true},
		{`boundary="foo\:bar"`, "foo:bar", true},
		{`boundary="a\"b"`, `a"b`, true},
	} {
		// The request is read as a server reads it without and with
		// StreamRequestBody, and built by a caller that sets the body itself.
		// With StreamRequestBody a chunked body stays on the stream, which
		// reading the form uses up.
		test := func(t *testing.T, mode string) {
			body := "--" + tc.boundary + "\r\nContent-Disposition: form-data; name=role\r\n\r\nuser\r\n--" + tc.boundary + "--\r\n"
			raw := fmt.Sprintf("POST / HTTP/1.1\r\nHost: example.org\r\nContent-Type: multipart/form-data; %s\r\nContent-Length: %d\r\n\r\n%s", tc.params, len(body), body)
			if mode == "chunked" {
				raw = fmt.Sprintf("POST / HTTP/1.1\r\nHost: example.org\r\nContent-Type: multipart/form-data; %s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", tc.params, len(body), body)
			}
			var req Request
			br := bufio.NewReader(strings.NewReader(raw))
			var err error
			switch mode {
			case "raw":
				if err = req.Header.Read(br); err == nil {
					req.SetBodyRaw([]byte(body))
				}
			case "stream", "chunked":
				if err = req.Header.Read(br); err == nil {
					err = req.readBodyStream(br, 0, false, true)
				}
			default:
				err = req.Read(br)
			}
			if err != nil {
				t.Fatal(err)
			}
			form, err := req.MultipartForm()
			if tc.readForm {
				if err != nil || !reflect.DeepEqual(form.Value["role"], []string{"user"}) {
					t.Fatalf("unexpected form %v, error %v", form, err)
				}
			} else if !errors.Is(err, ErrNoMultipartForm) {
				t.Fatalf("expected ErrNoMultipartForm, got %v", err)
			}
			var wire bytes.Buffer
			_, err = req.WriteTo(&wire)
			if mode == "chunked" && tc.readForm && !multipartFormBoundaryWritable(tc.boundary) {
				// The body is gone with the stream, and the form can't be
				// written with this boundary.
				if err == nil {
					t.Fatal("expected an error instead of a request without its body")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			forwarded, err := http.ReadRequest(bufio.NewReader(&wire))
			if err != nil {
				t.Fatal(err)
			}
			defer forwarded.Body.Close()
			if tc.readForm {
				if got := forwarded.FormValue("role"); got != "user" {
					t.Fatalf("net/http read role %q, expected user", got)
				}
				return
			}
			// The form was refused because a receiver could read it with
			// tc.boundary. The header is forwarded as it came, so
			// mime.ParseMediaType still reads that boundary from it, as
			// net/http did before Go 1.26.12 and 1.27.5; since then it reads
			// the plain boundary parameter only, so it isn't the oracle here.
			_, params, err := mime.ParseMediaType(forwarded.Header.Get("Content-Type"))
			if err != nil || params["boundary"] != tc.boundary {
				t.Fatalf("forwarded boundary %q, error %v, expected %q", params["boundary"], err, tc.boundary)
			}
			fwd, err := multipart.NewReader(forwarded.Body, tc.boundary).ReadForm(1 << 20)
			if err != nil || !reflect.DeepEqual(fwd.Value["role"], []string{"user"}) {
				t.Fatalf("forwarded form %v, error %v", fwd, err)
			}
		}
		t.Run(tc.params, func(t *testing.T) { test(t, "") })
		t.Run(tc.params+"/stream", func(t *testing.T) { test(t, "stream") })
		t.Run(tc.params+"/chunked", func(t *testing.T) { test(t, "chunked") })
		t.Run(tc.params+"/raw", func(t *testing.T) { test(t, "raw") })
	}
}

func TestRequestMultipartFormEpilogue(t *testing.T) {
	t.Parallel()

	// Bytes the sender put between the closing boundary and Content-Length.
	// They belong to this request's body, so they must not show up as the
	// next request on the connection.
	body := "--foobar\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nvalue\r\n--foobar--\r\n" +
		strings.Repeat("z", 8*1024)
	next := "GET /next HTTP/1.1\r\nHost: aaa\r\n\r\n"

	s := fmt.Sprintf("POST /first HTTP/1.1\r\nHost: aaa\r\nContent-Type: multipart/form-data; boundary=foobar\r\nContent-Length: %d\r\n\r\n%s%s",
		len(body), body, next)

	br := bufio.NewReader(bytes.NewBufferString(s))

	var req Request
	if err := req.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The pre-parsed size includes the epilogue, even if a handler has
	// since changed the request headers.
	req.Header.SetContentLength(1)
	if f, err := req.MultipartFormWithLimit(len(body) - 1); f != nil || !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("oversized form = %v, %v; want nil, ErrBodyTooLarge", f, err)
	}
	if f, err := req.MultipartFormWithLimit(len(body)); err != nil || f == nil {
		t.Fatalf("form at limit = %v, %v; want a form", f, err)
	}
	req.RemoveMultipartFormFiles()

	var req2 Request
	if err := req2.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(req2.URI().Path()) != "/next" {
		t.Fatalf("unexpected path %q; expecting %q", req2.URI().Path(), "/next")
	}
}

// uncomparableReader is passed by value and holds a slice, so its dynamic type
// is not comparable and `reader == reader` panics at runtime.
type uncomparableReader struct {
	data []byte
	off  *int
}

func (r uncomparableReader) Read(p []byte) (int, error) {
	if *r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[*r.off:])
	*r.off += n
	return n, nil
}

func TestRequestMultipartFormUncomparableBodyStream(t *testing.T) {
	t.Parallel()

	// SetBodyStream accepts any io.Reader, so the drain must not compare the
	// stream against another reader value: an uncomparable dynamic type would
	// panic with "comparing uncomparable type".
	body := "--foobar\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nvalue\r\n--foobar--\r\n"

	var req Request
	req.Header.SetContentType("multipart/form-data; boundary=foobar")
	req.Header.SetContentLength(len(body))
	req.SetBodyStream(uncomparableReader{data: []byte(body), off: new(int)}, len(body))

	form, err := req.MultipartForm()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer req.RemoveMultipartFormFiles()

	if v := form.Value["key"]; len(v) != 1 || v[0] != "value" {
		t.Fatalf("unexpected form value %q; expecting %q", form.Value["key"], []string{"value"})
	}
}

func testRequestMultipartForm(t *testing.T, boundary string, formData []byte, partsCount int) []byte {
	s := fmt.Sprintf("POST / HTTP/1.1\r\nHost: aaa\r\nContent-Type: multipart/form-data; boundary=%s\r\nContent-Length: %d\r\n\r\n%s",
		boundary, len(formData), formData)

	var req Request

	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	if err := req.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	f, err := req.MultipartForm()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer req.RemoveMultipartFormFiles()

	if len(f.File) > 0 {
		t.Fatalf("unexpected files found in the multipart form: %d", len(f.File))
	}

	if len(f.Value) != partsCount {
		t.Fatalf("unexpected number of values found: %d. Expecting %d", len(f.Value), partsCount)
	}

	for k, vv := range f.Value {
		if len(vv) != 1 {
			t.Fatalf("unexpected number of values found for key=%q: %d. Expecting 1", k, len(vv))
		}
		if !strings.HasPrefix(k, "key_") {
			t.Fatalf("unexpected key prefix=%q. Expecting %q", k, "key_")
		}
		v := vv[0]
		if !strings.HasPrefix(v, "value_") {
			t.Fatalf("unexpected value prefix=%q. expecting %q", v, "value_")
		}
		if k[len("key_"):] != v[len("value_"):] {
			t.Fatalf("key and value suffixes don't match: %q vs %q", k, v)
		}
	}

	return req.Body()
}

func TestResponseReadLimitBody(t *testing.T) {
	t.Parallel()

	// response with content-length
	testResponseReadLimitBodySuccess(t, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\nContent-Length: 10\r\n\r\n9876543210", 10)
	testResponseReadLimitBodySuccess(t, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\nContent-Length: 10\r\n\r\n9876543210", 100)
	testResponseReadLimitBodyError(t, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\nContent-Length: 10\r\n\r\n9876543210", 9, ErrBodyTooLarge)

	// chunked response
	testResponseReadLimitBodySuccess(t, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\n\r\n", 9)
	testResponseReadLimitBodySuccess(t, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\nFoo: bar\r\n\r\n", 9)
	testResponseReadLimitBodySuccess(t, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\n\r\n", 100)
	testResponseReadLimitBodyError(t, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\n\r\n", 2, ErrBodyTooLarge)

	// identity response
	testResponseReadLimitBodySuccess(t, "HTTP/1.1 400 OK\r\nContent-Type: aa\r\n\r\n123456", 6)
	testResponseReadLimitBodySuccess(t, "HTTP/1.1 400 OK\r\nContent-Type: aa\r\n\r\n123456", 106)
	testResponseReadLimitBodyError(t, "HTTP/1.1 400 OK\r\nContent-Type: aa\r\n\r\n123456", 5, ErrBodyTooLarge)
}

func TestRequestReadLimitBody(t *testing.T) {
	t.Parallel()

	// request with content-length
	testRequestReadLimitBodySuccess(t, "POST /foo HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: 9\r\nContent-Type: aaa\r\n\r\n123456789", 9)
	testRequestReadLimitBodySuccess(t, "POST /foo HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: 9\r\nContent-Type: aaa\r\n\r\n123456789", 92)
	testRequestReadLimitBodyError(t, "POST /foo HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: 9\r\nContent-Type: aaa\r\n\r\n123456789", 5, ErrBodyTooLarge)

	// chunked request
	testRequestReadLimitBodySuccess(t, "POST /a HTTP/1.1\r\nHost: a.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\n\r\n", 9)
	testRequestReadLimitBodySuccess(t, "POST /a HTTP/1.1\nHost: a.com\nTransfer-Encoding: chunked\nContent-Type: aa\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\nFoo: bar\r\n\r\n", 9)
	testRequestReadLimitBodySuccess(t, "POST /a HTTP/1.1\r\nHost: a.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\n\r\n", 999)
	testRequestReadLimitBodyError(t, "POST /a HTTP/1.1\r\nHost: a.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\n\r\n", 8, ErrBodyTooLarge)

	// missing Host header is invalid in HTTP/1.1, but still allowed in HTTP/1.0
	testRequestReadLimitBodyError(t, "GET /foo HTTP/1.1\r\n\r\n", 0, errRequestHostRequired)
	testRequestReadLimitBodySuccess(t, "GET /foo HTTP/1.0\r\n\r\n", 0)
}

func TestRequestReadLimitBodyContentLengthAndTransferEncoding(t *testing.T) {
	t.Parallel()

	tests := []string{
		"POST /foo HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: 1\r\nTransfer-Encoding: chunked\r\n\r\n4\r\ntest\r\n0\r\n\r\nNEXT",
		"POST /foo HTTP/1.1\r\nHost: aaa.com\r\nTransfer-Encoding: chunked\r\nContent-Length: 1\r\n\r\n4\r\ntest\r\n0\r\n\r\nNEXT",
	}

	for _, s := range tests {
		var req Request
		br := bufio.NewReader(bytes.NewBufferString(s))
		if err := req.ReadLimitBody(br, 0); err != nil {
			t.Fatalf("unexpected error: %v. s=%q", err, s)
		}
		if body := string(req.Body()); body != "test" {
			t.Fatalf("unexpected body %q. Expecting %q. s=%q", body, "test", s)
		}
		if !req.Header.ConnectionClose() {
			t.Fatalf("expecting connection close. s=%q", s)
		}
		b, err := br.Peek(4)
		if err != nil {
			t.Fatalf("unexpected error reading remaining bytes: %v. s=%q", err, s)
		}
		if string(b) != "NEXT" {
			t.Fatalf("unexpected remaining bytes %q. Expecting %q. s=%q", b, "NEXT", s)
		}
	}

	testRequestReadLimitBodyError(t, "POST /foo HTTP/1.1\r\nHost: aaa.com\r\nContent-Length: 1nope\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", 0, ErrNonNumericChars)
	testRequestReadLimitBodyError(t, "POST /foo HTTP/1.1\r\nHost: aaa.com\r\nTransfer-Encoding: chunked\r\nContent-Length: 1nope\r\n\r\n0\r\n\r\n", 0, ErrNonNumericChars)
}

func TestRequestReadLimitBodyRejectWhitespaceBeforeColonFramingHeaders(t *testing.T) {
	t.Parallel()

	tests := []string{
		"POST /foo HTTP/1.1\r\nHost: a.com\r\nContent-Length : 4\r\n\r\ntestNEXT",
		"POST /foo HTTP/1.1\r\nHost: a.com\r\nTransfer-Encoding : chunked\r\n\r\n4\r\ntest\r\n0\r\n\r\n",
	}

	for _, s := range tests {
		var req Request
		br := bufio.NewReader(bytes.NewBufferString(s))
		if err := req.ReadLimitBody(br, 10); err == nil {
			t.Fatalf("expecting error for %q", s)
		}
		if body := req.Body(); len(body) != 0 {
			t.Fatalf("unexpected body %q for %q", body, s)
		}
	}
}

func testResponseReadLimitBodyError(t *testing.T, s string, maxBodySize int, expectedErr error) {
	var resp Response
	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	err := resp.ReadLimitBody(br, maxBodySize)
	if err == nil {
		t.Fatalf("expecting error. s=%q, maxBodySize=%d", s, maxBodySize)
	}
	if err != expectedErr {
		t.Fatalf("unexpected error: %v. Expecting %v. s=%q, maxBodySize=%d", err, expectedErr, s, maxBodySize)
	}
}

func testResponseReadLimitBodySuccess(t *testing.T, s string, maxBodySize int) {
	t.Helper()

	var resp Response
	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	if err := resp.ReadLimitBody(br, maxBodySize); err != nil {
		t.Fatalf("unexpected error: %v. s=%q, maxBodySize=%d", err, s, maxBodySize)
	}
}

func testRequestReadLimitBodyError(t *testing.T, s string, maxBodySize int, expectedErr error) {
	t.Helper()

	var req Request
	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	err := req.ReadLimitBody(br, maxBodySize)
	if err == nil {
		t.Fatalf("expecting error. s=%q, maxBodySize=%d", s, maxBodySize)
	}
	if !errors.Is(err, expectedErr) {
		t.Fatalf("unexpected error: %v. Expecting %v. s=%q, maxBodySize=%d", err, expectedErr, s, maxBodySize)
	}
}

func testRequestReadLimitBodySuccess(t *testing.T, s string, maxBodySize int) {
	t.Helper()

	var req Request
	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	if err := req.ReadLimitBody(br, maxBodySize); err != nil {
		t.Fatalf("unexpected error: %v. s=%q, maxBodySize=%d", err, s, maxBodySize)
	}
}

func TestRequestString(t *testing.T) {
	t.Parallel()

	var r Request
	r.SetRequestURI("http://foobar.com/aaa")
	s := r.String()
	expectedS := "GET /aaa HTTP/1.1\r\nHost: foobar.com\r\n\r\n"
	if s != expectedS {
		t.Fatalf("unexpected request: %q. Expecting %q", s, expectedS)
	}
}

func TestRequestBodyWriter(t *testing.T) {
	var r Request
	w := r.BodyWriter()
	for i := range 10 {
		fmt.Fprintf(w, "%d", i)
	}
	if string(r.Body()) != "0123456789" {
		t.Fatalf("unexpected body %q. Expecting %q", r.Body(), "0123456789")
	}
}

func TestResponseBodyWriter(t *testing.T) {
	t.Parallel()

	var r Response
	w := r.BodyWriter()
	for i := range 10 {
		fmt.Fprintf(w, "%d", i)
	}
	if string(r.Body()) != "0123456789" {
		t.Fatalf("unexpected body %q. Expecting %q", r.Body(), "0123456789")
	}
}

func TestRequestWriteRequestURINoHost(t *testing.T) {
	t.Parallel()

	var req Request
	req.Header.SetRequestURI("http://google.com/foo/bar?baz=aaa")
	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := req.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req1 Request
	br := bufio.NewReader(&w)
	if err := req1.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(req1.Header.Host()) != "google.com" {
		t.Fatalf("unexpected host: %q. Expecting %q", req1.Header.Host(), "google.com")
	}
	if string(req.Header.RequestURI()) != "/foo/bar?baz=aaa" {
		t.Fatalf("unexpected requestURI: %q. Expecting %q", req.Header.RequestURI(), "/foo/bar?baz=aaa")
	}

	// verify that Request.Write returns error on non-absolute RequestURI
	req.Reset()
	req.Header.SetRequestURI("/foo/bar")
	w.Reset()
	bw.Reset(&w)
	if err := req.Write(bw); err == nil {
		t.Fatalf("expecting error")
	}
}

func TestRequestWriteAfterInvalidHost(t *testing.T) {
	t.Parallel()

	const target = "/public/page?id=1"
	var req Request
	req.Header.SetHost("shop.example:x")
	req.SetRequestURI(target)
	req.URI()

	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	if err := req.Write(bw); err == nil {
		t.Error("expected invalid host error")
	}
	if bw.Buffered() != 0 || buf.Len() != 0 {
		t.Error("wrote part of an invalid request")
	}
	if got := string(req.RequestURI()); got != target {
		t.Fatalf("request target changed to %q", got)
	}

	// A copy of the uri is as unusable in another request.
	var dst Request
	dst.SetURI(req.URI())
	if err := dst.Write(bw); err == nil || bw.Buffered() != 0 {
		t.Errorf("expected invalid host error after SetURI, got %v", err)
	}

	// The rest of the uri was parsed, so replacing the host is enough.
	const want = "GET " + target + " HTTP/1.1\r\nHost: shop.example\r\n\r\n"
	req.URI().SetHost("shop.example")
	if err := req.Write(bw); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if buf.String() != want {
		t.Fatalf("wrote %q, want %q", buf.String(), want)
	}

	// A request target that can't be parsed has to be replaced as a whole.
	req.Reset()
	buf.Reset()
	req.Header.SetHost("shop.example")
	req.SetRequestURI("/public/\x00")
	req.URI().SetHost("shop.example")
	if err := req.Write(bw); err == nil {
		t.Error("expected invalid uri error after SetHost")
	}
	if err := req.URI().Parse(nil, []byte("http://shop.example:x"+target)); err == nil {
		t.Error("expected invalid host error from Parse")
	}
	if err := req.Write(bw); err == nil {
		t.Error("expected invalid host error after a failed Parse")
	}
	if err := req.URI().Parse(nil, []byte("http://shop.example"+target)); err != nil {
		t.Fatal(err)
	}
	if err := req.Write(bw); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if buf.String() != want {
		t.Fatalf("wrote %q, want %q", buf.String(), want)
	}
}

func TestRequestWriteEmptyPathWithQuery(t *testing.T) {
	t.Parallel()

	var req Request
	req.SetRequestURI("http://example.com?foo=bar")
	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := req.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	firstLine, _, _ := strings.Cut(w.String(), "\r\n")
	if firstLine != "GET /?foo=bar HTTP/1.1" {
		t.Fatalf("unexpected request line %q. Expecting %q", firstLine, "GET /?foo=bar HTTP/1.1")
	}

	req.Reset()
	req.SetRequestURI("http://example.com?foo=bar")
	req.URI().DisablePathNormalizing = true
	w.Reset()
	bw.Reset(&w)
	if err := req.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	firstLine, _, _ = strings.Cut(w.String(), "\r\n")
	if firstLine != "GET /?foo=bar HTTP/1.1" {
		t.Fatalf("unexpected request line with DisablePathNormalizing %q. Expecting %q", firstLine, "GET /?foo=bar HTTP/1.1")
	}
}

func TestRequestWriteURLAuthKeepsAuthorization(t *testing.T) {
	t.Parallel()

	peekAll := func(h *RequestHeader) []string {
		all := h.PeekAll(HeaderAuthorization)
		values := make([]string, 0, len(all))
		for _, v := range all {
			values = append(values, string(v))
		}
		return values
	}
	for _, tc := range []struct{ auth, expected []string }{
		{[]string{""}, []string{"Basic dXNlcjpwYXNz"}},
		{[]string{"Bearer token"}, []string{"Bearer token"}},
		{[]string{"Basic b3RoZXI6c2VjcmV0"}, []string{"Basic b3RoZXI6c2VjcmV0"}},
		// Like net/http, the credentials replace every field when the first
		// one is empty.
		{[]string{"", "Bearer token"}, []string{"Basic dXNlcjpwYXNz"}},
		{[]string{"Bearer token", ""}, []string{"Bearer token", ""}},
	} {
		auth, expected := tc.auth, tc.expected
		var req Request
		req.SetRequestURI("http://user:pass@example.com/foo")
		for _, v := range auth {
			req.Header.Add(HeaderAuthorization, v)
		}
		var w bytes.Buffer
		bw := bufio.NewWriter(&w)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got := peekAll(&req.Header); !reflect.DeepEqual(got, auth) {
			t.Fatalf("Write changed Authorization from %q to %q", auth, got)
		}

		var req1 Request
		if err := req1.Read(bufio.NewReader(&w)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := peekAll(&req1.Header); !reflect.DeepEqual(got, expected) {
			t.Fatalf("unexpected %q header %q with %q set. Expecting %q", HeaderAuthorization, got, auth, expected)
		}
	}
}

// With header name normalization disabled an Authorization field keeps the
// case its caller gave it, and is the request's Authorization all the same:
// the URL's credentials don't add a second field next to it.
func TestRequestWriteURLAuthWithoutNormalizing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		fields [][2]string
		want   []string
	}{
		{"a field of another case", [][2]string{{"authorization", "Bearer token"}}, []string{"authorization: Bearer token"}},
		{"an empty field of another case", [][2]string{{"authorization", ""}}, []string{"authorization: Basic dXNlcjpwYXNz"}},
		{
			"an empty field, then one of another case",
			[][2]string{{"AUTHORIZATION", ""}, {"authorization", "Bearer token"}},
			[]string{"AUTHORIZATION: Basic dXNlcjpwYXNz"},
		},
		{
			"a field, then one of another case",
			[][2]string{{"authorization", "Bearer one"}, {"AUTHORIZATION", "Bearer two"}},
			[]string{"authorization: Bearer one", "AUTHORIZATION: Bearer two"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			req.Header.DisableNormalizing()
			req.SetRequestURI("http://user:pass@example.com/foo")
			for _, field := range tc.fields {
				req.Header.Add(field[0], field[1])
			}
			// The credentials are in the header for the write alone: it has
			// the caller's fields again afterwards, and is written the same
			// a second time.
			for range 2 {
				var w bytes.Buffer
				bw := bufio.NewWriter(&w)
				if err := req.Write(bw); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if err := bw.Flush(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var got []string
				for line := range strings.SplitSeq(w.String(), "\r\n") {
					if name, _, ok := strings.Cut(line, ":"); ok && strings.EqualFold(name, HeaderAuthorization) {
						got = append(got, line)
					}
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("the request was written with %q, want %q", got, tc.want)
				}
				var kept [][2]string
				for name, value := range req.Header.All() {
					if strings.EqualFold(string(name), HeaderAuthorization) {
						kept = append(kept, [2]string{string(name), string(value)})
					}
				}
				if !reflect.DeepEqual(kept, tc.fields) {
					t.Fatalf("the header has %q after the write, want %q", kept, tc.fields)
				}
			}
		})
	}
}

func TestRequestWriteConnectTargetAfterURIAccess(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"example.com:443", "[::1]:443", "//example.com:443", "/tunnel"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()

			var req Request
			s := "CONNECT " + target + " HTTP/1.1\r\nHost: example.com:443\r\n\r\n"
			if err := req.Read(bufio.NewReader(strings.NewReader(s))); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Accessing the URI makes Write rebuild the target from the
			// parsed URI, which must keep the CONNECT target as it is, also
			// when path normalization is enabled, as HostClient leaves it.
			req.URI().DisablePathNormalizing = false
			if got := string(req.RequestURI()); got != target {
				t.Fatalf("unexpected request uri %q. Expecting %q", got, target)
			}

			var w bytes.Buffer
			bw := bufio.NewWriter(&w)
			if err := req.Write(bw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			firstLine, _, _ := strings.Cut(w.String(), "\r\n")
			if want := "CONNECT " + target + " HTTP/1.1"; firstLine != want {
				t.Fatalf("unexpected request line %q. Expecting %q", firstLine, want)
			}
		})
	}
}

func TestRequestWriteOptionsAsteriskMatchesNetHTTP(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"*", "/", "/foo?bar=baz"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()

			s := "OPTIONS " + target + " HTTP/1.1\r\nHost: example.com\r\n\r\n"

			hreq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(s)))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var hw bytes.Buffer
			if err := hreq.Write(&hw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want, _, _ := strings.Cut(hw.String(), "\r\n")

			var req Request
			if err := req.Read(bufio.NewReader(strings.NewReader(s))); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Accessing the URI makes RequestURI and Write rebuild the
			// target from the parsed URI, as a proxy calling ctx.Path()
			// before forwarding the request does.
			// Write goes first, since RequestURI stores the rebuilt target
			// in the header and Write would then just send it.
			req.URI()
			var w bytes.Buffer
			bw := bufio.NewWriter(&w)
			if err := req.Write(bw); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got, _, _ := strings.Cut(w.String(), "\r\n"); got != want {
				t.Fatalf("unexpected request line %q. net/http writes %q", got, want)
			}

			if got := string(req.RequestURI()); got != hreq.RequestURI {
				t.Fatalf("unexpected request uri %q. net/http has %q", got, hreq.RequestURI)
			}
		})
	}
}

func TestRequestWriteOptionsAsteriskWithQuery(t *testing.T) {
	t.Parallel()

	var req Request
	s := "OPTIONS * HTTP/1.1\r\nHost: example.com\r\n\r\n"
	if err := req.Read(bufio.NewReader(strings.NewReader(s))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// "*?x=1" isn't a valid request target, so once a query is added the
	// path goes through normalization like any other.
	req.URI().QueryArgs().Set("x", "1")
	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := req.Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	firstLine, _, _ := strings.Cut(w.String(), "\r\n")
	if want := "OPTIONS /%2A?x=1 HTTP/1.1"; firstLine != want {
		t.Fatalf("unexpected request line %q. Expecting %q", firstLine, want)
	}
	if got, want := string(req.RequestURI()), "/%2A?x=1"; got != want {
		t.Fatalf("unexpected request uri %q. Expecting %q", got, want)
	}

	if _, err := http.ReadRequest(bufio.NewReader(strings.NewReader(w.String()))); err != nil {
		t.Fatalf("net/http can't read the written request: %v", err)
	}
	var req1 Request
	if err := req1.Read(bufio.NewReader(strings.NewReader(w.String()))); err != nil {
		t.Fatalf("can't read the written request: %v", err)
	}
}

func TestSetRequestBodyStreamFixedSize(t *testing.T) {
	t.Parallel()

	testSetRequestBodyStream(t, "a")
	testSetRequestBodyStream(t, string(createFixedBody(4097)))
	testSetRequestBodyStream(t, string(createFixedBody(100500)))
}

func TestSetResponseBodyStreamFixedSize(t *testing.T) {
	t.Parallel()

	testSetResponseBodyStream(t, "a")
	testSetResponseBodyStream(t, string(createFixedBody(4097)))
	testSetResponseBodyStream(t, string(createFixedBody(100500)))
}

func TestResponseSendFileGrownFile(t *testing.T) {
	t.Parallel()

	for _, size := range []int{100, 2 * maxSmallFileSize} {
		body := createFixedBody(size)
		filePath := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(filePath, body, 0o600); err != nil {
			t.Fatal(err)
		}

		var resp Response
		if err := resp.SendFile(filePath); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// The file grows after SendFile took its size for Content-Length.
		f, err := os.OpenFile(filePath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi"); err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}

		var w bytes.Buffer
		bw := bufio.NewWriter(&w)
		if err = resp.Write(bw); err != nil {
			t.Fatalf("unexpected error when writing response: %v. size=%d", err, size)
		}
		if err = bw.Flush(); err != nil {
			t.Fatalf("unexpected error when flushing response: %v. size=%d", err, size)
		}

		_, written, _ := bytes.Cut(w.Bytes(), []byte("\r\n\r\n"))
		if resp.Header.ContentLength() != size || !bytes.Equal(written, body) {
			t.Fatalf("wrote a body of %d bytes with Content-Length %d. Expecting %d bytes",
				len(written), resp.Header.ContentLength(), size)
		}
	}
}

func TestSetRequestBodyStreamChunked(t *testing.T) {
	t.Parallel()

	testSetRequestBodyStreamChunked(t, "", map[string]string{"Foo": "bar"})

	body := "foobar baz aaa bbb ccc"
	testSetRequestBodyStreamChunked(t, body, nil)

	body = string(createFixedBody(10001))
	testSetRequestBodyStreamChunked(t, body, map[string]string{"Foo": "test", "Bar": "test"})
}

func TestSetResponseBodyStreamChunked(t *testing.T) {
	t.Parallel()

	testSetResponseBodyStreamChunked(t, "", map[string]string{"Foo": "bar"})

	body := "foobar baz aaa bbb ccc"
	testSetResponseBodyStreamChunked(t, body, nil)

	body = string(createFixedBody(10001))
	testSetResponseBodyStreamChunked(t, body, map[string]string{"Foo": "test", "Bar": "test"})
}

func testSetRequestBodyStream(t *testing.T, body string) {
	var req Request
	req.Header.SetHost("foobar.com")
	req.Header.SetMethod(MethodPost)

	bodySize := len(body)
	if req.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	req.SetBodyStream(bytes.NewBufferString(body), bodySize)
	if !req.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}

	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := req.Write(bw); err != nil {
		t.Fatalf("unexpected error when writing request: %v. body=%q", err, body)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error when flushing request: %v. body=%q", err, body)
	}

	var req1 Request
	br := bufio.NewReader(&w)
	if err := req1.Read(br); err != nil {
		t.Fatalf("unexpected error when reading request: %v. body=%q", err, body)
	}
	if string(req1.Body()) != body {
		t.Fatalf("unexpected body %q. Expecting %q", req1.Body(), body)
	}
}

func testSetRequestBodyStreamChunked(t *testing.T, body string, trailer map[string]string) {
	var req Request
	req.Header.SetHost("foobar.com")
	req.Header.SetMethod(MethodPost)

	if req.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	req.SetBodyStream(bytes.NewBufferString(body), -1)
	if !req.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}

	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	for k := range trailer {
		err := req.Header.AddTrailer(k)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if err := req.Write(bw); err != nil {
		t.Fatalf("unexpected error when writing request: %v. body=%q", err, body)
	}
	for k, v := range trailer {
		req.Header.Set(k, v)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error when flushing request: %v. body=%q", err, body)
	}

	var req1 Request
	br := bufio.NewReader(&w)
	if err := req1.Read(br); err != nil {
		t.Fatalf("unexpected error when reading request: %v. body=%q", err, body)
	}
	if string(req1.Body()) != body {
		t.Fatalf("unexpected body %q. Expecting %q", req1.Body(), body)
	}
	for k, v := range trailer {
		r := req.Header.PeekTrailer(k)
		if string(r) != v {
			t.Fatalf("unexpected trailer %q. Expecting %q. Got %q", k, v, r)
		}
	}
}

func testSetResponseBodyStream(t *testing.T, body string) {
	var resp Response
	bodySize := len(body)
	if resp.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	resp.SetBodyStream(bytes.NewBufferString(body), bodySize)
	if !resp.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}

	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := resp.Write(bw); err != nil {
		t.Fatalf("unexpected error when writing response: %v. body=%q", err, body)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error when flushing response: %v. body=%q", err, body)
	}

	var resp1 Response
	br := bufio.NewReader(&w)
	if err := resp1.Read(br); err != nil {
		t.Fatalf("unexpected error when reading response: %v. body=%q", err, body)
	}
	if string(resp1.Body()) != body {
		t.Fatalf("unexpected body %q. Expecting %q", resp1.Body(), body)
	}
}

func testSetResponseBodyStreamChunked(t *testing.T, body string, trailer map[string]string) {
	var resp Response
	if resp.IsBodyStream() {
		t.Fatalf("IsBodyStream must return false")
	}
	resp.SetBodyStream(bytes.NewBufferString(body), -1)
	if !resp.IsBodyStream() {
		t.Fatalf("IsBodyStream must return true")
	}

	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	for k := range trailer {
		err := resp.Header.AddTrailer(k)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if err := resp.Write(bw); err != nil {
		t.Fatalf("unexpected error when writing response: %v. body=%q", err, body)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error when flushing response: %v. body=%q", err, body)
	}
	for k, v := range trailer {
		resp.Header.Set(k, v)
	}

	var resp1 Response
	br := bufio.NewReader(&w)
	if err := resp1.Read(br); err != nil {
		t.Fatalf("unexpected error when reading response: %v. body=%q", err, body)
	}
	if string(resp1.Body()) != body {
		t.Fatalf("unexpected body %q. Expecting %q", resp1.Body(), body)
	}
	for k, v := range trailer {
		r := resp.Header.Peek(k)
		if string(r) != v {
			t.Fatalf("unexpected trailer %q. Expecting %q. Got %q", k, v, r)
		}
	}
}

func TestRequestReadChunked(t *testing.T) {
	t.Parallel()

	var req Request

	s := "POST /foo HTTP/1.1\r\nHost: google.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa/bb\r\nTrailer: Trail\r\n\r\n3\r\nabc\r\n5\r\n12345\r\n0\r\nTrail: test\r\n\r\n"
	r := bytes.NewBufferString(s)
	rb := bufio.NewReader(r)
	err := req.Read(rb)
	if err != nil {
		t.Fatalf("Unexpected error when reading chunked request: %v", err)
	}
	expectedBody := "abc12345"
	if string(req.Body()) != expectedBody {
		t.Fatalf("Unexpected body %q. Expected %q", req.Body(), expectedBody)
	}
	verifyRequestHeader(t, &req.Header, -1, "/foo", "google.com", "", "aa/bb")
	verifyTrailer(t, &req.Header, map[string]string{"Trail": "test"})
}

func TestRequestWriteChunkedKeepsRepeatedHeaderOrder(t *testing.T) {
	t.Parallel()

	const raw = "POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n" +
		"X-Tenant: public\r\nX-Tenant: internal\r\n\r\n3\r\nabc\r\n0\r\n\r\n"
	var req Request
	if err := req.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		t.Fatal(err)
	}
	if got := string(req.Header.Peek("X-Tenant")); got != "public" {
		t.Fatalf("X-Tenant before forwarding = %q", got)
	}
	var wire bytes.Buffer
	if _, err := req.WriteTo(&wire); err != nil {
		t.Fatal(err)
	}
	forwarded, err := http.ReadRequest(bufio.NewReader(&wire))
	if err != nil {
		t.Fatal(err)
	}
	defer forwarded.Body.Close()
	if got := forwarded.Header.Values("X-Tenant"); !reflect.DeepEqual(got, []string{"public", "internal"}) {
		t.Fatalf("forwarded X-Tenant = %q", got)
	}
}

func TestRequestChunkedEmpty(t *testing.T) {
	t.Parallel()

	var req Request

	s := "POST /foo HTTP/1.1\r\nHost: google.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa/bb\r\n\r\n0\r\n\r\n"
	r := bytes.NewBufferString(s)
	rb := bufio.NewReader(r)
	err := req.Read(rb)
	if err != nil {
		t.Fatalf("Unexpected error when reading chunked request: %v", err)
	}
	expectedBody := ""
	if string(req.Body()) != expectedBody {
		t.Fatalf("Unexpected body %q. Expected %q", req.Body(), expectedBody)
	}
	expectRequestHeaderGet(t, &req.Header, HeaderTransferEncoding, "")
}

// See: https://github.com/erikdubbelboer/fasthttp/issues/34
func TestRequestChunkedWhitespace(t *testing.T) {
	t.Parallel()

	var req Request

	s := "POST /foo HTTP/1.1\r\nHost: google.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa/bb\r\n\r\n3  \r\nabc\r\n0\r\n\r\n"
	r := bytes.NewBufferString(s)
	rb := bufio.NewReader(r)
	err := req.Read(rb)
	if err != nil {
		t.Fatalf("unexpected error when reading chunked request: %v", err)
	}
	expectedBody := "abc"
	if string(req.Body()) != expectedBody {
		t.Fatalf("unexpected body %q. Expected %q", req.Body(), expectedBody)
	}
}

func TestParseChunkSize(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		line string
		size int
	}{
		{
			name: "without extension",
			line: "3\r\n",
			size: 3,
		},
		{
			name: "with extension",
			line: "3;ext\r\n",
			size: 3,
		},
		{
			name: "trailing space",
			line: "3 \r\n",
			size: 3,
		},
		{
			name: "trailing tab",
			line: "3\t\r\n",
			size: 3,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			rb := bufio.NewReader(bytes.NewBufferString(test.line))
			size, err := parseChunkSize(rb, new(int))
			if err != nil {
				t.Fatalf("unexpected error when reading chunk size %q: %v", test.line, err)
			}
			if size != test.size {
				t.Fatalf("unexpected chunk size %d. Expected %d", size, test.size)
			}
		})
	}
}

func TestChunkExtensionLimits(t *testing.T) {
	t.Parallel()

	ext := strings.Repeat("a", 1024)
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			chunks  string
			wantErr bool
		}{
			{"long whitespace", "1" + strings.Repeat(" ", 32*1024) + "\r\nx\r\n", true},
			{"many extensions", strings.Repeat("1;"+ext+"\r\nx\r\n", 32), true},
			{"proportional extensions", strings.Repeat("200;"+ext+"\r\n"+strings.Repeat("x", 512)+"\r\n", 32), false},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				wire := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + tc.chunks + "0\r\n\r\n"
				resp := Response{StreamBody: stream}
				err := resp.Read(bufio.NewReader(strings.NewReader(wire)))
				if err == nil && stream {
					_, err = io.Copy(io.Discard, resp.BodyStream())
					_ = resp.CloseBodyStream()
				}
				if tc.wantErr {
					if !errors.As(err, new(ErrBrokenChunk)) {
						t.Fatalf("got %v, want ErrBrokenChunk", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestParseChunkSizeWhitespaceError(t *testing.T) {
	t.Parallel()

	for _, test := range []string{
		"3 ;ext\r\n",
		"3\t;ext\r\n",
	} {
		t.Run(fmt.Sprintf("%q", test), func(t *testing.T) {
			t.Parallel()

			rb := bufio.NewReader(bytes.NewBufferString(test))
			if _, err := parseChunkSize(rb, new(int)); err == nil {
				t.Fatalf("expecting error when reading chunk size %q", test)
			}
		})
	}
}

func TestResponseReadWithoutBody(t *testing.T) {
	t.Parallel()

	var resp Response

	testResponseReadWithoutBody(t, &resp, "HTTP/1.1 304 Not Modified\r\nContent-Type: aa\r\nContent-Length: 1235\r\n\r\n", false,
		304, 1235, "aa")

	testResponseReadWithoutBody(t, &resp, "HTTP/1.1 204 Foo Bar\r\nContent-Type: aab\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", false,
		204, -1, "aab")

	testResponseReadWithoutBody(t, &resp, "HTTP/1.1 123 AAA\r\nContent-Type: xxx\r\n\r\nHTTP/1.1 250 BBB\r\nContent-Type: yyy\r\nContent-Length: 0\r\n\r\n", false,
		250, 0, "yyy")

	testResponseReadWithoutBody(t, &resp, "HTTP/1.1 200 OK\r\nContent-Type: text/xml\r\nContent-Length: 123\r\n\r\nfoobar\r\n", true,
		200, 123, "text/xml")

	// '100 Continue' must be skipped.
	testResponseReadWithoutBody(t, &resp, "HTTP/1.1 100 Continue\r\nFoo-bar: baz\r\n\r\nHTTP/1.1 329 aaa\r\nContent-Type: qwe\r\nContent-Length: 894\r\n\r\n", true,
		329, 894, "qwe")
}

func TestResponseReadSwitchingProtocolsIsTerminal(t *testing.T) {
	t.Parallel()

	r := bufio.NewReader(strings.NewReader(
		"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\nUPGRADE-DATA",
	))
	var resp Response
	if err := resp.Read(r); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode() != StatusSwitchingProtocols {
		t.Fatalf("unexpected status code %d; want %d", resp.StatusCode(), StatusSwitchingProtocols)
	}
	remaining, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read upgrade data: %v", err)
	}
	if string(remaining) != "UPGRADE-DATA" {
		t.Fatalf("unexpected upgrade data %q", remaining)
	}
}

func TestResponseReadLimitsInterimResponses(t *testing.T) {
	t.Parallel()

	var s strings.Builder
	for range maxInterimResponses + 1 {
		s.WriteString("HTTP/1.1 103 Early Hints\r\n\r\n")
	}
	s.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")

	var resp Response
	err := resp.Read(bufio.NewReader(strings.NewReader(s.String())))
	if !errors.Is(err, errTooManyInterimResponses) {
		t.Fatalf("unexpected error %v; want %v", err, errTooManyInterimResponses)
	}
}

func testResponseReadWithoutBody(t *testing.T, resp *Response, s string, skipBody bool,
	expectedStatusCode, expectedContentLength int, expectedContentType string,
) {
	t.Helper()

	r := bytes.NewBufferString(s)
	rb := bufio.NewReader(r)
	resp.SkipBody = skipBody
	err := resp.Read(rb)
	if err != nil {
		t.Fatalf("Unexpected error when reading response without body: %v. response=%q", err, s)
	}
	if len(resp.Body()) != 0 {
		t.Fatalf("Unexpected response body %q. Expected %q. response=%q", resp.Body(), "", s)
	}
	verifyResponseHeader(t, &resp.Header, expectedStatusCode, expectedContentLength, expectedContentType, "")

	// verify that ordinal response is read after null-body response
	resp.SkipBody = false
	testResponseReadSuccess(t, resp, "HTTP/1.1 300 OK\r\nContent-Length: 5\r\nContent-Type: bar\r\n\r\n56789aaa",
		300, 5, "bar", "56789", nil)
}

func TestRequestSuccess(t *testing.T) {
	t.Parallel()

	// empty method, user-agent and body
	testRequestSuccess(t, "", "/foo/bar", "google.com", "", "", MethodGet)

	// non-empty user-agent
	testRequestSuccess(t, MethodGet, "/foo/bar", "google.com", "MSIE", "", MethodGet)

	// non-empty method
	testRequestSuccess(t, MethodHead, "/aaa", "fobar", "", "", MethodHead)

	// POST method with body
	testRequestSuccess(t, MethodPost, "/bbb", "aaa.com", "Chrome aaa", "post body", MethodPost)

	// PUT method with body
	testRequestSuccess(t, MethodPut, "/aa/bb", "a.com", "ome aaa", "put body", MethodPut)

	// only host is set
	testRequestSuccess(t, "", "", "gooble.com", "", "", MethodGet)

	// get with body
	testRequestSuccess(t, MethodGet, "/foo/bar", "aaa.com", "", "foobar", MethodGet)
}

func TestResponseSuccess(t *testing.T) {
	t.Parallel()

	// 200 response
	testResponseSuccess(t, 200, "test/plain", "server", "foobar",
		200, "test/plain", "server")

	// response with missing statusCode
	testResponseSuccess(t, 0, "text/plain", "server", "foobar",
		200, "text/plain", "server")

	// response with missing server
	testResponseSuccess(t, 500, "aaa", "", "aaadfsd",
		500, "aaa", "")

	// empty body
	testResponseSuccess(t, 200, "bbb", "qwer", "",
		200, "bbb", "qwer")

	// missing content-type
	testResponseSuccess(t, 200, "", "asdfsd", "asdf",
		200, string(defaultContentType), "asdfsd")
}

func testResponseSuccess(t *testing.T, statusCode int, contentType, serverName, body string,
	expectedStatusCode int, expectedContentType, expectedServerName string,
) {
	var resp Response
	resp.SetStatusCode(statusCode)
	resp.Header.Set("Content-Type", contentType)
	resp.Header.Set("Server", serverName)
	resp.SetBody([]byte(body))

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	err := resp.Write(bw)
	if err != nil {
		t.Fatalf("Unexpected error when calling Response.Write(): %v", err)
	}
	if err = bw.Flush(); err != nil {
		t.Fatalf("Unexpected error when flushing bufio.Writer: %v", err)
	}

	var resp1 Response
	br := bufio.NewReader(w)
	if err = resp1.Read(br); err != nil {
		t.Fatalf("Unexpected error when calling Response.Read(): %v", err)
	}
	if resp1.StatusCode() != expectedStatusCode {
		t.Fatalf("Unexpected status code: %d. Expected %d", resp1.StatusCode(), expectedStatusCode)
	}
	if resp1.Header.ContentLength() != len(body) {
		t.Fatalf("Unexpected content-length: %d. Expected %d", resp1.Header.ContentLength(), len(body))
	}
	if string(resp1.Header.Peek(HeaderContentType)) != expectedContentType {
		t.Fatalf("Unexpected content-type: %q. Expected %q", resp1.Header.Peek(HeaderContentType), expectedContentType)
	}
	if string(resp1.Header.Peek(HeaderServer)) != expectedServerName {
		t.Fatalf("Unexpected server: %q. Expected %q", resp1.Header.Peek(HeaderServer), expectedServerName)
	}
	if !bytes.Equal(resp1.Body(), []byte(body)) {
		t.Fatalf("Unexpected body: %q. Expected %q", resp1.Body(), body)
	}
}

func TestRequestWriteError(t *testing.T) {
	t.Parallel()

	// no host
	testRequestWriteError(t, "", "/foo/bar", "", "", "")
}

func testRequestWriteError(t *testing.T, method, requestURI, host, userAgent, body string) {
	var req Request

	req.Header.SetMethod(method)
	req.Header.SetRequestURI(requestURI)
	req.Header.Set(HeaderHost, host)
	req.Header.Set(HeaderUserAgent, userAgent)
	req.SetBody([]byte(body))

	w := &bytebufferpool.ByteBuffer{}
	bw := bufio.NewWriter(w)
	err := req.Write(bw)
	if err == nil {
		t.Fatalf("Expecting error when writing request=%#v", &req)
	}
}

func testRequestSuccess(t *testing.T, method, requestURI, host, userAgent, body, expectedMethod string) {
	var req Request

	req.Header.SetMethod(method)
	req.Header.SetRequestURI(requestURI)
	req.Header.Set(HeaderHost, host)
	req.Header.Set(HeaderUserAgent, userAgent)
	req.SetBody([]byte(body))

	contentType := "foobar"
	if method == MethodPost {
		req.Header.Set(HeaderContentType, contentType)
	}

	w := &bytes.Buffer{}
	bw := bufio.NewWriter(w)
	err := req.Write(bw)
	if err != nil {
		t.Fatalf("Unexpected error when calling Request.Write(): %v", err)
	}
	if err = bw.Flush(); err != nil {
		t.Fatalf("Unexpected error when flushing bufio.Writer: %v", err)
	}

	var req1 Request
	br := bufio.NewReader(w)
	if err = req1.Read(br); err != nil {
		t.Fatalf("Unexpected error when calling Request.Read(): %v", err)
	}
	if string(req1.Header.Method()) != expectedMethod {
		t.Fatalf("Unexpected method: %q. Expected %q", req1.Header.Method(), expectedMethod)
	}
	if requestURI == "" {
		requestURI = "/"
	}
	if string(req1.Header.RequestURI()) != requestURI {
		t.Fatalf("Unexpected RequestURI: %q. Expected %q", req1.Header.RequestURI(), requestURI)
	}
	if string(req1.Header.Peek(HeaderHost)) != host {
		t.Fatalf("Unexpected host: %q. Expected %q", req1.Header.Peek(HeaderHost), host)
	}
	if string(req1.Header.Peek(HeaderUserAgent)) != userAgent {
		t.Fatalf("Unexpected user-agent: %q. Expected %q", req1.Header.Peek(HeaderUserAgent), userAgent)
	}
	if !bytes.Equal(req1.Body(), []byte(body)) {
		t.Fatalf("Unexpected body: %q. Expected %q", req1.Body(), body)
	}

	if method == MethodPost && string(req1.Header.Peek(HeaderContentType)) != contentType {
		t.Fatalf("Unexpected content-type: %q. Expected %q", req1.Header.Peek(HeaderContentType), contentType)
	}
}

func TestResponseReadSuccess(t *testing.T) {
	t.Parallel()

	resp := &Response{}

	// usual response
	testResponseReadSuccess(t, resp, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\nContent-Type: foo/bar\r\n\r\n0123456789",
		200, 10, "foo/bar", "0123456789", nil)

	// zero response
	testResponseReadSuccess(t, resp, "HTTP/1.1 500 OK\r\nContent-Length: 0\r\nContent-Type: foo/bar\r\n\r\n",
		500, 0, "foo/bar", "", nil)

	// response with trailer
	testResponseReadSuccess(t, resp, "HTTP/1.1 300 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: bar\r\n\r\n5\r\n56789\r\n0\r\nfoo: bar\r\n\r\n",
		300, -1, "bar", "56789", map[string]string{"Foo": "bar"})

	// response with trailer disableNormalizing
	resp.Header.DisableNormalizing()
	testResponseReadSuccess(t, resp, "HTTP/1.1 300 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: bar\r\n\r\n5\r\n56789\r\n0\r\nfoo: bar\r\n\r\n",
		300, -1, "bar", "56789", map[string]string{"foo": "bar"})

	// no content-length ('identity' transfer-encoding)
	testResponseReadSuccess(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: foobar\r\n\r\nzxxxx",
		200, 5, "foobar", "zxxxx", nil)

	// explicitly stated 'Transfer-Encoding: identity'
	testResponseReadSuccess(t, resp, "HTTP/1.1 234 ss\r\nContent-Type: xxx\r\n\r\nxag",
		234, 3, "xxx", "xag", nil)

	// big 'identity' response
	body := string(createFixedBody(100500))
	testResponseReadSuccess(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: aa\r\n\r\n"+body,
		200, 100500, "aa", body, nil)

	// chunked response
	testResponseReadSuccess(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nqwer\r\n2\r\nty\r\n0\r\nFoo2: bar2\r\n\r\n",
		200, -1, "text/html", "qwerty", map[string]string{"Foo2": "bar2"})

	// chunked response with content-length
	testResponseReadSuccess(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: foo/bar\r\nContent-Length: 123\r\nTransfer-Encoding: chunked\r\n\r\n4\r\ntest\r\n0\r\nFoo4:bar4\r\n\r\n",
		200, -1, "foo/bar", "test", map[string]string{"Foo4": "bar4"})

	// chunked response with empty body
	testResponseReadSuccess(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nTransfer-Encoding: chunked\r\n\r\n0\r\nFoo5: bar5\r\n\r\n",
		200, -1, "text/html", "", map[string]string{"Foo5": "bar5"})

	// chunked response with chunk extension
	testResponseReadSuccess(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nTransfer-Encoding: chunked\r\n\r\n3;ext\r\naaa\r\n0\r\nFoo6: bar6\r\n\r\n",
		200, -1, "text/html", "aaa", map[string]string{"Foo6": "bar6"})
}

func TestResponseReadUnsupportedTransferEncoding(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		response string
	}{
		{
			name:     "deflate",
			response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: deflate\r\nContent-Length: 5\r\n\r\nABCDE",
		},
		{
			name:     "identity",
			response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: identity\r\nContent-Length: 5\r\n\r\nABCDE",
		},
		{
			name:     "compound",
			response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked, gzip\r\n\r\n0\r\n\r\n",
		},
		{
			name:     "duplicate",
			response: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp Response
			if err := resp.Read(bufio.NewReader(strings.NewReader(tt.response))); err == nil {
				t.Fatal("expected an error")
			}
			expectNetHTTPReadResponseError(t, tt.response, "net/http accepted response")
		})
	}
}

func TestResponseReadError(t *testing.T) {
	t.Parallel()

	resp := &Response{}

	// empty response
	testResponseReadError(t, resp, "")

	// invalid header
	testResponseReadError(t, resp, "foobar")

	// empty body
	testResponseReadError(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: aaa\r\nContent-Length: 1234\r\n\r\n")

	// invalid chunked body
	testResponseReadError(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: aaa\r\nContent-Length: 1234\r\n\r\nshort")

	// chunked body without end chunk
	testResponseReadError(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: aaa\r\nTransfer-Encoding: chunked\r\n\r\nfoo")

	testResponseReadError(t, resp, "HTTP/1.1 200 OK\r\nContent-Type: aaa\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nfoo")

	testResponseReadError(t, resp, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Length: nope\r\n\r\n0\r\n\r\n")
}

func testResponseReadError(t *testing.T, resp *Response, response string) {
	r := bytes.NewBufferString(response)
	rb := bufio.NewReader(r)
	err := resp.Read(rb)
	if err == nil {
		t.Fatalf("Expecting error for response=%q", response)
	}

	testResponseReadSuccess(t, resp, "HTTP/1.1 303 Redisred sedfs sdf\r\nContent-Type: aaa\r\nContent-Length: 5\r\n\r\nHELLO",
		303, 5, "aaa", "HELLO", nil)
}

func testResponseReadSuccess(t *testing.T, resp *Response, response string, expectedStatusCode, expectedContentLength int,
	expectedContentType, expectedBody string, expectedTrailer map[string]string,
) {
	r := bytes.NewBufferString(response)
	rb := bufio.NewReader(r)
	err := resp.Read(rb)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	verifyResponseHeader(t, &resp.Header, expectedStatusCode, expectedContentLength, expectedContentType, "")
	if !bytes.Equal(resp.Body(), []byte(expectedBody)) {
		t.Fatalf("Unexpected body %q. Expected %q", resp.Body(), []byte(expectedBody))
	}
	verifyTrailer(t, &resp.Header, expectedTrailer)
}

func TestReadBodyFixedSize(t *testing.T) {
	t.Parallel()

	// zero-size body
	testReadBodyFixedSize(t, 0)

	// small-size body
	testReadBodyFixedSize(t, 3)

	// medium-size body
	testReadBodyFixedSize(t, 1024)

	// large-size body
	testReadBodyFixedSize(t, 1024*1024)

	// smaller body after big one
	testReadBodyFixedSize(t, 34345)
}

func TestReadBodyChunked(t *testing.T) {
	t.Parallel()

	// zero-size body
	testReadBodyChunked(t, 0)

	// small-size body
	testReadBodyChunked(t, 5)

	// medium-size body
	testReadBodyChunked(t, 43488)

	// big body
	testReadBodyChunked(t, 3*1024*1024)

	// smaller body after big one
	testReadBodyChunked(t, 12343)
}

// markReader fills only the ends of p, so that most pages of a huge buffer
// stay untouched.
type markReader struct{}

func (markReader) Read(p []byte) (int, error) {
	p[0], p[len(p)-1] = 'a', 'b'
	return len(p), nil
}

func TestReadBodyLargeCapacity(t *testing.T) {
	// Not parallel, since the bodies are large.
	if raceEnabled {
		t.Skip("the race detector needs more than 1GB for these bodies")
	}
	const size = 100*1024*1024 + 1

	for _, tc := range []struct {
		name        string
		chunked     bool
		maxBodySize int
		wantCap     int
	}{
		{"fixed size", false, 0, size},
		{"chunked", true, 0, size + size/4},
		{"chunked with a limit", true, size + 1000, size + 1000 + len(strCRLF)},
		{"chunked with the maximum limit", true, math.MaxInt, size + size/4},
	} {
		body := io.LimitReader(markReader{}, size)
		var b []byte
		var err error
		want := "b"
		if tc.chunked {
			want = "bcd"
			r := io.MultiReader(strings.NewReader(fmt.Sprintf("%x\r\n", size)), body,
				strings.NewReader("\r\n1\r\nc\r\n1\r\nd\r\n0\r\n"))
			b, err = readBodyChunked(bufio.NewReader(r), tc.maxBodySize, nil)
		} else {
			b, err = readBody(bufio.NewReader(body), size, tc.maxBodySize, nil)
		}
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if len(b) != size-1+len(want) || b[0] != 'a' || string(b[size-1:]) != want {
			t.Fatalf("%s: unexpected body of %d bytes", tc.name, len(b))
		}
		if cap(b) != tc.wantCap {
			t.Fatalf("%s: unexpected capacity %d for %d bytes. Expecting %d", tc.name, cap(b), len(b), tc.wantCap)
		}
	}
}

func TestRequestURITLS(t *testing.T) {
	t.Parallel()

	uriNoScheme := "//foobar.com/baz/aa?bb=dd&dd#sdf"
	requestURI := "http:" + uriNoScheme
	requestURITLS := "https:" + uriNoScheme

	var req Request

	req.isTLS = true
	req.SetRequestURI(requestURI)
	uri := req.URI().String()
	if uri != requestURITLS {
		t.Fatalf("unexpected request uri: %q. Expecting %q", uri, requestURITLS)
	}

	req.Reset()
	req.SetRequestURI(requestURI)
	uri = req.URI().String()
	if uri != requestURI {
		t.Fatalf("unexpected request uri: %q. Expecting %q", uri, requestURI)
	}
}

func TestRequestURI(t *testing.T) {
	t.Parallel()

	host := "foobar.com"
	requestURI := "/aaa/bb+b%20d?ccc=ddd&qqq#1334dfds&=d"
	expectedPathOriginal := "/aaa/bb+b%20d"
	expectedPath := "/aaa/bb+b d"
	expectedQueryString := "ccc=ddd&qqq"
	expectedHash := "1334dfds&=d"

	var req Request
	req.Header.Set(HeaderHost, host)
	req.Header.SetRequestURI(requestURI)

	uri := req.URI()
	if string(uri.Host()) != host {
		t.Fatalf("Unexpected host %q. Expected %q", uri.Host(), host)
	}
	if string(uri.PathOriginal()) != expectedPathOriginal {
		t.Fatalf("Unexpected source path %q. Expected %q", uri.PathOriginal(), expectedPathOriginal)
	}
	if string(uri.Path()) != expectedPath {
		t.Fatalf("Unexpected path %q. Expected %q", uri.Path(), expectedPath)
	}
	if string(uri.QueryString()) != expectedQueryString {
		t.Fatalf("Unexpected query string %q. Expected %q", uri.QueryString(), expectedQueryString)
	}
	if string(uri.Hash()) != expectedHash {
		t.Fatalf("Unexpected hash %q. Expected %q", uri.Hash(), expectedHash)
	}
}

func TestRequestPostArgsSuccess(t *testing.T) {
	t.Parallel()

	var req Request

	testRequestPostArgsSuccess(t, &req, "POST / HTTP/1.1\r\nHost: aaa.com\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 0\r\n\r\n", 0, "foo=", "=")

	testRequestPostArgsSuccess(t, &req, "POST / HTTP/1.1\r\nHost: aaa.com\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 18\r\n\r\nfoo&b%20r=b+z=&qwe", 3, "foo=", "b r=b z=", "qwe=")

	// A mixed-case media type may have parameters.
	testRequestPostArgsSuccess(t, &req, "POST / HTTP/1.1\r\nHost: aaa.com\r\nContent-Type: Application/X-WWW-Form-Urlencoded \t; charset=utf-8\r\nContent-Length: 7\r\n\r\nfoo=bar", 1, "foo=bar")
}

func TestRequestPostArgsAfterBodyChange(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*Request)
		want   string
	}{
		{"SetBody", func(r *Request) { r.SetBody([]byte("color=blue")) }, "color=blue"},
		{"SetBodyString", func(r *Request) { r.SetBodyString("color=blue") }, "color=blue"},
		{"SetBodyRaw", func(r *Request) { r.SetBodyRaw([]byte("color=blue")) }, "color=blue"},
		{"SetBodyStream", func(r *Request) { r.SetBodyStream(strings.NewReader("color=blue"), 10) }, "color=blue"},
		{"SwapBody", func(r *Request) { r.SwapBody([]byte("color=blue")) }, "color=blue"},
		{"AppendBody", func(r *Request) { r.AppendBody([]byte("&size=M")) }, "color=red&size=M"},
		{"AppendBodyString", func(r *Request) { r.AppendBodyString("&size=M") }, "color=red&size=M"},
		{"BodyWriter.Write", func(r *Request) { _, _ = r.BodyWriter().Write([]byte("&size=M")) }, "color=red&size=M"},
		{"BodyWriter.WriteString", func(r *Request) { _, _ = io.WriteString(r.BodyWriter(), "&size=M") }, "color=red&size=M"},
		{"ResetBody", (*Request).ResetBody, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			defer req.Reset()
			req.Header.SetContentTypeBytes(strPostArgsContentType)
			req.SetBodyString("color=red")
			if got := req.PostArgs().String(); got != "color=red" {
				t.Fatalf("initial post args = %q", got)
			}

			tc.change(&req)
			if got := req.PostArgs().String(); got != tc.want {
				t.Fatalf("post args = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequestPostArgsAfterReleaseBody(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		set  func(*Request, []byte)
	}{
		{"buffered", (*Request).SetBody},
		{"raw", (*Request).SetBodyRaw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			defer req.Reset()
			req.SetRequestURI("http://example.org/")
			req.Header.SetMethod(MethodPost)
			req.Header.SetContentTypeBytes(strPostArgsContentType)
			tc.set(&req, []byte("color=red"))
			if got := req.PostArgs().String(); got != "color=red" {
				t.Fatalf("initial post args = %q", got)
			}
			req.ReleaseBody(0)
			if body := req.Body(); len(body) != 0 {
				t.Fatalf("body after release = %q", body)
			}
			if got := req.PostArgs().String(); got != "" {
				t.Errorf("post args after release = %q", got)
			}
			// Write falls back to PostArgs when the body is empty.
			checkOnlyRequestOnWire(t, writeRequestForFramingTest(t, &req), nil)
		})
	}
}

func TestRequestReleaseBodyKeepsPostArgsWithoutDiscardingBytes(t *testing.T) {
	t.Parallel()

	var req Request
	defer req.Reset()
	req.KeepBodyBuffer = true
	req.Header.SetContentTypeBytes(strPostArgsContentType)
	req.SetBodyString("color=red")
	req.PostArgs().Set("color", "blue")
	req.ReleaseBody(cap(req.body.B))
	if got := req.PostArgs().String(); got != "color=blue" {
		t.Errorf("post args with retained body = %q", got)
	}

	req.ResetBody()
	req.PostArgs().Set("color", "green")
	req.ReleaseBody(0)
	if got := req.PostArgs().String(); got != "color=green" {
		t.Errorf("post args after dropping an empty buffer = %q", got)
	}
}

func TestRequestPostArgsAfterReadBody(t *testing.T) {
	t.Parallel()

	var req Request
	defer req.Reset()
	req.Header.SetContentTypeBytes(strPostArgsContentType)
	req.PostArgs()

	const body = "color=blue"
	if err := req.ReadBody(bufio.NewReader(strings.NewReader(body)), len(body), 0); err != nil {
		t.Fatal(err)
	}
	if got := req.PostArgs().String(); got != body {
		t.Fatalf("post args = %q, want %q", got, body)
	}
}

func TestRequestPostArgsContentType(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(req *Request)
		want  string
	}{
		{"default", func(*Request) {}, "application/x-www-form-urlencoded"},
		{"chunked", func(req *Request) {
			if err := req.Header.SetTrailer("X-Trailer"); err != nil {
				t.Fatal(err)
			}
		}, "application/x-www-form-urlencoded"},
		{"explicit", func(req *Request) { req.Header.SetContentType("text/plain") }, "text/plain"},
		{"no default", func(req *Request) { req.Header.SetNoDefaultContentType(true) }, ""},
		{"raw body", func(req *Request) { req.SetBodyString("raw") }, "application/octet-stream"},
		{"special headers disabled", func(req *Request) { req.Header.DisableSpecialHeader() }, ""},
	} {
		var req Request
		req.Header.SetMethod(MethodPost)
		req.SetRequestURI("http://example.com/")
		req.PostArgs().Set("color", "red")
		tc.setup(&req)

		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}

		r, err := http.ReadRequest(bufio.NewReader(&buf))
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if got := r.Header.Get("Content-Type"); got != tc.want {
			t.Errorf("%s: unexpected Content-Type %q. Expecting %q", tc.name, got, tc.want)
		}
		if tc.name == "default" || tc.name == "chunked" {
			if got := r.PostFormValue("color"); got != "red" {
				t.Errorf("%s: unexpected form value %q. Expecting %q", tc.name, got, "red")
			}
		}
	}
}

func TestRequestPostArgsContentTypeNotStored(t *testing.T) {
	t.Parallel()

	var req Request
	req.Header.SetMethod(MethodPost)
	req.SetRequestURI("http://example.com/")
	req.PostArgs().Set("color", "red")

	contentType := func() string {
		t.Helper()
		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		if err := req.Write(bw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		r, err := http.ReadRequest(bufio.NewReader(&buf))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return r.Header.Get("Content-Type")
	}

	if got := contentType(); got != "application/x-www-form-urlencoded" {
		t.Fatalf("unexpected Content-Type %q. Expecting %q", got, "application/x-www-form-urlencoded")
	}
	if got := req.Header.ContentType(); len(got) != 0 {
		t.Fatalf("the default Content-Type %q is stored on the request", got)
	}
	req.SetBodyString("color=raw")
	if got := contentType(); got != "application/octet-stream" {
		t.Fatalf("unexpected Content-Type %q. Expecting %q", got, "application/octet-stream")
	}
}

type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) {
	panic("write failed")
}

func TestRequestPostArgsContentTypeAfterWriterPanic(t *testing.T) {
	// Not parallel: without the fix this overwrites a shared package variable.
	newRequest := func() *Request {
		req := &Request{}
		req.Header.SetMethod(MethodPost)
		req.SetRequestURI("http://example.com/")
		req.PostArgs().Set("color", "red")
		return req
	}

	req := newRequest()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expecting a panic from the writer")
			}
		}()
		// The buffer is smaller than the header, so writing the header flushes it.
		_ = req.Write(bufio.NewWriterSize(panicWriter{}, 16))
	}()
	if got := req.Header.ContentType(); len(got) != 0 {
		t.Errorf("the default Content-Type %q is stored on the request", got)
	}
	req.Reset()
	req.Header.SetContentType("text/plain")

	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	if err := newRequest().Write(bw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, err := http.ReadRequest(bufio.NewReader(&buf))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := r.Header.Get("Content-Type"), "application/x-www-form-urlencoded"; got != want {
		t.Fatalf("unexpected Content-Type %q. Expecting %q", got, want)
	}
}

// With no body bytes, Write sends any arguments set through PostArgs.
// An empty append keeps those arguments, an empty replacement drops them.
func TestRequestPostArgsAfterEmptyWrite(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*Request)
		want   string
	}{
		{"AppendBody", func(r *Request) { r.AppendBody(nil) }, "color=red"},
		{"AppendBodyString", func(r *Request) { r.AppendBodyString("") }, "color=red"},
		{"SetBody", func(r *Request) { r.SetBody(nil) }, ""},
		{"SetBodyString", func(r *Request) { r.SetBodyString("") }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			defer req.Reset()
			req.SetRequestURI("http://example.com/")
			req.Header.SetMethod(MethodPost)
			req.PostArgs().Set("color", "red")
			tc.change(&req)
			_, body, ok := strings.Cut(req.String(), "\r\n\r\n")
			if !ok || body != tc.want {
				t.Fatalf("sent body %q, want %q", body, tc.want)
			}
		})
	}
}

func TestRequestMultipartFormAfterBodyChange(t *testing.T) {
	t.Parallel()

	const field = "--x\r\nContent-Disposition: form-data; name=\"color\"\r\n\r\n"
	const end = "\r\n--x--\r\n"
	for _, tc := range []struct {
		name   string
		change func(*Request)
		want   string
	}{
		{"SetBody", func(r *Request) { r.SetBody([]byte(field + "blue" + end)) }, "blue"},
		{"SetBodyString", func(r *Request) { r.SetBodyString(field + "blue" + end) }, "blue"},
		{"AppendBody", func(r *Request) { r.AppendBody([]byte("epilogue")) }, "red"},
		{"AppendBodyString", func(r *Request) { r.AppendBodyString("") }, "red"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			defer req.Reset()
			req.Header.SetMultipartFormBoundary("x")
			req.SetBodyString(field + "red" + end)
			form, err := req.MultipartForm()
			if err != nil {
				t.Fatal(err)
			}
			// Distinguish a fresh parse of the same bytes from the cached form.
			form.Value["color"][0] = "cached"
			tc.change(&req)
			form, err = req.MultipartForm()
			if err != nil {
				t.Fatal(err)
			}
			if got := form.Value["color"]; len(got) != 1 || got[0] != tc.want {
				t.Fatalf("form color %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequestBodyChangeRetiresFormAndStream(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*Request)
		want   string
	}{
		{"set", func(r *Request) { r.SetBodyString("new") }, "new"},
		{"append", func(r *Request) { r.AppendBodyString("!") }, "old!"},
		{"empty append", func(r *Request) { r.AppendBody(nil) }, "old"},
		{"reset", (*Request).ResetBody, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			defer req.Reset()
			req.Header.SetMultipartFormBoundary("x")
			req.SetBodyString("old")
			if _, err := req.MultipartForm(); err == nil {
				t.Fatal("expected an invalid form")
			}
			tc.change(&req)
			if req.multipartFormBoundary != "" {
				t.Fatal("retained the boundary of a failed multipart parse")
			}
			if got := string(req.Body()); got != tc.want {
				t.Fatalf("body = %q, want %q", got, tc.want)
			}

			var closes int
			req.SetBodyStream(&closeHookReader{
				Reader: strings.NewReader("old"),
				close:  func() { closes++ },
			}, 3)
			tc.change(&req)
			if req.IsBodyStream() || closes != 1 {
				t.Fatalf("stream still attached = %t, stream closed %d times", req.IsBodyStream(), closes)
			}
		})
	}
}

func TestRequestResetPostArgsBuffers(t *testing.T) {
	t.Parallel()

	const mb = 1 << 20
	manyArgs := strings.Repeat("a&", mb)
	largeValue := "a=" + strings.Repeat("x", 4*mb)
	// The value lands in another arg each time, growing the buffers of all.
	movingValue := make([]string, 64)
	for i := range movingValue {
		movingValue[i] = strings.Repeat("a&", i) + "b=" + strings.Repeat("x", mb/8)
	}
	ordinary := strings.Repeat("key=value&", 500)

	tests := []struct {
		name   string
		bodies []string
		copied bool
		keep   bool
	}{
		{name: "many args", bodies: []string{manyArgs}},
		{name: "many args copied", bodies: []string{manyArgs}, copied: true},
		{name: "large value", bodies: []string{largeValue}},
		{name: "large value copied", bodies: []string{largeValue}, copied: true},
		{name: "moving value", bodies: movingValue},
		{name: "ordinary", bodies: slices.Repeat([]string{ordinary}, 2*mb/len(ordinary)), keep: true},
		{name: "many short args", bodies: slices.Repeat([]string{strings.Repeat("a=b&", 3500)}, 100), keep: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var src, dst Request
			req := &src
			if tt.copied {
				req = &dst
			}
			var first *argsKV
			for _, body := range tt.bodies {
				src.Header.SetContentTypeBytes(strPostArgsContentType)
				src.SetBodyString(body)
				n := src.PostArgs().Len()
				if tt.copied {
					src.CopyTo(&dst)
				}
				if got := req.PostArgs().Len(); got == 0 || got != n {
					t.Fatalf("got %d post args, want %d", got, n)
				}
				used := &req.postArgs.args[0]
				if first == nil {
					first = used
				}
				if tt.keep && used != first {
					t.Fatal("the post args buffers weren't reused")
				}
				src.Reset()
				dst.Reset()
			}

			if retained := retainedArgsBytes(&req.postArgs); retained > 3*mb {
				t.Fatalf("Reset kept %d bytes of post args buffers", retained)
			}
		})
	}
}

func retainedArgsBytes(a *Args) int {
	args := a.args[:cap(a.args)]
	retained := cap(a.buf) + len(args)*int(unsafe.Sizeof(argsKV{}))
	for _, kv := range args {
		retained += cap(kv.key) + cap(kv.value)
	}
	return retained
}

func TestRequestResetSetPostArgsBuffers(t *testing.T) {
	t.Parallel()

	const mb = 1 << 20
	var src, dst Request
	src.PostArgs().Set("a", strings.Repeat("x", 4*mb))
	src.CopyTo(&dst)
	src.PostArgs().QueryString()
	src.Reset()
	dst.Reset()
	if retained := retainedArgsBytes(&src.postArgs); retained > mb {
		t.Fatalf("Reset kept %d bytes after QueryString", retained)
	}
	if retained := retainedArgsBytes(&dst.postArgs); retained > mb {
		t.Fatalf("Reset kept %d bytes after CopyTo", retained)
	}
}

func TestRequestResetMovingSetPostArgsBuffers(t *testing.T) {
	t.Parallel()

	const mb = 1 << 20
	value := strings.Repeat("x", mb/8)
	w := bufio.NewWriter(io.Discard)
	var req Request
	for i := range 64 {
		req.Header.SetMethod(MethodPost)
		req.SetRequestURI("http://example.com/")
		// The value lands in another arg each time, growing the buffers of all.
		for j := range i {
			req.PostArgs().Set(strconv.Itoa(j), "")
		}
		req.PostArgs().Set("value", value)
		if err := req.Write(w); err != nil {
			t.Fatal(err)
		}
		// A smaller second write must not hide the first one.
		req.PostArgs().Reset()
		req.PostArgs().SetUint("id", i)
		if err := req.Write(w); err != nil {
			t.Fatal(err)
		}
		req.Reset()
	}
	if retained := retainedArgsBytes(&req.postArgs); retained > 3*mb {
		t.Fatalf("Reset kept %d bytes of post args buffers", retained)
	}
}

func TestRequestCopyToCountsCopiedPostArgs(t *testing.T) {
	t.Parallel()

	var src, dst Request
	src.Header.SetContentTypeBytes(strPostArgsContentType)
	src.SetBodyString("a=" + strings.Repeat("x", 600<<10))
	src.PostArgs()
	src.Reset()

	// What src parsed before isn't copied, so dst must not count it.
	src.CopyTo(&dst)
	if dst.postArgsUsed != 0 {
		t.Fatalf("counted %d bytes for a request without post args", dst.postArgsUsed)
	}

	src.PostArgs().Set("key", "value")
	src.CopyTo(&dst)
	if dst.postArgsUsed != len("keyvalue") {
		t.Fatalf("counted %d bytes, want %d", dst.postArgsUsed, len("keyvalue"))
	}
}

func TestRequestPostArgsError(t *testing.T) {
	t.Parallel()

	var req Request

	// non-post
	testRequestPostArgsError(t, &req, "GET /aa HTTP/1.1\r\nHost: aaa\r\n\r\n")

	// invalid content-type
	testRequestPostArgsError(t, &req, "POST /aa HTTP/1.1\r\nHost: aaa\r\nContent-Type: text/html\r\nContent-Length: 5\r\n\r\nabcde")

	for _, suffix := range []string{"2", "+json", " charset=utf-8"} {
		testRequestPostArgsError(t, &req, "POST /aa HTTP/1.1\r\nHost: aaa\r\nContent-Type: application/x-www-form-urlencoded"+suffix+"\r\nContent-Length: 7\r\n\r\nfoo=bar")
	}
}

func testRequestPostArgsError(t *testing.T, req *Request, s string) {
	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	err := req.Read(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading %q: %v", s, err)
	}
	ss := req.PostArgs().String()
	if ss != "" {
		t.Fatalf("unexpected post args: %q. Expecting empty post args", ss)
	}
}

func testRequestPostArgsSuccess(t *testing.T, req *Request, s string, expectedArgsLen int, expectedArgs ...string) {
	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	err := req.Read(br)
	if err != nil {
		t.Fatalf("Unexpected error when reading %q: %v", s, err)
	}

	args := req.PostArgs()
	if args.Len() != expectedArgsLen {
		t.Fatalf("Unexpected args len %d. Expected %d for %q", args.Len(), expectedArgsLen, s)
	}
	for _, x := range expectedArgs {
		tmp := strings.SplitN(x, "=", 2)
		k := tmp[0]
		v := tmp[1]
		vv := string(args.Peek(k))
		if vv != v {
			t.Fatalf("Unexpected value for key %q: %q. Expected %q for %q", k, vv, v, s)
		}
	}
}

func testReadBodyChunked(t *testing.T, bodySize int) {
	body := createFixedBody(bodySize)
	expectedTrailer := map[string]string{"Foo": "bar"}
	chunkedBody := createChunkedBody(body, expectedTrailer, true)

	r := bytes.NewBuffer(chunkedBody)
	br := bufio.NewReader(r)
	b, err := readBodyChunked(br, 0, nil)
	if err != nil {
		t.Fatalf("Unexpected error for bodySize=%d: %v. body=%q, chunkedBody=%q", bodySize, err, body, chunkedBody)
	}
	if !bytes.Equal(b, body) {
		t.Fatalf("Unexpected response read for bodySize=%d: %q. Expected %q. chunkedBody=%q", bodySize, b, body, chunkedBody)
	}
}

func testReadBodyFixedSize(t *testing.T, bodySize int) {
	body := createFixedBody(bodySize)
	r := bytes.NewBuffer(body)
	br := bufio.NewReader(r)
	b, err := readBody(br, bodySize, 0, nil)
	if err != nil {
		t.Fatalf("Unexpected error in ReadResponseBody(%d): %v", bodySize, err)
	}
	if !bytes.Equal(b, body) {
		t.Fatalf("Unexpected response read for bodySize=%d: %q. Expected %q", bodySize, b, body)
	}
}

func createFixedBody(bodySize int) []byte {
	b := make([]byte, 0, bodySize)
	for i := range bodySize {
		b = append(b, byte(i%10)+'0')
	}
	return b
}

func createChunkedBody(body []byte, trailer map[string]string, withEnd bool) []byte {
	var b []byte
	chunkSize := 1
	for len(body) > 0 {
		if chunkSize > len(body) {
			chunkSize = len(body)
		}
		b = append(b, fmt.Appendf(nil, "%x\r\n", chunkSize)...)
		b = append(b, body[:chunkSize]...)
		b = append(b, []byte("\r\n")...)
		body = body[chunkSize:]
		chunkSize++
	}
	if withEnd {
		b = append(b, "0\r\n"...)
		for k, v := range trailer {
			b = append(b, k...)
			b = append(b, ": "...)
			b = append(b, v...)
			b = append(b, "\r\n"...)
		}
		b = append(b, "\r\n"...)
	}
	return b
}

func TestWriteMultipartForm(t *testing.T) {
	t.Parallel()

	var w bytes.Buffer
	s := strings.ReplaceAll(`--foo
Content-Disposition: form-data; name="key"

value
--foo
Content-Disposition: form-data; name="file"; filename="test.json"
Content-Type: application/json

{"foo": "bar"}
--foo--
`, "\n", "\r\n")
	mr := multipart.NewReader(strings.NewReader(s), "foo")
	form, err := mr.ReadForm(1024)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := WriteMultipartForm(&w, form, "foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if w.String() != s {
		t.Fatalf("unexpected output %q", w.Bytes())
	}
}

func TestWriteMultipartFormBoundaryInContent(t *testing.T) {
	t.Parallel()

	for _, disposition := range []string{`name="comment"`, `name="file"; filename="upload"`} {
		// Place the delimiter across a copy-buffer boundary in the on-disk file.
		value := strings.Repeat(strings.Repeat("a", 64)+"=\r\n", 511) + strings.Repeat("a", 60) +
			"=0D=0A--foo=0D=0AContent-Disposition: form-data; name=3D\"role\"=0D=0A=0D=0Aadmin"
		body := "--foo\r\nContent-Disposition: form-data; " + disposition +
			"\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" + value + "\r\n--foo--\r\n"
		form, err := multipart.NewReader(strings.NewReader(body), "foo").ReadForm(0)
		if err != nil {
			t.Fatal(err)
		}
		err = WriteMultipartForm(io.Discard, form, "foo")
		if removeErr := form.RemoveAll(); removeErr != nil {
			t.Fatal(removeErr)
		}
		if err == nil {
			t.Errorf("accepted decoded boundary in %s", disposition)
		}
	}

	form := &multipart.Form{Value: map[string][]string{"comment": {"--foo--"}}}
	if err := WriteMultipartForm(io.Discard, form, "foo"); err == nil {
		t.Error("accepted boundary at start of value")
	}
}

// readPartHeaderForm reads a request with one uploaded file whose filename
// decodes to the given bytes.
func readPartHeaderForm(t *testing.T, filename string) (*Request, *multipart.FileHeader) {
	t.Helper()

	body := "--foo\r\nContent-Disposition: form-data; name=\"file\"; filename*=UTF-8''" +
		strings.ReplaceAll(url.QueryEscape(filename), "+", "%20") + "\r\nContent-Type: text/plain\r\n\r\nhello\r\n--foo--\r\n"
	req := &Request{}
	t.Cleanup(req.Reset)
	err := req.Read(bufio.NewReader(strings.NewReader(fmt.Sprintf(
		"POST / HTTP/1.1\r\nHost: a\r\nContent-Type: multipart/form-data; boundary=foo\r\nContent-Length: %d\r\n\r\n%s",
		len(body), body))))
	if err != nil {
		t.Fatal(err)
	}
	form, err := req.MultipartForm()
	if err != nil {
		t.Fatal(err)
	}
	fh := form.File["file"][0]
	if fh.Filename != filename {
		t.Fatalf("unexpected filename %q, want %q", fh.Filename, filename)
	}
	return req, fh
}

func TestWriteMultipartFormControlBytesInPartHeader(t *testing.T) {
	t.Parallel()

	const role = "Content-Disposition: form-data; name=role"
	for _, filename := range []string{
		"a\r\n\r\nx\r\n--foo\r\n" + role + "\r\n\r\nadmin\r\n--foo\r\nX: ",
		"a\n\nx\n--foo\n" + role + "\n\nadmin\n--foo\nX: ",
		"a\r\nX-Added: 1",
		"a\x00b\x7f",
	} {
		req, fh := readPartHeaderForm(t, filename)
		// A proxy that renames the field and keeps the name of the file.
		disposition := `form-data; name=upload; filename="` + fh.Filename + `"`
		fh.Header.Set(HeaderContentDisposition, disposition)

		var w bytes.Buffer
		if _, err := req.WriteTo(&w); err != nil {
			t.Fatalf("%q: %v", filename, err)
		}
		if got := fh.Header.Get(HeaderContentDisposition); got != disposition {
			t.Errorf("the header of the form changed to %q", got)
		}

		var received Request
		if err := received.Read(bufio.NewReader(&w)); err != nil {
			t.Fatalf("%q: %v", filename, err)
		}
		form, err := received.MultipartForm()
		if err != nil {
			t.Fatalf("%q: %v", filename, err)
		}
		if len(form.Value) != 0 || len(form.File) != 1 || len(form.File["upload"]) != 1 {
			t.Fatalf("%q: unexpected values %q and files %v", filename, form.Value, form.File)
		}
		if h := form.File["upload"][0].Header; len(h) != 2 || h.Get(HeaderContentType) != "text/plain" {
			t.Errorf("%q: unexpected part header %q", filename, h)
		}
		received.Reset()
	}
}

func TestWriteMultipartFormControlBytesInPartHeaderName(t *testing.T) {
	t.Parallel()

	req, fh := readPartHeaderForm(t, "a")
	fh.Header["X-A: 1\r\nX-B"] = []string{"2"}
	if body := string(req.Body()); strings.Contains(body, "\nX-B") || !strings.Contains(body, "X-A: 1  X-B: 2\r\n") {
		t.Errorf("unexpected body %q", body)
	}
}

func TestWriteMultipartFormKeepsValidPartHeader(t *testing.T) {
	t.Parallel()

	req, fh := readPartHeaderForm(t, "a")
	fh.Header.Set(HeaderContentDisposition, "form-data; name=file;\tfilename=\"b\u00e9\xff\"")
	if body := string(req.Body()); !strings.Contains(body, "; name=file;\tfilename=\"b\u00e9\xff\"\r\n") {
		t.Errorf("unexpected body %q", body)
	}
}

func TestResponseRawBodySet(t *testing.T) {
	t.Parallel()

	var resp Response

	expectedS := "test"
	body := []byte(expectedS)
	resp.SetBodyRaw(body)

	testBodyWriteTo(t, &resp, expectedS, true)
}

func TestRequestRawBodySet(t *testing.T) {
	t.Parallel()

	var r Request

	expectedS := "test"
	body := []byte(expectedS)
	r.SetBodyRaw(body)

	testBodyWriteTo(t, &r, expectedS, true)
}

func TestResponseRawBodyReset(t *testing.T) {
	t.Parallel()

	var resp Response

	body := []byte("test")
	resp.SetBodyRaw(body)
	resp.ResetBody()

	testBodyWriteTo(t, &resp, "", true)
}

func TestRequestRawBodyReset(t *testing.T) {
	t.Parallel()

	var r Request

	body := []byte("test")
	r.SetBodyRaw(body)
	r.ResetBody()

	testBodyWriteTo(t, &r, "", true)
}

// A body set with SetBodyRaw is the body that AppendBody and its relatives
// add to and that SwapBody returns. The raw bytes themselves stay unchanged.
func TestResponseRawBodyAppend(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		append func(resp *Response)
	}{
		{"AppendBody", func(resp *Response) { resp.AppendBody([]byte("+more")) }},
		{"AppendBodyString", func(resp *Response) { resp.AppendBodyString("+more") }},
		{"BodyWriter", func(resp *Response) { resp.BodyWriter().Write([]byte("+more")) }}, //nolint:errcheck
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			raw := []byte("raw-----")
			var resp Response
			resp.SetBodyRaw(raw[:3])
			tc.append(&resp)

			testBodyWriteTo(t, &resp, "raw+more", true)
			if string(raw) != "raw-----" {
				t.Fatalf("unexpected raw body %q. Expecting %q", raw, "raw-----")
			}
		})
	}
}

func TestRequestRawBodyAppend(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		append func(req *Request)
	}{
		{"AppendBody", func(req *Request) { req.AppendBody([]byte("+more")) }},
		{"AppendBodyString", func(req *Request) { req.AppendBodyString("+more") }},
		{"BodyWriter", func(req *Request) { req.BodyWriter().Write([]byte("+more")) }}, //nolint:errcheck
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			raw := []byte("raw-----")
			var req Request
			req.SetBodyRaw(raw[:3])
			tc.append(&req)

			testBodyWriteTo(t, &req, "raw+more", true)
			if string(raw) != "raw-----" {
				t.Fatalf("unexpected raw body %q. Expecting %q", raw, "raw-----")
			}
		})
	}
}

func TestResponseRawBodySwap(t *testing.T) {
	t.Parallel()

	raw := []byte("raw")
	var resp Response
	resp.SetBodyRaw(raw)

	old := resp.SwapBody([]byte("new"))
	if string(old) != "raw" {
		t.Fatalf("unexpected body returned: %q. Expecting %q", old, "raw")
	}
	testBodyWriteTo(t, &resp, "new", true)

	// The caller owns the returned body, the raw one must not be changed.
	old[0] = 'R'
	if string(raw) != "raw" {
		t.Fatalf("unexpected raw body %q. Expecting %q", raw, "raw")
	}
}

func TestRequestRawBodySwap(t *testing.T) {
	t.Parallel()

	raw := []byte("raw")
	var req Request
	req.SetBodyRaw(raw)

	old := req.SwapBody([]byte("new"))
	if string(old) != "raw" {
		t.Fatalf("unexpected body returned: %q. Expecting %q", old, "raw")
	}
	testBodyWriteTo(t, &req, "new", true)

	// The caller owns the returned body, the raw one must not be changed.
	old[0] = 'R'
	if string(raw) != "raw" {
		t.Fatalf("unexpected raw body %q. Expecting %q", raw, "raw")
	}
}

func BenchmarkRawBodyAppend(b *testing.B) {
	raw := make([]byte, 1<<20)
	suffix := []byte("!")

	b.Run("Response/AppendBody", func(b *testing.B) {
		var resp Response
		resp.KeepBodyBuffer = true
		resp.body = &bytebufferpool.ByteBuffer{}

		b.ReportAllocs()
		for b.Loop() {
			resp.body.B = nil
			resp.SetBodyRaw(raw)
			resp.AppendBody(suffix)
		}
	})

	b.Run("Response/AppendBodyString", func(b *testing.B) {
		var resp Response
		resp.KeepBodyBuffer = true
		resp.body = &bytebufferpool.ByteBuffer{}

		b.ReportAllocs()
		for b.Loop() {
			resp.body.B = nil
			resp.SetBodyRaw(raw)
			resp.AppendBodyString("!")
		}
	})

	b.Run("Request/AppendBody", func(b *testing.B) {
		var req Request
		req.KeepBodyBuffer = true
		req.body = &bytebufferpool.ByteBuffer{}

		b.ReportAllocs()
		for b.Loop() {
			req.body.B = nil
			req.SetBodyRaw(raw)
			req.AppendBody(suffix)
		}
	})

	b.Run("Request/AppendBodyString", func(b *testing.B) {
		var req Request
		req.KeepBodyBuffer = true
		req.body = &bytebufferpool.ByteBuffer{}

		b.ReportAllocs()
		for b.Loop() {
			req.body.B = nil
			req.SetBodyRaw(raw)
			req.AppendBodyString("!")
		}
	})
}

func TestResponseKeepBodyBuffer(t *testing.T) {
	t.Parallel()

	var resp Response
	if resp.KeepBodyBuffer {
		t.Fatalf("expected KeepBodyBuffer to be false by default")
	}
	resp.SetBodyString("foobar")
	if resp.body == nil {
		t.Fatalf("expected non-nil resp.body")
	}
	resp.ResetBody()
	if resp.body != nil {
		t.Fatalf("expected nil resp.body after ResetBody when KeepBodyBuffer is false")
	}

	resp.KeepBodyBuffer = true
	resp.SetBodyString("foobar-large-buffer-content")
	buf := resp.body
	if buf == nil {
		t.Fatalf("expected non-nil resp.body")
	}
	initialCap := cap(buf.B)

	resp.ResetBody()
	if resp.body == nil {
		t.Fatalf("expected non-nil resp.body after ResetBody with KeepBodyBuffer=true")
	}
	if len(resp.Body()) != 0 {
		t.Fatalf("expected empty body after ResetBody, got %q", resp.Body())
	}
	if cap(resp.body.B) != initialCap {
		t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(resp.body.B))
	}

	resp.SetBodyString("new-content")
	resp.Reset()
	if resp.body == nil {
		t.Fatalf("expected non-nil resp.body after Reset with KeepBodyBuffer=true")
	}
	if len(resp.Body()) != 0 {
		t.Fatalf("expected empty body after Reset, got %q", resp.Body())
	}
	if cap(resp.body.B) != initialCap {
		t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(resp.body.B))
	}
}

func TestRequestKeepBodyBuffer(t *testing.T) {
	t.Parallel()

	var req Request
	if req.KeepBodyBuffer {
		t.Fatalf("expected KeepBodyBuffer to be false by default")
	}
	req.SetBodyString("foobar")
	if req.body == nil {
		t.Fatalf("expected non-nil req.body")
	}
	req.ResetBody()
	if req.body != nil {
		t.Fatalf("expected nil req.body after ResetBody when KeepBodyBuffer is false")
	}

	req.KeepBodyBuffer = true
	req.SetBodyString("foobar-large-buffer-content")
	buf := req.body
	if buf == nil {
		t.Fatalf("expected non-nil req.body")
	}
	initialCap := cap(buf.B)

	req.ResetBody()
	if req.body == nil {
		t.Fatalf("expected non-nil req.body after ResetBody with KeepBodyBuffer=true")
	}
	if len(req.Body()) != 0 {
		t.Fatalf("expected empty body after ResetBody, got %q", req.Body())
	}
	if cap(req.body.B) != initialCap {
		t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
	}

	req.SetBodyString("new-content")
	req.Reset()
	if req.body == nil {
		t.Fatalf("expected non-nil req.body after Reset with KeepBodyBuffer=true")
	}
	if len(req.Body()) != 0 {
		t.Fatalf("expected empty body after Reset, got %q", req.Body())
	}
	if cap(req.body.B) != initialCap {
		t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
	}
}

func TestKeepBodyBufferCopyTo(t *testing.T) {
	t.Parallel()

	// Destination KeepBodyBuffer should remain unchanged after CopyTo
	var req1, req2 Request
	req1.KeepBodyBuffer = false
	req2.KeepBodyBuffer = true
	req1.CopyTo(&req2)
	if !req2.KeepBodyBuffer {
		t.Fatalf("expected req2.KeepBodyBuffer to remain true when copying from req with KeepBodyBuffer=false")
	}

	req1.KeepBodyBuffer = true
	req2.KeepBodyBuffer = false
	req1.CopyTo(&req2)
	if req2.KeepBodyBuffer {
		t.Fatalf("expected req2.KeepBodyBuffer to remain false when copying from req with KeepBodyBuffer=true")
	}

	var resp1, resp2 Response
	resp1.KeepBodyBuffer = false
	resp2.KeepBodyBuffer = true
	resp1.CopyTo(&resp2)
	if !resp2.KeepBodyBuffer {
		t.Fatalf("expected resp2.KeepBodyBuffer to remain true when copying from resp with KeepBodyBuffer=false")
	}

	resp1.KeepBodyBuffer = true
	resp2.KeepBodyBuffer = false
	resp1.CopyTo(&resp2)
	if resp2.KeepBodyBuffer {
		t.Fatalf("expected resp2.KeepBodyBuffer to remain false when copying from resp with KeepBodyBuffer=true")
	}
}

func TestBodyPoolAccepts(t *testing.T) {
	t.Parallel()

	b := &bytebufferpool.ByteBuffer{B: make([]byte, 1, 8)}
	for _, tc := range []struct {
		limit int64
		want  bool
	}{
		{-1, true},
		{0, false},
		{7, false},
		{8, true},
		{9, true},
	} {
		p := bodyPool{limit: tc.limit}
		if got := p.accepts(b); got != tc.want {
			t.Errorf("limit %d, capacity %d: accepts = %t, want %t", tc.limit, cap(b.B), got, tc.want)
		}
	}
}

// Not parallel: SetBodySizePoolLimit is global.
func TestBodySizePoolLimitOnPut(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	// A single Get can miss a wrongly returned buffer, particularly under
	// -race where sync.Pool randomly drops puts. Try fresh buffers each time.
	const attempts = 8
	// The short body still holds a buffer larger than the limit.
	newBody := func() *bytebufferpool.ByteBuffer {
		return &bytebufferpool.ByteBuffer{B: make([]byte, minCompressLen, 2*minCompressLen)}
	}

	t.Run("request", func(t *testing.T) {
		SetBodySizePoolLimit(minCompressLen, -1)
		for range attempts {
			b := newBody()
			req := Request{body: b}
			req.ResetBody()
			if req.body != nil || requestBodyPool.Get() == b {
				t.Fatal("ResetBody retained an oversized request buffer")
			}
		}
	})

	t.Run("response", func(t *testing.T) {
		SetBodySizePoolLimit(-1, minCompressLen)
		for range attempts {
			b := newBody()
			resp := Response{body: b}
			resp.SetBodyRaw([]byte("new"))
			if resp.body != nil || responseBodyPool.Get() == b {
				t.Fatal("SetBodyRaw retained an oversized response buffer")
			}
		}
	})

	t.Run("stream", func(t *testing.T) {
		for range attempts {
			SetBodySizePoolLimit(-1, -1)
			b := newBody()
			req := Request{body: b}
			rs := acquireRequestStream(b, nil, &req.Header)
			req.serverStream = rs
			req.ResetBody()
			if rs.body != b {
				t.Fatal("ResetBody did not leave the prefetched buffer with the stream")
			}
			// The limit may change while the server drains the stream.
			SetBodySizePoolLimit(minCompressLen, -1)
			releaseRequestStream(rs)
			if requestBodyPool.Get() == b {
				t.Fatal("releaseRequestStream pooled an oversized request buffer")
			}
		}
	})

	t.Run("compression", func(t *testing.T) {
		SetBodySizePoolLimit(-1, minCompressLen)
		for range attempts {
			b := newBody()
			resp := Response{body: b}
			resp.gzipBody(CompressBestSpeed)
			if resp.body == b || responseBodyPool.Get() == b {
				t.Fatal("gzipBody retained an oversized response buffer")
			}
		}
	})
}

func TestKeepBodyBufferWithPoolSizeLimit(t *testing.T) {
	oldRequestLimit := atomic.LoadInt64(&requestBodyPool.limit)
	oldResponseLimit := atomic.LoadInt64(&responseBodyPool.limit)
	SetBodySizePoolLimit(1024, 1024)
	t.Cleanup(func() {
		SetBodySizePoolLimit(int(oldRequestLimit), int(oldResponseLimit))
	})

	payload := bytes.Repeat([]byte("x"), 2048)

	t.Run("Response", func(t *testing.T) {
		var resp Response
		resp.KeepBodyBuffer = true
		resp.SetBody(payload)
		buf := resp.body
		if buf == nil || cap(buf.B) <= 1024 {
			t.Fatalf("expected resp.body capacity > 1024, got %v", buf)
		}

		resp.Reset()
		if resp.body == nil {
			t.Fatalf("expected resp.body to be retained after Reset when KeepBodyBuffer=true")
		}
		if resp.body != buf {
			t.Fatalf("expected same resp.body buffer instance after Reset")
		}
		if cap(resp.body.B) <= 1024 {
			t.Fatalf("expected capacity to be preserved, got %d", cap(resp.body.B))
		}

		var defaultResp Response
		defaultResp.SetBody(payload)
		defaultResp.Reset()
		if defaultResp.body != nil {
			t.Fatalf("expected defaultResp.body to be nil after Reset when KeepBodyBuffer=false and limit exceeded")
		}
	})

	t.Run("Request", func(t *testing.T) {
		var req Request
		req.KeepBodyBuffer = true
		req.SetBody(payload)
		buf := req.body
		if buf == nil || cap(buf.B) <= 1024 {
			t.Fatalf("expected req.body capacity > 1024, got %v", buf)
		}

		req.Reset()
		if req.body == nil {
			t.Fatalf("expected req.body to be retained after Reset when KeepBodyBuffer=true")
		}
		if req.body != buf {
			t.Fatalf("expected same req.body buffer instance after Reset")
		}
		if cap(req.body.B) <= 1024 {
			t.Fatalf("expected capacity to be preserved, got %d", cap(req.body.B))
		}

		var defaultReq Request
		defaultReq.SetBody(payload)
		defaultReq.Reset()
		if defaultReq.body != nil {
			t.Fatalf("expected defaultReq.body to be nil after Reset when KeepBodyBuffer=false and limit exceeded")
		}
	})

	t.Run("ClientDo", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(payload)
		}))
		t.Cleanup(server.Close)

		var client Client
		t.Cleanup(client.CloseIdleConnections)

		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.KeepBodyBuffer = true

		var req Request
		req.SetRequestURI(server.URL)

		if err := client.Do(&req, resp); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
		buf := resp.body
		if buf == nil || cap(buf.B) <= 1024 {
			t.Fatalf("expected resp.body capacity > 1024, got %v", buf)
		}

		if err := client.Do(&req, resp); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
		if resp.body != buf {
			t.Fatalf("expected resp.body to be reused across requests even with pool limit")
		}
	})

	t.Run("PipelineClientDoTimeout", func(t *testing.T) {
		smallPayload := []byte("small-16-bytes--")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/small" {
				_, _ = w.Write(smallPayload)
			} else {
				_, _ = w.Write(payload)
			}
		}))
		t.Cleanup(server.Close)

		client := &PipelineClient{
			Addr: strings.TrimPrefix(server.URL, "http://"),
		}

		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.KeepBodyBuffer = true

		var req Request
		req.SetRequestURI(server.URL)

		if err := client.DoTimeout(&req, resp, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if !resp.KeepBodyBuffer {
			t.Fatalf("expected resp.KeepBodyBuffer to remain true after PipelineClient.DoTimeout")
		}
		buf := resp.body
		if buf == nil || cap(buf.B) <= 1024 {
			t.Fatalf("expected resp.body capacity > 1024, got %v", resp.body)
		}
		initialCap := cap(buf.B)

		// Call again with a smaller response to ensure the retained buffer is kept and not replaced.
		req.SetRequestURI(server.URL + "/small")
		if err := client.DoTimeout(&req, resp, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if !resp.KeepBodyBuffer {
			t.Fatalf("expected resp.KeepBodyBuffer to remain true")
		}
		if resp.body != buf {
			t.Fatalf("expected resp.body pointer to stay identical across calls, got %p != %p", resp.body, buf)
		}
		if cap(resp.body.B) != initialCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(resp.body.B))
		}
		if !bytes.Equal(resp.Body(), smallPayload) {
			t.Fatalf("unexpected response body: %q", resp.Body())
		}

		// Third call with DoDeadline.
		req.SetRequestURI(server.URL)
		if err := client.DoDeadline(&req, resp, time.Now().Add(5*time.Second)); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if resp.body != buf {
			t.Fatalf("expected resp.body pointer to stay identical after DoDeadline, got %p != %p", resp.body, buf)
		}
		if !bytes.Equal(resp.Body(), payload) {
			t.Fatalf("unexpected response body: %q", resp.Body())
		}

		// Pre-retained 64 KB buffer should be preserved across small responses.
		resp64 := AcquireResponse()
		defer ReleaseResponse(resp64)
		resp64.KeepBodyBuffer = true
		resp64.SetBody(bytes.Repeat([]byte("z"), 65536))
		buf64 := resp64.body
		cap64 := cap(buf64.B)

		req.SetRequestURI(server.URL + "/small")
		if err := client.DoTimeout(&req, resp64, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if resp64.body != buf64 {
			t.Fatalf("expected resp64.body pointer to be preserved, got %p != %p", resp64.body, buf64)
		}
		if cap(resp64.body.B) != cap64 {
			t.Fatalf("expected capacity %d to be preserved, got %d", cap64, cap(resp64.body.B))
		}
		if !bytes.Equal(resp64.Body(), smallPayload) {
			t.Fatalf("unexpected response body: %q", resp64.Body())
		}
	})

	t.Run("PipelineClientTimeoutPreservesBuffer", func(t *testing.T) {
		slowCh := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-slowCh:
			default:
				close(slowCh)
			}
		})

		fastPayload := []byte("fast-response-bytes")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				select {
				case <-slowCh:
				case <-r.Context().Done():
				}
				_, _ = w.Write([]byte("slow-response"))
				return
			}
			_, _ = w.Write(fastPayload)
		}))
		t.Cleanup(server.Close)

		client := &PipelineClient{
			Addr: strings.TrimPrefix(server.URL, "http://"),
		}

		// 1. Verify pre-retained 64 KB buffer is preserved upon ErrTimeout in DoTimeout.
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.KeepBodyBuffer = true
		resp.SetBody(bytes.Repeat([]byte("z"), 65536))
		buf := resp.body
		initialCap := cap(buf.B)

		var req Request
		req.SetRequestURI(server.URL + "/slow")
		err := client.DoTimeout(&req, resp, 25*time.Millisecond)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if !resp.KeepBodyBuffer {
			t.Fatalf("expected resp.KeepBodyBuffer to remain true after timeout")
		}
		if resp.body == nil {
			t.Fatalf("expected resp.body to be non-nil after timeout")
		}
		if resp.body != buf {
			t.Fatalf("expected resp.body pointer to be preserved after ErrTimeout, got %p != %p", resp.body, buf)
		}
		if cap(resp.body.B) != initialCap {
			t.Fatalf("expected resp.body capacity %d to be preserved after timeout, got %d", initialCap, cap(resp.body.B))
		}

		// Unblock the slow handler so the worker finishes reading and the pipeline connection is ready.
		close(slowCh)

		// Subsequent request reuses the exact same retained buffer without reallocation.
		req.SetRequestURI(server.URL + "/fast")
		if err := client.DoTimeout(&req, resp, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if resp.body != buf {
			t.Fatalf("expected resp.body pointer to stay identical after subsequent request, got %p != %p", resp.body, buf)
		}
		if cap(resp.body.B) != initialCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(resp.body.B))
		}
		if !bytes.Equal(resp.Body(), fastPayload) {
			t.Fatalf("unexpected response body: %q", resp.Body())
		}

		// 2. Verify DoDeadline also preserves caller's retained buffer upon ErrTimeout.
		slowCh2 := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-slowCh2:
			default:
				close(slowCh2)
			}
		})
		server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				select {
				case <-slowCh2:
				case <-r.Context().Done():
				}
				_, _ = w.Write([]byte("slow-response"))
				return
			}
			_, _ = w.Write(fastPayload)
		}))
		t.Cleanup(server2.Close)

		client2 := &PipelineClient{
			Addr: strings.TrimPrefix(server2.URL, "http://"),
		}

		req.SetRequestURI(server2.URL + "/slow")
		err = client2.DoDeadline(&req, resp, time.Now().Add(25*time.Millisecond))
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout from DoDeadline, got %v", err)
		}
		if resp.body != buf {
			t.Fatalf("expected resp.body pointer to be preserved after DoDeadline timeout, got %p != %p", resp.body, buf)
		}
		if cap(resp.body.B) != initialCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(resp.body.B))
		}

		close(slowCh2)
		req.SetRequestURI(server2.URL + "/fast")
		if err := client2.DoDeadline(&req, resp, time.Now().Add(5*time.Second)); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if resp.body != buf {
			t.Fatalf("expected resp.body pointer to stay identical after subsequent DoDeadline, got %p != %p", resp.body, buf)
		}
		if cap(resp.body.B) != initialCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(resp.body.B))
		}
		if !bytes.Equal(resp.Body(), fastPayload) {
			t.Fatalf("unexpected response body: %q", resp.Body())
		}

		// 3. Dynamically acquired buffer from a successful call remains retained across a timeout.
		respDyn := AcquireResponse()
		defer ReleaseResponse(respDyn)
		respDyn.KeepBodyBuffer = true

		slowCh3 := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-slowCh3:
			default:
				close(slowCh3)
			}
		})
		server3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				select {
				case <-slowCh3:
				case <-r.Context().Done():
				}
				_, _ = w.Write([]byte("slow-response"))
				return
			}
			_, _ = w.Write(payload)
		}))
		t.Cleanup(server3.Close)

		client3 := &PipelineClient{
			Addr: strings.TrimPrefix(server3.URL, "http://"),
		}

		req.SetRequestURI(server3.URL + "/fast")
		if err := client3.DoTimeout(&req, respDyn, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		dynBuf := respDyn.body
		if dynBuf == nil || cap(dynBuf.B) <= 1024 {
			t.Fatalf("expected respDyn.body capacity > 1024, got %v", dynBuf)
		}
		dynCap := cap(dynBuf.B)

		req.SetRequestURI(server3.URL + "/slow")
		err = client3.DoTimeout(&req, respDyn, 25*time.Millisecond)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if respDyn.body != dynBuf {
			t.Fatalf("expected dynamically acquired respDyn.body to be preserved after ErrTimeout, got %p != %p", respDyn.body, dynBuf)
		}
		if cap(respDyn.body.B) != dynCap {
			t.Fatalf("expected capacity %d to be preserved after timeout, got %d", dynCap, cap(respDyn.body.B))
		}

		close(slowCh3)
		req.SetRequestURI(server3.URL + "/fast")
		if err := client3.DoTimeout(&req, respDyn, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if respDyn.body != dynBuf {
			t.Fatalf("expected respDyn.body pointer to stay identical across calls, got %p != %p", respDyn.body, dynBuf)
		}
		if cap(respDyn.body.B) != dynCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", dynCap, cap(respDyn.body.B))
		}
	})

	t.Run("PipelineClientRequestBodyPreserved", func(t *testing.T) {
		payload := bytes.Repeat([]byte("k"), 65536)
		for _, keep := range []bool{true, false} {
			t.Run(fmt.Sprintf("KeepBodyBuffer=%v", keep), func(t *testing.T) {
				slow := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(body, payload) {
						t.Error("unexpected request body")
					}
					if r.URL.Path == "/slow" {
						<-slow
					}
				}))
				defer server.Close()
				client := PipelineClient{Addr: server.Listener.Addr().String()}

				req := AcquireRequest()
				defer ReleaseRequest(req)
				req.Header.SetMethod(MethodPost)
				req.SetRequestURI(server.URL)
				req.KeepBodyBuffer = keep
				req.SetBody(payload)
				buf := req.body
				body := buf.B
				if !keep {
					// Without KeepBodyBuffer, only calling Body exposes the buffer.
					body = req.Body()
				}
				checkBody := func() {
					t.Helper()
					if req.KeepBodyBuffer != keep || req.body != buf || cap(buf.B) != cap(body) {
						t.Fatal("request body buffer or retention setting changed")
					}
					if !bytes.Equal(buf.B, payload) || &buf.B[0] != &body[0] {
						t.Fatal("request body slice changed")
					}
				}

				var resp Response
				if err := client.Do(req, &resp); err != nil {
					t.Fatal(err)
				}
				checkBody()

				if err := client.DoTimeout(req, &resp, 5*time.Second); err != nil {
					t.Fatal(err)
				}
				checkBody()

				req.SetRequestURI(server.URL + "/slow")
				err := client.DoDeadline(req, &resp, time.Now().Add(25*time.Millisecond))
				close(slow)
				if !errors.Is(err, ErrTimeout) {
					t.Fatalf("expected ErrTimeout, got %v", err)
				}
				checkBody()

				req.SetRequestURI(server.URL)
				if err := client.DoDeadline(req, &resp, time.Now().Add(5*time.Second)); err != nil {
					t.Fatal(err)
				}
				checkBody()

				// Reset clears exposure, so only KeepBodyBuffer retains the new buffer.
				req.ResetBody()
				req.SetBody(payload)
				if err := client.DoTimeout(req, &resp, 5*time.Second); err != nil {
					t.Fatal(err)
				}
				if (req.body != nil) != keep {
					t.Fatalf("unexpected buffer retention after reset with KeepBodyBuffer=%v", keep)
				}
			})
		}
	})

	t.Run("PipelineClientRequestBodyPreservedStreamed", func(t *testing.T) {
		slowCh := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-slowCh:
			default:
				close(slowCh)
			}
		})

		reqPayload64 := bytes.Repeat([]byte("k"), 65536)
		streamPayload32 := bytes.Repeat([]byte("s"), 32768)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path == "/slow" {
				select {
				case <-slowCh:
				case <-r.Context().Done():
				}
				_, _ = w.Write([]byte("slow-done"))
				return
			}
			if !bytes.Equal(body, reqPayload64) && !bytes.Equal(body, streamPayload32) {
				http.Error(w, "body mismatch", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(server.Close)

		client := &PipelineClient{
			Addr: strings.TrimPrefix(server.URL, "http://"),
		}

		// 1. Preallocate 64 KB buffer on req with KeepBodyBuffer=true and verify Do preserves it with SetBodyStream.
		req := AcquireRequest()
		defer ReleaseRequest(req)
		req.Header.SetMethod(MethodPost)
		req.SetRequestURI(server.URL)
		req.KeepBodyBuffer = true
		req.SetBody(reqPayload64)
		buf := req.body
		initialCap := cap(buf.B)

		resp := AcquireResponse()
		defer ReleaseResponse(resp)

		req.SetBodyStream(bytes.NewReader(streamPayload32), len(streamPayload32))
		if req.body != buf {
			t.Fatalf("expected req.body to remain attached after SetBodyStream, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d after SetBodyStream, got %d", initialCap, cap(req.body.B))
		}

		if err := client.Do(req, resp); err != nil {
			t.Fatalf("unexpected pipeline request error from Do: %v", err)
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to be preserved after Do, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}

		// 2. Verify PipelineClient.DoTimeout preserves req.body address and capacity on streamed success.
		req.SetBodyStream(bytes.NewReader(streamPayload32), len(streamPayload32))
		if err := client.DoTimeout(req, resp, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error from DoTimeout: %v", err)
		}
		if !req.KeepBodyBuffer {
			t.Fatalf("expected req.KeepBodyBuffer to remain true")
		}
		if req.body == nil {
			t.Fatalf("expected req.body to be non-nil after DoTimeout success")
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to be preserved after DoTimeout success, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}

		// 3. Alternate from streamed to buffered request; verify buffer is reused without reallocation.
		req.SetBody(reqPayload64)
		if req.body != buf {
			t.Fatalf("expected req.body pointer to stay identical for buffered request, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}
		if err := client.DoTimeout(req, resp, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error from DoTimeout buffered: %v", err)
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to be preserved after DoTimeout buffered, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}

		// 4. Verify PipelineClient.DoTimeout preserves req.body address and capacity on streamed ErrTimeout.
		req.SetRequestURI(server.URL + "/slow")
		req.SetBodyStream(bytes.NewReader(streamPayload32), len(streamPayload32))
		err := client.DoTimeout(req, resp, 25*time.Millisecond)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout, got %v", err)
		}
		if !req.KeepBodyBuffer {
			t.Fatalf("expected req.KeepBodyBuffer to remain true after timeout")
		}
		if req.body == nil {
			t.Fatalf("expected req.body to be non-nil after DoTimeout timeout")
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to be preserved after DoTimeout timeout, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d to be preserved after timeout, got %d", initialCap, cap(req.body.B))
		}

		close(slowCh)

		// 5. Subsequent buffered request reuses the exact same request buffer.
		req.SetRequestURI(server.URL)
		req.SetBody(reqPayload64)
		if req.body != buf {
			t.Fatalf("expected req.body pointer to stay identical after timeout, got %p != %p", req.body, buf)
		}
		if err := client.DoTimeout(req, resp, 5*time.Second); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to stay identical after subsequent DoTimeout, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}

		// 6. Verify PipelineClient.DoDeadline preserves req.body address and capacity on streamed success.
		req.SetBodyStream(bytes.NewReader(streamPayload32), len(streamPayload32))
		if err := client.DoDeadline(req, resp, time.Now().Add(5*time.Second)); err != nil {
			t.Fatalf("unexpected pipeline request error from DoDeadline: %v", err)
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to be preserved after DoDeadline success, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}

		// 7. Alternate from streamed to buffered request under DoDeadline.
		req.SetBody(reqPayload64)
		if req.body != buf {
			t.Fatalf("expected req.body pointer to stay identical for buffered request, got %p != %p", req.body, buf)
		}
		if err := client.DoDeadline(req, resp, time.Now().Add(5*time.Second)); err != nil {
			t.Fatalf("unexpected pipeline request error from DoDeadline buffered: %v", err)
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to be preserved after DoDeadline buffered, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected req.body capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}

		// 8. Verify PipelineClient.DoDeadline preserves req.body address and capacity on streamed ErrTimeout.
		slowCh2 := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-slowCh2:
			default:
				close(slowCh2)
			}
		})
		server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path == "/slow" {
				select {
				case <-slowCh2:
				case <-r.Context().Done():
				}
				_, _ = w.Write([]byte("slow-done"))
				return
			}
			if !bytes.Equal(body, reqPayload64) && !bytes.Equal(body, streamPayload32) {
				http.Error(w, "body mismatch", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(server2.Close)

		client2 := &PipelineClient{
			Addr: strings.TrimPrefix(server2.URL, "http://"),
		}

		req.SetRequestURI(server2.URL + "/slow")
		req.SetBodyStream(bytes.NewReader(streamPayload32), len(streamPayload32))
		err = client2.DoDeadline(req, resp, time.Now().Add(25*time.Millisecond))
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("expected ErrTimeout from DoDeadline, got %v", err)
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to be preserved after DoDeadline timeout, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}

		close(slowCh2)

		// 9. Subsequent buffered request under DoDeadline reuses the preserved buffer.
		req.SetRequestURI(server2.URL)
		req.SetBody(reqPayload64)
		if req.body != buf {
			t.Fatalf("expected req.body pointer to stay identical after timeout, got %p != %p", req.body, buf)
		}
		if err := client2.DoDeadline(req, resp, time.Now().Add(5*time.Second)); err != nil {
			t.Fatalf("unexpected pipeline request error: %v", err)
		}
		if req.body != buf {
			t.Fatalf("expected req.body pointer to stay identical after subsequent DoDeadline, got %p != %p", req.body, buf)
		}
		if cap(req.body.B) != initialCap {
			t.Fatalf("expected capacity %d to be preserved, got %d", initialCap, cap(req.body.B))
		}
	})
}

func TestResponseRawBodyCopyTo(t *testing.T) {
	t.Parallel()

	var resp Response

	expectedS := "test"
	body := []byte(expectedS)
	resp.SetBodyRaw(body)

	testResponseCopyTo(t, &resp)
}

func TestRequestRawBodyCopyTo(t *testing.T) {
	t.Parallel()

	var a Request

	body := []byte("test")
	a.SetBodyRaw(body)

	var b Request

	a.CopyTo(&b)

	testBodyWriteTo(t, &a, "test", true)
	testBodyWriteTo(t, &b, "test", true)
}

type testReader struct {
	read    chan int
	cb      chan struct{}
	onClose func() error
}

func (r *testReader) Read(b []byte) (int, error) {
	read := <-r.read

	if read == -1 {
		return 0, io.EOF
	}

	r.cb <- struct{}{}

	for i := range read {
		b[i] = 'x'
	}

	return read, nil
}

func (r *testReader) Close() error {
	if r.onClose != nil {
		return r.onClose()
	}
	return nil
}

func TestResponseImmediateHeaderFlushRegressionFixedLength(t *testing.T) {
	t.Parallel()

	var r Response

	expectedS := "aaabbbccc"
	buf := bytes.NewBufferString(expectedS)
	r.SetBodyStream(buf, len(expectedS))
	r.ImmediateHeaderFlush = true

	testBodyWriteTo(t, &r, expectedS, false)
}

func TestResponseImmediateHeaderFlushRegressionChunked(t *testing.T) {
	t.Parallel()

	var r Response

	expectedS := "aaabbbccc"
	buf := bytes.NewBufferString(expectedS)
	r.SetBodyStream(buf, -1)
	r.ImmediateHeaderFlush = true

	testBodyWriteTo(t, &r, expectedS, false)
}

type bodyReadFunc func([]byte) (int, error)

func (f bodyReadFunc) Read(p []byte) (int, error) {
	return f(p)
}

func TestFixedSizeBodyStreamLength(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		body   string
		size   int
		stream string
	}{
		{name: "empty"},
		{name: "short", body: "ab", size: 3},
		{name: "exact", body: "abc", size: 3},
		{name: "long-reader", body: "abcdef", size: 3},
		{name: "long-WriterTo", body: "abcdef", size: 3, stream: "bytes"},
		{name: "long-StringWriter", body: "abcdef", size: 3, stream: "strings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stream io.Reader
			switch tc.stream {
			case "bytes":
				stream = bytes.NewReader([]byte(tc.body))
			case "strings":
				stream = strings.NewReader(tc.body)
			default:
				stream = bodyReadFunc(strings.NewReader(tc.body).Read)
			}
			var wire bytes.Buffer
			w := bufio.NewWriter(struct{ io.Writer }{&wire})
			var bw *fixedSizeBodyWriter
			err := writeBodyFixedSize(w, stream, int64(tc.size), &bw)
			switch {
			case len(tc.body) < tc.size:
				if err == nil {
					t.Fatal("expected an error for a short body stream")
				}
			case len(tc.body) > tc.size:
				if !errors.Is(err, errBodyStreamTooLong) {
					t.Fatalf("write error = %v, want oversized stream error", err)
				}
			case err != nil:
				t.Fatal(err)
			}
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			if want := tc.body[:min(len(tc.body), tc.size)]; wire.String() != want {
				t.Fatalf("written body = %q, want %q", wire.String(), want)
			}
		})
	}
}

func TestResponseImmediateHeaderFlushFixedLength(t *testing.T) {
	t.Parallel()

	var r Response

	r.ImmediateHeaderFlush = true

	ch := make(chan int)
	cb := make(chan struct{})

	buf := &testReader{read: ch, cb: cb}

	r.SetBodyStream(buf, 3)

	w := &bytes.Buffer{}
	bb := bufio.NewWriter(w)

	bw := &r

	waitForIt := make(chan struct{})

	go func() {
		if err := bw.Write(bb); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		waitForIt <- struct{}{}
	}()

	ch <- 3

	if !strings.Contains(w.String(), "Content-Length: 3") {
		t.Fatalf("Expected headers to be flushed")
	}

	if strings.Contains(w.String(), "xxx") {
		t.Fatalf("Did not expect body to be written yet")
	}

	<-cb
	ch <- -1

	<-waitForIt
}

func TestResponseImmediateHeaderFlushFixedLengthSkipBody(t *testing.T) {
	t.Parallel()

	var r Response

	r.ImmediateHeaderFlush = true
	r.SkipBody = true

	ch := make(chan int)
	cb := make(chan struct{})

	buf := &testReader{read: ch, cb: cb}

	r.SetBodyStream(buf, 0)

	w := &bytes.Buffer{}
	bb := bufio.NewWriter(w)

	var headersOnClose string
	buf.onClose = func() error {
		headersOnClose = w.String()
		return nil
	}

	bw := &r

	if err := bw.Write(bb); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	if !strings.Contains(headersOnClose, "Content-Length: 0") {
		t.Fatalf("Expected headers to be eagerly flushed")
	}
}

func TestResponseImmediateHeaderFlushChunked(t *testing.T) {
	t.Parallel()

	var r Response

	r.ImmediateHeaderFlush = true

	ch := make(chan int)
	cb := make(chan struct{})

	buf := &testReader{read: ch, cb: cb}

	r.SetBodyStream(buf, -1)

	w := &bytes.Buffer{}
	bb := bufio.NewWriter(w)

	bw := &r

	waitForIt := make(chan struct{})

	go func() {
		if err := bw.Write(bb); err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		waitForIt <- struct{}{}
	}()

	ch <- 3

	if !strings.Contains(w.String(), "Transfer-Encoding: chunked") {
		t.Fatalf("Expected headers to be flushed")
	}

	if strings.Contains(w.String(), "xxx") {
		t.Fatalf("Did not expect body to be written yet")
	}

	<-cb
	ch <- -1

	<-waitForIt
}

func TestResponseImmediateHeaderFlushChunkedNoBody(t *testing.T) {
	t.Parallel()

	var r Response

	r.ImmediateHeaderFlush = true
	r.SkipBody = true

	ch := make(chan int)
	cb := make(chan struct{})

	buf := &testReader{read: ch, cb: cb}

	r.SetBodyStream(buf, -1)

	w := &bytes.Buffer{}
	bb := bufio.NewWriter(w)

	var headersOnClose string
	buf.onClose = func() error {
		headersOnClose = w.String()
		return nil
	}

	bw := &r

	if err := bw.Write(bb); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	if !strings.Contains(headersOnClose, "Transfer-Encoding: chunked") {
		t.Fatalf("Expected headers to be eagerly flushed")
	}
}

type ErroneousBodyStream struct {
	errOnRead  bool
	errOnClose bool
}

func (ebs *ErroneousBodyStream) Read(p []byte) (n int, err error) {
	if ebs.errOnRead {
		panic("reading erroneous body stream")
	}
	return 0, io.EOF
}

func (ebs *ErroneousBodyStream) Close() error {
	if ebs.errOnClose {
		panic("closing erroneous body stream")
	}
	return nil
}

func TestResponseBodyStreamErrorOnPanicDuringRead(t *testing.T) {
	t.Parallel()
	var resp Response
	var w bytes.Buffer
	bw := bufio.NewWriter(&w)

	ebs := &ErroneousBodyStream{errOnRead: true, errOnClose: false}
	resp.SetBodyStream(ebs, 42)
	err := resp.Write(bw)
	if err == nil {
		t.Fatalf("expected error when writing response.")
	}
	e, ok := err.(*ErrBodyStreamWritePanic)
	if !ok {
		t.Fatalf("expected error struct to be *ErrBodyStreamWritePanic, got: %+v.", e)
	}
	if e.Error() != "panic while writing body stream: reading erroneous body stream" {
		t.Fatalf("unexpected error value, got: %+v.", e.Error())
	}
}

func TestResponseBodyStreamErrorOnPanicDuringClose(t *testing.T) {
	t.Parallel()
	var resp Response
	var w bytes.Buffer
	bw := bufio.NewWriter(&w)

	ebs := &ErroneousBodyStream{errOnRead: false, errOnClose: true}
	resp.SetBodyStream(ebs, 42)
	err := resp.Write(bw)
	if err == nil {
		t.Fatalf("expected error when writing response.")
	}
	e, ok := err.(*ErrBodyStreamWritePanic)
	if !ok {
		t.Fatalf("expected error struct to be *ErrBodyStreamWritePanic, got: %+v.", e)
	}
	if e.Error() != "panic while writing body stream: closing erroneous body stream" {
		t.Fatalf("unexpected error value, got: %+v.", e.Error())
	}
}

func TestResponseBodyStream(t *testing.T) {
	t.Parallel()
	chunkedResp := "HTTP/1.1 200 OK\r\n" + "Transfer-Encoding: chunked\r\n" + "\r\n" + "6\r\n123456\r\n" + "7\r\n1234567\r\n" + "0\r\n\r\n"
	simpleResp := "HTTP/1.1 200 OK\r\n" + "Content-Length: 9\r\n" + "\r\n" + "123456789"
	t.Run("read chunked response", func(t *testing.T) {
		response := AcquireResponse()
		response.StreamBody = true
		if err := response.Read(bufio.NewReader(bytes.NewBufferString(chunkedResp))); err != nil {
			t.Fatalf("parse response find err: %v", err)
		}
		defer func() {
			if err := response.closeBodyStream(nil); err != nil {
				t.Fatalf("close body stream err: %v", err)
			}
		}()
		body, err := io.ReadAll(response.bodyStream)
		if err != nil {
			t.Fatalf("read body stream err: %v", err)
		}
		if string(body) != "1234561234567" {
			t.Fatalf("unexpected body content, got: %#v, want: %#v", string(body), "1234561234567")
		}
	})
	t.Run("read fixed-length response", func(t *testing.T) {
		for _, maxBodySize := range []int{0, 8, 20} {
			t.Run(fmt.Sprintf("maxBodySize=%d", maxBodySize), func(t *testing.T) {
				resp := AcquireResponse()
				defer ReleaseResponse(resp)
				resp.StreamBody = true
				if err := resp.ReadLimitBody(bufio.NewReader(bytes.NewBufferString(simpleResp)), maxBodySize); err != nil {
					t.Fatalf("read limit body err: %v", err)
				}
				if _, ok := resp.BodyStream().(*requestStream); !ok {
					t.Fatalf("unexpected body stream type %T", resp.BodyStream())
				}
				if body := resp.bodyBytes(); len(body) != 0 {
					t.Fatalf("response body was buffered: %q", body)
				}
				content, err := io.ReadAll(resp.BodyStream())
				if err != nil {
					t.Fatalf("read body stream err: %v", err)
				}
				if string(content) != "123456789" {
					t.Fatalf("unexpected body content, got: %#v, want: %#v", string(content), "123456789")
				}
				if err := resp.CloseBodyStream(); err != nil {
					t.Fatalf("close body stream err: %v", err)
				}
			})
		}
	})
	t.Run("truncated fixed-length response", func(t *testing.T) {
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.StreamBody = true
		response := "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\n1234"
		if err := resp.Read(bufio.NewReader(bytes.NewBufferString(response))); err != nil {
			t.Fatalf("read response headers err: %v", err)
		}
		if _, err := io.ReadAll(resp.BodyStream()); err != io.ErrUnexpectedEOF {
			t.Fatalf("unexpected body stream error: %v; want %v", err, io.ErrUnexpectedEOF)
		}
	})
	t.Run("fixed-length stream keeps original framing", func(t *testing.T) {
		resp := AcquireResponse()
		defer ReleaseResponse(resp)
		resp.StreamBody = true
		if err := resp.Read(bufio.NewReader(bytes.NewBufferString(simpleResp))); err != nil {
			t.Fatalf("read response headers err: %v", err)
		}
		resp.Header.SetContentLength(1)
		body, err := io.ReadAll(resp.BodyStream())
		if err != nil {
			t.Fatalf("read body stream err: %v", err)
		}
		if string(body) != "123456789" {
			t.Fatalf("unexpected body content, got: %#v, want: %#v", string(body), "123456789")
		}
	})
	t.Run("copy streamed response after reading body", func(t *testing.T) {
		var resp Response
		resp.StreamBody = true
		if err := resp.Read(bufio.NewReader(bytes.NewBufferString(simpleResp))); err != nil {
			t.Fatalf("read response headers err: %v", err)
		}

		var dst Response
		resp.CopyTo(&dst)
		if body := dst.Body(); len(body) != 0 {
			t.Fatalf("CopyTo copied an unread body stream: %q", body)
		}

		if body := resp.Body(); string(body) != "123456789" {
			t.Fatalf("unexpected drained body %q", body)
		}
		resp.CopyTo(&dst)
		if body := string(dst.Body()); body != "123456789" {
			t.Fatalf("CopyTo did not copy the buffered body: %q", body)
		}
	})
	t.Run("http client", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Query().Get("chunked") == "true" {
				for x := range 10 {
					time.Sleep(time.Millisecond)
					writer.Write([]byte(strconv.Itoa(x))) //nolint:errcheck
					writer.(http.Flusher).Flush()         //nolint:forcetypeassert
				}
				return
			}
			writer.Write([]byte(`hello world`)) //nolint:errcheck
		}))

		t.Cleanup(server.Close)

		t.Run("normal request", func(t *testing.T) {
			t.Parallel()

			client := Client{StreamResponseBody: true}
			resp := AcquireResponse()
			request := AcquireRequest()
			request.SetRequestURI(server.URL)
			if err := client.Do(request, resp); err != nil {
				t.Fatal(err)
			}
			stream := resp.BodyStream()
			defer func() {
				ReleaseResponse(resp)
			}()
			content, _ := io.ReadAll(stream)
			if string(content) != "hello world" {
				t.Fatalf("unexpected body content, got: %#v, want: %#v", string(content), "hello world")
			}
		})

		t.Run("limit response body size", func(t *testing.T) {
			t.Parallel()

			client := Client{StreamResponseBody: true, MaxResponseBodySize: 20}
			resp := AcquireResponse()
			request := AcquireRequest()
			request.SetRequestURI(server.URL)
			if err := client.Do(request, resp); err != nil {
				t.Fatal(err)
			}
			stream := resp.BodyStream()
			defer func() {
				if err := resp.CloseBodyStream(); err != nil {
					t.Fatalf("close stream err: %v", err)
				}
			}()
			content, _ := io.ReadAll(stream)
			if string(content) != "hello world" {
				t.Fatalf("unexpected body content, got: %#v, want: %#v", string(content), "hello world")
			}
		})

		t.Run("chunked", func(t *testing.T) {
			t.Parallel()

			client := Client{StreamResponseBody: true}
			resp := AcquireResponse()
			request := AcquireRequest()
			request.SetRequestURI(server.URL + "?chunked=true")
			if err := client.Do(request, resp); err != nil {
				t.Fatal(err)
			}
			stream := resp.BodyStream()
			defer func() {
				if err := resp.CloseBodyStream(); err != nil {
					t.Fatalf("close stream err: %v", err)
				}
			}()
			content, _ := io.ReadAll(stream)
			if string(content) != "0123456789" {
				t.Fatalf("unexpected body content, got: %#v, want: %#v", string(content), "0123456789")
			}
		})

		t.Run("direct close with error releases client stream", func(t *testing.T) {
			t.Parallel()

			client := Client{StreamResponseBody: true, MaxConnsPerHost: 1}
			resp := AcquireResponse()
			defer ReleaseResponse(resp)
			request := AcquireRequest()
			defer ReleaseRequest(request)
			request.SetRequestURI(server.URL + "?chunked=true")
			if err := client.Do(request, resp); err != nil {
				t.Fatal(err)
			}
			stream, ok := resp.BodyStream().(ReadCloserWithError)
			if !ok {
				t.Fatalf("unexpected body stream type %T", resp.BodyStream())
			}
			if err := stream.CloseWithError(errors.New("client closed")); err != nil {
				t.Fatalf("close body stream err: %v", err)
			}
			if err := stream.CloseWithError(errors.New("client closed again")); err != nil {
				t.Fatalf("close body stream twice err: %v", err)
			}

			resp2 := AcquireResponse()
			defer ReleaseResponse(resp2)
			request2 := AcquireRequest()
			defer ReleaseRequest(request2)
			request2.SetRequestURI(server.URL)
			if err := client.Do(request2, resp2); err != nil {
				t.Fatalf("second request err: %v", err)
			}
		})

		t.Run("compressed write releases client stream", func(t *testing.T) {
			t.Parallel()

			client := Client{StreamResponseBody: true, MaxConnsPerHost: 1}

			resp := AcquireResponse()
			defer ReleaseResponse(resp)
			request := AcquireRequest()
			defer ReleaseRequest(request)

			request.SetRequestURI(server.URL)
			if err := client.Do(request, resp); err != nil {
				t.Fatal(err)
			}

			bw := bufio.NewWriter(io.Discard)
			if err := resp.WriteGzip(bw); err != nil {
				t.Fatalf("write gzip response err: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("flush gzip response err: %v", err)
			}

			resp2 := AcquireResponse()
			defer ReleaseResponse(resp2)
			request2 := AcquireRequest()
			defer ReleaseRequest(request2)

			request2.SetRequestURI(server.URL)
			if err := client.Do(request2, resp2); err != nil {
				t.Fatalf("second request err: %v", err)
			}
		})

		t.Run("identity", func(t *testing.T) {
			t.Parallel()

			client := Client{StreamResponseBody: true, DisablePathNormalizing: true}
			resp := AcquireResponse()
			request := AcquireRequest()
			request.SetRequestURI(server.URL + "?foo=bar")
			if err := client.Do(request, resp); err != nil {
				t.Fatal(err)
			}
			stream := resp.BodyStream()
			defer func() {
				if err := resp.CloseBodyStream(); err != nil {
					t.Fatalf("close stream err: %v", err)
				}
			}()
			content, err := io.ReadAll(stream)
			if err != nil {
				t.Fatal(err)
			}
			if string(content) != "hello world" {
				t.Fatalf("unexpected body content, got: %#v, want: %#v", string(content), "hello world")
			}
		})
	})
}

func TestResponseCompressedBodyStreamReadError(t *testing.T) {
	t.Parallel()

	var resp Response
	body := io.MultiReader(strings.NewReader("partial body"), iotest.ErrReader(io.ErrUnexpectedEOF))
	resp.SetBodyStream(body, -1)
	resp.gzipBody(CompressDefaultCompression)

	var wire bytes.Buffer
	bw := bufio.NewWriter(&wire)
	if err := resp.Write(bw); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("response write error = %v, want unexpected EOF", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if bytes.HasSuffix(wire.Bytes(), []byte("0\r\n\r\n")) {
		t.Error("incomplete response ended with the final chunk")
	}
}

func TestBoundedCompressedBodyStreamError(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"Read", "WriteTo"} {
		t.Run(method, func(t *testing.T) {
			source := newStreamPipe()
			stream := newCompressedBodyStream(source, 0, func(*bufio.Writer, io.Reader, int) error {
				return io.ErrUnexpectedEOF
			})
			defer stream.Close()
			var err error
			if method == "Read" {
				_, err = io.ReadAll(stream)
			} else {
				_, err = io.Copy(io.Discard, stream)
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("%s error = %v, want unexpected EOF", method, err)
			}
		})
	}
}

func TestResponseCompressedBodyStreamCloseClosesOriginal(t *testing.T) {
	t.Parallel()

	bodyStream := &blockingCloseReader{
		closed: make(chan struct{}),
	}

	var resp Response
	resp.Header.SetContentType("text/plain")
	resp.SetBodyStream(bodyStream, -1)
	resp.gzipBody(CompressDefaultCompression)

	if err := resp.CloseBodyStream(); err != nil {
		t.Fatalf("unexpected close error: %v", err)
	}

	select {
	case <-bodyStream.closed:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for original body stream close")
	}
}

func TestResponseCompressedBodyStreamCloseKeepsWriteError(t *testing.T) {
	t.Parallel()

	readCh := make(chan struct{})
	closeErrCh := make(chan error, 1)
	bodyStream := newCloseReaderWithError(&gatedReader{
		readCh: readCh,
		data:   []byte(strings.Repeat("body", 1024)),
	}, func(err error) error {
		closeErrCh <- err
		return nil
	})

	var resp Response
	resp.Header.SetContentType("text/plain")
	resp.SetBodyStream(bodyStream, -1)
	resp.gzipBody(CompressDefaultCompression)
	// Compression starts with the first read.
	_, _ = resp.BodyStream().Read(nil)

	if err := resp.CloseBodyStream(); err != nil {
		t.Fatalf("unexpected close error: %v", err)
	}
	close(readCh)

	select {
	case err := <-closeErrCh:
		if err == nil {
			t.Fatalf("unexpected nil close error")
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for original body stream close")
	}
}

// A panic of the body stream is the stream's failure for a compressed body
// too, whose stream is read and closed on the compressor's goroutine: the
// write fails with *ErrBodyStreamWritePanic, as it does for a body that
// isn't compressed. Each response is written in a child process of its own,
// which a panic nothing recovers ends.
func TestResponseCompressedBodyStreamPanic(t *testing.T) {
	for _, panics := range []string{"Read", "Close"} {
		for _, method := range []string{"Write", "BodyWriteTo"} {
			t.Run(panics+"In"+method, func(t *testing.T) {
				if !inChildProcess(t) {
					return
				}
				var closes atomic.Int32
				var bodyStream io.Reader = panicBodyReader{}
				if panics == "Close" {
					bodyStream = panicBodyCloser{strings.NewReader(strings.Repeat("body", 1024)), &closes}
				}
				var resp Response
				resp.Header.SetContentType("text/plain")
				resp.SetBodyStream(bodyStream, -1)
				resp.gzipBody(CompressDefaultCompression)
				var err error
				if method == "Write" {
					err = resp.Write(bufio.NewWriter(io.Discard))
				} else {
					err = resp.BodyWriteTo(io.Discard)
				}
				if _, ok := errors.AsType[*ErrBodyStreamWritePanic](err); !ok {
					t.Errorf("a body stream whose %s panics: %s returned %v, want *ErrBodyStreamWritePanic", panics, method, err)
				}
				// A Close that panicked isn't tried again.
				if panics == "Close" && closes.Load() != 1 {
					t.Errorf("the body stream was closed %d times, want once", closes.Load())
				}
			})
		}
	}
}

// A body stream's Close may return what an earlier write of the application
// failed with, an *ErrBodyStreamWritePanic among it. That is a Close error
// like any other, which doesn't fail BodyWriteTo: only a panic of this
// write's does.
func TestResponseBodyWriteToIgnoresPanicErrorFromClose(t *testing.T) {
	t.Parallel()

	earlier := fmt.Errorf("an earlier write: %w", &ErrBodyStreamWritePanic{error: errors.New("boom")})
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("compressed=%v", compressed), func(t *testing.T) {
			t.Parallel()

			var resp Response
			resp.Header.SetContentType("text/plain")
			resp.SetBodyStream(errorCloser{strings.NewReader(strings.Repeat("body", 1024)), earlier}, -1)
			if compressed {
				resp.gzipBody(CompressDefaultCompression)
			}
			if err := resp.BodyWriteTo(io.Discard); err != nil {
				t.Fatalf("BodyWriteTo returned %v for a body it wrote, want nil", err)
			}
		})
	}
}

// errorCloser is a body stream whose Close returns err.
type errorCloser struct {
	io.Reader

	err error
}

func (c errorCloser) Close() error { return c.err }

type panicBodyReader struct{}

func (panicBodyReader) Read([]byte) (int, error) { panic("read boom") }

// panicBodyCloser is a body stream whose Close panics, and counts.
type panicBodyCloser struct {
	io.Reader

	closes *atomic.Int32
}

func (c panicBodyCloser) Close() error {
	c.closes.Add(1)
	panic("close boom")
}

// inChildProcess runs the calling test or subtest once more in a child
// process and reports whether this is that process. A panic nothing recovers
// ends the child, and fails the test in the parent with the child's output.
func inChildProcess(t *testing.T) bool {
	t.Helper()
	const env = "FASTHTTP_TEST_CHILD_PROCESS"
	if os.Getenv(env) == t.Name() {
		return true
	}
	// Each element of the name is matched on its own.
	pattern := "^" + strings.ReplaceAll(t.Name(), "/", "$/^") + "$"
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run="+pattern, "-test.timeout=30s")
	cmd.Env = append(os.Environ(), env+"="+t.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("in a child process: %v\n%s", err, output)
	}
	return false
}

func TestResponseCompressedBodyStreamCloseDoesNotReleaseRequestStreamBeforeReadDone(t *testing.T) {
	t.Parallel()

	reader := &blockingOnceReader{
		reading: make(chan struct{}),
		unblock: make(chan struct{}),
	}

	var bodyBuf bytebufferpool.ByteBuffer
	rs := acquireRequestStream(&bodyBuf, bufio.NewReader(reader), fixedRequestStreamHeader{contentLength: 1})

	var resp Response
	resp.Header.SetContentType("text/plain")
	resp.SetBodyStream(rs, -1)
	resp.gzipBody(CompressDefaultCompression)
	compressedStream := resp.bodyStream.(*compressedBodyStream) //nolint:forcetypeassert
	// Compression starts with the first read.
	_, _ = compressedStream.Read(nil)

	select {
	case <-reader.reading:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for request stream read")
	}

	if err := resp.CloseBodyStream(); err != nil {
		t.Fatalf("unexpected close error: %v", err)
	}
	select {
	case <-compressedStream.done:
		t.Fatal("compression finished before its body read was unblocked")
	default:
	}

	close(reader.unblock)
	select {
	case <-compressedStream.done:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for compressed stream cleanup")
	}
}

func TestResponseCompressedBodyStreamCloseDuringFileRead(t *testing.T) {
	t.Parallel()

	for _, size := range []int{2, maxSmallFileSize + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "file.txt"), bytes.Repeat([]byte("x"), size), 0o600); err != nil {
				t.Fatal(err)
			}
			var ctx RequestCtx
			ctx.Request.SetRequestURI("/file.txt")
			(&FS{Root: dir, SkipCache: true}).NewRequestHandler()(&ctx)
			ctx.Response.gzipBody(CompressDefaultCompression)
			stream := ctx.Response.BodyStream().(*compressedBodyStream) //nolint:forcetypeassert

			var ff *fsFile
			switch r := stream.bodyStream.(type) {
			case *fsSmallFileReader:
				ff = r.ff
			case *bigFileReader:
				ff = r.ff
			default:
				t.Fatalf("unexpected file reader %T", r)
			}

			reading := make(chan struct{})
			resume := make(chan struct{})
			var readErr error
			stream.compress = func(_ *bufio.Writer, r io.Reader, _ int) error {
				var b [1]byte
				_, readErr = io.ReadFull(r, b[:])
				close(reading)
				<-resume
				if readErr == nil {
					_, readErr = io.ReadFull(r, b[:])
				}
				return readErr
			}
			_, _ = stream.Read(nil)
			<-reading
			closeErr := ctx.Response.CloseBodyStream()
			close(resume)
			<-stream.done
			if closeErr != nil || readErr != nil {
				t.Fatalf("close error = %v, file read error = %v", closeErr, readErr)
			}
			if ff.readersCount != 0 {
				t.Fatalf("file still has %d readers after compression finished", ff.readersCount)
			}
		})
	}
}

// A body stream may finish the trailers as it ends: under compression it is
// still read only while the response is written, after the headers.
func TestResponseCompressedBodyStreamSetsTrailersAtEOF(t *testing.T) {
	t.Parallel()

	var resp Response
	resp.Header.SetContentType("text/plain")
	resp.Header.Set(HeaderTrailer, "X-Sum")
	resp.SetBodyStream(&trailerAtEOF{r: strings.NewReader("body"), h: &resp.Header}, -1)
	resp.gzipBody(CompressDefaultCompression)

	var got Response
	if err := got.Read(bufio.NewReader(strings.NewReader(resp.String()))); err != nil {
		t.Fatal(err)
	}
	if v := got.Header.Peek("X-Sum"); string(v) != "1" {
		t.Fatalf("X-Sum = %q, want 1", v)
	}
}

type trailerAtEOF struct {
	r io.Reader
	h *ResponseHeader
}

func (b *trailerAtEOF) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		b.h.Set("X-Sum", "1")
	}
	return n, err
}

type blockingCloseReader struct {
	closeOnce sync.Once
	closed    chan struct{}
}

func (r *blockingCloseReader) Read(p []byte) (int, error) {
	<-r.closed
	return 0, io.EOF
}

func (r *blockingCloseReader) Close() error {
	r.closeOnce.Do(func() {
		close(r.closed)
	})
	return nil
}

type gatedReader struct {
	readCh <-chan struct{}
	data   []byte
	done   bool
}

func (r *gatedReader) Read(p []byte) (int, error) {
	<-r.readCh
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	return copy(p, r.data), nil
}

type fixedRequestStreamHeader struct {
	contentLength int
}

func (h fixedRequestStreamHeader) ContentLength() int {
	return h.contentLength
}

func (fixedRequestStreamHeader) ReadTrailer(r *bufio.Reader) error {
	return nil
}

func TestRequestBodyTruncatedStreamKeepsPartialBody(t *testing.T) {
	t.Parallel()

	var req Request
	req.Header.SetContentLength(9)
	req.bodyStream = acquireRequestStream(
		req.bodyBuffer(),
		bufio.NewReader(strings.NewReader("1234")),
		&req.Header,
	)

	if body := string(req.Body()); body != "1234" {
		t.Fatalf("unexpected request body %q; want partial body %q", body, "1234")
	}
}

func TestRequestBodyFromTruncatedResponseStream(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"Body", "SwapBody"} {
		t.Run(method, func(t *testing.T) {
			var resp Response
			resp.StreamBody = true
			if err := resp.Read(bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\n123"))); err != nil {
				t.Fatal(err)
			}
			defer resp.Reset()

			var req Request
			req.SetBodyStream(resp.BodyStream(), resp.Header.ContentLength())
			var body []byte
			if method == "Body" {
				body = req.Body()
			} else {
				body = req.SwapBody(nil)
			}
			if string(body) != io.ErrUnexpectedEOF.Error() {
				t.Fatalf("got %q, want %q", body, io.ErrUnexpectedEOF)
			}
		})
	}
}

func TestAcquireRequestStreamAllocations(t *testing.T) {
	var bodyBuf bytebufferpool.ByteBuffer
	reader := bufio.NewReader(bytes.NewReader(nil))
	header := fixedRequestStreamHeader{contentLength: 0}
	allocs := testing.AllocsPerRun(1000, func() {
		rs := acquireRequestStream(&bodyBuf, reader, header)
		releaseRequestStream(rs)
	})
	if allocs != 0 {
		t.Fatalf("unexpected allocations per request stream acquire: %v", allocs)
	}
}

func TestReleasedRequestStreamReadPanics(t *testing.T) {
	var bodyBuf bytebufferpool.ByteBuffer
	rs := acquireRequestStream(
		&bodyBuf,
		bufio.NewReader(bytes.NewReader(nil)),
		fixedRequestStreamHeader{contentLength: 0},
	)
	releaseRequestStream(rs)

	defer func() {
		if recover() == nil {
			t.Fatal("reading a released request stream did not panic")
		}
	}()
	_, _ = rs.Read(make([]byte, 1))
}

type blockingOnceReader struct {
	reading   chan struct{}
	unblock   chan struct{}
	readOnce  sync.Once
	valueOnce sync.Once
}

func (r *blockingOnceReader) Read(p []byte) (int, error) {
	r.readOnce.Do(func() {
		close(r.reading)
	})
	<-r.unblock

	wrote := false
	r.valueOnce.Do(func() {
		p[0] = 'x'
		wrote = true
	})
	if !wrote {
		return 0, io.EOF
	}
	return 1, nil
}

func TestRequestMultipartFormPipeEmptyFormField(t *testing.T) {
	t.Parallel()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	errs := make(chan error, 1)

	go func() {
		defer func() {
			err := mw.Close()
			if err != nil {
				errs <- err
			}
			err = pw.Close()
			if err != nil {
				errs <- err
			}
			close(errs)
		}()

		if err := mw.WriteField("emptyField", ""); err != nil {
			errs <- err
		}
	}()

	var b bytes.Buffer
	bw := bufio.NewWriter(&b)
	err := writeBodyChunked(bw, pr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err = bw.Write(strCRLF); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err = bw.Flush(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for e := range errs {
		t.Fatalf("unexpected error in goroutine multiwriter: %v", e)
	}

	testRequestMultipartFormPipeEmptyFormField(t, mw.Boundary(), b.Bytes(), 1)
}

func testRequestMultipartFormPipeEmptyFormField(t *testing.T, boundary string, formData []byte, partsCount int) []byte {
	s := fmt.Sprintf("POST / HTTP/1.1\r\nHost: aaa\r\nContent-Type: multipart/form-data; boundary=%s\r\nTransfer-Encoding: chunked\r\n\r\n%s",
		boundary, formData)

	var req Request

	r := bytes.NewBufferString(s)
	br := bufio.NewReader(r)
	if err := req.Read(br); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	f, err := req.MultipartForm()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer req.RemoveMultipartFormFiles()

	if len(f.File) > 0 {
		t.Fatalf("unexpected files found in the multipart form: %d", len(f.File))
	}

	if len(f.Value) != partsCount {
		t.Fatalf("unexpected number of values found: %d. Expecting %d", len(f.Value), partsCount)
	}

	for k, vv := range f.Value {
		if len(vv) != 1 {
			t.Fatalf("unexpected number of values found for key=%q: %d. Expecting 1", k, len(vv))
		}
		if k != "emptyField" {
			t.Fatalf("unexpected key=%q. Expecting %q", k, "emptyField")
		}

		v := vv[0]
		if v != "" {
			t.Fatalf("unexpected value=%q. expecting %q", v, "")
		}
	}

	return req.Body()
}

func TestReqCopeToRace(t *testing.T) {
	req := AcquireRequest()
	reqs := make([]*Request, 1000)
	for i := range 1000 {
		req.SetBodyRaw([]byte(strconv.Itoa(i)))
		tmpReq := AcquireRequest()
		req.CopyTo(tmpReq)
		reqs[i] = tmpReq
	}
	for i := range 1000 {
		if strconv.Itoa(i) != string(reqs[i].Body()) {
			t.Fatalf("Unexpected req body %s. Expected %s", string(reqs[i].Body()), strconv.Itoa(i))
		}
	}
}

func TestRespCopeToRace(t *testing.T) {
	resp := AcquireResponse()
	resps := make([]*Response, 1000)
	for i := range 1000 {
		resp.SetBodyRaw([]byte(strconv.Itoa(i)))
		tmpResq := AcquireResponse()
		resp.CopyTo(tmpResq)
		resps[i] = tmpResq
	}
	for i := range 1000 {
		if strconv.Itoa(i) != string(resps[i].Body()) {
			t.Fatalf("Unexpected resp body %s. Expected %s", string(resps[i].Body()), strconv.Itoa(i))
		}
	}
}

func TestRequestGetTimeOut(t *testing.T) {
	tests := []struct {
		name     string
		timeout  time.Duration
		expected time.Duration
	}{
		{"timeout set to 0", 0, 0},
		{"timeout set to 5s", 5 * time.Second, 5 * time.Second},
		{"timeout set to 1m", 1 * time.Minute, 1 * time.Minute},
		{"timeout set to 500ms", 500 * time.Millisecond, 500 * time.Millisecond},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := &Request{timeout: test.timeout}

			if got := req.GetTimeOut(); got != test.expected {
				t.Errorf("GetTimeOut() = %v, want %v", got, test.expected)
			}
		})
	}
}

// chunkedOptInBody opts in, so writeBodyChunked must use WriteTo, not Read.
type chunkedOptInBody struct {
	r        *bytes.Reader
	readCnt  int
	writeCnt int
}

func (b *chunkedOptInBody) Read(p []byte) (int, error) {
	b.readCnt++
	return b.r.Read(p)
}

func (b *chunkedOptInBody) WriteTo(w io.Writer) (int64, error) {
	b.writeCnt++
	return b.r.WriteTo(w)
}

func (b *chunkedOptInBody) SupportsBodyWriteTo() bool { return true }

func TestWriteBodyChunkedWriterToOptIn(t *testing.T) {
	t.Parallel()

	body := string(createFixedBody(10001))
	stream := &chunkedOptInBody{r: bytes.NewReader([]byte(body))}

	var resp Response
	resp.SetBodyStream(stream, -1)

	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := resp.Write(bw); err != nil {
		t.Fatalf("unexpected error when writing response: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error when flushing response: %v", err)
	}

	if stream.writeCnt != 1 {
		t.Fatalf("WriteTo must be called once, got %d", stream.writeCnt)
	}
	if stream.readCnt != 0 {
		t.Fatalf("Read must not be called on an opted-in body, got %d", stream.readCnt)
	}

	var resp1 Response
	if err := resp1.Read(bufio.NewReader(&w)); err != nil {
		t.Fatalf("unexpected error when reading response: %v", err)
	}
	if string(resp1.Body()) != body {
		t.Fatalf("unexpected body of len %d. Expecting len %d", len(resp1.Body()), len(body))
	}
}

// promotedWriterToBody has WriteTo promoted from an embedded reader while Read
// is overridden — TestRevertPull1233's F pattern. Without the marker it must
// not opt in, or the overridden Read is bypassed.
type embeddedWriterTo struct {
	r        *bytes.Reader
	writeCnt int
}

func (e *embeddedWriterTo) Read(p []byte) (int, error) { return e.r.Read(p) }

func (e *embeddedWriterTo) WriteTo(w io.Writer) (int64, error) {
	e.writeCnt++
	return e.r.WriteTo(w)
}

type promotedWriterToBody struct {
	*embeddedWriterTo // WriteTo is promoted from here

	readCnt int
}

func (b *promotedWriterToBody) Read(p []byte) (int, error) {
	b.readCnt++
	return b.embeddedWriterTo.Read(p)
}

func TestWriteBodyChunkedPromotedWriterToNotOptIn(t *testing.T) {
	t.Parallel()

	body := string(createFixedBody(10001))
	inner := &embeddedWriterTo{r: bytes.NewReader([]byte(body))}
	stream := &promotedWriterToBody{embeddedWriterTo: inner}

	// The promoted WriteTo makes stream satisfy io.WriterTo, but not
	// BodyWriterTo.
	if _, ok := any(stream).(io.WriterTo); !ok {
		t.Fatal("test setup: stream must satisfy io.WriterTo via promotion")
	}
	if _, ok := any(stream).(BodyWriterTo); ok {
		t.Fatal("test setup: stream must NOT satisfy BodyWriterTo")
	}

	var resp Response
	resp.SetBodyStream(stream, -1)

	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := resp.Write(bw); err != nil {
		t.Fatalf("unexpected error when writing response: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error when flushing response: %v", err)
	}

	if stream.readCnt == 0 {
		t.Fatal("Read must be used when the body did not opt in")
	}
	if inner.writeCnt != 0 {
		t.Fatalf("promoted WriteTo must not be called, got %d", inner.writeCnt)
	}

	var resp1 Response
	if err := resp1.Read(bufio.NewReader(&w)); err != nil {
		t.Fatalf("unexpected error when reading response: %v", err)
	}
	if string(resp1.Body()) != body {
		t.Fatalf("unexpected body of len %d. Expecting len %d", len(resp1.Body()), len(body))
	}
}

// optInInner supports zero-copy framing; optOutBody embeds it but overrides
// SupportsBodyWriteTo to return false, opting back out.
type optInInner struct {
	r        *bytes.Reader
	readCnt  int
	writeCnt int
}

func (e *optInInner) Read(p []byte) (int, error) {
	e.readCnt++
	return e.r.Read(p)
}

func (e *optInInner) WriteTo(w io.Writer) (int64, error) {
	e.writeCnt++
	return e.r.WriteTo(w)
}

func (e *optInInner) SupportsBodyWriteTo() bool { return true }

type optOutBody struct {
	*optInInner

	readCnt int
}

func (b *optOutBody) Read(p []byte) (int, error) {
	b.readCnt++
	return b.optInInner.Read(p)
}

func (b *optOutBody) SupportsBodyWriteTo() bool { return false }

func TestBodyStreamOperationsPreserveLegacyWriterToUnlessOverridden(t *testing.T) {
	t.Parallel()

	// Exceed the bounded reader capacity so materialization must drain the producer.
	body := createFixedBody(384*1024 + 23)
	operations := []struct {
		name string
		run  func(io.Reader) ([]byte, error)
	}{
		{
			name: "response Body",
			run: func(stream io.Reader) ([]byte, error) {
				var resp Response
				resp.SetBodyStream(stream, -1)
				return resp.Body(), nil
			},
		},
		{
			name: "request Body",
			run: func(stream io.Reader) ([]byte, error) {
				var req Request
				req.SetBodyStream(stream, -1)
				return req.Body(), nil
			},
		},
		{
			name: "response BodyUncompressedWithLimit",
			run: func(stream io.Reader) ([]byte, error) {
				var resp Response
				resp.SetBodyStream(stream, -1)
				return resp.BodyUncompressedWithLimit(len(body))
			},
		},
		{
			name: "response BodyWriteTo",
			run: func(stream io.Reader) ([]byte, error) {
				var resp Response
				resp.SetBodyStream(stream, -1)

				var dst bytes.Buffer
				if err := resp.BodyWriteTo(&dst); err != nil {
					return nil, err
				}
				return dst.Bytes(), nil
			},
		},
		{
			name: "request BodyWriteTo",
			run: func(stream io.Reader) ([]byte, error) {
				var req Request
				req.SetBodyStream(stream, -1)

				var dst bytes.Buffer
				if err := req.BodyWriteTo(&dst); err != nil {
					return nil, err
				}
				return dst.Bytes(), nil
			},
		},
		{
			name: "response SwapBody",
			run: func(stream io.Reader) ([]byte, error) {
				var resp Response
				resp.SetBodyStream(stream, -1)
				body := resp.SwapBody([]byte("replacement"))
				if got := resp.Body(); string(got) != "replacement" {
					return nil, fmt.Errorf("replacement body = %q", got)
				}
				return body, nil
			},
		},
		{
			name: "request SwapBody",
			run: func(stream io.Reader) ([]byte, error) {
				var req Request
				req.SetBodyStream(stream, -1)
				body := req.SwapBody([]byte("replacement"))
				if got := req.Body(); string(got) != "replacement" {
					return nil, fmt.Errorf("replacement body = %q", got)
				}
				return body, nil
			},
		},
		{
			name: "fixed-size response write",
			run: func(stream io.Reader) ([]byte, error) {
				var resp Response
				resp.SetBodyStream(stream, len(body))

				var dst bytes.Buffer
				bw := bufio.NewWriter(&dst)
				if err := resp.Write(bw); err != nil {
					return nil, err
				}
				if err := bw.Flush(); err != nil {
					return nil, err
				}

				var decoded Response
				if err := decoded.Read(bufio.NewReader(&dst)); err != nil {
					return nil, err
				}
				return decoded.Body(), nil
			},
		},
		{
			name: "gzip response write",
			run: func(stream io.Reader) ([]byte, error) {
				var resp Response
				resp.Header.SetContentType("text/plain")
				resp.SetBodyStream(stream, -1)

				var dst bytes.Buffer
				bw := bufio.NewWriter(&dst)
				if err := resp.WriteGzip(bw); err != nil {
					return nil, err
				}
				if err := bw.Flush(); err != nil {
					return nil, err
				}

				var decoded Response
				if err := decoded.Read(bufio.NewReader(&dst)); err != nil {
					return nil, err
				}
				return decoded.BodyGunzip()
			},
		},
	}

	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			t.Run("bounded stream", func(t *testing.T) {
				sw, done := streamCompatProducer(body, 64*1024, 0)
				stream := NewBoundedStreamReader(sw)
				defer streamClose(t, stream)
				got, err := operation.run(stream)
				if err != nil || !bytes.Equal(got, body) {
					t.Fatalf("body length=%d, error=%v; want %d bytes", len(got), err, len(body))
				}
				if err := streamAwait(t, done, "bounded producer"); err != nil {
					t.Fatal(err)
				}
			})

			t.Run("unmarked WriterTo keeps legacy behavior", func(t *testing.T) {
				inner := &embeddedWriterTo{r: bytes.NewReader(body)}
				stream := &promotedWriterToBody{embeddedWriterTo: inner}

				got, err := operation.run(stream)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !bytes.Equal(got, body) {
					t.Fatalf("unexpected body of len %d. Expecting len %d", len(got), len(body))
				}
				if inner.writeCnt != 1 {
					t.Fatalf("WriteTo must be called once, got %d", inner.writeCnt)
				}
				if stream.readCnt != 0 {
					t.Fatalf("Read must not be called for an unmarked legacy WriterTo, got %d", stream.readCnt)
				}
			})

			t.Run("explicit opt-in uses WriterTo", func(t *testing.T) {
				stream := &optInInner{r: bytes.NewReader(body)}

				got, err := operation.run(stream)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !bytes.Equal(got, body) {
					t.Fatalf("unexpected body of len %d. Expecting len %d", len(got), len(body))
				}
				if stream.writeCnt != 1 {
					t.Fatalf("WriteTo must be called once, got %d", stream.writeCnt)
				}
				if stream.readCnt != 0 {
					t.Fatalf("Read must not be called for an opted-in BodyWriterTo, got %d", stream.readCnt)
				}
			})

			t.Run("explicit opt-out uses Read", func(t *testing.T) {
				inner := &optInInner{r: bytes.NewReader(body)}
				stream := &optOutBody{optInInner: inner}

				got, err := operation.run(stream)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !bytes.Equal(got, body) {
					t.Fatalf("unexpected body of len %d. Expecting len %d", len(got), len(body))
				}
				if inner.writeCnt != 0 {
					t.Fatalf("WriteTo must not be called after opting out, got %d", inner.writeCnt)
				}
				if stream.readCnt == 0 {
					t.Fatal("Read must be called after opting out")
				}
			})
		})
	}
}

func TestWriteBodyChunkedOptOutOverride(t *testing.T) {
	t.Parallel()

	body := string(createFixedBody(10001))
	inner := &optInInner{r: bytes.NewReader([]byte(body))}
	stream := &optOutBody{optInInner: inner}

	// stream implements BodyWriterTo (the method is promoted/overridden), but
	// its SupportsBodyWriteTo returns false, so it must use Read.
	if _, ok := any(stream).(BodyWriterTo); !ok {
		t.Fatal("test setup: stream must implement BodyWriterTo")
	}

	var resp Response
	resp.SetBodyStream(stream, -1)

	var w bytes.Buffer
	bw := bufio.NewWriter(&w)
	if err := resp.Write(bw); err != nil {
		t.Fatalf("unexpected error when writing response: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("unexpected error when flushing response: %v", err)
	}

	if stream.readCnt == 0 {
		t.Fatal("Read must be used when the body opted back out")
	}
	if inner.writeCnt != 0 {
		t.Fatalf("WriteTo must not be called after opting out, got %d", inner.writeCnt)
	}

	var resp1 Response
	if err := resp1.Read(bufio.NewReader(&w)); err != nil {
		t.Fatalf("unexpected error when reading response: %v", err)
	}
	if string(resp1.Body()) != body {
		t.Fatalf("unexpected body of len %d. Expecting len %d", len(resp1.Body()), len(body))
	}
}

// Standard bytes types take the zero-copy path without implementing
// BodyWriterTo; the output must still be correct.
func TestWriteBodyChunkedConcreteTypes(t *testing.T) {
	t.Parallel()

	body := string(createFixedBody(10001))
	newReaders := []func() io.Reader{
		func() io.Reader { return bytes.NewReader([]byte(body)) },
		func() io.Reader { return bytes.NewBufferString(body) },
	}
	for _, newReader := range newReaders {
		var resp Response
		resp.SetBodyStream(newReader(), -1)

		var w bytes.Buffer
		bw := bufio.NewWriter(&w)
		if err := resp.Write(bw); err != nil {
			t.Fatalf("unexpected error when writing response: %v", err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatalf("unexpected error when flushing response: %v", err)
		}

		var resp1 Response
		if err := resp1.Read(bufio.NewReader(&w)); err != nil {
			t.Fatalf("unexpected error when reading response: %v", err)
		}
		if string(resp1.Body()) != body {
			t.Fatalf("unexpected body of len %d. Expecting len %d", len(resp1.Body()), len(body))
		}
	}
}

func TestResponseWriteAlternatingHeaderSizesAllocations(t *testing.T) {
	// A header larger than the writer's buffer moves serialization to the
	// retained buffer for good; alternating with small headers must not keep
	// allocating.
	var resp Response
	resp.SetBodyString("x")
	w := bufio.NewWriterSize(io.Discard, 1024)
	small, large := "v", string(bytes.Repeat([]byte("v"), 1500))
	pair := func() {
		for _, v := range []string{small, large} {
			resp.Header.Set("X-Pad", v)
			if err := resp.Write(w); err != nil {
				t.Fatal(err)
			}
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 10 {
		pair()
	}
	if n := testing.AllocsPerRun(100, pair); n > 0 {
		t.Errorf("%v allocs per alternating pair, expecting 0", n)
	}
}

func TestFixedSizeBodyStreamWriteAllocations(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 16*1024)
	stringBody := string(body)
	var reader bytes.Reader
	var stringReader strings.Reader
	for _, tc := range []struct {
		name   string
		stream io.Reader
	}{
		{"bytes", &reader},
		{"strings", &stringReader},
		{"read-only", struct{ io.Reader }{&reader}},
	} {
		for _, request := range []bool{true, false} {
			name := "response/" + tc.name
			if request {
				name = "request/" + tc.name
			}
			t.Run(name, func(t *testing.T) {
				var req Request
				req.Header.SetHost("example.com")
				req.Header.SetMethod(MethodPost)
				var resp Response
				w := bufio.NewWriter(io.Discard)
				write := func() {
					reader.Reset(body)
					stringReader.Reset(stringBody)
					var err error
					if request {
						req.SetBodyStream(tc.stream, len(body))
						err = req.Write(w)
					} else {
						resp.SetBodyStream(tc.stream, len(body))
						err = resp.Write(w)
					}
					if err != nil {
						t.Fatal(err)
					}
					if err := w.Flush(); err != nil {
						t.Fatal(err)
					}
				}
				if n := testing.AllocsPerRun(100, write); n > 0 {
					t.Errorf("%v allocs per fixed-size stream write, expecting 0", n)
				}
			})
		}
	}
}

func TestRequestBodyStreamWarning(t *testing.T) {
	var r Request
	tl := &testLogger{}
	r.logger = tl

	s := "test stream content"
	r.SetBodyStream(bytes.NewBufferString(s), len(s))

	body := r.Body()
	if string(body) != s {
		t.Fatalf("unexpected body %q", body)
	}

	tl.lock.Lock()
	out := tl.out
	tl.lock.Unlock()

	expectedWarning := "Request.Body() reads the entire stream into memory. " +
		"Use Request.BodyStream() or Request.BodyWriteTo() instead to avoid out-of-memory errors.\n"
	if out != expectedWarning {
		t.Fatalf("unexpected log message: got %q, want %q", out, expectedWarning)
	}
}
