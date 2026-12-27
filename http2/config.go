package http2

import (
	"crypto/tls"
	"errors"
	"net"
	"reflect"
	"time"

	"github.com/valyala/fasthttp"
)

const (
	clientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

	defaultMaxConcurrentStreams    = 250
	defaultMaxHeaderListSize       = 64 << 10
	defaultHeaderTableSize         = 4096
	defaultMaxFrameSize            = 16 << 10
	defaultWriteBufferSize         = 64 << 10
	defaultReadBufferSize          = 16 << 10
	defaultConnectionWindowSize    = 4 << 20
	defaultStreamWindowSize        = 1 << 20
	defaultInitialWindowSize       = 65535 // RFC 9113, Section 6.9.2
	defaultBufferedRequestBodySize = 128 << 20
	defaultMaxRapidResetsPerSecond = 1000
	maxQueuedCommands              = 256
	maxPromisedStreams             = 16
	maxConfiguredConcurrentStreams = 1 << 20
	maxConfiguredHeaderListSize    = 64 << 20
	maxConfiguredHeaderTableSize   = 64 << 20
	maxFrameSizeLimit              = 1<<24 - 1 // RFC 9113, Section 6.5.2
)

// defaultWriteByteTimeout bounds one write to the connection, not a whole
// message: a peer has this long to take in about a write buffer.
const defaultWriteByteTimeout = 15 * time.Second

// defaultPingTimeout is how long a health-check or shutdown PING may stay
// unanswered.
const defaultPingTimeout = 15 * time.Second

// defaultPrefaceTimeout bounds the wait for the client preface when the
// server's read and idle timeouts are zero.
const defaultPrefaceTimeout = 10 * time.Second

// flushCoalesceTimeout limits a flush's wait for the handlers started in its
// batch. A short wait lets fast handlers share a write; a long one is latency
// to a finished response whose batch has a slower handler in it.
const flushCoalesceTimeout = 100 * time.Microsecond

// ClientMode selects how an HTTP/2 transport negotiates a connection.
type ClientMode uint8

const (
	// PreferHTTP2 offers h2 and http/1.1 over TLS, with the TLS versions
	// of HostClient.TLSConfig: a server that has only HTTP/1.1 on an older
	// version is still reached, and a connection that negotiates h2 below
	// TLS 1.2 fails. A connection that negotiated HTTP/1.1 goes to the
	// idle connections of the built-in HTTP/1 transport, where the request
	// takes one. A custom RoundTripper handles fallback with its own
	// connection. An h2 in the config's own NextProtos is left out of the
	// connections the HostClient dials for HTTP/1.
	PreferHTTP2 ClientMode = iota
	// RequireHTTP2 fails when TLS ALPN doesn't select h2. It dials with
	// TLS 1.2 as the minimum version, whatever HostClient.TLSConfig
	// allows, so that an address without it fails the handshake and the
	// HostClient's next address is tried.
	RequireHTTP2
	// PriorKnowledge sends the HTTP/2 connection preface immediately on a
	// cleartext connection. It must only be used for known HTTP/2 origins.
	PriorKnowledge
)

// PushHandler decides whether promised requests are accepted and handles
// accepted push responses. Request and response values are only valid for the
// duration of the callback that receives them.
type PushHandler interface {
	// Accept reports whether the push promised on parent's stream is taken.
	// It runs on the connection's read loop and must not block.
	Accept(parent, promised *fasthttp.Request) bool
	// Handle receives an accepted push's complete response, on its own
	// goroutine. A push it hasn't returned from counts toward the
	// connection's limit on pushes, ClientConfig.MaxConcurrentStreams: with
	// that many arriving or being handled, further promises are canceled.
	Handle(promised *fasthttp.Request, response *fasthttp.Response)
}

// ClientConfig controls HTTP/2 client negotiation, limits, and optional
// protocol extensions. The zero value prefers HTTP/2 for TLS origins and uses
// ordinary HTTP/1 for cleartext origins.
type ClientConfig struct {
	// Mode selects how connections negotiate HTTP/2. See the ClientMode
	// constants. The zero value is PreferHTTP2.
	Mode ClientMode

	// MaxConcurrentStreams caps the concurrent requests multiplexed on one
	// connection before an additional connection is dialed. The effective cap
	// is the smaller of this value and the peer's SETTINGS_MAX_CONCURRENT_STREAMS.
	// Zero means 250.
	MaxConcurrentStreams uint32

	// MaxHeaderListSize advertises SETTINGS_MAX_HEADER_LIST_SIZE: the maximum
	// decompressed size, in bytes, of a response header block, counting 32
	// bytes of overhead per field. Zero means 64 KiB, raised to
	// HostClient.ReadBufferSize when that is larger.
	MaxHeaderListSize uint32

	// MaxDecoderHeaderTableSize advertises SETTINGS_HEADER_TABLE_SIZE: the
	// HPACK dynamic table memory this client offers the server's encoder.
	// Zero means 4096 bytes.
	MaxDecoderHeaderTableSize uint32

	// MaxEncoderHeaderTableSize caps the HPACK dynamic table memory this
	// client's encoder uses, regardless of the larger value the server may
	// offer. Zero means 4096 bytes.
	MaxEncoderHeaderTableSize uint32

	// MaxReadFrameSize advertises SETTINGS_MAX_FRAME_SIZE: the largest frame
	// payload this client accepts. Values must stay within RFC 9113's
	// 16384..16777215 range. Zero means 16384.
	MaxReadFrameSize uint32

	// MaxResponseBufferPerConnection is the connection-level flow-control
	// window: the response bytes the server may send before the client
	// acknowledges consuming them. Zero means 4 MiB; values below 65535 are
	// rejected.
	MaxResponseBufferPerConnection int32

	// MaxResponseBufferPerStream is the per-stream flow-control window
	// advertised through SETTINGS_INITIAL_WINDOW_SIZE. Zero means 1 MiB.
	MaxResponseBufferPerStream int32

	// ReadIdleTimeout enables a health-check PING when no frame arrives on
	// the connection for this long. Zero disables the health check.
	ReadIdleTimeout time.Duration

	// PingTimeout bounds the wait for a health-check PING. Any frame
	// answers a ReadIdleTimeout check. An unanswered check closes the
	// connection.
	//
	// A read timeout or request deadline can also trigger a PING if no
	// frame arrived since the request was sent. The connection takes no
	// new requests until the server acknowledges the probe. The client
	// then waits for HEADERS or DATA before sending another timeout probe.
	// WriteByteTimeout separately bounds the wait to start writing the probe.
	//
	// Zero means 15 seconds for an idle check and HostClient.ReadTimeout
	// bounded to 1 through 15 seconds for a timeout probe.
	PingTimeout time.Duration

	// WriteByteTimeout bounds each write to the connection, of at most two
	// write buffers; one that doesn't complete in time tears the connection
	// down. It also bounds how long a request waits for space in the
	// connection's write queue, which a request deadline never cuts short.
	// It is a limit on the connection, not a deadline for an upload:
	// HostClient.WriteTimeout bounds one request's write phase, the reads of
	// a body stream that can be closed under a Read included.
	// Zero falls back to HostClient.WriteTimeout, then to 15 seconds.
	WriteByteTimeout time.Duration

	// EnableExtendedConnect allows OpenStream to use RFC 8441 extended
	// CONNECT when the server advertises support for it.
	EnableExtendedConnect bool

	// PushHandler accepts and consumes server pushes (RFC 9113, Section 8.4).
	// When nil, push is disabled through SETTINGS_ENABLE_PUSH=0 and any
	// PUSH_PROMISE is a connection error. An accepted push whose response
	// doesn't arrive is bounded by HostClient.ReadTimeout; without one it
	// stays, as a request would, until CloseIdleConnections.
	PushHandler PushHandler
}

type clientConfig struct {
	mode                  ClientMode
	maxConcurrentStreams  uint32
	maxHeaderListSize     uint32
	maxDecoderTableSize   uint32
	maxEncoderTableSize   uint32
	maxReadFrameSize      uint32
	connectionWindowSize  int32
	streamWindowSize      int32
	readIdleTimeout       time.Duration
	pingTimeout           time.Duration
	probeTimeout          time.Duration
	writeByteTimeout      time.Duration
	enableExtendedConnect bool
	pushHandler           PushHandler
}

func normalizeClientConfig(hc *fasthttp.HostClient, cfg *ClientConfig) (clientConfig, error) {
	if cfg.Mode > PriorKnowledge {
		return clientConfig{}, errors.New("http2: invalid client mode")
	}
	if isTypedNil(cfg.PushHandler) {
		return clientConfig{}, errors.New("http2: push handler is nil")
	}
	if cfg.ReadIdleTimeout < 0 || cfg.PingTimeout < 0 || cfg.WriteByteTimeout < 0 {
		return clientConfig{}, errors.New("http2: timeouts must not be negative")
	}
	result := clientConfig{
		mode:                  cfg.Mode,
		maxConcurrentStreams:  cfg.MaxConcurrentStreams,
		maxHeaderListSize:     cfg.MaxHeaderListSize,
		maxDecoderTableSize:   cfg.MaxDecoderHeaderTableSize,
		maxEncoderTableSize:   cfg.MaxEncoderHeaderTableSize,
		maxReadFrameSize:      cfg.MaxReadFrameSize,
		connectionWindowSize:  cfg.MaxResponseBufferPerConnection,
		streamWindowSize:      cfg.MaxResponseBufferPerStream,
		readIdleTimeout:       cfg.ReadIdleTimeout,
		pingTimeout:           cfg.PingTimeout,
		writeByteTimeout:      cfg.WriteByteTimeout,
		enableExtendedConnect: cfg.EnableExtendedConnect,
		pushHandler:           cfg.PushHandler,
	}
	readBufferSize := 0
	if hc != nil {
		readBufferSize = hc.ReadBufferSize
	}
	if err := normalizeSharedLimits(
		&result.maxConcurrentStreams, &result.maxHeaderListSize, &result.maxDecoderTableSize,
		&result.maxEncoderTableSize, &result.maxReadFrameSize, readBufferSize,
	); err != nil {
		return clientConfig{}, err
	}
	if result.connectionWindowSize == 0 {
		result.connectionWindowSize = defaultConnectionWindowSize
	}
	if result.connectionWindowSize < defaultInitialWindowSize {
		return clientConfig{}, errors.New("http2: connection response window must be at least 65535")
	}
	if result.streamWindowSize == 0 {
		result.streamWindowSize = defaultStreamWindowSize
	}
	if result.streamWindowSize < 1 {
		return clientConfig{}, errors.New("http2: stream response window must be positive")
	}
	result.probeTimeout = result.pingTimeout
	if result.pingTimeout == 0 {
		result.pingTimeout = defaultPingTimeout
		result.probeTimeout = defaultPingTimeout
		if hc != nil {
			result.probeTimeout = min(defaultPingTimeout, max(time.Second, hc.ReadTimeout))
		}
	}
	if result.writeByteTimeout == 0 && hc != nil {
		result.writeByteTimeout = hc.WriteTimeout
	}
	// A negative HostClient timeout is none, as for HTTP/1.
	if result.writeByteTimeout <= 0 {
		result.writeByteTimeout = defaultWriteByteTimeout
	}
	return result, nil
}

// normalizeSharedLimits applies the defaults and bounds of the limits a client
// and a server configure alike. readBufferSize raises the default header list
// size.
func normalizeSharedLimits(
	maxConcurrentStreams, maxHeaderListSize, maxDecoderTableSize, maxEncoderTableSize, maxReadFrameSize *uint32,
	readBufferSize int,
) error {
	if *maxConcurrentStreams == 0 {
		*maxConcurrentStreams = defaultMaxConcurrentStreams
	}
	if *maxConcurrentStreams > maxConfiguredConcurrentStreams {
		return errors.New("http2: max concurrent streams exceeds the safety limit")
	}
	if *maxHeaderListSize == 0 {
		*maxHeaderListSize = defaultMaxHeaderListSize
		if readBufferSize > int(*maxHeaderListSize) {
			// Clamped before the conversion, so an oversized buffer still fails the limit check.
			*maxHeaderListSize = uint32(min(readBufferSize, maxConfiguredHeaderListSize+1)) // #nosec G115
		}
	}
	if *maxDecoderTableSize == 0 {
		*maxDecoderTableSize = defaultHeaderTableSize
	}
	if *maxEncoderTableSize == 0 {
		*maxEncoderTableSize = defaultHeaderTableSize
	}
	if *maxHeaderListSize > maxConfiguredHeaderListSize ||
		*maxDecoderTableSize > maxConfiguredHeaderTableSize ||
		*maxEncoderTableSize > maxConfiguredHeaderTableSize {
		return errors.New("http2: configured header memory limit is too large")
	}
	if *maxReadFrameSize == 0 {
		*maxReadFrameSize = defaultMaxFrameSize
	}
	if *maxReadFrameSize < defaultMaxFrameSize || *maxReadFrameSize > maxFrameSizeLimit {
		return errors.New("http2: max read frame size must be between 16384 and 16777215")
	}
	return nil
}

func isTypedNil(value any) bool {
	if value == nil {
		return false
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

// ServerConfig controls HTTP/2-specific server behavior. The zero value uses
// bounded production defaults and keeps server push and extended CONNECT
// disabled.
type ServerConfig struct {
	// MaxConcurrentStreams advertises SETTINGS_MAX_CONCURRENT_STREAMS: the
	// request streams one client connection may have in flight. It also
	// bounds the requests of a connection that have started and aren't
	// released, since a stream the client resets stops counting on the wire
	// while its handler, the reading of its response body stream or its
	// SetBodyStreamWriter writer may go on: a request past the bound waits
	// for one of those to be over. A request counts from its handler's start
	// until nothing uses its RequestCtx, also while its response waits for
	// the client's flow-control credit.
	// Zero means 250.
	MaxConcurrentStreams uint32

	// MaxHeaderListSize advertises SETTINGS_MAX_HEADER_LIST_SIZE: the maximum
	// decompressed size, in bytes, of a request header block, counting 32
	// bytes of overhead per field. Zero means 64 KiB, raised to
	// Server.ReadBufferSize when that is larger.
	MaxHeaderListSize uint32

	// MaxDecoderHeaderTableSize advertises SETTINGS_HEADER_TABLE_SIZE: the
	// HPACK dynamic table memory this server offers the client's encoder.
	// Zero means 4096 bytes.
	MaxDecoderHeaderTableSize uint32

	// MaxEncoderHeaderTableSize caps the HPACK dynamic table memory this
	// server's encoder uses, regardless of the larger value the client may
	// offer. Zero means 4096 bytes.
	MaxEncoderHeaderTableSize uint32

	// MaxReadFrameSize advertises SETTINGS_MAX_FRAME_SIZE: the largest frame
	// payload this server accepts. Values must stay within RFC 9113's
	// 16384..16777215 range. Zero means 16384.
	MaxReadFrameSize uint32

	// MaxRapidResetsPerSecond caps the peer's RST_STREAM frames that cancel
	// an exchange, plus the RST_STREAM responses induced by invalid peer
	// input, per second before the connection is closed with
	// ENHANCE_YOUR_CALM, mitigating rapid-cancellation and reset-oracle
	// attacks. A peer's RST_STREAM for a stream that is closed in both
	// directions, or which the server has reset already, cancels nothing
	// and isn't counted. Zero means 1000; a negative value turns the limit
	// off.
	MaxRapidResetsPerSecond int32

	// MaxUploadBufferPerConnection is the connection-level flow-control
	// window advertised to the peer for request DATA. It limits the amount of
	// unconsumed DATA in flight, not the total size of ordinary request bodies
	// retained while handlers are waiting to run. Zero means 4 MiB; values
	// below 65535 are rejected.
	MaxUploadBufferPerConnection int32

	// MaxUploadBufferPerStream is the per-stream flow-control window
	// advertised through SETTINGS_INITIAL_WINDOW_SIZE. Zero means 1 MiB.
	MaxUploadBufferPerStream int32

	// MaxBufferedRequestBodyPerConnection is the hard aggregate limit for
	// ordinary request bodies that fasthttp buffers before invoking their
	// handlers. Once this separate memory budget is occupied, additional
	// buffered-body streams are reset until earlier streams are released.
	// Streamed bodies don't count; flow control bounds them. Zero means
	// 128 MiB.
	MaxBufferedRequestBodyPerConnection int32

	// IdleTimeout closes a connection gracefully after it has had no active
	// streams for this long: GOAWAY, then up to PingTimeout for the peer to
	// acknowledge the shutdown PING. A peer that never sent its SETTINGS is
	// closed without the PING. Zero falls back to Server.IdleTimeout, then
	// to Server.ReadTimeout; if all are zero, idle connections are kept open.
	// On a cleartext listener a connection's first bytes, which tell HTTP/2
	// from HTTP/1, are read under Server.ReadTimeout and not under this.
	IdleTimeout time.Duration

	// PingTimeout bounds how long a shutdown PING may stay unanswered before
	// the connection is torn down, and so how long Server.Shutdown and the
	// idle close wait on a connection whose client doesn't answer. Zero means
	// 15 seconds.
	PingTimeout time.Duration

	// WriteByteTimeout bounds each write to the connection, of at most two
	// write buffers; one that doesn't complete in time tears the connection
	// down. A response's own deadline is Server.WriteTimeout. Zero falls back
	// to Server.WriteTimeout, then to 15 seconds.
	WriteByteTimeout time.Duration

	// EnablePush allows handlers to use RequestCtx.Push toward clients that
	// accept server push, at most 16 pushes at a time per connection. When
	// false, Push returns fasthttp.ErrPushDisabled.
	EnablePush bool

	// EnableExtendedConnect advertises RFC 8441 extended CONNECT so clients
	// can open bidirectional streams accepted through RequestCtx.AcceptStream.
	EnableExtendedConnect bool

	// EnableUpgrade accepts the HTTP/1.1 "Upgrade: h2c" handshake on
	// cleartext connections, which RFC 9113 has dropped. When false, a
	// request that asks for the upgrade is served as HTTP/1.1, and cleartext
	// HTTP/2 starts with the client preface only.
	//
	// Leave it false behind a proxy that forwards the Upgrade header: the
	// requests on an upgraded connection pass the proxy unseen.
	EnableUpgrade bool
}

type serverConfig struct {
	maxConcurrentStreams    uint32
	maxHeaderListSize       uint32
	maxDecoderTableSize     uint32
	maxEncoderTableSize     uint32
	maxReadFrameSize        uint32
	maxRapidResetsPerSecond uint32
	connectionWindowSize    int32
	streamWindowSize        int32
	maxBufferedRequestBody  int32
	idleTimeout             time.Duration
	pingTimeout             time.Duration
	writeByteTimeout        time.Duration
	// workerIdleLimit replaces maxIdleStreamWorkerDuration when nonzero.
	workerIdleLimit time.Duration
	// flushWait replaces flushCoalesceTimeout when nonzero.
	flushWait             time.Duration
	enablePush            bool
	enableExtendedConnect bool
}

func normalizeServerConfig(s *fasthttp.Server, cfg *ServerConfig) (serverConfig, error) {
	result := serverConfig{
		maxConcurrentStreams:   cfg.MaxConcurrentStreams,
		maxHeaderListSize:      cfg.MaxHeaderListSize,
		maxDecoderTableSize:    cfg.MaxDecoderHeaderTableSize,
		maxEncoderTableSize:    cfg.MaxEncoderHeaderTableSize,
		maxReadFrameSize:       cfg.MaxReadFrameSize,
		connectionWindowSize:   cfg.MaxUploadBufferPerConnection,
		streamWindowSize:       cfg.MaxUploadBufferPerStream,
		maxBufferedRequestBody: cfg.MaxBufferedRequestBodyPerConnection,
		idleTimeout:            cfg.IdleTimeout,
		pingTimeout:            cfg.PingTimeout,
		writeByteTimeout:       cfg.WriteByteTimeout,
		enablePush:             cfg.EnablePush,
		enableExtendedConnect:  cfg.EnableExtendedConnect,
	}
	if cfg.IdleTimeout < 0 || cfg.PingTimeout < 0 || cfg.WriteByteTimeout < 0 {
		return serverConfig{}, errors.New("http2: timeouts must not be negative")
	}
	if err := normalizeSharedLimits(
		&result.maxConcurrentStreams, &result.maxHeaderListSize, &result.maxDecoderTableSize,
		&result.maxEncoderTableSize, &result.maxReadFrameSize, s.ReadBufferSize,
	); err != nil {
		return serverConfig{}, err
	}
	// Zero is no limit for the connection.
	switch {
	case cfg.MaxRapidResetsPerSecond == 0:
		result.maxRapidResetsPerSecond = defaultMaxRapidResetsPerSecond
	case cfg.MaxRapidResetsPerSecond > 0:
		result.maxRapidResetsPerSecond = uint32(cfg.MaxRapidResetsPerSecond) // #nosec G115
	}
	if result.connectionWindowSize == 0 {
		result.connectionWindowSize = defaultConnectionWindowSize
	}
	if result.connectionWindowSize < defaultInitialWindowSize {
		return serverConfig{}, errors.New("http2: connection upload window must be at least 65535")
	}
	if result.maxBufferedRequestBody == 0 {
		result.maxBufferedRequestBody = defaultBufferedRequestBodySize
	}
	if result.maxBufferedRequestBody < 1 {
		return serverConfig{}, errors.New("http2: buffered request body limit must be positive")
	}
	if result.streamWindowSize == 0 {
		result.streamWindowSize = defaultStreamWindowSize
	}
	if result.streamWindowSize < 1 {
		return serverConfig{}, errors.New("http2: stream upload window must be positive")
	}
	if result.pingTimeout == 0 {
		result.pingTimeout = defaultPingTimeout
	}
	// A negative Server timeout is none, as for HTTP/1.
	if result.idleTimeout == 0 {
		result.idleTimeout = s.IdleTimeout
		if result.idleTimeout == 0 {
			result.idleTimeout = s.ReadTimeout
		}
		result.idleTimeout = max(result.idleTimeout, 0)
	}
	if result.writeByteTimeout == 0 {
		result.writeByteTimeout = s.WriteTimeout
	}
	if result.writeByteTimeout <= 0 {
		result.writeByteTimeout = defaultWriteByteTimeout
	}
	return result, nil
}

type serverHandler struct {
	config serverConfig
}

// ConfigureServer enables HTTP/2 on s through TLS ALPN and cleartext prior
// knowledge, and with cfg.EnableUpgrade through the HTTP/1.1 h2c Upgrade
// handshake as well. The Server fields cfg falls back to are read now: set
// them before the call.
//
// ConfigureServer replaces s.TLSConfig with a copy, starting with an
// empty config when nil. If you make your own TLS listener, make it
// afterwards from s.TLSConfig. An existing listener keeps its own config.
//
// The server offers h2 ahead of http/1.1 unless MaxVersion rules out
// TLS 1.2 and later. The same rule applies to a config returned by
// GetConfigForClient. The caller's configs and MinVersion are unchanged.
// HTTP/1 clients can still use older versions if allowed. A connection
// that negotiates h2 below TLS 1.2 is refused with INADEQUATE_SECURITY.
func ConfigureServer(s *fasthttp.Server, cfg ServerConfig) error {
	if s == nil {
		return errors.New("http2: server is nil")
	}
	normalized, err := normalizeServerConfig(s, &cfg)
	if err != nil {
		return err
	}
	handler := &serverHandler{config: normalized}
	registration := serverRegistration{
		ALPN:             []string{"h2"},
		FallbackALPN:     []string{"http/1.1"},
		CleartextPreface: []byte(clientPreface),
		MinTLSVersion:    tls.VersionTLS12,
		Serve:            handler.ServeConn,
	}
	if cfg.EnableUpgrade {
		registration.CleartextUpgradeToken = "h2c"
		registration.Upgrade = handler.UpgradeConn
	}
	return serverHooks.Register(s, &registration)
}

// ServeConn serves one HTTP/2 prior-knowledge connection. It doesn't accept
// the obsolete h2c Upgrade handshake.
func ServeConn(s *fasthttp.Server, c net.Conn, cfg ServerConfig) error {
	if s == nil {
		return errors.New("http2: server is nil")
	}
	if c == nil {
		return errors.New("http2: connection is nil")
	}
	normalized, err := normalizeServerConfig(s, &cfg)
	if err != nil {
		return err
	}
	handler := &serverHandler{config: normalized}
	return serverHooks.ServeConn(s, c, handler.ServeConn)
}
