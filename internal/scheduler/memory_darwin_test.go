//go:build darwin

package scheduler

import "testing"

// TestReadMemAvailableOnDarwin checks that the host reading is known and plausible on macOS: above zero, and below a
// petabyte, which no Mac has.
func TestReadMemAvailableOnDarwin(t *testing.T) {
	got, ok := readMemAvailable()
	if !ok {
		t.Fatal("readMemAvailable() reported unknown memory on macOS, want a reading from the vm sysctl counters")
	}
	if got == 0 || got > 1<<50 {
		t.Fatalf("readMemAvailable() = %d bytes, want a plausible reading", got)
	}
	if bytes, ok := MemoryReading(); !ok || bytes == 0 {
		t.Fatalf("MemoryReading() = (%d, %v), want a known reading", bytes, ok)
	}
}
