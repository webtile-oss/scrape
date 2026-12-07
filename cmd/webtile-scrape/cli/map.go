package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
)

// Default and bounds of the map command flags.
const (
	mapDefaultLimit     = 100
	mapMinLimit         = 1
	mapMaxLimit         = 1000
	mapDefaultTimeoutMs = 15000
	mapMinTimeoutMs     = 1000
	mapMaxTimeoutMs     = 60000
)

// runMap implements "webtile-scrape map <url> [flags]" and returns the process exit code.
//
// Settings resolve as flags over WEBTILE_SCRAPE_* environment variables over built-in defaults.
func runMap(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webtile-scrape map", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage:")
		_, _ = fmt.Fprintln(stderr, "  webtile-scrape map <url> [flags]")
		_, _ = fmt.Fprintln(stderr)
		_, _ = fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}
	search := fs.String("search", "", "keep only URLs that contain this text, compared case-insensitively")
	includeSubdomains := fs.Bool("include-subdomains", false, "also keep URLs on other hosts of the same registrable domain")
	limit := fs.Int("limit", mapDefaultLimit, "maximum number of URLs, 1 to 1000")
	timeoutMs := fs.Int("timeout-ms", mapDefaultTimeoutMs, "whole discovery timeout in milliseconds, 1000 to 60000")
	asJSON := fs.Bool("json", false, "print one JSON object instead of one URL per line")
	shared := bindGlobalFlags(fs)

	positional, err := parseArgs(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}
	if len(positional) != 1 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: map requires exactly one URL")
		return exitUsage
	}
	rawURL := positional[0]
	if *limit < mapMinLimit || *limit > mapMaxLimit {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --limit must be between %d and %d, got %d\n", mapMinLimit, mapMaxLimit, *limit)
		return exitUsage
	}
	if *timeoutMs < mapMinTimeoutMs || *timeoutMs > mapMaxTimeoutMs {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --timeout-ms must be between %d and %d, got %d\n", mapMinTimeoutMs, mapMaxTimeoutMs, *timeoutMs)
		return exitUsage
	}

	cfg, err := shared.resolve(fs, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app.ApplyRuntimeLimits(cfg)
	application, err := app.NewContext(ctx, cfg, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		var cfgErr *app.ConfigError
		if errors.As(err, &cfgErr) {
			return exitUsage
		}
		return exitFailure
	}
	defer func() { _ = application.Close() }()

	logger.Debug("map started", "url", rawURL)
	start := time.Now()
	res, err := mapcrawl.Map(ctx, application.Fetcher(), mapcrawl.Request{
		URL:               rawURL,
		Search:            *search,
		IncludeSubdomains: *includeSubdomains,
		Limit:             *limit,
		Timeout:           time.Duration(*timeoutMs) * time.Millisecond,
	})
	if err != nil {
		return reportScrapeError(err, *asJSON, stdout, stderr)
	}
	elapsedMs := int(time.Since(start).Milliseconds())
	logger.Debug("map finished", "links", len(res.Links), "elapsedMs", elapsedMs)

	if *asJSON {
		_ = json.NewEncoder(stdout).Encode(map[string]any{
			"success":   true,
			"links":     res.Links,
			"sources":   res.Sources,
			"elapsedMs": elapsedMs,
		})
		return exitOK
	}
	for _, link := range res.Links {
		_, _ = fmt.Fprintln(stdout, link)
	}
	return exitOK
}
