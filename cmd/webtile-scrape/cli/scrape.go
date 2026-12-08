package cli

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// scrapeTimeoutMs is the default --timeout-ms, matching the pipeline default.
const scrapeTimeoutMs = 30000

// scrapeMaxChars is the default --max-chars, matching the pipeline default.
const scrapeMaxChars = 100000

// scrapeWaitForMax is the largest accepted --wait-for value in milliseconds.
const scrapeWaitForMax = 30000

// batchMaxURLs is the largest number of URLs that one --batch run accepts.
const batchMaxURLs = 100

// batchMaxBytes is the largest number of bytes that one --batch run reads from its input.
const batchMaxBytes = 1 << 20

// utf8BOM is the byte-order mark that some editors write at the start of a UTF-8 file.
const utf8BOM = "\uFEFF"

// scrapeMinTimeoutMs and scrapeMaxTimeoutMs bound --timeout-ms, matching the MCP tool schema.
const (
	scrapeMinTimeoutMs = 1000
	scrapeMaxTimeoutMs = 120000
)

// scrapeMinMaxChars and scrapeMaxMaxChars bound --max-chars, matching the MCP tool schema.
const (
	scrapeMinMaxChars = 500
	scrapeMaxMaxChars = 500000
)

// errBatchTooManyURLs reports a --batch input with more URLs than batchMaxURLs.
var errBatchTooManyURLs = fmt.Errorf("--batch accepts at most %d URLs", batchMaxURLs)

// errBatchTooLarge reports a --batch input longer than batchMaxBytes.
var errBatchTooLarge = errors.New("--batch input exceeds 1 MiB")

// exitPartial is the exit code of a batch run in which some URLs succeeded and some failed.
const exitPartial = 3

// screenshotDataURIPrefix starts the data URI that the pipeline returns for a screenshot.
const screenshotDataURIPrefix = "data:image/png;base64,"

// headerFlags collects repeated --header values as "Key: Value" pairs.
type headerFlags map[string]string

// String returns the empty string; flag uses it only for display.
func (h headerFlags) String() string {
	return ""
}

// Set parses one "Key: Value" header and stores it, replacing an earlier value for the same key.
func (h headerFlags) Set(value string) error {
	key, val, ok := strings.Cut(value, ":")
	key = strings.TrimSpace(key)
	if !ok || key == "" {
		return fmt.Errorf("header %q must have the form \"Key: Value\"", value)
	}
	h[key] = strings.TrimSpace(val)
	return nil
}

// scrapeOptions holds the per-URL scrape settings that the single and batch modes share.
type scrapeOptions struct {
	format             string
	render             string
	onlyMainContent    bool
	timeoutMs          int
	maxChars           int
	headers            headerFlags
	waitFor            int
	mobile             bool
	screenshotFullPage bool
}

// request returns the pipeline request for rawURL under these options.
func (o scrapeOptions) request(rawURL string) pipeline.Request {
	return pipeline.Request{
		URL:                rawURL,
		Render:             o.render,
		OnlyMainContent:    o.onlyMainContent,
		WaitFor:            o.waitFor,
		TimeoutMs:          o.timeoutMs,
		MaxChars:           o.maxChars,
		RemoveBase64Images: true,
		Mobile:             o.mobile,
		ScreenshotFullPage: o.screenshotFullPage,
		Headers:            o.headers,
		Formats:            []string{o.format},
	}
}

// runScrape implements "webtile-scrape scrape <url> [flags]" and "webtile-scrape scrape --batch <file|-> [flags]" and returns the
// process exit code. SIGINT and SIGTERM cancel the scrape.
func runScrape(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return executeScrape(ctx, args, os.Stdin, stdout, stderr)
}

// executeScrape runs the scrape command with ctx, reading batch URLs from stdin when --batch is "-".
//
// Settings resolve as flags over WEBTILE_SCRAPE_* environment variables over built-in defaults.
func executeScrape(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webtile-scrape scrape", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage:")
		_, _ = fmt.Fprintln(stderr, "  webtile-scrape scrape <url> [flags]")
		_, _ = fmt.Fprintln(stderr, "  webtile-scrape scrape --batch <file|-> [flags]")
		_, _ = fmt.Fprintln(stderr)
		_, _ = fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}
	format := fs.String("format", pipeline.FormatMarkdown, "output field: markdown, html, rawHtml, links, images, or screenshot")
	asJSON := fs.Bool("json", false, "print one JSON object instead of the bare field")
	render := fs.String("render", pipeline.RenderAuto, "render mode: auto, http, or browser")
	onlyMainContent := fs.Bool("only-main-content", true, "keep only the main article when one is found")
	timeoutMs := fs.Int("timeout-ms", scrapeTimeoutMs, "whole-fetch timeout in milliseconds, 1000 to 120000")
	maxChars := fs.Int("max-chars", scrapeMaxChars, "truncate markdown and html to this many characters, 500 to 500000")
	headers := headerFlags{}
	fs.Var(headers, "header", `request header as "Key: Value" (repeatable)`)
	waitFor := fs.Int("wait-for", 0, "extra wait after the page settles in milliseconds, 0 to 30000; above 0 implies browser rendering")
	mobile := fs.Bool("mobile", false, "render with a mobile viewport; implies browser rendering")
	screenshotFullPage := fs.Bool("screenshot-full-page", false, "capture the whole page for --format screenshot instead of the viewport")
	batch := fs.String("batch", "", "scrape newline-delimited URLs from this file, or - for stdin (at most 100 URLs and 1 MiB)")
	outDir := fs.String("out-dir", "", "with --batch, write each URL's content and metadata to this directory")
	shared := bindGlobalFlags(fs)

	positional, err := parseArgs(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	cfg, err := shared.resolve(fs, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}

	if *waitFor < 0 || *waitFor > scrapeWaitForMax {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --wait-for must be between 0 and %d, got %d\n", scrapeWaitForMax, *waitFor)
		return exitUsage
	}
	if *timeoutMs < scrapeMinTimeoutMs || *timeoutMs > scrapeMaxTimeoutMs {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --timeout-ms must be between %d and %d, got %d\n", scrapeMinTimeoutMs, scrapeMaxTimeoutMs, *timeoutMs)
		return exitUsage
	}
	if *maxChars < scrapeMinMaxChars || *maxChars > scrapeMaxMaxChars {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --max-chars must be between %d and %d, got %d\n", scrapeMinMaxChars, scrapeMaxMaxChars, *maxChars)
		return exitUsage
	}
	if !validFormat(*format) {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: unsupported --format %q\n", *format)
		return exitUsage
	}
	if *screenshotFullPage && *format != pipeline.FormatScreenshot {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: --screenshot-full-page requires --format screenshot")
		return exitUsage
	}
	switch *render {
	case pipeline.RenderAuto, pipeline.RenderHTTP, pipeline.RenderBrowser:
	default:
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: unsupported --render %q\n", *render)
		return exitUsage
	}

	batchRun := explicit["batch"]
	var rawURL string
	if batchRun {
		if len(positional) > 0 {
			_, _ = fmt.Fprintln(stderr, "webtile-scrape: --batch takes no URL argument")
			return exitUsage
		}
		if *batch == "" {
			_, _ = fmt.Fprintln(stderr, "webtile-scrape: --batch requires a file path or -")
			return exitUsage
		}
	} else {
		if explicit["out-dir"] {
			_, _ = fmt.Fprintln(stderr, "webtile-scrape: --out-dir requires --batch")
			return exitUsage
		}
		if len(positional) != 1 {
			_, _ = fmt.Fprintln(stderr, "webtile-scrape: scrape requires exactly one URL")
			return exitUsage
		}
		rawURL = positional[0]
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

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

	opts := scrapeOptions{
		format:             *format,
		render:             *render,
		onlyMainContent:    *onlyMainContent,
		timeoutMs:          *timeoutMs,
		maxChars:           *maxChars,
		headers:            headers,
		waitFor:            *waitFor,
		mobile:             *mobile,
		screenshotFullPage: *screenshotFullPage,
	}
	if batchRun {
		return runBatch(ctx, application, stdin, stdout, stderr, *batch, *outDir, opts)
	}
	return runSingle(ctx, application, logger, rawURL, opts, *asJSON, stdout, stderr)
}

// scrapeJSONEnvelope is the ordered JSON output of "webtile-scrape scrape --json": success and metadata serialize
// first so callers see statusCode, httpError, thinContent, blocked, and warning before large content fields.
type scrapeJSONEnvelope struct {
	Success    bool              `json:"success"`
	Metadata   pipeline.Metadata `json:"metadata"`
	Markdown   *string           `json:"markdown,omitempty"`
	HTML       *string           `json:"html,omitempty"`
	RawHTML    *string           `json:"rawHtml,omitempty"`
	Links      *[]string         `json:"links,omitempty"`
	Images     *[]string         `json:"images,omitempty"`
	Screenshot *string           `json:"screenshot,omitempty"`
}

// singleJSONEnvelope builds the ordered JSON envelope for one format of res.
func singleJSONEnvelope(format string, res *pipeline.Result) scrapeJSONEnvelope {
	env := scrapeJSONEnvelope{Success: true, Metadata: res.Metadata}
	switch format {
	case pipeline.FormatHTML:
		v := res.HTML
		env.HTML = &v
	case pipeline.FormatRawHTML:
		v := res.RawHTML
		env.RawHTML = &v
	case pipeline.FormatLinks:
		v := res.Links
		if v == nil {
			v = []string{}
		}
		env.Links = &v
	case pipeline.FormatImages:
		v := res.Images
		if v == nil {
			v = []string{}
		}
		env.Images = &v
	case pipeline.FormatScreenshot:
		v := res.Screenshot
		env.Screenshot = &v
	default:
		v := res.Markdown
		env.Markdown = &v
	}
	return env
}

// runSingle scrapes rawURL and prints the requested field, or one JSON object with --json. A canceled ctx prints
// nothing on stdout and returns exitInterrupted.
func runSingle(ctx context.Context, application *app.App, logger *slog.Logger, rawURL string, opts scrapeOptions, asJSON bool, stdout, stderr io.Writer) int {
	logger.Debug("scrape started", "url", rawURL, "render", opts.render)
	res, err := application.Pipeline.Scrape(ctx, opts.request(rawURL))
	if ctx.Err() != nil {
		return reportInterrupted(stderr)
	}
	if err != nil {
		return reportScrapeError(err, asJSON, stdout, stderr)
	}
	logger.Debug("scrape finished", "statusCode", res.Metadata.StatusCode, "engine", res.Metadata.Engine, "elapsedMs", res.Metadata.ElapsedMs)

	if asJSON {
		_ = json.NewEncoder(stdout).Encode(singleJSONEnvelope(opts.format, res))
		return exitOK
	}
	if opts.format == pipeline.FormatScreenshot {
		data, err := screenshotBytes(res.Screenshot)
		if err != nil {
			return reportScrapeError(err, false, stdout, stderr)
		}
		_, _ = stdout.Write(data)
	} else {
		writeField(stdout, fieldValue(opts.format, res))
	}
	if res.Metadata.Warning != "" {
		_, _ = fmt.Fprintf(stderr, "warning: %s\n", res.Metadata.Warning)
	} else if res.Metadata.ThinContent {
		_, _ = fmt.Fprintf(stderr, "warning: thin content (%d characters); the result may be an error page, login wall, or interstitial\n", res.Metadata.OriginalChars)
	}
	return exitOK
}

// runBatch scrapes the URLs listed in source ("-" for stdin) and writes one NDJSON object per URL as each finishes.
// With outDir set, the content and metadata of each URL go to files in outDir instead of the content field. A URL that
// the interrupt cancelled gets no line and no file; ctx ended before the batch finished, so the run returns
// exitInterrupted after the lines of the URLs that completed. An interrupt while the input is still being read returns
// exitInterrupted before any line is written.
//
// It returns exitUsage for invalid input or an existing target file, exitOK when every URL succeeded, exitPartial when
// some did, and exitFailure when none did.
func runBatch(ctx context.Context, application *app.App, stdin io.Reader, stdout, stderr io.Writer, source, outDir string, opts scrapeOptions) int {
	urls, err := readBatchSourceContext(ctx, stdin, source)
	if ctx.Err() != nil {
		return reportInterrupted(stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	if len(urls) == 0 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: batch input has no URLs")
		return exitUsage
	}
	if outDir != "" {
		if err := prepareOutDir(outDir, len(urls), opts.format); err != nil {
			_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
			return exitUsage
		}
	}

	reqs := make([]pipeline.Request, len(urls))
	for i, rawURL := range urls {
		reqs[i] = opts.request(rawURL)
	}
	var succeeded, failed int
	enc := json.NewEncoder(stdout)
	application.Pipeline.ScrapeBatch(ctx, reqs, func(index int, res *pipeline.Result, err error) {
		if err != nil && ctx.Err() != nil {
			// The interrupt cancelled this URL before it completed, so it gets no line and no file.
			return
		}
		item, ok := batchItem(index, urls[index], res, err, opts.format, outDir)
		if ok {
			succeeded++
		} else {
			failed++
		}
		_ = enc.Encode(item)
	})
	if ctx.Err() != nil {
		return reportInterrupted(stderr)
	}

	switch {
	case failed == 0:
		return exitOK
	case succeeded == 0:
		return exitFailure
	default:
		return exitPartial
	}
}

// readBatchURLs returns the URLs of r, one per line. Blank lines and lines that start with # are skipped, and a leading
// UTF-8 byte-order mark is removed. Reading stops at the URL that makes the count exceed batchMaxURLs, and the input
// is refused when it is longer than batchMaxBytes.
func readBatchURLs(r io.Reader) ([]string, error) {
	// The reader allows one byte past the cap, so an input of exactly batchMaxBytes is told apart from a longer one.
	limited := &io.LimitedReader{R: r, N: batchMaxBytes + 1}
	var urls []string
	scanner := bufio.NewScanner(limited)
	for first := true; scanner.Scan(); first = false {
		line := scanner.Text()
		if first {
			line = strings.TrimPrefix(line, utf8BOM)
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		urls = append(urls, line)
		if len(urls) > batchMaxURLs {
			return nil, errBatchTooManyURLs
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read batch input: %w", err)
	}
	if limited.N <= 0 {
		return nil, errBatchTooLarge
	}
	return urls, nil
}

// readBatchSourceContext returns the result of readBatchSource(stdin, source), or ctx.Err() when ctx ends before the read
// finishes. A reader such as stdin can block for as long as its writer stays silent, and so can opening a named pipe that
// has no writer. Both never look at ctx, so the open and the read run in their own goroutine. When ctx ends first, that
// goroutine stays until the open or the read returns, and then it exits: its result goes to a buffered channel that nothing
// reads, so the send never blocks. The caller returns at once. A goroutine still blocked in open when the process exits ends
// with the process; it is not waited for.
func readBatchSourceContext(ctx context.Context, stdin io.Reader, source string) ([]string, error) {
	type batchRead struct {
		urls []string
		err  error
	}
	read := make(chan batchRead, 1)
	go func() {
		urls, err := readBatchSource(stdin, source)
		read <- batchRead{urls: urls, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-read:
		return res.urls, res.err
	}
}

// readBatchSource returns the URLs of the input that source names: stdin when source is "-", and otherwise the file at that
// path, which is closed when its URLs are read. An error to open the file is wrapped with "open batch file".
func readBatchSource(stdin io.Reader, source string) ([]string, error) {
	if source == "-" {
		return readBatchURLs(stdin)
	}
	file, err := os.Open(source) //nolint:gosec // G304: the batch file is the path the user passed on purpose.
	if err != nil {
		return nil, fmt.Errorf("open batch file: %w", err)
	}
	defer func() { _ = file.Close() }()
	return readBatchURLs(file)
}

// prepareOutDir creates dir and fails when a file that a batch of count URLs would write already exists.
func prepareOutDir(dir string, count int, format string) error {
	for i := range count {
		contentName, metadataName := batchFileNames(i, format)
		for _, name := range []string{contentName, metadataName} {
			path := filepath.Join(dir, name)
			if _, err := os.Lstat(path); err == nil {
				return fmt.Errorf("refusing to overwrite existing file %s", path)
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("check output file %s: %w", path, err)
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: the batch output directory mode is 0755 by specification.
		return fmt.Errorf("create output directory: %w", err)
	}
	return nil
}

// batchFileNames returns the content file name of the URL at index, NNN.<ext>, and its metadata file name, NNN.json.
func batchFileNames(index int, format string) (content, metadata string) {
	return fmt.Sprintf("%03d.%s", index, formatExtension(format)), batchMetadataName(index)
}

// batchMetadataName returns the metadata file name of the URL at index, NNN.json.
func batchMetadataName(index int) string {
	return fmt.Sprintf("%03d.json", index)
}

// formatExtension returns the file extension of the content that format writes in --out-dir mode.
func formatExtension(format string) string {
	switch format {
	case pipeline.FormatHTML, pipeline.FormatRawHTML:
		return "html"
	case pipeline.FormatLinks:
		return "links.txt"
	case pipeline.FormatImages:
		return "images.txt"
	case pipeline.FormatScreenshot:
		return "png"
	default:
		return "md"
	}
}

// batchItem returns the NDJSON object for the URL at index and whether it succeeded. With outDir set, it writes the
// content and metadata files, and a file failure turns the item into an INTERNAL_ERROR.
func batchItem(index int, rawURL string, res *pipeline.Result, err error, format, outDir string) (map[string]any, bool) {
	item := map[string]any{"index": index, "url": rawURL}
	if err != nil {
		code, message := scrapeErrorParts(err)
		item["success"] = false
		item["code"] = code
		item["error"] = message
		if outDir != "" {
			envelope := map[string]any{"success": false, "code": code, "error": message}
			if werr := writeBatchFile(outDir, index, envelope); werr != nil {
				return batchWriteFailure(item, werr), false
			}
		}
		return item, false
	}

	item["success"] = true
	item["metadata"] = res.Metadata
	if outDir == "" {
		item[format] = fieldValue(format, res)
		return item, true
	}
	content, err := batchContent(format, res)
	if err != nil {
		return batchWriteFailure(item, err), false
	}
	contentName, _ := batchFileNames(index, format)
	if err := writeNewFile(filepath.Join(outDir, contentName), content); err != nil {
		return batchWriteFailure(item, err), false
	}
	if err := writeBatchFile(outDir, index, res.Metadata); err != nil {
		return batchWriteFailure(item, err), false
	}
	item["file"] = contentName
	return item, true
}

// batchWriteFailure marks item as failed because its output could not be written.
func batchWriteFailure(item map[string]any, err error) map[string]any {
	item["success"] = false
	item["code"] = rcerr.CodeInternal
	item["error"] = err.Error()
	delete(item, "metadata")
	delete(item, "file")
	return item
}

// batchContent returns the bytes of the requested format for the content file of one URL.
func batchContent(format string, res *pipeline.Result) ([]byte, error) {
	if format == pipeline.FormatScreenshot {
		return screenshotBytes(res.Screenshot)
	}
	switch v := fieldValue(format, res).(type) {
	case []string:
		return lineBytes(v), nil
	case string:
		return []byte(v), nil
	default:
		return nil, rcerr.New(rcerr.CodeInternal, "unsupported output field "+format)
	}
}

// lineBytes returns items joined with a newline after each one.
func lineBytes(items []string) []byte {
	var b strings.Builder
	for _, item := range items {
		b.WriteString(item)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// writeBatchFile writes v as JSON to the metadata file of the URL at index in dir.
func writeBatchFile(dir string, index int, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return rcerr.Wrap(rcerr.CodeInternal, "encode metadata", err)
	}
	return writeNewFile(filepath.Join(dir, batchMetadataName(index)), append(data, '\n'))
}

// writeNewFile creates path with data. It fails when path already exists.
func writeNewFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G304: path is inside the user-chosen --out-dir and is created exclusively.
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// screenshotBytes decodes the PNG bytes of a screenshot data URI. It returns CodeInternal when no screenshot exists.
func screenshotBytes(dataURI string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(dataURI, screenshotDataURIPrefix)
	if !ok {
		return nil, rcerr.New(rcerr.CodeInternal, "no screenshot was captured")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeInternal, "decode screenshot", err)
	}
	return data, nil
}

// parseArgs parses flags and positional arguments in any order and returns the positional arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

// validFormat reports whether format is one of the single output fields the CLI prints.
func validFormat(format string) bool {
	switch format {
	case pipeline.FormatMarkdown, pipeline.FormatHTML, pipeline.FormatRawHTML, pipeline.FormatLinks, pipeline.FormatImages, pipeline.FormatScreenshot:
		return true
	default:
		return false
	}
}

// fieldValue returns the requested output field of res: a string, or a []string for links and images. The screenshot
// is its data URI.
func fieldValue(format string, res *pipeline.Result) any {
	switch format {
	case pipeline.FormatHTML:
		return res.HTML
	case pipeline.FormatRawHTML:
		return res.RawHTML
	case pipeline.FormatLinks:
		return res.Links
	case pipeline.FormatImages:
		return res.Images
	case pipeline.FormatScreenshot:
		return res.Screenshot
	default:
		return res.Markdown
	}
}

// writeField prints a string field followed by a newline, or a list field one item per line.
func writeField(stdout io.Writer, value any) {
	switch v := value.(type) {
	case []string:
		for _, item := range v {
			_, _ = fmt.Fprintln(stdout, item)
		}
	case string:
		_, _ = io.WriteString(stdout, v)
		if !strings.HasSuffix(v, "\n") {
			_, _ = io.WriteString(stdout, "\n")
		}
	}
}

// reportInterrupted writes the interrupt notice to stderr and returns exitInterrupted. Nothing is written to stdout.
func reportInterrupted(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "webtile-scrape: interrupted")
	return exitInterrupted
}

// reportScrapeError writes err as a JSON object on stdout when asJSON is set, and as "CODE: message" on stderr otherwise.
func reportScrapeError(err error, asJSON bool, stdout, stderr io.Writer) int {
	code, message := scrapeErrorParts(err)
	if asJSON {
		_ = json.NewEncoder(stdout).Encode(map[string]any{
			"success": false,
			"code":    code,
			"error":   message,
		})
		return exitFailure
	}
	_, _ = fmt.Fprintf(stderr, "%s: %s\n", code, message)
	return exitFailure
}

// scrapeErrorParts returns the rcerr code of err and its message without the code prefix.
//
// An error that carries no rcerr code is reported as FETCH_FAILED, the code for other fetch failures.
func scrapeErrorParts(err error) (rcerr.Code, string) {
	var rc *rcerr.Error
	if errors.As(err, &rc) {
		return rc.Code, strings.TrimPrefix(rc.Error(), string(rc.Code)+": ")
	}
	return rcerr.CodeFetchFailed, err.Error()
}
