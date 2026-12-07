package updatecheck

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/update"
)

func TestCacheRoundTrip(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "webtile", "scrape", "release-check.json")
	if _, found, err := ReadCache(path); err != nil || found {
		t.Fatalf("ReadCache of a missing file = (found %t, %v), want (false, nil)", found, err)
	}
	want := Cache{
		CheckedAt: time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC),
		Latest:    "v1.0.1",
		URL:       "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1",
	}
	if err := WriteCache(path, want); err != nil {
		t.Fatalf("WriteCache: %v", err)
	}
	got, found, err := ReadCache(path)
	if err != nil || !found {
		t.Fatalf("ReadCache = (found %t, %v), want (true, nil)", found, err)
	}
	if !got.CheckedAt.Equal(want.CheckedAt) || got.Latest != want.Latest || got.URL != want.URL {
		t.Fatalf("ReadCache = %+v, want %+v", got, want)
	}
}

func TestReadCacheStates(t *testing.T) {
	t.Parallel()

	const valid = `{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}`
	tests := []struct {
		name      string
		content   *string
		wantFound bool
		wantErr   bool
	}{
		{name: "absent file is not found", content: nil},
		{name: "valid cache is found", content: strPtr(valid), wantFound: true},
		{name: "trailing whitespace is valid", content: strPtr(valid + " \n"), wantFound: true},
		{name: "empty file is an error", content: strPtr(``), wantErr: true},
		{name: "malformed JSON is an error", content: strPtr(`not json`), wantErr: true},
		{name: "empty object is an error", content: strPtr(`{}`), wantErr: true},
		{name: "null document is an error", content: strPtr(`null`), wantErr: true},
		{name: "zero checked_at is an error", content: strPtr(`{"checked_at":"0001-01-01T00:00:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "missing latest and url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z"}`), wantErr: true},
		{name: "missing url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1"}`), wantErr: true},
		{name: "missing latest is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "non-release latest dev is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"dev","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "prerelease latest is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1-rc.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "javascript url with newline is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"javascript:alert(1)\nINJECTED"}`), wantErr: true},
		{name: "http url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"http://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "http evil host is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"http://evil.example/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "https evil host is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://evil.example/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "github host with port is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com:8443/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "github url with userinfo is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://user@github.com/webtile-oss/scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "different github repo is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/evil/webtile-scrape/releases/tag/v1.0.1"}`), wantErr: true},
		{name: "empty tag in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/"}`), wantErr: true},
		{name: "path traversal in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/../../evil/repo"}`), wantErr: true},
		{name: "extra path segment in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1/extra"}`), wantErr: true},
		{name: "query string in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1?q=1"}`), wantErr: true},
		{name: "bare question mark in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1?"}`), wantErr: true},
		{name: "fragment in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1#frag"}`), wantErr: true},
		{name: "bare hash in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1#"}`), wantErr: true},
		{name: "newline injected into github url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1\nINJECTED"}`), wantErr: true},
		{name: "percent-encoded newline in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1%0aINJECTED"}`), wantErr: true},
		{name: "trailing space in url is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1 "}`), wantErr: true},
		{name: "unknown field is an error", content: strPtr(`{"checked_at":"2026-12-06T09:30:00Z","latest":"v1.0.1","url":"https://github.com/webtile-oss/scrape/releases/tag/v1.0.1","extra":1}`), wantErr: true},
		{name: "trailing garbage is an error", content: strPtr(valid + ` trailing`), wantErr: true},
		{name: "second JSON object is an error", content: strPtr(valid + valid), wantErr: true},
		{name: "trailing null is an error", content: strPtr(valid + ` null`), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "release-check.json")
			if tt.content != nil {
				if err := os.WriteFile(path, []byte(*tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, found, err := ReadCache(path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReadCache error = %v, wantErr %t", err, tt.wantErr)
			}
			if found != tt.wantFound {
				t.Fatalf("ReadCache found = %t, want %t", found, tt.wantFound)
			}
			if !tt.wantFound && (!got.CheckedAt.IsZero() || got.Latest != "" || got.URL != "") {
				t.Fatalf("ReadCache returned non-zero cache %+v when found is false", got)
			}
		})
	}
}

func TestWriteCacheRejectsInvalid(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	validURL := "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"
	tests := []struct {
		name  string
		cache Cache
	}{
		{name: "zero checked_at", cache: Cache{Latest: "v1.0.1", URL: validURL}},
		{name: "empty latest", cache: Cache{CheckedAt: now, URL: validURL}},
		{name: "non-release latest", cache: Cache{CheckedAt: now, Latest: "nightly", URL: validURL}},
		{name: "empty url", cache: Cache{CheckedAt: now, Latest: "v1.0.1"}},
		{name: "evil url", cache: Cache{CheckedAt: now, Latest: "v1.0.1", URL: "https://evil.example/webtile-oss/scrape/releases/tag/v1.0.1"}},
		{name: "newline in url", cache: Cache{CheckedAt: now, Latest: "v1.0.1", URL: validURL + "\nINJECTED"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "webtile", "scrape", "release-check.json")
			if err := WriteCache(path, tt.cache); err == nil {
				t.Fatalf("WriteCache(%+v) returned nil, want an error", tt.cache)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("WriteCache created %s on invalid input", path)
			}
		})
	}
}

func TestReadCacheEmptyPathHasNoFile(t *testing.T) {
	t.Parallel()

	if _, found, err := ReadCache(""); err != nil || found {
		t.Fatalf("ReadCache(\"\") = (found %t, %v), want (false, nil)", found, err)
	}
}

func TestRecordStoresReleaseInUTC(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "release-check.json")
	rel := &update.Release{Tag: "v1.0.1", PageURL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}
	now := time.Date(2026, 12, 6, 11, 0, 0, 0, time.FixedZone("UTC+2", 2*60*60))
	if err := Record(path, rel, now); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got, found, err := ReadCache(path)
	if err != nil || !found {
		t.Fatalf("ReadCache = (found %t, %v)", found, err)
	}
	if got.CheckedAt.Location() != time.UTC || !got.CheckedAt.Equal(now) {
		t.Fatalf("CheckedAt = %v, want %v in UTC", got.CheckedAt, now)
	}
	if got.Latest != "v1.0.1" || got.URL != rel.PageURL {
		t.Fatalf("cache = %+v, want the release tag and page", got)
	}
}

func TestRecordRejectsInvalidRelease(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		rel  *update.Release
	}{
		{name: "nil release", rel: nil},
		{name: "invalid tag", rel: &update.Release{Tag: "nightly", PageURL: "https://github.com/webtile-oss/scrape/releases/tag/v1.0.1"}},
		{name: "unsafe url", rel: &update.Release{Tag: "v1.0.1", PageURL: "javascript:alert(1)"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "release-check.json")
			if err := Record(path, tt.rel, now); err == nil {
				t.Fatalf("Record(%+v) returned nil, want an error", tt.rel)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("Record created %s on invalid release", path)
			}
		})
	}
}
