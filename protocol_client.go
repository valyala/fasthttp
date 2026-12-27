package fasthttp

import (
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp/internal/protocol"
)

type (
	protocolTransport = protocol.Transport[HostClient, Request, Response, StreamConn]
	protocolAttempt   = protocol.Attempt
	protocolLease     = protocol.Lease[Request, Response]
)

func init() { //nolint:gochecknoinits // the protocol packages take the table at initialization
	protocol.Client = protocol.ClientHooks[HostClient, Request, Response, StreamConn]{
		Register:       (*HostClient).registerProtocolTransport,
		TryReserveConn: (*HostClient).tryReserveConnSlot,
		DialReserved:   (*HostClient).dialReservedProtocolConn,
		MaxConns:       (*HostClient).protocolMaxConns,
		MaxConnsGrown:  (*HostClient).protocolMaxConnsGrown,
		RoundTripHTTP1: roundTripHTTP1Fallback,
	}
}

// registerProtocolTransport leaves HostClient.Transport as the HTTP/1 fallback.
func (c *HostClient) registerProtocolTransport(transport *protocolTransport) error {
	if transport == nil || transport.RoundTrip == nil {
		return errors.New("fasthttp: protocol transport is nil")
	}
	if c.protocolTransport != nil {
		return errors.New("fasthttp: protocol transport is already registered")
	}
	if atomic.LoadInt32(&c.pendingRequests) != 0 || c.ConnsCount() != 0 {
		return errors.New("fasthttp: cannot register a protocol transport after use")
	}
	c.protocolTransport = transport
	return nil
}

// dialReservedProtocolConn dials within the remaining request time. On
// success the lease owns the slot until Close or RoundTripHTTP1.
func (c *HostClient) dialReservedProtocolConn(deadline time.Time, nextProtos []string) (protocolLease, error) {
	// The slot wait counted against the deadline.
	var timeout time.Duration
	if !deadline.IsZero() {
		timeout = time.Until(deadline)
		if timeout <= 0 {
			c.releaseProtocolConnSlot()
			return nil, ErrTimeout
		}
	}
	conn, negotiatedProtocol, err := c.dialHostHardWithALPN(timeout, nextProtos)
	if err != nil {
		c.releaseProtocolConnSlot()
		return nil, err
	}

	return &protocolClientConn{
		hostClient:         c,
		conn:               conn,
		negotiatedProtocol: negotiatedProtocol,
		createdTime:        time.Now(),
		deadline:           deadline,
	}, nil
}

// protocolMaxConns returns the HostClient's effective connection limit, which
// SetMaxConns may change concurrently.
func (c *HostClient) protocolMaxConns() int {
	c.connsLock.Lock()
	defer c.connsLock.Unlock()
	return c.maxConnsLocked()
}

// protocolMaxConnsGrown returns a channel that is closed when SetMaxConns next
// raises the HostClient's connection limit. A request that waits in a
// transport's own queue for a connection it may not dial yet takes the
// channel before it reads the limit, and reads the limit again when the
// channel is closed: HostClient wakes the requests in its own queue, and
// doesn't know of a transport's.
func (c *HostClient) protocolMaxConnsGrown() <-chan struct{} {
	c.connsLock.Lock()
	defer c.connsLock.Unlock()
	if c.maxConnsGrown == nil {
		c.maxConnsGrown = make(chan struct{})
	}
	return c.maxConnsGrown
}

// protocolClientConn is a physical connection leased from a HostClient.
type protocolClientConn struct {
	hostClient         *HostClient
	conn               net.Conn
	negotiatedProtocol string
	createdTime        time.Time
	deadline           time.Time
	isReleased         atomic.Bool
}

// Conn returns the physical connection.
func (c *protocolClientConn) Conn() net.Conn {
	return c.conn
}

// NegotiatedProtocol returns the TLS ALPN result. It is empty for cleartext
// connections.
func (c *protocolClientConn) NegotiatedProtocol() string {
	return c.negotiatedProtocol
}

// Close closes the physical connection and releases its HostClient slot.
func (c *protocolClientConn) Close() error {
	if !c.isReleased.CompareAndSwap(false, true) {
		return nil
	}
	err := c.conn.Close()
	c.hostClient.releaseProtocolConnSlot()
	return err
}

// RoundTripHTTP1 transfers the connection to HostClient's HTTP/1 transport.
// The protocolClientConn must not be used after this method returns.
func (c *protocolClientConn) RoundTripHTTP1(req *Request, resp *Response) (bool, error) {
	if !c.isReleased.CompareAndSwap(false, true) {
		return false, errors.New("fasthttp: protocol client connection is already released")
	}
	if _, ok := c.hostClient.transport().(*transport); ok {
		// The connection joins the HostClient's idle connections with the
		// slot it has, and the request takes it from there as any HTTP/1
		// request takes one: the transport's RoundTrip stays as it is.
		cc := acquireClientConn(c.conn)
		cc.createdTime = c.createdTime
		c.hostClient.releaseConn(cc)
	} else {
		// A custom transport cannot adopt an already-dialed connection.
		_ = c.conn.Close()
		c.hostClient.releaseProtocolConnSlot()
	}
	return roundTripHTTP1Fallback(c.hostClient, req, resp, c.deadline)
}

// roundTripHTTP1Fallback runs the request on the HTTP/1 transport with the
// deadline's remaining time as the request timeout.
func roundTripHTTP1Fallback(hc *HostClient, req *Request, resp *Response, deadline time.Time) (bool, error) {
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, ErrTimeout
		}
		original := req.timeout
		req.timeout = remaining
		defer func() { req.timeout = original }()
	}
	return hc.transport().RoundTrip(hc, req, resp)
}

// protocolAttempt takes the timeouts before the transport starts waiting
// for a stream. The same deadline applies to the wait, dial and exchange.
func (c *HostClient) protocolAttempt(req *Request) protocolAttempt {
	a := protocolAttempt{ReadTimeout: c.ReadTimeout, WriteTimeout: c.WriteTimeout}
	if req.timeout > 0 {
		a.Deadline = time.Now().Add(req.timeout)
	}
	return a
}

// roundTripProtocol records which method the response answers, as the
// HTTP/1 parser does. The transport can hand the request back as soon as
// the response starts streaming.
func (c *HostClient) roundTripProtocol(req *Request, resp *Response) (protocol.Retry, error) {
	isHead, isConnect := req.Header.IsHead(), req.Header.IsConnect()
	retry, err := c.protocolTransport.RoundTrip(c.protocolAttempt(req), c, req, resp)
	resp.headResponse, resp.connectResponse = isHead, isConnect
	return retry, err
}

// tryReserveConnSlot claims a physical connection slot without queuing.
// The wait for connsLock counts against the caller's capacity wait.
func (c *HostClient) tryReserveConnSlot(waitDeadline time.Time) bool {
	c.connsLock.Lock()
	defer c.connsLock.Unlock()
	if c.connsCount >= c.maxConnsLocked() || !waitDeadline.IsZero() && !time.Now().Before(waitDeadline) {
		return false
	}
	c.connsCount++
	return true
}

func (c *HostClient) releaseProtocolConnSlot() {
	// Protocol and HTTP/1 connections share connsCount, so freeing a protocol
	// slot must serve queued waiters too.
	c.decConnsCount()
}

// protocolIdleConnsCount is IdleConnsCount with a protocol transport.
func (c *HostClient) protocolIdleConnsCount() int {
	c.connsLock.Lock()
	n := len(c.conns)
	c.connsLock.Unlock()

	if count := c.protocolTransport.IdleConnsCount; count != nil {
		n += count(c)
	}
	return n
}

// dialHostHardWithALPN is dialHostHard for a protocol transport: the TLS
// configuration of an address offers nextProtos ahead of its own protocols,
// and the handshake is completed here, within the time the dial has, for
// the protocol it negotiates. The addresses and the time are dialEachAddr's,
// as they are for dialHostHard.
//
// The configuration keeps its TLS versions, for a server that has only
// HTTP/1 on an old one: the transport refuses a connection that negotiated
// less than its protocol needs. One that can't negotiate that version is
// dialed as it is, without nextProtos. A transport without a fallback has
// its version as the floor instead, whatever the configuration allows.
func (c *HostClient) dialHostHardWithALPN(
	dialTimeout time.Duration,
	nextProtos []string,
) (net.Conn, string, error) {
	var negotiated string
	conn, err := c.dialEachAddr(dialTimeout, func(
		addr string, tlsConfig *tls.Config, dialTimeout time.Duration, deadline time.Time,
	) (net.Conn, error) {
		p := c.protocolTransport
		noFallback := p != nil && p.NoFallback
		if c.IsTLS && (noFallback || p == nil || tlsConfig.MaxVersion == 0 || tlsConfig.MaxVersion >= p.MinTLSVersion) {
			tlsConfig = tlsConfig.Clone()
			tlsConfig.NextProtos = mergeNextProtos(nextProtos, tlsConfig.NextProtos)
			if noFallback && tlsConfig.MinVersion < p.MinTLSVersion {
				tlsConfig.MinVersion = p.MinTLSVersion
			}
		}
		conn, err := dialAddr(addr, c.Dial, c.DialTimeout, c.DialDualStack, c.IsTLS, tlsConfig, dialTimeout, c.WriteTimeout)
		if err != nil || !c.IsTLS {
			return conn, err
		}
		if negotiated, err = finishTLSHandshake(conn, deadline); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	})
	// Unwrapped, as dialHostHard returns it: callers compare with ==.
	return conn, negotiated, err
}

// finishTLSHandshake completes the handshake on an already-dialed TLS
// connection and returns the negotiated ALPN protocol.
func finishTLSHandshake(conn net.Conn, deadline time.Time) (string, error) {
	tlsConnection, ok := conn.(tlsConn)
	if !ok {
		return "", errors.New("fasthttp: TLS dial returned a connection without handshake support")
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return "", err
	}
	if err := tlsConnection.Handshake(); err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return "", ErrTLSHandshakeTimeout
		}
		return "", err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return "", err
	}
	return tlsConnection.ConnectionState().NegotiatedProtocol, nil
}

// withoutProtocolALPN takes the names of the transport's protocol out of
// what config offers, in a list of its own: config has the caller's. The
// transport offers them itself, on the connections it dials. One that the
// HostClient dials for HTTP/1 would otherwise be written to as HTTP/1 after
// a server chose the protocol for it.
func (c *HostClient) withoutProtocolALPN(config *tls.Config) {
	p := c.protocolTransport
	if p == nil || !slices.ContainsFunc(config.NextProtos, func(name string) bool { return slices.Contains(p.ALPN, name) }) {
		return
	}
	config.NextProtos = slices.DeleteFunc(slices.Clone(config.NextProtos), func(name string) bool {
		return slices.Contains(p.ALPN, name)
	})
}

func mergeNextProtos(preferred, existing []string) []string {
	merged := make([]string, 0, len(preferred)+len(existing))
	for _, protocol := range preferred {
		if protocol != "" && !slices.Contains(merged, protocol) {
			merged = append(merged, protocol)
		}
	}
	for _, protocol := range existing {
		if protocol != "" && !slices.Contains(merged, protocol) {
			merged = append(merged, protocol)
		}
	}
	return merged
}

// OpenStream opens a bidirectional request stream using the configured
// transport. resp must be non-nil and remains owned by the caller for the
// stream lifetime.
//
// It returns ErrProtocolNotSupported without a protocol transport, or
// when the transport or server lacks the requested protocol. The http2 package's
// transport opens an extended CONNECT (RFC 8441): the request is a CONNECT
// whose protocol Header.SetConnectProtocol names, without a body, and both
// ClientConfig.EnableExtendedConnect and the server's SETTINGS have to
// allow it.
//
// OpenStream returns when the response's header has arrived. With a 2xx the
// stream is open: resp holds the header, and the returned StreamConn reads
// and writes the stream's bytes until its Close, which the caller owes it.
// Any other response is an error, with what the server answered in resp. The
// request's timeout, and the HostClient's ReadTimeout and WriteTimeout,
// bound the opening only; an open stream has the deadlines its StreamConn is
// given.
func (c *HostClient) OpenStream(req *Request, resp *Response) (StreamConn, error) {
	if resp == nil {
		return nil, errors.New("fasthttp: OpenStream response cannot be nil")
	}
	_, stream, err := c.roundTrip(req, resp, true)
	return stream, err
}

func (c *HostClient) openProtocolStream(req *Request, resp *Response, customStreamBody bool) (StreamConn, error) {
	// As after a round trip, resp is left with the caller's setting.
	defer func() { resp.StreamBody = customStreamBody }()

	transport := c.protocolTransport
	if transport == nil || transport.OpenStream == nil {
		return nil, ErrProtocolNotSupported
	}
	atomic.AddInt32(&c.pendingRequests, 1)
	defer atomic.AddInt32(&c.pendingRequests, -1)
	isConnect := req.Header.IsConnect()
	stream, err := transport.OpenStream(c.protocolAttempt(req), c, req, resp)
	// As readLimitBody records it for HTTP/1.
	resp.connectResponse = isConnect
	return stream, err
}

// OpenStream opens a bidirectional request stream using the HostClient selected
// from req's URI.
//
// Per-host clients are created lazily, so the Client.ConfigureClient hook that
// installs a protocol transport on them must be set before the first request.
func (c *Client) OpenStream(req *Request, resp *Response) (StreamConn, error) {
	if req == nil {
		panic("BUG: req cannot be nil")
	}
	if len(req.URI().Host()) == 0 {
		return nil, ErrorInvalidURI
	}
	return c.do(req, resp, true)
}
