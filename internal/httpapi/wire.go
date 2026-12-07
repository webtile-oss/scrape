package httpapi

import (
	"fmt"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// Defaults and limits of the REST request fields. They follow the MCP schemas of docs/API_AND_MCP_SPEC.md section 2.
const (
	defaultScrapeTimeoutMs = 30000
	minScrapeTimeoutMs     = 1000
	maxScrapeTimeoutMs     = 120000
	maxScrapeWaitForMs     = 30000
	defaultMaxChars        = 100000
	minMaxChars            = 500
	maxMaxChars            = 500000
	defaultMaxPDFPages     = 50
	minMaxPDFPages         = 1
	maxMaxPDFPages         = 500

	defaultBatchTimeoutMs  = 30000
	defaultMaxCharsPerPage = 12000

	defaultMapLimit     = 100
	maxMapLimit         = 1000
	defaultMapTimeoutMs = 15000
	minMapTimeoutMs     = 1000
	maxMapTimeoutMs     = 60000
)

// ScrapeRequest is the body of POST /v1/scrape. Its JSON names are part of the wire contract. An absent pointer field
// takes its default in ToPipeline, and so does an empty string or an empty list.
type ScrapeRequest struct {
	URL                 string            `json:"url"`
	Formats             []string          `json:"formats,omitempty"`
	Render              string            `json:"render,omitempty"`
	OnlyMainContent     *bool             `json:"onlyMainContent,omitempty"`
	IncludeTags         []string          `json:"includeTags,omitempty"`
	ExcludeTags         []string          `json:"excludeTags,omitempty"`
	WaitFor             *int              `json:"waitFor,omitempty"`
	TimeoutMs           *int              `json:"timeoutMs,omitempty"`
	MaxChars            *int              `json:"maxChars,omitempty"`
	RemoveBase64Images  *bool             `json:"removeBase64Images,omitempty"`
	SkipTLSVerification *bool             `json:"skipTlsVerification,omitempty"`
	Mobile              *bool             `json:"mobile,omitempty"`
	Headers             map[string]string `json:"headers,omitempty"`
	MaxPDFPages         *int              `json:"maxPdfPages,omitempty"`
	ScreenshotFullPage  *bool             `json:"screenshotFullPage,omitempty"`
}

// ScrapeData holds the output fields that were requested, plus the metadata. Its JSON names are part of the wire
// contract.
type ScrapeData struct {
	Markdown   string            `json:"markdown,omitempty"`
	HTML       string            `json:"html,omitempty"`
	RawHTML    string            `json:"rawHtml,omitempty"`
	Links      []string          `json:"links,omitempty"`
	Images     []string          `json:"images,omitempty"`
	Screenshot string            `json:"screenshot,omitempty"`
	Metadata   pipeline.Metadata `json:"metadata"`
}

// ScrapeResponse is the body of a successful POST /v1/scrape. Its JSON names are part of the wire contract.
type ScrapeResponse struct {
	Success bool       `json:"success"`
	Data    ScrapeData `json:"data"`
}

// BatchRequestWire is the body of POST /v1/batch. Its JSON names are part of the wire contract.
type BatchRequestWire struct {
	URLs            []string `json:"urls"`
	Formats         []string `json:"formats,omitempty"`
	Render          string   `json:"render,omitempty"`
	OnlyMainContent *bool    `json:"onlyMainContent,omitempty"`
	TimeoutMs       *int     `json:"timeoutMs,omitempty"`
	MaxCharsPerPage *int     `json:"maxCharsPerPage,omitempty"`
	SpillToFiles    *bool    `json:"spillToFiles,omitempty"`
}

// MapRequestWire is the body of POST /v1/map. Its JSON names are part of the wire contract.
type MapRequestWire struct {
	URL               string `json:"url"`
	Search            string `json:"search,omitempty"`
	IncludeSubdomains *bool  `json:"includeSubdomains,omitempty"`
	Limit             *int   `json:"limit,omitempty"`
	TimeoutMs         *int   `json:"timeoutMs,omitempty"`
}

// MapResponse is the body of a successful POST /v1/map. Its JSON names are part of the wire contract.
type MapResponse struct {
	Success   bool     `json:"success"`
	Links     []string `json:"links"`
	Sources   []string `json:"sources"`
	ElapsedMs int64    `json:"elapsedMs"`
}

// ErrorResponse is the body of every failed request. Its JSON names are part of the wire contract.
type ErrorResponse struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// ToPipeline applies the defaults of docs/API_AND_MCP_SPEC.md section 3 and checks the ranges of section 2. It returns
// INVALID_URL for an empty URL, UNSUPPORTED_FORMAT for an unknown format, and INVALID_REQUEST for an unknown render
// mode or an out-of-range number. The returned request lists the formats it resolved.
func (r ScrapeRequest) ToPipeline() (pipeline.Request, error) {
	if strings.TrimSpace(r.URL) == "" {
		return pipeline.Request{}, rcerr.New(rcerr.CodeInvalidURL, "url is required")
	}
	formats := r.Formats
	if len(formats) == 0 {
		formats = []string{pipeline.FormatMarkdown}
	}
	for _, f := range formats {
		switch f {
		case pipeline.FormatMarkdown, pipeline.FormatHTML, pipeline.FormatRawHTML, pipeline.FormatLinks,
			pipeline.FormatImages, pipeline.FormatScreenshot:
		default:
			return pipeline.Request{}, rcerr.New(rcerr.CodeUnsupportedFormat,
				"formats must be markdown, html, rawHtml, links, images or screenshot")
		}
	}
	render := r.Render
	switch render {
	case "":
		render = pipeline.RenderAuto
	case pipeline.RenderAuto, pipeline.RenderHTTP, pipeline.RenderBrowser:
	default:
		return pipeline.Request{}, rcerr.New(rcerr.CodeInvalidRequest, "render must be auto, http or browser")
	}

	waitFor := valueOr(r.WaitFor, 0)
	if err := checkRange("waitFor", waitFor, 0, maxScrapeWaitForMs); err != nil {
		return pipeline.Request{}, err
	}
	timeoutMs := valueOr(r.TimeoutMs, defaultScrapeTimeoutMs)
	if err := checkRange("timeoutMs", timeoutMs, minScrapeTimeoutMs, maxScrapeTimeoutMs); err != nil {
		return pipeline.Request{}, err
	}
	maxChars := valueOr(r.MaxChars, defaultMaxChars)
	if err := checkRange("maxChars", maxChars, minMaxChars, maxMaxChars); err != nil {
		return pipeline.Request{}, err
	}
	maxPDFPages := valueOr(r.MaxPDFPages, defaultMaxPDFPages)
	if err := checkRange("maxPdfPages", maxPDFPages, minMaxPDFPages, maxMaxPDFPages); err != nil {
		return pipeline.Request{}, err
	}

	return pipeline.Request{
		URL:                 r.URL,
		Render:              render,
		OnlyMainContent:     valueOr(r.OnlyMainContent, true),
		IncludeTags:         r.IncludeTags,
		ExcludeTags:         r.ExcludeTags,
		WaitFor:             waitFor,
		TimeoutMs:           timeoutMs,
		MaxChars:            maxChars,
		RemoveBase64Images:  valueOr(r.RemoveBase64Images, true),
		SkipTLSVerification: valueOr(r.SkipTLSVerification, false),
		Mobile:              valueOr(r.Mobile, false),
		ScreenshotFullPage:  valueOr(r.ScreenshotFullPage, false),
		Headers:             r.Headers,
		MaxPDFPages:         maxPDFPages,
		Formats:             formats,
	}, nil
}

// ScrapeDataFromResult returns the fields of res that formats name, and always the metadata. Fields that were not
// requested stay empty, so a client never receives output it did not ask for.
func ScrapeDataFromResult(res *pipeline.Result, formats []string) ScrapeData {
	data := ScrapeData{Metadata: res.Metadata}
	for _, f := range formats {
		switch f {
		case pipeline.FormatMarkdown:
			data.Markdown = res.Markdown
		case pipeline.FormatHTML:
			data.HTML = res.HTML
		case pipeline.FormatRawHTML:
			data.RawHTML = res.RawHTML
		case pipeline.FormatLinks:
			data.Links = res.Links
		case pipeline.FormatImages:
			data.Images = res.Images
		case pipeline.FormatScreenshot:
			data.Screenshot = res.Screenshot
		}
	}
	return data
}

// toServiceRequest applies the batch defaults of docs/API_AND_MCP_SPEC.md section 3. The range checks stay in
// service.Batch, which already returns INVALID_REQUEST for them.
func (req BatchRequestWire) toServiceRequest() service.BatchRequest {
	formats := req.Formats
	if len(formats) == 0 {
		formats = []string{pipeline.FormatMarkdown}
	}
	render := req.Render
	if render == "" {
		render = pipeline.RenderAuto
	}
	return service.BatchRequest{
		URLs:            req.URLs,
		Formats:         formats,
		Render:          render,
		OnlyMainContent: valueOr(req.OnlyMainContent, true),
		TimeoutMs:       valueOr(req.TimeoutMs, defaultBatchTimeoutMs),
		MaxCharsPerPage: valueOr(req.MaxCharsPerPage, defaultMaxCharsPerPage),
		SpillToFiles:    valueOr(req.SpillToFiles, false),
	}
}

// toMapRequest applies the map defaults and checks the limit and timeout ranges of docs/API_AND_MCP_SPEC.md section 3.
// It returns INVALID_REQUEST for a value outside the ranges.
func (req MapRequestWire) toMapRequest() (mapcrawl.Request, error) {
	limit := valueOr(req.Limit, defaultMapLimit)
	if err := checkRange("limit", limit, 1, maxMapLimit); err != nil {
		return mapcrawl.Request{}, err
	}
	timeoutMs := valueOr(req.TimeoutMs, defaultMapTimeoutMs)
	if err := checkRange("timeoutMs", timeoutMs, minMapTimeoutMs, maxMapTimeoutMs); err != nil {
		return mapcrawl.Request{}, err
	}
	return mapcrawl.Request{
		URL:               req.URL,
		Search:            req.Search,
		IncludeSubdomains: valueOr(req.IncludeSubdomains, false),
		Limit:             limit,
		Timeout:           time.Duration(timeoutMs) * time.Millisecond,
	}, nil
}

// checkRange returns INVALID_REQUEST when v is outside lo to hi. The message names the field and never the value.
func checkRange(field string, v, lo, hi int) error {
	if v < lo || v > hi {
		return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("%s must be between %d and %d", field, lo, hi))
	}
	return nil
}

// valueOr returns the value of p, or def when p is nil.
func valueOr[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}

// orEmpty returns s, or an empty non-nil slice when s is nil, so that the JSON form is an array and never null.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
