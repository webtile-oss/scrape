//go:build windows

package scheduler

import "testing"

func TestReadMemAvailableWindows(t *testing.T) {
	avail, ok := readMemAvailable()
	if !ok {
		t.Fatal("readMemAvailable() reported ok=false on Windows")
	}
	if avail == 0 {
		t.Fatal("readMemAvailable() returned 0 bytes on Windows")
	}
}
