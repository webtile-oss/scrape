//go:build windows

package browser

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSweepStaleProfileDirsWindows(t *testing.T) {
	root := t.TempDir()

	// 1. Live profile directory (owner lock still held) must be preserved.
	liveDir := filepath.Join(root, profilePrefix+"live")
	if err := os.Mkdir(liveDir, 0o700); err != nil {
		t.Fatalf("mkdir liveDir: %v", err)
	}
	unlockLive := lockProfileDir(liveDir)
	defer unlockLive()

	// 2. Abandoned profile directory (owner lock released, simulating hard-killed owner) must be swept.
	staleDir := filepath.Join(root, profilePrefix+"stale")
	if err := os.Mkdir(staleDir, 0o700); err != nil {
		t.Fatalf("mkdir staleDir: %v", err)
	}
	unlockStale := lockProfileDir(staleDir)
	unlockStale()

	// 3. Foreign directory without our owner lock sentinel must never be touched.
	foreignDir := filepath.Join(root, profilePrefix+"foreign")
	if err := os.Mkdir(foreignDir, 0o700); err != nil {
		t.Fatalf("mkdir foreignDir: %v", err)
	}

	sweepStaleProfileDirs(root)

	if _, err := os.Stat(liveDir); err != nil {
		t.Fatalf("live profile dir was unexpectedly removed: %v", err)
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("stale profile dir was not swept: stat err=%v", err)
	}
	if _, err := os.Stat(foreignDir); err != nil {
		t.Fatalf("foreign profile dir was unexpectedly removed: %v", err)
	}
}
