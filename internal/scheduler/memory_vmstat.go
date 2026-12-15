package scheduler

import "encoding/binary"

// vmPages is the page counters that macOS publishes through sysctl, in pages of vmPages.pageSize bytes. They are the
// counters of vm_statistics64 that need no Mach call, so reading them takes no cgo.
type vmPages struct {
	pageSize uint64
	// free is vm.page_free_count. It already includes the speculative pages.
	free uint64
	// purgeable is vm.page_purgeable_count: memory that apps marked as discardable.
	purgeable uint64
	// external is vm.page_pageable_external_count: file-backed pages, which the kernel drops without swapping.
	external uint64
}

// availableBytes returns the memory that a process can allocate without pushing the machine into swap: free pages plus
// the purgeable and file-backed pages that the kernel reclaims first. It is the counterpart of MemAvailable on Linux.
// It reports false when the page size is unknown, or when the sum or its product with the page size overflows.
func (v vmPages) availableBytes() (uint64, bool) {
	if v.pageSize == 0 {
		return 0, false
	}
	const maxPages = ^uint64(0) / 2
	if v.free > maxPages || v.purgeable > maxPages || v.external > maxPages {
		return 0, false
	}
	pages := v.free + v.purgeable + v.external
	if pages > ^uint64(0)/v.pageSize {
		return 0, false
	}
	return pages * v.pageSize, true
}

// decodeSysctlCount reads a page counter that sysctl returned as raw bytes. The counters are not all the same width: on
// macOS vm.page_free_count is 4 bytes and vm.page_purgeable_count is 8, both in the byte order of the host. A value of
// any other size is rejected rather than guessed.
func decodeSysctlCount(raw []byte) (uint64, bool) {
	switch len(raw) {
	case 4:
		return uint64(binary.NativeEndian.Uint32(raw)), true
	case 8:
		return binary.NativeEndian.Uint64(raw), true
	default:
		return 0, false
	}
}
