package extract

import (
	"html"
	"slices"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

func TestExtractFeed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		fixture     string
		markdown    []string
		links       []string
		title       string
	}{
		{
			name:        "rss",
			contentType: "application/rss+xml",
			fixture:     "feeds/rss.xml",
			markdown: []string{
				"# Example Blog\n\nhttps://blog.example.com/\n\nNotes from the example team\n\n",
				"## [First Post](https://blog.example.com/posts/first)\n\n2006-01-02T15:04:05Z\n\n",
				"Hello [about us](https://blog.example.com/about) and **welcome**.",
				"## [Second Post](https://blog.example.com/posts/second)\n\nPlain summary without markup.",
			},
			links: []string{"https://blog.example.com/posts/first", "https://blog.example.com/posts/second"},
			title: "Example Blog",
		},
		{
			name:        "atom",
			contentType: "application/atom+xml",
			fixture:     "feeds/atom.xml",
			markdown: []string{
				"# Example Releases\n\n",
				"## [Version 2.0](https://releases.example.com/v2)\n\n2024-03-05T10:00:00Z\n\n",
				"Adds *streaming* support.",
			},
			links: []string{"https://releases.example.com/v2"},
			title: "Example Releases",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := readFixture(t, tt.fixture)
			res := mustExtract(t, Document{URL: mustURL(t, "https://blog.example.com/feed.xml"), ContentType: tt.contentType, Body: body}, Options{})
			mustContain(t, "Markdown", res.Markdown, tt.markdown)
			if res.Metadata.Title != tt.title {
				t.Errorf("Title = %q, want %q", res.Metadata.Title, tt.title)
			}
			if !equalStrings(res.Links, tt.links) {
				t.Errorf("Links = %v, want %v", res.Links, tt.links)
			}
			if res.RawHTML != string(body) {
				t.Error("RawHTML is not the original XML")
			}
			if res.HTML != "" {
				t.Errorf("HTML = %q, want empty for feeds", res.HTML)
			}
		})
	}
}

func TestExtractFeedParseFailure(t *testing.T) {
	t.Parallel()
	_, err := Extract(t.Context(), Document{URL: mustURL(t, testURL), ContentType: "application/rss+xml", Body: []byte("<html>not a feed</html>")}, Options{})
	code, ok := rcerr.CodeOf(err)
	if !ok || code != rcerr.CodeUnsupportedFormat {
		t.Fatalf("Extract error = %v, want code %s", err, rcerr.CodeUnsupportedFormat)
	}
	if !strings.Contains(err.Error(), "parse feed") {
		t.Errorf("error %q does not name the parse step", err)
	}
}

func TestExtractFeedItemBodyFallsBackToContent(t *testing.T) {
	t.Parallel()
	const atom = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
<title>Content Only</title>
<entry>
<title>Entry</title>
<link href="https://blog.example.com/entry"/>
<content type="html">&lt;p&gt;Body from &lt;em&gt;content&lt;/em&gt;.&lt;/p&gt;</content>
</entry>
</feed>`
	res := mustExtract(t, Document{URL: mustURL(t, "https://blog.example.com/feed.xml"), ContentType: "application/atom+xml", Body: []byte(atom)}, Options{})
	mustContain(t, "Markdown", res.Markdown, []string{"## [Entry](https://blog.example.com/entry)\n\nBody from *content*."})
}

func TestExtractFeedEscapesUntrustedText(t *testing.T) {
	t.Parallel()
	const rss = `<?xml version="1.0"?>
<rss version="2.0"><channel>
<title>Chan
# Injected</title>
<link>https://e.example/</link>
<item><title>A ] b
# Injected</title><link>http://e.example/a b</link></item>
<item><title>  </title><link>http://e.example/2</link></item>
</channel></rss>`
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/rss+xml", Body: []byte(rss)}, Options{})
	mustContain(t, "Markdown", res.Markdown, []string{
		"# Chan # Injected\n\n",
		`## [A \] b # Injected](http://e.example/a%20b)`,
		"## [http://e.example/2](http://e.example/2)",
	})
	mustNotContain(t, "Markdown", res.Markdown, []string{"\n# Injected", "## [A ] b"})
}

// TestExtractFeedKeepsOnlyHTTPLinks checks that a hostile feed cannot put a script or data link into the Markdown or
// into Links, that relative item links are resolved against the feed address, and that Links has no duplicates.
func TestExtractFeedKeepsOnlyHTTPLinks(t *testing.T) {
	t.Parallel()
	const rss = `<?xml version="1.0"?>
<rss version="2.0"><channel><title>C</title><link>javascript:alert(1)</link>
<item><title>Script</title><link>javascript:alert(2)</link></item>
<item><title>Data</title><link>data:text/html,x</link></item>
<item><title>Relative</title><link>/posts/1</link></item>
<item><title>Again</title><link>https://feeds.example/posts/1</link></item>
<item><title></title><link>vbscript:x</link></item>
</channel></rss>`
	res := mustExtract(t, Document{URL: mustURL(t, "https://feeds.example/rss.xml"), ContentType: "application/rss+xml", Body: []byte(rss)}, Options{})
	mustContain(t, "Markdown", res.Markdown, []string{
		"## Script\n\n",
		"## Data\n\n",
		"## [Relative](https://feeds.example/posts/1)",
		"## [Again](https://feeds.example/posts/1)",
		"## Untitled\n\n",
	})
	mustNotContain(t, "Markdown", res.Markdown, []string{"javascript:", "data:", "vbscript:"})
	if want := []string{"https://feeds.example/posts/1"}; !slices.Equal(res.Links, want) {
		t.Fatalf("Links = %q, want %q", res.Links, want)
	}
}

func TestExtractFeedSkipsItemSummaryTooDeep(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("<div>", 600) + "deep"
	rss := `<?xml version="1.0"?><rss version="2.0"><channel><title>C</title>` +
		`<item><title>Deep</title><link>http://e.example/deep</link><description>` + html.EscapeString(deep) + `</description></item>` +
		`<item><title>Shallow</title><link>http://e.example/shallow</link><description>ok</description></item>` +
		`</channel></rss>`
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/rss+xml", Body: []byte(rss)}, Options{})
	mustContain(t, "Markdown", res.Markdown, []string{"## [Shallow](http://e.example/shallow)", "ok"})
	if !strings.Contains(res.Metadata.Warning, "summary skipped") {
		t.Errorf("Warning = %q, want a skipped-summary warning", res.Metadata.Warning)
	}
}
