package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/service"
)

// localBackend starts the in-process operations and returns the function that releases them.
type localBackend func() (mcpserver.Backend, func() error, error)

// localBackendFor returns the constructor of the in-process operations of cfg, the same one that --standalone uses. The
// operations live as long as ctx, the context of the mcp process, and not as long as one tool call.
func localBackendFor(ctx context.Context, cfg config.Config, logger *slog.Logger) localBackend {
	return func() (mcpserver.Backend, func() error, error) {
		app.ApplyRuntimeLimits(cfg)
		return newStandaloneBackend(ctx, cfg, logger)
	}
}

// fallbackBackend serves the tool calls of mcp on the shared daemon. When the daemon's runtime directory cannot be used on
// this host, the failure is raised before any request reaches the daemon, so the call is served in this process instead,
// and so is every later call. The switch warns once on stderr, naming the cause and the fix, so an unwritable HOME or
// XDG directory does not make every tool call fail.
type fallbackBackend struct {
	shared mcpserver.Backend
	local  localBackend
	logger *slog.Logger

	mu      sync.Mutex
	started mcpserver.Backend
	release func() error
}

var _ mcpserver.Backend = (*fallbackBackend)(nil)

// newFallbackBackend returns a fallbackBackend over shared, which starts the in-process operations through local when needed.
func newFallbackBackend(shared mcpserver.Backend, local localBackend, logger *slog.Logger) *fallbackBackend {
	return &fallbackBackend{shared: shared, local: local, logger: logger}
}

// Scrape runs req on the in-process operations once they are started, and otherwise on the daemon.
func (b *fallbackBackend) Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error) {
	return callFallback(ctx, b, func(backend mcpserver.Backend) (*pipeline.Result, error) {
		return backend.Scrape(ctx, req)
	})
}

// Batch runs req on the in-process operations once they are started, and otherwise on the daemon.
func (b *fallbackBackend) Batch(ctx context.Context, req service.BatchRequest) (*service.BatchResult, error) {
	return callFallback(ctx, b, func(backend mcpserver.Backend) (*service.BatchResult, error) {
		return backend.Batch(ctx, req)
	})
}

// Map runs req on the in-process operations once they are started, and otherwise on the daemon.
func (b *fallbackBackend) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	return callFallback(ctx, b, func(backend mcpserver.Backend) (*mapcrawl.Result, error) {
		return backend.Map(ctx, req)
	})
}

// Close releases the in-process operations when they were started.
func (b *fallbackBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.release == nil {
		return nil
	}
	return b.release()
}

// current returns the started in-process operations, or nil while the daemon serves the calls.
func (b *fallbackBackend) current() mcpserver.Backend {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.started
}

// startLocal starts the in-process operations after cause, the error of the daemon's runtime directory, and warns once.
func (b *fallbackBackend) startLocal(cause error) (mcpserver.Backend, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.started != nil {
		return b.started, nil
	}
	backend, release, err := b.local()
	if err != nil {
		return nil, err
	}
	b.started, b.release = backend, release
	b.logger.Warn("the shared daemon cannot be used because its runtime directory is unusable; tool calls run in this process",
		"cause", cause.Error(),
		"fix", "point XDG_RUNTIME_DIR and XDG_CACHE_HOME at a writable private directory (mode 0700)")
	return backend, nil
}

// callFallback runs call on the in-process operations once they are started, and otherwise on the daemon. A daemon call that
// fails with a RuntimeDirError starts the in-process operations and runs call on them.
func callFallback[T any](ctx context.Context, b *fallbackBackend, call func(mcpserver.Backend) (T, error)) (T, error) {
	if local := b.current(); local != nil {
		return call(local)
	}
	out, err := call(b.shared)
	var rd *daemon.RuntimeDirError
	if !errors.As(err, &rd) {
		return out, err
	}
	local, startErr := b.startLocal(err)
	if startErr != nil {
		var zero T
		return zero, startErr
	}
	return call(local)
}

// closeBackend releases the in-process operations of backend when it is a fallbackBackend that started them. Any other
// backend holds nothing to release.
func closeBackend(backend mcpserver.Backend) {
	if closer, ok := backend.(io.Closer); ok {
		_ = closer.Close()
	}
}
