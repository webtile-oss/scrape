package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/webtile-oss/scrape/internal/extract"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/scheduler"
)

// The tests in this file are not parallel. These tests hold a dozen concurrent scrapes, and the Pipeline goroutine
// count of requireNoPipelineGoroutines is process-wide, so a parallel test running beside them would be counted.

// unknownLengthInitialReserve is the reservation of a body whose size is not known in advance. It is the fetcher's
// bodyInitialReserve, which the fetcher does not export.
const unknownLengthInitialReserve = 2 << 20

// bodyBudgetAdapter adapts a scheduler.BodyBudget to the fetcher's BodyReserver, as the app layer does.
type bodyBudgetAdapter struct {
	budget *scheduler.BodyBudget
}

// Reserve reserves n bytes of the budget and returns the reservation as the fetcher's interface.
func (a bodyBudgetAdapter) Reserve(ctx context.Context, n int64) (fetcher.BodyReservation, error) {
	res, err := a.budget.Reserve(ctx, n)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// bodyRecorder is a fetcher.BodyReserver that forwards to inner and records every body it reserves. A test uses it to
// tell the reservation path a body took.
type bodyRecorder struct {
	inner  fetcher.BodyReserver
	mu     sync.Mutex
	bodies []*recordedBody
}

// recordedBody is one body reserved through a bodyRecorder. initial is the size of its Reserve, and grows counts the
// Grow calls it received.
type recordedBody struct {
	inner   fetcher.BodyReservation
	initial int64
	grows   atomic.Int64
}

// Reserve forwards to the inner BodyReserver and records the body it admits.
func (r *bodyRecorder) Reserve(ctx context.Context, n int64) (fetcher.BodyReservation, error) {
	res, err := r.inner.Reserve(ctx, n)
	if err != nil {
		return nil, err
	}
	body := &recordedBody{inner: res, initial: n}
	r.mu.Lock()
	r.bodies = append(r.bodies, body)
	r.mu.Unlock()
	return body, nil
}

// snapshot returns the bodies reserved so far, in reservation order.
func (r *bodyRecorder) snapshot() []*recordedBody {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*recordedBody(nil), r.bodies...)
}

// Grow forwards to the reservation and counts the call.
func (b *recordedBody) Grow(ctx context.Context, extra int64) error {
	b.grows.Add(1)
	return b.inner.Grow(ctx, extra)
}

// Release forwards to the reservation.
func (b *recordedBody) Release() {
	b.inner.Release()
}

// requireUnknownLengthBodies fails the test unless want bodies were reserved and each took the unknown-length path: its
// first Reserve was the initial reservation, and it grew while it was read.
func requireUnknownLengthBodies(t *testing.T, rec *bodyRecorder, want int) {
	t.Helper()
	bodies := rec.snapshot()
	if len(bodies) != want {
		t.Fatalf("bodies reserved = %d, want %d", len(bodies), want)
	}
	for i, b := range bodies {
		if b.initial != unknownLengthInitialReserve {
			t.Errorf("body %d first Reserve = %d bytes, want the unknown-length initial reservation of %d", i, b.initial, unknownLengthInitialReserve)
		}
		if b.grows.Load() == 0 {
			t.Errorf("body %d grew 0 times, want at least once while it was read", i)
		}
	}
}

// newBudgetedPipeline returns a Pipeline whose fetcher reaches srv for ok.test, as newRoutingPipeline does, and whose
// fetcher reserves its response bodies through reserver.
func newBudgetedPipeline(t *testing.T, srv *httptest.Server, reserver fetcher.BodyReserver, opts Options) *Pipeline {
	t.Helper()
	f, err := fetcher.New(fetcher.Options{
		Resolver:     routeResolver{hosts: map[string]netip.Addr{"ok.test": publicAddr}},
		BaseDialer:   redirectDialer{addr: srv.Listener.Addr().String()},
		BodyReserver: reserver,
	})
	if err != nil {
		t.Fatalf("fetcher.New: %v", err)
	}
	t.Cleanup(f.Close)
	opts.Fetcher = f
	return NewWithOptions(opts)
}

// memoryPlainBody returns a plain-text document of exactly size bytes.
func memoryPlainBody(size int) []byte {
	const unit = "Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor.\n"
	return bytes.Repeat([]byte(unit), size/len(unit)+1)[:size]
}

// gzipBytes returns body compressed with gzip.
func gzipBytes(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// serveFlushedBody answers every request with body and the given Content-Encoding. The header is flushed before the
// body, so the response has no Content-Length and its size is not known to the client in advance.
func serveFlushedBody(body []byte, contentEncoding string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if contentEncoding != "" {
			w.Header().Set("Content-Encoding", contentEncoding)
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = w.Write(body)
	}
}

// TestScrapeUnknownLengthBodiesWithinMinimumBudget serves twelve 4 MiB pages with unknown length, chunked and gzip
// compressed, through a 16 MiB body budget at concurrency twelve. Every body starts at 2 MiB and grows as it is read,
// so the partial reservations fill the budget. Every scrape must succeed; a scrape that waits out the growth timeout
// fails with QUEUE_TIMEOUT. The test also checks that every body took the unknown-length path, so the storm exercises
// the growth wait and not a known-length reservation.
func TestScrapeUnknownLengthBodiesWithinMinimumBudget(t *testing.T) {
	const (
		pages    = 12
		bodySize = 4 << 20
	)
	plain := memoryPlainBody(bodySize)
	tests := []struct {
		name     string
		body     []byte
		encoding string
	}{
		{name: "chunked", body: plain},
		{name: "gzip", body: gzipBytes(t, plain), encoding: "gzip"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/body", serveFlushedBody(tt.body, tt.encoding))
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			budget := scheduler.NewBodyBudget(16 << 20)
			recorder := &bodyRecorder{inner: bodyBudgetAdapter{budget: budget}}
			sched := scheduler.New(scheduler.Config{MaxHTTP: pages, MaxPerHost: pages})
			p := newBudgetedPipeline(t, srv, recorder, Options{Scheduler: sched})

			var wg sync.WaitGroup
			errs := make(chan error, pages)
			for i := range pages {
				wg.Add(1)
				go func() {
					defer wg.Done()
					res, err := p.Scrape(context.Background(), Request{URL: fmt.Sprintf("http://ok.test/body?i=%d", i)})
					if err != nil {
						errs <- err
						return
					}
					if res.Markdown == "" {
						errs <- fmt.Errorf("page %d: empty Markdown", i)
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Errorf("Scrape() error = %v, want every page to succeed", err)
			}
			requireUnknownLengthBodies(t, recorder, pages)
			if st := budget.Stats(); st.Used != 0 || st.Waiters != 0 {
				t.Fatalf("budget stats after the scrapes = %+v, want nothing held or waiting", st)
			}
			requireSchedulerIdle(t, sched)
		})
	}
}

// TestScrapeEscalatedShellReleasesBodyBudgetBeforeRender checks that the budget holds nothing while the browser renders
// an escalated shell. The Tier 1 body is replaced by the render, so its reservation must be released first.
func TestScrapeEscalatedShellReleasesBodyBudgetBeforeRender(t *testing.T) {
	srv := newSite(t)
	budget := scheduler.NewBodyBudget(16 << 20)
	var usedDuringRender atomic.Int64
	usedDuringRender.Store(-1)
	renderer := &fakeRenderer{render: func(ctx context.Context, req RenderRequest) (*RenderResult, error) {
		usedDuringRender.Store(budget.Stats().Used)
		return articleRender(ctx, req)
	}}
	p := newBudgetedPipeline(t, srv.srv, bodyBudgetAdapter{budget: budget}, Options{Renderer: renderer})

	res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/spa"})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if res.Metadata.Engine != engineBrowser || res.Metadata.EscalatedReason != "spa_shell" {
		t.Fatalf("engine/reason = %q/%q, want the browser render of a spa_shell", res.Metadata.Engine, res.Metadata.EscalatedReason)
	}
	if got := usedDuringRender.Load(); got != 0 {
		t.Fatalf("budget held %d bytes while the browser rendered, want 0: the Tier 1 body was not released", got)
	}
	if st := budget.Stats(); st.Used != 0 {
		t.Fatalf("budget used = %d after the scrape, want 0", st.Used)
	}
}

// TestScrapeNormalPageHoldsBodyBudgetUntilExtraction checks that a downloaded page keeps its reservation through
// extraction and that the reservation is released once the scrape returns. Releasing it right after the fetch would
// leave nothing held while the extractor reads the body.
func TestScrapeNormalPageHoldsBodyBudgetUntilExtraction(t *testing.T) {
	srv := newSite(t)
	budget := scheduler.NewBodyBudget(16 << 20)
	p := newBudgetedPipeline(t, srv.srv, bodyBudgetAdapter{budget: budget}, Options{})
	var usedDuringExtract atomic.Int64
	usedDuringExtract.Store(-1)
	p.extractDocument = func(ctx context.Context, doc extract.Document, opts extract.Options) (*extract.Result, error) {
		usedDuringExtract.Store(budget.Stats().Used)
		return extract.Extract(ctx, doc, opts)
	}

	res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page"})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if res.Metadata.Engine != engineHTTP {
		t.Fatalf("engine = %q, want the Tier 1 fetch", res.Metadata.Engine)
	}
	if got := usedDuringExtract.Load(); got <= 0 {
		t.Fatalf("budget used = %d during extraction, want the body still reserved", got)
	}
	if st := budget.Stats(); st.Used != 0 {
		t.Fatalf("budget used = %d after the scrape, want 0", st.Used)
	}
}
