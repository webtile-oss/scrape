package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const mapEntryPage = `<!doctype html>
<html><head><title>Map Entry</title></head>
<body>
<a href="/about">about</a>
<a href="/about#team">about team</a>
<a href="/docs/intro">intro</a>
<a href="https://other.example/out">outside</a>
</body></html>`

const mapSitemap = `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
<url><loc>%[1]s/s1</loc></url>
<url><loc>%[1]s/s2</loc></url>
<url><loc>%[1]s/docs/guide</loc></url>
</urlset>`

// newMapServer serves an entry page with links, a sitemap at /sitemap.xml, and a 404 elsewhere.
func newMapServer(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(mapEntryPage))
	})
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(strings.ReplaceAll(mapSitemap, "%[1]s", srv.URL)))
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// mapWantLinks returns the links newMapServer yields with no filters: the sitemap URLs first, then the page links.
func mapWantLinks(srv *httptest.Server) []string {
	return []string{
		srv.URL + "/s1",
		srv.URL + "/s2",
		srv.URL + "/docs/guide",
		srv.URL + "/about",
		srv.URL + "/docs/intro",
	}
}

func TestMapPlainOutput(t *testing.T) {
	t.Parallel()

	srv := newMapServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"map", srv.URL + "/", "--allow-private"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	want := strings.Join(mapWantLinks(srv), "\n") + "\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestMapJSONOutput(t *testing.T) {
	t.Parallel()

	srv := newMapServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"map", srv.URL + "/", "--allow-private", "--json"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	var out struct {
		Success   bool     `json:"success"`
		Links     []string `json:"links"`
		Sources   []string `json:"sources"`
		ElapsedMs *int     `json:"elapsedMs"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("stdout %q is not JSON: %v", stdout.String(), err)
	}
	if !out.Success {
		t.Fatalf("success = false, want true: %q", stdout.String())
	}
	if want := mapWantLinks(srv); !reflect.DeepEqual(out.Links, want) {
		t.Fatalf("links = %v, want %v", out.Links, want)
	}
	if want := []string{"sitemap", "page"}; !reflect.DeepEqual(out.Sources, want) {
		t.Fatalf("sources = %v, want %v", out.Sources, want)
	}
	if out.ElapsedMs == nil || *out.ElapsedMs < 0 {
		t.Fatalf("elapsedMs missing or negative in %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestMapSearchFilter(t *testing.T) {
	t.Parallel()

	srv := newMapServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"map", srv.URL + "/", "--allow-private", "--search", "DOCS"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	want := srv.URL + "/docs/guide\n" + srv.URL + "/docs/intro\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestMapLimit(t *testing.T) {
	t.Parallel()

	srv := newMapServer(t)
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"map", srv.URL + "/", "--allow-private", "--limit", "2"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	want := srv.URL + "/s1\n" + srv.URL + "/s2\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestMapErrorOutput(t *testing.T) {
	t.Parallel()

	srv := newMapServer(t)
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{
			name:     "plain error prints CODE message on stderr",
			args:     []string{"map", srv.URL + "/"},
			wantCode: 1,
			wantErr:  "SSRF_BLOCKED: ",
		},
		{
			name:     "json error prints a failure envelope on stdout",
			args:     []string{"map", srv.URL + "/", "--json"},
			wantCode: 1,
			wantErr:  `"code":"SSRF_BLOCKED"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			code := Execute(tt.args, &stdout, &stderr)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stdout %q, stderr %q)", code, tt.wantCode, stdout.String(), stderr.String())
			}
			if strings.HasSuffix(tt.name, "envelope on stdout") {
				if !strings.Contains(stdout.String(), tt.wantErr) || !strings.Contains(stdout.String(), `"success":false`) {
					t.Fatalf("stdout = %q, want failure envelope containing %s", stdout.String(), tt.wantErr)
				}
				if stderr.Len() != 0 {
					t.Fatalf("stderr = %q, want empty with --json", stderr.String())
				}
				return
			}
			if !strings.HasPrefix(stderr.String(), tt.wantErr) {
				t.Fatalf("stderr = %q, want prefix %q", stderr.String(), tt.wantErr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty on plain error", stdout.String())
			}
		})
	}
}

func TestMapUsageErrors(t *testing.T) {
	t.Parallel()

	srv := newMapServer(t)
	base := []string{"map", srv.URL + "/", "--allow-private"}
	tests := []struct {
		name string
		args []string
	}{
		{name: "no URL", args: []string{"map", "--allow-private"}},
		{name: "two URLs", args: append(append([]string{}, base...), srv.URL+"/other")},
		{name: "unknown flag", args: append(append([]string{}, base...), "--bogus")},
		{name: "limit below range", args: append(append([]string{}, base...), "--limit", "0")},
		{name: "limit above range", args: append(append([]string{}, base...), "--limit", "1001")},
		{name: "non-numeric limit", args: append(append([]string{}, base...), "--limit", "many")},
		{name: "timeout below range", args: append(append([]string{}, base...), "--timeout-ms", "999")},
		{name: "timeout above range", args: append(append([]string{}, base...), "--timeout-ms", "60001")},
		{name: "invalid TLS profile", args: append(append([]string{}, base...), "--tls-profile", "opera")},
		{name: "browser idle below minimum", args: append(append([]string{}, base...), "--browser-idle", "1s")},
		{name: "max HTTP above range", args: append(append([]string{}, base...), "--max-http", "300")},
		{name: "go memory limit below minimum", args: append(append([]string{}, base...), "--go-mem-limit", "1MiB")},
		{name: "go memory limit unparseable", args: append(append([]string{}, base...), "--go-mem-limit", "lots")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			code := Execute(tt.args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty on usage error", stdout.String())
			}
		})
	}
}

// TestMapEnvironment checks that WEBTILE_SCRAPE_* variables reach the map command and that a flag replaces an unparseable
// variable. It is not parallel: it sets process environment variables.
func TestMapEnvironment(t *testing.T) {
	srv := newMapServer(t)
	t.Setenv("WEBTILE_SCRAPE_ALLOW_PRIVATE", "true")
	var stdout, stderr bytes.Buffer
	if code := Execute([]string{"map", srv.URL + "/"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d with WEBTILE_SCRAPE_ALLOW_PRIVATE=true, want 0 (stderr %q)", code, stderr.String())
	}

	t.Setenv("WEBTILE_SCRAPE_MAX_HTTP", "abc")
	stdout.Reset()
	stderr.Reset()
	if code := Execute([]string{"map", srv.URL + "/", "--allow-private"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d with unparseable WEBTILE_SCRAPE_MAX_HTTP, want 2 (stderr %q)", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := Execute([]string{"map", srv.URL + "/", "--allow-private", "--max-http", "8"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d with --max-http replacing the env value, want 0 (stderr %q)", code, stderr.String())
	}
}

func TestMapBadWGConfigExits2WithoutSecrets(t *testing.T) {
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
			code := Execute([]string{"map", "https://example.com", "--egress", "wireguard", "--wg-config", tc.wgPath}, &stdout, &stderr)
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

func TestMapWireGuardModeUsesTunnelNotDirectDialer(t *testing.T) {
	t.Parallel()

	// Local map server on 127.0.0.1: if map leaked DirectDialer, --allow-private would succeed against it.
	srv := newMapServer(t)
	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)
	wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, unusedLoopbackEndpoint(t))

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"map", srv.URL + "/", "--allow-private", "--egress", "wireguard", "--wg-config", wgPath, "--timeout-ms", "10000", "--json"}, &stdout, &stderr)
	if code != exitFailure {
		t.Fatalf("exit code = %d, want %d (stdout %q, stderr %q)", code, exitFailure, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"code":"EGRESS_UNAVAILABLE"`) {
		t.Fatalf("stdout = %q, want EGRESS_UNAVAILABLE proving map dialed through the WireGuard tunnel", stdout.String())
	}
}
