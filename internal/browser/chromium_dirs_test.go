package browser

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPrepareBrowserDirs checks which XDG variables the browser child gets. A writable inherited directory is kept, an unset
// one and an unwritable one (a path under a regular file) are replaced by directories inside the profile, and the crash dump
// directory is always made.
func TestPrepareBrowserDirs(t *testing.T) {
	t.Parallel()

	writable := t.TempDir()
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	unwritable := filepath.Join(notADir, "config")

	tests := []struct {
		name   string
		getenv map[string]string
		// wantEnv returns the entries that prepareBrowserDirs must give for the profile directory.
		wantEnv func(profile string) []string
	}{
		{
			name:    "writable inherited directories keep their values",
			getenv:  map[string]string{"XDG_CONFIG_HOME": writable, "XDG_CACHE_HOME": writable},
			wantEnv: func(string) []string { return nil },
		},
		{
			name:   "unset variables point into the profile",
			getenv: map[string]string{},
			wantEnv: func(profile string) []string {
				return []string{"XDG_CONFIG_HOME=" + filepath.Join(profile, "config"), "XDG_CACHE_HOME=" + filepath.Join(profile, "cache")}
			},
		},
		{
			name:   "unwritable inherited directory is replaced",
			getenv: map[string]string{"XDG_CONFIG_HOME": unwritable, "XDG_CACHE_HOME": writable},
			wantEnv: func(profile string) []string {
				return []string{"XDG_CONFIG_HOME=" + filepath.Join(profile, "config")}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			profile := t.TempDir()
			got, err := prepareBrowserDirs(profile, func(name string) string { return tt.getenv[name] })
			if err != nil {
				t.Fatalf("prepareBrowserDirs: %v", err)
			}
			if want := tt.wantEnv(profile); !slices.Equal(got, want) {
				t.Fatalf("prepareBrowserDirs() = %q, want %q", got, want)
			}
			if info, err := os.Stat(crashDumpDir(profile)); err != nil || !info.IsDir() {
				t.Fatalf("crash dump directory was not made: %v", err)
			}
			for _, kv := range got {
				_, dir, _ := strings.Cut(kv, "=")
				if info, err := os.Stat(dir); err != nil || !info.IsDir() {
					t.Fatalf("%s was not made: %v", dir, err)
				}
			}
		})
	}
}

// TestDirWritable checks the probe that decides whether an inherited XDG directory is kept.
func TestDirWritable(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	tests := []struct {
		name string
		dir  string
		want bool
	}{
		{name: "empty is not writable", dir: "", want: false},
		{name: "missing is not writable", dir: filepath.Join(t.TempDir(), "absent"), want: false},
		{name: "regular file is not writable", dir: file, want: false},
		{name: "temporary directory is writable", dir: t.TempDir(), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := dirWritable(tt.dir); got != tt.want {
				t.Fatalf("dirWritable(%q) = %v, want %v", tt.dir, got, tt.want)
			}
		})
	}
}

// TestWithEnvEntriesReplacesSameName checks that a state entry replaces an inherited variable of the same name, so the
// browser never gets two values for one name.
func TestWithEnvEntriesReplacesSameName(t *testing.T) {
	t.Parallel()

	got := withEnvEntries(
		[]string{"PATH=/bin", "XDG_CACHE_HOME=/nonexistent/.cache", "HOME=/nonexistent"},
		[]string{"XDG_CACHE_HOME=/profile/cache"},
	)
	want := []string{"PATH=/bin", "HOME=/nonexistent", "XDG_CACHE_HOME=/profile/cache"}
	if !slices.Equal(got, want) {
		t.Fatalf("withEnvEntries() = %q, want %q", got, want)
	}
}

// TestDirWritableWritesNothing checks that the probe leaves the inherited directory as it was: no entry, and no change to
// its modification time, which any created and removed probe file would bump. A launch that is cancelled or killed can
// then never leave a file behind in the user's directory.
func TestDirWritableWritesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(dir, past, past); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if !dirWritable(dir) {
		t.Fatalf("dirWritable(%q) = false, want true", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("the probe left %d entries in the directory", len(entries))
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("directory modification time = %v, want %v: the probe wrote into the directory", info.ModTime(), past)
	}
}
