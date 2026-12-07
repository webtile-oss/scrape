//go:build live

package livetest

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

func TestLiveDocs(t *testing.T) {
	a := newLiveApp(t, false)

	cases := []struct {
		name       string
		url        string
		wantPhrase string
		wantEngine string
		minRatio   float64
		maxRatio   float64
	}{
		{
			name:       "doc/go-pkg",
			url:        "https://pkg.go.dev/strings",
			wantPhrase: "Builder",
			wantEngine: "http",
			minRatio:   0.10,
			maxRatio:   1.0,
		},
		{
			name:       "doc/mdn",
			url:        "https://developer.mozilla.org/en-US/docs/Web/HTTP/Overview",
			wantPhrase: "HTTP",
			wantEngine: "http",
			minRatio:   0.10,
			maxRatio:   1.0,
		},
		{
			name:       "doc/wikipedia",
			url:        "https://en.wikipedia.org/wiki/Hypertext_Transfer_Protocol",
			wantPhrase: "Hypertext Transfer Protocol",
			wantEngine: "http",
			minRatio:   0.15,
			maxRatio:   1.0,
		},
		{
			name:       "doc/rfc-text",
			url:        "https://www.rfc-editor.org/rfc/rfc8259.txt",
			wantPhrase: "JavaScript Object Notation",
			wantEngine: "http",
			minRatio:   1.0,
			maxRatio:   1.0,
		},
		{
			name:       "doc/github-readme",
			url:        "https://github.com/spf13/cobra",
			wantPhrase: "Cobra",
			wantEngine: "http",
			minRatio:   0.01,
			maxRatio:   1.0,
		},
		{
			name:       "doc/hn-listing",
			url:        "https://news.ycombinator.com/",
			wantPhrase: "points",
			wantEngine: "http",
			minRatio:   0.01,
			maxRatio:   1.0,
		},
		{
			name:       "doc/blog",
			url:        "https://go.dev/blog/slog",
			wantPhrase: "slog",
			wantEngine: "http",
			minRatio:   0.15,
			maxRatio:   1.0,
		},
		{
			name:       "doc/pdf",
			url:        "https://www.rfc-editor.org/rfc/rfc9111.pdf",
			wantPhrase: "HTTP Caching",
			wantEngine: "http",
			minRatio:   1.0,
			maxRatio:   1.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, elapsed := scrapeOrSkip(t, a, tc.name, pipeline.Request{
				URL:             tc.url,
				Render:          pipeline.RenderAuto,
				OnlyMainContent: true,
				TimeoutMs:       30000,
			})

			fail := func(msg string) {
				recordCase(caseResult{
					name:       tc.name,
					status:     "FAIL",
					engine:     res.Metadata.Engine,
					statusCode: res.Metadata.StatusCode,
					ratio:      res.Metadata.MainContentRatio,
					hasRatio:   true,
					elapsed:    elapsed,
					detail:     msg,
				})
				t.Fatal(msg)
			}

			if res.Metadata.Engine != tc.wantEngine {
				fail(fmt.Sprintf("engine = %q, want %q", res.Metadata.Engine, tc.wantEngine))
			}
			if !strings.Contains(strings.ToLower(res.Markdown), strings.ToLower(tc.wantPhrase)) {
				fail(fmt.Sprintf("markdown missing phrase %q (len=%d)", tc.wantPhrase, len(res.Markdown)))
			}
			ratio := res.Metadata.MainContentRatio
			if ratio < tc.minRatio || ratio > tc.maxRatio {
				fail(fmt.Sprintf("mainContentRatio = %.4f, want in [%.2f, %.2f]", ratio, tc.minRatio, tc.maxRatio))
			}

			recordCase(caseResult{
				name:       tc.name,
				status:     "PASS",
				engine:     res.Metadata.Engine,
				statusCode: res.Metadata.StatusCode,
				ratio:      ratio,
				hasRatio:   true,
				elapsed:    elapsed,
				detail:     fmt.Sprintf("phrase=%q chars=%d", tc.wantPhrase, len(res.Markdown)),
			})
		})
	}
}

func TestLiveFeeds(t *testing.T) {
	a := newLiveApp(t, false)

	cases := []struct {
		name      string
		url       string
		wantTitle string
	}{
		{
			name:      "feed/rss",
			url:       "https://news.ycombinator.com/rss",
			wantTitle: "Hacker News",
		},
		{
			name:      "feed/atom",
			url:       "https://go.dev/blog/feed.atom",
			wantTitle: "The Go Blog",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, elapsed := scrapeOrSkip(t, a, tc.name, pipeline.Request{
				URL:       tc.url,
				Render:    pipeline.RenderHTTP,
				TimeoutMs: 30000,
				Formats:   []string{pipeline.FormatMarkdown, pipeline.FormatLinks},
			})

			fail := func(msg string) {
				recordCase(caseResult{
					name:       tc.name,
					status:     "FAIL",
					engine:     res.Metadata.Engine,
					statusCode: res.Metadata.StatusCode,
					elapsed:    elapsed,
					detail:     msg,
				})
				t.Fatal(msg)
			}

			if res.Metadata.Engine != "http" {
				fail(fmt.Sprintf("engine = %q, want http", res.Metadata.Engine))
			}
			if len(res.Links) == 0 {
				fail("feed returned 0 item links")
			}
			if !strings.Contains(res.Markdown, "## [") {
				fail("feed markdown missing parsed item headings")
			}
			if !strings.Contains(res.Metadata.Title, tc.wantTitle) {
				fail(fmt.Sprintf("title = %q, want substring %q", res.Metadata.Title, tc.wantTitle))
			}

			recordCase(caseResult{
				name:       tc.name,
				status:     "PASS",
				engine:     res.Metadata.Engine,
				statusCode: res.Metadata.StatusCode,
				elapsed:    elapsed,
				detail:     fmt.Sprintf("items=%d", len(res.Links)),
			})
		})
	}
}

func TestLiveSPA(t *testing.T) {
	const caseName = "spa/todomvc"
	if os.Getenv(envBrowserTest) != "1" {
		recordCase(caseResult{name: caseName, status: "SKIP", detail: envBrowserTest + " != 1"})
		t.Skipf("skipping browser SPA test: %s is not 1", envBrowserTest)
	}
	if os.Getenv(envBrowserBin) == "" {
		recordCase(caseResult{name: caseName, status: "SKIP", detail: envBrowserBin + " unset"})
		t.Skipf("skipping browser SPA test: %s is unset", envBrowserBin)
	}

	a := newLiveBrowserApp(t, caseName)
	res, elapsed := scrapeOrSkip(t, a, caseName, pipeline.Request{
		URL:       "https://todomvc.com/examples/react/dist/",
		Render:    pipeline.RenderAuto,
		TimeoutMs: 60000,
	})

	fail := func(msg string) {
		recordCase(caseResult{
			name:       caseName,
			status:     "FAIL",
			engine:     res.Metadata.Engine,
			statusCode: res.Metadata.StatusCode,
			elapsed:    elapsed,
			detail:     msg,
		})
		t.Fatal(msg)
	}

	if res.Metadata.Engine != "browser" {
		fail(fmt.Sprintf("engine = %q, want browser (escalated=%v reason=%q)", res.Metadata.Engine, res.Metadata.Escalated, res.Metadata.EscalatedReason))
	}
	if !res.Metadata.Escalated {
		fail("expected escalated=true for SPA shell")
	}
	if !strings.Contains(strings.ToLower(res.Markdown), "todos") {
		fail(fmt.Sprintf("rendered markdown missing 'todos' heading (len=%d)", len(res.Markdown)))
	}

	recordCase(caseResult{
		name:       caseName,
		status:     "PASS",
		engine:     res.Metadata.Engine,
		statusCode: res.Metadata.StatusCode,
		elapsed:    elapsed,
		detail:     fmt.Sprintf("reason=%s chars=%d", res.Metadata.EscalatedReason, len(res.Markdown)),
	})
}

func TestLiveTLSFingerprint(t *testing.T) {
	const caseName = "tls/peet"
	a := newLiveApp(t, false)

	res, elapsed := scrapeOrSkip(t, a, caseName, pipeline.Request{
		URL:       "https://tls.peet.ws/api/all",
		Render:    pipeline.RenderHTTP,
		TimeoutMs: 30000,
		Formats:   []string{pipeline.FormatRawHTML},
	})

	fail := func(msg string) {
		recordCase(caseResult{
			name:       caseName,
			status:     "FAIL",
			engine:     res.Metadata.Engine,
			statusCode: res.Metadata.StatusCode,
			elapsed:    elapsed,
			detail:     msg,
		})
		t.Fatal(msg)
	}

	var fp struct {
		HTTPVersion string `json:"http_version"`
		UserAgent   string `json:"user_agent"`
		TLS         struct {
			JA3     string `json:"ja3"`
			JA3Hash string `json:"ja3_hash"`
			JA4     string `json:"ja4"`
		} `json:"tls"`
		HTTP2 map[string]any `json:"http2"`
	}
	if err := json.Unmarshal([]byte(res.RawHTML), &fp); err != nil {
		fail(fmt.Sprintf("parse tls.peet.ws JSON: %v", err))
	}
	if fp.HTTPVersion != "h2" {
		fail(fmt.Sprintf("http_version = %q, want h2", fp.HTTPVersion))
	}
	if !strings.Contains(fp.UserAgent, "Chrome/") || !strings.Contains(fp.UserAgent, "AppleWebKit/") {
		fail(fmt.Sprintf("user_agent = %q, want Chrome family", fp.UserAgent))
	}
	if fp.TLS.JA3 == "" || len(fp.TLS.JA3Hash) != 32 {
		fail(fmt.Sprintf("unexpected JA3 fields: ja3_len=%d ja3_hash=%q", len(fp.TLS.JA3), fp.TLS.JA3Hash))
	}
	if !strings.HasPrefix(fp.TLS.JA4, "t13") {
		fail(fmt.Sprintf("ja4 = %q, want TLS 1.3 prefix t13", fp.TLS.JA4))
	}
	if len(fp.HTTP2) == 0 {
		fail("missing http2 fingerprint section")
	}

	recordCase(caseResult{
		name:       caseName,
		status:     "PASS",
		engine:     res.Metadata.Engine,
		statusCode: res.Metadata.StatusCode,
		elapsed:    elapsed,
		detail:     fmt.Sprintf("http=%s ja4=%s", fp.HTTPVersion, fp.TLS.JA4),
	})
}

func TestLiveSSRF(t *testing.T) {
	const caseName = "ssrf/localtest"
	const host = "localtest.me"

	start := time.Now()
	ips, err := net.DefaultResolver.LookupIPAddr(t.Context(), host)
	if err != nil || len(ips) == 0 {
		elapsed := time.Since(start)
		recordCase(caseResult{
			name:    caseName,
			status:  "SKIP",
			elapsed: elapsed,
			detail:  fmt.Sprintf("DNS lookup failed: %v", err),
		})
		t.Skipf("DNS cannot resolve %s: %v", host, err)
	}

	a := newLiveApp(t, false)
	reqStart := time.Now()
	res, err := a.Pipeline.Scrape(t.Context(), pipeline.Request{
		URL:       "https://" + host + "/",
		Render:    pipeline.RenderHTTP,
		TimeoutMs: 10000,
	})
	elapsed := time.Since(reqStart)

	if err == nil {
		msg := fmt.Sprintf("expected %s, got HTTP %d", rcerr.CodeSSRFBlocked, res.Metadata.StatusCode)
		recordCase(caseResult{name: caseName, status: "FAIL", statusCode: res.Metadata.StatusCode, elapsed: elapsed, detail: msg})
		t.Fatal(msg)
	}
	code, ok := rcerr.CodeOf(err)
	if !ok || code != rcerr.CodeSSRFBlocked {
		msg := fmt.Sprintf("error code = %q, want %q (%v)", code, rcerr.CodeSSRFBlocked, err)
		recordCase(caseResult{name: caseName, status: "FAIL", elapsed: elapsed, detail: msg})
		t.Fatal(msg)
	}

	recordCase(caseResult{
		name:    caseName,
		status:  "PASS",
		elapsed: elapsed,
		detail:  fmt.Sprintf("blocked %s -> %s", host, ips[0].IP),
	})
}

func TestLiveBatch(t *testing.T) {
	const caseName = "batch/20-urls"
	urls := []string{
		"https://example.com/",
		"https://www.iana.org/domains/reserved",
		"https://go.dev/doc/",
		"https://pkg.go.dev/fmt",
		"https://pkg.go.dev/io",
		"https://developer.mozilla.org/en-US/docs/Web/HTTP/Methods/GET",
		"https://developer.mozilla.org/en-US/docs/Web/HTTP/Status",
		"https://en.wikipedia.org/wiki/Markdown",
		"https://en.wikipedia.org/wiki/HTTP_cookie",
		"https://www.rfc-editor.org/rfc/rfc2119.txt",
		"https://www.rfc-editor.org/rfc/rfc6749.txt",
		"https://github.com/golang/go",
		"https://github.com/google/uuid",
		"https://news.ycombinator.com/news",
		"https://go.dev/blog/generics-next-step",
		"https://www.sqlite.org/about.html",
		"https://www.python.org/about/",
		"https://www.rust-lang.org/learn",
		"https://semver.org/",
		"https://www.json.org/json-en.html",
	}

	reqs := make([]pipeline.Request, len(urls))
	for i, u := range urls {
		reqs[i] = pipeline.Request{
			URL:       u,
			Render:    pipeline.RenderHTTP,
			TimeoutMs: 30000,
		}
	}

	a := newLiveApp(t, false)
	start := time.Now()
	var (
		successes   int
		unreachable int
		failures    int
	)
	a.Pipeline.ScrapeBatch(t.Context(), reqs, func(idx int, res *pipeline.Result, err error) {
		if err != nil {
			if isOriginUnreachable(err) {
				unreachable++
			} else {
				failures++
			}
			t.Logf("batch[%02d] %s error: %v", idx, urls[idx], err)
			return
		}
		if res == nil {
			failures++
			t.Logf("batch[%02d] %s nil result", idx, urls[idx])
			return
		}
		if res.Metadata.StatusCode == http.StatusTooManyRequests || res.Metadata.StatusCode >= http.StatusInternalServerError || res.Metadata.Blocked {
			unreachable++
			t.Logf("batch[%02d] %s transient status=%d blocked=%v", idx, urls[idx], res.Metadata.StatusCode, res.Metadata.Blocked)
			return
		}
		if res.Metadata.StatusCode < http.StatusOK || res.Metadata.StatusCode >= http.StatusMultipleChoices || strings.TrimSpace(res.Markdown) == "" {
			failures++
			t.Logf("batch[%02d] %s bad response status=%d markdown_len=%d", idx, urls[idx], res.Metadata.StatusCode, len(res.Markdown))
			return
		}
		successes++
	})
	elapsed := time.Since(start)
	peakRSS := readPeakRSS()
	t.Logf("batch complete: %d/%d succeeded (unreachable=%d failures=%d) in %s, peak RSS (VmHWM): %s",
		successes, len(urls), unreachable, failures, elapsed.Round(time.Millisecond), peakRSS)

	verdict, need := batchVerdict(len(urls), successes, unreachable, failures)
	switch verdict {
	case "skip":
		msg := fmt.Sprintf("only %d/%d reachable (< %d required), successes=%d unreachable=%d failures=%d, rss=%s",
			len(urls)-unreachable, len(urls), minReachableBatch, successes, unreachable, failures, peakRSS)
		recordCase(caseResult{
			name:    caseName,
			status:  "SKIP",
			engine:  "http",
			elapsed: elapsed,
			detail:  msg,
		})
		t.Skip(msg)
	case "fail":
		msg := fmt.Sprintf("%d/%d reachable succeeded (< %d required), unreachable=%d failures=%d, rss=%s",
			successes, len(urls)-unreachable, need, unreachable, failures, peakRSS)
		recordCase(caseResult{
			name:    caseName,
			status:  "FAIL",
			engine:  "http",
			elapsed: elapsed,
			detail:  msg,
		})
		t.Fatal(msg)
	default:
		recordCase(caseResult{
			name:    caseName,
			status:  "PASS",
			engine:  "http",
			elapsed: elapsed,
			detail:  fmt.Sprintf("%d/%d reachable ok (need %d, unreachable=%d, failures=%d) rss=%s", successes, len(urls)-unreachable, need, unreachable, failures, peakRSS),
		})
	}
}

const minReachableBatch = 10

// batchVerdict returns "skip", "fail", or "pass" and the required success count for a batch run based on reachable
// origins (total - unreachable). When fewer than 10 origins are reachable, the batch skips rather than failing on a
// degraded network; otherwise at least ceil(0.9 * reachable) successes are required.
func batchVerdict(total, successes, unreachable, _ int) (verdict string, need int) {
	reachable := total - unreachable
	if reachable < minReachableBatch {
		return "skip", 0
	}
	need = (reachable*9 + 9) / 10
	if successes < need {
		return "fail", need
	}
	return "pass", need
}

func TestBatchVerdict(t *testing.T) {
	cases := []struct {
		name        string
		total       int
		successes   int
		unreachable int
		failures    int
		wantVerdict string
		wantNeed    int
	}{
		{name: "20/20", total: 20, successes: 20, unreachable: 0, failures: 0, wantVerdict: "pass", wantNeed: 18},
		{name: "18/20_with_2_failures", total: 20, successes: 18, unreachable: 0, failures: 2, wantVerdict: "pass", wantNeed: 18},
		{name: "17/20_with_3_failures", total: 20, successes: 17, unreachable: 0, failures: 3, wantVerdict: "fail", wantNeed: 18},
		{name: "10_success_10_unreachable", total: 20, successes: 10, unreachable: 10, failures: 0, wantVerdict: "pass", wantNeed: 9},
		{name: "9_success_11_unreachable_skip", total: 20, successes: 9, unreachable: 11, failures: 0, wantVerdict: "skip", wantNeed: 0},
		{name: "0_success_20_unreachable_skip", total: 20, successes: 0, unreachable: 20, failures: 0, wantVerdict: "skip", wantNeed: 0},
		{name: "17_success_1_failure_2_unreachable", total: 20, successes: 17, unreachable: 2, failures: 1, wantVerdict: "pass", wantNeed: 17},
		{name: "16_success_2_failures_2_unreachable", total: 20, successes: 16, unreachable: 2, failures: 2, wantVerdict: "fail", wantNeed: 17},
		{name: "15_success_3_failures_2_unreachable", total: 20, successes: 15, unreachable: 2, failures: 3, wantVerdict: "fail", wantNeed: 17},
		{name: "14_success_4_failures_2_unreachable", total: 20, successes: 14, unreachable: 2, failures: 4, wantVerdict: "fail", wantNeed: 17},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotVerdict, gotNeed := batchVerdict(tc.total, tc.successes, tc.unreachable, tc.failures)
			if gotVerdict != tc.wantVerdict || gotNeed != tc.wantNeed {
				t.Fatalf("batchVerdict(%d, %d, %d, %d) = (%q, %d), want (%q, %d)",
					tc.total, tc.successes, tc.unreachable, tc.failures, gotVerdict, gotNeed, tc.wantVerdict, tc.wantNeed)
			}
		})
	}
}

func TestEnsureShortBrowserRuntimeDir(t *testing.T) {
	t.Run("long_tmpdir_without_short_dir_skips", func(t *testing.T) {
		longTmp := filepath.Join(t.TempDir(), strings.Repeat("x", maxBrowserTmpDirLen))
		if err := os.Mkdir(longTmp, 0o700); err != nil {
			t.Fatalf("mkdir long tmp: %v", err)
		}
		reachedAfter := false
		skipped := false
		t.Run("inner", func(t *testing.T) {
			t.Setenv("TMPDIR", longTmp)
			t.Setenv(envShortDir, "")
			t.Setenv("XDG_RUNTIME_DIR", "/nonexistent-user-runtime-dir")
			t.Cleanup(func() {
				skipped = t.Skipped()
			})
			ensureShortBrowserRuntimeDir(t, "")
			reachedAfter = true
		})
		if reachedAfter || !skipped {
			t.Fatalf("expected skip when TMPDIR > %d and %s is empty (reachedAfter=%v skipped=%v)",
				maxBrowserTmpDirLen, envShortDir, reachedAfter, skipped)
		}
	})

	t.Run("long_tmpdir_with_short_dir_sets_xdg_runtime_dir", func(t *testing.T) {
		longTmp := filepath.Join(t.TempDir(), strings.Repeat("x", maxBrowserTmpDirLen))
		if err := os.Mkdir(longTmp, 0o700); err != nil {
			t.Fatalf("mkdir long tmp: %v", err)
		}
		shortRoot := t.TempDir()
		var gotRuntime string
		t.Run("inner", func(t *testing.T) {
			t.Setenv("TMPDIR", longTmp)
			t.Setenv(envShortDir, shortRoot)
			t.Setenv("XDG_RUNTIME_DIR", "/nonexistent-user-runtime-dir")
			ensureShortBrowserRuntimeDir(t, "")
			gotRuntime = os.Getenv("XDG_RUNTIME_DIR")
		})
		if !strings.HasPrefix(gotRuntime, shortRoot+string(filepath.Separator)) {
			t.Fatalf("XDG_RUNTIME_DIR = %q, want prefix %q", gotRuntime, shortRoot)
		}
	})
}
