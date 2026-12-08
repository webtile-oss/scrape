package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

const scrapeArticle = `<!doctype html>
<html lang="en">
<head><title>Greeting Page</title></head>
<body>
<article>
<h1>Hello Heading</h1>
<p>Some body text.</p>
<a href="/inside">inside link</a>
<a href="https://other.example/out">outside link</a>
</article>
</body>
</html>`

// newScrapeServer serves the article at /page, a truncated PDF at /broken.pdf, the X-Test header value at /echo,
// and a 404 elsewhere.
func newScrapeServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(scrapeArticle))
	})
	mux.HandleFunc("/broken.pdf", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.4 truncated"))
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

func TestScrapeMarkdown(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/page", "--allow-private"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "# Hello Heading") {
		t.Fatalf("stdout %q does not contain the markdown heading", stdout.String())
	}
	if strings.Contains(stdout.String(), "success") {
		t.Fatalf("plain output must not be JSON: %q", stdout.String())
	}
}

func TestScrapeJSON(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/page", "--allow-private", "--json"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	var out struct {
		Success  bool   `json:"success"`
		Markdown string `json:"markdown"`
		Metadata struct {
			Title      string `json:"title"`
			SourceURL  string `json:"sourceURL"`
			StatusCode int    `json:"statusCode"`
			Engine     string `json:"engine"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("stdout %q is not JSON: %v", stdout.String(), err)
	}
	if !out.Success || !strings.Contains(out.Markdown, "Hello Heading") {
		t.Fatalf("envelope = %+v, want success with markdown", out)
	}
	if out.Metadata.Title != "Greeting Page" || out.Metadata.StatusCode != http.StatusOK || out.Metadata.Engine != "http" {
		t.Fatalf("metadata = %+v", out.Metadata)
	}
	if out.Metadata.SourceURL != srv.URL+"/page" {
		t.Fatalf("sourceURL = %q, want %q", out.Metadata.SourceURL, srv.URL+"/page")
	}
}

// TestScrapeWarningOutput checks that an extraction warning stays in metadata with --json, and that plain output
// prints it as one "warning:" line on stderr while stdout keeps only the requested field.
func TestScrapeWarningOutput(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	var jsonOut, jsonErr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/broken.pdf", "--allow-private", "--json"}, &jsonOut, &jsonErr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, jsonErr.String())
	}
	var out struct {
		Metadata struct {
			Warning string `json:"warning"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &out); err != nil {
		t.Fatalf("stdout %q is not JSON: %v", jsonOut.String(), err)
	}
	if out.Metadata.Warning == "" {
		t.Fatalf("metadata.warning is empty for a truncated PDF: %q", jsonOut.String())
	}
	if jsonErr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty with --json", jsonErr.String())
	}

	var stdout, stderr bytes.Buffer
	code = Execute([]string{"scrape", srv.URL + "/broken.pdf", "--allow-private"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if want := "warning: " + out.Metadata.Warning + "\n"; stderr.String() != want {
		t.Fatalf("stderr = %q, want %q", stderr.String(), want)
	}
	if strings.Contains(stdout.String(), "warning") {
		t.Fatalf("stdout = %q, want only the requested field", stdout.String())
	}
}

func TestScrapeLinksOnePerLine(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/page", "--allow-private", "--format", "links", "--only-main-content=false"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	want := srv.URL + "/inside\nhttps://other.example/out\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestScrapeJSONLinksKey(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/page", "--allow-private", "--format", "links", "--json", "--only-main-content=false"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	var out struct {
		Success bool     `json:"success"`
		Links   []string `json:"links"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("stdout %q is not JSON: %v", stdout.String(), err)
	}
	if !out.Success || len(out.Links) != 2 {
		t.Fatalf("envelope = %+v, want success with two links", out)
	}
}

func TestScrapeHeaderFlag(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/echo", "--allow-private", "--header", "X-Test: forwarded"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if stdout.String() != "forwarded\n" {
		t.Fatalf("stdout = %q, want the echoed header", stdout.String())
	}
}

func TestScrapeErrorOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		args             []string
		wantCode         int
		wantStderr       string
		wantStderrPrefix string
	}{
		{
			name:       "invalid scheme prints code and message on stderr",
			args:       []string{"scrape", "ftp://example.com/file"},
			wantCode:   1,
			wantStderr: "INVALID_URL: scheme must be http or https\n",
		},
		{
			// A missing explicit binary keeps the test independent of the Chrome installed on the host.
			name:             "browser render without a browser binary",
			args:             []string{"scrape", "https://example.com", "--render", "browser", "--browser-bin", "/nonexistent/webtile-scrape-test-browser"},
			wantCode:         1,
			wantStderrPrefix: "BROWSER_UNAVAILABLE: no Chrome/Chromium binary found; install one or set --browser-bin",
		},
		{
			name:     "SSRF refusal without allow-private",
			args:     []string{"scrape", "PLACEHOLDER"},
			wantCode: 1,
		},
	}

	srv := newScrapeServer(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			args := append([]string{}, tt.args...)
			if args[1] == "PLACEHOLDER" {
				args[1] = srv.URL + "/page"
			}
			var stdout, stderr bytes.Buffer
			code := Execute(args, &stdout, &stderr)

			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if tt.wantStderr != "" && stderr.String() != tt.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
			if tt.wantStderrPrefix != "" && !strings.HasPrefix(stderr.String(), tt.wantStderrPrefix) {
				t.Fatalf("stderr = %q, want prefix %q", stderr.String(), tt.wantStderrPrefix)
			}
			if tt.wantStderr == "" && tt.wantStderrPrefix == "" && !strings.HasPrefix(stderr.String(), "SSRF_BLOCKED: ") {
				t.Fatalf("stderr = %q, want an SSRF_BLOCKED line", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty output on error", stdout.String())
			}
		})
	}
}

func TestScrapeJSONErrorOutput(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", "ftp://example.com/file", "--json"}, &stdout, &stderr)

	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr %q)", code, stderr.String())
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("stdout %q is not JSON: %v", stdout.String(), err)
	}
	want := map[string]any{
		"success": false,
		"code":    "INVALID_URL",
		"error":   "scheme must be http or https",
	}
	if len(out) != len(want) {
		t.Fatalf("envelope = %v, want %v", out, want)
	}
	for k, v := range want {
		if out[k] != v {
			t.Fatalf("envelope[%q] = %v, want %v", k, out[k], v)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty with --json", stderr.String())
	}
}

func TestScrapeUsageErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
	}{
		{name: "no URL", args: []string{"scrape"}},
		{name: "two URLs", args: []string{"scrape", "https://a.example", "https://b.example"}},
		{name: "unknown flag", args: []string{"scrape", "https://example.com", "--bogus"}},
		{name: "unknown format", args: []string{"scrape", "https://example.com", "--format", "pdf"}},
		{name: "unknown render mode", args: []string{"scrape", "https://example.com", "--render", "turbo"}},
		{name: "non-numeric timeout", args: []string{"scrape", "https://example.com", "--timeout-ms", "soon"}},
		{name: "unknown TLS profile", args: []string{"scrape", "https://example.com", "--tls-profile", "opera"}},
		{name: "zero max body", args: []string{"scrape", "https://example.com", "--max-body-mb", "0"}},
		{name: "unknown log level", args: []string{"scrape", "https://example.com", "--log-level", "trace"}},
		{name: "header without colon", args: []string{"scrape", "https://example.com", "--header", "NoColon"}},
		{name: "header with empty key", args: []string{"scrape", "https://example.com", "--header", ": value"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			code := Execute(tt.args, &stdout, &stderr)

			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr %q)", code, stderr.String())
			}
			if stderr.Len() == 0 {
				t.Fatal("expected a diagnostic on stderr")
			}
		})
	}
}

func TestScrapeSSRFRefusedWithoutAllowPrivate(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/page"}, &stdout, &stderr)

	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "SSRF_BLOCKED") {
		t.Fatalf("stderr = %q, want SSRF_BLOCKED", stderr.String())
	}
}

// TestScrapeFlagOverridesInvalidEnv checks that a flag replaces an invalid WEBTILE_SCRAPE_* value before validation.
// It is not parallel: it sets process environment variables.
func TestScrapeFlagOverridesInvalidEnv(t *testing.T) {
	srv := newScrapeServer(t)
	t.Setenv("WEBTILE_SCRAPE_LOG_LEVEL", "bogus")
	t.Setenv("WEBTILE_SCRAPE_MAX_BODY_MB", "0")

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/page", "--allow-private", "--log-level", "info", "--max-body-mb", "5"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = Execute([]string{"scrape", srv.URL + "/page", "--allow-private"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code = %d without flag overrides, want 2 (stderr %q)", code, stderr.String())
	}
}

func TestReportScrapeErrorCodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		err        error
		wantStderr string
	}{
		{
			name:       "invalid request code is printed unchanged",
			err:        rcerr.New(rcerr.CodeInvalidRequest, "includeTags or excludeTags contains an invalid CSS selector"),
			wantStderr: "INVALID_REQUEST: includeTags or excludeTags contains an invalid CSS selector\n",
		},
		{
			name:       "extract failed code is printed unchanged",
			err:        rcerr.New(rcerr.CodeExtractFailed, "extraction panicked"),
			wantStderr: "EXTRACT_FAILED: extraction panicked\n",
		},
		{
			name:       "plain error keeps the fetch failed mapping",
			err:        errors.New("connection reset"),
			wantStderr: "FETCH_FAILED: connection reset\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			if code := reportScrapeError(tt.err, false, &stdout, &stderr); code != exitFailure {
				t.Fatalf("exit code = %d, want %d", code, exitFailure)
			}
			if stderr.String() != tt.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

// TestScrapeEnvIgnoredWhenFlagSet checks that an unparseable WEBTILE_SCRAPE_* value is ignored when its flag is set, and
// still exits 2 when no flag replaces it. It is not parallel: it sets process environment variables.
func TestScrapeEnvIgnoredWhenFlagSet(t *testing.T) {
	srv := newScrapeServer(t)
	tests := []struct {
		name     string
		env      map[string]string
		args     []string
		wantCode int
		wantErr  string
	}{
		{
			name:     "allow-private flag replaces unparseable env",
			env:      map[string]string{"WEBTILE_SCRAPE_ALLOW_PRIVATE": "notabool"},
			args:     []string{"--allow-private=false"},
			wantCode: 1,
			wantErr:  "SSRF_BLOCKED",
		},
		{
			name:     "max-body-mb flag replaces unparseable env",
			env:      map[string]string{"WEBTILE_SCRAPE_MAX_BODY_MB": "abc"},
			args:     []string{"--allow-private", "--max-body-mb=5"},
			wantCode: 0,
		},
		{
			name:     "unparseable allow-private env without its flag exits 2",
			env:      map[string]string{"WEBTILE_SCRAPE_ALLOW_PRIVATE": "notabool"},
			args:     nil,
			wantCode: 2,
		},
		{
			name:     "unparseable max-body-mb env without its flag exits 2",
			env:      map[string]string{"WEBTILE_SCRAPE_MAX_BODY_MB": "abc"},
			args:     []string{"--allow-private"},
			wantCode: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			args := append([]string{"scrape", srv.URL + "/page"}, tt.args...)

			var stdout, stderr bytes.Buffer
			code := Execute(args, &stdout, &stderr)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if tt.wantErr != "" && !strings.Contains(stderr.String(), tt.wantErr) {
				t.Fatalf("stderr = %q, want %s", stderr.String(), tt.wantErr)
			}
		})
	}
}

// TestScrapeScreenshotFullPageNeedsScreenshotFormat checks that --screenshot-full-page without --format screenshot is
// a usage error with no output, in single and batch mode.
func TestScrapeScreenshotFullPageNeedsScreenshotFormat(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
	}{
		{name: "single URL", args: []string{"scrape", "https://example.com", "--screenshot-full-page"}},
		{name: "markdown format", args: []string{"scrape", "https://example.com", "--format", "markdown", "--screenshot-full-page"}},
		{name: "batch", args: []string{"scrape", "--batch", "-", "--screenshot-full-page"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			code := Execute(tt.args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr %q)", code, stderr.String())
			}
			if want := "webtile-scrape: --screenshot-full-page requires --format screenshot\n"; stderr.String() != want {
				t.Fatalf("stderr = %q, want %q", stderr.String(), want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

// TestScrapeRangeFlagMessages checks that --timeout-ms and --max-chars outside their ranges are usage errors that name the
// flag and its range.
func TestScrapeRangeFlagMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		wantLine string
	}{
		{name: "timeout zero", args: []string{"--timeout-ms", "0"}, wantLine: "webtile-scrape: --timeout-ms must be between 1000 and 120000, got 0\n"},
		{name: "timeout negative", args: []string{"--timeout-ms", "-5"}, wantLine: "webtile-scrape: --timeout-ms must be between 1000 and 120000, got -5\n"},
		{name: "timeout below range", args: []string{"--timeout-ms", "999"}, wantLine: "webtile-scrape: --timeout-ms must be between 1000 and 120000, got 999\n"},
		{name: "timeout above range", args: []string{"--timeout-ms", "120001"}, wantLine: "webtile-scrape: --timeout-ms must be between 1000 and 120000, got 120001\n"},
		{name: "max-chars zero", args: []string{"--max-chars", "0"}, wantLine: "webtile-scrape: --max-chars must be between 500 and 500000, got 0\n"},
		{name: "max-chars negative", args: []string{"--max-chars", "-1"}, wantLine: "webtile-scrape: --max-chars must be between 500 and 500000, got -1\n"},
		{name: "max-chars below range", args: []string{"--max-chars", "499"}, wantLine: "webtile-scrape: --max-chars must be between 500 and 500000, got 499\n"},
		{name: "max-chars above range", args: []string{"--max-chars", "500001"}, wantLine: "webtile-scrape: --max-chars must be between 500 and 500000, got 500001\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			args := append([]string{"scrape", "https://example.com"}, tt.args...)
			var stdout, stderr bytes.Buffer
			code := Execute(args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr %q)", code, stderr.String())
			}
			if stderr.String() != tt.wantLine {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tt.wantLine)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

// TestScrapeRangeBoundariesAccepted checks that the smallest and largest --timeout-ms and --max-chars values scrape.
func TestScrapeRangeBoundariesAccepted(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	tests := []struct {
		name string
		args []string
	}{
		{name: "timeout at the minimum", args: []string{"--timeout-ms", "1000"}},
		{name: "timeout at the maximum", args: []string{"--timeout-ms", "120000"}},
		{name: "max-chars at the minimum", args: []string{"--max-chars", "500"}},
		{name: "max-chars at the maximum", args: []string{"--max-chars", "500000"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			args := append([]string{"scrape", srv.URL + "/page", "--allow-private"}, tt.args...)
			var stdout, stderr bytes.Buffer
			code := Execute(args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
			}
		})
	}
}

// TestScrapeInterruptedSingle checks that a single scrape whose context is cancelled prints nothing on stdout, writes the
// interrupt notice to stderr, and returns exitInterrupted, with or without --json.
func TestScrapeInterruptedSingle(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	tests := []struct {
		name string
		args []string
	}{
		{name: "markdown", args: []string{srv.URL + "/page", "--allow-private"}},
		{name: "json", args: []string{srv.URL + "/page", "--allow-private", "--json"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var stdout, stderr bytes.Buffer
			code := executeScrape(ctx, append([]string{}, tt.args...), nil, &stdout, &stderr)
			if code != exitInterrupted {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitInterrupted, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want nothing", stdout.String())
			}
			if stderr.String() != "webtile-scrape: interrupted\n" {
				t.Fatalf("stderr = %q, want the interrupt notice", stderr.String())
			}
		})
	}
}

func TestScrapeBadWGConfigExits2WithoutSecrets(t *testing.T) {
	t.Parallel()

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)

	cases := []struct {
		name    string
		skipWin bool
		wgPath  string
	}{
		{name: "missing wg config", wgPath: filepath.Join(t.TempDir(), "missing.conf")},
		{name: "loose 0644 permissions", skipWin: true, wgPath: writeCLITestWGConfig(t, 0o644, clientKeys, peerKeys, pskKeys, "127.0.0.1:51820")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.skipWin && runtime.GOOS == "windows" {
				t.Skip("POSIX file permissions are not enforced on windows")
			}
			var stdout, stderr bytes.Buffer
			code := Execute([]string{"scrape", "https://example.com", "--egress", "wireguard", "--wg-config", tc.wgPath}, &stdout, &stderr)
			if code != exitUsage {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitUsage, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
			assertNoWGSecrets(t, stderr.String(), clientKeys, peerKeys, pskKeys)
		})
	}
}

// TestScrapeThinContentWarningAndJSONOrder checks that plain CLI output warns on stderr for thin HTML pages and that
// --json serializes success and metadata before the content field, including thinContent and httpError.
func TestScrapeThinContentWarningAndJSONOrder(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)

	var plainOut, plainErr bytes.Buffer
	if code := Execute([]string{"scrape", srv.URL + "/page", "--allow-private"}, &plainOut, &plainErr); code != exitOK {
		t.Fatalf("plain exit code = %d, want 0 (stderr %q)", code, plainErr.String())
	}
	if !strings.HasPrefix(plainErr.String(), "warning: thin content ") {
		t.Fatalf("plain stderr = %q, want thin content warning", plainErr.String())
	}

	var jsonOut, jsonErr bytes.Buffer
	if code := Execute([]string{"scrape", srv.URL + "/page", "--allow-private", "--json"}, &jsonOut, &jsonErr); code != exitOK {
		t.Fatalf("json exit code = %d, want 0 (stderr %q)", code, jsonErr.String())
	}
	if jsonErr.Len() != 0 {
		t.Fatalf("json stderr = %q, want empty", jsonErr.String())
	}
	raw := jsonOut.String()
	iSuccess := strings.Index(raw, `"success":true`)
	iMeta := strings.Index(raw, `"metadata":{`)
	iMarkdown := strings.Index(raw, `"markdown":`)
	if iSuccess < 0 || iMeta <= iSuccess || iMarkdown <= iMeta {
		t.Fatalf("json field order wrong (success=%d metadata=%d markdown=%d): %s", iSuccess, iMeta, iMarkdown, raw)
	}
	if !strings.Contains(raw, `"thinContent":true`) || !strings.Contains(raw, `"httpError":false`) {
		t.Fatalf("json missing thinContent/httpError flags: %s", raw)
	}
}
