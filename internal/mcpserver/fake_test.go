package mcpserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/service"
)

// fakeService is a service.Service that records every request and the deadline of its context, and answers with the
// configured functions. A nil function fails the call with a non-rcerr error, so an unexpected call fails the test.
type fakeService struct {
	scrapeFn func(context.Context, pipeline.Request) (*pipeline.Result, error)
	batchFn  func(context.Context, service.BatchRequest) (*service.BatchResult, error)
	mapFn    func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error)

	mu        sync.Mutex
	scrapes   []pipeline.Request
	batches   []service.BatchRequest
	maps      []mapcrawl.Request
	deadlines []time.Time
}

// recorded is a copy of what a fakeService received.
type recorded struct {
	scrapes   []pipeline.Request
	batches   []service.BatchRequest
	maps      []mapcrawl.Request
	deadlines []time.Time
}

var (
	_ service.Service = (*fakeService)(nil)

	errNotConfigured = errors.New("fake function not configured")
)

// Scrape records req and calls scrapeFn.
func (f *fakeService) Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error) {
	f.record(ctx, func() { f.scrapes = append(f.scrapes, req) })
	if f.scrapeFn == nil {
		return nil, errNotConfigured
	}
	return f.scrapeFn(ctx, req)
}

// Batch records req and calls batchFn.
func (f *fakeService) Batch(ctx context.Context, req service.BatchRequest) (*service.BatchResult, error) {
	f.record(ctx, func() { f.batches = append(f.batches, req) })
	if f.batchFn == nil {
		return nil, errNotConfigured
	}
	return f.batchFn(ctx, req)
}

// Map records req and calls mapFn.
func (f *fakeService) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	f.record(ctx, func() { f.maps = append(f.maps, req) })
	if f.mapFn == nil {
		return nil, errNotConfigured
	}
	return f.mapFn(ctx, req)
}

// Health reports a live service.
func (f *fakeService) Health() service.Health {
	return service.Health{Status: "ok", Version: "test"}
}

// Ready reports a ready service.
func (f *fakeService) Ready() service.Readiness {
	return service.Readiness{Ready: true, EgressMode: "direct"}
}

// Metrics returns an empty snapshot.
func (f *fakeService) Metrics() metrics.Snapshot {
	return metrics.Snapshot{}
}

// record appends the call to the recorded requests with the deadline of ctx, then runs add under the lock.
func (f *fakeService) record(ctx context.Context, add func()) {
	deadline, _ := ctx.Deadline()
	f.mu.Lock()
	defer f.mu.Unlock()
	add()
	f.deadlines = append(f.deadlines, deadline)
}

// recorded returns a copy of every request and deadline received so far.
func (f *fakeService) recorded() recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return recorded{
		scrapes:   append([]pipeline.Request(nil), f.scrapes...),
		batches:   append([]service.BatchRequest(nil), f.batches...),
		maps:      append([]mapcrawl.Request(nil), f.maps...),
		deadlines: append([]time.Time(nil), f.deadlines...),
	}
}

// calls returns the number of service calls received so far.
func (f *fakeService) calls() int {
	rec := f.recorded()
	return len(rec.scrapes) + len(rec.batches) + len(rec.maps)
}

// okService returns a fakeService whose three functions all succeed with fixed results.
func okService() *fakeService {
	return &fakeService{
		scrapeFn: func(context.Context, pipeline.Request) (*pipeline.Result, error) {
			return sampleScrapeResult(), nil
		},
		batchFn: func(_ context.Context, req service.BatchRequest) (*service.BatchResult, error) {
			return &service.BatchResult{Summary: service.BatchSummary{Total: len(req.URLs)}}, nil
		},
		mapFn: func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) {
			return &mapcrawl.Result{Links: []string{"https://example.test/a"}, Sources: []string{"sitemap"}}, nil
		},
	}
}

// sampleScrapeResult returns a scrape result with every output field filled.
func sampleScrapeResult() *pipeline.Result {
	return &pipeline.Result{
		Markdown:   "# Example Domain\n\nBody <b>bold</b> & more.",
		HTML:       "<html><body><h1>Example</h1></body></html>",
		RawHTML:    "<html>raw</html>",
		Links:      []string{"https://example.test/a", "https://example.test/b"},
		Images:     []string{"https://example.test/img.png"},
		Screenshot: "data:image/png;base64,iVBORw0KGgo=",
		Metadata: pipeline.Metadata{
			Title:       "Example Domain",
			SourceURL:   "https://example.test",
			URL:         "https://example.test/",
			StatusCode:  200,
			ContentType: "text/html; charset=utf-8",
			Engine:      "http",
		},
	}
}
