//go:build !unix && !windows

package daemon

import "path/filepath"

// AcquireLock takes the lock by creating the file at path exclusively, because flock is not available. It creates the
// directory (mode 0700) when needed. It returns ErrLocked when another process holds the lock. The returned release
// function closes and removes the file.
func AcquireLock(path string) (release func() error, err error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	return createLockFile(path)
}
