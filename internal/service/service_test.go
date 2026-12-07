package service

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// funcFetcher is a mapcrawl.Fetcher that calls fn.
type funcFetcher func(ctx context.Context, req fetcher.Request) (*fetcher.Response, error)

func (f funcFetcher) Fetch(ctx context.Context, req fetcher.Request) (*fetcher.Response, error) {
	return f(ctx, req)
}

// offlineFetcher fails every fetch, so Map validation can be tested without network access.
var offlineFetcher = funcFetcher(func(context.Context, fetcher.Request) (*fetcher.Response, error) {
	return nil, rcerr.New(rcerr.CodeFetchFailed, "offline")
})

// TestMapValidation checks the Map limit and timeout rules and the empty URL rule.
func TestMapValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		req     mapcrawl.Request
		wantErr bool
	}{
		{name: "valid", req: mapcrawl.Request{URL: "https://example.test/", Limit: 5, Timeout: 2 * time.Second}},
		{name: "empty url", req: mapcrawl.Request{URL: ""}, wantErr: true},
		{name: "whitespace url", req: mapcrawl.Request{URL: "  "}, wantErr: true},
		{name: "limit zero means default", req: mapcrawl.Request{URL: "https://example.test/", Limit: 0}},
		{name: "limit -1", req: mapcrawl.Request{URL: "https://example.test/", Limit: -1}, wantErr: true},
		{name: "limit 1", req: mapcrawl.Request{URL: "https://example.test/", Limit: 1}},
		{name: "limit 1000", req: mapcrawl.Request{URL: "https://example.test/", Limit: 1000}},
		{name: "limit 1001", req: mapcrawl.Request{URL: "https://example.test/", Limit: 1001}, wantErr: true},
		{name: "timeout zero means default", req: mapcrawl.Request{URL: "https://example.test/", Timeout: 0}},
		{name: "timeout 999ms", req: mapcrawl.Request{URL: "https://example.test/", Timeout: 999 * time.Millisecond}, wantErr: true},
		{name: "timeout 1s", req: mapcrawl.Request{URL: "https://example.test/", Timeout: time.Second}},
		{name: "timeout 60s", req: mapcrawl.Request{URL: "https://example.test/", Timeout: 60 * time.Second}},
		{name: "timeout 60001ms", req: mapcrawl.Request{URL: "https://example.test/", Timeout: 60001 * time.Millisecond}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := newTestLocal(newFakePipeline(nil), t.TempDir())
			l.fetch = offlineFetcher
			_, err := l.Map(context.Background(), tt.req)
			if !tt.wantErr {
				// Validation passed; the offline fetcher then fails the discovery itself, not the request.
				if code, _ := rcerr.CodeOf(err); code == rcerr.CodeInvalidRequest {
					t.Fatalf("Map() rejected a valid request: %v", err)
				}
				return
			}
			requireInvalid(t, err)
		})
	}
}

// TestMapDefaultTimeoutIs15Seconds checks that a zero Timeout gives the entry fetch a deadline about 15 s away.
func TestMapDefaultTimeoutIs15Seconds(t *testing.T) {
	t.Parallel()

	var remaining time.Duration
	l := newTestLocal(newFakePipeline(nil), t.TempDir())
	l.fetch = funcFetcher(func(ctx context.Context, req fetcher.Request) (*fetcher.Response, error) {
		if req.URL == "https://map.example/" {
			deadline, ok := ctx.Deadline()
			if !ok {
				return nil, errors.New("entry fetch has no deadline")
			}
			remaining = time.Until(deadline)
		}
		return nil, rcerr.New(rcerr.CodeFetchFailed, "offline")
	})
	if _, err := l.Map(context.Background(), mapcrawl.Request{URL: "https://map.example/"}); err == nil {
		t.Fatal("Map() error = nil, want the offline failure")
	}
	if remaining <= 14*time.Second || remaining > 15*time.Second {
		t.Errorf("entry fetch had %v left, want about 15s", remaining)
	}
}

// TestMapDefaultLimitIs100 checks that a zero Limit keeps 100 links and an explicit limit is honoured.
func TestMapDefaultLimitIs100(t *testing.T) {
	t.Parallel()

	var page strings.Builder
	page.WriteString("<html><body>")
	for i := range 150 {
		fmt.Fprintf(&page, `<a href="https://map.example/p%d">p</a>`, i)
	}
	page.WriteString("</body></html>")
	entry, err := url.Parse("https://map.example/")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	l := newTestLocal(newFakePipeline(nil), t.TempDir())
	l.fetch = funcFetcher(func(_ context.Context, req fetcher.Request) (*fetcher.Response, error) {
		if req.URL != "https://map.example/" {
			return &fetcher.Response{Status: http.StatusNotFound, FinalURL: entry}, nil
		}
		return &fetcher.Response{Status: http.StatusOK, FinalURL: entry, ContentType: "text/html", Body: []byte(page.String())}, nil
	})

	for _, tt := range []struct {
		name  string
		limit int
		want  int
	}{
		{name: "zero means 100", limit: 0, want: 100},
		{name: "explicit 7", limit: 7, want: 7},
	} {
		res, err := l.Map(context.Background(), mapcrawl.Request{URL: "https://map.example/", Limit: tt.limit})
		if err != nil {
			t.Fatalf("%s: Map() error = %v", tt.name, err)
		}
		if len(res.Links) != tt.want {
			t.Errorf("%s: got %d links, want %d", tt.name, len(res.Links), tt.want)
		}
	}
}

// TestHealth checks the liveness document.
func TestHealth(t *testing.T) {
	t.Parallel()

	l := newTestLocal(newFakePipeline(nil), t.TempDir())
	want := Health{Status: "ok", Version: "test"}
	if got := l.Health(); got != want {
		t.Errorf("Health() = %+v, want %+v", got, want)
	}
}

// TestReady checks the readiness document against the browser probe.
func TestReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		probe      error
		wantBrowse bool
	}{
		{name: "browser found", probe: nil, wantBrowse: true},
		{name: "browser missing", probe: errors.New("no chrome"), wantBrowse: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := newLocal(newFakePipeline(nil), nil, fakeProbe{err: tt.probe}, "test", t.TempDir())
			got := l.Ready()
			if !got.Ready || got.BrowserAvailable != tt.wantBrowse || got.EgressMode != "direct" {
				t.Errorf("Ready() = %+v, want ready, browserAvailable %v, egressMode direct", got, tt.wantBrowse)
			}
		})
	}
}

// TestMetricsCombinesCountersAndGauges checks that Metrics reports the counters with the pipeline gauges.
func TestMetricsCombinesCountersAndGauges(t *testing.T) {
	t.Parallel()

	fake := newFakePipeline(nil)
	fake.gauges = metrics.Gauges{ActiveHTTP: 1, MaxHTTP: 4, ActiveBrowser: 2, MaxBrowser: 3, BrowserRunning: true}
	fake.counters.IncScrapes()
	fake.counters.IncScrapes()
	fake.counters.IncBlocked()

	got := newTestLocal(fake, t.TempDir()).Metrics()
	if got.TotalScrapes != 2 || got.TotalBlocked != 1 || got.ActiveHTTP != 1 || got.MaxHTTP != 4 ||
		got.ActiveBrowser != 2 || got.MaxBrowser != 3 || !got.BrowserRunning {
		t.Errorf("Metrics() = %+v, want counters 2 scrapes, 1 blocked and the fake gauges", got)
	}
}

// TestScrapeDelegatesToPipeline checks that Scrape returns the pipeline outcome for the same request.
func TestScrapeDelegatesToPipeline(t *testing.T) {
	t.Parallel()

	want := &pipeline.Result{Markdown: "delegated"}
	wantErr := rcerr.New(rcerr.CodeFetchFailed, "fetch failed")
	fake := newFakePipeline(map[string]scrapeOutcome{
		"https://ok.example/":  {res: want},
		"https://bad.example/": {err: wantErr},
	})
	l := newTestLocal(fake, t.TempDir())

	got, err := l.Scrape(context.Background(), pipeline.Request{URL: "https://ok.example/"})
	if err != nil || got != want {
		t.Errorf("Scrape(ok) = %v, %v; want the pipeline result", got, err)
	}
	if _, err := l.Scrape(context.Background(), pipeline.Request{URL: "https://bad.example/"}); !errors.Is(err, wantErr) {
		t.Errorf("Scrape(bad) error = %v, want the pipeline error", err)
	}
}

// TestNewLocalWiresApp checks that NewLocal reads the version and the readiness of a real App without launching a
// browser.
func TestNewLocalWiresApp(t *testing.T) {
	t.Parallel()

	a, err := app.New(config.Defaults(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("app.New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	l := NewLocal(a, "v9")
	if got := l.Health(); got.Version != "v9" || got.Status != "ok" {
		t.Errorf("Health() = %+v, want ok and version v9", got)
	}
	if got := l.Ready(); !got.Ready || got.EgressMode != "direct" {
		t.Errorf("Ready() = %+v, want ready with direct egress", got)
	}
	if got := l.Metrics(); got.TotalScrapes != 0 {
		t.Errorf("Metrics().TotalScrapes = %d, want 0 before any scrape", got.TotalScrapes)
	}
}

func TestNewLocalReportsWireGuardEgressMode(t *testing.T) {
	t.Parallel()

	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate private key: %v", err)
	}
	peer, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate peer key: %v", err)
	}
	wgConf := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.0.0.1/24\nDNS = 10.0.0.2\n[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 0.0.0.0/0\n",
		base64.StdEncoding.EncodeToString(priv.Bytes()),
		base64.StdEncoding.EncodeToString(peer.PublicKey().Bytes()),
	)
	wgPath := filepath.Join(t.TempDir(), "wg.conf")
	if err := os.WriteFile(wgPath, []byte(wgConf), 0o600); err != nil {
		t.Fatalf("write wg.conf: %v", err)
	}

	cfg := config.Defaults()
	cfg.Egress = config.EgressWireGuard
	cfg.WGConfig = wgPath
	a, err := app.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("app.New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	l := NewLocal(a, "v9")
	got := l.Ready()
	if !got.Ready || got.EgressMode != "wireguard" {
		t.Errorf("Ready() = %+v, want Ready=true and EgressMode=wireguard", got)
	}
}

// TestScrapeInvalidSelectorDoesNotEchoValue checks that a selector that the extractor cannot compile is refused with
// INVALID_REQUEST, and that neither the message nor the error text repeats the selector.
func TestScrapeInvalidSelectorDoesNotEchoValue(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><article><p>Hello</p></article></body></html>")
	}))
	t.Cleanup(srv.Close)
	cfg := config.Defaults()
	cfg.AllowPrivate = true
	a, err := app.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("app.New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	_, err = NewLocal(a, "v").Scrape(t.Context(), pipeline.Request{
		URL:         srv.URL + "/page",
		Render:      pipeline.RenderHTTP,
		Formats:     []string{pipeline.FormatMarkdown},
		IncludeTags: []string{"<<SECRETVALUE"},
	})
	var rc *rcerr.Error
	if !errors.As(err, &rc) {
		t.Fatalf("Scrape() error = %v, want an rcerr error", err)
	}
	if rc.Code != rcerr.CodeInvalidRequest {
		t.Errorf("code = %s, want INVALID_REQUEST", rc.Code)
	}
	if rc.Message != "includeTags or excludeTags contains an invalid CSS selector" {
		t.Errorf("message = %q, want the field-only message", rc.Message)
	}
	if strings.Contains(err.Error(), "SECRETVALUE") {
		t.Errorf("error %q echoes the selector", err)
	}
}
