package pipeline

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/escalate"
	"github.com/webtile-oss/scrape/internal/extract"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/scheduler"
)

// renderedContentType is the media type handed to the extractor for a browser-rendered document.
const renderedContentType = "text/html; charset=utf-8"

// page is the document a scrape extracts from: a Tier 1 response or a browser render, with its metadata.
type page struct {
	finalURL    *url.URL
	statusCode  int
	contentType string // Content-Type reported in metadata
	docType     string // Content-Type handed to the extractor
	body        []byte
	engine      string
	escalated   bool
	// escalatedReason is the escalate reason tag that chose the browser.
	escalatedReason string
	screenshot      []byte
	// warning holds a non-fatal condition found before extraction.
	warning string
	// truncated reports that the browser cut the rendered document at its capture size cap.
	truncated   bool
	blocked     bool
	blockReason string
	// lastModified is the response's Last-Modified header (RFC 3339 UTC), "" when absent or not meaningful.
	lastModified string
}

// tier1 fetches the page over HTTP while holding a per-host slot, escalates to the browser when the response asks
// for it, and finishes the page. The slot is held until the extraction budget of the page is held (see finish). The
// response's resident-body reservation is released after extraction, or before a browser render that replaces the body.
func (p *Pipeline) tier1(ctx context.Context, j job) (*Result, error) {
	slot, err := p.sched.Acquire(ctx, scheduler.ClassHTTP, j.host, j.queueTimeout)
	if err != nil {
		return nil, err
	}
	defer slot.Release()

	resp, err := p.fetcher.Fetch(ctx, fetcher.Request{
		URL:           j.target.String(),
		Headers:       j.req.Headers,
		Timeout:       remaining(ctx),
		SkipTLSVerify: j.req.SkipTLSVerification,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Release()

	decision, challenged, strongChallenged, vendor, limit := classifyTier1(resp, j)
	contentType := resp.Header.Get("Content-Type")
	pg := page{
		finalURL:    escalate.StripChallengeQuery(resp.FinalURL),
		statusCode:  resp.Status,
		contentType: contentType,
		docType:     contentType,
		body:        resp.Body,
		engine:      engineHTTP,
		// Read before any browser render replaces the page; see headerLastModified.
		lastModified: headerLastModified(resp.Header.Get("Last-Modified"), time.Now()),
	}

	rateLimitWins := limit.limited && (!challenged || (resp.Status == http.StatusTooManyRequests && !strongChallenged))
	if rateLimitWins {
		// A throttle page is not the content, and a browser render would only add a request the site refuses.
		if j.req.Render != RenderHTTP {
			return nil, limit.err(resp.Status)
		}
		pg.markRateLimited(limit.retryAfter)
		return p.finish(ctx, j, pg, slot)
	}
	if decision.Action == escalate.UseBrowser {
		pg, err = p.escalateSlot(ctx, slot, j, decision.Reason, pg, resp)
		if err != nil {
			return nil, err
		}
	}
	// The page is still the Tier 1 response only when no browser rendered it. A challenge page kept that way is
	// marked blocked when it was forced as http or when escalation fell back to it.
	if challenged && pg.engine == engineHTTP && (j.req.Render == RenderHTTP || decision.Action == escalate.UseBrowser) {
		pg.markBlocked(vendor)
	}

	return p.finish(ctx, j, pg, slot)
}

// rateLimit is the outcome of escalate.DetectRateLimit for one response.
type rateLimit struct {
	limited    bool
	retryAfter time.Duration
}

// err returns the RATE_LIMITED error for a throttle response with status. The message names the wait the site asked
// for, if any, and the error carries RetryAfter so HTTP callers receive a Retry-After header.
func (r rateLimit) err(status int) error {
	return rcerr.New(rcerr.CodeRateLimited, "the site refused the request as too frequent (HTTP "+strconv.Itoa(status)+"); "+r.retryText()).
		WithRetryAfter(r.retryAfter)
}

// retryText says when to retry: after the wait the site named (rounded up to whole seconds, at least 1s), or later.
func (r rateLimit) retryText() string {
	if r.retryAfter > 0 {
		return "retry after " + (time.Duration(retryAfterSeconds(r.retryAfter)) * time.Second).String()
	}
	return "retry later"
}

// retryAfterSeconds rounds a positive duration up to whole seconds, returning at least 1.
func retryAfterSeconds(wait time.Duration) int64 {
	secs := int64(wait / time.Second)
	if wait%time.Second != 0 {
		secs++
	}
	return max(1, secs)
}

// classifyTier1 returns the escalation decision for a Tier 1 response, whether its body is a challenge page (and
// whether it carries a strong challenge marker) with the vendor name, and whether it is a throttle response. The text
// the classifiers read is a copy made here, so it does not outlive this call.
func classifyTier1(resp *fetcher.Response, j job) (escalate.Decision, bool, bool, string, rateLimit) {
	contentType := resp.Header.Get("Content-Type")
	body := htmlBody(resp.Body, contentType)
	decision := escalate.Classify(escalate.Input{
		Render:      j.req.Render,
		StatusCode:  resp.Status,
		Header:      resp.Header,
		ContentType: contentType,
		Body:        body,
	})
	challenged, vendor := escalate.DetectChallenge(resp.Status, resp.Header, body)
	strongChallenged, _ := escalate.DetectStrongChallenge(resp.Status, resp.Header, body)
	text := body
	if text == "" && isPlainText(contentType) && len(resp.Body) <= rateLimitTextBytes {
		text = string(resp.Body)
	}
	var limit rateLimit
	limit.limited, limit.retryAfter = escalate.DetectRateLimit(resp.Status, resp.Header, contentType, text, time.Now())
	return decision, challenged, strongChallenged, vendor, limit
}

// rateLimitTextBytes is the largest plain-text body that is copied for the throttle check; escalate.DetectRateLimit
// reads at most as much.
const rateLimitTextBytes = 64 << 10

// isPlainText reports whether contentType is a text/* type other than HTML.
func isPlainText(contentType string) bool {
	media := escalate.LeadingMediaType(contentType)
	return strings.HasPrefix(media, "text/") && media != "text/html"
}

// escalateSlot renders the page in the browser while keeping the per-host slot of slot, which then holds the browser
// class. When no browser can be used for an auto request, it keeps the Tier 1 page with a warning instead. Before the
// wait for a browser slot and the render, the rendered page replaces the Tier 1 body, so the body and its
// resident-body reservation are released here.
func (p *Pipeline) escalateSlot(ctx context.Context, slot *scheduler.Slot, j job, reason string, tier1 page, resp *fetcher.Response) (page, error) {
	if j.req.SkipTLSVerification {
		tier1.warning = fmt.Sprintf("browser escalation recommended (%s) but skipTlsVerification is not supported for browser rendering", reason)
		return tier1, nil
	}
	if cookieBlocksBrowser(j.req.Headers, j.target) {
		tier1.warning = fmt.Sprintf("browser escalation recommended (%s) but the caller Cookie cannot be used in the browser for this host", reason)
		return tier1, nil
	}
	if err := p.browserHeaderError(j.target, j.req.Headers); err != nil {
		tier1.warning = fmt.Sprintf("browser escalation recommended (%s) but the request headers cannot be used in the browser: %s", reason, codeFreeMessage(err))
		return tier1, nil
	}
	if err := p.browserAvailable(); err != nil {
		tier1.warning = fmt.Sprintf("browser escalation recommended (%s) but no Chromium binary found", reason)
		return tier1, nil
	}
	// The browser starts while the Tier 1 body is still held, so a launch failure can still return the Tier 1 page. The body is
	// released as soon as the start succeeds, before the browser slot is waited for and before the render.
	if err := p.startRenderer(ctx); err != nil {
		if code, _ := rcerr.CodeOf(err); code == rcerr.CodeBrowserUnavailable {
			tier1.warning = fmt.Sprintf("browser escalation recommended (%s) but the browser failed to start: %s", reason, firstLine(err.Error()))
			return tier1, nil
		}
		return page{}, err
	}
	resp.Release()
	resp.Body = nil
	tier1.body = nil
	if err := slot.SwitchClass(ctx, scheduler.ClassBrowser, j.queueTimeout); err != nil {
		return page{}, err
	}
	rr, err := p.render(ctx, renderRequest(ctx, j))
	if err != nil {
		return page{}, err
	}
	return renderedPage(j, rr, reason)
}

// startRenderer starts the browser of the renderer in advance when the renderer is a Starter. Otherwise it returns nil, and
// Render starts the browser itself.
func (p *Pipeline) startRenderer(ctx context.Context) error {
	starter, ok := p.renderer.(Starter)
	if !ok {
		return nil
	}
	return starter.Start(ctx)
}

// firstLine returns the text of s up to its first line break.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// browserOnly renders the page in the browser for a request whose options require it, then finishes it. The browser
// slot is held until the extraction budget of the rendered page is held (see finish).
func (p *Pipeline) browserOnly(ctx context.Context, j job) (*Result, error) {
	slot, err := p.sched.Acquire(ctx, scheduler.ClassBrowser, j.host, j.queueTimeout)
	if err != nil {
		return nil, err
	}
	defer slot.Release()

	rr, err := p.render(ctx, renderRequest(ctx, j))
	if err != nil {
		return nil, err
	}
	pg, err := renderedPage(j, rr, j.decision.Reason)
	if err != nil {
		return nil, err
	}
	return p.finish(ctx, j, pg, slot)
}

// render runs one browser render. It counts the attempt as an escalation right before the renderer is called, so each
// attempt counts once however many coalesced callers share it. A renderer that returns neither a result nor an error
// is an INTERNAL_ERROR. It does not release any slot: the caller holds the browser slot until its extraction budget is
// acquired.
func (p *Pipeline) render(ctx context.Context, req RenderRequest) (*RenderResult, error) {
	p.counters.IncEscalations()
	rr, err := p.renderer.Render(ctx, req)
	if err != nil {
		return nil, err
	}
	if rr == nil {
		return nil, rcerr.New(rcerr.CodeInternal, "browser renderer returned no result")
	}
	return rr, nil
}

// renderRequest builds the browser request for j. The remaining time of ctx becomes the render timeout. Media is
// blocked unless a screenshot is requested.
func renderRequest(ctx context.Context, j job) RenderRequest {
	return RenderRequest{
		URL:                j.target.String(),
		Headers:            j.req.Headers,
		Timeout:            remaining(ctx),
		WaitFor:            time.Duration(j.req.WaitFor) * time.Millisecond,
		Mobile:             j.req.Mobile,
		Screenshot:         j.formats[FormatScreenshot],
		ScreenshotFullPage: j.req.ScreenshotFullPage,
		BlockMedia:         !j.formats[FormatScreenshot],
	}
}

// renderedPage turns a browser render into a page. A challenge page that survives the browser is CHALLENGE_BLOCKED,
// and a throttle page from the browser is RATE_LIMITED. At HTTP 429, RATE_LIMITED takes precedence over weak vendor
// markers unless a strong challenge marker is present.
func renderedPage(j job, rr *RenderResult, reason string) (page, error) {
	challenged, vendor := escalate.DetectChallenge(rr.StatusCode, rr.Headers, rr.HTML)
	strongChallenged, _ := escalate.DetectStrongChallenge(rr.StatusCode, rr.Headers, rr.HTML)
	docType := renderedDocType(rr)
	limited, wait := escalate.DetectRateLimit(rr.StatusCode, rr.Headers, docType, rr.HTML, time.Now())
	if limited && (!challenged || (rr.StatusCode == http.StatusTooManyRequests && !strongChallenged)) {
		return page{}, rateLimit{limited: true, retryAfter: wait}.err(rr.StatusCode)
	}
	if challenged {
		return page{}, rcerr.New(rcerr.CodeChallengeBlocked, fmt.Sprintf("challenge page still present after browser rendering (%s)", vendor))
	}
	finalURL := j.target
	if rr.FinalURL != "" {
		u, err := url.Parse(rr.FinalURL)
		if err != nil {
			return page{}, rcerr.Wrap(rcerr.CodeFetchFailed, "parse rendered final URL", err)
		}
		// A page that the browser reached through Reddit's script check carries the check's parameters.
		finalURL = escalate.StripChallengeQuery(u)
	}
	warnings := append([]string(nil), rr.Warnings...)
	if rr.Truncated {
		warnings = append(warnings, "rendered document truncated at the browser capture size cap")
	}
	return page{
		finalURL:        finalURL,
		statusCode:      rr.StatusCode,
		contentType:     rr.ContentType,
		docType:         docType,
		body:            []byte(rr.HTML),
		engine:          engineBrowser,
		escalated:       true,
		escalatedReason: reason,
		screenshot:      rr.Screenshot,
		warning:         joinWarnings(warnings...),
		truncated:       rr.Truncated,
	}, nil
}

// renderedDocType returns the Content-Type handed to the extractor for a browser render. HTML captures always carry
// renderedContentType; non-HTML XML/RSS/Atom/SVG documents serialized directly by XMLSerializer (without a leading HTML
// doctype) keep their upstream media type.
func renderedDocType(rr *RenderResult) string {
	if strings.HasPrefix(rr.HTML, "<!DOCTYPE html>") {
		return renderedContentType
	}
	media := escalate.LeadingMediaType(rr.ContentType)
	if media == "application/xml" || media == "text/xml" ||
		(strings.HasSuffix(media, "+xml") && media != "application/xhtml+xml") {
		return rr.ContentType
	}
	return renderedContentType
}

// markRateLimited flags pg as a throttle response that a forced http request returns as fetched.
func (pg *page) markRateLimited(retryAfter time.Duration) {
	pg.blocked = true
	pg.blockReason = blockReasonRateLimited
	pg.warning = joinWarnings(pg.warning, "the site refused the request as too frequent; "+rateLimit{limited: true, retryAfter: retryAfter}.retryText()+"; the content is not the real page")
}

// blockReasonRateLimited is the blockReason of a throttle response returned by a forced http request.
const blockReasonRateLimited = "rate_limited"

// markBlocked flags pg as a challenge page detected on a forced Tier 1 response. The content is still returned.
func (pg *page) markBlocked(vendor string) {
	pg.blocked = true
	pg.blockReason = vendor
	pg.warning = joinWarnings(pg.warning, fmt.Sprintf("challenge page detected (%s); the content is not the real page", vendor))
}

// finish admits the body of pg to extraction while slot still holds the network, releases slot once the extraction
// weight is held, then extracts and shapes the requested formats. A returned page whose HTTP status is 400 or higher
// gets an "HTTP status <code>" warning unless it is already marked as a challenge page.
func (p *Pipeline) finish(ctx context.Context, j job, pg page, slot *scheduler.Slot) (*Result, error) {
	if pg.statusCode >= http.StatusBadRequest && !pg.blocked {
		pg.warning = joinWarnings(pg.warning, fmt.Sprintf("HTTP status %d", pg.statusCode))
	}
	release, err := p.admitExtract(ctx, len(pg.body))
	if err != nil {
		return nil, err
	}
	defer release()
	slot.Release()

	ex, err := p.extractDocument(ctx, extract.Document{
		URL:         pg.finalURL,
		ContentType: pg.docType,
		Body:        pg.body,
	}, extract.Options{
		OnlyMainContent:    j.req.OnlyMainContent,
		IncludeTags:        j.req.IncludeTags,
		ExcludeTags:        j.req.ExcludeTags,
		RemoveBase64Images: j.req.RemoveBase64Images,
		MaxChars:           j.maxChars,
		MaxPDFPages:        j.req.MaxPDFPages,
	})
	if err != nil {
		return nil, err
	}

	res := shape(j.formats, ex, metadata(j.target, pg, ex, j.formats))
	res.Metadata.ThinContent = isThinPage(j, pg, ex)
	if j.formats[FormatScreenshot] && len(pg.screenshot) > 0 {
		res.Screenshot = "data:image/png;base64," + base64.StdEncoding.EncodeToString(pg.screenshot)
	}
	return res, nil
}

// thinContentChars is the visible prose rune count below which an HTML page is flagged as thin.
const thinContentChars = 200

// isThinPage reports whether the extracted page is an HTML document with fewer than thinContentChars visible prose
// runes that is not already marked as a challenge or rate-limited page. A page narrowed by includeTags or excludeTags
// is never thin: the caller asked for a part of it.
func isThinPage(j job, pg page, ex *extract.Result) bool {
	if pg.blocked || len(j.req.IncludeTags) > 0 || len(j.req.ExcludeTags) > 0 {
		return false
	}
	return ex.Metadata.IsHTML && ex.Metadata.VisibleTextRunes < thinContentChars
}

// admitExtract waits for the extraction budget of a body of n bytes and returns the release that gives it back. The
// body is already downloaded, so the wait is bounded by the request deadline rather than the queue timeout, and its
// expiry is QUEUE_TIMEOUT. A cancelled caller gets ctx.Err() unchanged.
func (p *Pipeline) admitExtract(ctx context.Context, n int) (func(), error) {
	release, err := p.sched.AcquireExtract(ctx, int64(n), 0)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, rcerr.New(rcerr.CodeQueueTimeout, extractWaitMessage)
	}
	return release, err
}

// remaining returns the time left until ctx's deadline. Every scrape runs under a deadline, so the result is the
// budget for the next operation.
func remaining(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	return time.Until(deadline)
}

// htmlBody returns body as text when its media type is HTML or missing, and "" otherwise. Missing types are HTML
// to escalate.Classify, so their bodies are classified too.
func htmlBody(body []byte, contentType string) string {
	switch escalate.LeadingMediaType(contentType) {
	case "", "text/html", "application/xhtml+xml":
		return string(body)
	}
	return ""
}

// joinWarnings returns the non-empty warnings joined with "; ".
func joinWarnings(warnings ...string) string {
	kept := make([]string, 0, len(warnings))
	for _, w := range warnings {
		if w != "" {
			kept = append(kept, w)
		}
	}
	return strings.Join(kept, "; ")
}

// metadata fills the envelope fields for a completed scrape of pg.
//
// Truncated reports a cut that the caller can see: a browser capture cut at the body size cap, or a cut of a
// requested Markdown or HTML field. A cut of a field that was not requested is left out.
func metadata(target *url.URL, pg page, ex *extract.Result, formats map[string]bool) Metadata {
	return Metadata{
		Title:               ex.Metadata.Title,
		Description:         ex.Metadata.Description,
		Language:            ex.Metadata.Language,
		LastModified:        pg.lastModified,
		PublishedTime:       ex.Metadata.PublishedTime,
		ModifiedTime:        ex.Metadata.ModifiedTime,
		SourceURL:           target.String(),
		URL:                 pg.finalURL.String(),
		StatusCode:          pg.statusCode,
		HTTPError:           pg.statusCode >= http.StatusBadRequest,
		ContentType:         pg.contentType,
		Engine:              pg.engine,
		Escalated:           pg.escalated,
		EscalatedReason:     pg.escalatedReason,
		Blocked:             pg.blocked,
		BlockReason:         pg.blockReason,
		MainContentFallback: ex.Metadata.MainContentFallback,
		MainContentRatio:    ex.Metadata.MainContentRatio,
		Truncated:           pg.truncated || (formats[FormatMarkdown] && ex.Metadata.MarkdownTruncated) || (formats[FormatHTML] && ex.Metadata.HTMLTruncated),
		OriginalChars:       ex.Metadata.OriginalChars,
		Warning:             joinWarnings(pg.warning, ex.Metadata.Warning),
		PageCount:           ex.Metadata.PageCount,
	}
}

// shape copies the requested fields from ex into a new Result.
func shape(formats map[string]bool, ex *extract.Result, meta Metadata) *Result {
	res := &Result{Metadata: meta}
	if formats[FormatMarkdown] {
		res.Markdown = ex.Markdown
	}
	if formats[FormatHTML] {
		res.HTML = ex.HTML
	}
	if formats[FormatRawHTML] {
		res.RawHTML = ex.RawHTML
	}
	if formats[FormatLinks] {
		res.Links = append([]string{}, ex.Links...)
	}
	if formats[FormatImages] {
		res.Images = append([]string{}, ex.Images...)
	}
	return res
}

// headerLastModified normalizes an HTTP Last-Modified value to RFC 3339 UTC. Dynamic pages often send
// the time of the response itself, which says nothing about the content, so values within 10 minutes
// of now, values in the future and values before 1990 are dropped.
func headerLastModified(v string, now time.Time) string {
	t, err := http.ParseTime(strings.TrimSpace(v))
	if err != nil || t.Year() < 1990 || t.After(now.Add(-10*time.Minute)) {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
