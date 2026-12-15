//go:build darwin

package scheduler

import "golang.org/x/sys/unix"

// readMemAvailable returns the memory that macOS can hand out without swapping, read from the vm.* sysctl counters. It
// reports false when a counter cannot be read, so browser admission then falls back to the unknown-memory behaviour.
func readMemAvailable() (uint64, bool) {
	free, ok := sysctlCount("vm.page_free_count")
	if !ok {
		return 0, false
	}
	purgeable, ok := sysctlCount("vm.page_purgeable_count")
	if !ok {
		return 0, false
	}
	external, ok := sysctlCount("vm.page_pageable_external_count")
	if !ok {
		return 0, false
	}
	return vmPages{
		pageSize:  uint64(unix.Getpagesize()), //nolint:gosec // G115: the page size is a small positive number.
		free:      free,
		purgeable: purgeable,
		external:  external,
	}.availableBytes()
}

// sysctlCount reads one page counter, whatever its width.
func sysctlCount(name string) (uint64, bool) {
	raw, err := unix.SysctlRaw(name)
	if err != nil {
		return 0, false
	}
	return decodeSysctlCount(raw)
}
