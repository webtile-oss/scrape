package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestEnsurePrivateDirReportsRuntimeDirError checks that a directory that cannot be created is a RuntimeDirError, so that a
// caller can tell a broken host setup from a daemon that is slow to start. The directory lies under a regular file, which
// no platform can create a directory in.
func TestEnsurePrivateDirReportsRuntimeDirError(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	err := ensurePrivateDir(filepath.Join(file, "run"))
	var rd *RuntimeDirError
	if !errors.As(err, &rd) {
		t.Fatalf("ensurePrivateDir() = %v (%T), want a *RuntimeDirError", err, err)
	}
	if rd.Unwrap() == nil {
		t.Fatal("RuntimeDirError has no cause")
	}
}
