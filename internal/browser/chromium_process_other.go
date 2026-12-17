//go:build !unix && !windows

package browser

import "os/exec"

// isolateBrowserProcess does nothing on this system: the browser keeps the default process setup.
func isolateBrowserProcess(*exec.Cmd) {}

// trackBrowserProcess does nothing on this system.
func trackBrowserProcess(int) {}

// stopProcessGroup does nothing on this system, which has no process groups to signal. The browser and its children
// are then stopped by the context cancellation alone, as before.
func stopProcessGroup(int) error { return nil }

// lockProfileDir is a no-op on systems that rely on process-group cleanup rather than Windows handle locks.
func lockProfileDir(string) func() { return func() {} }

// sweepStaleProfileDirs is a no-op on systems without per-profile owner locks.
func sweepStaleProfileDirs(string) {}
