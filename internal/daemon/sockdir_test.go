package daemon

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// socketDirFiles are the files that a test or a daemon creates in a short socket directory.
var socketDirFiles = []string{"d.sock", "daemon.lock"}

// shortSocketDir returns a directory in which a socket named d.sock stays under 100 bytes with a 30-byte margin. The
// kernel limits a Unix socket path to 108 bytes including the terminating NUL, and t.TempDir can exceed that when
// TMPDIR is long. It returns t.TempDir() when that directory is short enough. Otherwise it returns a new empty directory
// made in GOTMPDIR, or in the system temporary directory when GOTMPDIR is unset, and registers a cleanup that removes it
// with cleanupSocketDir.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if len(dir)+len("/d.sock")+30 < 100 {
		privateSocketDir(t, dir)
		return dir
	}
	root := os.Getenv("GOTMPDIR")
	if root == "" {
		root = os.TempDir()
	}
	short, err := os.MkdirTemp(root, "s")
	if err != nil {
		t.Fatalf("MkdirTemp(%q): %v", root, err)
	}
	cleanupSocketDir(t, short)
	return short
}

// privateSocketDir sets dir to mode 0700. t.TempDir creates its directory through the umask, and a daemon refuses a socket
// directory that is not 0700.
func privateSocketDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the owner execute bit; 0700 is the private mode the daemon requires.
		t.Fatalf("Chmod(%s): %v", dir, err)
	}
}

// cleanupSocketDir registers a cleanup that removes the socketDirFiles of dir by exact path and then removes dir itself
// with os.Remove. It never removes a tree: a directory that still holds another entry is reported as an error, so a test
// that leaves a file behind shows up. Tests register it before they start the daemon, so the daemon has stopped first.
func cleanupSocketDir(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		for _, name := range socketDirFiles {
			removeIfPresent(t, filepath.Join(dir, name))
		}
		removeIfPresent(t, dir)
	})
}

// removeIfPresent removes path with os.Remove. A path that does not exist is not an error.
func removeIfPresent(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: path is a file inside a directory that this test created.
		t.Errorf("remove %s: %v", path, err)
	}
}
