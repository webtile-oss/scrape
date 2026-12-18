//go:build windows

package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// TestInstalledBrowserVersion checks the install-folder lookup of the Windows doctor on real directories: the newest
// a.b.c.d folder next to the executable wins by numeric order, other folders are ignored, Edge is named by its executable,
// and a folder without a version folder reports none.
func TestInstalledBrowserVersion(t *testing.T) {
	t.Parallel()

	app := t.TempDir()
	for _, dir := range []string{"9.0.0.1", "131.0.6778.85", "131.0.6778.9", "SetupMetrics", "1.2.3"} {
		if err := os.Mkdir(filepath.Join(app, dir), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	// A file named like a version is not a version folder.
	if err := os.WriteFile(filepath.Join(app, "999.0.0.0"), nil, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	if got, ok := installedBrowserVersion(filepath.Join(app, "chrome.exe")); !ok || got != "Chrome 131.0.6778.85" {
		t.Fatalf("installedBrowserVersion(chrome.exe) = %q, %v, want Chrome 131.0.6778.85", got, ok)
	}
	if got, ok := installedBrowserVersion(filepath.Join(app, "msedge.exe")); !ok || got != "Microsoft Edge 131.0.6778.85" {
		t.Fatalf("installedBrowserVersion(msedge.exe) = %q, %v, want Microsoft Edge 131.0.6778.85", got, ok)
	}
	if got, ok := installedBrowserVersion(filepath.Join(t.TempDir(), "chrome.exe")); ok {
		t.Fatalf("installedBrowserVersion without a version folder = %q, true, want false", got)
	}
}
