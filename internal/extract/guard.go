package extract

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// Main-content guard thresholds. A ratio is the visible text of readability's article divided by the visible text of
// the cleaned whole body.
const (
	// guardMinBodyRunes is the cleaned-body text length from which the guard warns about a partial article. Shorter
	// pages still fall back when the article is below guardFallbackRatio (see decideGuard).
	guardMinBodyRunes = 3000
	// ratioMinBodyRunes is the cleaned-body text length below which the ratio is 1, because there is too little text
	// to compare.
	ratioMinBodyRunes = 200
	// guardFallbackRatio is the ratio below which the cleaned whole body replaces the main content.
	guardFallbackRatio = 0.15
	// guardWarnRatio is the ratio below which the main content is kept with a warning.
	guardWarnRatio = 0.35
)

// guardFallbackWarning and guardPartialWarning are the Metadata.Warning texts of the guard. Each %d is the kept share
// of the page text in whole percent.
const (
	guardFallbackWarning = "main content extraction kept only %d%% of the page text; returned the cleaned page"
	guardPartialWarning  = "main content extraction kept only %d%% of the page text; use onlyMainContent=false for the whole page"
)

// guardAction is the main-content guard decision for one HTML page.
type guardAction int

const (
	// guardKeep keeps readability's main content without a warning.
	guardKeep guardAction = iota
	// guardWarn keeps readability's main content and warns that only part of the page was kept.
	guardWarn
	// guardFallback returns the cleaned whole body instead of readability's main content.
	guardFallback
)

// applyMainContentGuard decides whether readability's article for the cleaned body is used and records the ratio,
// the fallback flag, and any warning in md. It returns the node to convert: article, or body on fallback.
//
// The ratio is measured on article before restoreHeadline runs, so the headline restored into the kept article does
// not count toward it.
func applyMainContentGuard(body, article *html.Node, md *Metadata) *html.Node {
	bodyRunes := visibleRunes(body)
	md.MainContentRatio = mainContentRatio(visibleRunes(article), bodyRunes)
	switch decideGuard(md.MainContentRatio, bodyRunes) {
	case guardFallback:
		md.MainContentFallback = true
		md.Warning = appendWarning(md.Warning, fmt.Sprintf(guardFallbackWarning, keptPercent(md.MainContentRatio)))
		return body
	case guardWarn:
		md.Warning = appendWarning(md.Warning, fmt.Sprintf(guardPartialWarning, keptPercent(md.MainContentRatio)))
	}
	restoreHeadline(body, article, md.Title)
	return article
}

// decideGuard returns the guard action for main content with ratio of a cleaned body with bodyRunes runes of text.
//
// A ratio below guardFallbackRatio falls back to the cleaned body whenever the body has at least ratioMinBodyRunes
// runes: on a short page such a small article is usually one fragment, such as one comment of a discussion, and
// the whole cleaned page is still short. The warning band between guardFallbackRatio and guardWarnRatio applies
// only from guardMinBodyRunes on; shorter bodies are kept without a warning.
func decideGuard(ratio float64, bodyRunes int) guardAction {
	switch {
	case bodyRunes >= ratioMinBodyRunes && ratio < guardFallbackRatio:
		return guardFallback
	case bodyRunes < guardMinBodyRunes || ratio >= guardWarnRatio:
		return guardKeep
	default:
		return guardWarn
	}
}

// mainContentRatio returns articleRunes divided by bodyRunes, capped at 1. It returns 1 when bodyRunes is below
// ratioMinBodyRunes.
func mainContentRatio(articleRunes, bodyRunes int) float64 {
	if bodyRunes < ratioMinBodyRunes {
		return 1
	}
	return min(1, float64(articleRunes)/float64(bodyRunes))
}

// keptPercent returns ratio as a whole percent, rounded to the nearest.
func keptPercent(ratio float64) int {
	return int(math.Round(ratio * 100))
}

// invisibleListTags are the form-list elements whose text the reader does not see as page text: select and datalist
// lists, and their options.
var invisibleListTags = []string{"select", "option", "optgroup", "datalist"}

// visibleRunes returns the rune count of the visible text under n. Runs of whitespace count as one space, each text
// node ends with a space, and the subtree of every element that is not visible is skipped. An element is not visible
// when it is in alwaysRemovedTags or hiddenElement reports it.
func visibleRunes(n *html.Node) int {
	var text strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		switch {
		case node.Type == html.TextNode:
			text.WriteString(node.Data)
			text.WriteByte(' ')
			return
		case node.Type == html.ElementNode && (slices.Contains(alwaysRemovedTags, node.Data) || hiddenElement(node)):
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	return utf8.RuneCountInString(strings.Join(strings.Fields(text.String()), " "))
}

// hiddenElement reports whether an element hides its own subtree from the reader. That is the case for an element
// with the hidden attribute, with aria-hidden "true" (ignoring case and surrounding space), with an inline style that
// sets display:none or visibility:hidden, or that is a form list element (invisibleListTags).
func hiddenElement(n *html.Node) bool {
	if slices.Contains(invisibleListTags, n.Data) {
		return true
	}
	for _, a := range n.Attr {
		switch a.Key {
		case "hidden":
			return true
		case "aria-hidden":
			if strings.EqualFold(strings.TrimSpace(a.Val), "true") {
				return true
			}
		case "style":
			if styleHidesContent(a.Val) {
				return true
			}
		}
	}
	return false
}

// styleHidesContent reports whether an inline style declares display:none or visibility:hidden. Property names and
// values are compared ignoring case, the whitespace around the colon is ignored, and an "!important" flag is ignored.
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
