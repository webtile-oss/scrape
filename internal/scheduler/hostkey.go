package scheduler

import (
	"net"
	"net/url"
	"strings"
)

// HostKey returns the per-host limiter key for u: "scheme://host:port" with a lowercase host and the default
// port (80 for http, 443 for https) filled in when u has none. One trailing dot is removed from the host, so
// "example.com." and "example.com" share a key. For other schemes without a port the host is used as written,
// lowercased and without the trailing dot. u must not be nil.
func HostKey(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		port = defaultPort(scheme)
	}
	if port == "" {
		return scheme + "://" + strings.TrimSuffix(strings.ToLower(u.Host), ".")
	}
	return scheme + "://" + net.JoinHostPort(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), port)
}

// defaultPort returns the implicit port of scheme, or "" when it has none known to HostKey.
func defaultPort(scheme string) string {
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}
