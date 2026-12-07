package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/webtile-oss/scrape/internal/update"
)

// archiveFor returns the linux/amd64 archive name that release tag publishes.
func archiveFor(tag string) string {
	return "webtile-scrape_" + strings.TrimPrefix(tag, "v") + "_linux_amd64.tar.gz"
}

// fakeReleases serves the GitHub release API for webtile-oss/scrape. Every release tag in tags gets
// the linux/amd64 archive whose binary body is the tag itself, so tests can see what was installed.
// latest names the release served at /releases/latest. apiHits counts API requests.
type fakeReleases struct {
	latest  string
	tags    []string
	apiHits atomic.Int32
}

// ServeHTTP implements http.Handler.
func (f *fakeReleases) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const repoPath = "/repos/webtile-oss/scrape/releases/"
	switch {
	case r.URL.Path == repoPath+"latest":
		f.apiHits.Add(1)
		f.writeRelease(w, r.Host, f.latest)
	case strings.HasPrefix(r.URL.Path, repoPath+"tags/"):
		f.apiHits.Add(1)
		f.writeRelease(w, r.Host, strings.TrimPrefix(r.URL.Path, repoPath+"tags/"))
	case strings.HasPrefix(r.URL.Path, "/download/"):
		tag, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/download/"), "/")
		if name == archiveFor(tag) && f.has(tag) {
			_, _ = w.Write(f.archive(tag))
			return
		}
		if name == "checksums.txt" && f.has(tag) {
			sum := sha256.Sum256(f.archive(tag))
			_, _ = fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), archiveFor(tag))
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// has reports whether tag is one of the served releases.
func (f *fakeReleases) has(tag string) bool {
	for _, t := range f.tags {
		if t == tag {
			return true
		}
	}
	return false
}

// archive returns the linux/amd64 archive for tag, whose binary body is the tag.
func (f *fakeReleases) archive(tag string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "webtile-scrape", Mode: 0o755, Size: int64(len(tag)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(tag))
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// writeRelease writes the release JSON for tag, or a 404 when it is not served.
func (f *fakeReleases) writeRelease(w http.ResponseWriter, host, tag string) {
	if !f.has(tag) {
		http.NotFound(w, nil)
		return
	}
	type asset struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	}
	doc := struct {
		TagName string  `json:"tag_name"`
		Assets  []asset `json:"assets"`
	}{
		TagName: tag,
		Assets: []asset{
			{Name: archiveFor(tag), URL: fmt.Sprintf("https://%s/download/%s/%s", host, tag, archiveFor(tag))},
			{Name: "checksums.txt", URL: fmt.Sprintf("https://%s/download/%s/checksums.txt", host, tag)},
		},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

// newUpdateClient starts a fake release host and returns a linux/amd64 client together with the
// executable it replaces. When exe is empty, the executable is a temp file holding "installed v1.0.0".
func newUpdateClient(t *testing.T, fake *fakeReleases, exe string) (*update.Client, string) {
	t.Helper()
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	if exe == "" {
		exe = filepath.Join(t.TempDir(), "webtile-scrape")
		if err := os.WriteFile(exe, []byte("installed v1.0.0"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
			t.Fatalf("write fake executable: %v", err)
		}
	}
	return &update.Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: "linux", GOARCH: "amd64", ExePath: exe}, exe
}

func TestRunUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		current    string
		latest     string
		tags       []string
		managedExe string
		wantCode   int
		wantOut    string
		wantErr    string
		wantBody   string
		noAPI      bool
	}{
		{
			name:     "check reports newer release without installing",
			args:     []string{"--check"},
			current:  "v1.0.0",
			latest:   "v1.1.0",
			tags:     []string{"v1.0.0", "v1.1.0"},
			wantCode: 0,
			wantOut:  "update available: v1.0.0 -> v1.1.0\n",
			wantBody: "installed v1.0.0",
		},
		{
			name:     "check reports up to date when latest is not newer",
			args:     []string{"--check"},
			current:  "v1.1.0",
			latest:   "v1.1.0",
			tags:     []string{"v1.1.0"},
			wantCode: 0,
			wantOut:  "webtile-scrape v1.1.0 is up to date\n",
		},
		{
			name:     "plain update installs newer release",
			args:     nil,
			current:  "v1.0.0",
			latest:   "v1.1.0",
			tags:     []string{"v1.0.0", "v1.1.0"},
			wantCode: 0,
			wantOut:  "updated webtile-scrape v1.0.0 -> v1.1.0\nnote: restart any running webtile-scrape daemon to load the new version\n",
			wantBody: "v1.1.0",
		},
		{
			name:     "plain update keeps current when latest is not newer",
			args:     nil,
			current:  "v1.2.0",
			latest:   "v1.1.0",
			tags:     []string{"v1.1.0", "v1.2.0"},
			wantCode: 0,
			wantOut:  "webtile-scrape v1.2.0 is up to date\n",
			wantBody: "installed v1.0.0",
		},
		{
			name:     "dev build without --version exits 2 without network",
			args:     nil,
			current:  "dev",
			latest:   "v1.1.0",
			tags:     []string{"v1.1.0"},
			wantCode: 2,
			wantErr:  "is not a release",
			wantBody: "installed v1.0.0",
			noAPI:    true,
		},
		{
			name:     "pinned version installs exactly that tag",
			args:     []string{"--version", "v1.0.0"},
			current:  "v1.1.0",
			latest:   "v1.1.0",
			tags:     []string{"v1.0.0", "v1.1.0"},
			wantCode: 0,
			wantOut:  "updated webtile-scrape v1.1.0 -> v1.0.0\nnote: restart any running webtile-scrape daemon to load the new version\n",
			wantBody: "v1.0.0",
		},
		{
			name:     "pinned version works from a dev build",
			args:     []string{"--version", "v1.0.0"},
			current:  "dev",
			latest:   "v1.1.0",
			tags:     []string{"v1.0.0", "v1.1.0"},
			wantCode: 0,
			wantOut:  "updated webtile-scrape dev -> v1.0.0\nnote: restart any running webtile-scrape daemon to load the new version\n",
			wantBody: "v1.0.0",
		},
		{
			name:     "pinned unknown tag exits 1",
			args:     []string{"--version", "v9.9.9"},
			current:  "v1.0.0",
			latest:   "v1.1.0",
			tags:     []string{"v1.0.0", "v1.1.0"},
			wantCode: 1,
			wantErr:  "404 Not Found",
			wantBody: "installed v1.0.0",
		},
		{
			name:       "managed install refuses plain update",
			args:       nil,
			current:    "v1.0.0",
			latest:     "v1.1.0",
			tags:       []string{"v1.1.0"},
			managedExe: "/usr/bin/webtile-scrape",
			wantCode:   1,
			wantErr:    "webtile-scrape was installed by system package manager; run: update it with your system package manager",
			noAPI:      true,
		},
		{
			name:       "managed install refuses --check",
			args:       []string{"--check"},
			current:    "v1.0.0",
			latest:     "v1.1.0",
			tags:       []string{"v1.1.0"},
			managedExe: "/home/me/go/bin/webtile-scrape",
			wantCode:   1,
			wantErr:    "webtile-scrape was installed by go install; run: go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest",
			noAPI:      true,
		},
		{
			name:     "unknown flag exits 2",
			args:     []string{"--bogus"},
			current:  "v1.0.0",
			wantCode: 2,
			noAPI:    true,
		},
		{
			name:     "positional argument exits 2",
			args:     []string{"v1.1.0"},
			current:  "v1.0.0",
			wantCode: 2,
			wantErr:  "update takes no positional arguments",
			noAPI:    true,
		},
		{
			name:     "version without leading v exits 2",
			args:     []string{"--version", "1.0.0"},
			current:  "v1.0.0",
			wantCode: 2,
			wantErr:  "--version must have the form vX.Y.Z",
			noAPI:    true,
		},
		{
			name:     "check combined with version exits 2",
			args:     []string{"--check", "--version", "v1.0.0"},
			current:  "v1.0.0",
			wantCode: 2,
			wantErr:  "--check cannot be combined with --version",
			noAPI:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeReleases{latest: tt.latest, tags: tt.tags}
			c, exe := newUpdateClient(t, fake, tt.managedExe)
			var stdout, stderr bytes.Buffer
			code := runUpdate(tt.args, tt.current, &stdout, &stderr, c)

			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if stdout.String() != tt.wantOut {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tt.wantOut)
			}
			if tt.wantErr != "" && !strings.Contains(stderr.String(), tt.wantErr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), tt.wantErr)
			}
			if tt.noAPI && fake.apiHits.Load() != 0 {
				t.Fatalf("API requests = %d, want 0", fake.apiHits.Load())
			}
			if tt.wantBody != "" {
				got, err := os.ReadFile(exe) //nolint:gosec // exe is a test-owned temporary path.
				if err != nil {
					t.Fatalf("read executable: %v", err)
				}
				if !strings.Contains(string(got), tt.wantBody) {
					t.Fatalf("executable content = %q, want it to contain %q", got, tt.wantBody)
				}
			}
		})
	}
}
