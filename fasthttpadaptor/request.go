package fasthttpadaptor

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/reqbody"
	"github.com/valyala/fasthttp/internal/trailer"
)

// maxStackTarget is the length of the longest target setPathAndQuery puts
// together.
const maxStackTarget = 256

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
// With forServer, the body of a request that has neither a body nor trailers is
// http.NoBody, as it is in a handler of net/http's server.
//
// Note: ConvertRequest consumes the full request body via ctx.PostBody(),
// buffering it into r.Body even when StreamRequestBody is enabled. As a result,
// adapted handlers calling http.ResponseController.SetReadDeadline cannot
// control the upload timeout for the incoming request body.
//
// If the body stream fails, for example since the client disconnects halfway,
// reading r.Body returns that error instead of io.EOF, and r.ContentLength is
// the declared length. The bytes received before the error precede it only if a
// body with a Content-Length ended early. The error is not known if the body was
// read before the conversion, for example with ctx.PostBody().
func ConvertRequest(ctx *fasthttp.RequestCtx, r *http.Request, forServer bool) error {
	return convertRequest(ctx, r, forServer, nil)
}

// convertRequest is ConvertRequest. With handlerBody, r is a request the
// caller just made, which holds nothing but its context: the body of the
// converted request, if it has one, is handlerBody, and r is not reset.
func convertRequest(ctx *fasthttp.RequestCtx, r *http.Request, forServer bool, handlerBody *requestBody) error {
	var body []byte
	var bodyErr error
	if ctx.Request.IsBodyStream() {
		body, bodyErr = reqbody.Buffer(&ctx.Request)
	} else {
		body = ctx.PostBody()
	}
	// Share one allocation for the strings that would otherwise refer to
	// buffers reused by ctx on the next request.
	uri := ctx.RequestURI()
	var addrBuf [64]byte
	remoteAddr, remoteAddrOK := appendTCPAddr(addrBuf[:0], ctx.RemoteAddr())
	n := len(uri) + len(ctx.Method()) + len(ctx.Request.Header.Host()) + len(remoteAddr)
	nLines := 0
	for k, v := range ctx.Request.Header.All() {
		if string(k) == fasthttp.HeaderTrailer {
			// The announcement lives in r.Trailer, not in the header map.
			continue
		}
		if commonHeaderKey(k) == "" {
			n += len(k)
		}
		n += len(v)
		nLines++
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

	rURL := parseOriginForm(target)
	if rURL == nil {
		var err error
		if rURL, err = url.ParseRequestURI(target); err != nil {
			return err
		}
	}
	if authorityForm {
		rURL.Scheme = ""
	}

	if handlerBody == nil {
		// r is the caller's request, which may hold another one. Reuse the
		// header map and transfer encoding storage, but discard parsed forms,
		// routing state and other data from the previous request. Only a
		// context that was set has to be carried over, which takes a copy of
		// the request.
		fresh := http.Request{Header: r.Header, TransferEncoding: r.TransferEncoding[:0]}
		if rctx := r.Context(); rctx == context.Background() {
			*r = fresh
		} else {
			*r = *fresh.WithContext(rctx)
		}
	}

	r.Method = copyString(ctx.Method())
	// net/http spells the HTTP/2 version "HTTP/2.0", and its minor version is 0.
	switch proto := ctx.Request.Header.Protocol(); string(proto) {
	case "HTTP/1.1":
		r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/1.1", 1, 1
	case "HTTP/1.0":
		r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/1.0", 1, 0
	case "HTTP/2", "HTTP/2.0":
		r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
	default:
		r.Proto = string(proto)
		var ok bool
		if r.ProtoMajor, r.ProtoMinor, ok = http.ParseHTTPVersion(r.Proto); !ok {
			r.ProtoMajor, r.ProtoMinor = 1, 1
		}
	}
	r.ContentLength = int64(len(body))
	if bodyErr != nil {
		// The declared length, which is -1 for a chunked body.
		r.ContentLength = int64(max(ctx.Request.Header.ContentLength(), -1))
	}
	r.Close = ctx.Request.ConnectionClose()
	if remoteAddrOK {
		r.RemoteAddr = copyString(remoteAddr)
	} else {
		r.RemoteAddr = ctx.RemoteAddr().String()
	}
	if authorityForm && rURL.Host != "" {
		// Like net/http, take the host of a CONNECT tunnel from its target.
		r.Host = rURL.Host
	} else {
		r.Host = copyString(ctx.Host())
	}
	r.TLS = ctx.TLSConnectionState()
	switch {
	case forServer && len(body) == 0 && bodyErr == nil && len(ctx.Request.Header.PeekTrailerKeys()) == 0:
		// What net/http's server hands a handler for a request without a body.
		// One with trailers has a body there even if it is empty: trailers
		// follow a body, and are dropped from a request with http.NoBody when
		// it is written or converted back.
		r.Body = http.NoBody
	case handlerBody != nil:
		handlerBody.data = body
		handlerBody.err = bodyErr
		r.Body = handlerBody
	case bodyErr != nil:
		r.Body = &requestBody{data: body, err: bodyErr}
	default:
		// A bytes.Reader in io.NopCloser, and no type of our own: net/http's
		// transport knows the two for a body that is in memory, which it
		// writes along with the header of a request it forwards.
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	r.URL = rURL

	if forServer {
		r.RequestURI = strRequestURI
	}

	clear(r.Header)
	if r.Header == nil {
		r.Header = make(http.Header, nLines)
	}
	// The first value of every name is a slice of one array, which is capped
	// at that value so that appending to it never reaches the next one.
	values := make([]string, 0, nLines)
	for k, v := range ctx.Request.Header.All() {
		if string(k) == fasthttp.HeaderTrailer {
			continue
		}
		name, value := commonHeaderKey(k), copyString(v)
		switch name {
		case fasthttp.HeaderTransferEncoding:
			r.TransferEncoding = append(r.TransferEncoding, value)
			continue
		case "":
			name = canonicalHeaderKey(copyString(k))
		}
		if vv, ok := r.Header[name]; ok {
			r.Header[name] = append(vv, value)
			continue
		}
		values = append(values, value)
		r.Header[name] = values[len(values)-1 : len(values) : len(values)]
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

	return nil
}

// commonHeaderNames are the header names most requests carry, in the
// canonical spelling of net/http, which is also the one fasthttp gives them.
var commonHeaderNames = [...]string{
	"Accept", "Accept-Encoding", "Accept-Language", "Authorization", "Cache-Control", "Connection",
	"Content-Encoding", "Content-Length", "Content-Type", "Cookie", "Dnt", "Host", "If-Modified-Since",
	"If-None-Match", "Origin", "Pragma", "Priority", "Range", "Referer", "Sec-Ch-Ua", "Sec-Ch-Ua-Mobile",
	"Sec-Ch-Ua-Platform", "Sec-Fetch-Dest", "Sec-Fetch-Mode", "Sec-Fetch-Site", "Sec-Fetch-User", "Te",
	"Traceparent", "Transfer-Encoding", "Upgrade", "Upgrade-Insecure-Requests", "User-Agent", "Via",
	"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip", "X-Request-Id", "X-Requested-With",
}

// commonHeaderByLen holds commonHeaderNames by their length, of which there
// are few for any one length.
var commonHeaderByLen = func() (t [32][]string) {
	for _, name := range commonHeaderNames {
		t[len(name)] = append(t[len(name)], name)
	}
	return t
}()

// commonHeaderKey returns k as a constant if it is one of commonHeaderNames,
// and "" for any other name.
func commonHeaderKey(k []byte) string {
	if len(k) < len(commonHeaderByLen) {
		for _, name := range commonHeaderByLen[len(k)] {
			if string(k) == name {
				return name
			}
		}
	}
	return ""
}

// canonicalKeyByte holds whether net/http's canonical spelling of a header
// name leaves a byte as it is: at index 1 for a byte that begins a word, which
// has to be a token byte that is no lower-case letter, and at index 0 for one
// inside of a word, which has to be one that is no upper-case letter.
var canonicalKeyByte = func() (t [2][256]bool) {
	const tchar = "!#$%&'*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	for i := range len(tchar) {
		c := tchar[i]
		t[0][c] = c < 'A' || c > 'Z'
		t[1][c] = c < 'a' || c > 'z'
	}
	return t
}()

// canonicalHeaderKey is http.CanonicalHeaderKey. A name fasthttp has
// normalized is in that spelling already, which a pass over this table tells
// faster than net/http's own check; any other name is left to net/http.
func canonicalHeaderKey(s string) string {
	begins := 1
	for i := range len(s) {
		c := s[i]
		if !canonicalKeyByte[begins][c] {
			return http.CanonicalHeaderKey(s)
		}
		begins = 0
		if c == '-' {
			begins = 1
		}
	}
	return s
}

// plainPathByte holds the bytes that net/url neither decodes nor encodes in
// a path: the unreserved characters and the delimiters a path may hold.
var plainPathByte = func() (t [256]bool) {
	for c := range 256 {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
			t[c] = true
		case strings.IndexByte("-_.~/$&+,:;=@", byte(c)) >= 0:
			t[c] = true
		}
	}
	return t
}()

// plainPathLen returns the length of the path target begins with if net/url
// neither decodes nor encodes any of it, up to its end or to the first byte
// that is not such a one. It returns 0 if target begins with no path.
func plainPathLen(target string) int {
	if target == "" || target[0] != '/' {
		return 0
	}
	n := 1
	for n < len(target) && plainPathByte[target[n]] {
		n++
	}
	return n
}

// parseOriginForm returns what url.ParseRequestURI returns for target. It
// handles the targets nearly every request has, an absolute path that needs
// no decoding with an optional query, without the passes of the general
// parser. It returns nil for any other target, which the caller parses with
// url.ParseRequestURI.
func parseOriginForm(target string) *url.URL {
	n := plainPathLen(target)
	if n == 0 {
		return nil
	}
	query := ""
	if n < len(target) {
		if target[n] != '?' {
			return nil
		}
		query = target[n+1:]
		if query == "" {
			// A lone "?" sets URL.ForceQuery.
			return nil
		}
		for i := range len(query) {
			// net/url refuses control characters.
			if c := query[i]; c < ' ' || c == 0x7f {
				return nil
			}
		}
	}
	return &url.URL{Path: target[:n], RawQuery: query}
}

// appendTCPAddr appends addr as its String method spells it, and reports
// whether it did: it handles the TCP addresses connections have, without the
// strings that String builds along the way.
func appendTCPAddr(dst []byte, addr net.Addr) ([]byte, bool) {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp == nil || tcp.Zone != "" || tcp.Port < 0 || tcp.Port > 0xffff {
		return dst, false
	}
	ip, ok := netip.AddrFromSlice(tcp.IP)
	if !ok {
		return dst, false
	}
	// net.IP spells an IPv4-mapped address as the IPv4 address.
	return netip.AddrPortFrom(ip.Unmap(), uint16(tcp.Port)).AppendTo(dst), true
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
// a header the application set. The same goes for a header set on req
// afterwards, as long as the body has not been read. From then on both are
// sent, the header as a header. To replace a trailer, announce it with
// req.Header.AddTrailer before setting it. Use req.Header.PeekTrailer or
// req.Header.PeekAllTrailer to read received trailers. Peek and PeekAll
// skip them.
//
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
	switch {
	case r.RequestURI != "":
		target = r.RequestURI
		if r.Method == http.MethodConnect && target[0] != '/' && !targetIsAbsoluteForm(target) {
			// Like in net/http, an '@' after the authority is no userinfo.
			end := strings.IndexAny(target, "/?#")
			if end < 0 {
				end = len(target)
			}
			if at := strings.LastIndexByte(target[:end], '@'); at >= 0 {
				target = target[at+1:]
			}
		}
	case r.URL == nil || setPathAndQuery(req, r.URL, host):
		// No target, or one that is set already.
	default:
		target = r.URL.RequestURI()
		if r.Method == http.MethodConnect && r.URL.Path == "" {
			if r.URL.Opaque != "" {
				target = r.URL.Opaque
			} else if host != "" {
				target = host
			}
		}
	}
	if host == "" && (r.RequestURI != "" || r.URL != nil && r.URL.Opaque == "") {
		target = trimLeadingSlashes(target)
	}
	// net/http treats a raw # in a request target as path or query data.
	target = strings.ReplaceAll(target, "#", "%23")
	restoreTarget := targetIsAbsoluteForm(target) && !targetHasUserinfo(target)
	if target != "" {
		req.SetRequestURI(target)
	}

	if firstValue(r.Header[fasthttp.HeaderContentType]) == "" {
		req.Header.SetNoDefaultContentType(true)
	}

	for k, values := range r.Header {
		if isFramingHeader(k) {
			continue
		}
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}

	hasBody := r.Body != nil && r.Body != http.NoBody

	var trailerKeys []string
	if hasBody {
		for k, values := range r.Trailer {
			if trailer.Receive(&req.Header, k, values, true) {
				trailerKeys = append(trailerKeys, k)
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

	if firstValue(r.Header[fasthttp.HeaderAuthorization]) != "" {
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

// isFramingHeader reports whether a header of a net/http request is one the
// conversion derives from the dedicated fields of the request instead: Host,
// Content-Length, Transfer-Encoding or Trailer, in any case. Only a name of
// one of their lengths is compared.
func isFramingHeader(k string) bool {
	switch len(k) {
	case len(fasthttp.HeaderHost):
		return strings.EqualFold(k, fasthttp.HeaderHost)
	case len(fasthttp.HeaderTrailer):
		return strings.EqualFold(k, fasthttp.HeaderTrailer)
	case len(fasthttp.HeaderContentLength):
		return strings.EqualFold(k, fasthttp.HeaderContentLength)
	case len(fasthttp.HeaderTransferEncoding):
		return strings.EqualFold(k, fasthttp.HeaderTransferEncoding)
	}
	return false
}

// setPathAndQuery sets the target of req to u.RequestURI() and reports
// whether it did. It handles the URL of nearly every request that has a
// query, a path that needs no escaping followed by the query, without the
// string RequestURI builds of the two; the caller calls RequestURI for any
// other URL, which for a path that stands alone returns the path itself, and
// for a target that is too long for the stack allocates it once.
func setPathAndQuery(req *fasthttp.Request, u *url.URL, host string) bool {
	if u.RawQuery == "" || u.Opaque != "" || u.RawPath != "" ||
		len(u.Path)+len("?")+len(u.RawQuery) > maxStackTarget {
		return false
	}
	if n := plainPathLen(u.Path); n == 0 || n < len(u.Path) {
		return false
	}
	if strings.IndexByte(u.RawQuery, '#') >= 0 {
		// Escaped by the caller.
		return false
	}
	path := u.Path
	if host == "" {
		path = trimLeadingSlashes(path)
	}
	var scratch [maxStackTarget]byte
	target := append(scratch[:0], path...)
	target = append(target, '?')
	target = append(target, u.RawQuery...)
	req.SetRequestURIBytes(target)
	return true
}

// trimLeadingSlashes keeps only the last of the slashes target starts with.
// net/http takes a target that starts with "//" as a path, where fasthttp
// takes its first segment as the host if the request has none.
func trimLeadingSlashes(target string) string {
	for strings.HasPrefix(target, "//") {
		target = target[1:]
	}
	return target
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
// written to the wire. Values the application has set since the conversion,
// as a header or as a trailer, are left alone.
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
		trailer.Receive(t.header, k, t.trailer[k], false)
	}
}

var (
	strCRLF       = []byte("\r\n")
	strColonSpace = []byte(": ")
)
