package escalate

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// challengeScanLimit bounds how much of a response body DetectChallenge scans.
const challengeScanLimit = 256 << 10

// DetectStrongChallenge reports whether a response carries a strong WAF or CAPTCHA challenge marker at any status
// from 200 to 599: the cf-mitigated: challenge header and the exact "Just a moment..." title (Cloudflare), and
// Reddit's two interstitials, its script check (title exactly "Reddit" and a form with the js_challenge and jsc_token
// fields) and its CAPTCHA page (title exactly "Reddit - Prove your humanity"). Only the first 256 KiB of body is
// scanned. vendor is empty when blocked is false.
func DetectStrongChallenge(status int, header http.Header, body string) (blocked bool, vendor string) {
	if status < 200 || status > 599 {
		return false, ""
	}
	scanned := challengeScanPrefix(body)
	title, hasTitle := firstTitle(scanned)
	if headerEqualFold(header, "cf-mitigated", "challenge") || (hasTitle && title == "Just a moment...") {
		return true, "cloudflare"
	}
	if hasTitle && isRedditChallenge(title, scanned) {
		return true, "reddit"
	}
	return false, ""
}

// challengeScanPrefix returns at most challengeScanLimit leading bytes of body.
func challengeScanPrefix(body string) string {
	if len(body) > challengeScanLimit {
		return body[:challengeScanLimit]
	}
	return body
}

// DetectChallenge reports whether a response is a WAF or CAPTCHA challenge page.
//
// Strong markers (DetectStrongChallenge) match at any status from 200 to 599. Vendor markers (DataDome, PerimeterX,
// Akamai, and the Cloudflare challenge-platform path) match only at statuses 401, 403, 429, and 503: a bot block
// answers with one of them (DataDome answers some sites with 401). Akamai is recognized by its error host, by
// "Reference #" next to "Access Denied", or by an Akamai reference ID such as 0.b797d817.1796735743.8527e56d. Only the
// first 256 KiB of body is scanned. vendor is empty when blocked is false.
func DetectChallenge(status int, header http.Header, body string) (blocked bool, vendor string) {
	if blocked, vendor := DetectStrongChallenge(status, header, body); blocked {
		return true, vendor
	}

	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable:
	default:
		return false, ""
	}
	scanned := challengeScanPrefix(body)
	switch {
	case containsFoldASCII(scanned, "/cdn-cgi/challenge-platform"):
		return true, "cloudflare"
	case containsFoldASCII(scanned, "captcha-delivery.com") || headerHasKey(header, "x-datadome"):
		return true, "datadome"
	case containsFoldASCII(scanned, "px-captcha") || containsFoldASCII(scanned, "perimeterx") || containsFoldASCII(scanned, "/_px"):
		return true, "perimeterx"
	case containsFoldASCII(scanned, "errors.edgesuite.net") ||
		(containsFoldASCII(scanned, "reference #") && containsFoldASCII(scanned, "access denied")) ||
		akamaiReferenceID.MatchString(scanned):
		return true, "akamai"
	}
	return false, ""
}

// akamaiReferenceID matches the reference ID that Akamai prints on its block pages: a short decimal, 8 hex digits, a
// 10-digit Unix time and a 1–16 hex suffix, separated by dots (for example 18.4f2a1102.1700000000.5d2a7b1c). It is
// applied to at most challengeScanLimit bytes and only at the block statuses; RE2 matching is linear in the input.
var akamaiReferenceID = regexp.MustCompile(`(?:^|[^0-9A-Za-z.])[0-9]{1,3}\.[0-9a-fA-F]{8}\.[12][0-9]{9}\.[0-9a-fA-F]{1,16}(?:$|[^0-9A-Za-z.])`)

// redditChallengeParams are the query parameters that Reddit's script check adds to the page address when it submits.
var redditChallengeParams = []string{"solution", "js_challenge", "jsc_token", "jsc_orig_r"}

// StripChallengeQuery returns u without the query parameters that Reddit's script check adds (solution, js_challenge,
// jsc_token, jsc_orig_r), or u itself when its host is not reddit.com or a subdomain or it lacks js_challenge and
// jsc_token. The other parameters keep their original order and raw encoding even when an unrelated parameter contains
// a semicolon or malformed percent-escape.
func StripChallengeQuery(u *url.URL) *url.URL {
	if u == nil || u.RawQuery == "" {
		return u
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host != "reddit.com" && !strings.HasSuffix(host, ".reddit.com") {
		return u
	}
	parts := strings.Split(u.RawQuery, "&")
	var hasChallenge, hasToken bool
	for _, part := range parts {
		name, _, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(name)
		if err != nil {
			continue
		}
		switch key {
		case "js_challenge":
			hasChallenge = true
		case "jsc_token":
			hasToken = true
		}
	}
	if !hasChallenge || !hasToken {
		return u
	}
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		name, _, _ := strings.Cut(part, "=")
		if key, err := url.QueryUnescape(name); err == nil && isRedditChallengeParam(key) {
			continue
		}
		kept = append(kept, part)
	}
	clean := *u
	clean.RawQuery = strings.Join(kept, "&")
	clean.ForceQuery = false
	return &clean
}

// isRedditChallengeParam reports whether name is one of redditChallengeParams.
func isRedditChallengeParam(name string) bool {
	for _, p := range redditChallengeParams {
		if name == p {
			return true
		}
	}
	return false
}

// isRedditChallenge reports whether a page with the given first title is one of Reddit's challenge interstitials:
// the script check, titled "Reddit" with a form that carries the js_challenge and jsc_token fields, or the CAPTCHA
// page titled "Reddit - Prove your humanity". A thread page is titled after the post and never matches.
func isRedditChallenge(title, body string) bool {
	switch title {
	case "Reddit - Prove your humanity":
		return true
	case "Reddit":
		return containsFoldASCII(body, `name="js_challenge"`) && containsFoldASCII(body, `name="jsc_token"`)
	}
	return false
}

// firstTitle returns the trimmed text of the first <title> element of s and true, or false when s has no complete
// <title> element.
func firstTitle(s string) (string, bool) {
	start := indexFoldASCII(s, "<title", 0)
	if start < 0 {
		return "", false
	}
	openEnd := strings.IndexByte(s[start:], '>')
	if openEnd < 0 {
		return "", false
	}
	textStart := start + openEnd + 1
	textEnd := indexFoldASCII(s, "</title", textStart)
	if textEnd < 0 {
		return "", false
	}
	return strings.TrimSpace(s[textStart:textEnd]), true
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
