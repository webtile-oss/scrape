//go:build !unix

package cli

import (
	"os"
	"slices"
	"syscall"
	"testing"
)

// TestServeSignalsWithoutHangup checks the signal list of the serve command on systems without SIGHUP.
func TestServeSignalsWithoutHangup(t *testing.T) {
	t.Parallel()

	want := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if got := serveSignals(); !slices.Equal(got, want) {
		t.Fatalf("serveSignals() = %v, want %v", got, want)
	}
}
