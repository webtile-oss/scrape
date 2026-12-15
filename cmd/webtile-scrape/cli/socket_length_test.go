package cli

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/daemon"
)

// TestSocketPathOverTheLimitIsRefusedBeforeAnyDaemonStarts checks that an explicit Unix socket path that the kernel would
// reject is a usage error that names the limit, for every command that takes --socket, and that none of them spawns a daemon.
func TestSocketPathOverTheLimitIsRefusedBeforeAnyDaemonStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves TCP only")
	}
	long := "/" + strings.Repeat("s", daemon.MaxSocketPath(runtime.GOOS))
	spawned := false
	previous := mcpSpawn
	mcpSpawn = func(context.Context, string, []string, []string, string) error { spawned = true; return nil }
	t.Cleanup(func() { mcpSpawn = previous })

	tests := []struct {
		name string
		run  func(stdout, stderr *bytes.Buffer) int
	}{
		{"mcp flag", func(stdout, stderr *bytes.Buffer) int {
			return executeMCP(t.Context(), []string{"--socket", long}, mcpGetenv(nil), strings.NewReader(""), stdout, stderr)
		}},
		{"mcp environment variable", func(stdout, stderr *bytes.Buffer) int {
			return executeMCP(t.Context(), nil, mcpGetenv(map[string]string{mcpEnvSocket: long}), strings.NewReader(""), stdout, stderr)
		}},
		{"daemon status", func(stdout, stderr *bytes.Buffer) int {
			return runDaemon([]string{"status", "--socket", long}, stdout, stderr)
		}},
		{"daemon stop", func(stdout, stderr *bytes.Buffer) int {
			return runDaemon([]string{"stop", "--socket", long}, stdout, stderr)
		}},
		{"serve", func(stdout, stderr *bytes.Buffer) int {
			return executeServe(t.Context(), []string{"--listen", "off", "--socket", long}, func(string) string { return "" }, stderr)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := tt.run(&stdout, &stderr)
			if code != exitUsage {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitUsage, stderr.String())
			}
			if !strings.Contains(stderr.String(), "longer than the") || !strings.Contains(stderr.String(), "socket") {
				t.Fatalf("stderr = %q, want the socket path limit named", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
		})
	}
	if spawned {
		t.Fatal("a daemon was started for a socket path that cannot bind")
	}
}
