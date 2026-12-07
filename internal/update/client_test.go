package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// fakeRelease is one release served by fakeGitHub. assets maps asset names to bodies.
type fakeRelease struct {
	tag        string
	prerelease bool
	draft      bool
	assets     map[string][]byte
}

// fakeGitHub serves the release API and asset downloads for the repository webtile-oss/scrape.
// latest names the release served at /releases/latest.
type fakeGitHub struct {
	latest   string
	releases map[string]fakeRelease
	// apiHits counts requests to the release API.
	apiHits atomic.Int32
}

// ServeHTTP implements http.Handler. Download URLs point back at the request host.
func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("User-Agent") != userAgent {
		http.Error(w, "missing webtile-scrape User-Agent", http.StatusBadRequest)
		return
	}
	const repoPath = "/repos/webtile-oss/scrape/releases/"
	switch {
	case r.URL.Path == repoPath+"latest":
		f.apiHits.Add(1)
		f.writeRelease(w, r.Host, f.latest)
	case strings.HasPrefix(r.URL.Path, repoPath+"tags/"):
		f.apiHits.Add(1)
		f.writeRelease(w, r.Host, strings.TrimPrefix(r.URL.Path, repoPath+"tags/"))
	case strings.HasPrefix(r.URL.Path, "/download/"):
		tag, name, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/download/"), "/")
		body, found := f.releases[tag].assets[name]
		if !ok || !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	default:
		http.NotFound(w, r)
	}
}

// fakeAsset is one asset entry in a fake release JSON document.
type fakeAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// fakeReleaseJSON is the release JSON document that fakeGitHub serves.
type fakeReleaseJSON struct {
	TagName    string      `json:"tag_name"`
	Draft      bool        `json:"draft"`
	Prerelease bool        `json:"prerelease"`
	Assets     []fakeAsset `json:"assets"`
}

// writeRelease writes the JSON of the release tagged tag, or a 404 when there is none.
func (f *fakeGitHub) writeRelease(w http.ResponseWriter, host, tag string) {
	rel, ok := f.releases[tag]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	doc := fakeReleaseJSON{TagName: tag, Draft: rel.draft, Prerelease: rel.prerelease}
	for name := range rel.assets {
		doc.Assets = append(doc.Assets, fakeAsset{Name: name, URL: fmt.Sprintf("http://%s/download/%s/%s", host, tag, name)})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

// newFakeClient starts a fakeGitHub server and returns a Client for it targeting goos and goarch.
// ExePath is set to exe when non-empty. The fake serves http asset URLs, so the client allows http.
func newFakeClient(t *testing.T, fake *fakeGitHub, goos, goarch, exe string) *Client {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, HTTP: srv.Client(), GOOS: goos, GOARCH: goarch, ExePath: exe, allowHTTP: true}
}

// TestReleaseRejectsNonHTTPSAssetURLs checks that release refuses asset URLs without https, unless the
// test hook allows http.
func TestReleaseRejectsNonHTTPSAssetURLs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		allowHTTP bool
		assetURL  string
		wantErr   bool
	}{
		{name: "https accepted", assetURL: "https://objects.example/asset", wantErr: false},
		{name: "http refused", assetURL: "http://objects.example/asset", wantErr: true},
		{name: "http accepted with the test hook", allowHTTP: true, assetURL: "http://objects.example/asset", wantErr: false},
		{name: "file refused even with the test hook", allowHTTP: true, assetURL: "file:///etc/passwd", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			raw := apiRelease{TagName: "v1.1.0", Assets: []apiAsset{
				{Name: "webtile-scrape_1.1.0_linux_amd64.tar.gz", URL: tt.assetURL},
				{Name: "checksums.txt", URL: "https://objects.example/checksums.txt"},
			}}
			c := &Client{GOOS: "linux", GOARCH: "amd64", allowHTTP: tt.allowHTTP}
			_, err := c.release(raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("release error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

// TestReleaseJSONIsLimited checks that a release document over maxReleaseBytes is refused.
func TestReleaseJSONIsLimited(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v1.1.0","name":"`+strings.Repeat("x", maxReleaseBytes+1024)+`"}`)
	}))
	t.Cleanup(srv.Close)

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), allowHTTP: true}
	if _, err := c.ByTag(context.Background(), "v1.1.0"); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("ByTag error = %v, want the release size limit to be reported", err)
	}
}

func TestLatestAndByTagSelectAssets(t *testing.T) {
	t.Parallel()

	allAssets := map[string][]byte{
		"webtile-scrape_1.1.0_linux_amd64.tar.gz":  []byte("x"),
		"webtile-scrape_1.1.0_darwin_arm64.tar.gz": []byte("x"),
		"webtile-scrape_1.1.0_windows_amd64.zip":   []byte("x"),
		"checksums.txt":                            []byte("x"),
	}
	tests := []struct {
		name        string
		goos        string
		goarch      string
		assets      map[string][]byte
		wantArchive string
		wantErr     string
	}{
		{name: "linux amd64 archive", goos: "linux", goarch: "amd64", assets: allAssets, wantArchive: "webtile-scrape_1.1.0_linux_amd64.tar.gz"},
		{name: "darwin arm64 archive", goos: "darwin", goarch: "arm64", assets: allAssets, wantArchive: "webtile-scrape_1.1.0_darwin_arm64.tar.gz"},
		{name: "windows archive is zip", goos: "windows", goarch: "amd64", assets: allAssets, wantArchive: "webtile-scrape_1.1.0_windows_amd64.zip"},
		{
			name:    "missing platform asset names the expected file",
			goos:    "linux",
			goarch:  "arm64",
			assets:  allAssets,
			wantErr: "webtile-scrape_1.1.0_linux_arm64.tar.gz",
		},
		{
			name:    "missing checksums names checksums.txt",
			goos:    "linux",
			goarch:  "amd64",
			assets:  map[string][]byte{"webtile-scrape_1.1.0_linux_amd64.tar.gz": []byte("x")},
			wantErr: "checksums.txt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeGitHub{latest: "v1.1.0", releases: map[string]fakeRelease{"v1.1.0": {tag: "v1.1.0", assets: tt.assets}}}
			c := newFakeClient(t, fake, tt.goos, tt.goarch, "")

			for _, fetch := range []struct {
				name string
				get  func(context.Context) (*Release, error)
			}{
				{name: "Latest", get: c.Latest},
				{name: "ByTag", get: func(ctx context.Context) (*Release, error) { return c.ByTag(ctx, "v1.1.0") }},
			} {
				rel, err := fetch.get(context.Background())
				if tt.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
						t.Fatalf("%s error = %v, want it to name %q", fetch.name, err, tt.wantErr)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s: %v", fetch.name, err)
				}
				if rel.Tag != "v1.1.0" {
					t.Fatalf("%s Tag = %q, want v1.1.0", fetch.name, rel.Tag)
				}
				if !strings.HasSuffix(rel.ArchiveURL, "/"+tt.wantArchive) {
					t.Fatalf("%s ArchiveURL = %q, want suffix %q", fetch.name, rel.ArchiveURL, tt.wantArchive)
				}
				if !strings.HasSuffix(rel.ChecksumsURL, "/checksums.txt") {
					t.Fatalf("%s ChecksumsURL = %q, want suffix checksums.txt", fetch.name, rel.ChecksumsURL)
				}
				if want := "https://github.com/webtile-oss/scrape/releases/tag/v1.1.0"; rel.PageURL != want {
					t.Fatalf("%s PageURL = %q, want %q", fetch.name, rel.PageURL, want)
				}
			}
		})
	}
}

func TestLatestRejectsDraftAndPrerelease(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		rel  fakeRelease
	}{
		{name: "prerelease", rel: fakeRelease{tag: "v1.2.0", prerelease: true}},
		{name: "draft", rel: fakeRelease{tag: "v1.2.0", draft: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeGitHub{latest: "v1.2.0", releases: map[string]fakeRelease{"v1.2.0": tt.rel}}
			c := newFakeClient(t, fake, "linux", "amd64", "")
			if _, err := c.Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "v1.2.0") {
				t.Fatalf("Latest error = %v, want rejection naming v1.2.0", err)
			}
		})
	}
}

func TestByTagAllowsPrereleaseAndRejectsUnknownTag(t *testing.T) {
	t.Parallel()

	assets := map[string][]byte{"webtile-scrape_1.2.0-rc1_linux_amd64.tar.gz": []byte("x"), "checksums.txt": []byte("x")}
	fake := &fakeGitHub{releases: map[string]fakeRelease{"v1.2.0-rc1": {tag: "v1.2.0-rc1", prerelease: true, assets: assets}}}
	c := newFakeClient(t, fake, "linux", "amd64", "")

	rel, err := c.ByTag(context.Background(), "v1.2.0-rc1")
	if err != nil {
		t.Fatalf("ByTag prerelease: %v", err)
	}
	if rel.Tag != "v1.2.0-rc1" {
		t.Fatalf("Tag = %q, want v1.2.0-rc1", rel.Tag)
	}
	if _, err := c.ByTag(context.Background(), "v9.9.9"); err == nil {
		t.Fatal("ByTag unknown tag succeeded, want an error")
	}
}

func TestByTagEscapesTag(t *testing.T) {
	t.Parallel()

	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := c.ByTag(context.Background(), "v1/../x"); err == nil {
		t.Fatal("ByTag succeeded for a 404 response, want an error")
	}
	want := "/repos/webtile-oss/scrape/releases/tags/" + url.PathEscape("v1/../x")
	if gotPath != want {
		t.Fatalf("request path = %q, want %q", gotPath, want)
	}
}

func TestDefaultHTTPClientBlocksPrivateAddresses(t *testing.T) {
	t.Parallel()

	hc := (&Client{}).httpClient()
	transport, ok := hc.Transport.(*http.Transport)
	if !ok || transport.DialContext == nil {
		t.Fatalf("default transport = %T, want *http.Transport with DialContext", hc.Transport)
	}
	_, err := transport.DialContext(context.Background(), "tcp", "127.0.0.1:443")
	var rerr *rcerr.Error
	if !errors.As(err, &rerr) || rerr.Code != rcerr.CodeSSRFBlocked {
		t.Fatalf("dial 127.0.0.1 error = %v, want SSRF_BLOCKED", err)
	}
}

func TestCheckRedirect(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		target  string
		via     int
		wantErr bool
	}{
		{name: "https redirect allowed", target: "https://objects.example/asset", via: 1},
		{name: "fifth redirect allowed", target: "https://objects.example/asset", via: 4},
		{name: "sixth redirect refused", target: "https://objects.example/asset", via: 5, wantErr: true},
		{name: "http redirect refused", target: "http://objects.example/asset", via: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req, err := http.NewRequest(http.MethodGet, tt.target, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			err = checkRedirect(req, make([]*http.Request, tt.via))
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkRedirect error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}
