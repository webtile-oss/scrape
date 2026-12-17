//go:build !unix && !windows

package extract

import "os/exec"

// setPDFProcessGroup leaves cmd unchanged on platforms without POSIX process groups or Win32 Job Objects.
func setPDFProcessGroup(*exec.Cmd) {}

// runPDFCommand executes cmd directly on platforms without Win32 Job Object attachment.
func runPDFCommand(cmd *exec.Cmd) error {
	return cmd.Run()
}
