package pipeline

import (
	"context"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/webtile-oss/scrape/internal/metrics"
)

// waitEntered waits until n requests have reached the gated route of s.
func waitEntered(t *testing.T, s *site, n int) {
	t.Helper()
	for i := range n {
		select {
		case <-s.entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("request %d of %d did not reach the site", i+1, n)
		}
	}
}

// indexedOutcome is the result of one scrape of a concurrent batch, tagged with its position.
type indexedOutcome struct {
	index int
	start time.Time
	res   *Result
	err   error
}

// TestScrapeCoalescesIdenticalRequests checks that identical in-flight scrapes share one fetch and that each
// caller gets its own copy with an elapsed time measured from its own start.
func TestScrapeCoalescesIdenticalRequests(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	p := newRoutingPipeline(t, srv.srv, Options{})

	const callers = 20
	ch := make(chan indexedOutcome, callers)
	for i := range callers {
		go func() {
			start := time.Now()
			res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/gate"})
			ch <- indexedOutcome{index: i, start: start, res: res, err: err}
		}()
	}

	waitEntered(t, srv, 1)
	// Callers that are still starting reach the in-flight execution within this window.
	time.Sleep(100 * time.Millisecond)
	releasedAt := time.Now()
	srv.unblock()

	outs := make([]indexedOutcome, callers)
	for range callers {
		o := <-ch
		outs[o.index] = o
	}

	if got := srv.gateHits.Load(); got != 1 {
		t.Fatalf("site hits = %d, want 1 shared fetch", got)
	}
	seen := make(map[*Result]bool, callers)
	for i, o := range outs {
		if o.err != nil {
			t.Fatalf("caller %d error = %v", i, o.err)
		}
		if seen[o.res] {
			t.Fatalf("caller %d shares a *Result with another caller, want a copy", i)
		}
		seen[o.res] = true
		if o.res.Markdown != outs[0].res.Markdown {
			t.Fatalf("caller %d Markdown differs from caller 0", i)
		}
		if want := releasedAt.Sub(o.start).Milliseconds(); o.res.Metadata.ElapsedMs < want {
			t.Fatalf("caller %d ElapsedMs = %d, want at least %d (time from its own start)", i, o.res.Metadata.ElapsedMs, want)
		}
	}
}

// TestScrapeDistinctOptionsDoNotShare checks that requests differing in an output-affecting field each fetch.
func TestScrapeDistinctOptionsDoNotShare(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	p := newRoutingPipeline(t, srv.srv, Options{})

	reqs := []Request{
		{URL: "http://ok.test/gate", MaxChars: 5},
		{URL: "http://ok.test/gate"},
	}
	ch := make(chan indexedOutcome, len(reqs))
	for i, req := range reqs {
		go func() {
			res, err := p.Scrape(context.Background(), req)
			ch <- indexedOutcome{index: i, res: res, err: err}
		}()
	}

	// Both requests must reach the site, so neither joined the other.
	waitEntered(t, srv, len(reqs))
	srv.unblock()

	outs := make([]indexedOutcome, len(reqs))
	for range reqs {
		o := <-ch
		outs[o.index] = o
	}

	if got := srv.gateHits.Load(); got != int64(len(reqs)) {
		t.Fatalf("site hits = %d, want %d", got, len(reqs))
	}
	for i, o := range outs {
		if o.err != nil {
			t.Fatalf("request %d error = %v", i, o.err)
		}
	}
	limited := outs[0].res
	if !limited.Metadata.Truncated || utf8.RuneCountInString(limited.Markdown) != 5 {
		t.Fatalf("maxChars 5 result = truncated %t with %q, want 5 runes", limited.Metadata.Truncated, limited.Markdown)
	}
	if outs[1].res.Metadata.Truncated {
		t.Fatal("default maxChars result is truncated, want the full page")
	}
}

// TestScrapeCoalescesScreenshotModes checks that a full-page and a viewport screenshot of one URL are different renders
// and never share an execution: both renders must start while the first is still held.
func TestScrapeCoalescesScreenshotModes(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	entered := make(chan struct{}, 8)
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(openGate)
	renderer := &fakeRenderer{render: gatedRender(entered, gate, articleRender)}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer})

	reqs := []Request{
		{URL: "http://ok.test/page", Formats: []string{FormatScreenshot}},
		{URL: "http://ok.test/page", Formats: []string{FormatScreenshot}, ScreenshotFullPage: true},
	}
	ch := make(chan indexedOutcome, len(reqs))
	for i, req := range reqs {
		go func() {
			_, err := p.Scrape(context.Background(), req)
			ch <- indexedOutcome{index: i, err: err}
		}()
	}

	awaitSignal(t, entered, len(reqs), "renders")
	openGate()
	for range reqs {
		if o := <-ch; o.err != nil {
			t.Fatalf("request %d error = %v", o.index, o.err)
		}
	}
	if got := renderer.calls.Load(); got != int64(len(reqs)) {
		t.Fatalf("renderer calls = %d, want %d: a full-page and a viewport screenshot must not share a render", got, len(reqs))
	}
}

// TestScrapeCoalescedEscalationCountsOnce checks that five identical callers of one SPA page share one render and that
// the escalation counter records that render once.
func TestScrapeCoalescedEscalationCountsOnce(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	counters := new(metrics.Counters)
	entered := make(chan struct{}, 8)
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(openGate)
	renderer := &fakeRenderer{render: gatedRender(entered, gate, articleRender)}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer, Counters: counters})

	const callers = 5
	ch := make(chan indexedOutcome, callers)
	for i := range callers {
		go func() {
			res, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/spa"})
			ch <- indexedOutcome{index: i, res: res, err: err}
		}()
	}

	awaitSignal(t, entered, 1, "render")
	// Callers that are still starting join the in-flight render within this window.
	time.Sleep(100 * time.Millisecond)
	openGate()
	outs := make([]indexedOutcome, callers)
	for range callers {
		o := <-ch
		outs[o.index] = o
	}

	for i, o := range outs {
		if o.err != nil {
			t.Fatalf("caller %d error = %v", i, o.err)
		}
		if o.res.Metadata.Engine != "browser" {
			t.Fatalf("caller %d engine = %q, want browser", i, o.res.Metadata.Engine)
		}
	}
	if got := renderer.calls.Load(); got != 1 {
		t.Fatalf("renderer calls = %d, want 1 shared render", got)
	}
	snap := counters.Snapshot(metrics.Gauges{})
	if snap.TotalScrapes != callers || snap.TotalEscalations != 1 {
		t.Fatalf("counters scrapes/escalations = %d/%d, want %d/1", snap.TotalScrapes, snap.TotalEscalations, callers)
	}
}

// TestScrapeCoalescedChallengeBlockedCountsOnce checks that five identical callers of one challenge page that persists
// after the browser share one execution, and that the blocked and error counters record that execution once.
func TestScrapeCoalescedChallengeBlockedCountsOnce(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	counters := new(metrics.Counters)
	entered := make(chan struct{}, 8)
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(openGate)
	renderer := &fakeRenderer{render: gatedRender(entered, gate, challengeRender)}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer, Counters: counters})

	const callers = 5
	ch := make(chan indexedOutcome, callers)
	for i := range callers {
		go func() {
			_, err := p.Scrape(context.Background(), Request{URL: "http://ok.test/challenge"})
			ch <- indexedOutcome{index: i, err: err}
		}()
	}

	awaitSignal(t, entered, 1, "render")
	// Callers that are still starting join the in-flight execution within this window.
	time.Sleep(100 * time.Millisecond)
	openGate()
	for range callers {
		o := <-ch
		requireCode(t, o.err, "CHALLENGE_BLOCKED")
	}

	if got := renderer.calls.Load(); got != 1 {
		t.Fatalf("renderer calls = %d, want 1 shared render", got)
	}
	snap := counters.Snapshot(metrics.Gauges{})
	if snap.TotalScrapes != callers || snap.TotalEscalations != 1 || snap.TotalBlocked != 1 || snap.TotalErrors != 1 {
		t.Fatalf("counters scrapes/escalations/blocked/errors = %d/%d/%d/%d, want %d/1/1/1",
			snap.TotalScrapes, snap.TotalEscalations, snap.TotalBlocked, snap.TotalErrors, callers)
	}
}
