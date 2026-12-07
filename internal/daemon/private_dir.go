package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ensurePrivateDir creates dir with mode 0700 when it is missing. Otherwise it refuses anything that is not a directory
// private to the current user, so a symbolic link or a shared directory never holds the socket or the lock.
func ensurePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("daemon: create directory %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the owner execute bit; 0700 is the private mode.
			return fmt.Errorf("daemon: restrict directory %s: %w", dir, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: inspect directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("daemon: %s is not a directory", dir)
	}
	return checkPrivateDir(dir, info)
}
