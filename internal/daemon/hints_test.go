package daemon

import (
	"strings"
	"testing"
)

func TestHintsNameSystemdOnlyOnLinux(t *testing.T) {
	t.Parallel()
	tests := []struct {
		goos        string
		wantSystemd bool
	}{
		{goos: "linux", wantSystemd: true},
		{goos: "darwin"},
		{goos: "windows"},
		{goos: "freebsd"},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			t.Parallel()
			for name, hint := range map[string]string{"StopHint": StopHint(tt.goos), "restartHint": restartHint(tt.goos)} {
				if got := strings.Contains(hint, "systemctl"); got != tt.wantSystemd {
					t.Errorf("%s(%q) = %q, mentions systemctl = %v, want %v", name, tt.goos, hint, got, tt.wantSystemd)
				}
				if hint == "" {
					t.Errorf("%s(%q) is empty", name, tt.goos)
				}
			}
		})
	}
	if got := StopHint("darwin"); !strings.Contains(got, "webtile-scrape daemon stop") {
		t.Errorf("StopHint(darwin) = %q, want the daemon stop command", got)
	}
}

func TestDecisionWarningHasNoSystemctlOffLinux(t *testing.T) {
	t.Parallel()
	d := Decision{Action: ActionKeepExplicit, DaemonVersion: "0.1.0", BinaryVersion: "0.1.1"}
	got := d.Warning()
	if !strings.Contains(got, "restart it (") || !strings.Contains(got, "daemon stop") {
		t.Fatalf("Warning() = %q, want a restart hint and the stop command", got)
	}
}
