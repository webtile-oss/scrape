package extract

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/andybalholm/cascadia"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"golang.org/x/net/html"
)

func TestExtractHTMLArticle(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html; charset=utf-8", Body: readFixture(t, "html/article.html")}, Options{OnlyMainContent: true})

	mustContain(t, "Markdown", res.Markdown, []string{
		"## Installation",
		"| Name  | Default |",
		"| color | blue    |",
		"```",
		`fmt.Println("hello widgets")`,
		"[configuration reference](https://docs.example.com/docs/config)",
		"[the blog](https://example.com/more)",
	})
	mustNotContain(t, "Markdown", res.Markdown, []string{"SCRIPT-SENTINEL", "STYLE-SENTINEL"})
	if !strings.HasPrefix(res.Markdown, "# Widget Guide") {
		t.Errorf("Markdown does not start with the page headline:\n%s", res.Markdown)
	}

	if res.Metadata.Title != "Widget Guide | Example Docs" {
		t.Errorf("Title = %q", res.Metadata.Title)
	}
	if res.Metadata.Description != "How widgets work and how to configure them." {
		t.Errorf("Description = %q", res.Metadata.Description)
	}
	if res.Metadata.Language != "en" {
		t.Errorf("Language = %q, want en", res.Metadata.Language)
	}
	if res.Metadata.MainContentFallback {
		t.Error("MainContentFallback = true, want false for the article page")
	}
	if res.RawHTML != string(readFixture(t, "html/article.html")) {
		t.Error("RawHTML is not the original body")
	}
	if res.HTML == "" {
		t.Error("HTML is empty")
	}
}

func TestExtractHTMLOnlyMainContent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		only     bool
		contains []string
		missing  []string
	}{
		{
			name:     "only main content removes nav and footer",
			only:     true,
			contains: []string{"Installation"},
			missing:  []string{"NAV-SENTINEL", "FOOTER-SENTINEL"},
		},
		{
			name:     "full body keeps nav and footer",
			only:     false,
			contains: []string{"Installation", "NAV-SENTINEL", "FOOTER-SENTINEL"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: readFixture(t, "html/article.html")}, Options{OnlyMainContent: tt.only})
			mustContain(t, "Markdown", res.Markdown, tt.contains)
			mustNotContain(t, "Markdown", res.Markdown, tt.missing)
		})
	}
}

func TestExtractHTMLIncludeExcludeTags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		opts     Options
		contains []string
		missing  []string
	}{
		{
			name:     "include article keeps only its subtree",
			opts:     Options{IncludeTags: []string{"article"}},
			contains: []string{"# Widget Guide", "Installation"},
			missing:  []string{"NAV-SENTINEL", "FOOTER-SENTINEL"},
		},
		{
			name:     "exclude nav and footer and table",
			opts:     Options{ExcludeTags: []string{"nav", "footer", "table"}},
			contains: []string{"Installation"},
			missing:  []string{"NAV-SENTINEL", "FOOTER-SENTINEL", "| Name  | Default |"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: readFixture(t, "html/article.html")}, tt.opts)
			mustContain(t, "Markdown", res.Markdown, tt.contains)
			mustNotContain(t, "Markdown", res.Markdown, tt.missing)
		})
	}
}

func TestExtractHTMLSelectorsRemovingBodyDoNotPanic(t *testing.T) {
	t.Parallel()
	const page = "<html><head><title>T</title></head><body><nav>n</nav><p>text here</p></body></html>"
	tests := []struct {
		name string
		opts Options
	}{
		{name: "exclude body", opts: Options{ExcludeTags: []string{"body"}}},
		{name: "exclude html", opts: Options{ExcludeTags: []string{"html"}}},
		{name: "exclude all", opts: Options{ExcludeTags: []string{"*"}}},
		{name: "include html", opts: Options{IncludeTags: []string{"html"}}},
		{name: "include all", opts: Options{IncludeTags: []string{"*"}}},
	}
	for _, tt := range tests {
		for _, only := range []bool{true, false} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				opts := tt.opts
				opts.OnlyMainContent = only
				_ = mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(page)}, opts)
			})
		}
	}
}

func TestExtractHTMLKeepsLeadingHeadline(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte("<nav>menu</nav><main><h1>Hello</h1><p>text</p></main>")}, Options{OnlyMainContent: true})
	mustContain(t, "Markdown", res.Markdown, []string{"# Hello"})
}

func TestExtractHTMLSelectorGroup(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: readFixture(t, "html/article.html")}, Options{ExcludeTags: []string{"nav, footer"}})
	mustNotContain(t, "Markdown", res.Markdown, []string{"NAV-SENTINEL", "FOOTER-SENTINEL"})
	mustContain(t, "Markdown", res.Markdown, []string{"Installation"})
}

func TestExtractHTMLSelectorsLeavingNothingWarn(t *testing.T) {
	t.Parallel()
	const page = "<html><head><title>T</title></head><body><nav>n</nav><p>text here</p></body></html>"
	const blank = "<html><head><title>T</title></head><body><script>x</script></body></html>"
	tests := []struct {
		name     string
		body     string
		opts     Options
		wantWarn bool
	}{
		{name: "include html", body: page, opts: Options{IncludeTags: []string{"html"}}, wantWarn: true},
		{name: "include all", body: page, opts: Options{IncludeTags: []string{"*"}}, wantWarn: true},
		{name: "include nonexistent", body: page, opts: Options{IncludeTags: []string{"nonexistent"}}, wantWarn: true},
		{name: "exclude body", body: page, opts: Options{ExcludeTags: []string{"body"}}, wantWarn: true},
		{name: "include matching nothing but page has no visible text", body: blank, opts: Options{IncludeTags: []string{"nonexistent"}}, wantWarn: false},
		{name: "exclude body of page with no visible text", body: blank, opts: Options{ExcludeTags: []string{"body"}}, wantWarn: false},
		{name: "no selectors", body: page, opts: Options{}, wantWarn: false},
		{name: "include leaves content", body: page, opts: Options{IncludeTags: []string{"p"}}, wantWarn: false},
		{name: "exclude leaves content", body: page, opts: Options{ExcludeTags: []string{"nav"}}, wantWarn: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(tt.body)}, tt.opts)
			got := res.Metadata.Warning == selectorsEmptyWarning
			if got != tt.wantWarn {
				t.Fatalf("Warning = %q, Markdown = %q, want warning %v", res.Metadata.Warning, res.Markdown, tt.wantWarn)
			}
		})
	}
}

func TestExtractHTMLDeepNestingDegrades(t *testing.T) {
	t.Parallel()
	body := "<html><body>" + strings.Repeat("<div>", 10000) + "x</body></html>"
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(body)}, Options{})
	if res.Metadata.Warning == "" {
		t.Error("Warning is empty for a page nested past the parser limit")
	}
	if res.RawHTML != body {
		t.Error("RawHTML is not the original body")
	}
	if res.Markdown != "" {
		t.Errorf("Markdown = %q, want empty", res.Markdown)
	}
}

func TestExtractHTMLInvalidSelector(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts Options
	}{
		{name: "malformed include", opts: Options{IncludeTags: []string{"div[["}}},
		{name: "malformed exclude", opts: Options{ExcludeTags: []string{"nav, ::"}}},
		{name: "malformed exclude after a valid one", opts: Options{ExcludeTags: []string{"nav", "div[["}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Extract(t.Context(), Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte("<p>x</p>")}, tt.opts)
			code, ok := rcerr.CodeOf(err)
			if !ok || code != rcerr.CodeInvalidRequest {
				t.Fatalf("Extract error = %v, want code %s", err, rcerr.CodeInvalidRequest)
			}
		})
	}
}

func TestExtractHTMLLinksSurviveFiltering(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		opts        Options
		wantLinks   []string
		markdownHas []string
		markdownNot []string
	}{
		{
			name:        "main content keeps nav and footer links in Links",
			opts:        Options{OnlyMainContent: true},
			wantLinks:   []string{testOrigin + "/pricing", testOrigin + "/legal", testOrigin + "/docs/config"},
			markdownHas: []string{"Installation"},
			markdownNot: []string{"NAV-SENTINEL", "FOOTER-SENTINEL"},
		},
		{
			name:        "exclude nav keeps its links in Links",
			opts:        Options{ExcludeTags: []string{"nav"}},
			wantLinks:   []string{testOrigin + "/pricing", testOrigin + "/docs/config"},
			markdownHas: []string{"Installation"},
			markdownNot: []string{"NAV-SENTINEL"},
		},
		{
			name:        "include article keeps links outside it in Links",
			opts:        Options{IncludeTags: []string{"article"}},
			wantLinks:   []string{testOrigin + "/pricing", testOrigin + "/legal", testOrigin + "/docs/config"},
			markdownHas: []string{"Installation"},
			markdownNot: []string{"NAV-SENTINEL", "FOOTER-SENTINEL"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: readFixture(t, "html/article.html")}, tt.opts)
			for _, want := range tt.wantLinks {
				if !containsString(res.Links, want) {
					t.Errorf("Links = %v, missing %q", res.Links, want)
				}
			}
			mustContain(t, "Markdown", res.Markdown, tt.markdownHas)
			mustNotContain(t, "Markdown", res.Markdown, tt.markdownNot)
		})
	}
}

func TestExtractHTMLLinksCleanedDocument(t *testing.T) {
	t.Parallel()
	const page = `<html><head><title>T</title></head><body>
<nav><a href="/nav-link">nav link</a><img src="/nav.png"></nav>
<main><p>body text</p><a href="/main-link">main link</a><a href="/nav-link">again</a></main>
<script>var x = "<a href='/script-link'>s</a>";</script>
<template><a href="/template-link">t</a></template>
<noscript><img src="/noscript.png"></noscript>
<a href="mailto:me@example.com">mail</a>
</body></html>`
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(page)}, Options{})
	if want := []string{testOrigin + "/nav-link", testOrigin + "/main-link"}; !equalStrings(res.Links, want) {
		t.Errorf("Links = %v, want %v", res.Links, want)
	}
	if want := []string{testOrigin + "/nav.png"}; !equalStrings(res.Images, want) {
		t.Errorf("Images = %v, want %v", res.Images, want)
	}
}

func TestExtractHTMLLinksAndImagesFollowDocumentOrder(t *testing.T) {
	t.Parallel()
	const page = `<body><nav><a href="/a">a</a><img src="/i1.png"></nav><main><a href="/b">b</a><img src="/i2.png"><a href="/a">a again</a></main><a href="/c">c</a></body>`
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(page)}, Options{OnlyMainContent: true})
	if want := []string{testOrigin + "/a", testOrigin + "/b", testOrigin + "/c"}; !equalStrings(res.Links, want) {
		t.Errorf("Links = %v, want %v", res.Links, want)
	}
	if want := []string{testOrigin + "/i1.png", testOrigin + "/i2.png"}; !equalStrings(res.Images, want) {
		t.Errorf("Images = %v, want %v", res.Images, want)
	}
}

func TestExtractHTMLByteCap(t *testing.T) {
	t.Parallel()
	const (
		unit    = "<p>word</p>"
		prefix  = "<html><body>"
		tail    = "TAILSENTINEL</body></html>"
		twoByte = "é" // 0xC3 0xA9; its first byte is the last byte under the cap.
	)
	// fill ends exactly one byte before the cap, so the two-byte rune straddles htmlParseMaxBytes.
	fill := strings.Repeat(unit, (htmlParseMaxBytes-1-len(prefix))/len(unit))
	pad := strings.Repeat("x", htmlParseMaxBytes-1-len(prefix)-len(fill))
	straddling := prefix + fill + pad + twoByte + tail

	// underCap is one byte below the cap, so it is parsed whole.
	underBudget := htmlParseMaxBytes - 1 - len(prefix) - len(tail)
	underFill := strings.Repeat(unit, underBudget/len(unit))
	underCap := prefix + underFill + strings.Repeat("x", underBudget-len(underFill)) + tail
	tests := []struct {
		name        string
		body        string
		wantWarning string
		wantTail    bool
	}{
		{name: "body within the cap keeps the tail", body: underCap, wantTail: true},
		{name: "body over the cap drops the tail", body: straddling, wantWarning: "HTML truncated to 2 MiB for extraction"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(tt.body)}, Options{})
			if res.Metadata.Warning != tt.wantWarning {
				t.Fatalf("Warning = %q, want %q", res.Metadata.Warning, tt.wantWarning)
			}
			if got := strings.Contains(res.Markdown, "TAILSENTINEL"); got != tt.wantTail {
				t.Fatalf("Markdown contains TAILSENTINEL = %t, want %t", got, tt.wantTail)
			}
			if !utf8.ValidString(res.Markdown) {
				t.Fatalf("Markdown is not valid UTF-8")
			}
			if res.RawHTML != tt.body {
				t.Fatal("RawHTML is not the complete original body")
			}
		})
	}
}

func TestExtractHTMLByteCapAppendsWarning(t *testing.T) {
	t.Parallel()
	if got := appendWarning("", htmlTruncatedWarning); got != htmlTruncatedWarning {
		t.Fatalf("appendWarning(empty) = %q, want %q", got, htmlTruncatedWarning)
	}
	if got := appendWarning("earlier", htmlTruncatedWarning); got != "earlier; "+htmlTruncatedWarning {
		t.Fatalf("appendWarning(existing) = %q", got)
	}
}

func TestExtractHTMLMainContentFallback(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: readFixture(t, "html/spa-shell.html")}, Options{OnlyMainContent: true})
	if !res.Metadata.MainContentFallback {
		t.Fatal("MainContentFallback = false, want true for an empty SPA shell")
	}
	mustNotContain(t, "Markdown", res.Markdown, []string{"window.__BOOT__", "Enable JavaScript"})
	if res.Metadata.Title != "App" {
		t.Errorf("Title = %q, want App", res.Metadata.Title)
	}
}

func TestExtractHTMLRemoveBase64Images(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		remove   bool
		contains []string
		missing  []string
		images   []string
	}{
		{
			name:     "remove drops data URI from markdown, html, and images",
			remove:   true,
			contains: []string{"https://docs.example.com/img/diagram.png"},
			missing:  []string{"data:image/png"},
			images:   []string{"https://docs.example.com/img/diagram.png"},
		},
		{
			name:     "keep leaves data URI in markdown",
			remove:   false,
			contains: []string{"data:image/png;base64,iVBORw0KGgo="},
			images:   []string{"https://docs.example.com/img/diagram.png"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: readFixture(t, "html/article.html")}, Options{OnlyMainContent: true, RemoveBase64Images: tt.remove})
			mustContain(t, "Markdown", res.Markdown, tt.contains)
			mustNotContain(t, "Markdown", res.Markdown, tt.missing)
			if tt.remove {
				mustNotContain(t, "HTML", res.HTML, []string{"data:image/png"})
			}
			if !equalStrings(res.Images, tt.images) {
				t.Errorf("Images = %v, want %v", res.Images, tt.images)
			}
		})
	}
}

func TestExtractHTMLLinks(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: readFixture(t, "html/article.html")}, Options{OnlyMainContent: true})
	want := []string{
		"https://docs.example.com/docs/config",
		"https://example.com/more",
	}
	for _, w := range want {
		if !containsString(res.Links, w) {
			t.Errorf("Links = %v, missing %q", res.Links, w)
		}
	}
	for _, l := range res.Links {
		if !strings.HasPrefix(l, "https://") && !strings.HasPrefix(l, "http://") {
			t.Errorf("Links contains non-http value %q", l)
		}
	}
}

// mustContain fails the test for each want substring missing from text.
func mustContain(t *testing.T, label, text string, want []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s missing %q:\n%s", label, w, text)
		}
	}
}

// mustNotContain fails the test for each unwanted substring present in text.
func mustNotContain(t *testing.T, label, text string, unwanted []string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(text, u) {
			t.Errorf("%s contains unwanted %q:\n%s", label, u, text)
		}
	}
}

// equalStrings reports whether a and b hold the same values in the same order.
func equalStrings(a, b []string) bool {
	return slices.Equal(a, b)
}

// containsString reports whether values contains s.
func containsString(values []string, s string) bool {
	for _, v := range values {
		if v == s {
			return true
		}
	}
	return false
}

func TestExtractHTMLRestoresHeadline(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		page     string
		contains []string
		missing  []string
	}{
		{
			name:     "title match in main beats a site name in header",
			page:     `<html><head><title>Real Headline - Site Name</title></head><body><header><h1>Site Name</h1></header><main><article><h1>Real Headline</h1><p>Body text of the article goes here for readability.</p></article></main></body></html>`,
			contains: []string{"# Real Headline"},
			missing:  []string{"# Site Name"},
		},
		{
			name:    "header h1 that does not match the title restores nothing",
			page:    `<html><head><title>Unrelated Page</title></head><body><header><h1>Site Name</h1></header><p>Body text of the page goes here for readability.</p></body></html>`,
			missing: []string{"# Site Name"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(tt.page)}, Options{OnlyMainContent: true})
			mustContain(t, "Markdown", res.Markdown, tt.contains)
			if strings.HasPrefix(res.Markdown, "# Site Name") {
				t.Errorf("Markdown starts with a restored site-name h1:\n%s", res.Markdown)
			}
			mustNotContain(t, "Markdown", res.Markdown, []string{"\n# Site Name"})
		})
	}
}

// parseHeadlineTestPage parses page into a document root for headlineOf.
func parseHeadlineTestPage(t *testing.T, page string) *html.Node {
	t.Helper()
	root, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatalf("parse page: %v", err)
	}
	return root
}

// TestHeadlineOfOutranksTitleMatches checks that, among h1 elements matching the title, one outside header, nav,
// and footer beats one inside them, and otherwise the longer text wins.
func TestHeadlineOfOutranksTitleMatches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		page  string
		title string
		want  string
	}{
		{
			name:  "content h1 beats a chrome h1 that matches the title",
			page:  `<body><header><h1>Widgets Guide Reference</h1></header><main><h1>Widgets</h1></main></body>`,
			title: "Widgets Guide Reference",
			want:  "Widgets",
		},
		{
			name:  "longer text wins between two content title matches",
			page:  `<body><main><h1>Widgets</h1><h1>Widgets Guide</h1></main></body>`,
			title: "Widgets Guide",
			want:  "Widgets Guide",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := headlineOf(parseHeadlineTestPage(t, tt.page), tt.title)
			if got == nil {
				t.Fatalf("headlineOf returned nil, want %q", tt.want)
			}
			if text := textOf(got); text != tt.want {
				t.Fatalf("headlineOf text = %q, want %q", text, tt.want)
			}
		})
	}
}

// TestHeadlineOfSkipsChromeInContent checks that the main or article branch never picks an h1 inside header, nav,
// or footer, even when that h1 sits inside main.
func TestHeadlineOfSkipsChromeInContent(t *testing.T) {
	t.Parallel()
	for _, chrome := range []string{"header", "nav", "footer"} {
		t.Run(chrome, func(t *testing.T) {
			t.Parallel()
			page := fmt.Sprintf(`<body><main><%[1]s><h1>Menu Title</h1></%[1]s><article><h1>Real Headline</h1></article></main></body>`, chrome)
			got := headlineOf(parseHeadlineTestPage(t, page), "Unrelated Page")
			if got == nil {
				t.Fatal("headlineOf returned nil, want the article h1")
			}
			if text := textOf(got); text != "Real Headline" {
				t.Fatalf("headlineOf text = %q, want %q", text, "Real Headline")
			}
		})
	}
}

// TestHeadlineOfRequiresMainOrArticle checks that an h1 outside main and article is not chosen when it does not
// match the title.
func TestHeadlineOfRequiresMainOrArticle(t *testing.T) {
	t.Parallel()
	page := `<body><div><h1>Stray Heading</h1></div><p>Body text outside any content container.</p></body>`
	if got := headlineOf(parseHeadlineTestPage(t, page), "Unrelated Page"); got != nil {
		t.Fatalf("headlineOf text = %q, want no headline", textOf(got))
	}
}

// TestMainContentKeepsListBylinesAndTags checks a page that lists several items, each with an author and tags. The
// first author element looks like an article byline to readability, and tag anchors without href look like links;
// both must stay in the main content.
func TestMainContentKeepsListBylinesAndTags(t *testing.T) {
	t.Parallel()
	body := readFixture(t, "html/quote-list.html")
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: body}, Options{OnlyMainContent: true})
	mustContain(t, "Markdown", res.Markdown, []string{
		// The first author is the one readability would take as the byline.
		`rested one."by Petra Lindqvist`, `keep."by Oren Vasquez`, `come back."by Ines Okafor`,
		"Tags: sea rest", "Tags: maps travel doubt", "Tags: anchors choices",
	})
	if strings.Contains(res.Markdown, "[sea]") {
		t.Errorf("an anchor without href was rendered as a link:\n%s", res.Markdown)
	}
}

// TestKeepBylinesRemovesItsPlaceholder checks that the author meta element exists only during the readability call.
func TestKeepBylinesRemovesItsPlaceholder(t *testing.T) {
	t.Parallel()
	root, err := html.Parse(strings.NewReader(`<html><head><title>t</title></head><body><p>x</p></body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	authorMeta := cascadia.MustCompile(`meta[name="author"]`)
	restore := keepBylines(root)
	if cascadia.Query(root, authorMeta) == nil {
		t.Fatal("keepBylines added no author meta element")
	}
	restore()
	if cascadia.Query(root, authorMeta) != nil {
		t.Fatal("the author meta element is still present after restore")
	}
}

// TestUnlinkAnchorsWithoutHref checks that only anchors without an href attribute become spans.
func TestUnlinkAnchorsWithoutHref(t *testing.T) {
	t.Parallel()
	root, err := html.Parse(strings.NewReader(`<body><a class="tag">one</a><a href="/two">two</a><a href="">three</a></body>`))
	if err != nil {
		t.Fatal(err)
	}
	unlinkAnchorsWithoutHref(root)
	var buf bytes.Buffer
	if err := html.Render(&buf, root); err != nil {
		t.Fatal(err)
	}
	want := `<span class="tag">one</span><a href="/two">two</a><a href="">three</a>`
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("rendered %s, want it to contain %s", buf.String(), want)
	}
}

// TestMainLandmarkPreservesDroppedProse checks that OnlyMainContent preserves real prose inside a single semantic
// main landmark (<main>, [role="main"], or #main) when readability drops sibling blocks, multi-column sections, or
// wrappers matching unlikely-candidate class names, while still stripping internal navigation, sidebars, footers,
// and hidden elements.
func TestMainLandmarkPreservesDroppedProse(t *testing.T) {
	t.Parallel()

	longSection := strings.Repeat("<p>Detailed reference prose explaining configuration directives, expiration headers, and cache revalidation rules in depth for operators.</p>", 8)

	tests := []struct {
		name     string
		page     string
		contains []string
		missing  []string
	}{
		{
			name: "sibling intro block inside main survives sibling scoring",
			page: `<html><head><title>Caching Reference</title></head><body>` +
				`<header><nav><a href="/">Home</a><a href="/docs">Docs</a></nav></header>` +
				`<main>` +
				`<nav aria-label="Breadcrumb"><a href="/docs">Docs</a> / Caching</nav>` +
				`<div class="layout-header"><h1>Caching Reference</h1>` +
				`<p>Shared proxies store reusable responses so downstream clients avoid redundant origin transfers across long-lived sessions.</p></div>` +
				`<article><h2>Directives</h2>` + longSection + `</article>` +
				`<aside><p>Sidebar promo links</p></aside>` +
				`<footer><p>Page last modified</p></footer>` +
				`<div hidden><p>Hidden drawer text</p></div>` +
				`<select><option>Version 1</option><option>Version 2</option></select>` +
				`</main></body></html>`,
			contains: []string{
				"Shared proxies store reusable responses so downstream clients avoid redundant origin transfers",
				"Detailed reference prose explaining configuration directives",
			},
			missing: []string{"Sidebar promo links", "Page last modified", "Hidden drawer text", "Version 1"},
		},
		{
			name: "multi-column portal layout inside main keeps sibling panels",
			page: `<html><head><title>Encyclopedia Portal</title></head><body>` +
				`<nav><a href="/about">About</a></nav>` +
				`<main>` +
				`<div class="portal-left"><h2>Featured Entry</h2>` +
				`<p>The coastal observatory recorded tidal heights across three centuries using brass tide gauges anchored to granite piers along the northern strait.</p></div>` +
				`<div class="portal-right"><h2>Current Dispatches</h2>` + longSection + `</div>` +
				`</main></body></html>`,
			contains: []string{
				"coastal observatory recorded tidal heights across three centuries",
				"Detailed reference prose explaining configuration directives",
			},
			missing: []string{"About"},
		},
		{
			name: "unlikely-candidate wrapper inside main is not gutted",
			page: `<html><head><title>Orbital Flight</title></head><body>` +
				`<header><nav><a href="/missions">Missions</a></nav></header>` +
				`<main>` +
				`<div class="banner-promo-header"><h1>Orbital Flight Two</h1>` +
				`<p>Four crew members will travel around the lunar far side on a ten-day trajectory testing life support, navigation, and deep-space communications.</p>` +
				`<p>Telemetry relays will validate optical links back to ground stations before splashdown in the Pacific recovery zone.</p></div>` +
				`<section><h2>Mission Updates</h2>` + longSection + `</section>` +
				`</main></body></html>`,
			contains: []string{
				"Four crew members will travel around the lunar far side",
				"Telemetry relays will validate optical links back to ground stations",
			},
			missing: []string{"Missions"},
		},
		{
			name: "multi-section manual inside #main keeps preamble and sibling sections",
			page: `<html><head><title>tool-rebase Manual</title></head><body>` +
				`<aside class="site-nav"><a href="/docs">All manuals</a></aside>` +
				`<div id="main">` +
				`<div class="sect1"><h2>NAME</h2><div class="sectionbody"><p>tool-rebase - Reapply local commits on top of another base branch tip cleanly, preserving linear history across feature branches.</p>` +
				`<p>When upstream diverges, each local patch is replayed sequentially onto the target commit and conflicts pause for resolution.</p></div></div>` +
				`<div class="sect1"><h2>DESCRIPTION</h2><div class="sectionbody"><div class="details">` + longSection + `</div></div></div>` +
				`<div role="complementary"><p>Related manual links</p></div>` +
				`</div></body></html>`,
			contains: []string{
				"Reapply local commits on top of another base branch tip cleanly",
				"Detailed reference prose explaining configuration directives",
			},
			missing: []string{"All manuals", "Related manual links"},
		},
		{
			name: "role=main landmark behaves like main element",
			page: `<html><head><title>ARIA Main</title></head><body>` +
				`<header><nav><a href="/home">Site Home</a></nav></header>` +
				`<div role="main">` +
				`<div class="lead"><h1>Specification Overview</h1><p>This specification defines the wire protocol framing, stream multiplexing, and flow control rules shared by clients and servers.</p></div>` +
				`<article><h2>Frames</h2>` + longSection + `</article>` +
				`<nav aria-label="In-page"><a href="#top">Jump to top</a></nav>` +
				`</div></body></html>`,
			contains: []string{
				"defines the wire protocol framing, stream multiplexing, and flow control rules",
				"Detailed reference prose explaining configuration directives",
			},
			missing: []string{"Site Home", "Jump to top"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: []byte(tt.page)}, Options{OnlyMainContent: true})
			mustContain(t, "Markdown", res.Markdown, tt.contains)
			mustNotContain(t, "Markdown", res.Markdown, tt.missing)
		})
	}
}

// TestFindMainLandmarkAmbiguity checks that multiple <main> landmarks return nil rather than picking one arbitrarily,
// and that a nested <main> wins over an enclosing #main wrapper.
func TestFindMainLandmarkAmbiguity(t *testing.T) {
	t.Parallel()

	multi := parseGuardBody(t, `<body><main><p>first</p></main><main><p>second</p></main></body>`)
	if got, _ := findMainLandmark(multi); got != nil {
		t.Fatalf("findMainLandmark(two mains) = <%s>, want nil", got.Data)
	}

	nested := parseGuardBody(t, `<body><div id="main"><header>top</header><main><p>inner</p></main></div></body>`)
	got, idOnly := findMainLandmark(nested)
	if got == nil || got.Data != "main" || idOnly {
		t.Fatalf("findMainLandmark(nested) = (%v, %t), want (<main>, false)", got, idOnly)
	}
}
