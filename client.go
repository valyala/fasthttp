package fasthttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Do performs the given http request and fills the given http response.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrNoFreeConns is returned if all DefaultMaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func Do(req *Request, resp *Response) error {
	return defaultClient.Do(req, resp)
}

// DoTimeout performs the given request and waits for response during
// the given timeout duration.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned during
// the given timeout.
//
// ErrNoFreeConns is returned if all DefaultMaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func DoTimeout(req *Request, resp *Response, timeout time.Duration) error {
	return defaultClient.DoTimeout(req, resp, timeout)
}

// DoDeadline performs the given request and waits for response until
// the given deadline.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned until
// the given deadline.
//
// ErrNoFreeConns is returned if all DefaultMaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	return defaultClient.DoDeadline(req, resp, deadline)
}

// DoRedirects performs the given http request and fills the given http response,
// following up to maxRedirectsCount redirects. When the redirect count exceeds
// maxRedirectsCount, ErrTooManyRedirects is returned. A redirect error closes
// the body stream of the redirect response.
//
// Authorization, Cookie and other sensitive request headers are removed
// before following a redirect from https to http, even when the target is
// the same host or a subdomain.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// Response is ignored if resp is nil.
//
// ErrNoFreeConns is returned if all DefaultMaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func DoRedirects(req *Request, resp *Response, maxRedirectsCount int) error {
	return defaultClient.DoRedirects(req, resp, maxRedirectsCount)
}

// Get returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func Get(dst []byte, url string) (statusCode int, body []byte, err error) {
	return defaultClient.Get(dst, url)
}

// GetTimeout returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// ErrTimeout error is returned if url contents couldn't be fetched
// during the given timeout.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func GetTimeout(dst []byte, url string, timeout time.Duration) (statusCode int, body []byte, err error) {
	return defaultClient.GetTimeout(dst, url, timeout)
}

// GetDeadline returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// ErrTimeout error is returned if url contents couldn't be fetched
// until the given deadline.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func GetDeadline(dst []byte, url string, deadline time.Time) (statusCode int, body []byte, err error) {
	return defaultClient.GetDeadline(dst, url, deadline)
}

// Post sends POST request to the given url with the given POST arguments.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// Empty POST body is sent if postArgs is nil.
//
// The response body size is not limited. Use a Client or HostClient with a
// positive MaxResponseBodySize when requesting untrusted servers.
func Post(dst []byte, url string, postArgs *Args) (statusCode int, body []byte, err error) {
	return defaultClient.Post(dst, url, postArgs)
}

var defaultClient Client

// Client implements http client.
//
// Copying Client by value is prohibited. Create new instance instead.
//
// It is safe calling Client methods from concurrently running goroutines.
//
// The fields of a Client should not be changed while it is in use.
type Client struct {
	noCopy noCopy

	readerPool sync.Pool
	writerPool sync.Pool

	// Transport defines a transport-like mechanism that wraps every request/response.
	Transport RoundTripper

	// Callback for establishing new connections to hosts.
	//
	// Default DialTimeout is used if not set.
	DialTimeout DialFuncWithTimeout

	// Callback for establishing new connections to hosts with context.
	//
	// If not set, DialTimeout or Dial is used.
	DialContext DialFuncWithContext

	// Callback for establishing new connections to hosts.
	//
	// Note that if Dial is set instead of DialTimeout, Dial will ignore Request timeout.
	// If you want the tcp dial process to account for request timeouts, use DialTimeout instead.
	//
	// If not set, DialTimeout is used.
	Dial DialFunc

	// TLS config for https connections.
	//
	// Default TLS config is used if not set.
	TLSConfig *tls.Config

	// RetryIf controls whether a retry should be attempted after an error.
	//
	// By default will use isIdempotent function.
	//
	// Deprecated: Use RetryIfErr instead.
	// This field is only effective when the `RetryIfErr` field is not set.
	RetryIf RetryIfFunc

	// When the client encounters an error during a request, the behavior—whether to retry
	// and whether to reset the request timeout—should be determined
	// based on the return value of this field.
	// This field is only effective within the range of MaxIdemponentCallAttempts.
	RetryIfErr RetryIfErrFunc

	// RetryIfErrUpstream works just like RetryIfErr but also provides information about which upstream caused the error, if known.
	// Upstream information is a <host>:<port> format.
	RetryIfErrUpstream RetryIfErrUpstreamFunc

	// ConfigureClient configures the fasthttp.HostClient.
	ConfigureClient func(hc *HostClient) error

	m  map[string]*HostClient
	ms map[string]*HostClient

	// Client name. Used in User-Agent request header.
	//
	// Default client name is used if not set.
	Name string

	// Maximum number of connections per each host which may be established.
	//
	// DefaultMaxConnsPerHost is used if not set.
	MaxConnsPerHost int

	// Idle keep-alive connections are closed after this duration.
	//
	// By default idle connections are closed
	// after DefaultMaxIdleConnDuration.
	MaxIdleConnDuration time.Duration

	// Keep-alive connections are closed after this duration.
	//
	// By default connection duration is unlimited.
	MaxConnDuration time.Duration

	// Maximum number of attempts for idempotent calls.
	//
	// DefaultMaxIdemponentCallAttempts is used if not set.
	MaxIdemponentCallAttempts int

	// Per-connection buffer size for responses' reading.
	// This also limits the maximum header size.
	//
	// Default buffer size is used if 0.
	ReadBufferSize int

	// Per-connection buffer size for requests' writing.
	//
	// Default buffer size is used if 0.
	WriteBufferSize int

	// Maximum duration for full response reading (including body).
	// When response streaming is enabled, the deadline remains active while
	// the caller reads Response.BodyStream. When WriteTimeout is unset,
	// ReadTimeout also limits the TLS handshake on a new connection.
	//
	// If a request timeout is set, the shorter timeout applies.
	//
	// By default response read timeout is unlimited.
	ReadTimeout time.Duration

	// Maximum duration for full request writing (including body).
	//
	// If a request timeout is set, the shorter timeout applies.
	//
	// By default request write timeout is unlimited.
	WriteTimeout time.Duration

	// Maximum response body size.
	//
	// The client returns ErrBodyTooLarge if this limit is greater than 0
	// and response body is greater than the limit.
	//
	// By default response body size is unlimited.
	//
	// A value less than or equal to zero disables the limit. In this mode,
	// buffered responses may consume unbounded memory, including when a peer
	// sends a very large Content-Length or chunk size. Set a positive limit
	// when requesting untrusted servers.
	//
	// If response streaming is enabled for Do methods through StreamResponseBody
	// or Response.StreamBody, MaxResponseBodySize is ignored and the response
	// body isn't fully buffered before Do returns. The caller must limit reads
	// from BodyStream itself. The limit still applies to a response that
	// Response.StreamBodyIf keeps buffered. Get and Post methods always enforce
	// this limit.
	MaxResponseBodySize int

	// Maximum duration for waiting for a free connection.
	//
	// By default will not waiting, return ErrNoFreeConns immediately.
	MaxConnWaitTimeout time.Duration

	// Connection pool strategy. Can be either LIFO or FIFO (default).
	ConnPoolStrategy ConnPoolStrategyType

	mLock sync.RWMutex

	// NoDefaultUserAgentHeader when set to true, causes the default
	// User-Agent header to be excluded from the Request.
	NoDefaultUserAgentHeader bool

	// Attempt to connect to both ipv4 and ipv6 addresses if set to true.
	//
	// This option is used only if default TCP dialer is used,
	// i.e. if Dial is blank.
	//
	// By default client connects only to ipv4 addresses,
	// since unfortunately ipv6 remains broken in many networks worldwide :)
	DialDualStack bool

	// Header names are passed as-is without normalization
	// if this option is set.
	//
	// Disabled header names' normalization may be useful only for proxying
	// responses to other clients expecting case-sensitive
	// header names. See https://github.com/valyala/fasthttp/issues/57
	// for details.
	//
	// By default request and response header names are normalized, i.e.
	// The first letter and the first letters following dashes
	// are uppercased, while all the other letters are lowercased.
	// Examples:
	//
	//     * HOST -> Host
	//     * content-type -> Content-Type
	//     * cONTENT-lenGTH -> Content-Length
	DisableHeaderNamesNormalizing bool

	// Path values are sent as-is without normalization.
	//
	// Disabled path normalization may be useful for proxying incoming requests
	// to servers that are expecting paths to be forwarded as-is.
	//
	// By default path values are normalized, i.e.
	// extra slashes are removed, special characters are encoded.
	DisablePathNormalizing bool

	// StreamResponseBody enables response body streaming for Do methods.
	// Response bodies aren't fully buffered before Do returns. The caller must
	// read [Response.BodyStream] and close it with [Response.CloseBodyStream] or
	// [ReadCloserWithError.CloseWithError]. Body read errors occur after Do
	// returns and aren't handled by retry callbacks. ReadTimeout and request
	// deadlines remain active while reading the stream.
	//
	// See the [Response.BodyStream] example for retaining only a bounded prefix
	// of a response body.
	//
	// Set [Response.StreamBodyIf] to stream only some responses. The others
	// are fully read before Do returns and have no body stream.
	//
	// Get and Post methods still read the full response body before returning.
	// If Do is called with a nil Response, the client drains only small,
	// known-length bodies for connection reuse and closes other body streams.
	StreamResponseBody bool
}

// Get returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
func (c *Client) Get(dst []byte, url string) (statusCode int, body []byte, err error) {
	return clientGetURL(dst, url, c)
}

// GetTimeout returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// ErrTimeout error is returned if url contents couldn't be fetched
// during the given timeout.
func (c *Client) GetTimeout(dst []byte, url string, timeout time.Duration) (statusCode int, body []byte, err error) {
	return clientGetURLTimeout(dst, url, timeout, c)
}

// GetDeadline returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// ErrTimeout error is returned if url contents couldn't be fetched
// until the given deadline.
func (c *Client) GetDeadline(dst []byte, url string, deadline time.Time) (statusCode int, body []byte, err error) {
	return clientGetURLDeadline(dst, url, deadline, c)
}

// Post sends POST request to the given url with the given POST arguments.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// Empty POST body is sent if postArgs is nil.
func (c *Client) Post(dst []byte, url string, postArgs *Args) (statusCode int, body []byte, err error) {
	return clientPostURL(dst, url, postArgs, c)
}

// DoTimeout performs the given request and waits for response during
// the given timeout duration.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned during
// the given timeout.
// Immediately returns ErrTimeout if timeout value is negative.
//
// ErrNoFreeConns is returned if all Client.MaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *Client) DoTimeout(req *Request, resp *Response, timeout time.Duration) error {
	if timeout <= 0 {
		return ErrTimeout
	}
	// The timeout is for this call only, a later Do must not reuse it.
	requestTimeout := req.timeout
	req.timeout = timeout
	err := c.Do(req, resp)
	req.timeout = requestTimeout
	return err
}

// DoDeadline performs the given request and waits for response until
// the given deadline.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned until
// the given deadline.
// Immediately returns ErrTimeout if the deadline has already been reached.
//
// ErrNoFreeConns is returned if all Client.MaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *Client) DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	return c.DoTimeout(req, resp, time.Until(deadline))
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return context.DeadlineExceeded
	}
	return nil
}

// DoContext performs the given http request and fills the given http response,
// respecting context cancellation and deadlines.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// If ctx is already done, ctx.Err() is returned immediately.
// If ctx is cancelled or expires during dial, reading, or writing, the
// operation is aborted and ctx.Err() is returned.
//
// Context cancellation during dialing requires DialContext (which the default
// dialer implements). Legacy Dial and DialTimeout callbacks do not accept a context
// and cannot be interrupted; DoContext will wait for a blocked legacy dial callback
// to return before returning ctx.Err(). Callers requiring cancellation during dial
// should configure DialContext. Custom Transport implementations must also cooperate
// to support context cancellation.
//
// For streamed request bodies (such as those provided via Request.SetBodyStream),
// context cancellation closes the underlying network connection. However, if the
// client is blocked waiting for the upload stream's reader to produce bytes (e.g.
// reading from an unclosed io.Pipe), closing the connection does not unblock the
// reader. The caller is responsible for unblocking or closing the upload source
// (for example by closing the pipe writer), after which DoContext returns ctx.Err()
// and frees the connection slot.
//
// Closing a TLS connection on cancellation may also block while sending the
// close_notify alert if the peer is not reading, which can delay DoContext
// returning ctx.Err().
//
// ErrNoFreeConns is returned if all Client.MaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *Client) DoContext(ctx context.Context, req *Request, resp *Response) error {
	if ctx == nil {
		return errors.New("fasthttp: nil context")
	}
	if err := contextErr(ctx); err != nil {
		return err
	}

	hc, err := c.getHostClient(req)
	if err != nil {
		return err
	}

	defer atomic.AddInt32(&hc.pendingClientRequests, -1)
	return hc.DoContext(ctx, req, resp)
}

// DoRedirects performs the given http request and fills the given http response,
// following up to maxRedirectsCount redirects. When the redirect count exceeds
// maxRedirectsCount, ErrTooManyRedirects is returned. A redirect error closes
// the body stream of the redirect response.
//
// Authorization, Cookie and other sensitive request headers are removed
// before following a redirect from https to http, even when the target is
// the same host or a subdomain.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// Response is ignored if resp is nil.
//
// ErrNoFreeConns is returned if all DefaultMaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *Client) DoRedirects(req *Request, resp *Response, maxRedirectsCount int) error {
	return doRedirects(req, resp, maxRedirectsCount, c, c.DisablePathNormalizing)
}

// Do performs the given http request and fills the given http response.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// Response is ignored if resp is nil.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// ErrNoFreeConns is returned if all Client.MaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *Client) Do(req *Request, resp *Response) error {
	hc, err := c.getHostClient(req)
	if err != nil {
		return err
	}

	defer atomic.AddInt32(&hc.pendingClientRequests, -1)
	return hc.Do(req, resp)
}

func (c *Client) getHostClient(req *Request) (*HostClient, error) {
	if err := req.parseURI(); err != nil {
		return nil, err
	}
	uri := &req.uri

	host := uri.Host()

	if bytes.ContainsRune(host, ',') {
		return nil, fmt.Errorf("invalid host %q: use a host client for multiple hosts", host)
	}

	isTLS := false
	if uri.isHTTPS() {
		isTLS = true
	} else if !uri.isHTTP() {
		return nil, fmt.Errorf("unsupported protocol %q. http and https are supported", uri.Scheme())
	}

	return c.hostClient(host, isTLS)
}

// hostClient returns the HostClient for host and increments its
// pendingClientRequests while holding c.mLock so mCleaner cannot evict it
// before Client.Do begins. Callers must decrement pendingClientRequests once
// the request completes.
func (c *Client) hostClient(host []byte, isTLS bool) (*HostClient, error) {
	mp := &c.m
	if isTLS {
		mp = &c.ms
	}

	c.mLock.RLock()
	hc, exist := (*mp)[string(host)]
	if exist {
		atomic.AddInt32(&hc.pendingClientRequests, 1)
	}
	c.mLock.RUnlock()
	if exist {
		return hc, nil
	}
	c.mLock.Lock()
	defer c.mLock.Unlock()
	// The map is made here rather than through a sync.Once, whose state
	// every request would read from a cache line that mLock keeps changing.
	if *mp == nil {
		*mp = make(map[string]*HostClient)
	}
	m := *mp
	hc, exist = m[string(host)]
	if exist {
		atomic.AddInt32(&hc.pendingClientRequests, 1)
		return hc, nil
	}
	hc = &HostClient{
		Addr:                          AddMissingPort(string(host), isTLS),
		Transport:                     c.Transport,
		Name:                          c.Name,
		NoDefaultUserAgentHeader:      c.NoDefaultUserAgentHeader,
		Dial:                          c.Dial,
		DialTimeout:                   c.DialTimeout,
		DialContext:                   c.DialContext,
		DialDualStack:                 c.DialDualStack,
		IsTLS:                         isTLS,
		TLSConfig:                     c.TLSConfig,
		MaxConns:                      c.MaxConnsPerHost,
		MaxIdleConnDuration:           c.MaxIdleConnDuration,
		MaxConnDuration:               c.MaxConnDuration,
		MaxIdemponentCallAttempts:     c.MaxIdemponentCallAttempts,
		ReadBufferSize:                c.ReadBufferSize,
		WriteBufferSize:               c.WriteBufferSize,
		ReadTimeout:                   c.ReadTimeout,
		WriteTimeout:                  c.WriteTimeout,
		MaxResponseBodySize:           c.MaxResponseBodySize,
		DisableHeaderNamesNormalizing: c.DisableHeaderNamesNormalizing,
		DisablePathNormalizing:        c.DisablePathNormalizing,
		MaxConnWaitTimeout:            c.MaxConnWaitTimeout,
		RetryIf:                       c.RetryIf,
		RetryIfErr:                    c.RetryIfErr,
		RetryIfErrUpstream:            c.RetryIfErrUpstream,
		ConnPoolStrategy:              c.ConnPoolStrategy,
		StreamResponseBody:            c.StreamResponseBody,
	}

	if c.ConfigureClient != nil {
		if err := c.ConfigureClient(hc); err != nil {
			return nil, err
		}
	}

	// Reset keeps the buffer size. If ConfigureClient changed it, use
	// the host's own pool for that direction.
	if sameBufferSize(hc.ReadBufferSize, c.ReadBufferSize, defaultReadBufferSize) {
		hc.clientReaderPool = &c.readerPool
	}
	if sameBufferSize(hc.WriteBufferSize, c.WriteBufferSize, defaultWriteBufferSize) {
		hc.clientWriterPool = &c.writerPool
	}

	hc.pendingClientRequests = 1
	m[string(host)] = hc
	if len(m) == 1 {
		go c.mCleaner(m)
	}
	return hc, nil
}

// CloseIdleConnections closes any connections which were previously
// connected from previous requests but are now sitting idle in a
// "keep-alive" state. It does not interrupt any connections currently
// in use.
func (c *Client) CloseIdleConnections() {
	c.mLock.RLock()
	for _, v := range c.m {
		v.CloseIdleConnections()
	}
	for _, v := range c.ms {
		v.CloseIdleConnections()
	}
	c.mLock.RUnlock()
}

// ConnsCount returns total connection count across all HostClients managed by Client.
func (c *Client) ConnsCount() int {
	c.mLock.RLock()
	defer c.mLock.RUnlock()

	n := 0
	for _, v := range c.m {
		n += v.ConnsCount()
	}
	for _, v := range c.ms {
		n += v.ConnsCount()
	}
	return n
}

// IdleConnsCount returns total idle connection count across all HostClients managed by Client.
func (c *Client) IdleConnsCount() int {
	c.mLock.RLock()
	defer c.mLock.RUnlock()

	n := 0
	for _, v := range c.m {
		n += v.IdleConnsCount()
	}
	for _, v := range c.ms {
		n += v.IdleConnsCount()
	}
	return n
}

func (c *Client) mCleaner(m map[string]*HostClient) {
	mustStop := false

	sleep := c.MaxIdleConnDuration
	if sleep < time.Second {
		sleep = time.Second
	} else if sleep > 10*time.Second {
		sleep = 10 * time.Second
	}

	for {
		time.Sleep(sleep)
		c.mLock.Lock()
		for k, v := range m {
			v.connsLock.Lock()
			if v.connsCount == 0 && atomic.LoadInt32(&v.pendingClientRequests) == 0 {
				delete(m, k)
			}
			v.connsLock.Unlock()
		}
		if len(m) == 0 {
			mustStop = true
		}
		c.mLock.Unlock()

		if mustStop {
			break
		}
	}
}

// DefaultMaxConnsPerHost is the maximum number of concurrent connections
// http client may establish per host by default (i.e. if
// Client.MaxConnsPerHost isn't set).
const DefaultMaxConnsPerHost = 512

// DefaultMaxIdleConnDuration is the default duration before idle keep-alive
// connection is closed.
const DefaultMaxIdleConnDuration = 10 * time.Second

// DefaultMaxIdemponentCallAttempts is the default idempotent calls attempts count.
const DefaultMaxIdemponentCallAttempts = 5

// DialFunc must establish connection to addr.
//
// There is no need in establishing TLS (SSL) connection for https.
// The client automatically converts connection to TLS
// if HostClient.IsTLS is set.
//
// TCP address passed to DialFunc always contains host and port.
// Example TCP addr values:
//
//   - foobar.com:80
//   - foobar.com:443
//   - foobar.com:8080
type DialFunc func(addr string) (net.Conn, error)

// DialFuncWithTimeout must establish connection to addr.
// Unlike DialFunc, it also accepts a timeout.
//
// There is no need in establishing TLS (SSL) connection for https.
// The client automatically converts connection to TLS
// if HostClient.IsTLS is set.
//
// TCP address passed to DialFuncWithTimeout always contains host and port.
// Example TCP addr values:
//
//   - foobar.com:80
//   - foobar.com:443
//   - foobar.com:8080
type DialFuncWithTimeout func(addr string, timeout time.Duration) (net.Conn, error)

// DialFuncWithContext must establish connection to addr using the provided context.
//
// There is no need in establishing TLS (SSL) connection for https.
// The client automatically converts connection to TLS
// if HostClient.IsTLS is set.
//
// TCP address passed to DialFuncWithContext always contains host and port.
// Example TCP addr values:
//
//   - foobar.com:80
//   - foobar.com:443
//   - foobar.com:8080
type DialFuncWithContext func(ctx context.Context, addr string) (net.Conn, error)

// RetryIfFunc defines the signature of the retry if function.
// Request argument passed to RetryIfFunc, if there are any request errors.
type RetryIfFunc func(request *Request) bool

// RetryIfErrFunc decides whether to retry a failed request and whether to reset its timeout.
// The retry loop calls it after a retryable failure while another attempt remains.
// A request carrying a streaming body uses a single attempt. An eligible retry starts
// as soon as this function returns, subject to the request timeout.
//
// attempt indicates which attempt the current retry is due to a failure of.
// The first request counts as the first attempt.
//
// err represents the error encountered while attempting the `attempts`-th request.
//
// resetTimeout indicates whether to reuse the `Request`'s timeout as the timeout interval,
// rather than using the timeout after subtracting the time spent on previous failed requests.
// This return value is meaningful only when you use `Request.SetTimeout`, `DoTimeout`, or `DoDeadline`.
//
// retry indicates whether to retry the current request. If it is false,
// the request function will immediately return with the `err`.
type RetryIfErrFunc func(request *Request, attempts int, err error) (resetTimeout bool, retry bool)

// RetryIfErrUpstreamFunc works just like a RetryIfErrFunc and also provides
// information about which upstream caused the error, if known.
//
// Upstream information is a <host>:<port> format.
type RetryIfErrUpstreamFunc func(request *Request, attempts int, err error, upstream string) (resetTimeout bool, retry bool)

// RoundTripper wraps every request/response.
type RoundTripper interface {
	RoundTrip(hc *HostClient, req *Request, resp *Response) (retry bool, err error)
}

// ConnPoolStrategyType define strategy of connection pool enqueue/dequeue.
type ConnPoolStrategyType int

const (
	FIFO ConnPoolStrategyType = iota
	LIFO
)

// HostClient balances http requests among hosts listed in Addr.
//
// HostClient may be used for balancing load among multiple upstream hosts.
// While multiple addresses passed to HostClient.Addr may be used for balancing
// load among them, it would be better using LBClient instead, since HostClient
// may unevenly balance load among upstream hosts.
//
// It is forbidden copying HostClient instances. Create new instances instead.
//
// It is safe calling HostClient methods from concurrently running goroutines.
type HostClient struct {
	noCopy noCopy

	readerPool sync.Pool
	writerPool sync.Pool

	// Transport defines a transport-like mechanism that wraps every request/response.
	Transport RoundTripper

	// Callback for establishing new connections to hosts.
	//
	// Default DialTimeout is used if not set.
	DialTimeout DialFuncWithTimeout

	// Callback for establishing new connections to hosts with context.
	//
	// If not set, DialTimeout or Dial is used.
	DialContext DialFuncWithContext

	// Callback for establishing new connections to hosts.
	//
	// Note that if Dial is set instead of DialTimeout, Dial will ignore Request timeout.
	// If you want the tcp dial process to account for request timeouts, use DialTimeout instead.
	//
	// If not set, DialTimeout is used.
	Dial DialFunc

	// Optional TLS config.
	TLSConfig *tls.Config

	// RetryIf controls whether a retry should be attempted after an error.
	// By default, it uses the isIdempotent function.
	//
	// Deprecated: Use RetryIfErr instead.
	// This field is only effective when the `RetryIfErr` field is not set.
	RetryIf RetryIfFunc

	// When the client encounters an error during a request, the behavior—whether to retry
	// and whether to reset the request timeout—should be determined
	// based on the return value of this field.
	// This field is only effective within the range of MaxIdemponentCallAttempts.
	RetryIfErr RetryIfErrFunc

	// RetryIfErrUpstream works just like RetryIfErr but also provides information about which upstream causes the error, if known.
	// Upstream information is a <host>:<port> format.
	RetryIfErrUpstream RetryIfErrUpstreamFunc

	tlsConfigMap map[string]*tls.Config

	clientReaderPool *sync.Pool
	clientWriterPool *sync.Pool

	// Comma-separated list of upstream HTTP server host addresses,
	// which are passed to Dial or DialTimeout in a round-robin manner.
	//
	// Each address may contain port if default dialer is used.
	// For example,
	//
	//    - foobar.com:80
	//    - foobar.com:443
	//    - foobar.com:8080
	Addr string

	// Client name. Used in User-Agent request header.
	Name string

	addrs []string

	// Maximum number of connections which may be established to all hosts
	// listed in Addr.
	//
	// You can change this value while the HostClient is being used
	// with HostClient.SetMaxConns(value)
	//
	// DefaultMaxConnsPerHost is used if not set.
	MaxConns int

	// Keep-alive connections are closed after this duration.
	//
	// By default connection duration is unlimited.
	MaxConnDuration time.Duration

	// Idle keep-alive connections are closed after this duration.
	//
	// By default idle connections are closed
	// after DefaultMaxIdleConnDuration.
	MaxIdleConnDuration time.Duration

	// Maximum number of attempts for idempotent calls.
	//
	// A value of 0 or a negative value represents using DefaultMaxIdemponentCallAttempts.
	// For example, a value of 1 means the request will be executed only once,
	// while 2 means the request will be executed at most twice.
	// The RetryIfErr and RetryIf fields can invalidate remaining attempts.
	MaxIdemponentCallAttempts int

	// Per-connection buffer size for responses' reading.
	// This also limits the maximum header size.
	//
	// Default buffer size is used if 0.
	ReadBufferSize int

	// Per-connection buffer size for requests' writing.
	//
	// Default buffer size is used if 0.
	WriteBufferSize int

	// Maximum duration for full response reading (including body).
	// When response streaming is enabled, the deadline remains active while
	// the caller reads Response.BodyStream. When WriteTimeout is unset,
	// ReadTimeout also limits the TLS handshake on a new connection.
	//
	// If a request timeout is set, the shorter timeout applies.
	//
	// By default response read timeout is unlimited.
	ReadTimeout time.Duration

	// Maximum duration for full request writing (including body).
	//
	// If a request timeout is set, the shorter timeout applies.
	//
	// By default request write timeout is unlimited.
	WriteTimeout time.Duration

	// Maximum response body size.
	//
	// The client returns ErrBodyTooLarge if this limit is greater than 0
	// and response body is greater than the limit.
	//
	// By default response body size is unlimited.
	//
	// A value less than or equal to zero disables the limit. In this mode,
	// buffered responses may consume unbounded memory, including when a peer
	// sends a very large Content-Length or chunk size. Set a positive limit
	// when requesting untrusted servers.
	//
	// If response streaming is enabled for Do methods through StreamResponseBody
	// or Response.StreamBody, MaxResponseBodySize is ignored and the response
	// body isn't fully buffered before Do returns. The caller must limit reads
	// from BodyStream itself. The limit still applies to a response that
	// Response.StreamBodyIf keeps buffered. Get and Post methods always enforce
	// this limit.
	MaxResponseBodySize int

	// Maximum duration for waiting for a free connection.
	//
	// By default will not waiting, return ErrNoFreeConns immediately
	MaxConnWaitTimeout time.Duration

	// Connection pool strategy. Can be either LIFO or FIFO (default).
	ConnPoolStrategy ConnPoolStrategyType

	// NoDefaultUserAgentHeader when set to true, causes the default
	// User-Agent header to be excluded from the Request.
	NoDefaultUserAgentHeader bool

	// Attempt to connect to both ipv4 and ipv6 host addresses
	// if set to true.
	//
	// This option is used only if default TCP dialer is used,
	// i.e. if Dial and DialTimeout are blank.
	//
	// By default client connects only to ipv4 addresses,
	// since unfortunately ipv6 remains broken in many networks worldwide :)
	DialDualStack bool

	// Whether to use TLS (aka SSL or HTTPS) for host connections.
	IsTLS bool

	// Header names are passed as-is without normalization
	// if this option is set.
	//
	// Disabled header names' normalization may be useful only for proxying
	// responses to other clients expecting case-sensitive
	// header names. See https://github.com/valyala/fasthttp/issues/57
	// for details.
	//
	// By default request and response header names are normalized, i.e.
	// The first letter and the first letters following dashes
	// are uppercased, while all the other letters are lowercased.
	// Examples:
	//
	//     * HOST -> Host
	//     * content-type -> Content-Type
	//     * cONTENT-lenGTH -> Content-Length
	DisableHeaderNamesNormalizing bool

	// Path values are sent as-is without normalization.
	//
	// Disabled path normalization may be useful for proxying incoming requests
	// to servers that are expecting paths to be forwarded as-is.
	//
	// By default path values are normalized, i.e.
	// extra slashes are removed, special characters are encoded.
	DisablePathNormalizing bool

	// Will not log potentially sensitive content in error logs.
	//
	// This option is useful for servers that handle sensitive data
	// in the request/response.
	//
	// Client logs full errors by default.
	SecureErrorLogMessage bool

	// StreamResponseBody enables response body streaming for Do methods.
	// Response bodies aren't fully buffered before Do returns. The caller must
	// read [Response.BodyStream] and close it with [Response.CloseBodyStream] or
	// [ReadCloserWithError.CloseWithError]. Body read errors occur after Do
	// returns and aren't handled by retry callbacks. ReadTimeout and request
	// deadlines remain active while reading the stream.
	//
	// See the [Response.BodyStream] example for retaining only a bounded prefix
	// of a response body.
	//
	// Set [Response.StreamBodyIf] to stream only some responses. The others
	// are fully read before Do returns and have no body stream.
	//
	// Get and Post methods still read the full response body before returning.
	// If Do is called with a nil Response, the client drains only small,
	// known-length bodies for connection reuse and closes other body streams.
	StreamResponseBody bool

	// The fields below change while requests run, many of them on every
	// request. The padding keeps them off the cache lines of the fields above,
	// which every request reads, so that requests running on other CPUs don't
	// have to fetch those lines again after each change.
	_ cacheLinePad

	connsLock       sync.Mutex
	conns           []*clientConn
	connsWait       *wantConnQueue
	connsCount      int
	connsCleanerRun bool

	addrsLock        sync.Mutex
	tlsConfigMapLock sync.Mutex
	addrIdx          uint32

	lastUseTime     uint32
	pendingRequests int32

	// pendingClientRequests counts the number of requests that a Client is currently running using this HostClient.
	// It will be incremented earlier than pendingRequests and will be used by Client to see if the HostClient is still in use.
	pendingClientRequests int32

	_ cacheLinePad
}

// cacheLinePad keeps the fields on either side of it off each other's cache
// lines. 128 bytes covers the 64-byte lines of most CPUs, the pairs of them
// that Intel CPUs prefetch together, and the 128-byte lines of others.
type cacheLinePad struct{ _ [128]byte }

type clientConn struct {
	c net.Conn

	createdTime time.Time
	lastUseTime time.Time

	// readDeadlineSet and writeDeadlineSet record whether c currently has a
	// deadline, so a request without timeouts can skip clearing one that was
	// never set.
	readDeadlineSet  bool
	writeDeadlineSet bool
	firstRequest     bool
}

// Conn returns the underlying net.Conn associated with the client connection.
func (cc *clientConn) Conn() net.Conn {
	return cc.c
}

// CreatedTime returns time the client was created.
func (cc *clientConn) CreatedTime() time.Time {
	return cc.createdTime
}

// LastUseTime returns time the client was last used.
func (cc *clientConn) LastUseTime() time.Time {
	return cc.lastUseTime
}

var startTimeUnix = time.Now().Unix()

// LastUseTime returns time the client was last used.
func (c *HostClient) LastUseTime() time.Time {
	n := atomic.LoadUint32(&c.lastUseTime)
	return time.Unix(startTimeUnix+int64(n), 0)
}

// Get returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
func (c *HostClient) Get(dst []byte, url string) (statusCode int, body []byte, err error) {
	return clientGetURL(dst, url, c)
}

// GetTimeout returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// ErrTimeout error is returned if url contents couldn't be fetched
// during the given timeout.
func (c *HostClient) GetTimeout(dst []byte, url string, timeout time.Duration) (statusCode int, body []byte, err error) {
	return clientGetURLTimeout(dst, url, timeout, c)
}

// GetDeadline returns the status code and body of url.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// ErrTimeout error is returned if url contents couldn't be fetched
// until the given deadline.
func (c *HostClient) GetDeadline(dst []byte, url string, deadline time.Time) (statusCode int, body []byte, err error) {
	return clientGetURLDeadline(dst, url, deadline, c)
}

// Post sends POST request to the given url with the given POST arguments.
//
// The contents of dst will be replaced by the body and returned, if the dst
// is too small a new slice will be allocated.
//
// The function follows redirects. Use Do* for manually handling redirects.
//
// Empty POST body is sent if postArgs is nil.
func (c *HostClient) Post(dst []byte, url string, postArgs *Args) (statusCode int, body []byte, err error) {
	return clientPostURL(dst, url, postArgs, c)
}

type clientDoer interface {
	Do(req *Request, resp *Response) error
}

func clientGetURL(dst []byte, url string, c clientDoer) (statusCode int, body []byte, err error) {
	req := AcquireRequest()

	statusCode, body, err = doRequestFollowRedirectsBuffer(req, dst, url, c, time.Time{})

	ReleaseRequest(req)
	return statusCode, body, err
}

func clientGetURLTimeout(dst []byte, url string, timeout time.Duration, c clientDoer) (statusCode int, body []byte, err error) {
	deadline := time.Now().Add(timeout)
	return clientGetURLDeadline(dst, url, deadline, c)
}

type clientURLResponse struct {
	err        error
	body       []byte
	statusCode int
}

func clientGetURLDeadline(dst []byte, url string, deadline time.Time, c clientDoer) (statusCode int, body []byte, err error) {
	timeout := time.Until(deadline)
	if timeout <= 0 {
		return 0, dst, ErrTimeout
	}

	var ch chan clientURLResponse
	chv := clientURLResponseChPool.Get()
	if chv == nil {
		chv = make(chan clientURLResponse, 1)
	}
	ch = chv.(chan clientURLResponse) //nolint:forcetypeassert

	// A custom dialer or transport may ignore the timeout. Keep the worker
	// independent of dst once the caller has returned.
	var mu sync.Mutex
	var timedout, responded bool

	go func() {
		req := AcquireRequest()

		statusCodeCopy, bodyCopy, errCopy := doRequestFollowRedirectsBuffer(req, nil, url, c, deadline)
		mu.Lock()
		if !timedout {
			// The transport gets the same deadline, so it may report its own
			// timeout (dial, TLS handshake, ...) before the caller's timer
			// fires. Report expiry of the caller's deadline consistently.
			if errCopy != nil && !time.Now().Before(deadline) {
				statusCodeCopy, bodyCopy, errCopy = 0, dst, ErrTimeout
			} else {
				bodyCopy = append(dst[:0], bodyCopy...)
			}
			ch <- clientURLResponse{
				statusCode: statusCodeCopy,
				body:       bodyCopy,
				err:        errCopy,
			}
			responded = true
		}
		mu.Unlock()

		ReleaseRequest(req)
	}()

	tc := AcquireTimer(timeout)
	select {
	case resp := <-ch:
		statusCode = resp.statusCode
		body = resp.body
		err = resp.err
	case <-tc.C:
		mu.Lock()
		if responded {
			resp := <-ch
			statusCode = resp.statusCode
			body = resp.body
			err = resp.err
		} else {
			timedout = true
			err = ErrTimeout
			body = dst
		}
		mu.Unlock()
	}
	ReleaseTimer(tc)

	clientURLResponseChPool.Put(chv)

	return statusCode, body, err
}

var clientURLResponseChPool sync.Pool

func clientPostURL(dst []byte, url string, postArgs *Args, c clientDoer) (statusCode int, body []byte, err error) {
	req := AcquireRequest()
	defer ReleaseRequest(req)

	req.Header.SetMethod(MethodPost)
	req.Header.SetContentTypeBytes(strPostArgsContentType)
	if postArgs != nil {
		if _, err := postArgs.WriteTo(req.BodyWriter()); err != nil {
			return 0, nil, err
		}
	}

	statusCode, body, err = doRequestFollowRedirectsBuffer(req, dst, url, c, time.Time{})

	return statusCode, body, err
}

var (
	// ErrMissingLocation is returned by clients when the Location header is missing on
	// an HTTP response with a redirect status code.
	ErrMissingLocation = errors.New("fasthttp: missing location header for http redirect")
	// ErrTooManyRedirects is returned by clients when the number of redirects followed
	// exceed the max count.
	ErrTooManyRedirects = errors.New("fasthttp: too many redirects detected when doing the request")
	// ErrRedirectBodyStream is returned by clients when a redirect that keeps the request
	// body is received for a request whose body is a stream. The hop that produced the
	// redirect consumed the stream, so the body cannot be sent again.
	ErrRedirectBodyStream = errors.New("fasthttp: cannot follow a body-preserving redirect for a request with a body stream")

	// ErrHostClientRedirectToDifferentScheme is returned when a HostClient follows a redirect to a different protocol.
	ErrHostClientRedirectToDifferentScheme = errors.New("fasthttp: hostclient can't follow redirects to a different protocol," +
		" please use client instead")
)

// DefaultMaxRedirectsCount is the number of redirects that Get, GetTimeout,
// GetDeadline and Post follow, on a Client, a HostClient and as package
// functions, before they return ErrTooManyRedirects.
//
// DoRedirects follows as many redirects as its caller asks for, and none
// when that is zero or less.
const DefaultMaxRedirectsCount = 16

// Only drain response streams that are known to be small. Reading an unknown
// length stream can block forever (for example, on an event stream), while
// closing a large stream avoids transferring a body the caller discarded.
const maxResponseBodyDrainSize = 8 * 1024

func closeOrDrainResponseBody(resp *Response, maxDrainSize int) error {
	if !resp.IsBodyStream() {
		return nil
	}

	contentLength := resp.Header.ContentLength()
	if contentLength < 0 || contentLength > maxDrainSize {
		return resp.CloseBodyStream()
	}
	return resp.BodyWriteTo(io.Discard)
}

func responseBodyDrainSize(maxBodySize int) int {
	if maxBodySize > 0 && maxBodySize < maxResponseBodyDrainSize {
		return maxBodySize
	}
	return maxResponseBodyDrainSize
}

// A non-zero deadline limits each request in the redirect chain to the time
// remaining before it.
func doRequestFollowRedirectsBuffer(
	req *Request, dst []byte, url string, c clientDoer, deadline time.Time,
) (statusCode int, body []byte, err error) {
	req.SetRequestURI(url)
	resp := AcquireResponse()
	bodyBuf := resp.bodyBuffer()
	resp.KeepBodyBuffer = true
	resp.preserveBodyBuffer = true
	oldBody := bodyBuf.B
	bodyBuf.B = dst
	forceResponseBodyBuffering := req.forceResponseBodyBuffering
	req.forceResponseBodyBuffering = true

	statusCode, _, err = doRequestFollowRedirects(req, resp, url, DefaultMaxRedirectsCount, c, deadline)
	req.forceResponseBodyBuffering = forceResponseBodyBuffering

	body = bodyBuf.B
	bodyBuf.B = oldBody
	resp.preserveBodyBuffer = false
	resp.KeepBodyBuffer = false
	ReleaseResponse(resp)

	return statusCode, body, err
}

func doRedirects(req *Request, resp *Response, maxRedirectsCount int, c clientDoer, disablePathNormalizing bool) error {
	if err := req.parseURI(); err != nil {
		return err
	}
	if disablePathNormalizing {
		req.uri.DisablePathNormalizing = true
	}
	_, _, err := doRequestFollowRedirects(req, resp, req.uri.String(), maxRedirectsCount, c, time.Time{})
	return err
}

func doRequestFollowRedirects(
	req *Request, resp *Response, url string, maxRedirectsCount int, c clientDoer, deadline time.Time,
) (statusCode int, body []byte, err error) {
	if resp == nil {
		resp = AcquireResponse()
		defer ReleaseResponse(resp)
	}

	redirectsCount := 0
	var initialHost []byte
	// Writing the request consumes a body stream, so remember it here: by the
	// time a redirect arrives req.IsBodyStream() is already false.
	hasBodyStream := req.IsBodyStream()

	for {
		if err := req.parseURI(); err != nil {
			return 0, nil, err
		}

		if !deadline.IsZero() {
			// Give each request only the time left for the whole chain.
			if req.timeout = time.Until(deadline); req.timeout <= 0 {
				return statusCode, body, ErrTimeout
			}
		}
		// Read the scheme this hop goes out with now: a transport gets the
		// same Request and may change its URI during Do.
		wasHTTPS := req.uri.isHTTPS()
		if err = c.Do(req, resp); err != nil {
			return statusCode, body, err
		}
		statusCode = resp.Header.StatusCode()
		if !StatusCodeIsRedirect(statusCode) {
			return statusCode, body, err
		}

		redirectsCount++
		if redirectsCount > maxRedirectsCount {
			err = ErrTooManyRedirects
			break
		}
		location := resp.Header.peek(strLocation)
		if len(location) == 0 {
			err = ErrMissingLocation
			break
		}
		if HasNonHTTPSchemeWithoutAuthority(location) {
			// There is nothing to fetch for mailto:, tel: or an app callback
			// such as com.example.app:/cb, so return the redirect response
			// as is and leave the location to the caller.
			return statusCode, body, err
		}
		redirectURI := AcquireURI()
		var requestURI []byte
		if !req.Header.IsConnect() && (req.DisableRedirectPathNormalizing || req.uri.DisablePathNormalizing) {
			// RequestURI may have discarded the parsed authority in a transport.
			// Keep the preceding URL's authority and use the path actually sent.
			requestURI = req.Header.RequestURI()
			if req.parsedURI {
				requestURI = req.requestURIFromURI()
			}
		}
		if redirectsCount == 1 {
			// Only a redirect needs the initial host, and unescaping its
			// zone allocates, so get it here, before url is replaced.
			initialHost = hostnameFromURLString(url)
		}
		url, err = getRedirectURL(url, requestURI, location, req.DisableRedirectPathNormalizing, redirectURI)
		if err != nil {
			// A location that can't be parsed leaves an empty uri behind, and
			// following that would send the next request without a host.
			ReleaseURI(redirectURI)
			break
		}
		// A relative location keeps the userinfo of the current URI, while
		// an absolute one only has its own, as with url.URL.ResolveReference.
		newAuthority := hasAuthority(location)
		if !newAuthority {
			redirectURI.SetUsernameBytes(req.uri.username)
			redirectURI.SetPasswordBytes(req.uri.password)
		}

		// A 303, or a POST rewritten to GET on 301/302, retrieves the target
		// without the original body (RFC 9110 section 15.4).
		dropBody := statusCode == StatusSeeOther ||
			((statusCode == StatusMovedPermanently || statusCode == StatusFound) && req.Header.IsPost())
		if !dropBody && hasBodyStream {
			// The previous hop consumed the stream this redirect would replay.
			ReleaseURI(redirectURI)
			err = ErrRedirectBodyStream
			break
		}
		// Check before the rewrite so the caller gets its request back unchanged.
		if hc, ok := c.(*HostClient); ok && hc.IsTLS != redirectURI.isHTTPS() {
			ReleaseURI(redirectURI)
			err = ErrHostClientRedirectToDifferentScheme
			break
		}
		if dropBody {
			if !req.Header.IsGet() && !req.Header.IsHead() {
				req.Header.SetMethod(MethodGet)
			}
			req.Header.dropRedirectBodyHeaders()
			req.ResetBody()
			// The body is gone for the rest of the chain, so later
			// body-preserving redirects have nothing left to replay.
			hasBodyStream = false
		}

		if err = closeOrDrainResponseBody(resp, maxResponseBodyDrainSize); err != nil {
			ReleaseURI(redirectURI)
			return statusCode, body, err
		}

		stripSensitiveHeadersOnRedirect(req, initialHost, wasHTTPS, redirectURI)

		// A custom Host header is for the authority it was set for, so keep it
		// only if the location doesn't name one.
		if req.UseHostHeader && newAuthority {
			req.Header.SetHostBytes(redirectURI.Host())
		}

		// Set the URI here and not at the top of the loop: DoRedirects
		// passes req.URI().String() as url, which leaves out the userinfo,
		// so the first request has to go out with the URI the caller set.
		req.SetRequestURI(url)
		if len(redirectURI.username) > 0 {
			uri := req.URI()
			uri.SetUsernameBytes(redirectURI.username)
			uri.SetPasswordBytes(redirectURI.password)
		}
		ReleaseURI(redirectURI)
	}

	// Discard the failed redirect without waiting for more body bytes.
	_ = resp.CloseBodyStream()
	return statusCode, body, err
}

// HasNonHTTPSchemeWithoutAuthority reports whether location, the value of a
// Location header, has a scheme other than http or https and no authority, e.g.
// mailto:user@example.com or com.example.app:/callback.
//
// There is nothing to fetch at such a location, and URI can't hold it: Update
// and UpdateBytes would resolve it as a relative path. Client and HostClient
// return the redirect response as it is instead of following it, and so
// should code that follows redirects itself, before it resolves location
// against the uri it requested.
//
// A location with an authority, such as ftp://example.com/, has a scheme other
// than http or https too, but URI can hold it, so the result is false for it.
func HasNonHTTPSchemeWithoutAuthority(location []byte) bool {
	if !hasSchemeWithoutAuthority(b2s(location)) {
		return false
	}
	scheme := location[:bytes.IndexByte(location, ':')]
	return !bytes.EqualFold(scheme, strHTTP) && !bytes.EqualFold(scheme, strHTTPS)
}

// hasAuthority reports whether location replaces the authority of the URI
// it is resolved against, the same way URI.UpdateBytes decides it.
func hasAuthority(location []byte) bool {
	n := bytes.Index(location, strSlashSlash)
	return n >= 0 && isAuthorityDelimiter(location, n)
}

func getRedirectURL(baseURL string, requestURI, location []byte, disablePathNormalizing bool, dst *URI) (string, error) {
	dst.Update(baseURL)
	// A request target is a path and query, not a URI reference: a leading
	// double slash must not replace the authority, nor clear the fragment.
	if len(requestURI) > 0 {
		// A forward proxy uses absolute-form; only its path and query belong here.
		if requestURI[0] != '/' && bytes.Contains(requestURI, strColonSlashSlash) {
			_, _, requestURI = splitHostURI(nil, requestURI)
		}
		path, query, hasQuery := bytes.Cut(requestURI, []byte("?"))
		dst.SetPathBytes(path)
		dst.SetQueryStringBytes(query)
		dst.forceQuery = hasQuery && len(query) == 0
	}
	dst.DisablePathNormalizing = disablePathNormalizing
	if err := dst.UpdateBytesErr(location); err != nil {
		return "", err
	}
	return dst.String(), nil
}

// Redirect handling reuses the original Request, so sensitive request
// headers must be cleared before following redirects to untrusted targets.
func stripSensitiveHeadersOnRedirect(req *Request, initialHost []byte, wasHTTPS bool, redirectURI *URI) {
	if !shouldStripSensitiveHeadersOnRedirect(initialHost, wasHTTPS, redirectURI) {
		return
	}

	h := &req.Header
	h.cookies = h.cookies[:0]
	h.h = stripSensitiveFields(h.h)
	h.trailerH = stripSensitiveFields(h.trailerH)
}

func stripSensitiveFields(fields []argsKV) []argsKV {
	n := 0
	for i := range fields {
		key := fields[i].key
		if caseInsensitiveCompare(key, strAuthorization) || caseInsensitiveCompare(key, strCookie) ||
			caseInsensitiveCompare(key, []byte(HeaderCookie2)) || caseInsensitiveCompare(key, strProxyAuthenticate) ||
			caseInsensitiveCompare(key, strProxyAuthorization) || caseInsensitiveCompare(key, strWWWAuthenticate) {
			continue
		}
		if i != n {
			fields[n], fields[i] = fields[i], fields[n]
		}
		n++
	}
	return fields[:n]
}

// shouldStripSensitiveHeadersOnRedirect defines the trust boundary for
// caller-supplied credentials during redirect handling.
//
// net/http forwards sensitive headers only to trusted redirect targets and
// documents that policy in the Client redirect handling:
// https://github.com/golang/go/blob/go1.24.1/src/net/http/client.go#L41-L49
// https://github.com/golang/go/blob/go1.24.1/src/net/http/client.go#L1005-L1021
//
// Match that behavior here by anchoring the trust decision to the initial
// request host, ignoring ports, and allowing exact-host or subdomain
// redirects to keep caller-supplied credentials.
//
// Unlike net/http, a redirect from https to http always strips them, even
// on the same host, so the headers already on the reused request are not
// sent again in cleartext after the caller sent them over TLS. curl by
// default and the Fetch standard also treat a scheme change as untrusted,
// each for its own headers: curl for explicitly set Authorization and
// Cookie headers, Fetch for Authorization.
// https://curl.se/libcurl/c/CURLOPT_UNRESTRICTED_AUTH.html
// https://fetch.spec.whatwg.org/#http-redirect-fetch
//
// wasHTTPS is the scheme of the request that got the redirect, read before
// it was sent.
func shouldStripSensitiveHeadersOnRedirect(initialHost []byte, wasHTTPS bool, redirectURI *URI) bool {
	return isHTTPSDowngrade(wasHTTPS, redirectURI) ||
		!isDomainOrSubdomainBytes(hostnameFromHostPortBytes(redirectURI.Host()), initialHost)
}

// isHTTPSDowngrade reports whether a redirect goes from https to http.
// Client.Do and a TLS HostClient refuse any other scheme, so nothing is
// sent there.
func isHTTPSDowngrade(wasHTTPS bool, redirectURI *URI) bool {
	return wasHTTPS && redirectURI.isHTTP()
}

func hostnameFromURLString(url string) []byte {
	_, host, _ := splitHostURI(nil, s2b(url))
	if n := bytes.LastIndexByte(host, '@'); n >= 0 {
		host = host[n+1:]
	}
	// Unescape the host as Parse does, so that the zone of an IPv6 literal,
	// written as "%25en0", matches the "%en0" in the redirect URI's Host().
	// parseHost unescapes in place, so it gets a copy of the url's bytes.
	if bytes.IndexByte(host, '%') >= 0 {
		if h, err := parseHost(append([]byte(nil), host...)); err == nil {
			host = h
		}
	}
	return hostnameFromHostPortBytes(host)
}

func hostnameFromHostPortBytes(hostPort []byte) []byte {
	host, _ := splitHostPortBytes(hostPort)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		return host[1 : len(host)-1]
	}
	return host
}

func isDomainOrSubdomainBytes(sub, parent []byte) bool {
	if bytes.EqualFold(sub, parent) {
		return true
	}
	if len(sub) <= len(parent) || bytes.IndexByte(sub, ':') >= 0 || bytes.IndexByte(sub, '%') >= 0 {
		return false
	}
	if !bytes.EqualFold(sub[len(sub)-len(parent):], parent) {
		return false
	}
	return sub[len(sub)-len(parent)-1] == '.'
}

func splitHostPortBytes(hostPort []byte) ([]byte, []byte) {
	if len(hostPort) == 0 {
		return hostPort, nil
	}

	if hostPort[0] == '[' {
		n := bytes.LastIndexByte(hostPort, ']')
		if n >= 0 && n+1 < len(hostPort) && hostPort[n+1] == ':' {
			return hostPort[:n+1], hostPort[n+2:]
		}
		return hostPort, nil
	}

	n := bytes.LastIndexByte(hostPort, ':')
	if n < 0 || bytes.IndexByte(hostPort[:n], ':') >= 0 {
		return hostPort, nil
	}
	return hostPort[:n], hostPort[n+1:]
}

// StatusCodeIsRedirect returns true if the status code indicates a redirect.
func StatusCodeIsRedirect(statusCode int) bool {
	return statusCode == StatusMovedPermanently ||
		statusCode == StatusFound ||
		statusCode == StatusSeeOther ||
		statusCode == StatusTemporaryRedirect ||
		statusCode == StatusPermanentRedirect
}

var (
	requestPool  sync.Pool
	responsePool sync.Pool
)

// AcquireRequest returns an empty Request instance from request pool.
//
// The returned Request instance may be passed to ReleaseRequest when it is
// no longer needed. This allows Request recycling, reduces GC pressure
// and usually improves performance.
func AcquireRequest() *Request {
	v := requestPool.Get()
	if v == nil {
		return &Request{}
	}
	return v.(*Request) //nolint:forcetypeassert
}

// ReleaseRequest returns req acquired via AcquireRequest to request pool.
//
// It is forbidden accessing req and/or its' members after returning
// it to request pool.
func ReleaseRequest(req *Request) {
	req.KeepBodyBuffer = false
	req.keepBodyBuffer = false
	req.Reset()
	requestPool.Put(req)
}

// AcquireResponse returns an empty Response instance from response pool.
//
// The returned Response instance may be passed to ReleaseResponse when it is
// no longer needed. This allows Response recycling, reduces GC pressure
// and usually improves performance.
func AcquireResponse() *Response {
	v := responsePool.Get()
	if v == nil {
		return &Response{}
	}
	return v.(*Response) //nolint:forcetypeassert
}

// ReleaseResponse return resp acquired via AcquireResponse to response pool.
//
// It is forbidden accessing resp and/or its' members after returning
// it to response pool.
func ReleaseResponse(resp *Response) {
	resp.KeepBodyBuffer = false
	resp.keepBodyBuffer = false
	resp.Reset()
	responsePool.Put(resp)
}

// DoTimeout performs the given request and waits for response during
// the given timeout duration.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned during
// the given timeout.
// Immediately returns ErrTimeout if timeout value is negative.
//
// ErrNoFreeConns is returned if all HostClient.MaxConns connections
// to the host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *HostClient) DoTimeout(req *Request, resp *Response, timeout time.Duration) error {
	if timeout <= 0 {
		return ErrTimeout
	}
	// The timeout is for this call only, a later Do must not reuse it.
	requestTimeout := req.timeout
	req.timeout = timeout
	err := c.Do(req, resp)
	req.timeout = requestTimeout
	return err
}

// DoDeadline performs the given request and waits for response until
// the given deadline.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned until
// the given deadline.
// Immediately returns ErrTimeout if the deadline has already been reached.
//
// ErrNoFreeConns is returned if all HostClient.MaxConns connections
// to the host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *HostClient) DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	return c.DoTimeout(req, resp, time.Until(deadline))
}

// DoContext performs the given http request and sets the corresponding response,
// respecting context cancellation and deadlines.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// If ctx is already done, ctx.Err() is returned immediately.
// If ctx is cancelled or expires during dial, reading, or writing, the
// operation is aborted and ctx.Err() is returned.
//
// Context cancellation during dialing requires DialContext (which the default
// dialer implements). Legacy Dial and DialTimeout callbacks do not accept a context
// and cannot be interrupted; DoContext will wait for a blocked legacy dial callback
// to return before returning ctx.Err(). Callers requiring cancellation during dial
// should configure DialContext. Custom Transport implementations must also cooperate
// to support context cancellation.
//
// For streamed request bodies (such as those provided via Request.SetBodyStream),
// context cancellation closes the underlying network connection. However, if the
// client is blocked waiting for the upload stream's reader to produce bytes (e.g.
// reading from an unclosed io.Pipe), closing the connection does not unblock the
// reader. The caller is responsible for unblocking or closing the upload source
// (for example by closing the pipe writer), after which DoContext returns ctx.Err()
// and frees the connection slot.
//
// Closing a TLS connection on cancellation may also block while sending the
// close_notify alert if the peer is not reading, which can delay DoContext
// returning ctx.Err().
//
// ErrNoFreeConns is returned if all HostClient.MaxConns connections
// to the host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
//
//nolint:contextcheck
func (c *HostClient) DoContext(ctx context.Context, req *Request, resp *Response) error {
	if ctx == nil {
		return errors.New("fasthttp: nil context")
	}
	if err := contextErr(ctx); err != nil {
		return err
	}

	oldCtx := req.ctx
	oldTimeout := req.timeout
	req.ctx = ctx
	defer func() {
		req.ctx = oldCtx
		req.timeout = oldTimeout
	}()

	if deadline, ok := ctx.Deadline(); ok {
		timeout := time.Until(deadline)
		if timeout <= 0 {
			return context.DeadlineExceeded
		}
		if req.timeout <= 0 || timeout < req.timeout {
			req.timeout = timeout
		}
	}

	return c.Do(req, resp)
}

// DoRedirects performs the given http request and fills the given http response,
// following up to maxRedirectsCount redirects. When the redirect count exceeds
// maxRedirectsCount, ErrTooManyRedirects is returned. A redirect error closes
// the body stream of the redirect response.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// Client determines the server to be requested in the following order:
//
//   - from RequestURI if it contains full url with scheme and host;
//   - from Host header otherwise.
//
// Response is ignored if resp is nil.
//
// ErrNoFreeConns is returned if all DefaultMaxConnsPerHost connections
// to the requested host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *HostClient) DoRedirects(req *Request, resp *Response, maxRedirectsCount int) error {
	return doRedirects(req, resp, maxRedirectsCount, c, c.DisablePathNormalizing)
}

// Do performs the given http request and sets the corresponding response.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// ErrNoFreeConns is returned if all HostClient.MaxConns connections
// to the host are busy.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *HostClient) Do(req *Request, resp *Response) error {
	var (
		err          error
		retry        bool
		resetTimeout bool
	)
	maxAttempts := c.MaxIdemponentCallAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxIdemponentCallAttempts
	}
	attempts := 0
	hasBodyStream := req.IsBodyStream()

	// If a request has a timeout we store the timeout
	// and calculate a deadline so we can keep updating the
	// timeout on each retry.
	origTimeout := req.timeout
	deadline := time.Time{}
	timeout := origTimeout
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	var ctxDeadline time.Time
	if req.ctx != nil {
		var ok bool
		ctxDeadline, ok = req.ctx.Deadline()
		if ok && (deadline.IsZero() || ctxDeadline.Before(deadline)) {
			deadline = ctxDeadline
			timeout = time.Until(deadline)
			if timeout <= 0 {
				if ctxErr := contextErr(req.ctx); ctxErr != nil {
					return ctxErr
				}
				return ErrTimeout
			}
		}
	}
	retryFunc := c.RetryIf
	if retryFunc == nil {
		retryFunc = isIdempotent
	}

	atomic.AddInt32(&c.pendingRequests, 1)
	for {
		if req.ctx != nil {
			if ctxErr := contextErr(req.ctx); ctxErr != nil {
				err = ctxErr
				break
			}
		}

		// If the timeout or deadline was set, we need to update
		// the one set on the request to reflect the remaining time.
		if timeout > 0 {
			remaining := time.Until(deadline)
			req.timeout = remaining
			if remaining <= 0 {
				err = ErrTimeout
				if req.ctx != nil {
					if ctxErr := contextErr(req.ctx); ctxErr != nil {
						err = ctxErr
					}
				}
				break
			}
		}

		retry, err = c.do(req, resp)
		if req.ctx != nil {
			if ctxErr := contextErr(req.ctx); ctxErr != nil {
				if resp != nil {
					_ = resp.closeBodyStream(ctxErr)
				}
				err = ctxErr
				break
			}
		}
		if err == nil || !retry {
			break
		}

		if hasBodyStream {
			break
		}
		// Path prioritization based on ease of computation
		attempts++

		if attempts >= maxAttempts {
			break
		}
		switch {
		case c.RetryIfErrUpstream != nil:
			upstream := ""
			if resp != nil && resp.RemoteAddr() != nil {
				upstream = resp.RemoteAddr().String()
			}
			resetTimeout, retry = c.RetryIfErrUpstream(req, attempts, err, upstream)
		case c.RetryIfErr != nil:
			resetTimeout, retry = c.RetryIfErr(req, attempts, err)
		default:
			retry = retryFunc(req)
		}
		if !retry {
			break
		}
		if timeout > 0 && resetTimeout {
			if origTimeout > 0 {
				deadline = time.Now().Add(origTimeout)
				if !ctxDeadline.IsZero() && ctxDeadline.Before(deadline) {
					deadline = ctxDeadline
				}
			} else if !ctxDeadline.IsZero() {
				deadline = ctxDeadline
			}
		}
	}
	atomic.AddInt32(&c.pendingRequests, -1)

	// Restore the original timeout.
	req.timeout = origTimeout

	if err == io.EOF {
		err = ErrConnectionClosed
	}
	return err
}

// PendingRequests returns the current number of requests the client
// is executing.
//
// This function may be used for balancing load among multiple HostClient
// instances.
func (c *HostClient) PendingRequests() int {
	return int(atomic.LoadInt32(&c.pendingRequests))
}

func isIdempotent(req *Request) bool {
	return req.Header.IsGet() || req.Header.IsHead() || req.Header.IsPut() || req.Header.IsQuery()
}

func (c *HostClient) do(req *Request, resp *Response) (bool, error) {
	if resp == nil {
		resp = AcquireResponse()
		defer ReleaseResponse(resp)

		retry, err := c.doNonNilReqResp(req, resp)
		if err != nil {
			return retry, err
		}
		if err = closeOrDrainResponseBody(resp, responseBodyDrainSize(c.MaxResponseBodySize)); err != nil {
			return true, err
		}
		return retry, nil
	}

	return c.doNonNilReqResp(req, resp)
}

func (c *HostClient) doNonNilReqResp(req *Request, resp *Response) (bool, error) {
	if req == nil {
		// for debugging purposes
		panic("BUG: req cannot be nil")
	}
	if resp == nil {
		// for debugging purposes
		panic("BUG: resp cannot be nil")
	}

	// Secure header error logs configuration
	resp.secureErrorLogMessage = c.SecureErrorLogMessage
	resp.Header.secureErrorLogMessage = c.SecureErrorLogMessage
	req.secureErrorLogMessage = c.SecureErrorLogMessage
	req.Header.secureErrorLogMessage = c.SecureErrorLogMessage

	if err := req.parseURI(); err != nil {
		return false, err
	}
	if c.IsTLS != req.uri.isHTTPS() {
		return false, ErrHostClientRedirectToDifferentScheme
	}

	// The time only changes once a second, and storing it unchanged would
	// still make every other CPU running a request fetch its cache line again.
	if now := uint32(time.Now().Unix() - startTimeUnix); atomic.LoadUint32(&c.lastUseTime) != now { // #nosec G115
		atomic.StoreUint32(&c.lastUseTime, now)
	}

	// Free up resources occupied by response before sending the request,
	// so the GC may reclaim these resources (e.g. response body).

	// Preserve response options that may have been set explicitly.
	customSkipBody := resp.SkipBody
	customStreamBody := resp.StreamBody
	customStreamBodyIf := resp.StreamBodyIf
	customNoDefaultContentType := resp.Header.noDefaultContentType
	resp.Reset()
	resp.SkipBody = customSkipBody
	resp.StreamBody = !req.forceResponseBodyBuffering && (customStreamBody || c.StreamResponseBody)
	resp.StreamBodyIf = customStreamBodyIf
	resp.Header.noDefaultContentType = customNoDefaultContentType

	req.uri.DisablePathNormalizing = c.DisablePathNormalizing

	req.Header.setClientUserAgent(c.Name, c.NoDefaultUserAgentHeader)

	retry, err := c.transport().RoundTrip(c, req, resp)
	// Restore the caller's setting so this client's StreamResponseBody doesn't
	// bypass the next client's MaxResponseBodySize when resp is reused.
	resp.StreamBody = customStreamBody
	return retry, err
}

// Keep the same user agent selection for HostClient and both PipelineClient
// request paths. An explicit client name also applies with the default disabled.
func (h *RequestHeader) setClientUserAgent(name string, noDefault bool) {
	if len(h.UserAgent()) != 0 {
		return
	}
	if name == "" {
		if noDefault {
			return
		}
		name = defaultUserAgent
	}
	h.userAgent = append(h.userAgent[:0], name...)
}

func (c *HostClient) transport() RoundTripper {
	if c.Transport == nil {
		return DefaultTransport
	}
	return c.Transport
}

var (
	// ErrNoFreeConns is returned when no free connections available
	// to the given host.
	//
	// Increase the allowed number of connections per host if you
	// see this error.
	ErrNoFreeConns = errors.New("fasthttp: no free connections available to host")

	// ErrConnectionClosed may be returned from client methods if the server
	// closes connection before returning the first response byte.
	//
	// If you see this error, then either fix the server by returning
	// 'Connection: close' response header before closing the connection
	// or add 'Connection: close' request header before sending requests
	// to broken server.
	ErrConnectionClosed = errors.New("fasthttp: the server closed connection before returning the first response byte. " +
		"make sure the server returns 'connection: close' response header before closing the connection")

	// ErrConnPoolStrategyNotImpl is returned when HostClient.ConnPoolStrategy is not implement yet.
	// If you see this error, then you need to check your HostClient configuration.
	ErrConnPoolStrategyNotImpl = errors.New("fasthttp: connection pool strategy is not implement")
)

type timeoutError struct{}

func (e *timeoutError) Error() string {
	return "fasthttp: timeout"
}

// Timeout implements the Timeout behavior of the net.Error interface.
// This allows for checks like:
//
//	if x, ok := err.(interface{ Timeout() bool }); ok && x.Timeout() {
func (e *timeoutError) Timeout() bool {
	return true
}

// ErrTimeout is returned from timed out calls.
var ErrTimeout = &timeoutError{}

// SetMaxConns sets up the maximum number of connections which may be established to all hosts listed in Addr.
func (c *HostClient) SetMaxConns(newMaxConns int) {
	c.connsLock.Lock()
	defer c.connsLock.Unlock()
	c.MaxConns = newMaxConns
	// Grown capacity must reach requests already parked in the wait queue.
	for c.connsCount < c.maxConnsLocked() && c.serveWaiterLocked() {
		c.connsCount++
	}
}

// maxConnsLocked is MaxConns with its default applied. connsLock must be held.
func (c *HostClient) maxConnsLocked() int {
	if c.MaxConns <= 0 {
		return DefaultMaxConnsPerHost
	}
	return c.MaxConns
}

// serveWaiterLocked hands a connection slot to the next parked waiter and
// reports whether one took it. connsLock must be held.
func (c *HostClient) serveWaiterLocked() bool {
	for q := c.connsWait; q != nil && q.len() > 0; {
		if w := q.popFront(); w.waiting() {
			go c.dialConnFor(w)
			return true
		}
	}
	return false
}

func (c *HostClient) AcquireConn(reqTimeout time.Duration, connectionClose bool) (cc *clientConn, err error) {
	return c.acquireConn(context.Background(), false, reqTimeout, connectionClose)
}

// queueForIdle and decConnsCount manage connection pool capacity and decoupled
// background waiters whose contexts are tracked on individual *wantConn instances,
// so ctx must not be propagated into them.
//
//nolint:contextcheck
func (c *HostClient) acquireConn(
	ctx context.Context, hasCallerCtx bool, reqTimeout time.Duration, connectionClose bool,
) (cc *clientConn, err error) {
	if hasCallerCtx {
		if ctxErr := contextErr(ctx); ctxErr != nil {
			return nil, ctxErr
		}
	}
	createConn := false

	var n int
	c.connsLock.Lock()
	n = len(c.conns)
	if n == 0 {
		if c.connsCount < c.maxConnsLocked() {
			c.connsCount++
			createConn = true
		}
	} else {
		switch c.ConnPoolStrategy {
		case LIFO:
			n--
			cc = c.conns[n]
			c.conns[n] = nil
			c.conns = c.conns[:n]
		case FIFO:
			cc = c.conns[0]
			copy(c.conns, c.conns[1:])
			c.conns[n-1] = nil
			c.conns = c.conns[:n-1]
		default:
			c.connsLock.Unlock()
			return nil, ErrConnPoolStrategyNotImpl
		}
	}
	c.connsLock.Unlock()

	if cc != nil {
		return cc, nil
	}
	if !createConn {
		if c.MaxConnWaitTimeout <= 0 {
			return nil, ErrNoFreeConns
		}

		//nolint:dupword
		// reqTimeout    c.MaxConnWaitTimeout   wait duration
		//     d1                 d2            min(d1, d2)
		//  0(not set)            d2            d2
		//     d1            0(don't wait)      0(don't wait)
		//  0(not set)            d2            d2
		timeout := c.MaxConnWaitTimeout
		timeoutOverridden := false
		// reqTimeout == 0 means not set
		if reqTimeout > 0 && reqTimeout < timeout {
			timeout = reqTimeout
			timeoutOverridden = true
		}

		// wait for a free connection
		tc := AcquireTimer(timeout)
		defer ReleaseTimer(tc)

		start := time.Now()
		w := &wantConn{
			ready:   make(chan struct{}, 1),
			ctx:     ctx,
			start:   start,
			timeout: reqTimeout,
		}
		defer func() {
			if err != nil {
				w.cancel(c, err)
			}
		}()

		c.queueForIdle(w, connectionClose)

		var ctxDone <-chan struct{}
		if hasCallerCtx {
			ctxDone = ctx.Done()
		}

		select {
		case <-w.ready:
			return w.conn, w.err
		case <-ctxDone:
			return nil, ctx.Err()
		case <-tc.C:
			if hasCallerCtx {
				if ctxErr := contextErr(ctx); ctxErr != nil {
					return nil, ctxErr
				}
			}
			if timeoutOverridden {
				return nil, ErrTimeout
			}
			return nil, ErrNoFreeConns
		}
	}

	conn, err := c.dialHostHardContext(ctx, hasCallerCtx, reqTimeout)
	if err != nil {
		c.decConnsCount()
		return nil, err
	}

	cc = acquireClientConn(conn)

	return cc, nil
}

func (c *HostClient) queueForIdle(w *wantConn, _ bool) {
	c.connsLock.Lock()
	if n := len(c.conns); n > 0 {
		var cc *clientConn
		switch c.ConnPoolStrategy {
		case LIFO:
			n--
			cc = c.conns[n]
			c.conns[n] = nil
			c.conns = c.conns[:n]
		case FIFO:
			cc = c.conns[0]
			copy(c.conns, c.conns[1:])
			c.conns[n-1] = nil
			c.conns = c.conns[:n-1]
		default:
			c.connsLock.Unlock()
			w.tryDeliver(nil, ErrConnPoolStrategyNotImpl)
			return
		}
		c.connsLock.Unlock()
		w.tryDeliver(cc, nil)
		return
	}
	// A connection may have been closed since AcquireConn checked the pool and
	// the connection count, freeing capacity without adding an idle connection.
	// Reserve the freed slot and dial a replacement connection for w. The conns
	// cleaner may have exited after observing connsCount == 0 before the slot
	// was reserved. The cleaner will restart if the replacement connection is
	// later returned to the idle pool.
	if c.connsCount < c.maxConnsLocked() {
		c.connsCount++
		c.connsLock.Unlock()
		go c.dialConnFor(w)
		return
	}
	if c.connsWait == nil {
		c.connsWait = &wantConnQueue{}
	}
	c.connsWait.clearFront()
	c.connsWait.pushBack(w)
	c.connsLock.Unlock()
}

func (c *HostClient) dialConnFor(w *wantConn) {
	w.mu.Lock()
	if !w.waitingLocked() {
		w.mu.Unlock()
		c.decConnsCount()
		return
	}

	budget, hasBudget := w.remainingBudget()
	if hasBudget && budget <= 0 {
		w.mu.Unlock()
		w.tryDeliver(nil, ErrTimeout)
		c.decConnsCount()
		return
	}

	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, dialCancel := context.WithCancel(ctx)
	w.dialCancel = dialCancel
	w.mu.Unlock()

	defer func() {
		w.mu.Lock()
		w.dialCancel = nil
		w.mu.Unlock()
		dialCancel()
	}()

	conn, err := c.dialHostHardContext(dialCtx, true, budget)
	if err != nil {
		w.tryDeliver(nil, err)
		c.decConnsCount()
		return
	}

	cc := acquireClientConn(conn)
	if !w.tryDeliver(cc, nil) {
		// not delivered, return idle connection
		c.ReleaseConn(cc)
	}
}

// CloseIdleConnections closes any connections which were previously
// connected from previous requests but are now sitting idle in a
// "keep-alive" state. It does not interrupt any connections currently
// in use.
func (c *HostClient) CloseIdleConnections() {
	c.connsLock.Lock()
	scratch := append([]*clientConn{}, c.conns...)
	for i := range c.conns {
		c.conns[i] = nil
	}
	c.conns = c.conns[:0]
	c.connsLock.Unlock()

	for _, cc := range scratch {
		c.CloseConn(cc)
	}
}

func (c *HostClient) connsCleaner() {
	var (
		scratch             []*clientConn
		maxIdleConnDuration = c.MaxIdleConnDuration
	)
	if maxIdleConnDuration <= 0 {
		maxIdleConnDuration = DefaultMaxIdleConnDuration
	}
	for {
		currentTime := time.Now()

		// Determine idle connections to be closed.
		c.connsLock.Lock()
		conns := c.conns
		n := len(conns)
		i := 0
		for i < n && currentTime.Sub(conns[i].lastUseTime) > maxIdleConnDuration {
			i++
		}
		sleepFor := maxIdleConnDuration
		if i < n {
			// + 1 so we actually sleep past the expiration time and not up to it.
			// Otherwise the > check above would still fail.
			sleepFor = maxIdleConnDuration - currentTime.Sub(conns[i].lastUseTime) + 1
		}
		scratch = append(scratch[:0], conns[:i]...)
		if i > 0 {
			m := copy(conns, conns[i:])
			for i = m; i < n; i++ {
				conns[i] = nil
			}
			c.conns = conns[:m]
		}
		c.connsLock.Unlock()

		// Close idle connections.
		for i, cc := range scratch {
			c.CloseConn(cc)
			scratch[i] = nil
		}

		// Determine whether to stop the connsCleaner.
		c.connsLock.Lock()
		mustStop := c.connsCount == 0
		if mustStop {
			c.connsCleanerRun = false
		}
		c.connsLock.Unlock()
		if mustStop {
			break
		}

		time.Sleep(sleepFor)
	}
}

func (c *HostClient) CloseConn(cc *clientConn) {
	c.decConnsCount()
	cc.c.Close()
	releaseClientConn(cc)
}

func (c *HostClient) decConnsCount() {
	if c.MaxConnWaitTimeout <= 0 {
		c.connsLock.Lock()
		c.connsCount--
		c.connsLock.Unlock()
		return
	}

	c.connsLock.Lock()
	defer c.connsLock.Unlock()
	if c.connsCount > c.maxConnsLocked() {
		// The limit shrank while this slot was held; retire it so the count
		// converges on the new cap instead of handing it to a waiter.
		c.connsCount--
		return
	}
	if !c.serveWaiterLocked() {
		c.connsCount--
	}
}

// ConnsCount returns connection count of HostClient.
func (c *HostClient) ConnsCount() int {
	c.connsLock.Lock()
	defer c.connsLock.Unlock()

	return c.connsCount
}

// IdleConnsCount returns idle connection count of HostClient.
func (c *HostClient) IdleConnsCount() int {
	c.connsLock.Lock()
	defer c.connsLock.Unlock()

	return len(c.conns)
}

func acquireClientConn(conn net.Conn) *clientConn {
	v := clientConnPool.Get()
	if v == nil {
		v = &clientConn{}
	}
	cc := v.(*clientConn) //nolint:forcetypeassert
	cc.c = conn
	cc.createdTime = time.Now()
	cc.firstRequest = true
	cc.readDeadlineSet = true
	cc.writeDeadlineSet = true
	return cc
}

func releaseClientConn(cc *clientConn) {
	// Reset all fields.
	*cc = clientConn{}
	clientConnPool.Put(cc)
}

var clientConnPool sync.Pool

func (c *HostClient) ReleaseConn(cc *clientConn) {
	// The caller may have changed the deadlines through cc.Conn().
	cc.readDeadlineSet = true
	cc.writeDeadlineSet = true
	c.releaseConn(cc)
}

func (c *HostClient) releaseConn(cc *clientConn) {
	cc.lastUseTime = time.Now()
	startCleaner := false
	c.connsLock.Lock()
	if c.MaxConnWaitTimeout <= 0 {
		c.conns = append(c.conns, cc)
	} else {
		// try to deliver an idle connection to a *wantConn
		delivered := false
		if q := c.connsWait; q != nil {
			for q.len() > 0 {
				w := q.popFront()
				if w.waiting() {
					delivered = w.tryDeliver(cc, nil)
					// This is the last resort to hand over conCount sema.
					// We must ensure that there are no valid waiters in connsWait
					// when we exit this loop.
					//
					// We did not apply the same looping pattern in the decConnsCount
					// method because it needs to create a new time-spent connection,
					// and the decConnsCount call chain will inevitably reach this point.
					// When MaxConnWaitTimeout>0.
					if delivered {
						break
					}
				}
			}
		}
		if !delivered {
			c.conns = append(c.conns, cc)
		}
	}
	// A connection may be pooled while the conns cleaner is not running, for
	// example a replacement dialed for a waiter that timed out and cancelled.
	// Keep the cleaner running so pooled connections are closed once idle.
	if len(c.conns) > 0 && !c.connsCleanerRun {
		c.connsCleanerRun = true
		startCleaner = true
	}
	c.connsLock.Unlock()
	if startCleaner {
		go c.connsCleaner()
	}
}

func sameBufferSize(a, b, defaultSize int) bool {
	return a == b || clientBufferSize(a, defaultSize) == clientBufferSize(b, defaultSize)
}

func clientBufferSize(size, defaultSize int) int {
	if size <= 0 {
		return defaultSize
	}
	return size
}

func (c *HostClient) AcquireWriter(conn net.Conn) *bufio.Writer {
	var v any
	if c.clientWriterPool != nil {
		v = c.clientWriterPool.Get()
	} else {
		v = c.writerPool.Get()
	}
	if v == nil {
		n := clientBufferSize(c.WriteBufferSize, defaultWriteBufferSize)
		return bufio.NewWriterSize(conn, n)
	}

	bw := v.(*bufio.Writer) //nolint:forcetypeassert
	bw.Reset(conn)
	return bw
}

func (c *HostClient) ReleaseWriter(bw *bufio.Writer) {
	if c.clientWriterPool != nil {
		c.clientWriterPool.Put(bw)
	} else {
		c.writerPool.Put(bw)
	}
}

func (c *HostClient) AcquireReader(conn net.Conn) *bufio.Reader {
	var v any
	if c.clientReaderPool != nil {
		v = c.clientReaderPool.Get()
	} else {
		v = c.readerPool.Get()
	}
	if v == nil {
		n := clientBufferSize(c.ReadBufferSize, defaultReadBufferSize)
		return bufio.NewReaderSize(conn, n)
	}

	br := v.(*bufio.Reader) //nolint:forcetypeassert
	br.Reset(conn)
	return br
}

func (c *HostClient) ReleaseReader(br *bufio.Reader) {
	if c.clientReaderPool != nil {
		c.clientReaderPool.Put(br)
	} else {
		c.readerPool.Put(br)
	}
}

func newClientTLSConfig(c *tls.Config, addr string) (*tls.Config, error) {
	if c == nil {
		c = &tls.Config{}
	} else {
		c = c.Clone()
	}

	if c.ServerName == "" {
		serverName, err := tlsServerName(addr)
		if err != nil {
			if c.InsecureSkipVerify {
				return c, nil
			}
			return nil, fmt.Errorf("cannot determine tls server name from addr %q: %w", addr, err)
		}
		c.ServerName = serverName
	}
	return c, nil
}

func tlsServerName(addr string) (string, error) {
	if !strings.Contains(addr, ":") {
		return addr, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	return host, nil
}

func (c *HostClient) nextAddr() string {
	c.addrsLock.Lock()
	addr := c.addrs[0]
	if len(c.addrs) > 1 {
		addr = c.addrs[c.addrIdx%uint32(len(c.addrs))] // #nosec G115
		c.addrIdx++
	}
	c.addrsLock.Unlock()
	return addr
}

func (c *HostClient) dialHostHard(dialTimeout time.Duration) (conn net.Conn, err error) {
	return c.dialHostHardContext(context.Background(), false, dialTimeout)
}

func (c *HostClient) dialHostHardContext(
	ctx context.Context, hasCallerCtx bool, dialTimeout time.Duration,
) (conn net.Conn, err error) {
	if ctxErr := contextErr(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	// use dialTimeout to control the timeout of each dial. It does not work if dialTimeout is 0 or if
	// c.DialTimeout has not been set and c.Dial has been set.
	// attempt to dial all the available hosts before giving up.

	c.addrsLock.Lock()
	if c.addrs == nil {
		c.addrs = strings.Split(c.Addr, ",")
	}
	n := len(c.addrs)
	c.addrsLock.Unlock()

	timeout := c.ReadTimeout + c.WriteTimeout
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}
	deadline := time.Now().Add(timeout)
	var dialDeadline time.Time
	if dialTimeout > 0 {
		dialDeadline = time.Now().Add(dialTimeout)
	}
	for n > 0 {
		if ctxErr := contextErr(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		addr := c.nextAddr()
		var tlsConfig *tls.Config
		if c.IsTLS {
			tlsConfig, err = c.cachedTLSConfig(addr)
			if err != nil {
				n--
				continue
			}
			if ctxErr := contextErr(ctx); ctxErr != nil {
				return nil, ctxErr
			}
		}
		attemptDialTimeout := dialTimeout
		if !dialDeadline.IsZero() {
			attemptDialTimeout = time.Until(dialDeadline)
			if attemptDialTimeout <= 0 {
				return nil, ErrTimeout
			}
		}
		conn, err = dialAddrContext(
			ctx, hasCallerCtx, addr, c.Dial, c.DialTimeout, c.DialContext,
			c.DialDualStack, c.IsTLS, tlsConfig, attemptDialTimeout, c.WriteTimeout,
		)
		if err == nil {
			if ctxErr := contextErr(ctx); ctxErr != nil {
				_ = conn.Close()
				return nil, ctxErr
			}
			return conn, nil
		}
		if ctxErr := contextErr(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		if time.Since(deadline) >= 0 {
			break
		}
		n--
	}
	return nil, err
}

func (c *HostClient) cachedTLSConfig(addr string) (*tls.Config, error) {
	c.tlsConfigMapLock.Lock()
	if c.tlsConfigMap == nil {
		c.tlsConfigMap = make(map[string]*tls.Config)
	}
	cfg := c.tlsConfigMap[addr]
	if cfg == nil {
		var err error
		cfg, err = newClientTLSConfig(c.TLSConfig, addr)
		if err != nil {
			c.tlsConfigMapLock.Unlock()
			return nil, err
		}
		c.tlsConfigMap[addr] = cfg
	}
	c.tlsConfigMapLock.Unlock()

	return cfg, nil
}

// ErrTLSHandshakeTimeout indicates there is a timeout from tls handshake.
var ErrTLSHandshakeTimeout = errors.New("fasthttp: tls handshake timed out")

//nolint:contextcheck
func tlsClientHandshake(
	ctx context.Context, hasCallerCtx bool, rawConn net.Conn, tlsConfig *tls.Config, deadline time.Time,
) (net.Conn, error) {
	conn := tls.Client(rawConn, tlsConfig)
	if !deadline.IsZero() {
		if err := conn.SetDeadline(deadline); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
	}
	var err error
	var handshakeCtx context.Context
	hasCertCallback := tlsConfig != nil && tlsConfig.GetClientCertificate != nil
	if hasCallerCtx || (!deadline.IsZero() && hasCertCallback) {
		handshakeCtx = ctx
		if handshakeCtx == nil {
			handshakeCtx = context.Background()
		}
		var cancel context.CancelFunc
		if !deadline.IsZero() {
			if ctxDeadline, ok := handshakeCtx.Deadline(); !ok || deadline.Before(ctxDeadline) {
				handshakeCtx, cancel = context.WithDeadline(handshakeCtx, deadline)
			}
		}
		err = conn.HandshakeContext(handshakeCtx)
		handshakeExpired := !deadline.IsZero() &&
			(!time.Now().Before(deadline) || errors.Is(handshakeCtx.Err(), context.DeadlineExceeded))
		if cancel != nil {
			cancel()
		}
		if ctxErr := contextErr(ctx); ctxErr != nil {
			_ = rawConn.Close()
			return nil, ctxErr
		}
		if err != nil {
			_ = rawConn.Close()
			if netErr, ok := err.(interface{ Timeout() bool }); ok && netErr.Timeout() {
				if !errors.Is(err, context.DeadlineExceeded) || handshakeExpired {
					return nil, ErrTLSHandshakeTimeout
				}
			} else if errors.Is(err, context.DeadlineExceeded) && handshakeExpired {
				return nil, ErrTLSHandshakeTimeout
			}
			return nil, err
		}
	} else {
		err = conn.Handshake()
		if ctxErr := contextErr(ctx); ctxErr != nil {
			_ = rawConn.Close()
			return nil, ctxErr
		}
		if err != nil {
			_ = rawConn.Close()
			if netErr, ok := err.(interface{ Timeout() bool }); ok && netErr.Timeout() {
				return nil, ErrTLSHandshakeTimeout
			}
			return nil, err
		}
	}
	if !deadline.IsZero() {
		if err := conn.SetDeadline(time.Time{}); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
	}
	return conn, nil
}

func dialAddr(
	addr string, dial DialFunc, dialWithTimeout DialFuncWithTimeout, dialDualStack, isTLS bool,
	tlsConfig *tls.Config, dialTimeout, writeTimeout time.Duration,
) (net.Conn, error) {
	return dialAddrContext(
		context.Background(), false, addr, dial, dialWithTimeout, nil, dialDualStack, isTLS, tlsConfig, dialTimeout, writeTimeout,
	)
}

func dialAddrContext(
	ctx context.Context, hasCallerCtx bool,
	addr string, dial DialFunc, dialWithTimeout DialFuncWithTimeout, dialContext DialFuncWithContext,
	dialDualStack, isTLS bool,
	tlsConfig *tls.Config, dialTimeout, writeTimeout time.Duration,
) (net.Conn, error) {
	var requestDeadline time.Time
	if dialTimeout > 0 {
		requestDeadline = time.Now().Add(dialTimeout)
	}
	conn, err := callDialFunc(ctx, addr, dial, dialWithTimeout, dialContext, dialDualStack, isTLS, dialTimeout)
	if ctxErr := contextErr(ctx); ctxErr != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, ctxErr
	}
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("dialling unsuccessful: please report this bug")
	}

	// We assume that any conn that has the Handshake() method is a TLS conn already.
	// This doesn't cover just tls.Conn but also other TLS implementations.
	_, isTLSAlready := conn.(interface{ Handshake() error })

	if isTLS && !isTLSAlready {
		if writeTimeout == 0 {
			return tls.Client(conn, tlsConfig), nil
		}
		// The dial may have taken longer than writeTimeout, so start it only now.
		// A negative writeTimeout times out immediately.
		deadline := time.Now().Add(writeTimeout)
		dialDeadlineWon := false
		if dialTimeout > 0 && !requestDeadline.After(deadline) {
			deadline = requestDeadline
			dialDeadlineWon = true
		}
		if !time.Now().Before(deadline) {
			_ = conn.Close()
			if ctxErr := contextErr(ctx); ctxErr != nil {
				return nil, ctxErr
			}
			if dialDeadlineWon {
				return nil, ErrTimeout
			}
			return nil, ErrTLSHandshakeTimeout
		}
		conn, err = tlsClientHandshake(ctx, hasCallerCtx, conn, tlsConfig, deadline)
		if err != nil {
			return nil, err
		}
		return conn, nil
	}
	return conn, nil
}

//nolint:contextcheck
func callDialFunc(
	ctx context.Context,
	addr string, dial DialFunc, dialWithTimeout DialFuncWithTimeout, dialContext DialFuncWithContext,
	dialDualStack, isTLS bool, timeout time.Duration,
) (net.Conn, error) {
	if dialContext != nil {
		addr = AddMissingPort(addr, isTLS)
		dialCtx := ctx
		if dialCtx == nil {
			dialCtx = context.Background()
		}
		reqTimeoutWon := false
		if timeout > 0 {
			var cancel context.CancelFunc
			if dl, ok := dialCtx.Deadline(); ok {
				timeoutDeadline := time.Now().Add(timeout)
				if timeoutDeadline.Before(dl) {
					dialCtx, cancel = context.WithDeadline(dialCtx, timeoutDeadline)
					defer cancel()
					reqTimeoutWon = true
				}
			} else {
				dialCtx, cancel = context.WithTimeout(dialCtx, timeout)
				defer cancel()
				reqTimeoutWon = true
			}
		}
		conn, err := dialContext(dialCtx, addr)
		if err != nil && reqTimeoutWon &&
			errors.Is(contextErr(dialCtx), context.DeadlineExceeded) && contextErr(ctx) == nil {
			isTimeout := errors.Is(err, context.DeadlineExceeded)
			if !isTimeout {
				netErr, ok := errors.AsType[interface {
					error
					Timeout() bool
				}](err)
				isTimeout = ok && netErr.Timeout()
			}
			if isTimeout {
				if conn != nil {
					_ = conn.Close()
				}
				return nil, ErrTimeout
			}
		}
		return conn, err
	}

	if dialWithTimeout != nil {
		return dialWithTimeout(addr, timeout)
	}
	if dial != nil {
		return dial(addr)
	}

	addr = AddMissingPort(addr, isTLS)
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		if dialDualStack {
			return defaultDialer.DialDualStackContextTimeout(ctx, addr, timeout)
		}
		return defaultDialer.DialContextTimeout(ctx, addr, timeout)
	}
	if dialDualStack {
		return defaultDialer.DialDualStackContext(ctx, addr)
	}
	return defaultDialer.DialContext(ctx, addr)
}

// AddMissingPort adds a port to a host if it is missing.
// A literal IPv6 address in hostport must be enclosed in square
// brackets, as in "[::1]:80", "[::1%lo0]:80".
func AddMissingPort(addr string, isTLS bool) string {
	addrLen := len(addr)
	if addrLen == 0 {
		return addr
	}

	// An empty port ("host:", "[::1]:") is a missing one, see RFC 3986, section 3.2.3.
	// An unbracketed IPv6 address such as "::" has more than one colon and is kept as is.
	if addrLen > 1 && addr[addrLen-1] == ':' && (addr[addrLen-2] == ']' || strings.IndexByte(addr, ':') == addrLen-1) {
		addr = addr[:addrLen-1]
		addrLen--
	}

	isIP6 := addr[0] == '['
	if isIP6 {
		// if the IPv6 has opening bracket but closing bracket is the last char then it doesn't have a port
		isIP6WithoutPort := addr[addrLen-1] == ']'
		if !isIP6WithoutPort {
			return addr
		}
	} else { // IPv4
		columnPos := strings.LastIndexByte(addr, ':')
		if columnPos > 0 {
			return addr
		}
	}
	port := ":80"
	if isTLS {
		port = ":443"
	}
	return addr + port
}

// A wantConn records state about a wanted connection
// (that is, an active call to getConn).
// The conn may be gotten by dialing or by finding an idle connection,
// or a cancellation may make the conn no longer wanted.
// These three options are racing against each other and use
// wantConn to coordinate and agree about the winning outcome.
//
// Inspired by net/http/transport.go.
type wantConn struct {
	err        error
	ready      chan struct{}
	conn       *clientConn
	ctx        context.Context //nolint:containedctx
	dialCancel context.CancelFunc
	start      time.Time
	timeout    time.Duration
	mu         sync.Mutex // protects conn, ctx, err, dialCancel, close(ready)
}

// waiting reports whether w is still waiting for an answer (connection or error).
func (w *wantConn) waiting() bool {
	select {
	case <-w.ready:
		return false
	default:
		return true
	}
}

func (w *wantConn) waitingLocked() bool {
	select {
	case <-w.ready:
		return false
	default:
		return true
	}
}

func (w *wantConn) remainingBudget() (time.Duration, bool) {
	var budget time.Duration
	hasBudget := false
	if w.timeout > 0 {
		budget = w.timeout - time.Since(w.start)
		hasBudget = true
	}
	if w.ctx != nil {
		if dl, ok := w.ctx.Deadline(); ok {
			ctxBudget := time.Until(dl)
			if !hasBudget || ctxBudget < budget {
				budget = ctxBudget
			}
			hasBudget = true
		}
	}
	return budget, hasBudget
}

// tryDeliver attempts to deliver conn, err to w and reports whether it succeeded.
func (w *wantConn) tryDeliver(conn *clientConn, err error) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.conn != nil || w.err != nil {
		return false
	}
	w.conn = conn
	w.ctx = nil
	w.err = err
	if w.conn == nil && w.err == nil {
		panic("fasthttp: internal error: misuse of tryDeliver")
	}
	close(w.ready)
	return true
}

// cancel marks w as no longer wanting a result (for example, due to cancellation).
// If a connection has been delivered already, cancel returns it with c.releaseConn.
func (w *wantConn) cancel(c *HostClient, err error) {
	w.mu.Lock()
	if w.conn == nil && w.err == nil {
		close(w.ready) // catch misbehavior in future delivery
	}
	if w.dialCancel != nil {
		w.dialCancel()
		w.dialCancel = nil
	}

	conn := w.conn
	w.conn = nil
	w.ctx = nil
	w.err = err
	w.mu.Unlock()

	if conn != nil {
		c.ReleaseConn(conn)
	}
}

// A wantConnQueue is a queue of wantConns.
//
// Inspired by net/http/transport.go.
type wantConnQueue struct {
	// This is a queue, not a dequeue.
	// It is split into two stages - head[headPos:] and tail.
	// popFront is trivial (headPos++) on the first stage, and
	// pushBack is trivial (append) on the second stage.
	// If the first stage is empty, popFront can swap the
	// first and second stages to remedy the situation.
	//
	// This two-stage split is analogous to the use of two lists
	// in Okasaki's purely functional queue but without the
	// overhead of reversing the list when swapping stages.
	head    []*wantConn
	tail    []*wantConn
	headPos int
}

// len returns the number of items in the queue.
func (q *wantConnQueue) len() int {
	return len(q.head) - q.headPos + len(q.tail)
}

// pushBack adds w to the back of the queue.
func (q *wantConnQueue) pushBack(w *wantConn) {
	q.tail = append(q.tail, w)
}

// popFront removes and returns the wantConn at the front of the queue.
func (q *wantConnQueue) popFront() *wantConn {
	if q.headPos >= len(q.head) {
		if len(q.tail) == 0 {
			return nil
		}
		// Pick up tail as new head, clear tail.
		q.head, q.headPos, q.tail = q.tail, 0, q.head[:0]
	}

	w := q.head[q.headPos]
	q.head[q.headPos] = nil
	q.headPos++
	return w
}

// peekFront returns the wantConn at the front of the queue without removing it.
func (q *wantConnQueue) peekFront() *wantConn {
	if q.headPos < len(q.head) {
		return q.head[q.headPos]
	}
	if len(q.tail) > 0 {
		return q.tail[0]
	}
	return nil
}

// clearFront pops any wantConns that are no longer waiting from the head of the
// queue, reporting whether any were popped.
func (q *wantConnQueue) clearFront() (cleaned bool) {
	for {
		w := q.peekFront()
		if w == nil || w.waiting() {
			return cleaned
		}
		q.popFront()
		cleaned = true
	}
}

// PipelineClient pipelines requests over a limited set of concurrent
// connections to the given Addr.
//
// This client may be used in highly loaded HTTP-based RPC systems for reducing
// context switches and network level overhead.
// See https://en.wikipedia.org/wiki/HTTP_pipelining for details.
//
// It is forbidden copying PipelineClient instances. Create new instances
// instead.
//
// It is safe calling PipelineClient methods from concurrently running
// goroutines.
//
// PipelineClient buffers complete response bodies. If Response.StreamBody is
// set, BodyStream reads from that buffered body; it doesn't stream from the
// network, and Response.StreamBodyIf isn't called.
type PipelineClient struct {
	noCopy noCopy

	// Logger for logging client errors.
	//
	// By default standard logger from log package is used.
	Logger Logger

	// Callback for connection establishing to the host.
	//
	// Default Dial is used if not set.
	Dial DialFunc

	// Optional TLS config.
	TLSConfig *tls.Config

	// Address of the host to connect to.
	Addr string

	// PipelineClient name. Used in User-Agent request header.
	Name string

	connClients []*pipelineConnClient

	// The maximum number of concurrent connections to the Addr.
	//
	// A single connection is used by default.
	MaxConns int

	// The maximum number of pending pipelined requests over
	// a single connection to Addr.
	//
	// DefaultMaxPendingRequests is used by default.
	MaxPendingRequests int

	// The maximum delay before sending pipelined requests as a batch
	// to the server.
	//
	// By default requests are sent immediately to the server.
	MaxBatchDelay time.Duration

	// Idle connection to the host is closed after this duration.
	//
	// By default idle connection is closed after
	// DefaultMaxIdleConnDuration.
	MaxIdleConnDuration time.Duration

	// Buffer size for responses' reading.
	// This also limits the maximum header size.
	//
	// Default buffer size is used if 0.
	ReadBufferSize int

	// Buffer size for requests' writing.
	//
	// Default buffer size is used if 0.
	WriteBufferSize int

	// Maximum duration for full response reading (including body).
	//
	// By default response read timeout is unlimited.
	ReadTimeout time.Duration

	// Maximum duration for full request writing (including body).
	//
	// By default request write timeout is unlimited.
	WriteTimeout time.Duration

	// Maximum response body size. The client returns ErrBodyTooLarge if
	// this limit is greater than 0 and the response body exceeds it.
	//
	// A value less than or equal to zero disables the limit (the default).
	// Set a positive limit when requesting untrusted servers.
	//
	// This limit also applies when Response.StreamBody is enabled, because
	// PipelineClient buffers each body before reading the next response.
	MaxResponseBodySize int

	connClientsLock sync.Mutex

	// NoDefaultUserAgentHeader when set to true, causes the default
	// User-Agent header to be excluded from the Request.
	NoDefaultUserAgentHeader bool

	// Attempt to connect to both ipv4 and ipv6 host addresses
	// if set to true.
	//
	// This option is used only if default TCP dialer is used,
	// i.e. if Dial is blank.
	//
	// By default client connects only to ipv4 addresses,
	// since unfortunately ipv6 remains broken in many networks worldwide :)
	DialDualStack bool

	// Response header names are passed as-is without normalization
	// if this option is set.
	//
	// Disabled header names' normalization may be useful only for proxying
	// responses to other clients expecting case-sensitive
	// header names. See https://github.com/valyala/fasthttp/issues/57
	// for details.
	//
	// By default request and response header names are normalized, i.e.
	// The first letter and the first letters following dashes
	// are uppercased, while all the other letters are lowercased.
	// Examples:
	//
	//     * HOST -> Host
	//     * content-type -> Content-Type
	//     * cONTENT-lenGTH -> Content-Length
	DisableHeaderNamesNormalizing bool

	// Path values are sent as-is without normalization
	//
	// Disabled path normalization may be useful for proxying incoming requests
	// to servers that are expecting paths to be forwarded as-is.
	//
	// By default path values are normalized, i.e.
	// extra slashes are removed, special characters are encoded.
	DisablePathNormalizing bool

	// Whether to use TLS (aka SSL or HTTPS) for host connections.
	IsTLS bool
}

type pipelineConnClient struct {
	noCopy noCopy

	workPool sync.Pool

	Logger Logger

	Dial      DialFunc
	TLSConfig *tls.Config

	tlsConfig *tls.Config
	chs       *pipelineConnChannels

	Addr                string
	Name                string
	MaxPendingRequests  int
	MaxBatchDelay       time.Duration
	MaxIdleConnDuration time.Duration
	ReadBufferSize      int
	WriteBufferSize     int
	ReadTimeout         time.Duration
	WriteTimeout        time.Duration
	MaxResponseBodySize int

	chLock sync.Mutex

	tlsConfigLock                 sync.Mutex
	NoDefaultUserAgentHeader      bool
	DialDualStack                 bool
	DisableHeaderNamesNormalizing bool
	DisablePathNormalizing        bool
	IsTLS                         bool
}

type pipelineConnChannels struct {
	chW   chan *pipelineWork
	chR   chan *pipelineWork
	users int
}

type pipelineWork struct {
	respCopy Response
	deadline time.Time
	err      error
	req      *Request
	resp     *Response
	t        *time.Timer
	done     chan struct{}
	reqCopy  Request
}

// DoTimeout performs the given request and waits for response during
// the given timeout duration.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// The function doesn't follow redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned during
// the given timeout.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
//
// This method rejects live request body streams owned by Server unless
// the incoming request had Content-Length: 0.
// Don't wrap such a stream in another reader like io.LimitReader.
// The client can't detect the wrapped stream and may still be reading
// it after a timeout when the server starts draining it.
//
// The client may take ownership of the request body buffer unless Body
// has returned it or KeepBodyBuffer is set. SetBodyRaw data must remain
// immutable even after a timeout. Response data may be copied when
// KeepBodyBuffer is enabled on resp.
func (c *PipelineClient) DoTimeout(req *Request, resp *Response, timeout time.Duration) error {
	return c.DoDeadline(req, resp, time.Now().Add(timeout))
}

// DoDeadline performs the given request and waits for response until
// the given deadline.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// The function doesn't follow redirects.
//
// Response is ignored if resp is nil.
//
// ErrTimeout is returned if the response wasn't returned until
// the given deadline.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
//
// This method rejects live request body streams owned by Server unless
// the incoming request had Content-Length: 0.
// Don't wrap such a stream in another reader like io.LimitReader.
// The client can't detect the wrapped stream and may still be reading
// it after a timeout when the server starts draining it.
//
// The client may take ownership of the request body buffer unless Body
// has returned it or KeepBodyBuffer is set. SetBodyRaw data must remain
// immutable even after a timeout. Response data may be copied when
// KeepBodyBuffer is enabled on resp.
func (c *PipelineClient) DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	return c.getConnClient().DoDeadline(req, resp, deadline)
}

// checkRequestURI fails before queueing: a write error closes the pipelined
// connection.
//
// Request.Write sends the request target as the caller set it when the Host
// header is set and the URI hasn't been parsed. Such a request is checked
// without making Write rebuild its target.
func (c *pipelineConnClient) checkRequestURI(req *Request) error {
	keepTarget := len(req.Header.Host()) != 0 && !req.parsedURI && !c.DisablePathNormalizing
	if err := req.parseURI(); err != nil {
		return err
	}
	if keepTarget {
		req.parsedURI = false
	} else if c.DisablePathNormalizing {
		req.uri.DisablePathNormalizing = true
	}
	return nil
}

func (c *pipelineConnClient) DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	timeout := time.Until(deadline)
	if timeout <= 0 {
		return ErrTimeout
	}
	// The worker can outlive the handler that owns the incoming connection.
	rs, _ := req.bodyStream.(*requestStream)
	serverStream := rs != nil && rs.serverOwned
	if serverStream && rs.contentLength != 0 {
		return errPipelineServerStream
	}
	if err := c.ensureTLSConfig(); err != nil {
		return err
	}

	if err := c.checkRequestURI(req); err != nil {
		return err
	}

	chs := c.acquirePipelineConnChannels()
	defer c.releasePipelineConnChannels(chs)

	req.Header.setClientUserAgent(c.Name, c.NoDefaultUserAgentHeader)

	w := c.acquirePipelineWork(timeout)
	w.respCopy.Header.disableNormalizing = c.DisableHeaderNamesNormalizing
	streamBody := resp != nil && resp.StreamBody
	w.respCopy.StreamBody = streamBody
	// The reader goroutine only sees respCopy, so it needs the caller's
	// SkipBody too. copyToSkipBody copies it back to resp afterwards.
	w.respCopy.SkipBody = resp != nil && resp.SkipBody
	w.req = &w.reqCopy
	w.resp = &w.respCopy

	if err := w.takeRequest(req, serverStream); err != nil {
		c.releasePipelineWork(w)
		return err
	}

	if !chs.enqueueWithDeadline(w) {
		c.releasePipelineWork(w)
		return ErrTimeout
	}

	select {
	case <-w.done:
		if resp != nil {
			w.copyResponseTo(req, resp, streamBody)
		}
		err := w.err
		c.releasePipelineWork(w)
		return err
	case <-w.t.C:
		// Once queued, the worker may still be using w.
		return ErrTimeout
	}
}

// The worker may outlive DoDeadline. Only move buffers the caller and
// the server no longer need. Copy the bytes of a retained buffer.
func (w *pipelineWork) takeRequest(req *Request, serverStream bool) error {
	req.copyToSkipBody(&w.reqCopy)
	switch {
	case serverStream:
		// Keep the empty stream with the server. Use the streaming write path
		// so that PostArgs can't supply a body in its place.
		w.reqCopy.bodyStream = http.NoBody
	case req.bodyRaw != nil:
		// SetBodyRaw requires the caller to keep these bytes immutable.
		w.reqCopy.bodyRaw = req.bodyRaw
	case req.onlyMultipartForm() && req.bodyStream == nil:
		// The caller owns the form's temporary files and can remove them after a timeout.
		if err := WriteMultipartForm(w.reqCopy.bodyBuffer(), req.multipartForm, req.multipartFormBoundary); err != nil {
			return err
		}
		w.reqCopy.Header.SetMultipartFormBoundary(req.multipartFormBoundary)
	case req.body != nil && (req.bodyExposed || req.KeepBodyBuffer || req.serverStream != nil):
		// The caller or the server may still use this buffer after a timeout.
		if req.bodyStream != nil {
			w.reqCopy.bodyStream = req.bodyStream
			req.bodyStream = nil
			if rs, ok := w.reqCopy.bodyStream.(*requestStream); ok {
				rs.header = &w.reqCopy.Header
				rs.clonePrefetchedBytes()
			}
		} else if len(req.body.B) > 0 {
			w.reqCopy.bodyBuffer().Set(req.body.B)
		}
	default:
		swapRequestBody(req, &w.reqCopy)
	}
	return nil
}

// Prefer an available queue slot even if the timer has already fired.
func (chs *pipelineConnChannels) enqueueWithDeadline(w *pipelineWork) bool {
	select {
	case chs.chW <- w:
		return true
	default:
	}
	select {
	case chs.chW <- w:
		return true
	case <-w.t.C:
		return false
	}
}

// copyResponseTo returns the worker's response without losing the caller's
// streaming options or replacing a buffer the caller chose to keep.
func (w *pipelineWork) copyResponseTo(req *Request, resp *Response, streamBody bool) {
	streamBodyIf := resp.StreamBodyIf
	keepBuffer := resp.KeepBodyBuffer && resp.body != nil
	w.respCopy.copyToSkipBody(resp)
	if keepBuffer {
		resp.SetBody(w.respCopy.bodyBytes())
		if streamBody && !resp.mustSkipBody() && !req.Header.IsHead() {
			resp.bodyStream = bytes.NewReader(resp.bodyBytes())
		}
	} else {
		swapResponseBody(resp, &w.respCopy)
	}
	resp.StreamBody = streamBody
	resp.StreamBodyIf = streamBodyIf
}

func (c *pipelineConnClient) acquirePipelineWork(timeout time.Duration) (w *pipelineWork) {
	v := c.workPool.Get()
	if v != nil {
		w = v.(*pipelineWork) //nolint:forcetypeassert
	} else {
		w = &pipelineWork{
			done: make(chan struct{}, 1),
		}
	}
	w.reqCopy.KeepBodyBuffer = false
	w.respCopy.KeepBodyBuffer = false
	if timeout > 0 {
		if w.t == nil {
			w.t = time.NewTimer(timeout)
		} else {
			w.t.Reset(timeout)
		}
		w.deadline = time.Now().Add(timeout)
	} else {
		w.deadline = zeroTime
	}
	return w
}

func (c *pipelineConnClient) releasePipelineWork(w *pipelineWork) {
	if w.t != nil {
		w.t.Stop()
	}
	w.reqCopy.KeepBodyBuffer = false
	w.respCopy.KeepBodyBuffer = false
	w.reqCopy.Reset()
	w.respCopy.Reset()
	w.req = nil
	w.resp = nil
	w.err = nil
	c.workPool.Put(w)
}

// Do performs the given http request and sets the corresponding response.
//
// Request must contain at least non-zero RequestURI with full url (including
// scheme and host) or non-zero Host header + RequestURI.
//
// The function doesn't follow redirects. Use Get* for following redirects.
//
// Response is ignored if resp is nil.
//
// It is recommended obtaining req and resp via AcquireRequest
// and AcquireResponse in performance-critical code.
func (c *PipelineClient) Do(req *Request, resp *Response) error {
	return c.getConnClient().Do(req, resp)
}

func (c *pipelineConnClient) Do(req *Request, resp *Response) error {
	if err := c.ensureTLSConfig(); err != nil {
		return err
	}

	if err := c.checkRequestURI(req); err != nil {
		return err
	}

	chs := c.acquirePipelineConnChannels()
	defer c.releasePipelineConnChannels(chs)

	req.Header.setClientUserAgent(c.Name, c.NoDefaultUserAgentHeader)

	w := c.acquirePipelineWork(0)
	w.req = req
	if resp != nil {
		resp.Header.disableNormalizing = c.DisableHeaderNamesNormalizing
		w.resp = resp
	} else {
		w.resp = &w.respCopy
	}

	// Put the request to outgoing queue
	select {
	case chs.chW <- w:
	default:
		// Try substituting the oldest w with the current one.
		select {
		case wOld := <-chs.chW:
			wOld.err = ErrPipelineOverflow
			wOld.done <- struct{}{}
		default:
		}
		select {
		case chs.chW <- w:
		default:
			c.releasePipelineWork(w)
			return ErrPipelineOverflow
		}
	}

	// Wait for the response
	<-w.done
	err := w.err

	c.releasePipelineWork(w)

	return err
}

func (c *PipelineClient) getConnClient() *pipelineConnClient {
	c.connClientsLock.Lock()
	cc := c.getConnClientUnlocked()
	c.connClientsLock.Unlock()
	return cc
}

func (c *PipelineClient) getConnClientUnlocked() *pipelineConnClient {
	if len(c.connClients) == 0 {
		return c.newConnClient()
	}

	// Return the client with the minimum number of pending requests.
	minCC := c.connClients[0]
	minReqs := minCC.PendingRequests()
	if minReqs == 0 {
		return minCC
	}
	for i := 1; i < len(c.connClients); i++ {
		cc := c.connClients[i]
		reqs := cc.PendingRequests()
		if reqs == 0 {
			return cc
		}
		if reqs < minReqs {
			minCC = cc
			minReqs = reqs
		}
	}

	maxConns := c.MaxConns
	if maxConns <= 0 {
		maxConns = 1
	}
	if len(c.connClients) < maxConns {
		return c.newConnClient()
	}
	return minCC
}

func (c *PipelineClient) newConnClient() *pipelineConnClient {
	cc := &pipelineConnClient{
		Addr:                          c.Addr,
		Name:                          c.Name,
		NoDefaultUserAgentHeader:      c.NoDefaultUserAgentHeader,
		MaxPendingRequests:            c.MaxPendingRequests,
		MaxBatchDelay:                 c.MaxBatchDelay,
		Dial:                          c.Dial,
		DialDualStack:                 c.DialDualStack,
		DisableHeaderNamesNormalizing: c.DisableHeaderNamesNormalizing,
		DisablePathNormalizing:        c.DisablePathNormalizing,
		IsTLS:                         c.IsTLS,
		TLSConfig:                     c.TLSConfig,
		MaxIdleConnDuration:           c.MaxIdleConnDuration,
		ReadBufferSize:                c.ReadBufferSize,
		WriteBufferSize:               c.WriteBufferSize,
		ReadTimeout:                   c.ReadTimeout,
		WriteTimeout:                  c.WriteTimeout,
		MaxResponseBodySize:           c.MaxResponseBodySize,
		Logger:                        c.Logger,
	}
	c.connClients = append(c.connClients, cc)
	return cc
}

// ErrPipelineOverflow may be returned from PipelineClient.Do*
// if the requests' queue is overflowed.
var ErrPipelineOverflow = errors.New("fasthttp: pipelined requests' queue has been overflowed. " +
	"increase maxconns and/or maxpendingrequests")

// DefaultMaxPendingRequests is the default value
// for PipelineClient.MaxPendingRequests.
const DefaultMaxPendingRequests = 1024

func (c *pipelineConnClient) acquirePipelineConnChannels() *pipelineConnChannels {
	c.chLock.Lock()
	chs := c.chs
	if chs == nil {
		maxPendingRequests := c.MaxPendingRequests
		if maxPendingRequests <= 0 {
			maxPendingRequests = DefaultMaxPendingRequests
		}
		chs = &pipelineConnChannels{
			chR: make(chan *pipelineWork, maxPendingRequests),
			chW: make(chan *pipelineWork, maxPendingRequests),
		}
		c.chs = chs
		go c.pipelineWorker(chs)
	}
	chs.users++
	c.chLock.Unlock()
	return chs
}

func (c *pipelineConnClient) releasePipelineConnChannels(chs *pipelineConnChannels) {
	c.chLock.Lock()
	chs.users--
	c.chLock.Unlock()
}

func (c *pipelineConnClient) pipelineWorker(chs *pipelineConnChannels) {
	// Keep restarting the worker if it fails (connection errors for example).
	for {
		if c.tryRetirePipelineConnChannels(chs) {
			return
		}
		connected, err := c.worker(chs)
		if err != nil {
			c.logger().Printf("error in PipelineClient(%q): %v", c.Addr, err)
		}
		if c.tryRetirePipelineConnChannels(chs) {
			return
		}
		if netErr, ok := err.(net.Error); !connected || (ok && netErr.Timeout()) {
			// Throttle all connection establishment failures and timeouts.
			// Reconnect promptly after other errors on an established connection.
			time.Sleep(time.Second)
		}
	}
}

func (c *pipelineConnClient) tryRetirePipelineConnChannels(chs *pipelineConnChannels) bool {
	c.chLock.Lock()
	stop := c.chs == chs && chs.users == 0 && len(chs.chR) == 0
	if stop {
		c.chs = nil
	}
	c.chLock.Unlock()
	if stop {
		// The reader and writer have stopped, and no callers are using these
		// channels. Any remaining outgoing requests were abandoned on timeout.
		// New callers acquire new channels. Reset work outside chLock, since
		// closing a request body stream may call back into the client.
		for len(chs.chW) > 0 {
			c.releasePipelineWork(<-chs.chW)
		}
	}
	return stop
}

// worker returns whether a connection was established and the worker's error.
func (c *pipelineConnClient) worker(chs *pipelineConnChannels) (bool, error) {
	var tlsConfig *tls.Config
	if c.IsTLS {
		var err error
		tlsConfig, err = c.cachedTLSConfig()
		if err != nil {
			return false, err
		}
	}
	conn, err := dialAddr(c.Addr, c.Dial, nil, c.DialDualStack, c.IsTLS, tlsConfig, 0, c.WriteTimeout)
	if err != nil {
		return false, err
	}

	// Start reader and writer. After sending CONNECT the writer waits on
	// connectCh until the reader knows the connection is still HTTP.
	connectCh := make(chan struct{}, 1)
	stopW := make(chan struct{})
	doneW := make(chan error)
	go func() {
		doneW <- c.writer(conn, stopW, chs, connectCh)
	}()
	stopR := make(chan struct{})
	doneR := make(chan error)
	go func() {
		doneR <- c.reader(conn, stopR, chs, connectCh)
	}()

	// Wait until reader and writer are stopped
	select {
	case err = <-doneW:
		conn.Close()
		close(stopR)
		<-doneR
	case err = <-doneR:
		conn.Close()
		close(stopW)
		<-doneW
	}

	// Notify pending readers
	for len(chs.chR) > 0 {
		w := <-chs.chR
		w.err = errPipelineConnStopped
		w.done <- struct{}{}
	}

	return true, err
}

func (c *pipelineConnClient) cachedTLSConfig() (*tls.Config, error) {
	c.tlsConfigLock.Lock()
	cfg := c.tlsConfig
	if cfg == nil {
		var err error
		cfg, err = newClientTLSConfig(c.TLSConfig, c.Addr)
		if err != nil {
			c.tlsConfigLock.Unlock()
			return nil, err
		}
		c.tlsConfig = cfg
	}
	c.tlsConfigLock.Unlock()

	return cfg, nil
}

func (c *pipelineConnClient) ensureTLSConfig() error {
	if !c.IsTLS {
		return nil
	}
	_, err := c.cachedTLSConfig()
	return err
}

func (c *pipelineConnClient) writer(
	conn net.Conn, stopCh <-chan struct{}, chs *pipelineConnChannels, connectCh <-chan struct{},
) error {
	writeBufferSize := c.WriteBufferSize
	if writeBufferSize <= 0 {
		writeBufferSize = defaultWriteBufferSize
	}
	bw := bufio.NewWriterSize(conn, writeBufferSize)
	defer bw.Flush()
	chR := chs.chR
	chW := chs.chW
	writeTimeout := c.WriteTimeout

	maxIdleConnDuration := c.MaxIdleConnDuration
	if maxIdleConnDuration <= 0 {
		maxIdleConnDuration = DefaultMaxIdleConnDuration
	}
	maxBatchDelay := c.MaxBatchDelay

	var (
		stopTimer      = time.NewTimer(time.Hour)
		flushTimer     = time.NewTimer(time.Hour)
		flushTimerCh   <-chan time.Time
		instantTimerCh = make(chan time.Time)

		w   *pipelineWork
		err error
	)
	close(instantTimerCh)
	for {
	againChW:
		select {
		case w = <-chW:
			// Fast path: len(chW) > 0
		default:
			// Slow path
			stopTimer.Reset(maxIdleConnDuration)
			select {
			case w = <-chW:
			case <-stopTimer.C:
				if c.canStopPipelineConn(chs) {
					return nil
				}
				goto againChW
			case <-stopCh:
				return nil
			case <-flushTimerCh:
				if err = bw.Flush(); err != nil {
					return err
				}
				flushTimerCh = nil
				goto againChW
			}
		}

		if !w.deadline.IsZero() && time.Since(w.deadline) >= 0 {
			w.err = ErrTimeout
			w.done <- struct{}{}
			continue
		}

		w.resp.ParseNetConn(conn)
		// w.req belongs to the caller once w reaches the reader, so check it
		// now.
		isConnect := w.req.Header.IsConnect()

		if writeTimeout > 0 {
			// Set Deadline every time, since golang has fixed the performance issue
			// See https://github.com/golang/go/issues/15133#issuecomment-271571395 for details
			currentTime := time.Now()
			if err = conn.SetWriteDeadline(currentTime.Add(writeTimeout)); err != nil {
				w.err = err
				w.done <- struct{}{}
				return err
			}
		}
		if err = w.req.Write(bw); err != nil {
			w.err = err
			w.done <- struct{}{}
			return err
		}
		if flushTimerCh == nil && (len(chW) == 0 || len(chR) == cap(chR)) {
			if maxBatchDelay > 0 {
				flushTimer.Reset(maxBatchDelay)
				flushTimerCh = flushTimer.C
			} else {
				flushTimerCh = instantTimerCh
			}
		}

	againChR:
		select {
		case chR <- w:
			// Fast path: len(chR) < cap(chR)
		default:
			// Slow path
			select {
			case chR <- w:
			case <-stopCh:
				w.err = errPipelineConnStopped
				w.done <- struct{}{}
				return nil
			case <-flushTimerCh:
				if err = bw.Flush(); err != nil {
					w.err = err
					w.done <- struct{}{}
					return err
				}
				flushTimerCh = nil
				goto againChR
			}
		}

		if isConnect {
			// A 2xx response turns the connection into a tunnel, so nothing
			// may follow CONNECT until its response is known. Otherwise
			// queued requests, credentials included, would reach the tunnel
			// target.
			if err = bw.Flush(); err != nil {
				return err
			}
			flushTimerCh = nil
			select {
			case <-connectCh:
			case <-stopCh:
				return nil
			}
		}
	}
}

func (c *pipelineConnClient) canStopPipelineConn(chs *pipelineConnChannels) bool {
	c.chLock.Lock()
	canStop := c.chs == chs && chs.users == 0
	c.chLock.Unlock()
	return canStop && len(chs.chR) == 0 && len(chs.chW) == 0
}

func (c *pipelineConnClient) reader(
	conn net.Conn, stopCh <-chan struct{}, chs *pipelineConnChannels, connectCh chan<- struct{},
) error {
	readBufferSize := c.ReadBufferSize
	if readBufferSize <= 0 {
		readBufferSize = defaultReadBufferSize
	}
	br := bufio.NewReaderSize(conn, readBufferSize)
	chR := chs.chR
	readTimeout := c.ReadTimeout

	var (
		w   *pipelineWork
		err error
	)
	for {
		select {
		case w = <-chR:
			// Fast path: len(chR) > 0
		default:
			// Slow path
			select {
			case w = <-chR:
			case <-stopCh:
				return nil
			}
		}

		if readTimeout > 0 {
			// Set Deadline every time, since golang has fixed the performance issue
			// See https://github.com/golang/go/issues/15133#issuecomment-271571395 for details
			currentTime := time.Now()
			if err = conn.SetReadDeadline(currentTime.Add(readTimeout)); err != nil {
				w.err = err
				w.done <- struct{}{}
				return err
			}
		}
		// A response to HEAD carries no body no matter what Content-Length
		// or Transfer-Encoding announce (RFC 9112 section 6.3), and neither
		// does a 2xx response to CONNECT. Reading one here would consume the
		// following pipelined responses as the body, the same reason
		// transport.RoundTrip skips it.
		isConnect := w.req.Header.IsConnect()
		// PipelineClient must consume each response body before reading the
		// next response from the shared connection. Preserve StreamBody's
		// reader API with a buffered stream instead of leaving bytes in br.
		streamBody := w.resp.StreamBody
		w.resp.StreamBody = false
		err = w.resp.readLimitBody(br, c.MaxResponseBodySize, w.req.Header.IsHead(), isConnect, true)
		w.resp.StreamBody = streamBody
		// A body skipped by the caller still has to be consumed: left on the
		// connection, it would be read as the start of the next pipelined
		// response. Drain it without buffering it.
		if err == nil && w.resp.SkipBody {
			err = w.resp.discardBody(br, c.MaxResponseBodySize)
		}
		if err == nil && streamBody && !w.resp.mustSkipBody() {
			w.resp.bodyStream = bytes.NewReader(w.resp.bodyBytes())
		}
		if err != nil {
			w.err = err
			w.done <- struct{}{}
			return err
		}
		if w.resp.StatusCode() == StatusSwitchingProtocols {
			// Stop the writer before handing the response to the caller.
			// Bytes after the 101 belong to the upgraded protocol.
			conn.Close()
			w.done <- struct{}{}
			return nil
		}

		// After a 2xx response to CONNECT the connection is a tunnel, so no
		// further pipelined response can be read from it. Check before
		// signaling done: w may be reused as soon as the caller wakes up.
		//
		// The writer waits after sending CONNECT. Let it go on only if the
		// connection is still HTTP; for a tunnel the worker stops it, and the
		// queued requests are sent on a new connection.
		tunnel := w.resp.isConnectTunnel()
		if isConnect && !tunnel {
			connectCh <- struct{}{}
		}
		w.done <- struct{}{}
		if tunnel {
			return nil
		}
	}
}

func (c *pipelineConnClient) logger() Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return defaultLogger
}

// PendingRequests returns the current number of pending requests pipelined
// to the server.
//
// This number may exceed MaxPendingRequests*MaxConns by up to two times, since
// each connection to the server may keep up to MaxPendingRequests requests
// in the queue before sending them to the server.
//
// This function may be used for balancing load among multiple PipelineClient
// instances.
func (c *PipelineClient) PendingRequests() int {
	c.connClientsLock.Lock()
	n := 0
	for _, cc := range c.connClients {
		n += cc.PendingRequests()
	}
	c.connClientsLock.Unlock()
	return n
}

func (c *pipelineConnClient) PendingRequests() int {
	c.chLock.Lock()
	n := 0
	if c.chs != nil {
		n = len(c.chs.chR) + len(c.chs.chW)
	}
	c.chLock.Unlock()
	return n
}

var errPipelineConnStopped = errors.New("pipeline connection has been stopped")

var errPipelineServerStream = errors.New("cannot send a server-owned request body stream with a pipeline deadline")

var DefaultTransport RoundTripper = &transport{}

type transport struct{}

// clientStreamBody serializes reads and keeps pooled response resources alive
// until an in-flight Read has returned. interrupt must unblock network reads
// without releasing the connection wrapper or reader pools; release performs
// that cleanup afterward.
type clientStreamBody struct {
	reader         io.Reader
	interrupt      func()
	release        func(bool)
	ctxErr         func() error
	closeDelimited bool
	closed         atomic.Bool
	fullyRead      bool
	readLock       sync.Mutex
	closeOnce      sync.Once
}

func (s *clientStreamBody) Read(p []byte) (int, error) {
	if s.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	s.readLock.Lock()
	defer s.readLock.Unlock()
	if s.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	wasFullyRead := s.fullyRead
	n, err := s.reader.Read(p)
	if err != nil && !wasFullyRead && s.ctxErr != nil {
		if ctxErr := s.ctxErr(); ctxErr != nil {
			if !errors.Is(err, io.EOF) || s.closeDelimited {
				return n, ctxErr
			}
		}
	}
	if errors.Is(err, io.EOF) {
		s.fullyRead = true
	}
	return n, err
}

func (s *clientStreamBody) CloseWithError(err error) error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		locked := s.readLock.TryLock()
		discard := err != nil || !locked
		if discard || !s.fullyRead {
			discard = true
			s.interrupt()
		}
		if !locked {
			// The interrupt lets a blocked network Read release readLock.
			s.readLock.Lock()
		}
		defer s.readLock.Unlock()
		s.release(discard)
	})
	return nil
}

func clientDeadline(requestDeadline time.Time, timeout time.Duration) time.Time {
	if timeout > 0 {
		deadline := time.Now().Add(timeout)
		if requestDeadline.IsZero() || deadline.Before(requestDeadline) {
			return deadline
		}
	}
	return requestDeadline
}

// A connection can reach the pool before its TLS handshake. Complete the
// handshake under the first request's deadline before reading its body.
func (cc *clientConn) handshake(deadline time.Time) error {
	conn, ok := cc.c.(interface{ Handshake() error })
	if !ok {
		return nil
	}
	if err := cc.c.SetDeadline(deadline); err != nil {
		return err
	}
	cc.readDeadlineSet = true
	cc.writeDeadlineSet = true
	err := conn.Handshake()
	if x, ok := err.(interface{ Timeout() bool }); ok && x.Timeout() {
		return ErrTimeout
	}
	return err
}

// hasSurplus reports whether br holds data after the end of a response. The
// server then disagrees about where the response ends, so the rest must not be
// taken for the next one. Only complete CRLFs can be ignored.
// See https://www.rfc-editor.org/rfc/rfc9112#section-9.2
func hasSurplus(br *bufio.Reader) bool {
	n := br.Buffered()
	return n > 0 && n != len(strCRLF)*bytes.Count(mustPeekBuffered(br), strCRLF)
}

type contextWatcher struct {
	cancelWatch chan struct{}
	watchDone   chan struct{}
	closed      atomic.Bool
}

//go:noinline
func (w *contextWatcher) stop() bool {
	if w == nil {
		return false
	}
	close(w.cancelWatch)
	<-w.watchDone
	return w.closed.Load()
}

func startContextWatcher(ctx context.Context, conn net.Conn) *contextWatcher {
	if ctx == nil || ctx.Done() == nil {
		return nil
	}
	w := &contextWatcher{
		cancelWatch: make(chan struct{}),
		watchDone:   make(chan struct{}),
	}
	go func() {
		defer close(w.watchDone)
		select {
		case <-ctx.Done():
			w.closed.Store(true)
			_ = conn.Close()
		case <-w.cancelWatch:
		}
	}()
	return w
}

func prepareWriteAndTLS(
	hc *HostClient, cc *clientConn, req *Request, deadline time.Time, watcher *contextWatcher,
) (retry bool, err error) {
	conn := cc.c
	ctx := req.ctx
	hasCallerCtx := ctx != nil
	writeDeadline := deadline
	writeTimeoutWon := false
	if hc.WriteTimeout > 0 {
		tmpWriteDeadline := time.Now().Add(hc.WriteTimeout)
		if writeDeadline.IsZero() || tmpWriteDeadline.Before(writeDeadline) {
			writeDeadline = tmpWriteDeadline
			writeTimeoutWon = true
		}
	}
	hasCertCallback := hc.TLSConfig != nil && hc.TLSConfig.GetClientCertificate != nil
	needHandshake := false
	if cc.firstRequest {
		cc.firstRequest = false
		if hc.IsTLS && (hasCallerCtx || hc.ReadTimeout > 0 || !writeDeadline.IsZero()) {
			needHandshake = true
			if hasCallerCtx || hasCertCallback {
				needHandshake = !tlsHandshakeComplete(conn)
			}
		}
	}
	if needHandshake && !hasCallerCtx && !hasCertCallback && (hc.ReadTimeout > 0 || !writeDeadline.IsZero()) {
		handshakeDeadline := writeDeadline
		if hc.WriteTimeout == 0 {
			handshakeDeadline = clientDeadline(deadline, hc.ReadTimeout)
		}
		if err = cc.handshake(handshakeDeadline); err != nil {
			hc.CloseConn(cc)
			return true, err
		}
		needHandshake = false
	}

	if !writeDeadline.IsZero() || cc.writeDeadlineSet {
		if err = conn.SetWriteDeadline(writeDeadline); err != nil {
			if watcher != nil {
				watcher.stop()
			}
			hc.CloseConn(cc)
			if hasCallerCtx {
				if ctxErr := contextErr(ctx); ctxErr != nil {
					return false, ctxErr
				}
			}
			return true, err
		}
		cc.writeDeadlineSet = !writeDeadline.IsZero()
	}
	if needHandshake && (hasCallerCtx || (hasCertCallback && (hc.ReadTimeout > 0 || !writeDeadline.IsZero()))) {
		handshakeDeadline := writeDeadline
		if hc.WriteTimeout == 0 {
			handshakeDeadline = clientDeadline(deadline, hc.ReadTimeout)
		}
		if !handshakeDeadline.IsZero() || cc.readDeadlineSet {
			if err = conn.SetReadDeadline(handshakeDeadline); err != nil {
				if watcher != nil {
					watcher.stop()
				}
				hc.CloseConn(cc)
				if hasCallerCtx {
					if ctxErr := contextErr(ctx); ctxErr != nil {
						return false, ctxErr
					}
				}
				return true, err
			}
			cc.readDeadlineSet = !handshakeDeadline.IsZero()
		}
		if tlsConn, ok := conn.(interface{ HandshakeContext(context.Context) error }); ok {
			handshakeCtx := ctx
			if handshakeCtx == nil {
				handshakeCtx = context.Background()
			}
			var cancel context.CancelFunc
			if !handshakeDeadline.IsZero() {
				if ctxDeadline, ok := handshakeCtx.Deadline(); !ok || handshakeDeadline.Before(ctxDeadline) {
					handshakeCtx, cancel = context.WithDeadline(handshakeCtx, handshakeDeadline)
				}
			}
			err = tlsConn.HandshakeContext(handshakeCtx)
			handshakeExpired := !handshakeDeadline.IsZero() &&
				(!time.Now().Before(handshakeDeadline) || errors.Is(handshakeCtx.Err(), context.DeadlineExceeded))
			if cancel != nil {
				cancel()
			}
			if err != nil {
				if x, ok := err.(interface{ Timeout() bool }); ok && x.Timeout() {
					if !errors.Is(err, context.DeadlineExceeded) || handshakeExpired {
						if hasCallerCtx && writeTimeoutWon {
							err = ErrTLSHandshakeTimeout
						} else {
							err = ErrTimeout
						}
					}
				} else if errors.Is(err, context.DeadlineExceeded) && handshakeExpired {
					if hasCallerCtx && writeTimeoutWon {
						err = ErrTLSHandshakeTimeout
					} else {
						err = ErrTimeout
					}
				}
				if watcher != nil {
					watcher.stop()
				}
				hc.CloseConn(cc)
				if hasCallerCtx {
					if ctxErr := contextErr(ctx); ctxErr != nil {
						return false, ctxErr
					}
				}
				return true, err
			}
		} else if !handshakeDeadline.IsZero() {
			if err = cc.handshake(handshakeDeadline); err != nil {
				if watcher != nil {
					watcher.stop()
				}
				hc.CloseConn(cc)
				if hasCallerCtx {
					if ctxErr := contextErr(ctx); ctxErr != nil {
						return false, ctxErr
					}
				}
				return true, err
			}
			if !writeDeadline.IsZero() || cc.writeDeadlineSet {
				if err = conn.SetWriteDeadline(writeDeadline); err != nil {
					if watcher != nil {
						watcher.stop()
					}
					hc.CloseConn(cc)
					if hasCallerCtx {
						if ctxErr := contextErr(ctx); ctxErr != nil {
							return false, ctxErr
						}
					}
					return true, err
				}
				cc.writeDeadlineSet = !writeDeadline.IsZero()
			}
		}
	}
	return false, nil
}

//go:noinline
func tlsHandshakeComplete(conn net.Conn) bool {
	if csConn, ok := conn.(interface{ ConnectionState() tls.ConnectionState }); ok {
		return csConn.ConnectionState().HandshakeComplete
	}
	return false
}

func (t *transport) RoundTrip(hc *HostClient, req *Request, resp *Response) (retry bool, err error) {
	customSkipBody := resp.SkipBody
	customStreamBody := resp.StreamBody

	var deadline time.Time
	if req.timeout > 0 {
		deadline = time.Now().Add(req.timeout)
	}
	if req.ctx != nil {
		if ctxDeadline, ok := req.ctx.Deadline(); ok {
			if deadline.IsZero() || ctxDeadline.Before(deadline) {
				deadline = ctxDeadline
			}
		}
	}

	acquireCtx := req.ctx
	hasCallerCtx := acquireCtx != nil
	if acquireCtx == nil {
		acquireCtx = context.Background()
	}
	cc, err := hc.acquireConn(acquireCtx, hasCallerCtx, req.timeout, req.ConnectionClose())
	if err != nil {
		if hasCallerCtx {
			if ctxErr := contextErr(req.ctx); ctxErr != nil {
				return false, ctxErr
			}
		}
		return false, err
	}
	conn := cc.c

	var watcher *contextWatcher
	if hasCallerCtx {
		watcher = startContextWatcher(req.ctx, conn)
	}

	resp.ParseNetConn(conn)

	if retry, err = prepareWriteAndTLS(hc, cc, req, deadline, watcher); err != nil {
		return retry, err
	}

	expired, err := hc.writeRequest(cc, req)
	if err != nil {
		if watcher != nil {
			watcher.stop()
		}
		hc.CloseConn(cc)
		if hasCallerCtx {
			if ctxErr := contextErr(req.ctx); ctxErr != nil {
				return false, ctxErr
			}
		}
		return true, err
	}

	readDeadline := clientDeadline(deadline, hc.ReadTimeout)
	if !readDeadline.IsZero() || cc.readDeadlineSet {
		if err = conn.SetReadDeadline(readDeadline); err != nil {
			if watcher != nil {
				watcher.stop()
			}
			hc.CloseConn(cc)
			if hasCallerCtx {
				if ctxErr := contextErr(req.ctx); ctxErr != nil {
					return false, ctxErr
				}
			}
			return true, err
		}
		cc.readDeadlineSet = !readDeadline.IsZero()
	}

	isHead := req.Header.IsHead()
	if hc.DisableHeaderNamesNormalizing {
		resp.Header.DisableNormalizing()
	}

	br := hc.AcquireReader(conn)
	err = resp.readLimitBody(br, hc.MaxResponseBodySize, isHead, req.Header.IsConnect(), true)
	if err != nil {
		if watcher != nil {
			watcher.stop()
		}
		_ = resp.closeBodyStream(err)
		hc.ReleaseReader(br)
		hc.CloseConn(cc)
		if hasCallerCtx {
			if ctxErr := contextErr(req.ctx); ctxErr != nil {
				return false, ctxErr
			}
		}
		err = clientReadError(err)
		// Retrying the same response won't help if the body exceeds the limit.
		return err != ErrBodyTooLarge, err
	}

	if hasCallerCtx {
		if ctxErr := contextErr(req.ctx); ctxErr != nil {
			if watcher != nil {
				watcher.stop()
			}
			_ = resp.closeBodyStream(ctxErr)
			hc.ReleaseReader(br)
			hc.CloseConn(cc)
			return false, ctxErr
		}
	}

	closeConn := expired || req.ConnectionClose() || resp.ConnectionClose() ||
		resp.StatusCode() == StatusSwitchingProtocols || resp.isConnectTunnel()
	if customSkipBody && !isHead && !resp.Header.mustSkipContentLength() && resp.Header.ContentLength() != 0 {
		// The body of this response was left unread on the connection,
		// so the next response read from it would start inside that body.
		closeConn = true
	}
	if customStreamBody && resp.bodyStream != nil {
		hc.streamResponse(cc, br, resp, closeConn, watcher, contextErrFunc(req.ctx))
		return false, nil
	}
	if watcher != nil && watcher.stop() {
		closeConn = true
	}
	hc.finishResponse(cc, br, nil, closeConn)
	return false, nil
}

// writeRequest writes req to cc and reports whether the connection has reached
// MaxConnDuration. In that case only this write should carry Connection: close.
func (c *HostClient) writeRequest(cc *clientConn, req *Request) (bool, error) {
	expired := false
	if c.MaxConnDuration > 0 && time.Since(cc.createdTime) > c.MaxConnDuration && !req.ConnectionClose() {
		req.SetConnectionClose()
		expired = true
	}

	bw := c.AcquireWriter(cc.c)
	err := req.Write(bw)

	if expired {
		req.Header.ResetConnectionClose()
	}

	if err == nil {
		err = bw.Flush()
	}
	c.ReleaseWriter(bw)

	// Return ErrTimeout on any timeout.
	if x, ok := err.(interface{ Timeout() bool }); ok && x.Timeout() {
		err = ErrTimeout
	}
	return expired, err
}

func clientReadError(err error) error {
	// Return ErrTimeout on any timeout. The header reader only does so
	// for a timeout before the first byte.
	// ErrBrokenChunk has no Unwrap, so look at the error inside it.
	cause := err
	if broken, ok := err.(ErrBrokenChunk); ok {
		cause = broken.error
	}
	// errors.As would allocate its target on every read error.
	if x, ok := errors.AsType[interface {
		error
		Timeout() bool
	}](cause); ok && x.Timeout() {
		err = ErrTimeout
	}
	return err
}

func contextErrFunc(ctx context.Context) func() error {
	if ctx == nil {
		return nil
	}
	return func() error {
		return contextErr(ctx)
	}
}

// streamResponse keeps the reader and connection until the caller closes
// the stream. A body that StreamBodyIf kept buffered never comes here.
func (c *HostClient) streamResponse(
	cc *clientConn, br *bufio.Reader, resp *Response,
	closeConn bool, watcher *contextWatcher, bodyCtxErr func() error,
) {
	rs := resp.bodyStream.(*requestStream) //nolint:forcetypeassert
	conn := cc.c
	resp.bodyStream = &clientStreamBody{
		reader:         rs,
		ctxErr:         bodyCtxErr,
		closeDelimited: rs.contentLength == -2,
		fullyRead:      rs.contentLength == 0,
		interrupt: func() {
			_ = conn.Close()
		},
		release: func(discard bool) {
			if watcher != nil && watcher.stop() {
				discard = true
			}
			// The caller may have requested a close while reading the body.
			c.finishResponse(cc, br, rs, closeConn || discard || resp.ConnectionClose())
		},
	}
}

// Check for surplus bytes before returning the reader to its pool. A
// stream's release callback runs only after any in-flight Read has stopped.
func (c *HostClient) finishResponse(cc *clientConn, br *bufio.Reader, rs *requestStream, closeConn bool) {
	closeConn = closeConn || hasSurplus(br)
	c.ReleaseReader(br)
	if rs != nil {
		releaseRequestStream(rs)
	}
	if closeConn {
		c.CloseConn(cc)
	} else {
		c.releaseConn(cc)
	}
}
