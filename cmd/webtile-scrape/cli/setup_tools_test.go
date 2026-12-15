package cli

import (
	"errors"
	"slices"
	"testing"
)

func TestJSONServers(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []string
		wantErr bool
	}{
		{name: "array of named objects", input: `[{"name":"webtile-scrape"},{"name":"other"}]`, want: []string{"webtile-scrape", "other"}},
		{name: "servers array", input: `{"servers":[{"name":"webtile-scrape"}],"errors":[]}`, want: []string{"webtile-scrape"}},
		{name: "servers keyed by name", input: `{"servers":{"webtile-scrape":{}}}`, want: []string{"webtile-scrape"}},
		{name: "empty array", input: `[]`, want: []string{}},
		{name: "object without servers", input: `{"other":1}`, wantErr: true},
		{name: "not JSON", input: `not json`, wantErr: true},
		{name: "entry that is not an object", input: `[1]`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			servers, err := jsonServers([]byte(tt.input))
			if (err != nil) != tt.wantErr {
				t.Fatalf("jsonServers(%q) error = %v, want error %v", tt.input, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			got := make([]string, 0, len(servers))
			for _, s := range servers {
				got = append(got, s.name)
			}
			slices.Sort(got)
			want := slices.Clone(tt.want)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("jsonServers(%q) names = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestClaudePresent(t *testing.T) {
	tests := []struct {
		name    string
		res     setupResult
		want    setupPresence
		wantErr bool
	}{
		{name: "user scope is registered", res: setupResult{stdout: "webtile-scrape:\n  Scope: User config (available in all your projects)\n"}, want: setupPresence{registered: true}},
		{name: "local scope is another scope", res: setupResult{stdout: "webtile-scrape:\n  Scope: Local config (private to you in this project)\n"}, want: setupPresence{otherScope: "local"}},
		{name: "project scope is another scope", res: setupResult{stdout: "webtile-scrape:\n  Scope: Project config (shared via .mcp.json)\n"}, want: setupPresence{otherScope: "project"}},
		{name: "not found", res: setupResult{stderr: "No MCP server named \"webtile\".", exitCode: 1}},
		{name: "exit 0 without a scope line is unreadable", res: setupResult{stdout: "webtile-scrape: connected\n"}, wantErr: true},
		{name: "other failure is unreadable", res: setupResult{stderr: "boom", exitCode: 2}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := claudePresent(tt.res)
			if (err != nil) != tt.wantErr {
				t.Fatalf("claudePresent() error = %v, want error %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("claudePresent() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPiPresent(t *testing.T) {
	tests := []struct {
		name    string
		stdout  string
		want    setupPresence
		wantErr bool
	}{
		{name: "global entry is registered", stdout: `{"servers":[{"name":"webtile-scrape","scope":"global"}],"errors":[]}`, want: setupPresence{registered: true}},
		{name: "project entry is another scope", stdout: `{"servers":[{"name":"webtile-scrape","scope":"project"}],"errors":[]}`, want: setupPresence{otherScope: "project"}},
		{name: "global and project entries are registered", stdout: `{"servers":[{"name":"webtile-scrape","scope":"project"},{"name":"webtile-scrape","scope":"global"}]}`, want: setupPresence{registered: true, otherScope: "project"}},
		{name: "other servers do not count", stdout: `{"servers":[{"name":"linear","scope":"global"}]}`},
		{name: "entry without scope is unreadable", stdout: `{"servers":[{"name":"webtile-scrape"}]}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := piPresent(setupResult{stdout: tt.stdout})
			if (err != nil) != tt.wantErr {
				t.Fatalf("piPresent() error = %v, want error %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("piPresent() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestTextServerListed(t *testing.T) {
	tests := []struct {
		name    string
		res     setupResult
		want    bool
		wantErr bool
	}{
		{name: "status mark before the name", res: setupResult{stdout: "✓ webtile-scrape  connected\n"}, want: true},
		{name: "colon after the name", res: setupResult{stdout: "webtile-scrape: /bin/webtile-scrape mcp - connected\n"}, want: true},
		{name: "a longer name is not a match", res: setupResult{stdout: "  webtile-old connected\n"}},
		{name: "no servers", res: setupResult{stdout: "No MCP servers configured.\n"}},
		{name: "failed list is an error", res: setupResult{stderr: "boom", exitCode: 1}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := textServerListed(tt.res)
			if (err != nil) != tt.wantErr {
				t.Fatalf("textServerListed() error = %v, want error %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("textServerListed() = %v, want %v", got, tt.want)
			}
		})
	}
}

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
