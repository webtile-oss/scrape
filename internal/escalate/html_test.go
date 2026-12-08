package escalate

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCountNonSpace(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		raw   string
		limit int
		want  int
	}{
		{name: "empty", raw: "", limit: 250, want: 0},
		{name: "ascii whitespace", raw: " \t\r\n\v\f", limit: 250, want: 0},
		{name: "ascii words", raw: "a bc\td", limit: 250, want: 4},
		{name: "nbsp entity is whitespace", raw: "&nbsp;&#160;&#xa0;", limit: 250, want: 0},
		{name: "amp entity is visible", raw: "&amp;", limit: 250, want: 1},
		{name: "bare ampersand counts", raw: "& ", limit: 250, want: 1},
		{name: "ampersand with spaces is not an entity", raw: "& a b c;", limit: 250, want: 5},
		{name: "unicode letters", raw: "héllo wörld", limit: 250, want: 10},
		{name: "unicode space is whitespace", raw: "\u00a0\u2003\u3000", limit: 250, want: 0},
		{name: "invalid utf8 counts", raw: "\xff\xfe", limit: 250, want: 2},
		{name: "limit stops count", raw: "abcdef", limit: 3, want: 3},
		{name: "zero limit", raw: "abc", limit: 0, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := countNonSpace([]byte(tt.raw), tt.limit); got != tt.want {
				t.Fatalf("countNonSpace(%q, %d) = %d, want %d", tt.raw, tt.limit, got, tt.want)
			}
		})
	}
}

func TestScanHTML(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want htmlFacts
	}{
		{
			name: "structured data scripts count as inline but not as data",
			body: `<script type="application/ld+json">abcd</script><script type="importmap">ef</script><script type="module">gh</script>`,
			want: htmlFacts{inlineScriptBytes: 8, dataScriptBytes: 2},
		},
		{
			name: "visible text counts body only",
			body: `<html><head><title>abc</title><script>xyz</script></head><body>hi there</body></html>`,
			want: htmlFacts{visibleRunes: 7, contentRunes: 7, inlineScriptBytes: 3, dataScriptBytes: 3},
		},
		{
			name: "style and template text excluded",
			body: `<style>a{}</style><template>tpl</template><p>x</p>`,
			want: htmlFacts{visibleRunes: 1, contentRunes: 1},
		},
		{
			name: "visible count caps at target",
			body: strings.Repeat("a", 1000),
			want: htmlFacts{visibleRunes: visibleTextTarget, contentRunes: visibleTextTarget},
		},
		{
			name: "inline script text is counted and external script is flagged",
			body: `<script>12345</script><script src="/x.js"></script>`,
			want: htmlFacts{inlineScriptBytes: 5, dataScriptBytes: 5, externalScript: true},
		},
		{
			name: "text of a script with src is not inline",
			body: `<script src="/x.js">abcdef</script>`,
			want: htmlFacts{externalScript: true},
		},
		{
			name: "meta refresh needs both attributes on one element",
			body: `<meta http-equiv="refresh"><meta content="0;url=/x">`,
			want: htmlFacts{},
		},
		{
			name: "meta refresh found",
			body: `<META HTTP-EQUIV="Refresh" CONTENT="0; URL=/x">`,
			want: htmlFacts{metaRefresh: true},
		},
		{
			name: "meta refresh with empty url is not a redirect",
			body: `<meta http-equiv="refresh" content="0; url=">`,
			want: htmlFacts{},
		},
		{
			name: "noscript message",
			body: `<noscript>Turn on JavaScript please</noscript>`,
			want: htmlFacts{noscriptJS: true},
		},
		{
			name: "noscript without message",
			body: `<noscript>Use a modern browser</noscript>`,
			want: htmlFacts{},
		},
		{
			name: "empty root",
			body: `<div id="__nuxt"></div>`,
			want: htmlFacts{emptyRoot: true},
		},
		{
			name: "empty root with comment and whitespace",
			body: "<div id=\"app\"> \n<!-- x --> </div>",
			want: htmlFacts{emptyRoot: true},
		},
		{
			name: "root with element child is not empty",
			body: `<div id="root"><span></span></div>`,
			want: htmlFacts{},
		},
		{
			name: "root with text is not empty",
			body: `<div id="root">x</div>`,
			want: htmlFacts{visibleRunes: 1, contentRunes: 1},
		},
		{
			name: "root unclosed at end of input is empty",
			body: `<div id="root">`,
			want: htmlFacts{emptyRoot: true},
		},
		{
			name: "other id is not a root",
			body: `<div id="main"></div>`,
			want: htmlFacts{},
		},
		{
			name: "upper case id is not a root",
			body: `<div id="ROOT"></div>`,
			want: htmlFacts{},
		},
		{
			name: "empty app-root element",
			body: `<app-root></app-root>`,
			want: htmlFacts{emptyRoot: true},
		},
		{
			name: "app-root with element child is not empty",
			body: `<app-root><div></div></app-root>`,
			want: htmlFacts{},
		},
		{
			name: "head closed by non head tag",
			body: `<head><title>t</title><div>word</div>`,
			want: htmlFacts{visibleRunes: 4, contentRunes: 4},
		},
		{
			name: "unterminated tag at end",
			body: `<div class="a`,
			want: htmlFacts{},
		},
		{
			name: "void element with root id does not open a root",
			body: `<p><img id=root src=x.png></p>`,
			want: htmlFacts{},
		},
		{
			name: "template root is not a root",
			body: `<template><div id="app"></div></template>`,
			want: htmlFacts{},
		},
		{
			name: "template scripts record no facts",
			body: `<template><script src="/x.js"></script><script>12345</script></template>`,
			want: htmlFacts{},
		},
		{
			name: "analytics script is not external",
			body: `<script src="https://www.googletagmanager.com/gtag/js?id=G-X"></script>`,
			want: htmlFacts{},
		},
		{
			name: "analytics subdomain script is not external",
			body: `<script src="//ads.DoubleClick.net./x.js"></script>`,
			want: htmlFacts{},
		},
		{
			name: "similar host is external",
			body: `<script src="https://notdoubleclick.net/x.js"></script>`,
			want: htmlFacts{externalScript: true},
		},
		{
			name: "truncated after visible text",
			body: `<p>x</p><!--` + strings.Repeat("c", maxTokenBytes) + `-->`,
			want: htmlFacts{visibleRunes: 1, contentRunes: 1, truncated: true},
		},
		{
			name: "root open at truncation is not empty",
			body: `<div id="root"><!--` + strings.Repeat("c", maxTokenBytes) + `-->`,
			want: htmlFacts{truncated: true},
		},
		{
			name: "closed empty root before truncation is kept",
			body: `<div id="root"></div><!--` + strings.Repeat("c", maxTokenBytes) + `-->`,
			want: htmlFacts{emptyRoot: true, truncated: true},
		},
		{
			name: "header nav footer hidden and select count in visibleRunes but not contentRunes",
			body: `<header>hdr</header><nav>nav</nav><footer>ftr</footer><div hidden>hid</div><select><option>opt</option></select><p>body</p>`,
			want: htmlFacts{visibleRunes: 19, contentRunes: 4},
		},
		{
			name: "empty main sets emptyMain",
			body: `<header>Nav</header><main role="main">  </main>`,
			want: htmlFacts{visibleRunes: 3, emptyMain: true},
		},
		{
			name: "main with content header does not set emptyMain",
			body: `<main><header><h1>Title</h1></header></main>`,
			want: htmlFacts{visibleRunes: 5, contentRunes: 5},
		},
		{
			name: "main open at truncation is not empty",
			body: `<main><!--` + strings.Repeat("c", maxTokenBytes) + `-->`,
			want: htmlFacts{truncated: true},
		},
		{
			name: "unclosed nav inside aside does not swallow following main content",
			body: `<aside><nav>one<nav>two</nav></aside><main><p>real</p></main>`,
			want: htmlFacts{visibleRunes: 10, contentRunes: 4},
		},
		{
			name: "hidden element inside noscript does not hide following body text",
			body: `<noscript><iframe style="display:none"></iframe></noscript><p>real</p>`,
			want: htmlFacts{visibleRunes: 4, contentRunes: 4},
		},
		{
			name: "wait message across entity, comment, and inline element",
			body: `<p><span>Please</span>&nbsp;<!-- c -->wait...</p>`,
			want: htmlFacts{visibleRunes: 13, contentRunes: 13, waitMessage: true},
		},
		{
			name: "throttle message across entity, comment, and inline element",
			body: `<p><span>Too</span>&nbsp;<!-- c -->many requests</p>`,
			want: htmlFacts{visibleRunes: 15, contentRunes: 15, throttleMessage: true},
		},
		{
			name: "multibyte content respects text buffer bound without panicking",
			body: `<p>` + strings.Repeat("🌊", 140) + `</p>`,
			want: htmlFacts{visibleRunes: 140, contentRunes: 140},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := scanHTML(tt.body); got != tt.want {
				t.Fatalf("scanHTML() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestScanHTMLHostileBody(t *testing.T) {
	t.Parallel()
	const size = 8 << 20
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "nested unclosed tags",
			body: strings.Repeat("<div>", size/len("<div>")),
			want: "empty_content",
		},
		{
			name: "nested unclosed tags with trailing visible text",
			body: strings.Repeat("<div>", size/len("<div>")) + "text",
			want: "static_sufficient",
		},
		{
			name: "nested unclosed root elements",
			body: strings.Repeat(`<div id="root">`, size/len(`<div id="root">`)),
			want: "empty_content",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			got := Classify(Input{StatusCode: 200, Body: tt.body})
			elapsed := time.Since(start)
			if got.Reason != tt.want {
				t.Fatalf("Classify() reason = %q, want %q", got.Reason, tt.want)
			}
			if elapsed > 10*time.Second {
				t.Fatalf("Classify() took %s on %d bytes, want under 10s", elapsed, len(tt.body))
			}
		})
	}
}

// TestClassifyBoundsOversizedToken is not parallel: it measures process-wide allocation, so no other test may run.
func TestClassifyBoundsOversizedToken(t *testing.T) {
	const size = 15 << 20
	// Without the tokenizer cap, buffering one 15 MiB token allocates about 32 MiB in doublings.
	const maxAllocBytes = 8 << 20
	tests := []struct {
		name       string
		body       string
		wantReason string
	}{
		{
			name:       "oversized comment is truncated, not empty",
			body:       "<!--" + strings.Repeat("c", size) + "-->",
			wantReason: "static_sufficient",
		},
		{
			name:       "oversized text run counts up to the cap",
			body:       strings.Repeat("t", size),
			wantReason: "static_sufficient",
		},
		{
			name:       "visible text before oversized token still counts",
			body:       longParagraph + "<!--" + strings.Repeat("c", size) + "-->",
			wantReason: "static_sufficient",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			got := Classify(Input{StatusCode: 200, Body: tt.body})
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)

			if got.Reason != tt.wantReason {
				t.Fatalf("Classify() reason = %q, want %q", got.Reason, tt.wantReason)
			}
			if elapsed > 10*time.Second {
				t.Fatalf("Classify() took %s, want under 10s", elapsed)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAllocBytes {
				t.Fatalf("Classify() allocated %d bytes, want at most %d", allocated, maxAllocBytes)
			}
		})
	}
}

func TestRefreshHasTarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "url form", content: "0; url=/next", want: true},
		{name: "url form is case-insensitive", content: "0; URL=/next", want: true},
		{name: "url form with single quotes", content: "0; url='/next'", want: true},
		{name: "url form with double quotes and no space", content: `0;url="/next"`, want: true},
		{name: "spec form", content: "0; /next", want: true},
		{name: "spec form with decimal delay", content: "0.5; /next", want: true},
		{name: "empty url", content: "0; url=", want: false},
		{name: "empty quoted url", content: "0; url=''", want: false},
		{name: "delay only", content: "5", want: false},
		{name: "empty target", content: "5;", want: false},
		{name: "blank target", content: "5;   ", want: false},
		{name: "delay repeated as target", content: "5; 5", want: false},
		{name: "comma separator url form", content: "0, url=https://example.com/next", want: true},
		{name: "comma separator repeated delay", content: "5, 5", want: false},
		{name: "comma separator empty url", content: "0, url=", want: false},
		{name: "missing delay", content: "; url=/next", want: false},
		{name: "non numeric delay", content: "soon; url=/next", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := refreshHasTarget(tt.content); got != tt.want {
				t.Fatalf("refreshHasTarget(%q) = %t, want %t", tt.content, got, tt.want)
			}
		})
	}
}
