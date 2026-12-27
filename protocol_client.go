package fasthttp

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ProtocolRoundTripper is a transport installed with
// HostClient.RegisterProtocolTransport that owns multiplexed or otherwise
// protocol-specific connections. ctx is valid only until the call returns.
type ProtocolRoundTripper interface {
	RoundTripWithContext(
		ctx *ProtocolClientContext,
		hc *HostClient,
		req *Request,
		resp *Response,
	) (retry bool, err error)
}

// StreamRoundTripper is implemented by transports that can open a
// bidirectional request stream. ctx is valid only until the call returns.
type StreamRoundTripper interface {
	OpenStreamWithContext(
		ctx *ProtocolClientContext,
		hc *HostClient,
		req *Request,
		resp *Response,
	) (StreamConn, error)
}

// ProtocolTransportCloser is implemented by protocol transports that retain
// idle connections outside HostClient's HTTP/1 connection pool.
type ProtocolTransportCloser interface {
	CloseIdleConnections(hc *HostClient)
}

// RegisterProtocolTransport installs a protocol transport while preserving
// HostClient.Transport as its fallback. It must be called before the
// HostClient is used.
//
// A transport may additionally implement StreamRoundTripper for OpenStream,
// interface{ MinTLSVersion() uint16 } to enforce a minimum TLS version on the
// connections dialed for it, interface{ IdleConnsCount(*HostClient) int } to
// be counted by IdleConnsCount, and ProtocolTransportCloser to release
// per-HostClient state: CloseIdleConnections reaches it, and Client calls it
// for a HostClient it discards. An application that discards a HostClient
// with a protocol transport should call CloseIdleConnections first.
func (c *HostClient) RegisterProtocolTransport(transport ProtocolRoundTripper) error {
	if isNilOrTypedNil(transport) {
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

// ProtocolClientContext supplies one request attempt with its deadline and a
// HostClient-aware connection dialer.
type ProtocolClientContext struct {
	hostClient   *HostClient
	deadline     time.Time
	readTimeout  time.Duration
	writeTimeout time.Duration
}

// Deadline returns the absolute request deadline, if one was configured.
func (ctx *ProtocolClientContext) Deadline() (time.Time, bool) {
	return ctx.deadline, !ctx.deadline.IsZero()
}

// ReadTimeout returns the HostClient read timeout for this request attempt.
func (ctx *ProtocolClientContext) ReadTimeout() time.Duration {
	return ctx.readTimeout
}

// WriteTimeout returns the HostClient write timeout for this request attempt.
func (ctx *ProtocolClientContext) WriteTimeout() time.Duration {
	return ctx.writeTimeout
}

// RoundTripHTTP1 executes the request with HostClient's configured HTTP/1
// transport. Protocol transports use it after a host has previously selected
// HTTP/1 with ALPN.
func (ctx *ProtocolClientContext) RoundTripHTTP1(req *Request, resp *Response) (bool, error) {
	return roundTripHTTP1Fallback(ctx.hostClient, req, resp, ctx.deadline)
}

// AcquireConn reserves one of HostClient's physical connection slots and
// dials a connection. nextProtos is advertised with ALPN for TLS clients.
// The caller owns the returned connection until it calls Close or
// RoundTripHTTP1.
func (ctx *ProtocolClientContext) AcquireConn(nextProtos []string) (*ProtocolClientConn, error) {
	timeout := time.Duration(0)
	if !ctx.deadline.IsZero() {
		timeout = time.Until(ctx.deadline)
		if timeout <= 0 {
			return nil, ErrTimeout
		}
	}

	if err := ctx.hostClient.reserveProtocolConn(timeout); err != nil {
		return nil, err
	}
	// The slot wait counted against the deadline.
	if !ctx.deadline.IsZero() {
		timeout = time.Until(ctx.deadline)
		if timeout <= 0 {
			ctx.hostClient.releaseProtocolConnSlot()
			return nil, ErrTimeout
		}
	}
	conn, negotiatedProtocol, err := ctx.hostClient.dialHostHardWithALPN(timeout, nextProtos)
	if err != nil {
		ctx.hostClient.releaseProtocolConnSlot()
		return nil, err
	}

	return &ProtocolClientConn{
		hostClient:         ctx.hostClient,
		conn:               conn,
		negotiatedProtocol: negotiatedProtocol,
		createdTime:        time.Now(),
		deadline:           ctx.deadline,
	}, nil
}

// MaxConns returns the HostClient's effective connection limit, which
// SetMaxConns may change concurrently.
func (ctx *ProtocolClientContext) MaxConns() int {
	hc := ctx.hostClient
	hc.connsLock.Lock()
	defer hc.connsLock.Unlock()
	return hc.maxConnsLocked()
}

// MaxConnsGrown returns a channel that is closed when SetMaxConns next
// raises the HostClient's connection limit. A request that waits in a
// transport's own queue for a connection it may not dial yet takes the
// channel before it reads the limit, and reads the limit again when the
// channel is closed: HostClient wakes the requests in its own queue, and
// doesn't know of a transport's.
func (ctx *ProtocolClientContext) MaxConnsGrown() <-chan struct{} {
	hc := ctx.hostClient
	hc.connsLock.Lock()
	defer hc.connsLock.Unlock()
	if hc.maxConnsGrown == nil {
		hc.maxConnsGrown = make(chan struct{})
	}
	return hc.maxConnsGrown
}

// PrepareRequest applies to req what Request.Write settles before a request
// goes out: the Host header and request URI derived from the URI, the
// buffered body (a multipart form or POST arguments) and its Content-Length.
// The Authorization derived from the URI is RequestAuthorization's. It returns the buffered body to send (nil for a body
// stream, which is left in place) and the default Content-Type the wire must
// carry when the header has none, as RequestHeader.AppendBytes writes it
// without storing it (nil when none applies).
func (ctx *ProtocolClientContext) PrepareRequest(req *Request) (body, defaultContentType []byte, err error) {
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

// RequestAuthorization appends to dst the Authorization value Request.Write
// makes of the credentials in req's URL, and reports whether it applies. The
// value goes on the wire without being stored in the header. It applies when
// the URL has credentials and the header's first Authorization field, if it
// has one, is empty; it is then the request's only Authorization field. The
// field counts however its name is spelled, since a protocol that writes
// names in one case has one Authorization field to send. Call it after
// PrepareRequest.
func (ctx *ProtocolClientContext) RequestAuthorization(req *Request, dst []byte) ([]byte, bool) {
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

// RequestBodyClosesDuringRead reports whether req's body stream can be closed
// while a Read of it is in progress, which ends that Read: a net.Conn, an
// io.PipeReader, or the reader of NewBoundedStreamReader. A protocol that
// stops an upload whose exchange is over, or past its deadline, closes such a
// stream under the Read it waits in; any other is left to return by itself.
func (ctx *ProtocolClientContext) RequestBodyClosesDuringRead(req *Request) bool {
	return closesDuringRead(req.bodyStream)
}

// prepareBodyStreamLength applies bodyStreamLength's header changes for a
// protocol that frames the body itself.
func (req *Request) prepareBodyStreamLength() error {
	_, err := req.bodyStreamLength()
	return err
}

// RequestBodyReader returns req's body stream bounded to its declared
// Content-Length with Request.Write's rules: a shorter stream fails, bytes
// left over fail (a bare *os.File may have grown and stops at the length),
// and an error returned with the last bytes follows them. Without a declared
// length the stream itself is returned. Call it after PrepareRequest; the
// caller still closes the body stream, the returned reader never does.
func (ctx *ProtocolClientContext) RequestBodyReader(req *Request) io.Reader {
	contentLength := req.Header.ContentLength()
	if req.Header.disableSpecialHeader && req.Header.contentLength != -2 {
		contentLength = req.Header.contentLength
	}
	return sizedBodyStream(req.bodyStream, contentLength)
}

// ProtocolClientConn is a physical connection leased from a HostClient.
type ProtocolClientConn struct {
	hostClient         *HostClient
	conn               net.Conn
	negotiatedProtocol string
	createdTime        time.Time
	deadline           time.Time
	isReleased         atomic.Bool
}

// Conn returns the physical connection.
func (c *ProtocolClientConn) Conn() net.Conn {
	return c.conn
}

// SetResponseProtocol records in h the protocol its response was received
// over, as the HTTP/1 response parser records the version it reads: Protocol
// returns the name, and IsHTTP11 reports whether it is HTTP/1.1.
// ResponseHeader.SetProtocol sets the name alone. An HTTP/1 serialization of
// the response is written as HTTP/1.1 all the same. Like ParseTrailer, this
// reads no connection state.
func (c *ProtocolClientConn) SetResponseProtocol(h *ResponseHeader, protocol []byte) {
	h.SetProtocol(protocol)
	h.noHTTP11 = !bytes.Equal(protocol, strHTTP11)
}

// ParseTrailer records the names of a received Trailer field as the HTTP/1
// response parser does: names accumulate over repeated fields, values already
// in the header section stay there, and a forbidden or invalid name returns
// ErrBadTrailer while the valid names are still recorded. It reads no
// connection state and may be called after the connection closed.
func (c *ProtocolClientConn) ParseTrailer(h *ResponseHeader, trailer []byte) error {
	var set trailerSet
	return h.addParsedTrailers(trailer, &set)
}

// AddReceivedTrailer records a trailer field the peer sent as the HTTP/1
// response parser does: in the trailer section, under its name as it is
// spelled when names aren't normalized. A field that went in with
// ResponseHeader.Add would be filed by the names announced so far, which the
// header compares as they are spelled. ParseTrailer records the field's name,
// and refuses a forbidden one. Like it, this reads no connection state.
func (c *ProtocolClientConn) AddReceivedTrailer(h *ResponseHeader, key, value []byte) {
	h.trailerH = appendArgNormalized(h.trailerH, key, value, h.disableNormalizing)
}

// NegotiatedProtocol returns the TLS ALPN result. It is empty for cleartext
// connections.
func (c *ProtocolClientConn) NegotiatedProtocol() string {
	return c.negotiatedProtocol
}

// Close closes the physical connection and releases its HostClient slot.
func (c *ProtocolClientConn) Close() error {
	if !c.isReleased.CompareAndSwap(false, true) {
		return nil
	}
	err := c.conn.Close()
	c.hostClient.releaseProtocolConnSlot()
	return err
}

// RoundTripHTTP1 transfers the connection to HostClient's HTTP/1 transport.
// The ProtocolClientConn must not be used after this method returns.
func (c *ProtocolClientConn) RoundTripHTTP1(req *Request, resp *Response) (bool, error) {
	if !c.isReleased.CompareAndSwap(false, true) {
		return false, errors.New("fasthttp: protocol client connection is already released")
	}
	if builtIn, ok := c.hostClient.transport().(*transport); ok {
		cc := acquireClientConn(c.conn)
		cc.createdTime = c.createdTime
		return builtIn.roundTripConn(c.hostClient, cc, req, resp, c.deadline)
	}
	// A custom transport cannot adopt an already-dialed connection.
	_ = c.conn.Close()
	c.hostClient.releaseProtocolConnSlot()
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

var protocolClientContextPool sync.Pool

// acquireProtocolClientContext pools the context, which escapes because it is
// only reached through an interface method. Transports must not retain it.
func (c *HostClient) acquireProtocolClientContext(req *Request) *ProtocolClientContext {
	ctx, _ := protocolClientContextPool.Get().(*ProtocolClientContext)
	if ctx == nil {
		ctx = &ProtocolClientContext{}
	}
	*ctx = ProtocolClientContext{
		hostClient:   c,
		readTimeout:  c.ReadTimeout,
		writeTimeout: c.WriteTimeout,
	}
	if req.timeout > 0 {
		ctx.deadline = time.Now().Add(req.timeout)
	}
	return ctx
}

func releaseProtocolClientContext(ctx *ProtocolClientContext) {
	*ctx = ProtocolClientContext{}
	protocolClientContextPool.Put(ctx)
}

func (c *HostClient) tryReserveConnSlot() bool {
	c.connsLock.Lock()
	defer c.connsLock.Unlock()
	if c.connsCount >= c.maxConnsLocked() {
		return false
	}
	c.connsCount++
	return true
}

func (c *HostClient) reserveProtocolConn(reqTimeout time.Duration) error {
	if c.tryReserveConnSlot() {
		return nil
	}
	if c.MaxConnWaitTimeout <= 0 {
		return ErrNoFreeConns
	}

	timeout := c.MaxConnWaitTimeout
	timeoutErr := ErrNoFreeConns
	if reqTimeout > 0 && reqTimeout < timeout {
		timeout = reqTimeout
		timeoutErr = ErrTimeout
	}
	tc := AcquireTimer(timeout)
	defer ReleaseTimer(tc)

	// Wait in the same FIFO as HTTP/1 requests.
	w := &wantConn{ready: make(chan struct{}, 1), slotOnly: true}
	c.queueForIdle(w, false)

	select {
	case <-w.ready:
		return w.err
	case <-tc.C:
		w.cancel(c, ErrTimeout)
		return timeoutErr
	}
}

func (c *HostClient) releaseProtocolConnSlot() {
	// Protocol and HTTP/1 connections share connsCount, so freeing a protocol
	// slot must serve queued waiters too.
	c.decConnsCount()
}

// tryDeliverSlot transfers ownership of one connection slot to a slotOnly
// waiter and reports whether it succeeded.
func (w *wantConn) tryDeliverSlot() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.conn != nil || w.err != nil || w.slotDelivered {
		return false
	}
	w.slotDelivered = true
	close(w.ready)
	return true
}

// protocolIdleConnsCount is IdleConnsCount with a protocol transport.
func (c *HostClient) protocolIdleConnsCount() int {
	c.connsLock.Lock()
	n := len(c.conns)
	c.connsLock.Unlock()

	if counter, ok := c.protocolTransport.(interface{ IdleConnsCount(*HostClient) int }); ok {
		n += counter.IdleConnsCount(c)
	}
	return n
}

// dialHostHardWithALPN is dialHostHard for a protocol transport: the TLS
// configuration of an address offers nextProtos ahead of its own protocols
// and has the transport's minimum version, and the handshake is completed
// here, within the time the dial has, for the protocol it negotiates. The
// addresses and the time are dialEachAddr's, as they are for dialHostHard.
func (c *HostClient) dialHostHardWithALPN(
	dialTimeout time.Duration,
	nextProtos []string,
) (net.Conn, string, error) {
	var negotiated string
	conn, err := c.dialEachAddr(dialTimeout, func(
		addr string, tlsConfig *tls.Config, dialTimeout time.Duration, deadline time.Time,
	) (net.Conn, error) {
		if c.IsTLS {
			tlsConfig = tlsConfig.Clone()
			tlsConfig.NextProtos = mergeNextProtos(nextProtos, tlsConfig.NextProtos)
			if minVersion := protocolMinTLSVersion(c.protocolTransport); tlsConfig.MinVersion < minVersion {
				tlsConfig.MinVersion = minVersion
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

// protocolMinTLSVersion reports the minimum TLS version a protocol transport
// requires for its dialed connections, or zero when it doesn't declare one
// through the optional interface{ MinTLSVersion() uint16 } interface.
func protocolMinTLSVersion(transport ProtocolRoundTripper) uint16 {
	if versioner, ok := transport.(interface{ MinTLSVersion() uint16 }); ok {
		return versioner.MinTLSVersion()
	}
	return 0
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
// It needs a protocol transport that implements StreamRoundTripper, and
// returns ErrProtocolNotSupported without one, or where the transport or
// the server doesn't offer what the request asks for. The http2 package's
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
	customStreamBody, err := c.prepareRequestResponse(req, resp)
	if err != nil {
		return nil, err
	}
	// As after a round trip, resp is left with the caller's setting.
	defer func() { resp.StreamBody = customStreamBody }()

	transport, ok := c.protocolTransport.(StreamRoundTripper)
	if !ok {
		return nil, ErrProtocolNotSupported
	}
	atomic.AddInt32(&c.pendingRequests, 1)
	defer atomic.AddInt32(&c.pendingRequests, -1)
	isConnect := req.Header.IsConnect()
	ctx := c.acquireProtocolClientContext(req)
	stream, err := transport.OpenStreamWithContext(ctx, c, req, resp)
	releaseProtocolClientContext(ctx)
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
	hc, err := c.hostClientForRequest(req)
	if err != nil {
		return nil, err
	}

	defer atomic.AddInt32(&hc.pendingClientRequests, -1)
	return hc.OpenStream(req, resp)
}
