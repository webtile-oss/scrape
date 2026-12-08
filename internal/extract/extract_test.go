package extract

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// testURL is the document address used by every test that needs one.
const testURL = "https://docs.example.com/guide/widgets"

// testOrigin is the scheme and host of testURL.
const testOrigin = "https://docs.example.com"

// mustURL parses raw and fails the test on error.
func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

// readFixture returns the bytes of the file at rel under the repository testdata directory.
func readFixture(t *testing.T, rel string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "testdata", rel)) //nolint:gosec // rel is a fixed test fixture name, not user input.
	if err != nil {
		t.Fatalf("read fixture %s: %v", rel, err)
	}
	return body
}

// mustExtract runs Extract and fails the test on error.
func mustExtract(t *testing.T, doc Document, opts Options) *Result {
	t.Helper()
	res, err := Extract(context.Background(), doc, opts)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	return res
}

func TestExtractUnsupportedContentType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
	}{
		{name: "image", contentType: "image/png"},
		{name: "octet stream", contentType: "application/octet-stream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Extract(context.Background(), Document{URL: mustURL(t, testURL), ContentType: tt.contentType, Body: []byte("x")}, Options{})
			code, ok := rcerr.CodeOf(err)
			if !ok || code != rcerr.CodeUnsupportedFormat {
				t.Fatalf("Extract error = %v, want code %s", err, rcerr.CodeUnsupportedFormat)
			}
		})
	}
}

func TestExtractMediaTypeRouting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		body        string
		markdown    string
	}{
		{name: "duplicate parameter falls back to the media type", contentType: "text/plain; charset=utf-8; charset=latin1", body: "hello", markdown: "hello"},
		{name: "invalid parameter falls back to the media type", contentType: "text/plain; charset", body: "hello", markdown: "hello"},
		{name: "ld+json is JSON", contentType: "application/ld+json", body: `{"a":1}`, markdown: "```json"},
		{name: "problem+json is JSON", contentType: "application/problem+json", body: `{"a":1}`, markdown: "```json"},
		{name: "svg is XML", contentType: "image/svg+xml", body: "<svg/>", markdown: "```xml"},
		{name: "rdf+xml is XML", contentType: "application/rdf+xml", body: "<rdf/>", markdown: "```xml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: tt.contentType, Body: []byte(tt.body)}, Options{})
			mustContain(t, "Markdown", res.Markdown, []string{tt.markdown})
		})
	}
}

func TestExtractRequiresURL(t *testing.T) {
	t.Parallel()
	_, err := Extract(context.Background(), Document{ContentType: "text/plain", Body: []byte("x")}, Options{})
	code, ok := rcerr.CodeOf(err)
	if !ok || code != rcerr.CodeInvalidURL {
		t.Fatalf("Extract error = %v, want code %s", err, rcerr.CodeInvalidURL)
	}
}

func TestExtractCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Extract(ctx, Document{URL: mustURL(t, testURL), ContentType: "text/plain", Body: []byte("x")}, Options{})
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("Extract error = %v, want context canceled", err)
	}
}

// TestExtractRecoversPanic is not parallel: it sets extractTestHook, which parallel tests read.
func TestExtractRecoversPanic(t *testing.T) {
	extractTestHook = func() { panic("forced test panic") }
	t.Cleanup(func() { extractTestHook = nil })

	res, err := Extract(context.Background(), Document{URL: mustURL(t, testURL), ContentType: "text/plain", Body: []byte("x")}, Options{})
	code, ok := rcerr.CodeOf(err)
	if !ok || code != rcerr.CodeExtractFailed {
		t.Fatalf("Extract error = %v, want code %s", err, rcerr.CodeExtractFailed)
	}
	if res != nil {
		t.Fatalf("Extract result = %+v, want nil", res)
	}
	if !strings.Contains(err.Error(), "forced test panic") {
		t.Fatalf("Extract error = %q, want the panic value described", err)
	}
}

func TestExtractEmptyContentTypeSniffs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     []byte
		contains string
	}{
		{name: "html", body: readFixture(t, "html/article.html"), contains: "## Installation"},
		{name: "rss", body: readFixture(t, "feeds/rss.xml"), contains: "```xml"},
		{name: "plain text", body: []byte("plain_text_with_underscores"), contains: "plain_text_with_underscores"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), Body: tt.body}, Options{OnlyMainContent: true})
			if !strings.Contains(res.Markdown, tt.contains) {
				t.Fatalf("Markdown missing %q:\n%s", tt.contains, res.Markdown)
			}
		})
	}
}

func TestExtractEmptyContentTypeSniffsPDF(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), Body: []byte("%PDF-1.4\n")}, Options{})
	if strings.Contains(res.Metadata.Warning, "unsupported") {
		t.Fatalf("PDF sniffing failed: %+v", res.Metadata)
	}
}

func TestExtractTruncationOnRuneBoundary(t *testing.T) {
	t.Parallel()
	const text = "日本語のテキストです。これは長い文章です。"
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/plain; charset=utf-8", Body: []byte(text)}, Options{MaxChars: 5})

	if want := "日本語のテ"; res.Markdown != want {
		t.Fatalf("Markdown = %q, want %q", res.Markdown, want)
	}
	if !utf8.ValidString(res.Markdown) {
		t.Fatalf("Markdown is not valid UTF-8: %q", res.Markdown)
	}
	if !res.Metadata.Truncated {
		t.Fatal("Metadata.Truncated = false, want true")
	}
	if want := utf8.RuneCountInString(text); res.Metadata.OriginalChars != want {
		t.Fatalf("OriginalChars = %d, want %d", res.Metadata.OriginalChars, want)
	}
}

func TestExtractNoTruncationWhenWithinLimit(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/plain", Body: []byte("日本語")}, Options{MaxChars: 3})
	if res.Markdown != "日本語" || res.Metadata.Truncated {
		t.Fatalf("Markdown = %q, Truncated = %v; want full text and no truncation", res.Markdown, res.Metadata.Truncated)
	}
	if res.Metadata.OriginalChars != 3 {
		t.Fatalf("OriginalChars = %d, want 3", res.Metadata.OriginalChars)
	}
}

// fuzzMediaTypes are the content types FuzzExtract chooses from: every pipeline except PDF, which has its own target,
// plus an empty type that is sniffed from the body.
var fuzzMediaTypes = []string{
	"text/html; charset=utf-8", "application/xhtml+xml", "application/rss+xml", "application/atom+xml", "application/xml",
	"text/xml", "image/svg+xml", "application/json", "application/ld+json", "text/plain", "text/markdown", "",
}

// FuzzExtract feeds arbitrary bodies from untrusted sites through every non-PDF pipeline. Extraction may refuse a body
// with UNSUPPORTED_FORMAT, but it must not panic (Extract turns a panic into EXTRACT_FAILED "extraction panicked"),
// must keep Markdown and HTML within MaxChars, must return only absolute http and https links and images, and must
// report a main-content ratio between 0 and 1.
func FuzzExtract(f *testing.F) {
	f.Add(uint8(0), false, true, 500, `<html><head><title>T</title></head><body><main><h1>T</h1><p>Text</p></main></body></html>`)
	f.Add(uint8(0), true, true, 500, `<shreddit-post view-context="CommentsPage" post-title="x"></shreddit-post><shreddit-comment depth="1"></shreddit-comment>`)
	f.Add(uint8(2), false, true, 500, `<rss version="2.0"><channel><title>F</title><item><title>I</title><link>javascript:x</link></item></channel></rss>`)
	f.Add(uint8(3), false, false, 0, `<feed xmlns="http://www.w3.org/2005/Atom"><entry><title>E</title></entry></feed>`)
	f.Add(uint8(4), false, true, 500, `<?xml version="1.0"?><a><b>`+strings.Repeat("<c>", 2000)+`</b></a>`)
	f.Add(uint8(7), false, true, 500, `{"a":[1,2,{"b":"`+strings.Repeat("\\u0000", 100)+`"}]}`)
	f.Add(uint8(9), false, true, 500, "```\n```\n# x")
	f.Add(uint8(11), false, true, 500, "\xef\xbb\xbf<html><a href=\"//x\">y</a><img src=\"data:,x\">")
	f.Add(uint8(0), false, true, 500, strings.Repeat("<div>", 600)+"deep"+strings.Repeat("</div>", 600))
	f.Fuzz(func(t *testing.T, kind uint8, reddit, onlyMain bool, maxChars int, body string) {
		host := "https://example.com/a/b?c=d"
		if reddit {
			host = "https://www.reddit.com/r/x/comments/abc/t/"
		}
		u, err := url.Parse(host)
		if err != nil {
			t.Fatal(err)
		}
		maxChars = max(0, maxChars%200000)
		doc := Document{URL: u, ContentType: fuzzMediaTypes[int(kind)%len(fuzzMediaTypes)], Body: []byte(body)}
		res, err := Extract(context.Background(), doc, Options{OnlyMainContent: onlyMain, RemoveBase64Images: true, MaxChars: maxChars})
		if err != nil {
			code, _ := rcerr.CodeOf(err)
			if code == rcerr.CodeExtractFailed && strings.Contains(err.Error(), "panicked") {
				t.Fatalf("Extract panicked on %q (%s): %v", doc.ContentType, u, err)
			}
			if code != rcerr.CodeUnsupportedFormat && code != rcerr.CodeExtractFailed {
				t.Fatalf("Extract error code %q, want UNSUPPORTED_FORMAT or EXTRACT_FAILED: %v", code, err)
			}
			return
		}
		if maxChars > 0 && (utf8.RuneCountInString(res.Markdown) > maxChars || utf8.RuneCountInString(res.HTML) > maxChars) {
			t.Fatalf("Markdown %d / HTML %d runes exceed MaxChars %d", utf8.RuneCountInString(res.Markdown), utf8.RuneCountInString(res.HTML), maxChars)
		}
		for _, list := range [][]string{res.Links, res.Images} {
			for _, l := range list {
				if !strings.HasPrefix(l, "http://") && !strings.HasPrefix(l, "https://") {
					t.Fatalf("link or image %q is not an absolute http(s) URL", l)
				}
			}
		}
		if r := res.Metadata.MainContentRatio; r < 0 || r > 1 {
			t.Fatalf("MainContentRatio = %v, want 0 to 1", r)
		}
	})
}
