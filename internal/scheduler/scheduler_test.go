package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// fakeMemory is an injectable MemAvailable source whose value tests change while acquisitions wait. reads counts
// the calls so that tests can bound how often the scheduler samples memory.
type fakeMemory struct {
	bytes atomic.Uint64
	known atomic.Bool
	reads atomic.Int64
}

func newFakeMemory(bytes uint64, known bool) *fakeMemory {
	m := &fakeMemory{}
	m.bytes.Store(bytes)
	m.known.Store(known)
	return m
}

func (m *fakeMemory) read() (uint64, bool) {
	m.reads.Add(1)
	return m.bytes.Load(), m.known.Load()
}

// waitUntil polls cond until it holds or a deadline passes.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// requireCode fails the test unless err carries the rcerr code want.
func requireCode(t *testing.T, err error, want rcerr.Code) {
	t.Helper()
	got, ok := rcerr.CodeOf(err)
	if !ok || got != want {
		t.Fatalf("error = %v, want code %s", err, want)
	}
}

// hostsLen returns the number of host entries currently in the map.
func hostsLen(s *Scheduler) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hosts)
}

// hostRefs returns the reference count of key, or 0 when it has no entry.
func hostRefs(s *Scheduler, key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.hosts[key]; e != nil {
		return e.refs
	}
	return 0
}

// samplerRunning reports whether the memory sampler goroutine is running.
func samplerIsRunning(s *Scheduler) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.samplerRunning
}

func TestNewAppliesDefaults(t *testing.T) {
	t.Parallel()
	defaultBrowser := min(6, max(3, runtime.NumCPU()/2))
	tests := []struct {
		name        string
		cfg         Config
		wantHTTP    int
		wantBrowser int
		wantPerHost int
	}{
		{name: "zero values", cfg: Config{}, wantHTTP: 32, wantBrowser: defaultBrowser, wantPerHost: 4},
		{name: "browser above ceiling clamps", cfg: Config{MaxBrowser: 99}, wantHTTP: 32, wantBrowser: 16, wantPerHost: 4},
		{name: "browser within range kept", cfg: Config{MaxBrowser: 3, MaxHTTP: 7, MaxPerHost: 2}, wantHTTP: 7, wantBrowser: 3, wantPerHost: 2},
		{name: "negative selects default", cfg: Config{MaxHTTP: -1, MaxPerHost: -5}, wantHTTP: 32, wantBrowser: defaultBrowser, wantPerHost: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(tt.cfg)
			if s.limit[ClassHTTP] != tt.wantHTTP || s.limit[ClassBrowser] != tt.wantBrowser {
				t.Fatalf("limits = %d/%d, want %d/%d", s.limit[ClassHTTP], s.limit[ClassBrowser], tt.wantHTTP, tt.wantBrowser)
			}
			if s.cfg.MaxPerHost != tt.wantPerHost {
				t.Fatalf("MaxPerHost = %d, want %d", s.cfg.MaxPerHost, tt.wantPerHost)
			}
			if s.cfg.MinFreeRAMBytes != 512<<20 || s.cfg.ExtractBudgetBytes != 256<<20 || s.cfg.ExtractWeight != 64 {
				t.Fatalf("memory defaults = %d/%d/%d", s.cfg.MinFreeRAMBytes, s.cfg.ExtractBudgetBytes, s.cfg.ExtractWeight)
			}
			if want := min(runtime.GOMAXPROCS(0), 4); s.cfg.MaxExtract != want {
				t.Fatalf("MaxExtract = %d, want min(GOMAXPROCS, 4) = %d", s.cfg.MaxExtract, want)
			}
		})
	}
}

func TestSchedulerLimits(t *testing.T) {
	t.Parallel()
	defaultBrowser := min(6, max(3, runtime.NumCPU()/2))
	tests := []struct {
		name string
		cfg  Config
		want Limits
	}{
		{name: "zero values select defaults", cfg: Config{}, want: Limits{MaxHTTP: 32, MaxBrowser: defaultBrowser, MaxPerHost: 4}},
		{name: "negative values select defaults", cfg: Config{MaxHTTP: -1, MaxBrowser: -1, MaxPerHost: -5}, want: Limits{MaxHTTP: 32, MaxBrowser: defaultBrowser, MaxPerHost: 4}},
		{name: "explicit values kept", cfg: Config{MaxHTTP: 7, MaxBrowser: 3, MaxPerHost: 2}, want: Limits{MaxHTTP: 7, MaxBrowser: 3, MaxPerHost: 2}},
		{name: "browser at ceiling kept", cfg: Config{MaxBrowser: 16}, want: Limits{MaxHTTP: 32, MaxBrowser: 16, MaxPerHost: 4}},
		{name: "browser above ceiling clamps to 16", cfg: Config{MaxBrowser: 17}, want: Limits{MaxHTTP: 32, MaxBrowser: 16, MaxPerHost: 4}},
		{name: "browser far above ceiling clamps to 16", cfg: Config{MaxBrowser: 99}, want: Limits{MaxHTTP: 32, MaxBrowser: 16, MaxPerHost: 4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := New(tt.cfg).Limits(); got != tt.want {
				t.Fatalf("Limits() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestBrowserDefaultFollowsNumCPU checks the default browser tab count, min(6, max(3, cpu/2)), for CPU counts from one
// to sixty-four. It replaces numCPU, so it must not run in parallel.
func TestBrowserDefaultFollowsNumCPU(t *testing.T) {
	saved := numCPU
	t.Cleanup(func() { numCPU = saved })

	tests := []struct {
		cpu  int
		want int
	}{
		{cpu: 1, want: 3},
		{cpu: 2, want: 3},
		{cpu: 4, want: 3},
		{cpu: 6, want: 3},
		{cpu: 8, want: 4},
		{cpu: 12, want: 6},
		{cpu: 16, want: 6},
		{cpu: 40, want: 6},
		{cpu: 64, want: 6},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("cpu %d", tt.cpu), func(t *testing.T) {
			numCPU = func() int { return tt.cpu }
			if got := New(Config{}).Limits().MaxBrowser; got != tt.want {
				t.Fatalf("default MaxBrowser = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestAcquirePerHostCapAndEntryDeletion(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 100, MaxPerHost: 2})
	ctx := context.Background()
	const host = "https://a.example:443"

	r1, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Acquire(ctx, ClassHTTP, host, 20*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)

	other, err := s.Acquire(ctx, ClassHTTP, "https://b.example:443", 0)
	if err != nil {
		t.Fatalf("other host blocked by per-host cap: %v", err)
	}
	other.Release()

	if got := s.Stats().ActiveHosts; got != 1 {
		t.Fatalf("ActiveHosts = %d, want 1", got)
	}
	r1.Release()
	r2.Release()
	if n := hostsLen(s); n != 0 {
		t.Fatalf("host map has %d entries after all released, want 0", n)
	}
	if st := s.Stats(); st.ActiveHTTP != 0 || st.ActiveHosts != 0 {
		t.Fatalf("Stats after release = %+v", st)
	}
}

func TestAcquireClassCap(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		class Class
		cfg   Config
	}{
		{name: "http", class: ClassHTTP, cfg: Config{MaxHTTP: 2, MaxPerHost: 10}},
		{name: "browser", class: ClassBrowser, cfg: Config{MaxBrowser: 2, MaxPerHost: 10, MemAvailable: newFakeMemory(1<<40, true).read}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(tt.cfg)
			ctx := context.Background()
			r1, err := s.Acquire(ctx, tt.class, "https://a.example:443", 0)
			if err != nil {
				t.Fatal(err)
			}
			r2, err := s.Acquire(ctx, tt.class, "https://b.example:443", 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Acquire(ctx, tt.class, "https://c.example:443", 20*time.Millisecond)
			requireCode(t, err, rcerr.CodeQueueTimeout)
			r1.Release()
			r2.Release()
		})
	}
}

func TestAcquireCapsUnderLoad(t *testing.T) {
	t.Parallel()
	const (
		maxHTTP    = 8
		maxPerHost = 2
		hosts      = 50
		workers    = 100
	)
	s := New(Config{MaxHTTP: maxHTTP, MaxPerHost: maxPerHost})
	var (
		current     atomic.Int32
		peakGlobal  atomic.Int32
		hostCurrent [hosts]atomic.Int32
		hostPeak    [hosts]atomic.Int32
	)
	raise := func(peak *atomic.Int32, v int32) {
		for {
			old := peak.Load()
			if v <= old || peak.CompareAndSwap(old, v) {
				return
			}
		}
	}

	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			h := i % hosts
			key := fmt.Sprintf("https://h%d.example:443", h)
			sl, err := s.Acquire(context.Background(), ClassHTTP, key, 0)
			if err != nil {
				t.Error(err)
				return
			}
			raise(&peakGlobal, current.Add(1))
			raise(&hostPeak[h], hostCurrent[h].Add(1))
			for range 5 {
				runtime.Gosched()
			}
			hostCurrent[h].Add(-1)
			current.Add(-1)
			sl.Release()
		})
	}
	wg.Wait()

	if p := peakGlobal.Load(); p > maxHTTP || p == 0 {
		t.Fatalf("peak global concurrency = %d, want 1..%d", p, maxHTTP)
	}
	for h := range hosts {
		if p := hostPeak[h].Load(); p > maxPerHost {
			t.Fatalf("host %d peak concurrency = %d, want <= %d", h, p, maxPerHost)
		}
	}
	if n := hostsLen(s); n != 0 {
		t.Fatalf("host map has %d entries after load, want 0", n)
	}
}

func TestAcquireQueueTimeoutLeavesNoSlot(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 1, MaxPerHost: 10})
	ctx := context.Background()
	const host = "https://a.example:443"

	held, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Acquire(ctx, ClassHTTP, host, 10*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)
	if st := s.Stats(); st.WaitingHTTP != 0 || st.ActiveHTTP != 1 {
		t.Fatalf("Stats after timeout = %+v, want 1 active and 0 waiting", st)
	}
	held.Release()

	next, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatalf("slot leaked by timed-out waiter: %v", err)
	}
	next.Release()
	if n := hostsLen(s); n != 0 {
		t.Fatalf("host map has %d entries, want 0", n)
	}
}

func TestAcquireContextCancelWhileWaiting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		cfg       Config
		waitReady func(s *Scheduler) bool
	}{
		{
			name:      "class slot wait",
			cfg:       Config{MaxHTTP: 1, MaxPerHost: 10},
			waitReady: func(s *Scheduler) bool { return s.Stats().WaitingHTTP == 1 },
		},
		{
			name:      "per-host slot wait",
			cfg:       Config{MaxHTTP: 10, MaxPerHost: 1},
			waitReady: func(s *Scheduler) bool { return hostRefs(s, "https://a.example:443") == 2 },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(tt.cfg)
			const host = "https://a.example:443"
			held, err := s.Acquire(context.Background(), ClassHTTP, host, 0)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				_, err := s.Acquire(ctx, ClassHTTP, host, 0)
				errCh <- err
			}()
			waitUntil(t, func() bool { return tt.waitReady(s) })

			cancel()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled unchanged", err)
			}
			if st := s.Stats(); st.WaitingHTTP != 0 || st.ActiveHTTP != 1 {
				t.Fatalf("Stats after cancel = %+v, want 1 active and 0 waiting", st)
			}
			if n := hostRefs(s, host); n != 1 {
				t.Fatalf("host refs after cancel = %d, want 1 (the holder only)", n)
			}
			held.Release()
			if n := hostsLen(s); n != 0 {
				t.Fatalf("host map has %d entries, want 0", n)
			}
		})
	}
}

func TestAcquireContextAlreadyCancelled(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 1})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.Acquire(ctx, ClassHTTP, "https://a.example:443", 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if st := s.Stats(); st.ActiveHTTP != 0 || st.ActiveHosts != 0 {
		t.Fatalf("Stats = %+v, want nothing held", st)
	}
}

func TestAcquireBrowserMemoryPressure(t *testing.T) {
	t.Parallel()
	mem := newFakeMemory(100<<20, true)
	s := New(Config{MaxBrowser: 2, MemAvailable: mem.read})
	_, err := s.Acquire(context.Background(), ClassBrowser, "https://a.example:443", 30*time.Millisecond)
	requireCode(t, err, rcerr.CodeMemoryPressure)
	if st := s.Stats(); st.ActiveBrowser != 0 || st.WaitingBrowser != 0 || st.ActiveHosts != 0 {
		t.Fatalf("Stats after memory pressure = %+v, want all zero", st)
	}
}

func TestAcquireBrowserMemoryRecovers(t *testing.T) {
	t.Parallel()
	mem := newFakeMemory(100<<20, true)
	s := New(Config{MaxBrowser: 2, MemAvailable: mem.read})
	type result struct {
		slot *Slot
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		sl, err := s.Acquire(context.Background(), ClassBrowser, "https://a.example:443", 5*time.Second)
		resCh <- result{sl, err}
	}()

	select {
	case r := <-resCh:
		t.Fatalf("browser admitted under memory pressure: %v", r.err)
	case <-time.After(150 * time.Millisecond):
	}
	mem.bytes.Store(2 << 30)

	select {
	case r := <-resCh:
		if r.err != nil {
			t.Fatalf("Acquire after recovery: %v", r.err)
		}
		r.slot.Release()
	case <-time.After(5 * time.Second):
		t.Fatal("browser not admitted after memory recovered")
	}
}

func TestAcquireZeroTimeoutBrowserMemoryCap(t *testing.T) {
	t.Parallel()
	const capInterval = 20 * time.Millisecond
	t.Run("memory below floor fails at the cap", func(t *testing.T) {
		t.Parallel()
		s := New(Config{MaxBrowser: 2, MemAvailable: newFakeMemory(100<<20, true).read})
		s.memoryWaitCap = capInterval
		_, err := s.Acquire(context.Background(), ClassBrowser, "https://a.example:443", 0)
		requireCode(t, err, rcerr.CodeMemoryPressure)
	})
	t.Run("memory ok keeps waiting past the cap", func(t *testing.T) {
		t.Parallel()
		s := New(Config{MaxBrowser: 1, MemAvailable: newFakeMemory(1<<40, true).read})
		s.memoryWaitCap = capInterval
		held, err := s.Acquire(context.Background(), ClassBrowser, "https://a.example:443", 0)
		if err != nil {
			t.Fatal(err)
		}
		errCh := make(chan error, 1)
		go func() {
			sl, err := s.Acquire(context.Background(), ClassBrowser, "https://b.example:443", 0)
			if err == nil {
				sl.Release()
			}
			errCh <- err
		}()
		time.Sleep(5 * capInterval)
		held.Release()
		if err := <-errCh; err != nil {
			t.Fatalf("zero-timeout wait failed while memory was ok: %v", err)
		}
	})
}

func TestAcquireMemoryGateScope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		class Class
		mem   *fakeMemory
	}{
		{name: "unknown memory does not gate browser", class: ClassBrowser, mem: newFakeMemory(0, false)},
		{name: "low memory does not gate http", class: ClassHTTP, mem: newFakeMemory(1<<20, true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(Config{MaxBrowser: 2, MaxHTTP: 2, MemAvailable: tt.mem.read})
			sl, err := s.Acquire(context.Background(), tt.class, "https://a.example:443", 10*time.Millisecond)
			if err != nil {
				t.Fatalf("Acquire = %v, want admitted", err)
			}
			sl.Release()
		})
	}
}

func TestAcquireReleaseIdempotent(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 1, MaxPerHost: 1})
	ctx := context.Background()
	const host = "https://a.example:443"

	sl, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	sl.Release()
	sl.Release()
	if st := s.Stats(); st.ActiveHTTP != 0 {
		t.Fatalf("ActiveHTTP = %d after double release, want 0", st.ActiveHTTP)
	}

	again, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Acquire(ctx, ClassHTTP, host, 10*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)
	again.Release()
}

func TestAcquireRejectsUnknownClass(t *testing.T) {
	t.Parallel()
	s := New(Config{})
	_, err := s.Acquire(context.Background(), Class(9), "https://a.example:443", 0)
	requireCode(t, err, rcerr.CodeInvalidRequest)
}

func TestAcquireClassFIFOOrder(t *testing.T) {
	t.Parallel()
	const waiters = 3
	s := New(Config{MaxHTTP: 1, MaxPerHost: 10})
	ctx := context.Background()
	held, err := s.Acquire(ctx, ClassHTTP, "https://h0.example:443", 0)
	if err != nil {
		t.Fatal(err)
	}

	order := make(chan int, waiters)
	for i := 1; i <= waiters; i++ {
		go func() {
			sl, err := s.Acquire(ctx, ClassHTTP, fmt.Sprintf("https://h%d.example:443", i), 0)
			if err != nil {
				t.Error(err)
				return
			}
			order <- i
			sl.Release()
		}()
		waitUntil(t, func() bool { return s.Stats().WaitingHTTP == i })
	}
	held.Release()
	for want := 1; want <= waiters; want++ {
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("admitted waiter %d, want %d (FIFO)", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("waiter %d not admitted", want)
		}
	}
}

func TestAcquireHostSlotBeforeClassSlot(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 2, MaxPerHost: 1})
	const host = "https://a.example:443"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	holder, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitErr := make(chan error, 1)
	go func() {
		_, err := s.Acquire(ctx, ClassHTTP, host, 0)
		waitErr <- err
	}()
	waitUntil(t, func() bool { return hostRefs(s, host) == 2 })

	// The same-host waiter holds no class slot while it waits for the host slot, so the free class slot is usable.
	if st := s.Stats(); st.ActiveHTTP != 1 || st.WaitingHTTP != 0 {
		t.Fatalf("Stats while host waiter queued = %+v, want 1 active and 0 waiting", st)
	}
	other, err := s.Acquire(ctx, ClassHTTP, "https://b.example:443", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("other host blocked by a host waiter holding a class slot: %v", err)
	}
	other.Release()

	cancel()
	if err := <-waitErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("host waiter error = %v, want context.Canceled", err)
	}
	holder.Release()
}

func TestAbandonGrantedWaiterPassesWakeup(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 1, MaxPerHost: 10})
	ctx := context.Background()
	held, err := s.Acquire(ctx, ClassHTTP, "https://h0.example:443", 0)
	if err != nil {
		t.Fatal(err)
	}
	first := &waiter{ready: make(chan struct{})}
	second := &waiter{ready: make(chan struct{})}
	s.mu.Lock()
	s.classQueue[ClassHTTP].pushBack(first)
	s.classQueue[ClassHTTP].pushBack(second)
	s.mu.Unlock()

	// The release grants the first waiter; that waiter's caller then gives up before it takes the slot.
	held.Release()
	if err := s.abandonClass(ClassHTTP, first, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandonClass = %v, want context.Canceled", err)
	}

	select {
	case <-second.ready:
	default:
		t.Fatal("granted slot not passed to the next waiter")
	}
	s.mu.Lock()
	active, queued := s.active[ClassHTTP], s.classQueue[ClassHTTP].size
	s.mu.Unlock()
	if active != 1 || queued != 0 {
		t.Fatalf("active = %d, queued = %d after handoff, want 1 and 0", active, queued)
	}
}

func TestAbandonGrantedHostWaiterPassesWakeup(t *testing.T) {
	t.Parallel()
	const host = "https://h0.example:443"
	s := New(Config{MaxHTTP: 10, MaxPerHost: 1})
	ctx := context.Background()
	held, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	first := &waiter{ready: make(chan struct{})}
	second := &waiter{ready: make(chan struct{})}
	s.mu.Lock()
	e := s.hosts[host]
	e.refs += 2
	e.queue.pushBack(first)
	e.queue.pushBack(second)
	s.mu.Unlock()

	// The release grants the first waiter; that waiter's caller then gives up before it takes the slot.
	held.Release()
	if err := s.abandonHost(host, e, first, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandonHost = %v, want context.Canceled", err)
	}

	select {
	case <-second.ready:
	default:
		t.Fatal("granted host slot not passed to the next waiter")
	}
	s.mu.Lock()
	active, queued := e.active, e.queue.size
	s.mu.Unlock()
	if active != 1 || queued != 0 {
		t.Fatalf("host active = %d, queued = %d after handoff, want 1 and 0", active, queued)
	}
	if err := s.abandonHost(host, e, second, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup abandonHost = %v", err)
	}
	if st := s.Stats(); st != (Stats{}) {
		t.Fatalf("Stats after cleanup = %+v, want all zero", st)
	}
}

// TestAcquireHostFIFOOrder queues three waiters on one host with MaxPerHost 1 and checks that they are admitted in
// arrival order.
func TestAcquireHostFIFOOrder(t *testing.T) {
	t.Parallel()
	const (
		waiters = 3
		host    = "https://a.example:443"
	)
	s := New(Config{MaxHTTP: 10, MaxPerHost: 1})
	ctx := context.Background()
	held, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}

	order := make(chan int, waiters)
	for i := 1; i <= waiters; i++ {
		go func() {
			sl, err := s.Acquire(ctx, ClassHTTP, host, 0)
			if err != nil {
				t.Error(err)
				return
			}
			order <- i
			sl.Release()
		}()
		waitUntil(t, func() bool { return hostRefs(s, host) == i+1 })
	}
	held.Release()
	for want := 1; want <= waiters; want++ {
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("admitted host waiter %d, want %d (FIFO)", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("host waiter %d not admitted", want)
		}
	}
}

// TestAcquireClassDoesNotBargePastQueue sets up a free HTTP class slot with an older class waiter still queued. A new
// arrival must queue behind that waiter instead of taking the free slot.
func TestAcquireClassDoesNotBargePastQueue(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 2, MaxPerHost: 10})
	older := &waiter{ready: make(chan struct{})}
	s.mu.Lock()
	s.classQueue[ClassHTTP].pushBack(older)
	s.mu.Unlock()

	sl, err := s.Acquire(context.Background(), ClassHTTP, "https://a.example:443", 20*time.Millisecond)
	if err == nil {
		sl.Release()
		t.Fatal("new arrival took a free class slot ahead of a queued waiter")
	}
	requireCode(t, err, rcerr.CodeQueueTimeout)
	if err := s.abandonClass(ClassHTTP, older, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup abandonClass = %v", err)
	}
}

// TestAcquireHostDoesNotBargePastQueue sets up a free per-host slot with an older same-host waiter still queued. A
// new arrival for that host must queue behind that waiter instead of taking the free slot.
func TestAcquireHostDoesNotBargePastQueue(t *testing.T) {
	t.Parallel()
	const host = "https://a.example:443"
	s := New(Config{MaxHTTP: 10, MaxPerHost: 1})
	older := &waiter{ready: make(chan struct{})}
	s.mu.Lock()
	e := &hostEntry{refs: 1}
	s.hosts[host] = e
	e.queue.pushBack(older)
	s.mu.Unlock()

	sl, err := s.Acquire(context.Background(), ClassHTTP, host, 20*time.Millisecond)
	if err == nil {
		sl.Release()
		t.Fatal("new arrival took a free host slot ahead of a queued host waiter")
	}
	requireCode(t, err, rcerr.CodeQueueTimeout)
	if err := s.abandonHost(host, e, older, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup abandonHost = %v", err)
	}
	if n := hostsLen(s); n != 0 {
		t.Fatalf("host map has %d entries after cleanup, want 0", n)
	}
}

func TestSwitchClassKeepsHostSlotForEscalations(t *testing.T) {
	t.Parallel()
	// Audit regression: with MaxPerHost 4, four escalations for one host must all reach the browser pool.
	const perHost = 4
	s := New(Config{MaxHTTP: perHost, MaxBrowser: perHost, MaxPerHost: perHost, MemAvailable: newFakeMemory(1<<40, true).read})
	ctx := context.Background()
	const host = "https://a.example:443"

	slots := make([]*Slot, perHost)
	for i := range slots {
		sl, err := s.Acquire(ctx, ClassHTTP, host, 0)
		if err != nil {
			t.Fatal(err)
		}
		slots[i] = sl
	}
	errs := make(chan error, perHost)
	for _, sl := range slots {
		go func() {
			errs <- sl.SwitchClass(ctx, ClassBrowser, 2*time.Second)
		}()
	}
	for range perHost {
		if err := <-errs; err != nil {
			t.Fatalf("SwitchClass = %v, want every escalation admitted", err)
		}
	}
	if st := s.Stats(); st.ActiveBrowser != perHost || st.ActiveHTTP != 0 {
		t.Fatalf("Stats after escalations = %+v, want %d browser and 0 HTTP", st, perHost)
	}
	for _, sl := range slots {
		sl.Release()
	}
	if st := s.Stats(); st.ActiveBrowser != 0 || st.ActiveHosts != 0 {
		t.Fatalf("Stats after release = %+v, want nothing held", st)
	}
}

func TestSwitchClassFailureKeepsHostSlot(t *testing.T) {
	t.Parallel()
	const host = "https://a.example:443"
	s := New(Config{MaxHTTP: 4, MaxBrowser: 1, MaxPerHost: 2, MemAvailable: newFakeMemory(1<<40, true).read})
	ctx := context.Background()

	blocker, err := s.Acquire(ctx, ClassBrowser, "https://b.example:443", 0)
	if err != nil {
		t.Fatal(err)
	}
	sl, err := s.Acquire(ctx, ClassHTTP, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = sl.SwitchClass(ctx, ClassBrowser, 20*time.Millisecond)
	requireCode(t, err, rcerr.CodeQueueTimeout)

	st := s.Stats()
	if st.ActiveHTTP != 0 || st.ActiveBrowser != 1 || st.WaitingBrowser != 0 || st.ActiveHosts != 2 {
		t.Fatalf("Stats after failed switch = %+v, want HTTP released and only the host slot kept", st)
	}
	if n := hostRefs(s, host); n != 1 {
		t.Fatalf("host refs after failed switch = %d, want 1 (the Slot)", n)
	}
	sl.Release()
	sl.Release()
	if n := hostsLen(s); n != 1 {
		t.Fatalf("host map has %d entries after release, want 1 (the blocker)", n)
	}
	blocker.Release()
	if n := hostsLen(s); n != 0 {
		t.Fatalf("host map has %d entries, want 0", n)
	}
	if st := s.Stats(); st != (Stats{}) {
		t.Fatalf("Stats after release = %+v, want all zero", st)
	}
}

func TestAcquireCancelStormLeavesNoSlot(t *testing.T) {
	t.Parallel()
	s := New(Config{MaxHTTP: 4, MaxBrowser: 2, MaxPerHost: 2, MemAvailable: newFakeMemory(1<<40, true).read})
	const workers = 120
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(1+i%7)*time.Millisecond)
			defer cancel()
			class := ClassHTTP
			if i%3 == 0 {
				class = ClassBrowser
			}
			host := fmt.Sprintf("https://h%d.example:443", i%5)
			sl, err := s.Acquire(ctx, class, host, time.Duration(i%5)*time.Millisecond)
			if err != nil {
				return
			}
			defer sl.Release()
			if i%2 == 0 {
				_ = sl.SwitchClass(ctx, ClassBrowser, time.Duration(i%3)*time.Millisecond)
			}
			runtime.Gosched()
		})
	}
	wg.Wait()

	if st := s.Stats(); st != (Stats{}) {
		t.Fatalf("Stats after storm = %+v, want all zero", st)
	}
	if n := hostsLen(s); n != 0 {
		t.Fatalf("host map has %d entries after storm, want 0", n)
	}
	slots := make([]*Slot, 4)
	for i := range slots {
		sl, err := s.Acquire(context.Background(), ClassHTTP, fmt.Sprintf("https://fresh%d.example:443", i), time.Second)
		if err != nil {
			t.Fatalf("capacity not restored after storm: %v", err)
		}
		slots[i] = sl
	}
	for _, sl := range slots {
		sl.Release()
	}
}

func TestHostKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "https default port", raw: "https://example.com/path?q=1", want: "https://example.com:443"},
		{name: "http default port", raw: "http://example.com", want: "http://example.com:80"},
		{name: "host lowercased", raw: "https://Example.COM", want: "https://example.com:443"},
		{name: "explicit port kept", raw: "http://example.com:8080/", want: "http://example.com:8080"},
		{name: "explicit default port", raw: "https://example.com:443", want: "https://example.com:443"},
		{name: "ipv6 bracketed", raw: "http://[::1]/x", want: "http://[::1]:80"},
		{name: "ipv6 with port", raw: "https://[2001:DB8::1]:8443", want: "https://[2001:db8::1]:8443"},
		{name: "userinfo excluded", raw: "https://user@example.com", want: "https://example.com:443"},
		{name: "trailing dot stripped", raw: "https://Example.com./x", want: "https://example.com:443"},
		{name: "trailing dot with explicit port", raw: "http://example.com.:8080", want: "http://example.com:8080"},
		{name: "trailing dot other scheme", raw: "ftp://Example.com.", want: "ftp://example.com"},
		{name: "only one trailing dot stripped", raw: "https://example.com..", want: "https://example.com.:443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, err := url.Parse(tt.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := HostKey(u); got != tt.want {
				t.Fatalf("HostKey(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}
