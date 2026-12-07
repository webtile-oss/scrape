//go:build !unix

package cli

import (
	"os"
	"syscall"
)

// serveSignals returns the signals that drain the serve command and stop it. Systems without SIGHUP get SIGINT and
// SIGTERM only.
func serveSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}
