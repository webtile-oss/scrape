//go:build unix

package browser

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// chromiumSocketName is the file name of the singleton socket that Chromium links into the profile directory.
const chromiumSocketName = "SingletonSocket"

// chromiumCookieName is the file name of the singleton cookie that Chromium keeps in its temporary directory.
const chromiumCookieName = "SingletonCookie"

// chromiumOwnedNames are the only entries that the helper removes from a Chromium temporary directory.
var chromiumOwnedNames = []string{chromiumSocketName, chromiumCookieName}

// chromiumTempDirPattern matches the name of the temporary directory that Chromium creates for its singleton socket.
var chromiumTempDirPattern = regexp.MustCompile(`^org\.chromium\.Chromium\.[A-Za-z0-9]+$`)

// removeChromiumTempDir removes the temporary directory that a browser of profileDir left behind for its singleton
// socket. Chromium links the socket into the profile directory as the symlink SingletonSocket, and the target of that
// link lies in <TMPDIR>/org.chromium.Chromium.XXXXXX/. The directory is found through that link only, so no other
// directory is swept, and a live browser of another process is never touched. The directory is removed only when the link
// target is absolute and names the socket file, the directory has the Chromium name, it is a direct child of tempRoot, and
// it is a real directory owned by the current user. Only the socket file and then the directory are removed. Call it after
// the browser process group has exited. Of the directory's entries, only SingletonSocket and SingletonCookie are removed,
// each by exact path and only when it is not a directory; a directory entry under either name makes the helper refuse and
// return an error, with nothing removed. A directory that still holds other entries stays, and its removal error is
// returned. A missing or unreadable link, and a target that fails a check, leave everything in place and return nil.
func removeChromiumTempDir(profileDir, tempRoot string) error {
	target, err := os.Readlink(filepath.Join(profileDir, chromiumSocketName))
	if err != nil {
		return nil
	}
	if !filepath.IsAbs(target) || filepath.Base(target) != chromiumSocketName {
		return nil
	}
	dir := filepath.Dir(target)
	if !chromiumTempDirPattern.MatchString(filepath.Base(dir)) || filepath.Dir(dir) != filepath.Clean(tempRoot) {
		return nil
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return nil
	}
	for _, name := range chromiumOwnedNames {
		entry := filepath.Join(dir, name)
		info, err := os.Lstat(entry)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect browser entry %q: %w", entry, err)
		}
		if info.IsDir() {
			return fmt.Errorf("browser entry %q is a directory, want it kept", entry)
		}
	}
	for _, name := range chromiumOwnedNames {
		entry := filepath.Join(dir, name)
		if err := os.Remove(entry); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove browser entry %q: %w", entry, err)
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove browser temporary directory %q: %w", dir, err)
	}
	return nil
}
