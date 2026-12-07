package fetcher

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countingSender answers every request with an empty 200 response and counts Close calls.
type countingSender struct {
	closes *atomic.Int32
}

// Do returns an empty response.
func (s countingSender) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
}

// Close counts the call.
func (s countingSender) Close() {
	s.closes.Add(1)
}

// newCountingPool returns an originPool whose senders share one close counter.
func newCountingPool(closes *atomic.Int32) *originPool {
	return newOriginPool(func() (sender, error) {
		return countingSender{closes: closes}, nil
	})
}

// getOrigin sends one GET to origin and returns the response, which the caller must close.
func getOrigin(t *testing.T, p *originPool, origin string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, origin+"/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := p.Do(req) //nolint:bodyclose // Each caller closes the returned body.
	if err != nil {
		t.Fatalf("Do(%s): %v", origin, err)
	}
	return resp
}

func TestOriginPoolClosesIdleOriginAfterTimeout(t *testing.T) {
	t.Parallel()

	var closes atomic.Int32
	p := newCountingPool(&closes)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }

	_ = getOrigin(t, p, "https://a.example.test").Body.Close()
	now = now.Add(stdIdleTimeout + time.Second)
	_ = getOrigin(t, p, "https://b.example.test").Body.Close()

	if got := closes.Load(); got != 1 {
		t.Fatalf("closes = %d after idle origin a was evicted, want 1", got)
	}
	if len(p.entries) != 1 {
		t.Fatalf("entries = %d, want 1 (origin b only)", len(p.entries))
	}
}

func TestOriginPoolBoundsEntriesPreferringIdle(t *testing.T) {
	t.Parallel()

	var closes atomic.Int32
	p := newCountingPool(&closes)
	// Nanosecond steps keep every entry far inside stdIdleTimeout, so only LRU eviction runs.
	tick := 0
	p.now = func() time.Time {
		tick++
		return time.Unix(0, int64(tick))
	}

	const extra = 10
	for i := range maxOriginClients + extra {
		_ = getOrigin(t, p, "https://h"+strconv.Itoa(i)+".example.test").Body.Close()
	}

	if len(p.entries) != maxOriginClients {
		t.Fatalf("entries = %d, want %d", len(p.entries), maxOriginClients)
	}
	if got := closes.Load(); got != extra {
		t.Fatalf("closes = %d, want %d", got, extra)
	}
}

func TestOriginPoolDefersCloseOfEvictedOriginUntilBodyCloses(t *testing.T) {
	t.Parallel()

	var closes atomic.Int32
	p := newCountingPool(&closes)
	// Nanosecond steps keep every entry far inside stdIdleTimeout, so only LRU eviction runs.
	tick := 0
	p.now = func() time.Time {
		tick++
		return time.Unix(0, int64(tick))
	}

	// Hold every response open so each entry is in use and the new origin must evict an in-use one.
	bodies := make([]io.ReadCloser, 0, maxOriginClients)
	for i := range maxOriginClients {
		bodies = append(bodies, getOrigin(t, p, "https://h"+strconv.Itoa(i)+".example.test").Body) //nolint:bodyclose // Closed below.
	}
	_ = getOrigin(t, p, "https://overflow.example.test").Body.Close()

	if got := closes.Load(); got != 0 {
		t.Fatalf("closes = %d while the evicted origin still has an open body, want 0", got)
	}
	if len(p.entries) != maxOriginClients {
		t.Fatalf("entries = %d, want %d", len(p.entries), maxOriginClients)
	}

	for _, body := range bodies {
		_ = body.Close()
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("closes = %d after all bodies closed, want 1 (the evicted origin only)", got)
	}
}

func TestOriginPoolDoAfterCloseClosesSenderWhenBodyCloses(t *testing.T) {
	t.Parallel()

	var closes atomic.Int32
	p := newCountingPool(&closes)

	_ = getOrigin(t, p, "https://a.example.test").Body.Close()
	p.Close()
	if got := closes.Load(); got != 1 {
		t.Fatalf("closes = %d after Close, want 1 (origin a only)", got)
	}

	body := getOrigin(t, p, "https://b.example.test").Body
	if len(p.entries) != 0 {
		t.Fatalf("entries = %d after Do on a closed pool, want 0", len(p.entries))
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("closes = %d while the post-Close response is open, want 1", got)
	}

	_ = body.Close()
	if got := closes.Load(); got != 2 {
		t.Fatalf("closes = %d after the post-Close body closed, want 2", got)
	}
}

// gatedSender answers only after gate is closed, with a body that counts its closes.
type gatedSender struct {
	gate       <-chan struct{}
	bodyCloses *atomic.Int32
	closes     *atomic.Int32
}

// Do waits for the gate, then returns an empty response with a counting body.
func (s gatedSender) Do(*http.Request) (*http.Response, error) {
	<-s.gate
	return &http.Response{StatusCode: http.StatusOK, Body: countingBody{closes: s.bodyCloses}}, nil
}

// Close counts the call.
func (s gatedSender) Close() {
	s.closes.Add(1)
}

// countingBody is an empty response body that counts its Close calls.
type countingBody struct {
	closes *atomic.Int32
}

// Read reports the end of the body.
func (b countingBody) Read([]byte) (int, error) {
	return 0, io.EOF
}

// Close counts the call.
func (b countingBody) Close() error {
	b.closes.Add(1)
	return nil
}

// waitForCount polls count until it equals want, failing the test after five seconds.
func waitForCount(t *testing.T, count *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for count.Load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("count = %d, want %d", count.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOriginPoolDoCancelClosesLateResponseOnce(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	var bodyCloses, senderCloses atomic.Int32
	p := newOriginPool(func() (sender, error) {
		return gatedSender{gate: gate, bodyCloses: &bodyCloses, closes: &senderCloses}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://a.example.test/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := p.Do(req) //nolint:bodyclose // Do returns no response on cancellation; the late one is closed by the pool.
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Do error = %v, want context.Canceled", err)
	}
	if resp != nil {
		t.Fatal("Do returned a response after cancellation")
	}

	// The late response still holds the entry, so Close evicts it without closing its sender yet.
	p.Close()
	if got := senderCloses.Load(); got != 0 {
		t.Fatalf("sender closes = %d while the late response is pending, want 0", got)
	}

	close(gate)
	waitForCount(t, &bodyCloses, 1)
	waitForCount(t, &senderCloses, 1)
	if got := bodyCloses.Load(); got != 1 {
		t.Fatalf("late body closes = %d, want 1", got)
	}
}
