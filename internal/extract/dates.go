package extract

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

// Publish and modification dates let agents judge how fresh a page is. They come from the
// page's own metadata, first match wins: Open Graph article tags, schema.org microdata, common
// meta names, JSON-LD datePublished/dateModified, then the first <time datetime> inside <article>.
// Values are normalized to RFC 3339 UTC; values that do not parse, or lie more than two days in
// the future, are dropped instead of guessed.

var (
	publishedMetaSelectors = []cascadia.Selector{
		cascadia.MustCompile(`meta[property="article:published_time"]`),
		cascadia.MustCompile(`meta[name="article:published_time"]`),
		cascadia.MustCompile(`meta[itemprop="datePublished"]`),
		cascadia.MustCompile(`meta[name="publish-date"]`),
		cascadia.MustCompile(`meta[name="pubdate"]`),
		cascadia.MustCompile(`meta[name="date"]`),
		cascadia.MustCompile(`meta[name="DC.date.issued"]`),
		cascadia.MustCompile(`meta[name="dc.date"]`),
	}
	modifiedMetaSelectors = []cascadia.Selector{
		cascadia.MustCompile(`meta[property="article:modified_time"]`),
		cascadia.MustCompile(`meta[property="og:updated_time"]`),
		cascadia.MustCompile(`meta[itemprop="dateModified"]`),
		cascadia.MustCompile(`meta[name="last-modified"]`),
	}
	jsonLDSelector      = cascadia.MustCompile(`script[type="application/ld+json"]`)
	articleTimeSelector = cascadia.MustCompile(`article time[datetime]`)
)

var dateLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05Z0700",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02",
	time.RFC1123Z,
	time.RFC1123,
}

// normalizeDate parses s with the common layouts and returns RFC 3339 UTC, or "".
func normalizeDate(s string, now time.Time) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, layout := range dateLayouts {
		t, err := time.Parse(layout, s)
		if err != nil {
			continue
		}
		if t.Year() < 1990 || t.After(now.Add(48*time.Hour)) {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	return ""
}

func firstMetaDate(root *html.Node, sels []cascadia.Selector, now time.Time) string {
	for _, sel := range sels {
		if d := normalizeDate(attrOf(cascadia.Query(root, sel), "content"), now); d != "" {
			return d
		}
	}
	return ""
}

// jsonLDDates returns the first datePublished and dateModified found in JSON-LD blocks,
// walking nested objects, arrays and @graph.
func jsonLDDates(root *html.Node, now time.Time) (published, modified string) {
	const maxBlockBytes = 256 << 10
	for _, n := range cascadia.QueryAll(root, jsonLDSelector) {
		raw := textOf(n)
		if raw == "" || len(raw) > maxBlockBytes {
			continue
		}
		var v any
		if json.Unmarshal([]byte(raw), &v) != nil {
			continue
		}
		var walk func(any, int)
		walk = func(x any, depth int) {
			if depth > 8 || (published != "" && modified != "") {
				return
			}
			switch t := x.(type) {
			case map[string]any:
				if s, ok := t["datePublished"].(string); ok && published == "" {
					published = normalizeDate(s, now)
				}
				if s, ok := t["dateModified"].(string); ok && modified == "" {
					modified = normalizeDate(s, now)
				}
				for _, child := range t {
					walk(child, depth+1)
				}
			case []any:
				for _, child := range t {
					walk(child, depth+1)
				}
			}
		}
		walk(v, 0)
		if published != "" && modified != "" {
			return published, modified
		}
	}
	return published, modified
}

// readDates returns the page's publish and modification dates, either possibly "".
func readDates(root *html.Node, now time.Time) (published, modified string) {
	published = firstMetaDate(root, publishedMetaSelectors, now)
	modified = firstMetaDate(root, modifiedMetaSelectors, now)
	if published == "" || modified == "" {
		ldPub, ldMod := jsonLDDates(root, now)
		published = firstNonEmpty(published, ldPub)
		modified = firstNonEmpty(modified, ldMod)
	}
	if published == "" {
		published = normalizeDate(attrOf(cascadia.Query(root, articleTimeSelector), "datetime"), now)
	}
	return published, modified
}
