package extract

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

// readGuardFixture returns the bytes of the main-content guard corpus page name under testdata/guard.
func readGuardFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", "guard", name)) //nolint:gosec // name is a fixed corpus file name, not user input.
	if err != nil {
		t.Fatalf("read guard fixture %s: %v", name, err)
	}
	return body
}

// parseGuardBody parses page and returns its body element.
func parseGuardBody(t *testing.T, page string) *html.Node {
	t.Helper()
	root, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatalf("parse page: %v", err)
	}
	body := cascadia.Query(root, bodySelector)
	if body == nil {
		t.Fatal("page has no body")
	}
	return body
}

// cleanedBodyRunes returns the visible rune count of the body of page, the measure the guard compares against.
func cleanedBodyRunes(t *testing.T, page []byte) int {
	t.Helper()
	return visibleRunes(parseGuardBody(t, string(page)))
}

// guardCase is one page of the corpus and what OnlyMainContent must return for it.
type guardCase struct {
	name    string
	fixture string
	// fallback is the expected MainContentFallback.
	fallback bool
	// warning is the exact expected Metadata.Warning; empty means no warning.
	warning string
	// ratioMin and ratioMax bound the expected MainContentRatio.
	ratioMin, ratioMax float64
	// shortBody is true when the cleaned body must be shorter than guardMinBodyRunes, so the guard can fall back but
	// never warns.
	shortBody bool
	contains  []string
	missing   []string
}

// TestMainContentGuardCorpus runs OnlyMainContent over the corpus pages and checks the fallback, the warning, the
// ratio, and the Markdown. Each page exercises one branch of the guard.
func TestMainContentGuardCorpus(t *testing.T) {
	t.Parallel()
	tests := []guardCase{
		{
			name:     "index without main or article falls back to the whole page",
			fixture:  "index.html",
			fallback: true,
			warning:  "main content extraction kept only 1% of the page text; returned the cleaned page",
			ratioMin: 0, ratioMax: 0.15,
			contains: []string{
				"(" + testOrigin + "/guides/widget-cache)",
				"(" + testOrigin + "/reference/widget-cache)",
				"(" + testOrigin + "/tutorials/widget-manifest)",
			},
		},
		{
			name:     "blog article keeps its text without a warning",
			fixture:  "blog.html",
			ratioMin: 0.6, ratioMax: 0.9,
			contains: []string{"# Why the Cache Warms Slowly", "The fix was simple in principle"},
			missing:  []string{"Related notes", "Harbor Notes is written by"},
		},
		{
			name:     "docs page with a large sidebar keeps the article and warns",
			fixture:  "docs-sidebar.html",
			warning:  "main content extraction kept only 27% of the page text; use onlyMainContent=false for the whole page",
			ratioMin: 0.15, ratioMax: 0.35,
			contains: []string{"# Configuring retries", "Requests with a body are retried only when an idempotency key is set"},
			missing:  []string{"Install the relay client and send the first request"},
		},
		{
			name:     "main with almost no boilerplate keeps everything without a warning",
			fixture:  "main-clean.html",
			ratioMin: 0.95, ratioMax: 1,
			contains: []string{"## Priorities and preemption", "## Calendars and holidays"},
			missing:  []string{"Lantern batch guide, revision 14."},
		},
		{
			name:     "readability finds nothing and the empty fallback still applies",
			fixture:  "empty-readability.html",
			fallback: true,
			ratioMin: 1, ratioMax: 1,
			shortBody: true,
		},
		{
			name:     "hidden menus beside the article do not count toward the body",
			fixture:  "hidden-menu.html",
			ratioMin: 0.8, ratioMax: 1,
			shortBody: false,
			contains:  []string{"# Configuring retries", "The first setting is the attempt limit"},
			missing:   []string{"Mega menu item 001", "Mega menu item 201", "Mega menu item 401"},
		},
		{
			name:     "a 900-option select beside the article does not count toward the body",
			fixture:  "select-heavy.html",
			ratioMin: 0.8, ratioMax: 1,
			shortBody: false,
			contains:  []string{"# Configuring retries", "The first setting is the attempt limit"},
			missing:   []string{"Region option 001", "Region option 900"},
		},
		{
			name:     "page under 3000 runes falls back when the article is a small fragment",
			fixture:  "small-index.html",
			fallback: true,
			warning:  "main content extraction kept only 10% of the page text; returned the cleaned page",
			ratioMin: 0, ratioMax: 0.15,
			shortBody: true,
			contains:  []string{"## Guides", "## Reference", "## Tutorials", "Tutorial scheduler"},
		},
		{
			name:     "table discussion page falls back instead of keeping one comment",
			fixture:  "table-discussion.html",
			fallback: true,
			warning:  "main content extraction kept only 9% of the page text; returned the cleaned page",
			ratioMin: 0, ratioMax: 0.15,
			shortBody: true,
			contains: []string{"Lighthouse logbooks", "the steadiest light on the north shore",
				"Is there an archive of the old logbooks?"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := readGuardFixture(t, tt.fixture)
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: body}, Options{OnlyMainContent: true})
			m := res.Metadata
			if m.MainContentFallback != tt.fallback {
				t.Fatalf("MainContentFallback = %t, want %t (ratio %.4f)", m.MainContentFallback, tt.fallback, m.MainContentRatio)
			}
			if m.Warning != tt.warning {
				t.Fatalf("Warning = %q, want %q", m.Warning, tt.warning)
			}
			if m.MainContentRatio < tt.ratioMin || m.MainContentRatio > tt.ratioMax {
				t.Fatalf("MainContentRatio = %.4f, want within [%.2f, %.2f]", m.MainContentRatio, tt.ratioMin, tt.ratioMax)
			}
			if got := cleanedBodyRunes(t, body) < guardMinBodyRunes; got != tt.shortBody {
				t.Fatalf("cleaned body has %d runes, shorter than %d = %t, want %t", cleanedBodyRunes(t, body), guardMinBodyRunes, got, tt.shortBody)
			}
			mustContain(t, "Markdown", res.Markdown, tt.contains)
			mustNotContain(t, "Markdown", res.Markdown, tt.missing)
		})
	}
}

// TestMainContentFallbackMatchesWholePage checks that a guard fallback returns exactly what OnlyMainContent false
// returns for the same page.
func TestMainContentFallbackMatchesWholePage(t *testing.T) {
	t.Parallel()
	body := readGuardFixture(t, "index.html")
	doc := Document{URL: mustURL(t, testURL), ContentType: "text/html", Body: body}
	guarded := mustExtract(t, doc, Options{OnlyMainContent: true})
	whole := mustExtract(t, doc, Options{OnlyMainContent: false})
	if !guarded.Metadata.MainContentFallback {
		t.Fatal("MainContentFallback = false, want the guard to fall back on the index page")
	}
	if guarded.Markdown != whole.Markdown {
		t.Error("fallback Markdown differs from the whole-page Markdown")
	}
	if guarded.HTML != whole.HTML {
		t.Error("fallback HTML differs from the whole-page HTML")
	}
	if !equalStrings(guarded.Links, whole.Links) {
		t.Errorf("fallback Links = %v, whole-page Links = %v", guarded.Links, whole.Links)
	}
	if !equalStrings(guarded.Images, whole.Images) {
		t.Errorf("fallback Images = %v, whole-page Images = %v", guarded.Images, whole.Images)
	}
}

// TestMainContentGuardKeepsEarlierWarning checks that the guard's warning is appended to a warning already set on the
// metadata, so neither is lost.
func TestMainContentGuardKeepsEarlierWarning(t *testing.T) {
	t.Parallel()
	const earlier = "HTML truncated to 2 MiB for extraction"
	articleID := cascadia.MustCompile("#article")
	tests := []struct {
		name         string
		articleWords int
		wantFallback bool
		// wantWarning is the guard message for the expected share of the page, which the test derives from the ratio.
		wantWarning func(ratio float64) string
	}{
		{
			name:         "partial warning is appended",
			articleWords: 100,
			wantWarning:  func(r float64) string { return fmt.Sprintf(guardPartialWarning, keptPercent(r)) },
		},
		{
			name:         "fallback warning is appended",
			articleWords: 20,
			wantFallback: true,
			wantWarning:  func(r float64) string { return fmt.Sprintf(guardFallbackWarning, keptPercent(r)) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const bodyWords = 600
			page := fmt.Sprintf(`<html><head><title>Page</title></head><body><nav>menu</nav><div id="article">%s</div><div>%s</div></body></html>`,
				strings.Repeat("lorem ", tt.articleWords), strings.Repeat("ipsum ", bodyWords-tt.articleWords))
			body := parseGuardBody(t, page)
			article := cascadia.Query(body, articleID)
			md := Metadata{Title: "Page", Warning: earlier}
			applyMainContentGuard(body, article, &md)
			if md.MainContentFallback != tt.wantFallback {
				t.Fatalf("MainContentFallback = %t, want %t (ratio %.4f)", md.MainContentFallback, tt.wantFallback, md.MainContentRatio)
			}
			if want := earlier + "; " + tt.wantWarning(md.MainContentRatio); md.Warning != want {
				t.Fatalf("Warning = %q, want %q", md.Warning, want)
			}
		})
	}
}

// TestDecideGuard checks the guard action at each threshold boundary: 0.15 and 0.35 for the ratio, 200 runes for
// the fallback and 3000 runes for the warning.
func TestDecideGuard(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		ratio     float64
		bodyRunes int
		want      guardAction
	}{
		{name: "just below the fallback ratio falls back", ratio: 0.149, bodyRunes: 3000, want: guardFallback},
		{name: "fallback ratio itself only warns", ratio: 0.15, bodyRunes: 3000, want: guardWarn},
		{name: "just below the warn ratio warns", ratio: 0.349, bodyRunes: 3000, want: guardWarn},
		{name: "warn ratio itself keeps quietly", ratio: 0.35, bodyRunes: 3000, want: guardKeep},
		{name: "zero ratio falls back on a long body", ratio: 0, bodyRunes: 3000, want: guardFallback},
		{name: "body just under 3000 runes still falls back below the fallback ratio", ratio: 0.149, bodyRunes: 2999, want: guardFallback},
		{name: "body of 200 runes falls back below the fallback ratio", ratio: 0.149, bodyRunes: 200, want: guardFallback},
		{name: "body under 200 runes never falls back", ratio: 0.149, bodyRunes: 199, want: guardKeep},
		{name: "short body at the fallback ratio keeps quietly", ratio: 0.15, bodyRunes: 2999, want: guardKeep},
		{name: "body just under 3000 runes never warns", ratio: 0.2, bodyRunes: 2999, want: guardKeep},
		{name: "body of 3000 runes warns below the warn ratio", ratio: 0.2, bodyRunes: 3000, want: guardWarn},
		{name: "ratio 1 keeps quietly", ratio: 1, bodyRunes: 3000, want: guardKeep},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := decideGuard(tt.ratio, tt.bodyRunes); got != tt.want {
				t.Fatalf("decideGuard(%v, %d) = %d, want %d", tt.ratio, tt.bodyRunes, got, tt.want)
			}
		})
	}
}

// TestMainContentRatio checks the ratio arithmetic and the 200-rune floor below which the ratio is 1.
func TestMainContentRatio(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		articleRunes int
		bodyRunes    int
		want         float64
	}{
		{name: "body below 200 runes reports 1", articleRunes: 0, bodyRunes: 199, want: 1},
		{name: "body of 200 runes divides", articleRunes: 40, bodyRunes: 200, want: 0.2},
		{name: "article equal to body is 1", articleRunes: 500, bodyRunes: 500, want: 1},
		{name: "article longer than body is capped at 1", articleRunes: 300, bodyRunes: 200, want: 1},
		{name: "empty article is 0", articleRunes: 0, bodyRunes: 1000, want: 0},
		{name: "small article share", articleRunes: 150, bodyRunes: 3000, want: 0.05},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := mainContentRatio(tt.articleRunes, tt.bodyRunes); got != tt.want {
				t.Fatalf("mainContentRatio(%d, %d) = %v, want %v", tt.articleRunes, tt.bodyRunes, got, tt.want)
			}
		})
	}
}

// TestKeptPercent checks that the warning percentage is the ratio rounded to the nearest whole percent.
func TestKeptPercent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		ratio float64
		want  int
	}{
		{ratio: 0, want: 0},
		{ratio: 0.0116, want: 1},
		{ratio: 0.2549, want: 25},
		{ratio: 0.2551, want: 26},
		{ratio: 0.349, want: 35},
		{ratio: 1, want: 100},
	}
	for _, tt := range tests {
		if got := keptPercent(tt.ratio); got != tt.want {
			t.Errorf("keptPercent(%v) = %d, want %d", tt.ratio, got, tt.want)
		}
	}
}

// TestVisibleRunes checks the visible-text measure: whitespace runs collapse to one space, runes are counted rather
// than bytes, and script, style, noscript, and template text is skipped, as is the subtree of every element that
// hides its content.
func TestVisibleRunes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		page string
		want int
	}{
		{name: "whitespace collapses", page: "<p>one   two\n\tthree</p>", want: len("one two three")},
		{name: "multi-byte runes count once", page: "<p>é ü</p>", want: 3},
		{name: "adjacent blocks are separated", page: "<p>a</p><p>b</p>", want: 3},
		{name: "script style noscript and template text is skipped", page: "<script>var x = 1</script><style>p{}</style><noscript>n</noscript><template>t</template><p>text</p>", want: len("text")},
		{name: "empty body", page: "", want: 0},
		{name: "hidden attribute skips the subtree", page: `<p>shown</p><div hidden><p>menu text</p></div>`, want: len("shown")},
		{name: "hidden attribute with a value still hides", page: `<p>shown</p><div hidden="until-found">menu</div>`, want: len("shown")},
		{name: "display none skips the subtree", page: `<p>shown</p><div style="display:none"><p>menu text</p></div>`, want: len("shown")},
		{name: "display none tolerates spaces, case and important", page: `<p>shown</p><div style=" DISPLAY : None !important ">menu</div>`, want: len("shown")},
		{name: "visibility hidden skips the subtree", page: `<p>shown</p><div style="color:red; visibility:hidden">menu</div>`, want: len("shown")},
		{name: "display block keeps the text", page: `<p>shown</p><div style="display:block">kept</div>`, want: len("shown kept")},
		{name: "aria-hidden true skips the subtree", page: `<p>shown</p><div aria-hidden="true">menu</div>`, want: len("shown")},
		{name: "aria-hidden false keeps the text", page: `<p>shown</p><div aria-hidden="false">kept</div>`, want: len("shown kept")},
		{name: "select and option text is skipped", page: `<p>shown</p><select><option>one</option><option>two</option></select>`, want: len("shown")},
		{name: "datalist and optgroup text is skipped", page: `<p>shown</p><datalist><optgroup><option>one</option></optgroup></datalist>`, want: len("shown")},
		{name: "hidden ancestor hides a visible child", page: `<div hidden><p><span>menu</span></p></div><p>shown</p>`, want: len("shown")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := visibleRunes(parseGuardBody(t, tt.page)); got != tt.want {
				t.Fatalf("visibleRunes = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestMainContentRatioNotApplicable checks that formats the guard never sees report ratio 1.
func TestMainContentRatioNotApplicable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		body        string
		// onlyMainContent is the option the request is extracted with.
		onlyMainContent bool
	}{
		{name: "plain text", contentType: "text/plain", body: "hello", onlyMainContent: true},
		{name: "json", contentType: "application/json", body: `{"a":1}`, onlyMainContent: true},
		{name: "rss feed", contentType: "application/rss+xml", body: `<?xml version="1.0"?><rss version="2.0"><channel><title>T</title><link>https://example.com/</link><description>d</description><item><title>i</title><link>https://example.com/i</link></item></channel></rss>`, onlyMainContent: true},
		{name: "html with onlyMainContent false", contentType: "text/html", body: "<body><p>text</p></body>"},
		{name: "html that cannot be parsed", contentType: "text/html", body: strings.Repeat("<div>", 10000) + "x", onlyMainContent: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: tt.contentType, Body: []byte(tt.body)}, Options{OnlyMainContent: tt.onlyMainContent})
			if res.Metadata.MainContentRatio != 1 {
				t.Fatalf("MainContentRatio = %v, want 1", res.Metadata.MainContentRatio)
			}
		})
	}
}
