package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ErrLocked reports that another process holds the lock file that AcquireLock was asked for.
var ErrLocked = errors.New("daemon: lock is held by another process")

// createLockFile takes the lock by creating path exclusively. It is the fallback on systems without flock. The file
// exists while the lock is held, so a holder that crashes leaves it behind and it must be removed by hand.
func createLockFile(path string) (release func() error, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: the caller names the lock file.
	if errors.Is(err, fs.ErrExist) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, fmt.Errorf("daemon: create lock %s: %w", path, err)
	}
	return func() error {
		closeErr := f.Close()
		removeErr := os.Remove(path)
		return errors.Join(closeErr, removeErr)
	}, nil
}
