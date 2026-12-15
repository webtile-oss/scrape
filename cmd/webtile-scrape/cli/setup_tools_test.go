package cli

import (
	"errors"
	"slices"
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
