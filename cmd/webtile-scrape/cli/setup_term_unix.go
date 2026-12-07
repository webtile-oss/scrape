//go:build unix

package cli

import (
	"io"
	"os"
)

// effectiveUID returns the effective user ID of the process.
func effectiveUID() int {
	return os.Geteuid()
}

// openControllingTerminal opens /dev/tty, so that setup reads its answer even when the install script was piped into sh.
func openControllingTerminal() (io.ReadCloser, error) {
	return os.Open("/dev/tty")
}
