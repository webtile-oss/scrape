package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Batch limits and defaults. The transports fill the defaults, so Batch treats every value as given.
const (
	maxBatchURLs       = 100
	minBatchTimeoutMs  = 1000
	maxBatchTimeoutMs  = 120000
	minMaxCharsPerPage = 500
	maxMaxCharsPerPage = 100000
	// pipelineMaxChars is the per-scrape cap of the pipeline. Batch applies MaxCharsPerPage after it.
	pipelineMaxChars = 100000
	// spillThresholdChars is the returned-text total above which a batch with SpillToFiles writes files.
	spillThresholdChars = 80000
	// spillExcerptChars bounds every returned text field of a spilled item.
	spillExcerptChars = 1000
	// spillSlugMaxChars bounds the host-and-path slug of a spill file name.
	spillSlugMaxChars = 40
	// spillSlugFallback names a spill file whose URL yields an empty slug.
	spillSlugFallback = "page"

	engineHTTP    = "http"
	engineBrowser = "browser"
)

// BatchRequest describes one batch scrape. The transports fill the defaults before the call.
type BatchRequest struct {
	// URLs are the targets, 1 to 100 of them.
	URLs []string
	// Formats are "markdown", "links" and "rawHtml". Empty means markdown.
	Formats []string
	// Render is "auto", "http" or "browser". Empty means auto.
	Render string
	// OnlyMainContent limits HTML output to the main article when one is found.
	OnlyMainContent bool
	// TimeoutMs bounds each scrape, 1000 to 120000.
	TimeoutMs int
	// MaxCharsPerPage truncates each returned text field of an item, 500 to 100000.
	MaxCharsPerPage int
	// SpillToFiles writes the full primary content to files when the returned text exceeds 80000 characters.
	SpillToFiles bool
}

// BatchSummary counts the outcomes of a batch. Its JSON names are part of the wire contract.
type BatchSummary struct {
	Total         int    `json:"total"`
	Succeeded     int    `json:"succeeded"`
	Blocked       int    `json:"blocked"`
	Failed        int    `json:"failed"`
	HTTPEngine    int    `json:"httpEngine"`
	BrowserEngine int    `json:"browserEngine"`
	ElapsedMs     int64  `json:"elapsedMs"`
	SpillDir      string `json:"spillDir,omitempty"`
}

// BatchItem is the outcome of one URL of a batch. Its JSON names are part of the wire contract.
type BatchItem struct {
	URL      string   `json:"url"`
	Success  bool     `json:"success"`
	Markdown string   `json:"markdown,omitempty"`
	Links    []string `json:"links,omitempty"`
	RawHTML  string   `json:"rawHtml,omitempty"`
	// FullOutputPath is the spill file holding the full primary content. It is set only for spilled batches.
	FullOutputPath string             `json:"fullOutputPath,omitempty"`
	ErrorCode      string             `json:"errorCode,omitempty"`
	Error          string             `json:"error,omitempty"`
	Metadata       *pipeline.Metadata `json:"metadata,omitempty"`
}

// BatchResult holds the summary and the items, in input order.
type BatchResult struct {
	Summary BatchSummary `json:"summary"`
	Results []BatchItem  `json:"results"`
}

// scrapeOutcome is the full pipeline outcome of one URL of a batch, before MaxCharsPerPage and spill shaping.
type scrapeOutcome struct {
	res *pipeline.Result
	err error
}

// Batch scrapes req.URLs concurrently. One failing URL never stops the others. Results keep the input order.
//
// Each returned text field is truncated to MaxCharsPerPage runes. When SpillToFiles is set and the returned text
// exceeds 80000 characters, the full primary content of every successful item is written to a spill directory and
// every returned text field is replaced by an excerpt of at most 1000 characters.
//
// Batch returns INVALID_REQUEST for a request outside the documented limits and INTERNAL_ERROR when the spill directory
// cannot be prepared or a spill file cannot be written. A scrape failure is reported in its item, not as the error of
// Batch.
func (l *Local) Batch(ctx context.Context, req BatchRequest) (*BatchResult, error) {
	start := time.Now()
	if err := req.validate(); err != nil {
		return nil, err
	}

	formats := batchFormats(req.Formats)
	reqs := make([]pipeline.Request, len(req.URLs))
	for i, u := range req.URLs {
		reqs[i] = pipeline.Request{
			URL:                u,
			Render:             batchRender(req.Render),
			OnlyMainContent:    req.OnlyMainContent,
			TimeoutMs:          req.TimeoutMs,
			Formats:            formats,
			MaxChars:           pipelineMaxChars,
			RemoveBase64Images: true,
		}
	}

	outcomes := make([]scrapeOutcome, len(reqs))
	l.pipe.ScrapeBatch(ctx, reqs, func(index int, res *pipeline.Result, err error) {
		outcomes[index] = scrapeOutcome{res: res, err: err}
	})

	items := make([]BatchItem, len(outcomes))
	shaped := make([]BatchItem, len(outcomes))
	for i, o := range outcomes {
		items[i] = newBatchItem(req.URLs[i], o)
		shaped[i] = truncateItem(items[i], req.MaxCharsPerPage)
	}

	summary := summarize(items)
	if req.SpillToFiles && returnedChars(shaped) > spillThresholdChars {
		dir, err := l.writeSpill(time.Now(), req.URLs, formats, outcomes, shaped)
		if err != nil {
			return nil, err
		}
		summary.SpillDir = dir
	}

	summary.ElapsedMs = time.Since(start).Milliseconds()
	return &BatchResult{Summary: summary, Results: shaped}, nil
}

// validate returns INVALID_REQUEST when req is outside the documented limits. The messages name the field and the allowed
// values, and never repeat a value of the request.
func (req BatchRequest) validate() error {
	if n := len(req.URLs); n < 1 || n > maxBatchURLs {
		return invalidRequest("urls must contain 1 to 100 entries")
	}
	for _, f := range req.Formats {
		switch f {
		case pipeline.FormatMarkdown, pipeline.FormatLinks, pipeline.FormatRawHTML:
		default:
			return invalidRequest("formats: unsupported value (use markdown, links or rawHtml)")
		}
	}
	switch req.Render {
	case "", pipeline.RenderAuto, pipeline.RenderHTTP, pipeline.RenderBrowser:
	default:
		return invalidRequest("render must be auto, http or browser")
	}
	if req.TimeoutMs < minBatchTimeoutMs || req.TimeoutMs > maxBatchTimeoutMs {
		return invalidRequest("timeoutMs must be between 1000 and 120000")
	}
	if req.MaxCharsPerPage < minMaxCharsPerPage || req.MaxCharsPerPage > maxMaxCharsPerPage {
		return invalidRequest("maxCharsPerPage must be between 500 and 100000")
	}
	return nil
}

// batchFormats returns the pipeline formats for the batch formats. Empty formats mean markdown.
func batchFormats(formats []string) []string {
	if len(formats) == 0 {
		return []string{pipeline.FormatMarkdown}
	}
	return formats
}

// batchRender returns the pipeline render mode for a batch render mode. Empty means auto.
func batchRender(render string) string {
	if render == "" {
		return pipeline.RenderAuto
	}
	return render
}

// newBatchItem builds the full item of one outcome. A challenge block gets the synthetic browser metadata, so the
// summary counts it as a browser engine result.
func newBatchItem(url string, o scrapeOutcome) BatchItem {
	if o.err != nil {
		code, msg := errorDetails(o.err)
		item := BatchItem{URL: url, ErrorCode: string(code), Error: msg}
		if code == rcerr.CodeChallengeBlocked {
			// Nothing was extracted from the blocked page, so the main-content ratio is not applicable and reports 1.
			item.Metadata = &pipeline.Metadata{Engine: engineBrowser, Blocked: true, MainContentRatio: 1}
		}
		return item
	}
	md := o.res.Metadata
	return BatchItem{
		URL:      url,
		Success:  true,
		Markdown: o.res.Markdown,
		Links:    o.res.Links,
		RawHTML:  o.res.RawHTML,
		Metadata: &md,
	}
}

// errorDetails returns the code and message of err. An error outside the rcerr package is reported as
// INTERNAL_ERROR with its own text.
func errorDetails(err error) (rcerr.Code, string) {
	var rc *rcerr.Error
	if errors.As(err, &rc) {
		return rc.Code, rc.Message
	}
	return rcerr.CodeInternal, err.Error()
}

// summarize counts the items. A blocked item is never succeeded or failed, so the three counts add up to the total.
func summarize(items []BatchItem) BatchSummary {
	s := BatchSummary{Total: len(items)}
	for _, item := range items {
		switch {
		case isBlocked(item):
			s.Blocked++
		case item.Success:
			s.Succeeded++
		default:
			s.Failed++
		}
		if item.Metadata == nil {
			continue
		}
		switch item.Metadata.Engine {
		case engineHTTP:
			s.HTTPEngine++
		case engineBrowser:
			s.BrowserEngine++
		}
	}
	return s
}

// isBlocked reports whether an item was refused by a challenge or rate limit, either as an error or as a successful page.
func isBlocked(item BatchItem) bool {
	if item.ErrorCode == string(rcerr.CodeChallengeBlocked) || item.ErrorCode == string(rcerr.CodeRateLimited) {
		return true
	}
	return item.Success && item.Metadata != nil && item.Metadata.Blocked
}

// truncateItem returns item with its Markdown, RawHTML, and Links cut to limit characters. Links are cut by whole
// entries.
func truncateItem(item BatchItem, limit int) BatchItem {
	item.Markdown = truncateRunes(item.Markdown, limit)
	item.RawHTML = truncateRunes(item.RawHTML, limit)
	item.Links = fitLinks(item.Links, limit)
	return item
}

// returnedChars returns the number of characters in the text fields of items, with the links joined by newlines.
func returnedChars(items []BatchItem) int {
	total := 0
	for _, item := range items {
		total += utf8.RuneCountInString(item.Markdown) + utf8.RuneCountInString(item.RawHTML) +
			utf8.RuneCountInString(strings.Join(item.Links, "\n"))
	}
	return total
}

// truncateRunes returns the first limit runes of s. It cuts on a rune boundary.
func truncateRunes(s string, limit int) string {
	count := 0
	for i := range s {
		if count == limit {
			return s[:i]
		}
		count++
	}
	return s
}

// fitLinks returns the longest prefix of links whose newline-joined length is at most limit characters.
func fitLinks(links []string, limit int) []string {
	size := 0
	n := 0
	for i, link := range links {
		add := utf8.RuneCountInString(link)
		if i > 0 {
			add++
		}
		if size+add > limit {
			break
		}
		size += add
		n = i + 1
	}
	return links[:n]
}

// writeSpill writes the full primary content of every successful item to a new spill directory under the spill root
// and replaces the returned text of every item by an excerpt. It returns the directory path. Every failure is
// INTERNAL_ERROR.
func (l *Local) writeSpill(now time.Time, urls, formats []string, outcomes []scrapeOutcome, shaped []BatchItem) (string, error) {
	root := l.spillRoot
	if root == "" {
		var err error
		root, err = SpillRoot()
		if err != nil {
			return "", rcerr.Wrap(rcerr.CodeInternal, "find spill root", err)
		}
	}
	if _, err := EnforceSpillCap(root, SpillMaxBytes); err != nil {
		return "", rcerr.Wrap(rcerr.CodeInternal, "enforce spill cap", err)
	}
	dir, err := createSpillDir(root, now)
	if err != nil {
		return "", rcerr.Wrap(rcerr.CodeInternal, "create spill directory", err)
	}

	for i, o := range outcomes {
		if o.err == nil {
			content, ext := primaryContent(formats, o.res)
			path := filepath.Join(dir, fmt.Sprintf("%03d-%s.%s", i, slugFor(urls[i]), ext))
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				return "", rcerr.Wrap(rcerr.CodeInternal, "write spill file", err)
			}
			shaped[i].FullOutputPath = path
		}
		shaped[i] = truncateItem(shaped[i], spillExcerptChars)
	}
	return dir, nil
}

// primaryContent returns the content that a spill file holds, with its extension: the markdown when requested, else
// the raw HTML, else the links one per line.
func primaryContent(formats []string, res *pipeline.Result) (content, ext string) {
	switch {
	case slices.Contains(formats, pipeline.FormatMarkdown):
		return res.Markdown, "md"
	case slices.Contains(formats, pipeline.FormatRawHTML):
		return res.RawHTML, "html"
	default:
		return strings.Join(res.Links, "\n"), "txt"
	}
}

// slugFor returns the lower-case host and path of rawURL with every character outside [a-z0-9] replaced by a single
// dash. The slug is at most 40 characters and is never empty.
func slugFor(rawURL string) string {
	text := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		text = u.Host + u.Path
	}
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(text) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > spillSlugMaxChars {
		slug = strings.TrimRight(slug[:spillSlugMaxChars], "-")
	}
	if slug == "" {
		return spillSlugFallback
	}
	return slug
}
