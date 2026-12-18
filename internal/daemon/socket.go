package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
)

// socketProbeTimeout bounds the dial that tells a live daemon from a stale socket file.
const socketProbeTimeout = 500 * time.Millisecond

// Longest Unix socket paths, in bytes without the terminating NUL. sun_path holds 108 bytes on Linux and 104 bytes on
// Darwin and the BSDs.
const (
	maxSocketPathLinux = 107
	maxSocketPathBSD   = 103
	// socketFileName is the file name of the daemon socket in every runtime directory.
	socketFileName = "daemon.sock"
)

// MaxSocketPath returns the longest Unix socket path, in bytes, that the kernel of goos accepts: 107 on Linux and 103 on
// Darwin and the BSDs, which have a 104-byte sun_path. It returns 0 on Windows, which serves TCP only.
func MaxSocketPath(goos string) int {
	switch goos {
	case "windows", "plan9", "js", "wasip1":
		return 0
	case "darwin", "ios", "freebsd", "netbsd", "openbsd", "dragonfly":
		return maxSocketPathBSD
	default:
		return maxSocketPathLinux
	}
}

// CheckSocketPath returns an error that names the limit when path is longer than a Unix socket path on this system
// allows. An empty path and a system without Unix sockets pass: the daemon then serves TCP only.
func CheckSocketPath(path string) error {
	return checkSocketPathFor(path, runtime.GOOS)
}

func checkSocketPathFor(path, goos string) error {
	limit := MaxSocketPath(goos)
	if limit == 0 || len(path) <= limit {
		return nil
	}
	return fmt.Errorf("socket path is %d bytes, longer than the %d bytes that %s allows for a Unix socket; use a shorter --socket path (or leave it unset)", len(path), limit, goos)
}

// socketEnv supplies the host facts that the default socket path depends on. realSocketEnv returns the real host.
type socketEnv struct {
	goos string
	// getenv reads an environment variable.
	getenv func(string) string
	// userCacheDir returns the user's cache directory, as os.UserCacheDir does.
	userCacheDir func() (string, error)
	// tempDir returns the system temporary directory, as os.TempDir does.
	tempDir func() string
	// uid is the user ID that owns /run/user/<uid> and the fallback directory.
	uid int
	// privateDir reports whether dir is a directory that only the current user can enter: owned by uid, with no group or
	// other permission bits, and not a symbolic link.
	privateDir func(dir string) bool
}

func realSocketEnv() socketEnv {
	return socketEnv{
		goos:         runtime.GOOS,
		getenv:       os.Getenv,
		userCacheDir: os.UserCacheDir,
		tempDir:      os.TempDir,
		uid:          os.Getuid(),
		privateDir:   isPrivateDir,
	}
}

// isPrivateDir reports whether dir is a real directory that the current user owns and nobody else can enter.
func isPrivateDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	return checkPrivateDir(dir, info) == nil
}

// DefaultSocketPath returns the Unix socket path that the daemon and its clients use when none is configured. It is
// the first of these that fits the longest socket path of the system (see MaxSocketPath):
//
//  1. $XDG_RUNTIME_DIR/webtile/scrape/daemon.sock, when XDG_RUNTIME_DIR is set;
//  2. only when XDG_RUNTIME_DIR is unset, on Linux, /run/user/<uid>/webtile/scrape/daemon.sock when that directory is
//     private to the user, so a process that lost XDG_RUNTIME_DIR (a harness that scrubs the environment of an MCP server)
//     still reaches the same daemon;
//  3. only when XDG_RUNTIME_DIR is unset, <user cache dir>/webtile/scrape/run/daemon.sock;
//  4. <temporary dir>/wts-<hash>/daemon.sock, a short directory that the daemon creates with mode 0700 and refuses when
//     someone else owns it. The hash identifies the user and the runtime directory when XDG_RUNTIME_DIR is set, and the
//     user and the cache directory when it is not.
//
// A set XDG_RUNTIME_DIR that is too long never falls back to another runtime directory, such as /run/user/<uid>: a process
// with that variable must not reach the daemon of the real user's session. It returns "" on Windows, where only TCP is
// served, and when no path fits.
func DefaultSocketPath() string {
	return defaultSocketPath(realSocketEnv())
}

// socketPathDefault is the default socket path that Run uses when Options.SocketPath is empty. A test replaces it to
// make a host without any socket path.
var socketPathDefault = DefaultSocketPath

func defaultSocketPath(env socketEnv) string {
	limit := MaxSocketPath(env.goos)
	if limit == 0 {
		return ""
	}
	fits := func(path string) bool { return len(path) <= limit }
	if dir := env.getenv("XDG_RUNTIME_DIR"); dir != "" {
		if path := brand.DirPath(dir, socketFileName); fits(path) {
			return path
		}
		return tempSocketPath(env, dir, limit)
	}
	if env.goos == "linux" {
		run := "/run/user/" + strconv.Itoa(env.uid)
		if path := brand.DirPath(run, socketFileName); fits(path) && env.privateDir(run) {
			return path
		}
	}
	cache, err := env.userCacheDir()
	if err == nil {
		if path := brand.DirPath(cache, "run", socketFileName); fits(path) {
			return path
		}
	}
	return tempSocketPath(env, cache, limit)
}

// tempSocketPath returns the socket path in a short hashed directory of the temporary directory. The hash covers the user
// and key, so each key gets its own socket. It returns "" when the path does not fit within limit.
func tempSocketPath(env socketEnv, key string, limit int) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(env.uid) + "\x00" + key))
	short := filepath.Join(env.tempDir(), "wts-"+hex.EncodeToString(sum[:4]), socketFileName)
	if len(short) <= limit {
		return short
	}
	return ""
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
