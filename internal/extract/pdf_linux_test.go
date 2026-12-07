//go:build linux

package extract

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func TestExtractPDFToTextAppliesMemoryLimit(t *testing.T) {
	usePDFToTextScript(t, `printf '%s' "$(ulimit -v)"`)
	res := mustExtract(t, Document{URL: mustURL(t, testURL), ContentType: "application/pdf", Body: buildTestPDF(t, "Hello")}, Options{})

	if got := strings.TrimSpace(res.Markdown); got != strconv.Itoa(pdfVirtualMemoryKiB) {
		t.Fatalf("pdftotext saw address-space limit %q, want %d KiB", got, pdfVirtualMemoryKiB)
	}
}

// pdfLowerHardLimitKiB is the hard address-space limit, in KiB, that the outer shell sets. It is below
// pdfVirtualMemoryKiB, so the wrapper's ulimit call fails.
const pdfLowerHardLimitKiB = 1048576

// TestPDFToTextRunsWhenMemoryLimitFails checks that a failing "ulimit -v" in the wrapper does not stop pdftotext.
//
// An outer shell lowers the hard address-space limit to pdfLowerHardLimitKiB, below pdfVirtualMemoryKiB, before it
// runs the wrapper command. The wrapper's raise is then refused, and the stand-in must still run and print its
// output, which shows the limit it saw. Root may raise a hard limit, so the test skips as root.
func TestPDFToTextRunsWhenMemoryLimitFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can raise the hard address-space limit, so the ulimit call cannot fail")
	}
	bin := writePDFToTextStub(t, `printf 'ran %s' "$(ulimit -v)"`)
	wrapper := pdfToTextCommand(t.Context(), bin, "-f", "1", "-l", "1", "-enc", "UTF-8", "-", "-")

	lowerLimitScript := `ulimit -v ` + strconv.Itoa(pdfLowerHardLimitKiB) + ` && exec "$0" "$@"`
	cmd := exec.CommandContext(t.Context(), "/bin/sh", append([]string{"-c", lowerLimitScript}, wrapper.Args...)...) //nolint:gosec // fixed script; the arguments come from pdfToTextCommand.
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("wrapper run failed: %v", err)
	}
	if got, want := string(out), "ran "+strconv.Itoa(pdfLowerHardLimitKiB); got != want {
		t.Fatalf("stdout = %q, want %q: the stand-in must run under the lowered limit", got, want)
	}
}
