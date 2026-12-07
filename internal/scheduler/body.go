package scheduler

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

// ErrBodyBudget is returned by Reservation.Grow when the resident-body budget cannot grant the bytes within
// bodyGrowTimeout, and by BodyBudget.Reserve when the wait exceeds bodyReserveTimeout.
var ErrBodyBudget = errors.New("resident-body budget wait expired")

const (
	// bodyReserveTimeout bounds one Reserve wait when the caller's context has no earlier end.
	bodyReserveTimeout = 15 * time.Second
	// bodyGrowTimeout bounds one Grow wait. A growth that is not granted in time fails the request, so a body that
	// waits for bytes held by other bodies does not wait forever.
	bodyGrowTimeout = 5 * time.Second
	// errReleasedReservation is returned when a released Reservation is grown.
	errReleasedReservation = "body reservation already released"
)

// BodyBudget bounds the bytes of downloaded response bodies that are resident at once. A body holds its reservation
// from the response headers until its extraction has finished.
//
// Requests are granted by these rules, which keep every body able to finish:
//   - A Grow request is served before every queued Reserve request, so a body that is already downloading finishes
//     before a new body starts.
//   - The growth of the oldest live reservation, the one with the smallest admission sequence number, is granted at
//     once even when it takes the total above the cap. Younger reservations and growths wait inside the cap. So the
//     oldest body always completes, and when it releases, the next oldest becomes the oldest.
//   - Growths are granted in first-in, first-out order, and so are reservations.
//
// The total can exceed the cap only by the growth of the oldest reservation, which is bounded by the size of one body.
//
// Construct a BodyBudget with NewBodyBudget. Its zero value grants nothing.
type BodyBudget struct {
	capBytes int64

	mu   sync.Mutex
	used int64
	// nextSeq is the admission sequence number of the last reservation admitted.
	nextSeq uint64
	// live holds the admitted reservations in admission order, so its front is the oldest.
	live list.List
	// reserves and grows hold the queued Reserve and Grow requests, each in first-in, first-out order.
	reserves list.List
	grows    list.List
}

// NewBodyBudget returns a BodyBudget that admits at most capBytes at once. capBytes should be positive.
func NewBodyBudget(capBytes int64) *BodyBudget {
	return &BodyBudget{capBytes: capBytes}
}

// BodyBudgetStats is a point-in-time view of a BodyBudget. Used is the number of bytes reserved, Cap the budget
// and Waiters the number of reservations and growths queued for bytes.
type BodyBudgetStats struct {
	Used, Cap int64
	Waiters   int
}

// Stats returns the current reserved bytes, the budget, and the number of queued waiters.
func (b *BodyBudget) Stats() BodyBudgetStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BodyBudgetStats{Used: b.used, Cap: b.capBytes, Waiters: b.reserves.Len() + b.grows.Len()}
}

// Reservation is the share of a BodyBudget that one response body holds. A Reservation belongs to one goroutine:
// Grow and Release must not run concurrently on the same Reservation.
type Reservation struct {
	budget   *BodyBudget
	held     int64
	released bool
	// seq is the admission sequence number, and elem is the place of the reservation in budget.live. Both are guarded
	// by budget.mu.
	seq  uint64
	elem *list.Element
}

// bodyWaiter is one Reserve or Grow request queued for bytes. res is the reservation the bytes are for, weight the
// number of bytes requested, and grow tells a growth from a reservation. granted and elem are guarded by
// BodyBudget.mu. ready is closed when the request is granted.
type bodyWaiter struct {
	res     *Reservation
	weight  int64
	grow    bool
	granted bool
	elem    *list.Element
	ready   chan struct{}
}

// Reserve grants n bytes of the budget and returns the Reservation that holds them. A request above the budget is
// clamped to the budget, so an oversized body runs alone. A request with n <= 0 is granted at once with nothing
// held. Otherwise the call waits until the bytes fit, behind every earlier Reserve request and every queued Grow.
// It returns ctx's error when ctx is done first, and ErrBodyBudget after 15 seconds.
func (b *BodyBudget) Reserve(ctx context.Context, n int64) (*Reservation, error) {
	r := &Reservation{budget: b}
	if n <= 0 {
		b.mu.Lock()
		b.admitLocked(r)
		b.mu.Unlock()
		return r, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	weight := min(n, b.capBytes)

	b.mu.Lock()
	if b.reserves.Len() == 0 && b.grows.Len() == 0 && b.used+weight <= b.capBytes {
		b.used += weight
		r.held = weight
		b.admitLocked(r)
		b.mu.Unlock()
		return r, nil
	}
	w := &bodyWaiter{res: r, weight: weight, ready: make(chan struct{})}
	w.elem = b.reserves.PushBack(w)
	b.mu.Unlock()

	if err := b.wait(ctx, w, bodyReserveTimeout); err != nil {
		return nil, err
	}
	return r, nil
}

// Grow adds extra bytes to the Reservation. The total held is clamped to the budget, so a Reservation never holds
// more than the budget and an oversized body grows no further once it runs alone. The growth of the oldest live
// reservation is granted at once, even above the cap. Any other growth waits at most 5 seconds for the bytes and
// returns ErrBodyBudget on expiry, and it returns ctx's error when ctx is done first. A failed Grow leaves the
// Reservation as it was.
func (r *Reservation) Grow(ctx context.Context, extra int64) error {
	if r.released {
		return errors.New(errReleasedReservation)
	}
	extra = min(extra, r.budget.capBytes-r.held)
	if extra <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	b := r.budget
	b.mu.Lock()
	if b.oldest() == r || (b.grows.Len() == 0 && b.used+extra <= b.capBytes) {
		b.used += extra
		b.mu.Unlock()
		r.held += extra
		return nil
	}
	w := &bodyWaiter{res: r, weight: extra, grow: true, ready: make(chan struct{})}
	w.elem = b.grows.PushBack(w)
	b.mu.Unlock()

	if err := b.wait(ctx, w, bodyGrowTimeout); err != nil {
		return err
	}
	r.held += extra
	return nil
}

// Release gives the bytes held by the Reservation back to the budget and admits the next eligible waiters. It is
// safe to call more than once.
func (r *Reservation) Release() {
	if r.released {
		return
	}
	r.released = true
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= r.held
	r.held = 0
	b.live.Remove(r.elem)
	b.grantLocked()
}

// wait blocks until w is granted, ctx is done, or limit passes. A waiter that gives up is removed, and its grant
// is returned to the budget so the next waiter can take it. The caller must have queued w under b.mu.
func (b *BodyBudget) wait(ctx context.Context, w *bodyWaiter, limit time.Duration) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		return b.abandon(w, ctx.Err())
	case <-timer.C:
		return b.abandon(w, ErrBodyBudget)
	}
}

// abandon removes a waiter that gave up. If the waiter was granted concurrently, its bytes are returned to the
// budget, and a granted reservation is dropped from the live reservations because its body will not be read. It
// returns cause for the caller.
func (b *BodyBudget) abandon(w *bodyWaiter, cause error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case w.granted:
		b.used -= w.weight
		if !w.grow {
			b.live.Remove(w.res.elem)
		}
	case w.grow:
		b.grows.Remove(w.elem)
	default:
		b.reserves.Remove(w.elem)
	}
	b.grantLocked()
	return cause
}

// grantLocked grants queued requests after bytes were returned. The growth of the oldest live reservation is granted
// first, even above the cap. Then the growths are granted in order while the head fits. Reservations are granted in
// order only when no growth waits, so a reservation never overtakes a growth. The caller must hold b.mu.
func (b *BodyBudget) grantLocked() {
	if oldest := b.oldest(); oldest != nil {
		for e := b.grows.Front(); e != nil; e = e.Next() {
			if w := e.Value.(*bodyWaiter); w.res == oldest {
				b.grows.Remove(e)
				b.grantWaiterLocked(w)
				break
			}
		}
	}
	for w := frontWaiter(&b.grows); w != nil && b.used+w.weight <= b.capBytes; w = frontWaiter(&b.grows) {
		b.grows.Remove(b.grows.Front())
		b.grantWaiterLocked(w)
	}
	if b.grows.Len() > 0 {
		return
	}
	for w := frontWaiter(&b.reserves); w != nil && b.used+w.weight <= b.capBytes; w = frontWaiter(&b.reserves) {
		b.reserves.Remove(b.reserves.Front())
		b.grantWaiterLocked(w)
	}
}

// grantWaiterLocked charges the bytes of w to the budget and wakes its goroutine. A granted reservation becomes live
// with the next admission sequence number. The caller must hold b.mu.
func (b *BodyBudget) grantWaiterLocked(w *bodyWaiter) {
	b.used += w.weight
	if !w.grow {
		w.res.held = w.weight
		b.admitLocked(w.res)
	}
	w.granted = true
	close(w.ready)
}

// admitLocked makes r live with the next admission sequence number. The caller must hold b.mu.
func (b *BodyBudget) admitLocked(r *Reservation) {
	b.nextSeq++
	r.seq = b.nextSeq
	r.elem = b.live.PushBack(r)
}

// oldest returns the live reservation with the smallest admission sequence number, or nil when none is live. The
// caller must hold b.mu.
func (b *BodyBudget) oldest() *Reservation {
	front := b.live.Front()
	if front == nil {
		return nil
	}
	return front.Value.(*Reservation)
}

// frontWaiter returns the waiter at the head of queue, or nil when the queue is empty.
func frontWaiter(queue *list.List) *bodyWaiter {
	front := queue.Front()
	if front == nil {
		return nil
	}
	return front.Value.(*bodyWaiter)
}
