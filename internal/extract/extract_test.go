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
