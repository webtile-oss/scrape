//go:build !unix

package daemon

import "syscall"

// detachedProcess is the Windows creation flag DETACHED_PROCESS: the new process has no console. The syscall package
// does not define it.
const detachedProcess uint32 = 0x00000008

// detachedAttrs returns the process attributes that keep a spawned daemon running after its parent exits: the daemon
// runs without a console, in a process group of its own.
func detachedAttrs() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP}
}
