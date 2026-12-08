package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// failingService returns a fakeService whose three functions all fail with err.
func failingService(err error) *fakeService {
	return &fakeService{
		scrapeFn: func(context.Context, pipeline.Request) (*pipeline.Result, error) { return nil, err },
		batchFn:  func(context.Context, service.BatchRequest) (*service.BatchResult, error) { return nil, err },
		mapFn:    func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) { return nil, err },
	}
}

// toolArguments are valid arguments for each tool, so that the service error is the only failure.
var toolArguments = map[string]string{
	toolScrape: `{"url":"https://example.test/"}`,
	toolBatch:  `{"urls":["https://example.test/"]}`,
	toolMap:    `{"url":"https://example.test/"}`,
}

// TestServiceRcerrCodesAreReported checks that every rcerr code of a service error reaches the client as an isError
// result with that code and message, for every tool.
func TestServiceRcerrCodesAreReported(t *testing.T) {
	t.Parallel()

	codes := []rcerr.Code{
		rcerr.CodeInvalidURL,
		rcerr.CodeUnsupportedFormat,
		rcerr.CodeInvalidRequest,
		rcerr.CodeSSRFBlocked,
		rcerr.CodeBodyTooLarge,
		rcerr.CodeQueueTimeout,
		rcerr.CodeMemoryPressure,
		rcerr.CodeChallengeBlocked,
		rcerr.CodeRateLimited,
		rcerr.CodeBrowserUnavailable,
		rcerr.CodeEgressUnavailable,
		rcerr.CodeUpstreamTimeout,
		rcerr.CodeFetchFailed,
		rcerr.CodeExtractFailed,
		rcerr.CodeInternal,
	}
	for _, tool := range []string{toolScrape, toolBatch, toolMap} {
		for _, code := range codes {
			t.Run(tool+"/"+string(code), func(t *testing.T) {
				t.Parallel()

				message := "failed with " + string(code)
				session := connect(t, NewServer(failingService(rcerr.New(code, message)), "test"))
				result := callTool(t, session, tool, toolArguments[tool])
				requireFailure(t, result, string(code), message)
			})
		}
	}
}

// TestWrappedRcerrIsReported checks that an rcerr error wrapped by other errors keeps its code and its own message.
func TestWrappedRcerrIsReported(t *testing.T) {
	t.Parallel()

	cause := rcerr.Wrap(rcerr.CodeSSRFBlocked, "target resolves to a private or reserved IP address", io.EOF)
	session := connect(t, NewServer(failingService(fmt.Errorf("scrape: %w", cause)), "test"))
	result := callTool(t, session, toolScrape, toolArguments[toolScrape])
	requireFailure(t, result, "SSRF_BLOCKED", "target resolves to a private or reserved IP address")
}

// TestNonRcerrErrorIsGenericInternalError checks that an error outside rcerr is reported as INTERNAL_ERROR with the
// generic message, and that its real text is logged instead.
func TestNonRcerrErrorIsGenericInternalError(t *testing.T) {
	logs := captureDefaultLog(t)
	session := connect(t, NewServer(failingService(errors.New("open /var/cache/webtile-scrape/secret: disk full")), "test"))
	for _, tool := range []string{toolScrape, toolBatch, toolMap} {
		result := callTool(t, session, tool, toolArguments[tool])
		requireFailure(t, result, "INTERNAL_ERROR", "internal error")
		if text := textOf(t, result); strings.Contains(text, "secret") {
			t.Errorf("%s: failure text leaks the internal error: %s", tool, text)
		}
	}
	if got := logs.String(); !strings.Contains(got, "disk full") {
		t.Errorf("log does not contain the real internal error:\n%s", got)
	}
}

// TestPanicIsRecoveredAndServerStaysUp checks that a panicking handler is an INTERNAL_ERROR result, logged with its
// panic value, and that the next call is served normally.
func TestPanicIsRecoveredAndServerStaysUp(t *testing.T) {
	logs := captureDefaultLog(t)
	svc := okService()
	svc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) {
		panic("boom")
	}
	session := connect(t, NewServer(svc, "test"))

	result := callTool(t, session, toolScrape, toolArguments[toolScrape])
	requireFailure(t, result, "INTERNAL_ERROR", "internal error")
	if got := logs.String(); !strings.Contains(got, "boom") {
		t.Errorf("log does not contain the panic value:\n%s", got)
	}

	svc.scrapeFn = okService().scrapeFn
	if next := callTool(t, session, toolScrape, toolArguments[toolScrape]); next.IsError {
		t.Fatalf("call after the panic IsError = true, text %s", textOf(t, next))
	}
}

// captureDefaultLog sends the default slog logger to a buffer for the rest of the test. It must not be used by tests
// that run in parallel, because the default logger is process-wide.
func captureDefaultLog(t *testing.T) *syncBuffer {
	t.Helper()
	var buf syncBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

// syncBuffer is a bytes.Buffer that is safe for concurrent writes and reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered text.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
