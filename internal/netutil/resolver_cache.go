package netutil

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxCacheTTL caps how long a resolved host stays cached, whatever the caller requests.
const maxCacheTTL = 30 * time.Second

// cacheEntry is one cached lookup result and the time it stops being valid.
type cacheEntry struct {
	addrs   []netip.Addr
	expires time.Time
}

// lookupCall is one in-flight inner lookup shared by every caller waiting on the same key.
//
// refs counts the callers still waiting. When it drops to zero the shared lookup is canceled.
// addrs and err are written once, before done is closed.
type lookupCall struct {
	done   chan struct{}
	refs   int
	cancel context.CancelFunc
	addrs  []netip.Addr
	err    error
}

// cachedResolver is a bounded, FIFO-evicting in-process DNS cache.
//
// Invariant: order holds exactly the keys of entries, each once, oldest first.
// Invariant: calls holds at most one lookupCall per key, and only while that lookup is running.
type cachedResolver struct {
	inner      Resolver
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	mu      sync.Mutex
	entries map[string]cacheEntry
	order   []string
	calls   map[string]*lookupCall
}

// NewCachedResolver wraps inner with a bounded DNS cache of at most maxEntries hosts.
//
// Entries live for min(maxTTL, 30s). Errors and empty results are never cached.
// Concurrent misses for the same host share one inner lookup, which is canceled only when every
// caller waiting on it has canceled. When maxEntries is zero or negative, inner is returned unchanged.
func NewCachedResolver(inner Resolver, maxEntries int, maxTTL time.Duration) Resolver {
	if maxEntries <= 0 {
		return inner
	}
	return newCachedResolver(inner, maxEntries, maxTTL, time.Now)
}

// newCachedResolver builds a cachedResolver that reads time from now, so tests can control expiry.
func newCachedResolver(inner Resolver, maxEntries int, maxTTL time.Duration, now func() time.Time) *cachedResolver {
	return &cachedResolver{
		inner:      inner,
		maxEntries: maxEntries,
		ttl:        min(maxTTL, maxCacheTTL),
		now:        now,
		entries:    make(map[string]cacheEntry),
		calls:      make(map[string]*lookupCall),
	}
}

// LookupNetIP returns a cached result for network and host, or joins or starts the inner lookup.
func (c *cachedResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	key := network + "|" + strings.ToLower(host)

	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && c.now().Before(entry.expires) {
		c.mu.Unlock()
		return slices.Clone(entry.addrs), nil
	}
	call, ok := c.calls[key]
	if ok {
		call.refs++
	} else {
		call = c.startLocked(ctx, network, host, key)
	}
	c.mu.Unlock()

	return c.await(ctx, host, key, call)
}

// startLocked registers and starts the single inner lookup for key. The caller holds mu.
//
// The lookup runs on a context that keeps the first caller's values but not its cancellation.
func (c *cachedResolver) startLocked(ctx context.Context, network, host, key string) *lookupCall {
	lookupCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call := &lookupCall{done: make(chan struct{}), refs: 1, cancel: cancel}
	c.calls[key] = call
	go c.run(lookupCtx, network, host, key, call)
	return call
}

// run performs the inner lookup, caches a successful non-empty result, and publishes the outcome to every waiter.
func (c *cachedResolver) run(ctx context.Context, network, host, key string, call *lookupCall) {
	addrs, err := c.inner.LookupNetIP(ctx, network, host)

	c.mu.Lock()
	if c.calls[key] == call {
		delete(c.calls, key)
	}
	if err == nil && len(addrs) > 0 {
		c.storeLocked(key, addrs)
	}
	call.addrs, call.err = addrs, err
	c.mu.Unlock()

	call.cancel()
	close(call.done)
}

// await waits for call to finish or for ctx to end, whichever comes first.
func (c *cachedResolver) await(ctx context.Context, host, key string, call *lookupCall) ([]netip.Addr, error) {
	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return slices.Clone(call.addrs), nil
	case <-ctx.Done():
		c.release(key, call)
		return nil, fmt.Errorf("dns lookup for %s: %w", host, ctx.Err())
	}
}

// release drops one waiter from call. When none remain, the shared lookup is canceled and
// removed from calls, so a later caller starts a fresh lookup instead of joining a canceled one.
func (c *cachedResolver) release(key string, call *lookupCall) {
	c.mu.Lock()
	defer c.mu.Unlock()

	call.refs--
	if call.refs > 0 {
		return
	}
	if c.calls[key] == call {
		delete(c.calls, key)
	}
	call.cancel()
}

// storeLocked records addrs under key, replacing an expired entry in place or evicting the oldest entry at capacity.
// The caller holds mu.
func (c *cachedResolver) storeLocked(key string, addrs []netip.Addr) {
	entry := cacheEntry{addrs: slices.Clone(addrs), expires: c.now().Add(c.ttl)}
	if _, exists := c.entries[key]; exists {
		c.entries[key] = entry
		return
	}
	for len(c.entries) >= c.maxEntries && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
	c.entries[key] = entry
	c.order = append(c.order, key)
}
