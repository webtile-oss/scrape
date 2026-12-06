package extract

import (
	"slices"
	"strings"
	"unicode"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	// mainLandmarkMinGain is the least text, in visible runes, that the cleaned main landmark must add to readability's
	// article before the landmark can replace it. A smaller difference is a sentence or two readability may drop.
	mainLandmarkMinGain = 50
	// mainLandmarkPartialKept is the share of the landmark below which readability's article counts as partial: it kept
	// one column or section of the landmark instead of the content.
	mainLandmarkPartialKept = 0.6
	// mainLandmarkProseShare is the share of the gain that must be dropped prose for a partial article to be replaced.
	mainLandmarkProseShare = 0.1
	// mainLandmarkMinProse is the least dropped prose, in runes, that can replace an article holding most of the
	// landmark.
	mainLandmarkMinProse = 50
	// mainLandmarkExtraFloor is the non-prose text, in runes, that the landmark may add beyond the dropped prose. Menus,
	// infobox labels and fact cells are non-prose, so this bounds how much of them one replacement can bring in.
	mainLandmarkExtraFloor = 500
	// idMainMaxKeptRatio is the largest share of a cleaned #main container that readability may keep before #main
	// replaces it. Explicit <main>/[role="main"] landmarks do not use it: id="main" is occasionally a page-wide wrapper.
	idMainMaxKeptRatio = 0.85

	// proseBlockMinRunes is the least non-link text, in non-space runes, of a block that counts as dropped prose.
	proseBlockMinRunes = 40
	// proseProbeRunes is how many leading normalized runes identify a block's text in readability's article.
	proseProbeRunes = 64

	// languageMenuMinLinks is the least number of anchors an element needs to be a language switcher, and
	// languageMenuMinHreflang is the share of those anchors that must carry hreflang (links to other language versions).
	languageMenuMinLinks    = 5
	languageMenuMinHreflang = 0.8
	// linkMenuMinItems is the least number of items a ul, ol, or menu needs to be a link menu. Its text must be at least
	// linkMenuMinLinkShare link text, and its links average at most linkMenuMaxAnchorRunes runes.
	linkMenuMinItems       = 8
	linkMenuMinLinkShare   = 0.9
	linkMenuMaxAnchorRunes = 40
)

// preferMainLandmark returns a cleaned clone of the page's main landmark when it should replace readability's article,
// and reports whether it does. The landmark is the unique <main> or [role="main"], or a unique #main. When readability
// found no article, the cleaned landmark is used whenever it has at least ratioMinBodyRunes visible runes.
func preferMainLandmark(body, article *html.Node, hasArticle bool, title string) (*html.Node, bool) {
	landmark, idOnly := findMainLandmark(body)
	if landmark == nil {
		return nil, false
	}
	cleaned := cloneCleaningChrome(landmark)
	lmRunes := visibleRunes(cleaned)
	if lmRunes < ratioMinBodyRunes {
		return nil, false
	}
	if !hasArticle || article == nil {
		return cleaned, true
	}
	artRunes := visibleRunes(article) + missingHeadlineRunes(body, article, title)
	dropped := func() int { return droppedProseRunes(cleaned, article) }
	if !useMainLandmark(lmRunes, artRunes, idOnly, dropped) {
		return nil, false
	}
	return cleaned, true
}

// useMainLandmark reports whether the cleaned landmark with lmRunes visible runes should replace readability's article
// with artRunes visible runes. dropped returns the dropped prose runes and is called only when the decision needs them.
//
// The article is kept when the landmark adds less than mainLandmarkMinGain runes, or when it is a #main landmark that the
// article keeps at least idMainMaxKeptRatio of. The landmark replaces the article when the article keeps less than
// guardFallbackRatio of it, when the article is partial (keeps under mainLandmarkPartialKept) and the dropped prose is at
// least mainLandmarkProseShare of the gain, or when the dropped prose is at least mainLandmarkMinProse runes and the
// rest of the gain is at most the larger of that prose and mainLandmarkExtraFloor.
func useMainLandmark(lmRunes, artRunes int, idOnly bool, dropped func() int) bool {
	gain := lmRunes - artRunes
	if gain < mainLandmarkMinGain {
		return false
	}
	kept := float64(artRunes) / float64(lmRunes)
	if idOnly && kept >= idMainMaxKeptRatio {
		return false
	}
	if kept < guardFallbackRatio {
		return true
	}
	prose := dropped()
	if kept < mainLandmarkPartialKept && float64(prose) >= mainLandmarkProseShare*float64(gain) {
		return true
	}
	return prose >= mainLandmarkMinProse && gain-prose <= max(prose, mainLandmarkExtraFloor)
}

// findMainLandmark finds a unique main content landmark under body. Explicit semantic landmarks (<main> or
// [role="main"]) take precedence over a fallback #main element. Multiple landmarks of the chosen kind are treated
// as ambiguous and return nil.
func findMainLandmark(body *html.Node) (node *html.Node, idOnly bool) {
	var semantic, byID []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.Header, atom.Nav, atom.Footer:
				return
			}
			if hiddenElement(n) {
				return
			}
			if n.DataAtom == atom.Main || strings.EqualFold(attrOf(n, "role"), "main") {
				semantic = append(semantic, n)
				return
			}
			if strings.EqualFold(attrOf(n, "id"), "main") {
				byID = append(byID, n)
			}
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	for ch := body.FirstChild; ch != nil; ch = ch.NextSibling {
		walk(ch)
	}
	if len(semantic) == 1 {
		return semantic[0], false
	}
	if len(semantic) > 1 {
		return nil, false
	}
	if len(byID) == 1 {
		return byID[0], true
	}
	return nil, false
}

// cloneCleaningChrome deep-clones root while dropping unambiguous non-content chrome, hidden descendants, and link
// menus. The landmark element itself is always preserved.
func cloneCleaningChrome(root *html.Node) *html.Node {
	counts := make(map[*html.Node]linkCount)
	countLinks(root, false, counts)
	var clone func(n *html.Node, isRoot bool) *html.Node
	clone = func(n *html.Node, isRoot bool) *html.Node {
		if !isRoot && n.Type == html.ElementNode && (isLandmarkChrome(n) || hiddenElement(n) || isLinkMenu(n, counts[n])) {
			return nil
		}
		cp := &html.Node{
			Type:      n.Type,
			DataAtom:  n.DataAtom,
			Data:      n.Data,
			Namespace: n.Namespace,
			Attr:      append([]html.Attribute(nil), n.Attr...),
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			if childCopy := clone(ch, false); childCopy != nil {
				cp.AppendChild(childCopy)
			}
		}
		return cp
	}
	return clone(root, true)
}

// isLandmarkChrome reports whether an element inside a main landmark is unambiguous navigation, sidebar, footer,
// dialog, search, or banner chrome.
func isLandmarkChrome(n *html.Node) bool {
	switch n.DataAtom {
	case atom.Nav, atom.Aside, atom.Footer, atom.Dialog:
		return true
	}
	switch strings.ToLower(attrOf(n, "role")) {
	case "navigation", "complementary", "contentinfo", "dialog", "alertdialog", "banner", "search":
		return true
	}
	return false
}

// linkCount is the text of one element subtree: its non-space runes, the runes inside links, its anchors and how many
// of them carry hreflang, and whether it holds a heading.
type linkCount struct {
	runes, linkRunes, anchors, hreflang, headings int
}

// countLinks records the linkCount of every visible element under n in counts and returns the count of n. inLink
// reports whether n lies inside an anchor, so text under a link counts as link text. Hidden elements are skipped.
func countLinks(n *html.Node, inLink bool, counts map[*html.Node]linkCount) linkCount {
	var c linkCount
	switch n.Type {
	case html.TextNode:
		c.runes = nonSpaceRunes(n.Data)
		if inLink {
			c.linkRunes = c.runes
		}
		return c
	case html.ElementNode:
		if hiddenElement(n) {
			return c
		}
		if n.DataAtom == atom.A && hasAttr(n, "href") {
			inLink = true
			c.anchors = 1
			if attrOf(n, "hreflang") != "" {
				c.hreflang = 1
			}
		}
		if isHeading(n.DataAtom) {
			c.headings = 1
		}
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		sub := countLinks(ch, inLink, counts)
		c.runes += sub.runes
		c.linkRunes += sub.linkRunes
		c.anchors += sub.anchors
		c.hreflang += sub.hreflang
		c.headings += sub.headings
	}
	if n.Type == html.ElementNode {
		counts[n] = c
	}
	return c
}

// isLinkMenu reports whether element n is a menu of links rather than content: a language switcher, or a list whose
// items are almost all link text. An element holding a heading is never a menu, so a title beside a menu survives.
func isLinkMenu(n *html.Node, c linkCount) bool {
	if c.anchors == 0 || c.headings > 0 {
		return false
	}
	if c.anchors >= languageMenuMinLinks && float64(c.hreflang) >= languageMenuMinHreflang*float64(c.anchors) {
		return true
	}
	if n.DataAtom != atom.Ul && n.DataAtom != atom.Ol && n.DataAtom != atom.Menu {
		return false
	}
	if listItems(n) < linkMenuMinItems || c.runes == 0 {
		return false
	}
	return float64(c.linkRunes) >= linkMenuMinLinkShare*float64(c.runes) && c.linkRunes <= linkMenuMaxAnchorRunes*c.anchors
}

// listItems returns the number of li children of list.
func listItems(list *html.Node) int {
	items := 0
	for ch := list.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == html.ElementNode && ch.DataAtom == atom.Li {
			items++
		}
	}
	return items
}

// proseBlockAtoms are the elements whose own text can be dropped prose.
var proseBlockAtoms = []atom.Atom{
	atom.P, atom.Li, atom.Dd, atom.Dt, atom.Blockquote, atom.Td, atom.Th, atom.Figcaption, atom.Pre,
	atom.Div, atom.Section, atom.Article, atom.Header, atom.Main, atom.Summary, atom.Details,
}

// blockLevelAtoms end the own text of an enclosing block: prose blocks, lists, tables, figures and headings.
var blockLevelAtoms = append([]atom.Atom{
	atom.Ul, atom.Ol, atom.Dl, atom.Table, atom.Tr, atom.Figure,
	atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6,
}, proseBlockAtoms...)

// proseBlock is the own text of one block element: the text up to its next block-level descendant.
type proseBlock struct {
	probe     string // the first proseProbeRunes normalized runes of the text
	runes     int    // non-space runes of the text
	linkRunes int    // non-space runes of the text that lie inside links
}

// ownBlock returns the own text of block. inLink reports whether block lies inside an anchor. Hidden subtrees are
// skipped.
func ownBlock(block *html.Node, inLink bool) proseBlock {
	var text strings.Builder
	var b proseBlock
	var walk func(n *html.Node, inLink bool)
	walk = func(n *html.Node, inLink bool) {
		switch n.Type {
		case html.TextNode:
			text.WriteString(n.Data)
			runes := nonSpaceRunes(n.Data)
			b.runes += runes
			if inLink {
				b.linkRunes += runes
			}
			return
		case html.ElementNode:
			if hiddenElement(n) || (n != block && slices.Contains(blockLevelAtoms, n.DataAtom)) {
				return
			}
			inLink = inLink || n.DataAtom == atom.A
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch, inLink)
		}
	}
	walk(block, inLink)
	b.probe = probeOf(normalizeText(text.String()))
	return b
}

// proseBlocks returns the own text of every prose block under root. inLink reports whether root lies inside an anchor.
func proseBlocks(root *html.Node, inLink bool) []proseBlock {
	var blocks []proseBlock
	var collect func(n *html.Node, inLink bool)
	collect = func(n *html.Node, inLink bool) {
		if n.Type == html.ElementNode {
			if hiddenElement(n) {
				return
			}
			if slices.Contains(proseBlockAtoms, n.DataAtom) {
				blocks = append(blocks, ownBlock(n, inLink))
			}
			inLink = inLink || n.DataAtom == atom.A
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			collect(ch, inLink)
		}
	}
	collect(root, inLink)
	return blocks
}

// droppedProseRunes returns the non-link runes of the prose blocks under landmark whose text readability's article
// lacks. A prose block has at least proseBlockMinRunes non-link runes and a link share below one half. A block is in
// the article when its probe starts a block of the article or occurs in the article's text. Headings are not prose.
func droppedProseRunes(landmark, article *html.Node) int {
	known := make(map[string]bool)
	for _, b := range proseBlocks(article, false) {
		known[b.probe] = true
	}
	articleText := normalizeText(textOf(article))
	dropped := 0
	for _, b := range proseBlocks(landmark, false) {
		prose := b.runes - b.linkRunes
		if prose < proseBlockMinRunes || 2*b.linkRunes >= b.runes {
			continue
		}
		if known[b.probe] || strings.Contains(articleText, b.probe) {
			continue
		}
		dropped += prose
	}
	return dropped
}

// probeOf returns the first proseProbeRunes runes of s.
func probeOf(s string) string {
	n := 0
	for i := range s {
		if n == proseProbeRunes {
			return s[:i]
		}
		n++
	}
	return s
}

// nonSpaceRunes returns the number of runes in s that are not white space.
func nonSpaceRunes(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// isHeading reports whether a is one of the heading elements h1 to h6.
func isHeading(a atom.Atom) bool {
	switch a {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return true
	}
	return false
}

// missingHeadlineRunes returns the visible rune count that restoreHeadline will add to article, so that a headline
// readability moved to metadata does not look like dropped landmark prose.
func missingHeadlineRunes(body, article *html.Node, title string) int {
	if cascadia.Query(article, h1Selector) != nil {
		return 0
	}
	headline := headlineOf(body, title)
	if headline == nil {
		return 0
	}
	text := textOf(headline)
	normHeadline := normalizeText(text)
	for _, h2 := range cascadia.QueryAll(article, h2Selector) {
		if normalizeText(textOf(h2)) == normHeadline {
			return 0
		}
	}
	if strings.Contains(textOf(article), text) {
		return 0
	}
	return visibleRunes(headline)
}
