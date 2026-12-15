//go:build !race

package fasthttpproxy

import (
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
