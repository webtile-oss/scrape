//go:build linux

package browser

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// readProcEnviron reads and splits NUL-delimited environment entries from /proc/<pid>/environ.
func readProcEnviron(t *testing.T, pid int) []string {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		t.Fatalf("read /proc/%d/environ: %v", pid, err)
	}
	var out []string
	for _, entry := range strings.Split(string(raw), "\x00") {
		if entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// assertNoWebtileEnv fails if environ is empty or any entry exposes a WEBTILE_* variable (case-insensitively) or the
// test sentinel value. It checks names directly instead of calling production helpers so the assertion cannot share a
// bug with the code under test.
func assertNoWebtileEnv(t *testing.T, environ []string) {
	t.Helper()
	if len(environ) == 0 {
		t.Fatal("read empty /proc/<pid>/environ for running browser")
	}
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(name), "WEBTILE_") || strings.Contains(entry, "test-secret-do-not-leak") {
			t.Fatalf("browser process leaked %q into child /proc/<pid>/environ", name)
		}
	}
}

// TestIntegrationBrowserEnvScrubsWebtileSecrets launches the real browser on Linux under both a short TMPDIR (empty
// launchTmp) and a long TMPDIR (dedicated launchTmp), with WEBTILE_SCRAPE_AUTH_TOKEN, WEBTILE_SCRAPE_WG_CONFIG, and
// WEBTILE_SHARED_SECRET set in the parent process environment, and verifies none appear in /proc/<pid>/environ.
func TestIntegrationBrowserEnvScrubsWebtileSecrets(t *testing.T) {
	integrationBrowser(t)

	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Env</title></head><body><p>ok</p></body></html>`,
	})

	t.Run("short_tmpdir", func(t *testing.T) {
		var shortTmp string
		if os.Getenv(shortDirEnv) != "" {
			shortTmp = makeIntegrationRuntimeDir(t, integrationShortRoot(t))
		} else if base, err := chooseBrowserTmpBase(os.TempDir(), ""); err == nil && base == os.TempDir() {
			shortTmp = os.TempDir()
		} else {
			shortTmp = makeIntegrationRuntimeDir(t, integrationShortRoot(t))
		}
		t.Setenv("TMPDIR", shortTmp)
		t.Setenv("WEBTILE_SCRAPE_AUTH_TOKEN", "test-secret-do-not-leak")
		t.Setenv("WEBTILE_SCRAPE_WG_CONFIG", "/secret/wg.conf")
		t.Setenv("WEBTILE_SHARED_SECRET", "test-secret-do-not-leak")

		p := newIntegrationPoolConfig(t, PoolConfig{
			Dialer:      pageDialer(),
			IdleTimeout: time.Hour,
			RuntimeDir:  "",
		})
		res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
		if !strings.Contains(res.HTML, "ok") {
			t.Fatalf("HTML = %q, want ok", res.HTML)
		}
		b := currentBrowser(p)
		if b == nil || b.pgid <= 1 {
			t.Fatalf("browser = %+v, want running browser process", b)
		}
		if b.launchTmp != "" {
			t.Fatalf("launchTmp = %q, want empty for short TMPDIR %q", b.launchTmp, shortTmp)
		}
		env := readProcEnviron(t, b.pgid)
		assertNoWebtileEnv(t, env)
	})

	t.Run("long_tmpdir", func(t *testing.T) {
		t.Setenv("TMPDIR", longTempDir(t, longTmpdirBytes))
		runtimeDir := makeIntegrationRuntimeDir(t, integrationShortRoot(t))
		t.Setenv("WEBTILE_SCRAPE_AUTH_TOKEN", "test-secret-do-not-leak")
		t.Setenv("WEBTILE_SCRAPE_WG_CONFIG", "/secret/wg.conf")
		t.Setenv("WEBTILE_SHARED_SECRET", "test-secret-do-not-leak")

		p := newIntegrationPoolConfig(t, PoolConfig{
			Dialer:      pageDialer(),
			IdleTimeout: time.Hour,
			RuntimeDir:  runtimeDir,
		})
		res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
		if !strings.Contains(res.HTML, "ok") {
			t.Fatalf("HTML = %q, want ok", res.HTML)
		}
		b := currentBrowser(p)
		if b == nil || b.pgid <= 1 {
			t.Fatalf("browser = %+v, want running browser process", b)
		}
		if b.launchTmp == "" {
			t.Fatal("launchTmp = \"\", want dedicated temporary directory for long TMPDIR")
		}
		env := readProcEnviron(t, b.pgid)
		assertNoWebtileEnv(t, env)
	})
}
