//go:build linux

package scheduler

import (
	"bytes"
	"os"
	"strconv"
)

// meminfoPath is the kernel file that reports host memory on Linux.
const meminfoPath = "/proc/meminfo"

// readMemAvailable returns the MemAvailable value from /proc/meminfo in bytes. It reports false when the file
// cannot be read or has no MemAvailable line.
func readMemAvailable() (uint64, bool) {
	data, err := os.ReadFile(meminfoPath)
	if err != nil {
		return 0, false
	}
	return parseMemAvailable(data)
}

// parseMemAvailable extracts the MemAvailable value, given in kB, from /proc/meminfo content and returns it in
// bytes.
func parseMemAvailable(data []byte) (uint64, bool) {
	const key = "MemAvailable:"
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		rest, found := bytes.CutPrefix(line, []byte(key))
		if !found {
			continue
		}
		fields := bytes.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		kb, err := strconv.ParseUint(string(fields[0]), 10, 64)
		if err != nil {
			return 0, false
		}
		return kb << 10, true
	}
	return 0, false
}
