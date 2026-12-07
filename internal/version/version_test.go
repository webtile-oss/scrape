package version

import (
	"runtime"
	"strings"
	"testing"
)

func TestResolveCommit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		version  string
		commit   string
		revision string
		want     string
	}{
		{name: "dev build uses vcs revision", version: "dev", commit: "unknown", revision: "abc123", want: "abc123"},
		{name: "dev build without vcs revision stays unknown", version: "dev", commit: "unknown", revision: "", want: "unknown"},
		{name: "injected commit wins over vcs revision", version: "dev", commit: "def456", revision: "abc123", want: "def456"},
		{name: "tagged build ignores vcs revision", version: "v1.2.3", commit: "unknown", revision: "abc123", want: "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveCommit(tt.version, tt.commit, tt.revision); got != tt.want {
				t.Fatalf("resolveCommit(%q, %q, %q) = %q, want %q", tt.version, tt.commit, tt.revision, got, tt.want)
			}
		})
	}
}

func TestFormat(t *testing.T) {
	t.Parallel()

	got := format("v1.2.3", "abc123", "2026-01-02T03:04:05Z", "go1.25.0", "linux", "amd64")
	want := "webtile-scrape v1.2.3 (commit abc123, built 2026-01-02T03:04:05Z, go1.25.0, linux/amd64)"
	if got != want {
		t.Fatalf("format() = %q, want %q", got, want)
	}
}

func TestInfo(t *testing.T) {
	t.Parallel()

	got := Info()
	if strings.Contains(got, "\n") {
		t.Fatalf("Info() must be a single line, got %q", got)
	}
	commit := resolveCommit(Version, Commit, vcsRevision())
	wantSuffix := " (commit " + commit + ", built " + Date + ", " + runtime.Version() + ", " + runtime.GOOS + "/" + runtime.GOARCH + ")"
	if !strings.HasPrefix(got, "webtile-scrape "+Version) || !strings.Contains(got, wantSuffix) {
		t.Fatalf("Info() = %q, want prefix %q and suffix %q", got, "webtile-scrape "+Version, wantSuffix)
	}
}
