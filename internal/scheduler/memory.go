package scheduler

import (
	"time"
)

// memorySampleInterval is the shortest gap between two memory reads by the sampler.
const memorySampleInterval = 250 * time.Millisecond

// memoryReading is the most recent memory sample used by browser admission. The zero value means that no sample
// exists, and browser admission is refused until one does.
type memoryReading struct {
	bytes uint64
	known bool
	at    time.Time
	// belowSince is the time of the first sample in the current run of samples below the floor. It is zero while
	// the reading is not below the floor.
	belowSince time.Time
}

// admits reports whether browser admission may proceed on this reading: a sample exists and it is not below
// floor. Unknown memory admits.
func (r memoryReading) admits(floor uint64) bool {
	return !r.at.IsZero() && !r.belowFloor(floor)
}

// belowFloor reports whether the reading is known and below floor.
func (r memoryReading) belowFloor(floor uint64) bool {
	return r.known && r.bytes < floor
}

// observe returns the reading that follows r when a sample of bytes, known, taken at at, is recorded against floor.
// A sample below floor keeps the time of the run it continues, or starts a run at at. A sample at or above floor, or
// an unknown sample, clears belowSince.
func (r memoryReading) observe(bytes uint64, known bool, at time.Time, floor uint64) memoryReading {
	next := memoryReading{bytes: bytes, known: known, at: at}
	if !next.belowFloor(floor) {
		return next
	}
	next.belowSince = at
	if r.belowFloor(floor) {
		next.belowSince = r.belowSince
	}
	return next
}

// ensureSamplerLocked starts the memory sampler when none is running. The sampler exits when no browser waiter
// remains, so every browser waiter must call this after it is queued. The caller must hold s.mu.
func (s *Scheduler) ensureSamplerLocked() {
	if s.samplerRunning {
		return
	}
	s.samplerRunning = true
	go s.sampleMemory()
}

// sampleMemory is the single memory sampler. It reads memory outside the scheduler lock at most every
// memorySampleInterval while browser waiters exist. It grants browser waiters only when the reading changes from
// not admitting to admitting. When no browser waiter remains it discards the reading and exits.
func (s *Scheduler) sampleMemory() {
	for {
		start := time.Now()
		avail, known := s.cfg.MemAvailable()
		floor := s.cfg.MinFreeRAMBytes

		s.mu.Lock()
		if s.classQueue[ClassBrowser].front() == nil {
			s.samplerRunning = false
			s.memory = memoryReading{}
			s.mu.Unlock()
			return
		}
		wasAdmitting := s.memory.admits(floor)
		s.memory = s.memory.observe(avail, known, start, floor)
		if !wasAdmitting && s.memory.admits(floor) {
			s.grantClassLocked(ClassBrowser)
		}
		s.mu.Unlock()

		time.Sleep(time.Until(start.Add(memorySampleInterval)))
	}
}

// MemoryReading returns the available-memory reading that the scheduler gate uses by default: the smaller known
// value of host MemAvailable and cgroup v2 headroom. It reports false when neither is known. It reads the host
// on every call and does not use the sampler's cache.
func MemoryReading() (bytes uint64, ok bool) {
	return readMemory()
}

// readMemory returns the smaller known value of host MemAvailable and cgroup v2 headroom. It reports false when
// neither is known.
func readMemory() (uint64, bool) {
	host, hostOK := readMemAvailable()
	headroom, headroomOK := readCgroupHeadroom(procDir, cgroupDir)
	return combineMemory(host, hostOK, headroom, headroomOK)
}

// combineMemory returns the smaller of the known host and cgroup values. It reports false when neither is known.
func combineMemory(host uint64, hostOK bool, headroom uint64, headroomOK bool) (uint64, bool) {
	switch {
	case hostOK && headroomOK:
		return min(host, headroom), true
	case hostOK:
		return host, true
	case headroomOK:
		return headroom, true
	}
	return 0, false
}
