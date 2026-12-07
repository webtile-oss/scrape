// Package netutil validates and normalizes outbound URLs and pins outbound dials to validated IP addresses.
//
// It is the single SSRF guard for scraping: every outbound connection goes through PinnedDialer.
package netutil

import (
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// NormalizeURL canonicalizes a user-supplied URL.
//
// It trims surrounding whitespace, prefixes "https://" when the input has no scheme,
// accepts only http and https schemes, rejects URLs that carry userinfo or a port outside 1..65535,
// lowercases the host, rewrites a non-standard IPv4 host spelling such as "2130706433" or "0x7f.1"
// to its dotted quad (see CanonicalIPv4Host), and drops the fragment.
//
// A numeric host that is not a valid IPv4 address is rejected with INVALID_URL.
func NormalizeURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if !hasScheme(s) {
		s = "https://" + s
	}

	u, err := url.Parse(s)
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeInvalidURL, "parse URL", err)
	}
	if u.User != nil {
		return nil, rcerr.New(rcerr.CodeInvalidURL, "userinfo is not allowed")
	}

	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, rcerr.New(rcerr.CodeInvalidURL, "scheme must be http or https")
	}
	if u.Hostname() == "" {
		return nil, rcerr.New(rcerr.CodeInvalidURL, "host is required")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, rcerr.New(rcerr.CodeInvalidURL, "port must be 1 to 65535")
		}
	}

	u.Host = strings.ToLower(u.Host)
	canonical, numeric, err := canonicalNumericHost(u.Hostname())
	if numeric {
		if err != nil {
			return nil, rcerr.New(rcerr.CodeInvalidURL, "host is not a valid IPv4 address")
		}
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(canonical, port)
		} else {
			u.Host = canonical
		}
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u, nil
}

// hasScheme reports whether s begins with a URL scheme followed by "://".
//
// Only the text before the first "://" is examined, and it must be a valid scheme with no path,
// query, or fragment characters, so a "://" later in a scheme-less URL does not count.
func hasScheme(s string) bool {
	scheme, _, found := strings.Cut(s, "://")
	if !found || scheme == "" {
		return false
	}
	for i, c := range scheme {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}
