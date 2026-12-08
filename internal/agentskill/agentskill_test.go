package agentskill_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/agentskill"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// skillSource reads the SKILL.md that the package embeds, as it is checked in.
func skillSource(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(agentskill.Name, agentskill.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(agentskill.Render(agentskill.Name)); got != string(data) {
		t.Fatal("Render with the bare command does not return the checked-in SKILL.md unchanged")
	}
	return string(data)
}

// frontmatter splits the skill into its frontmatter fields and its body. It fails unless the file opens with a
// frontmatter block, as the Agent Skills format requires.
func frontmatter(t *testing.T, src string) (fields map[string]string, body string) {
	t.Helper()
	if strings.Contains(src, "\r") {
		t.Fatal("SKILL.md has a carriage return; agents expect LF line ends")
	}
	rest, ok := strings.CutPrefix(src, "---\n")
	if !ok {
		t.Fatal("SKILL.md does not start with a frontmatter line ---")
	}
	block, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		t.Fatal("SKILL.md frontmatter has no closing ---")
	}
	fields = make(map[string]string)
	for line := range strings.SplitSeq(block, "\n") {
		key, value, ok := strings.Cut(line, ": ")
		if !ok {
			t.Fatalf("frontmatter line %q is not a key: value pair", line)
		}
		fields[key] = value
	}
	return fields, body
}

// TestSkillFrontmatter checks the fields that every agent reads before it loads the skill: a name that matches the folder
// and the Agent Skills rules, and a description within the 1024-character limit that YAML reads as one plain string.
func TestSkillFrontmatter(t *testing.T) {
	fields, body := frontmatter(t, skillSource(t))
	if len(fields) != 2 {
		t.Fatalf("frontmatter fields = %v, want only name and description", fields)
	}
	name := fields["name"]
	if name != agentskill.Name || name != filepath.Base(agentskill.Name) {
		t.Fatalf("name = %q, want %q, the folder name", name, agentskill.Name)
	}
	if !regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`).MatchString(name) || len(name) > 64 {
		t.Fatalf("name %q breaks the Agent Skills name rules", name)
	}
	desc := fields["description"]
	if n := len([]rune(desc)); n == 0 || n > 1024 {
		t.Fatalf("description has %d characters, want 1 to 1024", n)
	}
	// A plain YAML scalar ends at ": " or " #" and cannot start with an indicator character.
	if strings.Contains(desc, ": ") || strings.Contains(desc, " #") || strings.ContainsAny(desc[:1], "-?:,[]{}#&*!|>'\"%@`") {
		t.Fatalf("description is not a safe plain YAML string: %q", desc)
	}
	for _, word := range []string{"scrape", "fetch", "read", "URL", "map", "scrape_batch", "webtile-scrape scrape <url>"} {
		if !strings.Contains(desc, word) {
			t.Errorf("description does not name %q, which agents match a task against", word)
		}
	}
	marker, _, _ := strings.Cut(body, "\n")
	if !strings.HasPrefix(marker, "<!-- webtile-scrape:managed v1,") || !strings.HasSuffix(marker, "-->") {
		t.Fatalf("the line after the frontmatter is %q, want the managed marker", marker)
	}
}

func TestManaged(t *testing.T) {
	src := skillSource(t)
	if !agentskill.Managed([]byte(src)) {
		t.Fatal("Managed(SKILL.md) = false")
	}
	tests := []struct {
		name string
		data string
		want bool
	}{
		{name: "empty", data: "", want: false},
		{name: "user skill", data: "---\nname: webtile-scrape\ndescription: mine\n---\n\n# Mine\n", want: false},
		{name: "marker indented", data: "---\nname: x\n---\n  <!-- webtile-scrape:managed v2 -->\n", want: true},
		{name: "other tool's marker", data: "---\nname: x\n---\n<!-- joxo:managed v1 -->\n", want: false},
		{name: "marker past the window", data: strings.Repeat("x\n", 2100) + "<!-- webtile-scrape:managed v1 -->\n", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := agentskill.Managed([]byte(tt.data)); got != tt.want {
				t.Fatalf("Managed = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRenderNamesACommandOutsidePath(t *testing.T) {
	src := skillSource(t)
	tests := []struct {
		command string
		note    string
	}{
		{command: "/opt/webtile/webtile-scrape", note: "On this machine, run it as `/opt/webtile/webtile-scrape`:"},
		{command: `C:\Program Files\webtile-scrape\webtile-scrape.exe`, note: "run it as `C:\\Program Files\\webtile-scrape\\webtile-scrape.exe`:"},
		{command: "/opt/a`b/webtile-scrape", note: "run it as \"/opt/a`b/webtile-scrape\":"},
	}
	for _, tt := range tests {
		got := string(agentskill.Render(tt.command))
		if !strings.Contains(got, "# Webtile Scrape\n\nOn this machine, ") || !strings.Contains(got, tt.note) {
			t.Fatalf("Render(%q) does not put the note after the title:\n%s", tt.command, got[:min(len(got), 1200)])
		}
		if strings.Replace(got, got[strings.Index(got, "On this machine, "):strings.Index(got, "Webtile Scrape turns")], "", 1) != src {
			t.Fatalf("Render(%q) changed more than the note", tt.command)
		}
		if !agentskill.Managed([]byte(got)) {
			t.Fatalf("Render(%q) lost the managed marker", tt.command)
		}
	}
}

// knownCodes lists every rcerr code. The skill may only name these.
var knownCodes = []rcerr.Code{
	rcerr.CodeInvalidURL, rcerr.CodeUnsupportedFormat, rcerr.CodeUnauthorized, rcerr.CodeSSRFBlocked,
	rcerr.CodeBodyTooLarge, rcerr.CodeQueueTimeout, rcerr.CodeMemoryPressure, rcerr.CodeChallengeBlocked,
	rcerr.CodeRateLimited, rcerr.CodeBrowserUnavailable, rcerr.CodeEgressUnavailable, rcerr.CodeUpstreamTimeout, rcerr.CodeFetchFailed,
	rcerr.CodeInvalidRequest, rcerr.CodeExtractFailed, rcerr.CodeInternal,
}

func TestSkillNamesOnlyRealErrorCodes(t *testing.T) {
	src := skillSource(t)
	found := regexp.MustCompile("`([A-Z]+(?:_[A-Z]+)+)`").FindAllStringSubmatch(src, -1)
	if len(found) < 5 {
		t.Fatalf("the skill names %d error codes, want the common ones", len(found))
	}
	for _, m := range found {
		if !slices.Contains(knownCodes, rcerr.Code(m[1])) {
			t.Errorf("the skill names %s, which is not an rcerr code", m[1])
		}
	}
}

func TestSkillNamesOnlyRealMetadataFields(t *testing.T) {
	src := skillSource(t)
	fields := map[string]bool{}
	typ := reflect.TypeFor[pipeline.Metadata]()
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		fields[name] = true
	}
	found := regexp.MustCompile(`metadata\.([A-Za-z]+)`).FindAllStringSubmatch(src, -1)
	if len(found) == 0 {
		t.Fatal("the skill names no metadata field")
	}
	for _, m := range found {
		if !fields[m[1]] {
			t.Errorf("the skill names metadata.%s, which pipeline.Metadata does not have", m[1])
		}
	}
}

// resultKeys are keys of tool results, not of tool arguments, that the skill names.
var resultKeys = []string{"success", "code", "error", "errorCode", "fullOutputPath"}

// TestSkillMatchesTheMCPTools checks that the skill names exactly the tools the server lists, and that every argument it
// shows exists in the input schema of one of them.
func TestSkillMatchesTheMCPTools(t *testing.T) {
	src := skillSource(t)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := mcpserver.NewServer(nil, "test").Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	properties := map[string]bool{}
	for _, tool := range list.Tools {
		if !strings.Contains(src, "`"+tool.Name+"`") {
			t.Errorf("the skill does not name the MCP tool %s", tool.Name)
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		for name := range schema.Properties {
			properties[name] = true
		}
	}
	if len(list.Tools) != 3 {
		t.Fatalf("the server lists %d tools; update the skill for the new ones", len(list.Tools))
	}

	keys := regexp.MustCompile(`"([a-z][A-Za-z0-9]*)"\s*:`).FindAllStringSubmatch(src, -1)
	keys = append(keys, regexp.MustCompile("`\"([a-z][A-Za-z0-9]*)\"`").FindAllStringSubmatch(src, -1)...)
	if len(keys) < 10 {
		t.Fatalf("the skill shows %d MCP arguments, want the common ones", len(keys))
	}
	for _, m := range keys {
		if !properties[m[1]] && !slices.Contains(resultKeys, m[1]) {
			t.Errorf("the skill shows the argument %q, which no tool schema has", m[1])
		}
	}
}
