//go:build !linux && !darwin && !windows

package scheduler

// readMemAvailable reports host memory as unknown on platforms without /proc/meminfo or the macOS vm sysctl counters, so browser admission is
// not gated by memory on those platforms.
func readMemAvailable() (uint64, bool) {
	return 0, false
}
