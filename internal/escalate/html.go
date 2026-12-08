package escalate

import (
	"bytes"
	"errors"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// maxCharRefLen bounds how far countNonSpace looks for the ';' that ends a character reference.
const maxCharRefLen = 32

// maxTokenBytes bounds one tokenizer token. A token longer than this ends the scan and sets htmlFacts.truncated.
const maxTokenBytes = 256 << 10

// contentTextMaxBytes bounds the decoded, whitespace-collapsed content text that htmlScanner accumulates for wait and
// throttle message checks. Holding up to 512 bytes covers all visibleTextTarget (250) ASCII runes plus collapsed
// spaces while keeping memory bounded on multi-byte Unicode input.
const contentTextMaxBytes = 512

// analyticsHostSuffixes lists hosts of ad and analytics scripts. A script whose src host equals or is a subdomain of one
// of them is not an external script for the SPA rule. The list is a copy of the one in internal/browser.
var analyticsHostSuffixes = []string{
	"doubleclick.net",
	"googlesyndication.com",
	"googleadservices.com",
	"google-analytics.com",
	"googletagmanager.com",
	"adservice.google.com",
	"scorecardresearch.com",
	"hotjar.com",
	"taboola.com",
	"outbrain.com",
}

// htmlFacts are the document facts that Classify needs. They come from one pass over the tokens.
type htmlFacts struct {
	// visibleRunes counts non-whitespace runes in visible body text, capped at visibleTextTarget.
	visibleRunes int
	// contentRunes counts non-whitespace visible runes outside page chrome (header, nav, footer, aside, dialog,
	// navigation/banner/contentinfo/dialog ARIA landmarks), hidden subtrees, and select/datalist option lists,
	// capped at visibleTextTarget.
	contentRunes int
	// metaRefresh is set by a <meta http-equiv="refresh"> element whose content names a redirect target.
	metaRefresh bool
	// noscriptJS is set when <noscript> text asks for JavaScript.
	noscriptJS bool
	// waitMessage is set when content text outside page chrome is a wait or loading message, or asks for JavaScript
	// (containsWaitMessage). An interstitial that a script replaces shows such a message.
	waitMessage bool
	// throttleMessage is set when content text outside page chrome, read while the content is still shorter than
	// visibleTextTarget, says that the site refuses requests for coming too fast (containsThrottleMessage).
	throttleMessage bool
	// emptyRoot is set when an SPA root element or <app-root> has no children and no text.
	emptyRoot bool
	// emptyMain is set when a visible <main> or [role="main"] landmark contains no non-whitespace content text.
	emptyMain bool
	// externalScript is set by a <script> element with a src attribute that is not an analytics host.
	externalScript bool
	// inlineScriptBytes is the text length of <script> elements without a src attribute.
	inlineScriptBytes int
	// dataScriptBytes is the text length of the inline <script> elements that can build page content: those without
	// a src attribute whose type is not a structured-data type (isStructuredDataType).
	dataScriptBytes int
	// truncated is set when a token exceeded maxTokenBytes and the scan ended before the end of body.
	truncated bool
}

// scanHTML tokenizes body once and returns the facts that Classify needs.
//
// Visible text is text outside title, style, script, noscript, and template content. A token longer than
// maxTokenBytes ends the scan and sets truncated. Text in that token counts only up to the cap, and a comment or tag
// in that token is dropped. A root or main element still open at a truncation is not empty, because its content may
// follow.
func scanHTML(body string) htmlFacts {
	z := html.NewTokenizer(strings.NewReader(body))
	z.SetMaxBuf(maxTokenBytes)
	var s htmlScanner
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if errors.Is(z.Err(), html.ErrBufferExceeded) {
				s.facts.truncated = true
				s.evalMessages()
				return s.facts
			}
			if s.rootOpen {
				s.facts.emptyRoot = true
			}
			if s.mainDepth > 0 && !s.mainHasText {
				s.facts.emptyMain = true
			}
			s.evalMessages()
			return s.facts
		case html.TextToken:
			s.text(z.Raw())
		case html.StartTagToken, html.SelfClosingTagToken:
			s.startTag(z, tt == html.SelfClosingTagToken)
		case html.EndTagToken:
			s.endTag(z)
		}
	}
}

// htmlScanner holds the parser state that scanHTML carries between tokens.
type htmlScanner struct {
	facts        htmlFacts
	inScript     bool
	scriptHasSrc bool
	// scriptStructured is set for a <script> whose type is a structured-data type such as application/ld+json.
	scriptStructured bool
	inStyle          bool
	inTitle          bool
	noscriptDepth    int
	templateDepth    int
	// skipTag and skipDepth track the outermost open non-content subtree (page chrome, hidden element, or form list).
	// Tracking only the outermost element's tag name keeps state O(1) and prevents unclosed inner tags (such as
	// unclosed <nav> elements inside <aside>) from leaking past the enclosing element's end tag.
	skipTag   string
	skipDepth int
	mainTag   string
	mainDepth int
	// mainHasText records whether the currently open main landmark has seen any non-whitespace content rune.
	mainHasText bool
	// rootOpen is set by an SPA root start tag until its first child element or text.
	rootOpen bool
	// contentText holds the first visibleTextTarget decoded, whitespace-collapsed content runes (at most
	// contentTextMaxBytes bytes) for wait and throttle message checks at the end of scanHTML.
	contentText     strings.Builder
	contentTextFull bool
	// pendingSpace records collapsed whitespace or a block/break tag boundary waiting before the next non-space rune.
	pendingSpace bool
}

// inNonContent reports whether the scanner is currently inside page chrome, a hidden subtree, or a form list.
func (s *htmlScanner) inNonContent() bool {
	return s.skipDepth > 0
}

// text handles a text token.
func (s *htmlScanner) text(raw []byte) {
	if s.rootOpen && countNonSpace(raw, 1) > 0 {
		s.rootOpen = false
	}
	switch {
	case s.inScript:
		if !s.scriptHasSrc && s.templateDepth == 0 {
			s.facts.inlineScriptBytes += len(raw)
			if !s.scriptStructured {
				s.facts.dataScriptBytes += len(raw)
			}
		}
		return
	case s.inStyle, s.inTitle, s.templateDepth > 0:
		return
	case s.noscriptDepth > 0:
		if containsJSRequiredMessage(raw) {
			s.facts.noscriptJS = true
		}
		return
	}
	s.facts.visibleRunes += countNonSpace(raw, visibleTextTarget-s.facts.visibleRunes)
	if !s.inNonContent() {
		if need := visibleTextTarget - s.facts.contentRunes; need > 0 {
			added := s.scanContent(raw, need)
			s.facts.contentRunes += added
			if added > 0 && s.mainDepth > 0 {
				s.mainHasText = true
			}
		} else if s.mainDepth > 0 && !s.mainHasText && countNonSpace(raw, 1) > 0 {
			s.mainHasText = true
		}
	}
}

// evalMessages checks the combined decoded content text for wait and throttle messages. Only short pages are
// interstitials or throttle pages, so each check is skipped once the page reaches its length limit.
func (s *htmlScanner) evalMessages() {
	if s.contentText.Len() == 0 {
		return
	}
	text := s.contentText.String()
	if s.facts.contentRunes < noscriptVisibleTextLimit && containsWaitMessage(text) {
		s.facts.waitMessage = true
	}
	if s.facts.contentRunes < visibleTextTarget && containsThrottleMessage(text) {
		s.facts.throttleMessage = true
	}
}

// writeContentRune appends r to s.contentText, preceded by a single ASCII space when whitespace is pending, stopping
// permanently once contentTextMaxBytes would be exceeded so UTF-8 runes are never split and text is never spliced.
func (s *htmlScanner) writeContentRune(r rune) {
	if s.contentTextFull {
		return
	}
	need := utf8.RuneLen(r)
	if need < 0 {
		need = utf8.RuneLen(utf8.RuneError)
	}
	hasSpace := s.pendingSpace && s.contentText.Len() > 0
	if hasSpace {
		need++
	}
	if s.contentText.Len()+need > contentTextMaxBytes {
		s.contentTextFull = true
		return
	}
	if hasSpace {
		s.contentText.WriteByte(' ')
	}
	s.pendingSpace = false
	s.contentText.WriteRune(r)
}

// scanContent counts up to limit non-whitespace runes in raw and accumulates decoded, whitespace-collapsed text into
// s.contentText. Character references are decoded before the whitespace check.
func (s *htmlScanner) scanContent(raw []byte, limit int) int {
	n := 0
	for i := 0; i < len(raw) && n < limit; {
		c := raw[i]
		switch {
		case c == '&':
			end := charRefEnd(raw, i)
			if end < 0 {
				n++
				s.writeContentRune('&')
				i++
				continue
			}
			decoded := html.UnescapeString(string(raw[i:end]))
			if strings.TrimSpace(decoded) == "" {
				s.pendingSpace = true
			} else {
				n++
				for _, r := range decoded {
					if unicode.IsSpace(r) {
						s.pendingSpace = true
					} else {
						s.writeContentRune(r)
					}
				}
			}
			i = end
		case c < utf8.RuneSelf:
			if isASCIISpace(c) {
				s.pendingSpace = true
			} else {
				n++
				s.writeContentRune(rune(c))
			}
			i++
		default:
			r, size := utf8.DecodeRune(raw[i:])
			if unicode.IsSpace(r) {
				s.pendingSpace = true
			} else {
				n++
				s.writeContentRune(r)
			}
			i += size
		}
	}
	return n
}

// startTag handles a start or self-closing start tag.
func (s *htmlScanner) startTag(z *html.Tokenizer, selfClosing bool) {
	name, hasAttr := z.TagName()
	tag := string(name)
	s.rootOpen = false

	var rootID, hasSrc, httpEquivRefresh, contentRedirects bool
	var hiddenAttr, roleMain, roleChrome bool
	var src, scriptType string
	for hasAttr {
		var key, val []byte
		key, val, hasAttr = z.TagAttr()
		switch string(key) {
		case "id":
			rootID = isSPARootID(val)
		case "src":
			hasSrc = true
			src = string(val)
		case "http-equiv":
			httpEquivRefresh = equalFoldASCII(val, "refresh")
		case "content":
			contentRedirects = refreshHasTarget(string(val))
		case "type":
			scriptType = string(val)
		case "hidden":
			hiddenAttr = true
		case "aria-hidden":
			if equalFoldASCII(bytes.TrimSpace(val), "true") {
				hiddenAttr = true
			}
		case "style":
			if styleHidesContent(string(val)) {
				hiddenAttr = true
			}
		case "role":
			role := bytes.TrimSpace(val)
			if equalFoldASCII(role, "main") {
				roleMain = true
			} else if isChromeRole(role) {
				roleChrome = true
			}
		}
	}

	switch tag {
	case "script":
		s.inScript = true
		s.scriptHasSrc = hasSrc
		s.scriptStructured = isStructuredDataType(scriptType)
		if hasSrc && s.templateDepth == 0 && !isAnalyticsScriptSrc(src) {
			s.facts.externalScript = true
		}
	case "style":
		s.inStyle = true
	case "title":
		s.inTitle = true
	case "noscript":
		s.noscriptDepth++
	case "template":
		s.templateDepth++
	case "meta":
		if httpEquivRefresh && contentRedirects {
			s.facts.metaRefresh = true
		}
	}
	if (rootID || tag == "app-root") && !isVoidElement(tag) && s.templateDepth == 0 {
		s.rootOpen = true
	}
	if s.templateDepth == 0 && s.noscriptDepth == 0 && !s.inNonContent() && isBlockBreakTag(tag) {
		s.pendingSpace = true
	}
	if s.templateDepth > 0 || s.noscriptDepth > 0 || isVoidElement(tag) {
		return
	}
	if selfClosing {
		if (tag == "main" || roleMain) && !s.inNonContent() && !hiddenAttr && !roleChrome {
			s.facts.emptyMain = true
		}
		return
	}

	if s.skipDepth > 0 {
		if tag == s.skipTag {
			s.skipDepth++
		}
	} else if hiddenAttr || roleChrome || isNonContentTag(tag, s.mainDepth > 0) {
		s.skipTag = tag
		s.skipDepth = 1
	}

	if s.mainDepth > 0 {
		if tag == s.mainTag {
			s.mainDepth++
		}
	} else if (tag == "main" || roleMain) && !s.inNonContent() {
		s.mainTag = tag
		s.mainDepth = 1
		s.mainHasText = false
	}
}

// endTag handles an end tag.
func (s *htmlScanner) endTag(z *html.Tokenizer) {
	if s.rootOpen {
		s.facts.emptyRoot = true
		s.rootOpen = false
	}
	name, _ := z.TagName()
	tag := string(name)
	switch tag {
	case "script":
		s.inScript = false
	case "style":
		s.inStyle = false
	case "title":
		s.inTitle = false
	case "noscript":
		s.noscriptDepth = max(s.noscriptDepth-1, 0)
		return
	case "template":
		s.templateDepth = max(s.templateDepth-1, 0)
		return
	}
	if s.templateDepth > 0 || s.noscriptDepth > 0 {
		return
	}
	if s.skipDepth > 0 && tag == s.skipTag {
		s.skipDepth--
		if s.skipDepth == 0 {
			s.skipTag = ""
		}
	}
	if !s.inNonContent() && isBlockBreakTag(tag) {
		s.pendingSpace = true
	}
	if s.mainDepth > 0 && tag == s.mainTag {
		s.mainDepth--
		if s.mainDepth == 0 {
			if !s.mainHasText {
				s.facts.emptyMain = true
			}
			s.mainTag = ""
		}
	}
}

// isNonContentTag reports whether tag starts a page-chrome or form-list subtree. A <header> inside <main> is treated
// as article/section header content rather than site banner chrome.
func isNonContentTag(tag string, inMain bool) bool {
	switch tag {
	case "header":
		return !inMain
	case "nav", "footer", "aside", "dialog", "select", "datalist":
		return true
	}
	return false
}

// isVoidElement reports whether tag is an HTML void element. A void element has no children, so it never holds an
// SPA root open.
func isVoidElement(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "source", "track", "wbr":
		return true
	}
	return false
}

// isBlockBreakTag reports whether tag visually separates surrounding text runs (block containers, table cells,
// list items, headings, and line or thematic breaks).
func isBlockBreakTag(tag string) bool {
	switch tag {
	case "address", "article", "aside", "blockquote", "br", "caption", "dd", "details", "dialog", "div", "dl", "dt",
		"fieldset", "figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hgroup",
		"hr", "li", "main", "nav", "ol", "p", "pre", "section", "summary", "table", "tbody", "td", "tfoot", "th",
		"thead", "tr", "ul":
		return true
	}
	return false
}

// isAnalyticsScriptSrc reports whether src names a host equal to or a subdomain of an analyticsHostSuffixes entry.
// A relative src has no host and is not an analytics script.
func isAnalyticsScriptSrc(src string) bool {
	u, err := url.Parse(strings.TrimSpace(src))
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	for _, suffix := range analyticsHostSuffixes {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// isSPARootID reports whether an id attribute value names an SPA mount point. The match is case-sensitive.
func isSPARootID(id []byte) bool {
	switch string(id) {
	case "root", "app", "__next", "__nuxt":
		return true
	}
	return false
}

// refreshHasTarget reports whether a meta refresh content value names a non-empty redirect target after its delay.
//
// The value is "<delay>; url=<target>" (url= is case-insensitive, the target may be quoted) or "<delay>; <target>".
// The delay may also be followed by "," instead of ";". The delay is digits and dots. A value with no ";" or ",", an
// empty target, or a target whose first word repeats the delay does not redirect.
func refreshHasTarget(content string) bool {
	i := strings.IndexAny(content, ";,")
	if i < 0 {
		return false
	}
	delay, rest := strings.TrimSpace(content[:i]), content[i+1:]
	if !isRefreshDelay(delay) {
		return false
	}
	target := strings.TrimSpace(rest)
	if len(target) >= len("url=") && equalFoldASCII(target[:len("url=")], "url=") {
		url := strings.TrimSpace(strings.Trim(strings.TrimSpace(target[len("url="):]), `'"`))
		return url != ""
	}
	fields := strings.Fields(target)
	return len(fields) > 0 && fields[0] != delay
}

// isRefreshDelay reports whether s is a non-empty run of ASCII digits and dots.
func isRefreshDelay(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if (s[i] < '0' || s[i] > '9') && s[i] != '.' {
			return false
		}
	}
	return true
}

// containsJSRequiredMessage reports whether text asks the reader to enable JavaScript.
func containsJSRequiredMessage[S string | []byte](text S) bool {
	return containsFoldASCII(text, "enable javascript") ||
		containsFoldASCII(text, "javascript is required") ||
		containsFoldASCII(text, "requires javascript") ||
		containsFoldASCII(text, "turn on javascript")
}

// containsWaitMessage reports whether text is the message of an interstitial page that a script replaces: a wait or
// loading message, or a request to enable JavaScript. "loading" matches only at a word boundary (not preceded by an
// ASCII letter) so words such as "downloading" or "reloading" do not match.
func containsWaitMessage(text string) bool {
	return containsJSRequiredMessage(text) ||
		containsFoldASCII(text, "please wait") ||
		containsWordStartFoldASCII(text, "loading") ||
		containsFoldASCII(text, "one moment") ||
		containsFoldASCII(text, "just a moment") ||
		containsFoldASCII(text, "checking your browser") ||
		containsFoldASCII(text, "redirecting") ||
		containsFoldASCII(text, "enable js")
}

// containsThrottleMessage reports whether text says that the site refuses requests because they come too fast.
func containsThrottleMessage[S string | []byte](text S) bool {
	return containsFoldASCII(text, "too many requests") ||
		containsFoldASCII(text, "rate limit") ||
		containsFoldASCII(text, "rate-limit") ||
		containsFoldASCII(text, "rate exceeded") ||
		containsFoldASCII(text, "throttled") ||
		containsFoldASCII(text, "slow down") ||
		containsFoldASCII(text, "quota exceeded") ||
		containsFoldASCII(text, "requests this quickly") ||
		containsFoldASCII(text, "requests too quickly") ||
		containsFoldASCII(text, "requests too fast")
}

// countNonSpace counts non-whitespace runes in raw HTML text and stops once the count reaches limit.
//
// Character references are decoded before the whitespace check, so "&nbsp;" does not count.
func countNonSpace(raw []byte, limit int) int {
	n := 0
	for i := 0; i < len(raw) && n < limit; {
		c := raw[i]
		switch {
		case c == '&':
			end := charRefEnd(raw, i)
			if end < 0 {
				n++
				i++
				continue
			}
			if strings.TrimSpace(html.UnescapeString(string(raw[i:end]))) != "" {
				n++
			}
			i = end
		case c < utf8.RuneSelf:
			if !isASCIISpace(c) {
				n++
			}
			i++
		default:
			r, size := utf8.DecodeRune(raw[i:])
			if !unicode.IsSpace(r) {
				n++
			}
			i += size
		}
	}
	return n
}

// charRefEnd returns the index just past the character reference that starts at raw[i], or -1 when none starts there.
func charRefEnd(raw []byte, i int) int {
	for j := i + 1; j < len(raw) && j-i <= maxCharRefLen; j++ {
		c := raw[j]
		switch {
		case c == ';':
			if j == i+1 {
				return -1
			}
			return j + 1
		case c == '#' || isASCIIAlnum(c):
		default:
			return -1
		}
	}
	return -1
}

// isASCIISpace reports whether c is an ASCII whitespace byte.
func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

// isASCIILetter reports whether c is an ASCII letter.
func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isASCIIAlnum reports whether c is an ASCII letter or digit.
func isASCIIAlnum(c byte) bool {
	return isASCIILetter(c) || (c >= '0' && c <= '9')
}

// asciiLower lowercases an ASCII letter and returns every other byte unchanged.
func asciiLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// containsFoldASCII reports whether s contains lower, compared ASCII case-insensitively. lower must be lowercase ASCII.
func containsFoldASCII[S string | []byte](s S, lower string) bool {
	return indexFoldASCII(s, lower, 0) >= 0
}

// containsWordStartFoldASCII reports whether s contains lower (lowercase ASCII), compared ASCII case-insensitively, at
// a position not immediately preceded by an ASCII letter.
func containsWordStartFoldASCII(s, lower string) bool {
	for from := 0; from+len(lower) <= len(s); {
		i := indexFoldASCII(s, lower, from)
		if i < 0 {
			return false
		}
		if i == 0 || !isASCIILetter(s[i-1]) {
			return true
		}
		from = i + 1
	}
	return false
}

// indexFoldASCII returns the first index at or after from where s contains lower, compared ASCII case-insensitively, or -1.
//
// lower must be lowercase ASCII.
func indexFoldASCII[S string | []byte](s S, lower string, from int) int {
	for i := from; i+len(lower) <= len(s); i++ {
		j := 0
		for j < len(lower) && asciiLower(s[i+j]) == lower[j] {
			j++
		}
		if j == len(lower) {
			return i
		}
	}
	return -1
}

// equalFoldASCII reports whether s equals lower, compared ASCII case-insensitively. lower must be lowercase ASCII.
func equalFoldASCII[S string | []byte](s S, lower string) bool {
	return len(s) == len(lower) && indexFoldASCII(s, lower, 0) == 0
}

// structuredDataTypes are the script types that carry metadata about the page rather than page content.
var structuredDataTypes = []string{"application/ld+json", "application/schema+json", "speculationrules", "importmap"}

// isStructuredDataType reports whether a <script> type attribute names a structured-data type. The comparison ignores
// case and the parameters after a semicolon.
func isStructuredDataType(scriptType string) bool {
	mediaType, _, _ := strings.Cut(scriptType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	for _, t := range structuredDataTypes {
		if mediaType == t {
			return true
		}
	}
	return false
}

// isChromeRole reports whether an ARIA role names non-content page chrome.
func isChromeRole(role []byte) bool {
	return equalFoldASCII(role, "navigation") ||
		equalFoldASCII(role, "banner") ||
		equalFoldASCII(role, "contentinfo") ||
		equalFoldASCII(role, "dialog") ||
		equalFoldASCII(role, "alertdialog")
}

// styleHidesContent reports whether an inline style sets display:none or visibility:hidden.
func styleHidesContent(style string) bool {
	for _, decl := range strings.Split(strings.ToLower(style), ";") {
		name, value, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		value, _, _ = strings.Cut(value, "!")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if (name == "display" && value == "none") || (name == "visibility" && value == "hidden") {
			return true
		}
	}
	return false
}
