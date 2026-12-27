package protocol

import (
	"net"
	"time"
)

// Client is the ClientHooks table set by fasthttp.
var Client any

// Attempt holds the time a request has for one round trip or stream opening.
// A zero Deadline leaves the request without an overall deadline.
type Attempt struct {
	Deadline     time.Time
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

// ClientHooks lets a transport share the HostClient's connection limit,
// dialer and HTTP/1 fallback. The caller takes MaxConnsGrown before reading
// MaxConns so a change between the check and the wait isn't missed.
type ClientHooks[Host, Request, Response, StreamConn any] struct {
	Register       func(*Host, *Transport[Host, Request, Response, StreamConn]) error
	AcquireConn    func(*Host, time.Time, []string) (Lease[Request, Response], error)
	MaxConns       func(*Host) int
	MaxConnsGrown  func(*Host) <-chan struct{}
	RoundTripHTTP1 func(*Host, *Request, *Response, time.Time) (bool, error)
}

// Lease owns a connection and its HostClient slot until Close or a
// transfer to the HTTP/1 transport with RoundTripHTTP1.
type Lease[Request, Response any] interface {
	Conn() net.Conn
	NegotiatedProtocol() string
	Close() error
	RoundTripHTTP1(*Request, *Response) (bool, error)
}

// Transport is installed before the HostClient is first used. Its callbacks
// run without the HostClient's connection lock.
type Transport[Host, Request, Response, StreamConn any] struct {
	RoundTrip            func(Attempt, *Host, *Request, *Response) (bool, error)
	OpenStream           func(Attempt, *Host, *Request, *Response) (StreamConn, error)
	IdleConnsCount       func(*Host) int
	CloseIdleConnections func(*Host)
	MinTLSVersion        uint16
}
