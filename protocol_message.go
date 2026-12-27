package fasthttp

import (
	"io"

	"github.com/valyala/fasthttp/internal/protocol"
)

func init() { //nolint:gochecknoinits // the protocol packages take the tables at initialization
	protocol.Request = protocol.RequestHooks[Request, RequestHeader]{
		SetProtocol:          setRequestProtocol,
		ParseURI:             (*Request).parseURI,
		Prepare:              prepareProtocolRequest,
		Authorization:        protocolRequestAuthorization,
		BodyReader:           protocolRequestBodyReader,
		BodyClosesDuringRead: protocolRequestBodyClosesDuringRead,
		HeaderTooLargeError:  protocolHeaderTooLargeError,
		ParseTrailer:         parseRequestTrailer,
		AddReceivedTrailer:   addReceivedRequestTrailer,
	}
	protocol.Response = protocol.ResponseHooks[Response, ResponseHeader]{
		ServerDate:           protocolServerDate,
		HasContentType:       hasResponseContentType,
		HeaderWritten:        protocolResponseHeaderWritten,
		BodyReader:           protocolResponseBodyReader,
		CloseBodyStream:      closeResponseBodyStream,
		TakeBodyStream:       takeResponseBodyStream,
		InterruptBodyStream:  interruptResponseBodyStream,
		BodyStreamPanicError: protocolBodyStreamPanicError,
		SetProtocol:          setResponseProtocol,
		ParseTrailer:         parseResponseTrailer,
		AddReceivedTrailer:   addReceivedResponseTrailer,
	}
}

// protocolHeaderTooLargeError returns the error HTTP/1 reports for a request header
// the server won't read in full, wrapping cause, so a protocol's oversized
// request reaches Server.ErrorHandler as the same *ErrSmallBuffer (default
// response 431).
func protocolHeaderTooLargeError(cause error) error {
	return &ErrSmallBuffer{error: cause}
}

// protocolBodyStreamPanicError returns the error HTTP/1 reports for a response body
// stream whose Read or Close panicked, so a protocol's recovered panic reaches
// logs as the same *ErrBodyStreamWritePanic.
func protocolBodyStreamPanicError(recovered any) error {
	return newBodyStreamWritePanic(recovered)
}

// parseRequestTrailer records the names of a received Trailer field as the HTTP/1
// request parser does: names accumulate over repeated fields, values already
// in the header section stay there, and a forbidden or invalid name returns
// ErrBadTrailer while the valid names are still recorded.
func parseRequestTrailer(h *RequestHeader, trailer []byte) error {
	if h == nil {
		h = &RequestHeader{}
	}
	var set trailerSet
	return h.addParsedTrailers(trailer, &set)
}

// addReceivedRequestTrailer records a trailer field the peer sent as the HTTP/1
// request parser does: in the trailer section, where the header getters skip
// it and PeekTrailer and PeekAllTrailer return it. A field that went in with
// RequestHeader.Add would read as one the application set, and so stand in
// for a header the request doesn't have. parseRequestTrailer records the field's
// name, and refuses a forbidden one.
func addReceivedRequestTrailer(h *RequestHeader, key, value []byte) {
	h.trailerH = appendArgNormalized(h.trailerH, key, value, h.disableNormalizing)
	h.trailerH[len(h.trailerH)-1].receivedTrailer = true
}

// protocolResponseBodyReader returns resp's body stream bounded to its declared
// Content-Length with Response.Write's rules: a shorter stream fails, bytes
// left over fail (a bare *os.File may have grown and stops at the length),
// and an error returned with the last bytes follows them. Without a declared
// length the stream itself is returned. The caller still closes the body
// stream; the returned reader never does.
func protocolResponseBodyReader(resp *Response) io.Reader {
	return sizedBodyStream(resp.bodyStream, resp.Header.ContentLength())
}

// hasResponseContentType reports whether h has a Content-Type of its own, where
// ResponseHeader.ContentType returns the default in the place of one that is
// missing. A protocol that leaves the default out of a response without a
// body asks here, and reads nothing else of the header for it: a body
// writer that already runs may be setting a trailer.
func hasResponseContentType(h *ResponseHeader) bool {
	return len(h.contentType) != 0
}

// protocolResponseHeaderWritten tells resp that its header block is out and its
// streamed body follows, as Response.Write has it while it writes one. A
// trailer that the body's producer announces from then on follows the body
// with the values it is given; the fields of that name which the header
// section has went out with the block, and stay there. The protocol calls
// it before it starts to read the body.
func protocolResponseHeaderWritten(resp *Response) {
	resp.Header.written = true
}

// closeResponseBodyStream is the pump's Close. Taking and calling the
// function here keeps it on the stack when the caller is another package.
func closeResponseBodyStream(resp *Response) error {
	if closeStream := takeResponseBodyStream(resp); closeStream != nil {
		return closeStream()
	}
	return nil
}

// takeResponseBodyStream takes resp's body stream from it and returns the
// function that closes the stream, nil when resp has no stream. It is for a
// stream no Read of the caller's is in progress on, read to its end or not at
// all. The close is the caller's from then on: resp won't close the stream
// when it is reset, whether the function has run or not, failed or panicked.
//
// Run the function off the connection loop. It waits for any compressor
// and any body writer already using the response. When dropping a body,
// call StartUserValueCleanup first so either can depend on a user value.
func takeResponseBodyStream(resp *Response) func() error {
	bodyStream := resp.bodyStream
	if bodyStream == nil {
		return nil
	}
	resp.bodyStream = nil
	return func() error { return discardBodyStream(bodyStream) }
}

// interruptResponseBodyStream takes resp's stream if it permits Close
// during Read. Otherwise it returns false and leaves the stream for the
// reader to close. StartUserValueCleanup must be able to run independently
// of both the reader and the returned function. Call the latter off the
// connection loop, without holding any lock the reader needs.
//
// For a compressed body, interrupt closes the output pipe and interrupts
// the original Read where possible. It waits for the compressor to finish
// using the source, including any WriteTo and CloseWithError, and reports
// recovered panics as *ErrBodyStreamWritePanic. No Close can guarantee
// that arbitrary application code will return.
func interruptResponseBodyStream(resp *Response) (interrupt func() error, ok bool) {
	switch bodyStream := resp.bodyStream.(type) {
	case *compressedBodyStream:
		resp.bodyStream = nil
		return bodyStream.interrupt, true
	case *boundedCompressedBodyStream:
		resp.bodyStream = nil
		return bodyStream.interrupt, true
	}
	if !closesDuringRead(resp.bodyStream) {
		return nil, false
	}
	bodyStream := resp.bodyStream
	resp.bodyStream = nil
	return func() error { return closeBodyStreamReader(bodyStream, nil) }, true
}

// protocolServerDate returns the Server's cached RFC 1123 Date header value. The
// returned bytes are read-only and remain valid until the next cache refresh.
func protocolServerDate() []byte {
	serverDateOnce.Do(updateServerDate)
	line := *serverDateLine.Load()
	return line[len(strDate)+len(": ") : len(line)-len(strCRLF)]
}

// prepareProtocolRequest applies to req what Request.Write settles before a request
// goes out: the Host header and request URI derived from the URI, the
// buffered body (a multipart form or POST arguments) and its Content-Length.
// The URL credentials are handled by protocolRequestAuthorization.
// It returns the buffered body to send (nil for a body
// stream, which is left in place) and the default Content-Type the wire must
// carry when the header has none, as RequestHeader.AppendBytes writes it
// without storing it (nil when none applies).
func prepareProtocolRequest(req *Request) (body, defaultContentType []byte, err error) {
	body, postArgs, err := req.prepareForWrite()
	if err != nil {
		return nil, nil, err
	}
	if postArgs {
		req.postArgsUsed += len(body)
	}
	header := &req.Header
	if req.bodyStream != nil {
		if err := req.prepareBodyStreamLength(); err != nil {
			return nil, nil, err
		}
	} else {
		hasBody := len(body) != 0 || !header.ignoreBody()
		if header.disableSpecialHeader {
			if err := header.setRawBodyFraming(len(body), hasBody); err != nil {
				return nil, nil, err
			}
		} else if hasBody || header.contentLength > 0 || len(peekArgBytes(header.h, strTransferEncoding)) > 0 {
			header.SetContentLength(len(body))
		}
	}
	if !header.noDefaultContentType && !header.disableSpecialHeader &&
		len(header.ContentType()) == 0 && header.ContentLength() > 0 {
		defaultContentType = strDefaultContentType
		if postArgs {
			// The form content type, as writePostArgs has it.
			defaultContentType = strPostArgsContentType
		}
	}
	if req.bodyStream != nil {
		return nil, defaultContentType, nil
	}
	return body, defaultContentType, nil
}

// protocolRequestAuthorization appends to dst the Authorization value Request.Write
// makes of the credentials in req's URL, and reports whether it applies. The
// value goes on the wire without being stored in the header. It applies when
// the URL has credentials and the header's first Authorization field, if it
// has one, is empty; it is then the request's only Authorization field. The
// field counts however its name is spelled, since a protocol that writes
// names in one case has one Authorization field to send. Call it after
// prepareProtocolRequest.
func protocolRequestAuthorization(req *Request, dst []byte) ([]byte, bool) {
	if !req.parsedURI || len(req.uri.username) == 0 {
		return dst, false
	}
	for i := range req.Header.h {
		if caseInsensitiveCompare(req.Header.h[i].key, strAuthorization) {
			if len(req.Header.h[i].value) != 0 {
				return dst, false
			}
			break
		}
	}
	return req.basicAuth(dst), true
}

// protocolRequestBodyClosesDuringRead reports whether req's body stream can be closed
// while a Read of it is in progress, which ends that Read: a net.Conn, an
// io.PipeReader, or the reader of NewBoundedStreamReader. A protocol that
// stops an upload whose exchange is over, or past its deadline, closes such a
// stream under the Read it waits in; any other is left to return by itself.
func protocolRequestBodyClosesDuringRead(req *Request) bool {
	return closesDuringRead(req.bodyStream)
}

// prepareBodyStreamLength applies bodyStreamLength's header changes for a
// protocol that frames the body itself.
func (req *Request) prepareBodyStreamLength() error {
	_, err := req.bodyStreamLength()
	return err
}

// protocolRequestBodyReader returns req's body stream bounded to its declared
// Content-Length with Request.Write's rules: a shorter stream fails, bytes
// left over fail (a bare *os.File may have grown and stops at the length),
// and an error returned with the last bytes follows them. Without a declared
// length the stream itself is returned. Call it after prepareProtocolRequest; the
// caller still closes the body stream, the returned reader never does.
func protocolRequestBodyReader(req *Request) io.Reader {
	contentLength := req.Header.ContentLength()
	if req.Header.disableSpecialHeader && req.Header.contentLength != -2 {
		contentLength = req.Header.contentLength
	}
	return sizedBodyStream(req.bodyStream, contentLength)
}

// setRequestProtocol records how a request arrived. A message received on
// a multiplexed stream keeps its version for the handler but is written as
// HTTP/1.1 when relayed. A version set by the application goes out as set.
func setRequestProtocol(h *RequestHeader, version string) {
	h.SetProtocol(version)
	h.multiplexed = isMultiplexedProtocol(h.protocol)
}

// setResponseProtocol records the version as the response parser does,
// including what IsHTTP11 reports. ResponseHeader.SetProtocol sets only
// the version string.
func setResponseProtocol(h *ResponseHeader, version string) {
	h.SetProtocol(s2b(version))
	h.noHTTP11 = version != "HTTP/1.1"
	h.multiplexed = isMultiplexedProtocol(h.protocol)
}

// parseResponseTrailer records the names of a received Trailer field as the HTTP/1
// response parser does: names accumulate over repeated fields, values already
// in the header section stay there, and a forbidden or invalid name returns
// ErrBadTrailer while the valid names are still recorded. It reads no
// connection state and may be called after the connection closed.
func parseResponseTrailer(h *ResponseHeader, trailer []byte) error {
	if h == nil {
		h = &ResponseHeader{}
	}
	var set trailerSet
	return h.addParsedTrailers(trailer, &set)
}

// addReceivedResponseTrailer records a trailer field the peer sent as the HTTP/1
// response parser does: in the trailer section, under its name as it is
// spelled when names aren't normalized. A field that went in with
// ResponseHeader.Add would be filed by the names announced so far, which the
// header compares as they are spelled. parseResponseTrailer records the field's name,
// and refuses a forbidden one. Like it, this reads no connection state.
func addReceivedResponseTrailer(h *ResponseHeader, key, value []byte) {
	h.trailerH = appendArgNormalized(h.trailerH, key, value, h.disableNormalizing)
}
