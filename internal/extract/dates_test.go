package extract

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

func parseDoc(t *testing.T, s string) *html.Node {
	t.Helper()
	root, err := html.Parse(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestReadDates(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name, doc, pub, mod string
	}{
		{"open graph article tags",
			`<html><head><meta property="article:published_time" content="2024-06-17T09:30:00+02:00"><meta property="article:modified_time" content="2024-06-18T10:00:00Z"></head></html>`,
			"2024-06-17T07:30:00Z", "2024-06-18T10:00:00Z"},
		{"json-ld with @graph",
			`<html><head><script type="application/ld+json">{"@context":"https://schema.org","@graph":[{"@type":"WebSite"},{"@type":"BlogPosting","datePublished":"2023-11-05","dateModified":"2025-01-02T03:04:05Z"}]}</script></head></html>`,
			"2023-11-05T00:00:00Z", "2025-01-02T03:04:05Z"},
		{"meta tag wins over json-ld",
			`<html><head><meta name="date" content="2022-02-02"><script type="application/ld+json">{"datePublished":"2020-01-01"}</script></head></html>`,
			"2022-02-02T00:00:00Z", ""},
		{"article time element",
			`<html><body><article><h1>x</h1><time datetime="2021-07-04T12:00:00Z">July 4</time></article></body></html>`,
			"2021-07-04T12:00:00Z", ""},
		{"rejects garbage, far future and ancient values",
			`<html><head><meta property="article:published_time" content="last tuesday"><meta name="date" content="2031-01-01"><meta name="pubdate" content="1970-01-01"></head></html>`,
			"", ""},
		{"broken json-ld is ignored",
			`<html><head><script type="application/ld+json">{not json</script></head></html>`,
			"", ""},
		{"no dates", `<html><head><title>t</title></head></html>`, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub, mod := readDates(parseDoc(t, tc.doc), now)
			if pub != tc.pub || mod != tc.mod {
				t.Fatalf("readDates = %q, %q; want %q, %q", pub, mod, tc.pub, tc.mod)
			}
		})
	}
}

func TestReadHTMLMetadataCarriesDates(t *testing.T) {
	md := readHTMLMetadata(parseDoc(t, `<html lang="en"><head><title>T</title><meta property="article:published_time" content="2024-06-17"></head><body><p>x</p></body></html>`))
	if md.PublishedTime != "2024-06-17T00:00:00Z" || md.ModifiedTime != "" {
		t.Fatalf("metadata = %+v", md)
	}
}
