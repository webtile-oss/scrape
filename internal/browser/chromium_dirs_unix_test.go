//go:build unix

package browser

import (
	"os"
	"testing"
)

// TestDirWritableRefusesReadOnlyDirectory checks that a directory without write permission is not writable, so its XDG
// variable is replaced. Root passes every permission check, so the test is skipped for root.
func TestDirWritableRefusesReadOnlyDirectory(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root passes every permission check")
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // G302: a directory needs the search bit; the test removes write on purpose.
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: restores the private directory mode for t.TempDir cleanup.
	if dirWritable(dir) {
		t.Fatalf("dirWritable(%q) = true for a read-only directory, want false", dir)
	}
}
