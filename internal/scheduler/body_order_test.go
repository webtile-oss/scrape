package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

// bodyQueueCounts returns the number of reservations and growths queued for bytes, read under the budget lock.
func bodyQueueCounts(b *BodyBudget) (reserves, grows int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reserves.Len(), b.grows.Len()
}

// TestBodyBudgetQueuedGrowthBlocksReserveFastPath checks that a queued growth keeps a new reservation out of the fast path
// of Reserve, although the reservation fits beside the bytes held. Removing the growth term from that fast path grants the
// reservation at once and fails this test. The growth and the reservation are both granted by one release here, so their
// grant order is not observable; the order of a growth and an earlier queued reservation is covered by
// TestBodyBudgetGrowServedBeforeQueuedReserve.
func TestBodyBudgetQueuedGrowthBlocksReserveFastPath(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)

	oldest := mustReserve(t, b, 4)
	body := mustReserve(t, b, 4)
	// 8 bytes are held and 8+4 > 10, so the growth waits, because body is not the oldest reservation.
	grown := growAsync(body, 4)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })

	// 8+2 <= 10, so the reservation fits beside the held bytes, but the queued growth must come first.
	queued := reserveAsync(b, 2)
	select {
	case res := <-queued:
		t.Fatalf("Reserve(2) returned at once with err %v while a growth waits, want it queued", res.err)
	case <-time.After(100 * time.Millisecond):
	}
	waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })
	if st := b.Stats(); st.Used != 8 || st.Waiters != 2 {
		t.Fatalf("stats while the growth waits = %+v, want 8 used and 2 waiters", st)
	}

	// Releasing the oldest leaves body as the oldest reservation, so its growth is granted. The reservation then fits
	// beside it, because 8+2 = 10.
	oldest.Release()
	if err := awaitErr(t, grown, time.Second); err != nil {
		t.Fatalf("Grow error = %v, want the growth granted", err)
	}
	res := awaitReserve(t, queued, time.Second)
	if res.err != nil {
		t.Fatalf("Reserve(2) error = %v, want it granted after the growth", res.err)
	}
	if st := b.Stats(); st.Used != 10 || st.Waiters != 0 {
		t.Fatalf("stats after the release = %+v, want 10 used and nothing waiting", st)
	}
	res.r.Release()
	body.Release()
	if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
		t.Fatalf("stats after all released = %+v, want nothing used or waiting", st)
	}
}

// TestBodyBudgetQueuedReserveWaitsForQueuedGrowth checks that a queued reservation stays queued while a growth waits, even
// when the released bytes would fit the reservation. The reservation is granted only once the growth is granted or
// abandoned. Removing the growth check from grantLocked grants the reservation at the release and fails this test.
func TestBodyBudgetQueuedReserveWaitsForQueuedGrowth(t *testing.T) {
	t.Parallel()

	t.Run("growth abandoned", func(t *testing.T) {
		t.Parallel()
		b := NewBodyBudget(10)
		oldest := mustReserve(t, b, 3)
		body := mustReserve(t, b, 3)
		holder := mustReserve(t, b, 4)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		grown := make(chan error, 1)
		go func() {
			grown <- body.Grow(ctx, 5)
		}()
		waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
		queued := reserveAsync(b, 3)
		waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })

		// Releasing the holder leaves 6 held. The reservation of 3 fits (6+3 = 9), but the growth of 5 does not (6+5 = 11).
		holder.Release()
		if reserves, grows := bodyQueueCounts(b); reserves != 1 || grows != 1 {
			t.Fatalf("queued reservations, growths = %d, %d after the release, want 1 and 1", reserves, grows)
		}

		cancel()
		if err := awaitErr(t, grown, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("Grow error = %v, want context.Canceled", err)
		}
		res := awaitReserve(t, queued, time.Second)
		if res.err != nil {
			t.Fatalf("Reserve(3) error = %v, want it granted once the growth was abandoned", res.err)
		}
		if st := b.Stats(); st.Used != 9 || st.Waiters != 0 {
			t.Fatalf("stats after the abandoned growth = %+v, want 9 used and nothing waiting", st)
		}
		res.r.Release()
		body.Release()
		oldest.Release()
		if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
			t.Fatalf("stats after all released = %+v, want nothing used or waiting", st)
		}
	})

	t.Run("growth granted", func(t *testing.T) {
		t.Parallel()
		b := NewBodyBudget(10)
		oldest := mustReserve(t, b, 3)
		body := mustReserve(t, b, 3)
		holder := mustReserve(t, b, 4)

		grown := growAsync(body, 5)
		waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
		queued := reserveAsync(b, 3)
		waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })

		holder.Release()
		if reserves, grows := bodyQueueCounts(b); reserves != 1 || grows != 1 {
			t.Fatalf("queued reservations, growths = %d, %d after the release, want 1 and 1", reserves, grows)
		}

		// Releasing the oldest leaves body as the oldest reservation. Its growth of 5 is granted (3+5 = 8), and the
		// reservation of 3 does not fit beside it (8+3 = 11), so it stays queued.
		oldest.Release()
		if err := awaitErr(t, grown, time.Second); err != nil {
			t.Fatalf("Grow error = %v, want the growth granted", err)
		}
		if reserves, grows := bodyQueueCounts(b); reserves != 1 || grows != 0 {
			t.Fatalf("queued reservations, growths = %d, %d after the growth, want 1 and 0", reserves, grows)
		}
		if st := b.Stats(); st.Used != 8 {
			t.Fatalf("used = %d after the growth, want 8", st.Used)
		}

		body.Release()
		res := awaitReserve(t, queued, time.Second)
		if res.err != nil {
			t.Fatalf("Reserve(3) error = %v, want it granted after the body released", res.err)
		}
		res.r.Release()
		if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
			t.Fatalf("stats after all released = %+v, want nothing used or waiting", st)
		}
	})
}

// TestBodyBudgetQueuedGrowthsFirstComeOrder checks that queued growths are granted in first-come order. The growth queued
// first needs 3 bytes and the one queued second needs 1. When 2 bytes are released the second would fit, but it must wait
// behind the first. Granting the fitting growth first fails this test.
func TestBodyBudgetQueuedGrowthsFirstComeOrder(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)

	oldest := mustReserve(t, b, 2)
	first := mustReserve(t, b, 3)
	second := mustReserve(t, b, 3)
	last := mustReserve(t, b, 2)
	firstErr := growAsync(first, 3)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
	secondErr := growAsync(second, 1)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })

	// Releasing last leaves 8 held. The first growth needs 8+3 = 11, which does not fit, so the second growth (8+1 = 9)
	// waits behind it.
	last.Release()
	if reserves, grows := bodyQueueCounts(b); reserves != 0 || grows != 2 {
		t.Fatalf("queued reservations, growths = %d, %d after the release, want 0 and 2", reserves, grows)
	}
	if st := b.Stats(); st.Used != 8 {
		t.Fatalf("used = %d after the release, want 8", st.Used)
	}

	// Releasing the oldest leaves first as the oldest reservation, so its growth is granted. The second growth then fits.
	oldest.Release()
	if err := awaitErr(t, firstErr, time.Second); err != nil {
		t.Fatalf("first Grow error = %v, want it granted", err)
	}
	if err := awaitErr(t, secondErr, time.Second); err != nil {
		t.Fatalf("second Grow error = %v, want it granted", err)
	}
	if st := b.Stats(); st.Used != 10 || st.Waiters != 0 {
		t.Fatalf("stats after both growths = %+v, want 10 used and nothing waiting", st)
	}
	first.Release()
	second.Release()
	if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
		t.Fatalf("stats after all released = %+v, want nothing used or waiting", st)
	}
}

// TestBodyBudgetQueuedReservationsFirstComeOrder checks that queued reservations are granted in first-come order. The
// reservation queued first needs 4 bytes and the one queued second needs 1. When 3 bytes are released the second would
// fit, but it must wait behind the first. Granting the fitting reservation first fails this test.
func TestBodyBudgetQueuedReservationsFirstComeOrder(t *testing.T) {
	t.Parallel()
	b := NewBodyBudget(10)

	oldest := mustReserve(t, b, 7)
	last := mustReserve(t, b, 3)
	first := reserveAsync(b, 4)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 1 })
	second := reserveAsync(b, 1)
	waitUntil(t, func() bool { return bodyQueueLen(b) == 2 })

	// Releasing last leaves 7 held. The first reservation needs 7+4 = 11, which does not fit, so the second (7+1 = 8)
	// waits behind it.
	last.Release()
	if reserves, grows := bodyQueueCounts(b); reserves != 2 || grows != 0 {
		t.Fatalf("queued reservations, growths = %d, %d after the release, want 2 and 0", reserves, grows)
	}
	if st := b.Stats(); st.Used != 7 {
		t.Fatalf("used = %d after the release, want 7", st.Used)
	}

	// Releasing the oldest frees all 10 bytes, and both reservations are granted in queue order.
	oldest.Release()
	firstRes := awaitReserve(t, first, time.Second)
	if firstRes.err != nil {
		t.Fatalf("first Reserve(4) error = %v, want it granted", firstRes.err)
	}
	secondRes := awaitReserve(t, second, time.Second)
	if secondRes.err != nil {
		t.Fatalf("second Reserve(1) error = %v, want it granted", secondRes.err)
	}
	if firstRes.r.seq >= secondRes.r.seq {
		t.Fatalf("admission sequence numbers = %d, %d, want the first reservation admitted before the second",
			firstRes.r.seq, secondRes.r.seq)
	}
	if st := b.Stats(); st.Used != 5 || st.Waiters != 0 {
		t.Fatalf("stats after both reservations = %+v, want 5 used and nothing waiting", st)
	}
	firstRes.r.Release()
	secondRes.r.Release()
	if st := b.Stats(); st.Used != 0 || st.Waiters != 0 {
		t.Fatalf("stats after all released = %+v, want nothing used or waiting", st)
	}
}
