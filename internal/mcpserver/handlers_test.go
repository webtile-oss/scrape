package mcpserver

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// TestScrapeDefaults checks that the schema defaults reach the service when the arguments omit them.
func TestScrapeDefaults(t *testing.T) {
	t.Parallel()

	svc := okService()
	session := connect(t, NewServer(svc, "test"))
	result := callTool(t, session, toolScrape, `{"url":"https://example.test/a"}`)
	if result.IsError {
		t.Fatalf("IsError = true, text %s", textOf(t, result))
	}
	rec := svc.recorded()
	if len(rec.scrapes) != 1 {
		t.Fatalf("service received %d scrapes, want 1", len(rec.scrapes))
	}
	want := pipeline.Request{
		URL:                "https://example.test/a",
		Render:             "auto",
		OnlyMainContent:    true,
		TimeoutMs:          30000,
		MaxChars:           100000,
		RemoveBase64Images: true,
		MaxPDFPages:        50,
		Formats:            []string{"markdown"},
	}
	if got := rec.scrapes[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("scrape request = %+v, want %+v", got, want)
	}
}

// TestScrapeRequestMapping checks that explicit arguments, including false and zero values, reach the service unchanged.
func TestScrapeRequestMapping(t *testing.T) {
	t.Parallel()

	svc := okService()
	session := connect(t, NewServer(svc, "test"))
	arguments := `{
		"url": "example.test/page",
		"formats": ["links", "screenshot"],
		"render": "browser",
		"onlyMainContent": false,
		"includeTags": ["article"],
		"excludeTags": ["nav"],
		"waitFor": 500,
		"timeoutMs": 2000,
		"maxChars": 500,
		"removeBase64Images": false,
		"skipTlsVerification": true,
		"mobile": true,
		"headers": {"X-Test": "1"},
		"maxPdfPages": 7
	}`
	if result := callTool(t, session, toolScrape, arguments); result.IsError {
		t.Fatalf("IsError = true, text %s", textOf(t, result))
	}
	want := pipeline.Request{
		URL:                 "example.test/page",
		Render:              "browser",
		OnlyMainContent:     false,
		IncludeTags:         []string{"article"},
		ExcludeTags:         []string{"nav"},
		WaitFor:             500,
		TimeoutMs:           2000,
		MaxChars:            500,
		RemoveBase64Images:  false,
		SkipTLSVerification: true,
		Mobile:              true,
		Headers:             map[string]string{"X-Test": "1"},
		MaxPDFPages:         7,
		Formats:             []string{"links", "screenshot"},
	}
	if got := svc.recorded().scrapes[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("scrape request = %+v, want %+v", got, want)
	}
}

// TestBatchDefaults checks the batch defaults, and that spillToFiles defaults to true for MCP and honours an explicit
// false.
func TestBatchDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		arguments string
		want      service.BatchRequest
	}{
		{
			name:      "schema defaults",
			arguments: `{"urls":["https://a.test/","https://b.test/"]}`,
			want: service.BatchRequest{
				URLs:            []string{"https://a.test/", "https://b.test/"},
				Formats:         []string{"markdown"},
				Render:          "auto",
				OnlyMainContent: true,
				TimeoutMs:       30000,
				MaxCharsPerPage: 12000,
				SpillToFiles:    true,
			},
		},
		{
			name:      "explicit false and values",
			arguments: `{"urls":["https://a.test/"],"formats":["rawHtml","links"],"render":"http","onlyMainContent":false,"timeoutMs":1000,"maxCharsPerPage":500,"spillToFiles":false}`,
			want: service.BatchRequest{
				URLs:            []string{"https://a.test/"},
				Formats:         []string{"rawHtml", "links"},
				Render:          "http",
				OnlyMainContent: false,
				TimeoutMs:       1000,
				MaxCharsPerPage: 500,
				SpillToFiles:    false,
			},
		},
		{
			name:      "empty formats mean markdown",
			arguments: `{"urls":["https://a.test/"],"formats":[]}`,
			want: service.BatchRequest{
				URLs:            []string{"https://a.test/"},
				Formats:         []string{"markdown"},
				Render:          "auto",
				OnlyMainContent: true,
				TimeoutMs:       30000,
				MaxCharsPerPage: 12000,
				SpillToFiles:    true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc := okService()
			session := connect(t, NewServer(svc, "test"))
			if result := callTool(t, session, toolBatch, tt.arguments); result.IsError {
				t.Fatalf("IsError = true, text %s", textOf(t, result))
			}
			rec := svc.recorded()
			if len(rec.batches) != 1 {
				t.Fatalf("service received %d batches, want 1", len(rec.batches))
			}
			if got := rec.batches[0]; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("batch request = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestMapDefaults checks the map defaults and the explicit mapping of every argument.
func TestMapDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		arguments string
		want      mapcrawl.Request
	}{
		{
			name:      "schema defaults",
			arguments: `{"url":"https://example.test/"}`,
			want:      mapcrawl.Request{URL: "https://example.test/", Limit: 100, Timeout: 15 * time.Second},
		},
		{
			name:      "explicit values",
			arguments: `{"url":"https://example.test/","search":"docs","includeSubdomains":true,"limit":1,"timeoutMs":1000}`,
			want: mapcrawl.Request{
				URL:               "https://example.test/",
				Search:            "docs",
				IncludeSubdomains: true,
				Limit:             1,
				Timeout:           time.Second,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc := okService()
			session := connect(t, NewServer(svc, "test"))
			if result := callTool(t, session, toolMap, tt.arguments); result.IsError {
				t.Fatalf("IsError = true, text %s", textOf(t, result))
			}
			rec := svc.recorded()
			if len(rec.maps) != 1 {
				t.Fatalf("service received %d maps, want 1", len(rec.maps))
			}
			if got := rec.maps[0]; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("map request = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestToolDeadlineIsTimeoutPlusGrace checks that each tool context expires timeoutMs plus 10 seconds after the call.
func TestToolDeadlineIsTimeoutPlusGrace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		tool      string
		arguments string
		wantAfter time.Duration
	}{
		{name: "scrape", tool: toolScrape, arguments: `{"url":"https://a.test/","timeoutMs":2000}`, wantAfter: 12 * time.Second},
		{name: "batch", tool: toolBatch, arguments: `{"urls":["https://a.test/"],"timeoutMs":3000}`, wantAfter: 13 * time.Second},
		{name: "map default", tool: toolMap, arguments: `{"url":"https://a.test/"}`, wantAfter: 25 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc := okService()
			session := connect(t, NewServer(svc, "test"))
			before := time.Now()
			if result := callTool(t, session, tt.tool, tt.arguments); result.IsError {
				t.Fatalf("IsError = true, text %s", textOf(t, result))
			}
			deadlines := svc.recorded().deadlines
			if len(deadlines) != 1 {
				t.Fatalf("service saw %d contexts, want 1", len(deadlines))
			}
			got := deadlines[0].Sub(before)
			if got < tt.wantAfter || got > tt.wantAfter+5*time.Second {
				t.Errorf("deadline after %v, want %v plus a call margin", got, tt.wantAfter)
			}
		})
	}
}

// TestScrapeEnvelope checks the success envelope: when non-empty markdown is requested, Content[0] holds minified JSON
// metadata + other requested formats and Content[1] holds raw unescaped Markdown; when markdown is omitted, only one
// minified JSON text item is returned.
func TestScrapeEnvelope(t *testing.T) {
	t.Parallel()

	sample := sampleScrapeResult()
	tests := []struct {
		name         string
		arguments    string
		wantKeys     []string
		wantMarkdown bool
	}{
		{
			name:         "default is markdown",
			arguments:    `{"url":"https://example.test/"}`,
			wantKeys:     []string{"success", "metadata"},
			wantMarkdown: true,
		},
		{
			name:         "every format",
			arguments:    `{"url":"https://example.test/","formats":["markdown","html","rawHtml","links","images","screenshot"]}`,
			wantKeys:     []string{"success", "html", "rawHtml", "links", "images", "screenshot", "metadata"},
			wantMarkdown: true,
		},
		{
			name:      "links only",
			arguments: `{"url":"https://example.test/","formats":["links"]}`,
			wantKeys:  []string{"success", "links", "metadata"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			session := connect(t, NewServer(okService(), "test"))
			result := callTool(t, session, toolScrape, tt.arguments)
			if result.IsError {
				t.Fatalf("IsError = true, text %v", textsOf(t, result))
			}
			blocks := textsOf(t, result)
			wantBlocks := 1
			if tt.wantMarkdown {
				wantBlocks = 2
			}
			if len(blocks) != wantBlocks {
				t.Fatalf("len(Content) = %d, want %d", len(blocks), wantBlocks)
			}
			text := blocks[0]
			requireMinified(t, text)
			var body map[string]any
			if err := json.Unmarshal([]byte(text), &body); err != nil {
				t.Fatalf("text is not JSON: %v", err)
			}
			if got := sortedKeys(body); !sameStrings(got, sortedStrings(tt.wantKeys)) {
				t.Errorf("top-level keys = %v, want %v", got, sortedStrings(tt.wantKeys))
			}
			if body["success"] != true {
				t.Errorf("success = %v, want true", body["success"])
			}
			if tt.wantMarkdown && blocks[1] != sample.Markdown {
				t.Errorf("markdown block = %q, want %q", blocks[1], sample.Markdown)
			}
			if v, ok := body["links"]; ok && !reflect.DeepEqual(v, []any{"https://example.test/a", "https://example.test/b"}) {
				t.Errorf("links = %v, want the two sample links", v)
			}
			wantMetadata := metadataJSONValue(t, sample.Metadata)
			if !reflect.DeepEqual(body["metadata"], wantMetadata) {
				t.Errorf("metadata = %v, want %v", body["metadata"], wantMetadata)
			}
		})
	}
}

// TestScrapeScreenshotAndRequestedEmptyFields checks the screenshot data URI and that requested fields keep their
// shape even when the page has none: an empty list is [] and an empty string is present.
func TestScrapeScreenshotAndRequestedEmptyFields(t *testing.T) {
	t.Parallel()

	svc := okService()
	svc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) {
		return &pipeline.Result{Screenshot: "data:image/png;base64,iVBORw0KGgo="}, nil
	}
	session := connect(t, NewServer(svc, "test"))
	result := callTool(t, session, toolScrape, `{"url":"https://example.test/","formats":["screenshot","links","images","html"]}`)
	if result.IsError {
		t.Fatalf("IsError = true, text %s", textOf(t, result))
	}
	text := textOf(t, result)
	requireMinified(t, text)
	want := `{"success":true,"screenshot":"data:image/png;base64,iVBORw0KGgo=","links":[],"images":[],"html":"","metadata":{"title":"","description":"","language":"","sourceURL":"","url":"","statusCode":0,"httpError":false,"contentType":"","engine":"","escalated":false,"escalatedReason":"","blocked":false,"blockReason":"","mainContentFallback":false,"mainContentRatio":0,"truncated":false,"originalChars":0,"thinContent":false,"elapsedMs":0,"warning":""}}`
	var got, wantValue any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("text is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	if !reflect.DeepEqual(got, wantValue) {
		t.Errorf("text = %s\nwant %s", text, want)
	}
}

// TestScrapeEnvelopeFieldOrder checks that success and metadata appear before other format fields in Content[0]
// and that raw multiline Markdown follows in Content[1] without JSON escaping.
func TestScrapeEnvelopeFieldOrder(t *testing.T) {
	t.Parallel()

	session := connect(t, NewServer(okService(), "test"))
	result := callTool(t, session, toolScrape, `{"url":"https://example.test/","formats":["markdown","html","rawHtml","links","images","screenshot"]}`)
	if result.IsError {
		t.Fatalf("IsError = true, text %v", textsOf(t, result))
	}
	blocks := textsOf(t, result)
	if len(blocks) != 2 {
		t.Fatalf("len(Content) = %d, want 2", len(blocks))
	}
	text := blocks[0]
	requireMinified(t, text)
	wantOrder := []string{`"success":true`, `"metadata":{`, `"html":`, `"rawHtml":`, `"links":`, `"images":`, `"screenshot":`}
	prev := -1
	for _, token := range wantOrder {
		idx := strings.Index(text, token)
		if idx < 0 {
			t.Fatalf("token %s missing from envelope: %s", token, text)
		}
		if idx <= prev {
			t.Fatalf("token %s at %d does not follow previous token at %d in envelope: %s", token, idx, prev, text)
		}
		prev = idx
	}
	if blocks[1] != sampleScrapeResult().Markdown {
		t.Fatalf("Content[1] = %q, want %q", blocks[1], sampleScrapeResult().Markdown)
	}
}

// TestBatchEnvelope checks that the batch text is exactly the minified service batch result.
func TestBatchEnvelope(t *testing.T) {
	t.Parallel()

	batch := &service.BatchResult{
		Summary: service.BatchSummary{Total: 2, Succeeded: 1, Failed: 1, HTTPEngine: 1, ElapsedMs: 5},
		Results: []service.BatchItem{
			{URL: "https://a.test/", Success: true, Markdown: "# a <b> & c", Metadata: &pipeline.Metadata{Engine: "http"}},
			{URL: "https://b.test/", ErrorCode: "UPSTREAM_TIMEOUT", Error: "timed out"},
		},
	}
	svc := okService()
	svc.batchFn = func(context.Context, service.BatchRequest) (*service.BatchResult, error) {
		return batch, nil
	}
	session := connect(t, NewServer(svc, "test"))
	result := callTool(t, session, toolBatch, `{"urls":["https://a.test/","https://b.test/"]}`)
	if result.IsError {
		t.Fatalf("IsError = true, text %s", textOf(t, result))
	}
	text := textOf(t, result)
	requireMinified(t, text)
	want := marshalUnescaped(t, batch)
	if text != want {
		t.Errorf("text = %s\nwant %s", text, want)
	}
}

// TestToolTextKeepsMarkupUnescaped checks that markup characters in tool results are sent as they are, not as \u
// escapes, for a successful envelope and for a failure envelope.
func TestToolTextKeepsMarkupUnescaped(t *testing.T) {
	t.Parallel()

	const markdown = "<h1>Title</h1> & <script>x</script> > done\n\nSecond line with \"quotes\""
	t.Run("success", func(t *testing.T) {
		t.Parallel()

		svc := okService()
		svc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) {
			return &pipeline.Result{Markdown: markdown}, nil
		}
		session := connect(t, NewServer(svc, "test"))
		result := callTool(t, session, toolScrape, `{"url":"https://example.test/"}`)
		if result.IsError {
			t.Fatalf("IsError = true, text %v", textsOf(t, result))
		}
		blocks := textsOf(t, result)
		if len(blocks) != 2 {
			t.Fatalf("len(Content) = %d, want 2", len(blocks))
		}
		requireMinified(t, blocks[0])
		if blocks[1] != markdown {
			t.Errorf("markdown block = %q, want raw unescaped %q", blocks[1], markdown)
		}
	})
	t.Run("failure", func(t *testing.T) {
		t.Parallel()

		message := "field <name> & value > limit"
		session := connect(t, NewServer(failingService(rcerr.New(rcerr.CodeInvalidRequest, message)), "test"))
		result := callTool(t, session, toolScrape, `{"url":"https://example.test/"}`)
		if !result.IsError {
			t.Fatalf("IsError = false, text %s", textOf(t, result))
		}
		text := textOf(t, result)
		requireMinified(t, text)
		if !strings.Contains(text, `"error":"`+message+`"`) {
			t.Errorf("text %s does not carry the error message unescaped", text)
		}
	})
}

// TestMapEnvelope checks the map envelope keys and values, and that empty link and source lists are [] rather than null.
func TestMapEnvelope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		result *mapcrawl.Result
		want   map[string]any
	}{
		{
			name:   "links found",
			result: &mapcrawl.Result{Links: []string{"https://a.test/1", "https://a.test/2"}, Sources: []string{"sitemap", "page"}},
			want: map[string]any{
				"success": true,
				"links":   []any{"https://a.test/1", "https://a.test/2"},
				"sources": []any{"sitemap", "page"},
			},
		},
		{
			name:   "nothing found",
			result: &mapcrawl.Result{},
			want: map[string]any{
				"success": true,
				"links":   []any{},
				"sources": []any{},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc := okService()
			svc.mapFn = func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) {
				return tt.result, nil
			}
			session := connect(t, NewServer(svc, "test"))
			result := callTool(t, session, toolMap, `{"url":"https://a.test/"}`)
			if result.IsError {
				t.Fatalf("IsError = true, text %s", textOf(t, result))
			}
			text := textOf(t, result)
			requireMinified(t, text)
			var body map[string]any
			if err := json.Unmarshal([]byte(text), &body); err != nil {
				t.Fatalf("text is not JSON: %v", err)
			}
			elapsed, ok := body["elapsedMs"].(float64)
			if !ok || elapsed < 0 {
				t.Errorf("elapsedMs = %v, want a non-negative number", body["elapsedMs"])
			}
			delete(body, "elapsedMs")
			if !reflect.DeepEqual(body, tt.want) {
				t.Errorf("body = %v, want %v", body, tt.want)
			}
		})
	}
}

// TestScrapeEmptyFormatsReturnsMarkdown checks that an explicit empty formats list answers with the markdown block,
// and that an empty markdown body stays explicit ("markdown":"") in the JSON envelope.
func TestScrapeEmptyFormatsReturnsMarkdown(t *testing.T) {
	t.Parallel()

	session := connect(t, NewServer(okService(), "test"))
	result := callTool(t, session, toolScrape, `{"url":"https://example.test/","formats":[]}`)
	if result.IsError {
		t.Fatalf("IsError = true, text %v", textsOf(t, result))
	}
	blocks := textsOf(t, result)
	if len(blocks) != 2 {
		t.Fatalf("len(Content) = %d, want 2", len(blocks))
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(blocks[0]), &body); err != nil {
		t.Fatalf("Content[0] is not JSON: %v", err)
	}
	if blocks[1] != sampleScrapeResult().Markdown {
		t.Errorf("markdown block = %q, want %q", blocks[1], sampleScrapeResult().Markdown)
	}

	emptySvc := okService()
	emptySvc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) {
		return &pipeline.Result{Markdown: ""}, nil
	}
	emptySession := connect(t, NewServer(emptySvc, "test"))
	emptyRes := callTool(t, emptySession, toolScrape, `{"url":"https://example.test/"}`)
	if emptyRes.IsError {
		t.Fatalf("empty scrape IsError = true")
	}
	var emptyBody map[string]any
	if err := json.Unmarshal([]byte(textOf(t, emptyRes)), &emptyBody); err != nil {
		t.Fatalf("empty text is not JSON: %v", err)
	}
	if md, ok := emptyBody["markdown"].(string); !ok || md != "" {
		t.Errorf("empty markdown = %#v, want explicit empty string", emptyBody["markdown"])
	}
}
