package escalate

import (
	"net/http"
	"strings"
)

// challengeScanLimit bounds how much of a response body DetectChallenge scans.
const challengeScanLimit = 256 << 10

// DetectChallenge reports whether a response is a WAF or CAPTCHA challenge page.
//
// Strong markers (the cf-mitigated header and the exact "Just a moment..." title) match at any status from 200 to 599. Vendor markers (DataDome,
// PerimeterX, Akamai, and the Cloudflare challenge-platform path) match only at statuses 403, 429, and 503.
// Only the first 256 KiB of body is scanned. vendor is empty when blocked is false.
func DetectChallenge(status int, header http.Header, body string) (blocked bool, vendor string) {
	if status < 200 || status > 599 {
		return false, ""
	}
	scanned := body
	if len(scanned) > challengeScanLimit {
		scanned = scanned[:challengeScanLimit]
	}
	if headerEqualFold(header, "cf-mitigated", "challenge") || hasJustAMomentTitle(scanned) {
		return true, "cloudflare"
	}

	switch status {
	case http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable:
	default:
		return false, ""
	}
	switch {
	case containsFoldASCII(scanned, "/cdn-cgi/challenge-platform"):
		return true, "cloudflare"
	case containsFoldASCII(scanned, "captcha-delivery.com") || headerHasKey(header, "x-datadome"):
		return true, "datadome"
	case containsFoldASCII(scanned, "px-captcha") || containsFoldASCII(scanned, "perimeterx") || containsFoldASCII(scanned, "/_px"):
		return true, "perimeterx"
	case containsFoldASCII(scanned, "errors.edgesuite.net") ||
		(containsFoldASCII(scanned, "reference #") && containsFoldASCII(scanned, "access denied")):
		return true, "akamai"
	}
	return false, ""
}

// hasJustAMomentTitle reports whether the first <title> element of s has exactly the text "Just a moment...".
func hasJustAMomentTitle(s string) bool {
	start := indexFoldASCII(s, "<title", 0)
	if start < 0 {
		return false
	}
	openEnd := strings.IndexByte(s[start:], '>')
	if openEnd < 0 {
		return false
	}
	textStart := start + openEnd + 1
	textEnd := indexFoldASCII(s, "</title", textStart)
	if textEnd < 0 {
		return false
	}
	return strings.TrimSpace(s[textStart:textEnd]) == "Just a moment..."
}

// headerEqualFold reports whether header has key (case-insensitive) with a value equal to value (case-insensitive).
func headerEqualFold(header http.Header, key, value string) bool {
	for k, values := range header {
		if !strings.EqualFold(k, key) {
			continue
		}
		for _, v := range values {
			if strings.EqualFold(v, value) {
				return true
			}
		}
	}
	return false
}

// headerHasKey reports whether header has key, compared case-insensitively.
func headerHasKey(header http.Header, key string) bool {
	for k := range header {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}
