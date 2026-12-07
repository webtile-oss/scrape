//go:build unix && !linux

package browser

import "syscall"

// setParentDeathSignal does nothing: this system has no parent-death signal.
func setParentDeathSignal(*syscall.SysProcAttr) {}
