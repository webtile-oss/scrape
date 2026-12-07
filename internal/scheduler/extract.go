package scheduler

import (
	"context"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// extractParseCapBytes is how much of a body the HTML parser reads. Only this many bytes carry the
// ExtractWeight multiplier, so the weight of a large body grows by its size alone.
const extractParseCapBytes = 2 << 20

// AcquireExtract waits until an extraction of a bodyBytes response may run and returns a release that gives its
// weight and slot back.
//
// The weight is ExtractWeight*min(bodyBytes, 2 MiB) + bodyBytes, capped at ExtractBudgetBytes, so an oversized body
// takes the whole budget instead of waiting forever. An extraction is admitted when its weight fits in the
// budget and fewer than MaxExtract extractions run. Admission is first-in, first-out: a waiter at the head of the
// queue blocks later requests even when they would fit. queueTimeout zero waits until admitted or ctx is
// cancelled. Expiry returns QUEUE_TIMEOUT; cancellation returns ctx.Err() unchanged and removes the waiter.
// The returned release is safe to call more than once.
func (s *Scheduler) AcquireExtract(ctx context.Context, bodyBytes int64, queueTimeout time.Duration) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	weight := s.extractWeight(bodyBytes)

	s.mu.Lock()
	if s.extractQueue.size == 0 && s.extractAdmitsLocked(weight) {
		s.extractUsed += weight
		s.extractActive++
		s.mu.Unlock()
		return s.extractReleaser(weight), nil
	}
	w := &waiter{weight: weight, ready: make(chan struct{})}
	s.extractQueue.pushBack(w)
	s.mu.Unlock()

	timeout, stop := queueTimer(queueTimeout)
	defer stop()
	select {
	case <-w.ready:
		return s.extractReleaser(weight), nil
	case <-ctx.Done():
		return nil, s.abandonExtract(w, ctx.Err())
	case <-timeout:
		return nil, s.abandonExtract(w, rcerr.New(rcerr.CodeQueueTimeout, extractTimeoutMessage))
	}
}

// extractWeight returns the budget weight of a response body of bodyBytes bytes: ExtractWeight for each of the
// first 2 MiB plus one unit per byte, capped at the budget. An empty body weighs one byte.
func (s *Scheduler) extractWeight(bodyBytes int64) int64 {
	budget := s.cfg.ExtractBudgetBytes
	n := max(bodyBytes, 1)
	if n >= budget {
		return budget
	}
	parsed := s.cfg.ExtractWeight * min(n, extractParseCapBytes)
	if parsed >= budget-n {
		return budget
	}
	return n + parsed
}

// extractAdmitsLocked reports whether an extraction of weight may start now: its weight fits in the budget and a
// slot is free. The caller must hold s.mu.
func (s *Scheduler) extractAdmitsLocked(weight int64) bool {
	return s.extractUsed+weight <= s.cfg.ExtractBudgetBytes && s.extractActive < s.cfg.MaxExtract
}

// extractReleaser returns an idempotent release function that gives weight and its slot back.
func (s *Scheduler) extractReleaser(weight int64) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.extractUsed -= weight
			s.extractActive--
			s.grantExtractLocked()
		})
	}
}

// abandonExtract removes a waiter that gave up. If the waiter was granted concurrently, its weight and slot are
// returned so the next waiter can take them. It returns cause for the caller.
func (s *Scheduler) abandonExtract(w *waiter, cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.granted {
		s.extractUsed -= w.weight
		s.extractActive--
	} else {
		s.extractQueue.remove(w)
	}
	s.grantExtractLocked()
	return cause
}

// grantExtractLocked admits queued waiters in FIFO order while the head fits in the budget and a slot is free. The
// caller must hold s.mu.
func (s *Scheduler) grantExtractLocked() {
	for {
		head := s.extractQueue.front()
		if head == nil || !s.extractAdmitsLocked(head.weight) {
			return
		}
		s.extractUsed += head.weight
		s.extractActive++
		s.extractQueue.popFront().grant()
	}
}
