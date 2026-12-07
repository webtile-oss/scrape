package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// batchTestLine is one NDJSON object written by scrape --batch.
type batchTestLine struct {
	Index    int             `json:"index"`
	URL      string          `json:"url"`
	Success  bool            `json:"success"`
	Code     string          `json:"code"`
	Error    string          `json:"error"`
	File     string          `json:"file"`
	Markdown *string         `json:"markdown"`
	Metadata json.RawMessage `json:"metadata"`
}

// parseBatchLines decodes every NDJSON line of out and fails the test when a line is not a JSON object.
func parseBatchLines(t *testing.T, out string) []batchTestLine {
	t.Helper()
	if out == "" {
		return nil
	}
	if !strings.HasSuffix(out, "\n") {
		t.Fatalf("stdout %q does not end with a newline", out)
	}
	var lines []batchTestLine
	for raw := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		var line batchTestLine
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("line %q is not valid JSON: %v", raw, err)
		}
		lines = append(lines, line)
	}
	return lines
}

// readFixture reads a file that a test wrote into its own temporary directory.
func readFixture(t *testing.T, path string) ([]byte, error) {
	t.Helper()
	return os.ReadFile(path) //nolint:gosec // G304: the path is a file the test itself wrote in a temporary directory.
}

// runBatchCLI runs executeScrape with a background context and the given stdin.
func runBatchCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := executeScrape(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestScrapeBatchExitCodes(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	tests := []struct {
		name     string
		urls     []string
		wantExit int
		wantOK   int
	}{
		{name: "all succeed", urls: []string{srv.URL + "/page", srv.URL + "/echo"}, wantExit: 0, wantOK: 2},
		{name: "partial failure", urls: []string{srv.URL + "/page", "ftp://example.com/file"}, wantExit: 3, wantOK: 1},
		{name: "all fail", urls: []string{"ftp://example.com/a", "ftp://example.com/b"}, wantExit: 1, wantOK: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			code, stdout, stderr := runBatchCLI(t, strings.Join(tt.urls, "\n")+"\n", "--batch", "-", "--allow-private")
			if code != tt.wantExit {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantExit, stderr)
			}
			lines := parseBatchLines(t, stdout)
			if len(lines) != len(tt.urls) {
				t.Fatalf("got %d NDJSON lines, want %d: %q", len(lines), len(tt.urls), stdout)
			}
			ok := 0
			for _, line := range lines {
				if line.Success {
					ok++
					if line.Markdown == nil && line.File == "" {
						t.Fatalf("successful line %+v has no content", line)
					}
					continue
				}
				if line.Code == "" || line.Error == "" {
					t.Fatalf("failed line %+v has no code or error", line)
				}
			}
			if ok != tt.wantOK {
				t.Fatalf("successful lines = %d, want %d", ok, tt.wantOK)
			}
		})
	}
}

func TestScrapeBatchInputSkipsCommentsAndBlankLines(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	input := "# leading comment\n\n   " + srv.URL + "/page   \r\n# another\n\n" + srv.URL + "/echo\n\n"
	code, stdout, stderr := runBatchCLI(t, input, "--batch", "-", "--allow-private")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	lines := parseBatchLines(t, stdout)
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %q", len(lines), stdout)
	}
	urls := map[int]string{}
	for _, line := range lines {
		urls[line.Index] = line.URL
	}
	if urls[0] != srv.URL+"/page" || urls[1] != srv.URL+"/echo" {
		t.Fatalf("urls by index = %v, want the two trimmed URLs in order", urls)
	}
}

func TestScrapeBatchLimit(t *testing.T) {
	t.Parallel()

	build := func(n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString("ftp://example.com/" + strings.Repeat("x", i%3) + "\n")
		}
		return b.String()
	}

	code, stdout, _ := runBatchCLI(t, build(batchMaxURLs), "--batch", "-")
	if code != 1 {
		t.Fatalf("100 URLs: exit code = %d, want 1 (all fail)", code)
	}
	if got := len(parseBatchLines(t, stdout)); got != batchMaxURLs {
		t.Fatalf("100 URLs: got %d lines, want 100", got)
	}

	code, stdout, stderr := runBatchCLI(t, build(batchMaxURLs+1), "--batch", "-")
	if code != 2 {
		t.Fatalf("101 URLs: exit code = %d, want 2 (stderr %q)", code, stderr)
	}
	if stdout != "" {
		t.Fatalf("101 URLs: stdout = %q, want nothing", stdout)
	}
	if !strings.Contains(stderr, "--batch accepts at most 100 URLs") {
		t.Fatalf("101 URLs: stderr = %q, want the URL limit", stderr)
	}
}

func TestScrapeBatchOutDirWritesFiles(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	dir := filepath.Join(t.TempDir(), "out")
	urls := srv.URL + "/page\n" + "ftp://example.com/bad\n"
	code, stdout, stderr := runBatchCLI(t, urls, "--batch", "-", "--allow-private", "--out-dir", dir)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3 (stderr %q)", code, stderr)
	}
	lines := parseBatchLines(t, stdout)
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	for _, line := range lines {
		if line.Markdown != nil {
			t.Fatalf("line %+v carries content, want a file name", line)
		}
		if line.Index == 0 && line.File != "000.md" {
			t.Fatalf("successful line file = %q, want 000.md", line.File)
		}
	}

	content, err := readFixture(t, filepath.Join(dir, "000.md"))
	if err != nil {
		t.Fatalf("read 000.md: %v", err)
	}
	if !strings.Contains(string(content), "# Hello Heading") {
		t.Fatalf("000.md = %q, want the markdown heading", content)
	}
	metadata, err := readFixture(t, filepath.Join(dir, "000.json"))
	if err != nil {
		t.Fatalf("read 000.json: %v", err)
	}
	if !json.Valid(metadata) || !strings.Contains(string(metadata), `"title":"Greeting Page"`) {
		t.Fatalf("000.json = %q, want metadata with the title", metadata)
	}
	errorEnvelope, err := readFixture(t, filepath.Join(dir, "001.json"))
	if err != nil {
		t.Fatalf("read 001.json: %v", err)
	}
	if !strings.Contains(string(errorEnvelope), `"code":"INVALID_URL"`) {
		t.Fatalf("001.json = %q, want the error code", errorEnvelope)
	}
	if _, err := os.Stat(filepath.Join(dir, "001.md")); !os.IsNotExist(err) {
		t.Fatalf("001.md exists for a failed URL: %v", err)
	}
}

func TestScrapeBatchOutDirLinksFormat(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	dir := filepath.Join(t.TempDir(), "links")
	code, _, stderr := runBatchCLI(t, srv.URL+"/page\n", "--batch", "-", "--allow-private", "--format", "links", "--only-main-content=false", "--out-dir", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	got, err := readFixture(t, filepath.Join(dir, "000.links.txt"))
	if err != nil {
		t.Fatalf("read 000.links.txt: %v", err)
	}
	if want := srv.URL + "/inside\nhttps://other.example/out\n"; string(got) != want {
		t.Fatalf("000.links.txt = %q, want %q", got, want)
	}
}

func TestScrapeBatchOutDirRefusesExistingFiles(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	dir := t.TempDir()
	existing := filepath.Join(dir, "001.json")
	if err := os.WriteFile(existing, []byte("keep me\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	code, stdout, stderr := runBatchCLI(t, srv.URL+"/page\n"+srv.URL+"/echo\n", "--batch", "-", "--allow-private", "--out-dir", dir)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "refusing to overwrite") {
		t.Fatalf("stderr = %q, want the refusal", stderr)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing when the directory is refused", stdout)
	}
	got, err := readFixture(t, existing)
	if err != nil || string(got) != "keep me\n" {
		t.Fatalf("existing file = %q (err %v), want it unchanged", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "000.md")); !os.IsNotExist(err) {
		t.Fatalf("000.md was written before the refusal: %v", err)
	}
}

func TestScrapeBatchCancelled(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr bytes.Buffer
	code := executeScrape(ctx, []string{"--batch", "-", "--allow-private"}, strings.NewReader(srv.URL+"/page\n"+srv.URL+"/echo\n"), &stdout, &stderr)
	if code != exitInterrupted {
		t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitInterrupted, stderr.String())
	}
	if stdout.String() != "" {
		t.Fatalf("stdout = %q, want nothing: cancelled URLs get no line", stdout.String())
	}
	if stderr.String() != "webtile-scrape: interrupted\n" {
		t.Fatalf("stderr = %q, want the interrupt notice", stderr.String())
	}
}

// interruptOnFirstWrite cancels a context on the first write, which is the first NDJSON line of a batch.
type interruptOnFirstWrite struct {
	cancel context.CancelFunc
	once   sync.Once
	buf    bytes.Buffer
}

// Write records p and cancels the context once.
func (w *interruptOnFirstWrite) Write(p []byte) (int, error) {
	w.once.Do(w.cancel)
	return w.buf.Write(p)
}

// TestScrapeBatchInterruptKeepsCompletedLines cancels a batch after its first URL completes. The second URL blocks until
// its request is cancelled, so the output holds only the first line, and the run exits with exitInterrupted.
func TestScrapeBatchInterruptKeepsCompletedLines(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(scrapeArticle))
	})
	mux.HandleFunc("/gate", func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout := &interruptOnFirstWrite{cancel: cancel}
	var stderr bytes.Buffer
	code := executeScrape(ctx, []string{"--batch", "-", "--allow-private"}, strings.NewReader(srv.URL+"/page\n"+srv.URL+"/gate\n"), stdout, &stderr)
	if code != exitInterrupted {
		t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitInterrupted, stderr.String())
	}
	lines := parseBatchLines(t, stdout.buf.String())
	if len(lines) != 1 || lines[0].Index != 0 || !lines[0].Success {
		t.Fatalf("lines = %+v, want only the completed URL at index 0 (stdout %q)", lines, stdout.buf.String())
	}
	if stderr.String() != "webtile-scrape: interrupted\n" {
		t.Fatalf("stderr = %q, want the interrupt notice", stderr.String())
	}
}

// signalingReader reports on started when its first Read begins, so a test knows that the batch is blocked on its input.
type signalingReader struct {
	r       io.Reader
	started chan struct{}
	once    sync.Once
}

// Read signals started once and then reads from r.
func (s *signalingReader) Read(p []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	return s.r.Read(p)
}

// TestScrapeBatchInterruptWhileReadingInput cancels a batch whose stdin is open and silent, so the reader blocks. The run
// must return on the cancellation alone, with exitInterrupted, nothing on stdout and the interrupt notice.
func TestScrapeBatchInterruptWhileReadingInput(t *testing.T) {
	t.Parallel()

	pr, pw := io.Pipe()
	// Closing the writer ends the read that the cancelled run leaves behind, so that goroutine does not outlive the test.
	t.Cleanup(func() { _ = pw.Close() })
	in := &signalingReader{r: pr, started: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		code           int
		stdout, stderr string
	}
	done := make(chan outcome, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code := executeScrape(ctx, []string{"--batch", "-", "--allow-private"}, in, &stdout, &stderr)
		done <- outcome{code: code, stdout: stdout.String(), stderr: stderr.String()}
	}()

	select {
	case <-in.started:
	case <-time.After(10 * time.Second):
		t.Fatal("batch run never started reading its input")
	}
	cancel()
	select {
	case got := <-done:
		if got.code != exitInterrupted {
			t.Fatalf("exit code = %d, want %d (stderr %q)", got.code, exitInterrupted, got.stderr)
		}
		if got.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", got.stdout)
		}
		if got.stderr != "webtile-scrape: interrupted\n" {
			t.Fatalf("stderr = %q, want the interrupt notice", got.stderr)
		}
	case <-time.After(time.Second):
		t.Fatal("batch run did not return within 1s of the interrupt while its input was blocked")
	}
}

// TestScrapeBatchReadsInputFromPipe checks that a batch whose input arrives through a pipe, while the run is already
// reading it, still scrapes every URL.
func TestScrapeBatchReadsInputFromPipe(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, srv.URL+"/page\n")
		_, _ = io.WriteString(pw, srv.URL+"/echo\n")
		_ = pw.Close()
	}()
	code, stdout, stderr := runBatchReader(t, pr, "--batch", "-", "--allow-private")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	if lines := parseBatchLines(t, stdout); len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %q", len(lines), stdout)
	}
}

// endlessReader repeats chunk forever. It lets a test check that a batch read stops without reading its input to the end.
type endlessReader struct {
	chunk []byte
	pos   int
}

// Read fills p with the repeated chunk and never returns io.EOF.
func (r *endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.chunk[r.pos]
		r.pos = (r.pos + 1) % len(r.chunk)
	}
	return len(p), nil
}

// runBatchReader runs executeScrape with stdin and fails the test when the run does not return promptly.
func runBatchReader(t *testing.T, stdin io.Reader, args ...string) (int, string, string) {
	t.Helper()
	type outcome struct {
		code           int
		stdout, stderr string
	}
	done := make(chan outcome, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code := executeScrape(context.Background(), args, stdin, &stdout, &stderr)
		done <- outcome{code: code, stdout: stdout.String(), stderr: stderr.String()}
	}()
	select {
	case got := <-done:
		return got.code, got.stdout, got.stderr
	case <-time.After(10 * time.Second):
		t.Fatal("batch run did not return: the input was read to its end")
		return 0, "", ""
	}
}

func TestScrapeBatchEndlessInputIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		chunk      string
		wantStderr string
	}{
		{name: "URLs past the limit", chunk: "http://example.com/\n", wantStderr: "--batch accepts at most 100 URLs"},
		{name: "comment lines past the byte cap", chunk: "# filler\n", wantStderr: "--batch input exceeds 1 MiB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			code, stdout, stderr := runBatchReader(t, &endlessReader{chunk: []byte(tt.chunk)}, "--batch", "-")
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr %q)", code, stderr)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want nothing", stdout)
			}
			if !strings.Contains(stderr, tt.wantStderr) {
				t.Fatalf("stderr = %q, want %q", stderr, tt.wantStderr)
			}
		})
	}
}

// TestScrapeBatchByteCapBoundary checks that an input of exactly 1 MiB is read, and that one byte more is refused.
func TestScrapeBatchByteCapBoundary(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	const lineBytes = 1024
	url := srv.URL + "/page"
	build := func(extra int) string {
		var b strings.Builder
		b.WriteString(url + strings.Repeat(" ", lineBytes-len(url)-1) + "\n")
		// The URL line and the last comment line are the first and last of batchMaxBytes/lineBytes lines.
		for range batchMaxBytes/lineBytes - 2 {
			b.WriteString("#" + strings.Repeat("x", lineBytes-2) + "\n")
		}
		b.WriteString("#" + strings.Repeat("x", lineBytes-2+extra) + "\n")
		return b.String()
	}

	code, stdout, stderr := runBatchCLI(t, build(0), "--batch", "-", "--allow-private")
	if code != 0 {
		t.Fatalf("1 MiB input: exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	if got := len(parseBatchLines(t, stdout)); got != 1 {
		t.Fatalf("1 MiB input: got %d lines, want 1", got)
	}

	code, stdout, stderr = runBatchCLI(t, build(1), "--batch", "-", "--allow-private")
	if code != 2 {
		t.Fatalf("1 MiB + 1 byte input: exit code = %d, want 2 (stderr %q)", code, stderr)
	}
	if stdout != "" || !strings.Contains(stderr, "--batch input exceeds 1 MiB") {
		t.Fatalf("1 MiB + 1 byte input: stdout %q stderr %q, want the size refusal only", stdout, stderr)
	}
}

// TestScrapeBatchStripsByteOrderMark checks that a leading UTF-8 byte-order mark is removed, before a URL and before a
// comment.
func TestScrapeBatchStripsByteOrderMark(t *testing.T) {
	t.Parallel()

	srv := newScrapeServer(t)
	tests := []struct {
		name      string
		input     string
		wantLines int
	}{
		{name: "BOM before a URL", input: utf8BOM + srv.URL + "/page\n", wantLines: 1},
		{name: "BOM before a comment", input: utf8BOM + "# commented first line\n" + srv.URL + "/page\n", wantLines: 1},
		{name: "BOM before a blank line", input: utf8BOM + "\n" + srv.URL + "/page\n", wantLines: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			code, stdout, stderr := runBatchCLI(t, tt.input, "--batch", "-", "--allow-private")
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if got := len(parseBatchLines(t, stdout)); got != tt.wantLines {
				t.Fatalf("got %d lines, want %d: %q", got, tt.wantLines, stdout)
			}
		})
	}
}

func TestScrapeBatchUsageErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		args  []string
		stdin string
	}{
		{name: "batch with a URL argument", args: []string{"https://example.com", "--batch", "-"}},
		{name: "batch without a path", args: []string{"--batch", ""}},
		{name: "out-dir without batch", args: []string{"https://example.com", "--out-dir", "x"}},
		{name: "missing batch file", args: []string{"--batch", filepath.Join(t.TempDir(), "missing.txt")}},
		{name: "empty batch input", args: []string{"--batch", "-"}, stdin: "# only comments\n\n"},
		{name: "wait-for above the limit", args: []string{"https://example.com", "--wait-for", "30001"}},
		{name: "negative wait-for", args: []string{"https://example.com", "--wait-for", "-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			code, stdout, stderr := runBatchCLI(t, tt.stdin, tt.args...)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr %q)", code, stderr)
			}
			if stderr == "" || stdout != "" {
				t.Fatalf("stdout %q stderr %q, want a diagnostic only", stdout, stderr)
			}
		})
	}
}

func TestScrapeBrowserOnlyOptionsNeedABrowser(t *testing.T) {
	t.Parallel()

	const missing = "/nonexistent/webtile-scrape-test-browser"
	tests := []struct {
		name string
		args []string
	}{
		{name: "wait-for", args: []string{"--wait-for", "500"}},
		{name: "mobile", args: []string{"--mobile"}},
		{name: "screenshot format", args: []string{"--format", "screenshot"}},
		{name: "screenshot full page with screenshot format", args: []string{"--format", "screenshot", "--screenshot-full-page"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			args := append([]string{"scrape", "https://example.com", "--browser-bin", missing}, tt.args...)
			var stdout, stderr bytes.Buffer
			code := Execute(args, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1 (stderr %q)", code, stderr.String())
			}
			if !strings.HasPrefix(stderr.String(), "BROWSER_UNAVAILABLE: no Chrome/Chromium binary found; install one or set --browser-bin") {
				t.Fatalf("stderr = %q, want BROWSER_UNAVAILABLE", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

func TestScreenshotBytes(t *testing.T) {
	t.Parallel()

	got, err := screenshotBytes("data:image/png;base64,iVBORw==")
	if err != nil {
		t.Fatalf("screenshotBytes() error = %v", err)
	}
	if string(got) != "\x89PNG" {
		t.Fatalf("screenshotBytes() = %q, want the PNG signature", got)
	}
	for _, bad := range []string{"", "image/png;base64,iVBORw==", "data:image/png;base64,!!!"} {
		if _, err := screenshotBytes(bad); err == nil {
			t.Fatalf("screenshotBytes(%q) error = nil, want an error", bad)
		}
	}
}
