package extract

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/mmcdole/gofeed"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// extractFeed renders an RSS or Atom feed as structured Markdown and keeps the raw XML in RawHTML.
//
// The feed is untrusted: links are resolved against the feed address and only absolute http and https links are kept,
// in the Markdown and in Links (de-duplicated in feed order). An item whose link has another scheme, such as
// javascript:, keeps its title as plain text.
func extractFeed(doc Document) (*Result, error) {
	feed, err := gofeed.NewParser().Parse(bytes.NewReader(doc.Body))
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeUnsupportedFormat, "parse feed", err)
	}

	conv := newConverter()
	var md strings.Builder
	md.WriteString("# " + collapseSpace(feed.Title) + "\n\n")
	if link, ok := resolveHTTP(doc.URL, feed.Link); ok {
		md.WriteString(escapeLinkDestination(link) + "\n\n")
	}
	if feed.Description != "" {
		md.WriteString(feed.Description + "\n\n")
	}

	res := &Result{
		RawHTML: string(doc.Body),
		Metadata: Metadata{
			Title:       feed.Title,
			Description: feed.Description,
			Language:    feed.Language,
		},
	}
	var warnings []string
	seen := make(map[string]bool)
	for _, item := range feed.Items {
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
			warnings = append(warnings, fmt.Sprintf("feed item %q summary skipped: %v", title, err))
			continue
		}
		if summary = strings.TrimSpace(summary); summary != "" {
			md.WriteString(summary + "\n\n")
		}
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
