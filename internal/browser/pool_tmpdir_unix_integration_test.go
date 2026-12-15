//go:build unix && !darwin

package browser

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// longTmpdirBytes is the length of the TMPDIR that TestIntegrationLongTmpdirStartsBrowser uses. Chromium cannot start
// under a TMPDIR of this length, so the browser needs a short runtime directory.
const longTmpdirBytes = 90

// longTempDir returns a directory of at least n bytes below the test's temporary directory. It always nests three
// directories with long names and then keeps nesting until the path reaches n bytes. The test fails when it cannot.
func longTempDir(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < 3 || len(dir) < n; i++ {
		dir = filepath.Join(dir, "long-tmpdir-segment-"+strconv.Itoa(i)+"-padding-padding")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("create %q: %v", dir, err)
		}
	}
	if len(dir) < n {
		t.Fatalf("long temporary directory is %d bytes, want at least %d", len(dir), n)
	}
	return dir
}

// TestIntegrationLongTmpdirStartsBrowser runs the browser under a TMPDIR of at least 90 bytes, which Chromium's singleton
// socket cannot use. The pool must start the browser in a fresh private directory below its runtime directory, render a
// page, and remove every temporary directory of the browser when it stops. The test is not parallel: it changes TMPDIR.
func TestIntegrationLongTmpdirStartsBrowser(t *testing.T) {
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Long</title></head><body><p>long tmpdir</p></body></html>`,
	})
	t.Setenv("TMPDIR", longTempDir(t, longTmpdirBytes))
	runtimeDir := makeIntegrationRuntimeDir(t, integrationShortRoot(t))
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour, RuntimeDir: runtimeDir})

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "long tmpdir") {
		t.Fatalf("HTML = %q, want the page of the long TMPDIR test", res.HTML)
	}
	b := currentBrowser(p)
	if b == nil {
		t.Fatal("no browser is running after a render")
	}
	base := filepath.Join(runtimeDir, "webtile", "scrape", "b")
	launchDir := b.launchTmp
	if filepath.Dir(launchDir) != base {
		t.Fatalf("browser temporary directory = %q, want a directory directly below %q", launchDir, base)
	}
	// Chromium must have made its singleton socket below the launch directory. The profile's link names it, so this proves
	// that the environment of the launch reached the browser.
	linked, err := os.Readlink(filepath.Join(b.profileDir, chromiumSocketName))
	if err != nil {
		t.Fatalf("read the SingletonSocket link of the profile: %v", err)
	}
	if !strings.HasPrefix(linked, launchDir+string(filepath.Separator)) {
		t.Fatalf("SingletonSocket %q is not below the browser temporary directory %q", linked, launchDir)
	}
	if !exists(t, filepath.Dir(linked)) {
		t.Fatalf("Chromium directory %q is missing while the browser runs", filepath.Dir(linked))
	}
	pgid := b.pgid
	if pgid <= 1 {
		t.Fatalf("browser process group = %d, want the process ID of the browser", pgid)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if exists(t, launchDir) {
		t.Fatalf("browser temporary directory %q survives Close", launchDir)
	}
	if exists(t, b.profileDir) {
		t.Fatalf("profile directory %q survives Close", b.profileDir)
	}
	var leftover []string
	err = filepath.WalkDir(runtimeDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if strings.HasPrefix(d.Name(), "org.chromium.Chromium.") {
			leftover = append(leftover, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the runtime directory: %v", err)
	}
	if len(leftover) > 0 {
		t.Fatalf("Chromium temporary directories survive Close: %q", leftover)
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("browser process group %d has processes after Close: %v", pgid, err)
	}
}
