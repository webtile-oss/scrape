package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/scheduler"
)

// pipelineGoroutines returns how many goroutines have a Pipeline method in their stack.
func pipelineGoroutines(t *testing.T) int {
	t.Helper()
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 1); err != nil {
		t.Fatalf("goroutine profile: %v", err)
	}
	return strings.Count(buf.String(), "internal/pipeline.(*Pipeline)")
}

// requireSchedulerIdle waits up to 5 seconds for every scheduler slot and waiter to be released. After a cancelled
// scrape returns, its execution may still be unwinding its slots, so an immediate check could see them held.
func requireSchedulerIdle(t *testing.T, sched *scheduler.Scheduler) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for sched.Stats() != (scheduler.Stats{}) {
		if time.Now().After(deadline) {
			t.Fatalf("scheduler stats = %+v, want zero", sched.Stats())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireNoPipelineGoroutines waits up to 5 seconds for every goroutine started by Pipeline to exit. The count is
// process-wide, so a test that calls it must not call t.Parallel: a parallel test's in-flight requests would be counted
// here. The testing package runs the sequential top-level tests to completion before it resumes the parallel ones.
func requireNoPipelineGoroutines(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for pipelineGoroutines(t) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d pipeline goroutines still running after the batch", pipelineGoroutines(t))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestScrapeBatchMixedRequests runs 100 mixed requests and checks that each one is reported exactly once through a
// serialized callback, that one failure does not stop the others, and that no slot or goroutine is left behind.
func TestScrapeBatchMixedRequests(t *testing.T) {
	srv := newSite(t)
	sched := scheduler.New(scheduler.Config{MaxHTTP: 100, MaxPerHost: 100})
	p := newRoutingPipeline(t, srv.srv, Options{Scheduler: sched})

	const n = 100
	reqs := make([]Request, n)
	for i := range reqs {
		q := fmt.Sprintf("?i=%d", i)
		switch i % 4 {
		case 0:
			reqs[i] = Request{URL: "http://ok.test/page" + q}
		case 1:
			reqs[i] = Request{URL: "http://private.test/page" + q}
		case 2:
			reqs[i] = Request{URL: "http://ok.test/missing" + q}
		case 3:
			reqs[i] = Request{URL: "http://ok.test/slow" + q, TimeoutMs: 150}
		}
	}

	calls := make([]int, n)
	results := make([]*Result, n)
	errs := make([]error, n)
	var inCallback atomic.Int32
	var overlapped atomic.Bool
	p.ScrapeBatch(context.Background(), reqs, func(i int, res *Result, err error) {
		if inCallback.Add(1) != 1 {
			overlapped.Store(true)
		}
		calls[i]++
		results[i] = res
		errs[i] = err
		inCallback.Add(-1)
	})

	if overlapped.Load() {
		t.Fatal("onResult ran concurrently with itself")
	}
	for i, c := range calls {
		if c != 1 {
			t.Fatalf("request %d reported %d times, want 1", i, c)
		}
	}

	var ok, ssrf, notFound, timedOut int
	for i := range n {
		switch i % 4 {
		case 0:
			if errs[i] != nil || !strings.Contains(results[i].Markdown, "Heading One") {
				t.Fatalf("request %d (ok) error = %v, result = %+v", i, errs[i], results[i])
			}
			ok++
		case 1:
			requireCode(t, errs[i], rcerr.CodeSSRFBlocked)
			ssrf++
		case 2:
			if errs[i] != nil || results[i].Metadata.StatusCode != 404 {
				t.Fatalf("request %d (404) error = %v, status = %d", i, errs[i], results[i].Metadata.StatusCode)
			}
			notFound++
		case 3:
			requireCode(t, errs[i], rcerr.CodeUpstreamTimeout)
			timedOut++
		}
	}
	if ok != 25 || ssrf != 25 || notFound != 25 || timedOut != 25 {
		t.Fatalf("outcomes ok/ssrf/404/timeout = %d/%d/%d/%d, want 25 each", ok, ssrf, notFound, timedOut)
	}
	requireSchedulerIdle(t, sched)
	requireNoPipelineGoroutines(t)
}

// TestScrapeBatchCancel cancels a batch while its requests are in flight. Every request must be reported with the
// context error.
func TestScrapeBatchCancel(t *testing.T) {
	srv := newSite(t)
	sched := scheduler.New(scheduler.Config{MaxHTTP: 100, MaxPerHost: 100})
	p := newRoutingPipeline(t, srv.srv, Options{Scheduler: sched})

	const n = 100
	reqs := make([]Request, n)
	for i := range reqs {
		reqs[i] = Request{URL: fmt.Sprintf("http://ok.test/gate?i=%d", i)}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		calls int
		errs  = make([]error, n)
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ScrapeBatch(ctx, reqs, func(i int, res *Result, err error) {
			calls++
			errs[i] = err
			if res != nil {
				errs[i] = fmt.Errorf("request %d returned a result after cancel", i)
			}
		})
	}()

	waitEntered(t, srv, 1)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ScrapeBatch did not return after cancel")
	}

	if calls != n {
		t.Fatalf("callbacks = %d, want %d", calls, n)
	}
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("request %d error = %v, want context.Canceled", i, err)
		}
	}
	requireSchedulerIdle(t, sched)
	requireNoPipelineGoroutines(t)
}

// TestScrapeCounters checks the counters a Pipeline reports across successes, escalations, errors, and blocks.
func TestScrapeCounters(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	counters := new(metrics.Counters)
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: &fakeRenderer{}, Counters: counters})
	persisting := newRoutingPipeline(t, srv.srv, Options{Renderer: &fakeRenderer{render: challengeRender}, Counters: counters})

	ctx := context.Background()
	steps := []struct {
		p   *Pipeline
		req Request
	}{
		{p, Request{URL: "http://ok.test/page"}},
		{p, Request{URL: "http://ok.test/spa"}},
		{p, Request{URL: "http://private.test/page"}},
		{p, Request{URL: "http://ok.test/challenge", Render: RenderHTTP}},
		{persisting, Request{URL: "http://ok.test/spa"}},
	}
	for i, s := range steps {
		_, err := s.p.Scrape(ctx, s.req)
		if i == 2 || i == 4 {
			if err == nil {
				t.Fatalf("step %d: error = nil, want an error", i)
			}
			continue
		}
		if err != nil {
			t.Fatalf("step %d: error = %v", i, err)
		}
	}

	// The spa scrape that the browser renders and the one that ends in CHALLENGE_BLOCKED both attempted a render.
	snap := counters.Snapshot(metrics.Gauges{})
	if snap.TotalScrapes != 5 || snap.TotalEscalations != 2 || snap.TotalBlocked != 2 || snap.TotalErrors != 2 {
		t.Fatalf("counters scrapes/escalations/blocked/errors = %d/%d/%d/%d, want 5/2/2/2",
			snap.TotalScrapes, snap.TotalEscalations, snap.TotalBlocked, snap.TotalErrors)
	}
	if p.Counters() != counters {
		t.Fatal("Counters() does not return the configured counters")
	}
}

// TestScrapeChallengeBlockedCounters checks that a challenge page that survives the browser counts one escalation,
// one blocked, and one error.
func TestScrapeChallengeBlockedCounters(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	counters := new(metrics.Counters)
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: &fakeRenderer{render: challengeRender}, Counters: counters})

	_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/challenge"})
	requireCode(t, err, rcerr.CodeChallengeBlocked)

	snap := counters.Snapshot(metrics.Gauges{})
	if snap.TotalScrapes != 1 || snap.TotalEscalations != 1 || snap.TotalBlocked != 1 || snap.TotalErrors != 1 {
		t.Fatalf("counters scrapes/escalations/blocked/errors = %d/%d/%d/%d, want 1/1/1/1",
			snap.TotalScrapes, snap.TotalEscalations, snap.TotalBlocked, snap.TotalErrors)
	}
}

// TestScrapeSoleCallerCancelCountsRender cancels the only caller while its render is in flight. The render attempt was
// made, so it counts as one escalation, and the cancelled execution leaves no slot behind.
func TestScrapeSoleCallerCancelCountsRender(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	counters := new(metrics.Counters)
	sched := scheduler.New(scheduler.Config{})
	entered := make(chan struct{}, 1)
	renderer := &fakeRenderer{render: gatedRender(entered, make(chan struct{}), articleRender)}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer, Counters: counters, Scheduler: sched})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := p.Scrape(ctx, Request{URL: "http://ok.test/spa"})
		errCh <- err
	}()
	awaitSignal(t, entered, 1, "render")

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Scrape() error = %v, want context.Canceled", err)
	}
	requireSchedulerIdle(t, sched)
	if snap := counters.Snapshot(metrics.Gauges{}); snap.TotalEscalations != 1 {
		t.Fatalf("escalations = %d, want the cancelled render counted once", snap.TotalEscalations)
	}
}
