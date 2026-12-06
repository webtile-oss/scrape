package extract

import (
	"strings"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	// mainLandmarkMinLoss is the minimum number of visible non-headline runes readability must drop from a
	// cleaned main landmark before the cleaned landmark replaces readability's partial article.
	mainLandmarkMinLoss = 100
	// idMainMaxKeptRatio is the largest share of a cleaned #main container that readability may keep before
	// #main replaces it. Explicit <main>/[role="main"] landmarks use mainLandmarkMinLoss alone; #main requires
	// a larger relative loss because id="main" is occasionally used as a page-wide layout wrapper.
	idMainMaxKeptRatio = 0.85
)

// preferMainLandmark returns a cleaned clone of the page's single main landmark when readability failed or dropped
// substantial non-headline prose from inside that landmark. It leaves readability's article untouched when there is
// no unique landmark, when the cleaned landmark has fewer than ratioMinBodyRunes visible runes, or when readability
// already kept essentially all of the landmark's text.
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
	if lmRunes-artRunes < mainLandmarkMinLoss {
		return nil, false
	}
	if idOnly && float64(artRunes) >= idMainMaxKeptRatio*float64(lmRunes) {
		return nil, false
	}
	return cleaned, true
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

// cloneCleaningChrome deep-clones root while dropping unambiguous non-content chrome and hidden descendants inside
// the landmark. The landmark element itself is always preserved.
func cloneCleaningChrome(root *html.Node) *html.Node {
	var clone func(n *html.Node, isRoot bool) *html.Node
	clone = func(n *html.Node, isRoot bool) *html.Node {
		if !isRoot && n.Type == html.ElementNode && (isLandmarkChrome(n) || hiddenElement(n)) {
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
