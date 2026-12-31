// Package protocol connects fasthttp to the protocols that serve its
// requests. The tables are set by fasthttp and taken by the protocol
// packages at initialization. Their type arguments are fasthttp's types,
// which this package can't import.
package protocol

import "io"

// Request and Response are the RequestHooks and ResponseHooks for a
// fasthttp message and its header. None of these hooks needs a connection.
var (
	Request  any
	Response any
)

// RequestHooks applies the request parser's and writer's rules to a
// request a protocol receives or sends.
type RequestHooks[Request, Header any] struct {
	SetProtocol          func(*Header, string)
	ParseURI             func(*Request) error
	Prepare              func(*Request) (body, defaultContentType []byte, err error)
	Authorization        func(*Request, []byte) ([]byte, bool)
	BodyReader           func(*Request) io.Reader
	BodyClosesDuringRead func(*Request) bool
	HeaderTooLargeError  func(error) error
	// ParseTrailer validates the names alone when the header is nil.
	ParseTrailer       func(*Header, []byte) error
	AddReceivedTrailer func(*Header, []byte, []byte)
}

// ResponseHooks applies the response parser's and writer's rules to a
// response a protocol receives or sends.
type ResponseHooks[Response, Header any] struct {
	ServerDate     func() []byte
	HasContentType func(*Header) bool
	HeaderWritten  func(*Response)
	BodyReader     func(*Response) io.Reader
	// CloseBodyStream closes the stream on its reader's goroutine.
	// TakeBodyStream detaches it for a close on another goroutine.
	CloseBodyStream      func(*Response) error
	TakeBodyStream       func(*Response) func() error
	InterruptBodyStream  func(*Response) (func() error, bool)
	BodyStreamPanicError func(any) error
	SetProtocol          func(*Header, string)
	// ParseTrailer validates the names alone when the header is nil.
	ParseTrailer       func(*Header, []byte) error
	AddReceivedTrailer func(*Header, []byte, []byte)
}
