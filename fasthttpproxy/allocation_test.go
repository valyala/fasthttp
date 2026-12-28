//go:build !race

package fasthttpproxy

import (
	"encoding/base64"
	"errors"
	"net/url"
	"sync"
	"testing"
)

func TestAllocationAddrAndAuthCached(t *testing.T) {
	for _, proxy := range []string{
		"http://user:pass@proxy.example.com",
		"http://user:pass@proxy.example.com:3128",
		"http://proxy.example.com",
	} {
		pu, err := url.Parse(proxy)
		if err != nil {
			t.Fatal(err)
		}
		// The auth cache of the dial functions that pick the proxy per dial.
		var authCache sync.Map
		wantAddr, wantAuth := addrAndAuth(pu, &authCache)

		n := testing.AllocsPerRun(100, func() {
			if addr, auth := addrAndAuth(pu, &authCache); addr != wantAddr || auth != wantAuth {
				t.Fatalf("proxy %q: got %q %q, want %q %q", proxy, addr, auth, wantAddr, wantAuth)
			}
		})
		if n != 0 {
			t.Errorf("proxy %q: expected 0 allocations for a cached lookup, got %f", proxy, n)
		}
	}
}

func TestAllocationAddrAndAuthUsernameOnly(t *testing.T) {
	// With the colon, the credentials are longer than the 32-byte buffer that
	// Go uses for small strings on the stack.
	const username = "0123456789abcdef0123456789abcdef"
	pu := &url.URL{Scheme: "http", User: url.User(username), Host: "proxy.example.com:3128"}
	wantAuth := base64.StdEncoding.EncodeToString([]byte(username + ":"))

	n := testing.AllocsPerRun(100, func() {
		if addr, auth := addrAndAuth(pu, nil); addr != pu.Host || auth != wantAuth {
			t.Fatalf("got %q %q, want %q %q", addr, auth, pu.Host, wantAuth)
		}
	})
	// The proxyInfo, and the buffer and the string of the base64 encoding.
	if n != 3 {
		t.Errorf("expected 3 allocations for a username without a password, got %f", n)
	}
}

func TestAllocationProxyFromEnvironment(t *testing.T) {
	const proxy = "http://proxy.example.com:3128"
	t.Setenv("http_proxy", proxy)
	t.Setenv("https_proxy", proxy)
	t.Setenv("no_proxy", "")
	t.Setenv("NO_PROXY", "")

	// The lookup of the proxy host fails, so the dials stay off the network.
	dialAllocs := func(d *Dialer, useEnv bool, addr string) float64 {
		d.Resolver = &countingResolver{}
		dial, err := d.GetDialFunc(useEnv)
		if err != nil {
			t.Fatal(err)
		}
		return testing.AllocsPerRun(100, func() {
			if _, err := dial(addr); !errors.Is(err, errDirectDial) {
				t.Fatalf("addr %q: unexpected error: %v", addr, err)
			}
		})
	}

	for _, addr := range []string{"example.com:80", "192.0.2.1:80", "[2001:db8::1]:443"} {
		// An explicit proxy is used for every address, without a check.
		want := dialAllocs(getDialer(proxy, proxy, ""), false, addr)
		if got := dialAllocs(&Dialer{}, true, addr); got != want {
			t.Errorf("addr %q: got %f allocations with a proxy from the environment, want %f", addr, got, want)
		}
	}
}
