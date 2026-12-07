package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"runtime"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
)

// socketProbeTimeout bounds the dial that tells a live daemon from a stale socket file.
const socketProbeTimeout = 500 * time.Millisecond

// DefaultSocketPath returns the Unix socket path that the daemon and its clients use when none is configured:
// $XDG_RUNTIME_DIR/webtile/scrape/daemon.sock, or <user cache dir>/webtile/scrape/run/daemon.sock when XDG_RUNTIME_DIR is unset.
// It returns "" on Windows, where only TCP is served, and when no user cache directory can be found.
func DefaultSocketPath() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return brand.DirPath(dir, "daemon.sock")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return brand.DirPath(cache, "run", "daemon.sock")
}

// claimSocketPath makes path free for a new listener. A missing path is fine. A socket file that a live daemon answers
// on yields an *AlreadyRunningError. A socket file with no listener behind it is removed. Any other file is refused and
// left in place.
func claimSocketPath(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: inspect socket path %s: %w", path, err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("daemon: %s exists and is not a socket; remove it or choose another socket path", path)
	}
	conn, err := net.DialTimeout("unix", path, socketProbeTimeout)
	if err == nil {
		_ = conn.Close()
		return &AlreadyRunningError{Path: path}
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("daemon: probe socket %s: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("daemon: remove stale socket %s: %w", path, err)
	}
	return nil
}

// listenUnix listens on the Unix socket at path and restricts the socket file to its owner (0600). The directory that
// holds the socket is private (0700), so the window before the chmod is not reachable by other users.
func listenUnix(path string) (net.Listener, error) {
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("daemon: listen on unix socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("daemon: restrict unix socket %s: %w", path, err)
	}
	return ln, nil
}
