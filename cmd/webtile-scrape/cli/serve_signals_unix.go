//go:build unix

package cli

import (
	"os"
	"syscall"
)

// serveSignals returns the signals that drain the serve command and stop it. SIGHUP is included, so that a closed
// terminal does not cut in-flight requests.
func serveSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}
