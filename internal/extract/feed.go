package extract

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/mmcdole/gofeed"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	// feedParseMaxBytes caps the feed body parsed by gofeed.
	feedParseMaxBytes = 4 << 20
	// maxFeedItems caps how many feed items extractFeed converts to Markdown.
	maxFeedItems = 500
	// maxFeedSummaryWarnings caps individual skipped-summary warnings recorded in Metadata.Warning.
	maxFeedSummaryWarnings = 3
)

// extractFeed renders an RSS or Atom feed as structured Markdown and keeps the raw XML in RawHTML.
//
// The feed is untrusted: bodies over feedParseMaxBytes are refused with BODY_TOO_LARGE, at most maxFeedItems items
// are rendered, links are resolved against the feed address and only absolute http and https links are kept in the
// Markdown and in Links (de-duplicated in feed order). An item whose link has another scheme, such as javascript:,
// keeps its title as plain text.
func extractFeed(ctx context.Context, doc Document) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("extract feed: %w", err)
	}
	if len(doc.Body) > feedParseMaxBytes {
		return nil, rcerr.New(rcerr.CodeBodyTooLarge, fmt.Sprintf("feed exceeds %d bytes", feedParseMaxBytes))
	}
	feed, err := gofeed.NewParser().Parse(bytes.NewReader(doc.Body))
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeUnsupportedFormat, "parse feed", err)
	}

	conv := newConverter()
	var md strings.Builder
	var warnings []string
	md.WriteString("# " + collapseSpace(feed.Title) + "\n\n")
	if link, ok := resolveHTTP(doc.URL, feed.Link); ok {
		md.WriteString(escapeLinkDestination(link) + "\n\n")
	}
	if feed.Description != "" {
		desc, err := conv.ConvertString(feed.Description, converter.WithDomain(doc.URL.String()))
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("feed description skipped: %v", err))
		} else if desc = strings.TrimSpace(desc); desc != "" {
			md.WriteString(desc + "\n\n")
		}
	}

	res := &Result{
		RawHTML: string(doc.Body),
		Metadata: Metadata{
			Title:       feed.Title,
			Description: feed.Description,
			Language:    feed.Language,
		},
	}

	items := feed.Items
	truncatedItems := 0
	if len(items) > maxFeedItems {
		truncatedItems = len(items)
		items = items[:maxFeedItems]
	}

	skippedSummaries := 0
	seen := make(map[string]bool)
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("extract feed: %w", err)
		}
		if item == nil {
			continue
		}
		link, hasLink := resolveHTTP(doc.URL, item.Link)
		title := collapseSpace(item.Title)
		if title == "" && hasLink {
			title = link
		}
		if title == "" {
			title = "Untitled"
		}
		if hasLink {
			fmt.Fprintf(&md, "## [%s](%s)\n\n", escapeLinkText(title), escapeLinkDestination(link))
			if !seen[link] {
				seen[link] = true
				res.Links = append(res.Links, link)
			}
		} else {
			md.WriteString("## " + title + "\n\n")
		}
		if item.PublishedParsed != nil {
			md.WriteString(item.PublishedParsed.Format(time.RFC3339) + "\n\n")
		}
		body := item.Description
		if body == "" {
			body = item.Content
		}
		summary, err := conv.ConvertString(body, converter.WithDomain(doc.URL.String()))
		if err != nil {
			skippedSummaries++
			if skippedSummaries <= maxFeedSummaryWarnings {
				warnings = append(warnings, fmt.Sprintf("feed item %q summary skipped: %v", title, err))
			}
			continue
		}
		if summary = strings.TrimSpace(summary); summary != "" {
			md.WriteString(summary + "\n\n")
		}
	}
	if skippedSummaries > maxFeedSummaryWarnings {
		warnings = append(warnings, fmt.Sprintf("(%d more skipped)", skippedSummaries-maxFeedSummaryWarnings))
	}
	if truncatedItems > 0 {
		warnings = append(warnings, fmt.Sprintf("feed truncated to %d of %d items", maxFeedItems, truncatedItems))
	}
	res.Markdown = md.String()
	res.Metadata.Warning = strings.Join(warnings, "; ")
	return res, nil
}

// collapseSpace replaces every run of white space in s with one space, so a value stays on one Markdown line.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// escapeLinkText escapes the brackets of a Markdown link label.
func escapeLinkText(s string) string {
	return strings.NewReplacer("[", `\[`, "]", `\]`).Replace(s)
}

// escapeLinkDestination percent-encodes the characters that end a Markdown link destination early.
func escapeLinkDestination(s string) string {
	return strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "\t", "%09", "\r", "%0D", "\n", "%0A").Replace(s)
}
