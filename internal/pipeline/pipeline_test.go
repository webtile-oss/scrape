package pipeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/extract"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

const articlePage = `<!doctype html>
<html lang="en">
<head>
<title>Example Title</title>
<meta name="description" content="Example description">
</head>
<body>
<article>
<h1>Heading One</h1>
<p>Body text with a <a href="/inside">local link</a> and <a href="https://other.example/out">remote link</a>.</p>
<img src="/pic.png" alt="pic">
</article>
</body>
</html>`

// newTestPipeline returns a Pipeline whose fetcher allows private targets, as httptest servers are loopback.
func newTestPipeline(t *testing.T) *Pipeline {
	t.Helper()
	f, err := fetcher.New(fetcher.Options{AllowPrivate: true})
	if err != nil {
		t.Fatalf("fetcher.New: %v", err)
	}
	t.Cleanup(f.Close)
	return NewWithOptions(Options{Fetcher: f})
}

// newTestServer serves articlePage at /page, plain text at /text, and echoes the X-Test header at /echo.
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(articlePage))
	})
	mux.HandleFunc("/text", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("plain body"))
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Header.Get("X-Test") == "forwarded" {
			_, _ = w.Write([]byte("forwarded"))
			return
		}
		_, _ = w.Write([]byte("missing"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// requireCode fails the test unless err carries the rcerr code want.
func requireCode(t *testing.T, err error, want rcerr.Code) {
	t.Helper()
	got, ok := rcerr.CodeOf(err)
	if !ok || got != want {
		t.Fatalf("error = %v, want code %s", err, want)
	}
}

func TestScrapeRejectsBeforeFetch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		req      Request
		wantCode rcerr.Code
	}{
		{name: "unknown format", req: Request{Formats: []string{"pdf"}}, wantCode: rcerr.CodeUnsupportedFormat},
		{name: "unknown format beside valid", req: Request{Formats: []string{"markdown", "xml"}}, wantCode: rcerr.CodeUnsupportedFormat},
		{name: "browser render", req: Request{Render: "browser"}, wantCode: rcerr.CodeBrowserUnavailable},
		{name: "wait for", req: Request{WaitFor: 500}, wantCode: rcerr.CodeBrowserUnavailable},
		{name: "mobile", req: Request{Mobile: true}, wantCode: rcerr.CodeBrowserUnavailable},
		{name: "screenshot format", req: Request{Formats: []string{"screenshot"}}, wantCode: rcerr.CodeBrowserUnavailable},
		{name: "invalid scheme", req: Request{URL: "ftp://example.com/file"}, wantCode: rcerr.CodeInvalidURL},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := newTestPipeline(t)
			res, err := p.Scrape(context.Background(), tt.req)
			if res != nil {
				t.Fatalf("Scrape() result = %+v, want nil", res)
			}
			requireCode(t, err, tt.wantCode)
		})
	}
}

func TestScrapeUnknownRenderIsPlainError(t *testing.T) {
	t.Parallel()

	p := newTestPipeline(t)
	_, err := p.Scrape(context.Background(), Request{URL: "https://example.com", Render: "turbo"})
	if err == nil {
		t.Fatal("Scrape() error = nil, want error for unknown render mode")
	}
	if _, ok := rcerr.CodeOf(err); ok {
		t.Fatalf("error = %v, want a plain error without an rcerr code", err)
	}
	if !strings.Contains(err.Error(), `"turbo"`) {
		t.Fatalf("error = %q, want it to name the render mode", err.Error())
	}
}

func TestScrapeFormats(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		formats []string
		check   func(t *testing.T, res *Result)
	}{
		{
			name:    "empty formats mean markdown",
			formats: nil,
			check: func(t *testing.T, res *Result) {
				if !strings.Contains(res.Markdown, "Heading One") {
					t.Fatalf("Markdown = %q, want heading text", res.Markdown)
				}
				if res.HTML != "" || res.RawHTML != "" || res.Links != nil || res.Images != nil {
					t.Fatalf("unrequested fields filled: %+v", res)
				}
			},
		},
		{
			name:    "html only",
			formats: []string{"html"},
			check: func(t *testing.T, res *Result) {
				if !strings.Contains(res.HTML, "<h1>") {
					t.Fatalf("HTML = %q, want processed HTML", res.HTML)
				}
				if res.Markdown != "" || res.RawHTML != "" {
					t.Fatalf("unrequested fields filled: %+v", res)
				}
			},
		},
		{
			name:    "rawHtml only",
			formats: []string{"rawHtml"},
			check: func(t *testing.T, res *Result) {
				if res.RawHTML != articlePage {
					t.Fatalf("RawHTML does not match the served body")
				}
				if res.Markdown != "" || res.HTML != "" {
					t.Fatalf("unrequested fields filled: %+v", res)
				}
			},
		},
		{
			name:    "links resolve against the final URL",
			formats: []string{"links"},
			check: func(t *testing.T, res *Result) {
				if len(res.Links) == 0 || res.Links[0] == "" {
					t.Fatalf("Links = %v, want resolved links", res.Links)
				}
				if !slices.Contains(res.Links, "https://other.example/out") {
					t.Fatalf("Links = %v, want the remote link", res.Links)
				}
				if res.Markdown != "" || res.Images != nil {
					t.Fatalf("unrequested fields filled: %+v", res)
				}
			},
		},
		{
			name:    "images resolve against the final URL",
			formats: []string{"images"},
			check: func(t *testing.T, res *Result) {
				if len(res.Images) != 1 || !strings.HasSuffix(res.Images[0], "/pic.png") {
					t.Fatalf("Images = %v, want one /pic.png", res.Images)
				}
				if res.Links != nil {
					t.Fatalf("unrequested links filled: %v", res.Links)
				}
			},
		},
	}

	srv := newTestServer(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := newTestPipeline(t)
			res, err := p.Scrape(context.Background(), Request{
				URL:             srv.URL + "/page",
				OnlyMainContent: false,
				Formats:         tt.formats,
			})
			if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			tt.check(t, res)
		})
	}
}

func TestScrapeMetadata(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t)
	p := newTestPipeline(t)
	res, err := p.Scrape(context.Background(), Request{
		URL:             srv.URL + "/page",
		OnlyMainContent: false,
	})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}

	m := res.Metadata
	if m.Title != "Example Title" || m.Description != "Example description" || m.Language != "en" {
		t.Fatalf("metadata title/description/language = %q/%q/%q", m.Title, m.Description, m.Language)
	}
	if want := srv.URL + "/page"; m.SourceURL != want {
		t.Fatalf("SourceURL = %q, want %q", m.SourceURL, want)
	}
	if m.URL != m.SourceURL {
		t.Fatalf("URL = %q, want the final URL %q", m.URL, m.SourceURL)
	}
	if m.StatusCode != http.StatusOK {
		t.Fatalf("StatusCode = %d, want 200", m.StatusCode)
	}
	if m.ContentType != "text/html; charset=utf-8" {
		t.Fatalf("ContentType = %q, want the response header", m.ContentType)
	}
	if m.Engine != "http" || m.Escalated || m.EscalatedReason != "" || m.Blocked || m.BlockReason != "" {
		t.Fatalf("engine/escalation/block fields = %+v", m)
	}
	if m.Truncated || m.OriginalChars == 0 || m.Warning != "" || m.PageCount != 0 {
		t.Fatalf("truncated/originalChars/warning/pageCount = %+v", m)
	}
}

func TestScrapeMaxCharsTruncates(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t)
	p := newTestPipeline(t)
	res, err := p.Scrape(context.Background(), Request{URL: srv.URL + "/text", MaxChars: 5, Formats: []string{"markdown"}})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if res.Markdown != "plain" {
		t.Fatalf("Markdown = %q, want %q", res.Markdown, "plain")
	}
	if !res.Metadata.Truncated || res.Metadata.OriginalChars != len("plain body") {
		t.Fatalf("truncated/originalChars = %t/%d, want true/%d", res.Metadata.Truncated, res.Metadata.OriginalChars, len("plain body"))
	}
}

func TestScrapePlainTextVerbatim(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t)
	p := newTestPipeline(t)
	res, err := p.Scrape(context.Background(), Request{URL: srv.URL + "/text"})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if res.Markdown != "plain body" {
		t.Fatalf("Markdown = %q, want the verbatim text", res.Markdown)
	}
}

func TestScrapeForwardsHeaders(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t)
	p := newTestPipeline(t)
	res, err := p.Scrape(context.Background(), Request{
		URL:     srv.URL + "/echo",
		Headers: map[string]string{"X-Test": "forwarded"},
	})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if res.Markdown != "forwarded" {
		t.Fatalf("Markdown = %q, want the echoed header value", res.Markdown)
	}
}

func TestScrapeFetchErrorKeepsCode(t *testing.T) {
	t.Parallel()

	// Without AllowPrivate the loopback target must be refused by the SSRF guard.
	f, err := fetcher.New(fetcher.Options{})
	if err != nil {
		t.Fatalf("fetcher.New: %v", err)
	}
	t.Cleanup(f.Close)

	srv := newTestServer(t)
	_, err = NewWithOptions(Options{Fetcher: f}).Scrape(context.Background(), Request{URL: srv.URL + "/page"})
	requireCode(t, err, rcerr.CodeSSRFBlocked)
}

// TestScrapeCallerDeadlineIsUpstreamTimeout checks that a caller whose own deadline expires during a slow fetch gets
// UPSTREAM_TIMEOUT, and that the fetch it abandons releases its slot.
func TestScrapeCallerDeadlineIsUpstreamTimeout(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	p := newRoutingPipeline(t, srv.srv, Options{})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := p.Scrape(ctx, Request{URL: "http://ok.test/slow"})
	requireCode(t, err, rcerr.CodeUpstreamTimeout)
	requireSchedulerIdle(t, p.Scheduler())
}

// TestScrapePanicCountedOnce makes the extractor panic. The caller gets INTERNAL_ERROR and the scrape is counted as one
// error, not zero.
func TestScrapePanicCountedOnce(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	counters := new(metrics.Counters)
	p := newRoutingPipeline(t, srv.srv, Options{Counters: counters})
	p.extractDocument = func(context.Context, extract.Document, extract.Options) (*extract.Result, error) {
		panic("extractor boom")
	}

	_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page"})
	requireCode(t, err, rcerr.CodeInternal)
	if got := counters.Snapshot(metrics.Gauges{}).TotalErrors; got != 1 {
		t.Fatalf("TotalErrors = %d after one panicking scrape, want 1", got)
	}
	requireSchedulerIdle(t, p.Scheduler())
}

// TestScrapeValidationFailuresCounted checks that requests refused before any fetch count as errors.
func TestScrapeValidationFailuresCounted(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	counters := new(metrics.Counters)
	p := newRoutingPipeline(t, srv.srv, Options{Counters: counters})

	_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page", Formats: []string{"bogus"}})
	requireCode(t, err, rcerr.CodeUnsupportedFormat)
	_, err = p.Scrape(context.Background(), Request{URL: "http://ok.test/page", Render: RenderHTTP, WaitFor: 100})
	requireCode(t, err, rcerr.CodeInvalidRequest)
	if got := counters.Snapshot(metrics.Gauges{}).TotalErrors; got != 2 {
		t.Fatalf("TotalErrors = %d after two refused requests, want 2", got)
	}
}

// TestQueueTimeoutFor checks the bound on every scheduler wait: min(25 s, max(40% of the request timeout, timeout - 10 s)).
func TestQueueTimeoutFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		timeout time.Duration
		want    time.Duration
	}{
		{timeout: 5 * time.Second, want: 2 * time.Second},
		{timeout: 10 * time.Second, want: 4 * time.Second},
		{timeout: 30 * time.Second, want: 20 * time.Second},
		{timeout: 60 * time.Second, want: 25 * time.Second},
		{timeout: 120 * time.Second, want: 25 * time.Second},
	}
	for _, tt := range tests {
		if got := queueTimeoutFor(tt.timeout); got != tt.want {
			t.Errorf("queueTimeoutFor(%v) = %v, want %v", tt.timeout, got, tt.want)
		}
	}
}
