package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tarEntry is one entry of a generated tar.gz archive.
type tarEntry struct {
	name     string
	body     []byte
	typeflag byte
	linkname string
}

// buildTarGz returns a tar.gz archive holding entries.
func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typeflag := e.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.body)), Typeflag: typeflag, Linkname: e.linkname}
		if typeflag != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", e.name, err)
		}
		if typeflag == tar.TypeReg {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("tar body %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

// buildZip returns a zip archive holding the named regular files.
func buildZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

// sha256Line returns the checksums.txt line for asset name with the digest of body.
func sha256Line(name string, body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]) + "  " + name + "\n"
}

// applyFixture installs a fake release v1.1.0 holding archive and sums for platform goos/goarch,
// and returns a client whose executable is exe with the content "old build".
func applyFixture(t *testing.T, goos, goarch, archiveFile string, archive []byte, sums string) (*Client, *Release, string) {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "webtile-scrape")
	if goos == "windows" {
		exe += ".exe"
	}
	if err := os.WriteFile(exe, []byte("old build"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
		t.Fatalf("write fake executable: %v", err)
	}
	fake := &fakeGitHub{releases: map[string]fakeRelease{"v1.1.0": {tag: "v1.1.0", assets: map[string][]byte{
		archiveFile:     archive,
		"checksums.txt": []byte(sums),
	}}}}
	c := newFakeClient(t, fake, goos, goarch, exe)
	rel, err := c.ByTag(context.Background(), "v1.1.0")
	if err != nil {
		t.Fatalf("ByTag: %v", err)
	}
	return c, rel, exe
}

// assertNoTemp fails when dir still holds a scratch file from a failed or finished apply.
func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".webtile-scrape-update-") {
			t.Fatalf("temp file %s left behind", e.Name())
		}
	}
}

func TestApplyReplacesExecutable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		goos        string
		archiveFile string
		archive     func(t *testing.T) []byte
	}{
		{
			name:        "linux tar.gz",
			goos:        "linux",
			archiveFile: "webtile-scrape_1.1.0_linux_amd64.tar.gz",
			archive: func(t *testing.T) []byte {
				return buildTarGz(t, []tarEntry{{name: "README.md", body: []byte("docs")}, {name: "webtile-scrape", body: []byte("new build")}})
			},
		},
		{
			name:        "dot slash prefixed root binary",
			goos:        "linux",
			archiveFile: "webtile-scrape_1.1.0_linux_amd64.tar.gz",
			archive: func(t *testing.T) []byte {
				return buildTarGz(t, []tarEntry{{name: "./webtile-scrape", body: []byte("new build")}})
			},
		},
		{
			name:        "windows zip with rename path",
			goos:        "windows",
			archiveFile: "webtile-scrape_1.1.0_windows_amd64.zip",
			archive: func(t *testing.T) []byte {
				return buildZip(t, map[string][]byte{"webtile-scrape.exe": []byte("new build"), "README.md": []byte("docs")})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			archive := tt.archive(t)
			c, rel, exe := applyFixture(t, tt.goos, "amd64", tt.archiveFile, archive, sha256Line(tt.archiveFile, archive))
			if err := c.Apply(context.Background(), rel); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			got, err := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
			if err != nil {
				t.Fatalf("read executable: %v", err)
			}
			if string(got) != "new build" {
				t.Fatalf("executable content = %q, want new build", got)
			}
			if tt.goos != "windows" {
				info, err := os.Stat(exe)
				if err != nil {
					t.Fatalf("stat executable: %v", err)
				}
				if info.Mode().Perm() != 0o755 {
					t.Fatalf("mode = %v, want 0755", info.Mode().Perm())
				}
			}
			if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
				t.Fatalf("stat .old = %v, want it removed", err)
			}
			assertNoTemp(t, filepath.Dir(exe))
		})
	}
}

func TestApplyFailuresLeaveExecutableUnchanged(t *testing.T) {
	t.Parallel()

	validTarGz := buildTarGz(t, []tarEntry{{name: "webtile-scrape", body: []byte("new build")}})
	tests := []struct {
		name    string
		archive []byte
		sums    string
		wantErr string
	}{
		{
			name:    "checksum mismatch",
			archive: validTarGz,
			sums:    sha256Line("webtile-scrape_1.1.0_linux_amd64.tar.gz", []byte("other bytes")),
			wantErr: "checksum mismatch",
		},
		{
			name:    "missing checksum line",
			archive: validTarGz,
			sums:    sha256Line("webtile-scrape_1.1.0_linux_arm64.tar.gz", validTarGz),
			wantErr: "has no line for webtile-scrape_1.1.0_linux_amd64.tar.gz",
		},
		{
			name:    "archive without binary entry",
			archive: buildTarGz(t, []tarEntry{{name: "README.md", body: []byte("docs")}}),
			wantErr: "has no webtile-scrape entry",
		},
		{
			name:    "binary in a subdirectory is not the binary",
			archive: buildTarGz(t, []tarEntry{{name: "webtile-scrape_1.1.0/webtile-scrape", body: []byte("new build")}}),
			wantErr: "has no webtile-scrape entry",
		},
		{
			name:    "path traversal entry",
			archive: buildTarGz(t, []tarEntry{{name: "../webtile-scrape", body: []byte("evil")}}),
			wantErr: "escapes the archive root",
		},
		{
			name:    "absolute path entry",
			archive: buildTarGz(t, []tarEntry{{name: "/tmp/webtile-scrape", body: []byte("evil")}}),
			wantErr: "absolute path",
		},
		{
			name:    "symlink named webtile-scrape",
			archive: buildTarGz(t, []tarEntry{{name: "webtile-scrape", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}}),
			wantErr: "is a link",
		},
		{
			name:    "hard link entry",
			archive: buildTarGz(t, []tarEntry{{name: "README.md", typeflag: tar.TypeLink, linkname: "webtile-scrape"}}),
			wantErr: "is a link",
		},
		{
			name: "duplicate binary entries",
			archive: buildTarGz(t, []tarEntry{
				{name: "webtile-scrape", body: []byte("one")},
				{name: "./webtile-scrape", body: []byte("two")},
			}),
			wantErr: "more than once",
		},
	}
	const archiveFile = "webtile-scrape_1.1.0_linux_amd64.tar.gz"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sums := tt.sums
			if sums == "" {
				sums = sha256Line(archiveFile, tt.archive)
			}
			c, rel, exe := applyFixture(t, "linux", "amd64", archiveFile, tt.archive, sums)
			err := c.Apply(context.Background(), rel)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Apply error = %v, want it to contain %q", err, tt.wantErr)
			}
			got, readErr := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
			if readErr != nil {
				t.Fatalf("read executable: %v", readErr)
			}
			if string(got) != "old build" {
				t.Fatalf("executable content = %q, want the original", got)
			}
			assertNoTemp(t, filepath.Dir(exe))
		})
	}
}

func TestApplySizeLimits(t *testing.T) {
	t.Parallel()

	archive := buildTarGz(t, []tarEntry{{name: "webtile-scrape", body: bytes.Repeat([]byte("x"), 4096)}})
	const archiveFile = "webtile-scrape_1.1.0_linux_amd64.tar.gz"
	tests := []struct {
		name    string
		limits  sizeLimits
		wantErr string
	}{
		{name: "archive over limit", limits: sizeLimits{checksums: 1 << 20, archive: 16, binary: 1 << 20}, wantErr: "exceeds 16 bytes"},
		{name: "binary over limit", limits: sizeLimits{checksums: 1 << 20, archive: 1 << 20, binary: 64}, wantErr: "limit is 64"},
		{name: "checksums over limit", limits: sizeLimits{checksums: 8, archive: 1 << 20, binary: 1 << 20}, wantErr: "exceeds 8 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, rel, exe := applyFixture(t, "linux", "amd64", archiveFile, archive, sha256Line(archiveFile, archive))
			err := c.apply(context.Background(), rel, tt.limits)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("apply error = %v, want it to contain %q", err, tt.wantErr)
			}
			got, readErr := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
			if readErr != nil {
				t.Fatalf("read executable: %v", readErr)
			}
			if string(got) != "old build" {
				t.Fatalf("executable content = %q, want the original", got)
			}
			assertNoTemp(t, filepath.Dir(exe))
		})
	}
}

func TestApplyZipRejectsUnsafeEntries(t *testing.T) {
	t.Parallel()

	// A zip entry that is a symlink carries the link mode in its external attributes.
	var linkArchive bytes.Buffer
	zw := zip.NewWriter(&linkArchive)
	hdr := &zip.FileHeader{Name: "webtile-scrape.exe", Method: zip.Store}
	hdr.SetMode(os.ModeSymlink | 0o777)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatalf("create symlink header: %v", err)
	}
	if _, err := w.Write([]byte("C:\\evil.exe")); err != nil {
		t.Fatalf("write symlink body: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}

	tests := []struct {
		name    string
		archive []byte
		wantErr string
	}{
		{name: "zip symlink entry", archive: linkArchive.Bytes(), wantErr: "is a link"},
		{name: "zip traversal entry", archive: buildZip(t, map[string][]byte{"../webtile-scrape.exe": []byte("evil")}), wantErr: "escapes the archive root"},
		{name: "zip without binary", archive: buildZip(t, map[string][]byte{"README.md": []byte("docs")}), wantErr: "has no webtile-scrape.exe entry"},
		{name: "zip binary in a subdirectory", archive: buildZip(t, map[string][]byte{"bin/webtile-scrape.exe": []byte("evil")}), wantErr: "has no webtile-scrape.exe entry"},
	}
	const archiveFile = "webtile-scrape_1.1.0_windows_amd64.zip"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, rel, exe := applyFixture(t, "windows", "amd64", archiveFile, tt.archive, sha256Line(archiveFile, tt.archive))
			err := c.Apply(context.Background(), rel)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Apply error = %v, want it to contain %q", err, tt.wantErr)
			}
			got, readErr := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
			if readErr != nil {
				t.Fatalf("read executable: %v", readErr)
			}
			if string(got) != "old build" {
				t.Fatalf("executable content = %q, want the original", got)
			}
			assertNoTemp(t, filepath.Dir(exe))
		})
	}
}

// TestChecksumFor checks how checksums.txt lines are matched to the archive name.
func TestChecksumFor(t *testing.T) {
	t.Parallel()

	const name = "webtile-scrape_1.1.0_linux_amd64.tar.gz"
	body := []byte("archive bytes")
	sum := sha256.Sum256(body)
	digest := sum[:]
	hexDigest := hex.EncodeToString(digest)
	tests := []struct {
		name    string
		sums    string
		want    []byte
		wantErr string
	}{
		{name: "single line", sums: sha256Line(name, body), want: digest},
		{name: "binary mode star line", sums: hexDigest + " *" + name + "\n", want: digest},
		{name: "duplicate lines for the same name", sums: sha256Line(name, body) + sha256Line(name, body), wantErr: "more than once"},
		{name: "sig line only", sums: sha256Line(name+".sig", body), wantErr: "has no line for " + name},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := checksumFor([]byte(tt.sums), name)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("checksumFor error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("checksumFor: %v", err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Fatalf("checksumFor = %x, want %x", got, tt.want)
			}
		})
	}
}

// TestApplyArchiveLayoutMatchesGoreleaser installs from an archive laid out like the goreleaser output: the
// binary at the archive root beside LICENSE, README.md, THIRD_PARTY_NOTICES.md and licenses/. Only the binary may be
// installed.
func TestApplyArchiveLayoutMatchesGoreleaser(t *testing.T) {
	t.Parallel()

	const archiveFile = "webtile-scrape_1.1.0_linux_amd64.tar.gz"
	archive := buildTarGz(t, []tarEntry{
		{name: "LICENSE", body: []byte("MIT")},
		{name: "README.md", body: []byte("docs")},
		{name: "THIRD_PARTY_NOTICES.md", body: []byte("notices")},
		{name: "licenses/", typeflag: tar.TypeDir},
		{name: "licenses/wireguard-go/LICENSE", body: []byte("wireguard")},
		{name: "licenses/gvisor.dev/gvisor/LICENSE", body: []byte("gvisor")},
		{name: "webtile-scrape", body: []byte("new build")},
	})
	c, rel, exe := applyFixture(t, "linux", "amd64", archiveFile, archive, sha256Line(archiveFile, archive))
	if err := c.Apply(context.Background(), rel); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, err := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
	if err != nil {
		t.Fatalf("read executable: %v", err)
	}
	if string(got) != "new build" {
		t.Fatalf("executable content = %q, want new build", got)
	}
	entries, err := os.ReadDir(filepath.Dir(exe))
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(exe) {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("install directory holds %v, want only %s", names, filepath.Base(exe))
	}
}

// TestApplyDeadlines checks that Apply's download may outlive the API deadline and that API calls honor theirs.
func TestApplyDeadlines(t *testing.T) {
	t.Parallel()

	const archiveFile = "webtile-scrape_1.1.0_linux_amd64.tar.gz"
	archive := buildTarGz(t, []tarEntry{{name: "webtile-scrape", body: []byte("new build")}})
	fake := &fakeGitHub{releases: map[string]fakeRelease{"v1.1.0": {tag: "v1.1.0", assets: map[string][]byte{
		archiveFile:     archive,
		"checksums.txt": []byte(sha256Line(archiveFile, archive)),
	}}}}

	t.Run("download slower than the API deadline completes", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/"+archiveFile) {
				time.Sleep(300 * time.Millisecond)
			}
			fake.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		exe := filepath.Join(t.TempDir(), "webtile-scrape")
		if err := os.WriteFile(exe, []byte("old build"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
			t.Fatalf("write fake executable: %v", err)
		}
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64", ExePath: exe,
			allowHTTP: true, apiTimeout: 100 * time.Millisecond, downloadTimeout: 10 * time.Second}
		rel, err := c.ByTag(context.Background(), "v1.1.0")
		if err != nil {
			t.Fatalf("ByTag: %v", err)
		}
		if err := c.Apply(context.Background(), rel); err != nil {
			t.Fatalf("Apply cut a download slower than the API deadline: %v", err)
		}
	})

	t.Run("download slower than downloadTimeout fails and leaves the executable unchanged", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/"+archiveFile) {
				time.Sleep(500 * time.Millisecond)
			}
			fake.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		exe := filepath.Join(t.TempDir(), "webtile-scrape")
		if err := os.WriteFile(exe, []byte("old build"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
			t.Fatalf("write fake executable: %v", err)
		}
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64", ExePath: exe,
			allowHTTP: true, downloadTimeout: 100 * time.Millisecond}
		rel, err := c.ByTag(context.Background(), "v1.1.0")
		if err != nil {
			t.Fatalf("ByTag: %v", err)
		}
		if err := c.Apply(context.Background(), rel); err == nil {
			t.Fatal("Apply succeeded past its download deadline, want an error")
		}
		got, readErr := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
		if readErr != nil {
			t.Fatalf("read executable: %v", readErr)
		}
		if string(got) != "old build" {
			t.Fatalf("executable content = %q, want the original", got)
		}
		assertNoTemp(t, filepath.Dir(exe))
	})

	t.Run("API call slower than its deadline fails", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
			fake.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64",
			allowHTTP: true, apiTimeout: 100 * time.Millisecond}
		if _, err := c.ByTag(context.Background(), "v1.1.0"); err == nil {
			t.Fatal("ByTag succeeded past its API deadline, want an error")
		}
	})
}
