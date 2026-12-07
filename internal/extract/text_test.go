package extract

import (
	"strings"
	"testing"
)

func TestExtractXMLVerbatim(t *testing.T) {
	t.Parallel()
	body := readFixture(t, "text/sample.xml")
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/xml", Body: body}, Options{})

	if !strings.HasPrefix(res.Markdown, "```xml\n") || !strings.HasSuffix(res.Markdown, "```\n") {
		t.Fatalf("Markdown is not wrapped in an xml fence:\n%s", res.Markdown)
	}
	mustContain(t, "Markdown", res.Markdown, []string{string(body)})
	if res.RawHTML != string(body) {
		t.Error("RawHTML is not the verbatim XML")
	}
	if len(res.Links) != 0 || len(res.Images) != 0 || res.Metadata.Title != "" {
		t.Errorf("XML produced links, images, or title: %+v %v %v", res.Links, res.Images, res.Metadata.Title)
	}
}

func TestExtractJSONVerbatim(t *testing.T) {
	t.Parallel()
	body := readFixture(t, "text/sample.json")
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/json", Body: body}, Options{})

	if !strings.HasPrefix(res.Markdown, "```json\n") || !strings.HasSuffix(res.Markdown, "```\n") {
		t.Fatalf("Markdown is not wrapped in a json fence:\n%s", res.Markdown)
	}
	mustContain(t, "Markdown", res.Markdown, []string{string(body)})
	if res.Metadata.Warning != "" {
		t.Errorf("Warning = %q for valid JSON", res.Metadata.Warning)
	}
}

func TestExtractJSONInvalidWarns(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/json", Body: []byte(`{"broken":`)}, Options{})
	if res.Metadata.Warning != "invalid JSON" {
		t.Fatalf("Warning = %q, want invalid JSON", res.Metadata.Warning)
	}
	mustContain(t, "Markdown", res.Markdown, []string{`{"broken":`})
}

func TestExtractPlainVerbatim(t *testing.T) {
	t.Parallel()
	body := readFixture(t, "text/llms.txt")
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/plain; charset=utf-8", Body: body}, Options{})

	if res.Markdown != string(body) {
		t.Fatalf("Markdown is not verbatim:\n%s", res.Markdown)
	}
	mustContain(t, "Markdown", res.Markdown, []string{"API_AND_MCP_SPEC", "max_chars", "https://example.com/docs/SECURITY_AND_EGRESS.md"})
	mustNotContain(t, "Markdown", res.Markdown, []string{`\_`})
	if res.RawHTML != string(body) {
		t.Error("RawHTML is not the verbatim text")
	}
}

func TestExtractMarkdownMediaTypeIsPlain(t *testing.T) {
	t.Parallel()
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "text/markdown", Body: []byte("# Title_with_underscore")}, Options{})
	if res.Markdown != "# Title_with_underscore" {
		t.Fatalf("Markdown = %q, want verbatim", res.Markdown)
	}
}

func TestExtractFencedBodyWithBacktickLine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		lang  string
		body  string
		fence string
	}{
		{name: "no backticks", lang: "xml", body: "<a/>\n", fence: "```"},
		{name: "inline backticks are not at line start", lang: "json", body: "{\"a\": \"``` x\"}", fence: "```"},
		{name: "three backticks at line start", lang: "xml", body: "<a>\n```\n</a>\n", fence: "````"},
		{name: "four backticks at line start", lang: "json", body: "[\n````\n]", fence: "`````"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/" + tt.lang, Body: []byte(tt.body)}, Options{})
			if want := tt.fence + tt.lang + "\n"; !strings.HasPrefix(res.Markdown, want) {
				t.Fatalf("Markdown does not open with %q:\n%s", want, res.Markdown)
			}
			if want := "\n" + tt.fence + "\n"; !strings.HasSuffix(res.Markdown, want) {
				t.Fatalf("Markdown does not close with %q:\n%s", want, res.Markdown)
			}
			mustContain(t, "Markdown", res.Markdown, []string{tt.body})
		})
	}
}
