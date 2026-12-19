// Package extract converts a fetched document into Markdown, HTML, links, images, and metadata.
//
// Extract routes the document by media type. It never fetches a URL: callers pass the body and the
// URL they already obtained.
package extract

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	// sniffLen is the number of leading bytes http.DetectContentType inspects.
	sniffLen = 512
	// defaultMaxPDFPages is the page limit used when Options.MaxPDFPages is zero.
	defaultMaxPDFPages = 50
)

// Document is one fetched body with its address and media type.
type Document struct {
	// URL is the absolute address the body was fetched from. It resolves relative links.
	URL *url.URL
	// ContentType is the response media type, optionally with parameters. Empty means the media type
	// is sniffed from the first 512 bytes of Body.
	ContentType string
	// Body is UTF-8 text for text media types and the raw bytes for application/pdf.
	Body []byte
}

// Options configures Extract.
type Options struct {
	// OnlyMainContent limits HTML output to the main article when readability finds one.
	OnlyMainContent bool
	// IncludeTags keeps only the subtrees matching these CSS selectors. Empty keeps the whole document.
	IncludeTags []string
	// ExcludeTags removes the subtrees matching these CSS selectors.
	ExcludeTags []string
	// RemoveBase64Images drops images whose src starts with "data:".
	RemoveBase64Images bool
	// MaxChars truncates Markdown and HTML to this many runes. Zero means no truncation.
	MaxChars int
	// MaxPDFPages limits PDF text extraction to the first pages. Zero means 50.
	MaxPDFPages int
}

// Metadata describes the extracted document and how the extraction went.
type Metadata struct {
	// Title is the document title.
	Title string
	// Description is the document summary.
	Description string
	// Language is the document language tag.
	Language string
	// PublishedTime is the page's own publish date (RFC 3339 UTC) from its metadata, or "".
	PublishedTime string
	// ModifiedTime is the page's own last-modified date (RFC 3339 UTC) from its metadata, or "".
	ModifiedTime string
	// MainContentFallback reports that OnlyMainContent found no main content, or the main-content guard rejected it, and
	// the full cleaned body was used.
	MainContentFallback bool
	// MainContentRatio is the share of the cleaned page's visible text that OnlyMainContent kept, from 0 to 1. It is 1
	// when the guard does not compare: the document is not HTML, OnlyMainContent is false, readability found no main
	// content, or the cleaned body has fewer than 200 runes of text.
	MainContentRatio float64
	// Truncated reports that Markdown or HTML was cut to Options.MaxChars.
	Truncated bool
	// MarkdownTruncated reports that Markdown was cut to Options.MaxChars.
	MarkdownTruncated bool
	// HTMLTruncated reports that HTML was cut to Options.MaxChars. The processed HTML is often far longer than the
	// Markdown, so it can be cut while the Markdown is whole.
	HTMLTruncated bool
	// OriginalChars is the rune count of Markdown before truncation.
	OriginalChars int
	// IsHTML reports that the document was extracted as HTML.
	IsHTML bool
	// VisibleTextRunes is the visible prose rune count of the chosen HTML content node before truncation, excluding
	// hidden elements and Markdown link/image URL syntax. It is zero for non-HTML documents.
	VisibleTextRunes int
	// PageCount is the page count of the PDF document when it is known.
	PageCount int
	// Warning holds a non-fatal problem, such as invalid JSON or a PDF without extractable text.
	Warning string
}

// Result holds every representation Extract produced. Callers choose which fields to show.
type Result struct {
	// Markdown is the document converted to Markdown or, for text formats, its verbatim text.
	Markdown string
	// HTML is the processed HTML of an HTML document. It is empty for other media types.
	HTML string
	// RawHTML is the original body for text formats and feeds, and the original HTML for HTML documents.
	RawHTML string
	// Links are the absolute http and https links of the processed document, de-duplicated in document order.
	Links []string
	// Images are the absolute http and https image sources of the processed document, de-duplicated in document order.
	Images []string
	// Metadata describes the extraction.
	Metadata Metadata
}

// extractTestHook, when set by a test, runs in Extract after the media type is known. Tests use it to force a
// panic inside extraction.
var extractTestHook func()

// Extract converts doc into Result according to its media type.
//
// It returns an rcerr.CodeUnsupportedFormat error for media types it does not handle, an rcerr.CodeInvalidURL
// error when doc.URL is nil, and an rcerr.CodeExtractFailed error when extraction panics. A context error is
// returned unchanged.
func Extract(ctx context.Context, doc Document, opts Options) (res *Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res = nil
			err = rcerr.Wrap(rcerr.CodeExtractFailed, "extraction panicked", fmt.Errorf("panic: %v", r))
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("extract: %w", err)
	}
	if doc.URL == nil {
		return nil, rcerr.New(rcerr.CodeInvalidURL, "document URL is required")
	}
	mediaType, err := mediaTypeOf(doc)
	if err != nil {
		return nil, err
	}
	if extractTestHook != nil {
		extractTestHook()
	}

	switch {
	case isHTMLMediaType(mediaType):
		res, err = extractHTML(doc, opts)
	case mediaType == "application/rss+xml" || mediaType == "application/atom+xml":
		res, err = extractFeed(ctx, doc)
	case mediaType == "application/xml" || mediaType == "text/xml" || strings.HasSuffix(mediaType, "+xml"):
		res = extractFenced(doc, "xml")
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		res = extractJSON(doc)
	case strings.HasPrefix(mediaType, "text/"):
		res = extractPlain(doc)
	case mediaType == "application/pdf":
		res, err = extractPDF(ctx, doc, opts)
	default:
		return nil, rcerr.New(rcerr.CodeUnsupportedFormat, "unsupported content type "+mediaType)
	}
	if err != nil {
		return nil, err
	}
	if !isHTMLMediaType(mediaType) {
		// Readability and the main-content guard run only for HTML, so the ratio is not applicable elsewhere.
		res.Metadata.MainContentRatio = 1
	}

	truncate(res, opts.MaxChars)
	return res, nil
}

// isHTMLMediaType reports whether mediaType is an HTML document type that the HTML pipeline converts.
func isHTMLMediaType(mediaType string) bool {
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

// mediaTypeOf returns the lower-case media type of doc, sniffing the body when ContentType is empty.
//
// A malformed parameter list does not fail the request: the leading token before the first ";", ",", space, or tab is
// used when it is a valid type/subtype, matching escalate.LeadingMediaType.
func mediaTypeOf(doc Document) (string, error) {
	contentType := doc.ContentType
	if contentType == "" {
		contentType = http.DetectContentType(doc.Body[:min(len(doc.Body), sniffLen)])
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err == nil {
		return mediaType, nil
	}
	base := strings.TrimSpace(contentType)
	if i := strings.IndexAny(base, ";, \t"); i >= 0 {
		base = base[:i]
	}
	base = strings.ToLower(base)
	if _, _, baseErr := mime.ParseMediaType(base); baseErr != nil {
		return "", rcerr.Wrap(rcerr.CodeUnsupportedFormat, "unsupported content type "+contentType, err)
	}
	return base, nil
}

// truncate cuts res.Markdown and res.HTML to maxChars runes and records the original length.
func truncate(res *Result, maxChars int) {
	res.Metadata.OriginalChars = utf8.RuneCountInString(res.Markdown)
	if maxChars <= 0 {
		return
	}
	res.Markdown, res.Metadata.MarkdownTruncated = truncateRunes(res.Markdown, maxChars)
	res.HTML, res.Metadata.HTMLTruncated = truncateRunes(res.HTML, maxChars)
	res.Metadata.Truncated = res.Metadata.MarkdownTruncated || res.Metadata.HTMLTruncated
}

// truncateRunes returns the first maxRunes runes of s and reports whether s was longer.
func truncateRunes(s string, maxRunes int) (string, bool) {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i], true
		}
		count++
	}
	return s, false
}

// resolveHTTP resolves raw against base and reports whether the result is an absolute http or https URL.
func resolveHTTP(base *url.URL, raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	abs := base.ResolveReference(ref)
	if abs.Scheme != "http" && abs.Scheme != "https" {
		return "", false
	}
	return abs.String(), true
}
