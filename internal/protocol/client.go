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
	Register func(*Host, *Transport[Host, Request, Response, StreamConn]) error
	// TryReserveConn never queues. A successful reservation must be
	// passed to DialReserved, which releases it on every failure.
	TryReserveConn func(*Host, time.Time) bool
	DialReserved   func(*Host, time.Time, []string) (Lease[Request, Response], error)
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

// Retry says what a failed attempt permits. The HostClient owns the
// attempt budget, the request deadline and the caller's retry policy.
type Retry uint8

const (
	NoRetry Retry = iota
	RetryByPolicy
	// RetryUnprocessed lets the default policy replay even a POST. The
	// transport must know that the peer couldn't have processed it.
	RetryUnprocessed
)

// HTTP1 keeps the retry decision of an HTTP/1 RoundTripper.
func HTTP1(retry bool, err error) (Retry, error) {
	if retry {
		return RetryByPolicy, err
	}
	return NoRetry, err
}

// Transport is installed before the HostClient is first used. Its callbacks
// run without the HostClient's connection lock.
//
// ALPN names the transport's protocol, and MinTLSVersion is the lowest TLS
// version it runs on. The names are the transport's to offer: the HostClient
// takes them out of what its own TLS config offers, for the connections it
// dials for HTTP/1. A config whose MaxVersion is below MinTLSVersion is
// dialed without the names the transport asks for.
//
// The config's MinVersion is left as it is, for a server that has only
// HTTP/1 on an older version: the transport refuses a connection that
// negotiated less than it needs. With NoFallback the HostClient speaks
// nothing but the transport's protocol, and MinTLSVersion is the floor of
// what it dials, so that an address without it fails the handshake and the
// next one is tried.
type Transport[Host, Request, Response, StreamConn any] struct {
	RoundTrip            func(Attempt, *Host, *Request, *Response) (Retry, error)
	OpenStream           func(Attempt, *Host, *Request, *Response) (StreamConn, error)
	IdleConnsCount       func(*Host) int
	CloseIdleConnections func(*Host)
	ALPN                 []string
	MinTLSVersion        uint16
	NoFallback           bool
}
