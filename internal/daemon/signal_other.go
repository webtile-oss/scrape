//go:build !unix

package daemon

import "os"

// terminateProcess stops pid. Windows has no SIGTERM; StopDaemon only reaches it when a peer process id is
// known, which never happens without Unix sockets.
func terminateProcess(pid int) error {
	return killProcess(pid)
}

// killProcess stops pid at once.
func killProcess(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// processAlive is not used without Unix sockets; it reports false so waits fall back to probing.
func processAlive(int) bool {
	return false
}
