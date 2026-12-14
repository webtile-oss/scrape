//go:build !linux && !darwin

package daemon

import "errors"

// socketPeer is not available on this platform; StopDaemon relies on the shutdown request alone.
func socketPeer(string) (pid, uid int, err error) {
	return 0, 0, errors.New("daemon: socket peer credentials are not supported on this platform")
}

// processArgs is not available on this platform, so daemons that do not report autoStarted are treated as started explicitly.
func processArgs(int) ([]string, error) {
	return nil, errors.New("daemon: process arguments are not readable on this platform")
}
