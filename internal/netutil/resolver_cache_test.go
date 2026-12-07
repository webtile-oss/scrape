package netutil

import (
	"context"
	"errors"
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingResolver returns addrs for every lookup and counts the lookups.
type countingResolver struct {
	addrs []netip.Addr
	err   error
	calls int
}

func (r *countingResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return slices.Clone(r.addrs), nil
}

// fakeClock is a manually advanced time source for cache tests.
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }

func newTestCache(inner Resolver, maxEntries int, maxTTL time.Duration, clock *fakeClock) Resolver {
	return newCachedResolver(inner, maxEntries, maxTTL, clock.Now)
}

func TestNewCachedResolverDisabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		maxEntries int
	}{
		{name: "zero entries", maxEntries: 0},
		{name: "negative entries", maxEntries: -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			inner := &countingResolver{addrs: mustAddrs(t, "8.8.8.8")}
			got := NewCachedResolver(inner, tt.maxEntries, time.Minute)
			if got != Resolver(inner) {
				t.Fatalf("NewCachedResolver returned %T, want inner resolver unchanged", got)
			}
		})
	}
}

// TestNewCachedResolverDoesNotPreallocateMap checks that a large entry cap does not allocate a map of that size up front:
// the map grows with the entries it holds. It is not parallel: it reads the process-wide allocation counter.
func TestNewCachedResolverDoesNotPreallocateMap(t *testing.T) {
	const maxAllocBytes = 64 << 20

	inner := &countingResolver{addrs: mustAddrs(t, "8.8.8.8")}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	cache := NewCachedResolver(inner, 100_000_000, time.Minute)
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(cache)

	if got := after.TotalAlloc - before.TotalAlloc; got > maxAllocBytes {
		t.Fatalf("NewCachedResolver with 100000000 entries allocated %d bytes, want at most %d", got, maxAllocBytes)
	}
}

func TestCachedResolverHitAndExpiry(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: time.Unix(1_000, 0)}
	inner := &countingResolver{addrs: mustAddrs(t, "93.184.216.34")}
	cache := newTestCache(inner, 8, time.Minute, clock)

	// First lookup misses and calls inner.
	if _, err := cache.LookupNetIP(context.Background(), "ip", "Example.com"); err != nil {
		t.Fatalf("first lookup error = %v", err)
	}
	// Same host, different case, within TTL: served from cache.
	got, err := cache.LookupNetIP(context.Background(), "ip", "example.com")
	if err != nil {
		t.Fatalf("second lookup error = %v", err)
	}
	if !slices.Equal(got, mustAddrs(t, "93.184.216.34")) {
		t.Fatalf("cached addrs = %v", got)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls after hit = %d, want 1", inner.calls)
	}

	// Past the 30s cap (maxTTL is one minute, so the cap applies): inner is called again.
	clock.now = clock.now.Add(31 * time.Second)
	if _, err := cache.LookupNetIP(context.Background(), "ip", "example.com"); err != nil {
		t.Fatalf("expired lookup error = %v", err)
	}
	if inner.calls != 2 {
		t.Fatalf("inner calls after expiry = %d, want 2", inner.calls)
	}
}

func TestCachedResolverTTLUsesSmallerBound(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: time.Unix(1_000, 0)}
	inner := &countingResolver{addrs: mustAddrs(t, "93.184.216.34")}
	cache := newTestCache(inner, 8, 5*time.Second, clock)

	if _, err := cache.LookupNetIP(context.Background(), "ip", "example.com"); err != nil {
		t.Fatalf("first lookup error = %v", err)
	}
	clock.now = clock.now.Add(6 * time.Second)
	if _, err := cache.LookupNetIP(context.Background(), "ip", "example.com"); err != nil {
		t.Fatalf("second lookup error = %v", err)
	}
	if inner.calls != 2 {
		t.Fatalf("inner calls = %d, want 2 after maxTTL of 5s elapsed", inner.calls)
	}
}

func TestCachedResolverEvictsOldestAtCapacity(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: time.Unix(1_000, 0)}
	inner := &countingResolver{addrs: mustAddrs(t, "93.184.216.34")}
	cache := newTestCache(inner, 2, time.Minute, clock)
	ctx := context.Background()

	for _, host := range []string{"a.example", "b.example"} {
		if _, err := cache.LookupNetIP(ctx, "ip", host); err != nil {
			t.Fatalf("lookup %s error = %v", host, err)
		}
	}
	// Inserting a third host evicts a.example, the oldest entry.
	if _, err := cache.LookupNetIP(ctx, "ip", "c.example"); err != nil {
		t.Fatalf("lookup c.example error = %v", err)
	}
	if inner.calls != 3 {
		t.Fatalf("inner calls = %d, want 3", inner.calls)
	}

	// b.example and c.example are still cached.
	for _, host := range []string{"b.example", "c.example"} {
		if _, err := cache.LookupNetIP(ctx, "ip", host); err != nil {
			t.Fatalf("lookup %s error = %v", host, err)
		}
	}
	if inner.calls != 3 {
		t.Fatalf("inner calls after cached hits = %d, want 3", inner.calls)
	}

	// a.example was evicted, so it misses.
	if _, err := cache.LookupNetIP(ctx, "ip", "a.example"); err != nil {
		t.Fatalf("lookup a.example error = %v", err)
	}
	if inner.calls != 4 {
		t.Fatalf("inner calls after evicted lookup = %d, want 4", inner.calls)
	}
}

func TestCachedResolverDoesNotCacheFailures(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: time.Unix(1_000, 0)}
	tests := []struct {
		name  string
		inner *countingResolver
	}{
		{name: "error result", inner: &countingResolver{err: errors.New("servfail")}},
		{name: "empty result", inner: &countingResolver{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cache := newTestCache(tt.inner, 8, time.Minute, clock)
			for range 2 {
				_, _ = cache.LookupNetIP(context.Background(), "ip", "example.com")
			}
			if tt.inner.calls != 2 {
				t.Fatalf("inner calls = %d, want 2 (nothing cached)", tt.inner.calls)
			}
		})
	}
}

// gatedResolver counts lookups and blocks each one until gate is closed or its context ends.
type gatedResolver struct {
	addrs   []netip.Addr
	gate    chan struct{}
	calls   atomic.Int32
	started chan context.Context
}

func newGatedResolver(addrs []netip.Addr) *gatedResolver {
	return &gatedResolver{addrs: addrs, gate: make(chan struct{}), started: make(chan context.Context, 1)}
}

func (r *gatedResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	r.calls.Add(1)
	select {
	case r.started <- ctx:
	default:
	}
	select {
	case <-r.gate:
		return slices.Clone(r.addrs), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// inflightRefs returns the number of callers waiting on the in-flight lookup for host, or zero when none is running.
func (c *cachedResolver) inflightRefs(host string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if call, ok := c.calls["ip|"+host]; ok {
		return call.refs
	}
	return 0
}

// waitForRefs polls until the in-flight lookup for host has refs waiting callers.
func waitForRefs(t *testing.T, c *cachedResolver, host string, refs int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.inflightRefs(host) != refs {
		if time.Now().After(deadline) {
			t.Fatalf("in-flight refs for %s = %d, want %d", host, c.inflightRefs(host), refs)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCachedResolverCoalescesConcurrentMisses(t *testing.T) {
	t.Parallel()

	const callers = 32
	inner := newGatedResolver(mustAddrs(t, "93.184.216.34"))
	cache := newCachedResolver(inner, 8, time.Minute, time.Now)

	var wg sync.WaitGroup
	results := make([][]netip.Addr, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Go(func() {
			results[i], errs[i] = cache.LookupNetIP(context.Background(), "ip", "example.com")
		})
	}
	// Hold the lookup open until every caller has joined it, so none can miss the in-flight call.
	waitForRefs(t, cache, "example.com", callers)
	close(inner.gate)
	wg.Wait()

	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("inner calls = %d, want 1", got)
	}
	want := mustAddrs(t, "93.184.216.34")
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d error = %v", i, errs[i])
		}
		if !slices.Equal(results[i], want) {
			t.Fatalf("caller %d addrs = %v, want %v", i, results[i], want)
		}
	}
}

func TestCachedResolverCancelsLookupWhenAllCallersCancel(t *testing.T) {
	t.Parallel()

	const callers = 3
	inner := newGatedResolver(mustAddrs(t, "93.184.216.34"))
	cache := newCachedResolver(inner, 8, time.Minute, time.Now)

	cancels := make([]context.CancelFunc, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		var ctx context.Context
		ctx, cancels[i] = context.WithCancel(context.Background())
		wg.Go(func() {
			_, errs[i] = cache.LookupNetIP(ctx, "ip", "example.com")
		})
	}
	waitForRefs(t, cache, "example.com", callers)

	lookupCtx := <-inner.started
	for _, cancel := range cancels {
		cancel()
	}
	wg.Wait()

	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller %d error = %v, want context.Canceled", i, err)
		}
	}
	select {
	case <-lookupCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("inner lookup context not canceled after every caller canceled")
	}
	if got := cache.inflightRefs("example.com"); got != 0 {
		t.Fatalf("in-flight refs after all cancels = %d, want 0", got)
	}
}

func TestCachedResolverOneCancelDoesNotCancelOthers(t *testing.T) {
	t.Parallel()

	inner := newGatedResolver(mustAddrs(t, "93.184.216.34"))
	cache := newCachedResolver(inner, 8, time.Minute, time.Now)

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()

	errA := make(chan error, 1)
	go func() {
		_, err := cache.LookupNetIP(ctxA, "ip", "example.com")
		errA <- err
	}()
	lookupCtx := <-inner.started

	type outcome struct {
		addrs []netip.Addr
		err   error
	}
	resultB := make(chan outcome, 1)
	go func() {
		addrs, err := cache.LookupNetIP(context.Background(), "ip", "example.com")
		resultB <- outcome{addrs: addrs, err: err}
	}()
	waitForRefs(t, cache, "example.com", 2)

	cancelA()
	if err := <-errA; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller A error = %v, want context.Canceled", err)
	}
	waitForRefs(t, cache, "example.com", 1)
	if err := lookupCtx.Err(); err != nil {
		t.Fatalf("inner lookup context canceled while caller B waits: %v", err)
	}

	close(inner.gate)
	got := <-resultB
	if got.err != nil {
		t.Fatalf("caller B error = %v", got.err)
	}
	if !slices.Equal(got.addrs, mustAddrs(t, "93.184.216.34")) {
		t.Fatalf("caller B addrs = %v", got.addrs)
	}
}

func TestCachedResolverRetriesAfterCachedFailure(t *testing.T) {
	t.Parallel()

	inner := &sequenceResolver{
		results: []sequenceResult{
			{err: errors.New("servfail")},
			{addrs: mustAddrs(t, "93.184.216.34")},
		},
	}
	cache := newCachedResolver(inner, 8, time.Minute, time.Now)

	if _, err := cache.LookupNetIP(context.Background(), "ip", "example.com"); err == nil {
		t.Fatal("first lookup error = nil, want servfail")
	}
	got, err := cache.LookupNetIP(context.Background(), "ip", "example.com")
	if err != nil {
		t.Fatalf("second lookup error = %v", err)
	}
	if !slices.Equal(got, mustAddrs(t, "93.184.216.34")) {
		t.Fatalf("second lookup addrs = %v", got)
	}
	if inner.calls.Load() != 2 {
		t.Fatalf("inner calls = %d, want 2 (failure not cached)", inner.calls.Load())
	}
}

// sequenceResult is one scripted answer of sequenceResolver.
type sequenceResult struct {
	addrs []netip.Addr
	err   error
}

// sequenceResolver answers its lookups in order, one scripted result each.
type sequenceResolver struct {
	mu      sync.Mutex
	results []sequenceResult
	calls   atomic.Int32
}

func (r *sequenceResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.calls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.results[0]
	r.results = r.results[1:]
	return next.addrs, next.err
}
