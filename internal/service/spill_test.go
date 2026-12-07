package service

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// spillFixture is the layout that the CleanupSpill tests use under one spill root.
type spillFixture struct {
	root    string
	now     time.Time
	oldDir  string
	fresh   string
	other   string
	oldFile string
	link    string
	target  string
}

// newSpillFixture creates a spill root named "spill" inside t.TempDir with one directory of each kind. Directories
// named batch-* are 48 hours old, except the fresh one, which is one hour old.
func newSpillFixture(t *testing.T) spillFixture {
	t.Helper()

	base := t.TempDir()
	root := filepath.Join(base, "spill")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("Mkdir root: %v", err)
	}
	now := time.Now()
	f := spillFixture{
		root:    root,
		now:     now,
		oldDir:  filepath.Join(root, "batch-20200101T000000-aaaaaa"),
		fresh:   filepath.Join(root, "batch-20990101T000000-bbbbbb"),
		other:   filepath.Join(root, "notes"),
		oldFile: filepath.Join(root, "batch-file"),
		link:    filepath.Join(root, "batch-link"),
		target:  filepath.Join(base, "outside"),
	}
	for _, dir := range []string{f.oldDir, f.fresh, f.other, f.target} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("Mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(f.oldFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Symlink(f.target, f.link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	old := now.Add(-48 * time.Hour)
	for _, p := range []string{f.oldDir, f.other, f.oldFile, f.target} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatalf("Chtimes %s: %v", p, err)
		}
	}
	hour := now.Add(-time.Hour)
	if err := os.Chtimes(f.fresh, hour, hour); err != nil {
		t.Fatalf("Chtimes fresh: %v", err)
	}
	return f
}

// TestCleanupSpillRemovesOnlyOldBatchDirectories checks that only old real batch-* directories are removed, and that
// fresh directories, other names, files, and symbolic links survive.
func TestCleanupSpillRemovesOnlyOldBatchDirectories(t *testing.T) {
	t.Parallel()

	f := newSpillFixture(t)
	removed, err := CleanupSpill(f.root, 24*time.Hour, f.now)
	if err != nil {
		t.Fatalf("CleanupSpill() error = %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	mustExist := []string{f.fresh, f.other, f.oldFile, f.link, f.target}
	for _, p := range mustExist {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	if _, err := os.Lstat(f.oldDir); !os.IsNotExist(err) {
		t.Errorf("old batch directory still exists: %v", err)
	}
}

// TestCleanupSpillRefusesBadRoots checks that an empty, relative, or non-"spill" root is refused with an error, and
// that nothing under it is removed.
func TestCleanupSpillRefusesBadRoots(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		root func(t *testing.T) string
	}{
		{name: "empty root", root: func(*testing.T) string { return "" }},
		{name: "relative root", root: func(*testing.T) string { return filepath.Join("relative", "spill") }},
		{name: "symbolic link root", root: func(t *testing.T) string {
			base := t.TempDir()
			target := filepath.Join(base, "cache")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			link := filepath.Join(base, "spill")
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("Symlink: %v", err)
			}
			return link
		}},
		{name: "file root", root: func(t *testing.T) string {
			root := filepath.Join(t.TempDir(), "spill")
			if err := os.WriteFile(root, []byte("x"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			return root
		}},
		{name: "base name not spill", root: func(t *testing.T) string {
			dir := filepath.Join(t.TempDir(), "cache")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			old := time.Now().Add(-48 * time.Hour)
			batch := filepath.Join(dir, "batch-20200101T000000-cccccc")
			if err := os.Mkdir(batch, 0o700); err != nil {
				t.Fatalf("Mkdir batch: %v", err)
			}
			if err := os.Chtimes(batch, old, old); err != nil {
				t.Fatalf("Chtimes: %v", err)
			}
			return dir
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := tt.root(t)
			removed, err := CleanupSpill(root, 24*time.Hour, time.Now())
			if err == nil {
				t.Fatalf("CleanupSpill(%q) error = nil, want refusal", root)
			}
			if removed != 0 {
				t.Errorf("removed = %d, want 0 on refusal", removed)
			}
		})
	}
}

// TestCleanupSpillSymlinkRootSurvives checks that a spill root that is a symbolic link is refused, so the old batch
// directory that the link points to survives the cleanup.
func TestCleanupSpillSymlinkRootSurvives(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	target := filepath.Join(base, "cache")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("Mkdir target: %v", err)
	}
	oldBatch := filepath.Join(target, "batch-20200101T000000-dddddd")
	makeBatchDir(t, oldBatch, 0, 48*time.Hour)
	link := filepath.Join(base, "spill")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	removed, err := CleanupSpill(link, 24*time.Hour, time.Now())
	if err == nil {
		t.Fatal("CleanupSpill(symlink root) error = nil, want refusal")
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0 on refusal", removed)
	}
	if _, err := os.Lstat(oldBatch); err != nil {
		t.Errorf("old batch directory behind the symlink root was removed: %v", err)
	}
}

// TestCleanupSpillMissingRootIsNoop checks that a spill root that does not exist yet removes nothing and is not an
// error.
func TestCleanupSpillMissingRootIsNoop(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "spill")
	removed, err := CleanupSpill(root, 24*time.Hour, time.Now())
	if err != nil || removed != 0 {
		t.Errorf("CleanupSpill(missing) = %d, %v; want 0, nil", removed, err)
	}
}

// TestSlugFor checks the spill file name slug rules.
func TestSlugFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		url  string
		want string
	}{
		{name: "root path", url: "https://example.com/", want: "example-com"},
		{name: "mixed case and query", url: "https://Example.COM/Some_Page/x?q=1", want: "example-com-some-page-x"},
		{name: "long path capped at 40", url: "https://ex.test/" + strings.Repeat("a", 60), want: "ex-test-" + strings.Repeat("a", 32)},
		{name: "non ascii host", url: "https://例子.test/", want: "test"},
		{name: "empty slug falls back", url: "://", want: "page"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := slugFor(tt.url)
			if got != tt.want {
				t.Errorf("slugFor(%q) = %q, want %q", tt.url, got, tt.want)
			}
			if len(got) > spillSlugMaxChars || got == "" {
				t.Errorf("slugFor(%q) = %q, want 1 to %d characters", tt.url, got, spillSlugMaxChars)
			}
		})
	}
}

// makeBatchDir creates the directory dir holding one regular file of size bytes, and sets the modification time of dir to
// age before now. A size of zero creates an empty directory.
func makeBatchDir(t *testing.T, dir string, size int64, age time.Duration) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("Mkdir(%s): %v", dir, err)
	}
	if size > 0 {
		f, err := os.Create(filepath.Join(dir, "page.md")) //nolint:gosec // G304: the path is a file inside a directory that this test created.
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := f.Truncate(size); err != nil {
			_ = f.Close()
			t.Fatalf("Truncate(%d): %v", size, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	past := time.Now().Add(-age)
	if err := os.Chtimes(dir, past, past); err != nil {
		t.Fatalf("Chtimes(%s): %v", dir, err)
	}
}

// TestEnforceSpillCapRemovesOldestFirst checks that the oldest batch directories are removed while the total is above the
// cap, and that the newest one survives when it fits.
func TestEnforceSpillCapRemovesOldestFirst(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		maxBytes    int64
		wantRemoved int
		wantGone    []string
		wantKept    []string
	}{
		{
			name:        "two oldest removed to fit the cap",
			maxBytes:    150,
			wantRemoved: 2,
			wantGone:    []string{"batch-a", "batch-b"},
			wantKept:    []string{"batch-c"},
		},
		{
			name:        "total under the cap removes nothing",
			maxBytes:    1000,
			wantRemoved: 0,
			wantKept:    []string{"batch-a", "batch-b", "batch-c"},
		},
		{
			name:        "total exactly at the cap removes nothing",
			maxBytes:    300,
			wantRemoved: 0,
			wantKept:    []string{"batch-a", "batch-b", "batch-c"},
		},
		{
			name:        "zero cap removes every batch directory",
			maxBytes:    0,
			wantRemoved: 3,
			wantGone:    []string{"batch-a", "batch-b", "batch-c"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := filepath.Join(t.TempDir(), "spill")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatalf("Mkdir root: %v", err)
			}
			makeBatchDir(t, filepath.Join(root, "batch-a"), 100, 3*time.Hour)
			makeBatchDir(t, filepath.Join(root, "batch-b"), 100, 2*time.Hour)
			makeBatchDir(t, filepath.Join(root, "batch-c"), 100, time.Hour)

			removed, err := EnforceSpillCap(root, tt.maxBytes)
			if err != nil {
				t.Fatalf("EnforceSpillCap() error = %v", err)
			}
			if removed != tt.wantRemoved {
				t.Errorf("removed = %d, want %d", removed, tt.wantRemoved)
			}
			for _, name := range tt.wantGone {
				if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s survived; want it removed: %v", name, err)
				}
			}
			for _, name := range tt.wantKept {
				if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
					t.Errorf("%s was removed; want it kept: %v", name, err)
				}
			}
		})
	}
}

// TestEnforceSpillCapLeavesSymlinksAndFiles checks that symbolic links, files and other names under the root are neither
// counted nor removed, and that a symbolic link never adds its target's size.
func TestEnforceSpillCapLeavesSymlinksAndFiles(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	root := filepath.Join(base, "spill")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("Mkdir root: %v", err)
	}
	target := filepath.Join(base, "outside")
	makeBatchDir(t, target, 1000, 48*time.Hour)
	link := filepath.Join(root, "batch-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	file := filepath.Join(root, "batch-file")
	if err := os.WriteFile(file, make([]byte, 1000), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	realDir := filepath.Join(root, "batch-real")
	makeBatchDir(t, realDir, 100, 48*time.Hour)

	removed, err := EnforceSpillCap(root, 150)
	if err != nil {
		t.Fatalf("EnforceSpillCap() error = %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0: only the 100-byte real directory counts and it fits the cap", removed)
	}
	for _, p := range []string{target, link, file, realDir} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
}

// TestEnforceSpillCapMissingRootIsNoop checks that a spill root that does not exist removes nothing and is not an error.
func TestEnforceSpillCapMissingRootIsNoop(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "spill")
	removed, err := EnforceSpillCap(root, 0)
	if err != nil || removed != 0 {
		t.Errorf("EnforceSpillCap(missing) = %d, %v; want 0, nil", removed, err)
	}
}

// TestEnforceSpillCapRefusesBadRoots checks that EnforceSpillCap refuses the roots that CleanupSpill refuses, with an error
// and no removal, including a symbolic link root whose target holds batch directories.
func TestEnforceSpillCapRefusesBadRoots(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		root func(t *testing.T) string
	}{
		{name: "empty root", root: func(*testing.T) string { return "" }},
		{name: "relative root", root: func(*testing.T) string { return filepath.Join("relative", "spill") }},
		{name: "base name not spill", root: func(t *testing.T) string {
			dir := filepath.Join(t.TempDir(), "cache")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			makeBatchDir(t, filepath.Join(dir, "batch-old"), 1000, 48*time.Hour)
			return dir
		}},
		{name: "symbolic link root", root: func(t *testing.T) string {
			base := t.TempDir()
			target := filepath.Join(base, "cache")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			makeBatchDir(t, filepath.Join(target, "batch-old"), 1000, 48*time.Hour)
			link := filepath.Join(base, "spill")
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("Symlink: %v", err)
			}
			return link
		}},
		{name: "file root", root: func(t *testing.T) string {
			root := filepath.Join(t.TempDir(), "spill")
			if err := os.WriteFile(root, []byte("x"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			return root
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := tt.root(t)
			removed, err := EnforceSpillCap(root, 0)
			if err == nil {
				t.Fatalf("EnforceSpillCap(%q) error = nil, want refusal", root)
			}
			if removed != 0 {
				t.Errorf("removed = %d, want 0 on refusal", removed)
			}
		})
	}
}
