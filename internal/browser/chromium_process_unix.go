//go:build unix

package browser

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

const (
	// processGroupWait bounds the wait for a killed process group to disappear.
	processGroupWait = 3 * time.Second
	// processGroupPoll is how often that wait checks the group.
	processGroupPoll = 20 * time.Millisecond
)

// isolateBrowserProcess starts the browser in its own process group, so that stopProcessGroup reaches the browser and
// every process it forks. ModifyCmdFunc replaces chromedp's default setup, so the parent-death signal that the default
// sets is kept here through setParentDeathSignal.
func isolateBrowserProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	setParentDeathSignal(cmd.SysProcAttr)
}

// stopProcessGroup kills every process of the group pgid with SIGKILL, then waits until the group has no process left,
// for at most processGroupWait. The browser leads its group, so pgid is the process ID of the browser. A pgid of zero
// or one names no browser group and is ignored: signalling it would reach the pool's own process or every process of
// the user.
func stopProcessGroup(pgid int) error {
	if pgid <= 1 {
		return nil
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill browser process group %d: %w", pgid, err)
	}
	deadline := time.Now().Add(processGroupWait)
	for {
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("browser process group %d still has processes after %s", pgid, processGroupWait)
		}
		time.Sleep(processGroupPoll)
	}
}

// trackBrowserProcess is a no-op on Unix, where isolateBrowserProcess already places the browser in its own process group.
func trackBrowserProcess(int) {}

// lockProfileDir is a no-op on Unix, where SIGKILL of the process group releases profile directories cleanly.
func lockProfileDir(string) func() { return func() {} }

// sweepStaleProfileDirs is a no-op on Unix.
func sweepStaleProfileDirs(string) {}
