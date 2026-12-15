package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/webtile-oss/scrape/internal/agentskill"
)

// Values of setup's --skill flag: where setup writes the agent skill.
const (
	// skillScopeUser writes the skill in the user's skills folders, for every project. It is the default.
	skillScopeUser = "user"
	// skillScopeProject writes the skill in the skills folders of the caller's folder, to be committed for a team.
	skillScopeProject = "project"
	// skillScopeOff writes and removes no skill.
	skillScopeOff = "off"
)

// skillMaxSize bounds the SKILL.md that setup reads to decide whether it wrote it. setup's own file is far smaller.
const skillMaxSize = 1 << 20

// Skills folders, relative to the home folder or the caller's folder.
var (
	claudeSkillsDir = filepath.Join(".claude", "skills")
	agySkillsDir    = filepath.Join(".gemini", "config", "skills")
	piSkillsDir     = filepath.Join(".pi", "agent", "skills")
	agentsSkillsDir = filepath.Join(".agents", "skills")
)

// skillTarget is one SKILL.md that setup manages. label names the agents that read it.
type skillTarget struct {
	label string
	path  string
}

// skillFileState is what setup found at a skill path.
type skillFileState int

const (
	// skillAbsent means there is no SKILL.md, so setup may write one.
	skillAbsent skillFileState = iota
	// skillManaged means the SKILL.md carries setup's marker, so setup may rewrite or remove it.
	skillManaged
	// skillForeign means something that setup did not write is there; setup leaves it alone.
	skillForeign
)

// skillFile is the state of a skill path, the content of a managed file, and why a foreign one is left alone.
type skillFile struct {
	state  skillFileState
	data   []byte
	reason string
}

// planSkills returns the plans for the agent skill files in scope, for the agents among tools. It returns nil when scope
// is off. A skill in the user's folders names the command that run.skillCommand holds when that is not the bare name; a
// skill in the caller's folder is shared, so it always uses the bare name.
func (r setupRun) planSkills(tools []setupTool, scope string) []setupPlan {
	if scope == skillScopeOff {
		return nil
	}
	targets, reason := r.skillTargets(tools, scope)
	if reason != "" {
		return []setupPlan{{label: "Agent skill", state: setupSkipped, detail: reason}}
	}
	command := r.skillCommand
	if scope == skillScopeProject {
		command = setupBareCommand
	}
	want := agentskill.Render(command)
	plans := make([]setupPlan, 0, len(targets)+1)
	for _, t := range targets {
		plans = append(plans, r.planSkill(t, want))
	}
	if legacy, ok := r.planLegacyCodexSkill(tools, scope, targets); ok {
		plans = append(plans, legacy)
	}
	return plans
}

// planLegacyCodexSkill plans the removal of the skill that an earlier setup wrote for Codex into the shared .agents folder.
// Codex now reads its own skills folder, and it reads the shared one too, so a copy left behind would be listed twice. The
// copy is removed only when setup wrote it and no other selected tool needs that file.
func (r setupRun) planLegacyCodexSkill(tools []setupTool, scope string, targets []skillTarget) (setupPlan, bool) {
	if scope != skillScopeUser || r.env.home == "" {
		return setupPlan{}, false
	}
	codexSelected := false
	for _, tool := range tools {
		if tool.name == "codex" && (r.undo || r.toolInstalled(tool)) {
			codexSelected = true
		}
	}
	if !codexSelected {
		return setupPlan{}, false
	}
	legacy := filepath.Join(r.env.home, agentsSkillsDir, agentskill.Name, agentskill.FileName)
	for _, t := range targets {
		if t.path == legacy {
			return setupPlan{}, false
		}
	}
	file, err := readSkillFile(legacy)
	if err != nil || file.state != skillManaged {
		return setupPlan{}, false
	}
	return setupPlan{
		label: "Agent skill for Codex CLI (previous location)",
		state: setupChange,
		verb:  "remove",
		steps: []setupStep{skillRemoveStep(legacy)},
	}, true
}

// skillTargets returns the skill files for scope. In the user scope each tool's skill lands in the folder that the tool
// reads, next to its MCP configuration: $CLAUDE_CONFIG_DIR/skills, $PI_CODING_AGENT_DIR/skills, $CODEX_HOME/skills
// (default ~/.codex/skills), and the shared ~/.agents/skills for the tools that read it.
func (r setupRun) skillTargets(tools []setupTool, scope string) (targets []skillTarget, reason string) {
	base, where := r.env.home, ""
	if scope == skillScopeProject {
		base, where = r.env.cwd, " in this folder"
		if base == "" {
			return nil, "the current folder is unknown"
		}
	} else if base == "" {
		return nil, "the home directory is unknown"
	}
	type readers struct {
		path      string
		selected  []string
		installed []string
	}
	// In the user scope, Claude Code, Pi and Codex read the skill from their own configuration folder, which the harness
	// scan resolved: a CLAUDE_CONFIG_DIR, PI_CODING_AGENT_DIR or CODEX_HOME variable moves it, and a relative value is
	// resolved against the caller's folder.
	userDir := func(tool, fallback string) string {
		if h := r.scan.Harness(tool); h != nil && h.ConfigDir != "" {
			return filepath.Join(h.ConfigDir, "skills", agentskill.Name, agentskill.FileName)
		}
		return fallback
	}
	claudePath := filepath.Join(base, claudeSkillsDir, agentskill.Name, agentskill.FileName)
	agyPath := filepath.Join(base, agySkillsDir, agentskill.Name, agentskill.FileName)
	piPath := filepath.Join(base, piSkillsDir, agentskill.Name, agentskill.FileName)
	agentsPath := filepath.Join(base, agentsSkillsDir, agentskill.Name, agentskill.FileName)
	codexPath := agentsPath
	switch scope {
	case skillScopeProject:
		agyPath = agentsPath
		piPath = filepath.Join(base, ".pi", "skills", agentskill.Name, agentskill.FileName)
	default:
		claudePath = userDir("claude", claudePath)
		piPath = userDir("pi", piPath)
		codexPath = userDir("codex", filepath.Join(base, ".codex", "skills", agentskill.Name, agentskill.FileName))
	}

	order := []string{"claude", "agy", "codex", "pi", "agents"}
	buckets := map[string]*readers{
		"claude": {path: claudePath},
		"agy":    {path: agyPath},
		"codex":  {path: codexPath},
		"pi":     {path: piPath},
		"agents": {path: agentsPath},
	}
	for _, tool := range tools {
		name, _, _ := strings.Cut(tool.label, " (")
		key := "agents"
		switch tool.name {
		case "claude":
			key = "claude"
		case "agy":
			if scope == skillScopeUser {
				key = "agy"
			}
		case "codex":
			if scope == skillScopeUser {
				key = "codex"
			}
		case "pi":
			key = "pi"
		}
		folder := buckets[key]
		folder.selected = append(folder.selected, name)
		if scope == skillScopeProject || r.toolInstalled(tool) {
			folder.installed = append(folder.installed, name)
		}
	}
	names := func(rd *readers) []string {
		if len(rd.installed) == 0 && r.undo {
			return rd.selected
		}
		return rd.installed
	}
	for _, key := range order {
		rd := buckets[key]
		if n := names(rd); len(n) > 0 {
			targets = append(targets, skillTarget{
				label: "Agent skill for " + strings.Join(n, ", ") + where,
				path:  rd.path,
			})
		}
	}
	if len(targets) == 0 {
		return nil, "no agent tool that reads skills was found"
	}
	return targets, ""
}

// toolInstalled reports whether the harness scan found tool, or, for Grok Build, whether the Cursor folder that it falls
// back to exists.
func (r setupRun) toolInstalled(tool setupTool) bool {
	if h := r.scan.Harness(tool.name); h != nil && h.Installed {
		return true
	}
	if !tool.cursorFallback || r.env.home == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(r.env.home, ".cursor"))
	return err == nil && info.IsDir()
}

// planSkill returns what setup does with the skill file at t.path: write it when it is absent, rewrite it when setup
// wrote another version, remove it on an undo, and leave alone anything setup did not write.
func (r setupRun) planSkill(t skillTarget, want []byte) setupPlan {
	p := setupPlan{label: t.label}
	file, err := readSkillFile(t.path)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	switch file.state {
	case skillForeign:
		p.state = setupSkipped
		p.detail = file.reason + ", not touched"
	case skillAbsent:
		if r.undo {
			p.state = setupUnchanged
			p.detail = "not added, nothing to remove"
			return p
		}
		p.state, p.verb = setupChange, "add"
		p.steps = []setupStep{skillWriteStep(t.path, want, "write")}
	case skillManaged:
		switch {
		case r.undo:
			p.state, p.verb = setupChange, "remove"
			p.steps = []setupStep{skillRemoveStep(t.path)}
		case bytes.Equal(file.data, want):
			p.state = setupUnchanged
			p.detail = "up to date in " + t.path + ", not touched"
		default:
			p.state, p.verb = setupChange, "update"
			p.steps = []setupStep{skillWriteStep(t.path, want, "rewrite")}
		}
	}
	return p
}

// readSkillFile reports what is at path. A link, a folder or another non-regular file at the path or as its folder is
// foreign, so setup never writes through a link. An error is returned only when the path cannot be read.
func readSkillFile(path string) (skillFile, error) {
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return skillFile{state: skillAbsent}, nil
	case err != nil:
		return skillFile{}, fmt.Errorf("could not read %s: %w", dir, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return skillFile{state: skillForeign, reason: dir + " is a link"}, nil
	case !info.IsDir():
		return skillFile{state: skillForeign, reason: dir + " is not a folder"}, nil
	}
	info, err = os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return skillFile{state: skillAbsent}, nil
	case err != nil:
		return skillFile{}, fmt.Errorf("could not read %s: %w", path, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return skillFile{state: skillForeign, reason: path + " is a link"}, nil
	case !info.Mode().IsRegular():
		return skillFile{state: skillForeign, reason: path + " is not a file"}, nil
	}
	f, err := os.Open(path) //nolint:gosec // G304: the path is setup's own skill path under the home or caller's folder.
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, skillMaxSize+1))
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	if len(data) > skillMaxSize || !agentskill.Managed(data) {
		return skillFile{state: skillForeign, reason: path + " was not written by setup"}, nil
	}
	return skillFile{state: skillManaged, data: data}, nil
}

// skillWriteStep returns the step that writes data to path. It reads the path again first, so a file that appeared after
// the plan and that setup did not write is never replaced. verb is "write" or "rewrite".
func skillWriteStep(path string, data []byte, verb string) setupStep {
	return setupStep{
		show: verb + " " + path,
		run: func(context.Context) error {
			file, err := readSkillFile(path)
			if err != nil {
				return err
			}
			if file.state == skillForeign {
				return fmt.Errorf("not written: %s", file.reason)
			}
			return writeSkillFile(path, data)
		},
	}
}

// writeSkillFile creates the folder of path and replaces path with data through a temporary file in the same folder, so
// an agent never reads a half-written skill.
func writeSkillFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: skills folders are read by the user's agents, like ~/.claude itself.
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("not written: %s is not a folder", dir)
	}
	tmp, err := os.CreateTemp(dir, "."+agentskill.FileName+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// skillRemoveStep returns the step that deletes the skill file at path, and its folder when nothing else is in it. A
// file that setup did not write is never deleted.
func skillRemoveStep(path string) setupStep {
	return setupStep{
		show: "delete " + path,
		run: func(context.Context) error {
			file, err := readSkillFile(path)
			if err != nil {
				return err
			}
			switch file.state {
			case skillAbsent:
				return errNotAdded
			case skillForeign:
				return fmt.Errorf("not deleted: %s", file.reason)
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			// The folder stays when it holds other files: os.Remove deletes only an empty folder.
			_ = os.Remove(filepath.Dir(path))
			return nil
		},
	}
}
