package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// bodyQueueLen returns the number of reservations and growths waiting for bytes.
func bodyQueueLen(b *BodyBudget) int {
	return b.Stats().Waiters
}

func TestBodyBudgetReserveWithinCap(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(100)
	ctx := context.Background()

	first, err := b.Reserve(ctx, 60)
	if err != nil {
		t.Fatalf("Reserve(60) error = %v", err)
	}
	if st := b.Stats(); st.Used != 60 || st.Cap != 100 || st.Waiters != 0 {
		t.Fatalf("stats after Reserve(60) = %+v, want used 60 of 100", st)
	}
	second, err := b.Reserve(ctx, 40)
	if err != nil {
		t.Fatalf("Reserve(40) error = %v", err)
	}
	if st := b.Stats(); st.Used != 100 {
		t.Fatalf("used = %d after filling the budget, want 100", st.Used)
	}
	first.Release()
	second.Release()
	if st := b.Stats(); st.Used != 0 {
		t.Fatalf("used = %d after release, want 0", st.Used)
	}
}

func TestBodyBudgetReserveClampsOversized(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(100)
	ctx := context.Background()

	whole, err := b.Reserve(ctx, 1000)
	if err != nil {
		t.Fatalf("oversized Reserve error = %v, want it granted alone", err)
	}
	if st := b.Stats(); st.Used != 100 {
		t.Fatalf("used = %d for an oversized reservation, want the cap 100", st.Used)
	}
	if err := whole.Grow(ctx, 1); err != nil {
		t.Fatalf("Grow beyond the cap error = %v, want nil with no growth", err)
	}
	if st := b.Stats(); st.Used != 100 {
		t.Fatalf("used = %d after Grow beyond the cap, want 100", st.Used)
	}
	whole.Release()
}

func TestBodyBudgetZeroReserveGrantedAtOnce(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)
	hold, err := b.Reserve(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()

	for _, n := range []int64{0, -3} {
		r, err := b.Reserve(context.Background(), n)
		if err != nil {
			t.Fatalf("Reserve(%d) error = %v, want it granted at once", n, err)
		}
		r.Release()
	}
}

func TestBodyBudgetWaitersFIFO(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(100)
	ctx := context.Background()

	hold, err := b.Reserve(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}

	order := make(chan string, 2)
	reserve := func(name string, n int64) {
		r, err := b.Reserve(ctx, n)
		if err != nil {
			order <- name + ": " + err.Error()
			return
		}
		order <- name
		r.Release()
	}
	go reserve("big", 80)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
	// 30 bytes would fit beside the 80 granted to big, but the grant order must still follow the queue. 30 does
	// not fit beside 80 in a 100-byte budget, so small waits for big to release.
	go reserve("small", 30)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })

	hold.Release()
	if got := <-order; got != "big" {
		t.Fatalf("first granted = %q, want big", got)
	}
	if got := <-order; got != "small" {
		t.Fatalf("second granted = %q, want small", got)
	}
	if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
		t.Fatalf("stats after all released = %+v, want nothing used or waiting", st)
	}
}

func TestBodyBudgetCancelRemovesWaiter(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)
	hold, err := b.Reserve(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := b.Reserve(ctx, 5)
		errCh <- err
	}()
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Reserve error = %v, want context.Canceled unchanged", err)
	}
	if n := bodyQueueLen(b); n != 0 {
		t.Fatalf("queue length = %d after cancel, want 0", n)
	}
	hold.Release()
}

func TestBodyBudgetGrowExpiresWithErrBodyBudget(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)
	ctx := context.Background()
	other, err := b.Reserve(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Reserve(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	// The budget is full, and no holder releases, so the growth waits its full 5 seconds and then fails. The upper
	// bound catches a longer wait, such as a bodyGrowTimeout of 50 seconds.
	start := time.Now()
	err = r.Grow(ctx, 1)
	if !errors.Is(err, ErrBodyBudget) {
		t.Fatalf("Grow error = %v, want ErrBodyBudget", err)
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second || elapsed > 10*time.Second {
		t.Fatalf("Grow failed after %v, want it to wait about 5 s", elapsed)
	}
	if st := b.Stats(); st.Used != 10 || st.Waiters != 0 {
		t.Fatalf("stats after failed Grow = %+v, want the 10 bytes held and no waiter", st)
	}
	r.Release()
	other.Release()
}

func TestBodyBudgetGrowWithinBudget(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(100)
	ctx := context.Background()

	r, err := b.Reserve(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Grow(ctx, 30); err != nil {
		t.Fatalf("Grow(30) error = %v", err)
	}
	if st := b.Stats(); st.Used != 40 {
		t.Fatalf("used = %d after Grow(30), want 40", st.Used)
	}
	r.Release()
	if st := b.Stats(); st.Used != 0 {
		t.Fatalf("used = %d after release, want 0", st.Used)
	}
}

func TestBodyBudgetReleaseIdempotent(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(100)
	r, err := b.Reserve(context.Background(), 40)
	if err != nil {
		t.Fatal(err)
	}
	r.Release()
	r.Release()
	if st := b.Stats(); st.Used != 0 {
		t.Fatalf("used = %d after double release, want 0", st.Used)
	}
}

// reserveResult is the outcome of a Reserve call made in a goroutine.
type reserveResult struct {
	r   *Reservation
	err error
}

// reserveAsync runs b.Reserve with a background context in a goroutine and returns the channel of its outcome.
func reserveAsync(b *BodyBudget, n int64) <-chan reserveResult {
	ch := make(chan reserveResult, 1)
	go func() {
		r, err := b.Reserve(context.Background(), n)
		ch <- reserveResult{r: r, err: err}
	}()
	return ch
}

// growAsync runs r.Grow with a background context in a goroutine and returns the channel of its error.
func growAsync(r *Reservation, extra int64) <-chan error {
	ch := make(chan error, 1)
	go func() {
		ch <- r.Grow(context.Background(), extra)
	}()
	return ch
}

// awaitReserve returns the outcome of a reserveAsync call, and fails the test when it does not arrive within d.
func awaitReserve(t *testing.T, ch <-chan reserveResult, d time.Duration) reserveResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(d):
		t.Fatalf("Reserve did not return within %v", d)
		return reserveResult{}
	}
}

// awaitErr returns the error received from ch, and fails the test when nothing arrives within d.
func awaitErr(t *testing.T, ch <-chan error, d time.Duration) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(d):
		t.Fatalf("Grow did not return within %v", d)
		return nil
	}
}

// mustReserve reserves n bytes with a background context and fails the test on error.
func mustReserve(t *testing.T, b *BodyBudget, n int64) *Reservation {
	t.Helper()
	r, err := b.Reserve(context.Background(), n)
	if err != nil {
		t.Fatalf("Reserve(%d) error = %v", n, err)
	}
	return r
}

// TestBodyBudgetAbandonGrantedWaiterPassesWakeup grants a queued reservation through a release and then abandons it.
// The granted bytes must go back to the budget and the reservation must leave the live reservations, so the waiter
// behind it is admitted. Deleting the return in abandon fails this test.
func TestBodyBudgetAbandonGrantedWaiterPassesWakeup(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(100)
	ctx := context.Background()

	hold, err := b.Reserve(ctx, 60)
	if err != nil {
		t.Fatal(err)
	}
	w := &bodyWaiter{res: &Reservation{budget: b}, weight: 70, ready: make(chan struct{})}
	b.mu.Lock()
	w.elem = b.reserves.PushBack(w)
	b.mu.Unlock()

	hold.Release()
	select {
	case <-w.ready:
	default:
		t.Fatal("releasing the held bytes did not grant the queued waiter")
	}
	if st := b.Stats(); st.Used != 70 {
		t.Fatalf("used = %d after the grant, want 70", st.Used)
	}

	// 40 does not fit beside the granted 70, so the next reservation queues behind it.
	next := reserveAsync(b, 40)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })

	if err := b.abandon(w, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandon() = %v, want context.Canceled unchanged", err)
	}
	res := awaitReserve(t, next, 5*time.Second)
	if res.err != nil {
		t.Fatalf("next reservation not granted after the granted waiter abandoned: %v", res.err)
	}
	res.r.Release()
	b.mu.Lock()
	live := b.live.Len()
	b.mu.Unlock()
	if st := b.Stats(); st.Used != 0 || st.Waiters != 0 || live != 0 {
		t.Fatalf("stats after all released = %+v with %d live reservations, want nothing used, waiting or live", st, live)
	}
}

// TestBodyBudgetSixUnknownLengthBodiesComplete runs six bodies of unknown length through a 16 MiB budget. Each reserves
// 2 MiB and grows in 1 MiB steps to 8 MiB, as a chunked body does. Before the oldest body could overdraw the cap, the
// partial reservations filled the budget and every growth waited until it expired. Every body must finish within 3
// seconds. The sampled total held must stay within the cap plus one body.
func TestBodyBudgetSixUnknownLengthBodiesComplete(t *testing.T) {
	t.Parallel()
	const (
		capBytes = 16 << 20
		start    = 2 << 20
		step     = 1 << 20
		bodySize = 8 << 20
		bodies   = 6
	)
	b := NewBodyBudget(capBytes)
	ctx := context.Background()
	var peak atomic.Int64
	sample := func() {
		used := b.Stats().Used
		for {
			m := peak.Load()
			if used <= m || peak.CompareAndSwap(m, used) {
				return
			}
		}
	}

	// Every body holds its first 2 MiB before any body grows, so the reservations fill the budget together.
	var reserved sync.WaitGroup
	reserved.Add(bodies)
	gate := make(chan struct{})
	done := make(chan error, bodies)
	for range bodies {
		go func() {
			r, err := b.Reserve(ctx, start)
			reserved.Done()
			if err != nil {
				done <- err
				return
			}
			sample()
			<-gate
			done <- growUnknownLengthBody(ctx, r, step, bodySize, sample)
		}()
	}
	reserved.Wait()
	close(gate)
	deadline := time.After(3 * time.Second)
	for range bodies {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("body error = %v, want every body to complete without ErrBodyBudget", err)
			}
		case <-deadline:
			t.Fatal("the bodies did not all complete within 3 s")
		}
	}
	if got := peak.Load(); got > capBytes+bodySize {
		t.Fatalf("sampled peak used = %d bytes, want at most the 16 MiB cap plus one 8 MiB body", got)
	}
	if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
		t.Fatalf("stats after all bodies = %+v, want nothing used or waiting", st)
	}
}

// growUnknownLengthBody grows r by step until the body holds size bytes, calling sample after each change. It releases r
// before it returns.
func growUnknownLengthBody(ctx context.Context, r *Reservation, step, size int64, sample func()) error {
	defer r.Release()
	for held := r.held; held < size; held += step {
		if err := r.Grow(ctx, step); err != nil {
			return err
		}
		sample()
	}
	return nil
}

// TestBodyBudgetGrowServedBeforeQueuedReserve checks that a growth of an admitted body is granted before a reservation
// that queued earlier. The queued reservation of 5 bytes does not fit beside the growth, so a budget that served the
// queue in arrival order would hold the growth until the reservation was granted. Reverting the Grow priority fails this
// test.
func TestBodyBudgetGrowServedBeforeQueuedReserve(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)

	oldest := mustReserve(t, b, 2)
	body := mustReserve(t, b, 4)
	other := mustReserve(t, b, 4)
	queued := reserveAsync(b, 5)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
	grown := growAsync(body, 1)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })

	// Releasing 4 bytes leaves 6 used. The growth of 1 fits, and the reservation of 5 would make 12, so it stays queued.
	other.Release()
	if err := awaitErr(t, grown, time.Second); err != nil {
		t.Fatalf("Grow error = %v, want the growth granted ahead of the queued reservation", err)
	}
	if st := b.Stats(); st.Used != 7 || st.Waiters != 1 {
		t.Fatalf("stats after the growth = %+v, want 7 used with the reservation still waiting", st)
	}

	body.Release()
	res := awaitReserve(t, queued, 5*time.Second)
	if res.err != nil {
		t.Fatalf("queued Reserve error = %v", res.err)
	}
	res.r.Release()
	oldest.Release()
	if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
		t.Fatalf("stats after all released = %+v, want nothing used or waiting", st)
	}
}

// TestBodyBudgetGrowWaitersKeepOrder checks that a growth that fits does not overtake a growth queued ahead of it.
// The first growth needs 5 bytes and waits. The second needs 1 byte, which would fit, but it must queue behind the first.
// Letting a fitting growth bypass the queue fails this test, because the second growth returns at once.
func TestBodyBudgetGrowWaitersKeepOrder(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)

	oldest := mustReserve(t, b, 3)
	first := mustReserve(t, b, 3)
	second := mustReserve(t, b, 0)
	firstErr := growAsync(first, 5)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
	secondErr := growAsync(second, 1)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })

	oldest.Release()
	if err := awaitErr(t, firstErr, 5*time.Second); err != nil {
		t.Fatalf("first Grow error = %v", err)
	}
	if err := awaitErr(t, secondErr, 5*time.Second); err != nil {
		t.Fatalf("second Grow error = %v", err)
	}
	if st := b.Stats(); st.Used != 9 || st.Waiters != 0 {
		t.Fatalf("stats after both growths = %+v, want 9 used and nothing waiting", st)
	}
	first.Release()
	second.Release()
	if st := b.Stats(); st.Used != 0 {
		t.Fatalf("used = %d after release, want 0", st.Used)
	}
}

// TestBodyBudgetOldestGrowsAboveCap checks that the growth of the oldest reservation is granted at once above the cap,
// while a younger reservation's growth waits inside it. When the oldest releases, the younger growth becomes the
// oldest and is granted above the cap too.
func TestBodyBudgetOldestGrowsAboveCap(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)

	oldest := mustReserve(t, b, 6)
	younger := mustReserve(t, b, 4)
	youngerErr := growAsync(younger, 1)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })

	start := time.Now()
	if err := oldest.Grow(context.Background(), 4); err != nil {
		t.Fatalf("oldest Grow error = %v, want it granted above the cap", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("oldest Grow waited %v, want it granted at once", elapsed)
	}
	if st := b.Stats(); st.Used != 14 || st.Waiters != 1 {
		t.Fatalf("stats after the oldest growth = %+v, want 14 used (above the 10 cap) with the younger growth waiting", st)
	}

	oldest.Release()
	if err := awaitErr(t, youngerErr, 5*time.Second); err != nil {
		t.Fatalf("younger Grow error = %v, want it granted once it became the oldest", err)
	}
	younger.Release()
	if st := b.Stats(); st.Used != 0 {
		t.Fatalf("used = %d after release, want 0", st.Used)
	}
}

// TestBodyBudgetNextOldestGrowsAboveCap checks that when the oldest reservation releases, the next oldest's pending
// growth is granted above the cap even though it no longer fits. The total held becomes 12 against a cap of 10,
// the overdraft of one body's growth. Without the rule, the growth waits and expires.
func TestBodyBudgetNextOldestGrowsAboveCap(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)

	oldest := mustReserve(t, b, 3)
	middle := mustReserve(t, b, 3)
	last := mustReserve(t, b, 4)
	middleErr := growAsync(middle, 5)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })

	oldest.Release()
	if err := awaitErr(t, middleErr, time.Second); err != nil {
		t.Fatalf("middle Grow error = %v, want it granted once it became the oldest", err)
	}
	if st := b.Stats(); st.Used != 12 || st.Waiters != 0 {
		t.Fatalf("stats after the next oldest grew = %+v, want 12 used", st)
	}
	middle.Release()
	last.Release()
	if st := b.Stats(); st.Used != 0 {
		t.Fatalf("used = %d after release, want 0", st.Used)
	}
}

// TestBodyBudgetAdmissionOrder checks that reservations take increasing admission sequence numbers, that a zero
// reservation is admitted too, and that the oldest live reservation has the smallest number.
func TestBodyBudgetAdmissionOrder(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(100)

	first := mustReserve(t, b, 10)
	zero := mustReserve(t, b, 0)
	third := mustReserve(t, b, 10)
	if first.seq >= zero.seq || zero.seq >= third.seq {
		t.Fatalf("admission sequence numbers = %d, %d, %d, want strictly increasing", first.seq, zero.seq, third.seq)
	}
	b.mu.Lock()
	oldest := b.oldest()
	b.mu.Unlock()
	if oldest != first {
		t.Fatalf("oldest = %p, want the first reservation %p", oldest, first)
	}
	first.Release()
	b.mu.Lock()
	oldest = b.oldest()
	b.mu.Unlock()
	if oldest != zero {
		t.Fatalf("oldest after the first release = %p, want the zero reservation %p", oldest, zero)
	}
	zero.Release()
	third.Release()
}

// TestBodyBudgetCancelRemovesQueuedWaiter cancels a Reserve and a Grow that wait for bytes in a full budget. Each returns
// the context error promptly and leaves no waiter behind, and the bytes it did not receive stay free, so a later Reserve
// of them is granted at once. Dropping a cancelled request from the wrong queue, or leaving it queued, fails this test.
func TestBodyBudgetCancelRemovesQueuedWaiter(t *testing.T) {
	t.Parallel()

	t.Run("reserve", func(t *testing.T) {
		t.Parallel()
		b := NewBodyBudget(10)
		hold := mustReserve(t, b, 10)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		queued := make(chan error, 1)
		go func() {
			_, err := b.Reserve(ctx, 5)
			queued <- err
		}()
		waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
		cancel()
		if err := awaitErr(t, queued, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("Reserve error = %v, want context.Canceled", err)
		}
		if st := b.Stats(); st.Waiters != 0 {
			t.Fatalf("waiters = %d after cancel, want none left behind", st.Waiters)
		}

		hold.Release()
		later := reserveAsync(b, 10)
		res := awaitReserve(t, later, time.Second)
		if res.err != nil {
			t.Fatalf("later Reserve error = %v, want it granted", res.err)
		}
		res.r.Release()
		if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
			t.Fatalf("stats after release = %+v, want nothing used or waiting", st)
		}
	})

	t.Run("grow", func(t *testing.T) {
		t.Parallel()
		b := NewBodyBudget(10)
		oldest := mustReserve(t, b, 3)
		body := mustReserve(t, b, 3)
		other := mustReserve(t, b, 4)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		queued := make(chan error, 1)
		go func() {
			queued <- body.Grow(ctx, 5)
		}()
		waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
		cancel()
		if err := awaitErr(t, queued, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("Grow error = %v, want context.Canceled", err)
		}
		if st := b.Stats(); st.Waiters != 0 || st.Used != 10 {
			t.Fatalf("stats after cancelled Grow = %+v, want no waiter and the 10 bytes still held", st)
		}

		other.Release()
		later := reserveAsync(b, 4)
		res := awaitReserve(t, later, time.Second)
		if res.err != nil {
			t.Fatalf("later Reserve error = %v, want it granted in the bytes the cancelled Grow did not take", res.err)
		}
		res.r.Release()
		body.Release()
		oldest.Release()
		if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
			t.Fatalf("stats after release = %+v, want nothing used or waiting", st)
		}
	})
}
