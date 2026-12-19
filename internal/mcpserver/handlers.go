package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// Defaults of the tool arguments, as in docs/API_AND_MCP_SPEC.md section 2.
const (
	defaultTimeoutMs            = 30000
	defaultScrapeMaxChars       = 100000
	defaultMaxPDFPages          = 50
	defaultBatchMaxCharsPerPage = 12000
	defaultMapLimit             = 100
	defaultMapTimeoutMs         = 15000
	// toolDeadlineGrace is added to timeoutMs to form the deadline of a tool call.
	toolDeadlineGrace = 10 * time.Second
	// internalMessage is the only message an unexpected failure shows to the client.
	internalMessage = "internal error"
	// maxNameBytes is the longest JSON field name that an argument error echoes. Longer or unusual names are not echoed.
	maxNameBytes = 64
)

// fieldNamePattern matches the JSON field names that an argument error may echo: letters, digits, underscore, dot and
// hyphen only.
var fieldNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// Allowed enum values of the tool arguments.
var (
	scrapeFormats = []string{
		pipeline.FormatMarkdown, pipeline.FormatHTML, pipeline.FormatRawHTML,
		pipeline.FormatLinks, pipeline.FormatImages, pipeline.FormatScreenshot,
	}
	batchFormats = []string{pipeline.FormatMarkdown, pipeline.FormatLinks, pipeline.FormatRawHTML}
	renderModes  = []string{pipeline.RenderAuto, pipeline.RenderHTTP, pipeline.RenderBrowser}
)

// scrapeArgs are the arguments of scrape. newScrapeArgs prefills the schema defaults, so an absent argument
// keeps its default and an explicit false or zero is honoured.
type scrapeArgs struct {
	URL                 string            `json:"url"`
	Formats             []string          `json:"formats"`
	Render              string            `json:"render"`
	OnlyMainContent     bool              `json:"onlyMainContent"`
	IncludeTags         []string          `json:"includeTags"`
	ExcludeTags         []string          `json:"excludeTags"`
	WaitFor             int               `json:"waitFor"`
	TimeoutMs           int               `json:"timeoutMs"`
	MaxChars            int               `json:"maxChars"`
	RemoveBase64Images  bool              `json:"removeBase64Images"`
	SkipTLSVerification bool              `json:"skipTlsVerification"`
	Mobile              bool              `json:"mobile"`
	Headers             map[string]string `json:"headers"`
	MaxPDFPages         int               `json:"maxPdfPages"`
}

// newScrapeArgs returns the scrape arguments holding the schema defaults.
func newScrapeArgs() scrapeArgs {
	return scrapeArgs{
		Formats:            []string{pipeline.FormatMarkdown},
		Render:             pipeline.RenderAuto,
		OnlyMainContent:    true,
		TimeoutMs:          defaultTimeoutMs,
		MaxChars:           defaultScrapeMaxChars,
		RemoveBase64Images: true,
		MaxPDFPages:        defaultMaxPDFPages,
	}
}

// batchArgs are the arguments of scrape_batch. newBatchArgs prefills the schema defaults.
type batchArgs struct {
	URLs            []string `json:"urls"`
	Formats         []string `json:"formats"`
	Render          string   `json:"render"`
	OnlyMainContent bool     `json:"onlyMainContent"`
	TimeoutMs       int      `json:"timeoutMs"`
	MaxCharsPerPage int      `json:"maxCharsPerPage"`
	SpillToFiles    bool     `json:"spillToFiles"`
}

// newBatchArgs returns the batch arguments holding the schema defaults. spillToFiles defaults to true for MCP.
func newBatchArgs() batchArgs {
	return batchArgs{
		Formats:         []string{pipeline.FormatMarkdown},
		Render:          pipeline.RenderAuto,
		OnlyMainContent: true,
		TimeoutMs:       defaultTimeoutMs,
		MaxCharsPerPage: defaultBatchMaxCharsPerPage,
		SpillToFiles:    true,
	}
}

// mapArgs are the arguments of map. newMapArgs prefills the schema defaults.
type mapArgs struct {
	URL               string `json:"url"`
	Search            string `json:"search"`
	IncludeSubdomains bool   `json:"includeSubdomains"`
	Limit             int    `json:"limit"`
	TimeoutMs         int    `json:"timeoutMs"`
}

// newMapArgs returns the map arguments holding the schema defaults.
func newMapArgs() mapArgs {
	return mapArgs{Limit: defaultMapLimit, TimeoutMs: defaultMapTimeoutMs}
}

// scrapeResultEnvelope is the ordered JSON output of scrape: success and metadata serialize first so agents see
// statusCode, thinContent, blocked, and warning before large content fields. Pointer fields with omitempty distinguish
// an unrequested format (nil, omitted) from a requested format whose value is empty (non-nil, serialized as "" or []).
type scrapeResultEnvelope struct {
	Success    bool              `json:"success"`
	Metadata   pipeline.Metadata `json:"metadata"`
	Markdown   *string           `json:"markdown,omitempty"`
	HTML       *string           `json:"html,omitempty"`
	RawHTML    *string           `json:"rawHtml,omitempty"`
	Links      *[]string         `json:"links,omitempty"`
	Images     *[]string         `json:"images,omitempty"`
	Screenshot *string           `json:"screenshot,omitempty"`
}

// textBlocks lets a ToolFunc return a compact JSON envelope followed by one or more raw text blocks (such as
// unescaped, real-newline Markdown) so line-based tools (rg, sed, read_file) work directly on spilled tool outputs.
type textBlocks struct {
	envelope any
	blocks   []string
}

// scrapeEnvelope is the output of scrape: success and metadata first, followed by the requested formats as top-level
// fields. Only requested formats appear; a requested format that is empty is still present. Callers pass the
// normalised formats, so empty formats yield markdown. When markdown is requested and non-empty, scrapeCall emits
// a two-block MCP result: the compact JSON envelope (without inline markdown) followed by the raw Markdown text.
func scrapeEnvelope(formats []string, res *pipeline.Result) any {
	envelope := scrapeResultEnvelope{Success: true, Metadata: res.Metadata}
	var markdownBlock string
	for _, format := range formats {
		switch format {
		case pipeline.FormatMarkdown:
			if res.Markdown != "" {
				markdownBlock = res.Markdown
			} else {
				v := ""
				envelope.Markdown = &v
			}
		case pipeline.FormatHTML:
			v := res.HTML
			envelope.HTML = &v
		case pipeline.FormatRawHTML:
			v := res.RawHTML
			envelope.RawHTML = &v
		case pipeline.FormatLinks:
			v := orEmpty(res.Links)
			envelope.Links = &v
		case pipeline.FormatImages:
			v := orEmpty(res.Images)
			envelope.Images = &v
		case pipeline.FormatScreenshot:
			v := res.Screenshot
			envelope.Screenshot = &v
		}
	}
	if markdownBlock != "" {
		return textBlocks{envelope: envelope, blocks: []string{markdownBlock}}
	}
	return envelope
}

// mapEnvelope is the output of map.
type mapEnvelope struct {
	Success   bool     `json:"success"`
	Links     []string `json:"links"`
	Sources   []string `json:"sources"`
	ElapsedMs int64    `json:"elapsedMs"`
}

// failureEnvelope is the text of an isError result.
type failureEnvelope struct {
	Success bool       `json:"success"`
	Code    rcerr.Code `json:"code"`
	Error   string     `json:"error"`
}

// scrapeCall returns the ToolFunc of scrape on backend.
func scrapeCall(backend Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newScrapeArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		res, err := backend.Scrape(ctx, args.request())
		if err != nil {
			return nil, err
		}
		return scrapeEnvelope(orMarkdown(args.Formats), res), nil
	}
}

// batchCall returns the ToolFunc of scrape_batch on backend. Its output is the service batch result.
func batchCall(backend Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newBatchArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		res, err := backend.Batch(ctx, service.BatchRequest{
			URLs:            args.URLs,
			Formats:         orMarkdown(args.Formats),
			Render:          args.Render,
			OnlyMainContent: args.OnlyMainContent,
			TimeoutMs:       args.TimeoutMs,
			MaxCharsPerPage: args.MaxCharsPerPage,
			SpillToFiles:    args.SpillToFiles,
		})
		if err != nil {
			return nil, err
		}
		return res, nil
	}
}

// mapCall returns the ToolFunc of map on backend.
func mapCall(backend Backend) ToolFunc {
	return func(ctx context.Context, arguments json.RawMessage) (any, error) {
		args := newMapArgs()
		if err := decodeArgs(arguments, &args); err != nil {
			return nil, err
		}
		if err := args.validate(); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, toolDeadline(args.TimeoutMs))
		defer cancel()
		start := time.Now()
		res, err := backend.Map(ctx, mapcrawl.Request{
			URL:               args.URL,
			Search:            args.Search,
			IncludeSubdomains: args.IncludeSubdomains,
			Limit:             args.Limit,
			Timeout:           time.Duration(args.TimeoutMs) * time.Millisecond,
		})
		if err != nil {
			return nil, err
		}
		return mapEnvelope{
			Success:   true,
			Links:     orEmpty(res.Links),
			Sources:   orEmpty(res.Sources),
			ElapsedMs: time.Since(start).Milliseconds(),
		}, nil
	}
}

// toolHandler adapts run to an mcp.ToolHandler named tool. The handler never returns a protocol error: every failure,
// including a recovered panic, is an isError result. Its records go to logger. A successful result also carries the session
// notice when one is due (see sessionNotice).
func toolHandler(tool string, run ToolFunc, logger *slog.Logger, notice *sessionNotice) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result := invoke(ctx, logger, tool, run, req.Params.Arguments)
		if !result.IsError {
			if text := notice.take(); text != "" {
				result.Content = append(result.Content, &mcp.TextContent{Text: text})
			}
		}
		return result, nil
	}
}

// invoke runs one ToolFunc and returns its result. A panic in run is logged with its stack and reported as INTERNAL_ERROR.
func invoke(ctx context.Context, logger *slog.Logger, tool string, run ToolFunc, arguments json.RawMessage) (result *mcp.CallToolResult) {
	defer func() {
		if r := recover(); r != nil {
			logger.ErrorContext(ctx, "mcp tool panicked", "tool", tool, "panic", r, "stack", string(debug.Stack()))
			result = failure(rcerr.New(rcerr.CodeInternal, internalMessage))
		}
	}()
	envelope, err := run(ctx, arguments)
	if err != nil {
		return failure(toolError(ctx, logger, tool, err))
	}
	if multi, ok := envelope.(textBlocks); ok {
		body, err := marshalText(multi.envelope)
		if err != nil {
			logger.ErrorContext(ctx, "mcp tool failed", "tool", tool, "err", err)
			return failure(rcerr.New(rcerr.CodeInternal, internalMessage))
		}
		content := make([]mcp.Content, 0, 1+len(multi.blocks))
		content = append(content, &mcp.TextContent{Text: string(body)})
		for _, block := range multi.blocks {
			content = append(content, &mcp.TextContent{Text: block})
		}
		return &mcp.CallToolResult{Content: content}
	}
	body, err := marshalText(envelope)
	if err != nil {
		logger.ErrorContext(ctx, "mcp tool failed", "tool", tool, "err", err)
		return failure(rcerr.New(rcerr.CodeInternal, internalMessage))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}
}

// marshalText returns the minified JSON text of v. Markup characters such as <, > and & stay as they are, because the
// text is read by a model and not embedded in HTML, so the escaped \u form would only cost tokens.
func marshalText(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// toolError returns the rcerr error that a failed call reports. A call whose context the client cancelled is logged at
// debug level and reported as the generic INTERNAL_ERROR. An error outside rcerr is logged at error level with its real
// text and reported the same way.
func toolError(ctx context.Context, logger *slog.Logger, tool string, err error) *rcerr.Error {
	if errors.Is(ctx.Err(), context.Canceled) {
		logger.DebugContext(ctx, "mcp tool call cancelled", "tool", tool, "cause", context.Cause(ctx), "error", err)
		return rcerr.New(rcerr.CodeInternal, internalMessage)
	}
	var rc *rcerr.Error
	if errors.As(err, &rc) {
		return rc
	}
	logger.ErrorContext(ctx, "mcp tool failed", "tool", tool, "err", err)
	return rcerr.New(rcerr.CodeInternal, internalMessage)
}

// failure returns the isError result of rc: the error envelope with the rcerr code and message.
func failure(rc *rcerr.Error) *mcp.CallToolResult {
	// failureEnvelope holds a bool and strings only, so it always marshals.
	body, _ := marshalText(failureEnvelope{Success: false, Code: rc.Code, Error: rc.Message})
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}
}

// decodeArgs decodes the raw arguments into dst. Absent arguments leave dst unchanged. Unknown fields and values of the
// wrong JSON type are INVALID_REQUEST. The message names the field and never echoes a value or a Go type.
func decodeArgs(arguments json.RawMessage, dst any) error {
	if len(arguments) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(arguments))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalidRequest(argumentsMessage(err))
	}
	return nil
}

// argumentsMessage returns the field-only message of a decoding error of the arguments: the wrong-typed field, the unknown
// field, or that the arguments are not JSON at all.
func argumentsMessage(err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field == "" {
			return "arguments have the wrong JSON type"
		}
		if !echoableName(typeErr.Field) {
			return "a field has the wrong JSON type"
		}
		return "field " + typeErr.Field + " has the wrong JSON type"
	}
	if name, ok := unknownFieldName(err); ok {
		if !echoableName(name) {
			return "unknown field"
		}
		return "unknown field " + name
	}
	return "arguments are not valid JSON"
}

// unknownFieldName returns the field name of the "unknown field" error of encoding/json, which is the only error text that
// the decoder builds without a typed value.
func unknownFieldName(err error) (string, bool) {
	rest, ok := strings.CutPrefix(err.Error(), "json: unknown field ")
	if !ok {
		return "", false
	}
	name, err := strconv.Unquote(rest)
	if err != nil {
		return "", false
	}
	return name, true
}

// echoableName reports whether name may appear in an argument error: at most maxNameBytes long and made of
// fieldNamePattern characters.
func echoableName(name string) bool {
	return len(name) <= maxNameBytes && fieldNamePattern.MatchString(name)
}

// validate returns INVALID_REQUEST when a scrape argument violates the schema.
func (a scrapeArgs) validate() error {
	if err := checkURL(a.URL); err != nil {
		return err
	}
	if err := checkEach("formats", a.Formats, scrapeFormats); err != nil {
		return err
	}
	if err := checkOneOf("render", a.Render, renderModes); err != nil {
		return err
	}
	if err := checkRange("timeoutMs", a.TimeoutMs, 1000, 120000); err != nil {
		return err
	}
	if err := checkRange("waitFor", a.WaitFor, 0, 30000); err != nil {
		return err
	}
	if err := checkRange("maxChars", a.MaxChars, 500, 500000); err != nil {
		return err
	}
	return checkRange("maxPdfPages", a.MaxPDFPages, 1, 500)
}

// request returns the pipeline request of a validated scrape. Empty formats mean markdown.
func (a scrapeArgs) request() pipeline.Request {
	return pipeline.Request{
		URL:                 a.URL,
		Render:              a.Render,
		OnlyMainContent:     a.OnlyMainContent,
		IncludeTags:         a.IncludeTags,
		ExcludeTags:         a.ExcludeTags,
		WaitFor:             a.WaitFor,
		TimeoutMs:           a.TimeoutMs,
		MaxChars:            a.MaxChars,
		RemoveBase64Images:  a.RemoveBase64Images,
		SkipTLSVerification: a.SkipTLSVerification,
		Mobile:              a.Mobile,
		Headers:             a.Headers,
		MaxPDFPages:         a.MaxPDFPages,
		Formats:             orMarkdown(a.Formats),
	}
}

// validate returns INVALID_REQUEST when a scrape_batch argument violates the schema.
func (a batchArgs) validate() error {
	if n := len(a.URLs); n < 1 || n > 100 {
		return invalidRequest("urls must contain 1 to 100 entries")
	}
	if err := checkEach("formats", a.Formats, batchFormats); err != nil {
		return err
	}
	if err := checkOneOf("render", a.Render, renderModes); err != nil {
		return err
	}
	if err := checkRange("timeoutMs", a.TimeoutMs, 1000, 120000); err != nil {
		return err
	}
	return checkRange("maxCharsPerPage", a.MaxCharsPerPage, 500, 100000)
}

// validate returns INVALID_REQUEST when a map argument violates the schema.
func (a mapArgs) validate() error {
	if err := checkURL(a.URL); err != nil {
		return err
	}
	if err := checkRange("limit", a.Limit, 1, 1000); err != nil {
		return err
	}
	return checkRange("timeoutMs", a.TimeoutMs, 1000, 60000)
}

// checkURL returns INVALID_REQUEST when url is empty or only white space.
func checkURL(url string) error {
	if strings.TrimSpace(url) == "" {
		return invalidRequest("url is required")
	}
	return nil
}

// checkRange returns INVALID_REQUEST when value is outside lo to hi.
func checkRange(name string, value, lo, hi int) error {
	if value < lo || value > hi {
		return invalidRequest(fmt.Sprintf("%s must be between %d and %d", name, lo, hi))
	}
	return nil
}

// checkOneOf returns INVALID_REQUEST when value is not one of allowed.
func checkOneOf(name, value string, allowed []string) error {
	if !slices.Contains(allowed, value) {
		return invalidRequest(fmt.Sprintf("%s must be one of %s", name, strings.Join(allowed, ", ")))
	}
	return nil
}

// checkEach returns INVALID_REQUEST when one of values is not in allowed.
func checkEach(name string, values, allowed []string) error {
	for _, value := range values {
		if err := checkOneOf(name, value, allowed); err != nil {
			return err
		}
	}
	return nil
}

// invalidRequest returns an INVALID_REQUEST error with msg.
func invalidRequest(msg string) error {
	return rcerr.New(rcerr.CodeInvalidRequest, msg)
}

// toolDeadline returns the deadline of a tool call: its timeoutMs plus 10 seconds.
func toolDeadline(timeoutMs int) time.Duration {
	return time.Duration(timeoutMs)*time.Millisecond + toolDeadlineGrace
}

// orMarkdown returns formats, or markdown alone when formats is empty.
func orMarkdown(formats []string) []string {
	if len(formats) == 0 {
		return []string{pipeline.FormatMarkdown}
	}
	return formats
}

// orEmpty returns s, or an empty non-nil slice when s is nil, so that JSON shows [] rather than null.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
