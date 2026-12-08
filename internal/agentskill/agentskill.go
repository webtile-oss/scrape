// Package agentskill holds the agent skill (SKILL.md) that "webtile-scrape setup" installs for coding agents, so that
// an agent knows this is the scraper on the machine and how to call it through MCP or the shell.
//
// The file follows the Agent Skills format (https://agentskills.io/specification): YAML frontmatter with name and
// description, then Markdown. Its name matches the folder it is installed in, Name.
package agentskill

import (
	"bytes"
	_ "embed"
	"strings"

	"github.com/webtile-oss/scrape/internal/brand"
)

// Name is the skill name and the name of the folder that holds SKILL.md in a skills directory.
const Name = brand.BinaryName

// FileName is the name of the skill file inside its folder. Agents look for it with this exact case.
const FileName = "SKILL.md"

// markerPrefix starts the line that marks a SKILL.md as written by setup. setup rewrites and removes only files that
// carry it, so a skill that the user wrote in the same place is never touched.
const markerPrefix = "<!-- webtile-scrape:managed "

// title is the first heading of the skill. Render puts the note about a command outside PATH right after it.
const title = "# Webtile Scrape\n\n"

//go:embed webtile-scrape/SKILL.md
var source string

// Render returns the SKILL.md that setup writes on a machine where command starts webtile-scrape. When command is the
// bare name, the file is returned as it is; otherwise a line after the title tells the agent to run command wherever
// the file says webtile-scrape.
func Render(command string) []byte {
	if command == "" || command == brand.BinaryName {
		return []byte(source)
	}
	quoted := "`" + command + "`"
	if strings.Contains(command, "`") {
		quoted = `"` + command + `"`
	}
	note := "On this machine, run it as " + quoted + ": `" + brand.BinaryName + "` is not on PATH as this command. " +
		"Use that path wherever this file says `" + brand.BinaryName + "`.\n\n"
	i := strings.Index(source, title)
	if i < 0 {
		return []byte(source)
	}
	cut := i + len(title)
	return []byte(source[:cut] + note + source[cut:])
}

// markerWindow is how far into the file Managed looks for the marker. setup writes it right after the frontmatter.
const markerWindow = 4096

// Managed reports whether data is a SKILL.md that setup wrote: a line in its first markerWindow bytes starts with the
// managed marker. A user who edits the file and wants setup to leave it alone deletes that line.
func Managed(data []byte) bool {
	if len(data) > markerWindow {
		data = data[:markerWindow]
	}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte(markerPrefix)) {
			return true
		}
	}
	return false
}
