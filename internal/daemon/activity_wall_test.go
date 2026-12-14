package daemon

import (
	"testing"
	"time"
)

// TestIdleCountsWallClockTime checks that idle time also follows the wall clock, which keeps advancing while macOS sleeps
// (the monotonic clock does not), and that an open connection still counts as busy.
func TestIdleCountsWallClockTime(t *testing.T) {
	t.Parallel()
	a := newActivity()
	a.touch()
	a.lastWall.Store(time.Now().Add(-2 * time.Hour).UnixNano())
	if got := a.idleFor(); got < 2*time.Hour {
		t.Fatalf("idleFor = %s, want at least the 2h the wall clock moved", got)
	}
	a.open.Add(1)
	if got := a.idleFor(); got != 0 {
		t.Fatalf("idleFor with an open connection = %s, want 0", got)
	}
}
