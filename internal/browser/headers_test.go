package browser

import (
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

func TestValidateHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		headers map[string]string
		wantErr bool
	}{
		{name: "no headers", headers: nil},
		{name: "custom header", headers: map[string]string{"X-Api-Key": "value"}},
		{name: "empty value", headers: map[string]string{"X-Empty": ""}},
		{name: "name with a space", headers: map[string]string{"X Bad": "secret-value-xyz"}, wantErr: true},
		{name: "name with a colon", headers: map[string]string{"X:Bad": "secret-value-xyz"}, wantErr: true},
		{name: "value with a line break", headers: map[string]string{"X-Split": "a\r\nInjected: 1"}, wantErr: true},
		{name: "value with a NUL byte", headers: map[string]string{"X-Nul": "a\x00b"}, wantErr: true},
		{name: "Host refused", headers: map[string]string{"host": "evil.example"}, wantErr: true},
		{name: "Content-Length refused", headers: map[string]string{"Content-Length": "5"}, wantErr: true},
		{name: "Transfer-Encoding refused", headers: map[string]string{"Transfer-Encoding": "chunked"}, wantErr: true},
		{name: "Connection refused", headers: map[string]string{"connection": "close"}, wantErr: true},
		{name: "Upgrade refused", headers: map[string]string{"Upgrade": "websocket"}, wantErr: true},
		{name: "Proxy-Connection refused", headers: map[string]string{"Proxy-Connection": "keep-alive"}, wantErr: true},
		{name: "Keep-Alive refused", headers: map[string]string{"Keep-Alive": "timeout=5"}, wantErr: true},
		{name: "TE refused", headers: map[string]string{"TE": "trailers"}, wantErr: true},
		{name: "Trailer refused", headers: map[string]string{"Trailer": "Expires"}, wantErr: true},
		{name: "Proxy-Authorization refused", headers: map[string]string{"Proxy-Authorization": "Basic secret-value-xyz"}, wantErr: true},
		{name: "proxy- prefix refused without case", headers: map[string]string{"pRoXy-Custom": "secret-value-xyz"}, wantErr: true},
		{name: "value with byte 0xE9 refused", headers: map[string]string{"X-Latin": "caf\xe9-secret-value-xyz"}, wantErr: true},
		{name: "value with DEL refused", headers: map[string]string{"X-Del": "a\x7fb"}, wantErr: true},
		{name: "names repeated without case refused", headers: map[string]string{"X-Dup": "secret-value-one", "x-dup": "secret-value-two"}, wantErr: true},
		{name: "Cookie pair without equals refused", headers: map[string]string{"Cookie": "secret-value-xyz"}, wantErr: true},
		{name: "Cookie pair with empty name refused", headers: map[string]string{"cookie": "=secret-value-xyz"}, wantErr: true},
		{name: "Cookie pair with a tab inside refused", headers: map[string]string{"Cookie": "a\tb=secret-value-xyz"}, wantErr: true},
		{name: "Cookie pairs are valid", headers: map[string]string{"Cookie": "sid=abc123; theme=dark"}},
		{name: "empty Cookie value is valid", headers: map[string]string{"Cookie": ""}},
		{name: "Cookie pair at the 4096 byte limit is valid", headers: map[string]string{"Cookie": "a=" + strings.Repeat("x", 4095)}},
		{name: "Cookie pair over the 4096 byte limit refused", headers: map[string]string{"Cookie": "a=" + strings.Repeat("x", 4096)}, wantErr: true},
		{name: "custom header with a value of UTF-8 ASCII only", headers: map[string]string{"X-Lang": "en-US,en;q=0.9"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := validateHeaders(tt.headers)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("validateHeaders() error = %v, want nil", err)
				}
				return
			}
			code, ok := rcerr.CodeOf(err)
			if !ok || code != rcerr.CodeInvalidRequest {
				t.Fatalf("validateHeaders() error = %v, want INVALID_REQUEST", err)
			}
			for name, value := range tt.headers {
				if value != "" && strings.Contains(err.Error(), value) {
					t.Fatalf("error %q contains the value of header %q", err, name)
				}
			}
		})
	}
}

func TestSameSite(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "same host", a: "site.example", b: "site.example", want: true},
		{name: "same registrable domain on another host", a: "site.example", b: "cdn.site.example", want: true},
		{name: "deep subdomain of the same domain", a: "a.b.site.example", b: "c.site.example", want: true},
		{name: "different registrable domain", a: "site.example", b: "other.example", want: false},
		{name: "public suffix is not a site", a: "a.co.uk", b: "b.co.uk", want: false},
		{name: "two hosts under one public-suffix domain", a: "x.example.co.uk", b: "y.example.co.uk", want: true},
		{name: "IPv4 literals compare exactly", a: "127.0.0.1", b: "127.0.0.2", want: false},
		{name: "same IPv4 literal", a: "127.0.0.1", b: "127.0.0.1", want: true},
		{name: "IPv6 literal against a name", a: "::1", b: "site.example", want: false},
		{name: "localhost compares exactly", a: "localhost", b: "site.example", want: false},
		{name: "localhost subdomains compare exactly", a: "a.localhost", b: "b.localhost", want: false},
		{name: "single-label host compares exactly", a: "intranet", b: "site.example", want: false},
		{name: "trailing dot is ignored", a: "site.example.", b: "cdn.site.example", want: true},
		{name: "empty host is never the same site", a: "", b: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := sameSite(tt.a, tt.b); got != tt.want {
				t.Fatalf("sameSite(%q, %q) = %t, want %t", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestMergeHeaders(t *testing.T) {
	t.Parallel()

	own := network.Headers{
		"accept":    "text/html",
		"x-api-key": "from the browser",
		"Cookie":    "a=1",
	}
	extra := map[string]string{
		"X-Api-Key":     "caller",
		"Authorization": "Basic dXNlcjpwYXNz",
	}
	got := mergeHeaders(own, extra)
	want := []fetch.HeaderEntry{
		{Name: "Cookie", Value: "a=1"},
		{Name: "accept", Value: "text/html"},
		{Name: "Authorization", Value: "Basic dXNlcjpwYXNz"},
		{Name: "X-Api-Key", Value: "caller"},
	}
	if len(got) != len(want) {
		t.Fatalf("mergeHeaders() returned %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i, e := range got {
		if *e != want[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, *e, want[i])
		}
	}
}

func TestMergeHeadersKeepsOwnHeadersWithoutExtra(t *testing.T) {
	t.Parallel()

	got := mergeHeaders(network.Headers{"Accept": "*/*", "User-Agent": "ua"}, nil)
	names := make([]string, 0, len(got))
	for _, e := range got {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"Accept", "User-Agent"}) {
		t.Fatalf("names = %v, want the request's own headers", names)
	}
}

func TestParseCookies(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		want    []cookiePair
		wantErr bool
	}{
		{name: "two pairs", value: "sid=abc123; theme=dark", want: []cookiePair{{name: "sid", value: "abc123"}, {name: "theme", value: "dark"}}},
		{name: "value keeps its equals signs", value: "token=a=b=c", want: []cookiePair{{name: "token", value: "a=b=c"}}},
		{name: "spaces around the pair are trimmed", value: "  a = b  ", want: []cookiePair{{name: "a", value: "b"}}},
		{name: "empty value gives no pairs", value: ""},
		{name: "empty segments are skipped", value: "a=b;;c=d;", want: []cookiePair{{name: "a", value: "b"}, {name: "c", value: "d"}}},
		{name: "empty value of a pair is kept", value: "a=", want: []cookiePair{{name: "a", value: ""}}},
		{name: "pair without equals", value: "a=b; secret-value-xyz", wantErr: true},
		{name: "empty name", value: "=secret-value-xyz", wantErr: true},
		{name: "control character", value: "a\x01=secret-value-xyz", wantErr: true},
		{name: "DEL character", value: "a=b\x7f", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseCookies("Cookie", tt.value)
			if tt.wantErr {
				code, ok := rcerr.CodeOf(err)
				if !ok || code != rcerr.CodeInvalidRequest {
					t.Fatalf("parseCookies() error = %v, want INVALID_REQUEST", err)
				}
				if strings.Contains(err.Error(), "secret-value-xyz") {
					t.Fatalf("error %q contains the cookie value", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseCookies() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("parseCookies() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCookieParamsAreHostOnly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		origin     string
		wantSecure bool
	}{
		{name: "https origin is secure", origin: "https://site.example/page?q=1", wantSecure: true},
		{name: "http origin is not secure", origin: "http://site.example/page", wantSecure: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			origin := mustParseURL(t, tt.origin)
			got, err := cookieParams(origin, map[string]string{"Cookie": "sid=caller; theme=dark"})
			if err != nil {
				t.Fatalf("cookieParams() error = %v", err)
			}
			if len(got) != 2 {
				t.Fatalf("cookieParams() = %d cookies, want 2", len(got))
			}
			for _, c := range got {
				if c.URL != tt.origin {
					t.Errorf("cookie %s URL = %q, want %q", c.Name, c.URL, tt.origin)
				}
				if c.Domain != "" {
					t.Errorf("cookie %s Domain = %q, want none (host-only)", c.Name, c.Domain)
				}
				if c.Path != "/" {
					t.Errorf("cookie %s Path = %q, want /", c.Name, c.Path)
				}
				if c.Secure != tt.wantSecure {
					t.Errorf("cookie %s Secure = %t, want %t", c.Name, c.Secure, tt.wantSecure)
				}
				if c.HTTPOnly {
					t.Errorf("cookie %s HTTPOnly = true, want false", c.Name)
				}
			}
		})
	}
}

func TestCookieParamsWithoutCookieHeader(t *testing.T) {
	t.Parallel()

	got, err := cookieParams(mustParseURL(t, "http://site.example/"), map[string]string{"Authorization": "Basic x"})
	if err != nil || got != nil {
		t.Fatalf("cookieParams() = %+v, %v, want no cookies and no error", got, err)
	}
}

func TestWithoutCookieDropsOnlyCookie(t *testing.T) {
	t.Parallel()

	caller := map[string]string{"cookie": "sid=caller", "X-Api-Key": "k-secret-value"}
	got := withoutCookie(caller)
	if !maps.Equal(got, map[string]string{"X-Api-Key": "k-secret-value"}) {
		t.Fatalf("withoutCookie() = %+v, want only X-Api-Key", got)
	}
	if caller["cookie"] != "sid=caller" {
		t.Fatal("withoutCookie() changed the caller's map")
	}
}

func TestSameSiteRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		origin string
		target string
		want   bool
	}{
		{name: "same host and scheme", origin: "https://site.example/", target: "https://site.example/a", want: true},
		{name: "https origin refuses http target", origin: "https://site.example/", target: "http://site.example/a", want: false},
		{name: "https origin refuses http on another subdomain", origin: "https://site.example/", target: "http://cdn.site.example/a", want: false},
		{name: "http origin accepts https target", origin: "http://site.example/", target: "https://site.example/a", want: true},
		{name: "registrable domain ignores the port", origin: "http://site.example:8080/", target: "http://site.example:9090/", want: true},
		{name: "subdomain of the registrable domain", origin: "http://site.example/", target: "http://cdn.site.example/", want: true},
		{name: "other registrable domain", origin: "http://site.example/", target: "http://other.example/", want: false},
		{name: "IP literal same host and port", origin: "http://127.0.0.1:8080/", target: "http://127.0.0.1:8080/x", want: true},
		{name: "IP literal other port refused", origin: "http://127.0.0.1:8080/", target: "http://127.0.0.1:9090/", want: false},
		{name: "IP literal default port matches the explicit one", origin: "http://127.0.0.1/", target: "http://127.0.0.1:80/", want: true},
		{name: "IP literal neighbour refused", origin: "http://127.0.0.1/", target: "http://127.0.0.2/", want: false},
		{name: "IP literal https upgrade keeps the port", origin: "http://127.0.0.1:8080/", target: "https://127.0.0.1:8080/", want: true},
		{name: "IP literal https origin refuses http of the same port", origin: "https://127.0.0.1:8443/", target: "http://127.0.0.1:8443/", want: false},
		{name: "localhost other port refused", origin: "http://localhost:8080/", target: "http://localhost:8081/", want: false},
		{name: "IDN origin matches its punycode request", origin: "http://bücher.example/", target: "http://xn--bcher-kva.example/", want: true},
		{name: "case and trailing dot are ignored", origin: "http://site.example/", target: "http://Site.Example./", want: true},
		{name: "non-http scheme refused", origin: "http://site.example/", target: "ftp://site.example/", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := sameSiteRequest(mustParseURL(t, tt.origin), mustParseURL(t, tt.target)); got != tt.want {
				t.Fatalf("sameSiteRequest(%q, %q) = %t, want %t", tt.origin, tt.target, got, tt.want)
			}
		})
	}
}

func TestAsciiHost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		host string
		want string
	}{
		{host: "bücher.example", want: "xn--bcher-kva.example"},
		{host: "Bücher.Example.", want: "xn--bcher-kva.example"},
		{host: "site.example", want: "site.example"},
		{host: "127.0.0.1", want: "127.0.0.1"},
		{host: "::1", want: "::1"},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			t.Parallel()

			if got := asciiHost(tt.host); got != tt.want {
				t.Fatalf("asciiHost(%q) = %q, want %q", tt.host, got, tt.want)
			}
		})
	}
}

// mustParseURL parses raw and fails the test when it does not parse.
func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

func TestParseCookiesSizeLimit(t *testing.T) {
	t.Parallel()

	const wantMessage = "a cookie in the Cookie header is too long for the browser (4096 bytes limit)"
	tests := []struct {
		name       string
		cookieName string
		valueLen   int
		wantErr    bool
	}{
		{name: "name and value at the limit", cookieName: "a", valueLen: 4095},
		{name: "name counts toward the limit", cookieName: strings.Repeat("n", 100), valueLen: 3996},
		{name: "one byte over the limit", cookieName: "a", valueLen: 4096, wantErr: true},
		{name: "name pushes the pair over the limit", cookieName: strings.Repeat("n", 100), valueLen: 3997, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			value := "SECRET" + strings.Repeat("x", tt.valueLen-len("SECRET"))
			_, err := parseCookies("Cookie", tt.cookieName+"="+value)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("parseCookies() error = %v, want nil", err)
				}
				return
			}
			if code, ok := rcerr.CodeOf(err); !ok || code != rcerr.CodeInvalidRequest {
				t.Fatalf("parseCookies() error = %v, want INVALID_REQUEST", err)
			}
			if !strings.Contains(err.Error(), wantMessage) {
				t.Fatalf("error = %q, want it to contain %q", err, wantMessage)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("error %q contains the cookie value", err)
			}
		})
	}
}

func TestCheckHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		rawURL   string
		headers  map[string]string
		wantCode rcerr.Code
	}{
		{name: "no headers", rawURL: "https://site.example/"},
		{name: "custom header and registrable cookie", rawURL: "https://site.example/", headers: map[string]string{"X-Api-Key": "k", "Cookie": "sid=abc"}},
		{name: "Proxy header refused", rawURL: "https://site.example/", headers: map[string]string{"Proxy-Foo": "SECRET-proxy-value"}, wantCode: rcerr.CodeInvalidRequest},
		{name: "Connection refused", rawURL: "https://site.example/", headers: map[string]string{"Connection": "SECRET-connection-value"}, wantCode: rcerr.CodeInvalidRequest},
		{name: "non-ASCII value refused", rawURL: "https://site.example/", headers: map[string]string{"X-Name": "SECRET-caf\u00e9"}, wantCode: rcerr.CodeInvalidRequest},
		{name: "names repeated without case refused", rawURL: "https://site.example/", headers: map[string]string{"X-A": "SECRET-one", "x-a": "SECRET-two"}, wantCode: rcerr.CodeInvalidRequest},
		{name: "cookie too long refused", rawURL: "https://site.example/", headers: map[string]string{"Cookie": "a=SECRET" + strings.Repeat("x", 4096)}, wantCode: rcerr.CodeInvalidRequest},
		{name: "cookie on an IP literal refused", rawURL: "http://127.0.0.1:8080/", headers: map[string]string{"Cookie": "sid=SECRET-cookie-value"}, wantCode: rcerr.CodeInvalidRequest},
		{name: "cookie on a single-label host refused", rawURL: "http://intranet/", headers: map[string]string{"Cookie": "sid=SECRET-cookie-value"}, wantCode: rcerr.CodeInvalidRequest},
		{name: "unparseable URL refused", rawURL: "http://[::1", headers: map[string]string{"X-Api-Key": "k"}, wantCode: rcerr.CodeInvalidURL},
		{name: "scheme other than http and https refused", rawURL: "ftp://site.example/", wantCode: rcerr.CodeInvalidURL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := CheckHeaders(tt.rawURL, tt.headers)
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("CheckHeaders() error = %v, want nil", err)
				}
				return
			}
			if code, ok := rcerr.CodeOf(err); !ok || code != tt.wantCode {
				t.Fatalf("CheckHeaders() error = %v, want %s", err, tt.wantCode)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("error %q contains a header value", err)
			}
		})
	}
}

func TestValidateCookieHost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		rawURL  string
		headers map[string]string
		wantErr bool
	}{
		{name: "hostname with a registrable domain", rawURL: "http://site.example/", headers: map[string]string{"Cookie": "sid=abc"}},
		{name: "subdomain with a registrable domain", rawURL: "https://www.site.example/", headers: map[string]string{"Cookie": "sid=abc"}},
		{name: "IPv4 literal", rawURL: "http://127.0.0.1:8080/", headers: map[string]string{"Cookie": "sid=secret-value-xyz"}, wantErr: true},
		{name: "IPv6 literal", rawURL: "http://[::1]:8080/", headers: map[string]string{"Cookie": "sid=secret-value-xyz"}, wantErr: true},
		{name: "localhost", rawURL: "http://localhost:8080/", headers: map[string]string{"Cookie": "sid=secret-value-xyz"}, wantErr: true},
		{name: "single-label name", rawURL: "http://intranet/", headers: map[string]string{"cookie": "sid=secret-value-xyz"}, wantErr: true},
		{name: "IP literal without a Cookie header", rawURL: "http://127.0.0.1/", headers: map[string]string{"Authorization": "Basic x"}},
		{name: "IP literal with an empty Cookie header", rawURL: "http://127.0.0.1/", headers: map[string]string{"Cookie": ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := validateCookieHost(tt.rawURL, tt.headers)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("validateCookieHost() error = %v, want nil", err)
				}
				return
			}
			if code, ok := rcerr.CodeOf(err); !ok || code != rcerr.CodeInvalidRequest {
				t.Fatalf("validateCookieHost() error = %v, want INVALID_REQUEST", err)
			}
			if strings.Contains(err.Error(), "secret-value-xyz") {
				t.Fatalf("error %q contains the cookie value", err)
			}
		})
	}
}
