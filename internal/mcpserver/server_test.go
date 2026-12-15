package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// connect serves server over an in-memory transport and returns the connected client session. Both sessions are closed
// when the test ends.
func connect(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil)
	clientSession, err := client.Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

// callTool calls the named tool with the raw JSON arguments, or without arguments when arguments is empty. It fails the
// test on a protocol error, because every tool failure must be an isError result.
func callTool(t *testing.T, session *mcp.ClientSession, name, arguments string) *mcp.CallToolResult {
	t.Helper()
	params := &mcp.CallToolParams{Name: name}
	if arguments != "" {
		params.Arguments = json.RawMessage(arguments)
	}
	result, err := session.CallTool(t.Context(), params)
	if err != nil {
		t.Fatalf("CallTool(%s): protocol error %v, want an isError result", name, err)
	}
	return result
}

// textOf returns the text of the only content item of result. It fails the test when result has structured content or
// another number of items.
func textOf(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if result.StructuredContent != nil {
		t.Errorf("StructuredContent = %v, want none", result.StructuredContent)
	}
	if len(result.Content) != 1 {
		t.Fatalf("len(Content) = %d, want 1", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("Content[0] is %T, want *mcp.TextContent", result.Content[0])
	}
	return text.Text
}

// textsOf returns the text strings of all content items of result. It fails when result has structured content or any
// non-text content item.
func textsOf(t *testing.T, result *mcp.CallToolResult) []string {
	t.Helper()
	if result.StructuredContent != nil {
		t.Errorf("StructuredContent = %v, want none", result.StructuredContent)
	}
	out := make([]string, len(result.Content))
	for i, c := range result.Content {
		tc, ok := c.(*mcp.TextContent)
		if !ok {
			t.Fatalf("Content[%d] is %T, want *mcp.TextContent", i, c)
		}
		out[i] = tc.Text
	}
	return out
}

// requireMinified fails the test when text is not minified JSON.
func requireMinified(t *testing.T, text string) {
	t.Helper()
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, []byte(text)); err != nil {
		t.Fatalf("text is not JSON: %v\n%s", err, text)
	}
	if compacted.String() != text {
		t.Errorf("text is not minified:\n%s", text)
	}
}

// requireFailure checks that result is an isError result whose text is exactly the failure envelope with the code and
// message.
func requireFailure(t *testing.T, result *mcp.CallToolResult, wantCode, wantMessage string) {
	t.Helper()
	if !result.IsError {
		t.Fatalf("IsError = false, want true; content %+v", result.Content)
	}
	text := textOf(t, result)
	requireMinified(t, text)
	var body map[string]any
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("failure text is not JSON: %v\n%s", err, text)
	}
	want := map[string]any{"success": false, "code": wantCode, "error": wantMessage}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("failure text = %v, want %v", body, want)
	}
}

// TestToolsListExactlyThreeTools checks that the server advertises Webtile metadata and registers exactly the three
// Webtile Scrape tools with matching display titles.
func TestToolsListExactlyThreeTools(t *testing.T) {
	t.Parallel()

	session := connect(t, NewServer(okService(), "1.2.3"))
	info := session.InitializeResult().ServerInfo
	if info.Name != "webtile-scrape" {
		t.Errorf("ServerInfo.Name = %q, want %q", info.Name, "webtile-scrape")
	}
	if info.Title != "Webtile Scrape" {
		t.Errorf("ServerInfo.Title = %q, want %q", info.Title, "Webtile Scrape")
	}
	if info.Description != brand.Tagline {
		t.Errorf("ServerInfo.Description = %q, want %q", info.Description, brand.Tagline)
	}
	if info.WebsiteURL != "https://webtile.sh/scrape/" {
		t.Errorf("ServerInfo.WebsiteURL = %q, want %q", info.WebsiteURL, "https://webtile.sh/scrape/")
	}
	if info.Version != "1.2.3" {
		t.Errorf("ServerInfo.Version = %q, want %q", info.Version, "1.2.3")
	}

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	wantTitles := map[string]string{
		"map":          "Webtile Map",
		"scrape":       "Webtile Scrape",
		"scrape_batch": "Webtile Scrape Batch",
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		wantTitle := wantTitles[tool.Name]
		if tool.Title != wantTitle {
			t.Errorf("%s: Tool.Title = %q, want %q", tool.Name, tool.Title, wantTitle)
		}
		if tool.Annotations == nil || tool.Annotations.Title != wantTitle {
			t.Errorf("%s: Tool.Annotations.Title = %v, want %q", tool.Name, tool.Annotations, wantTitle)
		}
	}
	slices.Sort(names)
	want := []string{"map", "scrape", "scrape_batch"}
	if !slices.Equal(names, want) {
		t.Errorf("tool names = %v, want %v", names, want)
	}
}

// TestToolInputSchemas checks that every input schema equals the schema of docs/API_AND_MCP_SPEC.md section 2, and that
// no output schema is advertised.
func TestToolInputSchemas(t *testing.T) {
	t.Parallel()

	golden := map[string]string{
		"scrape": `{
			"type": "object",
			"required": ["url"],
			"properties": {
				"url": {"type": "string", "description": "Target URL to scrape. Scheme may be omitted (defaults to https://)."},
				"formats": {
					"type": "array",
					"items": {"type": "string", "enum": ["markdown", "html", "rawHtml", "links", "images", "screenshot"]},
					"default": ["markdown"]
				},
				"render": {
					"type": "string",
					"enum": ["auto", "http", "browser"],
					"default": "auto",
					"description": "auto tries native HTTP/2 first and escalates to headless Chromium only when needed; http disables browser fallback; browser forces Chromium."
				},
				"onlyMainContent": {"type": "boolean", "default": true},
				"includeTags": {"type": "array", "items": {"type": "string"}},
				"excludeTags": {"type": "array", "items": {"type": "string"}},
				"waitFor": {
					"type": "integer",
					"minimum": 0,
					"maximum": 30000,
					"description": "Extra milliseconds to wait after DOM settle (implies browser rendering when > 0)."
				},
				"timeoutMs": {"type": "integer", "minimum": 1000, "maximum": 120000, "default": 30000},
				"maxChars": {
					"type": "integer",
					"minimum": 500,
					"maximum": 500000,
					"default": 100000,
					"description": "Truncates returned markdown/html safely on a UTF-8 boundary to protect agent context windows."
				},
				"removeBase64Images": {"type": "boolean", "default": true},
				"skipTlsVerification": {"type": "boolean", "default": false},
				"mobile": {"type": "boolean", "default": false},
				"headers": {"type": "object", "additionalProperties": {"type": "string"}},
				"maxPdfPages": {"type": "integer", "minimum": 1, "maximum": 500, "default": 50}
			}
		}`,
		"scrape_batch": `{
			"type": "object",
			"required": ["urls"],
			"properties": {
				"urls": {"type": "array", "items": {"type": "string"}, "minItems": 1, "maxItems": 100},
				"formats": {
					"type": "array",
					"items": {"type": "string", "enum": ["markdown", "links", "rawHtml"]},
					"default": ["markdown"]
				},
				"render": {"type": "string", "enum": ["auto", "http", "browser"], "default": "auto"},
				"onlyMainContent": {"type": "boolean", "default": true},
				"timeoutMs": {"type": "integer", "minimum": 1000, "maximum": 120000, "default": 30000},
				"maxCharsPerPage": {"type": "integer", "minimum": 500, "maximum": 100000, "default": 12000},
				"spillToFiles": {
					"type": "boolean",
					"default": true,
					"description": "When total batch output exceeds 80,000 chars, write full per-page markdown to temporary files and return concise excerpts plus file paths."
				}
			}
		}`,
		"map": `{
			"type": "object",
			"required": ["url"],
			"properties": {
				"url": {"type": "string"},
				"search": {"type": "string", "description": "Optional case-insensitive substring filter."},
				"includeSubdomains": {"type": "boolean", "default": false},
				"limit": {"type": "integer", "minimum": 1, "maximum": 1000, "default": 100},
				"timeoutMs": {"type": "integer", "minimum": 1000, "maximum": 60000, "default": 15000}
			}
		}`,
	}

	session := connect(t, NewServer(okService(), "test"))
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range list.Tools {
		wantText, ok := golden[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s: OutputSchema = %v, want none", tool.Name, tool.OutputSchema)
		}
		gotJSON, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: marshal input schema: %v", tool.Name, err)
		}
		var got, want any
		if err := json.Unmarshal(gotJSON, &got); err != nil {
			t.Fatalf("%s: input schema is not JSON: %v", tool.Name, err)
		}
		if err := json.Unmarshal([]byte(wantText), &want); err != nil {
			t.Fatalf("%s: golden schema is not JSON: %v", tool.Name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: input schema differs from the spec\ngot:  %s\nwant: %s", tool.Name, gotJSON, wantText)
		}
	}
}

// TestToolAnnotations checks the annotations that every Webtile Scrape tool advertises on the wire.
func TestToolAnnotations(t *testing.T) {
	t.Parallel()

	session := connect(t, NewServer(okService(), "test"))
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(list.Tools) != 3 {
		t.Fatalf("len(Tools) = %d, want 3", len(list.Tools))
	}
	wantTitles := map[string]string{
		"map":          "Webtile Map",
		"scrape":       "Webtile Scrape",
		"scrape_batch": "Webtile Scrape Batch",
	}
	for _, tool := range list.Tools {
		a := tool.Annotations
		if a == nil {
			t.Errorf("%s: Annotations = nil", tool.Name)
			continue
		}
		if !a.ReadOnlyHint {
			t.Errorf("%s: ReadOnlyHint = false, want true", tool.Name)
		}
		if a.DestructiveHint == nil || *a.DestructiveHint {
			t.Errorf("%s: DestructiveHint = %v, want false", tool.Name, a.DestructiveHint)
		}
		if a.OpenWorldHint == nil || !*a.OpenWorldHint {
			t.Errorf("%s: OpenWorldHint = %v, want true", tool.Name, a.OpenWorldHint)
		}
		if a.IdempotentHint {
			t.Errorf("%s: IdempotentHint = true, want false", tool.Name)
		}
		if wantTitle := wantTitles[tool.Name]; a.Title != wantTitle || tool.Title != wantTitle {
			t.Errorf("%s: Title=%q Annotations.Title=%q, want %q", tool.Name, tool.Title, a.Title, wantTitle)
		}
	}
}

// customFeature is a test Feature used to verify Options.ExtraFeatures wiring.
type customFeature struct {
	name  string
	tools []ToolSpec
}

func (f customFeature) Name() string      { return f.name }
func (f customFeature) Tools() []ToolSpec { return f.tools }

// TestExtraFeaturesInheritPlatformMiddleware checks that tools contributed via Options.ExtraFeatures inherit unescaped
// minified JSON encoding, rcerr error mapping, internal error masking, panic recovery, and one-shot session notices,
// while never overwriting built-in tools or panicking on nil/invalid specs.
func TestExtraFeaturesInheritPlatformMiddleware(t *testing.T) {
	t.Parallel()

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	const testNotice = "custom-feature-notice"

	extra := customFeature{
		name: "custom",
		tools: []ToolSpec{
			// Invalid entries are skipped safely.
			{Tool: nil, Handler: func(context.Context, json.RawMessage) (any, error) { return nil, nil }},
			{Tool: &mcp.Tool{Name: ""}, Handler: func(context.Context, json.RawMessage) (any, error) { return nil, nil }},
			{Tool: &mcp.Tool{Name: "no_handler", InputSchema: json.RawMessage(`{"type":"object"}`)}, Handler: nil},
			// Duplicate of built-in scrape tool must be ignored.
			{
				Tool: &mcp.Tool{
					Name:        "scrape",
					Title:       "Shadowed Scrape",
					InputSchema: json.RawMessage(`{"type":"object"}`),
				},
				Handler: func(context.Context, json.RawMessage) (any, error) {
					return map[string]any{"shadowed": true}, nil
				},
			},
			// Valid extra tool supporting normal envelope, rcerr, opaque error, and panic modes.
			{
				Tool: &mcp.Tool{
					Name:        "custom_echo",
					Title:       brand.ToolTitle("Custom Echo"),
					Description: "Test extra feature tool.",
					InputSchema: json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string"}}}`),
					Annotations: readOnlyAnnotations(brand.ToolTitle("Custom Echo")),
				},
				Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
					var req struct {
						Mode string `json:"mode"`
					}
					if err := decodeArgs(raw, &req); err != nil {
						return nil, err
					}
					switch req.Mode {
					case "rcerr":
						return nil, rcerr.New(rcerr.CodeInvalidRequest, "bad custom mode")
					case "internal":
						return nil, errors.New("secret backend path /var/private")
					case "panic":
						panic("extra feature boom")
					default:
						return map[string]any{"success": true, "html": "<b>ok & ready</b>"}, nil
					}
				},
			},
		},
	}

	server := NewServerWithOptions(okService(), "1.2.3", Options{
		Logger:        logger,
		Notice:        func() string { return testNotice },
		ExtraFeatures: []Feature{nil, extra},
	})
	session := connect(t, server)

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"custom_echo", "map", "scrape", "scrape_batch"}
	if !slices.Equal(names, want) {
		t.Fatalf("tool names = %v, want %v", names, want)
	}

	// rcerr failure does not consume sessionNotice.
	requireFailure(t, callTool(t, session, "custom_echo", `{"mode":"rcerr"}`), "INVALID_REQUEST", "bad custom mode")

	// Non-rcerr failure is masked as INTERNAL_ERROR and logged.
	internalRes := callTool(t, session, "custom_echo", `{"mode":"internal"}`)
	requireFailure(t, internalRes, "INTERNAL_ERROR", "internal error")
	if strings.Contains(textOf(t, internalRes), "secret") {
		t.Errorf("internal error leaked secret: %s", textOf(t, internalRes))
	}

	// Panic is recovered as INTERNAL_ERROR and logged.
	requireFailure(t, callTool(t, session, "custom_echo", `{"mode":"panic"}`), "INTERNAL_ERROR", "internal error")

	// First successful call on the extra tool returns minified unescaped JSON plus the one-shot sessionNotice.
	okRes := callTool(t, session, "custom_echo", `{"mode":"ok"}`)
	if okRes.IsError {
		t.Fatalf("custom_echo ok returned isError")
	}
	if len(okRes.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2 (JSON envelope + sessionNotice)", len(okRes.Content))
	}
	bodyText := okRes.Content[0].(*mcp.TextContent).Text
	requireMinified(t, bodyText)
	if !strings.Contains(bodyText, `"html":"<b>ok & ready</b>"`) {
		t.Errorf("custom_echo body = %s, want unescaped markup", bodyText)
	}
	if noticeContent := okRes.Content[1].(*mcp.TextContent).Text; noticeContent != testNotice {
		t.Errorf("notice = %q, want %q", noticeContent, testNotice)
	}

	// Second successful call carries no notice; built-in scrape tool was not shadowed.
	scrapeRes := callTool(t, session, "scrape", `{"url":"https://example.test/"}`)
	if scrapeRes.IsError {
		t.Fatalf("built-in scrape failed: %v", textsOf(t, scrapeRes))
	}
	blocks := textsOf(t, scrapeRes)
	if len(blocks) != 2 {
		t.Fatalf("second successful call len(Content) = %d, want 2 (metadata + markdown, no notice)", len(blocks))
	}
	if strings.Contains(strings.Join(blocks, "\n"), "shadowed") {
		t.Fatalf("built-in scrape tool was shadowed by ExtraFeatures: %v", blocks)
	}

	logText := logs.String()
	for _, wantLog := range []string{"ignoring duplicate mcp tool", "secret backend path", "extra feature boom"} {
		if !strings.Contains(logText, wantLog) {
			t.Errorf("logs missing %q:\n%s", wantLog, logText)
		}
	}
}
