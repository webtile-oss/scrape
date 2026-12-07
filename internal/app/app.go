// Package app wires the webtile-scrape runtime: one fetcher, one scheduler, one browser pool, and the pipeline that
// shares them. The command layer builds an App from the resolved configuration and closes it when the run ends.
//
// New starts no browser. The browser pool launches Chromium on the first render that needs it.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/browser"
	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/egress"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/scheduler"
)

// ConfigError reports an invalid startup configuration (such as an unreadable or improperly
// permissioned WireGuard config file). CLI commands map it to exit code 2.
type ConfigError struct {
	Err error
}

// Error returns the underlying configuration error message.
func (e *ConfigError) Error() string { return e.Err.Error() }

// Unwrap returns the wrapped error.
func (e *ConfigError) Unwrap() error { return e.Err }

// tunnelDialer is the subset of *egress.WireGuardDialer that App owns and wires.
type tunnelDialer interface {
	egress.Dialer
	netutil.Resolver
	TunnelLive() bool
	Close() error
}

// dialerFactory supplies the outbound dialer and WireGuard loader used when building an App.
// Tests replace fields to prove fail-closed wiring without constructing a real DirectDialer.
type dialerFactory struct {
	newDirect    func() egress.Dialer
	loadWGConfig func(path string) (*egress.WGConfig, error)
	newWireGuard func(ctx context.Context, cfg *egress.WGConfig, logger *slog.Logger) (tunnelDialer, error)
}

var defaultDialerFactory = dialerFactory{
	newDirect:    func() egress.Dialer { return egress.DirectDialer{} },
	loadWGConfig: egress.LoadWireGuardConfig,
	newWireGuard: func(ctx context.Context, cfg *egress.WGConfig, logger *slog.Logger) (tunnelDialer, error) {
		return egress.NewWireGuardDialer(ctx, cfg, logger)
	},
}

// cachedEgress pairs an egress.Dialer with a cached netutil.Resolver so fetcher.Options.Egress
// receives both together while sharing one DNS cache with the browser proxy.
type cachedEgress struct {
	egress.Dialer
	netutil.Resolver
}

// Runtime defaults applied by ApplyRuntimeLimits when the matching environment variable is unset.
const (
	defaultGCPercent = 50
	// dnsCacheTTL bounds the shared DNS cache. netutil caps cached lookups at 30 s.
	dnsCacheTTL = 30 * time.Second
)

// Idle memory release. The janitor reads the scheduler stats every janitorInterval and calls freeOSMemory once after
// janitorIdle of continuous idleness. Tests replace these with a fast clock and a fake free function.
var (
	janitorInterval = time.Second
	janitorIdle     = 5 * time.Second
	freeOSMemory    = debug.FreeOSMemory
)

// App holds the runtime that one command run uses. The exported fields are the parts the callers read.
type App struct {
	// Pipeline runs the scrapes. It shares Scheduler, Counters, and the browser pool through the renderer adapter.
	Pipeline *pipeline.Pipeline
	// Pool launches and shuts down the browser on demand.
	Pool *browser.Pool
	// Scheduler admits the HTTP, browser, and extraction work.
	Scheduler *scheduler.Scheduler
	// Counters records the scrape outcomes.
	Counters *metrics.Counters
	// Config is the configuration that New built the runtime from.
	Config config.Config

	// fetch is the Tier 1 fetcher that the Pipeline uses. The App owns it, so Close releases it.
	fetch *fetcher.Fetcher
	// proxyDialer is the SSRF-pinned dialer wired to the browser pool's proxy.
	proxyDialer *netutil.PinnedDialer
	// egressMode is the resolved outbound mode ("direct" or "wireguard").
	egressMode string
	// tunnel is non-nil only when egressMode is "wireguard".
	tunnel tunnelDialer
	// janitor returns idle memory to the operating system until Close stops it.
	janitor   *memoryJanitor
	closeOnce sync.Once
}

// New builds an App from cfg. It returns an error when the egress configuration, fetcher, or browser pool
// cannot be initialized. It does not launch a browser.
func New(cfg config.Config, logger *slog.Logger) (*App, error) {
	return NewContext(context.Background(), cfg, logger)
}

// NewContext builds an App from cfg using ctx for startup initialization (such as resolving a
// WireGuard peer endpoint). It does not launch a browser.
func NewContext(ctx context.Context, cfg config.Config, logger *slog.Logger) (*App, error) {
	return newWithDeps(ctx, cfg, logger, net.DefaultResolver, defaultDialerFactory)
}

// newWithResolver builds an App from cfg that resolves hosts through base in direct mode.
func newWithResolver(cfg config.Config, logger *slog.Logger, base netutil.Resolver) (*App, error) {
	return newWithDeps(context.Background(), cfg, logger, base, defaultDialerFactory)
}

// newWithDeps builds an App from cfg with injected resolver and dialer factory seams.
// The App puts one DNS cache of cfg.DNSCache entries in front of the active resolver, and the fetcher and
// the browser proxy both resolve through that cache, so a host is looked up once per run.
func newWithDeps(ctx context.Context, cfg config.Config, logger *slog.Logger, base netutil.Resolver, deps dialerFactory) (*App, error) {
	mode := cfg.Egress
	if mode == "" {
		mode = config.EgressDirect
	}

	var (
		resolver    netutil.Resolver
		proxyBase   egress.Dialer
		tunnel      tunnelDialer
		egressClose io.Closer
		fetchOpts   = fetcher.Options{
			TLSProfile:   cfg.TLSProfile,
			MaxBodyBytes: int64(cfg.MaxBodyMB) << 20,
			AllowPrivate: cfg.AllowPrivate,
			// The app owns the shared DNS cache, so the fetcher adds no cache of its own.
			DNSCacheEntries: 0,
			BodyReserver:    bodyBudgetReserver{budget: scheduler.NewBodyBudget(int64(cfg.BodyBudgetMB) << 20)},
		}
	)

	switch mode {
	case config.EgressDirect:
		direct := deps.newDirect()
		resolver = netutil.NewCachedResolver(base, cfg.DNSCache, dnsCacheTTL)
		proxyBase = direct
		fetchOpts.Resolver = resolver
		fetchOpts.BaseDialer = direct
	case config.EgressWireGuard:
		if strings.TrimSpace(cfg.WGConfig) == "" {
			return nil, &ConfigError{Err: errors.New("app: wireguard config path is required")}
		}
		wgCfg, err := deps.loadWGConfig(cfg.WGConfig)
		if err != nil {
			return nil, &ConfigError{Err: fmt.Errorf("app: wireguard config: %w", err)}
		}
		wgDialer, err := deps.newWireGuard(ctx, wgCfg, logger)
		if err != nil {
			return nil, fmt.Errorf("app: start wireguard egress: %w", err)
		}
		tunnel = wgDialer
		egressClose = wgDialer
		resolver = netutil.NewCachedResolver(wgDialer, cfg.DNSCache, dnsCacheTTL)
		proxyBase = wgDialer
		fetchOpts.Egress = cachedEgress{Dialer: wgDialer, Resolver: resolver}
	default:
		return nil, &ConfigError{Err: fmt.Errorf("app: unsupported egress mode %q", mode)}
	}

	closeEgress := func() {
		if egressClose != nil {
			_ = egressClose.Close()
		}
	}

	f, err := fetcher.New(fetchOpts)
	if err != nil {
		closeEgress()
		return nil, fmt.Errorf("app: build fetcher: %w", err)
	}

	proxyDialer := netutil.NewPinnedDialer(resolver, proxyBase, cfg.AllowPrivate)

	sched := scheduler.New(scheduler.Config{
		MaxHTTP:         cfg.MaxHTTP,
		MaxBrowser:      cfg.MaxBrowser,
		MaxPerHost:      cfg.MaxPerHost,
		MinFreeRAMBytes: minFreeRAMBytes(cfg.MinFreeRAMMB),
		MaxExtract:      cfg.MaxExtract,
	})

	pool, err := browser.NewPool(browser.PoolConfig{
		BinPath:      cfg.BrowserBin,
		Dialer:       proxyDialer,
		IdleTimeout:  cfg.BrowserIdle,
		NoSandbox:    cfg.BrowserNoSandbox,
		MaxBodyBytes: int64(cfg.MaxBodyMB) << 20,
		Logger:       logger,
	})
	if err != nil {
		f.Close()
		closeEgress()
		return nil, fmt.Errorf("app: build browser pool: %w", err)
	}

	counters := new(metrics.Counters)
	p := pipeline.NewWithOptions(pipeline.Options{
		Fetcher:   f,
		Renderer:  &poolRenderer{pool: pool},
		Scheduler: sched,
		Counters:  counters,
	})
	return &App{
		Pipeline:    p,
		Pool:        pool,
		Scheduler:   sched,
		Counters:    counters,
		Config:      cfg,
		fetch:       f,
		proxyDialer: proxyDialer,
		egressMode:  mode,
		tunnel:      tunnel,
		janitor:     startMemoryJanitor(sched),
	}, nil
}

// Fetcher returns the Tier 1 fetcher that the Pipeline uses, for callers that run discovery without a scrape. The
// App owns the fetcher, so callers must not close it.
func (a *App) Fetcher() *fetcher.Fetcher {
	return a.fetch
}

// EgressMode returns the active outbound egress mode ("direct" or "wireguard").
func (a *App) EgressMode() string {
	return a.egressMode
}

// EgressReady reports whether outbound egress is ready to carry traffic.
// In direct mode it returns true; in wireguard mode it reports whether a peer has a live handshake.
func (a *App) EgressReady() bool {
	if a.tunnel == nil {
		return true
	}
	return a.tunnel.TunnelLive()
}

// Close stops the memory janitor, stops the browser, cancels any browser launch, releases the fetcher's idle
// connections, and closes any WireGuard egress tunnel. It waits for the browser pool's and the janitor's goroutines
// to finish. Close is idempotent: the first call does the work and later calls return nil.
func (a *App) Close() error {
	var err error
	a.closeOnce.Do(func() {
		a.janitor.stop()
		a.fetch.Close()
		err = a.Pool.Close()
		if a.tunnel != nil {
			if cerr := a.tunnel.Close(); err == nil {
				err = cerr
			}
		}
	})
	return err
}

// bodyBudgetReserver adapts a scheduler.BodyBudget to the fetcher's BodyReserver, whose reservations are interfaces.
type bodyBudgetReserver struct {
	budget *scheduler.BodyBudget
}

// Reserve reserves n bytes of the budget. It returns no reservation when the reservation fails.
func (r bodyBudgetReserver) Reserve(ctx context.Context, n int64) (fetcher.BodyReservation, error) {
	res, err := r.budget.Reserve(ctx, n)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// memoryJanitor returns idle memory to the operating system. Once no HTTP, browser or extraction work has been active or
// waiting for janitorIdle continuously, it calls freeOSMemory once for that idle period, and it re-arms when work resumes.
type memoryJanitor struct {
	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
}

// startMemoryJanitor starts a janitor for sched with the current interval, idle period and free function.
func startMemoryJanitor(sched *scheduler.Scheduler) *memoryJanitor {
	j := &memoryJanitor{stopCh: make(chan struct{}), done: make(chan struct{})}
	go j.run(sched, janitorInterval, janitorIdle, freeOSMemory)
	return j
}

// stop ends the janitor and waits until its goroutine has returned. It is safe on a nil janitor and may be called
// more than once.
func (j *memoryJanitor) stop() {
	if j == nil {
		return
	}
	j.stopOnce.Do(func() { close(j.stopCh) })
	<-j.done
}

// run checks the scheduler every interval and frees memory once per idle period of at least idle.
func (j *memoryJanitor) run(sched *scheduler.Scheduler, interval, idle time.Duration, free func()) {
	defer close(j.done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var (
		idleSince time.Time
		freed     bool
	)
	for {
		select {
		case <-j.stopCh:
			return
		case now := <-ticker.C:
			if schedulerBusy(sched.Stats()) {
				idleSince, freed = time.Time{}, false
				continue
			}
			if idleSince.IsZero() {
				idleSince = now
			}
			if !freed && now.Sub(idleSince) >= idle {
				free()
				freed = true
			}
		}
	}
}

// schedulerBusy reports whether any HTTP, browser or extraction work is active or waiting.
func schedulerBusy(st scheduler.Stats) bool {
	return st.ActiveHTTP > 0 || st.WaitingHTTP > 0 || st.ActiveHosts > 0 ||
		st.ActiveBrowser > 0 || st.WaitingBrowser > 0 ||
		st.ActiveExtract > 0 || st.WaitingExtract > 0
}

// minFreeRAMBytes maps the --min-free-ram-mb setting to the scheduler's memory floor in bytes. Zero means no floor, but
// scheduler.Config reads a zero MinFreeRAMBytes as the 512 MiB default, so zero maps to one byte, which no available
// memory reading is below in practice.
func minFreeRAMBytes(mb int) uint64 {
	if mb == 0 {
		return 1
	}
	return uint64(mb) << 20 //nolint:gosec // G115: Validate bounds MinFreeRAMMB to 0..65536.
}

// ApplyRuntimeLimits sets the Go runtime's memory limit to cfg.GoMemLimit and its GC percentage to 50. The memory
// limit is applied when cfg.GoMemLimitExplicit is set (the --go-mem-limit flag or WEBTILE_SCRAPE_GO_MEM_LIMIT) or when
// GOMEMLIMIT is unset or empty. The GC percentage is applied only when GOGC is unset or empty. It may be called more
// than once.
func ApplyRuntimeLimits(cfg config.Config) {
	if cfg.GoMemLimitExplicit || os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(cfg.GoMemLimit)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(defaultGCPercent)
	}
}
