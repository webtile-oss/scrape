package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/update"
	"github.com/webtile-oss/scrape/internal/updatecheck"
)

// pinnedLatestTimeout bounds the auxiliary Latest call that refreshes the release check cache after a pinned install.
// It is a variable so that a test can shorten it.
var pinnedLatestTimeout = updatecheck.CheckTimeout

// runUpdate implements "webtile-scrape update [--check] [--version vX.Y.Z]" for a build reporting version
// current, and returns the process exit code. client supplies the GitHub API and the executable.
//
// Nothing is checked or installed in the background; every run is one explicit invocation. A run that reads a valid
// latest release records it in the release check cache, whether or not it installed anything.
func runUpdate(args []string, current string, stdout, stderr io.Writer, client *update.Client) int {
	fs := flag.NewFlagSet("webtile-scrape update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage:")
		_, _ = fmt.Fprintln(stderr, "  webtile-scrape update [--check] [--version vX.Y.Z]")
		_, _ = fmt.Fprintln(stderr)
		_, _ = fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}
	check := fs.Bool("check", false, "report whether a newer release exists without installing it")
	pinned := fs.String("version", "", "install exactly this release tag, for example v1.2.3 (also allows a rollback)")

	positional, err := parseArgs(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}
	if len(positional) != 0 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: update takes no positional arguments")
		return exitUsage
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["version"] && (!strings.HasPrefix(*pinned, "v") || !updatecheck.IsReleaseVersion(*pinned)) {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --version must have the form vX.Y.Z, got %q\n", *pinned)
		return exitUsage
	}
	if explicit["version"] && *check {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: --check cannot be combined with --version")
		return exitUsage
	}

	manager, hint, err := client.InstallOwner()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitFailure
	}
	if manager != "" {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape was installed by %s; run: %s\n", manager, hint)
		return exitFailure
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if explicit["version"] {
		rel, err := client.ByTag(ctx, *pinned)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
			return exitFailure
		}
		code := installRelease(ctx, client, rel, current, stdout, stderr)
		if code == exitOK {
			latestCtx, cancel := context.WithTimeout(ctx, pinnedLatestTimeout)
			latest, err := client.Latest(latestCtx)
			cancel()
			if err == nil && updatecheck.IsReleaseVersion(latest.Tag) {
				recordRelease(latest, stderr)
			}
		}
		return code
	}

	// Comparing current with itself succeeds only when current is a release version.
	if _, isRelease := update.CompareVersions(current, current); !isRelease {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: build %s is not a release; choose a release with: webtile-scrape update --version vX.Y.Z\n", current)
		return exitUsage
	}
	latest, err := client.Latest(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitFailure
	}
	cmp, ok := update.CompareVersions(current, latest.Tag)
	if !ok {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: latest release tag %q is not a vMAJOR.MINOR.PATCH version\n", latest.Tag)
		return exitFailure
	}
	recordRelease(latest, stderr)
	if cmp >= 0 {
		_, _ = fmt.Fprintf(stdout, "webtile-scrape %s is up to date\n", current)
		return exitOK
	}
	if *check {
		_, _ = fmt.Fprintf(stdout, "update available: %s -> %s\n", current, latest.Tag)
		return exitOK
	}
	return installRelease(ctx, client, latest, current, stdout, stderr)
}

// recordRelease stores rel as the latest release in the release check cache. It does nothing when the user directories are
// unknown. A failed write is one line on stderr, and the update result does not depend on it.
func recordRelease(rel *update.Release, stderr io.Writer) {
	paths, err := releaseCheckPaths()
	if err != nil || paths.Cache == "" {
		return
	}
	if err := updatecheck.Record(paths.Cache, rel, time.Now()); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: update check cache not written: %v\n", err)
	}
}

// installRelease replaces the running executable with rel and reports the result on stdout.
func installRelease(ctx context.Context, client *update.Client, rel *update.Release, current string, stdout, stderr io.Writer) int {
	if err := client.Apply(ctx, rel); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: update failed: %v\n", err)
		return exitFailure
	}
	_, _ = fmt.Fprintf(stdout, "updated webtile-scrape %s -> %s\n", current, rel.Tag)
	_, _ = fmt.Fprintln(stdout, "note: restart any running webtile-scrape daemon to load the new version")
	return exitOK
}
