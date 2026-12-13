package fasthttpproxy

import (
	"net/url"
	"testing"

	"golang.org/x/net/http/httpproxy"
)

// mayBeLoopback only saves asking httpproxy, so it must never rule out an
// address that httpproxy wouldn't use the proxy for.
func FuzzMayBeLoopback(f *testing.F) {
	for _, addr := range []string{
		"localhost:80", "LOCALHOST:80", "127.0.0.1:80", "127.1:80", "[::1]:80", "[::ffff:127.0.0.1]:80", "[::1%25lo]:80",
		"example.com:443", "192.0.2.1:80", "[2001:db8::1]:80", "\uff4cocalhost:80", "1\uff127.0.0.1:80", "[localhost]:80", "localhost", ":80", "",
	} {
		f.Add(addr)
	}
	proxyFunc := (&httpproxy.Config{HTTPProxy: "http://proxy.example:3128"}).ProxyFunc()
	f.Fuzz(func(t *testing.T, addr string) {
		if len(addr) > 1024 {
			return
		}
		u, err := proxyFunc(&url.URL{Scheme: "http", Host: addr})
		if u == nil && !mayBeLoopback(addr) {
			t.Fatalf("httpproxy doesn't proxy %q (%v), but mayBeLoopback is false", addr, err)
		}
	})
}
