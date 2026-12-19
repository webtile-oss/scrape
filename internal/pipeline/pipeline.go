// Package pipeline runs one URL through Tier 1 HTTP, escalates to the Tier 2 browser when the page needs it,
// extracts the requested formats, and shapes the result.
//
// The decision rules follow docs/ARCHITECTURE.md section 4.8. Identical in-flight requests share one execution.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime/debug"
	"time"

	"github.com/webtile-oss/scrape/internal/escalate"
	"github.com/webtile-oss/scrape/internal/extract"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/scheduler"
)

// Render modes accepted in Request.Render. The empty string means RenderAuto.
const (
	RenderAuto    = "auto"
	RenderHTTP    = "http"
	RenderBrowser = "browser"
)

// Output formats accepted in Request.Formats.
const (
	FormatMarkdown   = "markdown"
	FormatHTML       = "html"
	FormatRawHTML    = "rawHtml"
	FormatLinks      = "links"
	FormatImages     = "images"
	FormatScreenshot = "screenshot"
)

const (
	defaultTimeout  = 30 * time.Second
	defaultMaxChars = 100000
	// maxQueueTimeout caps the wait for any scheduler slot.
	maxQueueTimeout = 25 * time.Second
	// queueTimeoutReserve is the part of the request timeout that a queue wait leaves to the request's own work.
	queueTimeoutReserve = 10 * time.Second

	engineHTTP    = "http"
	engineBrowser = "browser"

	browserUnavailableMessage = "no Chrome/Chromium binary found; install one or set --browser-bin"
	extractWaitMessage        = "timed out waiting for extraction budget"
)

// Request describes one scrape.
type Request struct {
	// URL is the target address. A missing scheme means https.
	URL string
	// Render is RenderAuto, RenderHTTP, or RenderBrowser. Empty means RenderAuto.
	Render string
	// OnlyMainContent limits HTML output to the main article when one is found.
	OnlyMainContent bool
	// IncludeTags keeps only the subtrees matching these CSS selectors.
	IncludeTags []string
	// ExcludeTags removes the subtrees matching these CSS selectors.
	ExcludeTags []string
	// WaitFor is the extra wait in milliseconds. Any value above zero requires browser rendering.
	WaitFor int
	// TimeoutMs bounds the whole fetch. Zero or a negative value means 30000.
	TimeoutMs int
	// MaxChars truncates Markdown and HTML to this many runes. Zero or a negative value means 100000.
	MaxChars int
	// RemoveBase64Images drops images whose source is a data URL.
	RemoveBase64Images bool
	// SkipTLSVerification disables certificate verification for this request only. The browser cannot honour it,
	// so it is refused for any request that needs the browser.
	SkipTLSVerification bool
	// Mobile requests a mobile viewport. It requires browser rendering.
	Mobile bool
	// ScreenshotFullPage captures the whole page in the screenshot format instead of the viewport.
	ScreenshotFullPage bool
	// Headers are sent in addition to the fetcher defaults.
	Headers map[string]string
	// MaxPDFPages limits PDF text extraction. Zero means the extractor default.
	MaxPDFPages int
	// Formats lists the output fields to fill. Empty means FormatMarkdown.
	Formats []string
}

// Metadata describes one scrape. Its JSON names are the public envelope fields.
type Metadata struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Language    string `json:"language"`
	// PublishedTime and ModifiedTime are the page's own dates (RFC 3339 UTC) from its metadata; omitted when absent.
	PublishedTime string `json:"publishedTime,omitempty"`
	ModifiedTime  string `json:"modifiedTime,omitempty"`
	// LastModified is the HTTP Last-Modified header (RFC 3339 UTC) of a direct HTTP fetch; omitted when absent,
	// within 10 minutes of the fetch (dynamic pages), or when the browser rendered the page.
	LastModified string `json:"lastModified,omitempty"`
	SourceURL    string `json:"sourceURL"`
	URL          string `json:"url"`
	StatusCode   int    `json:"statusCode"`
	// HTTPError reports that the upstream response had an HTTP 4xx or 5xx error status.
	HTTPError           bool    `json:"httpError"`
	ContentType         string  `json:"contentType"`
	Engine              string  `json:"engine"`
	Escalated           bool    `json:"escalated"`
	EscalatedReason     string  `json:"escalatedReason"`
	Blocked             bool    `json:"blocked"`
	BlockReason         string  `json:"blockReason"`
	MainContentFallback bool    `json:"mainContentFallback"`
	MainContentRatio    float64 `json:"mainContentRatio"`
	Truncated           bool    `json:"truncated"`
	OriginalChars       int     `json:"originalChars"`
	// ThinContent reports an HTML page whose extracted visible prose is shorter than thinContentChars: an error page,
	// a login or consent wall, or an interstitial look like this, so the caller must not take it for the page without
	// checking.
	ThinContent bool   `json:"thinContent"`
	ElapsedMs   int64  `json:"elapsedMs"`
	Warning     string `json:"warning"`
	PageCount   int    `json:"pageCount,omitempty"`
}

// Result holds the requested output fields. Fields that were not requested stay empty.
type Result struct {
	// Markdown is the Markdown output or, for text documents, the verbatim text.
	Markdown string `json:"markdown,omitempty"`
	// HTML is the processed HTML output.
	HTML string `json:"html,omitempty"`
	// RawHTML is the original body.
	RawHTML string `json:"rawHtml,omitempty"`
	// Links are the absolute http and https links of the processed document.
	Links []string `json:"links,omitempty"`
	// Images are the absolute http and https image sources of the processed document.
	Images []string `json:"images,omitempty"`
	// Screenshot is a "data:image/png;base64," URI of the page, or empty when no screenshot was taken.
	Screenshot string `json:"screenshot,omitempty"`
	// Metadata describes the scrape.
	Metadata Metadata `json:"metadata"`
}

// Options configures a Pipeline built by NewWithOptions.
type Options struct {
	// Fetcher performs the Tier 1 fetches. It is required.
	Fetcher *fetcher.Fetcher
	// Renderer renders pages for Tier 2. Nil means no browser is available.
	Renderer Renderer
	// Scheduler admits the HTTP, browser, and extraction work. Nil means scheduler.New(scheduler.Config{}).
	Scheduler *scheduler.Scheduler
	// Counters records the scrape outcomes. Nil means new counters.
	Counters *metrics.Counters
}

// Pipeline runs scrapes through one fetcher, one scheduler, and an optional browser renderer. It is safe for
// concurrent use when its fetcher and renderer are.
type Pipeline struct {
	fetcher  *fetcher.Fetcher
	renderer Renderer
	sched    *scheduler.Scheduler
	counters *metrics.Counters
	// extractDocument runs the extractor. NewWithOptions sets it to extract.Extract; tests replace it to observe
	// extraction.
	extractDocument func(context.Context, extract.Document, extract.Options) (*extract.Result, error)
	// group coalesces identical in-flight scrapes.
	group scheduler.Group[*Result]
}

// NewWithOptions returns a Pipeline configured by opts. Nil optional fields take their defaults.
func NewWithOptions(opts Options) *Pipeline {
	p := &Pipeline{
		fetcher:         opts.Fetcher,
		renderer:        opts.Renderer,
		sched:           opts.Scheduler,
		counters:        opts.Counters,
		extractDocument: extract.Extract,
	}
	if p.sched == nil {
		p.sched = scheduler.New(scheduler.Config{})
	}
	if p.counters == nil {
		p.counters = new(metrics.Counters)
	}
	return p
}

// Counters returns the counters this Pipeline reports into.
func (p *Pipeline) Counters() *metrics.Counters {
	return p.counters
}

// Scheduler returns the scheduler that admits this Pipeline's work.
func (p *Pipeline) Scheduler() *scheduler.Scheduler {
	return p.sched
}

// Gauges returns the current slot usage, the configured limits, and whether a browser process is running.
func (p *Pipeline) Gauges() metrics.Gauges {
	st := p.sched.Stats()
	lim := p.sched.Limits()
	return metrics.Gauges{
		ActiveHTTP:     st.ActiveHTTP,
		MaxHTTP:        lim.MaxHTTP,
		ActiveBrowser:  st.ActiveBrowser,
		MaxBrowser:     lim.MaxBrowser,
		BrowserRunning: p.renderer != nil && p.renderer.Running(),
	}
}

// Scrape fetches req.URL, escalates to the browser when required, extracts the requested formats, and returns
// them with metadata.
//
// It returns UNSUPPORTED_FORMAT for an unknown format, INVALID_REQUEST for skipTlsVerification with a browser
// path, for a caller header or Cookie that the browser cannot use on a request that must use the browser, or for render
// "http" combined with waitFor, mobile or a screenshot, BROWSER_UNAVAILABLE when a browser is required but cannot be
// launched, CHALLENGE_BLOCKED when the browser still sees a challenge page, and the fetcher, scheduler, and extractor
// codes for other failures. A context deadline that is not already a webtile-scrape error is reported as UPSTREAM_TIMEOUT.
func (p *Pipeline) Scrape(ctx context.Context, req Request) (*Result, error) {
	start := time.Now()
	p.counters.IncScrapes()

	j, err := p.plan(req)
	if err != nil {
		p.counters.IncErrors()
		return nil, err
	}
	shared, err := p.run(ctx, j)
	if err != nil {
		return nil, upstreamTimeout(err)
	}

	// The shared result is read-only, so this caller takes its own copy and sets its own elapsed time.
	res := *shared
	res.Metadata.ElapsedMs = time.Since(start).Milliseconds()
	return &res, nil
}

// job is one validated scrape: the request, its resolved target, and its budgets.
type job struct {
	req          Request
	target       *url.URL
	formats      map[string]bool
	decision     escalate.Decision
	host         string
	timeout      time.Duration
	queueTimeout time.Duration
	maxChars     int
}

// plan validates req, decides the first tier, and resolves the target and budgets. Its errors belong to this call
// alone, because they are raised before the coalescing group.
func (p *Pipeline) plan(req Request) (job, error) {
	formats, err := requestedFormats(req.Formats)
	if err != nil {
		return job{}, err
	}
	decision, err := firstDecision(req, formats)
	if err != nil {
		return job{}, err
	}
	if decision.Action == escalate.UseBrowser {
		if req.SkipTLSVerification {
			return job{}, rcerr.New(rcerr.CodeInvalidRequest, "skipTlsVerification is not supported for browser rendering")
		}
		if err := p.browserAvailable(); err != nil {
			return job{}, err
		}
	}

	target, err := netutil.NormalizeURL(req.URL)
	if err != nil {
		return job{}, err
	}
	if decision.Action == escalate.UseBrowser {
		if cookieBlocksBrowser(req.Headers, target) {
			return job{}, rcerr.New(rcerr.CodeInvalidRequest, cookieHostMessage)
		}
		if err := p.browserHeaderError(target, req.Headers); err != nil {
			return job{}, err
		}
	}

	timeout := defaultTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	maxChars := defaultMaxChars
	if req.MaxChars > 0 {
		maxChars = req.MaxChars
	}
	return job{
		req:          req,
		target:       target,
		formats:      formats,
		decision:     decision,
		host:         scheduler.HostKey(target),
		timeout:      timeout,
		queueTimeout: queueTimeoutFor(timeout),
		maxChars:     maxChars,
	}, nil
}

// run executes j through the coalescing group. The execution that serves the callers counts its own outcome once, so
// identical in-flight callers that share one result count one error or one blocked page. A panic in the execution is
// counted as the INTERNAL_ERROR it becomes. A caller that leaves the group early gets ctx.Err() and has no outcome of
// its own.
func (p *Pipeline) run(ctx context.Context, j job) (*Result, error) {
	res, _, err := p.group.Do(ctx, j.keyParts().Key(), func(execCtx context.Context) (res *Result, err error) {
		// The count is deferred so that a panic, which skips the code after a call, is still counted once.
		defer func() {
			if r := recover(); r != nil {
				res, err = nil, panicFailure(r)
			}
			if err != nil {
				err = upstreamTimeout(err)
			}
			p.countOutcome(res, err)
		}()
		return p.execute(execCtx, j)
	})
	return res, err
}

// panicFailure logs a recovered panic of a scrape with its stack to stderr and returns it as INTERNAL_ERROR.
func panicFailure(r any) error {
	slog.Error("scrape panicked", "panic", r, "stack", string(debug.Stack()))
	return rcerr.Wrap(rcerr.CodeInternal, "scrape panicked", fmt.Errorf("panic: %v", r))
}

// countOutcome counts the outcome of one execution: a failed execution is an error, and a blocked page is counted as
// blocked whether it is returned or fails with CHALLENGE_BLOCKED.
func (p *Pipeline) countOutcome(res *Result, err error) {
	if err != nil {
		p.counters.IncErrors()
		if code, _ := rcerr.CodeOf(err); code == rcerr.CodeChallengeBlocked || code == rcerr.CodeRateLimited {
			p.counters.IncBlocked()
		}
		return
	}
	if res.Metadata.Blocked {
		p.counters.IncBlocked()
	}
}

// execute runs the scrape under the request timeout, on the tier chosen by the first decision.
func (p *Pipeline) execute(ctx context.Context, j job) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, j.timeout)
	defer cancel()
	if j.decision.Action == escalate.UseBrowser {
		return p.browserOnly(ctx, j)
	}
	return p.tier1(ctx, j)
}

// keyParts returns the coalescing key fields of j. Equivalent requests produce equal parts: the render mode,
// the timeout, and the max-chars default are normalized, and the formats are the validated set.
func (j job) keyParts() scheduler.KeyParts {
	render := j.req.Render
	if render == "" {
		render = RenderAuto
	}
	return scheduler.KeyParts{
		URL:                j.target.String(),
		Render:             render,
		OnlyMain:           j.req.OnlyMainContent,
		RemoveBase64:       j.req.RemoveBase64Images,
		SkipTLS:            j.req.SkipTLSVerification,
		Mobile:             j.req.Mobile,
		ScreenshotFullPage: j.req.ScreenshotFullPage,
		WaitFor:            j.req.WaitFor,
		MaxChars:           j.maxChars,
		MaxPDFPages:        j.req.MaxPDFPages,
		TimeoutMs:          int(j.timeout / time.Millisecond),
		Formats:            formatNames(j.formats),
		IncludeTags:        j.req.IncludeTags,
		ExcludeTags:        j.req.ExcludeTags,
		Headers:            j.req.Headers,
	}
}

// formatNames returns the names of the formats in set, in no particular order.
func formatNames(set map[string]bool) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	return names
}

// requestedFormats validates formats and returns them as a set. Empty formats mean markdown only.
func requestedFormats(formats []string) (map[string]bool, error) {
	if len(formats) == 0 {
		return map[string]bool{FormatMarkdown: true}, nil
	}
	set := make(map[string]bool, len(formats))
	for _, f := range formats {
		switch f {
		case FormatMarkdown, FormatHTML, FormatRawHTML, FormatLinks, FormatImages, FormatScreenshot:
			set[f] = true
		default:
			return nil, rcerr.New(rcerr.CodeUnsupportedFormat, fmt.Sprintf("unsupported format %q", f))
		}
	}
	return set, nil
}

// firstDecision rejects unknown render modes and classifies req by its options alone, before any response exists.
func firstDecision(req Request, formats map[string]bool) (escalate.Decision, error) {
	switch req.Render {
	case "", RenderAuto, RenderBrowser:
	case RenderHTTP:
		if req.WaitFor > 0 || req.Mobile || formats[FormatScreenshot] {
			return escalate.Decision{}, rcerr.New(rcerr.CodeInvalidRequest, `render "http" cannot be combined with waitFor, mobile or screenshot`)
		}
	default:
		return escalate.Decision{}, fmt.Errorf("pipeline: unknown render mode %q", req.Render)
	}
	return escalate.Classify(escalate.Input{
		Render:     req.Render,
		WaitFor:    req.WaitFor,
		Screenshot: formats[FormatScreenshot],
		Mobile:     req.Mobile,
	}), nil
}

// browserAvailable returns nil when the renderer can launch a browser. Otherwise it returns BROWSER_UNAVAILABLE.
func (p *Pipeline) browserAvailable() error {
	if p.renderer == nil {
		return rcerr.New(rcerr.CodeBrowserUnavailable, browserUnavailableMessage)
	}
	if err := p.renderer.Available(); err != nil {
		return rcerr.Wrap(rcerr.CodeBrowserUnavailable, browserUnavailableMessage, err)
	}
	return nil
}

// queueTimeoutFor returns the bound on every scheduler wait of a scrape with the given timeout:
// min(25 s, max(40% of timeout, timeout - 10 s)). The 10 seconds keep a request from entering a slow browser queue with
// too little time left to render.
func queueTimeoutFor(timeout time.Duration) time.Duration {
	return min(maxQueueTimeout, max(timeout*2/5, timeout-queueTimeoutReserve))
}

// upstreamTimeout maps a context deadline that is not already a webtile-scrape error to UPSTREAM_TIMEOUT.
func upstreamTimeout(err error) error {
	if _, ok := rcerr.CodeOf(err); ok || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return rcerr.Wrap(rcerr.CodeUpstreamTimeout, "scrape timed out", err)
}
