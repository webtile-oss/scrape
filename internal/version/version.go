// Package version reports the webtile-scrape build identity.
//
// Version, Commit, and Date are overridden at link time with -ldflags -X.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/webtile-oss/scrape/internal/brand"
)

// Version is the release version. It stays "dev" for builds without a version tag.
var Version = "dev"

// Commit is the git commit SHA of the build. It stays "unknown" when not injected.
var Commit = "unknown"

// Date is the build timestamp. It stays "unknown" when not injected.
var Date = "unknown"

// Info returns the single-line build description printed by `webtile-scrape version`.
func Info() string {
	commit := resolveCommit(Version, Commit, vcsRevision())
	return format(Version, commit, Date, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

// resolveCommit prefers the VCS revision recorded by the Go toolchain for untagged
// development builds that did not inject a commit.
func resolveCommit(version, commit, revision string) string {
	if version == "dev" && commit == "unknown" && revision != "" {
		return revision
	}
	return commit
}

// vcsRevision returns the vcs.revision build setting, or an empty string when absent.
func vcsRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			return setting.Value
		}
	}
	return ""
}

// format renders the build description line from its parts.
func format(version, commit, date, goVersion, goos, goarch string) string {
	return fmt.Sprintf("%s %s (commit %s, built %s, %s, %s/%s)", brand.BinaryName, version, commit, date, goVersion, goos, goarch)
}
