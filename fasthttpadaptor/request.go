package fasthttpadaptor

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/valyala/fasthttp"
)

// ConvertRequest converts a fasthttp.Request to an http.Request.
// A successful conversion overwrites r, preserving its context.
// The caller must clean up any previous multipart form files before reusing r.
// forServer should be set to true when the http.Request is going to be passed to a http.Handler.
//
// Request strings are copied so net/http can retain them after the handler
// returns, for example in the HTTP/2 header compression table. Retaining one
// string may keep the other request strings alive too.
//
// r.Body still refers to ctx and must not be read after the handler returns.
//
// Note: ConvertRequest consumes the full request body via ctx.PostBody(),
// buffering it into r.Body even when StreamRequestBody is enabled. As a result,
// adapted handlers calling http.ResponseController.SetReadDeadline cannot
// control the upload timeout for the incoming request body.
func ConvertRequest(ctx *fasthttp.RequestCtx, r *http.Request, forServer bool) error {
	body, err := convertRequest(ctx, r, forServer)
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

// convertRequest is ConvertRequest without r.Body: it returns the bytes of
// the body, which still belong to ctx, for the caller to make one of.
func convertRequest(ctx *fasthttp.RequestCtx, r *http.Request, forServer bool) ([]byte, error) {
	body := ctx.PostBody()
	// Share one allocation for the strings that would otherwise refer to
	// buffers reused by ctx on the next request.
	uri := ctx.RequestURI()
	n := len(uri) + len(ctx.Method()) + len(ctx.Request.Header.Protocol()) + len(ctx.Request.Header.Host())
	for k, v := range ctx.Request.Header.All() {
		n += len(k) + len(v)
	}
	var buf strings.Builder
	buf.Grow(n)
	copyString := func(b []byte) string {
		start := buf.Len()
		buf.Write(b)
		return buf.String()[start:]
	}

	strRequestURI := copyString(uri)

	// A raw fragment ends the path or query in fasthttp. ParseRequestURI
	// would treat it as part of the resource passed to the handler.
	target, _, _ := strings.Cut(strRequestURI, "#")
	authorityForm := false
	switch {
	case strings.HasPrefix(target, "//") && len(ctx.Request.Header.Host()) == 0:
		// Without a Host header fasthttp resolves a network-path reference.
		target = string(ctx.URI().RequestURI())
	case target != "" && target[0] != '/' && ctx.IsConnect() && !targetIsAbsoluteForm(target):
		// A slashless CONNECT target with a path can look like a scheme
		// to net/url (e.g. "x:/admin"). Keep its first path segment.
		path, _, _ := strings.Cut(target, "?")
		if strings.Contains(path, "/") {
			target = "/" + target
		} else {
			// An authority-form target ("example.com:443") is not a URL.
			// Like net/http, parse it as the authority of one.
			authorityForm = true
			target = "http://" + target
		}
	}

	rURL, err := url.ParseRequestURI(target)
	if err != nil {
		return nil, err
	}
	if authorityForm {
		rURL.Scheme = ""
	}

	// Reuse the header map and transfer encoding storage, but discard parsed
	// forms, routing state and other data from the previous request.
	fresh := http.Request{Header: r.Header, TransferEncoding: r.TransferEncoding[:0]}
	*r = *fresh.WithContext(r.Context())
	r.Method = copyString(ctx.Method())
	// net/http spells the HTTP/2 version "HTTP/2.0", and its minor version is 0.
	switch r.Proto = copyString(ctx.Request.Header.Protocol()); r.Proto {
	case "HTTP/1.1":
		r.ProtoMajor, r.ProtoMinor = 1, 1
	case "HTTP/1.0":
		r.ProtoMajor, r.ProtoMinor = 1, 0
	case "HTTP/2", "HTTP/2.0":
		r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
	default:
		var ok bool
		if r.ProtoMajor, r.ProtoMinor, ok = http.ParseHTTPVersion(r.Proto); !ok {
			r.ProtoMajor, r.ProtoMinor = 1, 1
		}
	}
	r.ContentLength = int64(len(body))
	r.Close = ctx.Request.ConnectionClose()
	r.RemoteAddr = ctx.RemoteAddr().String()
	if authorityForm && rURL.Host != "" {
		// Like net/http, take the host of a CONNECT tunnel from its target.
		r.Host = rURL.Host
	} else {
		r.Host = copyString(ctx.Host())
	}
	r.TLS = ctx.TLSConnectionState()
	r.URL = rURL

	if forServer {
		r.RequestURI = strRequestURI
	}

	if r.Header == nil {
		r.Header = make(http.Header)
	} else if len(r.Header) > 0 {
		for k := range r.Header {
			delete(r.Header, k)
		}
	}

	for k, v := range ctx.Request.Header.All() {
		sk := copyString(k)
		sv := copyString(v)

		switch sk {
		case "Transfer-Encoding":
			r.TransferEncoding = append(r.TransferEncoding, sv)
		case fasthttp.HeaderTrailer:
			// The announcement lives in r.Trailer, not in the header map.
		default:
			r.Header.Add(sk, sv)
		}
	}

	// net/http keeps trailers in Request.Trailer, out of the header map. All()
	// above is the header section; the trailer section comes from
	// TrailerHeader().
	if keys := ctx.Request.Header.PeekTrailerKeys(); len(keys) > 0 {
		r.Trailer = make(http.Header, len(keys))
		for _, k := range keys {
			r.Trailer[http.CanonicalHeaderKey(string(k))] = nil
		}
		// TrailerHeader is "Key: Value\r\n" per value, then an empty line.
		section := ctx.Request.Header.TrailerHeader()
		for len(section) > len("\r\n") {
			var line []byte
			line, section, _ = bytes.Cut(section, strCRLF)
			if k, v, ok := bytes.Cut(line, strColonSpace); ok {
				name := http.CanonicalHeaderKey(string(k))
				r.Trailer[name] = append(r.Trailer[name], string(v))
			}
		}
		if !forServer && !slices.Contains(r.TransferEncoding, "chunked") {
			// net/http writes trailers only after a chunked body.
			r.ContentLength = -1
			r.TransferEncoding = append(r.TransferEncoding, "chunked")
		}
	}

	return body, nil
}

// ConvertNetHTTPRequestToFastHTTPRequest converts an http.Request to a
// fasthttp.Request.
//
// req is not reset before the conversion: if it may contain data from a
// previous use, call req.Reset() first.
//
// The request body is not copied. If r.Body is non-nil and not http.NoBody,
// it is attached to req via SetBodyStream. This means:
//   - r.Body must remain readable for as long as req may need to read it.
//   - r.Body should not be read from, written to, or closed by the caller
//     until req is done with it.
//   - The same r.Body must not be used concurrently from other goroutines
//     while it is attached to req.
//
// The body framing is derived only from the dedicated fields, mirroring
// net/http.Request.Write: Content-Length, Transfer-Encoding and Trailer
// entries in r.Header are ignored. The body size is taken from
// r.ContentLength, where zero and negative values mean the size is unknown,
// and a chunked r.TransferEncoding or a non-empty r.Trailer forces the
// unknown size too; a body of unknown size is streamed with chunked transfer
// encoding until EOF. Trailers force the chunked framing, unlike net/http
// which drops them on requests with a known size, because HTTP/2 requests
// carry a known length and trailers at the same time, and HTTP/1.x can
// transport trailers only after a chunked body.
//
// The conversion never reads the body: nil and http.NoBody are the explicit
// representations of an empty body, and any other body of unknown size is
// streamed, even if it turns out to be empty. net/http.Client instead probes
// such a body for some request methods to tell an empty body from an unknown
// one; callers that need the bodiless form should pass nil or http.NoBody.
//
// A body of known size is truncated to that size when it is written, like
// net/http does, so that a body longer than r.ContentLength cannot put bytes
// past the declared boundary, where a peer would parse them as the next
// request. Writing such a request body fails once the declared size has been
// written.
//
// Derived state such as r.Form is not converted, and a body that was already
// consumed (e.g. by r.ParseForm) is attached as the drained stream it is.
//
// The host is taken from r.Host, or r.URL.Host if r.Host is empty. A Host
// entry in r.Header is ignored, mirroring net/http.
//
// The request target is taken from r.RequestURI, or derived from r.URL when
// r.RequestURI is empty. A CONNECT request targets an authority rather than
// a resource (RFC 9112, Section 3.2.3), so when its URL carries no path the
// target becomes r.URL.Opaque, or the host when there is no opaque value,
// like net/http does, instead of the origin-form "/" that would name no
// authority to tunnel to. Such an opaque target is written as it is, so it
// carries neither the scheme nor the query that r.URL.RequestURI would add.
// A CONNECT target keeps its form when req.URI() is accessed later, as
// fasthttp.Client does, since fasthttp rebuilds the target of a CONNECT
// request without path normalization.
//
// An absolute-form target is kept as it is too, whatever its scheme, so a
// request written with req.Write to a proxy keeps naming the authority it
// addresses. This holds only until req.URI() is accessed: fasthttp then
// rebuilds the target in origin-form from the parsed URI. That is the form
// fasthttp.Client and fasthttp.HostClient send, since they send the request
// to the host of the URI itself, through a CONNECT tunnel when a proxy
// dialer is used.
//
// Once the URI is parsed, fasthttp also normalizes the path of the target it
// rebuilds unless req.URI().DisablePathNormalizing is set, e.g. "//" in the
// path is collapsed into "/". The conversion parses the URI itself when it
// sets a scheme other than http or clears URL credentials, so req.Write may
// then write a normalized target, like fasthttp.Client always does unless
// its DisablePathNormalizing option is set.
//
// When r.Header carries no Content-Type entry, the default Content-Type
// fasthttp writes for requests (application/octet-stream) is disabled on req
// via SetNoDefaultContentType, so the conversion does not add a header the
// source request did not carry; net/http never generates a Content-Type.
// Recipients of a message without a Content-Type may assume
// application/octet-stream themselves (RFC 9110, Section 8.3). Note that
// req.Reset() restores the fasthttp default.
//
// Connection-level state is not converted, since a fasthttp.Request models
// only the wire message: r.RemoteAddr is ignored, and r.TLS is used only to
// derive the URI scheme, which is set from r.URL.Scheme if present, or to
// "https" if r.TLS is non-nil.
//
// Trailer names that are forbidden in trailers (see fasthttp.ErrBadTrailer)
// are skipped, and without a body all trailers are dropped, since trailers
// can only travel after a chunked body. A trailer whose name is also in
// r.Header is dropped too: a fasthttp.Request sends a name either as a header
// or as a trailer, and the trailer, which a client controls, must not replace
// a header the application set. Set such headers before the conversion: one
// set on req afterwards under the name of a trailer becomes that trailer.
// Trailer values present in r.Trailer
// are copied at conversion time and synchronized again when the attached
// body reaches EOF, since for server requests net/http populates r.Trailer
// only while the body is being read. fasthttp writes trailers after draining
// the body stream, so the synchronized values are the ones written to the
// wire. Materializing the body of a converted request before writing it
// (e.g. via req.Body()) keeps the trailers, since fasthttp writes a buffered
// body with registered trailers chunked.
//
// Credentials follow the precedence of net/http.Client: an Authorization
// entry in r.Header takes precedence over URL credentials. Without such an
// entry, credentials in r.URL.User are written as a Basic Authorization
// header, including credentials with an empty username, just like
// net/http.Client sends them. With such an entry, userinfo embedded in an
// absolute-form r.RequestURI is dropped so it cannot displace the header.
// Either way an absolute-form target carrying credentials is written with an
// origin-form request line, since a request target must not contain userinfo
// (RFC 9112, Section 3.2.4), just like net/http.Request.Write. An
// authority-form CONNECT target names the authority to tunnel to and has no
// origin form, so its credentials are stripped from the target instead.
//
// HTTP/2 and newer protocols are normalized to HTTP/1.1, since fasthttp only
// models HTTP/1.x messages and the HTTP version is a hop-by-hop property. An
// older protocol is also normalized to HTTP/1.1 when the conversion requires
// chunked framing, since chunked transfer encoding does not exist in
// HTTP/1.0; net/http always writes request lines as HTTP/1.1. The implied
// close semantics of an HTTP/1.0 request survive the normalization when
// r.Close is set, which net/http derives from the version and the Connection
// header when it parses a request.
func ConvertNetHTTPRequestToFastHTTPRequest(r *http.Request, req *fasthttp.Request) {
	req.Header.SetMethod(r.Method)

	if r.Proto != "" {
		proto := r.Proto
		if r.ProtoAtLeast(2, 0) {
			proto = "HTTP/1.1"
		}
		req.Header.SetProtocol(proto)
	}

	host := r.Host
	if host == "" && r.URL != nil {
		host = r.URL.Host
	}
	if host != "" {
		req.Header.SetHost(host)
	}

	target := ""
	if r.RequestURI != "" {
		target = r.RequestURI
		if r.Method == http.MethodConnect && target[0] != '/' && !targetIsAbsoluteForm(target) {
			if at := strings.LastIndexByte(target, '@'); at >= 0 {
				target = target[at+1:]
			}
		}
	} else if r.URL != nil {
		target = r.URL.RequestURI()
		if r.Method == http.MethodConnect && r.URL.Path == "" {
			if r.URL.Opaque != "" {
				target = r.URL.Opaque
			} else if host != "" {
				target = host
			}
		}
	}
	// net/http treats a raw # in a request target as path or query data.
	target = strings.ReplaceAll(target, "#", "%23")
	restoreTarget := targetIsAbsoluteForm(target) && !targetHasUserinfo(target)
	if target != "" {
		req.SetRequestURI(target)
	}

	if r.Header.Get(fasthttp.HeaderContentType) == "" {
		req.Header.SetNoDefaultContentType(true)
	}

	for k, values := range r.Header {
		if strings.EqualFold(k, fasthttp.HeaderHost) ||
			strings.EqualFold(k, fasthttp.HeaderContentLength) ||
			strings.EqualFold(k, fasthttp.HeaderTransferEncoding) ||
			strings.EqualFold(k, fasthttp.HeaderTrailer) {
			continue
		}
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}

	hasBody := r.Body != nil && r.Body != http.NoBody

	var trailerKeys []string
	if hasBody {
	trailers:
		for k, values := range r.Trailer {
			// PeekAll is case-sensitive when normalization is disabled.
			if req.Header.NormalizingDisabled() {
				for key, vv := range r.Header {
					if len(vv) > 0 && strings.EqualFold(key, k) {
						continue trailers
					}
				}
			}
			if len(req.Header.PeekAll(k)) > 0 || req.Header.AddTrailer(k) != nil {
				continue
			}
			trailerKeys = append(trailerKeys, k)
			if len(values) > 0 {
				req.Header.Set(k, strings.Join(values, ", "))
			}
		}
	}

	if r.Close {
		req.Header.Del(fasthttp.HeaderConnection)
		req.SetConnectionClose()
	}

	if hasBody {
		contentLength := int(r.ContentLength)
		if r.ContentLength <= 0 || r.ContentLength >= int64(math.MaxInt) ||
			len(trailerKeys) > 0 ||
			(len(r.TransferEncoding) > 0 && r.TransferEncoding[0] == "chunked") {
			contentLength = -1
		}

		if contentLength == -1 && string(req.Header.Protocol()) != "HTTP/1.1" {
			req.Header.SetProtocol("HTTP/1.1")
		}

		var body io.Reader
		switch {
		case len(trailerKeys) > 0:
			body = &trailerSyncReader{
				body:    r.Body,
				trailer: r.Trailer,
				keys:    trailerKeys,
				header:  &req.Header,
			}
		case contentLength >= 0:
			body = &limitedBodyReader{body: r.Body, remaining: int64(contentLength)}
		default:
			body = r.Body
		}
		req.SetBodyStream(body, contentLength)
	}

	scheme := ""
	if r.URL != nil {
		scheme = r.URL.Scheme
	}
	if scheme == "" && r.TLS != nil {
		scheme = "https"
	}
	if scheme != "" && scheme != "http" {
		req.URI().SetScheme(scheme)
	}

	if r.Header.Get(fasthttp.HeaderAuthorization) != "" {
		if targetIsAbsoluteForm(r.RequestURI) {
			uri := req.URI()
			uri.SetUsername("")
			uri.SetPassword("")
		}
	} else if r.URL != nil && r.URL.User != nil {
		password, _ := r.URL.User.Password()
		req.Header.Set(fasthttp.HeaderAuthorization,
			"Basic "+base64.StdEncoding.EncodeToString(
				[]byte(r.URL.User.Username()+":"+password)))
		uri := req.URI()
		uri.SetUsername("")
		uri.SetPassword("")
	}

	if restoreTarget {
		req.SetRequestURI(target)
	}
}

// targetIsAbsoluteForm reports whether a request target is absolute-form,
// that is whether it starts with a scheme followed by an authority rather
// than with a path. A "://" further on belongs to the path or the query, as
// in "/?next=http://other.example/". The scheme is checked like in net/url:
// a letter followed by letters, digits, "+", "-" or ".".
func targetIsAbsoluteForm(target string) bool {
	i := strings.Index(target, "://")
	if i <= 0 {
		return false
	}
	for j := range i {
		c := target[j]
		switch {
		case 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z':
		case j > 0 && ('0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// targetHasUserinfo reports whether an absolute-form request target carries
// userinfo. A request target must not contain any (RFC 9112, Section 3.2.4),
// so such a target is written in origin-form instead, like
// net/http.Request.Write does. The authority ends at the first "/", "?" or
// "#", and the userinfo within it ends at the last "@", like in net/url.
func targetHasUserinfo(target string) bool {
	_, authority, ok := strings.Cut(target, "://")
	if !ok {
		return false
	}
	if j := strings.IndexAny(authority, "/?#"); j >= 0 {
		authority = authority[:j]
	}
	return strings.IndexByte(authority, '@') >= 0
}

// errBodyTooLong is returned from a body read once the attached body turns
// out to hold more data than the declared content length.
var errBodyTooLong = errors.New("body is longer than the declared content length")

// limitedBodyReader caps the data read from the attached body at the declared
// content length. fasthttp copies the whole body stream to the wire before
// comparing the copied size with the content length, so without the cap the
// excess of a too long body is written past the framing boundary, where a
// peer parses it as the start of the next request. net/http instead writes
// the body through an io.LimitReader and reports the mismatch afterwards, so
// the cap keeps the written body within its declared boundary and turns the
// excess into an error.
type limitedBodyReader struct {
	body      io.ReadCloser
	remaining int64
}

func (l *limitedBodyReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		// The declared body was read in full, so this read may only
		// confirm the end of the body. Data beyond it must not be written,
		// since it would land past the framing boundary.
		var b [1]byte
		n, err := l.body.Read(b[:])
		switch {
		case n > 0:
			return 0, errBodyTooLong
		case err != nil:
			return 0, err
		default:
			return 0, nil
		}
	}

	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.body.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// Close closes the attached body, preserving the closing behavior the body
// would have when attached to the request unwrapped.
func (l *limitedBodyReader) Close() error {
	return l.body.Close()
}

// trailerSyncReader passes reads through to the attached request body and,
// once the body reaches EOF, copies the trailer values from the net/http
// trailer map into the fasthttp request header. net/http completes the map
// right before a body read returns io.EOF, and fasthttp writes trailers only
// after the body stream is drained, so the copied values are the ones
// written to the wire. Only keys accepted by AddTrailer are synchronized: a
// forbidden name must not reach Set, where it would be treated as a special
// header carrying real state.
type trailerSyncReader struct {
	body    io.ReadCloser
	trailer http.Header
	header  *fasthttp.RequestHeader
	keys    []string
	synced  bool
}

func (t *trailerSyncReader) Read(p []byte) (int, error) {
	n, err := t.body.Read(p)
	if err != nil && errors.Is(err, io.EOF) {
		t.sync()
	}
	return n, err
}

// Close closes the attached body, preserving the closing behavior the body
// would have when attached to the request unwrapped.
func (t *trailerSyncReader) Close() error {
	return t.body.Close()
}

func (t *trailerSyncReader) sync() {
	if t.synced {
		return
	}
	t.synced = true
	for _, k := range t.keys {
		if values := t.trailer[k]; len(values) > 0 {
			t.header.Set(k, strings.Join(values, ", "))
		}
	}
}

var (
	strCRLF       = []byte("\r\n")
	strColonSpace = []byte(": ")
)
