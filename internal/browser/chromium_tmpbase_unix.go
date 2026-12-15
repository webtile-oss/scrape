//go:build unix && !darwin

package browser

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// maxBrowserTmpDirHard is the longest temporary directory, in bytes, that Chromium can use for its singleton socket when
// no short runtime directory is available. The socket path is the directory followed by 45 bytes
// (/org.chromium.Chromium.XXXXXX/SingletonSocket), and a UNIX socket path holds at most 107 bytes, so the limit is
// 107 - 45 = 62. A directory of 58 bytes was measured to work and one of 64 bytes to fail.
const maxBrowserTmpDirHard = 62

// maxBrowserTmpDirLen is the longest temporary directory, in bytes, that a browser launch keeps as it is. A longer one
// moves to the runtime directory when a usable base exists, and is kept only when none exists and it is at most
// maxBrowserTmpDirHard bytes.
const maxBrowserTmpDirLen = 57

// maxBrowserTmpBaseLen is the longest base directory, in bytes, that createBrowserTmpDir can use. os.MkdirTemp adds a
// separator, the prefix "b" and at most ten random digits, which is 12 bytes, so the launch directory stays within
// maxBrowserTmpDirLen.
const maxBrowserTmpBaseLen = maxBrowserTmpDirLen - 12

// chooseBrowserTmpBase returns the directory in which one browser launch creates its temporary directory. A tempDir of at
// most maxBrowserTmpDirLen bytes is returned unchanged. A longer tempDir gives way to <runtimeDir>/webtile/scrape/b, when
// runtimeDir is absolute and that path fits maxBrowserTmpBaseLen. Otherwise a tempDir of at most maxBrowserTmpDirHard
// bytes is returned unchanged, and a longer one returns BROWSER_UNAVAILABLE, whose message holds the byte lengths but no
// path.
func chooseBrowserTmpBase(tempDir, runtimeDir string) (string, error) {
	if len(tempDir) <= maxBrowserTmpDirLen {
		return tempDir, nil
	}
	if filepath.IsAbs(runtimeDir) {
		if base := brand.DirPath(runtimeDir, "b"); len(base) <= maxBrowserTmpBaseLen {
			return base, nil
		}
	}
	if len(tempDir) <= maxBrowserTmpDirHard {
		return tempDir, nil
	}
	return "", rcerr.New(rcerr.CodeBrowserUnavailable, fmt.Sprintf(
		"TMPDIR is %d bytes, longer than the %d bytes that Chromium allows for its temporary directory, and no short runtime directory is available; set TMPDIR to a shorter path",
		len(tempDir), maxBrowserTmpDirHard))
}

// createBrowserTmpDir creates the temporary directory of one browser launch in base, which chooseBrowserTmpBase returned.
// A missing base and its parents are created with mode 0700. An existing base must pass checkPrivateDir, and otherwise
// nothing is created in it. The caller removes the returned directory once the browser has exited.
func createBrowserTmpDir(base string) (string, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", rcerr.Wrap(rcerr.CodeBrowserUnavailable, "create short browser temporary directory", err)
	}
	if err := checkPrivateDir(base); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(base, "b")
	if err != nil {
		return "", rcerr.Wrap(rcerr.CodeBrowserUnavailable, "create browser temporary directory", err)
	}
	return dir, nil
}

// checkPrivateDir returns BROWSER_UNAVAILABLE unless dir is a real directory owned by the current user with mode 0700.
// It inspects dir without following a symbolic link, so a link is refused rather than its target accepted.
func checkPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return rcerr.Wrap(rcerr.CodeBrowserUnavailable, "inspect short browser temporary directory", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(stat.Uid) != os.Getuid() || info.Mode().Perm() != 0o700 {
		return rcerr.New(rcerr.CodeBrowserUnavailable, "the runtime directory is not private: it must be a real directory owned by the current user with mode 0700")
	}
	return nil
}
