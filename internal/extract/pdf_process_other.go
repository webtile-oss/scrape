//go:build !unix

package extract

import "os/exec"

// setPDFProcessGroup leaves cmd unchanged on platforms without POSIX process groups. Cancellation kills only the
// started process.
func setPDFProcessGroup(*exec.Cmd) {}
