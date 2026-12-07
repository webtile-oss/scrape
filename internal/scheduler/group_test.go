package scheduler

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// groupRefs returns the subscriber count of the in-flight call for key, or 0 when none is in flight.
func groupRefs[T any](g *Group[T], key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.calls[key]; c != nil {
		return c.refs
	}
	return 0
}

// groupEntries returns the number of in-flight calls the group retains.
func groupEntries[T any](g *Group[T]) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

type groupOutcome struct {
	v      int
	shared bool
	err    error
}

func TestGroupCoalescesConcurrentCallers(t *testing.T) {
	t.Parallel()
	var g Group[int]
	var runs atomic.Int32
	release := make(chan struct{})
	fn := func(context.Context) (int, error) {
		runs.Add(1)
		<-release
		return 42, nil
	}

	const callers = 32
	out := make(chan groupOutcome, callers)
	for range callers {
		go func() {
			v, shared, err := g.Do(context.Background(), "k", fn)
			out <- groupOutcome{v, shared, err}
		}()
	}
	waitUntil(t, func() bool { return groupRefs(&g, "k") == callers })
	close(release)

	sharedCount := 0
	for range callers {
		r := <-out
		if r.err != nil || r.v != 42 {
			t.Fatalf("caller got (%d, %v), want (42, nil)", r.v, r.err)
		}
		if r.shared {
			sharedCount++
		}
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("fn ran %d times, want 1", n)
	}
	if sharedCount != callers-1 {
		t.Fatalf("shared callers = %d, want %d (all but the starter)", sharedCount, callers-1)
	}
}

func TestGroupDifferentKeysDoNotShare(t *testing.T) {
	t.Parallel()
	var g Group[string]
	var runs atomic.Int32
	fn := func(key string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			runs.Add(1)
			return key, nil
		}
	}
	for _, key := range []string{"a", "b"} {
		v, shared, err := g.Do(context.Background(), key, fn(key))
		if err != nil || shared || v != key {
			t.Fatalf("Do(%q) = (%q, %v, %v)", key, v, shared, err)
		}
	}
	if n := runs.Load(); n != 2 {
		t.Fatalf("fn ran %d times, want 2", n)
	}
}

func TestGroupAllCallersCancelCancelsExecution(t *testing.T) {
	t.Parallel()
	var g Group[int]
	started := make(chan struct{}, 1)
	fnDone := make(chan error, 1)
	fn := func(ctx context.Context) (int, error) {
		started <- struct{}{}
		<-ctx.Done()
		fnDone <- ctx.Err()
		return 0, ctx.Err()
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	res1 := make(chan groupOutcome, 1)
	res2 := make(chan groupOutcome, 1)
	go func() {
		v, shared, err := g.Do(ctx1, "k", fn)
		res1 <- groupOutcome{v, shared, err}
	}()
	<-started
	go func() {
		v, shared, err := g.Do(ctx2, "k", fn)
		res2 <- groupOutcome{v, shared, err}
	}()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 2 })

	cancel1()
	if r := <-res1; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("caller 1 error = %v, want context.Canceled", r.err)
	}
	select {
	case err := <-fnDone:
		t.Fatalf("execution cancelled while caller 2 still subscribed: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	cancel2()
	if r := <-res2; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("caller 2 error = %v, want context.Canceled", r.err)
	}
	select {
	case err := <-fnDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("execution context error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execution not cancelled after all callers cancelled")
	}
	if n := groupEntries(&g); n != 0 {
		t.Fatalf("group retains %d calls after all cancelled, want 0", n)
	}
}

func TestGroupOneCancelDoesNotCancelOthers(t *testing.T) {
	t.Parallel()
	var g Group[int]
	release := make(chan struct{})
	fn := func(ctx context.Context) (int, error) {
		<-release
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return 7, nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	res1 := make(chan groupOutcome, 1)
	go func() {
		v, shared, err := g.Do(ctx1, "k", fn)
		res1 <- groupOutcome{v, shared, err}
	}()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 1 })

	res2 := make(chan groupOutcome, 1)
	go func() {
		v, shared, err := g.Do(context.Background(), "k", fn)
		res2 <- groupOutcome{v, shared, err}
	}()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 2 })

	cancel1()
	if r := <-res1; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("caller 1 error = %v, want context.Canceled", r.err)
	}
	close(release)
	r := <-res2
	if r.err != nil || r.v != 7 || !r.shared {
		t.Fatalf("caller 2 = (%d, shared=%v, %v), want (7, true, nil)", r.v, r.shared, r.err)
	}
}

func TestGroupResultNotRetained(t *testing.T) {
	t.Parallel()
	var g Group[int]
	var runs atomic.Int32
	fn := func(context.Context) (int, error) {
		return int(runs.Add(1)), nil
	}

	v, shared, err := g.Do(context.Background(), "k", fn)
	if err != nil || shared || v != 1 {
		t.Fatalf("first Do = (%d, %v, %v), want (1, false, nil)", v, shared, err)
	}
	if n := groupEntries(&g); n != 0 {
		t.Fatalf("group retains %d calls after completion, want 0", n)
	}
	v, shared, err = g.Do(context.Background(), "k", fn)
	if err != nil || shared || v != 2 {
		t.Fatalf("second Do = (%d, %v, %v), want fn to run again: (2, false, nil)", v, shared, err)
	}
}

func TestGroupPrecancelledDoesNotRun(t *testing.T) {
	t.Parallel()
	var g Group[int]
	var runs atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := g.Do(ctx, "k", func(context.Context) (int, error) {
		runs.Add(1)
		return 1, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if n := runs.Load(); n != 0 {
		t.Fatalf("fn ran %d times for a cancelled caller, want 0", n)
	}
}

func TestGroupPanicReturnedAsError(t *testing.T) {
	t.Parallel()
	var g Group[int]
	release := make(chan struct{})
	fn := func(context.Context) (int, error) {
		<-release
		panic("boom")
	}

	errs := make(chan error, 2)
	call := func() {
		_, _, err := g.Do(context.Background(), "k", fn)
		errs <- err
	}
	go call()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 1 })
	go call()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 2 })
	close(release)

	for range 2 {
		err := <-errs
		requireCode(t, err, rcerr.CodeInternal)
		if !strings.Contains(err.Error(), "boom") {
			t.Fatalf("error = %v, want panic value in error", err)
		}
	}
	if n := groupEntries(&g); n != 0 {
		t.Fatalf("group retains %d calls after panic, want 0", n)
	}
}

func TestGroupGoexitReturnsInternalError(t *testing.T) {
	t.Parallel()
	var g Group[int]
	release := make(chan struct{})
	fn := func(context.Context) (int, error) {
		<-release
		runtime.Goexit()
		return 0, nil
	}

	errs := make(chan error, 2)
	call := func() {
		_, _, err := g.Do(context.Background(), "k", fn)
		errs <- err
	}
	go call()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 1 })
	go call()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 2 })
	close(release)

	for range 2 {
		err := <-errs
		requireCode(t, err, rcerr.CodeInternal)
		if !strings.Contains(err.Error(), "scrape goroutine exited unexpectedly") {
			t.Fatalf("error = %v, want goroutine exit message", err)
		}
	}
	if n := groupEntries(&g); n != 0 {
		t.Fatalf("group retains %d calls after Goexit, want 0", n)
	}
}

func TestGroupLateJoinerRunsFreshExecution(t *testing.T) {
	t.Parallel()
	var g Group[int]
	firstRelease := make(chan struct{})
	firstDone := make(chan struct{})
	first := func(context.Context) (int, error) {
		defer close(firstDone)
		<-firstRelease
		return 1, nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, _, err := g.Do(ctx1, "k", first)
		firstErr <- err
	}()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 1 })
	cancel1()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller error = %v, want context.Canceled", err)
	}

	// The first execution is still blocked, but its only caller left, so the entry is gone and a new caller
	// must start a fresh execution rather than join the cancelled one.
	secondRelease := make(chan struct{})
	second := func(context.Context) (int, error) {
		<-secondRelease
		return 2, nil
	}
	secondOut := make(chan groupOutcome, 1)
	go func() {
		v, shared, err := g.Do(context.Background(), "k", second)
		secondOut <- groupOutcome{v, shared, err}
	}()
	waitUntil(t, func() bool { return groupRefs(&g, "k") == 1 })

	close(firstRelease)
	<-firstDone
	close(secondRelease)
	r := <-secondOut
	if r.err != nil || r.shared || r.v != 2 {
		t.Fatalf("late joiner = (%d, shared=%v, %v), want fresh (2, false, nil)", r.v, r.shared, r.err)
	}
}

// groupRemoval is what the groupEntryRemovedHook test seam observed for one execution.
type groupRemoval struct {
	present  bool
	released bool
}

// setGroupEntryRemovedHook installs hook as the groupEntryRemovedHook seam and returns a function that restores the
// hook that was installed before.
func setGroupEntryRemovedHook(hook func(key string, done <-chan struct{})) (restore func()) {
	prev := groupEntryRemovedHook.Swap(&hook)
	return func() { groupEntryRemovedHook.Store(prev) }
}

// TestGroupEntryRemovedBeforeWaitersReleased checks, deterministically, that run removes the entry before it releases
// the waiters. A waiter that resumes from Do and immediately calls Do again with the same key must start a new
// execution. The seam reports, for every execution, whether the key is still in the map and whether the done channel
// is already closed; the correct order yields neither.
//
// The test is not parallel: the groupEntryRemovedHook seam is package state that every Group execution reads.
func TestGroupEntryRemovedBeforeWaitersReleased(t *testing.T) {
	const rounds = 300
	var g Group[int]
	// Two executions per round: the starter's, and the re-entrant call's. The buffer lets the hook never block.
	removals := make(chan groupRemoval, 2)
	restore := setGroupEntryRemovedHook(func(key string, done <-chan struct{}) {
		g.mu.Lock()
		_, present := g.calls[key]
		g.mu.Unlock()
		released := false
		select {
		case <-done:
			released = true
		default:
		}
		removals <- groupRemoval{present: present, released: released}
	})
	t.Cleanup(restore)

	for round := range rounds {
		release := make(chan struct{})
		fn := func(context.Context) (int, error) {
			<-release
			return 1, nil
		}
		starter := make(chan groupOutcome, 1)
		go func() {
			v, shared, err := g.Do(context.Background(), "k", fn)
			starter <- groupOutcome{v, shared, err}
		}()
		waitUntil(t, func() bool { return groupRefs(&g, "k") == 1 })

		again := make(chan groupOutcome, 1)
		go func() {
			if _, _, err := g.Do(context.Background(), "k", fn); err != nil {
				again <- groupOutcome{err: err}
				return
			}
			v, shared, err := g.Do(context.Background(), "k", func(context.Context) (int, error) { return 2, nil })
			again <- groupOutcome{v, shared, err}
		}()
		waitUntil(t, func() bool { return groupRefs(&g, "k") == 2 })
		close(release)

		if r := <-starter; r.err != nil || r.v != 1 {
			t.Fatalf("round %d: starter = (%d, %v), want (1, nil)", round, r.v, r.err)
		}
		if r := <-again; r.err != nil || r.shared || r.v != 2 {
			t.Fatalf("round %d: re-entrant call = (%d, shared=%v, %v), want fresh (2, false, nil)", round, r.v, r.shared, r.err)
		}
		for range 2 {
			if r := <-removals; r.present || r.released {
				t.Fatalf("round %d: entry removal observed present=%v released=%v, want absent and not yet released", round, r.present, r.released)
			}
		}
	}
}
