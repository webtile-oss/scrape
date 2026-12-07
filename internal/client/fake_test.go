package client

import (
	"context"
	"sync"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/service"
)

// fakeService is a service.Service that records every request it receives. Each function field replaces the canned
// answer of its operation; a nil field answers with the matching canned value.
type fakeService struct {
	scrapeFn func(context.Context, pipeline.Request) (*pipeline.Result, error)
	batchFn  func(context.Context, service.BatchRequest) (*service.BatchResult, error)
	mapFn    func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error)
	readyFn  func() service.Readiness

	mu      sync.Mutex
	scrapes []pipeline.Request
	batches []service.BatchRequest
	maps    []mapcrawl.Request
}

// Scrape records req and answers with scrapeFn, or with cannedScrapeResult when scrapeFn is nil.
func (f *fakeService) Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error) {
	f.mu.Lock()
	f.scrapes = append(f.scrapes, req)
	f.mu.Unlock()
	if f.scrapeFn != nil {
		return f.scrapeFn(ctx, req)
	}
	return cannedScrapeResult(), nil
}

// Batch records req and answers with batchFn, or with cannedBatchResult when batchFn is nil.
func (f *fakeService) Batch(ctx context.Context, req service.BatchRequest) (*service.BatchResult, error) {
	f.mu.Lock()
	f.batches = append(f.batches, req)
	f.mu.Unlock()
	if f.batchFn != nil {
		return f.batchFn(ctx, req)
	}
	return cannedBatchResult(), nil
}

// Map records req and answers with mapFn, or with cannedMapResult when mapFn is nil.
func (f *fakeService) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	f.mu.Lock()
	f.maps = append(f.maps, req)
	f.mu.Unlock()
	if f.mapFn != nil {
		return f.mapFn(ctx, req)
	}
	return cannedMapResult(), nil
}

// Health reports version 1.2.3.
func (f *fakeService) Health() service.Health {
	return service.Health{Status: "ok", Version: "1.2.3"}
}

// Ready reports a ready service with a browser and direct egress, or calls readyFn when set.
func (f *fakeService) Ready() service.Readiness {
	if f.readyFn != nil {
		return f.readyFn()
	}
	return service.Readiness{Ready: true, BrowserAvailable: true, EgressMode: "direct"}
}

// Metrics returns an empty snapshot.
func (f *fakeService) Metrics() metrics.Snapshot {
	return metrics.Snapshot{}
}

// lastScrape returns the most recent scrape request received, under the lock.
func (f *fakeService) lastScrape() (pipeline.Request, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.scrapes) == 0 {
		return pipeline.Request{}, false
	}
	return f.scrapes[len(f.scrapes)-1], true
}

// lastBatch returns the most recent batch request received, under the lock.
func (f *fakeService) lastBatch() (service.BatchRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.batches) == 0 {
		return service.BatchRequest{}, false
	}
	return f.batches[len(f.batches)-1], true
}

// lastMap returns the most recent map request received, under the lock.
func (f *fakeService) lastMap() (mapcrawl.Request, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.maps) == 0 {
		return mapcrawl.Request{}, false
	}
	return f.maps[len(f.maps)-1], true
}

// cannedScrapeResult returns a scrape result with every output field and metadata filled.
func cannedScrapeResult() *pipeline.Result {
	return &pipeline.Result{
		Markdown:   "# Title <b>",
		HTML:       "<h1>Title</h1>",
		RawHTML:    "<html><h1>Title</h1></html>",
		Links:      []string{"https://example.test/a"},
		Images:     []string{"https://example.test/a.png"},
		Screenshot: "data:image/png;base64,AAAA",
		Metadata: pipeline.Metadata{
			Title:               "Title",
			Description:         "desc",
			Language:            "en",
			SourceURL:           "https://example.test/",
			URL:                 "https://example.test/",
			StatusCode:          200,
			ContentType:         "text/html",
			Engine:              "http",
			Escalated:           true,
			EscalatedReason:     "js",
			Blocked:             false,
			BlockReason:         "",
			MainContentFallback: true,
			Truncated:           true,
			OriginalChars:       1256,
			ElapsedMs:           142,
			Warning:             "w",
			PageCount:           3,
		},
	}
}

// cannedBatchResult returns a batch with one successful item and one failed item.
func cannedBatchResult() *service.BatchResult {
	return &service.BatchResult{
		Summary: service.BatchSummary{Total: 2, Succeeded: 1, Failed: 1, HTTPEngine: 1, ElapsedMs: 5},
		Results: []service.BatchItem{
			{URL: "https://example.test/", Success: true, Markdown: "# A"},
			{URL: "https://example.test/b", ErrorCode: "UPSTREAM_TIMEOUT", Error: "timed out"},
		},
	}
}

// cannedMapResult returns two links from a sitemap and a page.
func cannedMapResult() *mapcrawl.Result {
	return &mapcrawl.Result{
		Links:   []string{"https://example.test/a", "https://example.test/b"},
		Sources: []string{"sitemap", "page"},
	}
}
