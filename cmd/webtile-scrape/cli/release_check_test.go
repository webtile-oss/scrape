package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/webtile-oss/scrape/internal/updatecheck"
)

// TestMain makes every test of this package start with no release check files, so that no test reads or writes the real
// user directories. A test that needs the files calls useReleaseCheckFiles.
func TestMain(m *testing.M) {
	releaseCheckPaths = func() (updatecheck.Paths, error) { return updatecheck.Paths{}, nil }
	os.Exit(m.Run())
}

// useReleaseCheckFiles points the release check at a setting file and a cache file in a fresh temporary folder, until t
// ends. Such a test must not run in parallel, because it changes the package-level seam.
func useReleaseCheckFiles(t *testing.T) updatecheck.Paths {
	t.Helper()
	dir := t.TempDir()
	paths := updatecheck.Paths{
		Setting: filepath.Join(dir, "config", "webtile", "scrape", "update-check.json"),
		Cache:   filepath.Join(dir, "cache", "webtile", "scrape", "release-check.json"),
	}
	previous := releaseCheckPaths
	releaseCheckPaths = func() (updatecheck.Paths, error) { return paths, nil }
	t.Cleanup(func() { releaseCheckPaths = previous })
	return paths
}
