//go:build linux

package extract

import (
	"context"
	"os/exec"
	"strconv"
)

// pdfVirtualMemoryKiB is the address-space limit, in KiB, applied to the pdftotext process.
const pdfVirtualMemoryKiB = 2097152

// pdfToTextCommand returns the pdftotext command for bin. The process runs in its own process group, and
// cancellation kills the whole group, so no child process outlives the run.
//
// The shell applies the address-space limit and then replaces itself with bin, so the limit applies to
// pdftotext alone. A failed ulimit is not fatal: pdftotext still runs without the limit.
func pdfToTextCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	shellArgs := append([]string{"-c", `ulimit -v ` + strconv.Itoa(pdfVirtualMemoryKiB) + ` 2>/dev/null; exec "$0" "$@"`, bin}, args...)
	cmd := exec.CommandContext(ctx, "/bin/sh", shellArgs...) //nolint:gosec // bin comes from exec.LookPath("pdftotext") and the arguments are fixed or an integer.
	setPDFProcessGroup(cmd)
	return cmd
}
