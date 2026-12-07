package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Group coalesces concurrent calls that share a key into one execution.
//
// The shared execution runs with a context that is cancelled only when every caller subscribed to it has
// cancelled. The entry is removed before waiters are released, so no result is retained after completion.
// The zero value is ready to use.
type Group[T any] struct {
	mu    sync.Mutex
	calls map[string]*call[T]
}

// call is one in-flight execution shared by refs subscribed callers.
type call[T any] struct {
	done   chan struct{}
	refs   int
	cancel context.CancelFunc
	val    T
	err    error
}

// groupEntryRemovedHook is a test seam. When set, run calls it after the call's entry is removed from the map and
// before the call's context is cancelled and its waiters are released, with the key and the call's done channel.
// The pointer is atomic because executions that outlive a test still read it.
var groupEntryRemovedHook atomic.Pointer[func(key string, done <-chan struct{})]

// Do runs fn for key and returns its result to every concurrent caller with the same key.
//
// shared is true only for a caller that joined an execution another caller started. fn runs with the context
// values of the first caller that started the execution, but without that caller's cancellation. A caller whose
// ctx is cancelled before the result is ready returns ctx.Err() and leaves the execution; the execution's
// context is cancelled only when no caller remains. If fn panics, or exits its goroutine with runtime.Goexit,
// every caller receives an INTERNAL_ERROR rcerr.
func (g *Group[T]) Do(ctx context.Context, key string, fn func(ctx context.Context) (T, error)) (v T, shared bool, err error) {
	if err = ctx.Err(); err != nil {
		return v, false, err
	}

	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*call[T])
	}
	c, joined := g.calls[key]
	if joined {
		c.refs++
	} else {
		// cancel is stored in call and invoked by run once fn returns, or by leave when the last subscriber cancels.
		execCtx, cancel := context.WithCancel(context.WithoutCancel(ctx)) //nolint:gosec // G118: see comment above.
		c = &call[T]{done: make(chan struct{}), refs: 1, cancel: cancel}
		g.calls[key] = c
		go g.run(execCtx, key, c, fn)
	}
	g.mu.Unlock()

	select {
	case <-c.done:
		return c.val, joined, c.err
	case <-ctx.Done():
		g.leave(key, c)
		return v, joined, ctx.Err()
	}
}

// run executes fn, removes the entry, and releases the waiters. A panic or runtime.Goexit in fn is reported to
// the waiters as an INTERNAL_ERROR error instead of leaving them blocked.
func (g *Group[T]) run(ctx context.Context, key string, c *call[T], fn func(ctx context.Context) (T, error)) {
	returned := false
	defer func() {
		if !returned {
			c.err = internalFailure(recover())
		}
		g.mu.Lock()
		if g.calls[key] == c {
			delete(g.calls, key)
		}
		g.mu.Unlock()
		if hook := groupEntryRemovedHook.Load(); hook != nil {
			(*hook)(key, c.done)
		}
		c.cancel()
		close(c.done)
	}()
	c.val, c.err = fn(ctx)
	returned = true
}

// internalFailure returns the error reported when fn did not return normally. r is the recovered panic value, or
// nil when fn exited through runtime.Goexit. A recovered panic is logged once with its stack to stderr.
func internalFailure(r any) error {
	if r == nil {
		return rcerr.New(rcerr.CodeInternal, "scrape goroutine exited unexpectedly")
	}
	slog.Error("coalesced scrape panicked", "panic", r, "stack", string(debug.Stack()))
	return rcerr.Wrap(rcerr.CodeInternal, "coalesced scrape panicked", fmt.Errorf("panic: %v", r))
}

// leave drops one subscriber of c. When none remain it cancels the execution and removes the entry so that a
// later caller starts a fresh execution instead of joining a cancelled one.
func (g *Group[T]) leave(key string, c *call[T]) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c.refs--
	if c.refs > 0 {
		return
	}
	c.cancel()
	if g.calls[key] == c {
		delete(g.calls, key)
	}
}
