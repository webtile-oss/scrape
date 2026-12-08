package pipeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestScrapeEscalation covers the Tier 1 and Tier 2 decisions of docs/ARCHITECTURE.md section 4.3 with a fake
// renderer.
func TestScrapeEscalation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		path          string
		req           Request
		renderer      *fakeRenderer
		wantCode      rcerr.Code
		wantEngine    string
		wantEscalated bool
		wantReason    string
		wantRenders   int64
		wantBlocked   bool
		wantBlockWhy  string
		wantWarning   string
	}{
		{
			name:       "static page stays on tier 1",
			path:       "/page",
			renderer:   &fakeRenderer{},
			wantEngine: "http",
		},
		{
			name:          "spa shell escalates to the browser",
			path:          "/spa",
			renderer:      &fakeRenderer{},
			wantEngine:    "browser",
			wantEscalated: true,
			wantReason:    "spa_shell",
			wantRenders:   1,
		},
		{
			name:        "spa shell without a renderer returns tier 1 with a warning",
			path:        "/spa",
			wantEngine:  "http",
			wantWarning: "browser escalation recommended (spa_shell) but no Chromium binary found",
		},
		{
			name:        "spa shell with an unavailable browser returns tier 1 with a warning",
			path:        "/spa",
			renderer:    &fakeRenderer{available: errFakeUnavailable},
			wantEngine:  "http",
			wantWarning: "browser escalation recommended (spa_shell) but no Chromium binary found",
		},
		{
			name:        "spa shell with skipTlsVerification returns tier 1 with a warning",
			path:        "/spa",
			req:         Request{SkipTLSVerification: true},
			renderer:    &fakeRenderer{},
			wantEngine:  "http",
			wantWarning: "browser escalation recommended (spa_shell) but skipTlsVerification is not supported for browser rendering",
		},
		{
			name:        "forced browser without a renderer",
			path:        "/page",
			req:         Request{Render: RenderBrowser},
			wantCode:    rcerr.CodeBrowserUnavailable,
			wantRenders: 0,
		},
		{
			name:          "forced browser renders",
			path:          "/page",
			req:           Request{Render: RenderBrowser},
			renderer:      &fakeRenderer{},
			wantEngine:    "browser",
			wantEscalated: true,
			wantReason:    "browser_option_required",
			wantRenders:   1,
		},
		{
			name:        "forced browser with a challenge that persists",
			path:        "/page",
			req:         Request{Render: RenderBrowser},
			renderer:    &fakeRenderer{render: challengeRender},
			wantCode:    rcerr.CodeChallengeBlocked,
			wantRenders: 1,
		},
		{
			name:         "forced http accepts a challenge page and marks it blocked",
			path:         "/challenge",
			req:          Request{Render: RenderHTTP},
			renderer:     &fakeRenderer{},
			wantEngine:   "http",
			wantBlocked:  true,
			wantBlockWhy: "cloudflare",
			wantWarning:  "challenge page detected (cloudflare); the content is not the real page",
		},
		{
			name:        "challenge page that persists after the browser",
			path:        "/challenge",
			renderer:    &fakeRenderer{render: challengeRender},
			wantCode:    rcerr.CodeChallengeBlocked,
			wantRenders: 1,
		},
		{
			name:          "challenge page that the browser clears",
			path:          "/challenge",
			renderer:      &fakeRenderer{},
			wantEngine:    "browser",
			wantEscalated: true,
			wantReason:    "challenge_detected",
			wantRenders:   1,
		},
		{
			name:         "auto challenge page without a renderer is marked blocked",
			path:         "/challenge",
			wantEngine:   "http",
			wantBlocked:  true,
			wantBlockWhy: "cloudflare",
			wantWarning:  "browser escalation recommended (challenge_detected) but no Chromium binary found; challenge page detected (cloudflare); the content is not the real page",
		},
		{
			name:         "auto challenge page with skipTlsVerification is marked blocked",
			path:         "/challenge",
			req:          Request{SkipTLSVerification: true},
			renderer:     &fakeRenderer{},
			wantEngine:   "http",
			wantBlocked:  true,
			wantBlockWhy: "cloudflare",
			wantWarning:  "browser escalation recommended (challenge_detected) but skipTlsVerification is not supported for browser rendering; challenge page detected (cloudflare); the content is not the real page",
		},
		{
			name:     "render http with waitFor",
			path:     "/page",
			req:      Request{Render: RenderHTTP, WaitFor: 500},
			wantCode: rcerr.CodeInvalidRequest,
		},
		{
			name:     "render http with mobile",
			path:     "/page",
			req:      Request{Render: RenderHTTP, Mobile: true},
			wantCode: rcerr.CodeInvalidRequest,
		},
		{
			name:     "render http with a screenshot format",
			path:     "/page",
			req:      Request{Render: RenderHTTP, Formats: []string{FormatScreenshot}},
			wantCode: rcerr.CodeInvalidRequest,
		},
		{
			name:     "skipTlsVerification with a forced browser",
			path:     "/page",
			req:      Request{Render: RenderBrowser, SkipTLSVerification: true},
			renderer: &fakeRenderer{},
			wantCode: rcerr.CodeInvalidRequest,
		},
		{
			name:     "skipTlsVerification with WaitFor",
			path:     "/page",
			req:      Request{WaitFor: 500, SkipTLSVerification: true},
			renderer: &fakeRenderer{},
			wantCode: rcerr.CodeInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := newSite(t)
			opts := Options{}
			if tt.renderer != nil {
				opts.Renderer = tt.renderer
			}
			p := newRoutingPipeline(t, srv.srv, opts)

			req := tt.req
			req.URL = "http://ok.test" + tt.path
			res, err := p.Scrape(context.Background(), req)
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
				if res != nil {
					t.Fatalf("Scrape() result = %+v, want nil with error", res)
				}
			} else if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}

			if tt.renderer != nil && tt.renderer.calls.Load() != tt.wantRenders {
				t.Fatalf("renderer calls = %d, want %d", tt.renderer.calls.Load(), tt.wantRenders)
			}
			if tt.wantCode != "" {
				return
			}

			m := res.Metadata
			if m.Engine != tt.wantEngine {
				t.Fatalf("Engine = %q, want %q", m.Engine, tt.wantEngine)
			}
			if m.Escalated != tt.wantEscalated || m.EscalatedReason != tt.wantReason {
				t.Fatalf("escalated/reason = %t/%q, want %t/%q", m.Escalated, m.EscalatedReason, tt.wantEscalated, tt.wantReason)
			}
			if m.Blocked != tt.wantBlocked || m.BlockReason != tt.wantBlockWhy {
				t.Fatalf("blocked/reason = %t/%q, want %t/%q", m.Blocked, m.BlockReason, tt.wantBlocked, tt.wantBlockWhy)
			}
			if tt.wantWarning != "" && m.Warning != tt.wantWarning {
				t.Fatalf("Warning = %q, want %q", m.Warning, tt.wantWarning)
			}
			if tt.wantWarning == "" && m.Warning != "" {
				t.Fatalf("Warning = %q, want none", m.Warning)
			}
		})
	}
}

// TestScrapeHTTPStatusWarning checks the "HTTP status <code>" warning on returned pages: 400 and higher gets it, and
// successful statuses and challenge pages do not.
func TestScrapeHTTPStatusWarning(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		path        string
		req         Request
		renderer    *fakeRenderer
		wantStatus  int
		wantEngine  string
		wantBlocked bool
		wantWarning string
	}{
		{
			name:        "404 page on tier 1 keeps content with a warning",
			path:        "/missing",
			req:         Request{Render: RenderHTTP},
			wantStatus:  http.StatusNotFound,
			wantEngine:  "http",
			wantWarning: "HTTP status 404",
		},
		{
			name:       "200 page has no warning",
			path:       "/page",
			req:        Request{Render: RenderHTTP},
			wantStatus: http.StatusOK,
			wantEngine: "http",
		},
		{
			name:        "403 challenge page keeps only its challenge warning",
			path:        "/challenge-403",
			req:         Request{Render: RenderHTTP},
			wantStatus:  http.StatusForbidden,
			wantEngine:  "http",
			wantBlocked: true,
			wantWarning: "challenge page detected (cloudflare); the content is not the real page",
		},
		{
			name:        "404 page rendered in the browser keeps the warning",
			path:        "/spa",
			req:         Request{Render: RenderBrowser},
			renderer:    &fakeRenderer{render: notFoundRender},
			wantStatus:  http.StatusNotFound,
			wantEngine:  "browser",
			wantWarning: "HTTP status 404",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := newSite(t)
			opts := Options{}
			if tt.renderer != nil {
				opts.Renderer = tt.renderer
			}
			p := newRoutingPipeline(t, srv.srv, opts)

			req := tt.req
			req.URL = "http://ok.test" + tt.path
			res, err := p.Scrape(context.Background(), req)
			if err != nil {
				t.Fatalf("Scrape() error = %v, want the page returned", err)
			}
			m := res.Metadata
			if m.StatusCode != tt.wantStatus || m.Engine != tt.wantEngine || m.Blocked != tt.wantBlocked {
				t.Fatalf("statusCode/engine/blocked = %d/%q/%t, want %d/%q/%t", m.StatusCode, m.Engine, m.Blocked, tt.wantStatus, tt.wantEngine, tt.wantBlocked)
			}
			if m.Warning != tt.wantWarning {
				t.Fatalf("Warning = %q, want %q", m.Warning, tt.wantWarning)
			}
		})
	}
}

// notFoundRender returns the article with status 404, as a browser shows for a missing page.
func notFoundRender(_ context.Context, req RenderRequest) (*RenderResult, error) {
	return &RenderResult{FinalURL: req.URL, StatusCode: http.StatusNotFound, ContentType: "text/html; charset=utf-8", HTML: articlePage}, nil
}

// TestScrapeEscalatedContent checks that a browser-rendered page is extracted from the rendered HTML.
func TestScrapeEscalatedContent(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	renderer := &fakeRenderer{render: func(_ context.Context, req RenderRequest) (*RenderResult, error) {
		return &RenderResult{
			FinalURL:    req.URL + "/final",
			StatusCode:  200,
			ContentType: "text/html; charset=utf-8",
			HTML:        articlePage,
		}, nil
	}}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer})

	res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/spa"})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if !strings.Contains(res.Markdown, "Heading One") {
		t.Fatalf("Markdown = %q, want the rendered heading", res.Markdown)
	}
	if res.Metadata.URL != "http://ok.test/spa/final" {
		t.Fatalf("URL = %q, want the rendered final URL", res.Metadata.URL)
	}
	if res.Metadata.ContentType != "text/html; charset=utf-8" || res.Metadata.StatusCode != 200 {
		t.Fatalf("contentType/statusCode = %q/%d, want the rendered values", res.Metadata.ContentType, res.Metadata.StatusCode)
	}
	if res.Metadata.Title != "Example Title" {
		t.Fatalf("Title = %q, want the rendered title", res.Metadata.Title)
	}
}

// TestScrapeBrowserRequestFlags checks what the browser render is asked for.
func TestScrapeBrowserRequestFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		req        Request
		wantMobile bool
		wantWait   bool
		wantShot   bool
		wantBlock  bool
	}{
		{
			name:      "markdown blocks media",
			req:       Request{Render: RenderBrowser},
			wantBlock: true,
		},
		{
			name:       "mobile with waitFor",
			req:        Request{WaitFor: 500, Mobile: true},
			wantMobile: true,
			wantWait:   true,
			wantBlock:  true,
		},
		{
			name:     "screenshot keeps media",
			req:      Request{Render: RenderBrowser, Formats: []string{FormatScreenshot}},
			wantShot: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := newSite(t)
			renderer := &fakeRenderer{}
			p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer})

			req := tt.req
			req.URL = "http://ok.test/page"
			if _, err := p.Scrape(context.Background(), req); err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			got := renderer.lastRequest(t)
			if got.Mobile != tt.wantMobile || got.Screenshot != tt.wantShot || got.BlockMedia != tt.wantBlock {
				t.Fatalf("render mobile/screenshot/blockMedia = %t/%t/%t, want %t/%t/%t",
					got.Mobile, got.Screenshot, got.BlockMedia, tt.wantMobile, tt.wantShot, tt.wantBlock)
			}
			if tt.wantWait != (got.WaitFor > 0) {
				t.Fatalf("WaitFor = %v, want waiting %t", got.WaitFor, tt.wantWait)
			}
			if got.Timeout <= 0 {
				t.Fatalf("Timeout = %v, want the remaining request time", got.Timeout)
			}
		})
	}
}

// TestScrapeScreenshotDataURI checks that a requested screenshot is returned as a PNG data URI.
func TestScrapeScreenshotDataURI(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	renderer := &fakeRenderer{render: func(_ context.Context, req RenderRequest) (*RenderResult, error) {
		return &RenderResult{FinalURL: req.URL, StatusCode: 200, ContentType: "text/html", HTML: articlePage, Screenshot: png}, nil
	}}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer})

	res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page", Render: RenderBrowser, Formats: []string{FormatScreenshot}})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	const want = "data:image/png;base64,iVBORw0KGgo="
	if res.Screenshot != want {
		t.Fatalf("Screenshot = %q, want %q", res.Screenshot, want)
	}

	res, err = p.Scrape(context.Background(), Request{URL: "http://ok.test/page", Render: RenderBrowser})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if res.Screenshot != "" {
		t.Fatalf("Screenshot = %q, want none when not requested", res.Screenshot)
	}
}

// errFakeUnavailable is the Available error of a renderer whose browser binary is missing.
var errFakeUnavailable = rcerr.New(rcerr.CodeBrowserUnavailable, "no binary")

// challengeRender returns a challenge page with status 200, as a browser shows when a challenge persists.
func challengeRender(_ context.Context, req RenderRequest) (*RenderResult, error) {
	return &RenderResult{FinalURL: req.URL, StatusCode: 200, ContentType: "text/html; charset=utf-8", HTML: challengePage}, nil
}

// TestRenderedPageWarnings checks that a render's warnings and truncation join the page warning.
func TestRenderedPageWarnings(t *testing.T) {
	t.Parallel()

	target, err := url.Parse("http://ok.test/page")
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	html := "<html><body>rendered</body></html>"
	tests := []struct {
		name string
		rr   *RenderResult
		want string
	}{
		{name: "no warnings", rr: &RenderResult{HTML: html}, want: ""},
		{name: "clipped screenshot", rr: &RenderResult{HTML: html, Warnings: []string{"screenshot clipped to 800x15000 CSS px"}}, want: "screenshot clipped to 800x15000 CSS px"},
		{
			name: "truncated document",
			rr:   &RenderResult{HTML: html, Truncated: true},
			want: "rendered document truncated at the browser capture size cap",
		},
		{
			name: "both warnings keep their order",
			rr:   &RenderResult{HTML: html, Warnings: []string{"screenshot exceeds 24 MiB and was omitted"}, Truncated: true},
			want: "screenshot exceeds 24 MiB and was omitted; rendered document truncated at the browser capture size cap",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pg, err := renderedPage(job{target: target}, tt.rr, "test")
			if err != nil {
				t.Fatalf("renderedPage() error = %v", err)
			}
			if pg.warning != tt.want {
				t.Fatalf("warning = %q, want %q", pg.warning, tt.want)
			}
		})
	}
}

// spaShellBody returns a client-rendered shell of at least size bytes: the spaShellPage markup with comment padding
// that holds no visible text. Each comment is far below the classifier's token cap.
func spaShellBody(size int) string {
	const (
		head = `<!doctype html><html><head><title>App</title></head><body><div id="root"></div><script src="/app.js"></script>`
		tail = `</body></html>`
	)
	filler := "<!--" + strings.Repeat("pad ", 256) + "-->"
	var b strings.Builder
	b.WriteString(head)
	for b.Len()+len(tail) < size {
		b.WriteString(filler)
	}
	b.WriteString(tail)
	return b.String()
}

// heapAfterGC returns the live heap after two collections, so bytes that are only garbage do not count.
func heapAfterGC() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// TestEscalationReleasesTier1BodyBeforeRender checks that a 10 MiB Tier 1 shell is no longer held while the browser
// renders the page. The renderer measures the live heap during the render. A run whose renderer keeps a copy of the
// body, which is what the old pipeline held through the render, must show at least 8 MiB more live heap than a run
// that keeps nothing.
func TestEscalationReleasesTier1BodyBeforeRender(t *testing.T) {
	const shellSize = 10 << 20
	body := spaShellBody(shellSize)
	mux := http.NewServeMux()
	mux.HandleFunc("/spa", func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusOK, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// measure scrapes the shell once and returns the live heap growth observed during the render. keep makes the
	// renderer hold a copy of the body during the render.
	measure := func(t *testing.T, keep bool) uint64 {
		t.Helper()
		var (
			during uint64
			kept   []byte
		)
		renderer := &fakeRenderer{render: func(ctx context.Context, req RenderRequest) (*RenderResult, error) {
			if keep {
				kept = []byte(body)
			}
			during = heapAfterGC()
			runtime.KeepAlive(kept)
			return articleRender(ctx, req)
		}}
		p := newRoutingPipeline(t, srv, Options{Renderer: renderer})

		before := heapAfterGC()
		res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/spa"})
		if err != nil {
			t.Fatalf("Scrape() error = %v", err)
		}
		if res.Metadata.Engine != engineBrowser || res.Metadata.EscalatedReason != "spa_shell" {
			t.Fatalf("engine/reason = %q/%q, want the browser render of a spa_shell", res.Metadata.Engine, res.Metadata.EscalatedReason)
		}
		if during < before {
			return 0
		}
		return during - before
	}

	withCopy := measure(t, true)
	withoutCopy := measure(t, false)
	t.Logf("live heap growth during render: with retained copy %d bytes, without %d bytes", withCopy, withoutCopy)
	// The measurement must see a 10 MiB copy held through the render, or the bound below proves nothing.
	if withCopy < withoutCopy+(8<<20) {
		t.Fatalf("live heap with a retained copy = %d bytes, without = %d bytes: difference below 8 MiB", withCopy, withoutCopy)
	}
	// The pipeline itself must not keep the Tier 1 body alive through the render.
	if withoutCopy >= 8<<20 {
		t.Fatalf("live heap during render = %d bytes over the start, want under 8 MiB: the Tier 1 body is still retained", withoutCopy)
	}
}

// TestScrapeRenderedTruncationReachesMetadata checks that a document the browser cut at its capture size cap sets
// Metadata.Truncated and the capture warning, and that a whole document sets neither.
func TestScrapeRenderedTruncationReachesMetadata(t *testing.T) {
	t.Parallel()

	const captureWarning = "rendered document truncated at the browser capture size cap"
	tests := []struct {
		name      string
		truncated bool
	}{
		{name: "cut capture sets the flag and the warning", truncated: true},
		{name: "whole capture sets neither", truncated: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := newSite(t)
			renderer := &fakeRenderer{render: func(_ context.Context, req RenderRequest) (*RenderResult, error) {
				return &RenderResult{
					FinalURL:    req.URL,
					StatusCode:  http.StatusOK,
					ContentType: "text/html; charset=utf-8",
					HTML:        articlePage,
					Truncated:   tt.truncated,
				}, nil
			}}
			p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer})

			res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page", Render: RenderBrowser})
			if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			if res.Metadata.Truncated != tt.truncated {
				t.Fatalf("Metadata.Truncated = %t, want %t", res.Metadata.Truncated, tt.truncated)
			}
			if got := strings.Contains(res.Metadata.Warning, captureWarning); got != tt.truncated {
				t.Fatalf("Warning = %q, want the capture warning %t", res.Metadata.Warning, tt.truncated)
			}
		})
	}
}

// redditThreadPath is the thread address that the Reddit tests request on www.reddit.com.
const redditThreadPath = "/r/examplesub/comments/abc123/is_the_gopher_a_good_mascot/"

// redditScriptCheckPage is the shape of the page Reddit answers a plain HTTP client with: a page titled "Reddit"
// whose script fills a hidden form and submits it.
const redditScriptCheckPage = `<!DOCTYPE html><html lang="en"><head><title>Reddit</title>
<script>document.addEventListener("DOMContentLoaded",function(){document.forms[0].requestSubmit()});</script></head>
<body><main><div class="logo"></div></main><form hidden method="GET" action="` + redditThreadPath + `">
<input type="hidden" name="solution" /><input type="hidden" name="js_challenge" value="1"/>
<input type="hidden" name="jsc_token" value="0123abcd"/></form></body></html>`

// redditCaptchaPage is the shape of Reddit's CAPTCHA page, which a browser can be shown instead of the thread.
const redditCaptchaPage = `<!DOCTYPE html><html><head><title>Reddit - Prove your humanity</title></head>
<body><h1>Prove your humanity</h1><p>Complete the challenge below and let us know you are a real person.</p>
<form method="POST"><div class="g-recaptcha"></div></form></body></html>`

// TestScrapeRedditThread checks a Reddit thread end to end: the script check that plain HTTP receives escalates to
// the browser, a rendered thread becomes the clean thread article, and a CAPTCHA page from the browser is reported as
// blocked instead of being returned as the thread.
func TestScrapeRedditThread(t *testing.T) {
	t.Parallel()

	thread, err := os.ReadFile("../extract/testdata/reddit/thread.html")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	renderPage := func(body string) func(context.Context, RenderRequest) (*RenderResult, error) {
		return func(_ context.Context, req RenderRequest) (*RenderResult, error) {
			return &RenderResult{FinalURL: req.URL, StatusCode: http.StatusOK, ContentType: "text/html; charset=utf-8", HTML: body}, nil
		}
	}
	tests := []struct {
		name         string
		req          Request
		renderer     *fakeRenderer
		wantCode     rcerr.Code
		wantEngine   string
		wantBlocked  bool
		wantMarkdown []string
		wantWarning  string
	}{
		{
			name: "script check escalates and the rendered thread is cleaned",
			req:  Request{OnlyMainContent: true},
			renderer: &fakeRenderer{render: func(_ context.Context, req RenderRequest) (*RenderResult, error) {
				// The browser lands on the thread with the script check's parameters in the address.
				return &RenderResult{
					FinalURL:   req.URL + "?solution=ab&js_challenge=1&jsc_token=cd&jsc_orig_r=",
					StatusCode: http.StatusOK, ContentType: "text/html; charset=utf-8", HTML: string(thread),
				}, nil
			}},
			wantEngine:   engineBrowser,
			wantMarkdown: []string{"# Is the gopher a good mascot?", "- **u/lily\\_pad** · 42 points · 2026-03-04", "4 of 7 comments"},
		},
		{
			name:     "captcha page after the browser is blocked",
			req:      Request{OnlyMainContent: true},
			renderer: &fakeRenderer{render: renderPage(redditCaptchaPage)},
			wantCode: rcerr.CodeChallengeBlocked,
		},
		{
			name:     "script check that persists after the browser is blocked",
			req:      Request{OnlyMainContent: true},
			renderer: &fakeRenderer{render: renderPage(redditScriptCheckPage)},
			wantCode: rcerr.CodeChallengeBlocked,
		},
		{
			name:        "forced http returns the script check marked blocked",
			req:         Request{OnlyMainContent: true, Render: RenderHTTP},
			wantEngine:  engineHTTP,
			wantBlocked: true,
			wantWarning: "challenge page detected (reddit); the content is not the real page",
		},
		{
			name:        "script check without a browser is marked blocked",
			req:         Request{OnlyMainContent: true},
			wantEngine:  engineHTTP,
			wantBlocked: true,
			wantWarning: "browser escalation recommended (challenge_detected) but no Chromium binary found; challenge page detected (reddit); the content is not the real page",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeHTML(w, http.StatusOK, redditScriptCheckPage)
			}))
			t.Cleanup(srv.Close)
			opts := Options{}
			if tt.renderer != nil {
				opts.Renderer = tt.renderer
			}
			p := newRoutingPipeline(t, srv, opts)

			req := tt.req
			req.URL = "http://www.reddit.com" + redditThreadPath
			res, err := p.Scrape(context.Background(), req)
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			m := res.Metadata
			if m.Engine != tt.wantEngine || m.Blocked != tt.wantBlocked {
				t.Fatalf("engine/blocked = %q/%t, want %q/%t", m.Engine, m.Blocked, tt.wantEngine, tt.wantBlocked)
			}
			if tt.wantBlocked && m.BlockReason != "reddit" {
				t.Fatalf("BlockReason = %q, want reddit", m.BlockReason)
			}
			if tt.wantEngine == engineBrowser && (!m.Escalated || m.EscalatedReason != "challenge_detected") {
				t.Fatalf("escalated/reason = %t/%q, want true/challenge_detected", m.Escalated, m.EscalatedReason)
			}
			if want := "http://www.reddit.com" + redditThreadPath; m.URL != want {
				t.Fatalf("URL = %q, want %q without the script check's parameters", m.URL, want)
			}
			if m.Warning != tt.wantWarning {
				t.Fatalf("Warning = %q, want %q", m.Warning, tt.wantWarning)
			}
			for _, want := range tt.wantMarkdown {
				if !strings.Contains(res.Markdown, want) {
					t.Fatalf("Markdown lacks %q; Markdown:\n%s", want, res.Markdown)
				}
			}
		})
	}
}

// TestScrapeTruncatedFollowsRequestedFormats checks that Metadata.Truncated reports a cut of a field the caller asked
// for, and not a cut of the processed HTML when only Markdown was requested. The page's HTML is much longer than its
// Markdown, so a limit between the two lengths cuts the HTML alone.
func TestScrapeTruncatedFollowsRequestedFormats(t *testing.T) {
	t.Parallel()

	page := "<!DOCTYPE html><html><head><title>Words</title></head><body><p>" +
		strings.Repeat(`<span title="`+strings.Repeat("t", 80)+`">word</span> `, 100) + "</p></body></html>"
	tests := []struct {
		name          string
		formats       []string
		maxChars      int
		wantTruncated bool
	}{
		{name: "markdown under the limit while the html is cut", formats: []string{FormatMarkdown}, maxChars: 2000, wantTruncated: false},
		{name: "html requested and cut", formats: []string{FormatHTML}, maxChars: 2000, wantTruncated: true},
		{name: "both requested and only the html cut", formats: []string{FormatMarkdown, FormatHTML}, maxChars: 2000, wantTruncated: true},
		{name: "markdown cut", formats: []string{FormatMarkdown}, maxChars: 100, wantTruncated: true},
		{name: "links only", formats: []string{FormatLinks}, maxChars: 100, wantTruncated: false},
		{name: "nothing cut", formats: []string{FormatMarkdown, FormatHTML}, maxChars: 100000, wantTruncated: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeHTML(w, http.StatusOK, page)
			}))
			t.Cleanup(srv.Close)
			p := newRoutingPipeline(t, srv, Options{})

			res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/words", Formats: tt.formats, MaxChars: tt.maxChars})
			if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			if res.Metadata.Truncated != tt.wantTruncated {
				t.Fatalf("Truncated = %t, want %t (markdown %d runes, html %d runes)", res.Metadata.Truncated, tt.wantTruncated,
					len([]rune(res.Markdown)), len([]rune(res.HTML)))
			}
			if want := len([]rune(strings.Repeat("word ", 100))) - 1; res.Metadata.OriginalChars != want {
				t.Fatalf("OriginalChars = %d, want %d", res.Metadata.OriginalChars, want)
			}
		})
	}
}

// throttlePage is the shape of a throttle page: site chrome around one apology line.
const throttlePage = `<html><head><title>News</title></head><body><center><table><tr><td><a href="/news">News</a></td></tr>
<tr><td>Sorry, we're not able to serve your requests this quickly.</td></tr></table></center></body></html>`

// TestScrapeRateLimited checks that a throttle response is a RATE_LIMITED error that names the wait the site asked for,
// without a browser render, and that a forced http request returns it marked as blocked.
func TestScrapeRateLimited(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		status       int
		contentType  string
		retryAfter   string
		body         string
		req          Request
		renderer     *fakeRenderer
		wantCode     rcerr.Code
		wantMessage  string
		wantBlocked  bool
		wantWarning  string
		wantRenders  int64
		wantMarkdown string
	}{
		{
			name: "throttle page at 503", status: 503, contentType: "text/html", body: throttlePage,
			renderer: &fakeRenderer{}, wantCode: rcerr.CodeRateLimited, wantMessage: "(HTTP 503); retry later",
		},
		{
			name: "429 json with retry-after", status: 429, contentType: "application/json", retryAfter: "30", body: `{"error":"slow"}`,
			renderer: &fakeRenderer{}, wantCode: rcerr.CodeRateLimited, wantMessage: "(HTTP 429); retry after 30s",
		},
		{
			name: "forced http returns the throttle page marked blocked", status: 503, contentType: "text/html", body: throttlePage,
			req: Request{Render: RenderHTTP}, wantBlocked: true,
			wantWarning: "the site refused the request as too frequent; retry later; the content is not the real page",
		},
		{
			name: "maintenance page at 503 stays a page with a warning", status: 503, contentType: "text/html",
			body:     `<html><body><h1>Down for maintenance</h1><p>Try again later.</p></body></html>`,
			renderer: &fakeRenderer{}, wantWarning: "HTTP status 503", wantMarkdown: "Down for maintenance",
		},
		{
			name: "throttle page from the browser", status: 200, contentType: "text/html", body: spaShellPage,
			renderer: &fakeRenderer{render: func(_ context.Context, req RenderRequest) (*RenderResult, error) {
				return &RenderResult{FinalURL: req.URL, StatusCode: http.StatusOK, ContentType: "text/html", HTML: throttlePage}, nil
			}},
			wantCode: rcerr.CodeRateLimited, wantMessage: "(HTTP 200); retry later", wantRenders: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)
			opts := Options{}
			if tt.renderer != nil {
				opts.Renderer = tt.renderer
			}
			p := newRoutingPipeline(t, srv, opts)

			req := tt.req
			req.URL = "http://ok.test/item"
			res, err := p.Scrape(context.Background(), req)
			if tt.renderer != nil && tt.renderer.calls.Load() != tt.wantRenders {
				t.Fatalf("renderer calls = %d, want %d", tt.renderer.calls.Load(), tt.wantRenders)
			}
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
				if !strings.Contains(err.Error(), tt.wantMessage) {
					t.Fatalf("error = %q, want it to contain %q", err.Error(), tt.wantMessage)
				}
				return
			}
			if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			m := res.Metadata
			if m.Blocked != tt.wantBlocked || (tt.wantBlocked && m.BlockReason != "rate_limited") {
				t.Fatalf("blocked/reason = %t/%q, want %t/rate_limited", m.Blocked, m.BlockReason, tt.wantBlocked)
			}
			if m.Warning != tt.wantWarning {
				t.Fatalf("Warning = %q, want %q", m.Warning, tt.wantWarning)
			}
			if !strings.Contains(res.Markdown, tt.wantMarkdown) {
				t.Fatalf("Markdown = %q, want it to contain %q", res.Markdown, tt.wantMarkdown)
			}
		})
	}
}

// TestScrapeThinContent checks that an HTML page with less than thinContentChars of Markdown is flagged, and that long
// pages, non-HTML bodies, pages narrowed by the caller's selectors and pages marked as blocked are not.
func TestScrapeThinContent(t *testing.T) {
	t.Parallel()

	long := `<html><head><title>Long</title></head><body><p>` + strings.Repeat("A real paragraph of text. ", 20) + `</p></body></html>`
	tests := []struct {
		name        string
		contentType string
		body        string
		req         Request
		wantThin    bool
	}{
		{name: "short html page", contentType: "text/html", body: `<html><body><p>Please wait...</p></body></html>`, wantThin: true},
		{name: "empty html page", contentType: "text/html", body: `<html><body></body></html>`, wantThin: true},
		{name: "long html page", contentType: "text/html", body: long},
		{name: "short json", contentType: "application/json", body: `{"ok":true}`},
		{name: "short plain text", contentType: "text/plain", body: "pong"},
		{name: "includeTags narrow the page", contentType: "text/html", body: long, req: Request{IncludeTags: []string{"title"}}},
		{
			name: "throttle page returned by a forced http request is blocked, not thin", contentType: "text/html",
			body: throttlePage, req: Request{Render: RenderHTTP},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)
			p := newRoutingPipeline(t, srv, Options{})

			req := tt.req
			req.URL = "http://ok.test/thin"
			res, err := p.Scrape(context.Background(), req)
			if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			if res.Metadata.ThinContent != tt.wantThin {
				t.Fatalf("ThinContent = %t, want %t (originalChars %d)", res.Metadata.ThinContent, tt.wantThin, res.Metadata.OriginalChars)
			}
		})
	}
}
