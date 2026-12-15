//go:build darwin

package scheduler

import "golang.org/x/sys/unix"

// readMemAvailable returns the memory that macOS can hand out without swapping, read from the vm.* sysctl counters. It
// reports false when a counter cannot be read, so browser admission then falls back to the unknown-memory behaviour.
func readMemAvailable() (uint64, bool) {
	free, err := unix.SysctlUint32("vm.page_free_count")
	if err != nil {
		return 0, false
	}
	purgeable, err := unix.SysctlUint32("vm.page_purgeable_count")
	if err != nil {
		return 0, false
	}
	external, err := unix.SysctlUint32("vm.page_pageable_external_count")
	if err != nil {
		return 0, false
	}
	return vmPages{
		pageSize:  uint64(unix.Getpagesize()),
		free:      uint64(free),
		purgeable: uint64(purgeable),
		external:  uint64(external),
	}.availableBytes()
}
