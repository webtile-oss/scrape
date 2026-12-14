// Package service is the transport-independent operation set of webtile-scrape. The CLI, the MCP server, and the HTTP
// server call the same Service, so every transport shares the validation rules and the batch shaping.
package service

import (
	"context"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/browser"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Service is the operation set that every transport exposes.
type Service interface {
	// Scrape fetches one page and returns the requested output fields.
	Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error)
	// Batch scrapes up to 100 URLs and shapes the results for an agent.
	Batch(ctx context.Context, req BatchRequest) (*BatchResult, error)
	// Map discovers the URLs of a site without a browser.
	Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error)
	// Health reports the liveness document.
	Health() Health
	// Ready reports the readiness document.
	Ready() Readiness
	// Metrics returns the status snapshot.
	Metrics() metrics.Snapshot
}

// Health is the liveness document. Its JSON names are part of the wire contract.
type Health struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	// AutoStarted reports a daemon that a client started on demand (serve --auto-started). Clients replace only such a
	// daemon when it runs an older release.
	AutoStarted bool `json:"autoStarted,omitempty"`
}

// Readiness is the readiness document. The HTTP layer maps Ready to the string status.
type Readiness struct {
	Ready            bool   `json:"ready"`
	BrowserAvailable bool   `json:"browserAvailable"`
	EgressMode       string `json:"egressMode"`
}

// Map limits and defaults, applied to mapcrawl.Request by Local.Map.
const (
	defaultMapLimit   = 100
	maxMapLimit       = 1000
	defaultMapTimeout = 15 * time.Second
	minMapTimeout     = time.Second
	maxMapTimeout     = 60 * time.Second
)

// pipelineRunner is the part of *pipeline.Pipeline that Local uses. Tests substitute a fake.
type pipelineRunner interface {
	Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error)
	ScrapeBatch(ctx context.Context, reqs []pipeline.Request, onResult func(index int, res *pipeline.Result, err error))
	Gauges() metrics.Gauges
	Counters() *metrics.Counters
}

// browserProbe reports whether a browser binary can be launched. *browser.Pool satisfies it.
type browserProbe interface {
	Available() error
}

// Local implements Service in this process, on top of one App. The zero value is not usable; build it with NewLocal.
type Local struct {
	pipe  pipelineRunner
	fetch mapcrawl.Fetcher
	probe browserProbe
	// version is the build version that Health reports.
	version string
	// egressMode is the outbound egress mode ("direct" or "wireguard") that Ready reports.
	egressMode string
	// spillRoot is the directory that batch spill directories are created in. Empty means SpillRoot.
	spillRoot string
	// autoStarted is reported by Health.
	autoStarted bool
}

var _ Service = (*Local)(nil)

// NewLocal returns a Service that runs every operation in the process through a. version is reported by Health.
func NewLocal(a *app.App, version string) *Local {
	l := newLocal(a.Pipeline, a.Fetcher(), a.Pool, version, "")
	l.egressMode = a.EgressMode()
	return l
}

// newLocal builds a Local from its parts. An empty spillRoot makes Batch use SpillRoot.
func newLocal(pipe pipelineRunner, fetch mapcrawl.Fetcher, probe browserProbe, version, spillRoot string) *Local {
	return &Local{
		pipe:       pipe,
		fetch:      fetch,
		probe:      probe,
		version:    version,
		egressMode: "direct",
		spillRoot:  spillRoot,
	}
}

// Scrape runs one scrape through the pipeline.
func (l *Local) Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error) {
	return l.pipe.Scrape(ctx, req)
}

// Map validates req and discovers the URLs of the site behind req.URL. A zero Limit means 100 and a zero Timeout means
// 15 s. It returns INVALID_REQUEST when the URL is empty, the limit is outside 1 to 1000, or the timeout is outside 1 s
// to 60 s.
func (l *Local) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, invalidRequest("url is required")
	}
	switch {
	case req.Limit == 0:
		req.Limit = defaultMapLimit
	case req.Limit < 1 || req.Limit > maxMapLimit:
		return nil, invalidRequest("limit must be between 1 and 1000")
	}
	switch {
	case req.Timeout == 0:
		req.Timeout = defaultMapTimeout
	case req.Timeout < minMapTimeout || req.Timeout > maxMapTimeout:
		return nil, invalidRequest("timeoutMs must be between 1000 and 60000")
	}
	return mapcrawl.Map(ctx, l.fetch, req)
}

// Health reports that the process is alive and its build version.
func (l *Local) Health() Health {
	return Health{Status: "ok", Version: l.version, AutoStarted: l.autoStarted}
}

// SetAutoStarted records that this service runs in a daemon a client started on demand, which Health reports.
func (l *Local) SetAutoStarted(v bool) {
	l.autoStarted = v
}

// Ready reports that the local service accepts work, whether a browser binary can be launched, and the egress mode.
func (l *Local) Ready() Readiness {
	mode := l.egressMode
	if mode == "" {
		mode = "direct"
	}
	return Readiness{
		Ready:            true,
		BrowserAvailable: l.probe.Available() == nil,
		EgressMode:       mode,
	}
}

// Metrics returns the counters combined with the current scheduler and browser gauges.
func (l *Local) Metrics() metrics.Snapshot {
	return l.pipe.Counters().Snapshot(l.pipe.Gauges())
}

// invalidRequest returns an INVALID_REQUEST error with msg.
func invalidRequest(msg string) error {
	return rcerr.New(rcerr.CodeInvalidRequest, msg)
}

// Compile-time check that the real browser pool can serve as the readiness probe.
var _ browserProbe = (*browser.Pool)(nil)
