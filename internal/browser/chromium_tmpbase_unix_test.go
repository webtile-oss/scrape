//go:build unix && !darwin

package browser

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestChooseBrowserTmpBase checks the base of the browser temporary directories. A TMPDIR of at most 57 bytes is kept.
// A longer one gives way to <runtime>/webtile/scrape/b when that path fits 45 bytes. Otherwise it is kept up to 62 bytes, and a
// longer one fails with a message that holds the lengths and no path.
func TestChooseBrowserTmpBase(t *testing.T) {
	t.Parallel()

	short := "/" + strings.Repeat("t", 56)
	long := "/" + strings.Repeat("t", 57)
	hard := "/" + strings.Repeat("t", 61)
	tooHard := "/" + strings.Repeat("t", 62)
	fits := "/" + strings.Repeat("r", 27)
	tooLong := "/" + strings.Repeat("r", 28)
	tests := []struct {
		name       string
		tempDir    string
		runtimeDir string
		want       string
		wantErr    bool
	}{
		{name: "short temporary directory is kept", tempDir: "/tmp", runtimeDir: "/run/user/1000", want: "/tmp"},
		{name: "57 bytes is kept without a runtime directory", tempDir: short, want: short},
		{name: "58 bytes uses the runtime directory", tempDir: long, runtimeDir: "/run/user/1000", want: "/run/user/1000/webtile/scrape/b"},
		{name: "58 bytes is kept without a runtime directory", tempDir: long, want: long},
		{name: "58 bytes with a relative runtime directory is kept", tempDir: long, runtimeDir: "run/user/1000", want: long},
		{name: "62 bytes is kept without a runtime directory", tempDir: hard, want: hard},
		{name: "62 bytes is kept when the runtime base is too long", tempDir: hard, runtimeDir: tooLong, want: hard},
		{name: "63 bytes without a runtime directory fails", tempDir: tooHard, wantErr: true},
		{name: "63 bytes with a relative runtime directory fails", tempDir: tooHard, runtimeDir: "run/user/1000", wantErr: true},
		{name: "base of 45 bytes is accepted", tempDir: long, runtimeDir: fits, want: fits + "/webtile/scrape/b"},
		{name: "base of 46 bytes fails for 63 bytes", tempDir: tooHard, runtimeDir: tooLong, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := chooseBrowserTmpBase(tt.tempDir, tt.runtimeDir)
			if !tt.wantErr {
				if err != nil || got != tt.want {
					t.Fatalf("chooseBrowserTmpBase(%d bytes, %q) = %q, %v; want %q", len(tt.tempDir), tt.runtimeDir, got, err, tt.want)
				}
				return
			}
			if code, _ := rcerr.CodeOf(err); err == nil || code != rcerr.CodeBrowserUnavailable {
				t.Fatalf("chooseBrowserTmpBase(%d bytes, %q) error = %v, want BROWSER_UNAVAILABLE", len(tt.tempDir), tt.runtimeDir, err)
			}
			msg := err.Error()
			for _, want := range []string{"63 bytes", "62 bytes", "no short runtime directory is available", "set TMPDIR to a shorter path"} {
				if !strings.Contains(msg, want) {
					t.Fatalf("error message %q lacks %q", msg, want)
				}
			}
			if strings.Contains(msg, "/") {
				t.Fatalf("error message %q holds a path, want the byte lengths only", msg)
			}
		})
	}
}

// mkdirWithMode creates dir with exactly mode, whatever the umask is.
func mkdirWithMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir %q: %v", dir, err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatalf("chmod %q: %v", dir, err)
	}
}

// requireEmpty fails the test when dir has any entry, which would mean that a refused launch created something in it.
func requireEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %q: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("%q holds %d entries after a refused launch, want none", dir, len(entries))
	}
}

// TestCreateBrowserTmpDir checks the private base of the browser temporary directories. A missing base is created private,
// and a base that is a symbolic link, a file, or not mode 0700 is refused, with nothing created in it.
func TestCreateBrowserTmpDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// setup creates the base under root and returns it, with the directory that a refusal must leave empty.
		setup   func(t *testing.T, root string) (base, untouched string)
		wantErr bool
	}{
		{
			name: "missing base is created private",
			setup: func(_ *testing.T, root string) (string, string) {
				return filepath.Join(root, "runtime", "webtile", "scrape", "b"), ""
			},
		},
		{
			name: "existing base with mode 0700 is used",
			setup: func(t *testing.T, root string) (string, string) {
				base := filepath.Join(root, "b")
				mkdirWithMode(t, base, 0o700)
				return base, ""
			},
		},
		{
			name: "symbolic link to a private directory is refused",
			setup: func(t *testing.T, root string) (string, string) {
				target := filepath.Join(root, "target")
				mkdirWithMode(t, target, 0o700)
				base := filepath.Join(root, "b")
				if err := os.Symlink(target, base); err != nil {
					t.Fatalf("symlink base: %v", err)
				}
				return base, target
			},
			wantErr: true,
		},
		{
			name: "mode 0755 is refused",
			setup: func(t *testing.T, root string) (string, string) {
				base := filepath.Join(root, "b")
				mkdirWithMode(t, base, 0o755)
				return base, base
			},
			wantErr: true,
		},
		{
			name: "regular file is refused",
			setup: func(t *testing.T, root string) (string, string) {
				base := filepath.Join(root, "b")
				if err := os.WriteFile(base, nil, 0o600); err != nil {
					t.Fatalf("write base: %v", err)
				}
				return base, ""
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			base, untouched := tt.setup(t, t.TempDir())
			dir, err := createBrowserTmpDir(base)
			if tt.wantErr {
				if code, _ := rcerr.CodeOf(err); err == nil || code != rcerr.CodeBrowserUnavailable {
					t.Fatalf("createBrowserTmpDir(%q) = %q, %v; want BROWSER_UNAVAILABLE", base, dir, err)
				}
				if untouched != "" {
					requireEmpty(t, untouched)
				}
				return
			}
			if err != nil {
				t.Fatalf("createBrowserTmpDir(%q) error = %v", base, err)
			}
			if filepath.Dir(dir) != base || !strings.HasPrefix(filepath.Base(dir), "b") {
				t.Fatalf("createBrowserTmpDir(%q) = %q, want a new directory directly below the base", base, dir)
			}
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
				t.Fatalf("launch directory %q: info %v, error %v; want a real directory with mode 0700", dir, info, err)
			}
		})
	}
}

// TestRemoveProfileRemovesLaunchDir checks the cleanup of one browser launch. The Chromium directory that the profile names
// is removed, then the per-launch directory with os.Remove only: a launch directory that still holds another file is kept
// together with that file.
func TestRemoveProfileRemovesLaunchDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		extraFile   bool
		wantRemoved bool
	}{
		{name: "empty launch directory is removed", wantRemoved: true},
		{name: "launch directory with another file is kept", extraFile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := newChromiumLayout(t)
			dir := l.makeTempDir(t, "org.chromium.Chromium.abc123")
			l.link(t, filepath.Join(dir, chromiumSocketName))
			extra := filepath.Join(l.tmp, "extra")
			if tt.extraFile {
				if err := os.WriteFile(extra, nil, 0o600); err != nil {
					t.Fatalf("write extra file: %v", err)
				}
			}
			p, err := NewPool(PoolConfig{
				Dialer:      unusedDialer{},
				ProfileRoot: filepath.Dir(l.profile),
				Env:         testPoolEnv(),
				Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatalf("NewPool() error = %v", err)
			}
			t.Cleanup(func() { _ = p.Close() })

			p.removeProfile(l.profile, l.tmp)

			if exists(t, dir) {
				t.Fatalf("Chromium directory %q survives the cleanup", dir)
			}
			if exists(t, l.profile) {
				t.Fatalf("profile directory %q survives the cleanup", l.profile)
			}
			if got := exists(t, l.tmp); got == tt.wantRemoved {
				t.Fatalf("launch directory %q present = %v after the cleanup, want removed = %v", l.tmp, got, tt.wantRemoved)
			}
			if tt.extraFile && !exists(t, extra) {
				t.Fatalf("extra file %q was removed with the launch directory", extra)
			}
		})
	}
}

// TestRemoveProfileIgnoresMissingLaunchDir checks that a launch directory that is already gone does not stop the cleanup of
// the profile directory: removeProfile logs the failed removal and removes the profile.
func TestRemoveProfileIgnoresMissingLaunchDir(t *testing.T) {
	t.Parallel()

	l := newChromiumLayout(t)
	p, err := NewPool(PoolConfig{
		Dialer:      unusedDialer{},
		ProfileRoot: filepath.Dir(l.profile),
		Env:         testPoolEnv(),
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewPool() error = %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	missing := filepath.Join(l.tmp, "gone")
	p.removeProfile(l.profile, missing)
	if exists(t, l.profile) {
		t.Fatalf("profile directory %q survives the cleanup", l.profile)
	}
	if exists(t, missing) {
		t.Fatalf("launch directory %q appeared during the cleanup", missing)
	}
}
