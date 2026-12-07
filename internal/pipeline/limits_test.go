package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/extract"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/scheduler"
)

// awaitStats waits until cond holds for the stats of sched, and fails the test after 5 seconds.
func awaitStats(t *testing.T, sched *scheduler.Scheduler, cond func(scheduler.Stats) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond(sched.Stats()) {
		if time.Now().After(deadline) {
			t.Fatalf("scheduler stats = %+v, condition not reached", sched.Stats())
		}
		time.Sleep(time.Millisecond)
	}
}

// requireStatsFor fails the test unless cond holds at every sample of the stats of sched taken over d.
func requireStatsFor(t *testing.T, sched *scheduler.Scheduler, d time.Duration, cond func(scheduler.Stats) bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if st := sched.Stats(); !cond(st) {
			t.Fatalf("scheduler stats = %+v, condition broken", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitSettled waits until n has reached at least least and then stopped changing for quiet. It fails the test after
// 10 seconds.
func awaitSettled(t *testing.T, n *atomic.Int64, least int64, quiet time.Duration) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for n.Load() < least {
		if time.Now().After(deadline) {
			t.Fatalf("counter = %d, want at least %d", n.Load(), least)
		}
		time.Sleep(time.Millisecond)
	}
	last := n.Load()
	changed := time.Now()
	for time.Since(changed) < quiet {
		time.Sleep(5 * time.Millisecond)
		if cur := n.Load(); cur != last {
			last, changed = cur, time.Now()
		}
		if time.Now().After(deadline) {
			t.Fatalf("counter kept changing: %d", n.Load())
		}
	}
}

// largePage returns an HTML document of exactly size bytes.
func largePage(size int) string {
	const unit = "<p>Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor.</p>\n"
	return strings.Repeat(unit, size/len(unit)+1)[:size]
}

// TestScrapePerHostCapWithEscalations runs escalating scrapes against one host whose per-host and HTTP caps are above
// the browser cap. Only the browser class cap can hold concurrent renders to one, so the test fails when an
// escalation keeps its HTTP class instead of switching to the browser class.
func TestScrapePerHostCapWithEscalations(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	sched := scheduler.New(scheduler.Config{MaxPerHost: 8, MaxBrowser: 1, MaxHTTP: 8})
	renderer := &fakeRenderer{latency: 20 * time.Millisecond}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer, Scheduler: sched})

	const n = 16
	ch := make(chan indexedOutcome, n)
	for i := range n {
		go func() {
			res, err := p.Scrape(context.Background(), Request{URL: fmt.Sprintf("http://ok.test/spa?i=%d", i)})
			ch <- indexedOutcome{index: i, res: res, err: err}
		}()
	}
	outs := make([]indexedOutcome, n)
	for range n {
		o := <-ch
		outs[o.index] = o
	}

	for i, o := range outs {
		if o.err != nil {
			t.Fatalf("scrape %d error = %v", i, o.err)
		}
		if o.res.Metadata.Engine != "browser" || o.res.Metadata.EscalatedReason != "spa_shell" {
			t.Fatalf("scrape %d engine/reason = %q/%q, want browser/spa_shell", i, o.res.Metadata.Engine, o.res.Metadata.EscalatedReason)
		}
	}
	if got := renderer.calls.Load(); got != n {
		t.Fatalf("renderer calls = %d, want %d", got, n)
	}
	if got := srv.spaMax.Load(); got > 8 {
		t.Fatalf("concurrent fetches to one host = %d, want at most MaxPerHost 8", got)
	}
	if got := renderer.maxActive.Load(); got > 1 {
		t.Fatalf("concurrent renders = %d, want at most MaxBrowser 1", got)
	}
	requireSchedulerIdle(t, sched)
}

// TestScrapeQueueTimeout checks that a request waiting behind a held per-host slot fails with QUEUE_TIMEOUT.
func TestScrapeQueueTimeout(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	sched := scheduler.New(scheduler.Config{MaxPerHost: 1})
	p := newRoutingPipeline(t, srv.srv, Options{Scheduler: sched})

	holderErr := make(chan error, 1)
	go func() {
		_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/gate", TimeoutMs: 10000})
		holderErr <- err
	}()
	waitEntered(t, srv, 1)

	start := time.Now()
	_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/gate", MaxChars: 5, TimeoutMs: 1000})
	requireCode(t, err, rcerr.CodeQueueTimeout)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("queue wait took %v, want about the 400 ms queue timeout", elapsed)
	}

	srv.unblock()
	if err := <-holderErr; err != nil {
		t.Fatalf("holder scrape error = %v", err)
	}
	requireSchedulerIdle(t, sched)
}

// TestScrapeExtractionAdmission checks that extraction waits for the extraction budget. A budget held by another
// caller makes the scrape fail with QUEUE_TIMEOUT, and a free budget lets concurrent scrapes finish.
func TestScrapeExtractionAdmission(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	// Any body weighs at least 64 bytes per byte, so each extraction takes the whole 100-byte budget.
	sched := scheduler.New(scheduler.Config{ExtractBudgetBytes: 100})
	p := newRoutingPipeline(t, srv.srv, Options{Scheduler: sched})

	release, err := sched.AcquireExtract(context.Background(), 10, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() error = %v", err)
	}
	_, err = p.Scrape(context.Background(), Request{URL: "http://ok.test/page", TimeoutMs: 1000})
	requireCode(t, err, rcerr.CodeQueueTimeout)
	release()

	const n = 5
	ch := make(chan indexedOutcome, n)
	for i := range n {
		go func() {
			_, err := p.Scrape(context.Background(), Request{URL: fmt.Sprintf("http://ok.test/page?i=%d", i)})
			ch <- indexedOutcome{index: i, err: err}
		}()
	}
	for range n {
		if o := <-ch; o.err != nil {
			t.Fatalf("scrape %d error = %v", o.index, o.err)
		}
	}
	requireSchedulerIdle(t, sched)
}

// TestScrapeNetworkSlotHeldUntilExtractionAdmitted checks the order of a Tier 1 scrape whose body waits for the
// extraction budget. The host slot stays held through that wait, and it is released before extraction runs.
func TestScrapeNetworkSlotHeldUntilExtractionAdmitted(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	sched := scheduler.New(scheduler.Config{ExtractBudgetBytes: 100})
	p := newRoutingPipeline(t, srv.srv, Options{Scheduler: sched})

	// Any body weighs at least 64 bytes per byte, so holding 10 bytes takes the whole 100-byte budget.
	hold, err := sched.AcquireExtract(context.Background(), 10, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() error = %v", err)
	}
	extracting := make(chan scheduler.Stats, 1)
	p.extractDocument = func(ctx context.Context, doc extract.Document, opts extract.Options) (*extract.Result, error) {
		extracting <- sched.Stats()
		return extract.Extract(ctx, doc, opts)
	}

	done := make(chan error, 1)
	go func() {
		_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page", TimeoutMs: 10000})
		done <- err
	}()

	// While the budget is held, the request's host slot is the only thing in use, and it must stay held.
	awaitStats(t, sched, func(st scheduler.Stats) bool { return st.ActiveHTTP == 1 })
	requireStatsFor(t, sched, 200*time.Millisecond, func(st scheduler.Stats) bool {
		return st.ActiveHTTP == 1 && st.ActiveHosts == 1 && st.WaitingHTTP == 0 && st.WaitingBrowser == 0
	})
	select {
	case <-extracting:
		t.Fatal("extraction started while the budget is held")
	default:
	}

	hold()
	if err := <-done; err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	// Extraction ran after admission, so the host slot had already been released.
	if st := <-extracting; st.ActiveHTTP != 0 || st.ActiveHosts != 0 {
		t.Fatalf("stats during extraction = %+v, want no active HTTP slot and no active host", st)
	}
	requireSchedulerIdle(t, sched)
}

// TestScrapeExtractionWaitBoundedByRequestDeadline checks that a downloaded body waits for the extraction budget until
// the request deadline rather than the queue timeout, and that the expiry is QUEUE_TIMEOUT.
func TestScrapeExtractionWaitBoundedByRequestDeadline(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	sched := scheduler.New(scheduler.Config{ExtractBudgetBytes: 100})
	p := newRoutingPipeline(t, srv.srv, Options{Scheduler: sched})

	hold, err := sched.AcquireExtract(context.Background(), 10, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() error = %v", err)
	}
	// A 1000 ms request has a 400 ms queue timeout, so a wait that ended at the queue timeout would return early.
	start := time.Now()
	_, err = p.Scrape(context.Background(), Request{URL: "http://ok.test/page", TimeoutMs: 1000})
	elapsed := time.Since(start)
	hold()

	requireCode(t, err, rcerr.CodeQueueTimeout)
	var rc *rcerr.Error
	if !errors.As(err, &rc) || rc.Message != "timed out waiting for extraction budget" {
		t.Fatalf("error = %v, want the extraction budget message", err)
	}
	if elapsed < 700*time.Millisecond {
		t.Fatalf("extraction wait ended after %v, want it to run to the 1 s request deadline", elapsed)
	}
	requireSchedulerIdle(t, sched)
}

// TestScrapeExtractionWaitCancelled cancels a scrape while its downloaded body waits for the extraction budget. The
// caller gets context.Canceled and the host slot is released.
func TestScrapeExtractionWaitCancelled(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	sched := scheduler.New(scheduler.Config{ExtractBudgetBytes: 100})
	p := newRoutingPipeline(t, srv.srv, Options{Scheduler: sched})

	hold, err := sched.AcquireExtract(context.Background(), 10, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.Scrape(ctx, Request{URL: "http://ok.test/page", TimeoutMs: 10000})
		done <- err
	}()
	awaitStats(t, sched, func(st scheduler.Stats) bool { return st.ActiveHTTP == 1 })
	requireStatsFor(t, sched, 200*time.Millisecond, func(st scheduler.Stats) bool {
		return st.ActiveHTTP == 1 && st.ActiveHosts == 1
	})

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Scrape() error = %v, want context.Canceled", err)
	}
	// The test's own extraction hold is released before the idle check, which covers every scheduler counter.
	hold()
	requireSchedulerIdle(t, sched)
}

// TestScrapeReleasesSlotsOnEveryPath runs each outcome of the Tier 1 and Tier 2 paths against a scheduler with one slot
// of every kind. Every scenario must leave no slot or waiter behind, and a plain scrape must be admitted afterwards.
func TestScrapeReleasesSlotsOnEveryPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		req      Request
		renderer *fakeRenderer
		// hold, when set, takes scheduler capacity before the scrape and returns the function that gives it back.
		hold     func(t *testing.T, sched *scheduler.Scheduler) func()
		wantCode rcerr.Code
	}{
		{
			name: "static page",
			req:  Request{URL: "http://ok.test/page"},
		},
		{
			name:     "escalated spa shell",
			req:      Request{URL: "http://ok.test/spa"},
			renderer: &fakeRenderer{},
		},
		{
			name:     "forced browser",
			req:      Request{URL: "http://ok.test/page", Render: RenderBrowser},
			renderer: &fakeRenderer{},
		},
		{
			name:     "fetch refused",
			req:      Request{URL: "http://private.test/page"},
			wantCode: rcerr.CodeSSRFBlocked,
		},
		{
			name:     "fetch times out",
			req:      Request{URL: "http://ok.test/slow", TimeoutMs: 200},
			wantCode: rcerr.CodeUpstreamTimeout,
		},
		{
			name: "render fails",
			req:  Request{URL: "http://ok.test/spa"},
			renderer: &fakeRenderer{render: func(context.Context, RenderRequest) (*RenderResult, error) {
				return nil, rcerr.New(rcerr.CodeFetchFailed, "render failed")
			}},
			wantCode: rcerr.CodeFetchFailed,
		},
		{
			name:     "challenge persists after the browser",
			req:      Request{URL: "http://ok.test/challenge"},
			renderer: &fakeRenderer{render: challengeRender},
			wantCode: rcerr.CodeChallengeBlocked,
		},
		{
			name: "extraction budget wait expires",
			req:  Request{URL: "http://ok.test/page", TimeoutMs: 300},
			hold: func(t *testing.T, sched *scheduler.Scheduler) func() {
				release, err := sched.AcquireExtract(context.Background(), 10, 0)
				if err != nil {
					t.Fatalf("AcquireExtract() error = %v", err)
				}
				return release
			},
			wantCode: rcerr.CodeQueueTimeout,
		},
		{
			name:     "browser slot wait expires on escalation",
			req:      Request{URL: "http://ok.test/spa", TimeoutMs: 500},
			renderer: &fakeRenderer{},
			hold: func(t *testing.T, sched *scheduler.Scheduler) func() {
				slot, err := sched.Acquire(context.Background(), scheduler.ClassBrowser, "held.test", 0)
				if err != nil {
					t.Fatalf("Acquire(browser) error = %v", err)
				}
				return slot.Release
			},
			wantCode: rcerr.CodeQueueTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := newSite(t)
			sched := scheduler.New(scheduler.Config{MaxHTTP: 1, MaxBrowser: 1, MaxPerHost: 1, ExtractBudgetBytes: 100})
			opts := Options{Scheduler: sched}
			if tt.renderer != nil {
				opts.Renderer = tt.renderer
			}
			p := newRoutingPipeline(t, srv.srv, opts)

			var give func()
			if tt.hold != nil {
				give = tt.hold(t, sched)
			}
			_, err := p.Scrape(context.Background(), tt.req)
			if give != nil {
				give()
			}
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
			} else if err != nil {
				t.Fatalf("Scrape() error = %v", err)
			}
			requireSchedulerIdle(t, sched)

			if _, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page"}); err != nil {
				t.Fatalf("follow-up scrape error = %v, want it admitted with the single slots free", err)
			}
			requireSchedulerIdle(t, sched)
		})
	}
}

// TestScrapeEscalationKeepsHostSlot checks that an escalated render keeps the per-host slot of its request. The second
// request to the host waits for that slot while the shell is still being fetched, so it is queued before the escalation
// switches class. A render that gave up the host slot would hand it to that waiter, which would fetch while the render
// is still running.
func TestScrapeEscalationKeepsHostSlot(t *testing.T) {
	t.Parallel()

	var (
		gateHits  atomic.Int64
		shellHeld = make(chan struct{}, 1)
		shellGate = make(chan struct{})
		openShell = sync.OnceFunc(func() { close(shellGate) })
		pageGate  = make(chan struct{})
		openPage  = sync.OnceFunc(func() { close(pageGate) })
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/spa-held", func(w http.ResponseWriter, r *http.Request) {
		shellHeld <- struct{}{}
		select {
		case <-shellGate:
			writeHTML(w, http.StatusOK, spaShellPage)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/gate", func(w http.ResponseWriter, r *http.Request) {
		gateHits.Add(1)
		select {
		case <-pageGate:
			writeHTML(w, http.StatusOK, articlePage)
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(openShell)
	t.Cleanup(openPage)

	sched := scheduler.New(scheduler.Config{MaxPerHost: 1, MaxBrowser: 1})
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(openGate)
	renderer := &fakeRenderer{render: gatedRender(entered, gate, articleRender)}
	p := newRoutingPipeline(t, srv, Options{Renderer: renderer, Scheduler: sched})

	spaErr := make(chan error, 1)
	go func() {
		_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/spa-held"})
		spaErr <- err
	}()
	awaitSignal(t, shellHeld, 1, "shell fetch")

	gateErr := make(chan error, 1)
	go func() {
		_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/gate"})
		gateErr <- err
	}()
	// Give the second request time to queue on the host slot that the shell fetch holds.
	time.Sleep(100 * time.Millisecond)
	openShell()

	awaitSignal(t, entered, 1, "render")
	end := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(end) {
		if got := gateHits.Load(); got != 0 {
			t.Fatalf("second request fetched during the render (%d hits), want none until the render finishes", got)
		}
		time.Sleep(5 * time.Millisecond)
	}

	openGate()
	if err := <-spaErr; err != nil {
		t.Fatalf("escalated scrape error = %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for gateHits.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("second request did not fetch after the render finished")
		}
		time.Sleep(time.Millisecond)
	}
	openPage()
	if err := <-gateErr; err != nil {
		t.Fatalf("second scrape error = %v", err)
	}
	requireSchedulerIdle(t, sched)
}

// TestScrapeResidentBodiesBoundedByHTTPSlots holds the whole extraction budget while 24 large pages are requested.
// A downloaded body holds its HTTP slot until its extraction weight is acquired, so no more than MaxHTTP bodies can be
// downloaded and waiting at once. Before that rule, every page was downloaded and waited.
func TestScrapeResidentBodiesBoundedByHTTPSlots(t *testing.T) {
	t.Parallel()

	const (
		pages    = 24
		maxHTTP  = 4
		bodySize = 256 << 10
	)
	var served atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) {
		served.Add(1)
		writeHTML(w, http.StatusOK, largePage(bodySize))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// A body of bodySize bytes weighs 64 times that, which is the whole budget, so one body at a time is admitted.
	sched := scheduler.New(scheduler.Config{MaxHTTP: maxHTTP, MaxPerHost: pages, ExtractBudgetBytes: 64 * bodySize})
	p := newRoutingPipeline(t, srv, Options{Scheduler: sched})

	hold, err := sched.AcquireExtract(context.Background(), bodySize, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() error = %v", err)
	}
	results := make(chan error, pages)
	for i := range pages {
		go func() {
			_, err := p.Scrape(context.Background(), Request{URL: fmt.Sprintf("http://ok.test/big?i=%d", i)})
			results <- err
		}()
	}

	// With the budget held no body leaves the pipeline. Every request that reached the server holds an HTTP slot for
	// its body, so the requests that reach the server are the downloaded bodies waiting for extraction.
	awaitSettled(t, &served, maxHTTP, 200*time.Millisecond)
	if got := served.Load(); got > maxHTTP {
		t.Fatalf("bodies downloaded and waiting for extraction = %d, want at most MaxHTTP %d", got, maxHTTP)
	}

	hold()
	for range pages {
		if err := <-results; err != nil {
			t.Fatalf("Scrape() error = %v", err)
		}
	}
	requireSchedulerIdle(t, sched)
}

// TestScrapeGauges checks the gauge values a status endpoint reads from a Pipeline.
func TestScrapeGauges(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	renderer := &fakeRenderer{running: true}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer})

	if _, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/page"}); err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	lim := p.Scheduler().Limits()
	want := metrics.Gauges{MaxHTTP: lim.MaxHTTP, MaxBrowser: lim.MaxBrowser, BrowserRunning: true}
	if got := p.Gauges(); got != want {
		t.Fatalf("Gauges() = %+v, want %+v", got, want)
	}
}

// BenchmarkStormLargePages runs a storm of 60 distinct 2 MiB HTML pages per iteration under the default extraction
// budget. It reports the GC cycles per storm and the peak heap in use, sampled every 10 ms. It asserts nothing: GOMEMLIMIT
// and GOGC are set from the environment to compare memory limits.
func BenchmarkStormLargePages(b *testing.B) {
	const (
		pages    = 60
		maxHTTP  = 32
		bodySize = 2 << 20
	)
	body := largePage(bodySize)
	mux := http.NewServeMux()
	mux.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusOK, body)
	})
	srv := httptest.NewServer(mux)
	b.Cleanup(srv.Close)

	f, err := fetcher.New(fetcher.Options{AllowPrivate: true})
	if err != nil {
		b.Fatalf("fetcher.New: %v", err)
	}
	b.Cleanup(f.Close)
	// MaxPerHost is raised to MaxHTTP, because every page is on one host and the per-host cap would otherwise bind first.
	p := NewWithOptions(Options{
		Fetcher:   f,
		Scheduler: scheduler.New(scheduler.Config{MaxHTTP: maxHTTP, MaxPerHost: maxHTTP}),
	})

	stop := make(chan struct{})
	peakCh := make(chan uint64, 1)
	go func() {
		var m runtime.MemStats
		var peak uint64
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapInuse)
			select {
			case <-stop:
				peakCh <- peak
				return
			case <-ticker.C:
			}
		}
	}()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	b.ResetTimer()
	for i := range b.N {
		var wg sync.WaitGroup
		errs := make(chan error, pages)
		for k := range pages {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := p.Scrape(context.Background(), Request{URL: fmt.Sprintf("%s/big?i=%d-%d", srv.URL, i, k)})
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				b.Fatalf("scrape error = %v", err)
			}
		}
	}
	b.StopTimer()
	runtime.ReadMemStats(&after)
	close(stop)
	peak := <-peakCh

	b.ReportMetric(float64(after.NumGC-before.NumGC)/float64(b.N), "gc-cycles/op")
	b.ReportMetric(float64(peak), "peak-heap-inuse-bytes")
}
