package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// urlsArguments returns batch arguments with n URLs.
func urlsArguments(n int, extra string) string {
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("%q", fmt.Sprintf("https://example.test/%d", i))
	}
	return fmt.Sprintf(`{"urls":[%s]%s}`, strings.Join(urls, ","), extra)
}

// TestArgumentValidation checks the schema rules of every tool: the documented ranges, enums, required fields, types
// and unknown fields. A rejected call is an isError INVALID_REQUEST and never reaches the service. The boundary values
// are accepted.
func TestArgumentValidation(t *testing.T) {
	t.Parallel()

	const (
		scrapeURL = `"url":"https://example.test/"`
		batchURL  = `"urls":["https://example.test/"]`
		mapURL    = `"url":"https://example.test/"`
	)
	tests := []struct {
		name      string
		tool      string
		arguments string
		// wantMessage is the INVALID_REQUEST message, or empty when the call must succeed.
		wantMessage string
	}{
		// scrape
		{name: "scrape no arguments", tool: toolScrape, arguments: "", wantMessage: "url is required"},
		{name: "scrape empty object", tool: toolScrape, arguments: `{}`, wantMessage: "url is required"},
		{name: "scrape blank url", tool: toolScrape, arguments: `{"url":"   "}`, wantMessage: "url is required"},
		{name: "scrape unknown field", tool: toolScrape, arguments: `{` + scrapeURL + `,"bogus":1}`, wantMessage: "unknown field bogus"},
		{name: "scrape wrong type", tool: toolScrape, arguments: `{` + scrapeURL + `,"timeoutMs":"30000"}`, wantMessage: "field timeoutMs has the wrong JSON type"},
		{name: "scrape timeout below", tool: toolScrape, arguments: `{` + scrapeURL + `,"timeoutMs":999}`, wantMessage: "timeoutMs must be between 1000 and 120000"},
		{name: "scrape timeout above", tool: toolScrape, arguments: `{` + scrapeURL + `,"timeoutMs":120001}`, wantMessage: "timeoutMs must be between 1000 and 120000"},
		{name: "scrape timeout lower bound", tool: toolScrape, arguments: `{` + scrapeURL + `,"timeoutMs":1000}`},
		{name: "scrape timeout upper bound", tool: toolScrape, arguments: `{` + scrapeURL + `,"timeoutMs":120000}`},
		{name: "scrape waitFor below", tool: toolScrape, arguments: `{` + scrapeURL + `,"waitFor":-1}`, wantMessage: "waitFor must be between 0 and 30000"},
		{name: "scrape waitFor above", tool: toolScrape, arguments: `{` + scrapeURL + `,"waitFor":30001}`, wantMessage: "waitFor must be between 0 and 30000"},
		{name: "scrape waitFor bounds", tool: toolScrape, arguments: `{` + scrapeURL + `,"waitFor":30000}`},
		{name: "scrape maxChars below", tool: toolScrape, arguments: `{` + scrapeURL + `,"maxChars":499}`, wantMessage: "maxChars must be between 500 and 500000"},
		{name: "scrape maxChars above", tool: toolScrape, arguments: `{` + scrapeURL + `,"maxChars":500001}`, wantMessage: "maxChars must be between 500 and 500000"},
		{name: "scrape maxChars lower bound", tool: toolScrape, arguments: `{` + scrapeURL + `,"maxChars":500}`},
		{name: "scrape maxChars upper bound", tool: toolScrape, arguments: `{` + scrapeURL + `,"maxChars":500000}`},
		{name: "scrape maxPdfPages zero", tool: toolScrape, arguments: `{` + scrapeURL + `,"maxPdfPages":0}`, wantMessage: "maxPdfPages must be between 1 and 500"},
		{name: "scrape maxPdfPages above", tool: toolScrape, arguments: `{` + scrapeURL + `,"maxPdfPages":501}`, wantMessage: "maxPdfPages must be between 1 and 500"},
		{name: "scrape maxPdfPages bounds", tool: toolScrape, arguments: `{` + scrapeURL + `,"maxPdfPages":1}`},
		{name: "scrape unknown format", tool: toolScrape, arguments: `{` + scrapeURL + `,"formats":["json"]}`, wantMessage: "formats must be one of markdown, html, rawHtml, links, images, screenshot"},
		{name: "scrape branding format", tool: toolScrape, arguments: `{` + scrapeURL + `,"formats":["markdown","branding"]}`, wantMessage: "formats must be one of"},
		{name: "scrape every format", tool: toolScrape, arguments: `{` + scrapeURL + `,"formats":["markdown","html","rawHtml","links","images","screenshot"]}`},
		{name: "scrape unknown render", tool: toolScrape, arguments: `{` + scrapeURL + `,"render":"fast"}`, wantMessage: "render must be one of auto, http, browser"},
		{name: "scrape empty render", tool: toolScrape, arguments: `{` + scrapeURL + `,"render":""}`, wantMessage: "render must be one of auto, http, browser"},
		{name: "scrape each render", tool: toolScrape, arguments: `{` + scrapeURL + `,"render":"browser"}`},

		// scrape_batch
		{name: "batch no arguments", tool: toolBatch, arguments: "", wantMessage: "urls must contain 1 to 100 entries"},
		{name: "batch empty urls", tool: toolBatch, arguments: `{"urls":[]}`, wantMessage: "urls must contain 1 to 100 entries"},
		{name: "batch 101 urls", tool: toolBatch, arguments: urlsArguments(101, ""), wantMessage: "urls must contain 1 to 100 entries"},
		{name: "batch 100 urls", tool: toolBatch, arguments: urlsArguments(100, "")},
		{name: "batch unknown field", tool: toolBatch, arguments: `{` + batchURL + `,"bogus":true}`, wantMessage: "unknown field bogus"},
		{name: "batch unsupported format", tool: toolBatch, arguments: `{` + batchURL + `,"formats":["html"]}`, wantMessage: "formats must be one of markdown, links, rawHtml"},
		{name: "batch screenshot format", tool: toolBatch, arguments: `{` + batchURL + `,"formats":["screenshot"]}`, wantMessage: "formats must be one of markdown, links, rawHtml"},
		{name: "batch unknown render", tool: toolBatch, arguments: `{` + batchURL + `,"render":"fast"}`, wantMessage: "render must be one of auto, http, browser"},
		{name: "batch timeout below", tool: toolBatch, arguments: `{` + batchURL + `,"timeoutMs":999}`, wantMessage: "timeoutMs must be between 1000 and 120000"},
		{name: "batch timeout above", tool: toolBatch, arguments: `{` + batchURL + `,"timeoutMs":120001}`, wantMessage: "timeoutMs must be between 1000 and 120000"},
		{name: "batch timeout bounds", tool: toolBatch, arguments: `{` + batchURL + `,"timeoutMs":1000}`},
		{name: "batch maxCharsPerPage below", tool: toolBatch, arguments: `{` + batchURL + `,"maxCharsPerPage":499}`, wantMessage: "maxCharsPerPage must be between 500 and 100000"},
		{name: "batch maxCharsPerPage above", tool: toolBatch, arguments: `{` + batchURL + `,"maxCharsPerPage":100001}`, wantMessage: "maxCharsPerPage must be between 500 and 100000"},
		{name: "batch maxCharsPerPage bounds", tool: toolBatch, arguments: `{` + batchURL + `,"maxCharsPerPage":100000}`},
		{name: "batch spillToFiles wrong type", tool: toolBatch, arguments: `{` + batchURL + `,"spillToFiles":"yes"}`, wantMessage: "field spillToFiles has the wrong JSON type"},

		// map
		{name: "map no arguments", tool: toolMap, arguments: "", wantMessage: "url is required"},
		{name: "map empty object", tool: toolMap, arguments: `{}`, wantMessage: "url is required"},
		{name: "map limit zero", tool: toolMap, arguments: `{` + mapURL + `,"limit":0}`, wantMessage: "limit must be between 1 and 1000"},
		{name: "map limit above", tool: toolMap, arguments: `{` + mapURL + `,"limit":1001}`, wantMessage: "limit must be between 1 and 1000"},
		{name: "map limit bounds", tool: toolMap, arguments: `{` + mapURL + `,"limit":1000}`},
		{name: "map timeout below", tool: toolMap, arguments: `{` + mapURL + `,"timeoutMs":999}`, wantMessage: "timeoutMs must be between 1000 and 60000"},
		{name: "map timeout above", tool: toolMap, arguments: `{` + mapURL + `,"timeoutMs":60001}`, wantMessage: "timeoutMs must be between 1000 and 60000"},
		{name: "map timeout bounds", tool: toolMap, arguments: `{` + mapURL + `,"timeoutMs":60000}`},
		{name: "map unknown field", tool: toolMap, arguments: `{` + mapURL + `,"extra":1}`, wantMessage: "unknown field extra"},
		{name: "map wrong type", tool: toolMap, arguments: `{` + mapURL + `,"includeSubdomains":"yes"}`, wantMessage: "field includeSubdomains has the wrong JSON type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc := okService()
			session := connect(t, NewServer(svc, "test"))
			result := callTool(t, session, tt.tool, tt.arguments)
			if tt.wantMessage == "" {
				if result.IsError {
					t.Fatalf("IsError = true, want success; text %s", textOf(t, result))
				}
				if svc.calls() != 1 {
					t.Errorf("service calls = %d, want 1", svc.calls())
				}
				return
			}
			if !result.IsError {
				t.Fatalf("IsError = false, want INVALID_REQUEST %q", tt.wantMessage)
			}
			text := textOf(t, result)
			if !strings.Contains(text, `"code":"INVALID_REQUEST"`) || !strings.Contains(text, tt.wantMessage) {
				t.Errorf("failure text = %s, want INVALID_REQUEST containing %q", text, tt.wantMessage)
			}
			if svc.calls() != 0 {
				t.Errorf("service calls = %d, want 0 for a rejected call", svc.calls())
			}
		})
	}
}

// TestArgumentErrorsNeverEchoValues checks that an argument error names the field and never echoes a value, a Go type name
// or a field name that is not made of the allowed characters.
func TestArgumentErrorsNeverEchoValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		tool      string
		arguments string
		want      string
	}{
		{
			name:      "wrong type names only the field",
			tool:      toolScrape,
			arguments: `{"url":"https://example.test/","timeoutMs":"<script>secret</script>"}`,
			want:      "field timeoutMs has the wrong JSON type",
		},
		{
			name:      "unknown field with markup is not echoed",
			tool:      toolScrape,
			arguments: `{"url":"https://example.test/","<script>":1}`,
			want:      "unknown field",
		},
		{
			name:      "top-level array",
			tool:      toolScrape,
			arguments: `["<script>"]`,
			want:      "arguments have the wrong JSON type",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			session := connect(t, NewServer(okService(), "test"))
			result := callTool(t, session, tt.tool, tt.arguments)
			if !result.IsError {
				t.Fatalf("IsError = false, want INVALID_REQUEST %q", tt.want)
			}
			text := textOf(t, result)
			var body map[string]any
			if err := json.Unmarshal([]byte(text), &body); err != nil {
				t.Fatalf("failure text is not JSON: %v", err)
			}
			if body["error"] != tt.want {
				t.Errorf("error = %v, want %q", body["error"], tt.want)
			}
			for _, forbidden := range []string{"<script>", "secret", "string", "int", "bool", "[]", "json:"} {
				if strings.Contains(text, forbidden) {
					t.Errorf("failure text %s contains %q", text, forbidden)
				}
			}
		})
	}
}

// TestDecodeArgsMessages checks the field-only messages of decodeArgs for inputs that the SDK client would not send: text
// that is not JSON, and names that the message must not echo.
func TestDecodeArgsMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		arguments string
		want      string
	}{
		{name: "truncated object", arguments: `{"url":"https://example.test/",`, want: "arguments are not valid JSON"},
		{name: "not JSON at all", arguments: `<script>`, want: "arguments are not valid JSON"},
		{name: "unknown field with markup", arguments: `{"url":"https://example.test/","<script>":1}`, want: "unknown field"},
		{name: "unknown field of 64 bytes", arguments: `{"url":"https://example.test/","` + strings.Repeat("a", 64) + `":1}`, want: "unknown field " + strings.Repeat("a", 64)},
		{name: "unknown field of 65 bytes", arguments: `{"url":"https://example.test/","` + strings.Repeat("a", 65) + `":1}`, want: "unknown field"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var args scrapeArgs
			err := decodeArgs(json.RawMessage(tt.arguments), &args)
			if err == nil {
				t.Fatal("decodeArgs succeeded, want an error")
			}
			if got := err.Error(); !strings.HasSuffix(got, tt.want) {
				t.Errorf("error = %q, want it to end with %q", got, tt.want)
			}
			if strings.Contains(err.Error(), "<script>") || strings.Contains(err.Error(), "json:") {
				t.Errorf("error %q echoes input or a JSON package prefix", err.Error())
			}
		})
	}
}
