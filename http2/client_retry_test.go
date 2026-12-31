package http2

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// A refusal can arrive after the whole upload. The second attempt has
// the same method, target and bytes, and a stream of its own.
func TestClientReplaysUnprocessedPOST(t *testing.T) {
	for _, tc := range []struct {
		name   string
		goAway bool
		code   xhttp2.ErrCode
	}{
		{"refused", false, xhttp2.ErrCodeRefusedStream},
		{"graceful", true, xhttp2.ErrCodeNo},
		{"error", true, xhttp2.ErrCodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln := listenPeer(t)
			hc, _ := newPeerClient(t, ln, &ClientConfig{})
			hc.MaxConns = 1
			done := doAsync(hc, "POST", "/charge", []byte("amount=42"), nil)
			read := func(p *clientPeer) uint32 {
				t.Helper()
				h := p.nextHeaders()
				if h.header(":method") != "POST" || h.header(":path") != "/charge" {
					t.Fatalf("wrong headers %v", h.fields)
				}
				var data []byte
				p.until(func(f peerFrame) bool {
					if f.typ == xhttp2.FrameData && f.streamID == h.streamID {
						data = append(data, f.data...)
						return f.endStream
					}
					return false
				})
				if string(data) != "amount=42" {
					t.Fatalf("body = %q", data)
				}
				return h.streamID
			}
			first := acceptPeer(t, ln)
			id := read(first)
			next := first
			if tc.goAway {
				first.write(func(f *xhttp2.Framer) error { return f.WriteGoAway(math.MaxInt32, xhttp2.ErrCodeNo, nil) })
				first.write(func(f *xhttp2.Framer) error { return f.WriteGoAway(0, tc.code, nil) })
				next = acceptPeer(t, ln)
			} else {
				first.write(func(f *xhttp2.Framer) error { return f.WriteRSTStream(id, tc.code) })
			}
			second := read(next)
			if first == next && second == id {
				t.Fatal("retry reused the stream")
			}
			next.writeHeaders(second, true, ":status", "200")
			if err := waitResultOf(t, done); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An informational or final response contradicts a later claim that the
// request never reached the application.
func TestClientRefusalAfterResponseUsesPolicy(t *testing.T) {
	for _, status := range []string{"103", "200"} {
		t.Run(status, func(t *testing.T) {
			ln := listenPeer(t)
			hc, _ := newPeerClient(t, ln, &ClientConfig{})
			done := doAsync(hc, "POST", "/charge", nil, nil)
			p := acceptPeer(t, ln)
			id := p.nextHeaders().streamID
			p.writeHeaders(id, false, ":status", status)
			p.write(func(f *xhttp2.Framer) error { return f.WriteRSTStream(id, xhttp2.ErrCodeRefusedStream) })
			if err := waitResultOf(t, done); !errors.Is(err, ErrRefusedStream) {
				t.Fatalf("Do = %v, want the refusal", err)
			}
			for _, f := range p.sync() {
				if f.typ == xhttp2.FrameHeaders {
					t.Fatal("retried after receiving a response")
				}
			}
		})
	}
}

// A GOAWAY covers the stream it names. Only the later request may be
// repeated, even if the first connection then goes away.
func TestClientRetriesOnlyAboveGoAway(t *testing.T) {
	ln := listenPeer(t)
	hc, _ := newPeerClient(t, ln, &ClientConfig{})
	first := doAsync(hc, "POST", "/first", nil, nil)
	p := acceptPeer(t, ln)
	id := p.nextHeaders().streamID
	second := doAsync(hc, "POST", "/second", nil, nil)
	p.nextHeaders()
	p.write(func(f *xhttp2.Framer) error { return f.WriteGoAway(id, xhttp2.ErrCodeNo, nil) })
	q := acceptPeer(t, ln)
	h := q.nextHeaders()
	if h.header(":path") != "/second" {
		t.Fatalf("retried %q", h.header(":path"))
	}
	q.writeHeaders(h.streamID, true, ":status", "204")
	if err := waitResultOf(t, second); err != nil {
		t.Fatal(err)
	}
	_ = p.conn.Close()
	if err := waitResultOf(t, first); err == nil {
		t.Fatal("covered POST succeeded without a response")
	}
}

func TestClientUnprocessedPOSTAttempts(t *testing.T) {
	ln := listenPeer(t)
	hc, _ := newPeerClient(t, ln, &ClientConfig{})
	hc.MaxIdemponentCallAttempts = 3
	done := doAsync(hc, "POST", "/", nil, nil)
	p := acceptPeer(t, ln)
	var last uint32
	for range hc.MaxIdemponentCallAttempts {
		last = p.nextHeaders().streamID
		p.write(func(f *xhttp2.Framer) error { return f.WriteRSTStream(last, xhttp2.ErrCodeRefusedStream) })
	}
	err := waitResultOf(t, done)
	if se, ok := errors.AsType[*StreamError](err); !ok || se.StreamID != last || !errors.Is(err, ErrRefusedStream) {
		t.Fatalf("last refusal = %v, want stream %d", err, last)
	}
}

func TestClientUnprocessedPOSTCallbackOrder(t *testing.T) {
	ln := listenPeer(t)
	hc, _ := newPeerClient(t, ln, &ClientConfig{})
	hc.RetryIf = func(*fasthttp.Request) bool { t.Error("called RetryIf"); return true } //nolint:staticcheck // check all three callbacks
	hc.RetryIfErr = func(*fasthttp.Request, int, error) (bool, bool) { t.Error("called RetryIfErr"); return false, true }
	calls := 0
	hc.RetryIfErrUpstream = func(_ *fasthttp.Request, attempt int, err error, upstream string) (bool, bool) {
		calls++
		if !errors.Is(err, ErrRefusedStream) || attempt != calls || upstream != hc.Addr {
			t.Errorf("attempt %d, err %v, upstream %q", attempt, err, upstream)
		}
		return false, attempt == 1
	}
	done := doAsync(hc, "POST", "/", nil, nil)
	p := acceptPeer(t, ln)
	for range 2 {
		id := p.nextHeaders().streamID
		p.write(func(f *xhttp2.Framer) error { return f.WriteRSTStream(id, xhttp2.ErrCodeRefusedStream) })
	}
	if err := waitResultOf(t, done); !errors.Is(err, ErrRefusedStream) || calls != 2 {
		t.Fatalf("Do = %v after %d callbacks", err, calls)
	}
}

func TestClientUnprocessedPOSTForm(t *testing.T) {
	ln := listenPeer(t)
	hc, _ := newPeerClient(t, ln, &ClientConfig{})
	hc.MaxIdemponentCallAttempts = 2
	var req fasthttp.Request
	req.SetRequestURI("http://" + hc.Addr + "/")
	req.Header.SetMethod("POST")
	req.PostArgs().Set("amount", "42")
	const budget = 2 * time.Second
	req.SetTimeout(budget)
	done := make(chan error, 1)
	go func() { done <- hc.Do(&req, nil) }()
	p := acceptPeer(t, ln)
	h := p.nextHeaders()
	p.until(func(f peerFrame) bool { return f.typ == xhttp2.FrameData && f.endStream })
	p.write(func(f *xhttp2.Framer) error { return f.WriteRSTStream(h.streamID, xhttp2.ErrCodeRefusedStream) })
	h = p.nextHeaders()
	if h.header("content-type") != "application/x-www-form-urlencoded" {
		t.Fatalf("retried form as %q", h.header("content-type"))
	}
	frames := p.until(func(f peerFrame) bool { return f.typ == xhttp2.FrameData && f.endStream })
	if f := frames[len(frames)-1]; string(f.data) != "amount=42" {
		t.Fatalf("form = %q", f.data)
	}
	p.writeHeaders(h.streamID, true, ":status", "200")
	if err := waitResultOf(t, done); err != nil {
		t.Fatal(err)
	}
}

// A GOAWAY does not release the slot of a lower stream still in flight.
// The refused POST waits for ordinary pool admission on a new connection.
func TestClientUnprocessedPOSTWaitsForDrainingSlot(t *testing.T) {
	ln := listenPeer(t)
	hc, tr := newPeerClient(t, ln, &ClientConfig{})
	hc.MaxConns = 1
	hc.MaxConnWaitTimeout = 5 * time.Second
	held := doAsync(hc, "GET", "/held", nil, nil)
	peer := acceptPeer(t, ln)
	id := peer.nextHeaders().streamID
	pool := clientPoolFor(t, tr, hc)
	done := doAsync(hc, "POST", "/save", []byte("amount=42"), nil)
	readPOST := func(p *clientPeer) uint32 {
		t.Helper()
		h := p.nextHeaders()
		frames := p.until(func(f peerFrame) bool { return f.typ == xhttp2.FrameData && f.endStream })
		if h.header(":method") != "POST" || string(frames[len(frames)-1].data) != "amount=42" {
			t.Fatal("wrong method or body")
		}
		return h.streamID
	}
	readPOST(peer)
	peer.write(func(f *xhttp2.Framer) error { return f.WriteGoAway(id, xhttp2.ErrCodeNo, nil) })
	waitUntil(t, "the POST to queue behind the draining stream", func() bool { return pool.waiters.Load() == 1 })
	if hc.ConnsCount() != 1 {
		t.Fatal("retry exceeded MaxConns")
	}
	peer.writeHeaders(id, true, ":status", "200")
	if err := waitResultOf(t, held); err != nil {
		t.Fatal(err)
	}
	next := acceptPeer(t, ln)
	next.writeHeaders(readPOST(next), true, ":status", "204")
	if err := waitResultOf(t, done); err != nil {
		t.Fatal(err)
	}
}
