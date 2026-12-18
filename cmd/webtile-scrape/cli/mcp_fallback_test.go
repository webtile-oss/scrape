package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// fallbackTestBackend is a Backend whose Scrape answers with its label or with err, and counts the calls.
type fallbackTestBackend struct {
	label string
	err   error
	calls atomic.Int32
}

func (f *fallbackTestBackend) Scrape(context.Context, pipeline.Request) (*pipeline.Result, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return &pipeline.Result{Markdown: f.label}, nil
}

func (f *fallbackTestBackend) Batch(context.Context, service.BatchRequest) (*service.BatchResult, error) {
	return nil, errors.New("not used")
}

func (f *fallbackTestBackend) Map(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) {
	return nil, errors.New("not used")
}

var _ mcpserver.Backend = (*fallbackTestBackend)(nil)

// runtimeDirFailure is the error that connectLocalDaemon returns for a runtime directory that cannot be created: the same
// rcerr wrapping as attachError around the daemon's RuntimeDirError.
func runtimeDirFailure() error {
	cause := &daemon.RuntimeDirError{Err: fmt.Errorf("daemon: create directory /nonexistent/run: read-only file system")}
	return rcerr.Wrap(rcerr.CodeInternal, "cannot reach the shared webtile-scrape daemon: "+cause.Error(), cause)
}

// TestFallbackServesCallsInProcessAfterRuntimeDirFailure checks that a daemon call that fails because the runtime directory
// is unusable is served in this process, that later calls skip the daemon, that the in-process operations start once, and
// that exactly one warning names the cause.
func TestFallbackServesCallsInProcessAfterRuntimeDirFailure(t *testing.T) {
	t.Parallel()

	shared := &fallbackTestBackend{err: runtimeDirFailure()}
	local := &fallbackTestBackend{label: "served locally"}
	starts := 0
	released := 0
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	backend := newFallbackBackend(shared, func() (mcpserver.Backend, func() error, error) {
		starts++
		return local, func() error { released++; return nil }, nil
	}, logger)

	for range 2 {
		res, err := backend.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
		if err != nil {
			t.Fatalf("Scrape() error = %v, want the in-process answer", err)
		}
		if res.Markdown != "served locally" {
			t.Fatalf("Scrape() = %q, want the in-process answer", res.Markdown)
		}
	}
	if got := shared.calls.Load(); got != 1 {
		t.Fatalf("daemon calls = %d, want 1: later calls must not reach the daemon", got)
	}
	if starts != 1 {
		t.Fatalf("in-process starts = %d, want 1", starts)
	}
	if n := strings.Count(logs.String(), "runtime directory is unusable"); n != 1 {
		t.Fatalf("warnings = %d, want 1; log:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "XDG_RUNTIME_DIR") {
		t.Fatalf("warning does not name the fix; log:\n%s", logs.String())
	}
	if err := backend.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if released != 1 {
		t.Fatalf("release calls = %d, want 1", released)
	}
}

// TestFallbackPassesOtherDaemonErrorsThrough checks that a daemon error that is not a runtime directory failure is returned
// as it is, and that the in-process operations do not start.
func TestFallbackPassesOtherDaemonErrorsThrough(t *testing.T) {
	t.Parallel()

	daemonErr := rcerr.New(rcerr.CodeInternal, "daemon answered with an error")
	shared := &fallbackTestBackend{err: daemonErr}
	starts := 0
	backend := newFallbackBackend(shared, func() (mcpserver.Backend, func() error, error) {
		starts++
		return &fallbackTestBackend{}, func() error { return nil }, nil
	}, slog.New(slog.DiscardHandler))

	_, err := backend.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	if !errors.Is(err, daemonErr) {
		t.Fatalf("Scrape() error = %v, want the daemon error", err)
	}
	if starts != 0 {
		t.Fatalf("in-process starts = %d, want 0", starts)
	}
}

// TestFallbackReturnsStartErrorOfInProcessOperations checks that a failure to start the in-process operations is returned
// to the call.
func TestFallbackReturnsStartErrorOfInProcessOperations(t *testing.T) {
	t.Parallel()

	startErr := errors.New("create application: no config")
	backend := newFallbackBackend(&fallbackTestBackend{err: runtimeDirFailure()}, func() (mcpserver.Backend, func() error, error) {
		return nil, nil, startErr
	}, slog.New(slog.DiscardHandler))

	_, err := backend.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	if !errors.Is(err, startErr) {
		t.Fatalf("Scrape() error = %v, want the start error", err)
	}
}
