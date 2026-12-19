package extract

import (
	"bytes"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"codeberg.org/readeck/go-readability/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"github.com/andybalholm/cascadia"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// alwaysRemovedTags are dropped from every HTML document before conversion.
var alwaysRemovedTags = []string{"script", "style", "noscript", "template"}

// htmlParseMaxBytes is the number of leading HTML bytes that are parsed and converted. Longer bodies keep their
// full RawHTML and get htmlTruncatedWarning.
const htmlParseMaxBytes = 2 << 20

// htmlTruncatedWarning is the Metadata.Warning set when the HTML body exceeds htmlParseMaxBytes.
const htmlTruncatedWarning = "HTML truncated to 2 MiB for extraction"

// selectorsEmptyWarning is the Metadata.Warning set when includeTags or excludeTags leave no Markdown although the
// page has visible text.
const selectorsEmptyWarning = "includeTags/excludeTags matched nothing usable; result is empty"

var (
	titleSelector       = cascadia.MustCompile("title")
	bodySelector        = cascadia.MustCompile("body")
	headSelector        = cascadia.MustCompile("head")
	htmlSelector        = cascadia.MustCompile("html")
	descriptionSelector = cascadia.MustCompile(`meta[name="description"]`)
	ogTitleSelector     = cascadia.MustCompile(`meta[property="og:title"]`)
	ogDescSelector      = cascadia.MustCompile(`meta[property="og:description"]`)
	anchorSelector      = cascadia.MustCompile("a[href]")
	imageSelector       = cascadia.MustCompile("img[src]")
	dataImageSelector   = cascadia.MustCompile(`img[src^="data:"]`)
	h1Selector          = cascadia.MustCompile("h1")
	h2Selector          = cascadia.MustCompile("h2")
)

// extractHTML runs the HTML pipeline: metadata, always-removed tags, links and images, tag filtering, optional
// readability, one Markdown conversion.
//
// Links and images come from the cleaned whole document, so they survive includeTags, excludeTags, and readability.
func extractHTML(doc Document, opts Options) (*Result, error) {
	body, truncated := doc.Body, false
	if len(body) > htmlParseMaxBytes {
		body, truncated = doc.Body[:cutRuneBoundary(doc.Body, htmlParseMaxBytes)], true
	}
	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		// The parser fails only on nesting deeper than its 512-element stack, so the page is kept as raw HTML.
		return &Result{RawHTML: string(doc.Body), Metadata: Metadata{IsHTML: true, MainContentRatio: 1, Warning: fmt.Sprintf("html parse failed: %v", err)}}, nil
	}

	res := &Result{RawHTML: string(doc.Body)}
	res.Metadata = readHTMLMetadata(root)
	res.Metadata.IsHTML = true
	res.Metadata.MainContentRatio = 1
	if truncated {
		res.Metadata.Warning = appendWarning(res.Metadata.Warning, htmlTruncatedWarning)
	}

	includes, err := parseSelectors(opts.IncludeTags)
	if err != nil {
		return nil, err
	}
	excludes, err := parseSelectors(opts.ExcludeTags)
	if err != nil {
		return nil, err
	}
	removals, err := parseSelectors(alwaysRemovedTags)
	if err != nil {
		return nil, err
	}

	removeMatching(root, removals)
	unlinkAnchorsWithoutHref(root)
	res.Links = absoluteURLs(root, anchorSelector, "href", doc.URL)
	res.Images = absoluteURLs(root, imageSelector, "src", doc.URL)
	// Checked before the selectors run, because they can empty the body.
	pageHasText := textOf(cascadia.Query(root, bodySelector)) != ""

	if len(includes) > 0 {
		keepMatching(root, includes)
	}
	removeMatching(root, excludes)

	content := cascadia.Query(root, bodySelector)
	if content == nil {
		// User selectors removed the body. An empty body keeps the remaining steps well defined.
		content = &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	}
	// includeTags take precedence over a site article: the caller chose the content.
	var thread *html.Node
	var siteWarning string
	if opts.OnlyMainContent && len(includes) == 0 {
		thread, siteWarning = siteArticle(root, doc, len(excludes) > 0)
	}
	switch {
	case thread != nil:
		res.Metadata.MainContentRatio = mainContentRatio(visibleRunes(thread), visibleRunes(content))
		if siteWarning != "" {
			res.Metadata.Warning = appendWarning(res.Metadata.Warning, siteWarning)
		}
		res.Links = mergeUniqueStrings(res.Links, absoluteURLs(thread, anchorSelector, "href", doc.URL))
		content = thread
	case opts.OnlyMainContent:
		article, ok := mainContent(root, doc.URL)
		if landmark, use := preferMainLandmark(content, article, ok, res.Metadata.Title); use {
			article, ok = landmark, true
		}
		if ok {
			content = applyMainContentGuard(content, article, &res.Metadata)
		} else {
			res.Metadata.MainContentFallback = true
		}
	}
	if opts.RemoveBase64Images {
		removeMatching(content, []cascadia.Matcher{dataImageSelector})
	}
	res.Metadata.VisibleTextRunes = visibleRunes(content)

	var rendered bytes.Buffer
	if err := html.Render(&rendered, content); err != nil {
		return nil, rcerr.Wrap(rcerr.CodeExtractFailed, "render html", err)
	}
	res.HTML = rendered.String()

	markdown, err := newConverter().ConvertNode(content, converter.WithDomain(doc.URL.String()))
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeExtractFailed, "convert html to markdown", err)
	}
	res.Markdown = string(markdown)
	if (len(opts.IncludeTags) > 0 || len(opts.ExcludeTags) > 0) && pageHasText && strings.TrimSpace(res.Markdown) == "" {
		res.Metadata.Warning = appendWarning(res.Metadata.Warning, selectorsEmptyWarning)
	}
	return res, nil
}

// siteArticle returns the article and optional warning of a page whose content readability cannot find, built from the
// page's own data, or (nil, "") for every other page: a Reddit thread from its post and comment elements, a Reddit
// listing from its post elements, or a YouTube watch page from its player response in the raw body. When hasExcludes
// is true, youTubeWatch is skipped because it reads raw body bytes that excludeTags did not filter.
func siteArticle(root *html.Node, doc Document, hasExcludes bool) (*html.Node, string) {
	if article := redditThread(root, doc.URL); article != nil {
		return article, ""
	}
	if article := redditListing(root, doc.URL, textOf(cascadia.Query(root, titleSelector))); article != nil {
		return article, ""
	}
	if hasExcludes {
		return nil, ""
	}
	return youTubeWatch(doc.Body, doc.URL)
}

// cutRuneBoundary returns the largest index at or below limit where body can be cut without splitting a UTF-8 rune.
//
// It requires limit < len(body).
func cutRuneBoundary(body []byte, limit int) int {
	cut := limit
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return cut
}

// appendWarning returns msg appended to warning, separated by "; " when warning is not empty.
func appendWarning(warning, msg string) string {
	if warning == "" {
		return msg
	}
	return warning + "; " + msg
}

// restoreHeadline puts back the page headline when readability left article without an h1.
//
// The headline is headlineOf(body, title). An h2 in article with the headline text is promoted to h1. Otherwise,
// when the article text lacks the headline, an h1 with the headline text is inserted at the start of article.
func restoreHeadline(body, article *html.Node, title string) {
	if cascadia.Query(article, h1Selector) != nil {
		return
	}
	headline := headlineOf(body, title)
	if headline == nil {
		return
	}
	text := textOf(headline)
	for _, h2 := range cascadia.QueryAll(article, h2Selector) {
		if normalizeText(textOf(h2)) == normalizeText(text) {
			h2.Data = "h1"
			h2.DataAtom = atom.H1
			return
		}
	}
	if strings.Contains(textOf(article), text) {
		return
	}
	h1 := &html.Node{Type: html.ElementNode, Data: "h1", DataAtom: atom.H1}
	h1.AppendChild(&html.Node{Type: html.TextNode, Data: text})
	article.InsertBefore(h1, article.FirstChild)
}

// headlineOf returns the body h1 that is the page headline, or nil when there is none.
//
// An h1 whose normalized text is contained in, or contains, the normalized title is the headline. Among those,
// an h1 outside header, nav, and footer wins over one inside them, and then the longer text wins. Without a
// title match, the first h1 inside main or article is the headline. An h1 inside header, nav, or footer is never
// chosen except as a title match.
func headlineOf(body *html.Node, title string) *html.Node {
	normTitle := normalizeText(title)
	var titleMatch, contentH1 *html.Node
	for _, h1 := range cascadia.QueryAll(body, h1Selector) {
		text := normalizeText(textOf(h1))
		if text == "" {
			continue
		}
		if normTitle != "" && (strings.Contains(normTitle, text) || strings.Contains(text, normTitle)) {
			if titleMatch == nil || outranks(h1, titleMatch) {
				titleMatch = h1
			}
			continue
		}
		if contentH1 == nil && !inChrome(h1) && hasAncestor(h1, atom.Main, atom.Article) {
			contentH1 = h1
		}
	}
	if titleMatch != nil {
		return titleMatch
	}
	return contentH1
}

// outranks reports whether h1 a is a better headline than h1 b: one outside header, nav, and footer beats one
// inside them, and otherwise the longer normalized text wins. Equal candidates do not outrank each other.
func outranks(a, b *html.Node) bool {
	if inChrome(a) != inChrome(b) {
		return !inChrome(a)
	}
	return len(normalizeText(textOf(a))) > len(normalizeText(textOf(b)))
}

// inChrome reports whether n has a header, nav, or footer ancestor.
func inChrome(n *html.Node) bool {
	return hasAncestor(n, atom.Header, atom.Nav, atom.Footer)
}

// hasAncestor reports whether an element ancestor of n has one of the given atoms.
func hasAncestor(n *html.Node, tags ...atom.Atom) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if p.Type != html.ElementNode {
			continue
		}
		if slices.Contains(tags, p.DataAtom) {
			return true
		}
	}
	return false
}

// normalizeText lowercases s and collapses runs of whitespace to single spaces.
func normalizeText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// newConverter returns a Markdown converter with the base, commonmark, and table plugins.
func newConverter() *converter.Converter {
	return converter.NewConverter(
		converter.WithPlugins(
			base.NewBasePlugin(),
			commonmark.NewCommonmarkPlugin(),
			table.NewTablePlugin(),
		),
	)
}

// readHTMLMetadata reads title, description, and language from the full document before any filtering.
func readHTMLMetadata(root *html.Node) Metadata {
	var md Metadata
	md.Title = firstNonEmpty(textOf(cascadia.Query(root, titleSelector)), attrOf(cascadia.Query(root, ogTitleSelector), "content"))
	md.Description = firstNonEmpty(attrOf(cascadia.Query(root, descriptionSelector), "content"), attrOf(cascadia.Query(root, ogDescSelector), "content"))
	md.Language = attrOf(cascadia.Query(root, htmlSelector), "lang")
	md.PublishedTime, md.ModifiedTime = readDates(root, time.Now())
	return md
}

// mainContent returns the readability article node and true, or false when readability finds no text.
//
// Readability removes the first element that looks like a byline (for example class="author") from the article
// unless the document already names an author in its metadata. On pages that list many items, such as quotes or
// comments, that element is part of the content, so mainContent gives readability an author placeholder for the
// duration of the call and the byline stays in the article. The placeholder is removed before mainContent returns.
func mainContent(root *html.Node, pageURL *url.URL) (*html.Node, bool) {
	defer keepBylines(root)()
	defer hideHeadingIDs(root)()
	article, err := readability.FromDocument(root, pageURL)
	if err != nil || article.Node == nil {
		return nil, false
	}
	var text bytes.Buffer
	if err := article.RenderText(&text); err != nil || strings.TrimSpace(text.String()) == "" {
		return nil, false
	}
	return article.Node, true
}

// unlinkAnchorsWithoutHref turns every <a> element without an href attribute under n into a <span>. Such an element
// links nowhere: pages use it as a label, for example for tags whose links scripts add. Readability counts its text
// as link text, so a list of them looks like navigation and is dropped from the article. As a span its text stays.
func unlinkAnchorsWithoutHref(n *html.Node) {
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.DataAtom == atom.A && !hasAttr(node, "href") {
			node.Data = "span"
			node.DataAtom = atom.Span
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
}

// hasAttr reports whether node has an attribute named key.
func hasAttr(node *html.Node, key string) bool {
	for _, a := range node.Attr {
		if a.Key == key {
			return true
		}
	}
	return false
}

// bylineMetaName and bylinePlaceholder form the author meta element that keepBylines adds.
const (
	bylineMetaName    = "author"
	bylinePlaceholder = "-"
)

// keepBylines adds <meta name="author" content="-"> to the head of root, so that readability takes its byline from
// metadata and leaves byline elements in the article. It returns the function that removes the element again. When
// root has no head, nothing is added and the returned function does nothing.
func keepBylines(root *html.Node) func() {
	head := cascadia.Query(root, headSelector)
	if head == nil {
		return func() {}
	}
	meta := &html.Node{Type: html.ElementNode, Data: "meta", DataAtom: atom.Meta, Attr: []html.Attribute{
		{Key: "name", Val: bylineMetaName},
		{Key: "content", Val: bylinePlaceholder},
	}}
	head.AppendChild(meta)
	return func() {
		if meta.Parent != nil {
			meta.Parent.RemoveChild(meta)
		}
	}
}

// hideHeadingIDs temporarily removes id attributes from h1-h6 headings outside nav, footer, and aside chrome so
// readability's unlikely-candidate regex (which matches words like "share", "comment", "header", or "footer")
// does not strip technical section headings such as id="use_of_wal_without_shared_memory". The returned function
// restores every removed id attribute before mainContent returns.
func hideHeadingIDs(root *html.Node) func() {
	type savedID struct {
		node *html.Node
		attr html.Attribute
	}
	var saved []savedID
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && isHeadingAtom(n.DataAtom) && !hasAncestor(n, atom.Nav, atom.Footer, atom.Aside) {
			for i := 0; i < len(n.Attr); i++ {
				if n.Attr[i].Key == "id" {
					saved = append(saved, savedID{node: n, attr: n.Attr[i]})
					n.Attr = append(n.Attr[:i], n.Attr[i+1:]...)
					i--
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return func() {
		for _, s := range saved {
			s.node.Attr = append(s.node.Attr, s.attr)
		}
	}
}

// isHeadingAtom reports whether a is an HTML section heading tag (h1-h6).
func isHeadingAtom(a atom.Atom) bool {
	switch a {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return true
	default:
		return false
	}
}

// keepMatching replaces the body with a new body that holds only the outermost nodes matching matchers.
func keepMatching(root *html.Node, matchers []cascadia.Matcher) {
	body := cascadia.Query(root, bodySelector)
	if body == nil || body.Parent == nil {
		return
	}
	kept := outermostMatches(root, matchers)

	fresh := &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	body.Parent.InsertBefore(fresh, body)
	body.Parent.RemoveChild(body)
	for _, n := range kept {
		if n.Parent != nil {
			n.Parent.RemoveChild(n)
		}
		fresh.AppendChild(n)
	}
}

// removeMatching detaches the outermost nodes under n that match any matcher.
func removeMatching(n *html.Node, matchers []cascadia.Matcher) {
	for _, m := range outermostMatches(n, matchers) {
		if m.Parent != nil {
			m.Parent.RemoveChild(m)
		}
	}
}

// outermostMatches returns the element nodes under n that match any matcher, in document order,
// without descending into a match.
func outermostMatches(n *html.Node, matchers []cascadia.Matcher) []*html.Node {
	var found []*html.Node
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && matchesAny(node, matchers) {
			found = append(found, node)
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		walk(child)
	}
	return found
}

// matchesAny reports whether node matches at least one matcher.
func matchesAny(node *html.Node, matchers []cascadia.Matcher) bool {
	for _, m := range matchers {
		if m.Match(node) {
			return true
		}
	}
	return false
}

// parseSelectors compiles each CSS selector in list. A malformed selector returns an rcerr.CodeInvalidRequest error.
func parseSelectors(list []string) ([]cascadia.Matcher, error) {
	matchers := make([]cascadia.Matcher, 0, len(list))
	for _, sel := range list {
		parsed, err := cascadia.ParseGroup(sel)
		if err != nil {
			return nil, rcerr.Wrap(rcerr.CodeInvalidRequest, "includeTags or excludeTags contains an invalid CSS selector", err)
		}
		matchers = append(matchers, parsed)
	}
	return matchers, nil
}

// absoluteURLs returns the distinct absolute http and https values of attr on elements matching sel under n.
func absoluteURLs(n *html.Node, sel cascadia.Matcher, attr string, base *url.URL) []string {
	var out []string
	seen := make(map[string]bool)
	for _, el := range cascadia.QueryAll(n, sel) {
		abs, ok := resolveHTTP(base, attrOf(el, attr))
		if !ok || seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, abs)
	}
	return out
}

// attrOf returns the trimmed value of attribute key on node, or "" when node is nil or lacks it.
func attrOf(node *html.Node, key string) string {
	if node == nil {
		return ""
	}
	for _, a := range node.Attr {
		if a.Key == key {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

// textOf returns the concatenated text of node and its descendants, trimmed, or "" when node is nil.
func textOf(node *html.Node) string {
	if node == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return strings.TrimSpace(b.String())
}

// firstNonEmpty returns the first value that is not empty, or "" when all are empty.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// mergeUniqueStrings appends items from extra that are not already in base, preserving order.
func mergeUniqueStrings(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(extra))
	for _, s := range base {
		seen[s] = true
	}
	for _, s := range extra {
		if seen[s] {
			continue
		}
		seen[s] = true
		base = append(base, s)
	}
	return base
}

// isoDatePrefix returns the leading YYYY-MM-DD date prefix of ts (such as 2026-08-28T22:17:00+0000), or "" when ts does
// not start with one.
func isoDatePrefix(ts string) string {
	if len(ts) < len("2006-01-02") {
		return ""
	}
	date := ts[:len("2006-01-02")]
	for i, r := range date {
		switch i {
		case 4, 7:
			if r != '-' {
				return ""
			}
		default:
			if r < '0' || r > '9' {
				return ""
			}
		}
	}
	return date
}
