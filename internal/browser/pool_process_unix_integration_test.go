//go:build unix

package browser

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestIntegrationStopKillsFrozenBrowserGroup freezes every process of a running browser with SIGSTOP. A frozen browser
// cannot exit when its pipe closes, so only the group kill can end it. Close must kill the whole group, return without
// error, and remove the profile directory.
func TestIntegrationStopKillsFrozenBrowserGroup(t *testing.T) {
	srv, _ := startSite(t, map[string]string{"/": `<html><body>frozen</body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())
	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})

	b := currentBrowser(p)
	pgid := b.browser.Process().Pid
	if pgid <= 1 || b.pgid != pgid {
		t.Fatalf("browser process group = %d, want its own process ID %d (> 1)", b.pgid, pgid)
	}
	if err := syscall.Kill(-pgid, syscall.SIGSTOP); err != nil {
		t.Fatalf("freeze browser group %d: %v", pgid, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })

	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v: the frozen browser group was not stopped", err)
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("browser process group %d has processes after Close: %v", pgid, err)
	}
	if _, err := os.Stat(b.profileDir); !os.IsNotExist(err) {
		t.Fatalf("profile directory %q survives Close: stat error %v", b.profileDir, err)
	}
}

// shortTempDir returns a new directory directly under the TMPDIR of the test. Its name has at most four characters, so
// that Chromium's singleton socket path under it stays within the 107 bytes that a UNIX socket path allows; t.TempDir is
// too long for that under the launcher's TMPDIR. The directory is removed when the test ends.
func shortTempDir(t *testing.T) string {
	t.Helper()
	root := os.Getenv("TMPDIR")
	if root == "" {
		t.Skip("TMPDIR is not set: the browser socket test needs a short TMPDIR of the launcher")
	}
	for i := range 1000 {
		dir := filepath.Join(root, "t"+strconv.Itoa(i))
		err := os.Mkdir(dir, 0o700) //nolint:gosec // dir is a fixed name directly under the launcher's TMPDIR, not untrusted input
		if err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(dir) }) //nolint:gosec // removes only the directory this helper created
			return dir
		}
		if !os.IsExist(err) {
			t.Fatalf("create short temporary directory: %v", err)
		}
	}
	t.Fatal("no free short temporary directory name under TMPDIR")
	return ""
}

// TestIntegrationKilledBrowserLeavesNoChromiumTempDir kills a running browser with SIGKILL. Chromium cannot remove the
// temporary directory of its singleton socket after a kill, so the pool must remove the one that the profile's link
// names. No org.chromium.Chromium directory of the browser may remain in TMPDIR, the profile must be gone, and the process
// group of the browser must be gone. An unrelated org.chromium.Chromium directory in the same TMPDIR must survive.
func TestIntegrationKilledBrowserLeavesNoChromiumTempDir(t *testing.T) {
	tmp := shortTempDir(t)
	t.Setenv("TMPDIR", tmp)
	unrelated := filepath.Join(tmp, "org.chromium.Chromium.zzz")
	if err := os.Mkdir(unrelated, 0o700); err != nil {
		t.Fatalf("create unrelated directory: %v", err)
	}
	srv, _ := startSite(t, map[string]string{"/": `<html><body>tmp</body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())
	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})

	crashed := currentBrowser(p)
	linked, err := os.Readlink(filepath.Join(crashed.profileDir, chromiumSocketName))
	if err != nil {
		t.Fatalf("read the SingletonSocket link of the profile: %v", err)
	}
	chromiumDir := filepath.Dir(linked)
	if !exists(t, chromiumDir) {
		t.Fatalf("Chromium temporary directory %q named by the link is missing before the kill", chromiumDir)
	}
	pgid := crashed.pgid
	if err := crashed.browser.Process().Kill(); err != nil {
		t.Fatalf("kill browser process: %v", err)
	}
	eventually(t, "crashed browser dropped", func() bool { return !p.Running() })
	eventually(t, "crash cleanup to finish", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.busy == nil
	})

	if _, err := os.Stat(crashed.profileDir); !os.IsNotExist(err) {
		t.Fatalf("profile directory %q of the killed browser survives: stat error %v", crashed.profileDir, err)
	}
	if exists(t, chromiumDir) {
		t.Fatalf("Chromium temporary directory %q of the killed browser survives", chromiumDir)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("read TMPDIR: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "org.chromium.Chromium.") && e.Name() != filepath.Base(unrelated) {
			t.Fatalf("Chromium temporary directory %q survives the killed browser in TMPDIR", filepath.Join(tmp, e.Name()))
		}
	}
	if !exists(t, unrelated) {
		t.Fatal("the unrelated org.chromium.Chromium directory was removed, want it untouched")
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("browser process group %d has processes after the cleanup: %v", pgid, err)
	}
}
