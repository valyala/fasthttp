package fasthttp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"sync"
)

// AcquireURI returns an empty URI instance from the pool.
//
// Release the URI with ReleaseURI after the URI is no longer needed.
// This allows reducing GC load.
func AcquireURI() *URI {
	return uriPool.Get().(*URI) //nolint:forcetypeassert
}

// ReleaseURI releases the URI acquired via AcquireURI.
//
// The released URI mustn't be used after releasing it, otherwise data races
// may occur.
func ReleaseURI(u *URI) {
	u.Reset()
	uriPool.Put(u)
}

var uriPool = &sync.Pool{
	New: func() any {
		return &URI{}
	},
}

// URI represents URI :) .
//
// It is forbidden copying URI instances. Create new instance and use CopyTo
// instead.
//
// URI instance MUST NOT be used from concurrently running goroutines.
type URI struct {
	noCopy noCopy

	queryArgs Args

	pathOriginal []byte
	scheme       []byte
	path         []byte
	queryString  []byte
	hash         []byte
	host         []byte

	fullURI    []byte
	requestURI []byte

	username        []byte
	password        []byte
	parsedQueryArgs bool

	// parseErr is set while the uri is unusable because parsing it failed.
	// It is copied with the uri, so that a Request returns it for a copy too.
	parseErr error
	// hostFailed is set when the host alone made parsing fail. The rest of
	// the uri is parsed then, so replacing the host makes the uri usable.
	hostFailed bool

	// Preserve an explicit empty query through parsing and updates. An empty
	// fragment in a redirect prevents inheritance of the original fragment.
	forceQuery bool
	forceHash  bool

	// parseHost memo: identical authority bytes parse to identical output.
	// Survives Reset so keep-alive requests skip the host validation. Only
	// authorities that could be real are kept, so a huge Host is not retained.
	hostRaw    []byte
	hostParsed []byte

	// Path values are sent as-is without normalization.
	//
	// Disabled path normalization may be useful for proxying incoming requests
	// to servers that are expecting paths to be forwarded as-is.
	//
	// By default path values are normalized, i.e.
	// extra slashes are removed, special characters are encoded.
	DisablePathNormalizing bool
}

// CopyTo copies uri contents to dst.
func (u *URI) CopyTo(dst *URI) {
	dst.Reset()
	dst.pathOriginal = append(dst.pathOriginal, u.pathOriginal...)
	dst.scheme = append(dst.scheme, u.scheme...)
	dst.path = append(dst.path, u.path...)
	dst.queryString = append(dst.queryString, u.queryString...)
	dst.hash = append(dst.hash, u.hash...)
	dst.host = append(dst.host, u.host...)
	dst.username = append(dst.username, u.username...)
	dst.password = append(dst.password, u.password...)
	dst.hostRaw = append(dst.hostRaw[:0], u.hostRaw...)
	dst.hostParsed = append(dst.hostParsed[:0], u.hostParsed...)

	u.queryArgs.CopyTo(&dst.queryArgs)
	dst.parsedQueryArgs = u.parsedQueryArgs
	dst.parseErr = u.parseErr
	dst.hostFailed = u.hostFailed
	dst.forceQuery = u.forceQuery
	dst.forceHash = u.forceHash
	dst.DisablePathNormalizing = u.DisablePathNormalizing

	// fullURI and requestURI shouldn't be copied, since they are created
	// from scratch on each FullURI() and RequestURI() call.
}

// Hash returns URI hash, i.e. qwe of http://aaa.com/foo/bar?baz=123#qwe .
//
// The returned bytes are valid until the next URI method call.
func (u *URI) Hash() []byte {
	return u.hash
}

// SetHash sets URI hash.
func (u *URI) SetHash(hash string) {
	u.forceHash = false
	u.hash = append(u.hash[:0], hash...)
}

// SetHashBytes sets URI hash.
func (u *URI) SetHashBytes(hash []byte) {
	u.forceHash = false
	u.hash = append(u.hash[:0], hash...)
}

// Username returns URI username
//
// Parse decodes percent-encoded characters in it.
//
// The returned bytes are valid until the next URI method call.
func (u *URI) Username() []byte {
	return u.username
}

// SetUsername sets URI username.
func (u *URI) SetUsername(username string) {
	u.username = append(u.username[:0], username...)
}

// SetUsernameBytes sets URI username.
func (u *URI) SetUsernameBytes(username []byte) {
	u.username = append(u.username[:0], username...)
}

// Password returns URI password.
//
// Parse decodes percent-encoded characters in it.
//
// The returned bytes are valid until the next URI method call.
func (u *URI) Password() []byte {
	return u.password
}

// SetPassword sets URI password.
func (u *URI) SetPassword(password string) {
	u.password = append(u.password[:0], password...)
}

// SetPasswordBytes sets URI password.
func (u *URI) SetPasswordBytes(password []byte) {
	u.password = append(u.password[:0], password...)
}

// QueryString returns URI query string,
// i.e. baz=123 of http://aaa.com/foo/bar?baz=123#qwe .
//
// The returned bytes are valid until the next URI method call.
func (u *URI) QueryString() []byte {
	return u.queryString
}

// SetQueryString sets URI query string.
func (u *URI) SetQueryString(queryString string) {
	u.forceQuery = false
	u.queryString = append(u.queryString[:0], queryString...)
	u.parsedQueryArgs = false
}

// SetQueryStringBytes sets URI query string.
func (u *URI) SetQueryStringBytes(queryString []byte) {
	u.forceQuery = false
	u.queryString = append(u.queryString[:0], queryString...)
	u.parsedQueryArgs = false
}

// Path returns URI path, i.e. /foo/bar of http://aaa.com/foo/bar?baz=123#qwe .
//
// The returned path starts with a slash and is always urldecoded and normalized,
// i.e. '//f%20obar/baz/../zzz' becomes '/f obar/zzz'.
//
// The returned bytes are valid until the next URI method call.
func (u *URI) Path() []byte {
	path := u.path
	if len(path) == 0 {
		path = strSlash
	}
	return path
}

// SetPath sets URI path.
func (u *URI) SetPath(path string) {
	u.pathOriginal = append(u.pathOriginal[:0], path...)
	u.path = normalizePath(u.path, u.pathOriginal)
}

// SetPathBytes sets URI path.
func (u *URI) SetPathBytes(path []byte) {
	u.pathOriginal = append(u.pathOriginal[:0], path...)
	u.path = normalizePath(u.path, u.pathOriginal)
}

// PathOriginal returns the original path from requestURI passed to URI.Parse().
//
// The returned bytes are valid until the next URI method call.
func (u *URI) PathOriginal() []byte {
	return u.pathOriginal
}

// Scheme returns URI scheme, i.e. http of http://aaa.com/foo/bar?baz=123#qwe .
//
// Returned scheme is always lowercased.
//
// The returned bytes are valid until the next URI method call.
func (u *URI) Scheme() []byte {
	scheme := u.scheme
	if len(scheme) == 0 {
		scheme = strHTTP
	}
	return scheme
}

// SetScheme sets URI scheme, i.e. http, https, ftp, etc.
func (u *URI) SetScheme(scheme string) {
	u.scheme = append(u.scheme[:0], scheme...)
	lowercaseBytes(u.scheme)
}

// SetSchemeBytes sets URI scheme, i.e. http, https, ftp, etc.
func (u *URI) SetSchemeBytes(scheme []byte) {
	u.scheme = append(u.scheme[:0], scheme...)
	lowercaseBytes(u.scheme)
}

func (u *URI) isHTTPS() bool {
	return bytes.Equal(u.scheme, strHTTPS)
}

func (u *URI) isHTTP() bool {
	return len(u.scheme) == 0 || bytes.Equal(u.scheme, strHTTP)
}

// Reset clears uri.
func (u *URI) Reset() {
	u.pathOriginal = u.pathOriginal[:0]
	u.scheme = u.scheme[:0]
	u.path = u.path[:0]
	u.queryString = u.queryString[:0]
	u.hash = u.hash[:0]
	u.username = u.username[:0]
	u.password = u.password[:0]

	u.host = u.host[:0]
	u.queryArgs.Reset()
	u.parsedQueryArgs = false
	u.parseErr = nil
	u.hostFailed = false
	u.forceQuery = false
	u.forceHash = false
	u.DisablePathNormalizing = false

	// There is no need in u.fullURI = u.fullURI[:0], since full uri
	// is calculated on each call to FullURI().

	// There is no need in u.requestURI = u.requestURI[:0], since requestURI
	// is calculated on each call to RequestURI().
}

// Host returns host part, i.e. aaa.com of http://aaa.com/foo/bar?baz=123#qwe .
//
// Host is always lowercased.
//
// The returned bytes are valid until the next URI method call.
func (u *URI) Host() []byte {
	return u.host
}

// SetHost sets host for the uri.
func (u *URI) SetHost(host string) {
	u.host = append(u.host[:0], host...)
	lowercaseBytes(u.host)
	u.hostReplaced()
}

// SetHostBytes sets host for the uri.
func (u *URI) SetHostBytes(host []byte) {
	u.host = append(u.host[:0], host...)
	lowercaseBytes(u.host)
	u.hostReplaced()
}

// hostReplaced makes the uri usable again if the host alone made parsing fail.
func (u *URI) hostReplaced() {
	if u.hostFailed {
		u.hostFailed = false
		u.parseErr = nil
	}
}

// maxMemoizedHostLen bounds the authority memo; a real authority is far
// shorter, and a longer one is not worth retaining twice.
const maxMemoizedHostLen = 256

var ErrorInvalidURI = errors.New("fasthttp: invalid uri")

// Parse initializes URI from the given host and uri.
//
// host may be nil. In this case uri must contain fully qualified uri,
// i.e. with scheme and host. http is assumed if scheme is omitted.
//
// If host is non-empty, a uri starting with "/" is an origin-form request
// target and uses the supplied host.
func (u *URI) Parse(host, uri []byte) error {
	u.parseErr = u.parse(host, uri, false)
	return u.parseErr
}

func (u *URI) parse(host, uri []byte, isTLS bool) error {
	u.Reset()

	// Origin-form root with a repeated Host is the steady state of
	// keep-alive traffic; everything is memoized.
	if len(host) != 0 && len(uri) == 1 && uri[0] == '/' && bytes.Equal(host, u.hostRaw) {
		u.host = append(u.host[:0], u.hostParsed...)
		u.pathOriginal = append(u.pathOriginal[:0], '/')
		u.path = append(u.path[:0], '/')
		if isTLS {
			u.SetSchemeBytes(strHTTPS)
		}
		return nil
	}

	if stringContainsCTLByte(uri) {
		return ErrorInvalidURI
	}

	originForm := len(uri) > 0 && uri[0] == '/'
	if len(host) == 0 || (!originForm && bytes.Contains(uri, strColonSlashSlash)) {
		scheme, newHost, newURI := splitHostURI(host, uri)
		if len(scheme) > 0 && !isValidScheme(scheme) {
			return fmt.Errorf("invalid scheme %q", scheme)
		}
		u.SetSchemeBytes(scheme)
		host = newHost
		uri = newURI
	}

	if isTLS {
		u.SetSchemeBytes(strHTTPS)
	}

	if bytes.IndexByte(host, '@') >= 0 {
		n := bytes.LastIndexByte(host, '@')
		auth := host[:n]
		if !validUserinfo(auth) {
			return ErrorInvalidURI
		}
		host = host[n+1:]

		username, password, _ := bytes.Cut(auth, strColon)
		if bytes.IndexByte(auth, '%') < 0 {
			u.username = append(u.username[:0], username...)
			u.password = append(u.password[:0], password...)
		} else {
			u.username = decodeArgAppendNoPlus(u.username[:0], username)
			u.password = decodeArgAppendNoPlus(u.password[:0], password)
		}
	}

	var hostErr error
	if len(host) != 0 && bytes.Equal(host, u.hostRaw) {
		u.host = append(u.host[:0], u.hostParsed...)
	} else {
		// The key is taken before parseHost rewrites u.host in place, which
		// host may alias, and dropped again unless the parse succeeds.
		memo := len(host) <= maxMemoizedHostLen
		u.hostRaw = u.hostRaw[:0]
		if memo {
			u.hostRaw = append(u.hostRaw, host...)
		}
		u.host = append(u.host, host...)
		parsedHost, err := parseHost(u.host)
		if err != nil {
			// The path and the query are still parsed, so that nothing of
			// the uri is lost when the caller replaces the host.
			u.hostRaw = u.hostRaw[:0]
			u.hostFailed = true
			hostErr = err
		} else {
			u.host = parsedHost
			lowercaseBytes(u.host)
			u.hostParsed = u.hostParsed[:0]
			if memo {
				u.hostParsed = append(u.hostParsed, u.host...)
			}
		}
	}

	b := uri
	queryIndex := bytes.IndexByte(b, '?')
	fragmentIndex := bytes.IndexByte(b, '#')
	// Ignore query in fragment part
	if fragmentIndex >= 0 && queryIndex > fragmentIndex {
		queryIndex = -1
	}

	if queryIndex < 0 && fragmentIndex < 0 {
		u.pathOriginal = append(u.pathOriginal, b...)
		u.path = normalizePath(u.path, u.pathOriginal)
		return hostErr
	}

	if queryIndex >= 0 {
		// Path is everything up to the start of the query
		u.pathOriginal = append(u.pathOriginal, b[:queryIndex]...)
		u.path = normalizePath(u.path, u.pathOriginal)

		if fragmentIndex < 0 {
			u.queryString = append(u.queryString, b[queryIndex+1:]...)
		} else {
			u.queryString = append(u.queryString, b[queryIndex+1:fragmentIndex]...)
			u.hash = append(u.hash, b[fragmentIndex+1:]...)
			u.forceHash = len(u.hash) == 0
		}
		u.forceQuery = len(u.queryString) == 0
		return hostErr
	}

	// fragmentIndex >= 0 && queryIndex < 0
	// Path is up to the start of fragment
	u.pathOriginal = append(u.pathOriginal, b[:fragmentIndex]...)
	u.path = normalizePath(u.path, u.pathOriginal)
	u.hash = append(u.hash, b[fragmentIndex+1:]...)
	u.forceHash = len(u.hash) == 0

	return hostErr
}

func validUserinfo(userinfo []byte) bool {
	for _, c := range userinfo {
		switch {
		case 'A' <= c && c <= 'Z':
			continue
		case 'a' <= c && c <= 'z':
			continue
		case '0' <= c && c <= '9':
			continue
		}
		switch c {
		case '-', '.', '_', ':', '~', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', '%', '@':
			continue
		default:
			return false
		}
	}
	return true
}

func isValidScheme(scheme []byte) bool {
	if len(scheme) == 0 {
		return false
	}
	first := scheme[0]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') {
		return false
	}
	for i := 1; i < len(scheme); i++ {
		c := scheme[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') {
			continue
		}
		switch c {
		case '+', '-', '.':
			continue
		}
		return false
	}
	return true
}

// isAuthorityDelimiter reports whether the "//" at index n in uri introduces an
// authority. Per RFC 3986 that is only the case for a network-path reference,
// which starts with "//", or when the "//" is preceded by a scheme and a colon.
// Anywhere else the "//" belongs to a path or to a query, so "a//b" is a
// relative path and not scheme "a" with host "b".
func isAuthorityDelimiter(uri []byte, n int) bool {
	if n == 0 {
		return true
	}
	return uri[n-1] == ':' && isValidScheme(uri[:n-1])
}

// parseHost parses host as an authority without user
// information. That is, as host[:port].
//
// Based on https://github.com/golang/go/blob/8ac5cbe05d61df0a7a7c9a38ff33305d4dcfea32/src/net/url/url.go#L619
//
// The host is parsed and unescaped in place overwriting the contents of the host parameter.
func parseHost(host []byte) ([]byte, error) {
	if len(host) > 0 && host[0] == '[' {
		// Parse an IP-Literal in RFC 3986 and RFC 6874.
		// E.g., "[fe80::1]", "[fe80::1%25en0]", "[fe80::1]:80".
		i := bytes.LastIndexByte(host, ']')
		if i < 0 {
			return nil, errors.New("missing ']' in host")
		}
		colonPort := host[i+1:]
		if !validOptionalPort(colonPort) {
			return nil, fmt.Errorf("invalid port %q after host", colonPort)
		}

		// RFC 6874 defines that %25 (%-encoded percent) introduces
		// the zone identifier, and the zone identifier can use basically
		// any %-encoding it likes. That's different from the host, which
		// can only %-encode non-ASCII bytes.
		// We do impose some restrictions on the zone, to avoid stupidity
		// like newlines.
		zone := bytes.Index(host[:i], []byte("%25"))
		if zone >= 0 {
			host1, err := unescape(host[:zone], encodeHost)
			if err != nil {
				return nil, err
			}
			host2, err := unescape(host[zone:i], encodeZone)
			if err != nil {
				return nil, err
			}
			host3, err := unescape(host[i:], encodeHost)
			if err != nil {
				return nil, err
			}
			host1 = append(host1, host2...)
			host1 = append(host1, host3...)
			if err = validateIPv6Literal(host1); err != nil {
				return nil, err
			}
			return host1, nil
		}
	} else {
		if bytes.IndexByte(host, '[') >= 0 || bytes.IndexByte(host, ']') >= 0 {
			return nil, fmt.Errorf("invalid host %q", host)
		}

		if i := bytes.IndexByte(host, ':'); i != -1 {
			if bytes.IndexByte(host[i+1:], ':') != -1 {
				return nil, fmt.Errorf("invalid host %q with multiple port delimiters", host)
			}

			colonPort := host[i:]
			if !validOptionalPort(colonPort) {
				return nil, fmt.Errorf("invalid port %q after host", colonPort)
			}
		}
	}

	var err error
	if host, err = unescape(host, encodeHost); err != nil {
		return nil, err
	}
	if err = validateIPv6Literal(host); err != nil {
		return nil, err
	}
	return host, nil
}

type encoding int

const (
	encodeHost encoding = 1 + iota
	encodeZone
)

type EscapeError string

func (e EscapeError) Error() string {
	return "invalid url escape " + strconv.Quote(string(e))
}

type InvalidHostError string

func (e InvalidHostError) Error() string {
	return "invalid character " + strconv.Quote(string(e)) + " in host name"
}

// unescape unescapes a string; the mode specifies
// which section of the URL string is being unescaped.
//
// Based on https://github.com/golang/go/blob/8ac5cbe05d61df0a7a7c9a38ff33305d4dcfea32/src/net/url/url.go#L199
//
// Unescapes in place overwriting the contents of s and returning it.
func unescape(s []byte, mode encoding) ([]byte, error) {
	// Count %, check that they're well-formed.
	n := 0
	checkHost := mode == encodeHost || mode == encodeZone
	for i := 0; i < len(s); {
		switch s[i] {
		case '%':
			n++
			if i+2 >= len(s) || !ishex(s[i+1]) || !ishex(s[i+2]) {
				s = s[i:]
				if len(s) > 3 {
					s = s[:3]
				}
				return nil, EscapeError(s)
			}
			// Per https://tools.ietf.org/html/rfc3986#page-21
			// in the host component %-encoding can only be used
			// for non-ASCII bytes.
			// But https://tools.ietf.org/html/rfc6874#section-2
			// introduces %25 being allowed to escape a percent sign
			// in IPv6 scoped-address literals. Yay.
			if mode == encodeHost && unhex(s[i+1]) < 8 && !bytes.Equal(s[i:i+3], []byte("%25")) {
				return nil, EscapeError(s[i : i+3])
			}
			if mode == encodeZone {
				// RFC 6874 says basically "anything goes" for zone identifiers
				// and that even non-ASCII can be redundantly escaped,
				// but it seems prudent to restrict %-escaped bytes here to those
				// that are valid host name bytes in their unescaped form.
				// That is, you can use escaping in the zone identifier but not
				// to introduce bytes you couldn't just write directly.
				// But Windows puts spaces here! Yay.
				v := unhex(s[i+1])<<4 | unhex(s[i+2])
				if !bytes.Equal(s[i:i+3], []byte("%25")) && v != ' ' && shouldEscape(v, encodeHost) {
					return nil, EscapeError(s[i : i+3])
				}
			}
			i += 3
		default:
			if checkHost && hostShouldEscapeTable[s[i]] != 0 {
				return nil, InvalidHostError(s[i : i+1])
			}
			i++
		}
	}

	if n == 0 {
		return s, nil
	}

	t := s[:0]
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '%':
			t = append(t, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
		default:
			t = append(t, s[i])
		}
	}
	return t, nil
}

// Return true if the specified character should be escaped when
// appearing in a URL string, according to RFC 3986.
//
// Please be informed that for now shouldEscape does not check all
// reserved characters correctly. See https://github.com/golang/go/issues/5684.
//
// Based on https://github.com/golang/go/blob/8ac5cbe05d61df0a7a7c9a38ff33305d4dcfea32/src/net/url/url.go#L100
func shouldEscape(c byte, mode encoding) bool {
	// §2.3 Unreserved characters (alphanum)
	if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' {
		return false
	}

	if mode == encodeHost || mode == encodeZone {
		// §3.2.2 Host allows
		//	sub-delims = "!" / "$" / "&" / "'" / "(" / ")" / "*" / "+" / "," / ";" / "="
		// as part of reg-name.
		// We add : because we include :port as part of host.
		// We add [ ] because we include [ipv6]:port as part of host.
		// We add < > because they're the only characters left that
		// we could possibly allow, and Parse will reject them if we
		// escape them (because hosts can't use %-encoding for
		// ASCII bytes).
		switch c {
		case '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', ':', '[', ']', '<', '>', '"':
			return false
		}
	}

	if c == '-' || c == '_' || c == '.' || c == '~' { // §2.3 Unreserved characters (mark)
		return false
	}

	// Everything else must be escaped.
	return true
}

func ishex(c byte) bool {
	return hex2intTable[c] < 16
}

func unhex(c byte) byte {
	return hex2intTable[c] & 15
}

// validOptionalPort reports whether port is either an empty string
// or matches /^:\d*$/.
func validOptionalPort(port []byte) bool {
	if len(port) == 0 {
		return true
	}
	if port[0] != ':' {
		return false
	}
	for _, b := range port[1:] {
		if b < '0' || b > '9' {
			return false
		}
	}
	return true
}

// removeSegments removes every occurrence of p from b, leaving p[0] behind,
// and returns the result written over b.
//
// Removing one occurrence can expose another that ends where it did, so the
// bytes already written are rechecked after every one. That keeps the whole
// rewrite to a single pass: removing an occurrence used to move everything
// behind it, which costs O(len(b)^2) for a path built out of nothing but p.
func removeSegments(b, p []byte) []byte {
	n := bytes.Index(b, p)
	if n < 0 {
		return b
	}
	last := p[len(p)-1]
	w := n
	for r := n; r < len(b); r++ {
		b[w] = b[r]
		w++
		for w >= len(p) && b[w-1] == last && bytes.Equal(b[w-len(p):w], p) {
			w -= len(p) - 1
		}
	}
	return b[:w]
}

// removeParentSegments removes every occurrence of p from b together with the
// path segment in front of it, and returns the result written over b.
//
// Single pass for the same reason as removeSegments. Each parent lookup walks
// back over a segment that the removal then drops, so the lookups add up to
// one more pass over b.
func removeParentSegments(b, p []byte) []byte {
	n := bytes.Index(b, p)
	if n < 0 {
		return b
	}
	last := p[len(p)-1]
	w := n
	for r := n; r < len(b); r++ {
		b[w] = b[r]
		w++
		for w >= len(p) && b[w-1] == last && bytes.Equal(b[w-len(p):w], p) {
			w = max(bytes.LastIndexByte(b[:w-len(p)], '/'), 0)
			w++
		}
	}
	return b[:w]
}

func addLeadingSlash(dst, src []byte) []byte {
	if len(src) == 0 || src[0] != '/' {
		dst = append(dst, '/')
	}
	return dst
}

func normalizePath(dst, src []byte) []byte {
	if len(src) == 1 && src[0] == '/' {
		return append(dst[:0], '/')
	}
	dst = addLeadingSlash(dst[:0], src)
	dst = decodeArgAppendNoPlus(dst, src)

	// remove duplicate slashes
	b := removeSegments(dst, strSlashSlash)

	// Every dot segment starts with a separator followed by a dot, so a path
	// without one has none to remove. A dot elsewhere, as in "/file.txt",
	// doesn't need the scans for segments that cannot be there.
	i := bytes.IndexByte(b, '.')
	if i < 0 {
		return b
	}
	if rest := b[max(i-1, 0):]; !bytes.Contains(rest, strSlashDot) &&
		(filepath.Separator != '\\' || !bytes.Contains(rest, strBackSlashDot)) {
		return b
	}
	return removeDotSegments(b)
}

// removeDotSegments removes the "." and ".." segments from path b and returns
// the result written over b.
func removeDotSegments(b []byte) []byte {
	if filepath.Separator == '\\' && bytes.IndexByte(b, '\\') >= 0 {
		return removeWindowsDotSegments(b)
	}

	// remove /./ parts
	b = removeSegments(b, strSlashDotSlash)

	// remove /foo/../ parts
	b = removeParentSegments(b, strSlashDotDotSlash)

	// remove trailing /foo/..
	n := bytes.LastIndex(b, strSlashDotDot)
	if n >= 0 && n+len(strSlashDotDot) == len(b) {
		nn := bytes.LastIndexByte(b[:n], '/')
		if nn < 0 {
			return append(b[:0], strSlash...)
		}
		b = b[:nn+1]
	}

	// remove trailing /. , which denotes the current directory and so leaves
	// the trailing slash behind. See RFC 3986 section 5.2.4 step 2B.
	if bytes.HasSuffix(b, strSlashDot) {
		b = b[:len(b)-1]
	}

	return b
}

// removeWindowsDotSegments resolves both kinds of separator in the same pass.
// Keep the original separators between surviving segments.
func removeWindowsDotSegments(b []byte) []byte {
	isSeparator := func(c byte) bool { return c == '/' || c == '\\' }

	// normalizePath provides a leading slash. Keep it even if a parent
	// segment would otherwise walk above the root.
	w := 1
	for r := 1; r < len(b); {
		end := r
		for end < len(b) && !isSeparator(b[end]) {
			end++
		}
		switch string(b[r:end]) {
		case "..":
			for w > 1 && isSeparator(b[w-1]) {
				w--
			}
			for w > 1 && !isSeparator(b[w-1]) {
				w--
			}
		case ".":
			// Keep the separator already written before this segment.
		default:
			if end < len(b) {
				end++
			}
			w += copy(b[w:], b[r:end])
			r = end
			continue
		}
		for end < len(b) && isSeparator(b[end]) {
			end++
		}
		r = end
	}
	return b[:w]
}

// RequestURI returns RequestURI - i.e. URI without Scheme and Host.
func (u *URI) RequestURI() []byte {
	return u.requestURIBytes(u.DisablePathNormalizing)
}

// requestURIBytes is like RequestURI, with path normalization disabled
// whenever disablePathNormalizing is set, whatever u.DisablePathNormalizing
// holds.
func (u *URI) requestURIBytes(disablePathNormalizing bool) []byte {
	var dst []byte
	if disablePathNormalizing {
		dst = u.requestURI[:0]
		path := u.PathOriginal()
		if len(path) == 0 {
			path = strSlash
		}
		dst = append(dst, path...)
	} else {
		dst = appendQuotedPath(u.requestURI[:0], u.Path())
	}
	u.requestURI = u.appendQueryString(dst)
	return u.requestURI
}

// appendQueryString appends '?' and the query string to dst, with the changes
// made through QueryArgs, if there is a query.
func (u *URI) appendQueryString(dst []byte) []byte {
	if u.parsedQueryArgs {
		if u.queryArgs.Len() > 0 || u.forceQuery {
			dst = append(dst, '?')
			dst = u.queryArgs.AppendBytes(dst)
		}
	} else if len(u.queryString) > 0 || u.forceQuery {
		dst = append(dst, '?')
		dst = append(dst, u.queryString...)
	}
	return dst
}

// LastPathSegment returns the last part of uri path after '/'.
//
// Examples:
//
//   - For /foo/bar/baz.html path returns baz.html.
//   - For /foo/bar/ returns empty byte slice.
//   - For /foobar.js returns foobar.js.
//
// The returned bytes are valid until the next URI method call.
func (u *URI) LastPathSegment() []byte {
	path := u.Path()
	n := bytes.LastIndexByte(path, '/')
	if n < 0 {
		return path
	}
	return path[n+1:]
}

// Update updates uri.
//
// The following newURI types are accepted:
//
//   - Absolute, i.e. http://foobar.com/aaa/bb?cc . In this case the original
//     uri is replaced by newURI.
//   - Absolute without scheme, i.e. //foobar.com/aaa/bb?cc. In this case
//     the original scheme is preserved.
//   - Missing host, i.e. /aaa/bb?cc . In this case only RequestURI part
//     of the original uri is replaced.
//   - Relative path, i.e.  xx?yy=abc . In this case the original RequestURI
//     is updated according to the new relative path.
func (u *URI) Update(newURI string) {
	u.UpdateBytes(s2b(newURI))
}

// UpdateBytes updates uri.
//
// The following newURI types are accepted:
//
//   - Absolute, i.e. http://foobar.com/aaa/bb?cc . In this case the original
//     uri is replaced by newURI.
//   - Absolute without scheme, i.e. //foobar.com/aaa/bb?cc. In this case
//     the original scheme is preserved.
//   - Missing host, i.e. /aaa/bb?cc . In this case only RequestURI part
//     of the original uri is replaced.
//   - Relative path, i.e.  xx?yy=abc . In this case the original RequestURI
//     is updated according to the new relative path.
//
// A newURI that can't be parsed is not reported and leaves u in an
// unspecified state. Use UpdateBytesErr to get the error.
func (u *URI) UpdateBytes(newURI []byte) {
	u.requestURI, _ = u.updateBytes(newURI, u.requestURI)
}

// UpdateBytesErr is like UpdateBytes, but returns the error that makes newURI
// unusable instead of dropping it.
//
// The error is the one Parse returns for the uri newURI resolves to. A newURI
// holding a control character is rejected with ErrorInvalidURI whichever of
// the forms listed on UpdateBytes it has, including the ones that only change
// the query string or the hash.
//
// As with Parse, u holds no usable uri after an error.
func (u *URI) UpdateBytesErr(newURI []byte) error {
	if stringContainsCTLByte(newURI) {
		return ErrorInvalidURI
	}
	var err error
	u.requestURI, err = u.updateBytes(newURI, u.requestURI)
	return err
}

func (u *URI) updateBytes(newURI, buf []byte) ([]byte, error) {
	if len(newURI) == 0 {
		return buf, nil
	}

	n := bytes.Index(newURI, strSlashSlash)
	if n >= 0 && isAuthorityDelimiter(newURI, n) {
		// absolute uri
		var b [32]byte
		schemeOriginal := b[:0]
		if len(u.scheme) > 0 {
			schemeOriginal = append([]byte(nil), u.scheme...)
		}
		if err := u.parseUpdate(newURI); err != nil {
			return nil, err
		}
		if len(schemeOriginal) > 0 && len(u.scheme) == 0 {
			u.scheme = append(u.scheme[:0], schemeOriginal...)
		}
		return buf, nil
	}

	// A reference with the same scheme as the base and no "//", e.g. "http:g",
	// is relative. That's the non-strict mode of RFC 3986, section 5.2.2,
	// which browsers follow too.
	if scheme := u.Scheme(); len(newURI) > len(scheme) && newURI[len(scheme)] == ':' &&
		bytes.EqualFold(newURI[:len(scheme)], scheme) {
		newURI = newURI[len(scheme)+1:]
		if len(newURI) == 0 {
			return buf, nil
		}
	}

	if newURI[0] == '/' {
		// uri without host
		buf = u.appendSchemeHost(buf[:0])
		buf = append(buf, newURI...)
		if err := u.parseUpdateKeepUserinfo(buf); err != nil {
			return nil, err
		}
		return buf, nil
	}

	// relative path
	switch newURI[0] {
	case '?':
		// query string update, optionally followed by a fragment
		if n := bytes.IndexByte(newURI, '#'); n >= 0 {
			u.SetQueryStringBytes(newURI[1:n])
			u.SetHashBytes(newURI[n+1:])
			u.forceHash = n == len(newURI)-1
		} else {
			u.SetQueryStringBytes(newURI[1:])
		}
		u.forceQuery = len(u.queryString) == 0
		return append(buf[:0], u.FullURI()...), nil
	case '#':
		// update only hash
		u.SetHashBytes(newURI[1:])
		u.forceHash = true
		return append(buf[:0], u.FullURI()...), nil
	default:
		// update the last path part after the slash
		path := u.Path()
		if u.DisablePathNormalizing {
			path = u.PathOriginal()
			if len(path) == 0 {
				path = strSlash
			}
		}
		n = bytes.LastIndexByte(path, '/')
		buf = u.appendSchemeHost(buf[:0])
		// SetPath also accepts paths without a leading slash.
		if path[0] != '/' {
			buf = append(buf, '/')
		}
		if u.DisablePathNormalizing {
			buf = append(buf, path[:n+1]...)
		} else {
			buf = appendQuotedPath(buf, path[:n+1])
		}
		buf = append(buf, newURI...)
		if err := u.parseUpdateKeepUserinfo(buf); err != nil {
			return nil, err
		}
		return buf, nil
	}
}

// Parse resets the URI, but updating its path must preserve the caller's
// choice of how to write it and resolve subsequent relative references.
func (u *URI) parseUpdate(uri []byte) error {
	disablePathNormalizing := u.DisablePathNormalizing
	err := u.Parse(nil, uri)
	u.DisablePathNormalizing = disablePathNormalizing
	if disablePathNormalizing && bytes.Contains(u.pathOriginal, strSlashDot) {
		// Resolve literal dot segments before decoding escaped slashes.
		u.pathOriginal = removeDotSegments(u.pathOriginal)
		u.path = normalizePath(u.path, u.pathOriginal)
	}
	return err
}

// parseUpdateKeepUserinfo is parseUpdate for a uri built from u's own scheme
// and host. Such a uri has no userinfo to parse, and a reference without an
// authority keeps the one of its base (RFC 3986, section 5.2.2).
func (u *URI) parseUpdateKeepUserinfo(uri []byte) error {
	if len(u.username) == 0 && len(u.password) == 0 {
		return u.parseUpdate(uri)
	}
	username, password := u.username, u.password
	u.username, u.password = nil, nil
	err := u.parseUpdate(uri)
	if err != nil {
		username, password = username[:0], password[:0]
	}
	u.username, u.password = username, password
	return err
}

// FullURI returns full uri in the form {Scheme}://{Host}{RequestURI}#{Hash}.
//
// The returned bytes are valid until the next URI method call.
func (u *URI) FullURI() []byte {
	u.fullURI = u.AppendBytes(u.fullURI[:0])
	return u.fullURI
}

// AppendBytes appends full uri to dst and returns the extended dst.
func (u *URI) AppendBytes(dst []byte) []byte {
	dst = u.appendSchemeHost(dst)
	dst = append(dst, u.RequestURI()...)
	if len(u.hash) > 0 || u.forceHash {
		dst = append(dst, '#')
		dst = append(dst, u.hash...)
	}
	return dst
}

func (u *URI) appendSchemeHost(dst []byte) []byte {
	dst = append(dst, u.Scheme()...)
	dst = append(dst, strColonSlashSlash...)
	host := u.Host()
	if len(host) == 0 || host[0] != '[' {
		return appendRegisteredHost(dst, host)
	}
	return appendHost(dst, host)
}

// appendRegisteredHost appends a host that isn't an IPv6 literal as Parse
// reads it back. Parse unescapes the host, so a "%25" in it becomes a "%",
// and writing that "%" as is would make Parse read it as the start of an
// escape: FullURI() could no longer be parsed, and a relative reference
// resolved against it would fail. The "%" is written as "%25" instead.
// Other bytes, non-ASCII ones included, are written as they are.
func appendRegisteredHost(dst, host []byte) []byte {
	if bytes.IndexByte(host, '%') < 0 {
		return append(dst, host...)
	}
	for _, c := range host {
		if c == '%' {
			dst = append(dst, "%25"...)
		} else {
			dst = append(dst, c)
		}
	}
	return dst
}

// appendHost appends host to dst as Parse reads it back. Host holds the zone
// of an IPv6 literal unescaped, e.g. "[fe80::1%en0]:8080", because that is
// the address to dial. Parse expects the '%' written as "%25", as net/url's
// URL.String writes it, and rejects a raw '%' as an invalid escape. A space,
// which Windows interface names can have, is the other byte Parse unescapes
// in a zone but rejects raw, so it is written as "%20". host must be an
// IPv6 literal in brackets; appendSchemeHost appends other hosts directly.
func appendHost(dst, host []byte) []byte {
	if bytes.IndexByte(host, '%') < 0 {
		return append(dst, host...)
	}
	for _, c := range host {
		switch c {
		case '%':
			dst = append(dst, "%25"...)
		case ' ':
			dst = append(dst, "%20"...)
		default:
			dst = append(dst, c)
		}
	}
	return dst
}

// WriteTo writes full uri to w.
//
// WriteTo implements io.WriterTo interface.
func (u *URI) WriteTo(w io.Writer) (int64, error) {
	b := u.FullURI()
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	return int64(n), err
}

// String returns full uri.
func (u *URI) String() string {
	return string(u.FullURI())
}

func splitHostURI(host, uri []byte) ([]byte, []byte, []byte) {
	n := bytes.Index(uri, strSlashSlash)
	if n < 0 {
		return strHTTP, host, uri
	}
	scheme := uri[:n]
	if bytes.IndexByte(scheme, '/') >= 0 {
		return strHTTP, host, uri
	}
	if len(scheme) > 0 && scheme[len(scheme)-1] == ':' {
		scheme = scheme[:len(scheme)-1]
	}
	n += len(strSlashSlash)
	uri = uri[n:]
	n = bytes.IndexByte(uri, '/')
	nq := bytes.IndexByte(uri, '?')
	if nq >= 0 && (n < 0 || nq < n) {
		// A hack for urls like foobar.com?a=b/xyz
		n = nq
	}
	nh := bytes.IndexByte(uri, '#')
	if nh >= 0 && (n < 0 || nh < n) {
		// A hack for urls like foobar.com#abc.com
		n = nh
	}
	if n < 0 {
		return scheme, uri, strSlash
	}
	return scheme, uri[:n], uri[n:]
}

// QueryArgs returns query args.
//
// The returned args are valid until the next URI method call.
func (u *URI) QueryArgs() *Args {
	u.parseQueryArgs()
	return &u.queryArgs
}

func (u *URI) parseQueryArgs() {
	if u.parsedQueryArgs {
		return
	}
	u.queryArgs.ParseBytes(u.queryString)
	u.parsedQueryArgs = true
}

// stringContainsCTLByte reports whether s contains any ASCII control character.
func stringContainsCTLByte(s []byte) bool {
	for len(s) >= 8 {
		if anyByteIsCTL(loadWord(s)) {
			return true
		}
		s = s[8:]
	}
	for _, b := range s {
		if b < ' ' || b == 0x7f {
			return true
		}
	}
	return false
}
