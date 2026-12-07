package scheduler

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// procDir and cgroupDir are the roots of the kernel files that describe the process's cgroup v2 membership and
// limits.
const (
	procDir   = "/proc"
	cgroupDir = "/sys/fs/cgroup"
)

// inactiveFileKey is the memory.stat key of the page cache that the kernel can reclaim without swapping.
const inactiveFileKey = "inactive_file"

// readCgroupHeadroom returns the smallest working-set headroom over the cgroup v2 levels that the process belongs
// to. The membership is read from procRoot/self/cgroup and the limits from sysRoot plus that path. Every level from
// the process's own cgroup up to sysRoot whose memory.max is finite contributes its headroom; a level with "max" or
// without a readable memory.max imposes no limit. It reports false when there is no cgroup v2 entry, the entry
// holds a ".." segment, a finite level's memory.current is unreadable, or no level has a finite memory.max.
func readCgroupHeadroom(procRoot, sysRoot string) (uint64, bool) {
	raw, err := os.ReadFile(filepath.Join(procRoot, "self", "cgroup")) //nolint:gosec // G304: fixed kernel file under the cgroup root.
	if err != nil {
		return 0, false
	}
	rel, ok := cgroupV2Path(string(raw))
	if !ok || slices.Contains(strings.Split(rel, "/"), "..") {
		return 0, false
	}
	levels := []string{sysRoot}
	dir := sysRoot
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" {
			continue
		}
		dir = filepath.Join(dir, seg)
		levels = append(levels, dir)
	}

	var (
		minHeadroom uint64
		finite      bool
	)
	for _, level := range levels {
		headroom, hasLimit, levelOK := cgroupLevelHeadroom(level)
		if !levelOK {
			return 0, false
		}
		if hasLimit && (!finite || headroom < minHeadroom) {
			minHeadroom, finite = headroom, true
		}
	}
	return minHeadroom, finite
}

// cgroupLevelHeadroom returns memory.max - (memory.current - inactive_file) of the cgroup directory dir, clamped at
// zero, with inactive_file read from dir's memory.stat. hasLimit is false when memory.max is "max" or unreadable, in
// which case the level imposes no limit. levelOK is false when memory.max is finite but memory.current is unreadable.
func cgroupLevelHeadroom(dir string) (headroom uint64, hasLimit, levelOK bool) {
	limit, hasLimit := readCgroupValue(filepath.Join(dir, "memory.max"))
	if !hasLimit {
		return 0, false, true
	}
	current, ok := readCgroupValue(filepath.Join(dir, "memory.current"))
	if !ok {
		return 0, true, false
	}
	var working uint64
	if inactive := readInactiveFile(dir); current > inactive {
		working = current - inactive
	}
	if working >= limit {
		return 0, true, true
	}
	return limit - working, true, true
}

// readInactiveFile returns the inactive_file byte count in dir/memory.stat. It returns 0 when the file is unreadable,
// has no inactive_file line, or holds a value that is not an unsigned integer.
func readInactiveFile(dir string) uint64 {
	data, err := os.ReadFile(filepath.Join(dir, "memory.stat")) //nolint:gosec // G304: fixed kernel file under the cgroup root.
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != inactiveFileKey {
			continue
		}
		n, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return n
	}
	return 0
}

// cgroupV2Path returns the path of the unified-hierarchy entry in /proc/self/cgroup content, the line that starts
// with "0::". It reports false when there is none.
func cgroupV2Path(content string) (string, bool) {
	for line := range strings.SplitSeq(content, "\n") {
		if rest, found := strings.CutPrefix(line, "0::"); found {
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}

// readCgroupValue parses a cgroup v2 byte-count file. It reports false when the file cannot be read, holds
// "max", or does not hold an unsigned integer.
func readCgroupValue(path string) (uint64, bool) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: fixed kernel file under the cgroup root.
	if err != nil {
		return 0, false
	}
	value := strings.TrimSpace(string(data))
	if value == "max" {
		return 0, false
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
