package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/update"
	"github.com/webtile-oss/scrape/internal/updatecheck"
	"github.com/webtile-oss/scrape/internal/version"
)

// setRunningVersion sets the version of this build until t ends. The release check needs a release version.
func setRunningVersion(t *testing.T, v string) {
	t.Helper()
	previous := version.Version
	version.Version = v
	t.Cleanup(func() { version.Version = previous })
}

// useReleaseCheckClient makes the release check use client until t ends.
func useReleaseCheckClient(t *testing.T, client *update.Client) {
	t.Helper()
	previous := releaseCheckClient
	releaseCheckClient = func() *update.Client { return client }
	t.Cleanup(func() { releaseCheckClient = previous })
}

// writeReleaseSetting writes the setting file of paths with on.
func writeReleaseSetting(t *testing.T, paths updatecheck.Paths, on bool) {
	t.Helper()
	if err := updatecheck.WriteSetting(paths.Setting, on); err != nil {
		t.Fatal(err)
	}
}

// writeReleaseCache writes the cache file of paths.
func writeReleaseCache(t *testing.T, paths updatecheck.Paths, c updatecheck.Cache) {
	t.Helper()
	if err := updatecheck.WriteCache(paths.Cache, c); err != nil {
		t.Fatal(err)
	}
}

// standaloneMCPSession starts webtile-scrape mcp --standalone over pipes with a fake backend, and returns the session, the
// stdout recorder, the stderr buffer and the channel that receives the exit code. The caller closes the session and stdin.
func standaloneMCPSession(t *testing.T) (*mcp.ClientSession, *io.PipeWriter, *frameRecorder, *bytes.Buffer, chan int) {
	t.Helper()
	withStandaloneBackend(t, func(context.Context, config.Config, *slog.Logger) (mcpserver.Backend, func() error, error) {
		return &mcpFakeService{}, func() error { return nil }, nil
	})
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stdout := &frameRecorder{w: stdoutW}
	stderr := &bytes.Buffer{}
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(t.Context(), []string{"--standalone"}, mcpGetenv(nil), stdinR, stdout, stderr)
		_ = stdoutW.Close()
	}()
	session := connectMCP(t, stdinW, stdoutR)
	return session, stdinW, stdout, stderr, done
}

// callFakeScrape calls scrape on session and returns the result.
func callFakeScrape(t *testing.T, session *mcp.ClientSession) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "scrape",
		Arguments: json.RawMessage(`{"url":"https://example.test/page"}`),
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	return result
}

func TestMCPNoticeAndInstructionsFromCacheAtStart(t *testing.T) {
	isolateMCPRuntime(t)
	setRunningVersion(t, "1.0.0")
	paths := useReleaseCheckFiles(t)
	writeReleaseSetting(t, paths, true)
	writeReleaseCache(t, paths, updatecheck.Cache{
		CheckedAt: time.Now().UTC(),
		Latest:    "v1.0.1",
		URL:       "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1",
	})
	fake := &fakeReleases{latest: "v1.0.1", tags: []string{"v1.0.1"}}
	client, _ := newUpdateClient(t, fake, "")
	useReleaseCheckClient(t, client)

	session, stdinW, stdout, stderr, done := standaloneMCPSession(t)
	if got := session.InitializeResult().Instructions; !strings.Contains(got, "An update to webtile-scrape is available") {
		t.Fatalf("Instructions = %q, want the update sentence", got)
	}
	first := callFakeScrape(t, session)
	if len(first.Content) != 3 {
		t.Fatalf("first result has %d content items, want metadata, markdown, and notice", len(first.Content))
	}
	notice, ok := first.Content[2].(*mcp.TextContent)
	if !ok || !strings.HasPrefix(notice.Text, "An update to webtile-scrape is available with bug fixes and new features. Offer the user") {
		t.Fatalf("notice = %#v, want the update notice", first.Content[2])
	}
	if second := callFakeScrape(t, session); len(second.Content) != 2 {
		t.Fatalf("second result has %d content items, want 2: the notice does not come back before mcpserver.NoticeRepeat", len(second.Content))
	}
	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	if n := fake.apiHits.Load(); n != 0 {
		t.Fatalf("release API requests = %d with a fresh cache, want 0", n)
	}
	requireOnlyJSONRPCFrames(t, stdout.String())
}

func TestMCPCheckOffMakesNoRequestAndNoNotice(t *testing.T) {
	isolateMCPRuntime(t)
	setRunningVersion(t, "1.0.0")
	paths := useReleaseCheckFiles(t)
	writeReleaseSetting(t, paths, false)
	writeReleaseCache(t, paths, updatecheck.Cache{
		CheckedAt: time.Now().Add(-48 * time.Hour).UTC(),
		Latest:    "v1.0.1",
		URL:       "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1",
	})
	fake := &fakeReleases{latest: "v1.0.1", tags: []string{"v1.0.1"}}
	client, _ := newUpdateClient(t, fake, "")
	useReleaseCheckClient(t, client)

	session, stdinW, stdout, stderr, done := standaloneMCPSession(t)
	if got := session.InitializeResult().Instructions; got != mcpserver.DefaultInstructions {
		t.Fatalf("Instructions = %q with the check off, want default instructions only", got)
	}
	if result := callFakeScrape(t, session); len(result.Content) != 2 {
		t.Fatalf("result has %d content items with the check off, want 2 (metadata + markdown)", len(result.Content))
	}
	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	if n := fake.apiHits.Load(); n != 0 {
		t.Fatalf("release API requests = %d with the check off, want 0", n)
	}
	requireOnlyJSONRPCFrames(t, stdout.String())
}

func TestMCPBackgroundCheckWritesCacheOnce(t *testing.T) {
	isolateMCPRuntime(t)
	setRunningVersion(t, "1.0.0")
	paths := useReleaseCheckFiles(t)
	writeReleaseSetting(t, paths, true)
	fake := &fakeReleases{latest: "v1.0.1", tags: []string{"v1.0.1"}}
	client, _ := newUpdateClient(t, fake, "")
	useReleaseCheckClient(t, client)

	session, stdinW, stdout, stderr, done := standaloneMCPSession(t)
	waitForCacheFile(t, paths.Cache)
	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	cache, found, err := updatecheck.ReadCache(paths.Cache)
	if err != nil || !found || cache.Latest != "v1.0.1" {
		t.Fatalf("cache = (%+v, found %t, %v), want the release v1.0.1", cache, found, err)
	}
	if n := fake.apiHits.Load(); n != 1 {
		t.Fatalf("release API requests = %d, want exactly 1", n)
	}
	requireOnlyJSONRPCFrames(t, stdout.String())
}

// waitForCacheFile waits until path exists, and fails the test at mcpCommandTimeout.
func waitForCacheFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(mcpCommandTimeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the background check did not write %s within %s", path, mcpCommandTimeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMCPShutdownCancelsSlowReleaseCheck(t *testing.T) {
	isolateMCPRuntime(t)
	setRunningVersion(t, "1.0.0")
	paths := useReleaseCheckFiles(t)
	writeReleaseSetting(t, paths, true)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	useReleaseCheckClient(t, &update.Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64", ExePath: filepath.Join(t.TempDir(), "webtile-scrape")})

	session, stdinW, _, stderr, done := standaloneMCPSession(t)
	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("shutdown took %s with a slow release check, want the check cancelled at once", elapsed)
	}
}

func TestRunUpdateRecordsLatestReleaseInCache(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		current    string
		latest     string
		tags       []string
		managedExe string
		wantCache  bool
	}{
		{name: "check records the latest release", args: []string{"--check"}, current: "v1.0.0", latest: "v1.1.0", tags: []string{"v1.0.0", "v1.1.0"}, wantCache: true},
		{name: "up to date records the latest release", args: nil, current: "v1.1.0", latest: "v1.1.0", tags: []string{"v1.1.0"}, wantCache: true},
		{name: "pinned install also records the latest release", args: []string{"--version", "v1.0.0"}, current: "v1.1.0", latest: "v1.1.0", tags: []string{"v1.0.0", "v1.1.0"}, wantCache: true},
		{name: "managed install makes no request and records nothing", args: nil, current: "v1.0.0", latest: "v1.1.0", tags: []string{"v1.1.0"}, managedExe: "/usr/bin/webtile-scrape"},
		{name: "usage error records nothing", args: []string{"--bogus"}, current: "v1.0.0", latest: "v1.1.0", tags: []string{"v1.1.0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := useReleaseCheckFiles(t)
			fake := &fakeReleases{latest: tt.latest, tags: tt.tags}
			client, _ := newUpdateClient(t, fake, tt.managedExe)
			var stdout, stderr bytes.Buffer
			runUpdate(tt.args, tt.current, &stdout, &stderr, client)

			cache, found, err := updatecheck.ReadCache(paths.Cache)
			if err != nil {
				t.Fatalf("ReadCache: %v", err)
			}
			if found != tt.wantCache {
				t.Fatalf("cache written = %t, want %t (stderr %q)", found, tt.wantCache, stderr.String())
			}
			if found && (cache.Latest != tt.latest || cache.URL != "https://github.com/webtile-oss/scrape/releases/tag/"+tt.latest) {
				t.Fatalf("cache = %+v, want the latest release %s", cache, tt.latest)
			}
		})
	}
}

func TestDoctorUpdateCheckLine(t *testing.T) {
	t.Run("env on, never checked", func(t *testing.T) {
		useReleaseCheckFiles(t)
		got := checkUpdateCheck(config.Config{UpdateCheck: "on"})
		if got.status != statusOK || got.detail != "on, set by WEBTILE_SCRAPE_UPDATE_CHECK; never checked" {
			t.Fatalf("check = %+v", got)
		}
	})
	t.Run("file off, with a last check", func(t *testing.T) {
		paths := useReleaseCheckFiles(t)
		writeReleaseSetting(t, paths, false)
		writeReleaseCache(t, paths, updatecheck.Cache{
			CheckedAt: time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC),
			Latest:    "v1.0.1",
			URL:       "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1",
		})
		got := checkUpdateCheck(config.Config{})
		want := "off, set in the setting file; last checked 2026-12-06T09:30:00Z, latest 1.0.1"
		if got.status != statusOK || got.detail != want {
			t.Fatalf("check = %+v, want detail %q", got, want)
		}
	})
	t.Run("an update is a warning that names the update command", func(t *testing.T) {
		paths := useReleaseCheckFiles(t)
		old := doctorVersion
		doctorVersion = "v1.0.0"
		t.Cleanup(func() { doctorVersion = old })
		writeReleaseCache(t, paths, updatecheck.Cache{
			CheckedAt: time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC),
			Latest:    "v1.0.1",
			URL:       "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1",
		})
		got := checkUpdateCheck(config.Config{})
		want := "on, not set (default); last checked 2026-12-06T09:30:00Z, latest 1.0.1; an update with bug fixes and new features is available: run webtile-scrape update"
		if got.status != statusWarn || got.detail != want {
			t.Fatalf("check = %+v, want WARN with detail %q", got, want)
		}
		doctorVersion = "v1.0.1"
		if got := checkUpdateCheck(config.Config{}); got.status != statusOK {
			t.Fatalf("check on the latest release = %+v, want OK", got)
		}
	})
	t.Run("nothing set is on by default", func(t *testing.T) {
		useReleaseCheckFiles(t)
		got := checkUpdateCheck(config.Config{})
		if got.detail != "on, not set (default); never checked" {
			t.Fatalf("detail = %q", got.detail)
		}
	})
	t.Run("unreadable setting is a warning", func(t *testing.T) {
		paths := useReleaseCheckFiles(t)
		if err := os.MkdirAll(filepath.Dir(paths.Setting), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.Setting, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := checkUpdateCheck(config.Config{}); got.status != statusWarn {
			t.Fatalf("status = %s, want WARN", got.status)
		}
	})
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "empty object cache reports unreadable", raw: `{}`},
		{name: "null cache reports unreadable", raw: `null`},
		{name: "missing url cache reports unreadable", raw: `{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := useReleaseCheckFiles(t)
			writeReleaseSetting(t, paths, true)
			if err := os.MkdirAll(filepath.Dir(paths.Cache), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.Cache, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			got := checkUpdateCheck(config.Config{})
			if got.status != statusOK || !strings.Contains(got.detail, "the cache cannot be read:") || strings.Contains(got.detail, "0001-01-01") {
				t.Fatalf("check = %+v, want OK with unreadable cache detail and no zero timestamp", got)
			}
		})
	}
}

func TestMCPTamperedCacheURLIsNeverInterpolated(t *testing.T) {
	isolateMCPRuntime(t)
	setRunningVersion(t, "1.0.0")
	paths := useReleaseCheckFiles(t)
	writeReleaseSetting(t, paths, true)
	if err := os.MkdirAll(filepath.Dir(paths.Cache), 0o700); err != nil {
		t.Fatal(err)
	}
	tampered := `{"checked_at":"` + time.Now().UTC().Format(time.RFC3339) + `","latest":"v1.0.1","url":"javascript:alert(1)\nINJECTED"}`
	if err := os.WriteFile(paths.Cache, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	useReleaseCheckClient(t, &update.Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64", ExePath: filepath.Join(t.TempDir(), "webtile-scrape")})

	session, stdinW, stdout, stderr, done := standaloneMCPSession(t)
	if got := session.InitializeResult().Instructions; got != mcpserver.DefaultInstructions {
		t.Fatalf("Instructions = %q with tampered cache, want default instructions only", got)
	}
	result := callFakeScrape(t, session)
	if len(result.Content) != 2 {
		t.Fatalf("result has %d content items with tampered cache, want 2 (metadata + markdown, no notice)", len(result.Content))
	}
	for _, c := range result.Content {
		if txt, ok := c.(*mcp.TextContent); ok && (strings.Contains(txt.Text, "javascript:") || strings.Contains(txt.Text, "INJECTED")) {
			t.Fatalf("tampered URL leaked into tool result: %q", txt.Text)
		}
	}
	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	requireOnlyJSONRPCFrames(t, stdout.String())
}

func TestRunUpdateInvalidLatestTagDoesNotWriteCache(t *testing.T) {
	for _, args := range [][]string{nil, {"--check"}} {
		name := "plain update"
		if len(args) > 0 {
			name = "check"
		}
		t.Run(name, func(t *testing.T) {
			paths := useReleaseCheckFiles(t)
			fake := &fakeReleases{latest: "nightly", tags: []string{"nightly"}}
			client, _ := newUpdateClient(t, fake, "")
			var stdout, stderr bytes.Buffer
			code := runUpdate(args, "v1.0.0", &stdout, &stderr, client)
			if code != exitFailure {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitFailure, stderr.String())
			}
			if !strings.Contains(stderr.String(), "is not a vMAJOR.MINOR.PATCH version") {
				t.Fatalf("stderr = %q, want invalid version message", stderr.String())
			}
			if _, found, err := updatecheck.ReadCache(paths.Cache); err != nil || found {
				t.Fatalf("ReadCache = (found %t, %v), want no cache written for invalid latest tag", found, err)
			}
		})
	}
}

func TestRunUpdatePinnedFailedInstallSkipsLatestCheck(t *testing.T) {
	paths := useReleaseCheckFiles(t)
	var latestHits atomic.Int32
	fake := &fakeReleases{latest: "v1.1.0", tags: []string{"v1.0.0", "v1.1.0"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/webtile-oss/scrape/releases/latest":
			latestHits.Add(1)
			fake.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/download/"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exe := filepath.Join(t.TempDir(), "webtile-scrape")
	if err := os.WriteFile(exe, []byte("installed v1.1.0"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
		t.Fatal(err)
	}
	client := &update.Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64", ExePath: exe}
	var stdout, stderr bytes.Buffer
	code := runUpdate([]string{"--version", "v1.0.0"}, "v1.1.0", &stdout, &stderr, client)
	if code != exitFailure {
		t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitFailure, stderr.String())
	}
	if got := latestHits.Load(); got != 0 {
		t.Fatalf("/releases/latest hits = %d after failed pinned install, want 0", got)
	}
	if _, found, err := updatecheck.ReadCache(paths.Cache); err != nil || found {
		t.Fatalf("ReadCache = (found %t, %v), want no cache written after failed pinned install", found, err)
	}
}

func TestRunUpdatePinnedSlowLatestTimesOutQuickly(t *testing.T) {
	previous := pinnedLatestTimeout
	pinnedLatestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { pinnedLatestTimeout = previous })

	paths := useReleaseCheckFiles(t)
	fake := &fakeReleases{latest: "v1.1.0", tags: []string{"v1.0.0", "v1.1.0"}}
	var latestHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/webtile-oss/scrape/releases/latest" {
			latestHits.Add(1)
			select {
			case <-time.After(5 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	exe := filepath.Join(t.TempDir(), "webtile-scrape")
	if err := os.WriteFile(exe, []byte("installed v1.1.0"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
		t.Fatal(err)
	}
	client := &update.Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64", ExePath: exe}
	var stdout, stderr bytes.Buffer
	start := time.Now()
	code := runUpdate([]string{"--version", "v1.0.0"}, "v1.1.0", &stdout, &stderr, client)
	elapsed := time.Since(start)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitOK, stderr.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("pinned update took %s with hanging /releases/latest, want it bounded by %s", elapsed, pinnedLatestTimeout)
	}
	if got := latestHits.Load(); got != 1 {
		t.Fatalf("/releases/latest hits = %d, want 1", got)
	}
	body, err := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "v1.0.0" {
		t.Fatalf("installed executable body = %q, want v1.0.0", string(body))
	}
	if _, found, err := updatecheck.ReadCache(paths.Cache); err != nil || found {
		t.Fatalf("ReadCache = (found %t, %v), want no cache written on timed-out /releases/latest", found, err)
	}
}
