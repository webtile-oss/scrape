package netutil

import (
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

func TestNormalizeURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		raw      string
		want     string
		wantCode rcerr.Code
	}{
		{name: "https kept and host lowercased", raw: "https://Example.COM/Path", want: "https://example.com/Path"},
		{name: "fragment dropped", raw: "https://example.com/a#frag", want: "https://example.com/a"},
		{name: "scheme-less defaults to https", raw: "example.com/docs", want: "https://example.com/docs"},
		{name: "surrounding whitespace trimmed", raw: "  example.com/a  \n", want: "https://example.com/a"},
		{name: "scheme lowercased", raw: "HTTP://Example.com", want: "http://example.com"},
		{name: "port kept", raw: "example.com:8080/x", want: "https://example.com:8080/x"},
		{name: "scheme-less url with :// in path defaults to https", raw: "example.com/proxy/https://other.example/page", want: "https://example.com/proxy/https://other.example/page"},
		{name: "scheme-less url with :// in query defaults to https", raw: "example.com/redirect?u=http://x.com/", want: "https://example.com/redirect?u=http://x.com/"},
		{name: "scheme-less url with :// in fragment defaults to https", raw: "example.com/a#http://b", want: "https://example.com/a"},
		{name: "archive-style url defaults to https", raw: "web.archive.org/web/https://example.com", want: "https://web.archive.org/web/https://example.com"},
		{name: "port 65535 accepted", raw: "example.com:65535", want: "https://example.com:65535"},
		{name: "port above 65535 rejected", raw: "http://example.test:99999/", wantCode: rcerr.CodeInvalidURL},
		{name: "port zero rejected", raw: "http://example.test:0/", wantCode: rcerr.CodeInvalidURL},
		{name: "space in path percent-encoded", raw: "example.com/a b", want: "https://example.com/a%20b"},
		{name: "file scheme rejected", raw: "file:///etc/passwd", wantCode: rcerr.CodeInvalidURL},
		{name: "ftp scheme rejected", raw: "ftp://example.com/file", wantCode: rcerr.CodeInvalidURL},
		{name: "gopher scheme rejected", raw: "gopher://example.com", wantCode: rcerr.CodeInvalidURL},
		{name: "javascript scheme rejected", raw: "javascript://alert(1)", wantCode: rcerr.CodeInvalidURL},
		{name: "bare javascript colon rejected", raw: "javascript:alert(1)", wantCode: rcerr.CodeInvalidURL},
		{name: "empty input rejected", raw: "", wantCode: rcerr.CodeInvalidURL},
		{name: "whitespace only rejected", raw: "   ", wantCode: rcerr.CodeInvalidURL},
		{name: "scheme without host rejected", raw: "https://", wantCode: rcerr.CodeInvalidURL},
		{name: "port without host rejected", raw: "https://:8080", wantCode: rcerr.CodeInvalidURL},
		{name: "userinfo with password rejected", raw: "https://user:pw@example.com/", wantCode: rcerr.CodeInvalidURL}, //nolint:gosec // Fixture URL asserting userinfo is rejected, not a credential.
		{name: "userinfo without password rejected", raw: "https://user@example.com", wantCode: rcerr.CodeInvalidURL},
		{name: "scheme-less userinfo rejected", raw: "user:pw@example.com/a", wantCode: rcerr.CodeInvalidURL},
		{name: "mailto rejected", raw: "mailto:x@y.com", wantCode: rcerr.CodeInvalidURL},
		{name: "decimal loopback host canonicalized", raw: "http://2130706433/", want: "http://127.0.0.1/"},
		{name: "hex host with uppercase prefix, port, path and query", raw: "HTTP://0X7F000001:8080/a?b=c", want: "http://127.0.0.1:8080/a?b=c"},
		{name: "octal first part scheme-less with path", raw: "0177.0.0.1/x", want: "https://127.0.0.1/x"},
		{name: "two-part host with port and fragment", raw: "127.1:81/p#frag", want: "https://127.0.0.1:81/p"},
		{name: "trailing dot dropped from numeric host", raw: "http://127.0.0.1./", want: "http://127.0.0.1/"},
		{name: "hex first part and two parts", raw: "https://0x7f.1/", want: "https://127.0.0.1/"},
		{name: "public decimal host with query", raw: "https://134744072/search?q=1", want: "https://8.8.8.8/search?q=1"},
		{name: "zero host", raw: "http://0/", want: "http://0.0.0.0/"},
		{name: "hostname starting with digits unchanged", raw: "3com.com", want: "https://3com.com"},
		{name: "bracketed ipv6 literal with embedded ipv4 unchanged", raw: "http://[::ffff:127.0.0.1]:8080/", want: "http://[::ffff:127.0.0.1]:8080/"},
		{name: "numeric host above 32 bits rejected", raw: "http://4294967296/", wantCode: rcerr.CodeInvalidURL},
		{name: "numeric host with invalid octal digit rejected", raw: "http://08.1.1.1/", wantCode: rcerr.CodeInvalidURL},
		{name: "numeric host with five parts rejected", raw: "http://1.2.3.4.5/", wantCode: rcerr.CodeInvalidURL},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := NormalizeURL(tt.raw)
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("NormalizeURL(%q) error = %v", tt.raw, err)
			}
			if got.String() != tt.want {
				t.Fatalf("NormalizeURL(%q) = %q, want %q", tt.raw, got.String(), tt.want)
			}
		})
	}
}

// requireCode fails the test unless err is an rcerr.Error with the wanted code.
func requireCode(t *testing.T, err error, want rcerr.Code) {
	t.Helper()
	code, ok := rcerr.CodeOf(err)
	if !ok || code != want {
		t.Fatalf("error = %v, want code %s", err, want)
	}
}
