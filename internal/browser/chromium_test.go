package browser

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestChromiumFlags(t *testing.T) {
	const profile = "webtile-scrape-browser-test-profile"
	const proxy = "127.0.0.1:4040"
	base := []chromiumFlag{
		{"headless", "new"},
		{"disable-gpu", ""},
		{"disk-cache-size", "1"},
		{"media-cache-size", "1"},
		{"disable-background-networking", ""},
		{"disable-dev-shm-usage", ""},
		{"mute-audio", ""},
		{"no-first-run", ""},
		{"disable-sync", ""},
		{"disable-extensions", ""},
		{"disable-blink-features", "AutomationControlled"},
		{"force-webrtc-ip-handling-policy", "disable_non_proxied_udp"},
		{"proxy-server", "http://127.0.0.1:4040"},
		{"proxy-bypass-list", "<-loopback>"},
		{"host-resolver-rules", "MAP * ~NOTFOUND , EXCLUDE 127.0.0.1"},
		{"user-data-dir", profile},
		{"crash-dumps-dir", filepath.Join(profile, "crash-dumps")},
	}
	tests := []struct {
		name      string
		noSandbox bool
		want      []chromiumFlag
	}{
		{name: "default has no no-sandbox", want: base},
		{name: "no sandbox appended when configured", noSandbox: true, want: append(slices.Clone(base), chromiumFlag{"no-sandbox", ""})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chromiumFlags(profile, proxy, tt.noSandbox)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("chromiumFlags() = %v, want %v", got, tt.want)
			}
			for _, f := range got {
				if f.name == "disable-software-rasterizer" {
					t.Fatalf("disable-software-rasterizer must not be passed")
				}
			}
		})
	}
}

func TestParseChromeMajor(t *testing.T) {
	tests := []struct {
		product string
		want    int
		wantErr bool
	}{
		{product: "HeadlessChrome/131.0.6778.85", want: 131},
		{product: "Chrome/142.0.7444.59", want: 142},
		{product: "Chromium/120", want: 120},
		{product: "Edg/159.0.4402.55", want: 159},
		{product: "garbage", wantErr: true},
		{product: "", wantErr: true},
		{product: "Firefox/120.0", wantErr: true},
		{product: "Chrome/", wantErr: true},
		{product: "Chrome/abc.1", wantErr: true},
		{product: "Chrome/0.1", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.product, func(t *testing.T) {
			got, err := parseChromeMajor(tt.product)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseChromeMajor(%q) = %d, want error", tt.product, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("parseChromeMajor(%q) = %d, %v; want %d", tt.product, got, err, tt.want)
			}
		})
	}
}

func TestUserAgentNeverNamesHeadless(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"linux", "darwin", "windows", "plan9"} {
		ua := userAgent(goos, 131)
		if strings.Contains(ua, "HeadlessChrome") {
			t.Fatalf("userAgent(%q) = %q names HeadlessChrome", goos, ua)
		}
		if want := "Chrome/131.0.0.0 Safari/537.36"; !strings.Contains(ua, want) {
			t.Fatalf("userAgent(%q) = %q lacks %q", goos, ua, want)
		}
	}
}

func TestUserAgentPlatformToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		goos     string
		platform string
	}{
		{name: "linux", goos: "linux", platform: "X11; Linux x86_64"},
		{name: "darwin", goos: "darwin", platform: "Macintosh; Intel Mac OS X 10_15_7"},
		{name: "windows", goos: "windows", platform: "Windows NT 10.0; Win64; x64"},
		{name: "unknown system falls back to linux", goos: "plan9", platform: "X11; Linux x86_64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := platformToken(tt.goos); got != tt.platform {
				t.Fatalf("platformToken(%q) = %q, want %q", tt.goos, got, tt.platform)
			}
			want := "Mozilla/5.0 (" + tt.platform + ") AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
			if got := userAgent(tt.goos, 131); got != want {
				t.Fatalf("userAgent(%q, 131) = %q, want %q", tt.goos, got, want)
			}
		})
	}
}

func TestRemoveProfileDirGuard(t *testing.T) {
	scratch := t.TempDir()
	root := filepath.Join(scratch, "root")
	outside := filepath.Join(scratch, "elsewhere")
	tests := []struct {
		name        string
		path        func(t *testing.T) string
		wantRemoved bool
	}{
		{
			name: "direct child with the prefix is removed",
			path: func(t *testing.T) string {
				return mkdir(t, filepath.Join(root, profilePrefix+"ok"))
			},
			wantRemoved: true,
		},
		{
			name: "wrong prefix is kept",
			path: func(t *testing.T) string { return mkdir(t, filepath.Join(root, "other-profile")) },
		},
		{
			name: "prefix directory outside the root is kept",
			path: func(t *testing.T) string { return mkdir(t, filepath.Join(outside, profilePrefix+"x")) },
		},
		{
			name: "root itself is kept",
			path: func(*testing.T) string { return root },
		},
		{
			name: "nested directory is kept",
			path: func(t *testing.T) string {
				return mkdir(t, filepath.Join(root, "sub", profilePrefix+"nested"))
			},
		},
		{
			name: "dot-dot escape is kept",
			path: func(t *testing.T) string {
				mkdir(t, filepath.Join(outside, profilePrefix+"escaped"))
				return filepath.Join(root, "..", "elsewhere", profilePrefix+"escaped")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := tt.path(t)
			err := removeProfileDir(root, path)
			_, statErr := os.Stat(path)
			removed := os.IsNotExist(statErr)
			if removed != tt.wantRemoved {
				t.Fatalf("removed = %v, want %v (remove error %v)", removed, tt.wantRemoved, err)
			}
			if !tt.wantRemoved && err == nil {
				t.Fatalf("removeProfileDir(%q) returned nil for a refused path", path)
			}
		})
	}
}

// mkdir creates dir and returns it.
func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %q: %v", dir, err)
	}
	return dir
}

func TestPlatformAndArchitectureNames(t *testing.T) {
	t.Parallel()

	platforms := map[string]string{"linux": "Linux", "darwin": "macOS", "windows": "Windows", "freebsd": "Linux"}
	for goos, want := range platforms {
		if got := platformName(goos); got != want {
			t.Fatalf("platformName(%q) = %q, want %q", goos, got, want)
		}
	}
	architectures := map[string]string{"amd64": "x86", "386": "x86", "arm64": "arm", "arm": "arm"}
	for goarch, want := range architectures {
		if got := architectureName(goarch); got != want {
			t.Fatalf("architectureName(%q) = %q, want %q", goarch, got, want)
		}
	}
}

func TestUserAgentMetadataMatchesEngine(t *testing.T) {
	t.Parallel()

	md := userAgentMetadata("darwin", "arm64", "131.0.6778.85", 131)
	if len(md.Brands) != 3 {
		t.Fatalf("brands = %d, want the grease brand plus Chromium and Google Chrome", len(md.Brands))
	}
	wantBrands := []string{"Not-A-Brand/24", "Chromium/131", "Google Chrome/131"}
	for i, b := range md.Brands {
		if got := b.Brand + "/" + b.Version; got != wantBrands[i] {
			t.Fatalf("brand %d = %q, want %q", i, got, wantBrands[i])
		}
	}
	if md.FullVersionList[1].Version != "131.0.6778.85" || md.FullVersionList[2].Version != "131.0.6778.85" {
		t.Fatalf("fullVersionList = %+v, want the full browser version for Chromium and Google Chrome", md.FullVersionList)
	}
	if md.Platform != "macOS" || md.Architecture != "arm" || md.Bitness != "64" || md.Mobile || md.PlatformVersion != "" {
		t.Fatalf("metadata = %+v, want macOS arm 64-bit desktop with an empty platform version", md)
	}
}

// TestBrowserEnv checks that WEBTILE_* variables (including WEBTILE_SCRAPE_*) are always scrubbed (case-insensitively),
// that an empty dir preserves inherited TMPDIR/TMP/TEMP and non-WEBTILE_* entries in order, and that a non-empty dir
// replaces every temporary variable once while leaving prefix lookalikes untouched.
func TestBrowserEnv(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		environ []string
		dir     string
		want    []string
	}{
		{
			name:    "empty dir scrubs WEBTILE_* case-insensitively and preserves TMPDIR and order",
			environ: []string{"PATH=/bin", "TMPDIR=/keep", "WEBTILE_SCRAPE_AUTH_TOKEN=secret", "HOME=/home/u", "WEBTILE_SCRAPE_WG_CONFIG=/etc/wg.conf", "webtile_scrape_auth_token=lower", "WEBTILE_SHARED_TOKEN=secret2", "WEBTILEISH=1", "TMP=/keep", "TEMP=/keep"},
			dir:     "",
			want:    []string{"PATH=/bin", "TMPDIR=/keep", "HOME=/home/u", "WEBTILEISH=1", "TMP=/keep", "TEMP=/keep"},
		},
		{
			name:    "non-empty dir scrubs WEBTILE_* and replaces temporary variables once case-insensitively",
			environ: []string{"PATH=/bin", "TMPDIR=/long/one", "WEBTILE_SCRAPE_AUTH_TOKEN=secret", "HOME=/home/u", "Temp=/old", "tmp=/old", "TmpDir=/dup", "webtile_scrape_wg_config=/wg"},
			dir:     "/new",
			want:    []string{"PATH=/bin", "HOME=/home/u", "TMPDIR=/new", "TMP=/new", "TEMP=/new"},
		},
		{
			name:    "non-empty dir adds the variables when the environment has none",
			environ: []string{"PATH=/bin", "WEBTILE_SCRAPE_LOG_LEVEL=debug"},
			dir:     "/new",
			want:    []string{"PATH=/bin", "TMPDIR=/new", "TMP=/new", "TEMP=/new"},
		},
		{
			name:    "keeps names that only start with a temporary variable or WEBTILE without underscore",
			environ: []string{"TMPDIR_EXTRA=1", "TEMPERATURE=2", "TMPX=3", "WEBTILEISH=4"},
			dir:     "/new",
			want:    []string{"TMPDIR_EXTRA=1", "TEMPERATURE=2", "TMPX=3", "WEBTILEISH=4", "TMPDIR=/new", "TMP=/new", "TEMP=/new"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := browserEnv(tt.environ, tt.dir)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("browserEnv(%q) = %q, want %q", tt.dir, got, tt.want)
			}
		})
	}
}

// TestBrowserEnvOptions checks that both an empty temporary directory and a non-empty one return the no-inherit and
// explicit environment allocator options so WEBTILE_* variables are never inherited.
func TestBrowserEnvOptions(t *testing.T) {
	t.Parallel()

	if got := browserEnvOptions("", nil); len(got) != 2 {
		t.Fatalf("browserEnvOptions(\"\") has %d options, want 2: the no-inherit switch and the scrubbed environment", len(got))
	}
	if got := browserEnvOptions("/run/user/1000/webtile/scrape/b/b123", []string{"XDG_CACHE_HOME=/p/cache"}); len(got) != 2 {
		t.Fatalf("browserEnvOptions(dir) has %d options, want 2: the no-inherit switch and the scrubbed environment", len(got))
	}
}
