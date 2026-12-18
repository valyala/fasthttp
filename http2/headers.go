package http2

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"net"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/valyala/fasthttp"
	"golang.org/x/net/http/httpguts"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

var (
	errInvalidRequestHeaders  = errors.New("http2: invalid request headers")
	errRequestBodyTooLarge    = errors.New("http2: request body too large")
	errResponseHeaderTooLarge = errors.New("http2: response header list too large")
	// errHeaderBlockEncode wraps a failure of the HPACK encoder itself. Its
	// dynamic table already changed for a block that never reaches the peer,
	// so the connection cannot go on.
	errHeaderBlockEncode = errors.New("http2: encoding header block")
)

func headerBlockEncodeError(err error) error {
	return fmt.Errorf("%w: %w", errHeaderBlockEncode, err)
}

// pseudoField is a bit per request pseudo-header, for duplicate detection.
type pseudoField uint8

const (
	pseudoMethod pseudoField = 1 << iota
	pseudoScheme
	pseudoAuthority
	pseudoPath
	pseudoProtocol
)

// statusHeaderOptions carries what varies between a final response and an
// informational one.
type statusHeaderOptions struct {
	serverDate []byte
	// defaultServer is the Server whose default name goes out when the
	// header section has no Server value; nil for none.
	defaultServer     *fasthttp.Server
	skipContentLength bool
	// skipContentType leaves out the Content-Type that the header yields:
	// the default one, where ResponseHeader.AppendBytes wouldn't write it.
	// One the header has of its own is always written.
	skipContentType   bool
	maxHeaderListSize uint64
}

// headerEncoder is the per-connection HPACK encode state: the encoder and its
// output buffer, the string cache, and the field scratch the two passes share.
type headerEncoder struct {
	encoder *hpack.Encoder
	buffer  bytes.Buffer
	strings headerStringCache
	fields  []hpack.HeaderField
	// date interns the Date value, which changes once a second.
	date string
	// authority checks the authority of the requests the connection
	// encodes: a client's, and those a server promises. It is made with the
	// first of them.
	authority *requestAuthority
}

// maxKeptHeaderFields is the size of the field scratch a connection keeps
// between blocks: far more fields than an ordinary block has.
const maxKeptHeaderFields = 256

// releaseFields empties the field scratch once a block is encoded. Nothing
// else holds on to the values that are too large for the string cache, and a
// block with fewer fields than an earlier one would leave those in the tail
// of the array for as long as the connection lives. An array that one
// unusually long block grew isn't kept either.
func (h *headerEncoder) releaseFields() {
	if cap(h.fields) > maxKeptHeaderFields {
		h.fields = nil
		return
	}
	clear(h.fields)
	h.fields = h.fields[:0]
}

// requestAuthority is what a connection keeps to validate the authority of
// its requests. uri parses one for its structure, valid is the last one that
// passed, which a connection keeps sending, wire what is left of one without
// its zone, and spelled one with its zone as a URI spells it. None of them
// holds on to an authority longer than maxRememberedAuthority, which isn't
// one a connection keeps sending.
type requestAuthority struct {
	uri     fasthttp.URI
	valid   []byte
	wire    []byte
	spelled []byte
}

// maxRememberedAuthority is the bound the URI parser has for the hosts it
// remembers: a real authority is far shorter.
const maxRememberedAuthority = 256

func (h *headerEncoder) initHeaderEncoder(maxTableSize uint32) {
	h.encoder = hpack.NewEncoder(&h.buffer)
	h.encoder.SetMaxDynamicTableSizeLimit(maxTableSize)
}

// wireOnlyFields are the request fields HTTP/1 writes without storing them in
// the header, as the client context reports them.
type wireOnlyFields struct {
	// contentType is PrepareRequest's default Content-Type for a body the
	// header gives no type for.
	contentType []byte
	// authorization is RequestAuthorization's value, made of the URL's
	// credentials. It stands for every Authorization field of the header.
	authorization []byte
	// tunnel is set for a request that opens a tunnel. It has no content, so
	// the Content-Length that settling a request stores stays off the wire,
	// where it would be read as the length of the tunnel's bytes.
	tunnel bool
}

// encodeRequestHeaders encodes req's header block, with the fields of wire
// that are set.
func (h *headerEncoder) encodeRequestHeaders(
	req *fasthttp.Request,
	wire wireOnlyFields,
	maxHeaderListSize uint64,
	enableExtendedConnect bool,
) ([]byte, error) {
	encoder, buffer, stringsCache, scratch := h.encoder, &h.buffer, &h.strings, &h.fields
	method := stringsCache.value(req.Header.Method(), false)
	uri := req.URI()
	host := req.Header.Host()
	// A Host that is absent, or the copy of the URI's host that it is unless
	// the caller set one in its place, has the form of a URI's host.
	ofURI := len(host) == 0 || bytes.Equal(host, uri.Host())
	if len(host) == 0 {
		host = uri.Host()
	}
	if h.authority == nil {
		h.authority = new(requestAuthority)
	}
	authorityBytes, err := h.authority.withoutZone(host, ofURI)
	if err != nil {
		return nil, err
	}
	// What goes on the wire, which a zone isn't part of: one that can't
	// fit isn't looked at any further.
	if uint64(len(authorityBytes)) > maxHeaderListSize {
		return nil, errors.New("http2: request header list exceeds peer limit")
	}
	authority := stringsCache.value(authorityBytes, false)
	if authority == "" {
		return nil, errors.New("http2: request authority is empty")
	}
	if err := h.authority.check(authority, authorityBytes); err != nil {
		return nil, err
	}

	// The method and the target are checked as this package's server checks
	// the ones it receives, like the authority: a request it would refuse as
	// malformed isn't sent.
	if !httpguts.ValidHeaderFieldName(method) {
		return nil, fmt.Errorf("%w: invalid :method", errInvalidRequestHeaders)
	}
	var pseudoFields [5]hpack.HeaderField
	pseudoCount := 1
	pseudoFields[0] = hpack.HeaderField{Name: ":method", Value: method}
	addPseudo := func(name, value string) {
		pseudoFields[pseudoCount] = hpack.HeaderField{Name: name, Value: value}
		pseudoCount++
	}

	connectProtocol := stringsCache.value(req.Header.ConnectProtocol(), false)
	switch {
	case connectProtocol != "":
		if !enableExtendedConnect || method != fasthttp.MethodConnect {
			return nil, errors.New("http2: invalid extended CONNECT request")
		}
		if !httpguts.ValidHeaderFieldName(connectProtocol) {
			return nil, errors.New("http2: invalid :protocol token")
		}
		scheme := stringsCache.value(uri.Scheme(), false)
		path := stringsCache.value(uri.RequestURI(), false)
		if err := validateRequestTarget(method, scheme, path); err != nil {
			return nil, err
		}
		addPseudo(":protocol", connectProtocol)
		addPseudo(":scheme", scheme)
		addPseudo(":authority", authority)
		addPseudo(":path", path)
	case method == fasthttp.MethodConnect:
		// RFC 9113, Section 8.5: the host and port to connect to.
		if !authorityHasPort(authority) {
			return nil, errors.New("http2: CONNECT request authority has no port")
		}
		addPseudo(":authority", authority)
	default:
		scheme := stringsCache.value(uri.Scheme(), false)
		path := stringsCache.value(uri.RequestURI(), false)
		if path == "" {
			path = "/"
		}
		if err := validateRequestTarget(method, scheme, path); err != nil {
			return nil, err
		}
		addPseudo(":scheme", scheme)
		addPseudo(":authority", authority)
		addPseudo(":path", path)
	}

	headerSize := uint64(0)
	for _, field := range pseudoFields[:pseudoCount] {
		if !validWireFieldValue(field.Value) {
			return nil, fmt.Errorf("http2: invalid value for %s", field.Name)
		}
		headerSize += uint64(len(field.Name) + len(field.Value) + 32)
		if headerSize > maxHeaderListSize {
			return nil, errors.New("http2: request header list exceeds peer limit")
		}
	}
	// The HPACK encoder is stateful: nothing reaches it until the whole block fits.
	fields := (*scratch)[:0]
	defer h.releaseFields()
	var validateErr error
	var options []string
	nominates := false
regularFields:
	for key, value := range req.Header.All() {
		name := stringsCache.name(key)
		switch name {
		case "host", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade":
			continue
		case "connection":
			options = appendConnectionOptions(options, value)
			continue
		case "authorization":
			if len(wire.authorization) != 0 {
				continue
			}
		case "content-length":
			if wire.tunnel {
				continue
			}
		case "te":
			if !strings.EqualFold(strings.TrimSpace(string(value)), "trailers") {
				validateErr = errors.New("http2: invalid te request header")
				break regularFields
			}
		}
		field, err := newWireField(stringsCache, name, value)
		if err != nil {
			validateErr = err
			break
		}
		headerSize += uint64(len(name) + len(field.Value) + 32)
		fields = append(fields, field)
		// Past the limit a block goes on being read only for a Connection
		// field that may take fields out of it again.
		if headerSize > maxHeaderListSize && !nominates {
			if nominates = len(connectionOptions(req.Header.All())) != 0; !nominates {
				break
			}
		}
	}
	// The size is judged without the fields a Connection field takes out,
	// which may follow them.
	fields, headerSize = dropConnectionOptions(fields, options, headerSize)
	if validateErr == nil && headerSize > maxHeaderListSize {
		validateErr = errors.New("http2: request header list exceeds peer limit")
	}
	if validateErr == nil && len(wire.contentType) != 0 {
		field := hpack.HeaderField{Name: "content-type", Value: stringsCache.value(wire.contentType, false)}
		fieldSize := uint64(len(field.Name) + len(field.Value) + 32)
		if headerSize+fieldSize > maxHeaderListSize {
			validateErr = errors.New("http2: request header list exceeds peer limit")
		} else {
			headerSize += fieldSize
			fields = append(fields, field)
		}
	}
	if validateErr == nil && len(wire.authorization) != 0 {
		field, err := newWireField(stringsCache, "authorization", wire.authorization)
		switch {
		case err != nil:
			validateErr = err
		case headerSize+uint64(len(field.Name)+len(field.Value)+32) > maxHeaderListSize:
			validateErr = errors.New("http2: request header list exceeds peer limit")
		default:
			fields = append(fields, field)
		}
	}
	*scratch = fields
	if validateErr != nil {
		return nil, validateErr
	}
	buffer.Reset()
	for _, field := range pseudoFields[:pseudoCount] {
		if err := encoder.WriteField(field); err != nil {
			return nil, headerBlockEncodeError(err)
		}
	}
	for _, field := range fields {
		if err := encoder.WriteField(field); err != nil {
			return nil, headerBlockEncodeError(err)
		}
	}
	return buffer.Bytes(), nil
}

func (h *headerEncoder) encodeResponseHeaders(
	server *fasthttp.Server,
	response *fasthttp.Response,
	maxHeaderListSize uint64,
	serverDate []byte,
) ([]byte, error) {
	if server.NoDefaultDate {
		serverDate = nil
	}
	// RFC 9110, Section 8.6 forbids Content-Length on a 1xx or 204; a 304 keeps
	// one, as ResponseHeader.mustSkipContentLengthOnWire has it.
	statusCode := response.StatusCode()
	defaultContentType := writesDefaultContentType(statusCode, response.Header.ContentLength())
	return h.encodeStatusHeaders(statusCodeString(statusCode), &response.Header, statusHeaderOptions{
		serverDate:        serverDate,
		defaultServer:     server,
		skipContentLength: statusCode < 200 || statusCode == fasthttp.StatusNoContent,
		// Without the default, only a Content-Type the response has of its
		// own goes out.
		skipContentType:   !defaultContentType && !messageHooks.HasContentType(&response.Header),
		maxHeaderListSize: maxHeaderListSize,
	})
}

// messageHooks reaches the root package's hooks that look at a message and
// at nothing of a connection, for the encoder, which has none.
var messageHooks fasthttp.ProtocolServerContext

// writesDefaultContentType is ResponseHeader.AppendBytes' condition for the
// default Content-Type: a body of nonzero or unknown length on a status that
// allows one.
func writesDefaultContentType(statusCode, contentLength int) bool {
	if contentLength == 0 {
		return false
	}
	bodyless := statusCode >= 100 && statusCode < 200 ||
		statusCode == fasthttp.StatusNoContent || statusCode == fasthttp.StatusNotModified
	return !bodyless
}

// defaultServerName is the Server value HTTP/1 falls back to, newlines
// replaced as SetServer does.
func defaultServerName(server *fasthttp.Server) string {
	name := server.Name
	if name == "" && !server.NoDefaultServerHeader {
		name = "fasthttp"
	}
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, name)
}

// encodeContinueHeaders encodes a bare 100 (Continue) response.
func (h *headerEncoder) encodeContinueHeaders() ([]byte, error) {
	h.buffer.Reset()
	if err := h.encoder.WriteField(hpack.HeaderField{Name: ":status", Value: "100"}); err != nil {
		return nil, headerBlockEncodeError(err)
	}
	return h.buffer.Bytes(), nil
}

func (h *headerEncoder) encodeInformationalHeaders(
	statusCode int,
	header *fasthttp.ResponseHeader,
	maxHeaderListSize uint64,
) ([]byte, error) {
	defaultContentType := writesDefaultContentType(statusCode, header.ContentLength())
	return h.encodeStatusHeaders(statusCodeString(statusCode), header, statusHeaderOptions{
		skipContentLength: true,
		skipContentType:   !defaultContentType && !messageHooks.HasContentType(header),
		maxHeaderListSize: maxHeaderListSize,
	})
}

// encodeStatusHeaders validates the whole field list before anything reaches
// the stateful HPACK encoder.
func (h *headerEncoder) encodeStatusHeaders(
	status string,
	header *fasthttp.ResponseHeader,
	opts statusHeaderOptions,
) ([]byte, error) {
	encoder, buffer, stringsCache, scratch := h.encoder, &h.buffer, &h.strings, &h.fields
	serverDate, defaultServerOf := opts.serverDate, opts.defaultServer
	skipContentLength, skipContentType := opts.skipContentLength, opts.skipContentType
	maxHeaderListSize := opts.maxHeaderListSize
	headerSize := uint64(len(":status") + len(status) + 32)
	if len(serverDate) != 0 {
		headerSize += uint64(len(fasthttp.HeaderDate) + len(serverDate) + 32)
	}
	if headerSize > maxHeaderListSize {
		return nil, errResponseHeaderTooLarge
	}
	fields := (*scratch)[:0]
	defer h.releaseFields()
	var validateErr error
	var options []string
	nominates := false
	// What the block is made of is the header section, which this iteration
	// yields and nothing else is asked for: a body writer that already runs,
	// started by a Read of the handler's, may be setting a trailer.
	for key, value := range header.All() {
		name := stringsCache.name(key)
		// RFC 9113, Section 8.2.2: connection-specific fields don't go out;
		// TE belongs in requests only.
		if name == "connection" {
			options = appendConnectionOptions(options, value)
			continue
		}
		if name == "te" || isConnectionSpecificHeader(name) {
			continue
		}
		if skipContentLength && name == "content-length" {
			continue
		}
		if len(serverDate) != 0 && name == "date" {
			continue
		}
		if skipContentType && name == "content-type" {
			continue
		}
		if name == "server" {
			// The header section has one, as in HTTP/1: no default. A value
			// filed as a trailer, where Server is announced as one, isn't
			// one of the header section's.
			defaultServerOf = nil
		}
		field, err := newWireField(stringsCache, name, value)
		if err != nil {
			validateErr = err
			break
		}
		headerSize += uint64(len(name) + len(field.Value) + 32)
		fields = append(fields, field)
		// Past the limit a block goes on being read only for a Connection
		// field that may take fields out of it again.
		if headerSize > maxHeaderListSize && !nominates {
			if nominates = len(connectionOptions(header.All())) != 0; !nominates {
				break
			}
		}
	}
	// The size is judged without the fields a Connection field takes out,
	// which may follow them.
	fields, headerSize = dropConnectionOptions(fields, options, headerSize)
	if validateErr == nil && headerSize > maxHeaderListSize {
		validateErr = errResponseHeaderTooLarge
	}
	*scratch = fields
	if validateErr != nil {
		return nil, validateErr
	}
	// The default name is made only where it goes out.
	var defaultServer string
	if defaultServerOf != nil {
		defaultServer = strings.Trim(defaultServerName(defaultServerOf), " \t")
	}
	if defaultServer != "" {
		if !validWireFieldValue(defaultServer) {
			return nil, errors.New("http2: invalid default server header value")
		}
		if headerSize += uint64(len(fasthttp.HeaderServer) + len(defaultServer) + 32); headerSize > maxHeaderListSize {
			return nil, errResponseHeaderTooLarge
		}
	}

	buffer.Reset()
	if err := encoder.WriteField(hpack.HeaderField{
		Name:  ":status",
		Value: status,
	}); err != nil {
		return nil, headerBlockEncodeError(err)
	}
	if len(serverDate) != 0 {
		if h.date != string(serverDate) {
			h.date = string(serverDate)
		}
		if err := encoder.WriteField(hpack.HeaderField{Name: "date", Value: h.date}); err != nil {
			return nil, headerBlockEncodeError(err)
		}
	}
	if defaultServer != "" {
		if err := encoder.WriteField(hpack.HeaderField{Name: "server", Value: defaultServer}); err != nil {
			return nil, headerBlockEncodeError(err)
		}
	}
	for _, field := range fields {
		if err := encoder.WriteField(field); err != nil {
			return nil, headerBlockEncodeError(err)
		}
	}
	return buffer.Bytes(), nil
}

// encodeTrailerHeaders encodes a response's trailer section.
func (h *headerEncoder) encodeTrailerHeaders(
	header *fasthttp.ResponseHeader,
	maxHeaderListSize uint64,
) ([]byte, error) {
	// The body's producer is done: the header is the caller's to read.
	options := connectionOptions(header.All())
	return h.encodeTrailerSection(header.TrailerHeader(), options, "response", maxHeaderListSize, errResponseHeaderTooLarge)
}

// encodeTrailerSection encodes a serialized trailer section, as HTTP/1 writes
// it: a header-section value of an announced name went out in the header
// block. kind names the message in errors; limitErr reports the peer's list
// limit.
//
// options are the names the message's Connection field nominates: a trailer
// of one is that connection's as a header field of it is, and stays behind.
func (h *headerEncoder) encodeTrailerSection(
	section []byte,
	options []string,
	kind string,
	maxHeaderListSize uint64,
	limitErr error,
) ([]byte, error) {
	encoder, buffer, stringsCache, scratch := h.encoder, &h.buffer, &h.strings, &h.fields
	headerSize := uint64(0)
	fields := (*scratch)[:0]
	defer h.releaseFields()
	var validateErr error
	var nominated func(name string) bool
	if len(options) != 0 {
		nominated = nominatedBy(options)
	}
	for key, value, rest := nextHeaderLine(section); key != nil; key, value, rest = nextHeaderLine(rest) {
		name := stringsCache.name(key)
		if name == "te" || isConnectionSpecificHeader(name) {
			validateErr = fmt.Errorf("http2: invalid %s trailer %q", kind, name)
			break
		}
		if nominated != nil && nominated(name) {
			continue
		}
		field, err := newWireField(stringsCache, name, value)
		if err != nil {
			validateErr = err
			break
		}
		headerSize += uint64(len(name) + len(field.Value) + 32)
		if headerSize > maxHeaderListSize {
			validateErr = limitErr
			break
		}
		fields = append(fields, field)
	}
	*scratch = fields
	if validateErr != nil {
		return nil, validateErr
	}

	buffer.Reset()
	for _, field := range fields {
		if err := encoder.WriteField(field); err != nil {
			return nil, headerBlockEncodeError(err)
		}
	}
	return buffer.Bytes(), nil
}

// check validates the authority of a request as this package's server
// validates the one it receives, so that the client sends none it would
// refuse itself: the bytes of a host, which leave out userinfo (RFC 9113,
// Section 8.3.1), and its structure by fasthttp's URI parser, an IP literal
// in its brackets and one port delimiter. Where the authority came from
// doesn't say that it was parsed: Request.SetHost and a Host set in the
// URI's place (UseHostHeader) store what they are given.
func (a *requestAuthority) check(authority string, authorityBytes []byte) error {
	if bytes.Equal(authorityBytes, a.valid) {
		return nil
	}
	if !httpguts.ValidHostHeader(authority) {
		return errors.New("http2: invalid request authority")
	}
	if err := a.parse(authorityBytes); err != nil {
		return err
	}
	if len(authorityBytes) <= maxRememberedAuthority {
		a.valid = append(a.valid[:0], authorityBytes...)
	}
	return nil
}

// parse reports whether the URI parser takes authority for a host and port.
func (a *requestAuthority) parse(authority []byte) error {
	uri := &a.uri
	if len(authority) > maxRememberedAuthority {
		// The parser keeps the buffer it parsed into.
		uri = new(fasthttp.URI)
	}
	if err := uri.Parse(authority, rootPath); err != nil {
		return fmt.Errorf("http2: invalid request authority: %w", err)
	}
	return nil
}

var rootPath = []byte("/")

// withoutZone returns host without the zone of an IPv6 address: a zone has
// a meaning at the sender only, isn't an authority's to carry (RFC 9844, as
// RFC 6874, Section 4 before it), and a server that parses what it is sent
// refuses it. What is left is validated like any authority.
//
// The zone is validated too, before it is left out, by the URI parser. It
// has two forms. A Host that its caller wrote has it as a URI spells it. A
// URI's host has it unescaped, with a bracket in it if it comes to that: it
// ends at the last one, and is spelled as a URI would for the parser.
// Request.SetHost stores what it is given as the URI's host, which nothing
// tells from a parsed one, so that a zone written there is taken for an
// unescaped one.
func (a *requestAuthority) withoutZone(host []byte, ofURI bool) ([]byte, error) {
	if len(host) == 0 || host[0] != '[' {
		return host, nil
	}
	zone := bytes.IndexByte(host, '%')
	end := bytes.LastIndexByte(host, ']')
	if zone < 0 || end < zone {
		return host, nil
	}
	remember := len(host) <= maxRememberedAuthority
	spelled := host
	if ofURI {
		spelled = a.spelled[:0]
		if !remember {
			spelled = nil
		}
		spelled = append(append(spelled, host[:zone]...), "%25"...)
		for _, c := range host[zone+1 : end] {
			if c >= 0x80 || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' {
				spelled = append(spelled, c)
			} else {
				spelled = append(spelled, '%', upperHex[c>>4], upperHex[c&0xf])
			}
		}
		spelled = append(spelled, host[end:]...)
		if remember {
			a.spelled = spelled
		}
	}
	if err := a.parse(spelled); err != nil {
		return nil, err
	}
	wire := a.wire[:0]
	if !remember {
		wire = nil
	}
	wire = append(append(wire, host[:zone]...), host[end:]...)
	if remember {
		a.wire = wire
	}
	return wire, nil
}

const upperHex = "0123456789ABCDEF"

// authorityHasPort reports whether authority is a host and a port: a host
// that isn't empty, one colon after it and digits after that. Any other
// colon is inside the brackets of an IP literal, which are part of the host.
func authorityHasPort(authority string) bool {
	host, port, err := net.SplitHostPort(authority)
	if err != nil || host == "" || port == "" {
		return false
	}
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}

// newWireField prepares a regular field for the wire. Surrounding SP and HTAB,
// which RFC 9113, Section 8.2.1 forbids and an HTTP/1 recipient drops, are
// trimmed; anything else invalid fails the message.
func newWireField(stringsCache *headerStringCache, name string, value []byte) (hpack.HeaderField, error) {
	// name was lowercased, which leaves only the token check.
	if !httpguts.ValidHeaderFieldName(name) {
		return hpack.HeaderField{}, fmt.Errorf("http2: invalid header field name %q", name)
	}
	for len(value) != 0 && (value[0] == ' ' || value[0] == '\t') {
		value = value[1:]
	}
	for len(value) != 0 && (value[len(value)-1] == ' ' || value[len(value)-1] == '\t') {
		value = value[:len(value)-1]
	}
	if !validFieldValueBytes(value) {
		return hpack.HeaderField{}, fmt.Errorf("http2: invalid value for header field %q", name)
	}
	sensitive := isSensitiveHeader(name)
	return hpack.HeaderField{
		Name:      name,
		Value:     stringsCache.value(value, sensitive),
		Sensitive: sensitive,
	}, nil
}

// validFieldValueBytes is httpguts.ValidHeaderFieldValue a word at a time.
func validFieldValueBytes(value []byte) bool {
	const lowBits, highBits = 0x0101010101010101, 0x8080808080808080
	for len(value) >= 8 {
		w := binary.LittleEndian.Uint64(value)
		del := w ^ 0x7f*lowBits
		if ((w-0x20*lowBits)&^w|(del-lowBits)&^del)&highBits != 0 {
			break
		}
		value = value[8:]
	}
	for _, b := range value {
		if b < ' ' && b != '\t' || b == 0x7f {
			return false
		}
	}
	return true
}

// validWireFieldValue reports whether value may go on the wire: a valid field
// value without edge whitespace (RFC 9113, Section 8.2.1).
func validWireFieldValue(value string) bool {
	return httpguts.ValidHeaderFieldValue(value) && !hasEdgeWhitespace(value)
}

// nextHeaderLine splits the first "Key: value\r\n" line off a serialized
// section; key is nil at the closing empty line. Keys are tokens and values
// hold no line breaks, so the split is exact.
func nextHeaderLine(b []byte) (key, value, rest []byte) {
	end := bytes.IndexByte(b, '\r')
	if end <= 0 {
		return nil, nil, nil
	}
	line := b[:end]
	colon := bytes.IndexByte(line, ':')
	if colon <= 0 || colon+len(": ") > len(line) {
		return nil, nil, nil
	}
	return line[:colon], line[colon+len(": "):], b[end+len("\r\n"):]
}

// writeHeaderFrames emits block as the HEADERS frame of streamID and the
// CONTINUATIONs for what a frame of maxFrameSize doesn't hold. The lock, the
// flush and the stream's state are the caller's.
func writeHeaderFrames(framer *xhttp2.Framer, streamID uint32, block []byte, endStream bool, maxFrameSize int) error {
	first := min(len(block), maxFrameSize)
	if err := framer.WriteHeaders(xhttp2.HeadersFrameParam{
		StreamID:      streamID,
		BlockFragment: block[:first],
		EndStream:     endStream,
		EndHeaders:    first == len(block),
	}); err != nil {
		return err
	}
	return writeContinuationFrames(framer, streamID, block[first:], maxFrameSize)
}

// writeContinuationFrames emits block, the part of a field block its opening
// HEADERS or PUSH_PROMISE frame could not carry, as CONTINUATIONs of at most
// maxFrameSize bytes (RFC 9113, Section 6.10).
func writeContinuationFrames(framer *xhttp2.Framer, streamID uint32, block []byte, maxFrameSize int) error {
	for len(block) != 0 {
		length := min(len(block), maxFrameSize)
		if err := framer.WriteContinuation(streamID, length == len(block), block[:length]); err != nil {
			return err
		}
		block = block[length:]
	}
	return nil
}

func isSensitiveHeader(name string) bool {
	switch name {
	case "authorization", "proxy-authorization", "cookie", "set-cookie":
		return true
	default:
		return false
	}
}

// trailerNames returns the names of a trailer block as one Trailer field
// value. A block's names are declared together: the parser indexes the names
// a header has once per value it reads, and would look through all of them
// again for each name declared on its own.
func trailerNames(fields []hpack.HeaderField) []byte {
	if len(fields) == 1 {
		return s2b(fields[0].Name)
	}
	size := 0
	for _, field := range fields {
		size += len(field.Name) + 1
	}
	names := make([]byte, 0, size)
	for _, field := range fields {
		names = append(append(names, field.Name...), ',')
	}
	return names
}

// trailerDeclarations returns the values of a header block's Trailer fields
// as one value, to declare their names together like a trailer block's.
func trailerDeclarations(values []string) []byte {
	if len(values) == 1 {
		return s2b(values[0])
	}
	return s2b(strings.Join(values, ","))
}

// applyRequestTrailers records a trailer block in header, as received: the
// header getters don't return these fields. The names are declared through
// the parser's trailer rules first, which refuse a forbidden one.
func applyRequestTrailers(
	protocolContext *fasthttp.ProtocolServerContext,
	header *fasthttp.RequestHeader,
	fields []hpack.HeaderField,
) error {
	if len(fields) == 0 {
		return nil
	}
	if err := protocolContext.ParseTrailer(header, trailerNames(fields)); err != nil {
		return err
	}
	for _, field := range fields {
		protocolContext.AddReceivedTrailer(header, s2b(field.Name), s2b(field.Value))
	}
	return nil
}

// s2b is the read-only byte view of s.
func s2b(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// parsedRequest is what populateRequest reads off a header block besides the
// header fields themselves.
type parsedRequest struct {
	// contentLength is the declared length, or -1.
	contentLength int64
	// priority is the Priority field value, its lines combined.
	priority string
	// scheme is the request's :scheme, for parseRequestURI.
	scheme string
	// refusal is ErrBadTrailer for a Trailer declaration naming a forbidden
	// field: the request is well-formed HTTP/2 and answered through
	// ErrorHandler, as HTTP/1 answers it.
	refusal error
}

// populateRequest fills ctx.Request from a decoded header block. A malformed
// block is the returned error; Trailer declarations are recorded after the
// ordinary fields, with the HTTP/1 parser's rules.
func populateRequest(
	ctx *fasthttp.RequestCtx,
	fields []hpack.HeaderField,
	protocolContext *fasthttp.ProtocolServerContext,
	enableExtendedConnect bool,
) (parsedRequest, error) {
	var (
		method          string
		scheme          string
		authority       string
		path            string
		connectProtocol string
		host            string
		hasHost         bool
		priority        string
		hasPriority     bool
		priorities      []string
		contentLength   int64 = -1
		contentType     string
		hasContentType  bool
		seenPseudo      pseudoField
		trailers        []string
	)
	cookies := make([]string, 0, 1)
	for _, field := range fields {
		if field.IsPseudo() {
			var bit pseudoField
			switch field.Name {
			case ":method":
				bit, method = pseudoMethod, field.Value
			case ":scheme":
				bit, scheme = pseudoScheme, field.Value
			case ":authority":
				bit, authority = pseudoAuthority, field.Value
			case ":path":
				bit, path = pseudoPath, field.Value
			case ":protocol":
				bit, connectProtocol = pseudoProtocol, field.Value
			default:
				return parsedRequest{}, fmt.Errorf("%w: unknown pseudo-header %q", errInvalidRequestHeaders, field.Name)
			}
			if seenPseudo&bit != 0 {
				return parsedRequest{}, fmt.Errorf("%w: duplicate pseudo-header %q", errInvalidRequestHeaders, field.Name)
			}
			seenPseudo |= bit
			continue
		}

		name := field.Name
		value := field.Value
		if isConnectionSpecificHeader(name) {
			return parsedRequest{}, fmt.Errorf("%w: connection-specific header %q", errInvalidRequestHeaders, name)
		}
		switch name {
		case "te":
			if !strings.EqualFold(strings.TrimSpace(value), "trailers") {
				return parsedRequest{}, fmt.Errorf("%w: invalid te header", errInvalidRequestHeaders)
			}
		case "content-length":
			parsed, err := parseContentLength(value)
			if err != nil {
				return parsedRequest{}, err
			}
			// A second field is malformed, identical or not, as HTTP/1's
			// parser has it.
			if contentLength >= 0 {
				return parsedRequest{}, fmt.Errorf("%w: duplicate content-length", errInvalidRequestHeaders)
			}
			contentLength = parsed
		case "host":
			// A second field is malformed, identical or not, as HTTP/1's
			// parser has it.
			if hasHost {
				return parsedRequest{}, fmt.Errorf("%w: duplicate host", errInvalidRequestHeaders)
			}
			host, hasHost = value, true
			continue
		case "cookie":
			cookies = append(cookies, value)
			continue
		case "trailer":
			trailers = append(trailers, value)
			continue
		// Set directly: Add would normalize and copy the field twice.
		case "user-agent":
			ctx.Request.Header.SetUserAgent(value)
			continue
		case "content-type":
			// A second field with another value is malformed, as HTTP/1's
			// parser has it; an identical one is dropped.
			if hasContentType {
				if value != contentType {
					return parsedRequest{}, fmt.Errorf("%w: conflicting content-type", errInvalidRequestHeaders)
				}
				continue
			}
			contentType, hasContentType = value, true
			ctx.Request.Header.SetContentType(value)
			continue
		case "priority":
			// Repeated field lines form one list (RFC 8941, Section 4.2); an
			// empty line keeps its place in it. They are joined once, below:
			// a block can hold a thousand of them.
			if hasPriority {
				priorities = append(priorities, value)
			} else {
				priority, hasPriority = value, true
			}
		}
		ctx.Request.Header.Add(name, value)
	}

	if len(priorities) != 0 {
		priority += "," + strings.Join(priorities, ",")
	}
	if method == "" {
		return parsedRequest{}, fmt.Errorf("%w: missing :method", errInvalidRequestHeaders)
	}
	if !httpguts.ValidHeaderFieldName(method) {
		return parsedRequest{}, fmt.Errorf("%w: invalid :method", errInvalidRequestHeaders)
	}
	isConnect := method == fasthttp.MethodConnect
	// Presence, not emptiness: an empty field that must be omitted still
	// makes the request malformed.
	switch {
	case seenPseudo&pseudoProtocol != 0:
		if !enableExtendedConnect {
			return parsedRequest{}, fmt.Errorf("%w: extended CONNECT is disabled", errInvalidRequestHeaders)
		}
		if !isConnect || scheme == "" || authority == "" || path == "" {
			return parsedRequest{}, fmt.Errorf("%w: malformed extended CONNECT", errInvalidRequestHeaders)
		}
		// RFC 8441, Section 4: one protocol-name token, which an empty value
		// isn't.
		if !httpguts.ValidHeaderFieldName(connectProtocol) {
			return parsedRequest{}, fmt.Errorf("%w: invalid :protocol", errInvalidRequestHeaders)
		}
	case isConnect:
		// RFC 9113, Section 8.5: the authority is the host and port to
		// connect to.
		if !authorityHasPort(authority) || seenPseudo&(pseudoScheme|pseudoPath) != 0 {
			return parsedRequest{}, fmt.Errorf("%w: malformed connect", errInvalidRequestHeaders)
		}
	default:
		if scheme == "" || path == "" {
			return parsedRequest{}, fmt.Errorf("%w: missing request pseudo-header", errInvalidRequestHeaders)
		}
	}
	if authority == "" {
		// RFC 9113, Section 8.3.1: an :authority that is present isn't
		// empty. Host stands in for one that is absent, not for that.
		if seenPseudo&pseudoAuthority != 0 {
			return parsedRequest{}, fmt.Errorf("%w: empty :authority", errInvalidRequestHeaders)
		}
		authority = host
	}
	if authority == "" {
		return parsedRequest{}, fmt.Errorf("%w: missing authority", errInvalidRequestHeaders)
	}
	if !httpguts.ValidHostHeader(authority) {
		return parsedRequest{}, fmt.Errorf("%w: invalid authority", errInvalidRequestHeaders)
	}
	if host != "" && host != authority && !sameAuthority(host, authority, scheme) {
		return parsedRequest{}, fmt.Errorf("%w: host and authority differ", errInvalidRequestHeaders)
	}
	if err := validateRequestTarget(method, scheme, path); err != nil {
		return parsedRequest{}, err
	}

	ctx.Request.Header.SetMethod(method)
	ctx.Request.Header.SetProtocol(protocolName)
	ctx.Request.Header.SetHost(authority)
	switch {
	case path != "":
		ctx.Request.Header.SetRequestURI(path)
	case isConnect:
		// The HTTP/1 request target of a CONNECT is the authority.
		ctx.Request.Header.SetRequestURI(authority)
	}
	if connectProtocol != "" {
		ctx.Request.Header.SetConnectProtocol(connectProtocol)
	}
	if len(cookies) != 0 {
		ctx.Request.Header.Set(fasthttp.HeaderCookie, strings.Join(cookies, "; "))
	}
	if contentLength < 0 {
		// HTTP/1's state for a request without a declared length: -2 and
		// no framing field. The setter files Transfer-Encoding for any
		// negative value; body framing moves this to -1 later.
		ctx.Request.Header.SetContentLength(-2)
		ctx.Request.Header.Del(fasthttp.HeaderTransferEncoding)
	}
	result := parsedRequest{contentLength: contentLength, priority: priority, scheme: scheme}
	// Declared last: no header-section field is routed by a declaration. A
	// forbidden name is an error; the valid ones are still recorded.
	if len(trailers) != 0 {
		result.refusal = protocolContext.ParseTrailer(&ctx.Request.Header, trailerDeclarations(trailers))
	}
	return result, nil
}

// parseRequestURI parses the request's URI from its header, once
// Server.HeaderReceived has seen the header and may have rewritten its host
// or its target: the server parses an HTTP/1 request's URI at that point too,
// and answers one that doesn't parse through ErrorHandler. An authority can
// hold only the bytes a host may and still not be one, "[::1" or
// "example.com:port". The parse yields the transport's scheme, which scheme,
// the request's :scheme, overrides only when it differs, as HTTP/1's
// absolute-form does.
func parseRequestURI(ctx *fasthttp.RequestCtx, protocolContext *fasthttp.ProtocolServerContext, scheme string) error {
	if err := protocolContext.ParseRequestURI(&ctx.Request); err != nil {
		return err
	}
	if scheme != "" && scheme != transportScheme(ctx.IsTLS()) {
		ctx.Request.URI().SetScheme(scheme)
	}
	return nil
}

// populateTruncatedRequest fills ctx.Request with the pseudo-headers a block
// cut at MaxHeaderListSize decoded, for Server.ErrorHandler; an invalid value
// is left out rather than reported.
func populateTruncatedRequest(ctx *fasthttp.RequestCtx, fields []hpack.HeaderField) {
	header := &ctx.Request.Header
	header.SetProtocol(protocolName)
	for _, field := range fields {
		if !field.IsPseudo() {
			return
		}
		switch field.Name {
		case ":method":
			if httpguts.ValidHeaderFieldName(field.Value) {
				header.SetMethod(field.Value)
			}
		case ":authority":
			if httpguts.ValidHostHeader(field.Value) {
				header.SetHost(field.Value)
			}
		case ":path":
			if field.Value != "" && field.Value[0] == '/' {
				header.SetRequestURI(field.Value)
			}
		}
	}
}

func transportScheme(isTLS bool) string {
	if isTLS {
		return "https"
	}
	return "http"
}

// sameAuthority reports whether a Host and an :authority that aren't spelled
// alike name the same entity, the difference RFC 9113, Section 8.3.1 makes a
// request malformed for: a host doesn't depend on its case, and the port that
// is the scheme's default is the same as none (RFC 9110, Section 4.2.3).
func sameAuthority(host, authority, scheme string) bool {
	return strings.EqualFold(withoutDefaultPort(host, scheme), withoutDefaultPort(authority, scheme))
}

// withoutDefaultPort returns authority without its port where that is the
// default of scheme, http's or https's.
func withoutDefaultPort(authority, scheme string) string {
	var port string
	switch {
	case strings.EqualFold(scheme, "http"):
		port = ":80"
	case strings.EqualFold(scheme, "https"):
		port = ":443"
	default:
		return authority
	}
	host, found := strings.CutSuffix(authority, port)
	// The colon is the port's where the host is in brackets or has none.
	if !found || host == "" || host[len(host)-1] != ']' && strings.IndexByte(host, ':') >= 0 {
		return authority
	}
	return host
}

func validScheme(scheme string) bool {
	if scheme == "" {
		return false
	}
	first := scheme[0]
	if (first < 'A' || first > 'Z') && (first < 'a' || first > 'z') {
		return false
	}
	for i := 1; i < len(scheme); i++ {
		value := scheme[i]
		if value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
			value >= '0' && value <= '9' || value == '+' || value == '-' || value == '.' {
			continue
		}
		return false
	}
	return true
}

func parseContentLength(value string) (int64, error) {
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return 0, fmt.Errorf("%w: invalid content-length", errInvalidRequestHeaders)
		}
	}
	length, err := strconv.ParseInt(value, 10, 64)
	if err != nil || uint64(length) > uint64(^uint(0)>>1) { // #nosec G115
		return 0, fmt.Errorf("%w: invalid content-length", errInvalidRequestHeaders)
	}
	return length, nil
}

var statusStrings = func() (table [600]string) {
	for code := range table {
		table[code] = strconv.Itoa(code)
	}
	return table
}()

func statusCodeString(statusCode int) string {
	if statusCode >= 0 && statusCode < len(statusStrings) {
		return statusStrings[statusCode]
	}
	return strconv.Itoa(statusCode)
}

// validatePromisedField applies RFC 9113, Section 8.4 to a promised request
// field: no connection-specific fields, no content. name is lowercase.
func validatePromisedField(name, value string) error {
	switch {
	case isConnectionSpecificHeader(name) || name == "host":
		return errors.New("http2: invalid promised request header")
	case name == "te":
		if !strings.EqualFold(strings.TrimSpace(value), "trailers") {
			return errors.New("http2: invalid te header in promised request")
		}
	case name == "content-length":
		if length, err := parseContentLength(value); err != nil || length != 0 {
			return errors.New("http2: promised request indicates content")
		}
	}
	return nil
}

// validateRequestTarget checks :path and :scheme of a request that has them
// (RFC 9113, Section 8.3.1); CONNECT's omission rules are the caller's.
func validateRequestTarget(method, scheme, path string) error {
	if path != "" && path != "*" && path[0] != '/' {
		return fmt.Errorf("%w: invalid :path", errInvalidRequestHeaders)
	}
	// No space or control byte, as HTTP/1's request line has none.
	for i := range len(path) {
		if path[i] <= ' ' || path[i] == 0x7f {
			return fmt.Errorf("%w: invalid :path", errInvalidRequestHeaders)
		}
	}
	if path == "*" && method != fasthttp.MethodOptions {
		return fmt.Errorf("%w: asterisk :path requires OPTIONS", errInvalidRequestHeaders)
	}
	if scheme != "" && !validScheme(scheme) {
		return fmt.Errorf("%w: invalid :scheme", errInvalidRequestHeaders)
	}
	return nil
}

// appendConnectionOptions appends the field names that an HTTP/1 Connection
// field nominates, lowercased, to dst: the fields of those names are the
// connection's as much as the ones every message leaves out, and don't go
// into an HTTP/2 message either (RFC 9110, Section 7.6.1; RFC 9113, Section
// 8.2.2). The names that are left out anyway aren't appended, nor is TE,
// whose "trailers" a request keeps without the nomination HTTP/1 asks for.
func appendConnectionOptions(dst []string, value []byte) []string {
	for len(value) != 0 {
		option := value
		if i := bytes.IndexByte(value, ','); i >= 0 {
			option, value = value[:i], value[i+1:]
		} else {
			value = nil
		}
		option = bytes.Trim(option, " \t")
		switch {
		case len(option) == 0,
			bytes.EqualFold(option, strClose),
			bytes.EqualFold(option, strKeepAlive),
			bytes.EqualFold(option, strTE):
			continue
		}
		name := asciiLower(string(option))
		if name == "host" || isConnectionSpecificHeader(name) {
			continue
		}
		dst = append(dst, name)
	}
	return dst
}

var (
	strClose     = []byte("close")
	strKeepAlive = []byte("keep-alive")
	strTE        = []byte("te")
)

// connectionOptions returns the names that the Connection fields of fields,
// a header's All, nominate, in whichever case those fields are spelled.
func connectionOptions(fields iter.Seq2[[]byte, []byte]) []string {
	var options []string
	for key, value := range fields {
		if bytes.EqualFold(key, strConnection) {
			options = appendConnectionOptions(options, value)
		}
	}
	return options
}

// nominatedBy returns what reports whether a name is one of options: a scan
// for the few names a Connection field has, an index where a message
// nominates many.
func nominatedBy(options []string) func(name string) bool {
	if len(options) <= 8 {
		return func(name string) bool { return slices.Contains(options, name) }
	}
	index := make(map[string]struct{}, len(options))
	for _, option := range options {
		index[option] = struct{}{}
	}
	return func(name string) bool {
		_, ok := index[name]
		return ok
	}
}

var strConnection = []byte("connection")

// dropConnectionOptions removes from fields the ones options nominates, and
// their sizes from headerSize.
func dropConnectionOptions(fields []hpack.HeaderField, options []string, headerSize uint64) ([]hpack.HeaderField, uint64) {
	if len(options) == 0 {
		return fields, headerSize
	}
	nominated := nominatedBy(options)
	kept := fields[:0]
	for _, field := range fields {
		if nominated(field.Name) {
			headerSize -= uint64(len(field.Name) + len(field.Value) + 32)
			continue
		}
		kept = append(kept, field)
	}
	clear(fields[len(kept):])
	return kept, headerSize
}

// protocolName is the protocol a message this package filled in reports.
const protocolName = "HTTP/2"

func isConnectionSpecificHeader(name string) bool {
	switch name {
	case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}
