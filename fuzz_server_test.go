package fasthttp

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// fuzzServerConn hands out its input in fragments and keeps what is written.
type fuzzServerConn struct {
	net.Conn

	r io.Reader
	w bytes.Buffer
}

func (c *fuzzServerConn) Read(p []byte) (int, error)       { return c.r.Read(p) }
func (c *fuzzServerConn) Write(p []byte) (int, error)      { return c.w.Write(p) }
func (c *fuzzServerConn) Close() error                     { return nil }
func (c *fuzzServerConn) LocalAddr() net.Addr              { return zeroTCPAddr }
func (c *fuzzServerConn) RemoteAddr() net.Addr             { return zeroTCPAddr }
func (c *fuzzServerConn) SetDeadline(time.Time) error      { return nil }
func (c *fuzzServerConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fuzzServerConn) SetWriteDeadline(time.Time) error { return nil }

// How the transport splits pipelined requests, and whether the server gives its
// buffers back in between, must not change which requests are handled or what
// is answered. net/http must be able to read every response.
func FuzzServeConn(f *testing.F) {
	const get = "GET /a HTTP/1.1\r\nHost: a\r\n\r\n"
	for mode := range uint8(16) {
		for _, s := range []string{
			get + get,
			"POST /b HTTP/1.1\r\nHost: a\r\nContent-Length: 10\r\n\r\n0123456789" + get,
			"POST /b HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 3\r\n\r\nabc" + get,
			"POST /b HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\nX-T: v\r\n\r\n" + get,
			"HEAD /c HTTP/1.1\r\nHost: a\r\n\r\n\r\n" + get,
			"GET /d HTTP/1.0\r\nConnection: keep-alive\r\n\r\n" + get,
			"GET /e HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n" + get,
			"POST /f HTTP/1.1\r\nHost: a\r\nContent-Length: 10\r\n\r\n012",
			get + "bad\r\n\r\n",
		} {
			f.Add([]byte(s), mode, uint8(0))
		}
	}
	f.Fuzz(func(t *testing.T, data []byte, mode, fragment uint8) {
		if len(data) > 16*1024 {
			return
		}
		streamRequest, streamResponse, readBody := mode&1 != 0, mode&2 != 0, int(mode>>2&3)
		type request struct {
			method string
			http11 bool
		}
		serve := func(r io.Reader, reduceMemory bool) (string, []string, []request) {
			var handled []string
			var requests []request
			s := &Server{
				Handler: func(ctx *RequestCtx) {
					var body []byte
					var err error
					switch {
					case readBody == 0: // The server has to skip it.
					case !ctx.Request.IsBodyStream():
						body = ctx.Request.Body()
					case readBody == 1:
						body, err = io.ReadAll(io.LimitReader(ctx.RequestBodyStream(), 2))
					default:
						body, err = io.ReadAll(ctx.RequestBodyStream())
					}
					handled = append(handled, fmt.Sprintf("%s %q %q %v", ctx.Method(), ctx.RequestURI(), body, err != nil))
					requests = append(requests, request{string(ctx.Method()), ctx.Request.Header.IsHTTP11()})
					answer := fmt.Sprintf("answer %d", len(handled))
					if streamResponse {
						ctx.SetBodyStream(strings.NewReader(answer), -1)
					} else {
						ctx.SetBodyString(answer)
					}
				},
				Logger:             fuzzDiscardLogger{},
				NoDefaultDate:      true,
				StreamRequestBody:  streamRequest,
				ReduceMemoryUsage:  reduceMemory,
				MaxRequestBodySize: 4096,
			}
			c := &fuzzServerConn{r: r}
			_ = s.ServeConn(c)
			return c.w.String(), handled, requests
		}
		output, handled, requests := serve(bytes.NewReader(data), false)
		for _, reduceMemory := range []bool{false, true} {
			got, gotHandled, _ := serve(&fuzzFragmentReader{r: bytes.NewReader(data), n: int(fragment) + 1}, reduceMemory)
			if got != output || fmt.Sprint(gotHandled) != fmt.Sprint(handled) {
				t.Fatalf("fragments (reduce memory %v) changed the answers:\n%q\n%q\nwhole:\n%q\n%q",
					reduceMemory, gotHandled, got, handled, output)
			}
		}

		br := bufio.NewReader(strings.NewReader(output))
		for i, req := range requests {
			var resp *http.Response
			for resp == nil || resp.StatusCode == StatusContinue {
				var err error
				if resp, err = http.ReadResponse(br, &http.Request{Method: req.method}); err != nil {
					t.Fatalf("response %d: %v in %q", i, err, output)
				}
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			want := fmt.Sprintf("answer %d", i+1)
			if req.method == MethodHead {
				want = ""
			}
			if err != nil || string(body) != want {
				t.Fatalf("response %d has body %q, %v, want %q in %q", i, body, err, want, output)
			}
			if !req.http11 && len(resp.TransferEncoding) != 0 {
				t.Fatalf("chunked body for HTTP/1.0 in %q", output)
			}
		}
	})
}

// NetHttpFormValueFunc must find the value that net/http finds.
func FuzzNetHTTPFormValue(f *testing.F) {
	for mode := range uint8(10) {
		f.Add("a=query&b=query&c=", "a=body&b=&d=body", mode)
	}
	f.Fuzz(func(t *testing.T, query, form string, mode uint8) {
		if len(query)+len(form) > 1024 {
			return
		}
		// net/http skips pairs with a semicolon or a malformed escape.
		queryValues, queryErr := url.ParseQuery(query)
		formValues, formErr := url.ParseQuery(form)
		if queryErr != nil || formErr != nil {
			return
		}
		method := []string{MethodPost, MethodPut, MethodPatch, MethodGet, MethodDelete}[mode%5]
		contentType, body := "application/x-www-form-urlencoded; charset=utf-8", []byte(form)
		if mode/5%2 != 0 {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			for k, vv := range formValues {
				for _, v := range vv {
					if err := mw.WriteField(k, v); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := mw.Close(); err != nil {
				t.Fatal(err)
			}
			contentType, body = mw.FormDataContentType(), buf.Bytes()
		}
		r := httptest.NewRequest(method, "/", bytes.NewReader(body))
		r.URL.RawQuery = query
		r.Header.Set("Content-Type", contentType)

		var ctx RequestCtx
		ctx.Init(&Request{}, nil, fuzzDiscardLogger{})
		defer ctx.Request.Reset()
		ctx.Request.Header.SetMethod(method)
		ctx.Request.Header.SetContentType(contentType)
		ctx.Request.SetRequestURI("http://example.com/")
		ctx.URI().SetQueryString(query)
		ctx.Request.SetBody(body)

		for _, values := range []url.Values{queryValues, formValues, {"absent": nil}} {
			for key := range values {
				if key == "" {
					continue // fasthttp drops pairs without a name and value.
				}
				if got, want := string(NetHttpFormValueFunc(&ctx, key)), r.FormValue(key); got != want {
					t.Fatalf("%s %s: %q is %q, want %q (query %q, form %q)", method, contentType, key, got, want, query, form)
				}
			}
		}
	})
}
