package fasthttp

import (
	"testing"
)

func TestURIPercentInRegisteredHostRoundTrip(t *testing.T) {
	t.Parallel()

	// Parse unescapes the host, so Host keeps a literal "%", while the uri
	// writes it as "%25" so that Parse reads it back.
	for _, tc := range []struct{ raw, host, full string }{
		{"http://example%25.com/foo", "example%.com", "http://example%25.com/foo"},
		{"http://a%25b:8080/foo?bar#baz", "a%b:8080", "http://a%25b:8080/foo?bar#baz"},
		{"https://%2580/", "%80", "https://%2580/"},
		{"http://example%25%25.com/", "example%%.com", "http://example%25%25.com/"},
		{"http://example.com/foo", "example.com", "http://example.com/foo"},
	} {
		var u URI
		if err := u.Parse(nil, []byte(tc.raw)); err != nil {
			t.Fatalf("unexpected error for %q: %v", tc.raw, err)
		}
		if got := string(u.Host()); got != tc.host {
			t.Fatalf("unexpected host %q for %q. Expecting %q", got, tc.raw, tc.host)
		}
		if got := string(u.FullURI()); got != tc.full {
			t.Fatalf("unexpected uri %q for %q. Expecting %q", got, tc.raw, tc.full)
		}
		if got := u.String(); got != tc.full {
			t.Fatalf("unexpected String() %q for %q. Expecting %q", got, tc.raw, tc.full)
		}

		var u2 URI
		if err := u2.Parse(nil, u.FullURI()); err != nil {
			t.Fatalf("cannot parse %q again: %v", tc.full, err)
		}
		if got := string(u2.Host()); got != tc.host {
			t.Fatalf("unexpected host %q after parsing %q again. Expecting %q", got, tc.full, tc.host)
		}

		// A path is resolved against the uri as it's written out.
		for _, ref := range []string{"/abs", "rel"} {
			u.CopyTo(&u2)
			if err := u2.UpdateBytesErr([]byte(ref)); err != nil {
				t.Fatalf("cannot update %q with %q: %v", tc.full, ref, err)
			}
			if got := string(u2.Host()); got != tc.host {
				t.Fatalf("unexpected host %q after updating %q with %q. Expecting %q", got, tc.full, ref, tc.host)
			}
		}
	}
}

func TestClientRedirectPercentInRegisteredHost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ location, target string }{
		{"/bar", "/bar"},
		{"baz", "/foo/baz"},
		{"?q=1", "/foo/bar?q=1"},
	} {
		var hosts, requested []string
		transport := &TransportMock{wrapperFunc: func(_ *HostClient, req *Request, resp *Response) (bool, error) {
			hosts = append(hosts, string(req.URI().Host()))
			requested = append(requested, string(req.URI().RequestURI()))
			if len(requested) == 1 {
				resp.Header.SetStatusCode(StatusFound)
				resp.Header.Set(HeaderLocation, tc.location)
			} else {
				resp.Header.SetStatusCode(StatusOK)
			}
			return false, nil
		}}
		c := &Client{Transport: transport}

		req := AcquireRequest()
		resp := AcquireResponse()
		req.SetRequestURI("http://example%25.com:8080/foo/bar")
		if err := c.DoRedirects(req, resp, 1); err != nil {
			t.Fatalf("unexpected error for location %q: %v", tc.location, err)
		}
		if len(requested) != 2 || requested[1] != tc.target {
			t.Fatalf("unexpected requests %q for location %q. Expecting a redirect to %q", requested, tc.location, tc.target)
		}
		if hosts[1] != "example%.com:8080" {
			t.Fatalf("unexpected host %q for location %q. Expecting %q", hosts[1], tc.location, "example%.com:8080")
		}
		ReleaseRequest(req)
		ReleaseResponse(resp)
	}
}
