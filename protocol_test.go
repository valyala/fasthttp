package fasthttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/valyala/fasthttp/internal/protocol"
)

func serveTestProtocol(protocolServerConn, net.Conn) error { return nil }

func declineTestUpgrade(protocolServerConn, net.Conn, *Request, RequestConfig) (bool, error) {
	return false, nil
}

type protocolDeadlineConn struct {
	net.Conn

	mu                   sync.Mutex
	nonzeroReadDeadlines int
}

func (c *protocolDeadlineConn) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		c.mu.Lock()
		c.nonzeroReadDeadlines++
		c.mu.Unlock()
	}
	return c.Conn.SetReadDeadline(deadline)
}

func (c *protocolDeadlineConn) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{c.Conn}, r)
}

func (c *protocolDeadlineConn) readDeadlineCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nonzeroReadDeadlines
}

type emptyReadConn struct {
	net.Conn

	reads int
}

type readCountingConn struct {
	net.Conn

	reads int
}

func (c *readCountingConn) Read(p []byte) (int, error) {
	c.reads++
	return c.Conn.Read(p)
}

func (c *emptyReadConn) Read([]byte) (int, error) {
	c.reads++
	return 0, nil
}

type testProtocolStream struct {
	context.Context //nolint:containedctx

	mu         sync.Mutex
	link       string
	pushTarget string
	accepted   bool
}

func (s *testProtocolStream) EarlyHints(links [][]byte) error {
	s.mu.Lock()
	s.link = string(links[0])
	s.mu.Unlock()
	return nil
}

func (s *testProtocolStream) Push(target string, _ any) error {
	s.mu.Lock()
	s.pushTarget = target
	s.mu.Unlock()
	return nil
}

func (s *testProtocolStream) AcceptStream(_ any) error {
	s.mu.Lock()
	s.accepted = true
	s.mu.Unlock()
	return nil
}

func TestServerRegisterProtocol(t *testing.T) {
	validHandler := serveTestProtocol
	tests := []struct {
		name          string
		registrations []protocolRegistration
		wantError     bool
	}{
		{
			name: "missing handler",
			registrations: []protocolRegistration{{
				ALPN: []string{"example"},
			}},
			wantError: true,
		},
		{
			name: "missing selector",
			registrations: []protocolRegistration{{
				Serve: validHandler,
			}},
			wantError: true,
		},
		{
			name: "duplicate alpn in registration",
			registrations: []protocolRegistration{{
				ALPN:  []string{"example", "example"},
				Serve: validHandler,
			}},
			wantError: true,
		},
		{
			name: "two protocols",
			registrations: []protocolRegistration{
				{ALPN: []string{"example"}, Serve: validHandler},
				{ALPN: []string{"other"}, Serve: validHandler},
			},
		},
		{
			name: "duplicate registered alpn",
			registrations: []protocolRegistration{
				{ALPN: []string{"example"}, Serve: validHandler},
				{ALPN: []string{"example"}, Serve: validHandler},
			},
			wantError: true,
		},
		{
			name: "conflicting prefaces",
			registrations: []protocolRegistration{
				{CleartextPreface: []byte("PROTO"), Serve: validHandler},
				{CleartextPreface: []byte("PROTOCOL"), Serve: validHandler},
			},
			wantError: true,
		},
		{
			name: "duplicate upgrade token",
			registrations: []protocolRegistration{
				{ALPN: []string{"a"}, CleartextUpgradeToken: "example", Serve: validHandler, Upgrade: declineTestUpgrade},
				{ALPN: []string{"b"}, CleartextUpgradeToken: "example", Serve: validHandler, Upgrade: declineTestUpgrade},
			},
			wantError: true,
		},
		{
			name: "alpn and preface",
			registrations: []protocolRegistration{{
				ALPN:             []string{"example"},
				CleartextPreface: []byte("PROTOCOL"),
				Serve:            validHandler,
			}},
		},
		{
			name: "upgrade token without upgrader",
			registrations: []protocolRegistration{{
				ALPN:                  []string{"example"},
				CleartextUpgradeToken: "example",
				Serve:                 validHandler,
			}},
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{}
			var err error
			for _, registration := range tt.registrations {
				err = s.registerProtocol(&registration)
				if err != nil {
					break
				}
			}
			if (err != nil) != tt.wantError {
				t.Fatalf("registerProtocol() error = %v, wantError = %v", err, tt.wantError)
			}
			if err == nil && !slices.Contains(s.TLSConfig.NextProtos, "example") {
				t.Fatal("registerProtocol() didn't add the ALPN protocol")
			}
		})
	}
}

func TestServerRegisterProtocolCopiesSelectors(t *testing.T) {
	alpn := []string{"example"}
	preface := []byte("PROTOCOL")
	s := &Server{}
	err := s.registerProtocol(&protocolRegistration{
		ALPN:             alpn,
		CleartextPreface: preface,
		Serve:            serveTestProtocol,
	})
	if err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}

	alpn[0] = "changed"
	preface[0] = 'X'
	if got := s.protocols.registered[0].alpn[0]; got != "example" {
		t.Fatalf("registered ALPN = %q, want %q", got, "example")
	}
	if got := string(s.protocols.registered[0].cleartextPreface); got != "PROTOCOL" {
		t.Fatalf("registered preface = %q, want %q", got, "PROTOCOL")
	}
}

// A registration with ALPN names gives the server a TLS config of its own
// that offers them, ahead of the fallback. The config the caller had set is
// left as it was, and so is what another server makes of it: a server that
// shares it doesn't offer a protocol it has no handler for, and certificates
// the server is given afterwards don't go to the caller's array.
func TestServerRegisterProtocolLeavesTheCallersTLSConfig(t *testing.T) {
	certificates := make([]tls.Certificate, 1, 4)
	original := &tls.Config{NextProtos: []string{"custom", "http/1.1"}, MinVersion: tls.VersionTLS10, Certificates: certificates}
	server, other := &Server{TLSConfig: original}, &Server{TLSConfig: original}
	err := server.registerProtocol(&protocolRegistration{
		ALPN:          []string{"h2"},
		FallbackALPN:  []string{"http/1.1"},
		MinTLSVersion: tls.VersionTLS12,
		Serve:         serveTestProtocol,
	})
	if err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	if server.TLSConfig == original || other.TLSConfig != original {
		t.Fatal("the server that registered has the caller's TLS config, or the other one lost it")
	}
	if got := server.TLSConfig.NextProtos; !slices.Equal(got, []string{"custom", "h2", "http/1.1"}) {
		t.Fatalf("NextProtos = %v, want [custom h2 http/1.1]", got)
	}
	if got := server.TLSConfig.MinVersion; got != tls.VersionTLS10 {
		t.Fatalf("MinVersion = %#x, want the caller's TLS 1.0: the protocol's version is its own to check", got)
	}
	if !slices.Equal(original.NextProtos, []string{"custom", "http/1.1"}) || original.MinVersion != tls.VersionTLS10 {
		t.Fatalf("the caller's config has NextProtos %v and MinVersion %#x, want it as it was set", original.NextProtos, original.MinVersion)
	}
	certData, keyData, err := GenerateTestCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	if err := server.AppendCertEmbed(certData, keyData); err != nil {
		t.Fatal(err)
	}
	if len(server.TLSConfig.Certificates) != 2 || certificates[:2][1].Certificate != nil {
		t.Fatalf("the server has %d certificates, and the caller's array got one of them: %v",
			len(server.TLSConfig.Certificates), certificates[:2][1].Certificate != nil)
	}
}

// A TLS config that can't negotiate the version a protocol needs doesn't
// offer the protocol, and keeps offering what it offered: the registration
// succeeds, for the cleartext connections and the other configs of the
// server.
func TestServerRegisterProtocolIsNotOfferedBelowItsTLSVersion(t *testing.T) {
	original := &tls.Config{
		MinVersion: tls.VersionTLS10,
		MaxVersion: tls.VersionTLS11,
		NextProtos: []string{"custom", "h2"},
	}
	server := &Server{TLSConfig: original}
	err := server.registerProtocol(&protocolRegistration{
		ALPN:          []string{"h2"},
		FallbackALPN:  []string{"http/1.1"},
		MinTLSVersion: tls.VersionTLS12,
		Serve:         serveTestProtocol,
	})
	if err != nil || server.protocols == nil || len(server.protocols.registered) != 1 {
		t.Fatalf("registerProtocol() error: %v, with the protocols %+v", err, server.protocols)
	}
	if got := server.TLSConfig.NextProtos; !slices.Equal(got, []string{"custom"}) {
		t.Fatalf("NextProtos = %v, want [custom]: TLS 1.1 is the most the config negotiates", got)
	}
	if !slices.Equal(original.NextProtos, []string{"custom", "h2"}) {
		t.Fatalf("the caller's NextProtos = %v, want them as they were set", original.NextProtos)
	}
}

// Each protocol has its own TLS version. A config that can't negotiate the
// version of one still offers the other, with that one's fallback alone, and
// not the first as a fallback of the second.
func TestServerRegisterProtocolsOfDifferentTLSVersions(t *testing.T) {
	unbounded := &tls.Config{}
	server := &Server{TLSConfig: &tls.Config{
		MaxVersion:         tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return unbounded, nil },
	}}
	for _, registration := range []protocolRegistration{
		{ALPN: []string{"h2"}, FallbackALPN: []string{"http/1.1", "next"}, MinTLSVersion: tls.VersionTLS12, Serve: serveTestProtocol},
		{ALPN: []string{"next"}, FallbackALPN: []string{"old"}, MinTLSVersion: tls.VersionTLS13, Serve: serveTestProtocol},
	} {
		if err := server.registerProtocol(&registration); err != nil {
			t.Fatalf("registerProtocol() error: %v", err)
		}
	}
	if got := server.TLSConfig.NextProtos; !slices.Equal(got, []string{"h2", "http/1.1"}) {
		t.Fatalf("a config that negotiates TLS 1.2 at most offers %v, want [h2 http/1.1]", got)
	}
	returned, err := server.TLSConfig.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil || !slices.Equal(returned.NextProtos, []string{"h2", "next", "http/1.1", "old"}) {
		t.Fatalf("a config without a maximum offers %v (%v), want [h2 next http/1.1 old]", returned.NextProtos, err)
	}
}

func TestServerTLSMutationPreservesCallerConfig(t *testing.T) {
	original := &tls.Config{NextProtos: []string{"custom"}, MinVersion: tls.VersionTLS12}
	server := &Server{TLSConfig: original}
	server.NextProto("example", func(net.Conn) error { return nil })
	if server.TLSConfig != original {
		t.Fatal("NextProto replaced the caller's TLS config")
	}
	if !slices.Equal(original.NextProtos, []string{"custom", "example"}) {
		t.Fatalf("caller's NextProtos = %v, want [custom example]", original.NextProtos)
	}
	if !slices.Equal(server.TLSConfig.NextProtos, []string{"custom", "example"}) {
		t.Fatalf("server NextProtos = %v", server.TLSConfig.NextProtos)
	}

	replacement := &tls.Config{NextProtos: []string{"replacement"}}
	server.TLSConfig = replacement
	server.NextProto("second", func(net.Conn) error { return nil })
	if server.TLSConfig != replacement {
		t.Fatal("NextProto replaced a caller-supplied TLS config")
	}
	if !slices.Equal(replacement.NextProtos, []string{"replacement", "second"}) {
		t.Fatalf("replacement NextProtos = %v, want [replacement second]", replacement.NextProtos)
	}
}

func TestServerCleartextProtocolDispatch(t *testing.T) {
	const preface = "PROTOCOL-PREFACE"
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	requestHandled := make(chan struct{})
	states := make(chan ConnState, 2)
	s := &Server{
		Handler: func(ctx *RequestCtx) {
			if got := string(ctx.Request.Header.Protocol()); got != "EXAMPLE/1" {
				t.Errorf("request protocol = %q, want %q", got, "EXAMPLE/1")
			}
			close(requestHandled)
		},
		ConnState: func(_ net.Conn, state ConnState) {
			if state == StateActive || state == StateIdle {
				states <- state
			}
		},
	}
	err := s.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte(preface),
		Serve: func(ctx protocolServerConn, c net.Conn) error {
			if !ctx.CleartextPrefaceConsumed() {
				return errors.New("protocol preface wasn't marked consumed")
			}

			stream := &testProtocolStream{Context: context.Background()}
			requestCtx := ctx.AcquireRequestCtx(stream)
			requestCtx.Request.Header.SetProtocol("EXAMPLE/1")
			ctx.Server().Handler(requestCtx)
			ctx.ReleaseRequestCtx(requestCtx, nil)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}

	serveError := make(chan error, 1)
	go func() {
		serveError <- s.ServeConn(serverConn)
	}()
	if _, err := io.WriteString(clientConn, preface); err != nil {
		t.Fatalf("writing preface: %v", err)
	}

	select {
	case <-requestHandled:
	case <-time.After(time.Second):
		t.Fatal("protocol handler didn't run")
	}
	if err := <-serveError; err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
	if got := []ConnState{<-states, <-states}; !slices.Equal(got, []ConnState{StateActive, StateIdle}) {
		t.Fatalf("connection states = %v, want [active idle]", got)
	}
}

func TestDetectCleartextProtocolReadsAvailablePrefixInOneCall(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	counted := &readCountingConn{Conn: serverConn}
	server := &Server{}
	protocols := protocolList{{
		cleartextPreface: []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"),
	}}
	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(clientConn, "PRI * HTTP/2.0\r\n\r\nSX\r\n\r\n")
		writeDone <- err
	}()
	detection, err := server.detectCleartextProtocol(protocols, counted, new(atomic.Int64), 0)
	if err != nil {
		t.Fatalf("detectCleartextProtocol() error: %v", err)
	}
	if detection.protocol != nil || detection.replay == nil || len(detection.replay.prefix) != len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n") {
		t.Fatalf("detection = protocol:%v replay:%+v", detection.protocol, detection.replay)
	}
	if counted.reads != 1 {
		t.Fatalf("connection reads = %d, want 1 for an available 24-byte prefix", counted.reads)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("writing prefix: %v", err)
	}
}

func TestProtocolReleaseAbandonsTimedOutRequestCtx(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	server := &Server{}
	protocolContext := &protocolServerContext{
		server:       server,
		conn:         serverConn,
		idleConnTime: new(atomic.Int64),
	}
	stream := &testProtocolStream{Context: context.Background()}
	requestCtx := protocolContext.AcquireRequestCtx(stream)
	requestCtx.TimeoutError("timeout")

	protocolContext.ReleaseRequestCtx(requestCtx, nil)
	if protocolContext.active != 0 {
		t.Fatalf("active requests = %d, want 0", protocolContext.active)
	}
	if requestCtx.LastTimeoutErrorResponse() == nil {
		t.Fatal("timed out RequestCtx was reset and returned to the pool")
	}
}

// A request of a multiplexed protocol shares its connection with the other
// requests on it. What RequestCtx.Conn returns for it has the connection's
// addresses, and doesn't let one request read, write, close or time the
// connection for all of them: not its handler, and not a handler that timed
// out and still has the context after the protocol released it.
func TestProtocolRequestCtxConnIsNotTheSharedConnection(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	for _, isTLS := range []bool{false, true} {
		conn := serverConn
		if isTLS {
			conn = tls.Server(serverConn, &tls.Config{MinVersion: tls.VersionTLS12})
		}
		protocolContext := newTestProtocolServerContext(&Server{}, conn)
		requestCtx := protocolContext.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
		check := func(when string) {
			t.Helper()
			got := requestCtx.Conn()
			if got == conn || got.RemoteAddr() != conn.RemoteAddr() || got.LocalAddr() != conn.LocalAddr() {
				t.Fatalf("TLS=%v, %s: Conn() is %T with the addresses %v and %v, want another than the connection with its addresses",
					isTLS, when, got, got.RemoteAddr(), got.LocalAddr())
			}
			_, readErr := got.Read(make([]byte, 1))
			_, writeErr := got.Write([]byte("x"))
			for name, err := range map[string]error{
				"Read": readErr, "Write": writeErr, "Close": got.Close(), "SetDeadline": got.SetDeadline(time.Now()),
				"SetReadDeadline": got.SetReadDeadline(time.Now()), "SetWriteDeadline": got.SetWriteDeadline(time.Now()),
			} {
				if !errors.Is(err, ErrProtocolNotSupported) {
					t.Errorf("TLS=%v, %s: %s of Conn() returned %v, want ErrProtocolNotSupported", isTLS, when, name, err)
				}
			}
			if requestCtx.IsTLS() != isTLS {
				t.Errorf("TLS=%v, %s: IsTLS() = %v", isTLS, when, requestCtx.IsTLS())
			}
			if allocs := testing.AllocsPerRun(100, func() { _ = requestCtx.Conn() }); allocs != 0 {
				t.Errorf("TLS=%v, %s: Conn() allocates %v times", isTLS, when, allocs)
			}
		}
		check("in the handler")
		// As a handler that timed out keeps its context.
		requestCtx.TimeoutErrorWithResponse(&Response{})
		if got := protocolContext.ReleaseRequestCtx(requestCtx, nil); got != protocol.Retained {
			t.Fatalf("TLS=%v: release = %v, want protocol.Retained", isTLS, got)
		}
		check("after the protocol released the context")
	}
	// The connection is as the requests left it.
	go func() { _, _ = clientConn.Write([]byte("x")) }()
	if _, err := serverConn.Read(make([]byte, 1)); err != nil {
		t.Fatalf("reading the connection after Close of a request's Conn(): %v", err)
	}
}

// A connection of a multiplexed protocol keeps no RequestCtx of its own. One
// that it releases is the server pool's, as an HTTP/1 connection's is: it
// goes with the collections that follow, body buffers and all, however long
// the connection stays open.
func TestProtocolConnectionKeepsNoReleasedRequestCtx(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	protocolContext := newTestProtocolServerContext(&Server{}, serverConn)
	// As many requests as the connection has at a time, each with a body.
	contexts := make([]*RequestCtx, 64)
	for i := range contexts {
		contexts[i] = protocolContext.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
		contexts[i].Request.SetBody(make([]byte, 64<<10))
	}
	released := make([]weak.Pointer[RequestCtx], len(contexts))
	for i, requestCtx := range contexts {
		released[i] = weak.Make(requestCtx)
		if got := protocolContext.ReleaseRequestCtx(requestCtx, nil); got != protocol.Pooled {
			t.Fatalf("release = %v, want protocol.Pooled", got)
		}
		contexts[i] = nil
	}
	// A pool is emptied by the second collection after its last use.
	for range 3 {
		runtime.GC()
	}
	kept := 0
	for _, requestCtx := range released {
		if requestCtx.Value() != nil {
			kept++
		}
	}
	if kept != 0 {
		t.Fatalf("%d of the %d contexts the connection released are still held", kept, len(released))
	}
	runtime.KeepAlive(protocolContext)
}

func TestRequestCtxInit2ClearsProtocolState(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	requestCtx := &RequestCtx{
		protocolStream: &testProtocolStream{Context: context.Background()},
		protocolOwner:  &protocolServerContext{},
	}
	requestCtx.Init2(serverConn, nil, false)
	if requestCtx.protocolStream != nil || requestCtx.protocolOwner != nil {
		t.Fatal("Init2 retained protocol state from the previous request")
	}
}

func TestServerCleartextProtocolFallsBackToHTTP1(t *testing.T) {
	pipeServerConn, clientConn := net.Pipe()
	defer clientConn.Close()
	serverConn := &protocolDeadlineConn{Conn: pipeServerConn}

	s := &Server{
		ReadTimeout: time.Second,
		Handler: func(ctx *RequestCtx) {
			if ctx.Conn() != serverConn {
				t.Errorf("RequestCtx.Conn() = %T %p, want original connection %p", ctx.Conn(), ctx.Conn(), serverConn)
			}
			if _, ok := ctx.Conn().(io.ReaderFrom); !ok {
				t.Error("RequestCtx.Conn() lost the original connection's io.ReaderFrom capability")
			}
			ctx.SetBodyString("ok")
		},
		ConnState: func(conn net.Conn, state ConnState) {
			if state != StateNew && conn != serverConn {
				t.Errorf("ConnState(%v) received %T %p, want original connection %p", state, conn, conn, serverConn)
			}
		},
	}
	err := s.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("PROTOCOL-PREFACE"),
		Serve: func(protocolServerConn, net.Conn) error {
			return errors.New("unexpected protocol dispatch")
		},
	})
	if err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}

	serveError := make(chan error, 1)
	go func() {
		serveError <- s.ServeConn(serverConn)
	}()
	if _, err := io.WriteString(clientConn, "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("writing request: %v", err)
	}

	var response Response
	if err := response.Read(bufio.NewReader(clientConn)); err != nil {
		t.Fatalf("reading response: %v", err)
	}
	if got := string(response.Body()); got != "ok" {
		t.Fatalf("response body = %q, want %q", got, "ok")
	}
	if err := <-serveError; err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
	if got := serverConn.readDeadlineCount(); got != 1 {
		t.Fatalf("non-zero read deadlines = %d, want one shared cleartext/request deadline", got)
	}
}

func TestDetectCleartextProtocolStopsAfterEmptyReads(t *testing.T) {
	pipeServerConn, pipeClientConn := net.Pipe()
	defer pipeServerConn.Close()
	defer pipeClientConn.Close()

	conn := &emptyReadConn{Conn: pipeServerConn}
	server := &Server{}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("PROTOCOL-PREFACE"),
		Serve: func(protocolServerConn, net.Conn) error {
			return nil
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}

	_, err := server.detectCleartextProtocol(server.protocols.registered, conn, new(atomic.Int64), 0)
	if !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("detectCleartextProtocol() error = %v, want io.ErrNoProgress", err)
	}
	if conn.reads != 100 {
		t.Fatalf("empty reads = %d, want 100", conn.reads)
	}
}

func TestServerShutdownDeadlineClosesProtocolConnections(t *testing.T) {
	const preface = "PROTOCOL-PREFACE"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error: %v", err)
	}
	handlerStarted := make(chan struct{})
	handlerDone := make(chan struct{})
	connClosed := make(chan struct{})
	server := &Server{
		// The closed connection's read error is expected; keep it out of the log.
		Logger: &testLogger{},
		ConnState: func(_ net.Conn, state ConnState) {
			if state == StateClosed {
				close(connClosed)
			}
		},
	}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte(preface),
		Serve: func(ctx protocolServerConn, conn net.Conn) error {
			defer close(handlerDone)
			if !ctx.CleartextPrefaceConsumed() {
				return errors.New("protocol preface wasn't marked consumed")
			}
			close(handlerStarted)
			var one [1]byte
			_, err := conn.Read(one[:])
			return err
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()

	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("Dial() error: %v", err)
	}
	defer client.Close()
	if _, err := io.WriteString(client, preface); err != nil {
		t.Fatalf("writing protocol preface: %v", err)
	}
	select {
	case <-handlerStarted:
	case <-time.After(time.Second):
		t.Fatal("protocol handler didn't start")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := server.ShutdownWithContext(shutdownCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ShutdownWithContext() error = %v, want deadline exceeded", err)
	}
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("protocol connection wasn't closed after the shutdown deadline")
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve() error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve() didn't return")
	}
	// Serve returns with the listener; the worker finishes the connection after.
	select {
	case <-connClosed:
	case <-time.After(time.Second):
		t.Fatal("the protocol connection's worker didn't finish")
	}
}

// A protocol connection winds itself down once Shutdown closes Done; the idle
// sweep closing it underneath would cut that short.
func TestCloseIdleConnsLeavesProtocolConns(t *testing.T) {
	protocolConn, protocolPeer := net.Pipe()
	defer protocolPeer.Close()
	defer protocolConn.Close()
	plainConn, plainPeer := net.Pipe()
	defer plainPeer.Close()
	server := &Server{}
	idleSince := time.Now().Add(-time.Second)
	server.registerIdleConn(protocolConn, idleSince.Unix())
	server.registerProtocolConn(protocolConn)
	server.registerIdleConn(plainConn, idleSince.Unix())

	server.closeIdleConns()
	if _, ok := server.idleConns[protocolConn]; !ok {
		t.Fatal("the idle sweep closed a protocol connection")
	}
	if _, ok := server.idleConns[plainConn]; ok {
		t.Fatal("the idle sweep left an idle HTTP/1 connection open")
	}
	if _, err := plainPeer.Write([]byte{0}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("writing to the swept connection's peer = %v, want closed pipe", err)
	}
}

func TestRequestCtxProtocolOperations(t *testing.T) {
	base, cancel := context.WithCancel(context.Background())
	stream := &testProtocolStream{Context: base}
	ctx := &RequestCtx{
		s:              fakeServer,
		protocolStream: stream,
	}
	// The HTTP/1.0 rule belongs to the HTTP/1 writer; the stream decides for itself.
	ctx.Request.Header.SetProtocol("EXAMPLE/1")
	ctx.Response.Header.Add("Link", "</style.css>; rel=preload")

	if err := ctx.EarlyHints(); err != nil {
		t.Fatalf("EarlyHints() error: %v", err)
	}
	if err := ctx.Push("/style.css", nil); err != nil {
		t.Fatalf("Push() error: %v", err)
	}
	if err := ctx.AcceptStream(func(StreamConn) {}); err != nil {
		t.Fatalf("AcceptStream() error: %v", err)
	}

	stream.mu.Lock()
	link := stream.link
	target := stream.pushTarget
	accepted := stream.accepted
	stream.mu.Unlock()
	if link != "</style.css>; rel=preload" || target != "/style.css" || !accepted {
		t.Fatalf("protocol operations = (%q, %q, %v)", link, target, accepted)
	}

	// The stream's cancellation stays with the protocol; RequestCtx's context
	// is server-scoped.
	cancel()
	select {
	case <-ctx.Done():
		t.Fatal("a stream's cancellation closed RequestCtx.Done")
	default:
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("Err() = %v, want nil", err)
	}
}

func TestRequestCtxTryHijackRejectsProtocolStream(t *testing.T) {
	stream := &testProtocolStream{Context: context.Background()}
	requestCtx := &RequestCtx{protocolStream: stream}
	handler := func(net.Conn) {}
	if err := requestCtx.TryHijack(handler); !errors.Is(err, ErrHijackNotSupported) {
		t.Fatalf("TryHijack() error = %v, want ErrHijackNotSupported", err)
	}
	if requestCtx.Hijacked() {
		t.Fatal("TryHijack() registered a handler for a multiplexed request")
	}

	requestCtx.Hijack(handler)
	if !requestCtx.hijackRejected {
		t.Fatal("Hijack() did not record the rejection")
	}
}

func TestRequestCtxTryHijackPreservesHTTP1Behavior(t *testing.T) {
	requestCtx := &RequestCtx{}
	if err := requestCtx.TryHijack(func(net.Conn) {}); err != nil {
		t.Fatalf("TryHijack() error: %v", err)
	}
	if !requestCtx.Hijacked() {
		t.Fatal("TryHijack() didn't register the HTTP/1 hijack handler")
	}
}

func TestRequestHeaderConnectProtocol(t *testing.T) {
	var src RequestHeader
	src.SetConnectProtocol("websocket")

	var dst RequestHeader
	src.CopyTo(&dst)
	if got := string(dst.ConnectProtocol()); got != "websocket" {
		t.Fatalf("copied connect protocol = %q, want %q", got, "websocket")
	}

	dst.Reset()
	if len(dst.ConnectProtocol()) != 0 {
		t.Fatalf("ConnectProtocol() after Reset = %q, want empty", dst.ConnectProtocol())
	}
}

// What a multiplexed protocol keeps for a request and its response is in the
// RequestCtx, or behind a pointer: a Request, a Response and a RequestCtx are
// allocated in the size classes they are in without it. The allocator puts
// a header of its own in front of an object of these sizes, so the class is
// asked for, and not the size.
func TestProtocolStateKeepsMessageSizeClasses(t *testing.T) {
	for name, tc := range map[string]struct {
		allocated func() uint64
		class     uint64
	}{
		"Request":    {allocatedSize[Request], 1024},
		"Response":   {allocatedSize[Response], 640},
		"RequestCtx": {allocatedSize[RequestCtx], 2048},
		"Server":     {allocatedSize[Server], 512},
		"wantConn":   {allocatedSize[wantConn], 64},
	} {
		if size := tc.allocated(); size > tc.class {
			t.Errorf("a new %s is allocated in %d bytes, want the %d of its size class", name, size, tc.class)
		}
	}
}

// allocatedSize returns the bytes that a new T takes on the heap.
func allocatedSize[T any]() uint64 {
	const n = 256
	kept := make([]*T, n)
	size := uint64(math.MaxUint64)
	// What other tests allocate meanwhile only adds: the least is the size.
	for range 5 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := range kept {
			kept[i] = new(T)
		}
		runtime.ReadMemStats(&after)
		size = min(size, (after.TotalAlloc-before.TotalAlloc)/n)
	}
	runtime.KeepAlive(kept)
	return size
}

func TestProtocolAcquireRequestCtxAppliesServerDefaults(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	server := &Server{
		NoDefaultContentType:          true,
		NoDefaultDate:                 true,
		SecureErrorLogMessage:         true,
		DisableHeaderNamesNormalizing: true,
	}
	protocolContext := &protocolServerContext{
		server:       server,
		conn:         serverConn,
		idleConnTime: new(atomic.Int64),
		isTLS:        true,
	}
	stream := &testProtocolStream{Context: context.Background()}
	requestCtx := protocolContext.AcquireRequestCtx(stream)
	defer protocolContext.ReleaseRequestCtx(requestCtx, nil)

	if !requestCtx.Request.isTLS {
		t.Error("Request.isTLS = false, want true")
	}
	if !requestCtx.Response.Header.noDefaultContentType || !requestCtx.Response.Header.noDefaultDate {
		t.Error("response header defaults weren't disabled")
	}
	if !requestCtx.Request.Header.secureErrorLogMessage || !requestCtx.Response.Header.secureErrorLogMessage ||
		!requestCtx.Request.secureErrorLogMessage || !requestCtx.Response.secureErrorLogMessage {
		t.Error("SecureErrorLogMessage wasn't applied")
	}
	if !requestCtx.Request.Header.disableNormalizing || !requestCtx.Response.Header.disableNormalizing {
		t.Error("DisableHeaderNamesNormalizing wasn't applied")
	}
}

func TestIsTLSConnUnwrapsPerIPConn(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	if isTLSConn(serverConn) {
		t.Error("plain connection reported as TLS")
	}
	tlsConn := tls.Server(serverConn, &tls.Config{})
	if !isTLSConn(tlsConn) {
		t.Error("TLS connection not reported as TLS")
	}
	if !isTLSConn(&perIPConn{Conn: tlsConn}) {
		t.Error("per-IP wrapped TLS connection not reported as TLS")
	}
}

func newTestProtocolServerContext(server *Server, conn net.Conn) *protocolServerContext {
	return &protocolServerContext{server: server, conn: conn, idleConnTime: new(atomic.Int64)}
}

func TestProtocolReleaseTwicePanicsAfterTimeout(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	protocolContext := newTestProtocolServerContext(&Server{}, serverConn)
	other := protocolContext.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
	defer protocolContext.ReleaseRequestCtx(other, nil)
	requestCtx := protocolContext.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
	requestCtx.TimeoutError("timeout")
	protocolContext.ReleaseRequestCtx(requestCtx, nil)
	defer func() {
		if recover() == nil {
			t.Fatal("a second release of a timed-out context went unnoticed")
		}
	}()
	protocolContext.ReleaseRequestCtx(requestCtx, nil)
}

func TestProtocolRequestCtxDeadlinesDontReachSharedConn(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	conn := &protocolDeadlineConn{Conn: serverConn}
	protocolContext := newTestProtocolServerContext(&Server{}, conn)
	requestCtx := protocolContext.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
	defer protocolContext.ReleaseRequestCtx(requestCtx, nil)
	deadline := time.Now().Add(time.Second)
	if err := requestCtx.SetReadDeadline(deadline); !errors.Is(err, ErrProtocolNotSupported) {
		t.Fatalf("SetReadDeadline() = %v, want %v", err, ErrProtocolNotSupported)
	}
	if err := requestCtx.SetWriteDeadline(deadline); !errors.Is(err, ErrProtocolNotSupported) {
		t.Fatalf("SetWriteDeadline() = %v, want %v", err, ErrProtocolNotSupported)
	}
	if n := conn.readDeadlineCount(); n != 0 {
		t.Fatalf("shared connection got %d read deadlines", n)
	}
}

func TestProtocolIdleAccountingWithConcurrentStreams(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	protocolContext := newTestProtocolServerContext(&Server{}, serverConn)
	var wg sync.WaitGroup
	var idleWhileActive atomic.Int64
	for range 4 {
		wg.Go(func() {
			for range 2000 {
				requestCtx := protocolContext.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
				if protocolContext.idleConnTime.Load() != 0 {
					idleWhileActive.Add(1)
				}
				protocolContext.ReleaseRequestCtx(requestCtx, nil)
			}
		})
	}
	wg.Wait()
	if n := idleWhileActive.Load(); n != 0 {
		t.Fatalf("connection counted idle %d times while a request was active", n)
	}
	if protocolContext.idleConnTime.Load() == 0 {
		t.Fatal("connection isn't idle after every request was released")
	}
}

func registerTestCleartextProtocol(t *testing.T, server *Server) {
	t.Helper()
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("PROTOCOL-PREFACE"),
		Serve: func(protocolServerConn, net.Conn) error {
			return nil
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
}

func TestServerProtocolDetectionCountsTowardIdle(t *testing.T) {
	// Shutdown closes a connection that never sends a byte once it counts as
	// idle, so it must be registered while the preface is awaited.
	server := &Server{Handler: func(*RequestCtx) {}}
	registerTestCleartextProtocol(t, server)
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	served := make(chan error, 1)
	go func() { served <- server.ServeConn(serverConn) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		server.idleConnsMu.Lock()
		_, registered := server.idleConns[serverConn]
		server.idleConnsMu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a connection awaiting its preface isn't tracked for idle shutdown")
		}
		time.Sleep(time.Millisecond)
	}
	clientConn.Close()
	if err := <-served; err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
}

func TestServerProtocolDetectionFirstReadMatchesHTTP1(t *testing.T) {
	serve := func(withProtocol bool, client func(net.Conn)) ([]byte, error) {
		server := &Server{Handler: func(*RequestCtx) {}, ReadTimeout: 50 * time.Millisecond, Logger: &testLogger{}}
		if withProtocol {
			registerTestCleartextProtocol(t, server)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		clientConn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		serverConn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() { served <- server.ServeConn(serverConn) }()
		var response []byte
		readDone := make(chan struct{})
		go func() {
			response, _ = io.ReadAll(clientConn)
			close(readDone)
		}()
		client(clientConn)
		serveErr := <-served
		// The server closed its side, which ends the read.
		<-readDone
		clientConn.Close()
		return response, serveErr
	}
	for _, tc := range []struct {
		name   string
		client func(net.Conn)
	}{
		{"closed before the first byte", func(c net.Conn) { c.Close() }},
		{"first-byte timeout", func(net.Conn) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantResponse, wantErr := serve(false, tc.client)
			gotResponse, gotErr := serve(true, tc.client)
			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("ServeConn() error = %v, without protocols %v", gotErr, wantErr)
			}
			statusLine := func(b []byte) string {
				line, _, _ := bufio.NewReader(bytes.NewReader(b)).ReadLine()
				return string(line)
			}
			if got, want := statusLine(gotResponse), statusLine(wantResponse); got != want {
				t.Fatalf("response %q, without protocols %q", got, want)
			}
		})
	}
}

func TestServerDeclinedUpgradeKeepsConnActive(t *testing.T) {
	idleDuringHandler := make(chan int64, 1)
	server := &Server{}
	server.Handler = func(ctx *RequestCtx) {
		server.idleConnsMu.Lock()
		idleConnTime := server.idleConns[ctx.Conn()]
		server.idleConnsMu.Unlock()
		idleDuringHandler <- idleConnTime.Load()
	}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface:      []byte("PROTOCOL-PREFACE"),
		CleartextUpgradeToken: "test-protocol",
		Serve:                 serveTestProtocol,
		Upgrade:               declineTestUpgrade,
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	go func() { _ = server.ServeConn(serverConn) }()
	go func() {
		_, _ = clientConn.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: test-protocol\r\n\r\n"))
		_, _ = io.Copy(io.Discard, clientConn)
	}()
	if idle := <-idleDuringHandler; idle != 0 {
		t.Fatal("the connection counts as idle while the HTTP/1 handler serves a declined upgrade")
	}
}

func acceptTestUpgrade(ctx protocolServerConn, _ net.Conn, _ *Request, _ RequestConfig) (bool, error) {
	ctx.ReleaseRequestCtx(ctx.AcquireRequestCtx(&testProtocolStream{Context: context.Background()}), nil)
	return true, nil
}

func TestServerAcceptedUpgradeReportsActiveOnce(t *testing.T) {
	var mu sync.Mutex
	var states []ConnState
	server := &Server{
		Handler: func(*RequestCtx) {},
		ConnState: func(_ net.Conn, state ConnState) {
			mu.Lock()
			states = append(states, state)
			mu.Unlock()
		},
	}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface:      []byte("PROTOCOL-PREFACE"),
		CleartextUpgradeToken: "test-protocol",
		Serve:                 serveTestProtocol,
		Upgrade:               acceptTestUpgrade,
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	serverConn, clientConn := net.Pipe()
	go func() {
		_, _ = clientConn.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: test-protocol\r\n\r\n"))
		_, _ = io.Copy(io.Discard, clientConn)
	}()
	_ = server.ServeConn(serverConn)
	clientConn.Close()
	mu.Lock()
	defer mu.Unlock()
	want := []ConnState{StateActive, StateIdle}
	var got []ConnState
	for _, state := range states {
		if state == StateActive || state == StateIdle {
			got = append(got, state)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ConnState transitions = %v, want %v", got, want)
	}
}

func TestServeProtocolConnRejectsTLSWithoutHandshake(t *testing.T) {
	server := &Server{Concurrency: 1}
	if !server.tryAcquireConcurrency() {
		t.Fatal("tryAcquireConcurrency() = false")
	}
	defer server.releaseConcurrency()
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	served := make(chan error, 1)
	go func() {
		served <- server.serveDirectProtocolConn(tls.Server(serverConn, &tls.Config{}), func(protocolServerConn, net.Conn) error {
			return nil
		})
	}()
	select {
	case err := <-served:
		if !errors.Is(err, ErrConcurrencyLimit) {
			t.Fatalf("serveDirectProtocolConn() error = %v, want %v", err, ErrConcurrencyLimit)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rejecting a TLS connection waited for its handshake")
	}
}

// serveDirectProtocolConn closes the connection it refuses for a nil handler.
func TestServeProtocolConnClosesConnWithoutHandler(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	if err := (&Server{}).serveDirectProtocolConn(serverConn, nil); err == nil {
		t.Fatal("serveDirectProtocolConn() accepted a nil handler")
	}
	_ = clientConn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := clientConn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("peer Read() error = %v, want EOF from the closed connection", err)
	}
}

func TestProtocolConnStartedBeforeServeObservesShutdown(t *testing.T) {
	const preface = "PROTOCOL-PREFACE"
	server := &Server{Handler: func(*RequestCtx) {}, Logger: &testLogger{}}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte(preface),
		Serve: func(ctx protocolServerConn, _ net.Conn) error {
			done := ctx.Done()
			if done == nil {
				return errors.New("Done() returned nil")
			}
			select {
			case <-done:
				return nil
			case <-time.After(2 * time.Second):
				return errors.New("shutdown wasn't signaled")
			}
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	served := make(chan error, 1)
	go func() { served <- server.ServeConn(serverConn) }()
	if _, err := io.WriteString(clientConn, preface); err != nil {
		t.Fatalf("writing preface: %v", err)
	}

	// Serve starts after the protocol connection did.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(ln) }()
	waitFor(t, "Serve to register its listener", func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return len(server.ln) != 0
	})
	if err := server.Shutdown(); err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestServerReuseAfterTimedOutShutdownResetsProtocolDone(t *testing.T) {
	const preface = "PROTOCOL-PREFACE"
	var mu sync.Mutex
	var doneClosedAtStart []bool
	server := &Server{Handler: func(*RequestCtx) {}, Logger: &testLogger{}}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte(preface),
		Serve: func(ctx protocolServerConn, c net.Conn) error {
			closed := false
			select {
			case <-ctx.Done():
				closed = true
			default:
			}
			mu.Lock()
			doneClosedAtStart = append(doneClosedAtStart, closed)
			mu.Unlock()
			var one [1]byte
			_, err := c.Read(one[:])
			return err
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	started := func(n int) func() bool {
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(doneClosedAtStart) == n
		}
	}
	serve := func() (net.Listener, chan error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- server.Serve(ln) }()
		return ln, serveDone
	}
	connect := func(ln net.Listener) net.Conn {
		client, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(client, preface); err != nil {
			t.Fatal(err)
		}
		return client
	}

	ln1, serveDone1 := serve()
	client1 := connect(ln1)
	defer client1.Close()
	waitFor(t, "the first protocol connection", started(1))
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := server.ShutdownWithContext(shutdownCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ShutdownWithContext() error = %v, want deadline exceeded", err)
	}
	if err := <-serveDone1; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}

	ln2, serveDone2 := serve()
	client2 := connect(ln2)
	waitFor(t, "the second protocol connection", started(2))
	mu.Lock()
	closedAtStart := doneClosedAtStart[1]
	mu.Unlock()
	if closedAtStart {
		t.Fatal("a protocol connection on the reused server saw Done closed at once")
	}
	client2.Close()
	if err := server.Shutdown(); err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
	if err := <-serveDone2; err != nil {
		t.Fatalf("Serve() error: %v", err)
	}
}

func TestServerCleartextDetectionReportsFirstByte(t *testing.T) {
	const preface = "PROTOCOL-PREFACE"
	for _, tc := range []struct {
		name         string
		rest         string
		wantProtocol bool
	}{
		{"protocol", preface[1:], true},
		{"http1", "OST / HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var states []ConnState
			var serverSide net.Conn
			handlerStarted := make(chan *protocolServerContext, 1)
			server := &Server{
				Handler: func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
				ConnState: func(c net.Conn, state ConnState) {
					mu.Lock()
					defer mu.Unlock()
					if state == StateNew {
						serverSide = c
					}
					states = append(states, state)
				},
				Logger: &testLogger{},
			}
			if err := server.registerProtocol(&protocolRegistration{
				CleartextPreface: []byte(preface),
				Serve: func(ctx protocolServerConn, c net.Conn) error {
					handlerStarted <- ctx.(*protocolServerContext) //nolint:forcetypeassert // the server made this context
					var one [1]byte
					_, err := c.Read(one[:])
					return err
				},
			}); err != nil {
				t.Fatalf("registerProtocol() error: %v", err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			serveDone := make(chan error, 1)
			go func() { serveDone <- server.Serve(ln) }()
			client, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			if _, err := io.WriteString(client, preface[:1]); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "StateActive after the first byte", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return slices.Contains(states, StateActive)
			})
			idleTime := func() int64 {
				mu.Lock()
				c := serverSide
				mu.Unlock()
				server.idleConnsMu.Lock()
				defer server.idleConnsMu.Unlock()
				return server.idleConns[c].Load()
			}
			// Active, and closable by Shutdown past the accept-time grace
			// while the preface or the first request's headers arrive.
			waitFor(t, "the idle time marking a first request being read", func() bool {
				return idleTime() < idleConnClaimedByShutdown
			})
			if _, err := io.WriteString(client, tc.rest); err != nil {
				t.Fatal(err)
			}
			if tc.wantProtocol {
				ctx := <-handlerStarted
				if got := idleTime(); got != 0 {
					t.Fatalf("idle time once the protocol runs = %d, want 0", got)
				}
				ctx.stateMu.Lock()
				reported := ctx.activeReported
				ctx.stateMu.Unlock()
				if !reported {
					t.Fatal("the protocol context doesn't know StateActive was reported")
				}
			} else {
				var response [64]byte
				if _, err := client.Read(response[:]); err != nil {
					t.Fatalf("reading the response: %v", err)
				}
			}
			client.Close()
			waitFor(t, "StateClosed", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return slices.Contains(states, StateClosed)
			})
			mu.Lock()
			active := 0
			for _, state := range states {
				if state == StateActive {
					active++
				}
			}
			got := slices.Clone(states)
			mu.Unlock()
			if active != 1 {
				t.Fatalf("StateActive reported %d times in %v", active, got)
			}
			if err := server.Shutdown(); err != nil {
				t.Fatalf("Shutdown() error: %v", err)
			}
			<-serveDone
		})
	}
}

func TestProtocolLateReleaseAfterServeConnReturned(t *testing.T) {
	var mu sync.Mutex
	var states []ConnState
	server := &Server{ConnState: func(_ net.Conn, state ConnState) {
		mu.Lock()
		states = append(states, state)
		mu.Unlock()
	}}
	var protoCtx protocolServerConn
	var requestCtx *RequestCtx
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	err := server.serveDirectProtocolConn(serverConn, func(ctx protocolServerConn, c net.Conn) error {
		protoCtx = ctx
		requestCtx = ctx.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
		return nil
	})
	if err != nil {
		t.Fatalf("serveDirectProtocolConn() error: %v", err)
	}
	// ServeConn returned: the connection is closed and its idle time pooled.
	protoCtx.ReleaseRequestCtx(requestCtx, nil)
	mu.Lock()
	got := slices.Clone(states)
	mu.Unlock()
	if got[len(got)-1] != StateClosed {
		t.Fatalf("ConnState sequence %v, want it to end with StateClosed", got)
	}
}

type readDeadlineLogConn struct {
	net.Conn

	mu        sync.Mutex
	deadlines []time.Time
}

func (c *readDeadlineLogConn) SetReadDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, deadline)
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(deadline)
}

func (c *readDeadlineLogConn) hasDeadlineAtOrAfter(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, deadline := range c.deadlines {
		if !deadline.IsZero() && !deadline.Before(at) {
			return true
		}
	}
	return false
}

func TestServerDetectionRestartsReadTimeoutAtFirstByte(t *testing.T) {
	server := &Server{
		Handler:           func(*RequestCtx) {},
		ReadTimeout:       time.Second,
		ReduceMemoryUsage: true,
		Logger:            &testLogger{},
	}
	registerTestCleartextProtocol(t, server)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	accepted, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	conn := &readDeadlineLogConn{Conn: accepted}
	served := make(chan error, 1)
	go func() { served <- server.ServeConn(conn) }()
	waitFor(t, "the accept-time deadline", func() bool {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return len(conn.deadlines) != 0
	})
	sentAt := time.Now()
	if _, err := io.WriteString(client, "P"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ReadTimeout to restart at the first byte", func() bool {
		return conn.hasDeadlineAtOrAfter(sentAt.Add(server.ReadTimeout))
	})
	client.Close()
	<-served
}

func TestProtocolRequestLogsLikeHTTP1(t *testing.T) {
	logger := &testLogger{}
	server := &Server{Logger: logger, StreamRequestBody: true}
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	ctx := newTestProtocolServerContext(server, serverConn)
	requestCtx := ctx.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
	requestCtx.Request.SetBodyStream(strings.NewReader("abc"), 3)
	_ = requestCtx.Request.Body()
	ctx.ReleaseRequestCtx(requestCtx, nil)
	logger.lock.Lock()
	out := logger.out
	logger.lock.Unlock()
	if !strings.Contains(out, "Request.Body() reads the entire stream") {
		t.Fatalf("the HTTP/1 warning wasn't logged for a protocol request; log = %q", out)
	}
}

// An upgraded connection's first stream is the Upgrade request itself and
// keeps its number; later streams continue the connection's numbering.
func TestUpgradedProtocolContinuesConnRequestNum(t *testing.T) {
	var mu sync.Mutex
	var nums []uint64
	server := &Server{Handler: func(ctx *RequestCtx) {
		mu.Lock()
		nums = append(nums, ctx.ConnRequestNum())
		mu.Unlock()
	}}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface:      []byte("PROTOCOL-PREFACE"),
		CleartextUpgradeToken: "test-protocol",
		Serve:                 serveTestProtocol,
		Upgrade: func(ctx protocolServerConn, _ net.Conn, _ *Request, _ RequestConfig) (bool, error) {
			requestCtx := ctx.AcquireRequestCtx(&testProtocolStream{})
			mu.Lock()
			nums = append(nums, requestCtx.ConnRequestNum())
			mu.Unlock()
			ctx.ReleaseRequestCtx(requestCtx, nil)
			return true, nil
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	serverConn, clientConn := net.Pipe()
	clientErr := make(chan error, 1)
	go func() {
		// Not pipelined: a request behind an unflushed response isn't upgraded.
		if _, err := io.WriteString(clientConn, "GET /a HTTP/1.1\r\nHost: example.com\r\n\r\n"); err != nil {
			clientErr <- err
			return
		}
		reader := bufio.NewReader(clientConn)
		var resp Response
		if err := resp.Read(reader); err != nil {
			clientErr <- err
			return
		}
		_, err := io.WriteString(clientConn, "GET /up HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: test-protocol\r\n\r\n")
		clientErr <- err
		_, _ = io.Copy(io.Discard, reader)
	}()
	if err := server.ServeConn(serverConn); err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
	clientConn.Close()
	if err := <-clientErr; err != nil {
		t.Fatalf("client: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []uint64{1, 2}; !slices.Equal(nums, want) {
		t.Fatalf("ConnRequestNum sequence = %v, want %v (the Upgrade request is number 2 and the protocol's first stream)", nums, want)
	}
}

type deadlineRefusingConn struct {
	net.Conn
}

var errDeadlineRefused = errors.New("test: deadlines unsupported")

func (deadlineRefusingConn) SetReadDeadline(time.Time) error { return errDeadlineRefused }

// A connection that refuses read deadlines ends before any request, with or
// without a registered protocol.
func TestServerDetectionDeadlineErrorMatchesHTTP1(t *testing.T) {
	run := func(register bool) (int, error) {
		handled := 0
		server := &Server{ReadTimeout: time.Second, Handler: func(*RequestCtx) { handled++ }}
		if register {
			registerTestCleartextProtocol(t, server)
		}
		serverConn, clientConn := net.Pipe()
		defer clientConn.Close()
		go func() {
			_, _ = io.WriteString(clientConn, "GET /x HTTP/1.1\r\nHost: example.com\r\n\r\n")
			_, _ = io.Copy(io.Discard, clientConn)
		}()
		err := server.ServeConn(deadlineRefusingConn{Conn: serverConn})
		return handled, err
	}
	plainHandled, plainErr := run(false)
	handled, err := run(true)
	if plainHandled != 0 || !errors.Is(plainErr, errDeadlineRefused) {
		t.Fatalf("without protocols: handled=%d err=%v", plainHandled, plainErr)
	}
	if handled != plainHandled || !errors.Is(err, errDeadlineRefused) {
		t.Fatalf("with a protocol: handled=%d err=%v, without protocols handled=%d err=%v", handled, err, plainHandled, plainErr)
	}
}

func TestProtocolAcquireRequestCtxLazyRequestTime(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	for _, lazy := range []bool{false, true} {
		ctx := newTestProtocolServerContext(&Server{LazyRequestTime: lazy}, serverConn)
		requestCtx := ctx.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
		if got := requestCtx.time.IsZero(); got != lazy {
			t.Fatalf("LazyRequestTime=%v: time unset = %v", lazy, got)
		}
		before := time.Now()
		if got := requestCtx.Time(); got.Before(before) && lazy {
			t.Fatalf("LazyRequestTime: Time() = %v, read before %v", got, before)
		}
		ctx.ReleaseRequestCtx(requestCtx, nil)
	}
}

// A connection the server closed itself ends without an error, as for HTTP/1.
func TestProtocolServerCloseErrorIsMappedToNil(t *testing.T) {
	serve := func(t *testing.T, server *Server, input string) error {
		t.Helper()
		serverConn, clientConn := net.Pipe()
		defer clientConn.Close()
		go func() {
			_, _ = io.WriteString(clientConn, input)
			_, _ = io.Copy(io.Discard, clientConn)
		}()
		return server.ServeConn(serverConn)
	}
	server := &Server{}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface:      []byte("PROTOCOL-PREFACE"),
		CleartextUpgradeToken: "test-protocol",
		Serve: func(protocolServerConn, net.Conn) error {
			return fmt.Errorf("read: %w", net.ErrClosed)
		},
		Upgrade: func(protocolServerConn, net.Conn, *Request, RequestConfig) (bool, error) {
			return true, fmt.Errorf("read: %w", net.ErrClosed)
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	if err := serve(t, server, "PROTOCOL-PREFACE"); err != nil {
		t.Fatalf("direct protocol: ServeConn() error = %v, want nil", err)
	}
	if err := serve(t, server, "GET /up HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: test-protocol\r\n\r\n"); err != nil {
		t.Fatalf("upgraded protocol: ServeConn() error = %v, want nil", err)
	}
}

func countTestUpgrades(calls *atomic.Int64) func(protocolServerConn, net.Conn, *Request, RequestConfig) (bool, error) {
	return func(protocolServerConn, net.Conn, *Request, RequestConfig) (bool, error) {
		calls.Add(1)
		return true, nil
	}
}

// Upgrade lists protocol names, compared case-insensitively (RFC 9110,
// Section 7.8).
func TestServerUpgradeTokenMatching(t *testing.T) {
	for _, tc := range []struct {
		upgrade  string
		upgraded bool
	}{
		{"test-protocol", true},
		{"TEST-Protocol", true},
		{"test-protocol, websocket", true},
		{"websocket , test-protocol", true},
		{"test-protocolx", false},
		{"websocket", false},
		{"test-protocol/1", false},
	} {
		calls := new(atomic.Int64)
		served := new(atomic.Int64)
		server := &Server{Handler: func(*RequestCtx) { served.Add(1) }}
		if err := server.registerProtocol(&protocolRegistration{
			CleartextPreface:      []byte("PROTOCOL-PREFACE"),
			CleartextUpgradeToken: "test-protocol",
			Serve:                 serveTestProtocol,
			Upgrade:               countTestUpgrades(calls),
		}); err != nil {
			t.Fatalf("registerProtocol() error: %v", err)
		}
		serverConn, clientConn := net.Pipe()
		go func() {
			_, _ = io.WriteString(clientConn, "GET /up HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: "+tc.upgrade+"\r\n\r\n")
			// An HTTP/1 response ends the client's interest; an upgrade ends the connection.
			var resp Response
			_ = resp.Read(bufio.NewReader(clientConn))
			clientConn.Close()
		}()
		if err := server.ServeConn(serverConn); err != nil {
			t.Fatalf("Upgrade %q: ServeConn() error: %v", tc.upgrade, err)
		}
		if got := calls.Load() == 1; got != tc.upgraded {
			t.Fatalf("Upgrade %q: upgraded = %v, want %v", tc.upgrade, got, tc.upgraded)
		}
		if got := served.Load() == 1; got == tc.upgraded {
			t.Fatalf("Upgrade %q: served as HTTP/1 = %v", tc.upgrade, got)
		}
	}
}

func TestServerRegisterProtocolUpgradeTokenCaseInsensitive(t *testing.T) {
	server := &Server{}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("AAAA"), CleartextUpgradeToken: "test-protocol", Serve: serveTestProtocol, Upgrade: declineTestUpgrade,
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("BBBB"), CleartextUpgradeToken: "TEST-PROTOCOL", Serve: serveTestProtocol, Upgrade: declineTestUpgrade,
	})
	if err == nil {
		t.Fatal("registering an upgrade token that differs only in case succeeded")
	}
}

func TestProtocolAcquireReplacementRequestCtx(t *testing.T) {
	var mu sync.Mutex
	var states []ConnState
	server := &Server{ConnState: func(_ net.Conn, state ConnState) {
		mu.Lock()
		states = append(states, state)
		mu.Unlock()
	}}
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	ctx := newTestProtocolServerContext(server, serverConn)
	stream := &testProtocolStream{Context: context.Background()}

	first := ctx.AcquireRequestCtx(stream)
	replacement := ctx.AcquireReplacementRequestCtx(stream, first)
	if replacement == first {
		t.Fatal("the replacement is the replaced context")
	}
	if got, want := replacement.ConnRequestNum(), first.ConnRequestNum(); got != want {
		t.Fatalf("replacement ConnRequestNum() = %d, want %d", got, want)
	}
	if replacement.ConnID() != first.ConnID() || replacement.Conn() != first.Conn() {
		t.Fatal("the replacement doesn't share the replaced context's connection")
	}
	ctx.ReleaseRequestCtx(replacement, nil)
	next := ctx.AcquireRequestCtx(stream)
	if got := next.ConnRequestNum(); got != first.ConnRequestNum()+1 {
		t.Fatalf("the request after a replacement is number %d, want %d", got, first.ConnRequestNum()+1)
	}
	ctx.ReleaseRequestCtx(next, nil)
	mu.Lock()
	got := slices.Clone(states)
	mu.Unlock()
	if want := []ConnState{StateActive}; !slices.Equal(got, want) {
		t.Fatalf("ConnState sequence %v, want %v (the replaced context is still active)", got, want)
	}
	ctx.ReleaseRequestCtx(first, nil)
	mu.Lock()
	got = slices.Clone(states)
	mu.Unlock()
	if want := []ConnState{StateActive, StateIdle}; !slices.Equal(got, want) {
		t.Fatalf("ConnState sequence %v, want %v", got, want)
	}
}

// A config GetConfigForClient returns gets the registrations' ALPN order and
// keeps its own version floor; a prepared one is used as is, a shared one is
// cloned, and one that can't negotiate the protocols' version doesn't offer
// them.
func TestServerRegisterProtocolWrapsGetConfigForClient(t *testing.T) {
	user := &tls.Config{NextProtos: []string{"http/1.1"}}
	prepared := &tls.Config{NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12}
	tooLow := &tls.Config{MaxVersion: tls.VersionTLS11, NextProtos: []string{"h2", "http/1.1"}}
	var want *tls.Config
	var wantErr error
	calls := 0
	server := &Server{TLSConfig: &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			calls++
			return want, wantErr
		},
	}}
	handler := serveTestProtocol
	if err := server.registerProtocol(&protocolRegistration{
		ALPN: []string{"h2"}, FallbackALPN: []string{"http/1.1"}, MinTLSVersion: tls.VersionTLS12, Serve: handler,
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	callback := server.TLSConfig.GetConfigForClient
	hello := &tls.ClientHelloInfo{}

	want = user
	got, err := callback(hello)
	if err != nil || got == nil || got == user {
		t.Fatalf("a shared returned config wasn't cloned: %v, %v", got, err)
	}
	if !slices.Equal(got.NextProtos, []string{"h2", "http/1.1"}) || got.MinVersion != 0 {
		t.Fatalf("prepared returned config: NextProtos %v, MinVersion %x", got.NextProtos, got.MinVersion)
	}
	if !slices.Equal(user.NextProtos, []string{"http/1.1"}) || user.MinVersion != 0 {
		t.Fatalf("the user's config was mutated: %v %x", user.NextProtos, user.MinVersion)
	}
	want = prepared
	if got, err = callback(hello); err != nil || got != prepared {
		t.Fatalf("a prepared returned config was replaced: %v, %v", got, err)
	}
	want = nil
	if got, err = callback(hello); err != nil || got != nil {
		t.Fatalf("nil return = %v, %v", got, err)
	}
	wantErr = errors.New("no config")
	if _, err = callback(hello); err == nil {
		t.Fatal("the callback's error was dropped")
	}
	wantErr = nil
	want = tooLow
	if got, err = callback(hello); err != nil || got == tooLow || !slices.Equal(got.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("a returned config that negotiates TLS 1.1 at most: %v, NextProtos %v; want a copy that doesn't offer h2", err, got.NextProtos)
	}
	if !slices.Equal(tooLow.NextProtos, []string{"h2", "http/1.1"}) {
		t.Fatalf("the returned config was mutated: %v", tooLow.NextProtos)
	}
	if calls != 5 {
		t.Fatalf("user callback called %d times, want 5", calls)
	}

	// A later registration rebuilds the wrapper around the user's callback.
	if err := server.registerProtocol(&protocolRegistration{
		ALPN: []string{"foo"}, Serve: handler,
	}); err != nil {
		t.Fatalf("second registerProtocol() error: %v", err)
	}
	want = user
	got, err = server.TLSConfig.GetConfigForClient(hello)
	if err != nil || !slices.Equal(got.NextProtos, []string{"h2", "foo", "http/1.1"}) {
		t.Fatalf("after two registrations: NextProtos %v, err %v", got.NextProtos, err)
	}
	if calls != 6 {
		t.Fatalf("user callback called %d times, want 6 (wrappers stacked)", calls)
	}
}

// With two registrations, Server.TLSConfig and a config GetConfigForClient
// returns offer the protocols in the same order.
func TestServerRegisterProtocolOrdersALPNAlike(t *testing.T) {
	server := &Server{TLSConfig: &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return &tls.Config{}, nil },
	}}
	handler := serveTestProtocol
	for _, registration := range []protocolRegistration{
		{ALPN: []string{"h2"}, FallbackALPN: []string{"http/1.1"}, Serve: handler},
		{ALPN: []string{"foo"}, Serve: handler},
	} {
		if err := server.registerProtocol(&registration); err != nil {
			t.Fatalf("registerProtocol() error: %v", err)
		}
	}
	returned, err := server.TLSConfig.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetConfigForClient() error: %v", err)
	}
	if own := server.TLSConfig.NextProtos; !slices.Equal(own, returned.NextProtos) {
		t.Fatalf("NextProtos = %v in Server.TLSConfig, %v in the returned config", own, returned.NextProtos)
	}
}

// halfCloseRecorder is a connection that records the half-close a drain of
// replayed input begins with.
type halfCloseRecorder struct {
	net.Conn

	halfClosed *atomic.Bool
}

func (c halfCloseRecorder) CloseWrite() error {
	c.halfClosed.Store(true)
	if closer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return nil
}

type halfCloseRecorderListener struct {
	net.Listener

	halfClosed *atomic.Bool
}

func (ln halfCloseRecorderListener) Accept() (net.Conn, error) {
	c, err := ln.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return halfCloseRecorder{Conn: c, halfClosed: ln.halfClosed}, nil
}

// failedFirstRequest sends request to a server that detects preface, if it is
// not empty, and returns the status of the answer, the error the close that
// follows it ends the client's reads with, and whether the server drained
// input before it closed.
func failedFirstRequest(t *testing.T, preface, request string) (status int, closeErr error, drained bool) {
	t.Helper()
	server := &Server{Handler: func(*RequestCtx) {}, Logger: &testLogger{}}
	client, halfClosed := dialDetectionServer(t, server, preface)
	if _, err := io.WriteString(client, request); err != nil {
		t.Fatalf("write: %v", err)
	}
	reader := bufio.NewReader(client)
	var resp Response
	if err := resp.Read(reader); err != nil {
		t.Fatalf("reading the error response: %v", err)
	}
	_, closeErr = io.Copy(io.Discard, reader)
	return resp.StatusCode(), closeErr, halfClosed.Load()
}

// dialDetectionServer serves server, which detects preface if it is not
// empty, and returns a connection to it with whether the server has
// half-closed one, as it does to drain input before a close.
func dialDetectionServer(t *testing.T, server *Server, preface string) (client net.Conn, halfClosed *atomic.Bool) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error: %v", err)
	}
	halfClosed = new(atomic.Bool)
	if preface != "" {
		if err := server.registerProtocol(&protocolRegistration{
			CleartextPreface: []byte(preface),
			Serve:            serveTestProtocol,
		}); err != nil {
			t.Fatalf("registerProtocol() error: %v", err)
		}
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(halfCloseRecorderListener{Listener: listener, halfClosed: halfClosed})
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.ShutdownWithContext(ctx)
		<-serveDone
	})
	client, err = net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("Dial() error: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	return client, halfClosed
}

// A request that fails to parse on a replayed cleartext prefix alone is
// answered, and the rest of what came with it is drained before the close: a
// server without protocols has read all of it by then, and closes as cleanly.
func TestServerDetectionParseErrorDrainsInput(t *testing.T) {
	// The request line HTTP/1 rejects is complete within the preface's
	// length. What follows it fits one read of a server without protocols.
	const preface = "X * HTTP/9.9\r\n\r\nPREFACE"
	request := "X * HTTP/9.9\r\n\r\nPREFACX" + strings.Repeat("x", 1000)
	for _, tc := range []struct {
		name    string
		preface string
	}{
		{name: "without protocols"},
		{name: "with a protocol", preface: preface},
	} {
		status, closeErr, drained := failedFirstRequest(t, tc.preface, request)
		if status != StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", tc.name, status)
		}
		if closeErr != nil {
			t.Fatalf("%s: the close carried unread input: %v", tc.name, closeErr)
		}
		if drained != (tc.preface != "") {
			t.Fatalf("%s: drained = %v", tc.name, drained)
		}
	}
}

// Once the parser has read past the replayed prefix, a request that fails is
// closed as it is without protocols: at once, with no drain to wait for.
func TestServerDetectionErrorPastPrefixClosesAtOnce(t *testing.T) {
	const preface = "PROTOCOL-PREFACE"
	for _, tc := range []struct {
		name    string
		request string
	}{
		{name: "request line", request: "PROTOCOL-PRE * HTTP/9.9\r\n\r\n"},
		{name: "oversized body", request: "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 999999999\r\n\r\n"},
	} {
		status, _, drained := failedFirstRequest(t, preface, tc.request)
		if status < 400 {
			t.Fatalf("%s: status %d, want an error", tc.name, status)
		}
		if drained {
			t.Fatalf("%s: the server drained input before the close", tc.name)
		}
	}
}

// With ReduceMemoryUsage the reader that replays the prefix is released once
// a request ends within it, and the next request is read from the connection.
// One that fails there is closed as it is without protocols: there is nothing
// behind a prefix to drain.
func TestServerDetectionErrorOnLaterRequestClosesAtOnce(t *testing.T) {
	// A preface longer than the first request: detection reads no further
	// than the preface, so the request is replayed whole.
	const first = "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
	for _, tc := range []struct {
		name    string
		preface string
	}{
		{name: "without protocols"},
		{name: "with a protocol", preface: strings.Repeat("P", 2*len(first))},
	} {
		server := &Server{
			ReduceMemoryUsage: true,
			Handler:           func(ctx *RequestCtx) { ctx.SetBodyString("ok") },
			Logger:            &testLogger{},
		}
		client, halfClosed := dialDetectionServer(t, server, tc.preface)
		reader := bufio.NewReader(client)
		var resp Response
		for i, request := range []string{first, "X * HTTP/9.9\r\n\r\n"} {
			if _, err := io.WriteString(client, request); err != nil {
				t.Fatalf("%s: writing request %d: %v", tc.name, i+1, err)
			}
			if err := resp.Read(reader); err != nil {
				t.Fatalf("%s: reading response %d: %v", tc.name, i+1, err)
			}
		}
		if resp.StatusCode() != StatusBadRequest {
			t.Fatalf("%s: status %d for the second request, want 400", tc.name, resp.StatusCode())
		}
		// The server closes; the client's side stays open, which a drain
		// would wait on.
		if _, err := io.Copy(io.Discard, reader); err != nil {
			t.Fatalf("%s: reading to the close: %v", tc.name, err)
		}
		if halfClosed.Load() {
			t.Fatalf("%s: the server drained input before the close", tc.name)
		}
	}
}

// A server that gives a waiting connection's read buffer back, as it does
// with ReduceMemoryUsage, waits for the next request on the connection
// itself. The first request isn't all there: detection has taken its start
// off the connection, and it is read from the replayed prefix first, whether
// the request ends within the prefix or goes on past it. The requests after
// it are waited for on the connection.
func TestServerDetectionReplaysPrefixAheadOfIdleWait(t *testing.T) {
	const request = "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
	for name, preface := range map[string]string{
		"a request within the prefix":      strings.Repeat("P", 2*len(request)),
		"a request longer than the prefix": "PP",
	} {
		t.Run(name, func(t *testing.T) {
			server := &Server{
				ReduceMemoryUsage: true,
				// What is left of a request without its start can be a request too.
				Handler: func(ctx *RequestCtx) { ctx.SetBody(ctx.Method()) },
				Logger:  &testLogger{},
			}
			if err := server.registerProtocol(&protocolRegistration{
				CleartextPreface: []byte(preface),
				Serve:            serveTestProtocol,
			}); err != nil {
				t.Fatal(err)
			}
			// A connection of package net's own, which the wait reads directly.
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			serveDone := make(chan error, 1)
			go func() { serveDone <- server.Serve(listener) }()
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = server.ShutdownWithContext(ctx)
				<-serveDone
			}()
			client, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_ = client.SetDeadline(time.Now().Add(2 * time.Second))
			reader := bufio.NewReader(client)
			for i := 1; i <= 2; i++ {
				if _, err := io.WriteString(client, request); err != nil {
					t.Fatalf("writing request %d: %v", i, err)
				}
				var resp Response
				if err := resp.Read(reader); err != nil {
					t.Fatalf("reading response %d: %v", i, err)
				}
				if resp.StatusCode() != StatusOK || string(resp.Body()) != MethodGet {
					t.Fatalf("response %d: status %d for a request with the method %q, want the GET that was sent", i, resp.StatusCode(), resp.Body())
				}
			}
		})
	}
}

// What replays a cleartext prefix is taken from a pool, and goes on reading
// for whoever has the connection after the server: a hijack handler reads
// the rest of its own connection through it, while other connections, which
// take theirs from the same pool, come and go.
func TestServerDetectionReplayStaysWithHijackedConnection(t *testing.T) {
	proceed := make(chan struct{})
	got := make(chan string, 1)
	server := &Server{
		Logger: &testLogger{},
		Handler: func(ctx *RequestCtx) {
			if string(ctx.Path()) != "/hijack" {
				ctx.SetBodyString("ok")
				return
			}
			ctx.Hijack(func(c net.Conn) {
				<-proceed
				rest := make([]byte, len("rest"))
				_, err := io.ReadFull(c, rest)
				got <- fmt.Sprint(string(rest), " ", err)
			})
		},
	}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"),
		Serve:            serveTestProtocol,
	}); err != nil {
		t.Fatal(err)
	}
	request := func(path string) net.Conn {
		t.Helper()
		serverConn, client := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		go func() { _ = server.ServeConn(serverConn) }()
		_ = client.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(client, "GET "+path+" HTTP/1.1\r\nHost: example.com\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		var resp Response
		if err := resp.Read(bufio.NewReader(client)); err != nil || resp.StatusCode() != StatusOK {
			t.Fatalf("GET %s: status %d, %v", path, resp.StatusCode(), err)
		}
		return client
	}
	hijacked := request("/hijack")
	// Each takes what replays its prefix from the pool, and gives it back.
	for range 16 {
		_ = request("/").Close()
	}
	// A pipe's write waits for its reader.
	close(proceed)
	if _, err := io.WriteString(hijacked, "rest"); err != nil {
		t.Fatal(err)
	}
	if rest := <-got; rest != "rest <nil>" {
		t.Fatalf("the hijack handler read %q of its connection, want what the client sent it", rest)
	}
}

// Shutdown signals and waits for protocol connections served directly, with
// no listener; a deadline closes them.
func TestServerShutdownWithoutListenerStopsProtocolConns(t *testing.T) {
	server := &Server{Logger: &testLogger{}}
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.serveDirectProtocolConn(serverConn, func(ctx protocolServerConn, _ net.Conn) error {
			<-ctx.Done()
			return nil
		})
	}()
	waitFor(t, "protocol connection registered", func() bool { return server.protocolConnCount() == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("ShutdownWithContext() error: %v", err)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("serveDirectProtocolConn() error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("serveDirectProtocolConn() didn't return after Shutdown")
	}

	// A handler that ignores Done is closed at the deadline, without an error
	// (a TCP connection: the server-closed read error is net.ErrClosed).
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	tcpClient, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer tcpClient.Close()
	serverConn = <-accepted
	go func() {
		serveDone <- server.serveDirectProtocolConn(serverConn, func(_ protocolServerConn, c net.Conn) error {
			var one [1]byte
			_, err := c.Read(one[:])
			return err
		})
	}()
	waitFor(t, "protocol connection registered", func() bool { return server.protocolConnCount() == 1 })
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := server.ShutdownWithContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ShutdownWithContext() error = %v, want deadline exceeded", err)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("serveDirectProtocolConn() error after the deadline close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the protocol connection wasn't closed at the deadline")
	}
}

// Without a listener an HTTP/1 connection served directly is left alone.
func TestServerShutdownWithoutListenerLeavesHTTP1Conns(t *testing.T) {
	server := &Server{Handler: func(ctx *RequestCtx) { ctx.SetBodyString("ok") }}
	serverConn, clientConn := net.Pipe()
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.ServeConn(serverConn) }()
	reader := bufio.NewReader(clientConn)
	request := func() {
		t.Helper()
		if _, err := io.WriteString(clientConn, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		var resp Response
		if err := resp.Read(reader); err != nil {
			t.Fatal(err)
		}
		if string(resp.Body()) != "ok" {
			t.Fatalf("body %q", resp.Body())
		}
	}
	request()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := server.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("ShutdownWithContext() error: %v", err)
	}
	request()
	clientConn.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
}

// A server's first protocol connection can arrive on its own, while
// Shutdown waits for a listener's HTTP/1 connections. None of these
// connections waits for Shutdown to release the server's lock.
func TestFirstDirectProtocolConnectionsDuringShutdown(t *testing.T) {
	server := &Server{}
	server.NextProto("custom", func(net.Conn) error { return nil })
	if err := server.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if server.protocols != nil {
		t.Fatal("NextProto or Shutdown gave the server protocol state")
	}

	// Hold Shutdown open as a request on the listener would.
	server.ln = []net.Listener{}
	server.open.Add(1)
	shutdown := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout(5*time.Second))
	defer cancel()
	go func() { shutdown <- server.ShutdownWithContext(ctx) }()
	waitFor(t, "shutdown to start", func() bool { return server.stop.Load() != 0 })
	const n = 16
	started := make(chan bool, n)
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish); server.open.Add(-1) })
	defer release()
	served := make(chan error, n)
	for range n {
		c, peer := net.Pipe()
		go func() {
			defer peer.Close()
			served <- server.serveDirectProtocolConn(c, func(owner protocolServerConn, _ net.Conn) error {
				select {
				case <-owner.Done():
					started <- true
				default:
					started <- false
				}
				<-finish
				return nil
			})
		}()
	}
	for range n {
		select {
		case stopped := <-started:
			if !stopped {
				t.Error("a connection started during shutdown got an open Done")
			}
		case <-ctx.Done():
			t.Fatal("a direct serve waited for shutdown")
		}
	}
	if got := server.protocolConnCount(); got != n {
		t.Fatalf("registered %d connections, want %d", got, n)
	}
	release()
	for range n {
		if err := <-served; err != nil {
			t.Error(err)
		}
	}
	if err := <-shutdown; err != nil {
		t.Fatal(err)
	}
	if got := server.protocolConnCount(); got != 0 {
		t.Fatalf("still tracking %d connections", got)
	}
}

// A protocol connection that starts while Shutdown waits is told to stop.
func TestProtocolConnRegisteringDuringShutdownSeesDone(t *testing.T) {
	server := &Server{Logger: &testLogger{}}
	first, firstPeer := net.Pipe()
	defer firstPeer.Close()
	second, secondPeer := net.Pipe()
	defer secondPeer.Close()
	secondDone := make(chan bool, 1)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.serveDirectProtocolConn(first, func(ctx protocolServerConn, _ net.Conn) error {
			<-ctx.Done()
			// Shutdown is waiting for this connection now.
			return server.serveDirectProtocolConn(second, func(ctx protocolServerConn, _ net.Conn) error {
				select {
				case <-ctx.Done():
					secondDone <- true
				default:
					secondDone <- false
				}
				return nil
			})
		})
	}()
	waitFor(t, "protocol connection registered", func() bool { return server.protocolConnCount() == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("ShutdownWithContext() error: %v", err)
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("serveDirectProtocolConn() error: %v", err)
	}
	if !<-secondDone {
		t.Fatal("a protocol connection started during Shutdown got an open Done")
	}
}

// With a cleartext preface registered, Shutdown still closes a connection
// that sent nothing, or stalled inside the preface or its first request's
// headers, once the accept-time grace has passed, and what the close then
// delivers isn't served, as without protocols.
func TestServerShutdownClosesDetectedConnectionPastItsGrace(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		first, rest string
	}{
		{"idle/http1", "", "GET / HTTP/1.1\r\nHost: a\r\n\r\n"},
		{"idle/protocol", "", "PROTOCOL"},
		{"preface/http1", "PROTO", "X / HTTP/1.1\r\nHost: a\r\n\r\n"},
		{"preface/protocol", "PROTO", "COL"},
		{"headers/http1", "GET / HTTP/1.1\r\nHost: a\r\n", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handled := make(chan string, 2)
			states := make(chan ConnState, 8)
			closed := make(chan struct{})
			logs := &testLogger{}
			s := &Server{
				Handler: func(*RequestCtx) { handled <- "http1" },
				Logger:  logs,
				ConnState: func(_ net.Conn, st ConnState) {
					states <- st
					if st == StateClosed {
						close(closed)
					}
				},
			}
			err := s.registerProtocol(&protocolRegistration{
				CleartextPreface: []byte("PROTOCOL"),
				Serve: func(protocolServerConn, net.Conn) error {
					handled <- "protocol"
					return nil
				},
			})
			if err != nil {
				t.Fatalf("registerProtocol() error: %v", err)
			}
			// The rest arrives only once Shutdown closes the connection.
			conn := newNextRequestOnCloseConn(tc.first, tc.rest)
			served := make(chan error, 1)
			go func() { served <- s.Serve(newOneConnListener(conn)) }()
			<-conn.waitingForNextRequest

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout(30*time.Second))
			defer cancel()
			if err := s.ShutdownWithContext(ctx); err != nil {
				t.Fatalf("ShutdownWithContext() error: %v", err)
			}
			if err := <-served; err != nil {
				t.Fatalf("Serve() error: %v", err)
			}
			// The server logs, if at all, before it reports the connection closed.
			<-closed
			close(states)
			active := false
			for st := range states {
				active = active || st == StateActive
			}
			if want := tc.first != ""; active != want {
				t.Fatalf("StateActive fired: %v, want %v", active, want)
			}
			select {
			case by := <-handled:
				t.Fatalf("%s served a connection Shutdown closed", by)
			default:
			}
			if logs.out != "" {
				t.Fatalf("server log = %q, want nothing", logs.out)
			}
		})
	}
}

// A handler that TimeoutHandler gave up on may keep its context after all,
// with TimeoutErrorWithResponse. A protocol that was told to wait for the
// context's release still hears that the handler is done with it, once; what
// the context holds isn't released, since the application keeps it.
func TestProtocolReleaseReportsLateRetention(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	ctx := newTestProtocolServerContext(&Server{}, serverConn)
	stream := &testProtocolStream{Context: context.Background()}
	requestCtx := ctx.AcquireRequestCtx(stream)
	var closes atomic.Int32
	requestCtx.SetUserValue("closer", countingCloser{closes: &closes})
	proceed := make(chan struct{})
	handler := TimeoutHandler(func(ctx *RequestCtx) {
		<-proceed
		ctx.TimeoutErrorWithResponse(&Response{})
	}, 10*time.Millisecond, "timeout")
	handler(requestCtx)
	if requestCtx.LastTimeoutErrorResponse() == nil {
		t.Fatal("the handler didn't time out")
	}
	reported := make(chan protocolStream, 2)
	if got := ctx.ReleaseRequestCtx(requestCtx, func(stream protocolStream) { reported <- stream }); got != protocol.Releasing {
		t.Fatalf("ReleaseRequestCtx() = %d under a handler that still runs, want protocol.Releasing", got)
	}
	close(proceed)
	select {
	case got := <-reported:
		if got != protocolStream(stream) {
			t.Fatal("the release was reported for another stream")
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the handler's end wasn't reported once it kept the context")
	}
	select {
	case <-reported:
		t.Fatal("the handler's end was reported twice")
	case <-time.After(20 * time.Millisecond):
	}
	if closes.Load() != 0 {
		t.Fatal("a context the application keeps had its user values closed")
	}

	// One kept from the start has no end to report.
	kept := ctx.AcquireRequestCtx(stream)
	kept.TimeoutError("timeout")
	if got := ctx.ReleaseRequestCtx(kept, func(protocolStream) { reported <- nil }); got != protocol.Retained {
		t.Fatalf("ReleaseRequestCtx() = %d for a context kept with TimeoutError, want protocol.Retained", got)
	}
	select {
	case <-reported:
		t.Fatal("a release was reported for a context the application keeps")
	case <-time.After(20 * time.Millisecond):
	}
}

// A protocol stream's SetBodyStreamWriter writer starts when its body is
// read, so after the handler. One whose body is never read runs when the
// RequestCtx is released, its writes failing. The context stays out of
// the pool until the writer returns. The user values can close earlier.
func TestProtocolStreamBodyWriterRunsAfterTheHandler(t *testing.T) {
	const wait = 20 * time.Millisecond
	server := &Server{Logger: &testLogger{}}
	conn, peer := net.Pipe()
	defer peer.Close()
	err := server.serveDirectProtocolConn(conn, func(ctx protocolServerConn, c net.Conn) error {
		stream := &testProtocolStream{Context: context.Background()}

		requestCtx := ctx.AcquireRequestCtx(stream)
		started := make(chan struct{})
		requestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
			close(started)
			_, _ = w.WriteString("data")
		})
		select {
		case <-started:
			return errors.New("the writer started with the call")
		case <-time.After(wait):
		}
		body, err := io.ReadAll(requestCtx.Response.BodyStream())
		if err != nil || string(body) != "data" {
			return fmt.Errorf("body = %q, %v", body, err)
		}
		if ctx.ReleaseRequestCtx(requestCtx, nil) != protocol.Pooled {
			return errors.New("a finished writer kept its context out of the pool")
		}

		requestCtx = ctx.AcquireRequestCtx(stream)
		started = make(chan struct{})
		flushed := make(chan error, 1)
		finish := make(chan struct{})
		var closes atomic.Int32
		requestCtx.SetUserValue("closer", countingCloser{closes: &closes})
		requestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
			close(started)
			_, _ = w.WriteString("data")
			flushed <- w.Flush()
			<-finish
		})
		requestCtx.Error("replaced", StatusInternalServerError)
		select {
		case <-started:
			return errors.New("the replaced writer started during the handler")
		case <-time.After(wait):
		}
		reported := make(chan protocolStream, 1)
		if ctx.ReleaseRequestCtx(requestCtx, func(stream protocolStream) { reported <- stream }) != protocol.Releasing {
			return errors.New("a context its writer may still use wasn't reported as being released")
		}
		select {
		case err := <-flushed:
			if err == nil {
				return errors.New("the replaced writer's Flush succeeded")
			}
		case <-time.After(testTimeout(time.Second)):
			return errors.New("the replaced writer never ran")
		}
		next := ctx.AcquireRequestCtx(stream)
		defer ctx.ReleaseRequestCtx(next, nil)
		if next == requestCtx {
			return errors.New("the replaced writer's context was reused")
		}
		select {
		case <-reported:
			return errors.New("the context was reported released under its writer")
		default:
		}
		close(finish)
		select {
		case released := <-reported:
			if released != protocolStream(stream) {
				return errors.New("the release was reported for another stream")
			}
		case <-time.After(testTimeout(time.Second)):
			return errors.New("the release wasn't reported after the writer returned")
		}
		if closes.Load() != 1 {
			return fmt.Errorf("the context's user value was closed %d times when its release was reported, want once", closes.Load())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Outside a protocol stream SetBodyStreamWriter starts its writer with the
// call, and so always runs it.
func TestSetBodyStreamWriterStartsWithTheCall(t *testing.T) {
	started := make(chan struct{}, 2)
	sw := func(*bufio.Writer) { started <- struct{}{} }
	var resp Response
	resp.SetBodyStreamWriter(sw)
	var req Request
	req.SetBodyStreamWriter(sw)
	for range 2 {
		select {
		case <-started:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("a writer didn't start with the call")
		}
	}
	_ = resp.CloseBodyStream()
	_ = req.CloseBodyStream()
}

// Upgrade protocol versions compare exactly; only the name is case-insensitive.
func TestServerUpgradeTokenVersionIsCaseSensitive(t *testing.T) {
	for _, tc := range []struct {
		upgrade  string
		upgraded bool
	}{
		{"example/RevA", true},
		{"EXAMPLE/RevA", true},
		{"example/reva", false},
		{"example", false},
	} {
		calls := new(atomic.Int64)
		server := &Server{Handler: func(*RequestCtx) {}}
		if err := server.registerProtocol(&protocolRegistration{
			CleartextPreface:      []byte("PROTOCOL-PREFACE"),
			CleartextUpgradeToken: "example/RevA",
			Serve:                 serveTestProtocol,
			Upgrade:               countTestUpgrades(calls),
		}); err != nil {
			t.Fatalf("registerProtocol() error: %v", err)
		}
		serverConn, clientConn := net.Pipe()
		go func() {
			_, _ = io.WriteString(clientConn, "GET /up HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: "+tc.upgrade+"\r\n\r\n")
			var resp Response
			_ = resp.Read(bufio.NewReader(clientConn))
			clientConn.Close()
		}()
		if err := server.ServeConn(serverConn); err != nil {
			t.Fatalf("Upgrade %q: ServeConn() error: %v", tc.upgrade, err)
		}
		if got := calls.Load() == 1; got != tc.upgraded {
			t.Fatalf("Upgrade %q: upgraded = %v, want %v", tc.upgrade, got, tc.upgraded)
		}
	}
	// Distinct versions of one protocol coexist; the same version doesn't.
	server := &Server{}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("AAAA"), CleartextUpgradeToken: "example/RevA", Serve: serveTestProtocol, Upgrade: declineTestUpgrade,
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("BBBB"), CleartextUpgradeToken: "EXAMPLE/reva", Serve: serveTestProtocol, Upgrade: declineTestUpgrade,
	}); err != nil {
		t.Fatalf("registering a different version failed: %v", err)
	}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("CCCC"), CleartextUpgradeToken: "EXAMPLE/RevA", Serve: serveTestProtocol, Upgrade: declineTestUpgrade,
	}); err == nil {
		t.Fatal("registering the same version with another case succeeded")
	}
}

// A context that is used again keeps no stale timestamp under LazyRequestTime.
func TestProtocolReusedRequestCtxLazyRequestTime(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	server := &Server{}
	ctx := newTestProtocolServerContext(server, serverConn)
	stream := &testProtocolStream{Context: context.Background()}
	first := ctx.AcquireRequestCtx(stream)
	if first.time.IsZero() {
		t.Fatal("eager acquisition left the time unset")
	}
	ctx.ReleaseRequestCtx(first, nil)
	server.LazyRequestTime = true
	second := ctx.AcquireRequestCtx(stream)
	defer ctx.ReleaseRequestCtx(second, nil)
	if !second.time.IsZero() {
		t.Fatalf("a context kept its old time %v under LazyRequestTime", second.time)
	}
}

// ServeConn doesn't report a connection the protocol closed itself.
func TestServeConnIgnoresTheProtocolsOwnClose(t *testing.T) {
	server := &Server{}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("PROTOCOL-PREFACE"),
		Serve: func(_ protocolServerConn, c net.Conn) error {
			return c.Close()
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	// A TCP connection: its second Close reports net.ErrClosed (a pipe's is silent).
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	clientConn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	serverConn := <-accepted
	go func() {
		_, _ = io.WriteString(clientConn, "PROTOCOL-PREFACE")
		_, _ = io.Copy(io.Discard, clientConn)
	}()
	if err := server.ServeConn(serverConn); err != nil {
		t.Fatalf("ServeConn() error: %v", err)
	}
}

// closeErrConn reports err from Close, as a wrapper that closed the
// connection on its own does.
type closeErrConn struct {
	net.Conn

	err error
}

func (c closeErrConn) Close() error {
	_ = c.Conn.Close()
	return c.err
}

// ServeConn keeps reporting a wrapper's Close error unless a protocol served
// the connection and closed it itself.
func TestServeConnReportsHTTP1CloseErrors(t *testing.T) {
	errOther := errors.New("wrapper close failed")
	serveWith := func(t *testing.T, server *Server, request string, closeErr error) error {
		t.Helper()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		accepted := make(chan net.Conn, 1)
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				accepted <- conn
			}
		}()
		clientConn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer clientConn.Close()
		go func() {
			_, _ = io.WriteString(clientConn, request)
			_, _ = io.Copy(io.Discard, clientConn)
		}()
		return server.ServeConn(closeErrConn{<-accepted, closeErr})
	}
	serve := func(t *testing.T, server *Server, request string) error {
		t.Helper()
		return serveWith(t, server, request, net.ErrClosed)
	}
	handler := func(ctx *RequestCtx) { ctx.SetConnectionClose() }
	const request = "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
	if err := serve(t, &Server{Handler: handler}, request); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("plain HTTP/1 ServeConn() error = %v, want the wrapper's net.ErrClosed", err)
	}

	server := &Server{Handler: handler}
	if err := server.registerProtocol(&protocolRegistration{
		CleartextPreface:      []byte("PROTOCOL-PREFACE"),
		CleartextUpgradeToken: "example",
		Serve:                 serveTestProtocol,
		Upgrade:               acceptTestUpgrade,
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	if err := serve(t, server, request); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("HTTP/1 request with a protocol registered: ServeConn() error = %v, want the wrapper's net.ErrClosed", err)
	}
	const upgrade = "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: example\r\n\r\n"
	if err := serve(t, server, upgrade); err != nil {
		t.Fatalf("upgraded connection: ServeConn() error = %v", err)
	}
	if err := serve(t, server, "PROTOCOL-PREFACE"); err != nil {
		t.Fatalf("detected protocol: ServeConn() error = %v", err)
	}
	// Another Close error surfaces whoever served the connection.
	if err := serveWith(t, server, request, errOther); !errors.Is(err, errOther) {
		t.Fatalf("HTTP/1 request, other Close error: ServeConn() error = %v", err)
	}
	if err := serveWith(t, server, "PROTOCOL-PREFACE", errOther); !errors.Is(err, errOther) {
		t.Fatalf("detected protocol, other Close error: ServeConn() error = %v", err)
	}

	// A declined upgrade is served as HTTP/1.
	declining := &Server{Handler: handler}
	if err := declining.registerProtocol(&protocolRegistration{
		CleartextPreface:      []byte("PROTOCOL-PREFACE"),
		CleartextUpgradeToken: "example",
		Serve:                 serveTestProtocol,
		Upgrade:               declineTestUpgrade,
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	if err := serve(t, declining, upgrade); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("declined upgrade: ServeConn() error = %v, want the wrapper's net.ErrClosed", err)
	}

	// A serving error keeps precedence over the Close error.
	failing := &Server{Handler: handler}
	errServe := errors.New("protocol failed")
	if err := failing.registerProtocol(&protocolRegistration{
		CleartextPreface: []byte("PROTOCOL-PREFACE"),
		Serve: func(_ protocolServerConn, c net.Conn) error {
			_ = c.Close()
			return errServe
		},
	}); err != nil {
		t.Fatalf("registerProtocol() error: %v", err)
	}
	if err := serve(t, failing, "PROTOCOL-PREFACE"); !errors.Is(err, errServe) {
		t.Fatalf("failing protocol: ServeConn() error = %v, want the serving error", err)
	}
}

// The protocol sees the final HijackSetNoResponse setting whatever the
// order of the calls. TryHijack alone doesn't ask it for an error response.
func TestRequestCtxHijackFinalNoResponseSetting(t *testing.T) {
	owner := &protocolServerContext{}
	for _, before := range []bool{false, true} {
		ctx := &RequestCtx{protocolStream: &testProtocolStream{}}
		ctx.HijackSetNoResponse(before)
		ctx.Hijack(func(net.Conn) {})
		if !owner.HijackRejected(ctx) || ctx.HijackNoResponse() != before {
			t.Fatalf("Hijack after HijackSetNoResponse(%v): rejected=%v noResponse=%v", before, owner.HijackRejected(ctx), ctx.HijackNoResponse())
		}
		ctx.HijackSetNoResponse(!before)
		if !owner.HijackRejected(ctx) || ctx.HijackNoResponse() == before {
			t.Fatal("the protocol didn't see the final no-response setting")
		}
		ctx.reset()
		ctx.protocolStream = &testProtocolStream{}
		ctx.HijackSetNoResponse(true)
		if owner.HijackRejected(ctx) {
			t.Fatal("the rejection survived reset")
		}
		if err := ctx.TryHijack(func(net.Conn) {}); !errors.Is(err, ErrHijackNotSupported) {
			t.Fatalf("TryHijack() error = %v", err)
		}
		if owner.HijackRejected(ctx) {
			t.Fatal("TryHijack recorded a rejection")
		}
	}
}

// BodyStreamPanicError is the error Response.Write reports for a panicking
// body stream.
func TestProtocolBodyStreamPanicError(t *testing.T) {
	err := protocolBodyStreamPanicError("boom")
	if _, ok := errors.AsType[*ErrBodyStreamWritePanic](err); !ok {
		t.Fatalf("BodyStreamPanicError() = %T", err)
	}
	var resp Response
	resp.SetBodyStream(panicReader{}, -1)
	var buf bytes.Buffer
	writeErr := resp.Write(bufio.NewWriter(&buf))
	if writeErr == nil || writeErr.Error() != err.Error() {
		t.Fatalf("Response.Write() error = %v, BodyStreamPanicError() = %v", writeErr, err)
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("boom") }

func TestProtocolHeaderTooLargeError(t *testing.T) {
	cause := errors.New("header list exceeds the limit")
	err := protocolHeaderTooLargeError(cause)
	var small *ErrSmallBuffer
	if !errors.As(err, &small) || err.Error() != cause.Error() {
		t.Fatalf("HeaderTooLargeError() = %T %q", err, err)
	}
	var reqCtx RequestCtx
	defaultErrorHandler(&reqCtx, err)
	if reqCtx.Response.StatusCode() != StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("default ErrorHandler status = %d, want 431", reqCtx.Response.StatusCode())
	}
}

// A handler that timed out may keep its context, with
// TimeoutErrorWithResponse, at the moment the protocol releases it. The two
// meet in the timeout response without a data race, which the race detector
// checks, and the release is reported once, or not at all for a context the
// release already found kept.
func TestProtocolReleaseRacesLateRetention(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	owner := newTestProtocolServerContext(&Server{}, serverConn)
	stream := &testProtocolStream{Context: context.Background()}
	request := owner.AcquireRequestCtx(stream)
	proceed := make(chan struct{})
	returned := make(chan struct{})
	handler := TimeoutHandler(func(ctx *RequestCtx) {
		<-proceed
		ctx.TimeoutErrorWithResponse(&Response{})
		close(returned)
	}, 10*time.Millisecond, "timeout")
	handler(request)
	if request.LastTimeoutErrorResponse() == nil {
		t.Fatal("expected a timeout")
	}
	reported := make(chan protocolStream, 2)
	close(proceed)
	disposition := owner.ReleaseRequestCtx(request, func(released protocolStream) { reported <- released })
	<-returned
	switch disposition {
	case protocol.Releasing:
		select {
		case <-reported:
		case <-time.After(time.Second):
			t.Fatal("missing release callback")
		}
	case protocol.Retained:
	default:
		t.Fatal("pooled a retained context")
	}
	select {
	case <-reported:
		t.Fatalf("extra callback for disposition %v", disposition)
	default:
	}
}

// stalledBody is a body stream whose second Read waits to be released and
// then ends, or panics with what panics says. It counts its Closes.
type stalledBody struct {
	reading chan struct{}
	release chan struct{}
	panics  string
	closes  atomic.Int32
	read    bool
}

func newStalledBody(panics string) *stalledBody {
	return &stalledBody{reading: make(chan struct{}), release: make(chan struct{}), panics: panics}
}

func (b *stalledBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		return copy(p, "a chunk for the compressor"), nil
	}
	close(b.reading)
	<-b.release
	if b.panics != "" {
		panic(b.panics)
	}
	return 0, io.EOF
}

func (b *stalledBody) Close() error {
	b.closes.Add(1)
	return nil
}

// gzippedResponse returns a response whose body stream is bodyStream,
// compressed.
func gzippedResponse(bodyStream io.Reader) *Response {
	resp := &Response{}
	resp.Header.SetContentType("text/plain")
	resp.SetBodyStream(bodyStream, -1)
	resp.gzipBody(CompressDefaultCompression)
	return resp
}

// startCompressor makes the compressor of resp read body up to its stalled
// Read, as a first Read of the compressed body does.
func startCompressor(t *testing.T, resp *Response, body *stalledBody) {
	t.Helper()
	_, _ = resp.BodyStream().Read(nil)
	select {
	case <-body.reading:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the compressor isn't reading the body stream")
	}
}

// closing runs closeStream on a goroutine of its own and returns where its
// result goes, a panic's included.
func closing(closeStream func() error) <-chan error {
	returned := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				returned <- fmt.Errorf("panic: %v", recovered)
			}
		}()
		returned <- closeStream()
	}()
	return returned
}

func awaitClose(t *testing.T, returned <-chan error) error {
	t.Helper()
	select {
	case err := <-returned:
		return err
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the close didn't return")
		return nil
	}
}

// waitsForCompressor checks that returned, the result of a close under which
// the compressor is in body's stalled Read, comes only once that Read has
// returned, and that the compressor is the one that closes body, once.
func waitsForCompressor(t *testing.T, returned <-chan error, body *stalledBody) {
	t.Helper()
	select {
	case err := <-returned:
		t.Fatalf("the close returned %v with the compressor in a Read of the body stream", err)
	case <-time.After(50 * time.Millisecond):
	}
	if closes := body.closes.Load(); closes != 0 {
		t.Fatalf("the body stream was closed %d times under a Read it doesn't allow that for", closes)
	}
	close(body.release)
	if err := awaitClose(t, returned); err != nil {
		t.Fatal(err)
	}
	if closes := body.closes.Load(); closes != 1 {
		t.Fatalf("the body stream was closed %d times, want once, by the compressor", closes)
	}
}

// panicUnderCloseConn is a body stream that allows a Close under its Read, as
// a net.Conn does: the Close ends the Read, and both panic.
type panicUnderCloseConn struct {
	net.Conn

	reading chan struct{}
	closed  chan struct{}
}

func (c *panicUnderCloseConn) Read([]byte) (int, error) {
	close(c.reading)
	<-c.closed
	panic("read boom")
}

func (c *panicUnderCloseConn) Close() error {
	close(c.closed)
	panic("close boom")
}

// InterruptResponseBodyStream takes the streams a Close ends the Read of and
// leaves the others to their reader. The stream a body is compressed with
// has the compressor in the application's stream: interrupt ends the
// compressed output and returns when the compressor has let go of that
// stream, which it closes itself unless the stream allows a Close under its
// Read. What the compressor recovered from the stream comes back with it.
func TestProtocolInterruptResponseBodyStream(t *testing.T) {
	t.Parallel()
	interruptOf := func(t *testing.T, resp *Response) <-chan error {
		t.Helper()
		interrupt, ok := interruptResponseBodyStream(resp)
		if !ok || resp.IsBodyStream() {
			t.Fatalf("InterruptResponseBodyStream() = %v with the stream left in the response: %v", ok, resp.IsBodyStream())
		}
		return closing(interrupt)
	}

	t.Run("left to its reader", func(t *testing.T) {
		var resp Response
		resp.SetBodyStream(newStalledBody(""), -1)
		if _, ok := interruptResponseBodyStream(&resp); ok || !resp.IsBodyStream() {
			t.Fatalf("InterruptResponseBodyStream() = %v for a stream that doesn't say it allows a Close under a Read", ok)
		}
	})
	t.Run("bounded stream reader", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		var resp Response
		resp.SetBodyStream(NewBoundedStreamReader(func(*bufio.Writer) { <-release }), -1)
		reader := resp.BodyStream()
		read := make(chan error, 1)
		go func() {
			_, err := reader.Read(make([]byte, 1))
			read <- err
		}()
		if err := awaitClose(t, interruptOf(t, &resp)); err != nil {
			t.Fatal(err)
		}
		if err := awaitClose(t, read); err != io.EOF {
			t.Fatalf("Read under the interrupt returned %v, want io.EOF", err)
		}
	})
	t.Run("compressor in a Read", func(t *testing.T) {
		body := newStalledBody("")
		resp := gzippedResponse(body)
		startCompressor(t, resp, body)
		waitsForCompressor(t, interruptOf(t, resp), body)
	})
	t.Run("compressor recovers a panic", func(t *testing.T) {
		body := newStalledBody("read boom")
		resp := gzippedResponse(body)
		startCompressor(t, resp, body)
		returned := interruptOf(t, resp)
		close(body.release)
		err := awaitClose(t, returned)
		if _, ok := errors.AsType[*ErrBodyStreamWritePanic](err); !ok || !strings.Contains(err.Error(), "read boom") {
			t.Fatalf("interrupt returned %v, want the *ErrBodyStreamWritePanic of the Read", err)
		}
	})
	t.Run("compressor recovers two panics", func(t *testing.T) {
		var closes atomic.Int32
		resp := gzippedResponse(panicBodyCloser{panicBodyReader{}, &closes})
		_, _ = io.Copy(io.Discard, resp.BodyStream())
		err := awaitClose(t, interruptOf(t, resp))
		if _, ok := errors.AsType[*ErrBodyStreamWritePanic](err); !ok ||
			!strings.Contains(err.Error(), "read boom") || !strings.Contains(err.Error(), "close boom") {
			t.Fatalf("interrupt returned %v, want one *ErrBodyStreamWritePanic for the Read's panic and the Close's", err)
		}
		if closes.Load() != 1 {
			t.Fatalf("the body stream was closed %d times, want once", closes.Load())
		}
	})
	t.Run("Close made here and the Read it ends both panic", func(t *testing.T) {
		body := &panicUnderCloseConn{reading: make(chan struct{}), closed: make(chan struct{})}
		resp := gzippedResponse(body)
		_, _ = resp.BodyStream().Read(nil)
		select {
		case <-body.reading:
		case <-time.After(testTimeout(time.Second)):
			t.Fatal("the compressor isn't reading the body stream")
		}
		err := awaitClose(t, interruptOf(t, resp))
		if _, ok := errors.AsType[*ErrBodyStreamWritePanic](err); !ok ||
			!strings.Contains(err.Error(), "read boom") || !strings.Contains(err.Error(), "close boom") {
			t.Fatalf("interrupt returned %v, want one *ErrBodyStreamWritePanic for the Close's panic and the Read's", err)
		}
	})
	t.Run("compressor of a bounded stream reader", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		resp := gzippedResponse(NewBoundedStreamReader(func(*bufio.Writer) { <-release }))
		if _, ok := resp.bodyStream.(*boundedCompressedBodyStream); !ok {
			t.Fatalf("body stream is %T", resp.bodyStream)
		}
		_, _ = resp.BodyStream().Read(nil)
		if err := awaitClose(t, interruptOf(t, resp)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unread, Close panics", func(t *testing.T) {
		var closes atomic.Int32
		resp := gzippedResponse(panicBodyCloser{strings.NewReader("body"), &closes})
		if err := awaitClose(t, interruptOf(t, resp)); err == nil || !strings.Contains(err.Error(), "close boom") {
			t.Fatalf("interrupt returned %v, want the panic of the Close", err)
		}
		if closes.Load() != 1 {
			t.Fatalf("the body stream was closed %d times, want once", closes.Load())
		}
	})
}

// TakeResponseBodyStream gives its caller the Close of a stream it isn't
// reading. The compressor of a compressed body may be in the application's
// stream all the same, started by a Read of the application's: the close
// waits for it, and doesn't close that stream under its Read.
func TestProtocolTakeResponseBodyStream(t *testing.T) {
	t.Parallel()
	if closeStream := takeResponseBodyStream(&Response{}); closeStream != nil {
		t.Fatal("a response without a body stream has one to close")
	}
	t.Run("stream of the application", func(t *testing.T) {
		body := newStalledBody("")
		var resp Response
		resp.SetBodyStream(body, -1)
		closeStream := takeResponseBodyStream(&resp)
		if closeStream == nil || resp.IsBodyStream() {
			t.Fatal("the stream wasn't taken from the response")
		}
		resp.Reset()
		if closes := body.closes.Load(); closes != 0 {
			t.Fatalf("the response closed a stream it gave up, %d times", closes)
		}
		if err := awaitClose(t, closing(closeStream)); err != nil || body.closes.Load() != 1 {
			t.Fatalf("close returned %v after %d Closes, want one", err, body.closes.Load())
		}
	})
	t.Run("compressor in a Read", func(t *testing.T) {
		body := newStalledBody("")
		resp := gzippedResponse(body)
		startCompressor(t, resp, body)
		waitsForCompressor(t, closing(takeResponseBodyStream(resp)), body)
	})
	t.Run("compressed, unread", func(t *testing.T) {
		body := newStalledBody("")
		resp := gzippedResponse(body)
		if err := awaitClose(t, closing(takeResponseBodyStream(resp))); err != nil || body.closes.Load() != 1 {
			t.Fatalf("close returned %v after %d Closes, want one", err, body.closes.Load())
		}
	})
	// Closing the reader of a body writer tells the writer to stop: one that
	// runs is waited for, so that the caller has the response to itself
	// afterwards. One that hasn't started isn't started.
	for _, compress := range []bool{false, true} {
		t.Run(fmt.Sprintf("body writer, compressed: %v", compress), func(t *testing.T) {
			serverConn, clientConn := net.Pipe()
			defer serverConn.Close()
			defer clientConn.Close()
			owner := newTestProtocolServerContext(&Server{}, serverConn)
			setWriter := func(failed, finish chan struct{}) *RequestCtx {
				requestCtx := owner.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
				requestCtx.SetContentType("text/plain")
				requestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
					chunk := make([]byte, 32<<10)
					for {
						if _, err := w.Write(chunk); err != nil || w.Flush() != nil {
							break
						}
					}
					close(failed)
					<-finish
				})
				if compress {
					requestCtx.Response.gzipBody(CompressDefaultCompression)
				}
				return requestCtx
			}

			failed, finish := make(chan struct{}), make(chan struct{})
			started := setWriter(failed, finish)
			if _, err := started.Response.BodyStream().Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			returned := closing(takeResponseBodyStream(&started.Response))
			select {
			case <-failed:
			case <-time.After(testTimeout(time.Second)):
				t.Fatal("the writer's writes didn't fail")
			}
			select {
			case err := <-returned:
				t.Fatalf("the close returned %v with the body writer still running", err)
			case <-time.After(50 * time.Millisecond):
			}
			close(finish)
			if err := awaitClose(t, returned); err != nil {
				t.Fatal(err)
			}
			owner.ReleaseRequestCtx(started, nil)

			failed, finish = make(chan struct{}), make(chan struct{})
			unread := setWriter(failed, finish)
			if err := awaitClose(t, closing(takeResponseBodyStream(&unread.Response))); err != nil {
				t.Fatal(err)
			}
			select {
			case <-failed:
				t.Fatal("closing the body started a writer nothing had read from")
			case <-time.After(20 * time.Millisecond):
			}
			// It runs when its context is released, its writes failing.
			close(finish)
			reported := make(chan protocolStream, 1)
			owner.ReleaseRequestCtx(unread, func(stream protocolStream) { reported <- stream })
			select {
			case <-failed:
			case <-time.After(testTimeout(time.Second)):
				t.Fatal("the writer didn't run when its context was released")
			}
		})
	}
}

// The response of a handler that timed out is never written. Its body
// stream is closed when the handler is done with the context, and a panic of
// that Close is the stream's failure: logged like one in the write of a
// response, with the release still reported to the protocol. The handlers
// run in a child process, which a panic nothing recovers ends.
func TestProtocolReleaseRecoversResponseBodyClosePanic(t *testing.T) {
	if !inChildProcess(t) {
		return
	}
	for _, compress := range []bool{false, true} {
		logger := &testLogger{}
		serverConn, clientConn := net.Pipe()
		ctx := newTestProtocolServerContext(&Server{Logger: logger}, serverConn)
		requestCtx := ctx.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
		var closes atomic.Int32
		proceed := make(chan struct{})
		handler := TimeoutHandler(func(ctx *RequestCtx) {
			ctx.SetContentType("text/plain")
			ctx.SetBodyStream(panicBodyCloser{strings.NewReader("late"), &closes}, -1)
			if compress {
				ctx.Response.gzipBody(CompressDefaultCompression)
			}
			<-proceed
		}, 10*time.Millisecond, "timeout")
		handler(requestCtx)
		if requestCtx.LastTimeoutErrorResponse() == nil {
			t.Fatal("the handler didn't time out")
		}
		reported := make(chan protocolStream, 1)
		if got := ctx.ReleaseRequestCtx(requestCtx, func(stream protocolStream) { reported <- stream }); got != protocol.Releasing {
			t.Fatalf("ReleaseRequestCtx() = %d under a handler that still runs, want protocol.Releasing", got)
		}
		close(proceed)
		select {
		case <-reported:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("compress=%v: the release wasn't reported after the Close panicked", compress)
		}
		logger.lock.Lock()
		logged := strings.Count(logger.out, "panic while writing body stream: close boom")
		logger.lock.Unlock()
		if closes.Load() != 1 || logged != 1 {
			t.Fatalf("compress=%v: %d Closes, logged %d times, want one of each", compress, closes.Load(), logged)
		}
		serverConn.Close()
		clientConn.Close()
	}
}

// timedOutProtocolRequest runs inner under a TimeoutHandler that has expired
// on a context of a protocol stream, and releases the context as a protocol
// does that is done with it while the handler still runs. It returns where
// the release is reported.
func timedOutProtocolRequest(t *testing.T, server *Server, inner RequestHandler) <-chan protocolStream {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		serverConn.Close()
		clientConn.Close()
	})
	owner := newTestProtocolServerContext(server, serverConn)
	requestCtx := owner.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
	TimeoutHandler(inner, 10*time.Millisecond, "timeout")(requestCtx)
	if requestCtx.LastTimeoutErrorResponse() == nil {
		t.Fatal("the handler didn't time out")
	}
	reported := make(chan protocolStream, 1)
	if got := owner.ReleaseRequestCtx(requestCtx, func(stream protocolStream) { reported <- stream }); got != protocol.Releasing {
		t.Fatalf("ReleaseRequestCtx() = %d under a handler that still runs, want protocol.Releasing", got)
	}
	return reported
}

// The response of a handler that timed out is never sent. A body writer of
// it that already runs, started by a Read of the application's, is told so:
// its writes fail and it returns, where it would wait for a reader that
// never comes, and the context's release with it.
func TestProtocolReleaseEndsStartedBodyWriter(t *testing.T) {
	t.Parallel()
	for _, compress := range []bool{false, true} {
		proceed, finished := make(chan struct{}), make(chan struct{})
		reported := timedOutProtocolRequest(t, &Server{}, func(ctx *RequestCtx) {
			ctx.SetContentType("text/plain")
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				defer close(finished)
				chunk := make([]byte, 32<<10)
				for range 256 {
					if _, err := w.Write(chunk); err != nil || w.Flush() != nil {
						return
					}
				}
			})
			if compress {
				ctx.Response.gzipBody(CompressDefaultCompression)
			}
			_, _ = ctx.Response.BodyStream().Read(make([]byte, 1))
			<-proceed
		})
		close(proceed)
		select {
		case <-finished:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("compress=%v: the body writer waits for a reader of a response nobody sends", compress)
		}
		select {
		case <-reported:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("compress=%v: the release wasn't reported", compress)
		}
	}
}

// A net.Conn can unblock Read and still wait for a user value in Close,
// in the compressor's CloseWithError, or in WriteTo instead of Read.
type heldStream struct {
	net.Conn

	entered, released chan struct{}
}

func (c *heldStream) CloseWithError(error) error {
	close(c.entered)
	<-c.released
	return nil
}

type heldCloseStream heldStream

func (c *heldCloseStream) Read(p []byte) (int, error) {
	close(c.entered)
	return c.Conn.Read(p)
}

func (c *heldCloseStream) Close() error {
	err := c.Conn.Close()
	<-c.released
	return err
}

type heldWriteToStream heldStream

func (c *heldWriteToStream) WriteTo(io.Writer) (int64, error) {
	close(c.entered)
	<-c.released
	return 0, nil
}

// With the peer open, cleanup ends the Read that leads to CloseWithError.
// With the peer closed first, the compressor already holds its lock across
// application code when cleanup starts.
func TestProtocolTimeoutCleanupDoesNotWaitForTheCompressorsClose(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"CloseWithError", "peer closed first", "Close", "WriteTo"} {
		for _, protocol := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/protocol=%v", method, protocol), func(t *testing.T) {
				conn, peer := net.Pipe()
				defer conn.Close()
				defer peer.Close()
				body := &heldStream{conn, make(chan struct{}), make(chan struct{})}
				releaseValue := sync.OnceFunc(func() { close(body.released) })
				defer releaseValue()
				var stream io.Reader = body
				switch method {
				case "peer closed first":
					_ = peer.Close()
				case "Close":
					stream = (*heldCloseStream)(body)
				case "WriteTo":
					stream = (*heldWriteToStream)(body)
				}
				gate := make(chan struct{})
				finish := sync.OnceFunc(func() { close(gate) })
				defer finish()
				inner := func(ctx *RequestCtx) {
					ctx.SetUserValue("resource", closerFunc(releaseValue))
					ctx.SetContentType("text/plain")
					ctx.SetBodyStream(stream, -1)
					ctx.Response.gzipBody(CompressDefaultCompression)
					_, _ = ctx.Response.BodyStream().Read(nil)
					<-gate
				}
				server := &Server{Concurrency: 1}
				var reported <-chan protocolStream
				if protocol {
					reported = timedOutProtocolRequest(t, server, inner)
				} else {
					server.Handler = TimeoutHandler(inner, 10*time.Millisecond, "timeout")
					rw := &readWriter{}
					rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
					if err := server.ServeConn(rw); err != nil {
						t.Fatal(err)
					}
					verifyResponse(t, bufio.NewReader(&rw.w), StatusRequestTimeout, string(defaultContentType), "timeout")
				}
				if method != "CloseWithError" {
					streamAwait(t, body.entered, "compressor in the application stream")
				}
				finish()
				// The inner handler was the last user. Its cleanup must give
				// back the place under TimeoutHandler as well as the protocol's.
				slots := server.getConcurrencyCh()
				select {
				case slots <- struct{}{}:
					<-slots
				case <-time.After(testTimeout(time.Second)):
					t.Fatal("the handler's place didn't come back")
				}
				if protocol {
					streamAwait(t, reported, "protocol release")
				}
				streamAwait(t, body.released, "user value Close")
				streamAwait(t, body.entered, "body stream method")
			})
		}
	}
}

// The handler can replace a compressed response while the compressor
// already holds its lock across CloseWithError. That method can wait for
// the handler to return, but it must still be accounted for afterwards.
func TestProtocolReplacementDoesNotJoinCompressorInHandler(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	_ = peer.Close()
	body := &heldStream{conn, make(chan struct{}), make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(body.released) })
	defer unblock()
	owner := newTestProtocolServerContext(&Server{}, conn)
	ctx := owner.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
	ctx.SetContentType("text/plain")
	ctx.SetBodyStream(body, -1)
	ctx.Response.gzipBody(CompressDefaultCompression)
	_, _ = ctx.Response.BodyStream().Read(nil)
	streamAwait(t, body.entered, "CloseWithError")
	returned := make(chan struct{})
	go func() {
		ctx.SetBodyString("replacement")
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("replacing the response waited for CloseWithError")
	}
	reported := make(chan protocolStream, 1)
	if got := owner.ReleaseRequestCtx(ctx, func(s protocolStream) { reported <- s }); got != protocol.Releasing {
		t.Fatalf("release = %v with CloseWithError still running", got)
	}
	select {
	case <-reported:
		t.Fatal("release reported under CloseWithError")
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	streamAwait(t, reported, "context release")
}

// A user value can wait for the response stream's Close as well. Merely
// reversing the two synchronous calls would leave this direction stuck.
func TestProtocolTimeoutUserValueCanWaitForBodyClose(t *testing.T) {
	for _, body := range []string{"plain", "compressed", "compressor running"} {
		t.Run(body, func(t *testing.T) {
			reader, peer := net.Pipe()
			defer reader.Close()
			defer peer.Close()
			proceed := make(chan struct{})
			reported := timedOutProtocolRequest(t, &Server{}, func(ctx *RequestCtx) {
				ctx.SetUserValue("peer", closerFunc(func() { _, _ = peer.Read(make([]byte, 1)) }))
				ctx.SetContentType("text/plain")
				ctx.SetBodyStream(reader, -1)
				if body != "plain" {
					ctx.Response.gzipBody(CompressDefaultCompression)
				}
				if body == "compressor running" {
					_, _ = ctx.Response.BodyStream().Read(nil)
				}
				<-proceed
			})
			close(proceed)
			select {
			case <-reported:
			case <-time.After(testTimeout(time.Second)):
				t.Fatal("the user value never saw the end of the response pipe")
			}
		})
	}
}

// A stream that isn't known to end a Read with its Close returns from that
// Read when it does, and what ends it may be among the user values: they are
// closed without waiting for the compressor, and the stream isn't closed
// under its Read. The protocol hears of the release when the compressor has
// returned and closed the stream.
func TestProtocolReleaseDoesNotHoldUserValuesForACompressor(t *testing.T) {
	t.Parallel()
	body := newStalledBody("")
	var closes atomic.Int32
	proceed := make(chan struct{})
	reported := timedOutProtocolRequest(t, &Server{}, func(ctx *RequestCtx) {
		ctx.SetUserValue("resource", countingCloser{closes: &closes})
		ctx.SetContentType("text/plain")
		ctx.SetBodyStream(body, -1)
		ctx.Response.gzipBody(CompressDefaultCompression)
		_, _ = ctx.Response.BodyStream().Read(make([]byte, 1))
		<-proceed
	})
	select {
	case <-body.reading:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the compressor isn't reading the body stream")
	}
	close(proceed)
	deadline := time.Now().Add(testTimeout(time.Second))
	for closes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if closes.Load() != 1 || body.closes.Load() != 0 {
		t.Fatalf("with the compressor in a Read: %d user values closed, want 1; body stream closed %d times, want none", closes.Load(), body.closes.Load())
	}
	select {
	case <-reported:
		t.Fatal("the release was reported with the compressor in the body stream")
	case <-time.After(50 * time.Millisecond):
	}
	close(body.release)
	select {
	case <-reported:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the release wasn't reported once the compressor returned")
	}
	if closes.Load() != 1 || body.closes.Load() != 1 {
		t.Fatalf("after the release: %d user values closed, body stream closed %d times, want one of each", closes.Load(), body.closes.Load())
	}
}

// The Read a compressor waits in may be one that only a user value ends: the
// writer of a pipe that the body stream, with something in front of it,
// reads. A release that waited for the compressor first would wait for
// itself.
func TestProtocolReleaseClosesTheUserValueACompressorWaitsFor(t *testing.T) {
	t.Parallel()
	for _, overProtocol := range []bool{true, false} {
		pipeReader, pipeWriter := io.Pipe()
		reading, proceed := make(chan struct{}), make(chan struct{})
		inner := func(ctx *RequestCtx) {
			ctx.SetUserValue("writer", pipeWriter)
			ctx.SetContentType("text/plain")
			// Not a Closer, and not a pipe to whoever looks at its type.
			ctx.SetBodyStream(io.MultiReader(strings.NewReader("a chunk for the compressor"), readSignal{pipeReader, reading}), -1)
			ctx.Response.gzipBody(CompressDefaultCompression)
			_, _ = ctx.Response.BodyStream().Read(make([]byte, 1))
			<-reading
			<-proceed
		}
		if overProtocol {
			reported := timedOutProtocolRequest(t, &Server{}, inner)
			close(proceed)
			select {
			case <-reported:
			case <-time.After(testTimeout(time.Second)):
				t.Fatal("the release waits for a compressor that waits for a user value")
			}
			continue
		}
		// Over HTTP/1 the handler's place under TimeoutHandler comes back.
		server := &Server{Concurrency: 1, Handler: TimeoutHandler(inner, 10*time.Millisecond, "timeout")}
		rw := &readWriter{}
		rw.r.WriteString("GET / HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
		if err := server.ServeConn(rw); err != nil {
			t.Fatal(err)
		}
		close(proceed)
		slots := server.getConcurrencyCh()
		free := func() bool {
			select {
			case slots <- struct{}{}:
				<-slots
				return true
			default:
				return false
			}
		}
		deadline := time.Now().Add(testTimeout(time.Second))
		for !free() {
			if time.Now().After(deadline) {
				t.Fatal("the timed-out handler's cleanup waits for a compressor that waits for a user value")
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// gatedCloser is a Close that says it was entered and waits.
type gatedCloser struct {
	entered chan struct{}
	gate    chan struct{}
}

func (c gatedCloser) Close() error {
	close(c.entered)
	<-c.gate
	return nil
}

// What resetting a context calls into is the application's code: the Close
// of a user value, the completion callback of the response, the Close of a
// body stream the handler put on the request, or of one that the response
// still has. A context that has one of them is released on a goroutine of
// its own, and the protocol hears of the release when that code has
// returned.
func TestProtocolReleaseRunsApplicationCodeOffTheCaller(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(ctx *RequestCtx, cleanup gatedCloser){
		"user value": func(ctx *RequestCtx, cleanup gatedCloser) { ctx.SetUserValue("resource", cleanup) },
		"completion callback": func(ctx *RequestCtx, cleanup gatedCloser) {
			ctx.Response.SetCompletionCallback(func() { _ = cleanup.Close() })
		},
		"request body stream": func(ctx *RequestCtx, cleanup gatedCloser) {
			ctx.Request.SetBodyStream(struct {
				io.Reader
				io.Closer
			}{strings.NewReader("body"), cleanup}, -1)
		},
		// One the protocol didn't take: it replaced the response.
		"response body stream": func(ctx *RequestCtx, cleanup gatedCloser) {
			ctx.Response.SetBodyStream(struct {
				io.Reader
				io.Closer
			}{strings.NewReader("body"), cleanup}, -1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			serverConn, clientConn := net.Pipe()
			defer serverConn.Close()
			defer clientConn.Close()
			owner := newTestProtocolServerContext(&Server{}, serverConn)
			stream := &testProtocolStream{Context: context.Background()}
			requestCtx := owner.AcquireRequestCtx(stream)
			cleanup := gatedCloser{entered: make(chan struct{}), gate: make(chan struct{})}
			set(requestCtx, cleanup)
			reported := make(chan protocolStream, 1)
			if got := owner.ReleaseRequestCtx(requestCtx, func(stream protocolStream) { reported <- stream }); got != protocol.Releasing {
				t.Fatalf("ReleaseRequestCtx() = %d, want protocol.Releasing", got)
			}
			select {
			case <-cleanup.entered:
			case <-time.After(testTimeout(time.Second)):
				t.Fatal("the application's code didn't run")
			}
			select {
			case <-reported:
				t.Fatal("the release was reported with the application's code still running")
			case <-time.After(20 * time.Millisecond):
			}
			close(cleanup.gate)
			select {
			case got := <-reported:
				if got != protocolStream(stream) {
					t.Fatal("the release was reported for another stream")
				}
			case <-time.After(testTimeout(time.Second)):
				t.Fatal("the release wasn't reported once the application's code returned")
			}
		})
	}
	// A body stream that has no Close is nothing to wait for.
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	owner := newTestProtocolServerContext(&Server{}, serverConn)
	requestCtx := owner.AcquireRequestCtx(&testProtocolStream{Context: context.Background()})
	requestCtx.Request.SetBodyStream(strings.NewReader("body"), -1)
	if got := owner.ReleaseRequestCtx(requestCtx, nil); got != protocol.Pooled {
		t.Fatalf("ReleaseRequestCtx() = %d for a request body stream without a Close, want protocol.Pooled", got)
	}
}

// The server waits for the last body writer before resetting the context,
// which runs the response's completion callback, and reporting release.
func TestProtocolReleaseAfterBodyWriterRunsCompletionCallback(t *testing.T) {
	t.Parallel()
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	owner := newTestProtocolServerContext(&Server{}, serverConn)
	stream := &testProtocolStream{Context: context.Background()}
	requestCtx := owner.AcquireRequestCtx(stream)
	started, gate := make(chan struct{}), make(chan struct{})
	requestCtx.SetBodyStreamWriter(func(*bufio.Writer) {
		close(started)
		<-gate
	})
	// The writer's body is replaced: it runs when the context is released,
	// its writes failing.
	requestCtx.Response.SetBodyRaw([]byte("ok"))
	var callbacks atomic.Int32
	requestCtx.Response.SetCompletionCallback(func() { callbacks.Add(1) })
	reported := make(chan protocolStream, 1)
	if got := owner.ReleaseRequestCtx(requestCtx, func(stream protocolStream) { reported <- stream }); got != protocol.Releasing {
		t.Fatalf("ReleaseRequestCtx() = %d with a body writer to run, want protocol.Releasing", got)
	}
	select {
	case <-started:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the body writer didn't run")
	}
	if callbacks.Load() != 0 {
		t.Fatal("the completion callback ran with the body writer still running")
	}
	close(gate)
	select {
	case got := <-reported:
		if got != protocolStream(stream) {
			t.Fatal("the release was reported for another stream")
		}
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("the release wasn't reported once the body writer returned")
	}
	if got := callbacks.Load(); got != 1 {
		t.Fatalf("the completion callback ran %d times, want once", got)
	}
}

// HasContentType tells a Content-Type the header has of its own from the
// default that ContentType returns in the place of a missing one, also when
// the two are the same value.
func TestProtocolHasContentType(t *testing.T) {
	t.Parallel()
	var h ResponseHeader
	if hasResponseContentType(&h) {
		t.Fatalf("a header with the default Content-Type %q has one of its own", h.ContentType())
	}
	h.SetContentTypeBytes(h.ContentType())
	if !hasResponseContentType(&h) {
		t.Fatal("a Content-Type that was set, to the default's value, isn't the header's own")
	}
	h.Reset()
	h.SetNoDefaultContentType(true)
	if hasResponseContentType(&h) || len(h.ContentType()) != 0 {
		t.Fatal("a header without a default has a Content-Type")
	}
}

// RequestBodyClosesDuringRead says the same of a request's body stream.
func TestProtocolRequestBodyClosesDuringRead(t *testing.T) {
	t.Parallel()
	pipeReader, pipeWriter := io.Pipe()
	defer pipeWriter.Close()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	bounded := NewBoundedStreamReader(func(*bufio.Writer) {})
	defer bounded.Close()
	for _, scenario := range []struct {
		bodyStream io.Reader
		want       bool
	}{
		{pipeReader, true},
		{conn, true},
		{bounded, true},
		{strings.NewReader("body"), false},
		{io.NopCloser(strings.NewReader("body")), false},
	} {
		var req Request
		req.SetBodyStream(scenario.bodyStream, -1)
		if got := protocolRequestBodyClosesDuringRead(&req); got != scenario.want {
			t.Errorf("RequestBodyClosesDuringRead() = %v for a %T, want %v", got, scenario.bodyStream, scenario.want)
		}
	}
}

// PreParseMultipartForm parses a received form where the HTTP/1 body read
// parses one, and records its size, so that MultipartFormWithLimit applies
// its limit to it. A body the HTTP/1 read keeps as it came stays in the
// request or on its stream.
func TestProtocolPreParseMultipartForm(t *testing.T) {
	t.Parallel()
	const (
		form = "--front\r\nContent-Disposition: form-data; name=role\r\n\r\nuser\r\n--front--\r\n"
		// mime/multipart reads this boundary and can't write it again.
		oddType = `multipart/form-data; boundary="foo;bar"`
	)
	oddForm := strings.ReplaceAll(form, "front", "foo;bar")
	newRequest := func(contentType, body string, streamed bool) *RequestCtx {
		ctx := &RequestCtx{}
		ctx.Request.Header.SetMethod(MethodPost)
		ctx.Request.Header.SetContentType(contentType)
		if streamed {
			ctx.Request.SetBodyStream(strings.NewReader(body), len(body))
		} else {
			ctx.Request.SetBodyString(body)
			ctx.Request.Header.SetContentLength(len(body))
		}
		return ctx
	}
	for _, streamed := range []bool{false, true} {
		name := "buffered"
		if streamed {
			name = "streamed"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("parsed with its size", func(t *testing.T) {
				owner := &protocolServerContext{server: &Server{}}
				ctx := newRequest("multipart/form-data; boundary=front", form, streamed)
				defer ctx.Request.RemoveMultipartFormFiles()
				if err := owner.PreParseMultipartForm(ctx); err != nil {
					t.Fatal(err)
				}
				_, limited := ctx.Request.MultipartFormWithLimit(len(form) - 1)
				parsed, err := ctx.Request.MultipartFormWithLimit(len(form))
				if !errors.Is(limited, ErrBodyTooLarge) || err != nil || !slices.Equal(parsed.Value["role"], []string{"user"}) {
					t.Fatalf("a %d-byte form: a limit one byte short returns %v, the limit itself %v with %v; want ErrBodyTooLarge, then the form",
						len(form), limited, err, parsed)
				}
			})
			for _, tc := range []struct {
				name        string
				contentType string
				body        string
				configure   func(*Server, *RequestCtx)
			}{
				{"a boundary that can't be written again", oddType, oddForm, func(*Server, *RequestCtx) {}},
				{"a Content-Encoding in lower case", "multipart/form-data; boundary=front", form, func(_ *Server, ctx *RequestCtx) {
					ctx.Request.Header.DisableNormalizing()
					ctx.Request.Header.Set("content-encoding", "identity")
				}},
				{"DisablePreParseMultipartForm", "multipart/form-data; boundary=front", form, func(s *Server, _ *RequestCtx) {
					s.DisablePreParseMultipartForm = true
				}},
			} {
				t.Run("left as it came with "+tc.name, func(t *testing.T) {
					owner := &protocolServerContext{server: &Server{}}
					ctx := newRequest(tc.contentType, tc.body, streamed)
					tc.configure(owner.server, ctx)
					err := owner.PreParseMultipartForm(ctx)
					parsed := ctx.Request.multipartForm != nil
					if body := string(ctx.Request.Body()); err != nil || parsed || body != tc.body {
						t.Fatalf("PreParseMultipartForm() = %v, form parsed: %v, body %q; want the body untouched", err, parsed, body)
					}
				})
			}
		})
	}
	t.Run("left as it came without a declared length", func(t *testing.T) {
		owner := &protocolServerContext{server: &Server{}}
		ctx := &RequestCtx{}
		ctx.Request.Header.SetMethod(MethodPost)
		ctx.Request.Header.SetContentType("multipart/form-data; boundary=front")
		ctx.Request.SetBodyStream(strings.NewReader(form), -1)
		err := owner.PreParseMultipartForm(ctx)
		if err != nil || ctx.Request.multipartForm != nil || !ctx.Request.IsBodyStream() {
			t.Fatalf("PreParseMultipartForm() = %v, form parsed: %v, body stream kept: %v; want the body on its stream",
				err, ctx.Request.multipartForm != nil, ctx.Request.IsBodyStream())
		}
	})
}

// Two headers with the same protocol name can have different HTTP/1
// serializations. Copy and Swap take that distinction along with the name.
func TestProtocolHeaderRelay(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"HTTP/2", "HTTP/3"} {
		var req, requestCopy RequestHeader
		var resp, responseCopy ResponseHeader
		check := func(req *RequestHeader, resp *ResponseHeader, wire string) {
			t.Helper()
			if string(req.Protocol()) != version || string(resp.Protocol()) != version {
				t.Fatalf("request and response versions are %q and %q, want %q", req.Protocol(), resp.Protocol(), version)
			}
			req.SetHost("example.com")
			if got := req.String(); !strings.HasPrefix(got, "GET / "+wire+"\r\n") {
				t.Fatalf("request %q, want version %q", got, wire)
			}
			if got := resp.String(); !strings.HasPrefix(got, wire+" 200 OK\r\n") {
				t.Fatalf("response %q, want version %q", got, wire)
			}
		}
		setRequestProtocol(&req, version)
		setResponseProtocol(&resp, version)
		if req.IsHTTP11() || resp.IsHTTP11() {
			t.Fatal("a received stream reports HTTP/1.1")
		}
		check(&req, &resp, "HTTP/1.1")
		req.CopyTo(&requestCopy)
		resp.CopyTo(&responseCopy)
		check(&requestCopy, &responseCopy, "HTTP/1.1")
		req.SetProtocol(version)
		resp.SetProtocol([]byte(version))
		check(&req, &resp, version)
		req.Swap(&requestCopy)
		resp.Swap(&responseCopy)
		check(&req, &resp, "HTTP/1.1")
		check(&requestCopy, &responseCopy, version)
		req.SetProtocolBytes([]byte(version))
		resp.SetProtocol([]byte(version))
		check(&req, &resp, version)
		setRequestProtocol(&req, version)
		setResponseProtocol(&resp, version)
		requestCopy.CopyTo(&req)
		responseCopy.CopyTo(&resp)
		check(&req, &resp, version)
		setRequestProtocol(&req, version)
		setResponseProtocol(&resp, version)
		req.Reset()
		resp.Reset()
		if req.multiplexed || resp.multiplexed || !req.IsHTTP11() || !resp.IsHTTP11() {
			t.Fatal("Reset kept the received version")
		}
	}
}

func TestFSResetClearsReceivedProtocol(t *testing.T) {
	t.Parallel()
	var ctx RequestCtx
	setResponseProtocol(&ctx.Response.Header, "HTTP/2")
	h := fsHandler{keepHeadersOnError: true}
	h.resetResponse(&ctx)
	if ctx.Response.Header.multiplexed || !ctx.Response.Header.IsHTTP11() {
		t.Fatal("the error response kept the relayed protocol")
	}
}

// A message of a multiplexed protocol can have a declared length and trailers
// both. Its HTTP/1 serialization chunks a body stream for them, and the
// length still holds for what the stream yields. A message that HTTP/1 read
// or the application made is written with its length, as it always was.
func TestStreamedMessageOfMultiplexedProtocolIsWrittenWithItsTrailers(t *testing.T) {
	t.Parallel()
	writeRequest := func(protocol, body string, size int) (string, error) {
		var req Request
		req.Header.SetMethod(MethodPost)
		req.SetRequestURI("http://example.com/")
		if protocol != "" {
			setRequestProtocol(&req.Header, protocol)
		}
		req.SetBodyStream(strings.NewReader(body), size)
		_ = req.Header.AddTrailer("X-Sum")
		req.Header.Set("X-Sum", "abc")
		var wire bytes.Buffer
		w := bufio.NewWriter(&wire)
		err := req.Write(w)
		_ = w.Flush()
		return wire.String(), err
	}
	writeResponse := func(protocol, body string, size int) (string, error) {
		var resp Response
		if protocol != "" {
			setResponseProtocol(&resp.Header, protocol)
		}
		resp.SetBodyStream(strings.NewReader(body), size)
		_ = resp.Header.AddTrailer("X-Sum")
		resp.Header.Set("X-Sum", "abc")
		var wire bytes.Buffer
		w := bufio.NewWriter(&wire)
		err := resp.Write(w)
		_ = w.Flush()
		return wire.String(), err
	}
	for name, write := range map[string]func(protocol, body string, size int) (string, error){
		"request": writeRequest, "response": writeResponse,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const chunked = "\r\n\r\n2\r\nhi\r\n0\r\nX-Sum: abc\r\n\r\n"
			for _, protocol := range []string{"HTTP/2", "HTTP/3"} {
				t.Run(protocol, func(t *testing.T) {
					wire, err := write(protocol, "hi", 2)
					if err != nil || !strings.HasSuffix(wire, chunked) || !strings.Contains(wire, "Transfer-Encoding: chunked\r\n") ||
						strings.Contains(wire, "Content-Length") || !strings.Contains(wire, " HTTP/1.1\r\n") && !strings.HasPrefix(wire, "HTTP/1.1 ") {
						t.Fatalf("a message with a 2-byte stream and a trailer is written as %q (%v), want it chunked as HTTP/1.1 with the trailer after it",
							wire, err)
					}
					for _, body := range []string{"h", "hi!"} {
						if wire, err := write(protocol, body, 2); err == nil {
							t.Fatalf("a message that declares 2 bytes and has %d is written as %q without an error", len(body), wire)
						}
					}
				})
			}
			for name, protocol := range map[string]string{"made by the application": "", "HTTP/1.1": "HTTP/1.1"} {
				t.Run(name, func(t *testing.T) {
					wire, err := write(protocol, "hi", 2)
					if err != nil || !strings.HasSuffix(wire, "\r\n\r\nhi") || !strings.Contains(wire, "Content-Length: 2\r\n") ||
						strings.Contains(wire, "Transfer-Encoding") {
						t.Fatalf("a message with a 2-byte stream and a trailer is written as %q (%v), want it with its length as before", wire, err)
					}
				})
			}
		})
	}
	t.Run("response without a body", func(t *testing.T) {
		t.Parallel()
		var resp Response
		setResponseProtocol(&resp.Header, "HTTP/2")
		resp.SkipBody = true
		resp.SetBodyStream(strings.NewReader("hi"), 2)
		_ = resp.Header.AddTrailer("X-Sum")
		var wire bytes.Buffer
		w := bufio.NewWriter(&wire)
		err := resp.Write(w)
		_ = w.Flush()
		if got := wire.String(); err != nil || !strings.Contains(got, "Content-Length: 2\r\n") || !strings.HasSuffix(got, "\r\n\r\n") ||
			strings.Contains(got, "Transfer-Encoding") {
			t.Fatalf("a response whose body is skipped is written as %q (%v), want its header with the length", got, err)
		}
	})
}

// An HTTP/1.1 client gets the trailers of a response that is relayed from a
// multiplexed protocol, after a chunked body. An HTTP/1.0 client can't read
// one, and gets the body with its length.
func TestServerRelaysTrailersOfMultiplexedResponseByClientVersion(t *testing.T) {
	t.Parallel()
	for _, streamed := range []bool{false, true} {
		name := "buffered"
		if streamed {
			name = "streamed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &Server{Handler: func(ctx *RequestCtx) {
				// As a response an HTTP/2 client filled in arrives.
				setResponseProtocol(&ctx.Response.Header, "HTTP/2")
				_ = ctx.Response.Header.AddTrailer("X-Sum")
				ctx.Response.Header.Set("X-Sum", "abc")
				if streamed {
					ctx.Response.SetBodyStream(strings.NewReader("hi"), 2)
				} else {
					ctx.Response.SetBodyString("hi")
				}
			}}
			serve := func(version string) string {
				rw := &readWriter{}
				rw.r.WriteString("GET / " + version + "\r\nHost: example.com\r\nConnection: close\r\n\r\n")
				if err := s.ServeConn(rw); err != nil {
					t.Fatalf("ServeConn() error: %v", err)
				}
				return rw.w.String()
			}
			if got := serve("HTTP/1.1"); !strings.HasSuffix(got, "\r\n\r\n2\r\nhi\r\n0\r\nX-Sum: abc\r\n\r\n") {
				t.Errorf("an HTTP/1.1 client gets %q, want a chunked body with the trailer after it", got)
			}
			if got := serve("HTTP/1.0"); !strings.HasSuffix(got, "\r\n\r\nhi") || !strings.Contains(got, "Content-Length: 2\r\n") ||
				strings.Contains(got, "Transfer-Encoding") {
				t.Errorf("an HTTP/1.0 client gets %q, want the body with its length", got)
			}
		})
	}
}

// countingEmptyReader returns nothing, and counts how often it was asked.
type countingEmptyReader struct{ reads int }

func (r *countingEmptyReader) Read([]byte) (int, error) {
	r.reads++
	return 0, nil
}

// A body of a declared length is probed for bytes past it once its length is
// read. A probe that returns nothing goes back to the caller, one a Read: a
// protocol looks at its stream and its deadline before it asks again, where a
// run of probes inside one Read would have it wait through all of them. A
// stream that never says anything is still given up after as many empty
// reads as before.
func TestSizedBodyStreamProbesOnceARead(t *testing.T) {
	t.Parallel()
	body := &countingEmptyReader{}
	sized := sizedBodyStream(body, 0)
	var p [8]byte
	if n, err := sized.Read(p[:]); n != 0 || err != nil || body.reads != 1 {
		t.Fatalf("Read() = %d, %v after %d reads of the stream; want 0, nil after one", n, err, body.reads)
	}
	var err error
	for range 200 {
		if _, err = sized.Read(p[:]); err != nil {
			break
		}
	}
	if !errors.Is(err, io.ErrNoProgress) || body.reads != 100 {
		t.Fatalf("after %d empty reads of the stream: %v; want io.ErrNoProgress after 100", body.reads, err)
	}
}

// A panic of the application's stream that the compressor's goroutine
// recovered is logged when a protocol's context that isn't reset gives the
// response up: nobody else looks at what the compressor ended with.
func TestReleaseLogsThePanicACompressorRecovered(t *testing.T) {
	t.Parallel()
	logger := &testLogger{}
	ctx := &RequestCtx{s: &Server{Logger: logger}}
	ctx.protocolStream = &testProtocolStream{}
	var closes atomic.Int32
	ctx.SetContentType("text/plain")
	ctx.SetBodyStream(panicBodyCloser{strings.NewReader("late"), &closes}, -1)
	ctx.Response.gzipBody(CompressDefaultCompression)
	if _, err := io.Copy(io.Discard, ctx.Response.BodyStream()); err != nil {
		t.Fatal(err)
	}
	compressor := asCompressedBodyStream(ctx.Response.bodyStream)
	if compressor == nil {
		t.Fatal("the compressor wasn't started")
	}
	<-compressor.done
	ctx.releaseTimeoutResources()
	logger.lock.Lock()
	logged := strings.Count(logger.out, "panic while writing body stream: close boom")
	logger.lock.Unlock()
	if closes.Load() != 1 || logged != 1 {
		t.Errorf("the stream was closed %d times and its panic logged %d times, want once each", closes.Load(), logged)
	}
}
