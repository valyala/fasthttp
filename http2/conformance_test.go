package http2

import (
	"bytes"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// Rules of RFC 9113, 9218 and 8441 that a request, a SETTINGS frame or a
// stream's state has to meet.

// A request whose Host names another entity than its :authority is malformed
// (RFC 9113, Section 8.3.1). The two name the same one when they differ in
// case, or in a port that is the default of the request's scheme, and no
// other port.
func TestHostMayDifferFromAuthorityInSpellingOnly(t *testing.T) {
	protocol := testProtocolContext(t)
	for _, tc := range []struct {
		scheme, authority, host string
		same                    bool
	}{
		{"http", "example.com", "EXAMPLE.COM", true},
		{"http", "example.com", "EXAMPLE.COM:80", true},
		{"http", "example.com:80", "example.com", true},
		{"https", "example.com", "example.com:443", true},
		{"https", "[2001:db8::1]:443", "[2001:DB8::1]", true},
		{"https", "example.com", "example.com:80", false},
		{"http", "example.com", "example.com:443", false},
		{"http", "example.com", "example.com:8080", false},
		{"http", "example.com", "example.org", false},
		{"http", "example.com", "example.com80", false},
		{"http", "a", "a:80:80", false},
	} {
		t.Run(tc.scheme+" "+tc.authority+" "+tc.host, func(t *testing.T) {
			var request fasthttp.RequestCtx
			parsed, err := populateRequest(&request, []hpack.HeaderField{
				{Name: ":method", Value: "GET"},
				{Name: ":scheme", Value: tc.scheme},
				{Name: ":authority", Value: tc.authority},
				{Name: ":path", Value: "/"},
				{Name: "host", Value: tc.host},
			}, protocol, false)
			if accepted := err == nil && parsed.refusal == nil; accepted != tc.same {
				t.Fatalf("populateRequest() accepted the request: %v (error %v), want %v", accepted, err, tc.same)
			}
			if tc.same && string(request.Host()) != tc.authority {
				t.Fatalf("Host() = %q, want the :authority %q", request.Host(), tc.authority)
			}
		})
	}
}

// An :authority that is present isn't empty: Host stands in for one that is
// absent, and not for that (RFC 9113, Section 8.3.1). The authority of a
// CONNECT is the host and port to connect to (Section 8.5), which the server
// requires of a request and the client of the one it sends: a host, one
// colon and digits, any other colon being inside the brackets of an IP
// literal.
func TestAuthorityRules(t *testing.T) {
	protocol := testProtocolContext(t)
	for _, scenario := range []struct {
		name   string
		fields []hpack.HeaderField
	}{
		{"plain CONNECT without port", []hpack.HeaderField{
			{Name: ":method", Value: "CONNECT"}, {Name: ":authority", Value: "example.com"},
		}},
		{"present but empty authority", []hpack.HeaderField{
			{Name: ":method", Value: "GET"},
			{Name: ":scheme", Value: "https"},
			{Name: ":authority"},
			{Name: ":path", Value: "/"},
			{Name: "host", Value: "alias.example"},
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var request fasthttp.RequestCtx
			parsed, err := populateRequest(&request, scenario.fields, protocol, false)
			if err == nil && parsed.refusal == nil {
				t.Fatalf("request accepted with effective host %q", request.Host())
			}
		})
	}
	for _, authority := range []string{"example.com", "2001:db8::1", "example.com:80:443"} {
		t.Run("outbound plain CONNECT to "+authority, func(t *testing.T) {
			var encoder headerEncoder
			encoder.initHeaderEncoder(defaultHeaderTableSize)
			var req fasthttp.Request
			req.SetRequestURI("https://example.com/")
			req.Header.SetMethod(fasthttp.MethodConnect)
			req.Header.SetHost(authority)
			req.UseHostHeader = true
			var protocolClient fasthttp.ProtocolClientContext
			if _, _, err := protocolClient.PrepareRequest(&req); err != nil {
				return
			}
			block, err := encoder.encodeRequestHeaders(&req, wireOnlyFields{}, 1<<20, false)
			if err != nil {
				return
			}
			fields, err := hpack.NewDecoder(defaultHeaderTableSize, nil).DecodeFull(block)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range fields {
				if field.Name == ":authority" && field.Value == authority {
					t.Fatalf("encoded plain CONNECT with :authority=%q", field.Value)
				}
			}
		})
	}
	// What an authority has to be, for any method and wherever it is from.
	var checker requestAuthority
	for authority, want := range map[string]bool{
		"example.com": true, "example.com:443": true, "EXAMPLE.com": true, "my_host:80": true,
		"127.0.0.1:8080": true, "[::1]:443": true, "[2001:db8::1]": true, "example.com:": true,
		"host/path:443": false, "bad host:443": false, "exa\tmple.com": false, "example.com?x": false, "http://example.com": false,
		"user@example.org:443": false, "example.com:80:443": false, "example.com:8a": false,
		"[example.com]:443": false, "2001:db8::1": false, "[::1": false, "[fe80::1%en0]:443": false,
		`a"b:443`: false, "a<b>:443": false, "b\xc3\xbccher.example": false,
	} {
		// The second time a valid one is the one remembered.
		for range 2 {
			if err := checker.check(authority, []byte(authority)); (err == nil) != want {
				t.Errorf("check(%q) = %v, want valid: %v", authority, err, want)
			}
		}
	}
	// The zone of an IPv6 address stays with the sender. A URI's host has it
	// unescaped and ends it at the last bracket; a Host its caller wrote has
	// it as a URI spells it, or isn't one.
	for _, scenario := range []struct {
		host  string
		ofURI bool
		want  string
		fails bool
	}{
		{host: "[fe80::1%en0]:443", ofURI: true, want: "[fe80::1]:443"},
		{host: "[fe80::1%]en0]:8080", ofURI: true, want: "[fe80::1]:8080"},
		{host: "[fe80::1%Ethernet 2]:443", ofURI: true, want: "[fe80::1]:443"},
		{host: "[fe80::1%25en0]:443", ofURI: true, want: "[fe80::1]:443"},
		{host: "[fe80::1%]:443", ofURI: true, fails: true},
		{host: "[fe80::1%bad/zone]:443", ofURI: true, fails: true},
		{host: "[junk%en0]:443", ofURI: true, fails: true},
		{host: "[fe80::1%25en0]", want: "[fe80::1]"},
		{host: "[fe80::1%25en0]:8443", want: "[fe80::1]:8443"},
		{host: "[fe80::1%en0]:443", fails: true},
		{host: "[fe80::1%]:443", fails: true},
		{host: "[fe80::1%25bad/zone]:443", fails: true},
		{host: "[fe80::1]:443", want: "[fe80::1]:443"},
		{host: "example.com:443", want: "example.com:443"},
		{host: "100%.example", want: "100%.example"},
		{host: ""},
	} {
		got, err := checker.withoutZone([]byte(scenario.host), scenario.ofURI)
		if (err != nil) != scenario.fails || string(got) != scenario.want {
			t.Errorf("withoutZone(%q, of a URI: %v) = %q, %v; want %q, failing: %v",
				scenario.host, scenario.ofURI, got, err, scenario.want, scenario.fails)
		}
	}
	// And a CONNECT's on top of that.
	for authority, want := range map[string]bool{
		"example.com:443": true, "[2001:db8::1]:443": true, "127.0.0.1:80": true,
		"": false, "example.com": false, "example.com:": false, ":443": false, "example.com:8a": false,
		"example.com:+80": false, "example.com:80:443": false,
		"2001:db8::1": false, "[2001:db8::1]": false, "[2001:db8::1]:": false, "[]:443": false,
	} {
		if got := authorityHasPort(authority); got != want {
			t.Errorf("authorityHasPort(%q) = %v, want %v", authority, got, want)
		}
	}
}

// SETTINGS_ENABLE_CONNECT_PROTOCOL isn't withdrawn once it was sent (RFC 8441,
// Section 3), and SETTINGS_NO_RFC7540_PRIORITIES keeps the value of the first
// SETTINGS frame (RFC 9218, Section 2.1).
func TestSettingsThatMayNotChange(t *testing.T) {
	for _, id := range []xhttp2.SettingID{xhttp2.SettingEnableConnectProtocol, xhttp2.SettingNoRFC7540Priorities} {
		t.Run(id.String(), func(t *testing.T) {
			conn := settingsTestConn(t, 0)
			apply := func(value uint32) error {
				var wire bytes.Buffer
				if err := xhttp2.NewFramer(&wire, nil).WriteSettings(xhttp2.Setting{ID: id, Val: value}); err != nil {
					t.Fatal(err)
				}
				frame, err := xhttp2.NewFramer(nil, &wire).ReadFrame()
				if err != nil {
					t.Fatal(err)
				}
				return conn.processSettings(frame.(*xhttp2.SettingsFrame)) //nolint:forcetypeassert
			}
			if err := apply(1); err != nil {
				t.Fatal(err)
			}
			if err := apply(0); err == nil {
				t.Errorf("client accepted %v transition from 1 to 0", id)
			} else if code, ok := goAwayCode(err); !ok || code != xhttp2.ErrCodeProtocol {
				t.Errorf("client: got %v, want PROTOCOL_ERROR", err)
			}
			if id == xhttp2.SettingNoRFC7540Priorities {
				server := &serverConn{}
				if err := server.applySettings([]xhttp2.Setting{{ID: id, Val: 1}}); err != nil {
					t.Fatal(err)
				}
				if err := server.applySettings([]xhttp2.Setting{{ID: id, Val: 0}}); err == nil {
					t.Errorf("server accepted %v transition from 1 to 0", id)
				}
			}
		})
	}
}

// A SETTINGS frame can hold a setting more than once, and its entries take
// effect in order (RFC 9113, Section 6.5.3). After the first frame an entry
// that changes SETTINGS_NO_RFC7540_PRIORITIES is the change RFC 9218, Section
// 2.1 forbids, also when the next entry takes it back; in the first frame the
// last entry is the value.
func TestPriorityModeMayNotChangeWithinALaterFrame(t *testing.T) {
	settingsFrame := func(t *testing.T, settings ...xhttp2.Setting) *xhttp2.SettingsFrame {
		t.Helper()
		var wire bytes.Buffer
		if err := xhttp2.NewFramer(&wire, nil).WriteSettings(settings...); err != nil {
			t.Fatal(err)
		}
		frame, err := xhttp2.NewFramer(nil, &wire).ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		return frame.(*xhttp2.SettingsFrame) //nolint:forcetypeassert
	}
	for _, settled := range []uint32{0, 1} {
		t.Run(strconv.Itoa(int(settled)), func(t *testing.T) {
			value := xhttp2.Setting{ID: xhttp2.SettingNoRFC7540Priorities, Val: settled}
			other := xhttp2.Setting{ID: xhttp2.SettingNoRFC7540Priorities, Val: 1 - settled}
			client := settingsTestConn(t, 0)
			server := &serverConn{}
			if err := client.processSettings(settingsFrame(t, other, value)); err != nil {
				t.Fatalf("client, first frame: %v", err)
			}
			if err := server.applySettings([]xhttp2.Setting{other, value}); err != nil {
				t.Fatalf("server, first frame: %v", err)
			}
			if client.peerNoRFC7540Priorities != settled || server.peerNoRFC7540Priorities != settled {
				t.Fatalf("settled value = %d (client), %d (server); want %d",
					client.peerNoRFC7540Priorities, server.peerNoRFC7540Priorities, settled)
			}
			err := client.processSettings(settingsFrame(t, other, value))
			if code, sent := goAwayCode(err); !sent || code != xhttp2.ErrCodeProtocol {
				t.Errorf("client: a change that the same frame takes back returned %v, want PROTOCOL_ERROR", err)
			}
			err = server.applySettings([]xhttp2.Setting{other, value})
			if failure, ok := errors.AsType[*serverError](err); !ok || failure.code != xhttp2.ErrCodeProtocol {
				t.Errorf("server: a change that the same frame takes back returned %v, want PROTOCOL_ERROR", err)
			}
		})
	}
}

// SETTINGS_INITIAL_WINDOW_SIZE changes the windows of the streams an endpoint
// may still send on (RFC 9113, Section 6.9.2). A stream the client is done
// sending on stays registered while its response is read: its window, which
// the peer may have raised, isn't checked for an overflow nothing can cause.
func TestClientWindowSettingSkipsStreamDoneSending(t *testing.T) {
	listener := listenPeer(t)
	client, _ := newPeerClient(t, listener, &ClientConfig{})
	reader, writer := io.Pipe()
	defer writer.Close()
	var resp fasthttp.Response
	resp.StreamBody = true
	done := make(chan error, 1)
	go func() {
		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI("http://" + client.Addr + "/upload")
		req.SetBodyStream(reader, -1)
		done <- client.Do(&req, &resp)
	}()
	peer := acceptPeer(t, listener)
	request := peer.nextHeaders()
	peer.write(func(framer *xhttp2.Framer) error { return framer.WriteWindowUpdate(request.streamID, 1) })
	peer.sync()
	_ = writer.Close()
	peer.until(func(frame peerFrame) bool {
		return frame.typ == xhttp2.FrameData && frame.streamID == request.streamID && frame.endStream
	})
	peer.writeHeaders(request.streamID, true, ":status", "200")
	if err := waitResultOf(t, done); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.CloseBodyStream() }()
	peer.write(func(framer *xhttp2.Framer) error {
		return framer.WriteSettings(xhttp2.Setting{ID: xhttp2.SettingInitialWindowSize, Val: math.MaxInt32})
	})
	if hasGoAway(peer.syncOrGoAway(), xhttp2.ErrCodeFlowControl) {
		t.Fatal("client sent FLOW_CONTROL_ERROR for a closed stream awaiting its response reader")
	}
}

// The same on the server: a stream the peer reset stays registered while its
// handler runs.
func TestServerWindowSettingSkipsStreamDoneSending(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	server := newTestServer(t, &fasthttp.Server{Handler: func(*fasthttp.RequestCtx) {
		close(started)
		<-release
	}}, ServerConfig{})
	peer := dialRawPeer(t, server.listener.Addr().String())
	_ = peer.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	waitForAck := func() {
		t.Helper()
		for {
			frame, err := peer.framer.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			switch frame := frame.(type) {
			case *xhttp2.SettingsFrame:
				if frame.IsAck() {
					return
				}
				if err := peer.framer.WriteSettingsAck(); err != nil {
					t.Fatal(err)
				}
			case *xhttp2.GoAwayFrame:
				t.Fatalf("server sent GOAWAY(%s), want SETTINGS ACK", frame.ErrCode)
			}
		}
	}
	waitForAck()
	peer.request(1, "/held", true)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	if err := peer.framer.WriteWindowUpdate(1, 1); err != nil {
		t.Fatal(err)
	}
	if err := peer.framer.WriteRSTStream(1, xhttp2.ErrCodeCancel); err != nil {
		t.Fatal(err)
	}
	if err := peer.framer.WriteSettings(xhttp2.Setting{ID: xhttp2.SettingInitialWindowSize, Val: math.MaxInt32}); err != nil {
		t.Fatal(err)
	}
	waitForAck()
}

// The :authority of a request is its Host header, or else its URI's host. A
// Host set in the URI's place (UseHostHeader) and one set with
// Request.SetHost are stored as given, not parsed with the URI: the client
// validates what it is about to send, wherever that is from and whatever the
// method, before anything goes out. A malformed :authority is the peer's to
// reject otherwise (RFC 9113, Section 8.3.1), userinfo included.
func TestClientValidatesAuthorityHoweverSet(t *testing.T) {
	listener := listenPeer(t)
	client, _ := newPeerClient(t, listener, &ClientConfig{})
	setters := map[string]func(req *fasthttp.Request, authority string){
		"Host in the URI's place": func(req *fasthttp.Request, authority string) {
			req.Header.SetHost(authority)
			req.UseHostHeader = true
		},
		"Request.SetHost": (*fasthttp.Request).SetHost,
	}
	do := func(method, authority string, set func(*fasthttp.Request, string)) <-chan error {
		done := make(chan error, 1)
		go func() {
			var request fasthttp.Request
			request.SetRequestURI("http://" + client.Addr + "/")
			request.Header.SetMethod(method)
			set(&request, authority)
			done <- client.Do(&request, &fasthttp.Response{})
		}()
		return done
	}
	const alias = "Alias.example:8443"
	sent := do(fasthttp.MethodGet, alias, setters["Host in the URI's place"])
	peer := acceptPeer(t, listener)
	request := peer.nextHeaders()
	if got := request.header(":authority"); got != alias {
		t.Fatalf(":authority = %q, want the Host set in the URI's place, %q", got, alias)
	}
	peer.writeHeaders(request.streamID, true, ":status", "200")
	if err := waitResultOf(t, sent); err != nil {
		t.Fatal(err)
	}
	for how, set := range setters {
		for _, method := range []string{fasthttp.MethodGet, fasthttp.MethodConnect} {
			for _, authority := range []string{
				"host/path:443", "bad host:443", "[example.com]:443", "user@example.org:443",
				// A zone isn't sent, and still has to be one.
				"[fe80::1%]:443", "[fe80::1%25bad/zone]:443",
			} {
				done := do(method, authority, set)
				timeout := time.After(2 * time.Second)
				for returned := false; !returned; {
					select {
					case frame, ok := <-peer.frames:
						if !ok {
							t.Fatal("connection closed")
						}
						if frame.typ == xhttp2.FrameHeaders {
							peer.writeHeaders(frame.streamID, true, ":status", "403")
							t.Errorf("%s: sent %s with :authority=%q", how, frame.header(":method"), frame.header(":authority"))
						}
					case err := <-done:
						if err == nil {
							t.Errorf("%s: Do(%s, %q) returned nil", how, method, authority)
						}
						returned = true
					case <-timeout:
						t.Fatalf("%s: Do(%s, %q) didn't return", how, method, authority)
					}
				}
			}
		}
	}
}

// The client sends no :authority that this package's server refuses: one
// that the URI parser lets through as a host, but that isn't one on the
// wire, fails before it is sent, and the zone of an IPv6 address, which a
// URI's host keeps unescaped, stays with the sender.
func TestClientSendsNoAuthorityItsServerRefuses(t *testing.T) {
	protocol := testProtocolContext(t)
	for _, scenario := range []struct {
		uri, override string
		sent          string
	}{
		{uri: "https://example.org/", override: `a"b:443`},
		{uri: "https://example.org/", override: "a<b>:443"},
		{uri: "https://example.org/", override: "b\xc3\xbccher.example:443"},
		{uri: "https://[fe80::1%25en0]:443/", sent: "[fe80::1]:443"},
		{uri: "https://example.org/", override: "[fe80::1%25en0]:8443", sent: "[fe80::1]:8443"},
		// A zone is unescaped in a URI's host and may have a bracket in it.
		{uri: "http://[fe80::1%25%5Den0]:8080/", sent: "[fe80::1]:8080"},
		// What a caller wrote for one has to be a zone, though it isn't sent.
		{uri: "https://example.org/", override: "[fe80::1%]:443"},
		{uri: "https://example.org/", override: "[fe80::1%25bad/zone]:443"},
	} {
		var req fasthttp.Request
		req.SetRequestURI(scenario.uri)
		if scenario.override != "" {
			req.Header.SetHost(scenario.override)
			req.UseHostHeader = true
		}
		var client fasthttp.ProtocolClientContext
		if _, _, err := client.PrepareRequest(&req); err != nil {
			t.Fatalf("URI=%q Host=%q: %v", scenario.uri, scenario.override, err)
		}
		var encoder headerEncoder
		encoder.initHeaderEncoder(defaultHeaderTableSize)
		block, err := encoder.encodeRequestHeaders(&req, wireOnlyFields{}, 1<<20, false)
		if err != nil {
			if scenario.sent != "" {
				t.Errorf("URI=%q Host=%q: %v, want :authority %q", scenario.uri, scenario.override, err, scenario.sent)
			}
			continue
		}
		fields, err := hpack.NewDecoder(defaultHeaderTableSize, nil).DecodeFull(block)
		if err != nil {
			t.Fatal(err)
		}
		var incoming fasthttp.RequestCtx
		parsed, err := populateRequest(&incoming, fields, protocol, false)
		if err == nil {
			err = parseRequestURI(&incoming, protocol, "https")
		}
		if err != nil || parsed.refusal != nil {
			t.Errorf("URI=%q Host=%q: sent %v, which the server refuses: %v, %v", scenario.uri, scenario.override, fields, err, parsed.refusal)
		}
		if got := string(incoming.Host()); got != scenario.sent {
			t.Errorf("URI=%q Host=%q: the server got the host %q, want %q", scenario.uri, scenario.override, got, scenario.sent)
		}
	}
}

// What validates a connection's authorities remembers the one it keeps
// sending, not whatever it was given: an authority longer than any real one,
// refused here for the peer's header list limit, leaves no buffer of its size
// behind.
func TestOversizeAuthorityIsNotRetained(t *testing.T) {
	var encoder headerEncoder
	encoder.initHeaderEncoder(defaultHeaderTableSize)
	encode := func(host string) error {
		var req fasthttp.Request
		req.SetRequestURI("https://example.org/")
		req.Header.SetHost(host)
		req.UseHostHeader = true
		var client fasthttp.ProtocolClientContext
		if _, _, err := client.PrepareRequest(&req); err != nil {
			t.Fatal(err)
		}
		_, err := encoder.encodeRequestHeaders(&req, wireOnlyFields{}, 1024, false)
		return err
	}
	const size = 1 << 20
	if err := encode(strings.Repeat("a", size)); err == nil || !strings.Contains(err.Error(), "peer limit") {
		t.Fatalf("expected peer size limit, got %v", err)
	}
	if err := encode("example.org"); err != nil {
		t.Fatal(err)
	}
	if checker := encoder.authority; checker != nil {
		valid, parsed := cap(checker.valid), cap(checker.uri.Host())
		if valid >= size || parsed >= size {
			t.Fatalf("after rejection and small request: retained valid=%d, URI host=%d bytes", valid, parsed)
		}
	}
}

// The peer's header list limit is for what is sent: the zone of an IPv6
// address isn't, and doesn't count toward it.
func TestHeaderListLimitCountsTheAuthoritySent(t *testing.T) {
	encode := func(limit uint64) ([]byte, error) {
		var req fasthttp.Request
		req.SetRequestURI("http://[fe80::1%25" + strings.Repeat("a", 512) + "]:8080/")
		var client fasthttp.ProtocolClientContext
		if _, _, err := client.PrepareRequest(&req); err != nil {
			t.Fatal(err)
		}
		var encoder headerEncoder
		encoder.initHeaderEncoder(defaultHeaderTableSize)
		return encoder.encodeRequestHeaders(&req, wireOnlyFields{}, limit, false)
	}
	block, err := encode(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := hpack.NewDecoder(defaultHeaderTableSize, nil).DecodeFull(block)
	if err != nil {
		t.Fatal(err)
	}
	var size uint64
	for _, field := range fields {
		size += uint64(field.Size())
	}
	if _, err = encode(size); err != nil {
		t.Fatalf("wire header list fits exactly in %d bytes; rejected for bytes not sent: %v", size, err)
	}
}

// The hints of a 103 are the Link fields of the header section. A Link that
// is announced as a trailer and filed there goes out with the trailers, after
// the response, and not ahead of it.
func TestEarlyHintsCarryTheHeaderSectionsLinks(t *testing.T) {
	const late = "</late.css>; rel=preload"
	report := make(chan error, 1)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		header := &ctx.Response.Header
		if err := header.AddTrailer("Link"); err != nil {
			report <- err
			return
		}
		header.Set("Link", late)
		report <- ctx.EarlyHints()
		ctx.SetBodyString("ok")
	}}
	host := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, host.listener.Addr().String())
	peer.request(1, "/", true)
	var earlyLink, finalLink, trailerLink string
	peer.readHeaders(1, func(frame xhttp2.Frame) bool {
		if headers, ok := frame.(*xhttp2.MetaHeadersFrame); ok && headers.StreamID == 1 {
			for _, field := range headers.Fields {
				if field.Name == "link" {
					switch headers.PseudoValue("status") {
					case "103":
						earlyLink = field.Value
					case "200":
						finalLink = field.Value
					case "":
						trailerLink = field.Value
					}
				}
			}
		}
		return isStreamEnd(1)(frame)
	})
	if err := <-report; err != nil {
		t.Fatal(err)
	}
	if earlyLink != "" || finalLink != "" || trailerLink != late {
		t.Fatalf("trailer-only Link: 103=%q, 200=%q, trailers=%q", earlyLink, finalLink, trailerLink)
	}
}

// A Link is a hint under any spelling of its name: with names that aren't
// normalized a `link` is the header section's Link all the same, and goes
// out in the 103 as it goes out in the response.
func TestEarlyHintsCarryALinkOfAnyCase(t *testing.T) {
	const hint = "</style.css>; rel=preload"
	report := make(chan error, 1)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		header := &ctx.Response.Header
		header.DisableNormalizing()
		header.Set("link", hint)
		report <- ctx.EarlyHints()
		ctx.SetBodyString("ok")
	}}
	host := newTestServer(t, server, ServerConfig{})
	peer := dialRawPeer(t, host.listener.Addr().String())
	peer.request(1, "/", true)
	links := map[string]string{}
	peer.readHeaders(1, func(frame xhttp2.Frame) bool {
		if headers, ok := frame.(*xhttp2.MetaHeadersFrame); ok && headers.StreamID == 1 {
			for _, field := range headers.Fields {
				if field.Name == "link" {
					links[headers.PseudoValue("status")] = field.Value
				}
			}
		}
		return isStreamEnd(1)(frame)
	})
	if err := <-report; err != nil {
		t.Fatal(err)
	}
	if links["103"] != hint || links["200"] != hint {
		t.Fatalf("link fields by status = %v, want %q in the 103 and in the 200", links, hint)
	}
}
