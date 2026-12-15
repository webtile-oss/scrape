package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/version"
)

func TestExecute(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
		wantUsage  bool
	}{
		{name: "no args prints usage and exits 2", args: nil, wantCode: 2, wantUsage: true},
		{name: "short help flag prints usage and exits 0", args: []string{"-h"}, wantCode: 0, wantUsage: true},
		{name: "long help flag prints usage and exits 0", args: []string{"--help"}, wantCode: 0, wantUsage: true},
		{name: "version prints build info", args: []string{"version"}, wantCode: 0, wantStdout: version.Info() + "\n"},
		{name: "--version prints build info", args: []string{"--version"}, wantCode: 0, wantStdout: version.Info() + "\n"},
		{name: "-v prints build info", args: []string{"-v"}, wantCode: 0, wantStdout: version.Info() + "\n"},
		{name: "daemon without subcommand exits 2", args: []string{"daemon"}, wantCode: 2},
		{name: "daemon unknown subcommand exits 2", args: []string{"daemon", "bogus"}, wantCode: 2},
		{name: "daemon rejects positional arguments", args: []string{"daemon", "status", "extra"}, wantCode: 2, wantStderr: "webtile-scrape: daemon status takes no positional arguments\n"},
		{name: "version rejects extra arguments", args: []string{"version", "extra"}, wantCode: 2, wantStderr: "webtile-scrape: version takes no arguments\n"},
		{name: "scrape without a URL exits 2", args: []string{"scrape"}, wantCode: 2, wantStderr: "webtile-scrape: scrape requires exactly one URL\n"},
		{name: "map without a URL exits 2", args: []string{"map"}, wantCode: 2, wantStderr: "webtile-scrape: map requires exactly one URL\n"},
		{name: "doctor rejects positional arguments", args: []string{"doctor", "extra"}, wantCode: 2, wantStderr: "webtile-scrape: doctor takes no positional arguments\n"},
		{name: "doctor rejects unknown flags", args: []string{"doctor", "--bogus"}, wantCode: 2},
		{name: "map rejects an out-of-range limit", args: []string{"map", "https://example.com", "--limit", "0"}, wantCode: 2},
		{name: "egress direct prints direct route and exits 0", args: []string{"egress", "direct", "--wg-config", "/custom/wg.conf"}, wantCode: 0, wantStdout: "mode: direct\nroute: host network (no tunnel)\nconfig: /custom/wg.conf\n"},
		{name: "egress without subcommand exits 2", args: []string{"egress"}, wantCode: 2},
		{name: "egress unknown subcommand exits 2", args: []string{"egress", "bogus"}, wantCode: 2},
		{name: "setup rejects an unknown harness", args: []string{"setup", "--harness", "bogus"}, wantCode: 2, wantStderr: "webtile-scrape: unknown harness \"bogus\" (expected claude, agy, codex, grok, cursor, pi, opencode, or all)\n"},
		{name: "setup rejects positional arguments", args: []string{"setup", "extra"}, wantCode: 2, wantStderr: "webtile-scrape: setup takes no positional arguments\n"},
		{name: "update rejects unknown flags", args: []string{"update", "--bogus"}, wantCode: 2},
		{name: "update rejects positional arguments", args: []string{"update", "extra"}, wantCode: 2, wantStderr: "webtile-scrape: update takes no positional arguments\n"},
		{name: "unknown command exits 2", args: []string{"bogus"}, wantCode: 2, wantStderr: "webtile-scrape: unknown command bogus\n"},
		{name: "unknown global flag exits 2", args: []string{"--bogus"}, wantCode: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			code := Execute(tt.args, &stdout, &stderr)

			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if tt.wantUsage {
				if !strings.Contains(stdout.String(), "Usage:") {
					t.Fatalf("stdout %q does not contain usage header", stdout.String())
				}
				for _, c := range commands {
					if !strings.Contains(stdout.String(), c.name) {
						t.Fatalf("usage does not list command %q: %q", c.name, stdout.String())
					}
				}
			} else if stdout.String() != tt.wantStdout {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			if tt.wantStderr != "" && stderr.String() != tt.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
			if tt.wantStderr == "" && tt.wantCode == 2 && !tt.wantUsage && stderr.Len() == 0 {
				t.Fatalf("expected diagnostic on stderr for exit code 2")
			}
		})
	}
}

func TestCommandRegistry(t *testing.T) {
	t.Parallel()

	if len(commands) == 0 {
		t.Fatal("commands registry is empty")
	}
	seen := make(map[string]bool, len(commands))
	for _, c := range commands {
		if c.name == "" {
			t.Error("registered command has empty name")
		}
		if seen[c.name] {
			t.Errorf("duplicate command %q in registry", c.name)
		}
		seen[c.name] = true
		if c.group == "" {
			t.Errorf("command %q has empty group", c.name)
		}
		if c.summary == "" {
			t.Errorf("command %q has empty summary", c.name)
		}
		if c.run == nil {
			t.Errorf("command %q has nil run handler", c.name)
		}
	}
}
