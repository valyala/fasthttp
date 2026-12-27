package protocol

// Stream serves the operations a handler can ask of its request's stream.
// The protocol copies what it needs of the arguments before returning.
type Stream interface {
	EarlyHints(links [][]byte) error
	// options is a *fasthttp.PushOptions and may be a typed nil.
	Push(target string, options any) error
	// handler is a non-nil fasthttp.StreamHandler.
	AcceptStream(handler any) error
}
