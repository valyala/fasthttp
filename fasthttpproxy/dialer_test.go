package fasthttpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"golang.org/x/net/http/httpproxy"
)

func TestDialerGetDialFunc(t *testing.T) {
	counts := make([]atomic.Int64, 4)
	proxyListenPorts := []string{"8001", "8002", "8003", "8004"}
	lns := startProxyServer(t, proxyListenPorts, counts)
	defer func() {
		for _, l := range lns {
			l.Close()
		}
	}()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:"+proxyListenPorts[2])
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:"+proxyListenPorts[3])
	t.Setenv("NO_PROXY", "github.com")
	type fields struct {
		httpProxy  string
		httpsProxy string
		noProxy    string
	}
	type args struct {
		useEnv bool
	}
	tests := []struct {
		name               string
		fields             fields
		args               args
		expectedCounts     []int64
		dialAddr           string
		expectedErrMessage string
		direct             bool
	}{
		{
			name: "proxy information comes from the configuration. dial https host",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{0, 1, 0, 0},
			dialAddr:       "github.io:443",
		},
		{
			name: "proxy information comes from the configuration. dial http host",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{1, 0, 0, 0},
			dialAddr:       "github.io:80",
		},
		{
			name: "proxy information comes from the configuration. dial http host matched with no proxy",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{0, 0, 0, 0},
			dialAddr:       "github.com:80",
			direct:         true,
		},
		{
			name: "proxy information comes from the configuration. dial https host matched with no proxy",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{0, 0, 0, 0},
			dialAddr:       "github.com:443",
			direct:         true,
		},
		{
			name: "proxy information comes from the env. dial http host",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: true,
			},
			expectedCounts: []int64{0, 0, 1, 0},
			dialAddr:       "github.io:80",
		},
		{
			name: "proxy information comes from the env. dial https host",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: true,
			},
			expectedCounts: []int64{0, 0, 0, 1},
			dialAddr:       "github.io:443",
		},

		{
			name: "proxy information comes from the env. dial http host matched with no proxy",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: true,
			},
			expectedCounts: []int64{0, 0, 0, 0},
			dialAddr:       "github.com:80",
			direct:         true,
		},
		{
			name: "proxy information comes from the env. dial https host matched with no proxy",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[1],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: true,
			},
			expectedCounts: []int64{0, 0, 0, 0},
			dialAddr:       "github.com:443",
			direct:         true,
		},
		{
			name: "proxy information comes from the configuration and http proxy same with https proxy. dial http host",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[0],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{1, 0, 0, 0},
			dialAddr:       "github.io:80",
		},
		{
			name: "proxy information comes from the configuration and http proxy same with https proxy. dial https host",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[0],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{1, 0, 0, 0},
			dialAddr:       "github.io:443",
		},
		{
			name: "proxy information comes from the configuration and http proxy same with https proxy. dial http host matched with no proxy",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[0],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{0, 0, 0, 0},
			dialAddr:       "github.com:80",
			direct:         true,
		},
		{
			name: "proxy information comes from the configuration and http proxy same with https proxy. dial https host matched with no proxy",
			fields: fields{
				httpProxy:  "http://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "http://127.0.0.1:" + proxyListenPorts[0],
				noProxy:    "github.com",
			},
			args: args{
				useEnv: false,
			},
			expectedCounts: []int64{0, 0, 0, 0},
			dialAddr:       "github.com:443",
			direct:         true,
		},
		{
			name: "return an error for unsupported proxy protocols.",
			fields: fields{
				httpProxy:  "socket6://127.0.0.1:" + proxyListenPorts[0],
				httpsProxy: "socket6://127.0.0.1:" + proxyListenPorts[0],
			},
			args: args{
				useEnv: false,
			},
			expectedCounts:     []int64{0, 0, 0, 0},
			dialAddr:           "github.io:80",
			expectedErrMessage: "proxy: unknown scheme: socket6",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := getDialer(tt.fields.httpProxy, tt.fields.httpsProxy, tt.fields.noProxy)
			d.Resolver = directResolver{}
			dialFunc, err := d.GetDialFunc(tt.args.useEnv)
			if (err != nil) != (tt.expectedErrMessage != "") {
				t.Fatalf("GetDialFunc() error = %v, expectedErr %v", err, tt.expectedErrMessage)
				return
			}
			if tt.expectedErrMessage != "" {
				if err.Error() != tt.expectedErrMessage {
					t.Fatalf("expected error message: %s, got: %s", tt.expectedErrMessage, err.Error())
				}
				return
			}
			_, err = dialFunc(tt.dialAddr)
			if tt.direct {
				if !errors.Is(err, errDirectDial) {
					t.Fatalf("expected a direct dial, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !countsEqual(getCounts(counts), tt.expectedCounts) {
				t.Errorf("GetDialFunc() counts = %v, expected %v", getCounts(counts), tt.expectedCounts)
			}
		})
		for i := range counts {
			counts[i].Store(0)
		}
	}
}

func TestDialerGetDialFuncForTLS(t *testing.T) {
	counts := make([]atomic.Int64, 2)
	lns := startProxyServer(t, []string{"0", "0"}, counts)
	defer func() {
		for _, ln := range lns {
			ln.Close()
		}
	}()

	_, httpPort, err := net.SplitHostPort(lns[0].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, httpsPort, err := net.SplitHostPort(lns[1].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	d := getDialer("http://127.0.0.1:"+httpPort, "http://127.0.0.1:"+httpsPort, "")
	tests := []struct {
		name     string
		addr     string
		isTLS    bool
		expected []int64
	}{
		{name: "HTTPS on non-default port", addr: "example.com:8443", isTLS: true, expected: []int64{0, 1}},
		{name: "HTTP on port 443", addr: "example.com:443", isTLS: false, expected: []int64{1, 0}},
		{name: "HTTPS on port 443", addr: "example.com:443", isTLS: true, expected: []int64{0, 1}},
		{name: "HTTP on port 80", addr: "example.com:80", isTLS: false, expected: []int64{1, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dial, err := d.GetDialFuncForTLS(false, tt.isTLS)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := dial(tt.addr)
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			if got := getCounts(counts); !countsEqual(got, tt.expected) {
				t.Fatalf("proxy counts %v; want %v", got, tt.expected)
			}
		})
		for i := range counts {
			counts[i].Store(0)
		}
	}
}

func TestDialerRejectsMalformedExplicitProxy(t *testing.T) {
	const bad = "socks5://user:secret@127.0.0.1:1080\n"
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	conn, err := FasthttpSocksDialer(bad)(ln.Addr().String())
	if conn != nil {
		conn.Close()
		t.Fatal("connected directly despite malformed proxy URL")
	}
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected a proxy error without credentials, got %v", err)
	}

	d := getDialer("127.0.0.1:8080", bad, "internal.example")
	if _, err := d.GetDialFunc(false); err == nil {
		t.Fatal("expected a proxy configuration error")
	}
	if _, err := d.GetDialFuncForTLS(false, false); err != nil {
		t.Fatalf("unused HTTPS proxy prevented HTTP dialer setup: %v", err)
	}
}

func TestDialerGetDialFuncForTLSCGIEnvironment(t *testing.T) {
	proxyURL := "http://127.0.0.1:8080"
	t.Setenv("HTTP_PROXY", proxyURL)
	t.Setenv("HTTPS_PROXY", proxyURL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("REQUEST_METHOD", "GET")

	d := &Dialer{}
	if _, err := d.GetDialFuncForTLS(true, false); err == nil ||
		!strings.Contains(err.Error(), "refusing to use HTTP_PROXY") {
		t.Fatalf("expected CGI HTTP proxy error, got %v", err)
	}
	if _, err := d.GetDialFuncForTLS(true, true); err != nil {
		t.Fatalf("unexpected HTTPS proxy error in CGI environment: %v", err)
	}
}

func TestDialerGetDialFuncForTLSNoProxy(t *testing.T) {
	proxyURL := "socket6://proxy.example:8080"
	directDisabled := getDialer(proxyURL, proxyURL, "")
	if _, err := directDisabled.GetDialFuncForTLS(false, true); err == nil ||
		!strings.Contains(err.Error(), "unknown scheme") {
		t.Fatalf("expected unsupported proxy error without NO_PROXY, got %v", err)
	}

	d := getDialer(proxyURL, proxyURL, "*")
	d.Timeout = time.Millisecond

	dial, err := d.GetDialFuncForTLS(false, true)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dial("192.0.2.1:8443")
	if conn != nil {
		conn.Close()
	}
	if err == nil {
		t.Fatal("expected direct dial error")
	}
	if strings.Contains(err.Error(), "unknown scheme") {
		t.Fatalf("NO_PROXY was not applied: %v", err)
	}
}

func TestFasthttpProxyHTTPDialerDoesNotProxyLoopback(t *testing.T) {
	counts := make([]atomic.Int64, 1)
	lns := startProxyServer(t, []string{"0"}, counts)
	defer lns[0].Close()
	_, proxyPort, err := net.SplitHostPort(lns[0].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	_, targetPort, err := net.SplitHostPort(target.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	// With the same proxy for both schemes and no NO_PROXY, the proxy is
	// picked once, but httpproxy and net/http still dial localhost and
	// loopback addresses directly.
	proxy := "http://127.0.0.1:" + proxyPort
	t.Setenv("HTTP_PROXY", proxy)
	t.Setenv("HTTPS_PROXY", proxy)
	t.Setenv("NO_PROXY", "")
	t.Setenv("http_proxy", proxy)
	t.Setenv("https_proxy", proxy)
	t.Setenv("no_proxy", "")

	tlsDial, err := (&Dialer{}).GetDialFuncForTLS(true, true)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		dial     fasthttp.DialFunc
		addr     string
		expected int64
	}{
		{name: "loopback IP", dial: FasthttpProxyHTTPDialer(), addr: "127.0.0.1:" + targetPort},
		{name: "localhost", dial: FasthttpProxyHTTPDialer(), addr: "localhost:" + targetPort},
		{name: "loopback IP over TLS", dial: tlsDial, addr: "127.0.0.1:" + targetPort},
		{name: "other host", dial: FasthttpProxyHTTPDialer(), addr: "example.com:80", expected: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := tt.dial(tt.addr)
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			if got := counts[0].Load(); got != tt.expected {
				t.Fatalf("proxy got %d CONNECT requests; want %d", got, tt.expected)
			}
		})
		counts[0].Store(0)
	}
}

func TestMayBeLoopback(t *testing.T) {
	t.Parallel()

	const proxy = "http://proxy.example.com:3128"
	proxyFunc := (&httpproxy.Config{HTTPProxy: proxy, HTTPSProxy: proxy}).ProxyFunc()

	tests := []struct {
		addr   string
		direct bool // httpproxy doesn't proxy addr
		may    bool
	}{
		{addr: "localhost:80", direct: true, may: true},
		{addr: "localhost", direct: true, may: true},
		{addr: "[localhost]:80", direct: true, may: true},
		{addr: "127.0.0.1:80", direct: true, may: true},
		{addr: "127.0.0.1", direct: true, may: true},
		{addr: "127.255.255.254:80", direct: true, may: true},
		{addr: "[127.0.0.1]:80", direct: true, may: true},
		{addr: "[::1]:80", direct: true, may: true},
		{addr: "[::1]", direct: true, may: true},
		{addr: "::1:80", direct: true, may: true},
		{addr: "[0:0:0:0:0:0:0:1]:80", direct: true, may: true},
		{addr: "[::1%lo0]:80", direct: true, may: true},
		{addr: "[::ffff:127.0.0.1]:80", direct: true, may: true},
		{addr: "[::FFFF:7f00:1]:80", direct: true, may: true},
		// Mapped to localhost and 127.0.0.1 by IDNA.
		{addr: "\uff2c\uff4f\uff43\uff41\uff4c\uff48\uff4f\uff53\uff54:80", direct: true, may: true},
		{addr: "127\u30020\u30020\u30021:80", direct: true, may: true},
		{addr: "\uff11\uff12\uff17.0.0.1:80", direct: true, may: true},
		// Stray brackets.
		{addr: "example.com]:80", direct: true, may: true},
		{addr: "[[::1]]:80", direct: true, may: true},
		{addr: "[fe80::1%]]:80", direct: true, may: true},

		// Left to httpproxy, which proxies them.
		{addr: "127.example.com:80", may: true},
		{addr: "127.1:80", may: true},
		{addr: "b\u00fccher.example:80", may: true},
		{addr: "example.com:80:80", may: true},

		// httpproxy only matches localhost in lower case and without a dot.
		{addr: "LOCALHOST:80"},
		{addr: "localhost.:80"},
		{addr: "localhost.example.com:80"},
		{addr: "example.com:80"},
		{addr: "example.com"},
		{addr: "128.0.0.1:80"},
		{addr: "0.0.0.0:80"},
		{addr: "[::]:80"},
		{addr: "[2001:db8::1]:443"},
		{addr: "[fe80::1%lo0]:80"},
		{addr: "[::ffff:192.0.2.1]:80"},
		{addr: ":80"},
		{addr: ""},
	}
	for _, tt := range tests {
		for _, scheme := range []string{httpScheme, httpsScheme} {
			u, err := proxyFunc(&url.URL{Scheme: scheme, Host: tt.addr})
			if err != nil {
				t.Fatal(err)
			}
			if direct := u == nil; direct != tt.direct {
				t.Errorf("%s addr %q: httpproxy dials directly: %t; want %t", scheme, tt.addr, direct, tt.direct)
			}
		}
		if may := mayBeLoopback(tt.addr); may != tt.may {
			t.Errorf("mayBeLoopback(%q) = %t; want %t", tt.addr, may, tt.may)
		}
	}
}

func TestHTTPProxyDialPreservesBufferedTunnelBytes(t *testing.T) {
	t.Parallel()

	t.Run("coalesced server banner and follow-up payload", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer serverConn.Close()

		const (
			banner   = "SSH-2.0-OpenSSH_9.0\r\n"
			followUp = "subsequent-tunnel-data"
		)

		errCh := make(chan error, 1)
		go func() {
			defer close(errCh)
			req := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(req)
			if err := req.Read(bufio.NewReader(serverConn)); err != nil {
				errCh <- err
				return
			}
			// Deliver the CONNECT response and the first tunnel bytes together so
			// httpProxyDial's bufio.Reader reads past the response header.
			if _, err := serverConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n" + banner)); err != nil {
				errCh <- err
				return
			}
			ping := make([]byte, 4)
			if _, err := io.ReadFull(serverConn, ping); err != nil {
				errCh <- err
				return
			}
			if _, err := serverConn.Write([]byte(followUp)); err != nil {
				errCh <- err
				return
			}
			_ = serverConn.Close()
		}()

		conn, err := httpProxyDial(DialerFunc(func(_, _ string) (net.Conn, error) {
			return clientConn, nil
		}), "tcp4", "target.example:22", "127.0.0.1:8080", "")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}

		// A zero-length read must not drop buffered bytes.
		if n, err := conn.Read(nil); n != 0 || err != nil {
			t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
		}

		// Read the banner in small chunks to verify partial buffer draining.
		gotBanner := make([]byte, 0, len(banner))
		chunk := make([]byte, 4)
		for len(gotBanner) < len(banner) {
			n, err := conn.Read(chunk[:min(len(chunk), len(banner)-len(gotBanner))])
			if err != nil {
				t.Fatalf("reading banner after %q: %v", gotBanner, err)
			}
			gotBanner = append(gotBanner, chunk[:n]...)
		}
		if string(gotBanner) != banner {
			t.Fatalf("banner = %q, want %q", gotBanner, banner)
		}

		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		gotFollowUp, err := io.ReadAll(conn)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotFollowUp) != followUp {
			t.Fatalf("follow-up = %q, want %q", gotFollowUp, followUp)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("payload larger than reader buffer", func(t *testing.T) {
		t.Parallel()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		payload := bytes.Repeat([]byte("0123456789abcdef"), 2*connectReadBufferSize/16)

		errCh := make(chan error, 1)
		go func() {
			defer close(errCh)
			c, err := ln.Accept()
			if err != nil {
				errCh <- err
				return
			}
			defer c.Close()
			req := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(req)
			if err := req.Read(bufio.NewReader(c)); err != nil {
				errCh <- err
				return
			}
			msg := append([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"), payload...)
			if _, err := c.Write(msg); err != nil {
				errCh <- err
			}
		}()

		conn, err := FasthttpHTTPDialer(ln.Addr().String())("target.example:443")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}

		got, err := io.ReadAll(conn)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("read %d bytes, want %d bytes", len(got), len(payload))
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("no wrapper when no buffered bytes", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer serverConn.Close()

		go func() {
			req := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(req)
			_ = req.Read(bufio.NewReader(serverConn))
			_, _ = serverConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		}()

		conn, err := httpProxyDial(DialerFunc(func(_, _ string) (net.Conn, error) {
			return clientConn, nil
		}), "tcp4", "target.example:443", "127.0.0.1:8080", "")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}

		if conn != clientConn {
			t.Fatalf("expected original net.Conn without wrapper when no bytes are buffered, got %T", conn)
		}
	})

	t.Run("concurrent reads of buffered bytes", func(t *testing.T) {
		t.Parallel()

		for range 50 {
			clientConn, serverConn := net.Pipe()
			errCh := make(chan error, 1)
			go func() {
				defer close(errCh)
				req := fasthttp.AcquireRequest()
				defer fasthttp.ReleaseRequest(req)
				if err := req.Read(bufio.NewReader(serverConn)); err != nil {
					errCh <- err
					return
				}
				if _, err := serverConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\nAB")); err != nil {
					errCh <- err
				}
			}()

			conn, err := httpProxyDial(DialerFunc(func(_, _ string) (net.Conn, error) {
				return clientConn, nil
			}), "tcp4", "target.example:443", "127.0.0.1:8080", "")
			if err != nil {
				_ = serverConn.Close()
				t.Fatal(err)
			}

			start := make(chan struct{})
			var results [2]byte
			var readCounts [2]int
			var readErrs [2]error
			var wg sync.WaitGroup
			for i := range 2 {
				wg.Go(func() {
					<-start
					var b [1]byte
					n, readErr := conn.Read(b[:])
					readCounts[i] = n
					readErrs[i] = readErr
					if n == 1 {
						results[i] = b[0]
					}
				})
			}
			close(start)
			wg.Wait()

			_ = conn.Close()
			_ = serverConn.Close()
			if err := <-errCh; err != nil {
				t.Fatal(err)
			}
			for i := range 2 {
				if readErrs[i] != nil {
					t.Fatalf("goroutine %d Read error: %v", i, readErrs[i])
				}
				if readCounts[i] != 1 {
					t.Fatalf("goroutine %d read %d bytes, want 1", i, readCounts[i])
				}
			}
			got := string(results[:])
			if got != "AB" && got != "BA" {
				t.Fatalf("concurrent reads got %q, want %q or %q", got, "AB", "BA")
			}
		}
	})
}

// The reader of the CONNECT response is pooled, so later dials must not
// overwrite tunnel bytes that an earlier connection hasn't read yet.
func TestHTTPProxyDialReusedReaderKeepsTunnelBytes(t *testing.T) {
	t.Parallel()

	conns := make([]net.Conn, 20)
	want := make([]string, len(conns))
	for i := range conns {
		want[i] = strings.Repeat(string(rune('a'+i)), 64)
		pc := &connectConn{}
		pc.response.Reset("HTTP/1.1 200 Connection Established\r\n\r\n" + want[i])
		conn, err := httpProxyDial(DialerFunc(func(_, _ string) (net.Conn, error) {
			return pc, nil
		}), "tcp4", "target.example:443", "127.0.0.1:8080", "")
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = conn
	}
	for i, conn := range conns {
		got, err := io.ReadAll(conn)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want[i] {
			t.Errorf("connection %d: read %q, want %q", i, got, want[i])
		}
	}
}

func TestHTTPProxyDialLongResponseHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  string
		wantErr string
	}{
		{"accepted", "200 Connection Established", ""},
		{"rejected", "407 Proxy Authentication Required", "status code: 407"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			clientConn, serverConn := net.Pipe()
			defer serverConn.Close()
			defer clientConn.Close()
			if err := clientConn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}

			go func() {
				req := fasthttp.AcquireRequest()
				defer fasthttp.ReleaseRequest(req)
				if err := req.Read(bufio.NewReader(serverConn)); err != nil {
					t.Error(err)
					return
				}
				// The write fails if the client gives up on the response, which
				// the checks below report.
				_, _ = serverConn.Write([]byte("HTTP/1.1 " + tt.status + "\r\n" +
					"Set-Cookie: session=" + strings.Repeat("a", 8000) + "\r\n\r\n"))
			}()

			conn, err := httpProxyDial(DialerFunc(func(_, _ string) (net.Conn, error) {
				return clientConn, nil
			}), "tcp4", "target.example:443", "127.0.0.1:8080", "")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if conn != clientConn {
					t.Fatalf("got a %T, want the dialed connection", conn)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestHTTPProxyDialRejectsTargetAddrContainingNewlines(t *testing.T) {
	var dialed atomic.Bool

	conn, err := httpProxyDial(DialerFunc(func(network, addr string) (net.Conn, error) {
		dialed.Store(true)
		return nil, errors.New("unexpected proxy dial")
	}), "tcp4", "victim.example:443\r\nX-Injected: yes", "127.0.0.1:8080", "")
	if err == nil {
		t.Fatal("expected an error")
	}
	if conn != nil {
		t.Fatalf("expected nil conn, got %#v", conn)
	}
	if !strings.Contains(err.Error(), "cr or lf") {
		t.Fatalf("unexpected error: %v", err)
	}
	if dialed.Load() {
		t.Fatal("proxy dialer must not be invoked for invalid target addresses")
	}
}

func TestFasthttpHTTPDialerSendsDecodedCredentials(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	authCh := make(chan string, 1)
	go func() {
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if err := req.Read(bufio.NewReader(conn)); err != nil {
				t.Error(err)
			}
			authCh <- string(req.Header.Peek("Proxy-Authorization"))
			req.Reset()
			if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
				t.Error(err)
			}
			conn.Close()
		}
	}()

	tests := []struct {
		userinfo    string
		credentials string
	}{
		{"user:pass", "user:pass"},
		{"user", "user:"},
		{"admin:adminpass@123", "admin:adminpass@123"},
		{"user:Passw0rd!", "user:Passw0rd!"},
		{"user:p%40ss%3A%23", "user:p@ss:#"},
	}
	for _, tt := range tests {
		t.Run(tt.userinfo, func(t *testing.T) {
			conn, err := FasthttpHTTPDialer(tt.userinfo + "@" + ln.Addr().String())("example.com:443")
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			want := "Basic " + base64.StdEncoding.EncodeToString([]byte(tt.credentials))
			if got := <-authCh; got != want {
				t.Fatalf("unexpected Proxy-Authorization %q. Expecting %q", got, want)
			}
		})
	}
}

func TestHTTPProxyURLWithPath(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if err := req.Read(bufio.NewReader(conn)); err != nil {
				t.Error(err)
			}
			req.Reset()
			if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
				t.Error(err)
			}
			conn.Close()
		}
	}()

	// Proxy URLs are commonly written with a trailing slash, in HTTP_PROXY too.
	withSlash := "http://" + ln.Addr().String() + "/"
	withCredentials := "http://user:pass@" + ln.Addr().String() + "/"
	tests := []struct {
		name    string
		proxy   string
		noProxy string
	}{
		{"trailing slash", withSlash, ""},
		{"trailing slash and credentials", withCredentials, ""},
		// With NoProxy set the proxy is picked on every dial.
		{"trailing slash, proxy picked per dial", withSlash, "example.org"},
		{"trailing slash and credentials, proxy picked per dial", withCredentials, "example.org"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialFunc, err := getDialer(tt.proxy, tt.proxy, tt.noProxy).GetDialFunc(false)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := dialFunc("example.com:443")
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
		})
	}
}

func TestHTTPProxyURLWithoutPort(t *testing.T) {
	t.Parallel()

	// net/http dials port 80 for an http:// proxy URL without a port, and
	// HTTP_PROXY is often set that way.
	tests := []struct {
		proxy string
		addr  string
	}{
		{"http://127.0.0.1", "127.0.0.1:80"},
		{"http://127.0.0.1/", "127.0.0.1:80"},
		{"http://127.0.0.1:", "127.0.0.1:"},
		{"http://user:pass@proxy.example.com", "proxy.example.com:80"},
		{"http://[::1]", "[::1]:80"},
		{"http://proxy.example.com:3128", "proxy.example.com:3128"},
	}
	for _, tt := range tests {
		pu, err := url.Parse(tt.proxy)
		if err != nil {
			t.Fatal(err)
		}
		// Without and with the auth cache of dial functions that pick the proxy per dial.
		for _, authCache := range []*sync.Map{nil, {}} {
			if addr, _ := addrAndAuth(pu, authCache); addr != tt.addr {
				t.Errorf("proxy %q: dialing %q, want %q", tt.proxy, addr, tt.addr)
			}
		}
	}
}

func TestProxyDialerConstructorsReturnErroringDialFunc(t *testing.T) {
	t.Setenv("HTTP_PROXY", "socket6://127.0.0.1:8080")
	t.Setenv("HTTPS_PROXY", "socket6://127.0.0.1:8080")
	t.Setenv("NO_PROXY", "")

	tests := []struct {
		name string
		fn   func() fasthttp.DialFunc
	}{
		{
			name: "http",
			fn: func() fasthttp.DialFunc {
				return FasthttpHTTPDialer("socket6://127.0.0.1:8080")
			},
		},
		{
			name: "http dual stack",
			fn: func() fasthttp.DialFunc {
				return FasthttpHTTPDialerDualStack("socket6://127.0.0.1:8080")
			},
		},
		{
			name: "socks",
			fn: func() fasthttp.DialFunc {
				return FasthttpSocksDialer("socket6://127.0.0.1:8080")
			},
		},
		{
			name: "socks dual stack",
			fn: func() fasthttp.DialFunc {
				return FasthttpSocksDialerDualStack("socket6://127.0.0.1:8080")
			},
		},
		{
			name: "env",
			fn:   FasthttpProxyHTTPDialer,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialFunc := tt.fn()
			if dialFunc == nil {
				t.Fatalf("unexpected nil dial func")
			}
			conn, err := dialFunc("example.com:80")
			if conn != nil {
				conn.Close()
			}
			if err == nil {
				t.Fatalf("expected error")
			}
			if err.Error() != "proxy: unknown scheme: socket6" {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func startProxyServer(t *testing.T, ports []string, counts []atomic.Int64) (lns []net.Listener) {
	for i, port := range ports {
		ln, err := net.Listen("tcp", ":"+port)
		if err != nil {
			t.Fatal(err)
		}
		lns = append(lns, ln)
		i := i
		go func() {
			req := fasthttp.AcquireRequest()
			for {
				conn, err := ln.Accept()
				if err != nil {
					if err != io.EOF && !strings.Contains(err.Error(), "use of closed network connection") {
						t.Error(err)
					}
					break
				}
				err = req.Read(bufio.NewReader(conn))
				if err != nil {
					t.Error(err)
				}
				if string(req.Header.Method()) == "CONNECT" {
					counts[i].Add(1)
				}
				_, err = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				if err != nil {
					t.Error(err)
				}
				req.Reset()
			}
			fasthttp.ReleaseRequest(req)
		}()
	}
	return lns
}

func TestHTTPProxyURLWithInvalidPort(t *testing.T) {
	t.Parallel()

	// httpproxy parses "http://proxy.example.com:abc" again with another
	// http:// prefix, which gives the host "http:", and "/proxy" as
	// "http:///proxy", which has no host. A proxy address with no host or an
	// empty or invalid port fails to dial without a lookup.
	for _, proxy := range []string{"http://proxy.example.com:abc", "http://127.0.0.1:", "/proxy"} {
		resolver := &countingResolver{}
		d := getDialer(proxy, proxy, "")
		d.Resolver = resolver
		dialFunc, err := d.GetDialFunc(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dialFunc("example.com:80"); err == nil {
			t.Errorf("proxy %q: expected a dial error", proxy)
		}
		if n := resolver.lookups.Load(); n != 0 {
			t.Errorf("proxy %q: expected no lookup, got %d", proxy, n)
		}
	}
}

// countingResolver counts lookups and fails them.
type countingResolver struct {
	lookups atomic.Int64
}

func (r *countingResolver) LookupIPAddr(_ context.Context, _ string) ([]net.IPAddr, error) {
	r.lookups.Add(1)
	return nil, errDirectDial
}

var errDirectDial = errors.New("direct dial")

// directResolver fails the lookup of a host name with errDirectDial: only a
// dial that bypasses the proxies resolves one, and it stays off the network.
type directResolver struct{}

func (directResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IPAddr{{IP: ip}}, nil
	}
	return nil, errDirectDial
}

func getDialer(httpProxy, httpsProxy, noProxy string) *Dialer {
	return &Dialer{
		Config: httpproxy.Config{
			HTTPProxy:  httpProxy,
			HTTPSProxy: httpsProxy,
			NoProxy:    noProxy,
		},
	}
}

func getCounts(counts []atomic.Int64) (r []int64) {
	for i := range counts {
		r = append(r, counts[i].Load())
	}
	return r
}

func countsEqual(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if b[i] != a[i] {
			return false
		}
	}
	return true
}
