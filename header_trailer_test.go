package fasthttp

import (
	"bufio"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

type trailerValueHeader interface {
	PeekTrailer(string) []byte
	PeekAllTrailer(string) [][]byte
	Peek(string) []byte
	PeekAll(string) [][]byte
	SetTrailer(string) error
	AddTrailer(string) error
	Set(string, string)
	Add(string, string)
	Del(string)
	Reset()
}

func TestHeaderPeekTrailer(t *testing.T) {
	t.Parallel()

	var req Request
	var resp Response
	for _, tc := range []struct {
		name      string
		firstLine string
		header    trailerValueHeader
		read      func(*bufio.Reader) error
	}{
		{"request", "POST / HTTP/1.1\r\nHost: example.com\r\n", &req.Header, req.Read},
		{"response", "HTTP/1.1 200 OK\r\n", &resp.Header, resp.Read},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.firstLine +
				"X-Mixed: upfront\r\nX-Upfront: header-only\r\n" +
				"Server: upfront-server\r\nUser-Agent: upfront-agent\r\n" +
				"Transfer-Encoding: chunked\r\n\r\n0\r\n" +
				"X-Mixed: one\r\nX-Mixed: two\r\nX-Empty:\r\n" +
				"Server: trailer-server\r\nUser-Agent: trailer-agent\r\n\r\n"
			if err := tc.read(bufio.NewReader(strings.NewReader(raw))); err != nil {
				t.Fatal(err)
			}
			for _, lookup := range []struct {
				key    string
				values []string
			}{
				{"X-Mixed", []string{"one", "two"}},
				{"x-mixed", []string{"one", "two"}},
				{"X-Empty", []string{""}},
				{"Server", []string{"trailer-server"}},
				{"User-Agent", []string{"trailer-agent"}},
				{"X-Upfront", nil},
				{"X-Missing", nil},
				{"Transfer-Encoding", nil},
			} {
				t.Run(lookup.key, func(t *testing.T) {
					first := tc.header.PeekTrailer(lookup.key)
					if len(lookup.values) == 0 {
						if first != nil {
							t.Fatalf("PeekTrailer(%q) = %q, want nil", lookup.key, first)
						}
					} else if string(first) != lookup.values[0] {
						t.Fatalf("PeekTrailer(%q) = %q, want %q", lookup.key, first, lookup.values[0])
					}
					var values []string
					for _, value := range tc.header.PeekAllTrailer(lookup.key) {
						values = append(values, string(value))
					}
					if !reflect.DeepEqual(values, lookup.values) {
						t.Fatalf("PeekAllTrailer(%q) = %q, want %q", lookup.key, values, lookup.values)
					}
				})
			}
			if got := string(tc.header.Peek("X-Mixed")); got != "upfront" {
				t.Fatalf("Peek(X-Mixed) = %q, want upfront", got)
			}
			// A request's PeekAll reads the header section only; a
			// response's also returns its trailers.
			want := []string{"upfront", "one", "two"}
			if tc.name == "request" {
				want = want[:1]
			}
			var values []string
			for _, v := range tc.header.PeekAll("X-Mixed") {
				values = append(values, string(v))
			}
			if !reflect.DeepEqual(values, want) {
				t.Fatalf("PeekAll(X-Mixed) = %q, want %q", values, want)
			}
		})
	}
}

func TestHeaderPeekTrailerNormalizing(t *testing.T) {
	t.Parallel()

	for _, disable := range []bool{false, true} {
		for _, h := range []interface {
			PeekTrailer(string) []byte
			PeekAllTrailer(string) [][]byte
			ReadTrailer(*bufio.Reader) error
			DisableNormalizing() bool
		}{&RequestHeader{}, &ResponseHeader{}} {
			if disable {
				h.DisableNormalizing()
			}
			err := h.ReadTrailer(bufio.NewReader(strings.NewReader(
				"mIxEd-Name: one\r\nmIxEd-Name: two\r\n\r\n")))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(h.PeekTrailer("mIxEd-Name")); got != "one" {
				t.Fatalf("PeekTrailer(mIxEd-Name) = %q, want one (normalizing disabled: %v)", got, disable)
			}
			values := h.PeekAllTrailer("mIxEd-Name")
			if len(values) != 2 || string(values[0]) != "one" || string(values[1]) != "two" {
				t.Fatalf("PeekAllTrailer(mIxEd-Name) = %q, want [one two]", values)
			}
			if disable {
				if h.PeekTrailer("mixed-name") != nil || len(h.PeekAllTrailer("mixed-name")) != 0 {
					t.Fatal("lookup normalized a key while normalizing was disabled")
				}
			} else if got := string(h.PeekTrailer("mixed-name")); got != "one" {
				t.Fatalf("PeekTrailer(mixed-name) = %q, want one", got)
			}
		}
	}
}

func TestHeaderPeekTrailerLifecycle(t *testing.T) {
	t.Parallel()

	for _, h := range []trailerValueHeader{&RequestHeader{}, &ResponseHeader{}} {
		h.Set("X-Trailer", "one")
		if h.PeekTrailer("X-Trailer") != nil || len(h.PeekAllTrailer("X-Trailer")) != 0 {
			t.Fatal("ordinary header appeared in trailer lookup")
		}
		if err := h.SetTrailer("X-Trailer"); err != nil {
			t.Fatal(err)
		}
		h.Add("X-Trailer", "two")
		values := h.PeekAllTrailer("X-Trailer")
		if string(h.PeekTrailer("X-Trailer")) != "one" ||
			len(values) != 2 || string(values[1]) != "two" {
			t.Fatalf("announced values = %q, want [one two]", values)
		}
		if err := h.SetTrailer(""); err != nil {
			t.Fatal(err)
		}
		if h.PeekTrailer("X-Trailer") != nil || len(h.PeekAllTrailer("X-Trailer")) != 0 {
			t.Fatal("unannounced value remained visible as a trailer")
		}
		if got := string(h.Peek("X-Trailer")); got != "one" {
			t.Fatalf("unannouncing changed the ordinary header: %q", got)
		}
		if err := h.SetTrailer("X-Trailer"); err != nil {
			t.Fatal(err)
		}
		h.Del("X-Trailer")
		if h.PeekTrailer("X-Trailer") != nil || len(h.PeekAllTrailer("X-Trailer")) != 0 {
			t.Fatal("deleted values remained visible")
		}
		h.Set("X-Trailer", "before-reset")
		h.Reset()
		h.Set("X-Trailer", "after-reset")
		if h.PeekTrailer("X-Trailer") != nil || len(h.PeekAllTrailer("X-Trailer")) != 0 {
			t.Fatal("Reset retained a trailer or exposed a new ordinary header")
		}
	}
}

func TestHeaderPeekTrailerStream(t *testing.T) {
	t.Parallel()

	var resp Response
	defer resp.Reset()
	resp.StreamBody = true
	raw := "HTTP/1.1 200 OK\r\nTrailer: X-Result\r\n" +
		"Transfer-Encoding: chunked\r\n\r\n" +
		"4\r\ndata\r\n0\r\nX-Result: one\r\nX-Result: two\r\n\r\n"
	if err := resp.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		t.Fatal(err)
	}
	if resp.Header.PeekTrailer("X-Result") != nil ||
		len(resp.Header.PeekAllTrailer("X-Result")) != 0 {
		t.Fatal("received trailer values appeared before the body was read")
	}
	body, err := io.ReadAll(resp.BodyStream())
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "data" {
		t.Fatalf("body = %q, want data", body)
	}
	if got := string(resp.Header.PeekTrailer("X-Result")); got != "one" {
		t.Fatalf("PeekTrailer(X-Result) = %q, want one", got)
	}
	values := resp.Header.PeekAllTrailer("X-Result")
	if len(values) != 2 || string(values[0]) != "one" || string(values[1]) != "two" {
		t.Fatalf("PeekAllTrailer(X-Result) = %q, want [one two]", values)
	}
}

func BenchmarkHeaderPeekTrailer(b *testing.B) {
	var h ResponseHeader
	if err := h.SetTrailer("X-Trailer"); err != nil {
		b.Fatal(err)
	}
	h.Add("X-Trailer", "one")
	h.Add("X-Trailer", "two")
	b.Run("first", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			h.PeekTrailer("x-trailer")
		}
	})
	b.Run("all", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			h.PeekAllTrailer("x-trailer")
		}
	})
}

// Replacing the announced set: on a new header every time, for what a first
// call allocates, and on one header whose names stay or change.
func BenchmarkHeaderSetTrailer(b *testing.B) {
	// On both sides of the length that is copied on the stack.
	for _, size := range []int{64, 65} {
		b.Run(fmt.Sprintf("fresh header, %d byte list", size), func(b *testing.B) {
			list := []byte("X-A," + strings.Repeat(" ", size-len("X-A,X-B")) + "X-B")
			b.ReportAllocs()
			for b.Loop() {
				var h ResponseHeader
				if err := h.AddTrailer("X-Old"); err != nil {
					b.Fatal(err)
				}
				h.Set("X-Old", "v")
				if err := h.SetTrailerBytes(list); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	// A header keeps the room of the fields it once had.
	b.Run("reset header that had 512 fields, 65 byte list", func(b *testing.B) {
		list := []byte("X-A," + strings.Repeat(" ", 65-len("X-A,X-B")) + "X-B")
		var h ResponseHeader
		for i := range 512 {
			h.Set(fmt.Sprintf("X-Field-%d", i), "v")
		}
		b.ReportAllocs()
		for b.Loop() {
			h.Reset()
			if err := h.AddTrailer("X-Old"); err != nil {
				b.Fatal(err)
			}
			h.Set("X-Old", "v")
			if err := h.SetTrailerBytes(list); err != nil {
				b.Fatal(err)
			}
		}
	})
	// A list that is the header's own, but isn't written over: that of a
	// Server that stays announced, and of a Cookie field that is gone where
	// what returns doesn't reach it, or nothing does.
	b.Run("list from a Server that stays", func(b *testing.B) {
		server := "Server," + strings.Repeat(" ", 55) + "X-B"
		b.ReportAllocs()
		for b.Loop() {
			var h ResponseHeader
			h.SetServer(server)
			list := h.Server()
			if err := h.AddTrailer("Server, X-Old"); err != nil {
				b.Fatal(err)
			}
			h.Set("X-Old", "v")
			if err := h.SetTrailerBytes(list); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("list from a Server that returns as it was", func(b *testing.B) {
		server := "X-A," + strings.Repeat(" ", 58) + "X-B"
		b.ReportAllocs()
		for b.Loop() {
			var h ResponseHeader
			h.SetServer(server)
			list := h.Server()
			if err := h.AddTrailer("Server"); err != nil {
				b.Fatal(err)
			}
			if err := h.SetTrailerBytes(list); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("list from a Server that returns with another prefix", func(b *testing.B) {
		list := "X-A," + strings.Repeat(" ", 58) + "X-B"
		before, after := "before="+list, "afterx="+list
		b.ReportAllocs()
		for b.Loop() {
			var h ResponseHeader
			h.SetServer(before)
			names := h.Server()[len("before="):]
			if err := h.AddTrailer("Server"); err != nil {
				b.Fatal(err)
			}
			h.SetServer(after)
			if err := h.SetTrailerBytes(names); err != nil {
				b.Fatal(err)
			}
		}
	})
	for _, value := range []string{"", "v", strings.Repeat("v", 200)} {
		b.Run(fmt.Sprintf("list from a Cookie field, %d bytes return", len(value)), func(b *testing.B) {
			var h RequestHeader
			b.ReportAllocs()
			for b.Loop() {
				h = RequestHeader{}
				h.DisableSpecialHeader()
				h.Add(HeaderCookie, "names=X-A,"+strings.Repeat(" ", 58)+"X-B")
				h.disableSpecialHeader = false
				list := h.Peek(HeaderCookie)[len("names="):]
				h.Cookie("names")
				if err := h.AddTrailer("X-Old"); err != nil {
					b.Fatal(err)
				}
				if value != "" {
					h.Set("X-Old", value)
				}
				if err := h.SetTrailerBytes(list); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("the same names", func(b *testing.B) {
		var h ResponseHeader
		list := []byte("Grpc-Status, Grpc-Message")
		if err := h.SetTrailerBytes(list); err != nil {
			b.Fatal(err)
		}
		h.Set("Grpc-Status", "0")
		b.ReportAllocs()
		for b.Loop() {
			if err := h.SetTrailerBytes(list); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("replace and restore", func(b *testing.B) {
		var h ResponseHeader
		one, two := []byte("X-Checksum, X-Size"), []byte("X-Size, X-Signature")
		if err := h.SetTrailerBytes(one); err != nil {
			b.Fatal(err)
		}
		h.Set("X-Checksum", "abcdef0123456789")
		h.Set("X-Size", "1048576")
		h.Set("X-Signature", "0123456789abcdef0123456789abcdef")
		b.ReportAllocs()
		for b.Loop() {
			if err := h.SetTrailerBytes(two); err != nil {
				b.Fatal(err)
			}
			if err := h.SetTrailerBytes(one); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// A received trailer is chosen by the sender of the body, so it must not
// stand in for a header a proxy in front of the server deleted.
func TestRequestTrailerDoesNotFillHeaderGetters(t *testing.T) {
	t.Parallel()

	for _, announce := range []string{"", "Trailer: Remote-User, User-Agent, Referer, Accept-Encoding\r\n"} {
		s := &Server{Handler: func(ctx *RequestCtx) {
			h := &ctx.Request.Header
			if v := h.Peek("Remote-User"); v != nil {
				t.Errorf("announce %q: Peek(Remote-User) = %q", announce, v)
			}
			if v := h.PeekAll("Remote-User"); len(v) != 0 {
				t.Errorf("announce %q: PeekAll(Remote-User) = %q", announce, v)
			}
			if v := h.UserAgent(); len(v) != 0 {
				t.Errorf("announce %q: UserAgent() = %q", announce, v)
			}
			if v := h.Referer(); len(v) != 0 {
				t.Errorf("announce %q: Referer() = %q", announce, v)
			}
			if h.HasAcceptEncoding("gzip") {
				t.Errorf("announce %q: HasAcceptEncoding(gzip) = true", announce)
			}
			if v := string(h.PeekTrailer("Remote-User")); v != "admin" {
				t.Errorf("announce %q: PeekTrailer(Remote-User) = %q, want admin", announce, v)
			}
			var cp RequestHeader
			h.CopyTo(&cp)
			if v := cp.Peek("Remote-User"); v != nil {
				t.Errorf("announce %q: copy Peek(Remote-User) = %q", announce, v)
			}
			// Dropping the announcement must not turn trailers into headers.
			h.Del(HeaderTrailer)
			if v := h.Peek("Remote-User"); v != nil {
				t.Errorf("announce %q: after Del(Trailer) Peek(Remote-User) = %q", announce, v)
			}
			if v := h.UserAgent(); len(v) != 0 {
				t.Errorf("announce %q: after Del(Trailer) UserAgent() = %q", announce, v)
			}
		}}
		rw := &readWriter{}
		rw.r.WriteString("POST / HTTP/1.1\r\nHost: a\r\n" + announce + "Transfer-Encoding: chunked\r\n\r\n" +
			"1\r\nx\r\n0\r\nRemote-User: admin\r\nUser-Agent: ua\r\nReferer: r\r\nAccept-Encoding: gzip\r\n\r\n")
		if err := s.ServeConn(rw); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(rw.w.String(), "HTTP/1.1 200 OK") {
			t.Fatalf("announce %q: response %q", announce, rw.w.String())
		}
	}
}

// Reset forgets that trailers were received, so a reused request reads back
// a trailer set locally under an announced name.
func TestRequestTrailerReceivedReset(t *testing.T) {
	t.Parallel()

	var req Request
	if err := req.Read(bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: a\r\n" +
		"Transfer-Encoding: chunked\r\n\r\n1\r\nx\r\n0\r\nX-T: wire\r\n\r\n"))); err != nil {
		t.Fatal(err)
	}
	if v := req.Header.Peek("X-T"); v != nil {
		t.Fatalf("Peek(X-T) = %q, want nil", v)
	}
	req.Reset()
	if err := req.Header.SetTrailer("X-T"); err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-T", "local")
	if v := string(req.Header.Peek("X-T")); v != "local" {
		t.Fatalf("Peek(X-T) after Reset = %q, want local", v)
	}
}

func TestRequestMixedTrailerValues(t *testing.T) {
	t.Parallel()

	var h RequestHeader
	if err := h.ReadTrailer(bufio.NewReader(strings.NewReader("X-Mixed: wire\r\nX-Only: wire\r\nX-Set: wire\r\n\r\n"))); err != nil {
		t.Fatal(err)
	}
	h.Add("X-Mixed", "local")
	h.Set("X-Set", "replacement")
	if got := h.PeekAllTrailer("X-Mixed"); len(got) != 1 || string(got[0]) != "wire" {
		t.Fatalf("PeekAllTrailer(X-Mixed) = %q", got)
	}
	check := func(h *RequestHeader) {
		t.Helper()
		if got := h.Peek("X-Only"); got != nil {
			t.Fatalf("Peek(X-Only) = %q", got)
		}
		if got := string(h.Peek("X-Mixed")); got != "local" {
			t.Fatalf("Peek(X-Mixed) = %q", got)
		}
		if got := h.PeekAll("X-Mixed"); len(got) != 1 || string(got[0]) != "local" {
			t.Fatalf("PeekAll(X-Mixed) = %q", got)
		}
		if got := string(h.Peek("X-Set")); got != "replacement" {
			t.Fatalf("Peek(X-Set) = %q", got)
		}
	}
	check(&h)
	var cp RequestHeader
	h.CopyTo(&cp)
	check(&cp)
	cp.Del(HeaderTrailer)
	check(&cp)
	if err := h.SetTrailer("X-New"); err != nil {
		t.Fatal(err)
	}
	check(&h)
	h.Set("X-New", "new")
	if got := string(h.Peek("X-New")); got != "new" {
		t.Fatalf("Peek(X-New) = %q", got)
	}
}

// A name the peer announced or sent as a trailer is still a header to the
// setters: a value set later replaces the peer's instead of joining the
// trailer section behind it. What was received is forwarded as it came.
func TestSetReceivedTrailerName(t *testing.T) {
	t.Parallel()

	type header interface {
		trailerValueHeader
		Header() []byte
		TrailerHeader() []byte
	}
	read := map[string]func(t *testing.T, fields string) header{
		HeaderUserAgent: func(t *testing.T, fields string) header {
			var req Request
			if err := req.Read(bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: a\r\n" + fields))); err != nil {
				t.Fatal(err)
			}
			var cp RequestHeader
			req.Header.CopyTo(&cp)
			return &cp
		},
		HeaderServer: func(t *testing.T, fields string) header {
			var resp Response
			if err := resp.Read(bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\n" + fields))); err != nil {
				t.Fatal(err)
			}
			var cp ResponseHeader
			resp.Header.CopyTo(&cp)
			return &cp
		},
	}
	for special, read := range read {
		for _, name := range []string{"X-User", special} {
			announce, section := "Trailer: X-Other, "+name+"\r\n", name+": wire\r\n"
			for _, wire := range [][2]string{{announce, ""}, {announce, section}, {"", section}} {
				for _, tc := range []struct {
					name          string
					set           func(h header)
					head, trailer string
				}{
					{"nothing", func(header) {}, "old", wire[1]},
					{"Set", func(h header) { h.Set(name, "new") }, "new", wire[1]},
					{"Del, Set", func(h header) { h.Del(name); h.Set(name, "new") }, "new", ""},
					{"Del, Add", func(h header) { h.Del(name); h.Add(name, "new") }, "new", ""},
					{"AddTrailer of another, Set", func(h header) { _ = h.AddTrailer("X-Sum"); h.Set(name, "new") }, "new", wire[1]},
					// Announced here as well, the name is a trailer.
					{"AddTrailer, Set", func(h header) { _ = h.AddTrailer(name); h.Set(name, "new") }, "", name + ": new\r\n"},
					{"SetTrailer, Set", func(h header) { _ = h.SetTrailer(name); h.Set(name, "new") }, "", name + ": new\r\n"},
				} {
					h := read(t, name+": old\r\n"+wire[0]+"Transfer-Encoding: chunked\r\n\r\n0\r\n"+wire[1]+"\r\n")
					tc.set(h)
					var head []string
					for line := range strings.SplitSeq(string(h.Header()), "\r\n") {
						if v, ok := strings.CutPrefix(line, name+": "); ok {
							head = append(head, v)
						}
					}
					if got := strings.Join(head, ","); got != tc.head {
						t.Errorf("%s of %s after %q: header section has %q, want %q", tc.name, name, wire, got, tc.head)
					}
					if got := string(h.TrailerHeader()); got != tc.trailer+"\r\n" {
						t.Errorf("%s of %s after %q: trailer section = %q, want %q", tc.name, name, wire, got, tc.trailer+"\r\n")
					}
					if got := string(h.Peek(name)); tc.name != "nothing" && got != "new" {
						t.Errorf("%s of %s after %q: Peek = %q, want new", tc.name, name, wire, got)
					}
				}
			}
		}
	}
}

// The names announced here are not limited to what 16 bits can count.
func TestAnnounce65536Trailers(t *testing.T) {
	t.Parallel()

	var list strings.Builder
	for i := range 1<<16 - 1 {
		fmt.Fprintf(&list, "X-%d,", i)
	}
	for name, announce := range map[string]func(h trailerValueHeader) error{
		"one more": func(h trailerValueHeader) error {
			if err := h.SetTrailer(list.String()); err != nil {
				return err
			}
			return h.AddTrailer("X-Last")
		},
		"at once": func(h trailerValueHeader) error {
			return h.SetTrailer(list.String() + "X-Last")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var h ResponseHeader
			if err := announce(&h); err != nil {
				t.Fatal(err)
			}
			h.Set("X-0", "first")
			h.Set("X-Last", "last")
			if got := string(h.TrailerHeader()); got != "X-0: first\r\nX-Last: last\r\n\r\n" {
				t.Fatalf("trailer section = %q, want both values", got)
			}
		})
	}
}
