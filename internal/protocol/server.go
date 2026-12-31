package protocol

import "net"

// Server is the ServerHooks table set by fasthttp.
var Server any

// ServerHooks connects a protocol to a server, either on its listeners
// or on a connection that speaks the protocol from its first byte.
type ServerHooks[S, Ctx, Request, Config any] struct {
	Register  func(*S, *Registration[ServerConn[S, Ctx], Request, Config]) error
	ServeConn func(*S, net.Conn, func(ServerConn[S, Ctx], net.Conn) error) error
}

// Registration selects Serve by ALPN or a cleartext connection preface.
// Register copies the selectors and gives the server a copy of its TLS
// config that offers the ALPN names, ahead of FallbackALPN.
//
// MinTLSVersion is the lowest TLS version the protocol runs on. A config
// whose MaxVersion is below it doesn't offer the names. Its MinVersion is
// left as it is, for the clients of other protocols: the protocol refuses
// a connection that negotiated less than it needs.
type Registration[Conn, Request, Config any] struct {
	ALPN                  []string
	FallbackALPN          []string
	CleartextPreface      []byte
	CleartextUpgradeToken string
	MinTLSVersion         uint16
	Serve                 func(Conn, net.Conn) error
	// Upgrade takes over an HTTP/1.1 connection for CleartextUpgradeToken.
	// It gets the request and what HeaderReceived returned for it. If it
	// declines, it must leave the request as it was for HTTP/1 to serve.
	Upgrade func(Conn, net.Conn, *Request, Config) (bool, error)
}

// ServerConn belongs to one connection. Serve and Upgrade wind it down
// once Done closes. A request may be released after they return.
type ServerConn[S, Ctx any] interface {
	Server() *S
	Done() <-chan struct{}
	CleartextPrefaceConsumed() bool

	AcquireRequestCtx(Stream) *Ctx
	AcquireReplacementRequestCtx(Stream, *Ctx) *Ctx
	PreParseMultipartForm(*Ctx) error
	StartHandler(*Ctx)
	HijackRejected(*Ctx) bool
	StartUserValueCleanup(*Ctx)
	ReleaseRequestCtx(*Ctx, func(Stream)) Release
}

// Release reports what became of the context given to ReleaseRequestCtx.
type Release uint8

const (
	// Pooled means no user of the context holds the stream any longer.
	Pooled Release = iota
	// Releasing means the last user will report release through the
	// callback, possibly before ReleaseRequestCtx itself returns.
	Releasing
	// Retained means the application keeps the context indefinitely.
	// There will be no callback.
	Retained
)
