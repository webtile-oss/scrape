//go:build !linux

package extract

import (
	"context"
	"os/exec"
)

// pdfToTextCommand returns the pdftotext command for bin. Platforms other than Linux run pdftotext directly,
// without the address-space limit, which depends on a POSIX shell and ulimit.
func pdfToTextCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // bin comes from exec.LookPath("pdftotext") and the arguments are fixed or an integer.
	setPDFProcessGroup(cmd)
	return cmd
}
