//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// AcquireLock takes an exclusive, non-blocking advisory lock on the file at path. It creates the file (mode 0600) and
// its directory (mode 0700) when needed. It returns ErrLocked when another process holds the lock. The returned release
// function unlocks and closes the file.
func AcquireLock(path string) (release func() error, err error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the caller names the lock file.
	if err != nil {
		return nil, fmt.Errorf("daemon: open lock %s: %w", path, err)
	}
	fd := int(f.Fd()) //nolint:gosec // G115: a file descriptor fits in int on every unix target.
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("daemon: lock %s: %w", path, err)
	}
	return func() error {
		unlockErr := syscall.Flock(fd, syscall.LOCK_UN)
		return errors.Join(unlockErr, f.Close())
	}, nil
}
