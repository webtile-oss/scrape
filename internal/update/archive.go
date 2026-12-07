package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// extractBinary copies the executable of the release archive in archive to dst. goos selects the
// zip format for windows and tar.gz otherwise.
//
// Every entry of the archive is checked: names must be relative and free of ".." segments, and
// link entries are rejected. Only the single regular file at the archive root whose name is the
// executable is copied, and it must not exceed maxBytes. An executable in a subdirectory is not
// the executable.
func extractBinary(archive *os.File, goos string, maxBytes int64, dst io.Writer) error {
	name := binaryName(goos)
	if goos == "windows" {
		return extractZip(archive, name, maxBytes, dst)
	}
	return extractTarGz(archive, name, maxBytes, dst)
}

// extractTarGz scans a tar.gz archive for the regular file called name and copies it to dst.
func extractTarGz(r io.Reader, name string, maxBytes int64, dst io.Writer) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		if err := checkEntryName(hdr.Name); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return fmt.Errorf("archive entry %s is a link", hdr.Name)
		}
		if !isRootBinary(hdr.Name, name) || !hdr.FileInfo().Mode().IsRegular() {
			continue
		}
		if found {
			return fmt.Errorf("archive contains %s more than once", name)
		}
		found = true
		if hdr.Size > maxBytes {
			return fmt.Errorf("archive entry %s is %d bytes, limit is %d", hdr.Name, hdr.Size, maxBytes)
		}
		if err := copyBinary(dst, tr, maxBytes); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("archive has no %s entry at the archive root", name)
	}
	return nil
}

// extractZip scans a zip archive for the regular file called name and copies it to dst.
func extractZip(f *os.File, name string, maxBytes int64, dst io.Writer) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat archive: %w", err)
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}

	found := false
	for _, zf := range zr.File {
		if err := checkEntryName(zf.Name); err != nil {
			return err
		}
		if zf.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %s is a link", zf.Name)
		}
		if !isRootBinary(zf.Name, name) || !zf.Mode().IsRegular() {
			continue
		}
		if found {
			return fmt.Errorf("archive contains %s more than once", name)
		}
		found = true
		if zf.UncompressedSize64 > uint64(maxBytes) { //nolint:gosec // maxBytes is a positive limit.
			return fmt.Errorf("archive entry %s is %d bytes, limit is %d", zf.Name, zf.UncompressedSize64, maxBytes)
		}
		if err := copyZipEntry(dst, zf, maxBytes); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("archive has no %s entry at the archive root", name)
	}
	return nil
}

// copyZipEntry opens zf and copies its content to dst with copyBinary.
func copyZipEntry(dst io.Writer, zf *zip.File, maxBytes int64) error {
	rc, err := zf.Open()
	if err != nil {
		return fmt.Errorf("open archive entry %s: %w", zf.Name, err)
	}
	copyErr := copyBinary(dst, rc, maxBytes)
	if err := rc.Close(); err != nil && copyErr == nil {
		return fmt.Errorf("close archive entry %s: %w", zf.Name, err)
	}
	return copyErr
}

// copyBinary streams src to dst and fails when src holds more than maxBytes bytes. The stream
// guard applies even when a header declares a smaller size.
func copyBinary(dst io.Writer, src io.Reader, maxBytes int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	if err != nil {
		return fmt.Errorf("extract executable: %w", err)
	}
	if n > maxBytes {
		return fmt.Errorf("executable exceeds %d bytes", maxBytes)
	}
	return nil
}

// isRootBinary reports whether the archive entry name is the executable name at the archive root.
// A leading "./" is allowed; any other directory component is not.
func isRootBinary(entry, name string) bool {
	return strings.TrimPrefix(entry, "./") == name
}

// checkEntryName rejects archive entry names that are absolute or contain a ".." segment.
func checkEntryName(name string) error {
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") || (len(name) >= 2 && name[1] == ':') {
		return fmt.Errorf("archive entry %q is an absolute path", name)
	}
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return fmt.Errorf("archive entry %q escapes the archive root", name)
		}
	}
	return nil
}
