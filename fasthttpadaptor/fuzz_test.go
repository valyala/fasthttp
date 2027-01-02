package fasthttpadaptor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
	"golang.org/x/net/http/httpguts"
)

type fuzzDiscardLogger struct{}

func (fuzzDiscardLogger) Printf(string, ...any) {}

// An adapted handler must give a client what net/http gives it: the same
// status, headers, body and trailers, whatever order the handler sets, writes
// and flushes them in.
func FuzzHandler(f *testing.F) {
	f.Add([]byte("\x00\x05\x06\x08\x0a"), "value", uint8(0))
	f.Add([]byte("\x02\x00\x05\x06\x08\x00\x03"), "one", uint8(0))
	f.Add([]byte("\x02\x05\x08\x03"), "one", uint8(1))
	f.Add([]byte("\x07\x06\x07\x05"), strings.Repeat("large", 9000), uint8(0))
	f.Add([]byte("\x14\x05\x06\x0a"), "no content", uint8(2))

	// The handler runs on both servers, one request at a time.
	var steps []byte
	var value string
	var read [][]byte
	// A client can have a flushed response before the handler returns.
	done := make(chan struct{}, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		// The adaptor has the whole body before the handler runs. Without
		// this net/http discards what is unread at the first Write.
		_ = http.NewResponseController(w).EnableFullDuplex()
		w.Header().Set("Content-Type", "text/plain")
		fuzzHandlerSteps(w, r, steps, value, &read)
		// With an unread body net/http closes the connection unannounced.
		_, _ = io.Copy(io.Discard, r.Body)
	})
	netClient := fuzzClient(f, func(ln net.Listener) { _ = (&http.Server{Handler: handler}).Serve(ln) })
	fastClient := fuzzClient(f, func(ln net.Listener) {
		_ = (&fasthttp.Server{Handler: NewFastHTTPHandler(handler), Logger: fuzzDiscardLogger{}}).Serve(ln)
	})
	f.Fuzz(func(t *testing.T, data []byte, text string, mode uint8) {
		if len(data) > 16 || len(text) > 1<<16 {
			return
		}
		steps, value = data, text
		method := []string{http.MethodPost, http.MethodHead, http.MethodGet}[mode%3]
		do := func(client *http.Client) (string, [][]byte) {
			read = nil
			var body io.Reader = http.NoBody
			if method == http.MethodPost {
				body = strings.NewReader(text)
			}
			req, err := http.NewRequest(method, "http://example.com/", body) //nolint:noctx // Nothing to cancel.
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%v (adaptor: %v)", err, client == fastClient)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			<-done
			if resp.StatusCode == http.StatusNotModified {
				resp.Header.Del("Content-Type") // Only net/http drops it.
			}
			var trailers []string
			for k, v := range resp.Trailer {
				if len(v) > 0 {
					trailers = append(trailers, fmt.Sprintf("%s: %q", k, v))
				}
			}
			slices.Sort(trailers)
			return fmt.Sprintf("status %d\nX-A: %q\nX-B: %q\nContent-Type: %q\ntrailers %q\nbody %q", resp.StatusCode,
				resp.Header["X-A"], resp.Header["X-B"], resp.Header["Content-Type"], trailers, got), read
		}
		want, wantRead := do(netClient)
		got, gotRead := do(fastClient)
		if got != want {
			t.Fatalf("%s with steps %x: adaptor:\n%.2000s\nnet/http:\n%.2000s", method, data, got, want)
		}
		if !slices.EqualFunc(gotRead, wantRead, bytes.Equal) {
			t.Fatalf("%s with steps %x: handler read %.1000q, with net/http %.1000q", method, data, gotRead, wantRead)
		}
	})
}

func fuzzClient(f *testing.F, serve func(net.Listener)) *http.Client {
	ln := fasthttputil.NewInmemoryListener()
	go serve(ln)
	transport := &http.Transport{
		DialContext:        func(context.Context, string, string) (net.Conn, error) { return ln.Dial() },
		DisableCompression: true,
	}
	f.Cleanup(func() {
		transport.CloseIdleConnections()
		_ = ln.Close()
	})
	return &http.Client{Transport: transport}
}

func fuzzHandlerSteps(w http.ResponseWriter, r *http.Request, steps []byte, value string, read *[][]byte) {
	h := w.Header()
	committed, copied := false, false
	announced := map[string]bool{}
	for i, step := range steps {
		name := []string{"X-A", "X-B"}[step>>4&1]
		short := fmt.Sprintf("v%d", i)
		op := step & 0xf
		switch op {
		case 0, 1, 2, 9:
			// Unlike net/http, the adaptor still sends headers that are set
			// after the header was committed, if nothing was flushed yet.
			if committed && (op == 2 || !announced[name]) {
				continue
			}
		case 4, 5, 6, 7, 8, 11:
			committed = true
		}
		copied = copied || op == 7 || op == 8 || op == 11
		switch op {
		case 0:
			h.Set(name, short)
		case 1:
			h.Add(name, short)
		case 2:
			if !announced[name] { // net/http repeats the values with the name.
				h.Add("Trailer", name)
				announced[name] = true
			}
		case 3:
			h.Add(http.TrailerPrefix+name, short)
		case 4:
			w.WriteHeader([]int{http.StatusNotFound, http.StatusNoContent, http.StatusCreated, http.StatusNotModified}[step>>4&3])
		case 5:
			_, _ = io.WriteString(w, value)
		case 6:
			w.(http.Flusher).Flush() //nolint:forcetypeassert
		case 7:
			_, _ = io.Copy(w, r.Body)
		case 8:
			// Hides the writer, so the body passes through a buffer.
			_, _ = io.Copy(struct{ io.Writer }{w}, r.Body)
		case 9:
			h.Del(name)
		case 10:
			p := make([]byte, 1+int(step>>4)*100)
			n, _ := io.ReadFull(r.Body, p)
			if !copied { // How much a failed copy takes is up to the writer.
				*read = append(*read, p[:n])
			}
		case 11:
			bw := bufio.NewWriterSize(w, 16)
			_, _ = io.Copy(bw, r.Body)
			_ = bw.Flush()
		}
	}
}

// A trailer, which a client controls, must never replace or hide a header
// that the application set on a request that it forwards.
func FuzzConvertRequestTrailers(f *testing.F) {
	f.Add("X-User", "x-user", "admin", "guest", "body", false)
	f.Add("X-User", "X-User", "admin", "guest", "", true)
	f.Add("User-Agent", "user-agent", "a", "b", "body", true)
	f.Add("X-User", "X-Other", "admin", "guest", "body", false)
	f.Fuzz(func(t *testing.T, name, trailer, value, trailerValue, body string, disableNormalizing bool) {
		if len(name)+len(trailer) > 128 || len(value)+len(trailerValue)+len(body) > 1024 {
			return
		}
		for _, s := range []string{name, trailer} {
			if !httpguts.ValidHeaderFieldName(s) {
				return
			}
		}
		if !httpguts.ValidHeaderFieldValue(value) || !httpguts.ValidHeaderFieldValue(trailerValue) {
			return
		}
		value = textproto.TrimString(value)
		trailerValue = textproto.TrimString(trailerValue)
		key := http.CanonicalHeaderKey(name)
		if !strings.HasPrefix(key, "X-") && (key != "User-Agent" || value == "") {
			// Fields with a meaning of their own change the message, and an
			// empty User-Agent isn't sent.
			return
		}
		r, err := http.NewRequest(http.MethodPost, "http://example.com/", io.NopCloser(strings.NewReader(body))) //nolint:noctx // Isn't sent.
		if err != nil {
			t.Fatal(err)
		}
		r.Header[name] = []string{value}
		r.Trailer = http.Header{trailer: {trailerValue}}

		var req fasthttp.Request
		if disableNormalizing {
			req.Header.DisableNormalizing()
		}
		ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
		var wire bytes.Buffer
		bw := bufio.NewWriter(&wire)
		if err := errors.Join(req.Write(bw), bw.Flush()); err != nil {
			t.Fatal(err)
		}
		got, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire.Bytes())))
		if err != nil {
			t.Fatalf("%v in %q", err, wire.Bytes())
		}
		gotBody, err := io.ReadAll(got.Body)
		if err != nil || string(gotBody) != body {
			t.Fatalf("body %q, %v in %q", gotBody, err, wire.Bytes())
		}
		if v := got.Header[key]; len(v) != 1 || v[0] != value {
			t.Fatalf("header %s is %q, want %q in %q", key, v, value, wire.Bytes())
		}
		trailerKey := http.CanonicalHeaderKey(trailer)
		v, sent := got.Trailer[trailerKey]
		if trailerKey == key && sent {
			t.Fatalf("trailer sent under the name of a header in %q", wire.Bytes())
		}
		if trailerKey != key && strings.HasPrefix(trailerKey, "X-") && (len(v) != 1 || v[0] != trailerValue) {
			t.Fatalf("trailer %s is %q, want %q in %q", trailerKey, v, trailerValue, wire.Bytes())
		}
		if trailerKey == key || !strings.HasPrefix(trailerKey, "X-") {
			return
		}

		// The same goes for a header that is set after the conversion.
		r.Body = io.NopCloser(strings.NewReader(body))
		req.Reset()
		if disableNormalizing {
			req.Header.DisableNormalizing()
		}
		ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
		if v := req.Header.Peek(trailer); v != nil {
			t.Fatalf("trailer %s visible as header %q", trailer, v)
		}
		if v := req.Header.PeekTrailer(trailer); string(v) != trailerValue {
			t.Fatalf("PeekTrailer(%s) is %q, want %q", trailer, v, trailerValue)
		}
		req.Header.Set(trailer, "local")
		wire.Reset()
		if err := errors.Join(req.Write(bw), bw.Flush()); err != nil {
			t.Fatal(err)
		}
		got, err = http.ReadRequest(bufio.NewReader(bytes.NewReader(wire.Bytes())))
		if err != nil {
			t.Fatalf("%v in %q", err, wire.Bytes())
		}
		gotBody, err = io.ReadAll(got.Body)
		if err != nil || string(gotBody) != body {
			t.Fatalf("body %q, %v in %q", gotBody, err, wire.Bytes())
		}
		if v := got.Header[trailerKey]; len(v) != 1 || v[0] != "local" {
			t.Fatalf("header %s set after the conversion is %q in %q", trailerKey, v, wire.Bytes())
		}
		if v := got.Trailer[trailerKey]; len(v) != 0 { // The announcement may stay.
			t.Fatalf("trailer %q sent under the name of a header in %q", v, wire.Bytes())
		}
	})
}
