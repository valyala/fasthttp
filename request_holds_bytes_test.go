package fasthttp

import (
	"bufio"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/valyala/bytebufferpool"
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
				// mulHeader has parts of the others, bodyRaw is the caller's, and
				// nobody has a slice of spareBody.
				if name := v.Type().Field(i).Name; name != "mulHeader" && name != "bodyRaw" && name != "spareBody" {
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
		case v.Type() == reflect.TypeFor[*bytebufferpool.ByteBuffer]():
			bufs[path] = make([]byte, 1, 8)
			v.Set(reflect.ValueOf(&bytebufferpool.ByteBuffer{B: bufs[path]}))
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
