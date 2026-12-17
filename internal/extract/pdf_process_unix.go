//go:build unix

package extract

import (
	"os/exec"
	"syscall"
)

// setPDFProcessGroup starts cmd in its own process group and makes cancellation kill the whole group, so no
// child process of pdftotext outlives the run.
func setPDFProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// runPDFCommand runs cmd directly on Unix, where Setpgid already isolates the process group.
func runPDFCommand(cmd *exec.Cmd) error {
	return cmd.Run()
}
