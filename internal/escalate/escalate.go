// Package escalate decides whether a Tier 1 HTTP result is accepted or must be re-rendered in Tier 2.
//
// Classify and DetectChallenge are pure functions: they perform no I/O and start no goroutines.
// The rules follow docs/ARCHITECTURE.md section 4.3.
package escalate

import (
	"mime"
	"net/http"
	"strings"
)

// Action is the tier chosen for a scrape after Tier 1 completes.
type Action int

const (
	// AcceptHTTP keeps the Tier 1 result.
	AcceptHTTP Action = iota
	// UseBrowser escalates the scrape to Tier 2.
	UseBrowser
)

// Input describes a Tier 1 response and the caller's render options.
type Input struct {
	// Render is "auto", "http", or "browser". Empty means auto.
	Render      string
	WaitFor     int
	Screenshot  bool
	Mobile      bool
	Actions     bool
	StatusCode  int
	Header      http.Header
	ContentType string
	Body        string
}

// Decision is the outcome of Classify. Reason is the tag from docs/ARCHITECTURE.md section 4.3.
type Decision struct {
	Action Action
	Reason string
}

// Reason tags, one per row of the section 4.3 decision table.
const (
	reasonForcedHTTP            = "forced_http"
	reasonBrowserOptionRequired = "browser_option_required"
	reasonNonHTMLContent        = "non_html_content"
	reasonChallengeDetected     = "challenge_detected"
	reasonMetaRefresh           = "meta_refresh"
	reasonSPAShell              = "spa_shell"
	reasonScriptData            = "script_data"
	reasonEmptyContent          = "empty_content"
	reasonStaticSufficient      = "static_sufficient"
)

// visibleTextTarget is the non-whitespace rune count at which visible text is no longer short.
const visibleTextTarget = 250

// spaInlineScriptBytes is the inline script text length in bytes above which an empty SPA root counts as a shell.
const spaInlineScriptBytes = 10240

// noscriptVisibleTextLimit is the visible text length below which a <noscript> JavaScript message marks a shell.
const noscriptVisibleTextLimit = 40

// scriptDataMinBytes is the inline script text length in bytes from which a page with short content text is treated as
// built by its scripts (script_data). Structured-data scripts such as JSON-LD do not count.
const scriptDataMinBytes = 2048

// scriptAppMinBytes is the inline script text length in bytes from which a page with minimal non-chrome content
// (below noscriptVisibleTextLimit) and at least one non-analytics external script is treated as script_data.
const scriptAppMinBytes = 512

// Classify returns the Tier 1 disposition for in. The first matching check wins, in this order:
// forced_http, browser_option_required, non_html_content, challenge_detected, meta_refresh,
// spa_shell, empty_content, script_data, spa_shell for a wait interstitial, static_sufficient.
func Classify(in Input) Decision {
	if in.Render == "http" {
		return Decision{Action: AcceptHTTP, Reason: reasonForcedHTTP}
	}
	if in.Render == "browser" || in.WaitFor > 0 || in.Screenshot || in.Mobile || in.Actions {
		return Decision{Action: UseBrowser, Reason: reasonBrowserOptionRequired}
	}
	if !isHTMLContentType(in.ContentType) {
		return Decision{Action: AcceptHTTP, Reason: reasonNonHTMLContent}
	}
	if blocked, _ := DetectChallenge(in.StatusCode, in.Header, in.Body); blocked {
		return Decision{Action: UseBrowser, Reason: reasonChallengeDetected}
	}

	facts := scanHTML(in.Body)
	switch {
	case facts.metaRefresh:
		return Decision{Action: UseBrowser, Reason: reasonMetaRefresh}
	case isSPAShell(facts):
		return Decision{Action: UseBrowser, Reason: reasonSPAShell}
	case isEmptyContent(in.StatusCode, facts):
		return Decision{Action: UseBrowser, Reason: reasonEmptyContent}
	case isScriptDataPage(facts):
		return Decision{Action: UseBrowser, Reason: reasonScriptData}
	case isWaitInterstitial(in.StatusCode, facts):
		return Decision{Action: UseBrowser, Reason: reasonSPAShell}
	}
	return Decision{Action: AcceptHTTP, Reason: reasonStaticSufficient}
}

// isEmptyContent reports whether a 200 response carries no usable content: either no visible text at all, or only
// page chrome / hidden text alongside scripts that populate the page.
func isEmptyContent(statusCode int, facts htmlFacts) bool {
	if statusCode != http.StatusOK || facts.truncated {
		return false
	}
	if facts.visibleRunes == 0 {
		return true
	}
	return facts.contentRunes == 0 && (facts.externalScript || facts.inlineScriptBytes > 0)
}

// isScriptDataPage reports whether the page builds its content from inline scripts: its non-chrome content is shorter
// than visibleTextTarget and its inline scripts (excluding structured data) hold at least scriptDataMinBytes, or its
// non-chrome content is below noscriptVisibleTextLimit alongside both a non-analytics external script and at least
// scriptAppMinBytes of inline script. A truncated scan never matches, because text after the cut was not counted.
func isScriptDataPage(facts htmlFacts) bool {
	if facts.truncated {
		return false
	}
	if facts.contentRunes < visibleTextTarget && facts.dataScriptBytes >= scriptDataMinBytes {
		return true
	}
	return facts.contentRunes < noscriptVisibleTextLimit && facts.externalScript && facts.dataScriptBytes >= scriptAppMinBytes
}

// isSPAShell reports whether the page is a client-rendered shell: an empty SPA root or empty <main> landmark with a
// script and little non-chrome content, or a page with almost no non-chrome content whose <noscript> asks for
// JavaScript.
func isSPAShell(facts htmlFacts) bool {
	hasAppScript := facts.externalScript || facts.inlineScriptBytes > spaInlineScriptBytes
	emptyShell := facts.contentRunes < visibleTextTarget && (facts.emptyRoot || facts.emptyMain) && hasAppScript
	return emptyShell || (facts.contentRunes < noscriptVisibleTextLimit && facts.noscriptJS)
}

// isWaitInterstitial reports whether a 2xx or 3xx response is an interstitial that a script replaces: almost no
// non-chrome content, that content is a wait or loading message (or asks for JavaScript), and a non-analytics script
// (external or inline non-structured-data) is present. Bot checks such as a bare "Please wait..." page have this
// shape. A truncated scan never matches.
func isWaitInterstitial(statusCode int, facts htmlFacts) bool {
	if statusCode < 200 || statusCode >= 400 || facts.truncated {
		return false
	}
	hasScript := facts.externalScript || facts.dataScriptBytes > 0
	return facts.contentRunes < noscriptVisibleTextLimit && facts.waitMessage && hasScript
}

// isHTMLContentType reports whether contentType is HTML or XHTML. An empty value counts as HTML.
//
// Parameters and anything after the media type are ignored: the value is cut at the first ";", ",", space, or tab
// before it is parsed, so "text/html charset=utf-8" is HTML. A leading token that does not parse is not HTML.
func isHTMLContentType(contentType string) bool {
	if contentType == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(LeadingMediaType(contentType))
	if err != nil {
		return false
	}
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

// LeadingMediaType returns the lower-cased token before the first ";", ",", space, or tab, after surrounding
// spaces are removed.
func LeadingMediaType(contentType string) string {
	contentType = strings.TrimSpace(contentType)
	if i := strings.IndexAny(contentType, ";, \t"); i >= 0 {
		contentType = contentType[:i]
	}
	return strings.ToLower(contentType)
}
