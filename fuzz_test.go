package fasthttp

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/textproto"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func FuzzCookieParse(f *testing.F) {
	f.Add([]byte(`xxx=yyy`))
	f.Add([]byte("id=abc; Path=/A; Secure; HttpOnly; SameSite=None; Partitioned"))
	f.Add([]byte(`xxx=yyy; expires=Tue, 10 Nov 2009 23:00:00 GMT; domain=foobar.com; path=/a/b`))
	f.Add([]byte(" \n\t\""))

	f.Fuzz(func(t *testing.T, cookie []byte) {
		var c, fresh Cookie
		if err := c.Parse("old=state; Domain=old.example; Path=/old; Max-Age=1; Secure; HttpOnly; SameSite=Strict; Partitioned"); err != nil {
			t.Fatal(err)
		}
		err := c.ParseBytes(cookie)
		if freshErr := fresh.ParseBytes(cookie); (err == nil) != (freshErr == nil) || c.String() != fresh.String() {
			t.Fatal("reused cookie differs from fresh cookie")
		}

		w := bytes.Buffer{}
		if _, err := c.WriteTo(&w); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cookie) > defaultReadBufferSize {
			return
		}
		// Generate a valid value even when the original cookie was malformed.
		value := url.QueryEscape(string(cookie))
		wire := "id=" + value + "; Domain=example.org; Path=/A; Secure; HttpOnly; SameSite=None; Partitioned"
		if err := c.Parse(wire); err != nil {
			t.Fatal(err)
		}
		if err := fresh.Parse(c.String()); err != nil || fresh.String() != c.String() ||
			string(fresh.Value()) != value || string(fresh.Domain()) != "example.org" || string(fresh.Path()) != "/A" ||
			!fresh.Secure() || !fresh.HTTPOnly() || fresh.SameSite() != CookieSameSiteNoneMode || !fresh.Partitioned() {
			t.Fatalf("lost attributes in %q: %v", c.String(), err)
		}
	})
}

func FuzzVisitHeaderParams(f *testing.F) {
	f.Add([]byte(`application/json; v=1; foo=bar; q=0.938; param=param; param="big fox"; q=0.43`))
	f.Add([]byte(`*/*`))
	f.Add([]byte(`\\`))
	f.Add([]byte(`text/plain; foo="\\\"\'\\''\'"`))

	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	f.Fuzz(func(t *testing.T, header []byte) {
		VisitHeaderParams(header, func(key, value []byte) bool {
			if len(key) == 0 {
				t.Errorf("Unexpected length zero parameter, failed input was: %s", header)
			}
			return true
		})
		if len(header) > defaultReadBufferSize {
			return
		}
		// The visitor keeps quoted-pair escapes in the returned value.
		value := escape.Replace(string(header))
		wire := []byte(`text/plain; a="` + value + `"; b=token; c=last`)
		calls := 0
		VisitHeaderParams(wire, func(k, v []byte) bool {
			calls++
			switch calls {
			case 1:
				if string(k) != "a" || string(v) != value {
					t.Fatalf("quoted pair %q=%q, want a=%q", k, v, value)
				}
			case 2:
				if string(k) != "b" || string(v) != "token" {
					t.Fatalf("unexpected parameter %q=%q", k, v)
				}
			default:
				t.Fatal("visitor continued after false")
			}
			return calls < 2
		})
		if calls != 2 {
			t.Fatalf("visited %d parameters, want 2", calls)
		}
	})
}

func FuzzResponseReadLimitBody(f *testing.F) {
	f.Add([]byte("HTTP/1.1 200 OK\r\nContent-Type: aa\r\nContent-Length: 10\r\n\r\n9876543210"), 1024)
	f.Add([]byte(" 0\nTrAnsfer-EnCoding:0\n\n0\r\n1:0\n        00\n 000\n\n"), 24922)
	f.Add([]byte(" 0\n0:\n 0\n :\n"), 1048532)

	// Case found by OSS-Fuzz.
	b, err := base64.StdEncoding.DecodeString("oeYAdyAyClRyYW5zZmVyLUVuY29kaW5nOmlka7AKCjANCiA6MAogOgogOgogPgAAAAAAAAAgICAhICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgCiA6CiA6CiAgOgogOgogYDogCiAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgIAogOgogOgogIDoKIDoKIGA6IAoKIDoKBSAgOgogOgogOgogOgogIDoKIDoKIGA6IAAgIAA6CiA6CiA6CjoKIDoKIDoWCiAyIOgKIDogugogOjAKIDoKIDoKBSAgOgogOgogOgogOgogIDoKIDoKIGA6IAAgIAAAAAAAAABaYQ==")
	if err != nil {
		panic(err)
	}
	f.Add(b[:len(b)-2], int(binary.LittleEndian.Uint16(b[len(b)-2:])))

	f.Fuzz(func(t *testing.T, body []byte, maxBodySize int) {
		if len(body) > 1024*1024 || maxBodySize > 1024*1024 {
			return
		}
		// Only test with a max for the body, otherwise a very large Content-Length will just OOM.
		if maxBodySize <= 0 {
			return
		}

		res := AcquireResponse()
		defer ReleaseResponse(res)

		if err := res.ReadLimitBody(bufio.NewReader(bytes.NewReader(body)), maxBodySize); err == nil && len(res.Body()) > maxBodySize {
			t.Fatal("response exceeded body limit")
		}
	})
}

func FuzzRequestReadLimitBody(f *testing.F) {
	f.Add([]byte("POST /a HTTP/1.1\r\nHost: a.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\nfoobar\r\n\r\n"), 1024)

	f.Fuzz(func(t *testing.T, body []byte, maxBodySize int) {
		if len(body) > 1024*1024 || maxBodySize > 1024*1024 {
			return
		}
		// Only test with a max for the body, otherwise a very large Content-Length will just OOM.
		if maxBodySize <= 0 {
			return
		}

		req := AcquireRequest()
		defer ReleaseRequest(req)

		br := bufio.NewReader(bytes.NewReader(body))
		err := req.ReadLimitBody(br, maxBodySize)
		if err == nil && req.MayContinue() {
			err = req.ContinueReadBody(br, maxBodySize)
		}
		// Body re-serializes preparsed multipart forms with a different wire size.
		if err == nil && req.multipartForm == nil && len(req.Body()) > maxBodySize {
			t.Fatal("request exceeded body limit")
		}
	})
}

func FuzzURIUpdateBytes(f *testing.F) {
	f.Add([]byte(`http://foobar.com/aaa/bb?cc`))
	f.Add([]byte(`//foobar.com/aaa/bb?cc`))
	f.Add([]byte(`/aaa/bb?cc`))
	f.Add([]byte(`xx?yy=abc`))
	f.Add([]byte("?key=VaLue\r"))
	f.Add([]byte("#hash\x7f"))
	f.Add([]byte("../a%2Fb?Key=%2B#A%20B"))

	f.Fuzz(func(t *testing.T, uri []byte) {
		var u, checked URI
		u.UpdateBytes(uri)
		err := checked.UpdateBytesErr(uri)
		if bytes.ContainsFunc(uri, func(r rune) bool { return r < 0x20 || r == 0x7f }) && err != ErrorInvalidURI {
			t.Fatalf("control character accepted: %v", err)
		}
		if err == nil && !bytes.Equal(u.FullURI(), checked.FullURI()) {
			t.Fatal("URI update methods disagree")
		}

		w := bytes.Buffer{}
		if _, err := u.WriteTo(&w); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func FuzzURIParse(f *testing.F) {
	f.Add(`http://foobar.com/aaa/bb?cc#dd`)
	f.Add(`HtTpS://FoO.Example/Aa?Key=VaLue#Hash`)
	f.Add(`http://google.com?github.com`)
	f.Add(`http://google.com#@github.com`)
	// Hosts hiding an uppercase letter and a non-UTF-8 byte behind
	// percent-encoding, see the host comparison below.
	f.Add(`http://[%255%2c%2c%2c%2c%4c%2c2c%2c%2c]`)
	f.Add(`http://aa0aaa%80000000000`)

	f.Fuzz(func(t *testing.T, uri string) {
		// Limit the size of the URI to avoid OOMs or timeouts.
		// When using Server or Client the maximum URI is dictated by the maximum header size,
		// which defaults to defaultReadBufferSize (4096 bytes).
		if len(uri) > defaultReadBufferSize {
			return
		}

		var u URI

		scheme, _, ok := strings.Cut(uri, "://")
		if !ok || (!strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https")) {
			return
		}

		if u.Parse(nil, []byte(uri)) != nil {
			return
		}

		nu, err := url.Parse(uri)
		if err != nil {
			return
		}

		// Match ASCII host folding after decoding, preserving non-UTF-8 bytes.
		expectedHost := []byte(nu.Host)
		lowercaseBytes(expectedHost)
		if !bytes.Equal(u.Host(), expectedHost) {
			t.Fatalf("%q: unexpected host: %q. Expecting %q", uri, u.Host(), expectedHost)
		}
		if string(u.QueryString()) != nu.RawQuery {
			t.Fatalf("%q: unexpected query string: %q. Expecting %q", uri, u.QueryString(), nu.RawQuery)
		}
	})
}

func FuzzHeaderScanner(f *testing.F) {
	f.Add([]byte("Host: example.com\r\nUser-Agent: Go-http-client/1.1\r\nAccept-Encoding: gzip, deflate\r\n\r\n"))
	f.Add([]byte("Content-Type: application/x-www-form-urlencoded\r\nContent-Length: 27\r\n\r\nname=John+Doe&age=30"))
	f.Add([]byte(" 3 :\r\n\r\n"))
	f.Add([]byte("0  :\r\n\r\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if !bytes.Contains(data, []byte("\r\n\r\n")) {
			return
		}
		if len(data) > 1024*1024 {
			return
		}

		t.Logf("%q", data)

		tmp, herr := textproto.NewReader(bufio.NewReader(bytes.NewReader(data))).ReadMIMEHeader()
		h := map[string][]string(tmp)

		var s headerScanner
		s.b = bytes.Clone(data) // The scanner unfolds continuation lines in place.
		f := make(map[string][]string)
		for s.next() {
			// textproto.ReadMIMEHeader will validate the header value, since we compare
			// errors we should do this as well.
			for _, c := range s.value {
				if !validHeaderValueByte(c) {
					s.err = fmt.Errorf("malformed MIME header: invalid byte %q in value %q for key %q", c, s.value, s.key)
					break
				}
			}
			if s.err != nil {
				break
			}

			key := textproto.CanonicalMIMEHeaderKey(string(s.key))
			value := string(s.value)

			if _, ok := f[key]; !ok {
				f[key] = []string{}
			}
			f[key] = append(f[key], value)
		}

		if s.err != nil && herr == nil {
			t.Errorf("unexpected error from headerScanner: %v: %v", s.err, h)
		} else if s.err == nil && herr != nil {
			t.Errorf("unexpected error from textproto.NewReader: %v: %v", herr, f)
		}

		if !reflect.DeepEqual(h, f) {
			t.Errorf("headers mismatch:\ntextproto: %v\nfasthttp: %v", h, f)
		}
	})
}

func FuzzRequestReadLimitBodyAllocations(f *testing.F) {
	f.Add([]byte("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Type: multipart/form-data; boundary=xyz\r\nContent-Length: 9\r\n\r\n--xyz--\r\n"), 1024)
	f.Add([]byte("POST / HTTP/1.1\r\nHost: example.com\r\nContent-Type: multipart/form-data; boundary=!000\nContent-Length:01\r\n\r\n000000000"), 1068)
	f.Add([]byte("POST /a HTTP/1.1\r\nHost: a.com\r\nTransfer-Encoding: chunked\r\nContent-Type: aa\r\n\r\n6\r\nfoobar\r\n3\r\nbaz\r\n0\r\nfoobar\r\n\r\n"), 1024)
	f.Add([]byte("POST /a HTTP/1.1\r\nHost: a.com\r\nWithTabs: \t v1 \t\r\nWithTabs-Start: \t \t v1 \r\nWithTabs-End: v1 \t \t\t\t\r\nWithTabs-Multi-Line: \t v1 \t;\r\n \t v2 \t;\r\n\t v3\r\n\r\n"), 1024)
	f.Add([]byte("0 * HTTP/1.1\nHost:0\nTrAnsfer-EnCoding:Chunked\n\n36\r\n"+strings.Repeat("0", 54)+"\r\n2\r\n00\r\nC\r\n000000000000\r\n0\r\n\r\n"), 1101)

	f.Fuzz(func(t *testing.T, body []byte, maxBodySize int) {
		if len(body) > 1024*1024 || maxBodySize > 1024*1024 {
			return
		}
		// Only test with a max for the body, otherwise a very large Content-Length will just OOM.
		if maxBodySize <= 0 {
			return
		}

		t.Logf("%d %q", maxBodySize, body)

		// Keep the warmed body buffer on this request. The adaptive global
		// pool can discard larger buffers after long fuzz runs.
		req := Request{keepBodyBuffer: true}
		defer req.Reset()
		a := bytes.NewReader(body)
		b := bufio.NewReader(a)

		if err := req.ReadLimitBody(b, maxBodySize); err != nil {
			return
		}

		// ReadLimitBody can allocate while decoding and validating a multipart
		// boundary, even if it leaves the body unparsed. Multipart has its own
		// fuzz targets.
		if req.Header.ContentLength() > 0 && !req.MayContinue() &&
			hasMediaType(req.Header.ContentType(), strMultipartFormData) {
			return
		}
		n := testing.AllocsPerRun(200, func() {
			req.Reset()
			a.Reset(body)
			b.Reset(a)

			if err := req.ReadLimitBody(b, maxBodySize); err != nil {
				t.Fatal(err)
			}
		})

		if n != 0 {
			t.Fatalf("expected 0 allocations, got %f", n)
		}
	})
}
