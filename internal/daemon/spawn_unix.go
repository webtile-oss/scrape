//go:build unix

package daemon

import "syscall"

// detachedAttrs returns the process attributes that keep a spawned daemon running after its parent exits. The daemon gets
// a new session, so it has no controlling terminal and receives no signal sent to the parent's process group.
func detachedAttrs() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
