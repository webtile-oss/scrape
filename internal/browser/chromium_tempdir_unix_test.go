//go:build unix

package browser

import (
	"os"
	"path/filepath"
	"testing"
)

// chromiumLayout is a simulated browser of one profile directory: the profile holds the singleton socket link, and the
// temporary root holds the Chromium directory that the link names.
type chromiumLayout struct {
	profile string
	tmp     string
}

// newChromiumLayout creates the profile and temporary root under a fresh test directory.
func newChromiumLayout(t *testing.T) chromiumLayout {
	t.Helper()
	base := t.TempDir()
	l := chromiumLayout{profile: filepath.Join(base, profilePrefix+"unit"), tmp: filepath.Join(base, "tmp")}
	for _, dir := range []string{l.profile, l.tmp} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}
	return l
}

// makeTempDir creates the temporary directory name under the temporary root, with a socket file in it, and returns its path.
func (l chromiumLayout) makeTempDir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(l.tmp, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir %q: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, chromiumSocketName), nil, 0o600); err != nil {
		t.Fatalf("write socket: %v", err)
	}
	return dir
}

// link points the profile's SingletonSocket at target, as Chromium does.
func (l chromiumLayout) link(t *testing.T, target string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(l.profile, chromiumSocketName)); err != nil {
		t.Fatalf("symlink SingletonSocket: %v", err)
	}
}

// exists reports whether path exists, without following a final symlink.
func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err == nil {
		return true
	}
	if !os.IsNotExist(err) {
		t.Fatalf("lstat %q: %v", path, err)
	}
	return false
}

// TestRemoveChromiumTempDirRemovesLinkedDirectory checks the normal case: the directory that the profile's link names is
// removed with its socket, and a second call finds nothing and does nothing.
func TestRemoveChromiumTempDirRemovesLinkedDirectory(t *testing.T) {
	t.Parallel()

	l := newChromiumLayout(t)
	dir := l.makeTempDir(t, "org.chromium.Chromium.abc123")
	l.link(t, filepath.Join(dir, chromiumSocketName))

	if err := removeChromiumTempDir(l.profile, l.tmp); err != nil {
		t.Fatalf("removeChromiumTempDir() error = %v", err)
	}
	if exists(t, dir) {
		t.Fatalf("linked Chromium directory %q survives the removal", dir)
	}
	if err := removeChromiumTempDir(l.profile, l.tmp); err != nil {
		t.Fatalf("second removeChromiumTempDir() error = %v, want nil", err)
	}
}

// TestRemoveChromiumTempDirLeavesUnlinkedDirectories checks the refusals. Each case holds a Chromium-looking directory
// that the helper must not touch, and the test checks that it survives.
func TestRemoveChromiumTempDirLeavesUnlinkedDirectories(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(t *testing.T, l chromiumLayout) (keep string)
	}{
		{
			name: "directory with a wrong name",
			setup: func(t *testing.T, l chromiumLayout) string {
				dir := l.makeTempDir(t, "org.chromium.Other.abc123")
				l.link(t, filepath.Join(dir, chromiumSocketName))
				return dir
			},
		},
		{
			name: "directory name with a character outside the pattern",
			setup: func(t *testing.T, l chromiumLayout) string {
				dir := l.makeTempDir(t, "org.chromium.Chromium.ab-12")
				l.link(t, filepath.Join(dir, chromiumSocketName))
				return dir
			},
		},
		{
			name: "directory outside the temporary root",
			setup: func(t *testing.T, l chromiumLayout) string {
				other := filepath.Join(filepath.Dir(l.tmp), "elsewhere")
				if err := os.Mkdir(other, 0o700); err != nil {
					t.Fatalf("mkdir %q: %v", other, err)
				}
				dir := filepath.Join(other, "org.chromium.Chromium.abc123")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatalf("mkdir %q: %v", dir, err)
				}
				if err := os.WriteFile(filepath.Join(dir, chromiumSocketName), nil, 0o600); err != nil {
					t.Fatalf("write socket: %v", err)
				}
				l.link(t, filepath.Join(dir, chromiumSocketName))
				return dir
			},
		},
		{
			name: "target directory is itself a symlink",
			setup: func(t *testing.T, l chromiumLayout) string {
				target := l.makeTempDir(t, "real-dir")
				dir := filepath.Join(l.tmp, "org.chromium.Chromium.abc123")
				if err := os.Symlink(target, dir); err != nil {
					t.Fatalf("symlink directory: %v", err)
				}
				l.link(t, filepath.Join(dir, chromiumSocketName))
				return target
			},
		},
		{
			name: "relative link target",
			setup: func(t *testing.T, l chromiumLayout) string {
				dir := l.makeTempDir(t, "org.chromium.Chromium.abc123")
				l.link(t, filepath.Join("org.chromium.Chromium.abc123", chromiumSocketName))
				return dir
			},
		},
		{
			name: "link to a file that is not the socket",
			setup: func(t *testing.T, l chromiumLayout) string {
				dir := l.makeTempDir(t, "org.chromium.Chromium.abc123")
				l.link(t, filepath.Join(dir, "other-file"))
				return dir
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := newChromiumLayout(t)
			keep := tt.setup(t, l)
			if err := removeChromiumTempDir(l.profile, l.tmp); err != nil {
				t.Fatalf("removeChromiumTempDir() error = %v, want nil for a refused target", err)
			}
			if !exists(t, keep) {
				t.Fatalf("%q was removed, want it kept", keep)
			}
		})
	}
}

// TestRemoveChromiumTempDirKeepsExtraFiles checks a directory holding SingletonSocket, SingletonCookie and one extra file.
// The two known entries are removed, the extra file and the directory stay, and the failed directory removal is returned.
func TestRemoveChromiumTempDirKeepsExtraFiles(t *testing.T) {
	t.Parallel()

	l := newChromiumLayout(t)
	dir := l.makeTempDir(t, "org.chromium.Chromium.abc123")
	cookie := filepath.Join(dir, chromiumCookieName)
	if err := os.Symlink("192510640124286162", cookie); err != nil {
		t.Fatalf("symlink SingletonCookie: %v", err)
	}
	extra := filepath.Join(dir, "extra")
	if err := os.WriteFile(extra, nil, 0o600); err != nil {
		t.Fatalf("write extra file: %v", err)
	}
	l.link(t, filepath.Join(dir, chromiumSocketName))

	if err := removeChromiumTempDir(l.profile, l.tmp); err == nil {
		t.Fatal("removeChromiumTempDir() = nil for a directory with another file, want the removal error")
	}
	if exists(t, filepath.Join(dir, chromiumSocketName)) {
		t.Fatal("SingletonSocket survives the removal")
	}
	if exists(t, cookie) {
		t.Fatal("SingletonCookie survives the removal")
	}
	if !exists(t, extra) {
		t.Fatal("extra file was removed with the directory")
	}
	if !exists(t, dir) {
		t.Fatal("directory with an extra file was removed")
	}
}

// TestRemoveChromiumTempDirRefusesDirectoryEntry checks that a SingletonCookie that is a directory is never removed: the
// directory and the entry stay, and nothing else in the directory is removed either.
func TestRemoveChromiumTempDirRefusesDirectoryEntry(t *testing.T) {
	t.Parallel()

	l := newChromiumLayout(t)
	dir := l.makeTempDir(t, "org.chromium.Chromium.abc123")
	cookieDir := filepath.Join(dir, chromiumCookieName)
	if err := os.Mkdir(cookieDir, 0o700); err != nil {
		t.Fatalf("mkdir SingletonCookie: %v", err)
	}
	l.link(t, filepath.Join(dir, chromiumSocketName))

	if err := removeChromiumTempDir(l.profile, l.tmp); err == nil {
		t.Fatal("removeChromiumTempDir() = nil for a SingletonCookie directory, want a refusal")
	}
	if !exists(t, cookieDir) {
		t.Fatal("SingletonCookie directory was removed")
	}
	if !exists(t, dir) {
		t.Fatal("directory holding a SingletonCookie directory was removed")
	}
	if !exists(t, filepath.Join(dir, chromiumSocketName)) {
		t.Fatal("SingletonSocket was removed although the helper refused the directory")
	}
}

// TestRemoveChromiumTempDirWithoutLink checks a profile without the singleton socket link: nothing happens and no error is
// returned.
func TestRemoveChromiumTempDirWithoutLink(t *testing.T) {
	t.Parallel()

	l := newChromiumLayout(t)
	if err := removeChromiumTempDir(l.profile, l.tmp); err != nil {
		t.Fatalf("removeChromiumTempDir() error = %v for a profile without the link, want nil", err)
	}
}
