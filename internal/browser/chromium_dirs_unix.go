//go:build unix

package browser

import "golang.org/x/sys/unix"

// dirAccessWritable reports whether the process may create entries in the directory dir: access(2) with write and search
// permission. It writes nothing. A read-only file system fails it with EROFS.
func dirAccessWritable(dir string) bool {
	return unix.Access(dir, unix.W_OK|unix.X_OK) == nil
}
