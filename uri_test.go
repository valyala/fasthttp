package fasthttp

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestURICopyToQueryArgs(t *testing.T) {
	t.Parallel()

	var u URI
	a := u.QueryArgs()
	a.Set("foo", "bar")

	var u1 URI
	u.CopyTo(&u1)
	a1 := u1.QueryArgs()

	if string(a1.Peek("foo")) != "bar" {
		t.Fatalf("unexpected query args value %q. Expecting %q", a1.Peek("foo"), "bar")
	}
}

func TestURIAcquireReleaseSequential(t *testing.T) {
	t.Parallel()

	testURIAcquireRelease(t)
}

func TestURIAcquireReleaseConcurrent(t *testing.T) {
	t.Parallel()

	ch := make(chan struct{}, 10)
	for range 10 {
		go func() {
			testURIAcquireRelease(t)
			ch <- struct{}{}
		}()
	}

	for range 10 {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}
}

func testURIAcquireRelease(t *testing.T) {
	for i := range 10 {
		u := AcquireURI()
		host := fmt.Sprintf("host.%d.com", i*23)
		path := fmt.Sprintf("/foo/%d/bar", i*17)
		queryArgs := "?foo=bar&baz=aass"
		u.Parse([]byte(host), []byte(path+queryArgs)) //nolint:errcheck
		if string(u.Host()) != host {
			t.Fatalf("unexpected host %q. Expecting %q", u.Host(), host)
		}
		if string(u.Path()) != path {
			t.Fatalf("unexpected path %q. Expecting %q", u.Path(), path)
		}
		ReleaseURI(u)
	}
}

func TestURILastPathSegment(t *testing.T) {
	t.Parallel()

	testURILastPathSegment(t, "", "")
	testURILastPathSegment(t, "/", "")
	testURILastPathSegment(t, "/foo/bar/", "")
	testURILastPathSegment(t, "/foobar.js", "foobar.js")
	testURILastPathSegment(t, "/foo/bar/baz.html", "baz.html")
}

func testURILastPathSegment(t *testing.T, path, expectedSegment string) {
	var u URI
	u.SetPath(path)
	segment := u.LastPathSegment()
	if string(segment) != expectedSegment {
		t.Fatalf("unexpected last path segment for path %q: %q. Expecting %q", path, segment, expectedSegment)
	}
}

func TestURIPathEscape(t *testing.T) {
	t.Parallel()

	testURIPathEscape(t, "/foo/bar", "/foo/bar")
	testURIPathEscape(t, "/f_o-o=b:ar,b.c&q", "/f_o-o=b:ar,b.c&q")
	testURIPathEscape(t, "/aa?bb.тест~qq", "/aa%3Fbb.%D1%82%D0%B5%D1%81%D1%82~qq")
}

func testURIPathEscape(t *testing.T, path, expectedRequestURI string) {
	var u URI
	u.SetPath(path)
	requestURI := u.RequestURI()
	if string(requestURI) != expectedRequestURI {
		t.Fatalf("unexpected requestURI %q. Expecting %q. path %q", requestURI, expectedRequestURI, path)
	}
}

func TestURIRejectInvalidIPv6(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"http://[0:0::vulndetector.com]:80",
		"http://[2001:db8::vulndetector.com]/",
		"http://[vulndetector.com]/",
		"http://[::ffff:192.0.2.300]/",
		"http://[abc%25en0]/",
		"http://[gggg::1%25en0]/",
		"http://[1.2.3.4%25en0]/",
		"http://[%25en0]/",
		"http://[::1%25]/",
	} {
		var u URI
		if err := u.Parse(nil, []byte(raw)); err == nil {
			t.Errorf("expected Parse to fail for %q", raw)
		}
	}

	for _, raw := range []string{
		"http://[2001:db8::1]/",
		"http://[fe80::1%25en0]/",
		"http://[fe80::1%25en0]:8080/",
		"http://[fe80::1%25%5Den0]:8080/",
		"http://[::ffff:192.0.2.1%25en0]/",
		"http://[::ffff:192.0.2.1]/",
	} {
		var u URI
		if err := u.Parse(nil, []byte(raw)); err != nil {
			t.Errorf("unexpected error for %q: %v", raw, err)
		}
	}
}

func TestURIIPv6ZoneRoundTrip(t *testing.T) {
	t.Parallel()

	// Host keeps the zone unescaped, as the address to dial, while the
	// uri writes it as "%25", as net/url does, so Parse reads it back.
	for _, tc := range []struct{ raw, host, full string }{
		{"http://[fe80::1%25en0]/foo", "[fe80::1%en0]", "http://[fe80::1%25en0]/foo"},
		{"http://[fe80::1%25en0]:8080/foo?bar#baz", "[fe80::1%en0]:8080", "http://[fe80::1%25en0]:8080/foo?bar#baz"},
		{"http://[::ffff:192.0.2.1%25en0]/", "[::ffff:192.0.2.1%en0]", "http://[::ffff:192.0.2.1%25en0]/"},
		{"http://[fe80::1%25ethernet%202]/", "[fe80::1%ethernet 2]", "http://[fe80::1%25ethernet%202]/"},
		{"http://[2001:db8::1]:8080/", "[2001:db8::1]:8080", "http://[2001:db8::1]:8080/"},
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

func TestURIRejectInvalidScheme(t *testing.T) {
	t.Parallel()

	var u URI
	if err := u.Parse(nil, []byte("https>://vulndetector.com/path")); err == nil {
		t.Fatalf("expected invalid scheme error, got nil")
	}

	var relative URI
	if err := relative.Parse(nil, []byte("/relative")); err != nil {
		t.Fatalf("unexpected error for relative path: %v", err)
	}
}

func TestURIRejectMultiplePorts(t *testing.T) {
	t.Parallel()

	testcases := []string{
		"http://192.168.1.1:1111:2222/",
		"http://example.com:80:8080/",
	}

	for _, raw := range testcases {
		var u URI
		if err := u.Parse(nil, []byte(raw)); err == nil {
			t.Fatalf("expected Parse to fail for %q", raw)
		}
	}

	var valid URI
	if err := valid.Parse(nil, []byte("http://192.168.1.1:1111/")); err != nil {
		t.Fatalf("unexpected error for valid uri: %v", err)
	}
}

func TestURIUpdate(t *testing.T) {
	t.Parallel()

	// full uri
	testURIUpdate(t, "http://example.net/dir/path1.html?param1=val1#fragment1", "https://example.com/dir/path2.html", "https://example.com/dir/path2.html")

	// empty uri
	testURIUpdate(t, "http://example.com/dir/path1.html?param1=val1#fragment1", "", "http://example.com/dir/path1.html?param1=val1#fragment1")

	// request uri
	testURIUpdate(t, "http://example.com/dir/path1.html?param1=val1#fragment1", "/dir/path2.html?param2=val2#fragment2", "http://example.com/dir/path2.html?param2=val2#fragment2")

	// schema
	testURIUpdate(t, "http://example.com/dir/path1.html?param1=val1#fragment1", "https://example.com/dir/path1.html?param1=val1#fragment1", "https://example.com/dir/path1.html?param1=val1#fragment1")

	// relative uri
	testURIUpdate(t, "http://example.com/baz/xxx.html?aaa=22#aaa", "bb.html?xx=12#pp", "http://example.com/baz/bb.html?xx=12#pp")

	testURIUpdate(t, "http://example.com/aaa.html?foo=bar", "?baz=434&aaa#xcv", "http://example.com/aaa.html?baz=434&aaa#xcv")
	testURIUpdate(t, "http://example.com/baz", "~a/%20b=c,тест?йцу=ке", "http://example.com/~a/%20b=c,%D1%82%D0%B5%D1%81%D1%82?йцу=ке")
	testURIUpdate(t, "http://example.com/baz", "/qwe#fragment", "http://example.com/qwe#fragment")
	testURIUpdate(t, "http://example.com/baz/xxx", "aaa.html#bb?cc=dd&ee=dfd", "http://example.com/baz/aaa.html#bb?cc=dd&ee=dfd")

	if runtime.GOOS != "windows" {
		testURIUpdate(t, "http://example.com/a/b/c/d", "../qwe/p?zx=34", "http://example.com/a/b/qwe/p?zx=34")
	}

	// hash
	testURIUpdate(t, "http://example.com/#fragment1", "#fragment2", "http://example.com/#fragment2")
	testURIUpdate(t, "http://example.com/path#old", "#", "http://example.com/path#")

	// uri without scheme
	testURIUpdate(t, "https://example.net/dir/path1.html", "//example.com/dir/path2.html", "https://example.com/dir/path2.html")
	testURIUpdate(t, "http://example.net/dir/path1.html", "//example.com/dir/path2.html", "http://example.com/dir/path2.html")
	// host with port
	testURIUpdate(t, "http://example.net/", "//example.com:8080/", "http://example.com:8080/")

	// "//" that isn't preceded by a scheme stays part of the reference
	testURIUpdate(t, "http://example.net/dir/path1.html", "://example.com/b", "http://example.net/dir/:/example.com/b")
	testURIUpdate(t, "http://example.net/dir/path1.html", "https//example.com/x", "http://example.net/dir/https/example.com/x")
	testURIUpdate(t, "http://example.net/dir/path1.html", "a//b", "http://example.net/dir/a/b")
	testURIUpdate(t, "http://example.net/dir/path1.html", "/a//b", "http://example.net/a/b")
	testURIUpdate(t, "http://example.net/dir/path1.html?p=1", "?q=//example.com", "http://example.net/dir/path1.html?q=//example.com")

	// same scheme as the base without "//" is a relative reference
	testURIUpdate(t, "http://example.com/a/b/c?p=1", "http:g", "http://example.com/a/b/g")
	testURIUpdate(t, "http://example.com/a/b/c?p=1", "HTTP:g?q=2#h", "http://example.com/a/b/g?q=2#h")
	testURIUpdate(t, "https://example.com/a/b/c?p=1", "https:/g", "https://example.com/g")
	testURIUpdate(t, "http://example.com/a/b/c?p=1", "http:?q=2", "http://example.com/a/b/c?q=2")
	testURIUpdate(t, "http://example.com/a/b/c?p=1", "http:#h", "http://example.com/a/b/c?p=1#h")
	testURIUpdate(t, "http://example.com/a/b/c?p=1", "http:", "http://example.com/a/b/c?p=1")
}

func TestURIUpdateDisablePathNormalizing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ update, want, next string }{
		{"next%2Fpart", "https://example.com/a%2Fb/c/next%2Fpart", "/a%2Fb/c/last"},
		{"..", "https://example.com/a%2Fb/", "/a%2Fb/last"},
		{"../x", "https://example.com/a%2Fb/x", "/a%2Fb/last"},
		{"/p/..", "https://example.com/", "/last"},
		{"./x//./%2e%2e/y", "https://example.com/a%2Fb/c/x//%2e%2e/y", "/a%2Fb/c/x//%2e%2e/last"},
		{"/c//d", "https://example.com/c//d", "/c//last"},
		{"//other.example/c%2Fd", "https://other.example/c%2Fd", "/last"},
		{"http://other.example/c%2Fd", "http://other.example/c%2Fd", "/last"},
	} {
		var u URI
		u.Update("https://example.com/a%2Fb/c/start")
		u.DisablePathNormalizing = true
		u.Update(tc.update)
		if got := u.String(); got != tc.want {
			t.Errorf("Update(%q) = %q, want %q", tc.update, got, tc.want)
		}

		// An escaped slash in the last segment must not become a directory.
		if err := u.UpdateBytesErr([]byte("last")); err != nil {
			t.Fatal(err)
		}
		if got := string(u.RequestURI()); got != tc.next {
			t.Errorf("RequestURI after %q then last = %q, want %q", tc.update, got, tc.next)
		}
	}
}

func TestURIUpdatePathWithoutLeadingSlash(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ path, want string }{{"dir/start", "/dir/next"}, {"start", "/next"}} {
		for _, disablePathNormalizing := range []bool{false, true} {
			for _, useErr := range []bool{false, true} {
				name := fmt.Sprintf("%s/disable_path_normalizing=%t/error=%t", tc.path, disablePathNormalizing, useErr)
				t.Run(name, func(t *testing.T) {
					var u URI
					u.Update("http://example.com/")
					u.SetPath(tc.path)
					u.DisablePathNormalizing = disablePathNormalizing
					if useErr {
						if err := u.UpdateBytesErr([]byte("next")); err != nil {
							t.Fatal(err)
						}
					} else {
						u.Update("next")
					}
					if got, want := u.String(), "http://example.com"+tc.want; got != want {
						t.Fatalf("updated URI = %q, want %q", got, want)
					}
				})
			}
		}
	}
}

func TestURIUpdateKeepsUserinfo(t *testing.T) {
	t.Parallel()

	const base = "http://user:p%40ss@example.com/a/b/c"

	for _, tc := range []struct {
		base     string
		update   string
		username string
		password string
		fullURI  string
	}{
		// A reference without an authority keeps the userinfo of its base.
		{update: "d", username: "user", password: "p@ss", fullURI: "http://example.com/a/b/d"},
		{update: "../d?x=1", username: "user", password: "p@ss", fullURI: "http://example.com/a/d?x=1"},
		{update: "/d", username: "user", password: "p@ss", fullURI: "http://example.com/d"},
		{update: "http:d", username: "user", password: "p@ss", fullURI: "http://example.com/a/b/d"},
		{update: "?x=1", username: "user", password: "p@ss", fullURI: "http://example.com/a/b/c?x=1"},
		{update: "#h", username: "user", password: "p@ss", fullURI: "http://example.com/a/b/c#h"},
		// The password is kept without a username too.
		{base: "http://:p%40ss@example.com/a/b/c", update: "d", password: "p@ss", fullURI: "http://example.com/a/b/d"},
		{base: "http://:p%40ss@example.com/a/b/c", update: "/d", password: "p@ss", fullURI: "http://example.com/d"},
		{base: "http://user@example.com/a/b/c", update: "d", username: "user", fullURI: "http://example.com/a/b/d"},
		// Without userinfo there is nothing to keep.
		{base: "http://example.com/a/b/c", update: "d", fullURI: "http://example.com/a/b/d"},
		// A reference with an authority only has its own.
		{update: "//example.org/d", fullURI: "http://example.org/d"},
		{update: "https://example.org/d", fullURI: "https://example.org/d"},
		{update: "//other@example.org/d", username: "other", fullURI: "http://example.org/d"},
	} {
		if tc.base == "" {
			tc.base = base
		}
		var u URI
		if err := u.Parse(nil, []byte(tc.base)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := u.UpdateBytesErr([]byte(tc.update)); err != nil {
			t.Fatalf("unexpected error for update %q: %v", tc.update, err)
		}
		if got := string(u.Username()); got != tc.username {
			t.Errorf("unexpected username %q after update %q. Expecting %q", got, tc.update, tc.username)
		}
		if got := string(u.Password()); got != tc.password {
			t.Errorf("unexpected password %q after update %q. Expecting %q", got, tc.update, tc.password)
		}
		if got := string(u.FullURI()); got != tc.fullURI {
			t.Errorf("unexpected uri %q after update %q. Expecting %q", got, tc.update, tc.fullURI)
		}
	}
}

func TestURIUpdateWithoutPath(t *testing.T) {
	t.Parallel()

	for _, base := range []string{"http://example.com", "http://example.com?q=1", "http://example.com#fragment"} {
		for _, disablePathNormalizing := range []bool{false, true} {
			for _, useErr := range []bool{false, true} {
				name := fmt.Sprintf("%s/disable_path_normalizing=%t/error=%t", base, disablePathNormalizing, useErr)
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					var u URI
					if err := u.Parse(nil, []byte(base)); err != nil {
						t.Fatal(err)
					}
					u.DisablePathNormalizing = disablePathNormalizing
					if useErr {
						if err := u.UpdateBytesErr([]byte("next")); err != nil {
							t.Fatal(err)
						}
					} else {
						u.Update("next")
					}
					if got, want := u.String(), "http://example.com/next"; got != want {
						t.Fatalf("updated URI = %q, want %q", got, want)
					}
				})
			}
		}
	}
}

func TestURIRejectsMixedBracketHost(t *testing.T) {
	t.Parallel()

	tests := []string{
		"http://127.0.0.1[192.168.0.1]/",
		"http://example.com[fd00::1]/",
	}

	for _, raw := range tests {
		var u URI
		if err := u.Parse(nil, []byte(raw)); err == nil {
			t.Fatalf("expected error for %q", raw)
		}
	}
}

func TestHostShouldEscapeTable(t *testing.T) {
	t.Parallel()

	for c := range 256 {
		exp := c < 0x80 && shouldEscape(byte(c), encodeHost)
		if got := hostShouldEscapeTable[c] != 0; got != exp {
			t.Fatalf("unexpected table entry for %#x: %v. Expecting %v", c, got, exp)
		}
	}
}

func testURIUpdate(t *testing.T, base, update, result string) {
	var u URI
	u.Parse(nil, []byte(base)) //nolint:errcheck
	u.Update(update)
	s := u.String()
	if s != result {
		t.Fatalf("unexpected result %q. Expecting %q. base=%q, update=%q", s, result, base, update)
	}

	// UpdateBytesErr resolves the same way and has no error to report for an
	// update that Update could apply.
	var e URI
	e.Parse(nil, []byte(base)) //nolint:errcheck
	if err := e.UpdateBytesErr([]byte(update)); err != nil {
		t.Fatalf("unexpected error: %v. base=%q, update=%q", err, base, update)
	}
	if s := e.String(); s != result {
		t.Fatalf("unexpected result %q from UpdateBytesErr. Expecting %q. base=%q, update=%q", s, result, base, update)
	}
}

func TestURIUpdateBytesErr(t *testing.T) {
	t.Parallel()

	const base = "http://example.com/dir/path1.html?param1=val1#fragment1"

	tests := []struct {
		name   string
		update string
		// absolute is set when update goes through Parse as is, so the error
		// has to be the one Parse returns for it.
		absolute bool
		// invalidURI is set for the errors that are ErrorInvalidURI itself.
		invalidURI bool
	}{
		{name: "control character in a full uri", update: "http://example.net/a\tb", absolute: true, invalidURI: true},
		{name: "control character in a uri without scheme", update: "//example.net/a\tb", absolute: true, invalidURI: true},
		{name: "control character in the scheme", update: "ht\ttp://example.net/", absolute: true, invalidURI: true},
		{name: "control character in a request uri", update: "/a\tb", invalidURI: true},
		{name: "control character in a relative path", update: "a\tb", invalidURI: true},
		{name: "control character in a query string only update", update: "?a\tb", invalidURI: true},
		{name: "control character in a hash only update", update: "#a\tb", invalidURI: true},
		{name: "NUL", update: "/a\x00b", invalidURI: true},
		{name: "CR", update: "/a\rb", invalidURI: true},
		{name: "LF", update: "/a\nb", invalidURI: true},
		{name: "DEL", update: "/a\x7fb", invalidURI: true},
		{name: "space in the userinfo", update: "http://us er@example.net/", absolute: true, invalidURI: true},
		{name: "invalid port", update: "http://example.net:abc/", absolute: true},
		{name: "invalid port without scheme", update: "//example.net:abc/", absolute: true},
		{name: "unclosed bracket in the host", update: "http://[::1/", absolute: true},
		{name: "space in the host", update: "http://exa mple.net/", absolute: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var u URI
			if err := u.Parse(nil, []byte(base)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			err := u.UpdateBytesErr([]byte(tt.update))
			if err == nil {
				t.Fatalf("expecting an error for %q. Got the uri %q", tt.update, u.String())
			}
			if tt.invalidURI && !errors.Is(err, ErrorInvalidURI) {
				t.Fatalf("unexpected error %q for %q. Expecting %q", err, tt.update, ErrorInvalidURI)
			}
			if tt.absolute {
				var p URI
				perr := p.Parse(nil, []byte(tt.update))
				if perr == nil || perr.Error() != err.Error() {
					t.Fatalf("unexpected error %q for %q. Expecting the one of Parse: %v", err, tt.update, perr)
				}
			}

			// The uri is usable again once it is reset.
			u.Reset()
			u.Update(base)
			if got := u.String(); got != base {
				t.Fatalf("unexpected uri %q after reusing the uri. Expecting %q", got, base)
			}
		})
	}
}

func TestURIRejectInvalidUserinfo(t *testing.T) {
	t.Parallel()

	bad := []string{
		"http://[normal.com@]vulndetector.com/",
		"http://normal.com[user@vulndetector].com/",
		"http://normal.com[@]vulndetector.com/",
	}

	for _, raw := range bad {
		var u URI
		if err := u.Parse(nil, []byte(raw)); err == nil {
			t.Fatalf("expected error parsing %q", raw)
		}
	}
}

func TestURIAllowAtInUserinfo(t *testing.T) {
	t.Parallel()

	var u URI
	if err := u.Parse(nil, []byte("http://user:p@ss@example.com/")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := string(u.Host()); got != "example.com" {
		t.Fatalf("unexpected host %q", got)
	}

	if got := string(u.Username()); got != "user" {
		t.Fatalf("unexpected username %q", got)
	}

	if got := string(u.Password()); got != "p@ss" {
		t.Fatalf("unexpected password %q", got)
	}
}

func TestURIUserinfoPercentDecode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		uri, username, password string
	}{
		{"http://user:p%40ss@example.com/", "user", "p@ss"},
		{"http://us%3Aer:p%2F%3F%23ss@example.com/", "us:er", "p/?#ss"},
		{"http://user:Passw0rd%21@example.com/", "user", "Passw0rd!"},
		{"http://us%20er@example.com/", "us er", ""},
		{"http://user:a+b@example.com/", "user", "a+b"},
		{"http://user:%zz%4@example.com/", "user", "%zz%4"},
	} {
		var u URI
		if err := u.Parse(nil, []byte(tc.uri)); err != nil {
			t.Fatalf("unexpected error parsing %q: %v", tc.uri, err)
		}
		if got := string(u.Host()); got != "example.com" {
			t.Fatalf("unexpected host %q for %q", got, tc.uri)
		}
		if got := string(u.Username()); got != tc.username {
			t.Fatalf("unexpected username %q for %q. Expecting %q", got, tc.uri, tc.username)
		}
		if got := string(u.Password()); got != tc.password {
			t.Fatalf("unexpected password %q for %q. Expecting %q", got, tc.uri, tc.password)
		}
	}
}

func TestURIPathNormalize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}

	t.Parallel()

	var u URI

	// double slash
	testURIPathNormalize(t, &u, "/aa//bb", "/aa/bb")

	// triple slash
	testURIPathNormalize(t, &u, "/x///y/", "/x/y/")

	// multi slashes
	testURIPathNormalize(t, &u, "/abc//de///fg////", "/abc/de/fg/")

	// encoded slashes
	testURIPathNormalize(t, &u, "/xxxx%2fyyy%2f%2F%2F", "/xxxx/yyy/")

	// dotdot
	testURIPathNormalize(t, &u, "/aaa/..", "/")

	// dotdot with trailing slash
	testURIPathNormalize(t, &u, "/xxx/yyy/../", "/xxx/")

	// multi dotdots
	testURIPathNormalize(t, &u, "/aaa/bbb/ccc/../../ddd", "/aaa/ddd")

	// dotdots separated by other data
	testURIPathNormalize(t, &u, "/a/b/../c/d/../e/..", "/a/c/")

	// too many dotdots
	testURIPathNormalize(t, &u, "/aaa/../../../../xxx", "/xxx")
	testURIPathNormalize(t, &u, "/../../../../../..", "/")
	testURIPathNormalize(t, &u, "/../../../../../../", "/")

	// encoded dotdots
	testURIPathNormalize(t, &u, "/aaa%2Fbbb%2F%2E.%2Fxxx", "/aaa/xxx")

	// double slash with dotdots
	testURIPathNormalize(t, &u, "/aaa////..//b", "/b")

	// fake dotdot
	testURIPathNormalize(t, &u, "/aaa/..bbb/ccc/..", "/aaa/..bbb/")

	// single dot
	testURIPathNormalize(t, &u, "/a/./b/././c/./d.html", "/a/b/c/d.html")
	testURIPathNormalize(t, &u, "./foo/", "/foo/")
	testURIPathNormalize(t, &u, "./../.././../../aaa/bbb/../../../././../", "/")
	testURIPathNormalize(t, &u, "./a/./.././../b/./foo.html", "/b/foo.html")

	// long runs of separators and dot segments, removed in one pass
	testURIPathNormalize(t, &u, "/a"+strings.Repeat("/", 64)+"b", "/a/b")
	testURIPathNormalize(t, &u, strings.Repeat("/", 64), "/")
	testURIPathNormalize(t, &u, strings.Repeat("/.", 64)+"/a", "/a")
	testURIPathNormalize(t, &u, strings.Repeat("/..", 64)+"/a", "/a")
	testURIPathNormalize(t, &u, "/a"+strings.Repeat("/b/..", 64)+"/c", "/a/c")
	testURIPathNormalize(t, &u, "/a"+strings.Repeat("/./b/../", 64), "/a/")

	// trailing single dot, see RFC 3986 section 5.2.4 step 2B
	testURIPathNormalize(t, &u, "/.", "/")
	testURIPathNormalize(t, &u, "/aaa/.", "/aaa/")
	testURIPathNormalize(t, &u, "/aaa/bbb/.", "/aaa/bbb/")
	testURIPathNormalize(t, &u, "/aaa/./.", "/aaa/")
	testURIPathNormalize(t, &u, "/aaa/../.", "/")
	testURIPathNormalize(t, &u, "/a.b/.", "/a.b/")
	testURIPathNormalize(t, &u, "/aaa%2F.", "/aaa/")

	// a segment of more than one dot is an ordinary segment
	testURIPathNormalize(t, &u, "/aaa/...", "/aaa/...")
	testURIPathNormalize(t, &u, "/aaa/.b", "/aaa/.b")

	// dots that don't start a segment leave the path as it is
	testURIPathNormalize(t, &u, "/file.txt", "/file.txt")
	testURIPathNormalize(t, &u, "/static/js/app.min.js", "/static/js/app.min.js")
	testURIPathNormalize(t, &u, "/v1.2/a..b/c.", "/v1.2/a..b/c.")
	testURIPathNormalize(t, &u, "/a%2E%2Eb/c%2Ed", "/a..b/c.d")
	testURIPathNormalize(t, &u, "/.well-known/x.json", "/.well-known/x.json")

	// dot segments that only decoding or slash removal brings out
	testURIPathNormalize(t, &u, "/a%2F%2E%2E/b.c", "/b.c")
	testURIPathNormalize(t, &u, "/a//.//b.c", "/a/b.c")
}

// normalizePath skips removeDotSegments for a path without a separator
// followed by a dot; running it anyway must not change any result.
func TestNormalizePathDotSegmentShortcut(t *testing.T) {
	t.Parallel()

	allSteps := func(src []byte) []byte {
		dst := addLeadingSlash(nil, src)
		dst = decodeArgAppendNoPlus(dst, src)
		return removeDotSegments(removeSegments(dst, strSlashSlash))
	}
	var src []byte
	var walk func(n int)
	walk = func(n int) {
		if got, want := normalizePath(nil, src), allSteps(src); !bytes.Equal(got, want) {
			t.Fatalf("normalizePath(%q) = %q, want %q", src, got, want)
		}
		if n == 0 {
			return
		}
		for _, c := range []byte(`/\.a%2EF`) {
			src = append(src, c)
			walk(n - 1)
			src = src[:len(src)-1]
		}
	}
	walk(6)
}

func testURIPathNormalize(t *testing.T, u *URI, requestURI, expectedPath string) {
	u.Parse(nil, []byte(requestURI)) //nolint:errcheck
	if string(u.Path()) != expectedPath {
		t.Fatalf("Unexpected path %q. Expected %q. requestURI=%q", u.Path(), expectedPath, requestURI)
	}
}

func TestURINoNormalization(t *testing.T) {
	t.Parallel()

	var u URI
	irregularPath := "/aaa%2Fbbb%2F%2E.%2Fxxx"
	u.Parse(nil, []byte(irregularPath)) //nolint:errcheck
	u.DisablePathNormalizing = true
	if string(u.RequestURI()) != irregularPath {
		t.Fatalf("Unexpected path %q. Expected %q.", u.Path(), irregularPath)
	}
}

func TestURICopyTo(t *testing.T) {
	t.Parallel()

	var u URI
	var copyU URI
	u.CopyTo(&copyU)
	if !reflect.DeepEqual(&u, &copyU) { //nolint:govet // neither uri has a parse error
		t.Fatalf("URICopyTo fail, u: \n%+v\ncopyu: \n%+v\n", &u, &copyU)
	}

	u.UpdateBytes([]byte("https://example.com/foo?bar=baz&baraz#qqqq"))
	u.CopyTo(&copyU)
	if !reflect.DeepEqual(&u, &copyU) { //nolint:govet // neither uri has a parse error
		t.Fatalf("URICopyTo fail, u: \n%+v\ncopyu: \n%+v\n", &u, &copyU)
	}
}

func TestURIFullURI(t *testing.T) {
	t.Parallel()

	var args Args

	// empty scheme, path and hash
	testURIFullURI(t, "", "example.com", "", "", &args, "http://example.com/")

	// empty scheme and hash
	testURIFullURI(t, "", "example.com", "/foo/bar", "", &args, "http://example.com/foo/bar")

	// empty hash
	testURIFullURI(t, "fTP", "example.com", "/foo", "", &args, "ftp://example.com/foo")

	// empty args
	testURIFullURI(t, "https", "example.com", "/", "aaa", &args, "https://example.com/#aaa")

	// non-empty args and non-ASCII path
	args.Set("foo", "bar")
	args.Set("xxx", "йух")
	testURIFullURI(t, "", "example.com", "/тест123", "2er", &args, "http://example.com/%D1%82%D0%B5%D1%81%D1%82123?foo=bar&xxx=%D0%B9%D1%83%D1%85#2er")

	// test with empty args and non-empty query string
	var u URI
	u.Parse([]byte("example.com"), []byte("/foo?bar=baz&baraz#qqqq")) //nolint:errcheck
	uri := u.FullURI()
	expectedURI := "http://example.com/foo?bar=baz&baraz#qqqq"
	if string(uri) != expectedURI {
		t.Fatalf("Unexpected URI: %q. Expected %q", uri, expectedURI)
	}
}

func testURIFullURI(t *testing.T, scheme, host, path, hash string, args *Args, expectedURI string) {
	var u URI

	u.SetScheme(scheme)
	u.SetHost(host)
	u.SetPath(path)
	u.SetHash(hash)
	args.CopyTo(u.QueryArgs())

	uri := u.FullURI()
	if string(uri) != expectedURI {
		t.Fatalf("Unexpected URI: %q. Expected %q", uri, expectedURI)
	}
}

func TestURIParseNilHost(t *testing.T) {
	t.Parallel()

	testURIParseScheme(t, "http://example.com/foo?bar#baz", "http", "example.com", "/foo?bar", "baz")
	testURIParseScheme(t, "HTtP://example.com/", "http", "example.com", "/", "")
	testURIParseScheme(t, "://example.com/xyz", "http", "example.com", "/xyz", "")
	testURIParseScheme(t, "//example.com/foobar", "http", "example.com", "/foobar", "")
	testURIParseScheme(t, "fTP://example.com", "ftp", "example.com", "/", "")
	testURIParseScheme(t, "httPS://example.com", "https", "example.com", "/", "")

	// missing slash after hostname
	testURIParseScheme(t, "http://example.com?baz=111", "http", "example.com", "/?baz=111", "")

	// slash in args
	testURIParseScheme(t, "http://example.com?baz=111/222/xyz", "http", "example.com", "/?baz=111/222/xyz", "")
	testURIParseScheme(t, "http://example.com?111/222/xyz", "http", "example.com", "/?111/222/xyz", "")
}

func TestURIParseDoubleSlashWithoutColon(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		host, uri, wantHost, wantRequestURI string
	}{
		{"", "http//evil.example/x", "", "/http/evil.example/x"},
		{"", "a//b", "", "/a/b"},
		{"good.example", "http//evil.example/x", "good.example", "/http/evil.example/x"},
		// The "://" is in the query.
		{"good.example", "http//evil.example/?://", "good.example", "/http/evil.example/?://"},
		{"good.example", "http://other.example/x", "other.example", "/x"},
		{"good.example", "://other.example/x", "other.example", "/x"},
	} {
		var u URI
		if err := u.Parse([]byte(tc.host), []byte(tc.uri)); err != nil {
			t.Errorf("host %q, uri %q: unexpected error: %v", tc.host, tc.uri, err)
			continue
		}
		if string(u.Host()) != tc.wantHost || string(u.RequestURI()) != tc.wantRequestURI {
			t.Errorf("host %q, uri %q: got host %q and request uri %q, want %q and %q",
				tc.host, tc.uri, u.Host(), u.RequestURI(), tc.wantHost, tc.wantRequestURI)
		}
	}
}

func testURIParseScheme(t *testing.T, uri, expectedScheme, expectedHost, expectedRequestURI, expectedHash string) {
	var u URI
	u.Parse(nil, []byte(uri)) //nolint:errcheck
	if string(u.Scheme()) != expectedScheme {
		t.Fatalf("Unexpected scheme %q. Expecting %q for uri %q", u.Scheme(), expectedScheme, uri)
	}
	if string(u.Host()) != expectedHost {
		t.Fatalf("Unexpected host %q. Expecting %q for uri %q", u.Host(), expectedHost, uri)
	}
	if string(u.RequestURI()) != expectedRequestURI {
		t.Fatalf("Unexpected requestURI %q. Expecting %q for uri %q", u.RequestURI(), expectedRequestURI, uri)
	}
	if string(u.hash) != expectedHash {
		t.Fatalf("Unexpected hash %q. Expecting %q for uri %q", u.hash, expectedHash, uri)
	}
}

func TestIsHttp(t *testing.T) {
	var u URI
	if !u.isHTTP() || u.isHTTPS() {
		t.Fatalf("http scheme is assumed by default and not https")
	}
	u.SetSchemeBytes([]byte{})
	if !u.isHTTP() || u.isHTTPS() {
		t.Fatalf("empty scheme must be threaten as http and not https")
	}
	u.SetScheme("http")
	if !u.isHTTP() || u.isHTTPS() {
		t.Fatalf("scheme must be threaten as http and not https")
	}
	u.SetScheme("https")
	if !u.isHTTPS() || u.isHTTP() {
		t.Fatalf("scheme must be threaten as https and not http")
	}
	u.SetScheme("dav")
	if u.isHTTPS() || u.isHTTP() {
		t.Fatalf("scheme must be threaten as not http and not https")
	}
}

func TestURIParse(t *testing.T) {
	t.Parallel()

	var u URI

	// no args
	testURIParse(t, &u, "example.com", "sdfdsf",
		"http://example.com/sdfdsf", "example.com", "/sdfdsf", "sdfdsf", "", "")

	// args
	testURIParse(t, &u, "example.com", "/aa?ss",
		"http://example.com/aa?ss", "example.com", "/aa", "/aa", "ss", "")

	// args and hash
	testURIParse(t, &u, "example.com", "/a.b.c?def=gkl#mnop",
		"http://example.com/a.b.c?def=gkl#mnop", "example.com", "/a.b.c", "/a.b.c", "def=gkl", "mnop")

	// an explicit empty fragment is preserved, like an explicit empty query
	testURIParse(t, &u, "example.com", "/path#",
		"http://example.com/path#", "example.com", "/path", "/path", "", "")
	testURIParse(t, &u, "example.com", "/path?x=1#",
		"http://example.com/path?x=1#", "example.com", "/path", "/path", "x=1", "")

	// '?' and '#' in hash
	testURIParse(t, &u, "example.com", "/foo#bar?baz=aaa#bbb",
		"http://example.com/foo#bar?baz=aaa#bbb", "example.com", "/foo", "/foo", "", "bar?baz=aaa#bbb")

	// encoded path
	testURIParse(t, &u, "example.com", "/Test%20+%20%D0%BF%D1%80%D0%B8?asdf=%20%20&s=12#sdf",
		"http://example.com/Test%20+%20%D0%BF%D1%80%D0%B8?asdf=%20%20&s=12#sdf", "example.com", "/Test + при", "/Test%20+%20%D0%BF%D1%80%D0%B8", "asdf=%20%20&s=12", "sdf")

	// host in uppercase
	testURIParse(t, &u, "example.com", "/bC?De=F#Gh",
		"http://example.com/bC?De=F#Gh", "example.com", "/bC", "/bC", "De=F", "Gh")

	// uri with hostname
	testURIParse(t, &u, "example.com", "http://example.com/foo/bar?baz=aaa#ddd",
		"http://example.com/foo/bar?baz=aaa#ddd", "example.com", "/foo/bar", "/foo/bar", "baz=aaa", "ddd")
	testURIParse(t, &u, "example.net", "https://example.com/f/b%20r?baz=aaa#ddd",
		"https://example.com/f/b%20r?baz=aaa#ddd", "example.com", "/f/b r", "/f/b%20r", "baz=aaa", "ddd")

	// no slash after hostname in uri
	testURIParse(t, &u, "example.com", "http://example.com",
		"http://example.com/", "example.com", "/", "/", "", "")

	// uppercase hostname in uri
	testURIParse(t, &u, "example.net", "http://EXAMPLE.COM/aaa",
		"http://example.com/aaa", "example.com", "/aaa", "/aaa", "", "")

	// http:// in query params
	testURIParse(t, &u, "example.com", "/foo?bar=http://example.org",
		"http://example.com/foo?bar=http://example.org", "example.com", "/foo", "/foo", "bar=http://example.org", "")

	testURIParse(t, &u, "example.com", "//relative",
		"http://example.com/relative", "example.com", "/relative", "//relative", "", "")

	testURIParse(t, &u, "", "//example.com//absolute",
		"http://example.com/absolute", "example.com", "/absolute", "//absolute", "", "")

	testURIParse(t, &u, "", "//example.com\r\n\r\nGET x",
		"http:///", "", "/", "", "", "")

	testURIParse(t, &u, "", "http://[fe80::1%25en0]/",
		"http://[fe80::1%25en0]/", "[fe80::1%en0]", "/", "/", "", "")

	testURIParse(t, &u, "", "http://[fe80::1%25en0]:8080/",
		"http://[fe80::1%25en0]:8080/", "[fe80::1%en0]:8080", "/", "/", "", "")

	testURIParse(t, &u, "", "http://hello.世界.com/foo",
		"http://hello.世界.com/foo", "hello.世界.com", "/foo", "/foo", "", "")

	testURIParse(t, &u, "", "http://hello.%e4%b8%96%e7%95%8c.com/foo",
		"http://hello.世界.com/foo", "hello.世界.com", "/foo", "/foo", "", "")
}

func testURIParse(t *testing.T, u *URI, host, uri,
	expectedURI, expectedHost, expectedPath, expectedPathOriginal, expectedArgs, expectedHash string,
) {
	u.Parse([]byte(host), []byte(uri)) //nolint:errcheck

	if !bytes.Equal(u.FullURI(), []byte(expectedURI)) {
		t.Fatalf("Unexpected uri %q. Expected %q. host=%q, uri=%q", u.FullURI(), expectedURI, host, uri)
	}
	if !bytes.Equal(u.Host(), []byte(expectedHost)) {
		t.Fatalf("Unexpected host %q. Expected %q. host=%q, uri=%q", u.Host(), expectedHost, host, uri)
	}
	if !bytes.Equal(u.PathOriginal(), []byte(expectedPathOriginal)) {
		t.Fatalf("Unexpected original path %q. Expected %q. host=%q, uri=%q", u.PathOriginal(), expectedPathOriginal, host, uri)
	}
	if !bytes.Equal(u.Path(), []byte(expectedPath)) {
		t.Fatalf("Unexpected path %q. Expected %q. host=%q, uri=%q", u.Path(), expectedPath, host, uri)
	}
	if !bytes.Equal(u.QueryString(), []byte(expectedArgs)) {
		t.Fatalf("Unexpected args %q. Expected %q. host=%q, uri=%q", u.QueryString(), expectedArgs, host, uri)
	}
	if !bytes.Equal(u.Hash(), []byte(expectedHash)) {
		t.Fatalf("Unexpected hash %q. Expected %q. host=%q, uri=%q", u.Hash(), expectedHash, host, uri)
	}
}

func TestURIWithQuerystringOverride(t *testing.T) {
	t.Parallel()

	var u URI
	u.SetQueryString("q1=foo&q2=bar")
	u.QueryArgs().Add("q3", "baz")
	u.SetQueryString("q1=foo&q2=bar&q4=quux")
	uriString := string(u.RequestURI())

	if uriString != "/?q1=foo&q2=bar&q4=quux" {
		t.Fatalf("Expected Querystring to be overridden but was %q ", uriString)
	}
}

func TestInvalidUrl(t *testing.T) {
	url := `https://.çèéà@&~!&:=\\/\"'~<>|+-*()[]{}%$;,¥&&$22|||<>< 4ly8lzjmoNx233AXELDtyaFQiiUH-fd8c-CnXUJVYnGIs4Uwr-bptom5GCnWtsGMQxeM2ZhoKE973eKgs2Sjh6RePnyaLpCi6SiNSLevcMoraARrp88L-SgtKqd-XHAtSI8hiPRiXPQmDIA4BGhSgoc0nfn1PoYuGKKmDcZ04tANRc3iz4aF4-A1UrO8bLHTH7MEJvzx.someqa.fr/A/?&QS_BEGIN<&8{b'Ob=p*f> QS_END`

	u := AcquireURI()
	defer ReleaseURI(u)

	if err := u.Parse(nil, []byte(url)); err == nil {
		t.Fail()
	}
}

func TestNoOverwriteInput(t *testing.T) {
	str := `//%AA`
	url := []byte(str)

	u := AcquireURI()
	defer ReleaseURI(u)

	if err := u.Parse(nil, url); err != nil {
		t.Error(err)
	}

	if string(url) != str {
		t.Error()
	}

	if u.String() != "http://\xaa/" {
		t.Errorf("%q", u.String())
	}
}

func TestFragmentInHost(t *testing.T) {
	url := "http://google.com#@github.com"
	u := AcquireURI()
	defer ReleaseURI(u)

	if err := u.Parse(nil, []byte(url)); err != nil {
		t.Fatal(err)
	}

	if got := string(u.Host()); got != "google.com" {
		t.Fatalf("Unexpected host %q. Expected %q", got, "google.com")
	}
}

func TestURIRequestURIEmptyPathWithQuery(t *testing.T) {
	t.Parallel()

	var u URI
	if err := u.Parse(nil, []byte("http://example.com?foo=bar")); err != nil {
		t.Fatal(err)
	}

	if got := string(u.RequestURI()); got != "/?foo=bar" {
		t.Fatalf("unexpected RequestURI %q. Expecting %q", got, "/?foo=bar")
	}

	u.DisablePathNormalizing = true
	if got := string(u.RequestURI()); got != "/?foo=bar" {
		t.Fatalf("unexpected RequestURI with DisablePathNormalizing %q. Expecting %q", got, "/?foo=bar")
	}
}

func TestURIRequestURIBytes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		uri        string
		normalized string
		original   string
	}{
		// An authority-form CONNECT target is parsed as a path without a
		// leading slash.
		{uri: "example.com:443", normalized: "/example.com:443", original: "example.com:443"},
		{uri: "[2001:db8::1]:443", normalized: "/%5B2001:db8::1%5D:443", original: "[2001:db8::1]:443"},
		{uri: "//example.com:443", normalized: "/example.com:443", original: "//example.com:443"},
		{uri: "/a//b/../c?x=y", normalized: "/a/c?x=y", original: "/a//b/../c?x=y"},
		{uri: "", normalized: "/", original: "/"},
	} {
		t.Run(tc.uri, func(t *testing.T) {
			t.Parallel()

			var u URI
			if err := u.Parse([]byte("example.com:443"), []byte(tc.uri)); err != nil {
				t.Fatal(err)
			}

			// The argument decides the normalization, whatever
			// DisablePathNormalizing holds.
			for _, disable := range []bool{false, true} {
				u.DisablePathNormalizing = disable
				if got := string(u.requestURIBytes(false)); got != tc.normalized {
					t.Fatalf("unexpected normalized request uri with DisablePathNormalizing=%v %q. Expecting %q", disable, got, tc.normalized)
				}
				if got := string(u.requestURIBytes(true)); got != tc.original {
					t.Fatalf("unexpected original request uri with DisablePathNormalizing=%v %q. Expecting %q", disable, got, tc.original)
				}
			}

			// RequestURI keeps following DisablePathNormalizing.
			u.DisablePathNormalizing = false
			if got := string(u.RequestURI()); got != tc.normalized {
				t.Fatalf("unexpected RequestURI %q. Expecting %q", got, tc.normalized)
			}
			u.DisablePathNormalizing = true
			if got := string(u.RequestURI()); got != tc.original {
				t.Fatalf("unexpected RequestURI with DisablePathNormalizing %q. Expecting %q", got, tc.original)
			}
		})
	}
}

func TestURIRequestURIAfterDeletingAllQueryArgs(t *testing.T) {
	t.Parallel()

	var u URI
	if err := u.Parse(nil, []byte("http://example.com/path?a=1")); err != nil {
		t.Fatal(err)
	}

	u.QueryArgs().Del("a")

	if got := string(u.RequestURI()); got != "/path" {
		t.Fatalf("unexpected RequestURI %q; want %q", got, "/path")
	}
}

func TestURIRequestURIAfterResettingQueryArgs(t *testing.T) {
	t.Parallel()

	var u URI
	if err := u.Parse(nil, []byte("http://example.com/path?a=1&b=2")); err != nil {
		t.Fatal(err)
	}

	u.QueryArgs().Reset()

	if got := string(u.RequestURI()); got != "/path" {
		t.Fatalf("unexpected RequestURI %q; want %q", got, "/path")
	}
}

func TestURIParseSchemeInQueryKeepsOriginForm(t *testing.T) {
	t.Parallel()

	// A scheme in the query is part of the origin-form request target.
	var u URI
	if err := u.Parse([]byte("a"), []byte("/x?u=a://b")); err != nil {
		t.Fatal(err)
	}
	if string(u.Host()) != "a" || string(u.Path()) != "/x" || string(u.QueryString()) != "u=a://b" {
		t.Fatalf("got host %q path %q query %q", u.Host(), u.Path(), u.QueryString())
	}
	if err := u.Parse([]byte("a"), []byte("//host/p?u=a://b")); err != nil {
		t.Fatal(err)
	}
	if string(u.Host()) != "a" || string(u.Path()) != "/host/p" || string(u.QueryString()) != "u=a://b" {
		t.Fatalf("got host %q path %q query %q", u.Host(), u.Path(), u.QueryString())
	}
}

func TestURIParseHostMemoAliasedArgument(t *testing.T) {
	t.Parallel()

	// Parse may be handed the URI's own host; the memo must key on the bytes
	// as passed, not on what parseHost made of them in place.
	var u URI
	u.SetHost("%c3%b6.example")
	if err := u.Parse(u.Host(), []byte("/")); err != nil {
		t.Fatal(err)
	}
	if string(u.Host()) != "\xc3\xb6.example" {
		t.Fatalf("host %q", u.Host())
	}
	if err := u.Parse([]byte("\xc3\xb6.examplemple"), []byte("/")); err != nil {
		t.Fatal(err)
	}
	if string(u.Host()) != "\xc3\xb6.examplemple" {
		t.Fatalf("host %q: the memo key was taken after the in-place rewrite", u.Host())
	}
	// A failed parse leaves no key behind.
	if err := u.Parse([]byte("a b"), []byte("/")); err == nil {
		t.Fatal("expected an error for an authority with a space")
	}
	if len(u.hostRaw) != 0 {
		t.Fatalf("memo key %q retained after a failed parse", u.hostRaw)
	}
}

func TestStringContainsCTLByteEveryPosition(t *testing.T) {
	t.Parallel()

	// Word-at-a-time scanning has to agree with the byte definition for every
	// byte at every alignment: two full words plus a tail.
	for c := range 256 {
		want := c < 0x20 || c == 0x7f
		for pos := range 21 {
			s := bytes.Repeat([]byte{'a'}, 21)
			s[pos] = byte(c)
			if got := stringContainsCTLByte(s); got != want {
				t.Fatalf("byte %#x at %d: got %v, want %v", c, pos, got, want)
			}
			if got := stringContainsCTLByte(s[:pos+1]); got != want {
				t.Fatalf("byte %#x ending at %d: got %v, want %v", c, pos, got, want)
			}
		}
	}
	if stringContainsCTLByte(nil) {
		t.Fatal("nil must not contain a CTL byte")
	}
}
