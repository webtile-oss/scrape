//go:build unix

package daemon

import (
	"errors"
	"syscall"
)

// terminateProcess asks pid to shut down gracefully.
func terminateProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}

// killProcess stops pid at once.
func killProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

// processAlive reports whether pid still exists. EPERM means it exists under another user.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
