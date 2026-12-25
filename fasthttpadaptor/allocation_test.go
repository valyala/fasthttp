//go:build !race

package fasthttpadaptor

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
)

// A target that does not fit the stack is allocated once, and one that does
// not at all. Not parallel: it counts allocations.
func TestConvertNetHTTPRequestTargetAllocations(t *testing.T) {
	for _, tc := range []struct {
		path, query int
		want        float64
	}{
		{100, 100, 0},
		{200, maxStackTarget - 201, 0},
		{200, maxStackTarget - 200, 1},
		{257, 1024, 1},
		{1024, 10, 1},
	} {
		r := &http.Request{
			Method: http.MethodGet,
			Host:   "example.com",
			URL:    &url.URL{Path: "/" + strings.Repeat("p", tc.path-1), RawQuery: strings.Repeat("q", tc.query)},
		}
		var req fasthttp.Request
		allocs := testing.AllocsPerRun(100, func() {
			req.Reset()
			ConvertNetHTTPRequestToFastHTTPRequest(r, &req)
		})
		if allocs != tc.want {
			t.Errorf("path of %d bytes and query of %d: %v allocations, want %v", tc.path, tc.query, allocs, tc.want)
		}
	}
}
