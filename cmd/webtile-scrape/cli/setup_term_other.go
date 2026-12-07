//go:build !unix

package cli

import (
	"io"
	"os"
)

// effectiveUID returns -1, because this platform has no effective user ID to refuse on.
func effectiveUID() int {
	return -1
}

// openControllingTerminal opens the console input, so that setup reads its answer even when the install script was
// piped into a shell.
func openControllingTerminal() (io.ReadCloser, error) {
	return os.Open("CONIN$")
}
