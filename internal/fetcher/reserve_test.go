package fetcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

const mib = 1 << 20

// testBudget is a BodyReserver that grants bytes only while the total held stays within capBytes. A request that does
// not fit polls until it does or ctx ends. It records the largest total held and every reservation it granted, and it
// can refuse growth or reservation, or panic on growth.
type testBudget struct {
	capBytes int64
	// failReserve and failGrow, when set, are returned by every Reserve and Grow call.
	failReserve error
	failGrow    error
	panicGrow   bool

	mu           sync.Mutex
	held         int64
	maxHeld      int64
	reservations []*testReservation
}

// testReservation is one reservation granted by a testBudget. releases counts Release calls and is guarded by the
// budget's mutex.
type testReservation struct {
	b        *testBudget
	size     int64
	releases int
}

// Reserve grants n bytes, clamped to the budget, once they fit.
func (b *testBudget) Reserve(ctx context.Context, n int64) (BodyReservation, error) {
	if b.failReserve != nil {
		return nil, b.failReserve
	}
	n = min(n, b.capBytes)
	for {
		b.mu.Lock()
		if b.held+n <= b.capBytes {
			b.held += n
			b.maxHeld = max(b.maxHeld, b.held)
			r := &testReservation{b: b, size: n}
			b.reservations = append(b.reservations, r)
			b.mu.Unlock()
			return r, nil
		}
		b.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		time.Sleep(time.Millisecond)
	}
}

// Grow adds extra bytes to the reservation once they fit in the budget.
func (r *testReservation) Grow(ctx context.Context, extra int64) error {
	b := r.b
	if b.failGrow != nil {
		return b.failGrow
	}
	if b.panicGrow {
		panic("grow boom")
	}
	for {
		b.mu.Lock()
		if b.held+extra <= b.capBytes {
			b.held += extra
			r.size += extra
			b.maxHeld = max(b.maxHeld, b.held)
			b.mu.Unlock()
			return nil
		}
		b.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}

// Release gives the reserved bytes back. Only the first call changes the held total, and every call is counted.
func (r *testReservation) Release() {
	b := r.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.releases == 0 {
		b.held -= r.size
	}
	r.releases++
}

// snapshot returns the held total, the largest total held, and the granted reservations.
func (b *testBudget) snapshot() (held, maxHeld int64, reservations []*testReservation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held, b.maxHeld, append([]*testReservation(nil), b.reservations...)
}

// requireReleasedOnce fails the test unless every reservation was released exactly once and nothing is held.
func requireReleasedOnce(t *testing.T, b *testBudget) {
	t.Helper()
	held, _, reservations := b.snapshot()
	if held != 0 {
		t.Fatalf("held = %d bytes after the fetch, want 0", held)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, r := range reservations {
		if r.releases != 1 {
			t.Fatalf("reservation %d released %d times, want exactly once", i, r.releases)
		}
	}
}

// newBudgetFetcher returns a fetcher that charges b for every body and caps bodies at maxBody bytes (0 keeps the
// default).
func newBudgetFetcher(t *testing.T, b *testBudget, maxBody int64) *Fetcher {
	t.Helper()
	return newTestFetcher(t, "std", Options{AllowPrivate: true, BodyReserver: b, MaxBodyBytes: maxBody})
}

// eventually polls cond for up to 5 seconds and fails the test when it never holds.
func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestFetchBodyBudgetNeverExceedsCap fetches 24 concurrent 1 MiB bodies, half with a known Content-Length and half
// chunked, through a 6 MiB budget. The total held never passes the budget, and every body arrives intact.
func TestFetchBodyBudgetNeverExceedsCap(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := bytes.Repeat([]byte("x"), mib)
		w.Header().Set("Content-Type", "text/plain")
		if r.URL.Query().Get("framing") == "known" {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		} else {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	b := &testBudget{capBytes: 6 * mib}
	f := newBudgetFetcher(t, b, 0)
	errs := make(chan error, 24)
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			framing := "known"
			if i%2 == 0 {
				framing = "chunked"
			}
			resp, err := f.Fetch(context.Background(), Request{URL: fmt.Sprintf("%s/?framing=%s&i=%d", srv.URL, framing, i)})
			if err != nil {
				errs <- err
				return
			}
			defer resp.Release()
			if len(resp.Body) != mib {
				errs <- fmt.Errorf("body %d bytes, want %d", len(resp.Body), mib)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	_, maxHeld, _ := b.snapshot()
	if maxHeld > 6*mib {
		t.Fatalf("largest total held = %d bytes, want at most the 6 MiB budget", maxHeld)
	}
	requireReleasedOnce(t, b)
}

// TestFetchReservesDeclaredLength checks the first reservation: the Content-Length of an identity body capped at the
// body limit, and 2 MiB for a body whose size is not known.
func TestFetchReservesDeclaredLength(t *testing.T) {
	t.Parallel()

	const bodySize = 100 << 10
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := bytes.Repeat([]byte("y"), bodySize)
		w.Header().Set("Content-Type", "text/plain")
		if r.URL.Query().Get("framing") == "chunked" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	tests := []struct {
		name      string
		framing   string
		maxBody   int64
		wantFirst int64
	}{
		{name: "known length reserves its size", framing: "known", wantFirst: bodySize},
		{name: "known length above the limit reserves the limit", framing: "known", maxBody: 4 << 10, wantFirst: 4 << 10},
		{name: "unknown length reserves 2 MiB", framing: "chunked", wantFirst: 2 * mib},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			b := &testBudget{capBytes: 16 * mib}
			f := newBudgetFetcher(t, b, tt.maxBody)
			resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/?framing=" + tt.framing})
			if tt.maxBody != 0 {
				requireCode(t, err, rcerr.CodeBodyTooLarge)
			} else if err != nil {
				t.Fatalf("Fetch: %v", err)
			} else {
				resp.Release()
			}
			_, _, reservations := b.snapshot()
			if len(reservations) == 0 {
				t.Fatal("no reservation was granted")
			}
			if got := reservations[0].size; tt.maxBody == 0 && got != tt.wantFirst {
				t.Fatalf("first reservation = %d bytes, want %d", got, tt.wantFirst)
			}
			requireReleasedOnce(t, b)
		})
	}
}

// TestFetchOversizedBodyFailsAtOnceWhenBudgetBusy checks that an identity body whose Content-Length exceeds the limit
// fails with BODY_TOO_LARGE at once while the budget is busy. The read reaches the limit and one byte past it, and that
// byte needs no reservation. A growth past the limit would wait for the 3 MiB held elsewhere until the request timeout.
func TestFetchOversizedBodyFailsAtOnceWhenBudgetBusy(t *testing.T) {
	t.Parallel()

	const declared = 2 * mib
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(declared))
		_, _ = w.Write(bytes.Repeat([]byte("o"), declared))
	}))
	t.Cleanup(srv.Close)

	b := &testBudget{capBytes: 4 * mib}
	held, err := b.Reserve(context.Background(), 3*mib)
	if err != nil {
		t.Fatalf("Reserve(3 MiB) error = %v", err)
	}
	defer held.Release()

	f := newBudgetFetcher(t, b, mib)
	start := time.Now()
	_, err = f.Fetch(context.Background(), Request{URL: srv.URL + "/", Timeout: 10 * time.Second})
	requireCode(t, err, rcerr.CodeBodyTooLarge)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("oversized body failed after %v, want BODY_TOO_LARGE at once", elapsed)
	}
}

// TestFetchReleasesReservationOnEveryPath runs each outcome that follows a granted reservation, and checks that the
// reservation is released exactly once. A panic from the budget propagates out of Fetch after the release.
func TestFetchReleasesReservationOnEveryPath(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		switch r.URL.Path {
		case "/error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		case "/large":
			body := bytes.Repeat([]byte("z"), 4<<10)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
		case "/streamed":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = w.Write(bytes.Repeat([]byte("s"), 3*mib))
		default:
			_, _ = w.Write([]byte("hello"))
		}
	}))
	t.Cleanup(srv.Close)

	tests := []struct {
		name     string
		path     string
		budget   *testBudget
		maxBody  int64
		wantCode rcerr.Code
		// wantPanic is set when the budget panics and the panic must reach the caller of Fetch.
		wantPanic bool
		// callerReleases is set when a successful response is returned, and the caller releases it.
		callerReleases bool
	}{
		{name: "success", path: "/", budget: &testBudget{capBytes: 16 * mib}, callerReleases: true},
		{name: "http error status is a response", path: "/error", budget: &testBudget{capBytes: 16 * mib}, callerReleases: true},
		{name: "body too large", path: "/large", budget: &testBudget{capBytes: 16 * mib}, maxBody: 1 << 10, wantCode: rcerr.CodeBodyTooLarge},
		{name: "growth refused", path: "/streamed", budget: &testBudget{capBytes: 16 * mib, failGrow: errors.New("refused")}, wantCode: rcerr.CodeQueueTimeout},
		{name: "growth panics", path: "/streamed", budget: &testBudget{capBytes: 16 * mib, panicGrow: true}, wantPanic: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newBudgetFetcher(t, tt.budget, tt.maxBody)
			var (
				resp *Response
				err  error
			)
			panicked := func() (panicked bool) {
				defer func() {
					if r := recover(); r != nil {
						panicked = true
					}
				}()
				resp, err = f.Fetch(context.Background(), Request{URL: srv.URL + tt.path})
				return false
			}()
			if panicked != tt.wantPanic {
				t.Fatalf("Fetch panicked = %t, want %t", panicked, tt.wantPanic)
			}
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
			} else if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if tt.callerReleases {
				resp.Release()
				resp.Release()
			}
			requireReleasedOnce(t, tt.budget)
		})
	}
}

// TestFetchReservationRefusedIsQueueTimeout checks that a refused reservation fails the fetch with QUEUE_TIMEOUT before
// any body is read.
func TestFetchReservationRefusedIsQueueTimeout(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(srv.Close)

	b := &testBudget{capBytes: 16 * mib, failReserve: errors.New("refused")}
	f := newBudgetFetcher(t, b, 0)
	_, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/"})
	requireCode(t, err, rcerr.CodeQueueTimeout)
	if _, _, reservations := b.snapshot(); len(reservations) != 0 {
		t.Fatalf("%d reservations granted after a refused one, want none", len(reservations))
	}
}

// TestFetchCancelReleasesReservation cancels a fetch whose body is partly read and held open by the server. The
// reservation granted at the headers is released exactly once.
func TestFetchCancelReleasesReservation(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	b := &testBudget{capBytes: 16 * mib}
	f := newBudgetFetcher(t, b, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := f.Fetch(ctx, Request{URL: srv.URL + "/"})
		errCh <- err
	}()

	eventually(t, func() bool {
		_, _, reservations := b.snapshot()
		return len(reservations) == 1
	})
	cancel()
	if err := <-errCh; err == nil {
		t.Fatal("Fetch error = nil after cancel, want an error")
	}
	requireReleasedOnce(t, b)
}

// TestFetchWithoutReserverReleaseIsNoop checks that a fetcher without a BodyReserver returns a Release that may be
// called any number of times.
func TestFetchWithoutReserverReleaseIsNoop(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(srv.Close)

	f := newTestFetcher(t, "std", Options{AllowPrivate: true})
	resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if resp.Release == nil {
		t.Fatal("Release = nil, want a no-op function")
	}
	resp.Release()
	resp.Release()
}
