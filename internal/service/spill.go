package service

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
)

// spillDirPrefix starts the name of every spill directory. CleanupSpill and EnforceSpillCap remove only directories with
// this prefix.
const spillDirPrefix = "batch-"

// SpillMaxBytes is the total size, in bytes, that the batch spill directories under the spill root may reach. Batch and
// the daemon's cleanup remove the oldest ones above it.
const SpillMaxBytes = 256 << 20

// SpillRoot returns the directory that batch spill directories live in: <user cache dir>/webtile/scrape/spill.
func SpillRoot() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("service: find user cache dir: %w", err)
	}
	return brand.DirPath(cache, "spill"), nil
}

// createSpillDir creates a new spill directory under root, named batch-<UTC timestamp>-<6 random hex digits>. The root
// is created when missing. The directory is created with mode 0700.
func createSpillDir(root string, now time.Time) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create spill root: %w", err)
	}
	var suffix [3]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("random spill suffix: %w", err)
	}
	dir := filepath.Join(root, spillDirPrefix+now.UTC().Format("20060102T150405")+"-"+hex.EncodeToString(suffix[:]))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("create spill directory: %w", err)
	}
	return dir, nil
}

// spillRootExists checks root for the spill cleanup functions. It refuses, with an error, a root that is empty, is not
// absolute, whose base name is not "spill", or that is not a real directory (a symbolic link is refused, never
// followed). It reports false, with no error, when root does not exist.
func spillRootExists(root string) (bool, error) {
	if root == "" {
		return false, errors.New("service: refusing spill cleanup of an empty root")
	}
	if !filepath.IsAbs(root) {
		return false, fmt.Errorf("service: refusing spill cleanup of relative root %q", root)
	}
	if filepath.Base(filepath.Clean(root)) != "spill" {
		return false, fmt.Errorf("service: refusing spill cleanup of root %q: base name is not spill", root)
	}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("service: inspect spill root: %w", err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("service: refusing spill cleanup of root %q: it is a symbolic link", root)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("service: refusing spill cleanup of root %q: it is not a directory", root)
	}
	return true, nil
}

// CleanupSpill removes the batch spill directories under root whose modification time is before now minus olderThan,
// and returns how many it removed. It looks only at the direct children of root whose names start with "batch-" and
// that are real directories: symbolic links and files are never followed or removed. A missing root removes nothing
// and is not an error.
//
// CleanupSpill refuses, with an error and no removal, a root that is empty, is not absolute, whose base name is not
// "spill", or that is a symbolic link or not a directory.
func CleanupSpill(root string, olderThan time.Duration, now time.Time) (removed int, err error) {
	exists, err := spillRootExists(root)
	if err != nil || !exists {
		return 0, err
	}

	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("service: read spill root: %w", err)
	}
	cutoff := now.Add(-olderThan)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), spillDirPrefix) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, fmt.Errorf("service: inspect spill directory: %w", err)
		}
		if !info.IsDir() || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return removed, fmt.Errorf("service: remove spill directory: %w", err)
		}
		removed++
	}
	return removed, nil
}

// EnforceSpillCap removes the oldest batch spill directories under root until the sizes of the remaining ones total at
// most maxBytes, and returns how many it removed. The age of a directory is its modification time. A directory's size is
// the sum of the sizes of the regular files under it. Like CleanupSpill, it looks only at the direct children of root
// whose names start with "batch-" and that are real directories, refuses the same bad roots, and never follows or removes
// a symbolic link. A missing root removes nothing and is not an error.
func EnforceSpillCap(root string, maxBytes int64) (removed int, err error) {
	exists, err := spillRootExists(root)
	if err != nil || !exists {
		return 0, err
	}

	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("service: read spill root: %w", err)
	}
	type spillDir struct {
		path    string
		size    int64
		modTime time.Time
	}
	var dirs []spillDir
	var total int64
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), spillDirPrefix) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("service: inspect spill directory: %w", err)
		}
		if !info.IsDir() {
			continue
		}
		size, err := dirSize(path)
		if err != nil {
			return 0, fmt.Errorf("service: size spill directory: %w", err)
		}
		dirs = append(dirs, spillDir{path: path, size: size, modTime: info.ModTime()})
		total += size
	}
	slices.SortFunc(dirs, func(a, b spillDir) int {
		return cmp.Or(a.modTime.Compare(b.modTime), strings.Compare(a.path, b.path))
	})
	for _, dir := range dirs {
		if total <= maxBytes {
			break
		}
		if err := os.RemoveAll(dir.path); err != nil {
			return removed, fmt.Errorf("service: remove spill directory: %w", err)
		}
		total -= dir.size
		removed++
	}
	return removed, nil
}

// dirSize returns the sum of the sizes of the regular files under dir. Symbolic links and other entries that are not
// regular files are neither followed nor counted.
func dirSize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}
