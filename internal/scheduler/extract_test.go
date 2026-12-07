package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// extractQueueLen returns the number of requests waiting for extraction budget.
func extractQueueLen(s *Scheduler) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.extractQueue.size
}

// extractUsedBytes returns the extraction weight currently admitted.
func extractUsedBytes(s *Scheduler) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.extractUsed
}

func TestExtractWeight(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		budget    int64
		bodyBytes int64
		want      int64
	}{
		{name: "zero body weighs one byte", budget: 1000, bodyBytes: 0, want: 65},
		{name: "negative body weighs one byte", budget: 1000, bodyBytes: -5, want: 65},
		{name: "small body scales", budget: 1000, bodyBytes: 10, want: 650},
		{name: "largest unclamped body", budget: 1000, bodyBytes: 15, want: 975},
		{name: "first clamped body", budget: 1000, bodyBytes: 16, want: 1000},
		{name: "huge body clamps to budget", budget: 1000, bodyBytes: math.MaxInt64, want: 1000},
		{name: "body at the parse cap", budget: 1 << 40, bodyBytes: 2 << 20, want: (64 * (2 << 20)) + (2 << 20)},
		{name: "body above the parse cap adds only its size", budget: 1 << 40, bodyBytes: 3 << 20, want: (64 * (2 << 20)) + (3 << 20)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(Config{ExtractBudgetBytes: tt.budget, ExtractWeight: 64})
			if got := s.extractWeight(tt.bodyBytes); got != tt.want {
				t.Fatalf("extractWeight(%d) = %d, want %d", tt.bodyBytes, got, tt.want)
			}
		})
	}
}

func TestAcquireExtractFIFOFairness(t *testing.T) {
	t.Parallel()
	// ExtractWeight 1 makes a body of n bytes weigh 2n, so the sizes below give weights 50, 100 and 10.
	s := New(Config{ExtractBudgetBytes: 100, ExtractWeight: 1, MaxExtract: 8})
	ctx := context.Background()

	hold, err := s.AcquireExtract(ctx, 25, 0)
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		name    string
		release func()
		err     error
	}
	results := make(chan result, 2)
	acquire := func(name string, bodyBytes int64) {
		release, err := s.AcquireExtract(ctx, bodyBytes, 5*time.Second)
		results <- result{name, release, err}
	}

	go acquire("big", 50)
	waitUntil(t, func() bool { return extractQueueLen(s) == 1 })
	go acquire("small", 5)
	waitUntil(t, func() bool { return extractQueueLen(s) == 2 })

	// Weight 10 fits in the 50 free, but the big waiter at the head must not be bypassed.
	select {
	case r := <-results:
		t.Fatalf("%s admitted ahead of the FIFO head", r.name)
	case <-time.After(50 * time.Millisecond):
	}

	hold()
	big := <-results
	if big.name != "big" || big.err != nil {
		t.Fatalf("first admitted = %q (err %v), want big", big.name, big.err)
	}
	select {
	case r := <-results:
		t.Fatalf("%s admitted while big holds the whole budget", r.name)
	case <-time.After(50 * time.Millisecond):
	}

	big.release()
	small := <-results
	if small.name != "small" || small.err != nil {
		t.Fatalf("second admitted = %q (err %v), want small", small.name, small.err)
	}
	small.release()
	if n := extractQueueLen(s); n != 0 {
		t.Fatalf("queue length = %d after all released, want 0", n)
	}
	if used := extractUsedBytes(s); used != 0 {
		t.Fatalf("used = %d after all released, want 0", used)
	}
}

func TestAcquireExtractPartialReleaseKeepsHeadOfLine(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 100, ExtractWeight: 1, MaxExtract: 8})
	ctx := context.Background()

	// Each hold weighs 30, so 40 is free after both are taken.
	hold1, err := s.AcquireExtract(ctx, 15, 0)
	if err != nil {
		t.Fatal(err)
	}
	hold2, err := s.AcquireExtract(ctx, 15, 0)
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		name    string
		release func()
		err     error
	}
	results := make(chan result, 2)
	acquire := func(name string, bodyBytes int64) {
		release, err := s.AcquireExtract(ctx, bodyBytes, 5*time.Second)
		results <- result{name, release, err}
	}

	// The head weighs 80 and the small waiter 10.
	go acquire("head", 40)
	waitUntil(t, func() bool { return extractQueueLen(s) == 1 })
	go acquire("small", 5)
	waitUntil(t, func() bool { return extractQueueLen(s) == 2 })

	// 70 is free after the first partial release. The head needs 80, so it still does not fit, and the small
	// waiter behind it, which would fit, must not be admitted.
	hold1()
	select {
	case r := <-results:
		t.Fatalf("%s admitted while the head of the queue does not fit", r.name)
	case <-time.After(50 * time.Millisecond):
	}

	// Once the budget frees, the head and then the small waiter are admitted by one grant pass. Their goroutines
	// may report in either order, so only the admitted set is checked here.
	hold2()
	admitted := map[string]bool{}
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatalf("%s not admitted after the head fits: %v", r.name, r.err)
		}
		admitted[r.name] = true
		r.release()
	}
	if !admitted["head"] || !admitted["small"] {
		t.Fatalf("admitted = %v, want head and small", admitted)
	}
	if used := extractUsedBytes(s); used != 0 {
		t.Fatalf("used = %d after all released, want 0", used)
	}
}

func TestAcquireExtractOversizedBodyTakesBudget(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 100, ExtractWeight: 64, MaxExtract: 8})
	ctx := context.Background()

	whole, err := s.AcquireExtract(ctx, math.MaxInt64, 0)
	if err != nil {
		t.Fatalf("oversized body not admitted: %v", err)
	}
	_, err = s.AcquireExtract(ctx, 1, 10*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)
	whole()

	small, err := s.AcquireExtract(ctx, 1, 0)
	if err != nil {
		t.Fatalf("budget not restored after oversized release: %v", err)
	}
	small()
}

func TestAcquireExtractTimeout(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 10, ExtractWeight: 1, MaxExtract: 8})
	ctx := context.Background()

	// A 5-byte body weighs 10, the whole budget.
	hold, err := s.AcquireExtract(ctx, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AcquireExtract(ctx, 1, 20*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)
	if n := extractQueueLen(s); n != 0 {
		t.Fatalf("queue length = %d after timeout, want 0", n)
	}
	hold()

	next, err := s.AcquireExtract(ctx, 1, 0)
	if err != nil {
		t.Fatalf("waiter left a reservation behind: %v", err)
	}
	next()
}

func TestAcquireExtractCancelRemovesWaiter(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 10, ExtractWeight: 1, MaxExtract: 8})
	hold, err := s.AcquireExtract(context.Background(), 5, 0)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := s.AcquireExtract(ctx, 1, 0)
		errCh <- err
	}()
	waitUntil(t, func() bool { return extractQueueLen(s) == 1 })

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled unchanged", err)
	}
	if n := extractQueueLen(s); n != 0 {
		t.Fatalf("queue length = %d after cancel, want 0", n)
	}
	hold()
	if used := extractUsedBytes(s); used != 0 {
		t.Fatalf("used = %d after release, want 0", used)
	}
}

func TestAcquireExtractReleaseIdempotent(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 10, ExtractWeight: 1, MaxExtract: 8})
	ctx := context.Background()

	release, err := s.AcquireExtract(ctx, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	if used := extractUsedBytes(s); used != 0 {
		t.Fatalf("used = %d after double release, want 0", used)
	}
	if st := s.Stats(); st.ActiveExtract != 0 {
		t.Fatalf("active extractions = %d after double release, want 0", st.ActiveExtract)
	}
	full, err := s.AcquireExtract(ctx, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AcquireExtract(ctx, 1, 10*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)
	full()
}

// TestAcquireExtractAbandonAdmitsNextWaiter holds weight 50 of a 100 budget, queues a waiter for weight 100 and then
// one for weight 10, and cancels the first. The second fits in the free 50 and must be admitted with no other release.
func TestAcquireExtractAbandonAdmitsNextWaiter(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 100, ExtractWeight: 1, MaxExtract: 8})
	hold, err := s.AcquireExtract(context.Background(), 25, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()

	bigCtx, cancelBig := context.WithCancel(context.Background())
	defer cancelBig()
	bigErr := make(chan error, 1)
	go func() {
		_, err := s.AcquireExtract(bigCtx, 50, 0)
		bigErr <- err
	}()
	waitUntil(t, func() bool { return extractQueueLen(s) == 1 })

	smallCtx, cancelSmall := context.WithCancel(context.Background())
	defer cancelSmall()
	smallErr := make(chan error, 1)
	go func() {
		release, err := s.AcquireExtract(smallCtx, 5, 0)
		if err == nil {
			release()
		}
		smallErr <- err
	}()
	waitUntil(t, func() bool { return extractQueueLen(s) == 2 })

	cancelBig()
	if err := <-bigErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("big waiter error = %v, want context.Canceled", err)
	}
	select {
	case err := <-smallErr:
		if err != nil {
			t.Fatalf("small waiter not admitted after the head left: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("small waiter not admitted after the head left")
	}
}

// TestAbandonGrantedExtractWaiterReturnsWeightAndSlot grants a queued waiter through a release and then abandons it,
// as a caller does when its context ends in the same instant. The abandon must return the weight and the slot, so
// that the waiter behind it is admitted. Deleting the weight or slot return in abandonExtract fails this test.
func TestAbandonGrantedExtractWaiterReturnsWeightAndSlot(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 100, ExtractWeight: 1, MaxExtract: 8})
	ctx := context.Background()

	hold, err := s.AcquireExtract(ctx, 25, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The waiter weighs 80, which does not fit beside the 50 held, so it is queued directly.
	w := &waiter{weight: 80, ready: make(chan struct{})}
	s.mu.Lock()
	s.extractQueue.pushBack(w)
	s.mu.Unlock()

	hold()
	select {
	case <-w.ready:
	default:
		t.Fatal("releasing the held weight did not grant the queued waiter")
	}
	if st := s.Stats(); st.ExtractUsed != 80 || st.ActiveExtract != 1 {
		t.Fatalf("stats after grant = %+v, want used 80 and one active", st)
	}

	// The next waiter weighs 30, which does not fit beside the granted 80, so it queues behind it.
	nextErr := make(chan error, 1)
	go func() {
		release, err := s.AcquireExtract(ctx, 15, 2*time.Second)
		if err == nil {
			release()
		}
		nextErr <- err
	}()
	waitUntil(t, func() bool { return extractQueueLen(s) == 1 })

	if err := s.abandonExtract(w, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandonExtract() = %v, want context.Canceled unchanged", err)
	}
	if err := <-nextErr; err != nil {
		t.Fatalf("next waiter not admitted after the granted waiter abandoned: %v", err)
	}
	if st := s.Stats(); st.ExtractUsed != 0 || st.ActiveExtract != 0 || st.WaitingExtract != 0 {
		t.Fatalf("stats after all released = %+v, want nothing used, active or waiting", st)
	}
}

// TestAcquireExtractMaxExtractCap checks that MaxExtract limits the extractions that run at once even when their
// weight fits in the budget, and that a released slot admits the next waiter.
func TestAcquireExtractMaxExtractCap(t *testing.T) {
	t.Parallel()
	s := New(Config{ExtractBudgetBytes: 1000, ExtractWeight: 1, MaxExtract: 2})
	ctx := context.Background()

	first, err := s.AcquireExtract(ctx, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AcquireExtract(ctx, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st := s.Stats(); st.ActiveExtract != 2 || st.ExtractUsed != 4 {
		t.Fatalf("stats with two extractions = %+v, want two active and weight 4", st)
	}
	_, err = s.AcquireExtract(ctx, 1, 20*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)

	third := make(chan error, 1)
	go func() {
		release, err := s.AcquireExtract(ctx, 1, 5*time.Second)
		if err == nil {
			release()
		}
		third <- err
	}()
	waitUntil(t, func() bool { return extractQueueLen(s) == 1 })
	first()
	if err := <-third; err != nil {
		t.Fatalf("third extraction not admitted after a slot freed: %v", err)
	}
	second()
	if st := s.Stats(); st.ActiveExtract != 0 || st.ExtractUsed != 0 {
		t.Fatalf("stats after all released = %+v, want none active and no weight used", st)
	}
}

// TestAcquireExtractStressCancelAndTimeout runs 4000 extraction flows across four configurations. The flows are
// cancelled, time out, or release twice, and some bodies are oversized. Afterwards no slot, weight or waiter remains.
func TestAcquireExtractStressCancelAndTimeout(t *testing.T) {
	t.Parallel()
	configs := []Config{
		{ExtractBudgetBytes: 1 << 20, ExtractWeight: 1, MaxExtract: 1},
		{ExtractBudgetBytes: 1 << 20, ExtractWeight: 1, MaxExtract: 3},
		{ExtractBudgetBytes: 64 << 10, ExtractWeight: 64, MaxExtract: 8},
		{ExtractBudgetBytes: 4 << 20, ExtractWeight: 2, MaxExtract: 2},
	}
	for i, cfg := range configs {
		t.Run(fmt.Sprintf("config %d", i), func(t *testing.T) {
			t.Parallel()
			s := New(cfg)
			// The parameters of every flow are drawn here, so the random source is not shared across goroutines.
			rng := rand.New(rand.NewPCG(uint64(i)+1, 0x5eed)) //nolint:gosec // G404: a fixed seed keeps the stress flows reproducible; nothing here is security-sensitive.
			var wg sync.WaitGroup
			for range 1000 {
				size := rng.Int64N(cfg.ExtractBudgetBytes / 2)
				if rng.IntN(20) == 0 {
					size = math.MaxInt64
				}
				flow := stressFlow{
					size:   size,
					mode:   rng.IntN(3),
					wait:   time.Duration(rng.IntN(2000)) * time.Microsecond,
					hold:   time.Duration(rng.IntN(300)) * time.Microsecond,
					double: rng.IntN(4) == 0,
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					runStressFlow(t, s, flow)
				}()
			}
			wg.Wait()
			if st := s.Stats(); st.ActiveExtract != 0 || st.ExtractUsed != 0 || st.WaitingExtract != 0 {
				t.Fatalf("stats after stress = %+v, want no active, used or waiting extraction", st)
			}
		})
	}
}

// stressFlow is one randomized extraction request. mode 0 cancels after wait, mode 1 times out after wait, and mode 2
// does both, with the cancellation at twice wait.
type stressFlow struct {
	size   int64
	mode   int
	wait   time.Duration
	hold   time.Duration
	double bool
}

// runStressFlow runs one flow to completion. Any error other than cancellation or QUEUE_TIMEOUT fails the test.
func runStressFlow(t *testing.T, s *Scheduler, f stressFlow) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var queueTimeout time.Duration
	switch f.mode {
	case 0:
		timer := time.AfterFunc(f.wait, cancel)
		defer timer.Stop()
	case 1:
		queueTimeout = f.wait + time.Microsecond
	case 2:
		queueTimeout = f.wait + time.Microsecond
		timer := time.AfterFunc(2*f.wait, cancel)
		defer timer.Stop()
	}

	release, err := s.AcquireExtract(ctx, f.size, queueTimeout)
	if err != nil {
		code, coded := rcerr.CodeOf(err)
		if !errors.Is(err, context.Canceled) && (!coded || code != rcerr.CodeQueueTimeout) {
			t.Errorf("AcquireExtract(%d) error = %v, want cancellation or QUEUE_TIMEOUT", f.size, err)
		}
		return
	}
	time.Sleep(f.hold)
	release()
	if f.double {
		release()
	}
}
