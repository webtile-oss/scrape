package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// RuntimeDirError reports that the daemon's runtime directory cannot be created, or exists but is not a directory private to
// the current user. It is a fault of this host's setup, not a daemon that is slow to start, so a caller may serve its work
// another way. Its message is the message of Err.
type RuntimeDirError struct {
	Err error
}

// Error returns the message of Err.
func (e *RuntimeDirError) Error() string {
	return e.Err.Error()
}

// Unwrap returns Err.
func (e *RuntimeDirError) Unwrap() error {
	return e.Err
}

// ensurePrivateDir creates dir with mode 0700 when it is missing. Otherwise it refuses anything that is not a directory
// private to the current user, so a symbolic link or a shared directory never holds the socket or the lock. Every refusal
// is a *RuntimeDirError.
func ensurePrivateDir(dir string) error {
	if err := preparePrivateDir(dir); err != nil {
		return &RuntimeDirError{Err: err}
	}
	return nil
}

// preparePrivateDir does the work of ensurePrivateDir.
func preparePrivateDir(dir string) error {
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
