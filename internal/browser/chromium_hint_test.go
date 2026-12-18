package browser

import (
	"errors"
	"testing"
)

// TestStartFailureMessage checks that the hint of a failed launch follows the launch error: the sandbox hint when Chromium
// refuses its sandbox, and otherwise the installed binary and the doctor command.
func TestStartFailureMessage(t *testing.T) {
	t.Parallel()

	// rootRefusal is the line that Chromium prints when it refuses to run as root without --no-sandbox.
	rootRefusal := "[117:117] Running as root without --no-sandbox is not supported."

	const sandboxHint = "Chromium's sandbox cannot start here (root user or container); when the host is already isolated, " +
		"--browser-no-sandbox or WEBTILE_SCRAPE_BROWSER_NO_SANDBOX=1 starts it"
	tests := []struct {
		name  string
		cause error
		want  string
	}{
		{
			name:  "root without no-sandbox",
			cause: errors.New("chrome failed to start:\n" + rootRefusal),
			want:  sandboxHint,
		},
		{
			name:  "unprivileged container without a namespace",
			cause: errors.New("chrome failed to start:\nFailed to move to new namespace: Operation not permitted"),
			want:  sandboxHint,
		},
		{
			name:  "other start failure names the binary",
			cause: errors.New("chrome failed to start: exec format error"),
			want:  "/usr/bin/chromium is installed but failed to start; run webtile-scrape doctor",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := startFailureMessage("/usr/bin/chromium", tt.cause); got != tt.want {
				t.Fatalf("startFailureMessage() = %q, want %q", got, tt.want)
			}
		})
	}
}
