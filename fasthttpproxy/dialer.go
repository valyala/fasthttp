package fasthttpproxy

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/valyala/fasthttp"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

var (
	colonTLSPort = ":443"
	tmpURL       = &url.URL{Scheme: httpsScheme, Host: "example.com"}
)

func dialFuncOrError(dialFunc fasthttp.DialFunc, err error) fasthttp.DialFunc {
	if err == nil {
		return dialFunc
	}
	return func(addr string) (net.Conn, error) {
		return nil, err
	}
}

// Dialer embeds both fasthttp.TCPDialer and httpproxy.Config, allowing it
// to take advantage of the optimizations provided by fasthttp for dialing while also
// utilizing the finer-grained configuration options offered by httpproxy.
type Dialer struct {
	fasthttp.TCPDialer
	// Support HTTPProxy, HTTPSProxy and NoProxy configuration.
	//
	// HTTPProxy represents the value of the HTTP_PROXY or
	// http_proxy environment variable. It will be used as the proxy
	// URL for HTTP requests unless overridden by NoProxy.
	//
	// HTTPSProxy represents the HTTPS_PROXY or https_proxy
	// environment variable. It will be used as the proxy URL for
	// HTTPS requests unless overridden by NoProxy.
	//
	// NoProxy represents the NO_PROXY or no_proxy environment
	// variable. It specifies a string that contains comma-separated values
	// specifying hosts that should be excluded from proxying. Each value is
	// represented by an IP address prefix (1.2.3.4), an IP address prefix in
	// CIDR notation (1.2.3.4/8), a domain name, or a special DNS label (*).
	// An IP address prefix and domain name can also include a literal port
	// number (1.2.3.4:80).
	// A domain name matches that name and all subdomains. A domain name with
	// a leading "." matches subdomains only. For example "foo.com" matches
	// "foo.com" and "bar.foo.com"; ".y.com" matches "x.y.com" but not "y.com".
	// A single asterisk (*) indicates that no proxying should be done.
	// A best effort is made to parse the string and errors are
	// ignored.
	httpproxy.Config

	// Attempt to connect to both ipv4 and ipv6 addresses if set to true.
	// By default, dial only to ipv4 addresses,
	// since unfortunately ipv6 remains broken in many networks worldwide :)
	//
	// This field from the fasthttp client is provided redundantly here because
	// when we customize the Dial function for the client, its DialDualStack field
	// configuration becomes ineffective.
	DialDualStack bool
	// Dial timeout.
	//
	// This field from the fasthttp client is provided redundantly here because
	// when we customize the Dial function for the client, its DialTimeout field
	// configuration becomes ineffective.
	Timeout time.Duration
	// The timeout for sending a CONNECT request when using an HTTP proxy.
	ConnectTimeout time.Duration
}

// GetDialFunc method returns a fasthttp-style dial function. The useEnv parameter
// determines whether the proxy address comes from Dialer.Config or from environment variables.
// An unparseable proxy address in Dialer.Config returns an error.
//
// The returned DialFunc cannot observe the request scheme. When HTTPProxy and
// HTTPSProxy differ, it assumes port 443 is HTTPS and every other port is HTTP.
// Use GetDialFuncForTLS when the request scheme and port may not use their
// conventional pairing.
func (d *Dialer) GetDialFunc(useEnv bool) (fasthttp.DialFunc, error) {
	return d.getDialFunc(useEnv, "")
}

// GetDialFuncForTLS returns a fasthttp-style dial function that selects
// HTTPProxy or HTTPSProxy from isTLS instead of inferring the scheme from the
// destination port. The isTLS value should match fasthttp.HostClient.IsTLS.
// An unparseable address for the selected proxy in Dialer.Config returns an error.
func (d *Dialer) GetDialFuncForTLS(useEnv, isTLS bool) (fasthttp.DialFunc, error) {
	scheme := httpScheme
	if isTLS {
		scheme = httpsScheme
	}
	return d.getDialFunc(useEnv, scheme)
}

// httpproxy silently ignores an address if neither URL form parses.
func validProxyAddress(addr string) bool {
	if addr == "" {
		return true
	}
	if _, err := url.Parse(addr); err == nil {
		return true
	}
	_, err := url.Parse("http://" + addr)
	return err == nil
}

func (d *Dialer) getDialFunc(useEnv bool, scheme string) (fasthttp.DialFunc, error) {
	config := &d.Config
	if useEnv {
		config = httpproxy.FromEnvironment()
	} else {
		if scheme != httpsScheme && !validProxyAddress(config.HTTPProxy) {
			return nil, errors.New("proxy: invalid HTTP proxy address")
		}
		if scheme != httpScheme && !validProxyAddress(config.HTTPSProxy) {
			return nil, errors.New("proxy: invalid HTTPS proxy address")
		}
	}
	proxyURLIsStatic := config.NoProxy == "" &&
		(scheme != "" || config.HTTPSProxy == config.HTTPProxy)
	network := "tcp4"
	if d.DialDualStack {
		network = "tcp"
	}
	proxyFunc := config.ProxyFunc()
	if proxyURLIsStatic {
		var proxyURL *url.URL
		var proxyDialer proxy.Dialer
		reqURL := tmpURL
		if scheme != "" {
			reqURL = &url.URL{Scheme: scheme, Host: tmpURL.Host}
		}
		proxyURL, err := proxyFunc(reqURL)
		if err != nil {
			return nil, err
		}
		if proxyURL == nil {
			// dial directly
			return func(addr string) (net.Conn, error) {
				return d.Dial(network, addr)
			}, nil
		}
		switch proxyURL.Scheme {
		case "socks5", "socks5h":
			proxyDialer, err = proxy.FromURL(proxyURL, d)
			if err != nil {
				return nil, err
			}
		case "http":
			proxyAddr, auth := addrAndAuth(proxyURL, nil)
			proxyDialer = DialerFunc(func(network, addr string) (conn net.Conn, err error) {
				return httpProxyDial(d, network, addr, proxyAddr, auth)
			})
		default:
			return nil, errors.New("proxy: unknown scheme: " + proxyURL.Scheme)
		}
		return func(addr string) (net.Conn, error) {
			if useEnv && mayBeLoopback(addr) {
				// Like net/http, a proxy from the environment is not used for
				// localhost and loopback addresses, even without NO_PROXY.
				if u, _ := proxyFunc(&url.URL{Scheme: reqURL.Scheme, Host: addr}); u == nil {
					return d.Dial(network, addr)
				}
			}
			return proxyDialer.Dial(network, addr)
		}, nil
	}
	// slow path when the proxyURL changes along with the request URL.
	var authCache sync.Map
	return func(addr string) (conn net.Conn, err error) {
		var proxyDialer proxy.Dialer
		var proxyURL *url.URL
		requestScheme := scheme
		if requestScheme == "" {
			requestScheme = httpsScheme
			if !strings.HasSuffix(addr, colonTLSPort) {
				requestScheme = httpScheme
			}
		}
		reqURL := &url.URL{Host: addr, Scheme: requestScheme}
		proxyURL, err = proxyFunc(reqURL)
		if err != nil {
			return nil, err
		}
		if proxyURL == nil {
			// dial directly
			return d.Dial(network, addr)
		}
		switch proxyURL.Scheme {
		case "socks5", "socks5h":
			proxyDialer, err = proxy.FromURL(proxyURL, d)
			if err != nil {
				return nil, err
			}
		case "http":
			proxyAddr, auth := addrAndAuth(proxyURL, &authCache)
			proxyDialer = DialerFunc(func(network, addr string) (conn net.Conn, err error) {
				return httpProxyDial(d, network, addr, proxyAddr, auth)
			})
		default:
			return nil, errors.New("proxy: unknown scheme: " + proxyURL.Scheme)
		}
		return proxyDialer.Dial(network, addr)
	}, nil
}

// mayBeLoopback reports whether httpproxy could treat addr as localhost or a
// loopback address, without allocating for a regular host. It may return true
// for other unusual addresses, so httpproxy still has to make the decision.
func mayBeLoopback(addr string) bool {
	// Split off the port and the brackets the way httpproxy does.
	host := (&url.URL{Host: addr}).Hostname()
	if host == "localhost" || strings.HasPrefix(host, "127.") {
		return true
	}
	// httpproxy maps a non-ASCII host to ASCII, which can give localhost or a
	// loopback address, and doesn't proxy a host with stray brackets.
	if strings.ContainsFunc(host, func(r rune) bool { return r >= utf8.RuneSelf || r == '[' || r == ']' }) {
		return true
	}
	if !strings.Contains(host, ":") {
		return false
	}
	// ParseAddr only allocates for an invalid address or a zone.
	ip, err := netip.ParseAddr(host)
	return err != nil || ip.Unmap().IsLoopback()
}

// Dial is solely for implementing the proxy.Dialer interface.
func (d *Dialer) Dial(network, addr string) (net.Conn, error) {
	if network == "tcp4" {
		if d.Timeout > 0 {
			return d.DialTimeout(addr, d.Timeout)
		}
		return d.TCPDialer.Dial(addr)
	}
	if network == "tcp" {
		if d.Timeout > 0 {
			return d.DialDualStackTimeout(addr, d.Timeout)
		}
		return d.TCPDialer.DialDualStack(addr)
	}
	err := errors.New("dont support the network: " + network)
	return nil, err
}

func (d *Dialer) connectTimeout() time.Duration {
	return d.ConnectTimeout
}

// In the httpProxyDial function, the proxy.Dialer that implements
// this interface can retrieve timeout information when sending the CONNECT
// method to the HTTP proxy.
type httpProxyDialer interface {
	connectTimeout() time.Duration
}

// DialerFunc Make a function of type func(network, addr string) (net.Conn, error)
// implement the proxy.Dialer interface.
type DialerFunc func(network, addr string) (net.Conn, error)

func (d DialerFunc) Dial(network, addr string) (net.Conn, error) {
	return d(network, addr)
}

// connectReadBufferSize limits the response header of a CONNECT request, which
// has to fit in the read buffer. Proxies may add long cookies or policy headers.
const connectReadBufferSize = 16 * 1024

var connectReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, connectReadBufferSize)
	},
}

// Establish a connection through an HTTP proxy.
func httpProxyDial(dialer proxy.Dialer, network, addr, proxyAddr, auth string) (net.Conn, error) {
	if strings.ContainsAny(addr, "\r\n") {
		return nil, fmt.Errorf("proxy dial target address contains cr or lf: %q", addr)
	}

	conn, err := dialer.Dial(network, proxyAddr)
	if err != nil {
		return nil, err
	}
	var connectTimeout time.Duration
	hp, ok := dialer.(httpProxyDialer)
	if ok {
		connectTimeout = hp.connectTimeout()
	}

	if connectTimeout > 0 {
		if err = conn.SetDeadline(time.Now().Add(connectTimeout)); err != nil {
			_ = conn.Close()
			return nil, err
		}
		defer func() {
			_ = conn.SetDeadline(time.Time{})
		}()
	}
	req := "CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\n"
	if auth != "" {
		req += "Proxy-Authorization: Basic " + auth + "\r\n"
	}
	req += "\r\n"
	_, err = conn.Write([]byte(req))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	res := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(res)
	res.SkipBody = true
	br := connectReaderPool.Get().(*bufio.Reader) //nolint:forcetypeassert
	br.Reset(conn)
	defer func() {
		br.Reset(nil) // Don't keep the connection alive from the pool.
		connectReaderPool.Put(br)
	}()
	if err = res.Read(br); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if res.Header.StatusCode() != 200 {
		_ = conn.Close()
		err = fmt.Errorf("could not connect to proxy addr: %s status code: %d", proxyAddr, res.Header.StatusCode())
		return nil, err
	}
	if n := br.Buffered(); n > 0 {
		buf, peekErr := br.Peek(n)
		if peekErr != nil {
			_ = conn.Close()
			return nil, peekErr
		}
		// The reader goes back to the pool, so the connection needs its own copy.
		return &bufferedConn{Conn: conn, buf: bytes.Clone(buf)}, nil
	}
	return conn, nil
}

// bufferedConn serves bytes already read ahead past the CONNECT response header
// before delegating subsequent reads to the underlying connection.
type bufferedConn struct {
	net.Conn

	mu  sync.Mutex
	buf []byte
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.buf) > 0 {
		n := copy(p, c.buf)
		c.buf = c.buf[n:]
		if len(c.buf) == 0 {
			c.buf = nil
		}
		c.mu.Unlock()
		return n, nil
	}
	c.mu.Unlock()
	return c.Conn.Read(p)
}

// Cache authentication information for HTTP proxies.
type proxyInfo struct {
	auth string
	addr string
}

func addrAndAuth(pu *url.URL, authCache *sync.Map) (proxyAddr, auth string) {
	// Only the host is dialed: a proxy URL may end in a path, most often the
	// trailing slash of http://proxy:8080/. Without a port, dial port 80, as
	// net/http does for an http:// proxy URL. A URL without a host name
	// (httpproxy turns /proxy into http:///proxy) or with a host that ends in
	// a colon, an empty or invalid port (httpproxy turns http://proxy:abc into
	// the host "http:"), is dialed as it is, and the dial fails.
	portMissing := pu.Port() == "" && pu.Hostname() != "" && !strings.HasSuffix(pu.Host, ":")
	if pu.User == nil && !portMissing {
		return pu.Host, ""
	}
	// Look up the cache before building anything, so a cache hit doesn't allocate.
	if authCache != nil {
		if v, ok := authCache.Load(pu); ok {
			info := v.(*proxyInfo) //nolint:forcetypeassert
			return info.addr, info.auth
		}
	}
	info := &proxyInfo{addr: pu.Host}
	if portMissing {
		info.addr = net.JoinHostPort(pu.Hostname(), "80")
	}
	if pu.User != nil {
		// Send the decoded credentials; User.String() would percent-encode them.
		// The colon is required even without a password (RFC 7617, section 2).
		username := pu.User.Username()
		password, _ := pu.User.Password()
		credentials := slices.Grow(make([]byte, 0, 128), len(username)+1+len(password))
		credentials = append(credentials, username...)
		credentials = append(credentials, ':')
		credentials = append(credentials, password...)
		info.auth = base64.StdEncoding.EncodeToString(credentials)
	}
	if authCache != nil {
		authCache.Store(pu, info)
	}
	return info.addr, info.auth
}
