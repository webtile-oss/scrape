package pipeline

import (
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// cookieHostMessage is the INVALID_REQUEST message for a caller Cookie that the browser tier cannot use. It never
// carries the cookie value.
const cookieHostMessage = "the Cookie header cannot be used in the browser for hosts without a registrable domain; use render http or a hostname"

// cookieBlocksBrowser reports whether the request headers carry a Cookie header and target has no registrable domain
// (an IP literal, localhost or a single-label name). The browser tier turns a caller Cookie into a jar cookie, and jar
// cookies are not scoped by port, so it refuses the combination (see docs/ARCHITECTURE.md 4.9). The rule mirrors the
// browser package's own check, which stays as the defence in depth behind this one.
func cookieBlocksBrowser(headers map[string]string, target *url.URL) bool {
	hasCookie := false
	for name := range headers {
		if strings.EqualFold(name, "Cookie") {
			hasCookie = true
			break
		}
	}
	if !hasCookie || target == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	}
	if host == "" {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	_, err := publicsuffix.EffectiveTLDPlusOne(host)
	return err != nil
}
