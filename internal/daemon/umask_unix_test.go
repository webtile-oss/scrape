//go:build unix

package daemon

import "syscall"

// init fixes the umask of the test process to 022 before any test runs, so that every file-mode assertion in this
// package is meaningful whatever umask the developer's shell has. Child processes that the tests start inherit it.
func init() {
	syscall.Umask(0o022)
}
