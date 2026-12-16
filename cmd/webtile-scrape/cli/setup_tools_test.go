package cli

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSelectSetupTools(t *testing.T) {
	names := func(tools []setupTool) []string {
		out := make([]string, 0, len(tools))
		for _, tool := range tools {
			out = append(out, tool.name)
		}
		return out
	}
	tests := []struct {
		name    string
		list    string
		want    []string
		wantErr bool
	}{
		{name: "empty selects every tool", list: "", want: []string{"claude", "agy", "codex", "grok", "pi", "opencode"}},
		{name: "all selects every tool", list: "all", want: []string{"claude", "agy", "codex", "grok", "pi", "opencode"}},
		{name: "aliases resolve canonically", list: "antigravity,cursor", want: []string{"agy", "grok"}},
		{name: "order follows the table, not the flag", list: "pi, claude", want: []string{"claude", "pi"}},
		{name: "duplicates are one tool", list: "claude,claude", want: []string{"claude"}},
		{name: "unknown name", list: "bogus", wantErr: true},
		{name: "empty entry", list: "claude,", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools, err := selectSetupTools(tt.list)
			if (err != nil) != tt.wantErr {
				t.Fatalf("selectSetupTools(%q) error = %v, want error %v", tt.list, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if got := names(tools); !slices.Equal(got, tt.want) {
				t.Fatalf("selectSetupTools(%q) = %v, want %v", tt.list, got, tt.want)
			}
		})
	}
}

func TestSetupResultDescribeCarriesToolOutput(t *testing.T) {
	err := setupResult{stderr: "  nope\n", stdout: "ignored"}.describe("claude mcp add failed")
	if err == nil || err.Error() != "claude mcp add failed: nope" {
		t.Fatalf("describe() = %v, want the stderr text", err)
	}
	err = setupResult{stdout: "only stdout"}.describe("reason")
	if err == nil || err.Error() != "reason: only stdout" {
		t.Fatalf("describe() with empty stderr = %v", err)
	}
	if err := (setupResult{}).describe("bare"); !errors.Is(err, err) || err.Error() != "bare" {
		t.Fatalf("describe() with no output = %v, want bare reason", err)
	}
}

func TestQuoteCommandWrapsSpaces(t *testing.T) {
	if got := quoteCommand([]string{"C:\\Program Files\\webtile-scrape.exe", "mcp"}); got != `"C:\Program Files\webtile-scrape.exe" mcp` {
		t.Fatalf("quoteCommand() = %q", got)
	}
}

func TestStripANSIAndRelayedCLIOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain text unchanged", in: "Error: config invalid", want: "Error: config invalid"},
		{name: "SGR colors and bold", in: "\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid", want: "Error: Config file is invalid"},
		{name: "24-bit color and colon subparams", in: "\x1b[38;2;255;0;0mred\x1b[0m \x1b[38:2:0:255:0mgreen\x1b[0m", want: "red green"},
		{name: "OSC hyperlink with BEL and ST", in: "\x1b]8;;https://example.com\x07docs\x1b]8;;\x07 and \x1b]0;title\x1b\\body", want: "docs and body"},
		{name: "short ESC charset sequence", in: "\x1b(Bplain\x1bM", want: "plain"},
		{name: "literal brackets without ESC kept", in: "see [91m] and [mcp]", want: "see [91m] and [mcp]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := stripANSI(tt.in); got != tt.want {
				t.Fatalf("stripANSI(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}

	err := setupResult{stderr: "\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid\n"}.describe("opencode exited with status 1")
	if err == nil || err.Error() != "opencode exited with status 1: Error: Config file is invalid" {
		t.Fatalf("describe() = %v, want ANSI stripped", err)
	}
	err = setupResult{stderr: "\x1b[0m   \n", stdout: "\x1b[31mfallback\x1b[0m\n"}.describe("reason")
	if err == nil || err.Error() != "reason: fallback" {
		t.Fatalf("describe() fallback stdout = %v, want ANSI stripped", err)
	}
	if got := firstLines("\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid\n\x1b[33mInvalid input mcp.servers.type\x1b[0m\nextra line\n", 2); got != "Error: Config file is invalid; Invalid input mcp.servers.type" {
		t.Fatalf("firstLines() = %q", got)
	}
}

func TestSetupStripsANSIFromRelayedOpencodeError(t *testing.T) {
	f := newSetupFixture(t, "opencode")
	t.Setenv("FAKE_OPENCODE_REJECT", "\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid\n\x1b[33mInvalid input\x1b[0m")

	code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "opencode")
	if code == 0 {
		t.Fatalf("expected non-zero exit when active opencode rejects config; stdout=%s", stdout)
	}
	if strings.Contains(stdout+stderr, "\x1b") {
		t.Fatalf("relayed output still contains ANSI escape bytes:\nstdout=%q\nstderr=%q", stdout, stderr)
	}
	if !strings.Contains(stderr, "Error: Config file is invalid; Invalid input") {
		t.Fatalf("stderr missing plain error text: %q", stderr)
	}
}
