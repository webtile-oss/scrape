//go:build !linux

package scheduler

// readMemAvailable reports host memory as unknown on platforms without /proc/meminfo, so browser admission is
// not gated by memory on those platforms.
func readMemAvailable() (uint64, bool) {
	return 0, false
}
