package browser

import (
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// refusedHeaderNames are the headers a caller cannot set for a browser render. Chromium manages them, or they are
// hop-by-hop headers that do not survive the request.
var refusedHeaderNames = []string{
	"Host",
	"Content-Length",
	"Transfer-Encoding",
	"Connection",
	"Upgrade",
	"Proxy-Connection",
	"Keep-Alive",
	"TE",
	"Trailer",
}

// proxyHeaderPrefix starts every header name that a caller cannot set. It is compared without case.
const proxyHeaderPrefix = "proxy-"

// cookieHeaderName is the caller header that becomes host-only cookies of the requested host, never a request header.
const cookieHeaderName = "Cookie"

// maxCookieBytes is the largest sum of the name and the value of one caller cookie. Chromium refuses a longer cookie
// after the browser has launched, so the rule is checked before any render.
const maxCookieBytes = 4096

// validateHeaders returns an INVALID_REQUEST error for the first header, in name order, that is not a valid HTTP
// field name or value, that holds a byte above 0x7F, that is refused or a Proxy-* header, that repeats another header's
// name without case, or whose Cookie value holds a malformed pair or a cookie longer than maxCookieBytes. The error names
// the header and never its value.
func validateHeaders(headers map[string]string) error {
	seen := make(map[string]struct{}, len(headers))
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		value := headers[name]
		lower := strings.ToLower(name)
		switch {
		case !httpguts.ValidHeaderFieldName(name):
			return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("header name %q is not a valid HTTP field name", name))
		case !httpguts.ValidHeaderFieldValue(value):
			return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("value of header %q is not a valid HTTP field value", name))
		case !isASCII(value):
			return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("value of header %q holds a byte above 0x7F", name))
		case strings.HasPrefix(lower, proxyHeaderPrefix):
			return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("header %q cannot be set for a browser render", name))
		case slices.ContainsFunc(refusedHeaderNames, func(refused string) bool { return strings.EqualFold(refused, name) }):
			return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("header %q cannot be set for a browser render", name))
		}
		if _, repeated := seen[lower]; repeated {
			return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("header %q is set more than once, names compared without case", name))
		}
		seen[lower] = struct{}{}
		if strings.EqualFold(name, cookieHeaderName) {
			if _, err := parseCookies(name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// isASCII reports whether every byte of s is at most 0x7F.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] > 0x7F {
			return false
		}
	}
	return true
}

// cookiePair is one name and value of a caller Cookie header.
type cookiePair struct {
	name  string
	value string
}

// parseCookies splits the value of the header name, a list "a=b; c=d", into its pairs. An empty segment is skipped. Every
// other segment needs a non-empty name before its first "=", no segment may hold a control character or DEL, and the
// name and the value of a pair together may not exceed maxCookieBytes. The error names the header and the position of
// the pair, never the value.
func parseCookies(name, value string) ([]cookiePair, error) {
	var pairs []cookiePair
	for i, segment := range strings.Split(value, ";") {
		segment = strings.Trim(segment, " \t")
		if segment == "" {
			continue
		}
		if hasControl(segment) {
			return nil, malformedCookie(name, i)
		}
		cookieName, cookieValue, found := strings.Cut(segment, "=")
		cookieName = strings.Trim(cookieName, " \t")
		if !found || cookieName == "" {
			return nil, malformedCookie(name, i)
		}
		cookieValue = strings.Trim(cookieValue, " \t")
		if len(cookieName)+len(cookieValue) > maxCookieBytes {
			return nil, rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("a cookie in the Cookie header is too long for the browser (%d bytes limit)", maxCookieBytes))
		}
		pairs = append(pairs, cookiePair{name: cookieName, value: cookieValue})
	}
	return pairs, nil
}

// malformedCookie returns the INVALID_REQUEST error of the pair at index (counted from 0) of the header name.
func malformedCookie(name string, index int) error {
	return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("cookie pair %d of header %q is malformed", index+1, name))
}

// hasControl reports whether s holds a byte below 0x20 or the byte 0x7F.
func hasControl(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7F {
			return true
		}
	}
	return false
}

// cookieParams returns the host-only cookies that the caller's Cookie header becomes for the page at origin. A cookie
// without a Domain attribute is sent to origin's host alone, not to its subdomains. It is Secure only when origin is
// https, and it is never HttpOnly. Headers without a Cookie header give no cookies.
func cookieParams(origin *url.URL, headers map[string]string) ([]*network.CookieParam, error) {
	name, value, found := cookieHeader(headers)
	if !found {
		return nil, nil
	}
	pairs, err := parseCookies(name, value)
	if err != nil {
		return nil, err
	}
	params := make([]*network.CookieParam, 0, len(pairs))
	for _, pair := range pairs {
		params = append(params, &network.CookieParam{
			Name:   pair.name,
			Value:  pair.value,
			URL:    origin.String(),
			Path:   "/",
			Secure: origin.Scheme == "https",
		})
	}
	return params, nil
}

// validateCookieHost returns an INVALID_REQUEST error when headers carry a cookie for a URL whose host has no registrable
// domain: an IP literal, localhost or a single-label name. Cookies are not scoped by port, so such a cookie would reach
// every other port of the host. The error names the Cookie header and never its value.
func validateCookieHost(rawURL string, headers map[string]string) error {
	origin, err := url.Parse(rawURL)
	if err != nil {
		return rcerr.New(rcerr.CodeInvalidURL, "URL does not parse")
	}
	cookies, err := cookieParams(origin, headers)
	if err != nil {
		return err
	}
	if len(cookies) == 0 || !exactSiteHost(asciiHost(origin.Hostname())) {
		return nil
	}
	return rcerr.New(rcerr.CodeInvalidRequest, "the Cookie header cannot be used in the browser for hosts without a registrable domain; use render http or a hostname")
}

// CheckHeaders returns the error that Render returns for rawURL and headers before it launches or uses a browser: the
// URL scheme, the header rules of validateHeaders and the Cookie rules of validateCookieHost, which include the size of
// each cookie. The error is an INVALID_URL or INVALID_REQUEST error and its message never holds a header value. The
// function performs no I/O, so a pipeline can refuse a request that must use the browser before any fetch.
func CheckHeaders(rawURL string, headers map[string]string) error {
	if err := checkRenderURL(rawURL); err != nil {
		return err
	}
	if err := validateHeaders(headers); err != nil {
		return err
	}
	return validateCookieHost(rawURL, headers)
}

// cookieHeader returns the name as given and the value of the caller's Cookie header, compared without case. found is
// false when headers has no Cookie header. validateHeaders refuses two headers with the same name without case.
func cookieHeader(headers map[string]string) (string, string, bool) {
	for headerName, headerValue := range headers {
		if strings.EqualFold(headerName, cookieHeaderName) {
			return headerName, headerValue, true
		}
	}
	return "", "", false
}

// withoutCookie returns a copy of headers without the Cookie header, compared without case. The caller's map is not
// changed. The result holds the headers that the requests of a render may carry.
func withoutCookie(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers))
	for name, value := range headers {
		if !strings.EqualFold(name, cookieHeaderName) {
			out[name] = value
		}
	}
	return out
}

// sameSite reports whether two hosts belong to one site: they share a registrable domain (eTLD+1). Hosts are compared
// exactly when either one has no registrable domain, is an IP literal, or is localhost, so 127.0.0.1 and 127.0.0.2 are
// different sites. An empty host is never the same site as another host.
func sameSite(hostA, hostB string) bool {
	hostA = strings.TrimSuffix(hostA, ".")
	hostB = strings.TrimSuffix(hostB, ".")
	if hostA == "" || hostB == "" {
		return false
	}
	if hostA == hostB {
		return true
	}
	if exactSiteHost(hostA) || exactSiteHost(hostB) {
		return false
	}
	domainA, errA := publicsuffix.EffectiveTLDPlusOne(hostA)
	domainB, errB := publicsuffix.EffectiveTLDPlusOne(hostB)
	return errA == nil && errB == nil && domainA == domainB
}

// exactSiteHost reports whether host has no registrable domain to compare: an IP literal, localhost, or a host
// without an eTLD+1.
func exactSiteHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	_, err := publicsuffix.EffectiveTLDPlusOne(host)
	return err != nil
}

// sameSiteRequest reports whether a request to target may carry the caller headers of a render of origin. Both URLs must
// be http or https, and a request over http is refused after an https origin. The hosts must share a site under sameSite.
// When either host has no registrable domain, the ports must match too.
func sameSiteRequest(origin, target *url.URL) bool {
	if !isHTTPURL(origin) || !isHTTPURL(target) {
		return false
	}
	if origin.Scheme == "https" && target.Scheme != "https" {
		return false
	}
	originHost := asciiHost(origin.Hostname())
	targetHost := asciiHost(target.Hostname())
	if !sameSite(originHost, targetHost) {
		return false
	}
	if exactSiteHost(originHost) || exactSiteHost(targetHost) {
		return effectivePort(origin) == effectivePort(target)
	}
	return true
}

// isHTTPURL reports whether u has the http or https scheme.
func isHTTPURL(u *url.URL) bool {
	return u.Scheme == "http" || u.Scheme == "https"
}

// effectivePort returns the port of u, or the default port of its scheme when the URL names none.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// asciiHost returns host in the form that the browser puts on the wire: lower case, without a trailing dot, and in the
// ASCII form of its IDNA lookup. A host that does not convert keeps its lower-case form.
func asciiHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return host
	}
	return ascii
}

// mergeHeaders returns the headers of a paused request with the caller's extra headers applied. A caller header replaces
// every request header of the same name, compared without case. Fetch.continueRequest replaces the whole header set, so
// the result carries the request's own headers too. The order is by name, so the result is deterministic.
func mergeHeaders(own network.Headers, extra map[string]string) []*fetch.HeaderEntry {
	extraNames := slices.Sorted(maps.Keys(extra))
	ownNames := slices.Sorted(maps.Keys(own))
	entries := make([]*fetch.HeaderEntry, 0, len(own)+len(extra))
	for _, name := range ownNames {
		if slices.ContainsFunc(extraNames, func(extraName string) bool { return strings.EqualFold(extraName, name) }) {
			continue
		}
		entries = append(entries, &fetch.HeaderEntry{Name: name, Value: fmt.Sprint(own[name])})
	}
	for _, name := range extraNames {
		entries = append(entries, &fetch.HeaderEntry{Name: name, Value: extra[name]})
	}
	return entries
}
