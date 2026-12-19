package updatecheck

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fileAsParent returns a path whose parent directory is a regular file, as in a sandbox whose XDG directories point below a
// file. Reading it fails with ENOTDIR on Unix systems.
func fileAsParent(t *testing.T, name string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(file, "webtile", "scrape", name)
}

// TestReadSettingTreatsParentFileAsNoFile covers a setting path below a regular file. That must mean "no setting", not an
// error that every MCP session logs as a warning.
func TestReadSettingTreatsParentFileAsNoFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a path below a file as not found, which ReadSetting already treats as no file")
	}
	on, found, err := ReadSetting(fileAsParent(t, "update-check.json"))
	if err != nil || found || on {
		t.Fatalf("ReadSetting below a regular file = (%v, %v, %v), want (false, false, nil)", on, found, err)
	}
}

// TestReadCacheTreatsParentFileAsNoFile covers a cache path below a regular file, which doctor and the MCP notifier read.
func TestReadCacheTreatsParentFileAsNoFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a path below a file as not found, which ReadCache already treats as no file")
	}
	_, found, err := ReadCache(fileAsParent(t, "update-check-cache.json"))
	if err != nil || found {
		t.Fatalf("ReadCache below a regular file = (found %v, err %v), want (false, nil)", found, err)
	}
}

// TestLoadStateTreatsParentFileAsDefault checks the whole lookup with XDG_CONFIG_HOME below a regular file.
func TestLoadStateTreatsParentFileAsDefault(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("os.UserConfigDir follows XDG_CONFIG_HOME only on Linux and the BSDs")
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(file, ".config"))
	t.Setenv(EnvVar, "")
	path, err := SettingPath()
	if err != nil {
		t.Fatalf("SettingPath: %v", err)
	}
	on, found, err := ReadSetting(path)
	if err != nil || found || on {
		t.Fatalf("ReadSetting(%s) = (%v, %v, %v), want (false, false, nil)", path, on, found, err)
	}
}
