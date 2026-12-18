//go:build unix

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsurePrivateDirRefusesSharedDirectoryWithAdvice checks that a directory that others can enter is refused as a
// RuntimeDirError, and that the message suggests a private directory.
func TestEnsurePrivateDirRefusesSharedDirectoryWithAdvice(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // G302: the test makes a shared directory on purpose.
		t.Fatalf("chmod: %v", err)
	}
	err := ensurePrivateDir(dir)
	var rd *RuntimeDirError
	if !errors.As(err, &rd) {
		t.Fatalf("ensurePrivateDir() = %v, want a *RuntimeDirError", err)
	}
	if !strings.Contains(err.Error(), "must be 0700") || !strings.Contains(err.Error(), "choose a private directory") {
		t.Fatalf("ensurePrivateDir() = %q, want the mode refusal with the private-directory advice", err)
	}
}
