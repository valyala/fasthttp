package fasthttp

import (
	"bufio"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

// Every buffer that Request has is one that HoldsBytes knows, so that a new
// one isn't forgotten there.
func TestRequestHoldsBytesOfEveryBuffer(t *testing.T) {
	t.Parallel()

	var req Request
	bufs := map[string][]byte{}
	bytesType := reflect.TypeFor[[]byte]()
	var fill func(path string, v reflect.Value)
	fill = func(path string, v reflect.Value) {
		// Unexported fields can be set through their address.
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
		switch {
		case v.Type() == bytesType:
			// The byte behind the length is the buffer's too.
			bufs[path] = make([]byte, 1, 8)
			v.SetBytes(bufs[path])
		case v.Kind() == reflect.Struct && v.Type().PkgPath() == reflect.TypeFor[Request]().PkgPath():
			for i := range v.NumField() {
				// mulHeader has parts of the others, and bodyRaw is the caller's.
				if name := v.Type().Field(i).Name; name != "mulHeader" && name != "bodyRaw" {
					fill(path+"."+name, v.Field(i))
				}
			}
		case v.Kind() == reflect.Slice && (v.Type().Elem() == bytesType || v.Type().Elem() == reflect.TypeFor[argsKV]()):
			v.Set(reflect.MakeSlice(v.Type(), 2, 2))
			fill(path+"[0]", v.Index(0))
			fill(path+"[1], removed", v.Index(1))
			v.SetLen(1)
		case v.Kind() == reflect.Pointer && v.Type().Elem().Name() == "cookieHeader":
			v.Set(reflect.New(v.Type().Elem()))
			fill(path, v.Elem())
		}
	}
	fill("Request", reflect.ValueOf(&req).Elem())
	if len(bufs) < 30 {
		t.Fatalf("found %d buffers in Request", len(bufs))
	}
	for path, buf := range bufs {
		if !req.HoldsBytes(buf[:8][7:]) {
			t.Errorf("HoldsBytes doesn't know the buffer %s", path)
		}
	}
	if req.HoldsBytes(make([]byte, 8)) || req.HoldsBytes(nil) {
		t.Error("HoldsBytes of a slice that isn't the request's")
	}
}

func TestRequestHoldsBytes(t *testing.T) {
	t.Parallel()

	var req Request
	const read = "POST /path?q=1 HTTP/1.1\r\nHost: example.com\r\nCookie: a=1\r\nX-A: v\r\nContent-Length: 4\r\n\r\nbody"
	if err := req.Read(bufio.NewReader(strings.NewReader(read))); err != nil {
		t.Fatal(err)
	}
	cookie := req.Header.Peek(HeaderCookie)
	req.Header.Len() // The Cookie field is gone from the header after this.
	for name, b := range map[string][]byte{
		"path": req.URI().Path(), "query": req.URI().QueryArgs().Peek("q"), "Cookie": cookie, "cookie": req.Header.Cookie("a"),
		"X-A": req.Header.Peek("X-A"), "a part of the body": req.Body()[1:2],
	} {
		if !req.HoldsBytes(b) {
			t.Errorf("HoldsBytes(%s) = false", name)
		}
	}
	raw := make([]byte, 8)
	req.SetBodyRaw(raw[:4])
	if !req.HoldsBytes(raw[1:4]) || req.HoldsBytes(raw[4:]) || req.HoldsBytes(raw[3:5]) {
		t.Error("HoldsBytes of a raw body isn't about the body alone")
	}
}

// The server uses the buffer of a body again that its handler has replaced.
func TestRequestHoldsBytesOfReplacedBody(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		stream, close bool
	}{
		{name: "buffered"},
		{name: "stream", stream: true},
		// Body returns what was read ahead then, and the server still drains it.
		{name: "closed stream", stream: true, close: true},
	} {
		for _, reduce := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ReduceMemoryUsage=%v", tc.name, reduce), func(t *testing.T) {
				t.Parallel()

				handled := false
				s := &Server{
					ReduceMemoryUsage: reduce,
					StreamRequestBody: tc.stream,
					Logger:            &testLogger{}, // Body warns about reading a stream.
					Handler: func(ctx *RequestCtx) {
						handled = true
						if tc.close {
							ctx.Request.CloseBodyStream() //nolint:errcheck
						}
						b := ctx.PostBody()
						if string(b) != "body" {
							t.Errorf("got body %q. Expecting %q", b, "body")
						}
						ctx.Request.SetBodyRaw([]byte("replaced"))
						if !ctx.Request.HoldsBytes(b[1:2]) {
							t.Error("HoldsBytes of a part of the replaced body = false")
						}
					},
				}
				rw := &readWriter{}
				rw.r.WriteString("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\nbody")
				if err := s.ServeConn(rw); err != nil {
					t.Fatal(err)
				}
				if !handled {
					t.Fatal("the handler didn't run")
				}
			})
		}
	}
}
