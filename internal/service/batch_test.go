package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// fakePipeline is a pipelineRunner that answers each URL from outcomes. A URL without an outcome succeeds with
// markdown "default". ScrapeBatch reports the outcomes in reverse input order, so the batch must restore the order.
type fakePipeline struct {
	outcomes map[string]scrapeOutcome
	counters *metrics.Counters
	gauges   metrics.Gauges
	// got holds the requests of the last ScrapeBatch call.
	got []pipeline.Request
}

func newFakePipeline(outcomes map[string]scrapeOutcome) *fakePipeline {
	return &fakePipeline{outcomes: outcomes, counters: new(metrics.Counters)}
}

// outcome returns the outcome of url.
func (f *fakePipeline) outcome(url string) scrapeOutcome {
	if o, ok := f.outcomes[url]; ok {
		return o
	}
	return scrapeOutcome{res: &pipeline.Result{Markdown: "default"}}
}

func (f *fakePipeline) Scrape(_ context.Context, req pipeline.Request) (*pipeline.Result, error) {
	o := f.outcome(req.URL)
	return o.res, o.err
}

func (f *fakePipeline) ScrapeBatch(_ context.Context, reqs []pipeline.Request, onResult func(int, *pipeline.Result, error)) {
	f.got = reqs
	for i := len(reqs) - 1; i >= 0; i-- {
		o := f.outcome(reqs[i].URL)
		onResult(i, o.res, o.err)
	}
}

func (f *fakePipeline) Gauges() metrics.Gauges {
	return f.gauges
}

func (f *fakePipeline) Counters() *metrics.Counters {
	return f.counters
}

// newTestLocal builds a Local over pipe that spills into root.
func newTestLocal(pipe pipelineRunner, root string) *Local {
	return newLocal(pipe, nil, fakeProbe{}, "test", root)
}

// fakeProbe is a browserProbe whose Available returns err.
type fakeProbe struct {
	err error
}

func (p fakeProbe) Available() error {
	return p.err
}

// requireInvalid fails the test unless err is an INVALID_REQUEST error.
func requireInvalid(t *testing.T, err error) {
	t.Helper()
	requireCode(t, err, rcerr.CodeInvalidRequest)
}

// requireCode fails the test unless err carries code.
func requireCode(t *testing.T, err error, code rcerr.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s", code)
	}
	got, ok := rcerr.CodeOf(err)
	if !ok || got != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

// validBatchRequest returns a request that passes every rule for one URL.
func validBatchRequest() BatchRequest {
	return BatchRequest{
		URLs:            []string{"https://example.test/"},
		TimeoutMs:       30000,
		MaxCharsPerPage: 12000,
	}
}

// TestBatchValidation checks every documented Batch rule with an accepted and a rejected value.
func TestBatchValidation(t *testing.T) {
	t.Parallel()

	manyURLs := func(n int) []string {
		urls := make([]string, n)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://example.test/%d", i)
		}
		return urls
	}
	tests := []struct {
		name    string
		mutate  func(*BatchRequest)
		wantErr bool
	}{
		{name: "one url", mutate: func(*BatchRequest) {}},
		{name: "no urls", mutate: func(r *BatchRequest) { r.URLs = nil }, wantErr: true},
		{name: "100 urls", mutate: func(r *BatchRequest) { r.URLs = manyURLs(100) }},
		{name: "101 urls", mutate: func(r *BatchRequest) { r.URLs = manyURLs(101) }, wantErr: true},
		{name: "markdown format", mutate: func(r *BatchRequest) { r.Formats = []string{"markdown"} }},
		{name: "links format", mutate: func(r *BatchRequest) { r.Formats = []string{"links", "rawHtml"} }},
		{name: "json format", mutate: func(r *BatchRequest) { r.Formats = []string{"json"} }, wantErr: true},
		{name: "empty format string", mutate: func(r *BatchRequest) { r.Formats = []string{""} }, wantErr: true},
		{name: "empty render", mutate: func(r *BatchRequest) { r.Render = "" }},
		{name: "http render", mutate: func(r *BatchRequest) { r.Render = "http" }},
		{name: "browser render", mutate: func(r *BatchRequest) { r.Render = "browser" }},
		{name: "unknown render", mutate: func(r *BatchRequest) { r.Render = "fast" }, wantErr: true},
		{name: "timeout zero", mutate: func(r *BatchRequest) { r.TimeoutMs = 0 }, wantErr: true},
		{name: "timeout 999", mutate: func(r *BatchRequest) { r.TimeoutMs = 999 }, wantErr: true},
		{name: "timeout 1000", mutate: func(r *BatchRequest) { r.TimeoutMs = 1000 }},
		{name: "timeout 120000", mutate: func(r *BatchRequest) { r.TimeoutMs = 120000 }},
		{name: "timeout 120001", mutate: func(r *BatchRequest) { r.TimeoutMs = 120001 }, wantErr: true},
		{name: "maxChars zero", mutate: func(r *BatchRequest) { r.MaxCharsPerPage = 0 }, wantErr: true},
		{name: "maxChars 499", mutate: func(r *BatchRequest) { r.MaxCharsPerPage = 499 }, wantErr: true},
		{name: "maxChars 500", mutate: func(r *BatchRequest) { r.MaxCharsPerPage = 500 }},
		{name: "maxChars 100000", mutate: func(r *BatchRequest) { r.MaxCharsPerPage = 100000 }},
		{name: "maxChars 100001", mutate: func(r *BatchRequest) { r.MaxCharsPerPage = 100001 }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := validBatchRequest()
			tt.mutate(&req)
			l := newTestLocal(newFakePipeline(nil), t.TempDir())
			_, err := l.Batch(context.Background(), req)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("Batch() error = %v, want nil", err)
				}
				return
			}
			requireInvalid(t, err)
		})
	}
}

// TestBatchValidationDoesNotEchoValues checks that a rejected format or render is reported by field and allowed values,
// and that the message never repeats the caller's value.
func TestBatchValidationDoesNotEchoValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*BatchRequest)
		wantMsg string
	}{
		{
			name:    "format",
			mutate:  func(r *BatchRequest) { r.Formats = []string{"SECRETVALUE"} },
			wantMsg: "formats: unsupported value (use markdown, links or rawHtml)",
		},
		{
			name:    "render",
			mutate:  func(r *BatchRequest) { r.Render = "SECRETVALUE" },
			wantMsg: "render must be auto, http or browser",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := validBatchRequest()
			tt.mutate(&req)
			l := newTestLocal(newFakePipeline(nil), t.TempDir())
			_, err := l.Batch(context.Background(), req)
			requireInvalid(t, err)
			var rc *rcerr.Error
			if !errors.As(err, &rc) {
				t.Fatalf("error %v is not an rcerr error", err)
			}
			if strings.Contains(rc.Message, "SECRETVALUE") {
				t.Fatalf("message %q echoes the caller's value", rc.Message)
			}
			if rc.Message != tt.wantMsg {
				t.Fatalf("message = %q, want %q", rc.Message, tt.wantMsg)
			}
		})
	}
}

// TestBatchSpillEnforcesCapBeforeNewDirectory checks that a spilled batch removes the oldest spill directories above the
// cap before it creates its own directory. The old directory holds a sparse file just over SpillMaxBytes, so it uses no
// disk space.
func TestBatchSpillEnforcesCapBeforeNewDirectory(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "spill")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("Mkdir root: %v", err)
	}
	oldDir := filepath.Join(root, "batch-20200101T000000-eeeeee")
	if err := os.Mkdir(oldDir, 0o700); err != nil {
		t.Fatalf("Mkdir old: %v", err)
	}
	sparse, err := os.Create(filepath.Join(oldDir, "page.md")) //nolint:gosec // G304: the path is a file inside a directory that this test created.
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := sparse.Truncate(SpillMaxBytes + 1); err != nil {
		_ = sparse.Close()
		t.Fatalf("Truncate sparse file: %v", err)
	}
	if err := sparse.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldDir, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	fake := newFakePipeline(map[string]scrapeOutcome{
		spillSuccessURL: {res: &pipeline.Result{Markdown: strings.Repeat("x", 90000)}},
	})
	l := newTestLocal(fake, root)
	req := validBatchRequest()
	req.URLs = []string{spillSuccessURL}
	req.MaxCharsPerPage = 100000
	req.SpillToFiles = true

	res, err := l.Batch(context.Background(), req)
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	if res.Summary.SpillDir == "" {
		t.Fatal("batch did not spill")
	}
	if _, err := os.Lstat(oldDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old spill directory above the cap survived: %v", err)
	}
	if _, err := os.Lstat(res.Summary.SpillDir); err != nil {
		t.Fatalf("new spill directory missing: %v", err)
	}
}

// TestBatchDefaultsPassedToPipeline checks that empty formats and render reach the pipeline as markdown and auto, and
// that the pipeline gets the fixed per-scrape limits.
func TestBatchDefaultsPassedToPipeline(t *testing.T) {
	t.Parallel()

	fake := newFakePipeline(nil)
	l := newTestLocal(fake, t.TempDir())
	if _, err := l.Batch(context.Background(), validBatchRequest()); err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	if len(fake.got) != 1 {
		t.Fatalf("pipeline got %d requests, want 1", len(fake.got))
	}
	got := fake.got[0]
	if got.Render != pipeline.RenderAuto {
		t.Errorf("Render = %q, want %q", got.Render, pipeline.RenderAuto)
	}
	if len(got.Formats) != 1 || got.Formats[0] != pipeline.FormatMarkdown {
		t.Errorf("Formats = %v, want [markdown]", got.Formats)
	}
	if got.MaxChars != 100000 || !got.RemoveBase64Images || got.TimeoutMs != 30000 {
		t.Errorf("request = %+v, want MaxChars 100000, RemoveBase64Images true, TimeoutMs 30000", got)
	}
}

// TestBatchCountsAndOrder checks the summary counts and that items keep the input order when the pipeline reports
// them in reverse.
func TestBatchCountsAndOrder(t *testing.T) {
	t.Parallel()

	urls := []string{
		"https://a.example/one",
		"https://b.example/two",
		"https://c.example/three",
		"https://d.example/four",
		"https://e.example/five",
	}
	fake := newFakePipeline(map[string]scrapeOutcome{
		urls[0]: {res: &pipeline.Result{Markdown: "alpha", Metadata: pipeline.Metadata{Engine: "http"}}},
		urls[1]: {res: &pipeline.Result{Markdown: "beta", Metadata: pipeline.Metadata{Engine: "browser"}}},
		urls[2]: {err: rcerr.New(rcerr.CodeChallengeBlocked, "Cloudflare challenge")},
		urls[3]: {err: rcerr.New(rcerr.CodeFetchFailed, "fetch failed")},
		urls[4]: {res: &pipeline.Result{Markdown: "echo", Metadata: pipeline.Metadata{Engine: "browser", Blocked: true}}},
	})
	l := newTestLocal(fake, t.TempDir())
	req := validBatchRequest()
	req.URLs = urls

	res, err := l.Batch(context.Background(), req)
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	want := BatchSummary{Total: 5, Succeeded: 2, Blocked: 2, Failed: 1, HTTPEngine: 1, BrowserEngine: 3}
	got := res.Summary
	if got.Total != want.Total || got.Succeeded != want.Succeeded || got.Blocked != want.Blocked ||
		got.Failed != want.Failed || got.HTTPEngine != want.HTTPEngine || got.BrowserEngine != want.BrowserEngine {
		t.Fatalf("Summary = %+v, want counts %+v", got, want)
	}
	if got.Succeeded+got.Blocked+got.Failed != got.Total {
		t.Errorf("succeeded+blocked+failed = %d, want total %d", got.Succeeded+got.Blocked+got.Failed, got.Total)
	}
	if len(res.Results) != len(urls) {
		t.Fatalf("Results has %d items, want %d", len(res.Results), len(urls))
	}
	for i, item := range res.Results {
		if item.URL != urls[i] {
			t.Errorf("Results[%d].URL = %q, want %q", i, item.URL, urls[i])
		}
	}

	if item := res.Results[0]; !item.Success || item.Markdown != "alpha" {
		t.Errorf("Results[0] = %+v, want success with alpha", item)
	}
	blocked := res.Results[2]
	if blocked.Success || blocked.ErrorCode != string(rcerr.CodeChallengeBlocked) || blocked.Error != "Cloudflare challenge" {
		t.Errorf("Results[2] = %+v, want failed CHALLENGE_BLOCKED", blocked)
	}
	if blocked.Metadata == nil || blocked.Metadata.Engine != "browser" || !blocked.Metadata.Blocked {
		t.Errorf("Results[2].Metadata = %+v, want synthetic browser metadata with blocked true", blocked.Metadata)
	}
	if failed := res.Results[3]; failed.ErrorCode != string(rcerr.CodeFetchFailed) || failed.Metadata != nil {
		t.Errorf("Results[3] = %+v, want FETCH_FAILED without metadata", failed)
	}
	if echo := res.Results[4]; echo.Success != true || echo.Metadata == nil || !echo.Metadata.Blocked {
		t.Errorf("Results[4] = %+v, want a successful item with blocked metadata", echo)
	}
}

// TestBatchBlockedItemSerializesRatioOne checks that the placeholder metadata of a challenge-blocked item serializes
// mainContentRatio as 1, because no main content was extracted from the page.
func TestBatchBlockedItemSerializesRatioOne(t *testing.T) {
	t.Parallel()

	const blockedURL = "https://c.example/blocked"
	fake := newFakePipeline(map[string]scrapeOutcome{
		blockedURL: {err: rcerr.New(rcerr.CodeChallengeBlocked, "Cloudflare challenge")},
	})
	l := newTestLocal(fake, t.TempDir())
	req := validBatchRequest()
	req.URLs = []string{blockedURL}
	res, err := l.Batch(context.Background(), req)
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	raw, err := json.Marshal(res.Results[0])
	if err != nil {
		t.Fatalf("marshal item: %v", err)
	}
	var item struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatalf("unmarshal item: %v", err)
	}
	if ratio, ok := item.Metadata["mainContentRatio"].(float64); !ok || ratio != 1 {
		t.Fatalf("metadata mainContentRatio = %v (present %t), want 1; item = %s", item.Metadata["mainContentRatio"], ok, raw)
	}
}

// TestBatchNonRCErrorIsInternal checks that an error outside the rcerr package is reported as INTERNAL_ERROR with
// its own text, and counted as failed.
func TestBatchNonRCErrorIsInternal(t *testing.T) {
	t.Parallel()

	fake := newFakePipeline(map[string]scrapeOutcome{
		"https://example.test/": {err: errors.New("boom")},
	})
	l := newTestLocal(fake, t.TempDir())
	res, err := l.Batch(context.Background(), validBatchRequest())
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	item := res.Results[0]
	if item.ErrorCode != string(rcerr.CodeInternal) || item.Error != "boom" {
		t.Errorf("item = %+v, want INTERNAL_ERROR with boom", item)
	}
	if res.Summary.Failed != 1 || res.Summary.Blocked != 0 {
		t.Errorf("Summary = %+v, want one failed and no blocked", res.Summary)
	}
}

// TestBatchCountsBlockedSuccessNotSucceeded checks that a successful page whose metadata says blocked is counted as
// blocked, not succeeded.
func TestBatchCountsBlockedSuccessNotSucceeded(t *testing.T) {
	t.Parallel()

	fake := newFakePipeline(map[string]scrapeOutcome{
		"https://example.test/": {res: &pipeline.Result{Markdown: "x", Metadata: pipeline.Metadata{Blocked: true}}},
	})
	l := newTestLocal(fake, t.TempDir())
	res, err := l.Batch(context.Background(), validBatchRequest())
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	if res.Summary.Blocked != 1 || res.Summary.Succeeded != 0 {
		t.Errorf("Summary = %+v, want blocked 1 and succeeded 0", res.Summary)
	}
}

// TestBatchCountsRateLimitedConsistently checks that RATE_LIMITED errors (auto/browser render) and rate-limited pages
// returned by forced http render are both counted under Summary.Blocked.
func TestBatchCountsRateLimitedConsistently(t *testing.T) {
	t.Parallel()

	urls := []string{
		"https://a.example/auto-429",
		"https://b.example/http-429",
	}
	fake := newFakePipeline(map[string]scrapeOutcome{
		urls[0]: {err: rcerr.New(rcerr.CodeRateLimited, "too frequent")},
		urls[1]: {res: &pipeline.Result{Markdown: "slow down", Metadata: pipeline.Metadata{Engine: "http", Blocked: true, BlockReason: "rate_limited"}}},
	})
	l := newTestLocal(fake, t.TempDir())
	req := validBatchRequest()
	req.URLs = urls

	res, err := l.Batch(context.Background(), req)
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	if res.Summary.Total != 2 || res.Summary.Blocked != 2 || res.Summary.Succeeded != 0 || res.Summary.Failed != 0 {
		t.Fatalf("Summary = %+v, want total=2 blocked=2 succeeded=0 failed=0", res.Summary)
	}
}

// TestBatchTruncatesOnRuneBoundary checks that MaxCharsPerPage cuts text to whole characters, not bytes.
func TestBatchTruncatesOnRuneBoundary(t *testing.T) {
	t.Parallel()

	markdown := strings.Repeat("é", 600)
	fake := newFakePipeline(map[string]scrapeOutcome{
		"https://example.test/": {res: &pipeline.Result{Markdown: markdown, RawHTML: strings.Repeat("ü", 600)}},
	})
	l := newTestLocal(fake, t.TempDir())
	req := validBatchRequest()
	req.MaxCharsPerPage = 500
	req.Formats = []string{"markdown", "rawHtml"}

	res, err := l.Batch(context.Background(), req)
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	item := res.Results[0]
	if want := strings.Repeat("é", 500); item.Markdown != want {
		t.Errorf("Markdown has %d runes, want the first 500 runes", utf8.RuneCountInString(item.Markdown))
	}
	if want := strings.Repeat("ü", 500); item.RawHTML != want {
		t.Errorf("RawHTML has %d runes, want the first 500 runes", utf8.RuneCountInString(item.RawHTML))
	}
	if !utf8.ValidString(item.Markdown) || !utf8.ValidString(item.RawHTML) {
		t.Error("truncated text is not valid UTF-8")
	}
}

// TestFitLinks checks that links are cut by whole entries to the newline-joined length.
func TestFitLinks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		links []string
		limit int
		want  int
	}{
		{name: "fits exactly", links: []string{strings.Repeat("a", 99), strings.Repeat("a", 99), strings.Repeat("a", 99), strings.Repeat("a", 99), strings.Repeat("a", 99)}, limit: 499, want: 5},
		{name: "one over", links: []string{strings.Repeat("a", 100), strings.Repeat("a", 100), strings.Repeat("a", 100), strings.Repeat("a", 100), strings.Repeat("a", 100)}, limit: 500, want: 4},
		{name: "first entry too long", links: []string{strings.Repeat("a", 501)}, limit: 500, want: 0},
		{name: "nil links", links: nil, limit: 500, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := len(fitLinks(tt.links, tt.limit)); got != tt.want {
				t.Errorf("fitLinks kept %d entries, want %d", got, tt.want)
			}
		})
	}
}

// spillSuccessURL is the URL of the item that the spill tests build.
const spillSuccessURL = "https://b.example/two"

// TestBatchSpillThreshold checks the 80000-character rule against the returned text: the total after the
// MaxCharsPerPage truncation, compared with a strict "exceeds".
func TestBatchSpillThreshold(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		markdown  int
		maxChars  int
		wantSpill bool
		wantLen   int
	}{
		{name: "total exactly 80000 does not spill", markdown: 80000, maxChars: 100000, wantSpill: false},
		{name: "total 80001 spills", markdown: 80001, maxChars: 100000, wantSpill: true, wantLen: 80001},
		{name: "truncated total 79999 does not spill", markdown: 90000, maxChars: 79999, wantSpill: false},
		{name: "truncated total 80001 spills with full content", markdown: 90000, maxChars: 80001, wantSpill: true, wantLen: 90000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := filepath.Join(t.TempDir(), "spill")
			fake := newFakePipeline(map[string]scrapeOutcome{
				spillSuccessURL: {res: &pipeline.Result{Markdown: strings.Repeat("x", tt.markdown)}},
			})
			l := newTestLocal(fake, root)
			req := validBatchRequest()
			req.URLs = []string{spillSuccessURL}
			req.MaxCharsPerPage = tt.maxChars
			req.SpillToFiles = true

			res, err := l.Batch(context.Background(), req)
			if err != nil {
				t.Fatalf("Batch() error = %v", err)
			}
			item := res.Results[0]
			if !tt.wantSpill {
				if res.Summary.SpillDir != "" || item.FullOutputPath != "" {
					t.Errorf("spilled without need: SpillDir %q, FullOutputPath %q", res.Summary.SpillDir, item.FullOutputPath)
				}
				if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("spill root exists after a non-spilled batch: %v", err)
				}
				if want := min(tt.markdown, tt.maxChars); utf8.RuneCountInString(item.Markdown) != want {
					t.Errorf("Markdown has %d runes, want %d", utf8.RuneCountInString(item.Markdown), want)
				}
				return
			}
			if res.Summary.SpillDir == "" || item.FullOutputPath == "" {
				t.Fatalf("no spill: SpillDir %q, FullOutputPath %q", res.Summary.SpillDir, item.FullOutputPath)
			}
			full, err := os.ReadFile(item.FullOutputPath)
			if err != nil {
				t.Fatalf("read spill file: %v", err)
			}
			if got := utf8.RuneCountInString(string(full)); got != tt.wantLen {
				t.Errorf("spill file has %d characters, want the untruncated %d", got, tt.wantLen)
			}
			if got := utf8.RuneCountInString(item.Markdown); got != 1000 {
				t.Errorf("excerpt has %d characters, want 1000", got)
			}
		})
	}
}

// TestBatchSpillFilesNamesModesAndExcerpts checks the spill directory, the file names, the modes, the content of
// every returned file, and that failed items get no file.
func TestBatchSpillFilesNamesModesAndExcerpts(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "spill")
	first := strings.Repeat("a", 50000)
	second := strings.Repeat("b", 50000)
	fake := newFakePipeline(map[string]scrapeOutcome{
		"https://a.example/one":               {res: &pipeline.Result{Markdown: first}},
		"https://example.com/Some_Page/x?q=1": {res: &pipeline.Result{Markdown: second}},
		"https://c.example/three":             {err: rcerr.New(rcerr.CodeChallengeBlocked, "blocked")},
	})
	l := newTestLocal(fake, root)
	req := validBatchRequest()
	req.URLs = []string{"https://a.example/one", "https://example.com/Some_Page/x?q=1", "https://c.example/three"}
	req.MaxCharsPerPage = 100000
	req.SpillToFiles = true

	res, err := l.Batch(context.Background(), req)
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	dir := res.Summary.SpillDir
	if filepath.Dir(dir) != root || !regexp.MustCompile(`^batch-\d{8}T\d{6}-[0-9a-f]{6}$`).MatchString(filepath.Base(dir)) {
		t.Fatalf("SpillDir = %q, want a batch-<timestamp>-<hex> directory under %q", dir, root)
	}
	assertMode(t, dir, 0o700)

	wantNames := []string{"000-a-example-one.md", "001-example-com-some-page-x.md"}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != len(wantNames) {
		t.Fatalf("spill dir has %d entries, want %d", len(entries), len(wantNames))
	}
	for i, name := range wantNames {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("spill file %s missing: %v", name, err)
		}
		assertMode(t, path, 0o600)
		if res.Results[i].FullOutputPath != path {
			t.Errorf("Results[%d].FullOutputPath = %q, want %q", i, res.Results[i].FullOutputPath, path)
		}
	}
	//nolint:gosec // G304: the path is inside the spill directory that this test created under t.TempDir.
	if content, err := os.ReadFile(filepath.Join(dir, wantNames[0])); err != nil || string(content) != first {
		t.Errorf("first spill file does not hold the 50000 full characters: err %v", err)
	}
	if got := res.Results[0].Markdown; got != strings.Repeat("a", 1000) {
		t.Errorf("excerpt length = %d, want 1000", len(got))
	}
	if failed := res.Results[2]; failed.FullOutputPath != "" {
		t.Errorf("failed item FullOutputPath = %q, want empty", failed.FullOutputPath)
	}
}

// TestBatchSpillPrimaryContent checks which field a spill file holds for each requested format set, and that every
// returned text field of a spilled item is excerpted, with links cut by whole entries.
func TestBatchSpillPrimaryContent(t *testing.T) {
	t.Parallel()

	res := &pipeline.Result{
		Markdown: strings.Repeat("m", 50000),
		RawHTML:  strings.Repeat("h", 50000),
		Links:    []string{strings.Repeat("l", 500), strings.Repeat("k", 500), strings.Repeat("j", 500)},
	}
	tests := []struct {
		name    string
		formats []string
		wantExt string
		wantAt  string
	}{
		{name: "markdown wins", formats: []string{"markdown", "rawHtml", "links"}, wantExt: "md", wantAt: strings.Repeat("m", 50000)},
		{name: "rawHtml when no markdown", formats: []string{"rawHtml", "links"}, wantExt: "html", wantAt: strings.Repeat("h", 50000)},
		{name: "links one per line otherwise", formats: []string{"links"}, wantExt: "txt", wantAt: strings.Join(res.Links, "\n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := filepath.Join(t.TempDir(), "spill")
			fake := newFakePipeline(map[string]scrapeOutcome{
				spillSuccessURL: {res: res},
			})
			l := newTestLocal(fake, root)
			req := validBatchRequest()
			req.URLs = []string{spillSuccessURL}
			req.Formats = tt.formats
			req.MaxCharsPerPage = 100000
			req.SpillToFiles = true
			// The markdown or raw HTML text of 50000 characters meets the spill threshold on its own.
			out, err := l.Batch(context.Background(), req)
			if err != nil {
				t.Fatalf("Batch() error = %v", err)
			}
			item := out.Results[0]
			if filepath.Ext(item.FullOutputPath) != "."+tt.wantExt {
				t.Fatalf("FullOutputPath = %q, want extension .%s", item.FullOutputPath, tt.wantExt)
			}
			content, err := os.ReadFile(item.FullOutputPath)
			if err != nil {
				t.Fatalf("read spill file: %v", err)
			}
			if string(content) != tt.wantAt {
				t.Errorf("spill file has %d characters, want the primary content of %d", len(content), len(tt.wantAt))
			}
			if n := utf8.RuneCountInString(item.RawHTML); n > 1000 {
				t.Errorf("RawHTML excerpt has %d characters, want at most 1000", n)
			}
			if joined := strings.Join(item.Links, "\n"); utf8.RuneCountInString(joined) > 1000 {
				t.Errorf("links excerpt has %d characters, want at most 1000", utf8.RuneCountInString(joined))
			}
			if len(item.Links) != 1 {
				t.Errorf("links excerpt keeps %d entries, want 1 whole entry", len(item.Links))
			}
		})
	}
}

// TestBatchSpillDisabledNeverWrites checks that a large batch with SpillToFiles false returns its full text and never
// creates the spill root.
func TestBatchSpillDisabledNeverWrites(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "spill")
	fake := newFakePipeline(map[string]scrapeOutcome{
		spillSuccessURL: {res: &pipeline.Result{Markdown: strings.Repeat("x", 90000)}},
	})
	l := newTestLocal(fake, root)
	req := validBatchRequest()
	req.URLs = []string{spillSuccessURL}
	req.MaxCharsPerPage = 100000
	req.SpillToFiles = false

	res, err := l.Batch(context.Background(), req)
	if err != nil {
		t.Fatalf("Batch() error = %v", err)
	}
	if res.Summary.SpillDir != "" || res.Results[0].FullOutputPath != "" {
		t.Errorf("spill set with SpillToFiles false: %+v", res.Summary)
	}
	if got := utf8.RuneCountInString(res.Results[0].Markdown); got != 90000 {
		t.Errorf("Markdown has %d characters, want the full 90000", got)
	}
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("spill root exists with SpillToFiles false: %v", err)
	}
}

// TestBatchSpillWriteFailureIsInternal checks that a spill directory that cannot be created is reported as
// INTERNAL_ERROR, not dropped. A read-only root cannot be written by a non-root user.
func TestBatchSpillWriteFailureIsInternal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a read-only directory is writable for root")
	}
	t.Parallel()

	root := filepath.Join(t.TempDir(), "spill")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	//nolint:gosec // G302: a directory needs the execute bit; 0500 makes it read-only, which is what the test needs.
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	// The read-only root must be writable again for t.TempDir's cleanup. Cleanups run last in, first out.
	t.Cleanup(func() {
		//nolint:gosec // G302: restores the directory to the writable mode t.TempDir cleanup needs.
		if err := os.Chmod(root, 0o700); err != nil {
			t.Errorf("restore root mode: %v", err)
		}
	})

	fake := newFakePipeline(map[string]scrapeOutcome{
		spillSuccessURL: {res: &pipeline.Result{Markdown: strings.Repeat("x", 90000)}},
	})
	l := newTestLocal(fake, root)
	req := validBatchRequest()
	req.URLs = []string{spillSuccessURL}
	req.MaxCharsPerPage = 100000
	req.SpillToFiles = true

	_, err := l.Batch(context.Background(), req)
	requireCode(t, err, rcerr.CodeInternal)
}

// assertMode fails the test unless path has permission bits want.
func assertMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", path, got, want)
	}
}
