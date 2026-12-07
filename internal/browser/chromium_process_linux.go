//go:build linux

package browser

import "syscall"

// setParentDeathSignal makes the kernel kill the browser when the process that started it exits.
func setParentDeathSignal(attr *syscall.SysProcAttr) {
	attr.Pdeathsig = syscall.SIGKILL
}
