package fasthttp

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/valyala/fasthttp/internal/trailer"
)

const (
	rChar = byte('\r')
	nChar = byte('\n')
)

type header struct {
	h        []argsKV
	trailerH []argsKV
	cookies  []argsKV

	bufK               []byte
	bufV               []byte
	contentLengthBytes []byte
	contentType        []byte
	protocol           []byte

	mulHeader [][]byte
	trailer   [][]byte

	contentLength int

	// localTrailers counts the names at the front of trailer that were
	// announced here, not by the peer: only those direct setters to the
	// trailer section.
	localTrailers int

	headerOptions //nolint:embeddedstructfieldcheck // Keep the options with the other flags to avoid padding.

	// Set by the server or client. Reset and CopyTo leave it in place.
	secureErrorLogMessage bool
	noHTTP11              bool
	connectionClose       bool

	// written is set while a streamed body is written: the header block is
	// out, so announcing a name then no longer moves its values.
	written bool
}

// Shared options survive a read, are cleared by Reset and follow CopyTo.
type headerOptions struct {
	disableNormalizing   bool
	noDefaultContentType bool
}

// emptyHeaderBlock reports whether the block after the start line is the
// CRLF that ends an empty one.
func emptyHeaderBlock(b []byte) bool {
	return len(b) >= 2 && b[0] == '\r' && b[1] == '\n'
}

// blockTerminated reports whether b holds the CRLFCRLF ending the header
// block, searching only what earlier retries have not seen.
func blockTerminated(b []byte, searched *int) bool {
	// With one new byte, only a newline can complete the terminator.
	if len(b) == *searched+1 && b[len(b)-1] != '\n' {
		*searched = len(b)
		return false
	}
	start := max(*searched-len(strCRLFCRLF)+1, 0)
	if bytes.Contains(b[start:], strCRLFCRLF) {
		return true
	}
	*searched = len(b)
	return false
}

// ResponseHeader represents HTTP response header.
//
// It is forbidden copying ResponseHeader instances.
// Create new instances instead and use CopyTo.
//
// ResponseHeader instance MUST NOT be used from concurrently running
// goroutines.
type ResponseHeader struct {
	header
	noCopy               noCopy
	responseHeaderFields //nolint:embeddedstructfieldcheck // A trailing noCopy would increase the header size.
}

type responseHeaderFields struct {
	statusMessage   []byte
	contentEncoding []byte
	server          []byte

	// serverDefaultLine is the preformed "Server: name\r\n" emitted when
	// server is empty. The serve loop points it at the Server's cached line.
	serverDefaultLine []byte

	statusCode int

	noDefaultDate bool
	// serverSet tells an empty Server value from none.
	serverSet bool
}

// RequestHeader represents HTTP request header.
//
// It is forbidden copying RequestHeader instances.
// Create new instances instead and use CopyTo.
//
// RequestHeader instance MUST NOT be used from concurrently running
// goroutines.
type RequestHeader struct {
	header
	noCopy              noCopy
	requestHeaderFields //nolint:embeddedstructfieldcheck // A trailing noCopy would increase the header size.
}

type requestHeaderFields struct {
	method     []byte
	requestURI []byte
	host       []byte
	userAgent  []byte

	// stores an immutable copy of headers as they were received from the
	// wire.
	rawHeaders []byte

	disableSpecialHeader bool
	// cookiesParsed tells that cookies holds the Cookie fields of h, which
	// stay there: parsing drops quotes and cookies with an invalid value.
	cookiesParsed bool
	// cookiesCollected tells that h has no Cookie fields: it had none, or a
	// cookie was changed. Only cookies is written then.
	cookiesCollected bool
	// userAgentSet tells an empty User-Agent value from none.
	userAgentSet bool
}

// SetContentRange sets 'Content-Range: bytes startPos-endPos/contentLength'
// header.
func (h *ResponseHeader) SetContentRange(startPos, endPos, contentLength int) {
	b := h.bufV[:0]
	b = append(b, strBytes...)
	b = append(b, ' ')
	b = AppendUint(b, startPos)
	b = append(b, '-')
	b = AppendUint(b, endPos)
	b = append(b, '/')
	b = AppendUint(b, contentLength)
	h.bufV = b

	h.setNonSpecial(strContentRange, h.bufV)
}

// SetByteRange sets 'Range: bytes=startPos-endPos' header.
//
//   - If startPos is negative, then 'bytes=-startPos' value is set.
//   - If endPos is negative, then 'bytes=startPos-' value is set.
func (h *RequestHeader) SetByteRange(startPos, endPos int) {
	b := h.bufV[:0]
	b = append(b, strBytes...)
	b = append(b, '=')
	if startPos >= 0 {
		b = AppendUint(b, startPos)
	} else {
		endPos = -startPos
	}
	b = append(b, '-')
	if endPos >= 0 {
		b = AppendUint(b, endPos)
	}
	h.bufV = b

	h.setNonSpecial(strRange, h.bufV)
}

// StatusCode returns response status code.
func (h *ResponseHeader) StatusCode() int {
	if h.statusCode == 0 {
		return StatusOK
	}
	return h.statusCode
}

// SetStatusCode sets response status code.
func (h *ResponseHeader) SetStatusCode(statusCode int) {
	h.statusCode = statusCode
}

// StatusMessage returns response status message.
func (h *ResponseHeader) StatusMessage() []byte {
	return h.statusMessage
}

// SetStatusMessage sets response status message bytes.
func (h *ResponseHeader) SetStatusMessage(statusMessage []byte) {
	h.statusMessage = initHeaderValueBytes(h.statusMessage, statusMessage)
}

// SetProtocol sets response protocol bytes.
func (h *ResponseHeader) SetProtocol(protocol []byte) {
	h.protocol = initHeaderValueBytes(h.protocol, protocol)
	// Without a protocol the status line has HTTP/1.1.
	h.noHTTP11 = len(h.protocol) > 0 && !bytes.Equal(h.protocol, strHTTP11)
}

// SetLastModified sets 'Last-Modified' header to the given value.
func (h *ResponseHeader) SetLastModified(t time.Time) {
	h.bufV = AppendHTTPDate(h.bufV[:0], t)
	h.setNonSpecial(strLastModified, h.bufV)
}

// ConnectionClose returns true if 'Connection: close' header is set.
func (h *header) ConnectionClose() bool {
	return h.connectionClose
}

// SetConnectionClose sets 'Connection: close' header.
func (h *header) SetConnectionClose() {
	h.connectionClose = true
}

// ResetConnectionClose clears 'Connection: close' header if it exists.
func (h *header) ResetConnectionClose() {
	if h.connectionClose {
		h.connectionClose = false
		for i := 0; i < len(h.h); i++ {
			if caseInsensitiveCompare(h.h[i].key, strConnection) {
				val := removeHeaderValue(nil, h.h[i].value, strClose)
				if len(val) == 0 {
					tmp := h.h[i]
					copy(h.h[i:], h.h[i+1:])
					n := len(h.h) - 1
					h.h[n] = tmp
					h.h = h.h[:n]
					i--
				} else {
					h.h[i].value = append(h.h[i].value[:0], val...)
				}
			}
		}
	}
}

// ConnectionUpgrade returns true if 'Connection: Upgrade' header is set.
func (h *ResponseHeader) ConnectionUpgrade() bool {
	return !h.ConnectionClose() && hasConnectionValue(h.h, strUpgrade)
}

// ConnectionUpgrade returns true if 'Connection: Upgrade' header is set.
func (h *RequestHeader) ConnectionUpgrade() bool {
	// With DisableSpecialHeader 'close' stays in h.h and doesn't set the close flag.
	return !h.ConnectionClose() && !hasConnectionValue(h.h, strClose) && hasConnectionValue(h.h, strUpgrade)
}

// PeekCookie is able to returns cookie by a given key from response.
func (h *ResponseHeader) PeekCookie(key string) []byte {
	return peekArgStr(h.cookies, key)
}

// ContentLength returns Content-Length header value.
//
// It may be negative:
// -1 means Transfer-Encoding: chunked.
// -2 means Transfer-Encoding: identity.
func (h *ResponseHeader) ContentLength() int {
	return h.contentLength
}

// ContentLength returns Content-Length header value.
//
// It may be negative:
// -1 means Transfer-Encoding: chunked.
// -2 means Transfer-Encoding: identity.
func (h *RequestHeader) ContentLength() int {
	if h.disableSpecialHeader {
		return h.rawContentLength()
	}
	return h.contentLength
}

func (h *RequestHeader) rawContentLength() int {
	// Transfer-Encoding takes precedence over Content-Length, matching
	// the normal parser path.
	var contentLength []byte
	for i := range h.h {
		kv := &h.h[i]
		if contentLength == nil && (string(kv.key) == HeaderContentLength || caseInsensitiveCompare(kv.key, strContentLength)) {
			contentLength = kv.value
			continue
		}
		if caseInsensitiveCompare(kv.key, strTransferEncoding) && caseInsensitiveCompare(kv.value, strChunked) {
			return -1 // chunked
		}
	}
	if len(contentLength) == 0 {
		return -2 // identity
	}
	n, err := ParseUint(contentLength)
	if err != nil {
		return -2 // identity on parse error
	}
	return n
}

// SetContentLength sets Content-Length header value.
//
// Content-Length may be negative:
// -1 means Transfer-Encoding: chunked.
// -2 means Transfer-Encoding: identity.
func (h *ResponseHeader) SetContentLength(contentLength int) {
	if h.mustSkipContentLength() {
		return
	}
	h.contentLength = contentLength
	if contentLength >= 0 {
		h.contentLengthBytes = AppendUint(h.contentLengthBytes[:0], contentLength)
		h.h = delAllArgs(h.h, HeaderTransferEncoding)
		return
	} else if contentLength == -1 {
		h.contentLengthBytes = h.contentLengthBytes[:0]
		h.h = setArgBytes(h.h, strTransferEncoding, strChunked, argsHasValue)
		return
	}
	h.SetConnectionClose()
}

func (h *ResponseHeader) mustSkipContentLength() bool {
	// From http/1.1 specs:
	// All 1xx (informational), 204 (no content), and 304 (not modified) responses MUST NOT include a message-body
	statusCode := h.StatusCode()

	// Fast path.
	if statusCode < 100 || statusCode == StatusOK {
		return false
	}

	// Slow path.
	return statusCode == StatusNotModified || statusCode == StatusNoContent || statusCode < 200
}

// mustSkipBody reports whether the status code forbids a message body. Unlike
// mustSkipContentLength it also covers 304, which has no body of its own.
func (h *ResponseHeader) mustSkipBody() bool {
	return h.mustSkipContentLength()
}

// mustSkipContentLengthOnWire reports whether re-serializing this response must
// not emit Content-Length.
//
// This is narrower than mustSkipContentLength: RFC 9110 section 8.6 forbids it
// on a 1xx or 204 response, but allows it on a 304, where the value describes
// the corresponding 200 response rather than a body of its own.
func (h *ResponseHeader) mustSkipContentLengthOnWire() bool {
	statusCode := h.StatusCode()
	return statusCode < 200 || statusCode == StatusNoContent
}

// SetContentLength sets Content-Length header value.
//
// Negative content-length sets 'Transfer-Encoding: chunked' header.
func (h *RequestHeader) SetContentLength(contentLength int) {
	h.contentLength = contentLength
	if contentLength >= 0 {
		h.contentLengthBytes = AppendUint(h.contentLengthBytes[:0], contentLength)
		h.h = delAllArgs(h.h, HeaderTransferEncoding)
	} else {
		h.contentLengthBytes = h.contentLengthBytes[:0]
		h.h = setArgBytes(h.h, strTransferEncoding, strChunked, argsHasValue)
	}
}

// Raw fields need checking even for a bodyless request. A previous write
// may also have left a length or transfer encoding to clear.
func (h *RequestHeader) needsEmptyBodyFraming() bool {
	return h.disableSpecialHeader || h.contentLength > 0 || len(peekArgBytes(h.h, strTransferEncoding)) > 0
}

func (h *RequestHeader) setBufferedBodyFraming(contentLength int, hasBody bool) error {
	if h.disableSpecialHeader {
		return h.setRawBodyFraming(contentLength, hasBody)
	}
	h.SetContentLength(contentLength)
	return nil
}

var errConflictingRequestFraming = errors.New("fasthttp: request content-length and transfer-encoding conflict")

// setRawBodyFraming makes the framing of a written request agree with its body.
// Keep the caller's field casing and position when a single raw field exists.
func (h *RequestHeader) setRawBodyFraming(contentLength int, hasBody bool) error {
	var lengthField, encodingField *argsKV
	for i := range h.h {
		kv := &h.h[i]
		switch {
		case caseInsensitiveCompare(kv.key, strContentLength):
			if lengthField != nil {
				return ErrDuplicateContentLength
			}
			lengthField = kv
		case caseInsensitiveCompare(kv.key, strTransferEncoding):
			if encodingField != nil {
				return ErrUnsupportedTransferEncoding
			}
			encodingField = kv
		}
	}
	if lengthField != nil && (encodingField != nil || contentLength < 0) {
		return errConflictingRequestFraming
	}
	if encodingField != nil && (contentLength >= 0 || !caseInsensitiveCompare(encodingField.value, strChunked)) {
		return ErrUnsupportedTransferEncoding
	}
	if contentLength >= 0 {
		h.contentLength = contentLength
		h.contentLengthBytes = AppendUint(h.contentLengthBytes[:0], contentLength)
		if lengthField != nil {
			lengthField.value = append(lengthField.value[:0], h.contentLengthBytes...)
		} else if hasBody {
			h.h = appendArgBytes(h.h, strContentLength, h.contentLengthBytes, argsHasValue)
		}
		return nil
	}
	h.contentLength = -1
	h.contentLengthBytes = h.contentLengthBytes[:0]
	if encodingField == nil {
		h.h = appendArgBytes(h.h, strTransferEncoding, strChunked, argsHasValue)
	}
	return nil
}

func (h *ResponseHeader) isCompressibleContentType() bool {
	contentType := h.ContentType()
	return caseInsensitiveHasPrefix(contentType, strTextSlash) ||
		caseInsensitiveHasPrefix(contentType, strApplicationSlash) ||
		caseInsensitiveHasPrefix(contentType, strImageSVG) ||
		caseInsensitiveHasPrefix(contentType, strImageIcon) ||
		caseInsensitiveHasPrefix(contentType, strFontSlash) ||
		caseInsensitiveHasPrefix(contentType, strMultipartSlash)
}

// ContentType returns Content-Type header value.
func (h *ResponseHeader) ContentType() []byte {
	contentType := h.contentType
	if !h.noDefaultContentType && len(h.contentType) == 0 {
		contentType = defaultContentType
	}
	return contentType
}

// SetContentType sets Content-Type header value.
func (h *header) SetContentType(contentType string) {
	h.contentType = initHeaderValueString(h.contentType, contentType)
}

// SetContentTypeBytes sets Content-Type header value.
func (h *header) SetContentTypeBytes(contentType []byte) {
	h.contentType = initHeaderValueBytes(h.contentType, contentType)
}

// ContentEncoding returns Content-Encoding header value.
func (h *ResponseHeader) ContentEncoding() []byte {
	return h.contentEncoding
}

// SetContentEncoding sets Content-Encoding header value.
func (h *ResponseHeader) SetContentEncoding(contentEncoding string) {
	h.contentEncoding = initHeaderValueString(h.contentEncoding, contentEncoding)
}

// SetContentEncodingBytes sets Content-Encoding header value.
func (h *ResponseHeader) SetContentEncodingBytes(contentEncoding []byte) {
	h.contentEncoding = initHeaderValueBytes(h.contentEncoding, contentEncoding)
}

// addVaryBytes adds value to the Vary header if it is not already present in
// the section Vary is written to: the trailer section once Vary is announced
// as a trailer here. Set would replace every existing Vary line, so the first
// line in that section is extended in place and any additional lines are kept.
func (h *ResponseHeader) addVaryBytes(value []byte) {
	section := h.h
	if h.isLocalTrailerKey(strVary) {
		section = h.trailerH
	}
	if hasVaryValue(section, value) {
		return
	}
	for i := range section {
		kv := &section[i]
		if !caseInsensitiveCompare(kv.key, strVary) {
			continue
		}
		if len(kv.value) > 0 {
			kv.value = append(kv.value, ',')
		}
		kv.value = append(kv.value, value...)
		kv.noValue = false
		return
	}
	h.SetBytesV(HeaderVary, value)
}

// hasVaryValue reports whether any Vary line in kvs lists the field name
// value, compared case-insensitively as a whole list element.
func hasVaryValue(kvs []argsKV, value []byte) bool {
	for i := range kvs {
		if caseInsensitiveCompare(kvs[i].key, strVary) && hasHeaderValue(kvs[i].value, value) {
			return true
		}
	}
	return false
}

// Server returns Server header value.
func (h *ResponseHeader) Server() []byte {
	if !h.serverSet && len(h.server) == 0 && len(h.serverDefaultLine) == 0 {
		if v := h.trailerValue(strServer); v != nil {
			return v
		}
	}
	return h.upfrontServer()
}

// upfrontServer is the header-section Server value, the default one included.
func (h *ResponseHeader) upfrontServer() []byte {
	if len(h.server) == 0 && len(h.serverDefaultLine) != 0 {
		// The default line is shared by every connection; hand out a copy.
		line := h.serverDefaultLine
		h.server = append(h.server[:0], line[len(strServerPrefix):len(line)-len(strCRLF)]...)
	}
	return h.server
}

// hasServer reports whether a Server header will be written.
func (h *ResponseHeader) hasServer() bool {
	return len(h.server) != 0 || len(h.serverDefaultLine) != 0 || h.trailerValue(strServer) != nil
}

// setServerDefault installs the cached default line, replacing an explicit
// value the way SetServer did.
func (h *ResponseHeader) setServerDefault(line []byte) {
	h.server = h.server[:0]
	h.serverSet = false
	h.serverDefaultLine = line
}

// SetServer sets Server header value.
func (h *ResponseHeader) SetServer(server string) {
	h.SetServerBytes(s2b(server))
}

// SetServerBytes sets Server header value.
func (h *ResponseHeader) SetServerBytes(server []byte) {
	if h.isLocalTrailerKey(strServer) {
		h.trailerH = setArgBytes(h.trailerH, strServer, initHeaderValueBytes(h.bufV[:0], server), argsHasValue)
		return
	}
	h.serverDefaultLine = nil
	h.server = initHeaderValueBytes(h.server, server)
	h.serverSet = true
}

// ContentType returns Content-Type header value.
func (h *RequestHeader) ContentType() []byte {
	if h.disableSpecialHeader {
		return peekArgBytes(h.h, []byte(HeaderContentType))
	}
	return h.contentType
}

// ContentEncoding returns Content-Encoding header value.
func (h *RequestHeader) ContentEncoding() []byte {
	for i := range h.h {
		if caseInsensitiveCompare(h.h[i].key, strContentEncoding) {
			return h.h[i].value
		}
	}
	return nil
}

// SetContentEncoding sets Content-Encoding header value.
func (h *RequestHeader) SetContentEncoding(contentEncoding string) {
	h.SetContentEncodingBytes(s2b(contentEncoding))
}

// SetContentEncodingBytes sets Content-Encoding header value.
func (h *RequestHeader) SetContentEncodingBytes(contentEncoding []byte) {
	h.bufV = initHeaderValueBytes(h.bufV, contentEncoding)
	h.h = setArgBytesCaseInsensitive(h.h, strContentEncoding, h.bufV)
}

// SetMultipartFormBoundary sets the following Content-Type:
// 'multipart/form-data; boundary=...'
// where ... is substituted by the given boundary, in quotes if it holds
// a character that a token can't, such as ':' or '='.
func (h *RequestHeader) SetMultipartFormBoundary(boundary string) {
	h.SetMultipartFormBoundaryBytes(s2b(boundary))
}

// SetMultipartFormBoundaryBytes sets the following Content-Type:
// 'multipart/form-data; boundary=...'
// where ... is substituted by the given boundary, in quotes if it holds
// a character that a token can't, such as ':' or '='.
func (h *RequestHeader) SetMultipartFormBoundaryBytes(boundary []byte) {
	// The boundary may be part of the buffer we build the Content-Type in.
	var buf [setterStackCopySize]byte
	boundary = h.copySetterArg(boundary, &buf)
	b := h.bufV[:0]
	b = append(b, strMultipartFormData...)
	b = append(b, ';', ' ')
	b = append(b, strBoundary...)
	b = append(b, '=')
	b = appendTokenOrQuotedString(b, boundary)
	h.bufV = b

	h.SetContentTypeBytes(h.bufV)
}

// parseQuotedString returns the content of a quoted-string, b being its bytes
// after the opening quote, and the number of bytes of b it takes up, its
// closing quote included. It returns nil and 0 if the closing quote is
// missing, and also if a backslash is followed by a byte that is not a
// tspecial: RFC 9110, section 5.6.4 has a recipient replace every quoted-pair
// by the byte it escapes, while mime.ParseMediaType and net/http keep the
// backslash of such a pair for MSIE. The two readings differ, and a boundary
// can't hold a backslash anyway (RFC 2046, section 5.1.1), so neither is
// taken. The content is a slice of b unless a quoted-pair was decoded.
func parseQuotedString(b []byte) (content []byte, n int) {
	// Find the closing quote first, so that the copy made for the quoted-pairs
	// is as long as the quoted-string and not as the rest of b: a header with
	// many such parameters would otherwise make the bytes allocated grow with
	// the square of its length.
	end, pairs := -1, 0
	for i := 0; i < len(b) && end < 0; i++ {
		switch c := b[i]; {
		case c == '"':
			end = i
		case c == '\\' && i+1 < len(b):
			if !isTSpecial(b[i+1]) {
				return nil, 0
			}
			pairs++
			i++
		}
	}
	switch {
	case end < 0:
		return nil, 0
	case pairs == 0:
		return b[:end], end + 1
	}

	dst := make([]byte, 0, end-pairs)
	for i := 0; i < end; i++ {
		if b[i] == '\\' {
			i++
		}
		dst = append(dst, b[i])
	}
	return dst, end + 1
}

// isTSpecial reports whether c is a tspecial (RFC 2045, section 5.1), a byte
// that a parameter value has to be quoted to hold.
func isTSpecial(c byte) bool {
	switch c {
	case '(', ')', '<', '>', '@', ',', ';', ':', '\\', '"', '/', '[', ']', '?', '=':
		return true
	}
	return false
}

// multipartFormBoundaryValue reads the value of a boundary parameter from the
// start of v: a quoted-string, whatever is inside it, or else everything up to
// the next ';'. It returns the value, nil if there is none to take, and what
// follows it.
//
// Nothing is taken when a receiver that follows net/http could read another
// value. RFC 9110, section 5.6.6 allows no whitespace around the '=', and
// mime.ParseMediaType and net/http skip any, so a value that starts with
// whitespace is not read: boundary= "abc" is the boundary abc there. They trim
// the Unicode spaces around an unquoted value too, which are not ASCII bytes,
// so an unquoted value that starts or ends with one is not read either.
func multipartFormBoundaryValue(v []byte) (value, rest []byte) {
	if len(v) > 0 && (v[0] == ' ' || v[0] == '\t') {
		return nil, nil
	}
	if len(v) > 0 && v[0] == '"' {
		s, n := parseQuotedString(v[1:])
		if s == nil {
			return nil, nil
		}
		// net/http rejects the header when anything but whitespace
		// follows the closing quote, as in boundary="abc"def.
		rest = v[1+n:]
		if r := trim(rest); len(r) > 0 && r[0] != ';' {
			return nil, nil
		}
		return s, rest
	}
	n := len(v)
	if i := bytes.IndexByte(v, ';'); i >= 0 {
		n = i
	}
	value = trimTrailingSpace(v[:n])
	// A token holds no whitespace: net/http rejects boundary=abc def.
	if bytes.ContainsAny(value, " \t") || startsWithUnicodeSpace(value) || endsWithUnicodeSpace(value) {
		return nil, nil
	}
	return value, v[n:]
}

// isRFC2231BoundaryName reports whether a parameter name that starts with
// "boundary*" is boundary*, boundary*0 or boundary*0*, rest being what follows
// that prefix. Those are the names mime.ParseMediaType decodes as the boundary.
func isRFC2231BoundaryName(rest []byte) bool {
	if len(rest) > 0 && rest[0] == '0' {
		rest = rest[1:]
		if len(rest) > 0 && rest[0] == '*' {
			rest = rest[1:]
		}
	}
	// The name ends at the first byte that a token can't hold.
	return len(rest) == 0 || rest[0] <= ' ' || rest[0] >= 0x7f || isTSpecial(rest[0])
}

// startsWithUnicodeSpace reports whether v starts with a Unicode space, such
// as the no-break space.
func startsWithUnicodeSpace(v []byte) bool {
	r, _ := utf8.DecodeRune(v)
	return unicode.IsSpace(r)
}

// endsWithUnicodeSpace reports whether v ends with a Unicode space.
func endsWithUnicodeSpace(v []byte) bool {
	r, _ := utf8.DecodeLastRune(v)
	return unicode.IsSpace(r)
}

// appendTokenOrQuotedString appends v to dst as it is if it is a token, and as
// a quoted-string if it is empty or holds a byte a token can't (RFC 9110,
// sections 5.6.2 and 5.6.4).
func appendTokenOrQuotedString(dst, v []byte) []byte {
	// A token has at least one byte.
	quote := len(v) == 0
	for _, c := range v {
		if !validHeaderFieldByte(c) {
			quote = true
			break
		}
	}
	if !quote {
		return append(dst, v...)
	}

	dst = append(dst, '"')
	for _, c := range v {
		if c == '"' || c == '\\' {
			dst = append(dst, '\\')
		}
		dst = append(dst, c)
	}
	return append(dst, '"')
}

// SetTrailer sets header Trailer value for chunked response
// to indicate which headers will be sent after the body.
//
// Use Set to set the trailer header later.
//
// Trailers are only supported with chunked transfer.
// Trailers allow the sender to include additional headers at the end of chunked messages.
//
// The following trailers are forbidden:
// 1. necessary for message framing (e.g., Transfer-Encoding and Content-Length),
// 2. routing (e.g., Host),
// 3. request modifiers (e.g., controls and conditionals in Section 5 of [RFC7231]),
// 4. authentication (e.g., see [RFC7235] and [RFC6265]),
// 5. response control data (e.g., see Section 7.1 of [RFC7231]),
// 6. determining how to process the payload (e.g., Content-Encoding, Content-Type, Content-Range, and Trailer)
//
// A response is written with one of the Dates that were set on its header.
// One that was set as a trailer is written after the body only with
// Server.NoDefaultDate and no Date in the header section, and of several
// only the one that was set last. When its name is no longer announced, by a
// new list or by Del(HeaderTrailer), it returns to the header section and
// replaces the Dates there; if several return, the one that was set last is
// kept. A header that was read with more than one Date field has them all,
// and is written with them unless the default Date replaces them.
//
// With header name normalizing disabled, Date and date are different names,
// and the order in which their values were set is not recorded. The Date that
// is written or kept can then be an older one in two cases:
//   - A value that was set before its name was announced moves behind the
//     values that are trailers already: announcing date after a Date trailer
//     was set puts the older date last.
//   - Each change of the list replaces the header's Date with the one that
//     returns: removing Date and date one after the other can keep a
//     different value than removing both at once.
//
// Return ErrBadTrailer if contain any forbidden trailers.
func (h *ResponseHeader) SetTrailer(trailer string) error {
	return h.SetTrailerBytes(s2b(trailer))
}

// SetTrailer sets the Trailer header value for a chunked request; see
// ResponseHeader.SetTrailer for the forbidden names.
func (h *RequestHeader) SetTrailer(trailer string) error {
	return h.SetTrailerBytes(s2b(trailer))
}

// SetTrailerBytes sets Trailer header value for chunked response
// to indicate which headers will be sent after the body.
//
// Use Set to set the trailer header later.
//
// Trailers are only supported with chunked transfer.
// Trailers allow the sender to include additional headers at the end of chunked messages.
//
// The following trailers are forbidden:
// 1. necessary for message framing (e.g., Transfer-Encoding and Content-Length),
// 2. routing (e.g., Host),
// 3. request modifiers (e.g., controls and conditionals in Section 5 of [RFC7231]),
// 4. authentication (e.g., see [RFC7235] and [RFC6265]),
// 5. response control data (e.g., see Section 7.1 of [RFC7231]),
// 6. determining how to process the payload (e.g., Content-Encoding, Content-Type, Content-Range, and Trailer)
//
// See SetTrailer for the Date that is kept when a Date trailer is no longer
// announced.
//
// Return ErrBadTrailer if contain any forbidden trailers.
func (h *ResponseHeader) SetTrailerBytes(trailer []byte) error {
	// The default line keeps its place in the header section: no trailer
	// value returns over it.
	h.upfrontServer()
	var key [len(HeaderDate)]byte
	date, returns := h.returningDate(trailer, false, key[:0])
	// The rewrite has read the list to its end before the Date is set, also a
	// list that is one of the header's values, see setTrailerBytes.
	err := h.setTrailerBytes(trailer, h.dedicatedServer())
	if returns {
		h.setReturnedDate(date)
	}
	return err
}

func (h *ResponseHeader) dedicatedServer() dedicated {
	return dedicated{key: strServer, value: &h.server, set: &h.serverSet}
}

// SetTrailerBytes is SetTrailer for a byte slice.
func (h *RequestHeader) SetTrailerBytes(trailer []byte) error {
	return h.setTrailerBytes(trailer, h.dedicatedUserAgent())
}

// dedicatedUserAgent is User-Agent's storage. Raw-header mode keeps the name
// in the header store like any other.
func (h *RequestHeader) dedicatedUserAgent() dedicated {
	if h.disableSpecialHeader {
		return dedicated{}
	}
	return dedicated{key: strUserAgent, value: &h.userAgent, set: &h.userAgentSet}
}

// dedicated is the header with storage of its own that trailers may carry:
// its value, and whether the header section holds one, empty or not.
type dedicated struct {
	key   []byte
	value *[]byte
	set   *bool
}

// dateSpellings is a set of names that spell Date: the case of its four
// letters tells sixteen apart when names aren't normalized.
type dateSpellings struct {
	names [16][len(HeaderDate)]byte
	n     int
}

func (d *dateSpellings) has(name []byte) bool {
	for i := range d.names[:d.n] {
		if bytes.Equal(d.names[i][:], name) {
			return true
		}
	}
	return false
}

// trailerListDates returns the names spelling Date that trailer, a Trailer
// field value, announces, as setTrailerBytes reads the names: the valid
// ones, normalized.
func (h *header) trailerListDates(trailer []byte) (dates dateSpellings) {
	for list, i := trailer, -1; i+1 < len(list); {
		list = list[i+1:]
		i = bytes.IndexByte(list, ',')
		if i < 0 {
			i = len(list)
		}
		name := trim(list[:i])
		if !caseInsensitiveCompare(name, strDate) || !isValidTrailerKey(name) || isBadTrailer(name) {
			continue
		}
		spelling := [len(HeaderDate)]byte(name)
		normalizeHeaderKeyValidated(spelling[:], h.disableNormalizing)
		if !dates.has(spelling[:]) {
			dates.names[dates.n] = spelling
			dates.n++
		}
	}
	return dates
}

// setTrailerBytes replaces the announced set. Local values of dropped names return
// to the header section, names it keeps stay put, names it adds take their values
// along. d is the header with dedicated storage that may be announced.
// trailer may alias bufV, so only bufK serves as scratch here.
func (h *header) setTrailerBytes(trailer []byte, d dedicated) error {
	if len(h.trailer) == 0 {
		return h.addTrailers(trailer, true, d)
	}
	// Kept names move to the front of the set; the rest is dropped.
	h.localTrailers = 0
	count := 0
	for list, i := trailer, -1; i+1 < len(list); {
		count++
		list = list[i+1:]
		i = bytes.IndexByte(list, ',')
		if i < 0 {
			i = len(list)
		}
		key := trim(list[:i])
		if !isValidTrailerKey(key) || isBadTrailer(key) {
			continue
		}
		h.bufK = append(h.bufK[:0], key...)
		normalizeHeaderKeyValidated(h.bufK, h.disableNormalizing)
		h.claimTrailer(h.bufK)
	}
	kept := h.localTrailers
	if kept != count && kept < len(h.trailer) && len(h.trailerH) != 0 {
		// The list is read once more for the names to add, after the
		// values of the dropped names are back in the header section or
		// in d. They take the room of what is gone from there, and the
		// list may be in it: a Cookie field is, once its cookies were
		// read. So it is read from a copy, on the stack if it fits. A
		// longer one is copied to bufK, see addTrailersIndexed, and only
		// if it is in room that is taken.
		var buf [setterStackCopySize]byte
		if len(trailer) <= len(buf) || h.returnsOver(trailer, kept, d) {
			trailer = h.copySetterArg(trailer, &buf)
		}
	}
	for _, name := range h.trailer[kept:] {
		if d.value != nil && bytes.Equal(name, d.key) {
			h.restoreTrailer(d)
		}
		h.trailerH, h.h = moveArgs(h.trailerH, h.h, name)
	}
	h.trailer = h.trailer[:kept]
	// Every list entry matched a distinct name, so there is nothing
	// left to parse. A received name may still have values to move.
	if kept == count {
		h.migrateTrailers(0, d)
		return nil
	}
	h.localTrailers = 0
	return h.addTrailers(trailer, true, d)
}

// returnsOver reports whether list is written over as the values of the names
// from kept on leave the trailer section: by one that returns to d, or to the
// room behind the header section.
func (h *header) returnsOver(list []byte, kept int, d dedicated) bool {
	// Most lists are in neither, which is known without a look at what
	// returns.
	free := d.value != nil && !*d.set && len(*d.value) == 0
	inD := free && sharesArray(*d.value, list)
	room := h.h[len(h.h):min(len(h.h)+len(h.trailerH), cap(h.h))]
	at := 0
	for !inD && at < len(room) && !sharesArray(room[at].value, list) &&
		(cap(room[at].key) < len(list) || !sharesArray(room[at].key, list)) {
		at++
	}
	if !inD && at == len(room) {
		return false
	}
	// The values return name by name, one to d if that is free, see
	// restoreTrailer, and each other one to the next slot.
	for _, name := range h.trailer[kept:] {
		toD := free && bytes.Equal(name, d.key)
		for i := range h.trailerH {
			kv := &h.trailerH[i]
			if kv.receivedTrailer || !bytes.Equal(kv.key, name) {
				continue
			}
			if toD {
				toD = false
				if len(kv.value) != 0 {
					if inD {
						return writesOver(*d.value, kv.value, list)
					}
					continue
				}
			}
			if !inD {
				if at == 0 {
					return writesOver(room[0].key, kv.key, list) || writesOver(room[0].value, kv.value, list)
				}
				at--
				room = room[1:]
			}
		}
	}
	return false
}

// writesOver reports whether append(dst[:0], src...) changes bytes of list. A
// src that dst has no room for goes to an array of its own.
func writesOver(dst, src, list []byte) bool {
	at := offsetInArray(dst, list)
	if at < 0 || at >= len(src) || len(src) > cap(dst) {
		return false
	}
	n := min(len(src)-at, len(list))
	return !bytes.Equal(list[:n], src[at:at+n])
}

// dropRedirectBodyHeaders removes the framing, trailers and metadata of a
// discarded request body when following a redirect (RFC 9110 section 15.4).
func (h *RequestHeader) dropRedirectBodyHeaders() {
	h.contentLength = 0
	h.contentLengthBytes = h.contentLengthBytes[:0]
	h.contentType = h.contentType[:0]
	// Del(HeaderTrailer) would move local trailer values into the header section.
	h.trailer = h.trailer[:0]
	h.localTrailers = 0
	h.trailerH = h.trailerH[:0]

	n := 0
fields:
	for i := range h.h {
		for _, name := range [...]string{
			HeaderContentLength, HeaderTransferEncoding, HeaderTrailer, HeaderContentType,
			HeaderContentEncoding, HeaderContentLanguage, HeaderContentLocation, HeaderContentRange,
			HeaderLastModified, "Digest", "Content-Digest", "Repr-Digest",
		} {
			if caseInsensitiveCompare(h.h[i].key, s2b(name)) {
				continue fields
			}
		}
		h.h[n], h.h[i] = h.h[i], h.h[n]
		n++
	}
	h.h = h.h[:n]
}

// unannounceTrailers forgets the announced set. Local values in the trailer
// section return to the header section, as before they were announced.
func (h *header) unannounceTrailers() {
	for i := range h.trailerH {
		if h.trailerH[i].receivedTrailer {
			continue
		}
		h.h = appendArgBytes(h.h, h.trailerH[i].key, h.trailerH[i].value, h.trailerH[i].noValue)
	}
	h.trailerH = h.trailerH[:0]
	h.trailer = h.trailer[:0]
	h.localTrailers = 0
}

// migrateTrailer moves a special header's value into the trailer section as
// its name is announced. A default, which no one set, stays in the header
// section.
func (h *header) migrateTrailer(d dedicated) {
	if !*d.set {
		return
	}
	h.trailerH = appendArgBytes(h.trailerH, d.key, *d.value, argsHasValue)
	*d.value = (*d.value)[:0]
	*d.set = false
}

// restoreTrailer returns a special header's first local trailer value to
// its own storage, if that is free, before the announcement that put it there
// is dropped. Any other value, and all of them behind an upfront one, join
// the header section like any other trailer.
func (h *header) restoreTrailer(d dedicated) {
	if *d.set || len(*d.value) != 0 {
		return
	}
	for i := range h.trailerH {
		if !h.trailerH[i].receivedTrailer && bytes.Equal(h.trailerH[i].key, d.key) {
			// The header block leaves out an empty dedicated value; such a
			// value stays an ordinary header, and so do those behind it.
			if len(h.trailerH[i].value) != 0 {
				*d.value = append((*d.value)[:0], h.trailerH[i].value...)
				*d.set = true
				h.trailerH = delArgAt(h.trailerH, i)
			}
			return
		}
	}
}

// trailerValue returns key's trailer-section value if key is announced.
func (h *header) trailerValue(key []byte) []byte {
	if !h.isTrailerKey(key) {
		return nil
	}
	return h.peekHeaderTrailer(key)
}

// peekSections returns key's first value, from the header section before the
// trailer section.
func (h *header) peekSections(key []byte) []byte {
	for i := range h.h {
		if bytes.Equal(h.h[i].key, key) {
			return h.h[i].value
		}
	}
	return h.peekHeaderTrailer(key)
}

// peekHeaderTrailer returns the first trailer value for key, skipping
// received request trailers.
func (h *header) peekHeaderTrailer(key []byte) []byte {
	for i := range h.trailerH {
		kv := &h.trailerH[i]
		if !kv.receivedTrailer && bytes.Equal(kv.key, key) {
			return kv.value
		}
	}
	return nil
}

// appendLocalTrailers appends locally set trailer values for key to h.mulHeader.
func (h *RequestHeader) appendLocalTrailers(key []byte) {
	for i := range h.trailerH {
		kv := &h.trailerH[i]
		if !kv.receivedTrailer && bytes.Equal(kv.key, key) {
			h.mulHeader = append(h.mulHeader, kv.value)
		}
	}
}

// addParsedTrailers records the names of a parsed Trailer field; repeated
// fields accumulate, sharing the set's index through set. Values already read
// stay in their section: an upfront field that shares a name with a trailer
// is still a header.
func (h *header) addParsedTrailers(trailer []byte, set *trailerSet) error {
	return h.addTrailersIndexed(trailer, false, dedicated{}, set)
}

// AddTrailer add Trailer header value for chunked response
// to indicate which headers will be sent after the body.
//
// Use Set to set the trailer header later. A name that only the peer announced
// is set as a header.
//
// Trailers are only supported with chunked transfer.
// Trailers allow the sender to include additional headers at the end of chunked messages.
//
// The following trailers are forbidden:
// 1. necessary for message framing (e.g., Transfer-Encoding and Content-Length),
// 2. routing (e.g., Host),
// 3. request modifiers (e.g., controls and conditionals in Section 5 of [RFC7231]),
// 4. authentication (e.g., see [RFC7235] and [RFC6265]),
// 5. response control data (e.g., see Section 7.1 of [RFC7231]),
// 6. determining how to process the payload (e.g., Content-Encoding, Content-Type, Content-Range, and Trailer)
//
// Return ErrBadTrailer if contain any forbidden trailers.
func (h *ResponseHeader) AddTrailer(trailer string) error {
	return h.AddTrailerBytes(s2b(trailer))
}

// AddTrailer adds names to the Trailer header of a chunked request; see
// ResponseHeader.AddTrailer for the forbidden names.
func (h *RequestHeader) AddTrailer(trailer string) error {
	return h.AddTrailerBytes(s2b(trailer))
}

// With or without Server.SecureErrorLogMessage, errors.Is matches
// ErrUnsupportedRequestMethod to the error of a request line whose method is not
// a token, and ErrUnsupportedTransferEncoding to the error of a
// Transfer-Encoding that fasthttp doesn't read, a repeated one included.
var (
	ErrBadTrailer                    = errors.New("fasthttp: contain forbidden trailer")
	ErrReadingResponseHeaders        = errors.New("fasthttp: error when reading response headers")
	ErrReadingResponseTrailer        = errors.New("fasthttp: error when reading response trailer")
	ErrResponseFirstLineMissingSpace = errors.New("fasthttp: cannot find whitespace in the first line of response")
	ErrRequestFirstLineMissingSpace  = errors.New("fasthttp: cannot find whitespace in the first line of request")
	ErrUnexpectedStatusCodeChar      = errors.New("fasthttp: unexpected char at the end of status code")
	ErrMissingRequestMethod          = errors.New("fasthttp: cannot find http request method")
	ErrUnsupportedRequestMethod      = errors.New("fasthttp: unsupported http request method")
	ErrExtraWhitespaceInRequestLine  = errors.New("fasthttp: extra whitespace in request line")
	ErrEmptyRequestURI               = errors.New("fasthttp: requesturi cannot be empty")
	ErrDuplicateContentLength        = errors.New("fasthttp: duplicate content-length header")
	ErrUnsupportedTransferEncoding   = errors.New("fasthttp: unsupported transfer-encoding")
	ErrNonNumericChars               = errors.New("fasthttp: non-numeric chars found")
	ErrNeedMore                      = errors.New("fasthttp: need more data: cannot find trailing lf")
	ErrSmallReadBuffer               = errors.New("fasthttp: small read buffer. increase readbuffersize")
)

// errUnsupportedHTTPVersion is returned in secure mode when the first
// line carries an unknown HTTP version, without quoting its bytes.
var errUnsupportedHTTPVersion = errors.New("unsupported http version")

// Secure mode returns these bare, since malformed keys and values can
// contain credentials.
var (
	errInvalidHeaderKey    = errors.New("invalid header key")
	errInvalidHeaderValue  = errors.New("invalid header value")
	errInvalidTrailerValue = errors.New("invalid trailer value")
)

// classifiedError is a header error with a detailed message that errors.Is
// matches to the sentinel err, so that callers don't have to match the text.
// The message is the one the error had before it was classified.
type classifiedError struct {
	err error
	msg string
}

func (e *classifiedError) Error() string { return e.msg }

func (e *classifiedError) Unwrap() error { return e.err }

func classifiedErrorf(err error, format string, args ...any) error {
	return &classifiedError{err: err, msg: fmt.Sprintf(format, args...)}
}

// AddTrailerBytes add Trailer header value for chunked response
// to indicate which headers will be sent after the body.
//
// Use Set to set the trailer header later.
//
// Trailers are only supported with chunked transfer.
// Trailers allow the sender to include additional headers at the end of chunked messages.
//
// The following trailers are forbidden:
// 1. necessary for message framing (e.g., Transfer-Encoding and Content-Length),
// 2. routing (e.g., Host),
// 3. request modifiers (e.g., controls and conditionals in Section 5 of [RFC7231]),
// 4. authentication (e.g., see [RFC7235] and [RFC6265]),
// 5. response control data (e.g., see Section 7.1 of [RFC7231]),
// 6. determining how to process the payload (e.g., Content-Encoding, Content-Type, Content-Range, and Trailer)
//
// Return ErrBadTrailer if contain any forbidden trailers.
func (h *ResponseHeader) AddTrailerBytes(trailer []byte) error {
	return h.addTrailers(trailer, true, h.dedicatedServer())
}

// AddTrailerBytes is AddTrailer for a byte slice.
func (h *RequestHeader) AddTrailerBytes(trailer []byte) error {
	return h.addTrailers(trailer, true, h.dedicatedUserAgent())
}

func init() { //nolint:gochecknoinits // fasthttpadaptor needs the hook
	trailer.Register = func(header any, name string, index trailer.Index) (trailer.Index, bool) {
		key := s2b(name)
		if !isValidTrailerKey(key) || isBadTrailer(key) {
			return index, false
		}
		if h := header.(*ResponseHeader); h != nil { //nolint:forcetypeassert
			h.bufK = append(h.bufK[:0], key...)
			normalizeHeaderKeyValidated(h.bufK, h.disableNormalizing)
			set := trailerSet{names: index}
			set.add(&h.header, h.bufK)
			h.claimTrailer(h.bufK)
			index = set.names
		}
		return index, true
	}
	trailer.Receive = func(header any, name string, values []string, announce bool) bool {
		key := s2b(name)
		if !isValidTrailerKey(key) || isBadTrailer(key) {
			return false
		}
		return header.(*RequestHeader).receiveTrailer(key, values, announce) //nolint:forcetypeassert
	}
}

// receiveTrailer is trailer.Receive for a valid name.
func (h *RequestHeader) receiveTrailer(key []byte, values []string, announce bool) bool {
	h.bufK = append(h.bufK[:0], key...)
	normalizeHeaderKeyValidated(h.bufK, h.disableNormalizing)
	at := -1
	for i := range h.trailerH {
		if bytes.Equal(h.trailerH[i].key, h.bufK) {
			if !h.trailerH[i].receivedTrailer {
				return false
			}
			at = i
		}
	}
	if h.hasUpfront(h.bufK) {
		if at >= 0 {
			h.trailerH = delArgAt(h.trailerH, at)
		}
		return false
	}
	if announce {
		h.addTrailerKey(h.bufK)
	} else if !h.isTrailerKey(h.bufK) {
		return false
	}
	if len(values) == 0 {
		return true
	}
	h.bufV = initHeaderValueString(h.bufV, strings.Join(values, ", "))
	if at < 0 {
		at = len(h.trailerH)
		h.trailerH = appendArgBytes(h.trailerH, h.bufK, h.bufV, argsHasValue)
	} else {
		h.trailerH[at].value = append(h.trailerH[at].value[:0], h.bufV...)
	}
	h.trailerH[at].receivedTrailer = true
	return true
}

// hasUpfront reports whether the header section has a field named key, in
// whichever case. key is no other header with dedicated storage than
// User-Agent, as those can't be trailers.
func (h *RequestHeader) hasUpfront(key []byte) bool {
	if d := h.dedicatedUserAgent(); d.value != nil && (*d.set || len(*d.value) != 0) && caseInsensitiveCompare(d.key, key) {
		return true
	}
	for i := range h.h {
		if caseInsensitiveCompare(h.h[i].key, key) {
			return true
		}
	}
	return false
}

// addTrailers records the comma-separated names in trailer. With migrate,
// values already set under a newly announced name move to the trailer
// section, so announcing after setting still sends them as trailers, unless
// the header block has been written already; d is the header with dedicated
// storage that may be announced.
func (h *header) addTrailers(trailer []byte, migrate bool, d dedicated) error {
	var set trailerSet
	return h.addTrailersIndexed(trailer, migrate, d, &set)
}

// addTrailersIndexed is addTrailers over an index the caller owns, so that a
// header parse can share one across every Trailer field of a message instead
// of building one per field.
func (h *header) addTrailersIndexed(trailer []byte, migrate bool, d dedicated, set *trailerSet) (err error) {
	start := h.localTrailers
	for i := -1; i+1 < len(trailer); {
		trailer = trailer[i+1:]
		i = bytes.IndexByte(trailer, ',')
		if i < 0 {
			i = len(trailer)
		}
		key := trim(trailer[:i])
		// Forbidden by RFC 7230, section 4.1.2
		if !isValidTrailerKey(key) || isBadTrailer(key) {
			err = ErrBadTrailer
			continue
		}
		// The list may be in bufK itself, where setTrailerBytes copies a
		// long one: a name is no longer than the part of the list that
		// was read to get it, so it is written ahead of what is left.
		h.bufK = append(h.bufK[:0], key...)
		normalizeHeaderKeyValidated(h.bufK, h.disableNormalizing)
		set.add(h, h.bufK)
		if migrate {
			h.claimTrailer(h.bufK)
		}
	}
	if migrate {
		h.migrateTrailers(start, d)
	}
	return err
}

func (h *header) migrateTrailers(start int, d dedicated) {
	if h.written {
		return
	}

	// The values move once the list is read: it may be a value that has left
	// the trailer section, as what PeekTrailer returned is once its name is
	// dropped, and they take the room of those.
	for _, name := range h.trailer[start:h.localTrailers] {
		received := len(h.trailerH)
		// The dedicated value is written before the header store's.
		if d.value != nil && bytes.Equal(name, d.key) {
			h.migrateTrailer(d)
		}
		h.h, h.trailerH = moveArgs(h.h, h.trailerH, name)
		moveTailBefore(h.trailerH, received, name)
	}
}

// claimTrailer moves a name of the peer's, or one just added, to the local
// ones, behind those that are local already.
func (h *header) claimTrailer(key []byte) {
	n := h.localTrailers
	for i := n; i < len(h.trailer); i++ {
		if bytes.Equal(h.trailer[i], key) {
			h.trailer[n], h.trailer[i] = h.trailer[i], h.trailer[n]
			h.localTrailers++
			return
		}
	}
}

// trailerSetMin is the number of names the trailer set must already hold
// before a parse loop indexes it. A message announces a handful of names, and
// checking that many with isTrailerKey costs less than building a map, so
// everything realistic keeps the scan; the index is only there to keep a loop
// fed with attacker-sized input off the quadratic path.
const trailerSetMin = 64

// trailerSet indexes the trailer set by name for a parse that adds many names
// in a row, where isTrailerKey's scan of every name already recorded makes
// the parse quadratic in its input. One set covers a whole header parse, so a
// Trailer field repeated per name neither rebuilds the index nor recopies the
// names already in it. The index is built from h.trailer once the set reaches
// trailerSetMin and is the only thing that appends to it from then on, which
// is what keeps it in step with the set for as long as it lives: a parse that
// also announced trailers another way would have to index them here too.
type trailerSet struct {
	names map[string]struct{}
}

// add records a validated, normalized key and reports whether it was new,
// exactly as addTrailerKey does.
func (s *trailerSet) add(h *header, key []byte) bool {
	if s.names == nil {
		// A set this small is cheaper to scan than to index.
		if len(h.trailer) < trailerSetMin {
			return h.addTrailerKey(key)
		}
		s.names = make(map[string]struct{}, len(h.trailer)+1)
		for _, name := range h.trailer {
			s.names[b2s(name)] = struct{}{}
		}
	}
	if _, ok := s.names[string(key)]; ok {
		return false
	}
	h.appendTrailerKey(key)
	// The trailer set's own copy backs the index, so indexing a name costs
	// nothing: the copy outlives the parse, and the parse writes only behind
	// the names it has indexed already, never over one of them.
	s.names[b2s(h.trailer[len(h.trailer)-1])] = struct{}{}
	return true
}

// addTrailerKey records a validated, normalized key in the trailer set and
// reports whether it was new; the set is a set.
func (h *header) addTrailerKey(key []byte) bool {
	if h.isTrailerKey(key) {
		return false
	}
	h.appendTrailerKey(key)
	return true
}

// appendTrailerKey stores a key the caller has established is not in the
// trailer set yet, reusing the buffer a reset parked behind the length.
func (h *header) appendTrailerKey(key []byte) {
	if cap(h.trailer) > len(h.trailer) {
		h.trailer = h.trailer[:len(h.trailer)+1]
		h.trailer[len(h.trailer)-1] = append(h.trailer[len(h.trailer)-1][:0], key...)
	} else {
		h.trailer = append(h.trailer, append([]byte(nil), key...))
	}
}

// delArgAt removes args[i], keeping the order of the rest and the entry's
// buffers for reuse.
func delArgAt(args []argsKV, i int) []argsKV {
	tmp := args[i]
	n := len(args) - 1
	copy(args[i:], args[i+1:])
	args[n] = tmp
	return args[:n]
}

// moveArgs moves values under key in order. Dropping an announcement
// discards received request trailers instead of promoting them to headers.
func moveArgs(src, dst []argsKV, key []byte) ([]argsKV, []argsKV) {
	for i := range src {
		if !src[i].receivedTrailer && bytes.Equal(src[i].key, key) {
			dst = appendArgBytes(dst, src[i].key, src[i].value, src[i].noValue)
		}
	}
	return delAllArgs(src, b2s(key)), dst
}

// moveTailBefore moves args[n:] in front of the first value under key in
// args[:n], if there is one, keeping the order of all others.
func moveTailBefore(args []argsKV, n int, key []byte) {
	if n == len(args) {
		return
	}
	for i := range args[:n] {
		if bytes.Equal(args[i].key, key) {
			slices.Reverse(args[i:n])
			slices.Reverse(args[n:])
			slices.Reverse(args[i:])
			return
		}
	}
}

func isValidTrailerKey(key []byte) bool {
	if len(key) == 0 {
		return false
	}
	for _, c := range key {
		if !validHeaderFieldByte(c) {
			return false
		}
	}
	return true
}

// skipCleanWords returns b without its leading whole words that hold no
// control byte, so a caller validating b byte by byte only visits the rest.
// A tab is a valid value byte but also a control byte, so a word holding one
// is left to the caller. The word is loaded here rather than through
// loadWord to keep the function within the inlining budget.
func skipCleanWords(b []byte) []byte {
	for len(b) >= 8 && !anyByteIsCTL(binary.LittleEndian.Uint64(b)) {
		b = b[8:]
	}
	return b
}

// validHeaderFieldByte returns true if c valid header field byte
// as defined by RFC 7230.
func validHeaderFieldByte(c byte) bool {
	return validHeaderFieldByteTable[c] == 1
}

// validHeaderValueByte returns true if c valid header value byte
// as defined by RFC 7230.
func validHeaderValueByte(c byte) bool {
	return validHeaderValueByteTable[c] == 1
}

// VisitHeaderParams calls f for each parameter in the given header bytes.
// It stops processing when f returns false or an invalid parameter is found.
// Invalid parameters, such as "foo" or "foo=", stop processing without reporting
// an error, and any subsequent parameters are not visited. The caller may receive
// only a prefix of the parameters and cannot distinguish this from reaching the
// end of the header. Parameters already passed to f are not affected.
//
// Parameter values may be quoted, in which case \ is treated as an escape
// character, and the value is unquoted before being passed to value.
// See: https://www.rfc-editor.org/rfc/rfc9110#section-5.6.6
//
// f must not retain references to key and/or value after returning.
// Copy key and/or value contents before returning if you need retaining them.
func VisitHeaderParams(b []byte, f func(key, value []byte) bool) {
	for len(b) > 0 {
		idxSemi := 0
		for idxSemi < len(b) && b[idxSemi] != ';' {
			idxSemi++
		}
		if idxSemi >= len(b) {
			return
		}
		b = b[idxSemi+1:]
		for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
			b = b[1:]
		}
		if len(b) > 0 && b[0] == ';' {
			// Empty parameters are allowed by RFC 9110.
			continue
		}

		n := 0
		if len(b) == 0 || !validHeaderFieldByte(b[n]) {
			return
		}
		n++
		for n < len(b) && validHeaderFieldByte(b[n]) {
			n++
		}

		if n >= len(b)-1 || b[n] != '=' {
			return
		}
		param := b[:n]
		n++

		switch {
		case validHeaderFieldByte(b[n]):
			m := n
			n++
			for n < len(b) && validHeaderFieldByte(b[n]) {
				n++
			}
			if !f(param, b[m:n]) {
				return
			}
		case b[n] == '"':
			foundEndQuote := false
			escaping := false
			n++
			m := n
			for ; n < len(b); n++ {
				if b[n] == '"' && !escaping {
					foundEndQuote = true
					break
				}
				escaping = (b[n] == '\\' && !escaping)
			}
			if !foundEndQuote {
				return
			}
			if !f(param, b[m:n]) {
				return
			}
			n++
		default:
			return
		}
		b = b[n:]
	}
}

// MultipartFormBoundary returns boundary part
// from 'multipart/form-data; boundary=...' Content-Type.
//
// A quoted boundary may contain ';' and ends at its closing quote. It is
// returned without the quotes and with its quoted-pairs decoded, so that
// boundary="foo\:bar" gives foo:bar, and nil is returned if the closing quote
// is missing.
//
// nil is returned too when a receiver that follows net/http could read another
// boundary, or none: with a parameter such as boundary* or boundary*0, which
// net/http decodes and takes over boundary=, with two boundary parameters that
// differ, which it rejects, with whitespace around the '=', or a space that is
// not an ASCII one, such as the no-break space, before a parameter name or after
// an unquoted value, which it skips although RFC 9110, section 5.6.6 allows
// none of it, and with a backslash that escapes a byte that is not a tspecial,
// which it keeps and the RFC doesn't. The body is then kept as it is, for that
// receiver to read.
func (h *RequestHeader) MultipartFormBoundary() []byte {
	b := h.ContentType()
	if !caseInsensitiveHasPrefix(b, strMultipartFormData) {
		return nil
	}
	b = b[len(strMultipartFormData):]
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	if len(b) == 0 || b[0] != ';' {
		return nil
	}

	var boundary []byte
	for len(b) > 0 {
		// b starts at the ';' before a parameter.
		n := 1
		for n < len(b) && (b[n] == ' ' || b[n] == '\t') {
			n++
		}
		b = b[n:]

		// net/http trims the Unicode spaces before a parameter name too, and
		// would read boundary* or boundary behind one, which are not
		// recognized here.
		if startsWithUnicodeSpace(b) {
			return nil
		}

		// Only a parameter named boundary is the boundary: boundary2=1 is
		// skipped like any other parameter. boundary*, boundary*0 and
		// boundary*0* are the extended form and the first continuation of
		// RFC 2231, which mime.ParseMediaType decodes and takes over
		// boundary=, as net/http did before Go 1.26.12 and 1.27.5; since
		// then it ignores them and reads boundary=. Receivers disagree, so
		// fasthttp returns no boundary rather than one some of them wouldn't
		// use. Any other name that starts with boundary* is another
		// parameter for all of them.
		if caseInsensitiveHasPrefix(b, strBoundary) && len(b) > len(strBoundary) {
			switch c := b[len(strBoundary)]; {
			case c == '*':
				if isRFC2231BoundaryName(b[len(strBoundary)+1:]) {
					return nil
				}
			case c == ' ' || c == '\t' || startsWithUnicodeSpace(b[len(strBoundary):]):
				// net/http skips whitespace before the '=' too, and would
				// read this boundary.
				return nil
			case c == '=':
				var value []byte
				value, b = multipartFormBoundaryValue(b[len(strBoundary)+1:])
				if value == nil {
					return nil
				}
				// Two boundary parameters are the boundary when they
				// agree; net/http rejects the header when they don't.
				if boundary != nil && !bytes.Equal(boundary, value) {
					return nil
				}
				boundary = value
			}
		}

		// Skip to the ';' ending this parameter, stepping over quoted
		// strings, since a ';' inside one doesn't end the parameter.
		n = 0
		for n < len(b) && b[n] != ';' {
			if b[n] == '"' {
				for n++; n < len(b) && b[n] != '"'; n++ {
					if b[n] == '\\' {
						n++
					}
				}
				if n >= len(b) {
					// The quoted string is never closed.
					return nil
				}
			}
			n++
		}
		if n >= len(b) {
			break
		}
		b = b[n:]
	}
	return boundary
}

// Host returns Host header value.
func (h *RequestHeader) Host() []byte {
	if h.disableSpecialHeader {
		return peekArgBytes(h.h, []byte(HeaderHost))
	}
	return h.host
}

// SetHost sets Host header value.
func (h *RequestHeader) SetHost(host string) {
	h.host = initHeaderValueString(h.host, host)
}

// SetHostBytes sets Host header value.
func (h *RequestHeader) SetHostBytes(host []byte) {
	h.host = initHeaderValueBytes(h.host, host)
}

// UserAgent returns User-Agent header value.
//
// A received User-Agent trailer is not returned; use PeekTrailer for it.
func (h *RequestHeader) UserAgent() []byte {
	if h.disableSpecialHeader {
		return h.peekSections(strUserAgent)
	}
	if !h.userAgentSet && len(h.userAgent) == 0 {
		if v := h.trailerValue(strUserAgent); v != nil {
			return v
		}
	}
	return h.userAgent
}

// SetUserAgent sets User-Agent header value.
func (h *RequestHeader) SetUserAgent(userAgent string) {
	h.SetUserAgentBytes(s2b(userAgent))
}

// SetUserAgentBytes sets User-Agent header value.
func (h *RequestHeader) SetUserAgentBytes(userAgent []byte) {
	if !h.disableSpecialHeader && h.isLocalTrailerKey(strUserAgent) {
		h.trailerH = setArgBytes(h.trailerH, strUserAgent, initHeaderValueBytes(h.bufV[:0], userAgent), argsHasValue)
		return
	}
	h.userAgent = initHeaderValueBytes(h.userAgent, userAgent)
	h.userAgentSet = true
}

// Referer returns Referer header value.
//
// A received Referer trailer is not returned; use PeekTrailer for it.
func (h *RequestHeader) Referer() []byte {
	return h.peekSections(strReferer)
}

// SetReferer sets Referer header value.
func (h *RequestHeader) SetReferer(referer string) {
	h.SetBytesK(strReferer, referer)
}

// SetRefererBytes sets Referer header value.
func (h *RequestHeader) SetRefererBytes(referer []byte) {
	h.bufV = initHeaderValueBytes(h.bufV, referer)
	h.setNonSpecial(strReferer, h.bufV)
}

// Method returns HTTP request method.
func (h *RequestHeader) Method() []byte {
	if len(h.method) == 0 {
		h.method = append(h.method[:0], MethodGet...)
	}
	return h.method
}

// SetMethod sets HTTP request method.
func (h *RequestHeader) SetMethod(method string) {
	h.method = initRequestLineBytes(h.method, s2b(method))
}

// SetMethodBytes sets HTTP request method.
func (h *RequestHeader) SetMethodBytes(method []byte) {
	h.method = initRequestLineBytes(h.method, method)
}

// Protocol returns HTTP protocol.
func (h *header) Protocol() []byte {
	if len(h.protocol) == 0 {
		return strHTTP11
	}
	return h.protocol
}

// SetProtocol sets HTTP request protocol.
func (h *RequestHeader) SetProtocol(protocol string) {
	h.protocol = initHeaderValueString(h.protocol, protocol)
	h.noHTTP11 = !bytes.Equal(h.protocol, strHTTP11)
}

// SetProtocolBytes sets HTTP request protocol.
func (h *RequestHeader) SetProtocolBytes(protocol []byte) {
	h.protocol = initHeaderValueBytes(h.protocol, protocol)
	h.noHTTP11 = !bytes.Equal(h.protocol, strHTTP11)
}

// RequestURI returns RequestURI from the first HTTP request line.
func (h *RequestHeader) RequestURI() []byte {
	requestURI := h.requestURI
	if len(requestURI) == 0 {
		requestURI = strSlash
	} else if requestURI[0] == '?' {
		// Origin-form requires a path. An empty path is "/".
		h.requestURI = append(h.requestURI, 0)
		copy(h.requestURI[1:], h.requestURI[:len(h.requestURI)-1])
		h.requestURI[0] = '/'
		requestURI = h.requestURI
	}
	return requestURI
}

// SetRequestURI sets RequestURI for the first HTTP request line.
// RequestURI must be properly encoded.
// Use URI.RequestURI for constructing proper RequestURI if unsure.
func (h *RequestHeader) SetRequestURI(requestURI string) {
	h.requestURI = initRequestLineBytes(h.requestURI, s2b(requestURI))
}

// SetRequestURIBytes sets RequestURI for the first HTTP request line.
// RequestURI must be properly encoded.
// Use URI.RequestURI for constructing proper RequestURI if unsure.
func (h *RequestHeader) SetRequestURIBytes(requestURI []byte) {
	h.requestURI = initRequestLineBytes(h.requestURI, requestURI)
}

// IsGet returns true if request method is GET.
func (h *RequestHeader) IsGet() bool {
	return string(h.Method()) == MethodGet
}

// IsPost returns true if request method is POST.
func (h *RequestHeader) IsPost() bool {
	return string(h.Method()) == MethodPost
}

// IsPut returns true if request method is PUT.
func (h *RequestHeader) IsPut() bool {
	return string(h.Method()) == MethodPut
}

// IsHead returns true if request method is HEAD.
func (h *RequestHeader) IsHead() bool {
	return string(h.Method()) == MethodHead
}

// IsDelete returns true if request method is DELETE.
func (h *RequestHeader) IsDelete() bool {
	return string(h.Method()) == MethodDelete
}

// IsConnect returns true if request method is CONNECT.
func (h *RequestHeader) IsConnect() bool {
	return string(h.Method()) == MethodConnect
}

// IsOptions returns true if request method is OPTIONS.
func (h *RequestHeader) IsOptions() bool {
	return string(h.Method()) == MethodOptions
}

// IsTrace returns true if request method is TRACE.
func (h *RequestHeader) IsTrace() bool {
	return string(h.Method()) == MethodTrace
}

// IsPatch returns true if request method is PATCH.
func (h *RequestHeader) IsPatch() bool {
	return string(h.Method()) == MethodPatch
}

// IsQuery returns true if request method is QUERY.
func (h *RequestHeader) IsQuery() bool {
	return string(h.Method()) == MethodQuery
}

// IsHTTP11 returns true if the header is HTTP/1.1.
func (h *header) IsHTTP11() bool {
	return !h.noHTTP11
}

// HasAcceptEncoding returns true if the header contains
// the given Accept-Encoding value.
func (h *RequestHeader) HasAcceptEncoding(acceptEncoding string) bool {
	h.bufV = append(h.bufV[:0], acceptEncoding...)
	return h.HasAcceptEncodingBytes(h.bufV)
}

// HasAcceptEncodingBytes returns true if the header contains
// the given Accept-Encoding value. A received trailer is not consulted.
//
// Parameters after the coding, such as a quality value, are ignored,
// except that a coding with a quality value of 0 is not acceptable.
// See https://www.rfc-editor.org/rfc/rfc9110.html#section-12.5.3 for details.
func (h *RequestHeader) HasAcceptEncodingBytes(acceptEncoding []byte) bool {
	// The field may be sent on several lines, which together form one list.
	// Check exact canonical match first for the fast path, falling back to
	// case-insensitive comparison when header names are not normalized.
	found := false
	for i := range h.h {
		if !bytes.Equal(h.h[i].key, strAcceptEncoding) && !caseInsensitiveCompare(h.h[i].key, strAcceptEncoding) {
			continue
		}
		if hasAcceptEncodingValue(h.h[i].value, acceptEncoding) {
			return true
		}
		found = true
	}
	if found {
		return false
	}
	for i := range h.trailerH {
		kv := &h.trailerH[i]
		if !kv.receivedTrailer &&
			(bytes.Equal(kv.key, strAcceptEncoding) || caseInsensitiveCompare(kv.key, strAcceptEncoding)) &&
			hasAcceptEncodingValue(kv.value, acceptEncoding) {
			return true
		}
	}
	return false
}

// hasAcceptEncodingValue reports whether the Accept-Encoding field value b
// lists acceptEncoding as acceptable.
func hasAcceptEncodingValue(b, acceptEncoding []byte) bool {
	var vs headerValueScanner
	vs.b = b
	for vs.next() {
		v := vs.value
		if len(v) < len(acceptEncoding) || !caseInsensitiveCompare(v[:len(acceptEncoding)], acceptEncoding) {
			continue
		}
		params := stripSpace(v[len(acceptEncoding):])
		if len(params) == 0 {
			return true
		}
		if params[0] != ';' {
			continue
		}
		if !hasZeroQualityValue(params[1:]) {
			return true
		}
	}
	return false
}

// hasZeroQualityValue reports whether the given Accept-Encoding member
// parameters contain a q=0 weight, which marks the coding as not acceptable.
// A weight ParseQvalue rejects (for example "q=00") is ignored, so the
// coding stays acceptable.
func hasZeroQualityValue(params []byte) bool {
	for len(params) > 0 {
		var param []byte
		param, params, _ = bytes.Cut(params, []byte{';'})
		param = stripSpace(param)
		if len(param) < 2 || param[0]|0x20 != 'q' || param[1] != '=' {
			continue
		}
		q, err := ParseQvalue(param[2:])
		if err != nil {
			return false
		}
		return q == 0
	}
	return false
}

// Len returns the number of headers set,
// i.e. the number of times f is called in VisitAll.
func (h *ResponseHeader) Len() int {
	n := 0
	for range h.All() {
		n++
	}
	return n
}

// Len returns the number of headers set,
// i.e. the number of times f is called in VisitAll.
func (h *RequestHeader) Len() int {
	n := 0
	for range h.All() {
		n++
	}
	return n
}

// DisableSpecialHeader disables special header processing.
// fasthttp will not set any special headers for you, such as Host, Content-Type, User-Agent, etc.
// You must set everything yourself.
// If RequestHeader.Read() is called, special headers will be ignored.
// This can be used to control case and order of special headers.
// This is generally not recommended.
// The previous setting is returned.
func (h *RequestHeader) DisableSpecialHeader() bool {
	orig := h.disableSpecialHeader
	h.disableSpecialHeader = true
	return orig
}

// EnableSpecialHeader enables special header processing.
// fasthttp will send Host, Content-Type, User-Agent, etc headers for you.
// This is suggested and enabled by default.
// The previous setting is returned.
func (h *RequestHeader) EnableSpecialHeader() bool {
	orig := h.disableSpecialHeader
	h.disableSpecialHeader = false
	return orig
}

// DisableNormalizing disables header names' normalization.
//
// By default all the header names are normalized by uppercasing
// the first letter and all the first letters following dashes,
// while lowercasing all the other letters.
// Examples:
//
//   - CONNECTION -> Connection
//   - conteNT-tYPE -> Content-Type
//   - foo-bar-baz -> Foo-Bar-Baz
//
// Disable header names' normalization only if know what are you doing.
// The previous setting is returned.
func (h *header) DisableNormalizing() bool {
	orig := h.disableNormalizing
	h.disableNormalizing = true
	return orig
}

// EnableNormalizing enables header names' normalization.
//
// Header names are normalized by uppercasing the first letter and
// all the first letters following dashes, while lowercasing all
// the other letters.
// Examples:
//
//   - CONNECTION -> Connection
//   - conteNT-tYPE -> Content-Type
//   - foo-bar-baz -> Foo-Bar-Baz
//
// This is enabled by default unless disabled using DisableNormalizing().
// The previous setting is returned.
func (h *header) EnableNormalizing() bool {
	orig := h.disableNormalizing
	h.disableNormalizing = false
	return orig
}

// NormalizingDisabled reports whether header names' normalization is
// disabled, whether by DisableNormalizing, by Server.DisableHeaderNamesNormalizing
// for the headers of a request being served, or by the
// DisableHeaderNamesNormalizing option of a client for the response headers
// it reads.
//
// The setting says how names are stored and looked up from now on. Names that
// are already stored keep the spelling they were stored with.
func (h *header) NormalizingDisabled() bool {
	return h.disableNormalizing
}

// SetNoDefaultContentType allows you to control if a default Content-Type header will be set (false) or not (true).
func (h *header) SetNoDefaultContentType(noDefaultContentType bool) {
	h.noDefaultContentType = noDefaultContentType
}

// resetForRead clears the previous message but keeps the caller's options
// and scratch buffers, including when a partial header is read again.
func (h *header) resetForRead() {
	h.noHTTP11 = false
	h.connectionClose = false
	h.written = false
	h.contentLength = 0
	h.contentLengthBytes = h.contentLengthBytes[:0]
	h.contentType = h.contentType[:0]
	h.protocol = h.protocol[:0]
	h.h = h.h[:0]
	h.trailerH = h.trailerH[:0]
	h.cookies = h.cookies[:0]
	h.trailer = h.trailer[:0]
	h.localTrailers = 0
	h.mulHeader = h.mulHeader[:0]
}

// Reset clears response header.
func (h *ResponseHeader) Reset() {
	h.headerOptions = headerOptions{}
	h.noDefaultDate = false
	h.resetForRead()
}

func (h *ResponseHeader) resetForRead() {
	h.header.resetForRead()
	h.statusCode = 0
	h.statusMessage = h.statusMessage[:0]
	h.contentEncoding = h.contentEncoding[:0]
	h.server = h.server[:0]
	h.serverSet = false
	h.serverDefaultLine = nil
}

// Reset clears request header.
func (h *RequestHeader) Reset() {
	h.headerOptions = headerOptions{}
	h.disableSpecialHeader = false
	h.resetForRead()
}

func (h *RequestHeader) resetForRead() {
	h.header.resetForRead()
	h.method = h.method[:0]
	h.requestURI = h.requestURI[:0]
	h.host = h.host[:0]
	h.userAgent = h.userAgent[:0]
	h.userAgentSet = false
	h.cookiesParsed = false
	h.cookiesCollected = false
	h.rawHeaders = h.rawHeaders[:0]
}

func (h *header) copyTo(dst *header) {
	dst.headerOptions = h.headerOptions
	dst.noHTTP11 = h.noHTTP11
	dst.connectionClose = h.connectionClose
	dst.contentLength = h.contentLength
	dst.contentLengthBytes = append(dst.contentLengthBytes, h.contentLengthBytes...)

	dst.protocol = append(dst.protocol, h.protocol...)
	dst.contentType = append(dst.contentType, h.contentType...)
	dst.trailer = copyTrailer(dst.trailer, h.trailer)
	dst.localTrailers = h.localTrailers
	dst.h = copyArgs(dst.h, h.h)
	dst.trailerH = copyArgs(dst.trailerH, h.trailerH)
}

// CopyTo copies all the headers to dst.
func (h *ResponseHeader) CopyTo(dst *ResponseHeader) {
	dst.Reset()

	h.copyTo(&dst.header)

	dst.cookies = copyArgs(dst.cookies, h.cookies)
	dst.noDefaultDate = h.noDefaultDate
	dst.statusCode = h.statusCode
	dst.statusMessage = append(dst.statusMessage, h.statusMessage...)
	dst.contentEncoding = append(dst.contentEncoding, h.contentEncoding...)
	dst.server = append(dst.server, h.server...)
	dst.serverSet = h.serverSet
	dst.serverDefaultLine = h.serverDefaultLine
}

// Swap swaps the contents of h and other, settings included, without
// copying them.
//
// Values obtained from h before the call keep pointing to the buffers
// that other owns after it, and vice versa.
func (h *ResponseHeader) Swap(other *ResponseHeader) {
	// Swap both groups of fields without copying noCopy.
	h.responseHeaderFields, other.responseHeaderFields = other.responseHeaderFields, h.responseHeaderFields
	h.header, other.header = other.header, h.header
}

// CopyTo copies all the headers to dst.
func (h *RequestHeader) CopyTo(dst *RequestHeader) {
	dst.Reset()

	h.copyTo(&dst.header)

	dst.method = append(dst.method, h.method...)
	dst.requestURI = append(dst.requestURI, h.requestURI...)
	dst.host = append(dst.host, h.host...)
	dst.userAgent = append(dst.userAgent, h.userAgent...)
	dst.userAgentSet = h.userAgentSet
	dst.disableSpecialHeader = h.disableSpecialHeader
	dst.cookiesCollected = h.cookiesCollected
	if h.cookiesCollected {
		// Otherwise dst parses its Cookie fields on the first lookup.
		dst.cookiesParsed = h.cookiesParsed
		dst.cookies = copyArgs(dst.cookies, h.cookies)
	}
	dst.rawHeaders = append(dst.rawHeaders, h.rawHeaders...)
}

// Swap swaps the contents of h and other, settings included, without
// copying them.
//
// Values obtained from h before the call keep pointing to the buffers
// that other owns after it, and vice versa.
func (h *RequestHeader) Swap(other *RequestHeader) {
	// Swap both groups of fields without copying noCopy.
	h.requestHeaderFields, other.requestHeaderFields = other.requestHeaderFields, h.requestHeaderFields
	h.header, other.header = other.header, h.header
}

// All returns an iterator over key-value pairs in h.
//
// The key and value may invalid outside the iteration loop.
// Copy key and/or value contents for each iteration if you need retaining
// them.
//
// Making modifications to the ResponseHeader during the iteration loop leads to undefined
// behavior and can cause panics.
func (h *ResponseHeader) All() iter.Seq2[[]byte, []byte] {
	return func(yield func([]byte, []byte) bool) {
		if len(h.contentLengthBytes) > 0 && !yield(strContentLength, h.contentLengthBytes) {
			return
		}
		if contentType := h.ContentType(); len(contentType) > 0 && !yield(strContentType, contentType) {
			return
		}

		if contentEncoding := h.ContentEncoding(); len(contentEncoding) > 0 && !yield(strContentEncoding, contentEncoding) {
			return
		}

		if server := h.upfrontServer(); len(server) > 0 && !yield(strServer, server) {
			return
		}

		for i := range h.cookies {
			if !yield(strSetCookie, h.cookies[i].value) {
				return
			}
		}

		if len(h.trailer) > 0 && !yield(strTrailer, appendTrailerBytes(nil, h.trailer, strCommaSpace)) {
			return
		}

		for i := range h.h {
			if !yield(h.h[i].key, h.h[i].value) {
				return
			}
		}

		if h.ConnectionClose() && !hasConnectionValue(h.h, strClose) && !yield(strConnection, strClose) {
			return
		}
	}
}

// VisitAll calls f for each header.
//
// f must not retain references to key and/or value after returning.
// Copy key and/or value contents before returning if you need retaining them.
//
// Deprecated: Use All instead.
func (h *ResponseHeader) VisitAll(f func(key, value []byte)) {
	h.All()(func(key, value []byte) bool {
		f(key, value)
		return true
	})
}

// Trailers returns an iterator over trailers in h.
//
// The value of trailer may invalid outside the iteration loop.
func (h *header) Trailers() iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for i := range h.trailer {
			if !yield(h.trailer[i]) {
				break
			}
		}
	}
}

// VisitAllTrailer calls f for each response Trailer.
//
// f must not retain references to value after returning.
//
// Deprecated: Use Trailers instead.
func (h *header) VisitAllTrailer(f func(value []byte)) {
	h.Trailers()(func(v []byte) bool {
		f(v)
		return true
	})
}

// Cookies returns an iterator over key-value paired response cookie in h.
//
// Cookie name is passed in key and the whole Set-Cookie header value
// is passed in value for each iteration. Value may be parsed with
// Cookie.ParseBytes().
//
// The key and value may invalid outside the iteration loop.
// Copy key and/or value contents for each iteration if you need retaining
// them.
//
// Making modifications to the ResponseHeader during the iteration loop leads to undefined
// behavior and can cause panics.
func (h *ResponseHeader) Cookies() iter.Seq2[[]byte, []byte] {
	return func(yield func([]byte, []byte) bool) {
		for i := range h.cookies {
			if !yield(h.cookies[i].key, h.cookies[i].value) {
				break
			}
		}
	}
}

// VisitAllCookie calls f for each response cookie.
//
// Cookie name is passed in key and the whole Set-Cookie header value
// is passed in value on each f invocation. Value may be parsed
// with Cookie.ParseBytes().
//
// f must not retain references to key and/or value after returning.
//
// Deprecated: Use Cookies instead.
func (h *ResponseHeader) VisitAllCookie(f func(key, value []byte)) {
	h.Cookies()(func(key, value []byte) bool {
		f(key, value)
		return true
	})
}

// Cookies returns an iterator over key-value pairs request cookie in h.
//
// The key and value may invalid outside the iteration loop.
// Copy key and/or value contents for each iteration if you need retaining
// them.
//
// Making modifications to the RequestHeader during the iteration loop leads to undefined
// behavior and can cause panics.
func (h *RequestHeader) Cookies() iter.Seq2[[]byte, []byte] {
	return func(yield func([]byte, []byte) bool) {
		h.parseCookies()
		for i := range h.cookies {
			if !yield(h.cookies[i].key, h.cookies[i].value) {
				break
			}
		}
	}
}

// VisitAllCookie calls f for each request cookie.
//
// f must not retain references to key and/or value after returning.
//
// Deprecated: Use Cookies instead.
func (h *RequestHeader) VisitAllCookie(f func(key, value []byte)) {
	h.Cookies()(func(key, value []byte) bool {
		f(key, value)
		return true
	})
}

// All returns an iterator over key-value pairs in h.
//
// The key and value may invalid outside the iteration loop.
// Copy key and/or value contents for each iteration if you need retaining
// them.
//
// To get the headers in order they were received use AllInOrder.
//
// Making modifications to the RequestHeader during the iteration loop leads to undefined
// behavior and can cause panics.
func (h *RequestHeader) All() iter.Seq2[[]byte, []byte] {
	return func(yield func([]byte, []byte) bool) {
		// With special headers disabled these live in h.h, as AppendBytes
		// writes them, and nothing is looked up for them here.
		if !h.disableSpecialHeader {
			if host := h.Host(); len(host) > 0 && !yield(strHost, host) {
				return
			}
			if len(h.contentLengthBytes) > 0 && !yield(strContentLength, h.contentLengthBytes) {
				return
			}
			if contentType := h.ContentType(); len(contentType) > 0 && !yield(strContentType, contentType) {
				return
			}
			if len(h.userAgent) > 0 && !yield(strUserAgent, h.userAgent) {
				return
			}
		}

		if len(h.trailer) > 0 && !yield(strTrailer, appendTrailerBytes(nil, h.trailer, strCommaSpace)) {
			return
		}

		var first, n int
		h.bufV, first, n = h.appendCookies(h.bufV[:0])
		if len(h.bufV) > 0 && !yield(strCookie, h.bufV) {
			return
		}

		for i := range h.h {
			// The n Cookie fields, from first on, are joined above.
			if n > 0 && i >= first && (i == first || caseInsensitiveCompare(h.h[i].key, strCookie)) {
				n--
				continue
			}
			if !yield(h.h[i].key, h.h[i].value) {
				return
			}
		}
		// A Connection that isn't a field is written for no request
		// whose special headers are disabled.
		if !h.disableSpecialHeader && h.ConnectionClose() && !hasConnectionValue(h.h, strClose) && !yield(strConnection, strClose) {
			return
		}
	}
}

// VisitAll calls f for each header.
//
// f must not retain references to key and/or value after returning.
// Copy key and/or value contents before returning if you need retaining them.
//
// To get the headers in order they were received use VisitAllInOrder.
//
// Deprecated: Use All instead.
func (h *RequestHeader) VisitAll(f func(key, value []byte)) {
	h.All()(func(key, value []byte) bool {
		f(key, value)
		return true
	})
}

// AllInOrder returns an iterator over key-value pairs in h in the order they
// were received.
//
// The key and value may invalid outside the iteration loop.
// Copy key and/or value contents for each iteration if you need retaining
// them.
//
// The returned iterator is slightly slower than All because it has to reparse
// the raw headers to get the order.
//
// Making modifications to the RequestHeader during the iteration loop leads to undefined
// behavior and can cause panics.
func (h *RequestHeader) AllInOrder() iter.Seq2[[]byte, []byte] {
	return func(yield func([]byte, []byte) bool) {
		var s headerScanner
		s.b = h.rawHeaders
		for s.next() {
			s.key = trimTrailingSpace(s.key)
			normalizeHeaderKey(s.key, h.disableNormalizing)
			if len(s.key) > 0 {
				if !yield(s.key, s.value) {
					break
				}
			}
		}
	}
}

// VisitAllInOrder calls f for each header in the order they were received.
//
// f must not retain references to key and/or value after returning.
// Copy key and/or value contents before returning if you need retaining them.
//
// This function is slightly slower than VisitAll because it has to reparse the
// raw headers to get the order.
//
// Deprecated: Use AllInOrder instead.
func (h *RequestHeader) VisitAllInOrder(f func(key, value []byte)) {
	h.AllInOrder()(func(key, value []byte) bool {
		f(key, value)
		return true
	})
}

// Del deletes header with the given key.
func (h *ResponseHeader) Del(key string) {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	h.del(h.bufK)
}

// DelBytes deletes header with the given key.
func (h *ResponseHeader) DelBytes(key []byte) {
	h.bufK = append(h.bufK[:0], key...)
	normalizeHeaderKey(h.bufK, h.disableNormalizing)
	h.del(h.bufK)
}

func (h *ResponseHeader) del(key []byte) {
	if len(key) > 0 && !h.isLocalTrailerKey(key) {
		switch key[0] | 0x20 {
		case 'c':
			switch {
			case caseInsensitiveCompare(key, strContentType):
				h.contentType = h.contentType[:0]
			case caseInsensitiveCompare(key, strContentEncoding):
				h.contentEncoding = h.contentEncoding[:0]
			case caseInsensitiveCompare(key, strContentLength):
				h.contentLength = 0
				h.contentLengthBytes = h.contentLengthBytes[:0]
			case caseInsensitiveCompare(key, strConnection):
				h.connectionClose = false
				h.h = delAllArgsCaseInsensitive(h.h, strConnection)
			}
		case 's':
			if caseInsensitiveCompare(key, strServer) {
				h.server = h.server[:0]
				h.serverSet = false
				h.serverDefaultLine = nil
			} else if caseInsensitiveCompare(key, strSetCookie) {
				h.cookies = h.cookies[:0]
			}
		case 'd':
			if caseInsensitiveCompare(key, strDate) {
				h.h = delAllArgsCaseInsensitive(h.h, strDate)
			}
		case 't':
			if caseInsensitiveCompare(key, strTrailer) {
				h.delTrailer()
			}
		}
	}
	h.h = delAllArgs(h.h, b2s(key))
	h.trailerH = delAllArgs(h.trailerH, b2s(key))
}

// Del deletes header with the given key.
func (h *RequestHeader) Del(key string) {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	h.del(h.bufK)
}

// DelBytes deletes header with the given key.
func (h *RequestHeader) DelBytes(key []byte) {
	h.bufK = append(h.bufK[:0], key...)
	normalizeHeaderKey(h.bufK, h.disableNormalizing)
	h.del(h.bufK)
}

func (h *RequestHeader) del(key []byte) {
	if len(key) > 0 && !h.isLocalTrailerKey(key) {
		switch key[0] | 0x20 {
		case 'h':
			if caseInsensitiveCompare(key, strHost) {
				h.host = h.host[:0]
			}
		case 'c':
			switch {
			case caseInsensitiveCompare(key, strContentType):
				h.contentType = h.contentType[:0]
			case caseInsensitiveCompare(key, strCookie):
				h.h = delAllArgsCaseInsensitive(h.h, strCookie)
				h.cookies = h.cookies[:0]
				h.cookiesParsed = false
			case caseInsensitiveCompare(key, strContentLength):
				h.contentLength = 0
				h.contentLengthBytes = h.contentLengthBytes[:0]
			case caseInsensitiveCompare(key, strConnection):
				h.connectionClose = false
				h.h = delAllArgsCaseInsensitive(h.h, strConnection)
			}
		case 'u':
			if caseInsensitiveCompare(key, strUserAgent) {
				h.userAgent = h.userAgent[:0]
				h.userAgentSet = false
			}
		case 't':
			if caseInsensitiveCompare(key, strTrailer) {
				if d := h.dedicatedUserAgent(); d.value != nil {
					h.restoreTrailer(d)
				}
				h.unannounceTrailers()
			}
		}
	}
	h.h = delAllArgs(h.h, b2s(key))
	h.trailerH = delAllArgs(h.trailerH, b2s(key))
}

// setDateField keeps one Date field, named as key spells it. A header has
// one Date whatever the case of its name, which only tells fields apart when
// names aren't normalized.
func (h *ResponseHeader) setDateField(key, value []byte) {
	n, found := 0, false
	for i := range h.h {
		if caseInsensitiveCompare(h.h[i].key, strDate) {
			if found {
				continue
			}
			found = true
			kv := &h.h[i]
			kv.key = append(kv.key[:0], key...)
			kv.value = append(kv.value[:0], value...)
			kv.noValue = false
		}
		if n != i {
			h.h[n], h.h[i] = h.h[i], h.h[n]
		}
		n++
	}
	h.h = h.h[:n]
	if !found {
		h.h = appendArgBytes(h.h, key, value, argsHasValue)
	}
}

// delTrailer withdraws every trailer announcement: the values of the trailer
// section return to the header section.
func (h *ResponseHeader) delTrailer() {
	h.upfrontServer()
	h.restoreTrailer(h.dedicatedServer())
	var key [len(HeaderDate)]byte
	date, returns := h.returningDate(nil, true, key[:0])
	h.unannounceTrailers()
	if returns {
		h.setReturnedDate(date)
	}
}

// setReturnedDate keeps one Date field once the values of the trailer section
// are back in the header section, see returningDate: the first field that
// spells Date keeps its place, as setDateField has it, and is named as key
// spells it, with the value of the last field under that name. That one is
// the Date that returns: what comes back is put behind what the section
// holds, in the order of the trailer section for a name. The value changes
// fields, it isn't copied.
func (h *ResponseHeader) setReturnedDate(key []byte) {
	first, last := -1, -1
	for i := range h.h {
		if !caseInsensitiveCompare(h.h[i].key, strDate) {
			continue
		}
		if first < 0 {
			first = i
		}
		if bytes.Equal(h.h[i].key, key) {
			last = i
		}
	}
	if last < 0 {
		return
	}
	kv := &h.h[first]
	if first != last {
		kv.key = append(kv.key[:0], key...)
		kv.value, h.h[last].value = h.h[last].value, kv.value
	}
	kv.noValue = false
	n := first + 1
	for i := n; i < len(h.h); i++ {
		if caseInsensitiveCompare(h.h[i].key, strDate) {
			continue
		}
		if n != i {
			h.h[n], h.h[i] = h.h[i], h.h[n]
		}
		n++
	}
	h.h = h.h[:n]
}

// returningDate finds the Date that returns from the trailer section to the
// header section when trailer announcements are withdrawn: all of them, or
// the ones that trailer, the Trailer value that replaces them, no longer
// names. Values come back as Add would have put them into the header
// section, and Add replaces the Date, so the Date that returns is the last
// one the trailer section holds under a name that goes, in the order the
// section holds them. That is the order they were added or set there in,
// see setTrailerDateLast, with one exception: a value that was in the header
// section and moves to the trailer section when its name is announced goes
// behind the ones that are there. Whoever withdraws the announcements sets
// the Date with setReturnedDate once the values are back, whichever order they
// came back in.
//
// The field's name is appended to key, since the trailer section is rewritten
// before the Date is set: its value is found where that puts it, see
// setReturnedDate. returns is false if no Date comes back, which is known
// without a look at the header section.
func (h *ResponseHeader) returningDate(trailer []byte, all bool, key []byte) (date []byte, returns bool) {
	// Nothing is looked at unless a name that spells Date is announced, and
	// the values only if one of those goes. The list is read once, however
	// many values the section holds.
	announced := false
	for _, name := range h.trailer {
		if caseInsensitiveCompare(name, strDate) {
			announced = true
			break
		}
	}
	if !announced {
		return nil, false
	}
	var kept dateSpellings
	if !all {
		kept = h.trailerListDates(trailer)
	}
	goes := false
	for _, name := range h.trailer {
		if caseInsensitiveCompare(name, strDate) && !kept.has(name) {
			goes = true
			break
		}
	}
	if !goes {
		return nil, false
	}
	for i := len(h.trailerH) - 1; i >= 0; i-- {
		kv := &h.trailerH[i]
		if kv.receivedTrailer || !caseInsensitiveCompare(kv.key, strDate) {
			continue
		}
		if kept.has(kv.key) {
			// Still announced: the value stays where it is.
			continue
		}
		return append(key, kv.key...), true
	}
	return nil, false
}

func (h *RequestHeader) delBytesCaseInsensitive(key []byte) {
	h.h = delAllArgsCaseInsensitive(h.h, key)
	h.trailerH = delAllArgsCaseInsensitive(h.trailerH, key)
}

// Set and Add keep the original spelling of a valid length and leave the
// previous value alone when the new length is invalid. Unlike wire parsing,
// they can use ParseUint directly without formatting a discarded error.
func (h *header) setContentLengthBytes(value []byte) {
	if n, err := ParseUint(value); err == nil {
		h.contentLength = n
		h.contentLengthBytes = append(h.contentLengthBytes[:0], value...)
	}
}

// A lone close is represented by the flag. A list containing close also
// needs the original field to retain the other connection options.
func (h *header) setConnection(key, value []byte) {
	if hasHeaderValue(value, strClose) {
		h.connectionClose = true
		if !hasOtherHeaderValue(value, strClose) {
			h.h = delAllArgsCaseInsensitive(h.h, strConnection)
			return
		}
	} else {
		h.ResetConnectionClose()
	}
	// Both callers already ruled out a local trailer.
	h.h = setArgBytesCaseInsensitive(h.h, key, value)
}

// setSpecialHeader handles special headers and returns true when the header
// is processed. add selects extend-vs-replace for set-typed headers (Trailer).
func (h *ResponseHeader) setSpecialHeader(key, value []byte, add bool) bool {
	// The trailer section holds plain values: an announced Server gathers
	// every value added and Date is kept.
	if len(key) == 0 || h.isLocalTrailerKey(key) {
		return false
	}

	switch key[0] | 0x20 {
	case 'c':
		switch {
		case caseInsensitiveCompare(strContentType, key):
			h.SetContentTypeBytes(value)
			return true
		case caseInsensitiveCompare(strContentLength, key):
			h.setContentLengthBytes(value)
			return true
		case caseInsensitiveCompare(strContentEncoding, key):
			h.SetContentEncodingBytes(value)
			return true
		case caseInsensitiveCompare(strConnection, key):
			h.setConnection(key, value)
			return true
		}
	case 's':
		if caseInsensitiveCompare(strServer, key) {
			h.SetServerBytes(value)
			return true
		} else if caseInsensitiveCompare(strSetCookie, key) {
			var kv *argsKV
			h.cookies, kv = allocArg(h.cookies)
			kv.key = getCookieKey(kv.key, value)
			kv.value = append(kv.value[:0], value...)
			return true
		}
	case 't':
		if caseInsensitiveCompare(strTransferEncoding, key) {
			// Transfer-Encoding is managed automatically.
			return true
		} else if caseInsensitiveCompare(strTrailer, key) {
			// Adding to Trailer extends the announced set; Set replaces it.
			if add {
				_ = h.AddTrailerBytes(value)
			} else {
				_ = h.SetTrailerBytes(value)
			}
			return true
		}
	case 'd':
		if caseInsensitiveCompare(strDate, key) {
			// Kept as a field, as a parsed response holds it; on the wire the
			// default Date replaces it unless NoDefaultDate.
			h.setDateField(key, value)
			return true
		}
	}

	return false
}

// setNonSpecial directly put into map i.e. not a basic header.
func (h *header) setNonSpecial(key, value []byte) {
	if h.isLocalTrailerKey(key) {
		h.trailerH = setArgBytes(h.trailerH, key, value, argsHasValue)
		return
	}
	h.h = setArgBytes(h.h, key, value, argsHasValue)
}

// appendNonSpecial appends a header value; a value under an announced
// trailer key belongs to the trailer section.
func (h *header) appendNonSpecial(key, value []byte) {
	if h.isLocalTrailerKey(key) {
		h.trailerH = appendArgBytes(h.trailerH, key, value, argsHasValue)
		return
	}
	h.h = appendArgBytes(h.h, key, value, argsHasValue)
}

func (h *header) isTrailerKey(key []byte) bool {
	for _, t := range h.trailer {
		if bytes.Equal(t, key) {
			return true
		}
	}
	return false
}

// isLocalTrailerKey is isTrailerKey for the names announced here.
func (h *header) isLocalTrailerKey(key []byte) bool {
	for _, t := range h.trailer[:h.localTrailers] {
		if bytes.Equal(t, key) {
			return true
		}
	}
	return false
}

// setSpecialHeader handles special headers and returns true when the header
// is processed. add selects extend-vs-replace for set-typed headers (Trailer).
func (h *RequestHeader) setSpecialHeader(key, value []byte, add bool) bool {
	// The trailer section holds plain values: an announced User-Agent
	// gathers every value added.
	if len(key) == 0 || h.disableSpecialHeader || h.isLocalTrailerKey(key) {
		if caseInsensitiveCompare(strCookie, key) {
			// The caller changes the fields.
			h.cookiesParsed = false
			if len(h.cookies) == 0 {
				h.cookiesCollected = false
			}
		}
		return false
	}

	switch key[0] | 0x20 {
	case 'c':
		switch {
		case caseInsensitiveCompare(strContentType, key):
			h.SetContentTypeBytes(value)
			return true
		case caseInsensitiveCompare(strContentLength, key):
			h.setContentLengthBytes(value)
			return true
		case caseInsensitiveCompare(strConnection, key):
			h.setConnection(key, value)
			return true
		case caseInsensitiveCompare(strCookie, key):
			h.collectCookies()
			h.cookies = parseRequestCookies(h.cookies, value)
			return true
		}
	case 't':
		if caseInsensitiveCompare(strTransferEncoding, key) {
			// Transfer-Encoding is managed automatically.
			return true
		} else if caseInsensitiveCompare(strTrailer, key) {
			// Adding to Trailer extends the announced set; Set replaces it.
			if add {
				_ = h.AddTrailerBytes(value)
			} else {
				_ = h.SetTrailerBytes(value)
			}
			return true
		}
	case 'h':
		if caseInsensitiveCompare(strHost, key) {
			h.SetHostBytes(value)
			return true
		}
	case 'u':
		if caseInsensitiveCompare(strUserAgent, key) {
			h.SetUserAgentBytes(value)
			return true
		}
	}

	return false
}

// Add adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use Set for setting a single header for the given key.
//
// the Content-Type, Content-Length, Connection, Server, Transfer-Encoding
// and Date headers can only be set once and will overwrite the previous value,
// while Set-Cookie will not clear previous cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked response body.
func (h *ResponseHeader) Add(key, value string) {
	h.AddBytesKV(s2b(key), s2b(value))
}

// AddBytesK adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use SetBytesK for setting a single header for the given key.
//
// the Content-Type, Content-Length, Connection, Server, Transfer-Encoding
// and Date headers can only be set once and will overwrite the previous value,
// while Set-Cookie will not clear previous cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked response body.
func (h *ResponseHeader) AddBytesK(key []byte, value string) {
	h.AddBytesKV(key, s2b(value))
}

// AddBytesV adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use SetBytesV for setting a single header for the given key.
//
// the Content-Type, Content-Length, Connection, Server, Transfer-Encoding
// and Date headers can only be set once and will overwrite the previous value,
// while Set-Cookie will not clear previous cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked response body.
func (h *ResponseHeader) AddBytesV(key string, value []byte) {
	h.AddBytesKV(s2b(key), value)
}

// AddBytesKV adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use SetBytesKV for setting a single header for the given key.
//
// the Content-Type, Content-Length, Connection, Server, Transfer-Encoding
// and Date headers can only be set once and will overwrite the previous value,
// while the Set-Cookie header will not clear previous cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked response body.
func (h *ResponseHeader) AddBytesKV(key, value []byte) {
	h.bufK, h.bufV = initHeaderKV(h.bufK, h.bufV, b2s(key), b2s(value), h.disableNormalizing)
	if h.setSpecialHeader(h.bufK, h.bufV, true) {
		return
	}

	h.appendNonSpecial(h.bufK, h.bufV)
}

// Set sets the given 'key: value' header.
//
// Please note that the Set-Cookie header will not clear previous cookies,
// use SetCookie instead to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked response body.
//
// Use Add for setting multiple header values under the same key.
func (h *ResponseHeader) Set(key, value string) {
	h.SetBytesV(key, s2b(value))
}

// SetBytesK sets the given 'key: value' header.
//
// Please note that the Set-Cookie header will not clear previous cookies,
// use SetCookie instead to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked response body.
//
// Use AddBytesK for setting multiple header values under the same key.
func (h *ResponseHeader) SetBytesK(key []byte, value string) {
	// The key is copied before the value is: it may be a part of what Header
	// returned, which is the buffer the value goes into.
	h.SetBytesKV(key, s2b(value))
}

// SetBytesV sets the given 'key: value' header.
//
// Please note that the Set-Cookie header will not clear previous cookies,
// use SetCookie instead to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked response body.
//
// Use AddBytesV for setting multiple header values under the same key.
func (h *ResponseHeader) SetBytesV(key string, value []byte) {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	h.setCanonical(h.bufK, value)
}

// SetBytesKV sets the given 'key: value' header.
//
// Please note that the Set-Cookie header will not clear previous cookies,
// use SetCookie instead to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked response body.
//
// Use AddBytesKV for setting multiple header values under the same key.
func (h *ResponseHeader) SetBytesKV(key, value []byte) {
	h.bufK = append(h.bufK[:0], key...)
	normalizeHeaderKey(h.bufK, h.disableNormalizing)
	h.setCanonical(h.bufK, value)
}

// SetCanonical sets the given 'key: value' header assuming that
// key is in canonical form. A key holding bytes that are invalid in a header
// name is sanitized like in Set.
//
// Please note that the Set-Cookie header will not clear previous cookies,
// use SetCookie instead to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked response body.
func (h *ResponseHeader) SetCanonical(key, value []byte) {
	// Sanitize our own copy before setCanonical writes the value to bufV.
	var buf [setterStackCopySize]byte
	key = h.copySetterArg(key, &buf)
	normalizeHeaderKey(key, true)
	h.setCanonical(key, value)
}

func (h *ResponseHeader) setCanonical(key, value []byte) {
	h.bufV = initHeaderValueBytes(h.bufV, value)
	if h.setSpecialHeader(key, h.bufV, false) {
		return
	}
	h.setNonSpecial(key, h.bufV)
	if caseInsensitiveCompare(key, strDate) {
		h.setTrailerDateLast(key)
	}
}

// setTrailerDateLast moves the Date of the trailer section that was set
// under key behind the ones under its other spellings, which names that
// weren't normalized have: a value that is set takes the place of the first
// one under its name, and the Date that returns to the header section is the
// last one of the section, which is to be the one that was set last.
func (h *ResponseHeader) setTrailerDateLast(key []byte) {
	at, last := -1, -1
	for i := range h.trailerH {
		kv := &h.trailerH[i]
		if kv.receivedTrailer || !caseInsensitiveCompare(kv.key, strDate) {
			continue
		}
		if at < 0 && bytes.Equal(kv.key, key) {
			at = i
		}
		last = i
	}
	if at < 0 || at == last {
		return
	}
	kv := h.trailerH[at]
	copy(h.trailerH[at:last], h.trailerH[at+1:last+1])
	h.trailerH[last] = kv
}

// SetCookie replaces the first response cookie with the given name or appends
// the cookie if none matches. Later cookies with the same name are preserved.
//
// It is safe re-using the cookie after the function returns.
func (h *ResponseHeader) SetCookie(cookie *Cookie) {
	h.bufK = initHeaderValueBytes(h.bufK, cookie.Key())
	h.bufV = initHeaderValueBytes(h.bufV, cookie.Cookie())
	for i := range h.cookies {
		kv := &h.cookies[i]
		if bytes.Equal(kv.key, h.bufK) {
			kv.value = append(kv.value[:0], h.bufV...)
			return
		}
	}
	h.cookies = appendArgBytes(h.cookies, h.bufK, h.bufV, argsHasValue)
}

// SetCookie sets 'key: value' cookies.
func (h *RequestHeader) SetCookie(key, value string) {
	h.collectCookies()
	// ';' separates cookies in a Cookie header, so strip it like Cookie does.
	h.bufK = removeSemicolons(initHeaderValueString(h.bufK, key))
	h.bufV = removeSemicolons(initHeaderValueString(h.bufV, value))
	h.cookies = setArgBytes(h.cookies, h.bufK, h.bufV, argsHasValue)
}

// SetCookieBytesK sets 'key: value' cookies.
func (h *RequestHeader) SetCookieBytesK(key []byte, value string) {
	h.SetCookie(b2s(key), value)
}

// SetCookieBytesKV sets 'key: value' cookies.
func (h *RequestHeader) SetCookieBytesKV(key, value []byte) {
	h.SetCookie(b2s(key), b2s(value))
}

// DelClientCookie instructs the client to remove the given cookie.
// This doesn't work for a cookie with specific domain or path,
// you should delete it manually like:
//
//	c := AcquireCookie()
//	c.SetKey(key)
//	c.SetDomain("example.com")
//	c.SetPath("/path")
//	c.SetExpire(CookieExpireDelete)
//	h.SetCookie(c)
//	ReleaseCookie(c)
//
// Use DelCookie if you want just removing the cookie from response header.
func (h *ResponseHeader) DelClientCookie(key string) {
	h.DelCookie(key)

	c := AcquireCookie()
	c.SetKey(key)
	c.SetExpire(CookieExpireDelete)
	h.SetCookie(c)
	ReleaseCookie(c)
}

// DelClientCookieBytes instructs the client to remove the given cookie.
// This doesn't work for a cookie with specific domain or path,
// you should delete it manually like:
//
//	c := AcquireCookie()
//	c.SetKey(key)
//	c.SetDomain("example.com")
//	c.SetPath("/path")
//	c.SetExpire(CookieExpireDelete)
//	h.SetCookie(c)
//	ReleaseCookie(c)
//
// Use DelCookieBytes if you want just removing the cookie from response header.
func (h *ResponseHeader) DelClientCookieBytes(key []byte) {
	h.DelClientCookie(b2s(key))
}

// DelCookie removes cookie under the given key from response header.
//
// Note that DelCookie doesn't remove the cookie from the client.
// Use DelClientCookie instead.
func (h *ResponseHeader) DelCookie(key string) {
	h.cookies = delAllArgs(h.cookies, key)
}

// DelCookieBytes removes cookie under the given key from response header.
//
// Note that DelCookieBytes doesn't remove the cookie from the client.
// Use DelClientCookieBytes instead.
func (h *ResponseHeader) DelCookieBytes(key []byte) {
	h.DelCookie(b2s(key))
}

// DelCookie removes cookie under the given key.
func (h *RequestHeader) DelCookie(key string) {
	h.collectCookies()
	h.cookies = delAllArgs(h.cookies, key)
}

// DelCookieBytes removes cookie under the given key.
func (h *RequestHeader) DelCookieBytes(key []byte) {
	h.DelCookie(b2s(key))
}

// DelAllCookies removes all the cookies from response headers.
func (h *ResponseHeader) DelAllCookies() {
	h.cookies = h.cookies[:0]
}

// DelAllCookies removes all the cookies from request headers.
func (h *RequestHeader) DelAllCookies() {
	h.collectCookies()
	h.cookies = h.cookies[:0]
}

// Add adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use Set for setting a single header for the given key.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked request body.
func (h *RequestHeader) Add(key, value string) {
	h.AddBytesKV(s2b(key), s2b(value))
}

// AddBytesK adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use SetBytesK for setting a single header for the given key.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked request body.
func (h *RequestHeader) AddBytesK(key []byte, value string) {
	h.AddBytesKV(key, s2b(value))
}

// AddBytesV adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use SetBytesV for setting a single header for the given key.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked request body.
func (h *RequestHeader) AddBytesV(key string, value []byte) {
	h.AddBytesKV(s2b(key), value)
}

// AddBytesKV adds the given 'key: value' header.
//
// Multiple headers with the same key may be added with this function.
// Use SetBytesKV for setting a single header for the given key.
//
// the Content-Type, Content-Length, Connection, Transfer-Encoding,
// Host and User-Agent headers can only be set once and will overwrite
// the previous value, while the Cookie header will not clear previous cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see AddTrailer for more details),
// it will be sent after the chunked request body.
func (h *RequestHeader) AddBytesKV(key, value []byte) {
	h.bufK, h.bufV = initHeaderKV(h.bufK, h.bufV, b2s(key), b2s(value), h.disableNormalizing)
	if h.setSpecialHeader(h.bufK, h.bufV, true) {
		return
	}

	h.appendNonSpecial(h.bufK, h.bufV)
}

// Set sets the given 'key: value' header.
//
// Please note that the Cookie header will not clear previous cookies,
// delete cookies before calling in order to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked request body.
//
// Use Add for setting multiple header values under the same key.
func (h *RequestHeader) Set(key, value string) {
	h.SetBytesV(key, s2b(value))
}

// SetBytesK sets the given 'key: value' header.
//
// Please note that the Cookie header will not clear previous cookies,
// delete cookies before calling in order to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked request body.
//
// Use AddBytesK for setting multiple header values under the same key.
func (h *RequestHeader) SetBytesK(key []byte, value string) {
	// The key is copied before the value is: it may be a part of what Header
	// returned, which is the buffer the value goes into.
	h.SetBytesKV(key, s2b(value))
}

// SetBytesV sets the given 'key: value' header.
//
// Please note that the Cookie header will not clear previous cookies,
// delete cookies before calling in order to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked request body.
//
// Use AddBytesV for setting multiple header values under the same key.
func (h *RequestHeader) SetBytesV(key string, value []byte) {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	h.setCanonical(h.bufK, value)
}

// SetBytesKV sets the given 'key: value' header.
//
// Please note that the Cookie header will not clear previous cookies,
// delete cookies before calling in order to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked request body.
//
// Use AddBytesKV for setting multiple header values under the same key.
func (h *RequestHeader) SetBytesKV(key, value []byte) {
	h.bufK = append(h.bufK[:0], key...)
	normalizeHeaderKey(h.bufK, h.disableNormalizing)
	h.setCanonical(h.bufK, value)
}

// SetCanonical sets the given 'key: value' header assuming that
// key is in canonical form. A key holding bytes that are invalid in a header
// name is sanitized like in Set.
//
// Please note that the Cookie header will not clear previous cookies,
// delete cookies before calling in order to reset cookies.
//
// If the header is set as a Trailer (forbidden trailers will not be set, see SetTrailer for more details),
// it will be sent after the chunked request body.
func (h *RequestHeader) SetCanonical(key, value []byte) {
	// Sanitize our own copy before setCanonical writes the value to bufV.
	var buf [setterStackCopySize]byte
	key = h.copySetterArg(key, &buf)
	normalizeHeaderKey(key, true)
	h.setCanonical(key, value)
}

func (h *RequestHeader) setCanonical(key, value []byte) {
	h.bufV = initHeaderValueBytes(h.bufV, value)
	if h.setSpecialHeader(key, h.bufV, false) {
		return
	}
	h.setNonSpecial(key, h.bufV)
}

// Peek returns header value for the given key.
//
// The returned value is valid until the response is released,
// either though ReleaseResponse or your request handler returning.
// Do not store references to the returned value. Make copies instead.
func (h *ResponseHeader) Peek(key string) []byte {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	return h.peek(h.bufK)
}

// PeekBytes returns header value for the given key.
//
// The returned value is valid until the response is released,
// either though ReleaseResponse or your request handler returning.
// Do not store references to returned value. Make copies instead.
func (h *ResponseHeader) PeekBytes(key []byte) []byte {
	h.bufK = append(h.bufK[:0], key...)
	normalizeHeaderKey(h.bufK, h.disableNormalizing)
	return h.peek(h.bufK)
}

// PeekCanonical returns header value for the given key without normalizing it.
// The key must match the canonical form used with SetCanonical.
//
// The returned value is valid until the response is released,
// either though ReleaseResponse or your request handler returning.
// Do not store references to the returned value. Make copies instead.
func (h *ResponseHeader) PeekCanonical(key []byte) []byte {
	return h.peek(key)
}

// Peek returns header value for the given key.
//
// Peek never returns received request trailers. Use PeekTrailer for those.
// If the header is absent, Peek still returns a locally set trailer value.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Do not store references to returned value. Make copies instead.
func (h *RequestHeader) Peek(key string) []byte {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	return h.peek(h.bufK)
}

// PeekBytes returns header value for the given key.
//
// Like Peek, it does not return received trailers.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Do not store references to returned value. Make copies instead.
func (h *RequestHeader) PeekBytes(key []byte) []byte {
	h.bufK = append(h.bufK[:0], key...)
	normalizeHeaderKey(h.bufK, h.disableNormalizing)
	return h.peek(h.bufK)
}

// PeekCanonical returns header value for the given key without normalizing it.
// The key must match the canonical form used with SetCanonical.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Do not store references to the returned value. Make copies instead.
func (h *RequestHeader) PeekCanonical(key []byte) []byte {
	return h.peek(key)
}

func (h *ResponseHeader) peek(key []byte) []byte {
	switch string(key) {
	case HeaderContentType:
		return h.ContentType()
	case HeaderContentEncoding:
		return h.ContentEncoding()
	case HeaderServer:
		return h.Server()
	case HeaderConnection:
		if v := peekArgBytes(h.h, key); len(v) > 0 {
			return v
		}
		if h.ConnectionClose() {
			return strClose
		}
		return nil
	case HeaderContentLength:
		return h.contentLengthBytes
	case HeaderSetCookie:
		return appendResponseCookieBytes(nil, h.cookies)
	case HeaderTrailer:
		return appendTrailerBytes(nil, h.trailer, strCommaSpace)
	default:
		return h.peekSections(key)
	}
}

func (h *RequestHeader) peek(key []byte) []byte {
	switch string(key) {
	case HeaderHost:
		return h.Host()
	case HeaderContentType:
		return h.ContentType()
	case HeaderUserAgent:
		return h.UserAgent()
	case HeaderConnection:
		if v := peekArgBytes(h.h, key); len(v) > 0 {
			return v
		}
		if h.ConnectionClose() {
			return strClose
		}
		return nil
	case HeaderContentLength:
		return h.contentLengthBytes
	case HeaderCookie:
		if h.cookiesCollected {
			return appendRequestCookieBytes(nil, h.cookies)
		}
		return peekArgBytes(h.h, key)
	case HeaderTrailer:
		return appendTrailerBytes(nil, h.trailer, strCommaSpace)
	default:
		return h.peekSections(key)
	}
}

// PeekAll returns all header value for the given key.
//
// Like Peek, it does not return received trailers; use PeekAllTrailer for
// them.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Any future calls to the Peek* will modify the returned value.
// Do not store references to returned value. Make copies instead.
func (h *RequestHeader) PeekAll(key string) [][]byte {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	return h.peekAll(h.bufK)
}

func (h *RequestHeader) peekAll(key []byte) [][]byte {
	h.mulHeader = h.mulHeader[:0]
	switch string(key) {
	case HeaderHost:
		if host := h.Host(); len(host) > 0 {
			h.mulHeader = append(h.mulHeader, host)
		}
	case HeaderContentType:
		if contentType := h.ContentType(); len(contentType) > 0 {
			h.mulHeader = append(h.mulHeader, contentType)
		}
	case HeaderUserAgent:
		if !h.disableSpecialHeader && len(h.userAgent) > 0 {
			h.mulHeader = append(h.mulHeader, h.userAgent)
		}
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.h, key)
		h.appendLocalTrailers(key)
	case HeaderConnection:
		origLen := len(h.mulHeader)
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.h, key)
		if h.ConnectionClose() && (len(h.mulHeader) == origLen || !hasConnectionValue(h.h, strClose)) {
			h.mulHeader = append(h.mulHeader, strClose)
		}
	case HeaderContentLength:
		if len(h.contentLengthBytes) > 0 {
			h.mulHeader = append(h.mulHeader, h.contentLengthBytes)
		}
	case HeaderCookie:
		if h.cookiesCollected {
			if len(h.cookies) > 0 {
				h.mulHeader = append(h.mulHeader, appendRequestCookieBytes(nil, h.cookies))
			}
		} else {
			h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.h, key)
		}
	case HeaderTrailer:
		if len(h.trailer) > 0 {
			h.mulHeader = append(h.mulHeader, appendTrailerBytes(nil, h.trailer, strCommaSpace))
		}
	default:
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.h, key)
		h.appendLocalTrailers(key)
	}
	return h.mulHeader
}

// PeekAll returns all header value for the given key.
//
// The returned value is valid until the request is released,
// either though ReleaseResponse or your request handler returning.
// Any future calls to the Peek* will modify the returned value.
// Do not store references to returned value. Make copies instead.
func (h *ResponseHeader) PeekAll(key string) [][]byte {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	return h.peekAll(h.bufK)
}

func (h *ResponseHeader) peekAll(key []byte) [][]byte {
	h.mulHeader = h.mulHeader[:0]
	switch string(key) {
	case HeaderContentType:
		if contentType := h.ContentType(); len(contentType) > 0 {
			h.mulHeader = append(h.mulHeader, contentType)
		}
	case HeaderContentEncoding:
		if contentEncoding := h.ContentEncoding(); len(contentEncoding) > 0 {
			h.mulHeader = append(h.mulHeader, contentEncoding)
		}
	case HeaderServer:
		if server := h.upfrontServer(); len(server) > 0 {
			h.mulHeader = append(h.mulHeader, server)
		}
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.h, key)
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.trailerH, key)
	case HeaderConnection:
		origLen := len(h.mulHeader)
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.h, key)
		if h.ConnectionClose() && (len(h.mulHeader) == origLen || !hasConnectionValue(h.h, strClose)) {
			h.mulHeader = append(h.mulHeader, strClose)
		}
	case HeaderContentLength:
		if len(h.contentLengthBytes) > 0 {
			h.mulHeader = append(h.mulHeader, h.contentLengthBytes)
		}
	case HeaderSetCookie:
		// One value per Set-Cookie line: joined, a cookie reads as an
		// attribute of the one before it.
		for i := range h.cookies {
			h.mulHeader = append(h.mulHeader, h.cookies[i].value)
		}
	case HeaderTrailer:
		if len(h.trailer) > 0 {
			h.mulHeader = append(h.mulHeader, appendTrailerBytes(nil, h.trailer, strCommaSpace))
		}
	default:
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.h, key)
		h.mulHeader = peekAllArgBytesToDst(h.mulHeader, h.trailerH, key)
	}
	return h.mulHeader
}

// headerLinks returns the values of the Link fields of the header section,
// in whichever case their names are spelled when names aren't normalized.
// PeekAll returns those of the trailer section with them: a response read
// from the wire can have a Link in both. A value that is empty, or nothing
// but space, is no link and isn't returned.
//
// The returned values are valid until the next call of a Peek method.
func (h *ResponseHeader) headerLinks() [][]byte {
	h.mulHeader = h.mulHeader[:0]
	for i := range h.h {
		if caseInsensitiveCompare(h.h[i].key, strLink) && len(bytes.Trim(h.h[i].value, " \t")) > 0 {
			h.mulHeader = append(h.mulHeader, h.h[i].value)
		}
	}
	return h.mulHeader
}

// PeekKeys return all header keys.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Any future calls to the Peek* will modify the returned value.
// Do not store references to returned value. Make copies instead.
func (h *RequestHeader) PeekKeys() [][]byte {
	h.mulHeader = h.mulHeader[:0]
	for key := range h.All() {
		h.mulHeader = append(h.mulHeader, key)
	}
	return h.mulHeader
}

// PeekKeys return all header keys.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Any future calls to the Peek* will modify the returned value.
// Do not store references to returned value. Make copies instead.
func (h *ResponseHeader) PeekKeys() [][]byte {
	h.mulHeader = h.mulHeader[:0]
	for key := range h.All() {
		h.mulHeader = append(h.mulHeader, key)
	}
	return h.mulHeader
}

// PeekTrailer returns the first trailer value for the given key.
//
// It only searches the trailer section, so an ordinary header with the same
// name is not returned. Received trailers are available after the chunked
// body has been read.
//
// The returned value is valid until the request or response is reused or
// released. Do not store references to it. Make copies instead.
func (h *header) PeekTrailer(key string) []byte {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	return peekArgBytes(h.trailerH, h.bufK)
}

// PeekAllTrailer returns all trailer values for the given key.
//
// Unlike PeekAll, it only searches the trailer section, so ordinary headers
// with the same name are not returned. Received trailers are available after
// the chunked body has been read.
//
// The returned values are valid until the request or response is reused or
// released. Future calls to Peek* may modify the returned slice.
// Do not store references to it. Make copies instead.
func (h *header) PeekAllTrailer(key string) [][]byte {
	h.bufK = getHeaderKeyBytes(h.bufK, key, h.disableNormalizing)
	h.mulHeader = peekAllArgBytesToDst(h.mulHeader[:0], h.trailerH, h.bufK)
	return h.mulHeader
}

// PeekTrailerKeys return all trailer keys.
//
// The returned value is valid until the request is released,
// either though ReleaseResponse or your request handler returning.
// Any future calls to the Peek* will modify the returned value.
// Do not store references to returned value. Make copies instead.
func (h *header) PeekTrailerKeys() [][]byte {
	return h.trailer
}

// Cookie returns cookie for the given key.
func (h *RequestHeader) Cookie(key string) []byte {
	h.parseCookies()
	return peekArgStr(h.cookies, key)
}

// CookieBytes returns cookie for the given key.
func (h *RequestHeader) CookieBytes(key []byte) []byte {
	h.parseCookies()
	return peekArgBytes(h.cookies, key)
}

// Cookie fills cookie for the given cookie.Key.
//
// Returns false if cookie with the given cookie.Key is missing.
func (h *ResponseHeader) Cookie(cookie *Cookie) bool {
	v := peekArgBytes(h.cookies, cookie.Key())
	if v == nil {
		return false
	}
	cookie.ParseBytes(v) //nolint:errcheck
	return true
}

// Read reads response header from r.
//
// io.EOF is returned if r is closed before reading the first header byte.
func (h *ResponseHeader) Read(r *bufio.Reader) error {
	n := 1
	var searched int
	for {
		err := h.tryRead(r, n, &searched)
		if err == nil {
			return nil
		}
		if err != ErrNeedMore {
			h.resetForRead()
			return err
		}
		n = r.Buffered() + 1
	}
}

func (h *ResponseHeader) tryRead(r *bufio.Reader, n int, searched *int) error {
	h.resetForRead()
	b, err := r.Peek(n)
	if len(b) == 0 {
		// Return ErrTimeout on any timeout.
		if x, ok := err.(interface{ Timeout() bool }); ok && x.Timeout() {
			return ErrTimeout
		}
		// treat all other errors on the first byte read as EOF
		if n == 1 || err == io.EOF {
			return io.EOF
		}

		// This is for go 1.6 bug. See https://github.com/golang/go/issues/14121 .
		if err == bufio.ErrBufferFull {
			if h.secureErrorLogMessage {
				return &ErrSmallBuffer{
					error: ErrReadingResponseHeaders,
				}
			}
			return &ErrSmallBuffer{
				error: fmt.Errorf("error when reading response headers: %w", ErrSmallReadBuffer),
			}
		}

		return fmt.Errorf("error when reading response headers: %w", err)
	}
	b = mustPeekBuffered(r)
	if n > 1 && !blockTerminated(b, searched) {
		// A retry reparses the whole block, so it waits for the terminator;
		// the status line is still checked as soon as it is complete, and an
		// empty block is complete at its CRLF.
		m, errParse := h.parseFirstLine(b)
		if errParse != nil {
			return headerError("response", err, errParse, b, h.secureErrorLogMessage)
		}
		if !emptyHeaderBlock(b[m:]) {
			return headerError("response", err, ErrNeedMore, b, h.secureErrorLogMessage)
		}
	}
	headersLen, errParse := h.parse(b)
	if errParse != nil {
		return headerError("response", err, errParse, b, h.secureErrorLogMessage)
	}
	mustDiscard(r, headersLen)
	return nil
}

// ReadTrailer reads request trailers from r. Use PeekTrailer or
// PeekAllTrailer to access the received values.
func (h *RequestHeader) ReadTrailer(r *bufio.Reader) error {
	start := len(h.trailerH)
	if err := h.readTrailer(r, true); err != nil {
		return err
	}
	for i := start; i < len(h.trailerH); i++ {
		h.trailerH[i].receivedTrailer = true
	}
	return nil
}

// ReadTrailer reads response trailer header from r.
//
// io.EOF is returned if r is closed before reading the first byte.
func (h *header) ReadTrailer(r *bufio.Reader) error {
	return h.readTrailer(r, false)
}

// readTrailer applies the termination rules of request header blocks to
// request trailers: accepting another end than a peer in front of the server
// does would let a client smuggle a request past it.
func (h *header) readTrailer(r *bufio.Reader, request bool) error {
	n := 1
	var searched int
	for {
		err := h.tryReadTrailer(r, n, &searched, request)
		if err == nil {
			return nil
		}
		if err != ErrNeedMore {
			return err
		}
		n = r.Buffered() + 1
	}
}

func (h *header) tryReadTrailer(r *bufio.Reader, n int, searched *int, request bool) error {
	b, err := r.Peek(n)
	if len(b) == 0 {
		// Return ErrTimeout on any timeout.
		if x, ok := err.(interface{ Timeout() bool }); ok && x.Timeout() {
			return ErrTimeout
		}

		if n == 1 || err == io.EOF {
			return io.EOF
		}

		// This is for go 1.6 bug. See https://github.com/golang/go/issues/14121 .
		if err == bufio.ErrBufferFull {
			if h.secureErrorLogMessage {
				return &ErrSmallBuffer{
					error: ErrReadingResponseTrailer,
				}
			}
			return &ErrSmallBuffer{
				error: fmt.Errorf("error when reading response trailer: %w", ErrSmallReadBuffer),
			}
		}

		return fmt.Errorf("error when reading response trailer: %w", err)
	}
	b = mustPeekBuffered(r)
	// A retry reparses the whole section, so it waits for the terminator
	// while more may still arrive. An empty section ends at its CRLF.
	if n > 1 && err == nil {
		if request {
			if requestHeaderBlockEnd(b, *searched) == 0 {
				*searched = len(b)
				return ErrNeedMore
			}
		} else if !emptyHeaderBlock(b) && !blockTerminated(b, searched) {
			return ErrNeedMore
		}
	}
	// The scanner finalizes fields as it goes, so a retry must not keep the
	// ones an incomplete parse already appended: it reparses from the start.
	committed, committedKeys := len(h.trailerH), len(h.trailer)
	headersLen, errParse := h.parseTrailer(b, request)
	if errParse != nil {
		h.trailerH, h.trailer = h.trailerH[:committed], h.trailer[:committedKeys]
		if err == io.EOF && errParse == ErrNeedMore {
			return err
		}
		return headerError("response", err, errParse, b, h.secureErrorLogMessage)
	}
	mustDiscard(r, headersLen)
	return nil
}

func headerError(typ string, err, errParse error, b []byte, secureErrorLogMessage bool) error {
	if errParse != ErrNeedMore {
		return headerErrorMsg(typ, errParse, b, secureErrorLogMessage)
	}
	if err == nil {
		return ErrNeedMore
	}

	// Buggy servers may leave trailing CRLFs after http body.
	// Treat this case as EOF.
	if isOnlyCRLF(b) {
		return io.EOF
	}

	if err != bufio.ErrBufferFull {
		return headerErrorMsg(typ, err, b, secureErrorLogMessage)
	}
	return &ErrSmallBuffer{
		error: headerErrorMsg(typ, ErrSmallReadBuffer, b, secureErrorLogMessage),
	}
}

func headerErrorMsg(typ string, err error, b []byte, secureErrorLogMessage bool) error {
	if secureErrorLogMessage {
		return fmt.Errorf("error when reading %s headers: %w: buffer size=%d", typ, err, len(b))
	}
	return fmt.Errorf("error when reading %s headers: %w: buffer size=%d, contents: %s", typ, err, len(b), bufferSnippet(b))
}

// Read reads request header from r.
//
// io.EOF is returned if r is closed before reading the first header byte.
func (h *RequestHeader) Read(r *bufio.Reader) error {
	return h.readLoop(r, true)
}

// readLoop reads request header from r optionally loops until it has enough data.
//
// io.EOF is returned if r is closed before reading the first header byte.
func (h *RequestHeader) readLoop(r *bufio.Reader, waitForMore bool) error {
	n := 1
	var searched int
	for {
		err := h.tryRead(r, n, &searched)
		if err == nil {
			return nil
		}
		if !waitForMore || err != ErrNeedMore {
			h.resetForRead()
			return err
		}
		n = r.Buffered() + 1
	}
}

func (h *RequestHeader) tryRead(r *bufio.Reader, n int, searched *int) error {
	h.resetForRead()
	if r.Buffered() >= n {
		headersLen, errParse := h.parse(mustPeekBuffered(r))
		if errParse != nil {
			return headerError("request", nil, errParse, mustPeekBuffered(r), h.secureErrorLogMessage)
		}
		if errValidate := h.validate(); errValidate != nil {
			return headerError("request", nil, errValidate, mustPeekBuffered(r), h.secureErrorLogMessage)
		}
		mustDiscard(r, headersLen)
		return nil
	}
	b, err := r.Peek(n)
	if len(b) == 0 {
		if err == io.EOF {
			return err
		}

		if err == nil {
			panic("bufio.Reader.Peek() returned nil, nil")
		}

		// This is for go 1.6 bug. See https://github.com/golang/go/issues/14121 .
		if err == bufio.ErrBufferFull {
			return &ErrSmallBuffer{
				error: fmt.Errorf("error when reading request headers: %w (n=%d, reader buffered=%d)", ErrSmallReadBuffer, n, r.Buffered()),
			}
		}

		// n == 1 on the first read for the request.
		if n == 1 {
			// We didn't read a single byte.
			return ErrNothingRead{error: err}
		}

		return fmt.Errorf("error when reading request headers: %w", err)
	}
	b = mustPeekBuffered(r)
	if n > 1 {
		// A retry reparses the whole block, so it waits for the terminator;
		// the request line is still checked as soon as it is complete.
		m, errParse := h.parseFirstLine(b)
		if errParse != nil {
			return headerError("request", err, errParse, b, h.secureErrorLogMessage)
		}
		block := b[m:]
		if requestHeaderBlockEnd(block, *searched) == 0 {
			*searched = len(block)
			return headerError("request", err, ErrNeedMore, b, h.secureErrorLogMessage)
		}
	}
	headersLen, errParse := h.parse(b)
	if errParse != nil {
		return headerError("request", err, errParse, b, h.secureErrorLogMessage)
	}
	if errValidate := h.validate(); errValidate != nil {
		return headerError("request", err, errValidate, b, h.secureErrorLogMessage)
	}
	mustDiscard(r, headersLen)
	return nil
}

func (h *RequestHeader) validate() error {
	// Host header is mandatory in HTTP/1.1 requests.
	if h.IsHTTP11() && len(h.Host()) == 0 {
		h.connectionClose = true
		return errRequestHostRequired
	}
	return nil
}

// prepareRequestHost rejects userinfo on the wire (RFC 9110 sections 4.2.4
// and 7.2) and adopts the absolute-form authority (RFC 9112 section 3.2.2).
func (h *RequestHeader) prepareRequestHost() error {
	host := h.Host()
	if bytes.IndexByte(host, '@') >= 0 {
		return ErrorInvalidURI
	}
	target := h.requestURI
	if len(host) > 0 && target[0] == '/' {
		return nil
	}
	absolute := target[0] != '/' && bytes.Contains(target, strColonSlashSlash)
	if !absolute {
		if h.IsConnect() && bytes.IndexByte(target, '@') >= 0 {
			return ErrorInvalidURI
		}
		if len(host) > 0 {
			return nil
		}
	}

	// With no Host (HTTP/1.0), URI.parse also looks for an authority in
	// the target, including network-path references.
	_, authority, _ := splitHostURI(nil, target)
	if bytes.IndexByte(authority, '@') >= 0 || (absolute && len(authority) == 0) {
		return ErrorInvalidURI
	}
	if absolute {
		// Preserve wire escaping, including IPv6 zone identifiers, so
		// the host remains parseable after a path rewrite.
		h.SetHostBytes(authority)
	}
	return nil
}

func bufferSnippet(b []byte) string {
	n := len(b)
	start := 200
	end := n - start
	if start >= end {
		start = n
		end = n
	}
	bStart, bEnd := b[:start], b[end:]
	if len(bEnd) == 0 {
		return fmt.Sprintf("%q", b)
	}
	return fmt.Sprintf("%q...%q", bStart, bEnd)
}

func isOnlyCRLF(b []byte) bool {
	for _, ch := range b {
		if ch != rChar && ch != nChar {
			return false
		}
	}
	return true
}

func updateServerDate() {
	refreshServerDate()
	go func() {
		for {
			time.Sleep(time.Second)
			refreshServerDate()
		}
	}()
}

var (
	serverDateLine atomic.Pointer[[]byte]
	serverSecond   atomic.Int64
	serverDateOnce sync.Once // serverDateOnce.Do(updateServerDate)
)

func refreshServerDate() {
	now := time.Now()
	line := serverDateLineFor(now)
	serverDateLine.Store(&line)
	serverSecond.Store(now.Unix())
}

// serverDateLineFor renders the Date header line for now.
func serverDateLineFor(now time.Time) []byte {
	b := AppendHTTPDate(nil, now)
	return appendHeaderLine(make([]byte, 0, len(strDate)+len(b)+4), strDate, b)
}

// coarseSecond returns the second refreshServerDate last saw, zero until the
// refresher has run once.
func coarseSecond() int64 {
	return serverSecond.Load()
}

// Write writes response header to w.
func (h *ResponseHeader) Write(w *bufio.Writer) error {
	_, err := w.Write(h.serialize(w))
	return err
}

// serialize returns the header bytes: built in the writer's buffer when it
// has room for the largest header so far, in bufV otherwise. A build that
// outgrows the writer's buffer becomes bufV, so the next one is built there.
func (h *ResponseHeader) serialize(w *bufio.Writer) []byte {
	if w.Available() < cap(h.bufV) {
		return h.Header()
	}
	buf := h.AppendBytes(w.AvailableBuffer())
	if cap(buf) != w.Available() {
		h.bufV = buf
	}
	return buf
}

// WriteTo writes response header to w.
//
// WriteTo implements io.WriterTo interface.
func (h *ResponseHeader) WriteTo(w io.Writer) (int64, error) {
	b := h.Header()
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	return int64(n), err
}

// Header returns response header representation.
//
// Headers that set as Trailer will not represent. Use TrailerHeader for trailers.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Do not store references to returned value. Make copies instead.
func (h *ResponseHeader) Header() []byte {
	h.bufV = h.AppendBytes(h.bufV[:0])
	return h.bufV
}

// allowsDateTrailer reports whether a Date may be written in the trailer
// section: not next to a Date in the header section, be that the default one,
// which replaces a Date that was set wherever it is, or with NoDefaultDate
// one that was set there. A response is written with one Date. It is asked
// before the header section is written, which is when that is decided: a
// body stream may set a Date later.
func (h *ResponseHeader) allowsDateTrailer() bool {
	return h.noDefaultDate && !h.hasDateField()
}

// hasDateField reports whether the header section has a Date field, under
// whichever spelling of its name.
func (h *ResponseHeader) hasDateField() bool {
	for i := range h.h {
		if caseInsensitiveCompare(h.h[i].key, strDate) {
			return true
		}
	}
	return false
}

// writeTrailer writes response trailer to w: all of the trailer section but
// its Dates, of which the last one is written if date says so, see
// allowsDateTrailer, and none otherwise.
func (h *ResponseHeader) writeTrailer(w *bufio.Writer, date bool) error {
	last := -1
	if date {
		last = h.lastTrailerDate()
	}
	h.bufV = h.bufV[:0]
	for i := range h.trailerH {
		kv := &h.trailerH[i]
		if i == last || !caseInsensitiveCompare(kv.key, strDate) {
			h.bufV = appendHeaderLine(h.bufV, kv.key, kv.value)
		}
	}
	h.bufV = append(h.bufV, '\r', '\n')
	_, err := w.Write(h.bufV)
	return err
}

// lastTrailerDate returns the index of the last Date in the trailer section,
// under whichever spelling of its name, or -1 without one. That is the one
// that was set last but for the cases SetTrailer documents, as it is of the
// Dates that return to the header section, see returningDate.
func (h *ResponseHeader) lastTrailerDate() int {
	for i := range slices.Backward(h.trailerH) {
		if caseInsensitiveCompare(h.trailerH[i].key, strDate) {
			return i
		}
	}
	return -1
}

// TrailerHeader returns the trailer section: one line per value received or
// set for each trailer key. A key without a value is not emitted.
//
// Trailers will only be received with chunked transfer.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Do not store references to returned value. Make copies instead.
func (h *header) TrailerHeader() []byte {
	h.bufV = h.bufV[:0]
	for i := range h.trailerH {
		h.bufV = appendHeaderLine(h.bufV, h.trailerH[i].key, h.trailerH[i].value)
	}
	h.bufV = append(h.bufV, '\r', '\n')
	return h.bufV
}

// String returns response header representation.
func (h *ResponseHeader) String() string {
	return string(h.Header())
}

// appendStatusLine appends the response status line to dst and returns
// the extended dst.
func (h *ResponseHeader) appendStatusLine(dst []byte) []byte {
	statusCode := h.StatusCode()
	if statusCode < 0 {
		statusCode = StatusOK
	}
	if len(h.protocol) == 0 && len(h.statusMessage) == 0 && statusCode < len(statusLines) {
		if line := statusLines[statusCode]; line != "" {
			return append(dst, line...)
		}
	}
	return formatStatusLine(dst, h.Protocol(), statusCode, h.StatusMessage())
}

// AppendBytes appends response header representation to dst and returns
// the extended dst.
func (h *ResponseHeader) AppendBytes(dst []byte) []byte {
	dst = h.appendStatusLine(dst[:0])

	if len(h.server) != 0 {
		dst = appendHeaderLine(dst, strServer, h.server)
	} else if len(h.serverDefaultLine) != 0 {
		dst = append(dst, h.serverDefaultLine...)
	}

	if !h.noDefaultDate {
		serverDateOnce.Do(updateServerDate)
		dst = append(dst, *serverDateLine.Load()...)
	}

	// Append Content-Type only for non-zero responses
	// or if it is explicitly set.
	// See https://github.com/valyala/fasthttp/issues/28 .
	// A status with no body gets no *default* Content-Type. An explicitly set
	// one is still emitted: a response without a body may still carry
	// representation metadata (RFC 9110 section 15.3.5). Parsing such a response
	// leaves contentLength at -2 ("identity"), which the non-zero test would
	// otherwise read as "has a body".
	if len(h.contentType) > 0 || (h.ContentLength() != 0 && !h.mustSkipBody()) {
		contentType := h.ContentType()
		if len(contentType) > 0 {
			dst = appendHeaderLine(dst, strContentType, contentType)
		}
	}
	contentEncoding := h.ContentEncoding()
	if len(contentEncoding) > 0 {
		dst = appendHeaderLine(dst, strContentEncoding, contentEncoding)
	}

	// RFC 9110 section 8.6 forbids Content-Length on a 1xx or 204 response.
	// Parsing keeps whatever the peer sent so the value stays observable, but
	// serializing it re-emits a Content-Length that announces a body the status
	// code does not allow. SetContentLength already refuses these statuses, so
	// serialization agrees.
	//
	// This is narrower than mustSkipContentLength, which also covers 304: there
	// Content-Length is allowed, because it describes the corresponding 200
	// response rather than a body of its own.
	if len(h.contentLengthBytes) > 0 && !h.mustSkipContentLengthOnWire() {
		dst = appendHeaderLine(dst, strContentLength, h.contentLengthBytes)
	}

	for i, n := 0, len(h.h); i < n; i++ {
		kv := &h.h[i]
		// RFC 9112 section 6.1 forbids Transfer-Encoding on 1xx and 204:
		// these statuses cannot carry a body, so they must not announce a
		// transfer coding such as chunked. A peer can still send the invalid
		// field, and parsing retains it so callers can inspect what arrived.
		// Suppress it only here, when producing the outgoing wire header;
		// deleting it from h.h would also change Peek/VisitAll and parsed state.
		//
		// The Content-Length wire guard has exactly the same status boundary,
		// so reuse it rather than mustSkipBody, which would also exclude 304.
		// Transfer-Encoding is permitted on a 304 to describe the coding that
		// would have applied to the corresponding 200 response, even though
		// the 304 itself has no body. Preserve that metadata (and normal 200s).
		// Compare case-insensitively for headers read with normalization off.
		if h.mustSkipContentLengthOnWire() && caseInsensitiveCompare(kv.key, strTransferEncoding) {
			continue
		}
		if h.noDefaultDate || !caseInsensitiveCompare(kv.key, strDate) {
			dst = appendHeaderLine(dst, kv.key, kv.value)
		}
	}

	if len(h.trailer) > 0 {
		dst = append(dst, strTrailer...)
		dst = append(dst, ':', ' ')
		dst = appendTrailerBytes(dst, h.trailer, strCommaSpace)
		dst = append(dst, '\r', '\n')
	}

	n := len(h.cookies)
	if n > 0 {
		for i := range n {
			kv := &h.cookies[i]
			dst = appendHeaderLine(dst, strSetCookie, kv.value)
		}
	}

	if h.ConnectionClose() && !hasConnectionValue(h.h, strClose) {
		dst = appendHeaderLine(dst, strConnection, strClose)
	}

	return append(dst, '\r', '\n')
}

// Write writes request header to w.
func (h *RequestHeader) Write(w *bufio.Writer) error {
	if w.Available() < cap(h.bufV) {
		_, err := w.Write(h.Header())
		return err
	}
	buf := h.AppendBytes(w.AvailableBuffer())
	if cap(buf) != w.Available() {
		h.bufV = buf
	}
	_, err := w.Write(buf)
	return err
}

// WriteTo writes request header to w.
//
// WriteTo implements io.WriterTo interface.
func (h *RequestHeader) WriteTo(w io.Writer) (int64, error) {
	b := h.Header()
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	return int64(n), err
}

// Header returns request header representation.
//
// Headers that set as Trailer will not represent. Use TrailerHeader for trailers.
//
// The returned value is valid until the request is released,
// either though ReleaseRequest or your request handler returning.
// Do not store references to returned value. Make copies instead.
func (h *RequestHeader) Header() []byte {
	h.bufV = h.AppendBytes(h.bufV[:0])
	return h.bufV
}

// writeTrailer writes request trailer to w.
func (h *RequestHeader) writeTrailer(w *bufio.Writer) error {
	_, err := w.Write(h.TrailerHeader())
	return err
}

// RawHeaders returns raw header key/value bytes.
//
// Depending on server configuration, header keys may be normalized to
// capital-case in place.
//
// This copy is set aside during parsing, so empty slice is returned for all
// cases where parsing did not happen. Similarly, request line is not stored
// during parsing and can not be returned.
//
// The slice is not safe to use after the handler returns.
func (h *RequestHeader) RawHeaders() []byte {
	return h.rawHeaders
}

// String returns request header representation.
func (h *RequestHeader) String() string {
	return string(h.Header())
}

// AppendBytes appends request header representation to dst and returns
// the extended dst.
func (h *RequestHeader) AppendBytes(dst []byte) []byte {
	dst = append(dst, h.Method()...)
	dst = append(dst, ' ')
	dst = append(dst, h.RequestURI()...)
	dst = append(dst, ' ')
	dst = append(dst, h.Protocol()...)
	dst = append(dst, '\r', '\n')

	if len(h.userAgent) > 0 && !h.disableSpecialHeader {
		dst = appendHeaderLine(dst, strUserAgent, h.userAgent)
	}

	host := h.Host()
	if len(host) > 0 && !h.disableSpecialHeader {
		if host[0] == '[' {
			dst = appendIPv6HostHeaderLine(dst, host)
		} else {
			dst = appendHeaderLine(dst, strHost, host)
		}
	}

	contentType := h.ContentType()
	if !h.noDefaultContentType && len(contentType) == 0 && h.ContentLength() > 0 {
		contentType = strDefaultContentType
	}
	if len(contentType) > 0 && !h.disableSpecialHeader {
		dst = appendHeaderLine(dst, strContentType, contentType)
	}
	if len(h.contentLengthBytes) > 0 && !h.disableSpecialHeader {
		dst = appendHeaderLine(dst, strContentLength, h.contentLengthBytes)
	}

	for i, n := 0, len(h.h); i < n; i++ {
		kv := &h.h[i]
		dst = appendHeaderLine(dst, kv.key, kv.value)
	}

	if len(h.trailer) > 0 {
		dst = append(dst, strTrailer...)
		dst = append(dst, ':', ' ')
		dst = appendTrailerBytes(dst, h.trailer, strCommaSpace)
		dst = append(dst, '\r', '\n')
	}

	// If cookies aren't collected, they are located in h.h, parsed or not.
	if h.cookiesCollected && len(h.cookies) > 0 && !h.disableSpecialHeader {
		dst = append(dst, strCookie...)
		dst = append(dst, ':', ' ')
		dst = appendRequestCookieBytes(dst, h.cookies)
		dst = append(dst, '\r', '\n')
	}

	if h.ConnectionClose() && !h.disableSpecialHeader && !hasConnectionValue(h.h, strClose) {
		dst = appendHeaderLine(dst, strConnection, strClose)
	}

	return append(dst, '\r', '\n')
}

func appendHeaderLine(dst, key, value []byte) []byte {
	dst = append(dst, key...)
	dst = append(dst, ':', ' ')
	dst = append(dst, value...)
	return append(dst, '\r', '\n')
}

// appendIPv6HostHeaderLine appends the Host header line for a host in
// brackets, leaving out the zone of the IPv6 literal: "[fe80::1%en0]:8080"
// is written as "[fe80::1]:8080". The zone names an interface of the sending
// host and must not be sent (RFC 9844 section 6); net/http leaves it out too.
// The header keeps it, so the request can still be sent again to the same
// address.
func appendIPv6HostHeaderLine(dst, host []byte) []byte {
	// The zone may hold an escaped ']', so the closing bracket is the last one.
	end := bytes.LastIndexByte(host, ']')
	zi := bytes.IndexByte(host, '%')
	if zi < 0 || zi > end {
		return appendHeaderLine(dst, strHost, host)
	}
	dst = append(dst, strHost...)
	dst = append(dst, ':', ' ')
	dst = append(dst, host[:zi]...)
	dst = append(dst, host[end:]...)
	return append(dst, '\r', '\n')
}

func (h *ResponseHeader) parse(buf []byte) (int, error) {
	m, err := h.parseFirstLine(buf)
	if err != nil {
		return 0, err
	}
	n, err := h.parseHeaders(buf[m:])
	if err != nil {
		return 0, err
	}
	return m + n, nil
}

func (h *RequestHeader) ignoreBody() bool {
	method := h.Method()
	return string(method) == MethodGet || string(method) == MethodHead
}

func (h *RequestHeader) parse(buf []byte) (int, error) {
	m, err := h.parseFirstLine(buf)
	if err != nil {
		return 0, err
	}

	b := buf[m:]
	h.rawHeaders = h.rawHeaders[:0]
	n, saved, err := h.parseHeaders(b)
	if err != nil {
		return 0, err
	}
	if n > 2 {
		// Everything the fold path secured plus the untouched tail is the
		// exact wire block.
		h.rawHeaders = append(h.rawHeaders, b[saved:n]...)
	} else {
		h.rawHeaders = h.rawHeaders[:0]
	}
	return m + n, nil
}

func (h *header) parseTrailer(src []byte, request bool) (int, error) {
	var s headerScanner
	s.b = src
	s.request = request
	s.secure = h.secureErrorLogMessage
	var set trailerSet

	for s.next() {
		// Trim trailing whitespace before the colon to normalize headers
		// like "Content-Length :" to "Content-Length:".
		s.key = trimTrailingSpace(s.key)

		if len(s.key) == 0 {
			continue
		}
		// Key bytes were already validated by the scanner.
		disable := h.disableNormalizing || s.keyHasSpace
		// Forbidden by RFC 7230, section 4.1.2
		if isBadTrailer(s.key) {
			return 0, fmt.Errorf("forbidden trailer key %q", s.key)
		}
		if !s.valueValid {
			if h.secureErrorLogMessage {
				return 0, errInvalidTrailerValue
			}
			return 0, fmt.Errorf("%w %q", errInvalidTrailerValue, s.value)
		}
		h.trailerH = appendArgNormalized(h.trailerH, s.key, s.value, disable)
		// An unannounced field still arrived in the trailer section; the key
		// set reflects what was received.
		set.add(h, h.trailerH[len(h.trailerH)-1].key)
	}
	if s.err != nil {
		return 0, s.err
	}
	return s.r, nil
}

func isBadTrailer(key []byte) bool {
	if len(key) == 0 {
		return true
	}

	switch key[0] | 0x20 {
	case 'a':
		return caseInsensitiveCompare(key, strAuthorization)
	case 'c':
		// Security fix: Changed > to >= to properly block Content-Type header in trailers
		if len(key) >= len(HeaderContentType) && caseInsensitiveCompare(key[:8], strContentType[:8]) {
			// skip compare prefix 'Content-'
			return caseInsensitiveCompare(key[8:], strContentEncoding[8:]) ||
				caseInsensitiveCompare(key[8:], strContentLength[8:]) ||
				caseInsensitiveCompare(key[8:], strContentType[8:]) ||
				caseInsensitiveCompare(key[8:], strContentRange[8:])
		}
		return caseInsensitiveCompare(key, strConnection) ||
			// Security: Block Cookie header in trailers to prevent session hijacking
			caseInsensitiveCompare(key, strCookie)
	case 'e':
		return caseInsensitiveCompare(key, strExpect)
	case 'h':
		return caseInsensitiveCompare(key, strHost)
	case 'k':
		return caseInsensitiveCompare(key, strKeepAlive)
	case 'l':
		// Security: Block Location header in trailers to prevent redirect attacks
		return caseInsensitiveCompare(key, strLocation)
	case 'm':
		return caseInsensitiveCompare(key, strMaxForwards)
	case 'p':
		if len(key) >= len(HeaderProxyConnection) && caseInsensitiveCompare(key[:6], strProxyConnection[:6]) {
			// skip compare prefix 'Proxy-'
			return caseInsensitiveCompare(key[6:], strProxyConnection[6:]) ||
				caseInsensitiveCompare(key[6:], strProxyAuthenticate[6:]) ||
				caseInsensitiveCompare(key[6:], strProxyAuthorization[6:])
		}
	case 'r':
		return caseInsensitiveCompare(key, strRange)
	case 's':
		// Security: Block Set-Cookie header in trailers
		return caseInsensitiveCompare(key, strSetCookie)
	case 't':
		return caseInsensitiveCompare(key, strTE) ||
			caseInsensitiveCompare(key, strTrailer) ||
			caseInsensitiveCompare(key, strTransferEncoding)
	case 'w':
		return caseInsensitiveCompare(key, strWWWAuthenticate)
	case 'x':
		// Security: Block X-Forwarded-* and X-Real-IP headers to prevent IP spoofing
		return (len(key) >= 11 && caseInsensitiveCompare(key[:11], []byte("x-forwarded"))) ||
			(len(key) >= 9 && caseInsensitiveCompare(key[:9], []byte("x-real-ip")))
	}
	return false
}

func isHTTPVersion(proto []byte) bool {
	return len(proto) == len(strHTTP11) &&
		bytes.HasPrefix(proto, strHTTP11[:5]) &&
		proto[6] == '.' &&
		proto[5] >= '0' && proto[5] <= '9' &&
		proto[7] >= '0' && proto[7] <= '9'
}

func (h *ResponseHeader) parseFirstLine(buf []byte) (int, error) {
	bNext := buf
	var b []byte
	var err error
	for len(b) == 0 {
		if b, bNext, err = nextLine(bNext); err != nil {
			return 0, err
		}
	}

	// parse protocol
	n := bytes.IndexByte(b, ' ')
	if n < 0 {
		if h.secureErrorLogMessage {
			return 0, ErrResponseFirstLineMissingSpace
		}
		return 0, fmt.Errorf("cannot find whitespace in the first line of response %q", buf)
	}
	protoStr := b[:n]
	b = b[n+1:]
	for len(b) > 0 && b[0] == ' ' {
		b = b[1:]
	}

	// parse status code
	statusCode := b
	statusMessage := []byte(nil)
	if n = bytes.IndexByte(b, ' '); n >= 0 {
		statusCode = b[:n]
		statusMessage = b[n+1:]
	}
	if len(statusCode) != 3 {
		if h.secureErrorLogMessage {
			return 0, ErrUnexpectedStatusCodeChar
		}
		return 0, fmt.Errorf("invalid response status code %q: response %q", statusCode, buf)
	}
	h.statusCode, n, err = parseUintBuf(statusCode)
	if err != nil || n != 3 {
		if h.secureErrorLogMessage {
			return 0, ErrUnexpectedStatusCodeChar
		}
		return 0, fmt.Errorf("invalid response status code %q: response %q", statusCode, buf)
	}
	if !isHTTPVersion(protoStr) {
		if h.secureErrorLogMessage {
			return 0, errUnsupportedHTTPVersion
		}
		return 0, fmt.Errorf("unsupported http version %q in %q", protoStr, buf)
	}
	h.noHTTP11 = !bytes.Equal(protoStr, strHTTP11)
	h.protocol = append(h.protocol[:0], protoStr...)
	if len(statusMessage) > 0 {
		h.SetStatusMessage(statusMessage)
	}

	return len(buf) - len(bNext), nil
}

func isValidMethod(method []byte) bool {
	for _, ch := range method {
		if validMethodValueByteTable[ch] == 0 {
			return false
		}
	}
	return true
}

func (h *RequestHeader) parseFirstLine(buf []byte) (int, error) {
	bNext := buf
	var b []byte
	var err error
	for len(b) == 0 {
		if b, bNext, err = nextLine(bNext); err != nil {
			return 0, err
		}
	}

	// parse method; common methods skip the byte-wise validation
	var n int
	switch {
	case len(b) > 4 && string(b[:4]) == "GET ":
		n = 3
	case len(b) > 5 && string(b[:5]) == "POST ":
		n = 4
	case len(b) > 5 && string(b[:5]) == "HEAD ":
		n = 4
	default:
		n = bytes.IndexByte(b, ' ')
		if n <= 0 {
			if h.secureErrorLogMessage {
				return 0, ErrMissingRequestMethod
			}
			return 0, fmt.Errorf("cannot find http request method in %q", buf)
		}
		if !isValidMethod(b[:n]) {
			// The method is not a token (RFC 9112, section 3), which is a 400. A
			// method that is a token reaches the Handler, whether the application
			// knows it or not, and the Handler decides whether to answer 501 (Not
			// Implemented, RFC 9110, section 9.1).
			if h.secureErrorLogMessage {
				return 0, ErrUnsupportedRequestMethod
			}
			return 0, classifiedErrorf(ErrUnsupportedRequestMethod, "unsupported http request method %q in %q", b[:n], buf)
		}
	}
	h.method = append(h.method[:0], b[:n]...)

	b = b[n+1:]
	n = bytes.IndexByte(b, ' ')
	if n < 0 {
		if h.secureErrorLogMessage {
			return 0, ErrRequestFirstLineMissingSpace
		}
		return 0, fmt.Errorf("cannot find whitespace in the first line of request %q", buf)
	}

	protoStr := b[n+1:]
	http11 := bytes.Equal(protoStr, strHTTP11)

	if !http11 && !isHTTPVersion(protoStr) {
		if h.secureErrorLogMessage {
			return 0, errUnsupportedHTTPVersion
		}
		return 0, fmt.Errorf("unsupported http version %q in %q", protoStr, buf)
	}

	if n == 0 {
		if h.secureErrorLogMessage {
			return 0, ErrEmptyRequestURI
		}
		return 0, fmt.Errorf("request uri cannot be empty in %q", buf)
	}

	if err := validateRequestURI(h.method, b[:n]); err != nil {
		if h.secureErrorLogMessage {
			// The validation error carries no request bytes; the URI can.
			return 0, err
		}
		return 0, fmt.Errorf("invalid request uri %q in %q: %w", b[:n], buf, err)
	}

	h.noHTTP11 = !http11
	h.protocol = append(h.protocol[:0], protoStr...)
	h.requestURI = append(h.requestURI[:0], b[:n]...)

	return len(buf) - len(bNext), nil
}

func validateRequestURI(method, requestURI []byte) error {
	// A request-target cannot contain a fragment (RFC 9112, section 3.2).
	if stringContainsCTLByte(requestURI) || bytes.IndexByte(requestURI, '#') >= 0 {
		return ErrorInvalidURI
	}
	// Asterisk-form request-target is only valid for server-wide OPTIONS requests (RFC 9112, section 3.2.4).
	if len(requestURI) == 1 && requestURI[0] == '*' {
		if bytes.Equal(method, strOptions) {
			return nil
		}
		return ErrorInvalidURI
	}
	if len(requestURI) > 0 && requestURI[0] == '/' {
		return nil
	}
	if before, _, ok := bytes.Cut(requestURI, strColonSlashSlash); ok {
		if !isValidScheme(before) {
			return ErrorInvalidURI
		}
		return nil
	}
	// net/http treats CONNECT request-targets without a leading slash as authority-form.
	if bytes.Equal(method, strConnect) {
		return nil
	}
	return ErrorInvalidURI
}

// headerFraming belongs to one header block. Even a request that stores
// special headers as ordinary fields must check for duplicate framing.
type headerFraming struct {
	request              bool
	raw                  bool // DisableSpecialHeader leaves the fields in h.h.
	contentLengthSeen    bool
	transferEncodingSeen bool
}

func (f *headerFraming) readContentLength(h *header, value []byte) error {
	if f.contentLengthSeen {
		h.connectionClose = true
		return ErrDuplicateContentLength
	}
	f.contentLengthSeen = true
	n, err := parseContentLength(value)
	if err != nil {
		h.contentLength = -2
		h.connectionClose = true
		return err
	}
	// Chunked takes precedence, but the length must still be valid.
	if !f.raw && h.contentLength != -1 {
		h.contentLength = n
		h.contentLengthBytes = append(h.contentLengthBytes[:0], value...)
	}
	return nil
}

func (f *headerFraming) readTransferEncoding(h *header, value []byte) error {
	if h.noHTTP11 {
		// Reject an HTTP/1.0 request with Transfer-Encoding. Ignore the
		// field on a response and close the connection in either case.
		// See https://www.rfc-editor.org/rfc/rfc9112#section-6.1
		h.connectionClose = true
		if f.request {
			return ErrUnsupportedTransferEncoding
		}
		return nil
	}
	if f.transferEncodingSeen {
		h.connectionClose = true
		if h.secureErrorLogMessage {
			return ErrUnsupportedTransferEncoding
		}
		return classifiedErrorf(ErrUnsupportedTransferEncoding, "too many transfer-encoding headers")
	}
	f.transferEncodingSeen = true
	if f.raw || (f.request && caseInsensitiveCompare(value, strIdentity)) {
		return nil
	}
	if !caseInsensitiveCompare(value, strChunked) {
		h.connectionClose = true
		if h.secureErrorLogMessage {
			return ErrUnsupportedTransferEncoding
		}
		return classifiedErrorf(ErrUnsupportedTransferEncoding, "unsupported transfer-encoding: %q", value)
	}
	h.contentLength = -1
	h.h = setArgBytes(h.h, strTransferEncoding, strChunked, argsHasValue)
	return nil
}

func (f *headerFraming) finish(h *header) {
	if h.contentLength < 0 {
		h.contentLengthBytes = h.contentLengthBytes[:0]
	}
	if f.contentLengthSeen && f.transferEncodingSeen {
		// Never reuse the connection after a message with both fields.
		// See https://www.rfc-editor.org/rfc/rfc9112#section-6.3
		h.connectionClose = true
	}
}

func (h *header) parseConnection(key, value []byte, disableNormalizing bool) {
	if hasHeaderValue(value, strClose) {
		h.connectionClose = true
		if !hasOtherHeaderValue(value, strClose) {
			return
		}
	}
	h.h = appendArgNormalized(h.h, key, value, disableNormalizing)
}

func (h *ResponseHeader) parseHeaders(buf []byte) (int, error) {
	// 'identity' content-length by default
	h.contentLength = -2

	var s headerScanner
	s.b = buf
	s.secure = h.secureErrorLogMessage
	var kv *argsKV
	var trailers trailerSet
	var framing headerFraming

	for s.next() {
		// Trim trailing whitespace before the colon to normalize headers
		// like "Content-Length :" to "Content-Length:".
		s.key = trimTrailingSpace(s.key)

		if len(s.key) == 0 {
			h.connectionClose = true
			return 0, fmt.Errorf("invalid header key %q", s.key)
		}

		// Key bytes were already validated by the scanner. A key containing
		// a space is tolerated, but must not be canonicalized and closes
		// the connection.
		disableNormalizing := h.disableNormalizing
		if s.keyHasSpace {
			h.connectionClose = true
			disableNormalizing = true
		}

		if !s.valueValid {
			h.connectionClose = true
			if h.secureErrorLogMessage {
				return 0, errInvalidHeaderValue
			}
			return 0, fmt.Errorf("%w %q", errInvalidHeaderValue, s.value)
		}

		switch s.key[0] | 0x20 {
		case 'c':
			if caseInsensitiveCompare(s.key, strContentType) {
				h.contentType = append(h.contentType[:0], s.value...)
				continue
			}
			if caseInsensitiveCompare(s.key, strContentEncoding) {
				h.contentEncoding = append(h.contentEncoding[:0], s.value...)
				continue
			}
			if caseInsensitiveCompare(s.key, strContentLength) {
				if err := framing.readContentLength(&h.header, s.value); err != nil {
					return 0, err
				}
				continue
			}
			if caseInsensitiveCompare(s.key, strConnection) {
				h.parseConnection(s.key, s.value, disableNormalizing)
				continue
			}
		case 's':
			if caseInsensitiveCompare(s.key, strServer) {
				h.server = append(h.server[:0], s.value...)
				h.serverSet = true
				continue
			}
			if caseInsensitiveCompare(s.key, strSetCookie) {
				h.cookies, kv = allocArg(h.cookies)
				kv.key = getCookieKey(kv.key, s.value)
				kv.value = append(kv.value[:0], s.value...)
				continue
			}
		case 't':
			if caseInsensitiveCompare(s.key, strTransferEncoding) {
				if err := framing.readTransferEncoding(&h.header, s.value); err != nil {
					return 0, err
				}
				continue
			}
			if caseInsensitiveCompare(s.key, strTrailer) {
				err := h.addParsedTrailers(s.value, &trailers)
				if err != nil {
					h.connectionClose = true
					return 0, err
				}
				continue
			}
		}
		h.h = appendArgNormalized(h.h, s.key, s.value, disableNormalizing)
	}

	if s.err != nil {
		h.connectionClose = true
		return 0, s.err
	}

	framing.finish(&h.header)
	if h.contentLength == -2 && !h.ConnectionUpgrade() && !h.mustSkipContentLength() {
		// According to modern HTTP/1.1 specifications (RFC 7230):
		// `identity` as a value for `Transfer-Encoding` was removed
		// in the errata to RFC 2616.
		// Therefore, we do not include `Transfer-Encoding: identity` in the header.
		// See: https://github.com/valyala/fasthttp/issues/1909
		h.connectionClose = true
	}
	if h.noHTTP11 && !h.connectionClose {
		// close connection for non-http/1.1 response unless 'Connection: keep-alive' is set.
		v := peekArgBytes(h.h, strConnection)
		h.connectionClose = !hasHeaderValue(v, strKeepAlive)
	}

	return s.r, nil
}

func (h *RequestHeader) parseHeaders(buf []byte) (headersLen, rawSaved int, err error) {
	h.contentLength = -2

	framing := headerFraming{request: true, raw: h.disableSpecialHeader}
	hostSeen := false
	contentTypeSeen := false

	var s headerScanner
	s.b = buf
	s.raw = &h.rawHeaders
	s.request = true
	s.secure = h.secureErrorLogMessage
	var trailers trailerSet

	for s.next() {
		key := s.key
		s.key = trimTrailingSpace(s.key)
		if len(s.key) != len(key) {
			h.connectionClose = true
			if h.secureErrorLogMessage {
				return 0, 0, errInvalidHeaderKey
			}
			return 0, 0, fmt.Errorf("%w %q", errInvalidHeaderKey, key)
		}

		if len(s.key) == 0 {
			h.connectionClose = true
			return 0, 0, fmt.Errorf("invalid header key %q", s.key)
		}

		if !s.valueValid {
			h.connectionClose = true
			if h.secureErrorLogMessage {
				return 0, 0, errInvalidHeaderValue
			}
			return 0, 0, fmt.Errorf("%w %q", errInvalidHeaderValue, s.value)
		}

		disableNormalizing := h.disableNormalizing || s.keyHasSpace
		switch s.key[0] | 0x20 {
		case 'c':
			if caseInsensitiveCompare(s.key, strContentLength) {
				if err := framing.readContentLength(&h.header, s.value); err != nil {
					return 0, 0, err
				}
				if !framing.raw {
					continue
				}
			}
		case 't':
			if caseInsensitiveCompare(s.key, strTransferEncoding) {
				if err := framing.readTransferEncoding(&h.header, s.value); err != nil {
					return 0, 0, err
				}
				if !framing.raw {
					continue
				}
			}
		}

		if framing.raw {
			h.h = appendArgNormalized(h.h, s.key, s.value, disableNormalizing)
			continue
		}

		switch s.key[0] | 0x20 {
		case 'h':
			if caseInsensitiveCompare(s.key, strHost) {
				if hostSeen {
					h.connectionClose = true
					return 0, 0, errors.New("too many host headers")
				}
				hostSeen = true
				h.host = append(h.host[:0], s.value...)
				continue
			}
		case 'u':
			if caseInsensitiveCompare(s.key, strUserAgent) {
				h.userAgent = append(h.userAgent[:0], s.value...)
				h.userAgentSet = true
				continue
			}
		case 'c':
			if caseInsensitiveCompare(s.key, strContentType) {
				if contentTypeSeen {
					if !bytes.Equal(h.contentType, s.value) {
						h.connectionClose = true
						return 0, 0, errors.New("conflicting content-type headers")
					}
					continue
				}
				contentTypeSeen = true
				h.contentType = append(h.contentType[:0], s.value...)
				continue
			}
			if caseInsensitiveCompare(s.key, strConnection) {
				h.parseConnection(s.key, s.value, disableNormalizing)
				continue
			}
		case 't':
			if caseInsensitiveCompare(s.key, strTrailer) {
				err := h.addParsedTrailers(s.value, &trailers)
				if err != nil {
					h.connectionClose = true
					return 0, 0, err
				}
				continue
			}
		}
		h.h = appendArgNormalized(h.h, s.key, s.value, disableNormalizing)
	}

	if s.err != nil {
		h.connectionClose = true
		return 0, 0, s.err
	}

	framing.finish(&h.header)
	if h.noHTTP11 && !h.connectionClose {
		// close connection for non-http/1.1 request unless 'Connection: keep-alive' is set.
		v := peekArgBytes(h.h, strConnection)
		h.connectionClose = !hasHeaderValue(v, strKeepAlive)
	}
	return s.r, s.rawSaved, nil
}

// parseCookies parses the Cookie fields for a lookup.
func (h *RequestHeader) parseCookies() {
	if h.cookiesParsed || h.cookiesCollected {
		return
	}

	h.cookies = h.cookies[:0]
	for i := range h.h {
		if caseInsensitiveCompare(h.h[i].key, strCookie) {
			h.cookies = parseRequestCookies(h.cookies, h.h[i].value)
		}
	}
	h.cookiesParsed = true
}

// collectCookies moves the Cookie fields into cookies for a change.
func (h *RequestHeader) collectCookies() {
	if h.cookiesCollected {
		return
	}

	h.parseCookies()
	h.h = delAllArgsCaseInsensitive(h.h, strCookie)
	h.cookiesCollected = true
}

// appendCookies appends all cookies to dst as the value of one Cookie header.
// It returns the index of the first Cookie field in h.h and their number.
func (h *RequestHeader) appendCookies(dst []byte) (value []byte, first, n int) {
	if h.cookiesCollected {
		return appendRequestCookieBytes(dst, h.cookies), 0, 0
	}
	start := len(dst)
	for i := range h.h {
		if !caseInsensitiveCompare(h.h[i].key, strCookie) {
			continue
		}
		if n == 0 {
			first = i
		}
		n++
		if len(dst) > start {
			dst = append(dst, ';', ' ')
		}
		dst = append(dst, h.h[i].value...)
	}
	if n == 0 {
		// Nothing to look for next time.
		h.cookies = h.cookies[:0]
		h.cookiesCollected = true
	}
	return dst, first, n
}

func parseContentLength(b []byte) (int, error) {
	v, n, err := parseUintBuf(b)
	if err != nil {
		return -1, fmt.Errorf("cannot parse content-length: %w", err)
	}
	if n != len(b) {
		return -1, fmt.Errorf("cannot parse content-length: %w", ErrNonNumericChars)
	}
	return v, nil
}

type headerValueScanner struct {
	b     []byte
	value []byte
}

func (s *headerValueScanner) next() bool {
	b := s.b
	if len(b) == 0 {
		return false
	}
	before, after, ok := bytes.Cut(b, []byte{','})
	if !ok {
		s.value = stripSpace(b)
		s.b = b[len(b):]
		return true
	}
	s.value = stripSpace(before)
	s.b = after
	return true
}

func stripSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	return b
}

func hasHeaderValue(s, value []byte) bool {
	var vs headerValueScanner
	vs.b = s
	for vs.next() {
		if caseInsensitiveCompare(vs.value, value) {
			return true
		}
	}
	return false
}

func hasOtherHeaderValue(s, value []byte) bool {
	var vs headerValueScanner
	vs.b = s
	for vs.next() {
		if len(vs.value) > 0 && !caseInsensitiveCompare(vs.value, value) {
			return true
		}
	}
	return false
}

// hasConnectionValue reports whether any Connection line in h lists value.
func hasConnectionValue(h []argsKV, value []byte) bool {
	for i := range h {
		if caseInsensitiveCompare(h[i].key, strConnection) {
			if hasHeaderValue(h[i].value, value) {
				return true
			}
		}
	}
	return false
}

func removeHeaderValue(dst, b, value []byte) []byte {
	var vs headerValueScanner
	vs.b = b
	first := true
	for vs.next() {
		if len(vs.value) == 0 || caseInsensitiveCompare(vs.value, value) {
			continue
		}
		if !first {
			dst = append(dst, ',', ' ')
		}
		dst = append(dst, vs.value...)
		first = false
	}
	return dst
}

func nextLine(b []byte) ([]byte, []byte, error) {
	nNext := bytes.IndexByte(b, nChar)
	if nNext < 0 {
		return nil, nil, ErrNeedMore
	}
	n := nNext
	if n > 0 && b[n-1] == rChar {
		n--
	}
	return b[:n], b[nNext+1:], nil
}

func initHeaderKV(bufK, bufV []byte, key, value string, disableNormalizing bool) ([]byte, []byte) {
	bufK = getHeaderKeyBytes(bufK, key, disableNormalizing)
	bufV = initHeaderValueString(bufV, value)
	return bufK, bufV
}

func initHeaderValueString(bufV []byte, value string) []byte {
	return initHeaderValueBytes(bufV, s2b(value))
}

func initHeaderValueBytes(bufV, value []byte) []byte {
	// https://tools.ietf.org/html/rfc7230#section-3.2.4
	bufV = append(bufV[:0], value...)
	bufV = removeNewLines(bufV)
	return bufV
}

// initRequestLineBytes copies a request line part, the method or the
// request target, replacing only CR and LF. Other control bytes stay: a
// space is the request line delimiter, so rewriting one to a space would
// silently turn it into a different method or target, while leaving it in
// place lets parsing reject the request line as invalid. Clean words are
// skipped whole, so a long target is not scanned byte by byte.
func initRequestLineBytes(bufV, value []byte) []byte {
	if len(value) > 64 && bytes.IndexByte(value, rChar) < 0 && bytes.IndexByte(value, nChar) < 0 {
		return append(bufV[:0], value...)
	}
	bufV = append(bufV[:0], value...)
	b := bufV
	for len(b) > 0 {
		b = skipCleanWords(b)
		n := min(8, len(b))
		for i, c := range b[:n] {
			if c == rChar || c == nChar {
				b[i] = ' '
			}
		}
		b = b[n:]
	}
	return bufV
}

func getHeaderKeyBytes(bufK []byte, key string, disableNormalizing bool) []byte {
	bufK = append(bufK[:0], key...)
	normalizeHeaderKey(bufK, disableNormalizing)
	return bufK
}

func normalizeHeaderKey(b []byte, disableNormalizing bool) {
	// Check the whole key before changing its case. Invalid names are
	// sanitized without normalizing their otherwise valid bytes.
	rest := b
	for len(rest) >= 4 {
		if !validHeaderFieldByte(rest[0]) || !validHeaderFieldByte(rest[1]) ||
			!validHeaderFieldByte(rest[2]) || !validHeaderFieldByte(rest[3]) {
			sanitizeInvalidHeaderKey(b)
			return
		}
		rest = rest[4:]
	}
	for _, c := range rest {
		if !validHeaderFieldByte(c) {
			sanitizeInvalidHeaderKey(b)
			return
		}
	}
	normalizeHeaderKeyValidated(b, disableNormalizing)
}

const setterStackCopySize = 64

// copySetterArg saves an argument before a setter reuses its storage.
// Use the caller's stack buffer when it fits to avoid allocating bufK on
// a new header. Leave bufV alone since Header and TrailerHeader return it.
func (h *header) copySetterArg(arg []byte, buf *[setterStackCopySize]byte) []byte {
	if len(arg) <= len(buf) {
		return buf[:copy(buf[:], arg)]
	}
	h.bufK = append(h.bufK[:0], arg...)
	return h.bufK
}

// sanitizeInvalidHeaderKey keeps delimiters in a name from changing where
// peers see the header name or line end. Only edge whitespace is structural.
func sanitizeInvalidHeaderKey(b []byte) {
	for i, c := range b {
		switch {
		case c == ':':
			b[i] = '_'
		case c < 0x20 || c == 0x7f:
			// Control bytes are not valid in a field name, and peers
			// disagree on where a name carrying one ends.
			b[i] = ' '
		}
	}
	if b[0] == ' ' || b[0] == '\t' {
		b[0] = '_'
	}
	last := len(b) - 1
	if b[last] == ' ' || b[last] == '\t' {
		b[last] = '_'
	}
}

func normalizeHeaderKeyValidated(b []byte, disableNormalizing bool) {
	if disableNormalizing {
		return
	}
	canonicalizeHeaderKey(b, b)
}

// canonicalizeHeaderKey writes src to dst in canonical header key form: the
// first byte and every byte after a '-' upper case, all other bytes lower
// case. Only ASCII letters change. dst must be at least as long as src, and
// may be src itself.
func canonicalizeHeaderKey(dst, src []byte) {
	n := len(src)
	dst = dst[:n]
	switch {
	case n >= 8:
		// Eight bytes at a time, and the last eight once more where n isn't
		// a multiple of eight. That last word is loaded before any store, as
		// loading bytes that were just stored stalls when dst is src; it
		// canonicalizes the bytes it shares with the word before it from the
		// same source bytes, so its store rewrites them unchanged.
		last := loadWord(src[n-8:])
		lastAfter := uint64(0)
		if n == 8 || src[n-9] == '-' {
			lastAfter = 0x80
		}
		after := uint64(0x80) // the start of the key upper-cases lane 0
		for i := 0; i < n-8; i += 8 {
			w := loadWord(src[i : i+8])
			storeWord(dst[i:i+8], canonicalHeaderKeyWord(w, after))
			// Lane 7's byte decides the case of the next word's lane 0.
			if w>>56 == '-' {
				after = 0x80
			} else {
				after = 0
			}
		}
		storeWord(dst[n-8:], canonicalHeaderKeyWord(last, lastAfter))
	case n >= 4:
		// Two 4-byte windows that overlap, side by side in one word whose
		// lanes past the key are zero and so are left alone.
		lo := binary.LittleEndian.Uint32(src)
		hi := binary.LittleEndian.Uint32(src[n-4:])
		shift := uint(n-4) * 8
		w := canonicalHeaderKeyWord(uint64(lo)|uint64(hi)<<shift, 0x80)
		binary.LittleEndian.PutUint32(dst, uint32(w&0xffffffff))
		binary.LittleEndian.PutUint32(dst[n-4:], uint32(w>>shift&0xffffffff))
	default:
		upper := true
		for i, c := range src {
			if upper {
				c = toUpperTable[c]
			} else {
				c = toLowerTable[c]
			}
			upper = c == '-'
			dst[i] = c
		}
	}
}

// removeNewLines replaces every byte that cannot appear in a field value
// with a space: CR and LF, which would end the line, and the other control
// bytes and DEL, which the parsers reject in a received value. RFC 9110,
// section 5.5 requires CR, LF and NUL in a field value to be rejected or
// replaced with SP before the message is forwarded, and peers disagree on
// the rest, treating some as whitespace or line breaks and truncating at
// others. HTAB and obs-text are valid value bytes and are kept.
func removeNewLines(raw []byte) []byte {
	// Eight bytes at a time, four words per round so the lane checks
	// overlap. A round with no control byte at all, the common case for a
	// long value, costs only the checks and no store. A word that does
	// hold a control byte is then checked lane by lane: HTAB is valid and
	// needs no store, and a word holding an invalid byte is fixed in
	// place from its lane mask instead of byte by byte.
	b := raw
	for len(b) >= 32 {
		w0 := loadWord(b[0:8])
		w1 := loadWord(b[8:16])
		w2 := loadWord(b[16:24])
		w3 := loadWord(b[24:32])
		c0 := anyByteIsCTL(w0)
		c1 := anyByteIsCTL(w1)
		c2 := anyByteIsCTL(w2)
		c3 := anyByteIsCTL(w3)
		if c0 || c1 || c2 || c3 {
			if c0 {
				if m := invalidHeaderValueLanes(w0); m != 0 {
					spaceInvalidHeaderValueLanes(b[0:8], w0, m)
				}
			}
			if c1 {
				if m := invalidHeaderValueLanes(w1); m != 0 {
					spaceInvalidHeaderValueLanes(b[8:16], w1, m)
				}
			}
			if c2 {
				if m := invalidHeaderValueLanes(w2); m != 0 {
					spaceInvalidHeaderValueLanes(b[16:24], w2, m)
				}
			}
			if c3 {
				if m := invalidHeaderValueLanes(w3); m != 0 {
					spaceInvalidHeaderValueLanes(b[24:32], w3, m)
				}
			}
		}
		b = b[32:]
	}
	for len(b) >= 8 {
		w := loadWord(b)
		if anyByteIsCTL(w) {
			if m := invalidHeaderValueLanes(w); m != 0 {
				spaceInvalidHeaderValueLanes(b, w, m)
			}
		}
		b = b[8:]
	}
	for i, c := range b {
		if (c < 0x20 && c != '\t') || c == 0x7f {
			b[i] = ' '
		}
	}
	return raw
}

// spaceInvalidHeaderValueLanes stores w into b with a space in every lane
// m flags. Shifting m right by seven puts a one in bit 0 of each flagged
// lane, and multiplying by 0xff fills exactly those lanes: each term of
// the product is 0xff in one lane and zero elsewhere, so the terms never
// overlap.
func spaceInvalidHeaderValueLanes(b []byte, w, m uint64) {
	expand := (m >> 7) * 0xff
	storeWord(b, w&^expand|(' '*lowBits)&expand)
}

// AppendNormalizedHeaderKey appends normalized header key (name) to dst
// and returns the resulting dst.
//
// Normalized header key starts with uppercase letter. The first letters
// after dashes are also uppercased. All the other letters are lowercased.
// Examples:
//
//   - coNTENT-TYPe -> Content-Type
//   - HOST -> Host
//   - foo-bar-baz -> Foo-Bar-Baz
func AppendNormalizedHeaderKey(dst []byte, key string) []byte {
	dst = append(dst, key...)
	normalizeHeaderKey(dst[len(dst)-len(key):], false)
	return dst
}

// AppendNormalizedHeaderKeyBytes appends normalized header key (name) to dst
// and returns the resulting dst.
//
// Normalized header key starts with uppercase letter. The first letters
// after dashes are also uppercased. All the other letters are lowercased.
// Examples:
//
//   - coNTENT-TYPe -> Content-Type
//   - HOST -> Host
//   - foo-bar-baz -> Foo-Bar-Baz
func AppendNormalizedHeaderKeyBytes(dst, key []byte) []byte {
	return AppendNormalizedHeaderKey(dst, b2s(key))
}

func appendTrailerBytes(dst []byte, trailer [][]byte, sep []byte) []byte {
	for i, n := 0, len(trailer); i < n; i++ {
		dst = append(dst, trailer[i]...)
		if i+1 < n {
			dst = append(dst, sep...)
		}
	}
	return dst
}

func copyTrailer(dst, src [][]byte) [][]byte {
	if cap(dst) >= len(src) {
		dst = dst[:len(src)]
	} else {
		dst = make([][]byte, len(src))
	}

	for i := range dst {
		l := len(src[i])
		if cap(dst[i]) >= l {
			dst[i] = dst[i][:l]
		} else {
			dst[i] = make([]byte, l)
		}
		copy(dst[i], src[i])
	}
	return dst
}

// ErrNothingRead is returned when a keep-alive connection is closed,
// either because the remote closed it or because of a read timeout.
type ErrNothingRead struct {
	error
}

// ErrSmallBuffer is returned when the provided buffer size is too small
// for reading request and/or response headers.
//
// ReadBufferSize value from Server or clients should reduce the number
// of such errors.
type ErrSmallBuffer struct {
	error
}

func mustPeekBuffered(r *bufio.Reader) []byte {
	buf, err := r.Peek(r.Buffered())
	if len(buf) == 0 || err != nil {
		panic(fmt.Sprintf("bufio.Reader.Peek() returned unexpected data (%q, %v)", buf, err))
	}
	return buf
}

func mustDiscard(r *bufio.Reader, n int) {
	if _, err := r.Discard(n); err != nil {
		panic(fmt.Sprintf("bufio.Reader.Discard(%d) failed: %v", n, err))
	}
}
