package http2

import (
	"bytes"
	"io"
	"math"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// Rules of RFC 9113, 9218 and 8441 that a request, a SETTINGS frame or a
// stream's state has to meet.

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
	// What a Host set in the URI's place has to be, for any method.
	var encoder headerEncoder
	for authority, want := range map[string]bool{
		"example.com": true, "example.com:443": true, "EXAMPLE.com": true, "my_host:80": true, "b\xc3\xbccher.example": true,
		"127.0.0.1:8080": true, "[::1]:443": true, "[2001:db8::1]": true, "example.com:": true,
		"host/path:443": false, "bad host:443": false, "exa\tmple.com": false, "example.com?x": false, "http://example.com": false,
		"user@example.org:443": false, "example.com:80:443": false, "example.com:8a": false,
		"[example.com]:443": false, "2001:db8::1": false, "[::1": false,
	} {
		// The second time is answered from what the parser remembers.
		for range 2 {
			if err := encoder.checkAuthority([]byte(authority)); (err == nil) != want {
				t.Errorf("checkAuthority(%q) = %v, want valid: %v", authority, err, want)
			}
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

// A Host the caller sets in the URI's place (UseHostHeader) becomes the
// :authority, and isn't parsed with the URI. The client validates it as a
// host and port before anything is sent, whatever the method: a malformed
// :authority is the peer's to reject otherwise (RFC 9113, Section 8.3.1),
// userinfo included.
func TestClientRejectsInvalidHostOverride(t *testing.T) {
	listener := listenPeer(t)
	client, _ := newPeerClient(t, listener, &ClientConfig{})
	do := func(method, authority string) <-chan error {
		done := make(chan error, 1)
		go func() {
			var request fasthttp.Request
			request.SetRequestURI("http://" + client.Addr + "/")
			request.Header.SetMethod(method)
			request.Header.SetHost(authority)
			request.UseHostHeader = true
			done <- client.Do(&request, &fasthttp.Response{})
		}()
		return done
	}
	const alias = "Alias.example:8443"
	sent := do(fasthttp.MethodGet, alias)
	peer := acceptPeer(t, listener)
	request := peer.nextHeaders()
	if got := request.header(":authority"); got != alias {
		t.Fatalf(":authority = %q, want the Host set in the URI's place, %q", got, alias)
	}
	peer.writeHeaders(request.streamID, true, ":status", "200")
	if err := waitResultOf(t, sent); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{fasthttp.MethodGet, fasthttp.MethodConnect} {
		for _, authority := range []string{"host/path:443", "bad host:443", "[example.com]:443", "user@example.org:443"} {
			done := do(method, authority)
			timeout := time.After(2 * time.Second)
			for returned := false; !returned; {
				select {
				case frame, ok := <-peer.frames:
					if !ok {
						t.Fatal("connection closed")
					}
					if frame.typ == xhttp2.FrameHeaders {
						peer.writeHeaders(frame.streamID, true, ":status", "403")
						t.Errorf("sent %s with :authority=%q", frame.header(":method"), frame.header(":authority"))
					}
				case err := <-done:
					if err == nil {
						t.Errorf("Do(%s, Host %q) returned nil", method, authority)
					}
					returned = true
				case <-timeout:
					t.Fatalf("Do(%s, Host %q) didn't return", method, authority)
				}
			}
		}
	}
}
