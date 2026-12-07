//go:build !unix

package browser

import "os/exec"

// isolateBrowserProcess does nothing on this system: the browser keeps the default process setup.
func isolateBrowserProcess(*exec.Cmd) {}

// stopProcessGroup does nothing on this system, which has no process groups to signal. The browser and its children
// are then stopped by the context cancellation alone, as before.
func stopProcessGroup(int) error { return nil }
