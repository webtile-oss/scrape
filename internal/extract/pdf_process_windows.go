//go:build windows

package extract

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// setPDFProcessGroup hides the pdftotext console window on Windows. Job-object attachment runs in runPDFCommand.
func setPDFProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

// runPDFCommand starts cmd, attaches it to a Win32 Job Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so
// cancellation or an unexpected parent exit terminates pdftotext and any helper processes it spawned, and waits
// for cmd to finish.
func runPDFCommand(cmd *exec.Cmd) error {
	var (
		mu       sync.Mutex
		job      windows.Handle
		canceled bool
	)
	cmd.Cancel = func() error {
		mu.Lock()
		canceled = true
		j := job
		mu.Unlock()
		if j != 0 {
			if err := windows.TerminateJobObject(j, 1); err == nil {
				return nil
			}
		}
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if cmd.Process != nil && cmd.Process.Pid > 0 {
		if j, ok := attachPDFJob(uint32(cmd.Process.Pid)); ok { //nolint:gosec // G115: Windows PIDs fit in uint32.
			mu.Lock()
			if canceled {
				mu.Unlock()
				_ = windows.TerminateJobObject(j, 1)
				_ = windows.CloseHandle(j)
			} else {
				job = j
				mu.Unlock()
			}
		}
	}
	waitErr := cmd.Wait()
	mu.Lock()
	j := job
	job = 0
	mu.Unlock()
	if j != 0 {
		_ = windows.TerminateJobObject(j, 1)
		_ = windows.CloseHandle(j)
	}
	return waitErr
}

func attachPDFJob(pid uint32) (windows.Handle, bool) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, false
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), //nolint:gosec // G103: Win32 SetInformationJobObject expects a pointer to JOBOBJECT_EXTENDED_LIMIT_INFORMATION.
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		_ = windows.CloseHandle(job)
		return 0, false
	}
	return job, true
}
