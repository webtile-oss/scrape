package scheduler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestBrowserWaitersShareOneSampler parks 200 browser waiters behind low memory and checks that the scheduler reads
// memory at a bounded rate, then that a memory recovery admits them all.
func TestBrowserWaitersShareOneSampler(t *testing.T) {
	t.Parallel()
	const waiters = 200
	mem := newFakeMemory(100<<20, true)
	s := New(Config{MaxBrowser: 16, MemAvailable: mem.read})
	ctx := context.Background()

	errs := make(chan error, waiters)
	for i := range waiters {
		go func() {
			sl, err := s.Acquire(ctx, ClassBrowser, fmt.Sprintf("https://h%d.example:443", i), 10*time.Second)
			if err == nil {
				sl.Release()
			}
			errs <- err
		}()
	}
	waitUntil(t, func() bool { return s.Stats().WaitingBrowser == waiters })

	before := mem.reads.Load()
	start := time.Now()
	time.Sleep(time.Second)
	reads := mem.reads.Load() - before
	elapsed := time.Since(start)
	// The sampler reads at most once per 250 ms. The bound is generous to absorb scheduling jitter.
	if limit := 4*elapsed.Seconds() + 4; float64(reads) > limit {
		t.Fatalf("memory reads = %d in %v with %d waiters, want at most %.0f", reads, elapsed, waiters, limit)
	}
	if reads == 0 {
		t.Fatal("sampler never read memory while browser waiters were queued")
	}

	mem.bytes.Store(2 << 30)
	for range waiters {
		if err := <-errs; err != nil {
			t.Fatalf("waiter after memory recovery: %v", err)
		}
	}
}

func TestSamplerExitsWhenNoBrowserWaiterRemains(t *testing.T) {
	t.Parallel()
	mem := newFakeMemory(100<<20, true)
	s := New(Config{MaxBrowser: 2, MemAvailable: mem.read})
	_, err := s.Acquire(context.Background(), ClassBrowser, "https://a.example:443", 20*time.Millisecond)
	requireCode(t, err, "MEMORY_PRESSURE")

	waitUntil(t, func() bool { return !samplerIsRunning(s) })
	s.mu.Lock()
	reading := s.memory
	s.mu.Unlock()
	if !reading.at.IsZero() {
		t.Fatalf("reading kept after sampler exit: %+v", reading)
	}
}

func TestMemoryReadingObserve(t *testing.T) {
	t.Parallel()
	const floor = uint64(512 << 20)
	t0 := time.Now()
	t1 := t0.Add(time.Second)
	t2 := t0.Add(2 * time.Second)
	low := uint64(100 << 20)
	high := uint64(2 << 30)
	tests := []struct {
		name  string
		start memoryReading
		bytes uint64
		known bool
		at    time.Time
		want  time.Time
	}{
		{name: "first low sample starts a run", bytes: low, known: true, at: t0, want: t0},
		{name: "run keeps its first sample", start: memoryReading{bytes: low, known: true, at: t0, belowSince: t0}, bytes: low, known: true, at: t1, want: t0},
		{name: "recovery clears the run", start: memoryReading{bytes: low, known: true, at: t0, belowSince: t0}, bytes: high, known: true, at: t1},
		{name: "new dip after recovery starts again", start: memoryReading{bytes: high, known: true, at: t0}, bytes: low, known: true, at: t2, want: t2},
		{name: "unknown sample clears the run", start: memoryReading{bytes: low, known: true, at: t0, belowSince: t0}, known: false, at: t1},
		{name: "high sample never starts a run", bytes: high, known: true, at: t0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.start.observe(tt.bytes, tt.known, tt.at, floor)
			if !got.belowSince.Equal(tt.want) {
				t.Fatalf("belowSince = %v, want %v", got.belowSince, tt.want)
			}
			if got.at != tt.at || got.bytes != tt.bytes || got.known != tt.known {
				t.Fatalf("reading = %+v, want the sample recorded", got)
			}
		})
	}
}

// TestAcquireZeroTimeoutMemoryDipDoesNotFail queues a zero-timeout browser wait behind a full pool while host memory
// dips below the floor for less than the cap. The sampler reads every 250 ms; reads 4 and 5 report low memory, so
// the dip covers the waiter's first memory check and ends before the next one. The wait must not fail.
func TestAcquireZeroTimeoutMemoryDipDoesNotFail(t *testing.T) {
	t.Parallel()
	const capInterval = time.Second
	var reads atomic.Int64
	mem := func() (uint64, bool) {
		if n := reads.Add(1); n == 4 || n == 5 {
			return 100 << 20, true
		}
		return 2 << 30, true
	}
	s := New(Config{MaxBrowser: 1, MemAvailable: mem})
	s.memoryWaitCap = capInterval
	ctx := context.Background()

	held, err := s.Acquire(ctx, ClassBrowser, "https://a.example:443", 0)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return !samplerIsRunning(s) })
	reads.Store(0)

	errCh := make(chan error, 1)
	go func() {
		sl, err := s.Acquire(ctx, ClassBrowser, "https://b.example:443", 0)
		if err == nil {
			sl.Release()
		}
		errCh <- err
	}()
	time.Sleep(2 * capInterval)
	select {
	case err := <-errCh:
		t.Fatalf("zero-timeout wait ended during a dip shorter than the cap: %v", err)
	default:
	}
	held.Release()
	if err := <-errCh; err != nil {
		t.Fatalf("waiter after recovery: %v", err)
	}
}

// TestAcquireZeroTimeoutMemoryShortageFailsAfterCap queues a zero-timeout browser wait behind a full pool while host
// memory stays below the floor. The wait must fail with MEMORY_PRESSURE, and not before the cap has elapsed.
func TestAcquireZeroTimeoutMemoryShortageFailsAfterCap(t *testing.T) {
	t.Parallel()
	const capInterval = 600 * time.Millisecond
	mem := newFakeMemory(2<<30, true)
	s := New(Config{MaxBrowser: 1, MemAvailable: mem.read})
	s.memoryWaitCap = capInterval
	ctx := context.Background()

	held, err := s.Acquire(ctx, ClassBrowser, "https://a.example:443", 0)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return !samplerIsRunning(s) })
	mem.bytes.Store(100 << 20)

	start := time.Now()
	_, err = s.Acquire(ctx, ClassBrowser, "https://b.example:443", 0)
	requireCode(t, err, rcerr.CodeMemoryPressure)
	if elapsed := time.Since(start); elapsed < capInterval {
		t.Fatalf("MEMORY_PRESSURE after %v, want at least the %v cap", elapsed, capInterval)
	}
	held.Release()
}

// TestBrowserMemoryRecoveryAdmitsUpToLimit parks more browser waiters than the pool holds behind low memory, then
// recovers memory and checks that the sampler admits exactly MaxBrowser of them while the others keep waiting.
func TestBrowserMemoryRecoveryAdmitsUpToLimit(t *testing.T) {
	t.Parallel()
	const (
		browserSlots = 3
		waiters      = 6
	)
	mem := newFakeMemory(100<<20, true)
	s := New(Config{MaxBrowser: browserSlots, MemAvailable: mem.read})
	ctx := context.Background()

	release := make(chan struct{})
	errs := make(chan error, waiters)
	for i := range waiters {
		go func() {
			sl, err := s.Acquire(ctx, ClassBrowser, fmt.Sprintf("https://h%d.example:443", i), 10*time.Second)
			if err == nil {
				<-release
				sl.Release()
			}
			errs <- err
		}()
	}
	waitUntil(t, func() bool { return s.Stats().WaitingBrowser == waiters })

	mem.bytes.Store(2 << 30)
	waitUntil(t, func() bool { return s.Stats().ActiveBrowser == browserSlots })
	if st := s.Stats(); st.ActiveBrowser != browserSlots || st.WaitingBrowser != waiters-browserSlots {
		t.Fatalf("Stats after recovery = %+v, want %d active and %d waiting", st, browserSlots, waiters-browserSlots)
	}

	close(release)
	for range waiters {
		if err := <-errs; err != nil {
			t.Fatalf("waiter after recovery: %v", err)
		}
	}
}

// TestMemoryReadingMatchesInjectablePieces checks that MemoryReading does not panic and reports ok exactly when the
// host MemAvailable or the cgroup headroom reading is known.
func TestMemoryReadingMatchesInjectablePieces(t *testing.T) {
	t.Parallel()

	_, hostOK := readMemAvailable()
	_, headroomOK := readCgroupHeadroom(procDir, cgroupDir)
	_, ok := MemoryReading()
	if want := hostOK || headroomOK; ok != want {
		t.Fatalf("MemoryReading() ok = %t, want %t (host known %t, cgroup headroom known %t)", ok, want, hostOK, headroomOK)
	}
}
