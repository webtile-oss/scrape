package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/agentskill"
)

// claudeSkill and agentsSkill return the skill paths under base.
func claudeSkill(base string) string {
	return filepath.Join(base, ".claude", "skills", "webtile-scrape", "SKILL.md")
}

func agentsSkill(base string) string {
	return filepath.Join(base, ".agents", "skills", "webtile-scrape", "SKILL.md")
}

// codexSkill is the skill that Codex reads from its own folder: <home>/.codex/skills, or $CODEX_HOME/skills.
func codexSkill(base string) string {
	return filepath.Join(base, ".codex", "skills", "webtile-scrape", "SKILL.md")
}

// readSkill returns the content at path, or fails the test.
func readSkill(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is under the test's temporary folder.
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// writeFile writes data to path, creating its folder, or fails the test.
func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// requireLines fails unless out contains every line in want.
func requireLines(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w+"\n") {
			t.Fatalf("output does not contain the line %q:\n%s", w, out)
		}
	}
}

func TestSetupSkillWritesTheUserSkillForInstalledTools(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex", "pi")
	env := f.env()

	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	requireLines(t, stdout, "Agent skill for Claude Code: added", "Agent skill for Pi: added", "Agent skill for Codex CLI: added")
	want := agentskill.Render(f.exe)
	if !bytes.Contains(want, []byte("run it as `"+f.exe+"`")) {
		t.Fatalf("the rendered skill does not name the command %s", f.exe)
	}
	piSkill := filepath.Join(f.home, ".pi", "agent", "skills", "webtile-scrape", "SKILL.md")
	for _, path := range []string{claudeSkill(f.home), piSkill, codexSkill(f.home)} {
		if got := readSkill(t, path); !bytes.Equal(got, want) {
			t.Fatalf("%s holds\n%s\nwant\n%s", path, got, want)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o644 {
			t.Fatalf("%s has mode %v, want 0644", path, mode)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("%s holds %d entries, want only SKILL.md (no temporary file left)", filepath.Dir(path), len(entries))
		}
	}

	code, stdout, _ = f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("second run exit code = %d", code)
	}
	requireLines(t, stdout,
		"Agent skill for Claude Code: up to date in "+claudeSkill(f.home)+", not touched",
		"Agent skill for Pi: up to date in "+piSkill+", not touched",
		"Agent skill for Codex CLI: up to date in "+codexSkill(f.home)+", not touched",
		"nothing to change")
}

func TestSetupSkillWithTheBareCommandIsTheCheckedInFile(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()
	// PATH resolves webtile-scrape to the running binary, so setup registers the bare name.
	link := filepath.Join(f.bin, "webtile-scrape")
	if err := os.Symlink(f.exe, link); err != nil {
		t.Fatal(err)
	}

	if code, _, stderr := f.run(env, "--yes"); code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if got := readSkill(t, claudeSkill(f.home)); !bytes.Equal(got, agentskill.Render(setupBareCommand)) || bytes.Contains(got, []byte("On this machine")) {
		t.Fatalf("the skill for the bare command differs from the checked-in file:\n%s", got)
	}
}

func TestSetupSkillUpdatesAnOlderManagedFile(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()
	writeFile(t, claudeSkill(f.home), "---\nname: webtile-scrape\ndescription: old\n---\n<!-- webtile-scrape:managed v1, old -->\n\nold text\n")

	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	requireLines(t, stdout, "Agent skill for Claude Code: update", "    rewrite "+claudeSkill(f.home), "Agent skill for Claude Code: updated")
	if got := readSkill(t, claudeSkill(f.home)); !bytes.Equal(got, agentskill.Render(f.exe)) {
		t.Fatalf("the old skill was not replaced:\n%s", got)
	}
}

func TestSetupSkillLeavesFilesItDidNotWrite(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex")
	env := f.env()
	mine := "---\nname: webtile-scrape\ndescription: my own notes\n---\n\nmine\n"
	writeFile(t, claudeSkill(f.home), mine)
	// The Codex skill folder is a link to a folder elsewhere, so setup must not write through it.
	elsewhere := filepath.Join(f.dir, "elsewhere")
	writeFile(t, filepath.Join(elsewhere, "SKILL.md"), mine)
	if err := os.MkdirAll(filepath.Join(f.home, ".codex", "skills"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Dir(codexSkill(f.home))); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"--yes"}, {"--undo", "--yes"}} {
		code, stdout, stderr := f.run(env, args...)
		if code != 0 {
			t.Fatalf("%v: exit code = %d, want 0 (stderr %q)", args, code, stderr)
		}
		requireLines(t, stdout,
			"Agent skill for Claude Code: skipped, "+claudeSkill(f.home)+" was not written by setup, not touched",
			"Agent skill for Codex CLI: skipped, "+filepath.Dir(codexSkill(f.home))+" is a link, not touched")
		for _, path := range []string{claudeSkill(f.home), filepath.Join(elsewhere, "SKILL.md")} {
			if got := string(readSkill(t, path)); got != mine {
				t.Fatalf("%v: %s was changed to\n%s", args, path, got)
			}
		}
	}
}

func TestSetupSkillLinkedFileIsNotTouched(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()
	target := filepath.Join(f.dir, "target.md")
	writeFile(t, target, string(agentskill.Render(f.exe)))
	if err := os.MkdirAll(filepath.Dir(claudeSkill(f.home)), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, claudeSkill(f.home)); err != nil {
		t.Fatal(err)
	}

	code, stdout, _ := f.run(env, "--undo", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	requireLines(t, stdout, "Agent skill for Claude Code: skipped, "+claudeSkill(f.home)+" is a link, not touched")
	if _, err := os.Lstat(claudeSkill(f.home)); err != nil {
		t.Fatalf("the link was removed: %v", err)
	}
}

func TestSetupSkillUndoRemovesOnlyWhatSetupWrote(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex")
	env := f.env()
	if code, _, stderr := f.run(env, "--yes"); code != 0 {
		t.Fatalf("setup exit code = %d (stderr %q)", code, stderr)
	}
	// A file of the user's next to the managed skill keeps its folder.
	extra := filepath.Join(filepath.Dir(codexSkill(f.home)), "notes.md")
	writeFile(t, extra, "mine\n")

	code, stdout, stderr := f.run(env, "--undo", "--yes")
	if code != 0 {
		t.Fatalf("undo exit code = %d (stderr %q)", code, stderr)
	}
	requireLines(t, stdout,
		"Agent skill for Claude Code: remove", "    delete "+claudeSkill(f.home),
		"Agent skill for Claude Code: removed", "Agent skill for Codex CLI: removed")
	if _, err := os.Stat(filepath.Dir(claudeSkill(f.home))); !os.IsNotExist(err) {
		t.Fatalf("the empty skill folder was not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".claude", "skills")); err != nil {
		t.Fatalf("the skills folder itself was removed: %v", err)
	}
	if _, err := os.Stat(codexSkill(f.home)); !os.IsNotExist(err) {
		t.Fatalf("the managed skill was not removed: %v", err)
	}
	if got := string(readSkill(t, extra)); got != "mine\n" {
		t.Fatalf("the user's file was changed: %q", got)
	}

	_, stdout, _ = f.run(env, "--undo", "--yes")
	requireLines(t, stdout, "Agent skill for Claude Code: not added, nothing to remove")
}

func TestSetupSkillOffWritesNothing(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()
	code, stdout, _ := f.run(env, "--yes", "--skill", "off")
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	if strings.Contains(stdout, "Agent skill") {
		t.Fatalf("--skill off printed a skill plan:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".claude", "skills")); !os.IsNotExist(err) {
		t.Fatalf("--skill off created the skills folder: %v", err)
	}
}

func TestSetupSkillProjectWritesTheSharedFilesInTheCallerFolder(t *testing.T) {
	f := newSetupFixture(t) // no agent tool is installed: the project files are for the team's agents
	env := f.env()

	code, stdout, stderr := f.run(env, "--yes", "--skill", "project")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	requireLines(t, stdout,
		"Agent skill for Claude Code in this folder: added",
		"Agent skill for Pi in this folder: added",
		"Agent skill for Antigravity, Codex CLI, Grok Build, opencode in this folder: added")
	for _, path := range []string{claudeSkill(f.project), agentsSkill(f.project)} {
		if got := readSkill(t, path); !bytes.Equal(got, agentskill.Render(setupBareCommand)) {
			t.Fatalf("%s does not hold the skill with the bare command:\n%s", path, got)
		}
	}
	if _, err := os.Stat(filepath.Join(f.home, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("--skill project wrote in the home folder: %v", err)
	}

	code, stdout, _ = f.run(env, "--undo", "--yes", "--skill", "project", "--harness", "claude")
	if code != 0 {
		t.Fatalf("undo exit code = %d", code)
	}
	requireLines(t, stdout, "Agent skill for Claude Code in this folder: removed")
	if _, err := os.Stat(agentsSkill(f.project)); err != nil {
		t.Fatalf("--harness claude removed the skill of the other agents: %v", err)
	}
}

func TestSetupSkillWithoutAgentToolsIsSkipped(t *testing.T) {
	f := newSetupFixture(t)
	env := f.env()
	code, stdout, _ := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	requireLines(t, stdout, "Agent skill: skipped, no agent tool that reads skills was found")
}

func TestSetupSkillForGrokThroughTheCursorFolder(t *testing.T) {
	f := newSetupFixture(t)
	env := f.env()
	if err := os.MkdirAll(filepath.Join(f.home, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := f.run(env, "--yes", "--harness", "grok")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	requireLines(t, stdout, "Agent skill for Grok Build: added")
	readSkill(t, agentsSkill(f.home))
}

func TestSetupSkillDryRunAndNoTerminalWriteNothing(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()

	code, stdout, _ := f.run(env, "--dry-run")
	if code != 0 {
		t.Fatalf("dry run exit code = %d", code)
	}
	requireLines(t, stdout, "Agent skill for Claude Code: add", "    write "+claudeSkill(f.home))

	code, stdout, _ = f.run(env, "--skill", "project")
	if code != 0 {
		t.Fatalf("no-terminal exit code = %d", code)
	}
	if !strings.Contains(stdout, "setup --skill project --yes") {
		t.Fatalf("the rerun hint does not repeat --skill project:\n%s", stdout)
	}
	for _, path := range []string{claudeSkill(f.home), claudeSkill(f.project)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s was written without a yes: %v", path, err)
		}
	}
}

func TestSetupSkillRejectsAnUnknownScope(t *testing.T) {
	f := newSetupFixture(t)
	code, _, stderr := f.run(f.env(), "--skill", "global")
	if code != exitUsage || !strings.Contains(stderr, `--skill must be user, project or off, got "global"`) {
		t.Fatalf("exit code = %d, stderr %q", code, stderr)
	}
}

// TestSkillWriteStepRefusesAFileThatAppearedAfterThePlan checks that a SKILL.md the user creates between the plan and
// the yes is not replaced.
func TestSkillWriteStepRefusesAFileThatAppearedAfterThePlan(t *testing.T) {
	path := claudeSkill(t.TempDir())
	step := skillWriteStep(path, agentskill.Render(setupBareCommand), "write")
	writeFile(t, path, "mine\n")
	err := step.run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "not written: "+path+" was not written by setup") {
		t.Fatalf("run = %v, want a refusal", err)
	}
	if got := string(readSkill(t, path)); got != "mine\n" {
		t.Fatalf("the file was replaced: %q", got)
	}
}

// TestSkillNamesOnlyRealCommandsAndFlags checks every webtile-scrape command and --flag that the skill shows against the
// CLI, so a renamed flag cannot leave agents with a command that fails.
func TestSkillNamesOnlyRealCommandsAndFlags(t *testing.T) {
	src := string(agentskill.Render(setupBareCommand))
	flags := map[string]bool{}
	for _, cmd := range []string{"scrape", "map", "setup"} {
		var stdout, stderr bytes.Buffer
		if code := Execute([]string{cmd, "-h"}, &stdout, &stderr); code != exitOK {
			t.Fatalf("%s -h exit code = %d", cmd, code)
		}
		for _, m := range regexp.MustCompile(`(?m)^\s+-([a-z][a-z0-9-]*)`).FindAllStringSubmatch(stderr.String(), -1) {
			flags[m[1]] = true
		}
	}
	found := regexp.MustCompile(`--([a-z][a-z0-9-]*)`).FindAllStringSubmatch(src, -1)
	if len(found) < 10 {
		t.Fatalf("the skill shows %d flags, want the common ones", len(found))
	}
	for _, m := range found {
		if !flags[m[1]] {
			t.Errorf("the skill shows --%s, which scrape, map and setup do not have", m[1])
		}
	}

	var names []string
	for _, c := range commands {
		names = append(names, c.name)
	}
	// Commands start a code line or a code span; prose such as "the webtile-scrape server" is not a command.
	used := regexp.MustCompile("(?m)(?:^|`)webtile-scrape ([a-z]+)").FindAllStringSubmatch(src, -1)
	if len(used) < 5 {
		t.Fatalf("the skill shows %d commands, want the common ones", len(used))
	}
	for _, m := range used {
		if !slices.Contains(names, m[1]) {
			t.Errorf("the skill runs webtile-scrape %s, which is not a command", m[1])
		}
	}
	for _, want := range []string{"scrape", "map", "doctor"} {
		if !strings.Contains(src, "webtile-scrape "+want) {
			t.Errorf("the skill does not show webtile-scrape %s", want)
		}
	}
}

func TestSetupSkillForCodexFollowsCodexHome(t *testing.T) {
	f := newSetupFixture(t, "codex")
	codexHome := filepath.Join(f.dir, "codex-home")
	env := f.env()
	base := env.getenv
	env.getenv = func(key string) string {
		if key == "CODEX_HOME" {
			return codexHome
		}
		return base(key)
	}
	t.Setenv("CODEX_HOME", codexHome)

	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	want := filepath.Join(codexHome, "skills", "webtile-scrape", "SKILL.md")
	requireLines(t, stdout, "Agent skill for Codex CLI: add", "    write "+want, "Agent skill for Codex CLI: added")
	if got := readSkill(t, want); !bytes.Equal(got, agentskill.Render(f.exe)) {
		t.Fatalf("%s holds\n%s", want, got)
	}
	for _, stray := range []string{codexSkill(f.home), agentsSkill(f.home)} {
		if _, err := os.Stat(stray); !os.IsNotExist(err) {
			t.Fatalf("%s exists although CODEX_HOME moves Codex's skills: %v", stray, err)
		}
	}
	if _, err := os.Stat(filepath.Join(codexHome, "config.toml")); err != nil {
		t.Fatalf("codex mcp add did not write the configuration into CODEX_HOME: %v", err)
	}
}

func TestSetupSkillForCodexResolvesARelativeCodexHome(t *testing.T) {
	f := newSetupFixture(t, "codex")
	env := f.env()
	base := env.getenv
	env.getenv = func(key string) string {
		if key == "CODEX_HOME" {
			return "rel-codex"
		}
		return base(key)
	}
	t.Setenv("CODEX_HOME", "rel-codex")

	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	want := filepath.Join(f.project, "rel-codex", "skills", "webtile-scrape", "SKILL.md")
	requireLines(t, stdout, "    write "+want, "Codex CLI (codex): added")
	if _, err := os.Stat(filepath.Join(f.project, "rel-codex", "config.toml")); err != nil {
		t.Fatalf("the tool wrote its configuration somewhere other than the resolved folder: %v", err)
	}
	if !strings.Contains(stdout, "CODEX_HOME is a relative path") {
		t.Fatalf("stdout does not warn about the relative CODEX_HOME:\n%s", stdout)
	}
}

func TestSetupSkillRemovesTheOlderCodexCopyInTheSharedFolder(t *testing.T) {
	f := newSetupFixture(t, "codex")
	env := f.env()
	// An earlier setup wrote the Codex skill into the shared .agents folder.
	writeFile(t, agentsSkill(f.home), string(agentskill.Render(f.exe)))

	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	requireLines(t, stdout,
		"Agent skill for Codex CLI (previous location): remove",
		"    delete "+agentsSkill(f.home),
		"Agent skill for Codex CLI (previous location): removed",
		"Agent skill for Codex CLI: added")
	if _, err := os.Stat(agentsSkill(f.home)); !os.IsNotExist(err) {
		t.Fatalf("the older copy was not removed: %v", err)
	}
	readSkill(t, codexSkill(f.home))

	// A shared-folder file that the user wrote is left alone.
	writeFile(t, agentsSkill(f.home), "---\nname: webtile-scrape\n---\nmine\n")
	_, stdout, _ = f.run(env, "--yes")
	if strings.Contains(stdout, "previous location") {
		t.Fatalf("a file that setup did not write is planned for removal:\n%s", stdout)
	}
}

func TestSetupSkillKeepsTheSharedCopyWhenAnotherToolReadsIt(t *testing.T) {
	f := newSetupFixture(t, "codex", "pi")
	env := f.env()
	code, stdout, stderr := f.run(env, "--yes", "--harness", "codex")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if strings.Contains(stdout, "previous location") {
		t.Fatalf("stdout:\n%s", stdout)
	}
}

// TestSetupSkillForCodexNeverWritesThroughALinkedFile covers the two skill paths that this branch added for Codex: a linked
// SKILL.md in the Codex folder is not replaced, and a linked file in the older shared location is not deleted. The link and
// its target stay as they were.
func TestSetupSkillForCodexNeverWritesThroughALinkedFile(t *testing.T) {
	f := newSetupFixture(t, "codex")
	env := f.env()
	const mine = "---\nname: webtile-scrape\ndescription: managed elsewhere\n---\n\nmine\n"
	managed := string(agentskill.Render(f.exe))
	elsewhere := filepath.Join(f.dir, "dotfiles", "skills")
	writeFile(t, filepath.Join(elsewhere, "new.md"), mine)
	writeFile(t, filepath.Join(elsewhere, "old.md"), managed)
	for link, target := range map[string]string{
		codexSkill(f.home):  filepath.Join(elsewhere, "new.md"),
		agentsSkill(f.home): filepath.Join(elsewhere, "old.md"),
	} {
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	for _, args := range [][]string{{"--yes", "--harness", "codex"}, {"--undo", "--yes", "--harness", "codex"}} {
		code, stdout, stderr := f.run(env, args...)
		if code != 0 {
			t.Fatalf("%v: exit code = %d (stderr %q)\n%s", args, code, stderr, stdout)
		}
		for link, target := range map[string]string{
			codexSkill(f.home):  filepath.Join(elsewhere, "new.md"),
			agentsSkill(f.home): filepath.Join(elsewhere, "old.md"),
		} {
			info, err := os.Lstat(link)
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%v: %s is no longer a link: %v, %v", args, link, info, err)
			}
			if got, err := os.Readlink(link); err != nil || got != target {
				t.Fatalf("%v: Readlink(%s) = %q, %v; want %q", args, link, got, err, target)
			}
		}
		if got := string(readSkill(t, filepath.Join(elsewhere, "new.md"))); got != mine {
			t.Fatalf("%v: the linked Codex skill was written through: %q", args, got)
		}
		if got := string(readSkill(t, filepath.Join(elsewhere, "old.md"))); got != managed {
			t.Fatalf("%v: the linked shared skill was changed: %q", args, got)
		}
	}
}
