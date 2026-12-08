//go:build live

// Package livetest runs opt-in accuracy, fingerprinting, SSRF, and batch checks against real public origins.
//
// Every file in this package carries the "live" build tag so default test suites and CI remain offline.
package livetest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	envBrowserTest    = "WEBTILE_SCRAPE_TEST_BROWSER"
	envBrowserBin     = "WEBTILE_SCRAPE_BROWSER_BIN"
	envBrowserSandbox = "WEBTILE_SCRAPE_TEST_BROWSER_NO_SANDBOX"
	envShortDir       = "WEBTILE_SCRAPE_TEST_SHORT_DIR"

	// maxBrowserTmpDirLen is the threshold in internal/browser above which the browser tier avoids TMPDIR and prefers
	// a private directory under $XDG_RUNTIME_DIR/webtile/scrape/b. The browser tier works with TMPDIR up to 62 bytes as-is
	// (docs/ARCHITECTURE.md 4.9, "Long TMPDIR"), so keeping 57 as the cut ensures tests never write to the user's real
	// runtime directory when TMPDIR is longer.
	maxBrowserTmpDirLen = 57
	maxLiveHTTP         = 4
	maxLivePerHost      = 2
)

type caseResult struct {
	name       string
	status     string
	engine     string
	statusCode int
	ratio      float64
	hasRatio   bool
	elapsed    time.Duration
	detail     string
}

var (
	resultsMu sync.Mutex
	results   []caseResult
)

func recordCase(r caseResult) {
	resultsMu.Lock()
	defer resultsMu.Unlock()
	results = append(results, r)
}

func TestMain(m *testing.M) {
	code := m.Run()
	printResultTable()
	os.Exit(code)
}

func printResultTable() {
	resultsMu.Lock()
	snapshot := append([]caseResult(nil), results...)
	resultsMu.Unlock()

	fmt.Println("\n=== LIVE ACCURACY SUITE SUMMARY ===")
	fmt.Printf("%-24s %-6s %-8s %-5s %-6s %-10s %s\n", "CASE", "STATUS", "ENGINE", "HTTP", "RATIO", "ELAPSED", "DETAIL")
	for _, r := range snapshot {
		engine := r.engine
		if engine == "" {
			engine = "-"
		}
		httpCol := "-"
		if r.statusCode > 0 {
			httpCol = fmt.Sprintf("%d", r.statusCode)
		}
		ratioCol := "-"
		if r.hasRatio {
			ratioCol = fmt.Sprintf("%.2f", r.ratio)
		}
		detail := strings.ReplaceAll(r.detail, "\n", " ")
		fmt.Printf("%-24s %-6s %-8s %-5s %-6s %-10s %s\n",
			r.name, r.status, engine, httpCol, ratioCol, r.elapsed.Round(time.Millisecond), detail)
	}
	fmt.Println("===================================")
}

// newLiveApp constructs a real app.App using config.Defaults() with SSRF protection enabled and gentle concurrency.
func newLiveApp(t *testing.T, withBrowser bool) *app.App {
	t.Helper()
	return newLiveAppForCase(t, "", withBrowser)
}

// newLiveBrowserApp constructs a real app.App with browser support for caseName, skipping via recordCase if TMPDIR
// exceeds maxBrowserTmpDirLen without WEBTILE_SCRAPE_TEST_SHORT_DIR.
func newLiveBrowserApp(t *testing.T, caseName string) *app.App {
	t.Helper()
	return newLiveAppForCase(t, caseName, true)
}

func newLiveAppForCase(t *testing.T, caseName string, withBrowser bool) *app.App {
	t.Helper()

	cfg := config.Defaults()
	cfg.AllowPrivate = false
	cfg.MaxHTTP = maxLiveHTTP
	cfg.MaxPerHost = maxLivePerHost
	cfg.MaxBrowser = 1
	if withBrowser {
		cfg.BrowserBin = os.Getenv(envBrowserBin)
		cfg.BrowserNoSandbox = os.Getenv(envBrowserSandbox) == "1"
		ensureShortBrowserRuntimeDir(t, caseName)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	application, err := app.New(cfg, logger)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() {
		if err := application.Close(); err != nil {
			t.Errorf("app.Close: %v", err)
		}
	})
	return application
}

// ensureShortBrowserRuntimeDir sets a short XDG_RUNTIME_DIR under WEBTILE_SCRAPE_TEST_SHORT_DIR when TMPDIR exceeds
// maxBrowserTmpDirLen, or skips the browser case so it never writes to the user's real XDG_RUNTIME_DIR.
func ensureShortBrowserRuntimeDir(t *testing.T, caseName string) {
	t.Helper()
	tmpLen := len(os.TempDir())
	if tmpLen <= maxBrowserTmpDirLen {
		return
	}
	shortRoot := os.Getenv(envShortDir)
	if shortRoot == "" {
		detail := fmt.Sprintf("TMPDIR is %d bytes (> %d); set %s to a short writable directory", tmpLen, maxBrowserTmpDirLen, envShortDir)
		if caseName != "" {
			recordCase(caseResult{name: caseName, status: "SKIP", detail: detail})
		}
		t.Skipf("skipping browser test: %s (avoids writing to real XDG_RUNTIME_DIR)", detail)
	}
	dir, err := os.MkdirTemp(shortRoot, "lt")
	if err != nil {
		t.Fatalf("create short runtime dir under %s: %v", shortRoot, err)
	}
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Cleanup(func() {
		for _, sub := range []string{
			filepath.Join(dir, "webtile", "scrape", "b"),
			filepath.Join(dir, "webtile", "scrape"),
			filepath.Join(dir, "webtile"),
			dir,
		} {
			_ = os.Remove(sub) //nolint:gosec // G703: sub is a fixed subdir inside the dir created by os.MkdirTemp.
		}
	})
}

// scrapeOrSkip runs req against a, skipping when the live origin is unreachable, rate-limiting, returning 5xx, or serving
// a bot challenge, and failing on unexpected pipeline errors or non-2xx client responses.
func scrapeOrSkip(t *testing.T, a *app.App, caseName string, req pipeline.Request) (*pipeline.Result, time.Duration) {
	t.Helper()
	start := time.Now()
	res, err := a.Pipeline.Scrape(t.Context(), req)
	elapsed := time.Since(start)

	if err != nil {
		if isOriginUnreachable(err) {
			recordCase(caseResult{
				name:    caseName,
				status:  "SKIP",
				elapsed: elapsed,
				detail:  err.Error(),
			})
			t.Skipf("origin unreachable: %v", err)
		}
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			elapsed: elapsed,
			detail:  err.Error(),
		})
		t.Fatalf("scrape failed: %v", err)
	}
	if res == nil {
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			elapsed: elapsed,
			detail:  "nil result without error",
		})
		t.Fatal("scrape returned nil result without error")
	}
	if res.Metadata.StatusCode == http.StatusTooManyRequests || res.Metadata.StatusCode >= http.StatusInternalServerError {
		recordCase(caseResult{
			name:       caseName,
			status:     "SKIP",
			engine:     res.Metadata.Engine,
			statusCode: res.Metadata.StatusCode,
			elapsed:    elapsed,
			detail:     fmt.Sprintf("transient HTTP %d", res.Metadata.StatusCode),
		})
		t.Skipf("origin returned transient HTTP %d", res.Metadata.StatusCode)
	}
	if res.Metadata.Blocked {
		recordCase(caseResult{
			name:       caseName,
			status:     "SKIP",
			engine:     res.Metadata.Engine,
			statusCode: res.Metadata.StatusCode,
			elapsed:    elapsed,
			detail:     fmt.Sprintf("challenge blocked (%s)", res.Metadata.BlockReason),
		})
		t.Skipf("origin served challenge (%s)", res.Metadata.BlockReason)
	}
	if res.Metadata.StatusCode < http.StatusOK || res.Metadata.StatusCode >= http.StatusMultipleChoices {
		recordCase(caseResult{
			name:       caseName,
			status:     "FAIL",
			engine:     res.Metadata.Engine,
			statusCode: res.Metadata.StatusCode,
			elapsed:    elapsed,
			detail:     fmt.Sprintf("unexpected HTTP status %d", res.Metadata.StatusCode),
		})
		t.Fatalf("unexpected HTTP status %d", res.Metadata.StatusCode)
	}
	return res, elapsed
}

func isOriginUnreachable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	code, ok := rcerr.CodeOf(err)
	if !ok {
		return false
	}
	switch code {
	case rcerr.CodeFetchFailed, rcerr.CodeUpstreamTimeout, rcerr.CodeEgressUnavailable, rcerr.CodeChallengeBlocked, rcerr.CodeRateLimited:
		return true
	default:
		return false
	}
}

// readPeakRSS returns VmHWM from /proc/self/status when available, or "unavailable" on non-procfs hosts.
func readPeakRSS() string {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return "unavailable"
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if val, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			return strings.TrimSpace(val)
		}
	}
	return "unavailable"
}
