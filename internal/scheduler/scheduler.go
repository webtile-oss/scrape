// Package scheduler admits outbound work to the Tier 1 HTTP and Tier 2 browser pools, limits concurrency per
// origin, and bounds the memory held by in-process extraction.
//
// Every wait selects on the caller's context, so a cancelled caller leaves no slot or waiter behind.
package scheduler

import (
	"context"
	"runtime"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Class selects the tier pool a request is admitted to.
type Class int

const (
	// ClassHTTP is the Tier 1 HTTP fetch pool.
	ClassHTTP Class = iota
	// ClassBrowser is the Tier 2 browser tab pool.
	ClassBrowser
)

// classCount is the number of Class values; per-class state is kept in arrays indexed by Class.
const classCount = 2

// numCPU reports the CPU count that the browser tab default is derived from. Tests replace it to pin that default.
var numCPU = runtime.NumCPU

const (
	defaultMaxHTTP            = 32
	defaultMaxPerHost         = 4
	maxBrowserLimit           = 16
	defaultMinFreeRAMBytes    = uint64(512) << 20
	defaultExtractBudgetBytes = int64(256) << 20
	defaultExtractWeight      = int64(64)
	// defaultMaxExtractCap caps the automatic extraction concurrency at min(GOMAXPROCS, 4).
	defaultMaxExtractCap     = 4
	browserDefaultCeiling    = 6
	browserDefaultFloor      = 3
	browserDefaultCPUDivisor = 2
	// zeroTimeoutMemoryCap is how long host memory must stay below the floor before a zero-queue-timeout browser
	// wait fails with MEMORY_PRESSURE.
	zeroTimeoutMemoryCap  = 15 * time.Second
	queueTimeoutMessage   = "timed out waiting for scheduler slot"
	hostTimeoutMessage    = "timed out waiting for per-host slot"
	extractTimeoutMessage = "timed out waiting for extraction budget"
	memoryPressureMessage = "browser admission blocked: available memory below floor"
	unknownClassMessage   = "unknown scheduler class"
	releasedSlotMessage   = "scheduler slot already released"
)

// Config holds the scheduler limits. Zero or negative values select the defaults documented on each field.
type Config struct {
	// MaxHTTP caps concurrent Tier 1 HTTP fetches. Zero or negative selects 32.
	MaxHTTP int
	// MaxBrowser caps concurrent Tier 2 browser tabs. Zero or negative selects
	// min(6, max(3, runtime.NumCPU()/2)); values above 16 are clamped to 16.
	MaxBrowser int
	// MaxPerHost caps concurrent requests per HostKey. Zero or negative selects 4.
	MaxPerHost int
	// MinFreeRAMBytes is the available-memory floor below which browser admission waits. Zero selects 512 MiB.
	MinFreeRAMBytes uint64
	// ExtractBudgetBytes is the total weight the extraction semaphore admits. Zero or negative selects 256 MiB.
	ExtractBudgetBytes int64
	// ExtractWeight multiplies the first 2 MiB of a response body into extraction weight; the whole body size is
	// added on top. Zero or negative selects 64.
	ExtractWeight int64
	// MaxExtract caps the extractions that run at once. Zero or negative selects min(runtime.GOMAXPROCS(0), 4).
	MaxExtract int
	// MemAvailable reports the available-memory reading in bytes and whether it is known. Nil selects the smaller
	// of host MemAvailable (Linux /proc/meminfo) and cgroup v2 headroom, and reports unknown when neither is
	// available. It is called by the memory sampler goroutine without the scheduler lock, at most every 250 ms
	// while browser waiters exist. It must not call back into the Scheduler.
	MemAvailable func() (bytes uint64, ok bool)
}

// withDefaults returns c with every zero or invalid field replaced by its documented default.
func (c Config) withDefaults() Config {
	if c.MaxHTTP <= 0 {
		c.MaxHTTP = defaultMaxHTTP
	}
	switch {
	case c.MaxBrowser <= 0:
		c.MaxBrowser = min(browserDefaultCeiling, max(browserDefaultFloor, numCPU()/browserDefaultCPUDivisor))
	case c.MaxBrowser > maxBrowserLimit:
		c.MaxBrowser = maxBrowserLimit
	}
	if c.MaxPerHost <= 0 {
		c.MaxPerHost = defaultMaxPerHost
	}
	if c.MinFreeRAMBytes == 0 {
		c.MinFreeRAMBytes = defaultMinFreeRAMBytes
	}
	if c.ExtractBudgetBytes <= 0 {
		c.ExtractBudgetBytes = defaultExtractBudgetBytes
	}
	if c.ExtractWeight <= 0 {
		c.ExtractWeight = defaultExtractWeight
	}
	if c.MaxExtract <= 0 {
		c.MaxExtract = min(runtime.GOMAXPROCS(0), defaultMaxExtractCap)
	}
	if c.MemAvailable == nil {
		c.MemAvailable = readMemory
	}
	return c
}

// Limits is the effective concurrency limits of a Scheduler after defaults and clamping. MaxHTTP and MaxBrowser are
// the Tier 1 and Tier 2 class capacities, and MaxPerHost is the per-HostKey cap.
type Limits struct {
	MaxHTTP, MaxBrowser, MaxPerHost int
}

// Stats is a point-in-time view of the scheduler. Waiting counts requests blocked on a class slot, after their
// per-host slot was granted. ActiveHosts counts HostKeys that have a holder or a waiter.
type Stats struct {
	ActiveHTTP     int
	ActiveBrowser  int
	WaitingHTTP    int
	WaitingBrowser int
	ActiveHosts    int
	// ActiveExtract counts the extractions running and ExtractUsed their total weight. WaitingExtract counts the
	// extractions queued for weight or a slot.
	ActiveExtract  int
	ExtractUsed    int64
	WaitingExtract int
}

// hostEntry counts the per-host slots in use, the holders and waiters that keep the entry alive, and the FIFO
// queue of requests waiting for a per-host slot.
type hostEntry struct {
	active int
	refs   int
	queue  waitList
}

// Scheduler admits requests to the HTTP and browser pools, the per-host limiter, and the extraction budget.
//
// Construct a Scheduler with New. Its zero value is not usable.
type Scheduler struct {
	cfg   Config
	limit [classCount]int
	// memoryWaitCap is how long host memory must stay below the floor before a zero-queue-timeout browser wait fails.
	// It is set by New.
	memoryWaitCap time.Duration

	mu sync.Mutex
	// active counts the class slots in use, per Class.
	active [classCount]int
	// classQueue holds the requests that hold a per-host slot and wait for a class slot, per Class.
	classQueue     [classCount]waitList
	hosts          map[string]*hostEntry
	extractUsed    int64
	extractActive  int
	extractQueue   waitList
	memory         memoryReading
	samplerRunning bool
}

// New returns a Scheduler configured by cfg with defaults applied.
func New(cfg Config) *Scheduler {
	cfg = cfg.withDefaults()
	s := &Scheduler{
		cfg:           cfg,
		memoryWaitCap: zeroTimeoutMemoryCap,
		hosts:         make(map[string]*hostEntry),
	}
	s.limit[ClassHTTP] = cfg.MaxHTTP
	s.limit[ClassBrowser] = cfg.MaxBrowser
	return s
}

// Slot is an admitted request's hold on a per-host slot and, while it has one, a class slot.
//
// A Slot belongs to one goroutine: Release and SwitchClass must not run concurrently on the same Slot.
type Slot struct {
	s         *Scheduler
	hostKey   string
	entry     *hostEntry // nil once released
	class     Class
	classHeld bool
}

// Acquire waits for a per-host slot for hostKey and then a slot in the pool for class, and returns the Slot that
// holds both.
//
// queueTimeout bounds the whole wait. Zero waits until a slot is free or ctx is cancelled, except that a
// ClassBrowser wait with zero queueTimeout fails with MEMORY_PRESSURE once host memory has stayed below the floor
// continuously for 15 seconds. Expiry returns QUEUE_TIMEOUT, or MEMORY_PRESSURE when
// the class is ClassBrowser and host memory is below the floor. Cancellation returns ctx.Err() unchanged. On
// error no slot is held. On success the caller must call Slot.Release.
func (s *Scheduler) Acquire(ctx context.Context, class Class, hostKey string, queueTimeout time.Duration) (*Slot, error) {
	if !validClass(class) {
		return nil, rcerr.New(rcerr.CodeInvalidRequest, unknownClassMessage)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout, stop := queueTimer(queueTimeout)
	defer stop()

	entry, err := s.acquireHost(ctx, hostKey, timeout)
	if err != nil {
		return nil, err
	}
	sl := &Slot{s: s, hostKey: hostKey, entry: entry}
	if err := s.acquireClass(ctx, sl, class, timeout); err != nil {
		sl.Release()
		return nil, err
	}
	return sl, nil
}

// Release frees every slot the Slot still holds and admits the next eligible waiters. It is safe to call more
// than once.
func (sl *Slot) Release() {
	if sl.entry == nil {
		return
	}
	s := sl.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if sl.classHeld {
		s.releaseClassLocked(sl.class)
		sl.classHeld = false
	}
	s.releaseHostLocked(sl.hostKey, sl.entry)
	sl.entry = nil
}

// SwitchClass releases the Slot's class slot and waits for a slot in class while keeping the per-host slot.
// queueTimeout and the returned errors are those of Acquire, without the per-host wait.
//
// On failure the Slot remains valid and holds only the per-host slot; the caller must still call Release.
func (sl *Slot) SwitchClass(ctx context.Context, class Class, queueTimeout time.Duration) error {
	if !validClass(class) {
		return rcerr.New(rcerr.CodeInvalidRequest, unknownClassMessage)
	}
	if sl.entry == nil {
		return rcerr.New(rcerr.CodeInvalidRequest, releasedSlotMessage)
	}
	if sl.classHeld {
		sl.s.mu.Lock()
		sl.s.releaseClassLocked(sl.class)
		sl.s.mu.Unlock()
		sl.classHeld = false
	}
	timeout, stop := queueTimer(queueTimeout)
	defer stop()
	return sl.s.acquireClass(ctx, sl, class, timeout)
}

// validClass reports whether class names a pool known to the scheduler.
func validClass(class Class) bool {
	return class == ClassHTTP || class == ClassBrowser
}

// Limits returns the effective limits this Scheduler enforces.
func (s *Scheduler) Limits() Limits {
	return Limits{MaxHTTP: s.limit[ClassHTTP], MaxBrowser: s.limit[ClassBrowser], MaxPerHost: s.cfg.MaxPerHost}
}

// Stats returns the current slot and waiter counts.
func (s *Scheduler) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{
		ActiveHTTP:     s.active[ClassHTTP],
		ActiveBrowser:  s.active[ClassBrowser],
		WaitingHTTP:    s.classQueue[ClassHTTP].size,
		WaitingBrowser: s.classQueue[ClassBrowser].size,
		ActiveHosts:    len(s.hosts),
		ActiveExtract:  s.extractActive,
		ExtractUsed:    s.extractUsed,
		WaitingExtract: s.extractQueue.size,
	}
}

// acquireHost takes a per-host slot for hostKey, waiting in the entry's FIFO queue when none is free. The
// returned entry must be released with releaseHostLocked. On error the reference taken for this caller has
// already been dropped.
func (s *Scheduler) acquireHost(ctx context.Context, hostKey string, timeout <-chan time.Time) (*hostEntry, error) {
	s.mu.Lock()
	e := s.hosts[hostKey]
	if e == nil {
		e = &hostEntry{}
		s.hosts[hostKey] = e
	}
	e.refs++
	if e.queue.size == 0 && e.active < s.cfg.MaxPerHost {
		e.active++
		s.mu.Unlock()
		return e, nil
	}
	w := &waiter{ready: make(chan struct{})}
	e.queue.pushBack(w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		return e, nil
	case <-ctx.Done():
		return nil, s.abandonHost(hostKey, e, w, ctx.Err())
	case <-timeout:
		return nil, s.abandonHost(hostKey, e, w, rcerr.New(rcerr.CodeQueueTimeout, hostTimeoutMessage))
	}
}

// acquireClass takes a class slot for sl, waiting in the class's FIFO queue when none is admitted. It holds no
// class slot while it waits for the per-host slot, which the caller takes first. On success it records the class
// on sl. On error it holds nothing.
func (s *Scheduler) acquireClass(ctx context.Context, sl *Slot, class Class, timeout <-chan time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.classQueue[class].size == 0 && s.classAdmitsLocked(class) {
		s.active[class]++
		s.mu.Unlock()
		sl.class, sl.classHeld = class, true
		return nil
	}
	w := &waiter{ready: make(chan struct{})}
	s.classQueue[class].pushBack(w)
	if class == ClassBrowser {
		s.ensureSamplerLocked()
	}
	s.mu.Unlock()

	var (
		memCheck  *time.Timer
		memCheckC <-chan time.Time
	)
	if class == ClassBrowser && timeout == nil {
		memCheck = time.NewTimer(s.memoryWaitCap)
		defer memCheck.Stop()
		memCheckC = memCheck.C
	}
	for {
		select {
		case <-w.ready:
			sl.class, sl.classHeld = class, true
			return nil
		case <-ctx.Done():
			return s.abandonClass(class, w, ctx.Err())
		case <-timeout:
			return s.abandonClass(class, w, s.classTimeoutError(class))
		case <-memCheckC:
			fail, next := s.zeroTimeoutMemoryCheck(class)
			if fail {
				return s.abandonClass(class, w, rcerr.New(rcerr.CodeMemoryPressure, memoryPressureMessage))
			}
			memCheck.Reset(next)
		}
	}
}

// classAdmitsLocked reports whether class has a free slot and, for ClassBrowser, the cached memory reading admits
// browser tabs. The caller must hold s.mu.
func (s *Scheduler) classAdmitsLocked(class Class) bool {
	if s.active[class] >= s.limit[class] {
		return false
	}
	return class != ClassBrowser || s.memory.admits(s.cfg.MinFreeRAMBytes)
}

// grantClassLocked admits the queued waiters of class in FIFO order while a slot is free and the class admits.
// The caller must hold s.mu.
func (s *Scheduler) grantClassLocked(class Class) {
	for s.classQueue[class].front() != nil && s.classAdmitsLocked(class) {
		s.active[class]++
		s.classQueue[class].popFront().grant()
	}
}

// releaseClassLocked frees one class slot and admits the next eligible waiter. The caller must hold s.mu.
func (s *Scheduler) releaseClassLocked(class Class) {
	s.active[class]--
	s.grantClassLocked(class)
}

// abandonClass removes a class waiter that gave up. If the waiter was granted concurrently, its slot is released
// so the next eligible waiter receives it. It returns cause for the caller.
func (s *Scheduler) abandonClass(class Class, w *waiter, cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.granted {
		s.releaseClassLocked(class)
		return cause
	}
	s.classQueue[class].remove(w)
	s.grantClassLocked(class)
	return cause
}

// classTimeoutError returns the error for a class wait whose queue timeout expired.
func (s *Scheduler) classTimeoutError(class Class) error {
	if s.memoryPressured(class) {
		return rcerr.New(rcerr.CodeMemoryPressure, memoryPressureMessage)
	}
	return rcerr.New(rcerr.CodeQueueTimeout, queueTimeoutMessage)
}

// zeroTimeoutMemoryCheck reports whether a zero-queue-timeout browser wait must fail: host memory has been below the
// floor since the sampler's first sample of that run and has stayed there for the whole memoryWaitCap. Otherwise it
// returns how long the wait may sleep before the next check. It is called only for ClassBrowser waits.
func (s *Scheduler) zeroTimeoutMemoryCheck(class Class) (fail bool, next time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if class != ClassBrowser || s.memory.belowSince.IsZero() {
		return false, s.memoryWaitCap
	}
	belowFor := time.Since(s.memory.belowSince)
	if belowFor >= s.memoryWaitCap {
		return true, 0
	}
	return false, s.memoryWaitCap - belowFor
}

// memoryPressured reports whether class is ClassBrowser and the cached memory reading is below the floor.
func (s *Scheduler) memoryPressured(class Class) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return class == ClassBrowser && s.memory.belowFloor(s.cfg.MinFreeRAMBytes)
}

// grantHostLocked admits the queued waiters of e in FIFO order while e has a free per-host slot. The caller
// must hold s.mu.
func (s *Scheduler) grantHostLocked(e *hostEntry) {
	for e.active < s.cfg.MaxPerHost && e.queue.front() != nil {
		e.active++
		e.queue.popFront().grant()
	}
}

// releaseHostLocked frees one per-host slot held by e, drops the holder's reference, and admits the next
// eligible waiter. The caller must hold s.mu.
func (s *Scheduler) releaseHostLocked(hostKey string, e *hostEntry) {
	e.active--
	s.grantHostLocked(e)
	s.unrefHostLocked(hostKey, e)
}

// abandonHost removes a per-host waiter that gave up. If the waiter was granted concurrently, its slot is
// released so the next eligible waiter receives it. It drops the waiter's reference and returns cause.
func (s *Scheduler) abandonHost(hostKey string, e *hostEntry, w *waiter, cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.granted {
		e.active--
	} else {
		e.queue.remove(w)
	}
	s.grantHostLocked(e)
	s.unrefHostLocked(hostKey, e)
	return cause
}

// unrefHostLocked drops one reference to e and deletes the entry when no holder or waiter remains. The caller
// must hold s.mu.
func (s *Scheduler) unrefHostLocked(hostKey string, e *hostEntry) {
	e.refs--
	if e.refs == 0 {
		delete(s.hosts, hostKey)
	}
}

// queueTimer returns a channel that fires once after d and a stop function. A non-positive d returns a nil
// channel that never fires.
func queueTimer(d time.Duration) (<-chan time.Time, func()) {
	if d <= 0 {
		return nil, func() {}
	}
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}
