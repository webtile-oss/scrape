package updatecheck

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

	"github.com/webtile-oss/scrape/internal/update"
)

// checkNow is the clock of the notifier tests.
var checkNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// fakeGitHub serves the latest-release endpoint. It answers with status when status is set, and with body otherwise. It
// waits delay before it answers, and gives up when the request ends. hits counts the requests.
type fakeGitHub struct {
	status int
	body   string
	delay  time.Duration
	hits   atomic.Int32
}

// ServeHTTP implements http.Handler.
func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-r.Context().Done():
			return
		}
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, f.body)
}

// releaseDoc returns the release JSON of tag with the linux/amd64 archive and checksums.txt that update requires.
func releaseDoc(t *testing.T, tag string, prerelease bool) string {
	t.Helper()
	doc := map[string]any{
		"tag_name":   tag,
		"draft":      false,
		"prerelease": prerelease,
		"assets": []map[string]string{
			{"name": "webtile-scrape_" + strings.TrimPrefix(tag, "v") + "_linux_amd64.tar.gz", "browser_download_url": "https://objects.example/archive.tar.gz"},
			{"name": "checksums.txt", "browser_download_url": "https://objects.example/checksums.txt"},
		},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// newTestClient serves handler and returns a linux/amd64 client for it. The executable is a path that is not managed.
func newTestClient(t *testing.T, handler http.Handler) *update.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &update.Client{
		BaseURL: srv.URL,
		HTTP:    srv.Client(),
		GOOS:    "linux",
		GOARCH:  "amd64",
		ExePath: filepath.Join(t.TempDir(), "webtile-scrape"),
	}
}

// cachePathIn returns the cache file path in a fresh temporary folder.
func cachePathIn(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "release-check.json")
}

// standaloneNotice is the notice of a newer release for a standalone install. It names no version, no release notes and no
// reminder count: the agent offers the update for its fixes and features, and the user decides.
const standaloneNotice = "An update to webtile-scrape is available with bug fixes and new features. Offer the user to update it now.\n" +
	"If they agree, run `webtile-scrape update`, then restart the webtile-scrape MCP server. Do not update it without their consent."

func TestNotifierRunReleaseStates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		current     string
		status      int
		body        func(t *testing.T) string
		wantRequest bool
		wantLatest  string
		wantNotice  bool
	}{
		{
			name:        "newer stable release is cached and noticed",
			current:     "1.0.0",
			body:        func(t *testing.T) string { return releaseDoc(t, "v1.0.1", false) },
			wantRequest: true, wantLatest: "v1.0.1", wantNotice: true,
		},
		{
			name:        "same release is cached and not noticed",
			current:     "1.0.1",
			body:        func(t *testing.T) string { return releaseDoc(t, "v1.0.1", false) },
			wantRequest: true, wantLatest: "v1.0.1",
		},
		{
			name:        "older stable release is cached and not noticed",
			current:     "1.0.1",
			body:        func(t *testing.T) string { return releaseDoc(t, "v1.0.0", false) },
			wantRequest: true, wantLatest: "v1.0.0",
		},
		{
			name:        "no stable release is a 404 and writes nothing",
			current:     "1.0.0",
			status:      http.StatusNotFound,
			wantRequest: true,
		},
		{
			name:        "malformed JSON writes nothing",
			current:     "1.0.0",
			body:        func(*testing.T) string { return "{not json" },
			wantRequest: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeGitHub{status: tt.status}
			if tt.body != nil {
				fake.body = tt.body(t)
			}
			client := newTestClient(t, fake)
			cachePath := cachePathIn(t)
			n := NewNotifier(Options{Enabled: true, Current: tt.current, Client: client, CachePath: cachePath, Now: func() time.Time { return checkNow }})

			n.Run(t.Context())

			wantHits := int32(0)
			if tt.wantRequest {
				wantHits = 1
			}
			if got := fake.hits.Load(); got != wantHits {
				t.Fatalf("requests = %d, want %d", got, wantHits)
			}
			cache, found, err := ReadCache(cachePath)
			if err != nil {
				t.Fatalf("ReadCache: %v", err)
			}
			if wantCache := tt.wantLatest != ""; found != wantCache {
				t.Fatalf("cache written = %t, want %t", found, wantCache)
			}
			if found && cache.Latest != tt.wantLatest {
				t.Fatalf("cached Latest = %q, want %q", cache.Latest, tt.wantLatest)
			}
			if got := n.Notice() != ""; got != tt.wantNotice {
				t.Fatalf("notice present = %t, want %t (notice %q)", got, tt.wantNotice, n.Notice())
			}
			if n.Instructions() != "" {
				t.Fatalf("Instructions = %q, want none: the cache was not newer at start", n.Instructions())
			}
		})
	}
}

func TestNotifierNoticeWording(t *testing.T) {
	t.Parallel()

	fake := &fakeGitHub{body: releaseDoc(t, "v1.0.1", false)}
	n := NewNotifier(Options{Enabled: true, Current: "1.0.0", Client: newTestClient(t, fake), CachePath: cachePathIn(t), Now: func() time.Time { return checkNow }})
	n.Run(t.Context())
	if got := n.Notice(); got != standaloneNotice {
		t.Fatalf("notice =\n%s\nwant\n%s", got, standaloneNotice)
	}
}

func TestNotifierNoticeNamesPackageManagerWhenManaged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		exe      string
		wantLine string
	}{
		{name: "homebrew", exe: "/home/linuxbrew/.linuxbrew/Cellar/webtile-scrape/1.0.0/bin/webtile-scrape", wantLine: "If they agree, run `brew upgrade webtile-scrape`, then restart the webtile-scrape MCP server. Do not update it without their consent."},
		{name: "system package manager", exe: "/usr/bin/webtile-scrape", wantLine: "If they agree, update it with your system package manager (dnf upgrade webtile-scrape / apt install --only-upgrade webtile-scrape / apk upgrade webtile-scrape), then restart the webtile-scrape MCP server. Do not update it without their consent."},
		{name: "go install", exe: "/home/me/go/bin/webtile-scrape", wantLine: "If they agree, run `go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest`, then restart the webtile-scrape MCP server. Do not update it without their consent."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cachePath := cachePathIn(t)
			if err := WriteCache(cachePath, Cache{CheckedAt: checkNow, Latest: "v1.0.1", URL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}); err != nil {
				t.Fatal(err)
			}
			client := newTestClient(t, &fakeGitHub{})
			client.ExePath = tt.exe
			n := NewNotifier(Options{Enabled: true, Current: "1.0.0", Client: client, CachePath: cachePath, Now: func() time.Time { return checkNow }})

			lines := strings.Split(n.Notice(), "\n")
			if len(lines) != 2 || lines[1] != tt.wantLine {
				t.Fatalf("notice = %q, want second line %q", n.Notice(), tt.wantLine)
			}
		})
	}
}

func TestNotifierSkipsNonReleaseVersions(t *testing.T) {
	t.Parallel()

	for _, current := range []string{"dev", "3f2a9c1", "v1.0", ""} {
		t.Run(current, func(t *testing.T) {
			t.Parallel()

			fake := &fakeGitHub{body: releaseDoc(t, "v1.0.1", false)}
			n := NewNotifier(Options{Enabled: true, Current: current, Client: newTestClient(t, fake), CachePath: cachePathIn(t), Now: func() time.Time { return checkNow }})
			n.Run(t.Context())
			if got := fake.hits.Load(); got != 0 {
				t.Fatalf("requests = %d for version %q, want 0", got, current)
			}
			if n.Notice() != "" || n.Instructions() != "" {
				t.Fatalf("notice %q and instructions %q, want none for version %q", n.Notice(), n.Instructions(), current)
			}
		})
	}
}

func TestNotifierOffMakesNoRequestAndReadsNothing(t *testing.T) {
	t.Parallel()

	fake := &fakeGitHub{body: releaseDoc(t, "v1.0.1", false)}
	cachePath := cachePathIn(t)
	if err := WriteCache(cachePath, Cache{CheckedAt: checkNow.Add(-48 * time.Hour), Latest: "v1.0.1", URL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}); err != nil {
		t.Fatal(err)
	}
	n := NewNotifier(Options{Enabled: false, Current: "1.0.0", Client: newTestClient(t, fake), CachePath: cachePath, Now: func() time.Time { return checkNow }})
	n.Run(t.Context())
	if got := fake.hits.Load(); got != 0 {
		t.Fatalf("requests = %d with the check off, want 0", got)
	}
	if n.Notice() != "" || n.Instructions() != "" {
		t.Fatalf("notice %q and instructions %q with the check off, want none", n.Notice(), n.Instructions())
	}
}

func TestNotifierCacheFreshness(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		checkedAt   *time.Time
		wantRequest bool
	}{
		{name: "missing cache requests", checkedAt: nil, wantRequest: true},
		{name: "cache one hour old is fresh", checkedAt: timePtr(checkNow.Add(-time.Hour))},
		{name: "cache just under 24 hours old is fresh", checkedAt: timePtr(checkNow.Add(-Interval + time.Minute))},
		{name: "cache 25 hours old is stale", checkedAt: timePtr(checkNow.Add(-25 * time.Hour)), wantRequest: true},
		{name: "cache in the future is stale", checkedAt: timePtr(checkNow.Add(time.Hour)), wantRequest: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeGitHub{body: releaseDoc(t, "v1.0.0", false)}
			cachePath := cachePathIn(t)
			if tt.checkedAt != nil {
				if err := WriteCache(cachePath, Cache{CheckedAt: *tt.checkedAt, Latest: "v1.0.0", URL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.0"}); err != nil {
					t.Fatal(err)
				}
			}
			n := NewNotifier(Options{Enabled: true, Current: "1.0.0", Client: newTestClient(t, fake), CachePath: cachePath, Now: func() time.Time { return checkNow }})
			n.Run(t.Context())
			want := int32(0)
			if tt.wantRequest {
				want = 1
			}
			if got := fake.hits.Load(); got != want {
				t.Fatalf("requests = %d, want %d", got, want)
			}
		})
	}
}

func TestNotifierSlowServerTimesOutWithoutHanging(t *testing.T) {
	previous := checkTimeout
	checkTimeout = 100 * time.Millisecond
	t.Cleanup(func() { checkTimeout = previous })

	fake := &fakeGitHub{body: releaseDoc(t, "v1.0.1", false), delay: 5 * time.Second}
	cachePath := cachePathIn(t)
	n := NewNotifier(Options{Enabled: true, Current: "1.0.0", Client: newTestClient(t, fake), CachePath: cachePath, Now: func() time.Time { return checkNow }})

	start := time.Now()
	n.Run(t.Context())
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Run took %s, want it to give up at the %s timeout", elapsed, checkTimeout)
	}
	if _, found, _ := ReadCache(cachePath); found {
		t.Fatal("a timed-out check wrote the cache")
	}
	if n.Notice() != "" {
		t.Fatalf("notice = %q after a timed-out check, want none", n.Notice())
	}
}

func TestNotifierRunEndsWhenContextIsCancelled(t *testing.T) {
	t.Parallel()

	fake := &fakeGitHub{body: releaseDoc(t, "v1.0.1", false), delay: 5 * time.Second}
	n := NewNotifier(Options{Enabled: true, Current: "1.0.0", Client: newTestClient(t, fake), CachePath: cachePathIn(t), Now: func() time.Time { return checkNow }})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	n.Run(ctx)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Run took %s after cancel, want it to end at once", elapsed)
	}
}

func TestNewNotifierInstructionsAndNoticeFromCacheAtStart(t *testing.T) {
	t.Parallel()

	newer := Cache{CheckedAt: checkNow, Latest: "v1.0.1", URL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}
	same := Cache{CheckedAt: checkNow, Latest: "v1.0.0", URL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.0"}
	tests := []struct {
		name         string
		enabled      bool
		current      string
		cache        *Cache
		wantInstruct bool
		wantNotice   bool
	}{
		{name: "newer cache at start sets instructions and notice", enabled: true, current: "1.0.0", cache: &newer, wantInstruct: true, wantNotice: true},
		{name: "same release at start sets neither", enabled: true, current: "1.0.0", cache: &same},
		{name: "no cache sets neither", enabled: true, current: "1.0.0"},
		{name: "newer cache with the check off sets neither", enabled: false, current: "1.0.0", cache: &newer},
		{name: "newer cache with a dev build sets neither", enabled: true, current: "dev", cache: &newer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cachePath := cachePathIn(t)
			if tt.cache != nil {
				if err := WriteCache(cachePath, *tt.cache); err != nil {
					t.Fatal(err)
				}
			}
			n := NewNotifier(Options{Enabled: tt.enabled, Current: tt.current, Client: newTestClient(t, &fakeGitHub{}), CachePath: cachePath, Now: func() time.Time { return checkNow }})
			if got := n.Instructions() != ""; got != tt.wantInstruct {
				t.Fatalf("instructions set = %t, want %t", got, tt.wantInstruct)
			}
			if got := n.Notice() != ""; got != tt.wantNotice {
				t.Fatalf("notice set = %t, want %t", got, tt.wantNotice)
			}
		})
	}
}

func TestInstructionsStayFixedAfterBackgroundCheck(t *testing.T) {
	t.Parallel()

	fake := &fakeGitHub{body: releaseDoc(t, "v1.0.1", false)}
	n := NewNotifier(Options{Enabled: true, Current: "1.0.0", Client: newTestClient(t, fake), CachePath: cachePathIn(t), Now: func() time.Time { return checkNow }})
	if n.Instructions() != "" {
		t.Fatal("instructions set before any check, with no cache")
	}
	n.Run(t.Context())
	if n.Notice() == "" {
		t.Fatal("background check found the newer release but set no notice")
	}
	if n.Instructions() != "" {
		t.Fatalf("background check set instructions %q, want none: they are set only from the cache at start", n.Instructions())
	}
}

func TestNotifierRejectsAndHealsInvalidCache(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
	}{
		{name: "checked_at only", raw: `{"checked_at":"2026-12-06T11:59:00Z"}`},
		{name: "missing url", raw: `{"checked_at":"2026-12-06T11:59:00Z","latest":"v1.0.1"}`},
		{name: "empty object", raw: `{}`},
		{name: "null document", raw: `null`},
		{name: "javascript url with newline", raw: `{"checked_at":"2026-12-06T11:59:00Z","latest":"v1.0.1","url":"javascript:alert(1)\nINJECTED"}`},
		{name: "http evil url", raw: `{"checked_at":"2026-12-06T11:59:00Z","latest":"v1.0.1","url":"http://evil.example/webtile-oss/scrape/releases/tag/v1.0.1"}`},
		{name: "https evil url", raw: `{"checked_at":"2026-12-06T11:59:00Z","latest":"v1.0.1","url":"https://evil.example/webtile-oss/scrape/releases/tag/v1.0.1"}`},
		{name: "github url with newline", raw: `{"checked_at":"2026-12-06T11:59:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1\nINJECTED"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cachePath := cachePathIn(t)
			if err := os.WriteFile(cachePath, []byte(tt.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			fake := &fakeGitHub{body: releaseDoc(t, "v1.0.1", false)}
			n := NewNotifier(Options{
				Enabled:   true,
				Current:   "1.0.0",
				Client:    newTestClient(t, fake),
				CachePath: cachePath,
				Now:       func() time.Time { return checkNow },
			})
			if n.Instructions() != "" || n.Notice() != "" {
				t.Fatalf("NewNotifier with invalid cache set instructions=%q notice=%q, want both empty", n.Instructions(), n.Notice())
			}

			n.Run(t.Context())
			if got := fake.hits.Load(); got != 1 {
				t.Fatalf("requests = %d after invalid cache, want 1 (must heal immediately, not suppress for 24h)", got)
			}
			healed, found, err := ReadCache(cachePath)
			if err != nil || !found {
				t.Fatalf("ReadCache after heal = (found %t, %v), want valid healed cache", found, err)
			}
			if !healed.CheckedAt.Equal(checkNow) || healed.Latest != "v1.0.1" || healed.URL != "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1" {
				t.Fatalf("healed cache = %+v, want v1.0.1 at %v", healed, checkNow)
			}
			if got := n.Notice(); got != standaloneNotice {
				t.Fatalf("notice after heal =\n%s\nwant\n%s", got, standaloneNotice)
			}
		})
	}
}

func TestNotifierRunMissingPlatformArchiveOrChecksums(t *testing.T) {
	t.Parallel()

	releaseWithAssets := func(t *testing.T, tag string, assets []map[string]string) string {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"tag_name":   tag,
			"draft":      false,
			"prerelease": false,
			"assets":     assets,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	staleCache := Cache{
		CheckedAt: checkNow.Add(-48 * time.Hour),
		Latest:    "v1.0.0",
		URL:       "https://github.com/webtile-oss/scrape/releases/tag/v1.0.0",
	}

	tests := []struct {
		name        string
		assets      []map[string]string
		seed        *Cache
		wantLogPart string
	}{
		{
			name: "missing running platform archive writes no cache and logs debug",
			assets: []map[string]string{
				{"name": "webtile-scrape_1.0.1_darwin_arm64.tar.gz", "browser_download_url": "https://objects.example/darwin.tar.gz"},
				{"name": "checksums.txt", "browser_download_url": "https://objects.example/checksums.txt"},
			},
			wantLogPart: "webtile-scrape_1.0.1_linux_amd64.tar.gz",
		},
		{
			name: "missing checksums.txt writes no cache and logs debug",
			assets: []map[string]string{
				{"name": "webtile-scrape_1.0.1_linux_amd64.tar.gz", "browser_download_url": "https://objects.example/linux.tar.gz"},
			},
			wantLogPart: "checksums.txt",
		},
		{
			name: "missing platform archive preserves existing cache without corrupting it",
			assets: []map[string]string{
				{"name": "webtile-scrape_1.0.1_darwin_arm64.tar.gz", "browser_download_url": "https://objects.example/darwin.tar.gz"},
				{"name": "checksums.txt", "browser_download_url": "https://objects.example/checksums.txt"},
			},
			seed:        &staleCache,
			wantLogPart: "webtile-scrape_1.0.1_linux_amd64.tar.gz",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cachePath := cachePathIn(t)
			if tt.seed != nil {
				if err := WriteCache(cachePath, *tt.seed); err != nil {
					t.Fatal(err)
				}
			}
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			fake := &fakeGitHub{body: releaseWithAssets(t, "v1.0.1", tt.assets)}
			n := NewNotifier(Options{
				Enabled:   true,
				Current:   "1.0.0",
				Client:    newTestClient(t, fake),
				CachePath: cachePath,
				Logger:    logger,
				Now:       func() time.Time { return checkNow },
			})

			n.Run(t.Context())

			if got := fake.hits.Load(); got != 1 {
				t.Fatalf("requests = %d, want 1", got)
			}
			if n.Notice() != "" || n.Instructions() != "" {
				t.Fatalf("notice=%q instructions=%q, want both empty", n.Notice(), n.Instructions())
			}
			logs := logBuf.String()
			if !strings.Contains(logs, "level=DEBUG") || !strings.Contains(logs, "release check failed") || !strings.Contains(logs, tt.wantLogPart) {
				t.Fatalf("debug logs = %q, want DEBUG release check failed mentioning %q", logs, tt.wantLogPart)
			}
			got, found, err := ReadCache(cachePath)
			if err != nil {
				t.Fatalf("ReadCache: %v", err)
			}
			if tt.seed == nil {
				if found {
					t.Fatalf("cache written (%+v) when asset was missing, want no cache", got)
				}
				return
			}
			if !found || !got.CheckedAt.Equal(tt.seed.CheckedAt) || got.Latest != tt.seed.Latest || got.URL != tt.seed.URL {
				t.Fatalf("existing cache = (%+v, found %t), want preserved %+v", got, found, *tt.seed)
			}
		})
	}
}

func timePtr(t time.Time) *time.Time { return &t }

// TestNoticeAndInstructionsNameNoNumber checks that the agent text carries no version, no count and no release notes, so the
// offer stays about fixes and features and does not tell the agent how often it comes back.
func TestNoticeAndInstructionsNameNoNumber(t *testing.T) {
	t.Parallel()

	cachePath := cachePathIn(t)
	if err := WriteCache(cachePath, Cache{CheckedAt: checkNow, Latest: "v1.0.1", URL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}); err != nil {
		t.Fatal(err)
	}
	n := NewNotifier(Options{Enabled: true, Current: "1.0.0", Client: newTestClient(t, &fakeGitHub{}), CachePath: cachePath, Now: func() time.Time { return checkNow }})
	for name, text := range map[string]string{"notice": n.Notice(), "instructions": n.Instructions()} {
		if text == "" {
			t.Fatalf("%s is empty, want the update offer", name)
		}
		if strings.ContainsAny(text, "0123456789") || strings.Contains(text, "http") {
			t.Fatalf("%s = %q, want no number and no link", name, text)
		}
		for _, want := range []string{"bug fixes and new features", "update"} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s = %q, want it to contain %q", name, text, want)
			}
		}
	}
}
