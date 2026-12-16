package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// setupFakeNames lists the fake agent tools that a fixture can install on PATH.
var setupFakeNames = []string{"claude", "codex", "grok", "pi", "opencode"}

// setupFakePreamble opens every fake tool. It appends each call to calls.log with the folder it ran in and whether that
// folder was empty. It reads the registration from state-NAME (1 when the webtile-scrape server is registered in the managed
// scope), which only decides what add and remove answer: setup itself reads the configuration files that add and remove
// write, and the fakes understand no command that only asks. A file exists-NAME makes the add say that the server exists,
// and gone-NAME makes the remove say that it is missing. It fails the subcommand named in fail-NAME with status 3, and
// sleeps when hang-NAME exists. NAME is replaced with the tool name.
const setupFakePreamble = `#!/bin/sh
PATH="$PATH:/usr/bin:/bin"
dir="$FAKE_TOOLS_DIR"
here=$(pwd -P)
where=empty
for e in "$here"/* "$here"/.[!.]* "$here"/..?*; do
  if [ -e "$e" ]; then where=has-files; break; fi
done
env | sort > "$dir/env-NAME.txt"
printf '%s' 'NAME' >> "$dir/calls.log"
for a in "$@"; do printf ' [%s]' "$a" >> "$dir/calls.log"; done
printf ' [cwd:%s] [folder:%s]\n' "$here" "$where" >> "$dir/calls.log"
registered=0
if [ -f "$dir/state-NAME" ]; then read -r registered < "$dir/state-NAME"; fi
if [ -f "$dir/hang-NAME" ]; then sleep 3; fi
if [ -f "$dir/fail-NAME" ]; then
  read -r failon < "$dir/fail-NAME"
  if [ "$1 $2" = "$failon" ]; then echo "NAME: $failon failed on purpose" >&2; exit 3; fi
fi
`

// setupFakeBodies holds the command handling of each fake tool, after the preamble. Each mirrors the output that the real
// tool gives for the commands setup runs.
var setupFakeBodies = map[string]string{
	"claude": `case "$1 $2" in
  "mcp add")
    if [ "$registered" = 1 ] || [ -f "$dir/exists-NAME" ]; then
      echo "MCP server webtile-scrape already exists in user config" >&2; exit 1
    fi
    printf '1\n' > "$dir/state-NAME"
    printf '{"mcpServers":{"webtile-scrape":{"type":"stdio","command":"%s","args":["mcp"]}}}\n' "$FAKE_EXE" > "$HOME/.claude.json"
    echo "Added stdio MCP server webtile-scrape to user config"; exit 0 ;;
  "mcp remove")
    if [ "$registered" = 1 ] && [ ! -f "$dir/gone-NAME" ]; then
      printf '0\n' > "$dir/state-NAME"
      rm -f "$HOME/.claude.json"
      echo "Removed MCP server webtile-scrape from user config"; exit 0
    fi
    echo 'No MCP server named "webtile-scrape" in user scope' >&2; exit 1 ;;
esac
echo "NAME: unexpected arguments: $*" >&2
exit 2
`,
	"codex": `case "$1 $2" in
  "mcp add")
    printf '1\n' > "$dir/state-NAME"
    mkdir -p "${CODEX_HOME:-$HOME/.codex}"
    printf '[mcp_servers.webtile-scrape]\ncommand = "%s"\nargs = ["mcp"]\n' "$FAKE_EXE" > "${CODEX_HOME:-$HOME/.codex}/config.toml"
    echo "Added global MCP server 'webtile-scrape'."; exit 0 ;;
  "mcp remove")
    if [ "$registered" = 1 ] && [ ! -f "$dir/gone-NAME" ]; then
      printf '0\n' > "$dir/state-NAME"
      rm -f "${CODEX_HOME:-$HOME/.codex}/config.toml"
      echo "Removed global MCP server 'webtile-scrape'."; exit 0
    fi
    echo "No MCP server named 'webtile-scrape' found."; exit 0 ;;
esac
echo "NAME: unexpected arguments: $*" >&2
exit 2
`,
	"grok": `case "$1 $2" in
  "mcp add")
    printf '1\n' > "$dir/state-NAME"
    mkdir -p "$HOME/.grok"
    printf '[mcp_servers.webtile-scrape]\ncommand = "%s"\nargs = ["mcp"]\n' "$FAKE_EXE" > "$HOME/.grok/config.toml"
    echo "Added MCP server webtile"; exit 0 ;;
  "mcp remove")
    printf '0\n' > "$dir/state-NAME"
    rm -f "$HOME/.grok/config.toml"
    echo "Removed MCP server webtile"; exit 0 ;;
esac
echo "NAME: unexpected arguments: $*" >&2
exit 2
`,
	"pi": `case "$1 $2" in
  "mcp add")
    printf '1\n' > "$dir/state-NAME"
    mkdir -p "${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}"
    exp=""
    prev=""
    for a in "$@"; do
      if [ "$prev" = "--exposure" ]; then exp="$a"; break; fi
      prev="$a"
    done
    if [ -n "$exp" ]; then
      printf '{"mcpServers":{"webtile-scrape":{"command":"%s","args":["mcp"],"exposure":"%s"}}}\n' "$FAKE_EXE" "$exp" > "${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}/mcp.json"
    else
      printf '{"mcpServers":{"webtile-scrape":{"command":"%s","args":["mcp"]}}}\n' "$FAKE_EXE" > "${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}/mcp.json"
    fi
    echo "Added global MCP server webtile"; exit 0 ;;
  "mcp remove")
    if [ "$registered" = 1 ] && [ ! -f "$dir/gone-NAME" ]; then
      printf '0\n' > "$dir/state-NAME"
      rm -f "${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}/mcp.json"
      echo "Removed global MCP server webtile"; exit 0
    fi
    echo 'No global MCP server named "webtile-scrape" in /fake/agent/mcp.json.' >&2; exit 1 ;;
esac
echo "NAME: unexpected arguments: $*" >&2
exit 2
`,
	"opencode": `case "$1" in
  --version) echo "$FAKE_OPENCODE_VERSION"; exit 0 ;;
esac
case "$1 $2" in
  "debug config")
    if [ -n "$FAKE_OPENCODE_REJECT" ]; then echo "$FAKE_OPENCODE_REJECT" >&2; exit 1; fi
    if [ -n "$FAKE_OPENCODE_OMIT" ]; then echo '[{"type":"document","path":"x","info":{"mcp":{"servers":{}}}}]'; exit 0; fi
    if [ "$registered" = 1 ]; then echo '[{"type":"document","path":"x","info":{"mcp":{"servers":{"webtile-scrape":{"type":"local"}}}}}]'; else echo '[{"type":"directory","path":"x"}]'; fi
    exit 0 ;;
  "mcp add")
    printf '1\n' > "$dir/state-NAME"
    cfg="${FAKE_OPENCODE_CONFIG:-$HOME/.config/opencode/opencode.json}"
    mkdir -p "$(dirname "$cfg")"
    printf '{"mcp":{"servers":{"webtile-scrape":{"type":"local","command":["%s","mcp"]}}}}' "$FAKE_EXE" > "$cfg"
    echo "Added MCP server webtile"; exit 0 ;;
esac
echo "NAME: unexpected arguments: $*" >&2
exit 2
`,
}

// setupFixture is a fake PATH of agent tools, a fake HOME, and the directory where the fakes keep their call log and
// state. Tests run without t.Parallel because the fixture sets environment variables.
type setupFixture struct {
	t     *testing.T
	dir   string
	bin   string
	home  string
	cache string
	exe   string
	// project is the caller's working folder. Its entries are the ones that only the caller's folder lists.
	project string
}

// newSetupFixture installs the named fake tools as the only PATH entry, creates an empty HOME, and sets the variables
// that the fakes read. It skips on Windows, where the fakes are shell scripts.
func newSetupFixture(t *testing.T, names ...string) setupFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("setup's fake agent tools are POSIX shell scripts; Windows setup is covered by the install.ps1 container test")
	}
	dir := t.TempDir()
	paths := useReleaseCheckFiles(t)
	previousSettingPath := releaseCheckSettingPath
	releaseCheckSettingPath = func() (string, error) { return paths.Setting, nil }
	t.Cleanup(func() { releaseCheckSettingPath = previousSettingPath })
	f := setupFixture{
		t:       t,
		dir:     dir,
		bin:     filepath.Join(dir, "bin"),
		home:    filepath.Join(dir, "home"),
		cache:   filepath.Join(dir, "cache"),
		exe:     filepath.Join(dir, "install", "webtile-scrape"),
		project: filepath.Join(dir, "project"),
	}
	for _, d := range []string{f.bin, f.home, f.cache, filepath.Dir(f.exe), f.project} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	// The fakes compare the folder they run in with this path, which the shell reports physically.
	callerDir, err := filepath.EvalSymlinks(f.project)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir, err := filepath.EvalSymlinks(f.cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.exe, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: the test binary stand-in must be executable.
		t.Fatal(err)
	}
	for _, name := range names {
		body := strings.ReplaceAll(setupFakePreamble+setupFakeBodies[name], "NAME", name)
		if err := os.WriteFile(filepath.Join(f.bin, name), []byte(body), 0o755); err != nil { //nolint:gosec // G306: a fake tool must be executable.
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", f.bin)
	t.Setenv("HOME", f.home)
	f.cache = cacheDir
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("LOCALAPPDATA", cacheDir)
	t.Setenv("FAKE_TOOLS_DIR", dir)
	f.project = callerDir
	t.Setenv("FAKE_OPENCODE_VERSION", "2.3.0")
	t.Setenv("FAKE_EXE", f.exe)
	// The fake tools write where the real ones do, so the variables that move those places must not leak in from the
	// machine that runs the tests.
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "XDG_CONFIG_HOME", "OPENCODE_CONFIG", "FAKE_OPENCODE_CONFIG"} {
		t.Setenv(name, "")
	}
	return f
}

// env returns the setup environment of the fixture: its HOME, its isolated cache dir, its exe as the running binary, its
// project folder as the caller's folder, no terminal, no browser, a fixed clock, and a non-root user.
func (f setupFixture) env() setupEnv {
	return setupEnv{
		home:         f.home,
		userCacheDir: func() (string, error) { return f.cache, nil },
		cwd:          f.project,
		getenv: func(key string) string {
			// The harness scan reads PATH from here; every other variable is unset.
			if key == "PATH" {
				return os.Getenv("PATH")
			}
			return ""
		},
		goos:         "linux",
		lookPath:     exec.LookPath,
		executable:   func() (string, error) { return f.exe, nil },
		argv0:        f.exe,
		euid:         1000,
		openTerminal: func() (io.ReadCloser, error) { return nil, errors.New("no terminal in tests") },
		findBrowser:  func(string) (string, error) { return "", errors.New("no browser in tests") },
		now:          func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
	}
}

// run executes setup with args in env and returns the exit code, stdout and stderr.
func (f setupFixture) run(env setupEnv, args ...string) (int, string, string) {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	code := executeSetup(f.t.Context(), args, env, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// calls returns every recorded fake-tool call, one per line, oldest first.
func (f setupFixture) calls() []string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "calls.log"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// callsContaining returns the recorded calls that contain substr.
func (f setupFixture) callsContaining(substr string) []string {
	var out []string
	for _, c := range f.calls() {
		if strings.Contains(c, substr) {
			out = append(out, c)
		}
	}
	return out
}

// failOn makes the named fake tool fail the subcommand, for example "mcp add".
func (f setupFixture) failOn(name, subcommand string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "fail-"+name), []byte(subcommand+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// hang makes the named fake tool sleep past the setup timeout on every call.
func (f setupFixture) hang(name string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "hang-"+name), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// addCall returns the call line that setup records when it adds the webtile-scrape server to tool, registering the fixture exe.
func (f setupFixture) addCall(tool string) string {
	if tool == "claude" {
		return tool + " [mcp] [add] [--scope] [user] [webtile-scrape] [--] [" + f.exe + "] [mcp]"
	}
	if tool == "opencode" {
		return tool + " [mcp] [add] [webtile-scrape] [--global] [--] [" + f.exe + "] [mcp]"
	}
	if tool == "pi" {
		return tool + " [mcp] [add] [webtile-scrape] [--description] [" + piMCPDescription + "] [--] [" + f.exe + "] [mcp]"
	}
	return tool + " [mcp] [add] [webtile-scrape] [--] [" + f.exe + "] [mcp]"
}

// setupTerminal returns a terminal that gives answer as its only input, for the prompt tests.
func setupTerminal(answer string) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(answer)), nil
	}
}

func TestSetupYesAddsToEveryFoundTool(t *testing.T) {
	f := newSetupFixture(t, setupFakeNames...)
	env := f.env()

	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	for _, tool := range setupFakeNames {
		if got := f.callsContaining(f.addCall(tool)); len(got) != 1 {
			t.Fatalf("%s add calls = %q, want exactly the add call %q", tool, got, f.addCall(tool))
		}
	}
	for _, want := range []string{
		"Claude Code (claude): added",
		"Codex CLI (codex): added",
		"Grok Build (grok): added",
		"Pi (pi): added",
		"opencode (opencode): added",
		"browser: not found: JavaScript-rendered pages cannot be rendered",
		"Next: restart Claude Code, then ask it to scrape a page.",
		"Next: run /reload in each open Pi session, then ask it to scrape a page.",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout does not contain %q:\n%s", want, stdout)
		}
	}
}

func TestSetupPlanPrintsCommandsAndStopsWithoutTerminal(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex")
	env := f.env()

	code, stdout, _ := f.run(env, "--harness", "claude,codex")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	wantPlan := strings.Join([]string{
		"command: " + f.exe + " (this binary; webtile-scrape is not on PATH as this binary)",
		"Claude Code (claude): add",
		"    claude mcp add --scope user webtile-scrape -- " + f.exe + " mcp",
		"Codex CLI (codex): add",
		"    codex mcp add webtile-scrape -- " + f.exe + " mcp",
		"    set env_vars = [XDG_RUNTIME_DIR, XDG_DATA_HOME, XDG_CACHE_HOME, XDG_CONFIG_HOME] on [mcp_servers.webtile-scrape] in " + filepath.Join(f.home, ".codex", "config.toml"),
		"Agent skill for Claude Code: add",
		"    write " + filepath.Join(f.home, ".claude", "skills", "webtile-scrape", "SKILL.md"),
		"Agent skill for Codex CLI: add",
		"    write " + filepath.Join(f.home, ".codex", "skills", "webtile-scrape", "SKILL.md"),
		"update check: off, not asked: no terminal to answer on. Turn it on with: webtile-scrape setup --update-check=on",
		"No terminal to answer on, so nothing was changed. Run: '" + f.exe + "' setup --harness 'claude,codex' --yes",
		"",
	}, "\n")
	if stdout != wantPlan {
		t.Fatalf("stdout =\n%s\nwant\n%s", stdout, wantPlan)
	}
	if got := f.callsContaining("[add]"); len(got) != 0 {
		t.Fatalf("add calls without a terminal = %q, want none", got)
	}
}

func TestSetupDryRunRunsNothing(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex")
	env := f.env()

	for _, args := range [][]string{{"--dry-run"}, {"--dry-run", "--undo"}, {"--dry-run", "--yes"}} {
		code, stdout, stderr := f.run(env, args...)
		if code != 0 {
			t.Fatalf("%v: exit code = %d, want 0 (stderr %q)", args, code, stderr)
		}
		if !strings.Contains(stdout, "dry run: no tool command was run and no file was changed") {
			t.Fatalf("%v: stdout does not state the dry run:\n%s", args, stdout)
		}
	}
	if calls := f.calls(); calls != nil {
		t.Fatalf("dry runs ran tool commands: %q", calls)
	}
	_, plan, _ := f.run(env, "--dry-run")
	if !strings.Contains(plan, "    claude mcp add --scope user webtile-scrape -- "+f.exe+" mcp") {
		t.Fatalf("dry-run plan does not show the claude command:\n%s", plan)
	}
}

func TestSetupIsIdempotent(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex")
	env := f.env()

	if code, _, stderr := f.run(env, "--yes"); code != 0 {
		t.Fatalf("first run exit code = %d (stderr %q)", code, stderr)
	}
	before := len(f.callsContaining("[add]"))
	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("second run exit code = %d (stderr %q)", code, stderr)
	}
	if got := len(f.callsContaining("[add]")) - before; got != 0 {
		t.Fatalf("second run ran %d add commands, want 0", got)
	}
	for _, want := range []string{"Claude Code (claude): already added, not touched", "Codex CLI (codex): already added, not touched"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("second run stdout does not contain %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stdout, "nothing to change") {
		t.Fatalf("second run should report nothing to change:\n%s", stdout)
	}
}

func TestSetupUndoRemovesOnlyRegisteredServers(t *testing.T) {
	f := newSetupFixture(t, "claude", "opencode")
	env := f.env()

	if code, _, stderr := f.run(env, "--yes"); code != 0 {
		t.Fatalf("setup exit code = %d (stderr %q)", code, stderr)
	}
	code, stdout, stderr := f.run(env, "--undo", "--yes")
	if code != 0 {
		t.Fatalf("undo exit code = %d (stderr %q)", code, stderr)
	}
	if got := f.callsContaining("claude [mcp] [remove] [--scope] [user] [webtile-scrape]"); len(got) != 1 {
		t.Fatalf("claude remove calls = %q, want one", got)
	}
	if !strings.Contains(stdout, "Claude Code (claude): removed") {
		t.Fatalf("undo stdout does not report the removal:\n%s", stdout)
	}
	if !strings.Contains(stdout, "opencode (opencode): by hand, delete the \"webtile-scrape\" key from the \"servers\" object under \"mcp\" in ~/.config/opencode/opencode.json") {
		t.Fatalf("undo stdout does not give opencode's manual removal:\n%s", stdout)
	}
	if got := f.callsContaining("opencode [mcp] [remove]"); len(got) != 0 {
		t.Fatalf("opencode has no remove command, but setup ran %q", got)
	}

	code, stdout, _ = f.run(env, "--undo", "--yes")
	if code != 0 {
		t.Fatalf("second undo exit code = %d", code)
	}
	if !strings.Contains(stdout, "Claude Code (claude): not added, nothing to remove") {
		t.Fatalf("second undo stdout:\n%s", stdout)
	}
	if got := f.callsContaining("[remove]"); len(got) != 1 {
		t.Fatalf("second undo ran remove again: %q", got)
	}
}

func TestSetupHarnessSelectsTools(t *testing.T) {
	f := newSetupFixture(t, setupFakeNames...)
	env := f.env()

	code, stdout, stderr := f.run(env, "--harness", "claude, codex", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if strings.Contains(stdout, "Grok Build") || strings.Contains(stdout, "opencode") {
		t.Fatalf("unselected tools appear in stdout:\n%s", stdout)
	}
	if got := f.callsContaining("[add]"); len(got) != 2 {
		t.Fatalf("add calls = %q, want claude and codex only", got)
	}

	code, _, stderr = f.run(env, "--harness", "bogus")
	if code != 2 {
		t.Fatalf("unknown harness exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, `unknown harness "bogus"`) {
		t.Fatalf("stderr does not name the bad harness: %q", stderr)
	}
}

func TestSetupRefusesRootUnlessAllowed(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()
	env.euid = 0

	code, _, stderr := f.run(env, "--yes")
	if code != 2 {
		t.Fatalf("root exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "refuses to run as root") || !strings.Contains(stderr, "--allow-root") {
		t.Fatalf("stderr does not explain the refusal: %q", stderr)
	}
	if calls := f.calls(); calls != nil {
		t.Fatalf("root refusal ran tool commands: %q", calls)
	}

	if code, _, stderr := f.run(env, "--yes", "--allow-root"); code != 0 {
		t.Fatalf("--allow-root exit code = %d (stderr %q)", code, stderr)
	}
}

func TestSetupFailingToolDoesNotStopOthers(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex")
	env := f.env()
	f.failOn("claude", "mcp add")

	code, stdout, stderr := f.run(env, "--yes")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout, "Claude Code (claude): failed") {
		t.Fatalf("stdout does not mark claude failed:\n%s", stdout)
	}
	if !strings.Contains(stderr, "mcp add failed on purpose") {
		t.Fatalf("stderr does not show the tool's error output: %q", stderr)
	}
	if !strings.Contains(stdout, "Codex CLI (codex): added") {
		t.Fatalf("codex was not added after claude failed:\n%s", stdout)
	}
}

func TestSetupPromptAnswers(t *testing.T) {
	tests := []struct {
		name    string
		answer  string
		wantAdd bool
	}{
		{name: "n means no", answer: "n\n", wantAdd: false},
		{name: "empty answer means yes", answer: "\n", wantAdd: true},
		{name: "y means yes", answer: "y\n", wantAdd: true},
		{name: "end of input means no", answer: "", wantAdd: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t, "claude")
			env := f.env()
			env.openTerminal = setupTerminal(tt.answer)

			code, stdout, stderr := f.run(env)
			if code != 0 {
				t.Fatalf("exit code = %d (stderr %q)", code, stderr)
			}
			if !strings.Contains(stderr, "Add webtile-scrape to these tools? [Y/n] ") {
				t.Fatalf("prompt missing from stderr: %q", stderr)
			}
			added := len(f.callsContaining(f.addCall("claude"))) == 1
			if added != tt.wantAdd {
				t.Fatalf("claude added = %v, want %v (stdout %q)", added, tt.wantAdd, stdout)
			}
			if !tt.wantAdd && !strings.Contains(stdout, "Nothing was changed.") {
				t.Fatalf("declined run does not say nothing changed:\n%s", stdout)
			}
		})
	}
}

func TestSetupHangingToolTimesOut(t *testing.T) {
	f := newSetupFixture(t, "claude")
	f.hang("claude")
	// sleep is a system command, so the fake tool needs the system directories on PATH for this test only.
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	previous := setupToolTimeout
	setupToolTimeout = 300 * time.Millisecond
	t.Cleanup(func() { setupToolTimeout = previous })

	start := time.Now()
	code, stdout, stderr := f.run(f.env(), "--yes")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout, "Claude Code (claude): failed") || !strings.Contains(stderr, "did not answer within") {
		t.Fatalf("setup does not report the timeout (stdout %q, stderr %q)", stdout, stderr)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("setup took %s, the timeout did not bound the hung tool", elapsed)
	}
}

func TestSetupOpencodeVersionGate(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
		added   bool
	}{
		{name: "older release is skipped", version: "1.18.34", want: "opencode 1.18.34 is older than 2.3", added: false},
		{name: "2.2 is still older", version: "2.2.9", want: "older than 2.3", added: false},
		{name: "2.3 is the minimum", version: "2.3.0", added: true},
		{name: "2.10 is newer than 2.3", version: "2.10.1", added: true},
		{name: "unreadable version is skipped", version: "unknown", want: `could not read the opencode version from "unknown"`, added: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t, "opencode")
			t.Setenv("FAKE_OPENCODE_VERSION", tt.version)
			code, stdout, stderr := f.run(f.env(), "--yes")
			if code != 0 {
				t.Fatalf("exit code = %d (stderr %q)", code, stderr)
			}
			added := len(f.callsContaining(f.addCall("opencode"))) == 1
			if added != tt.added {
				t.Fatalf("opencode added = %v, want %v (stdout %q)", added, tt.added, stdout)
			}
			if tt.added {
				return
			}
			if !strings.Contains(stdout, tt.want) {
				t.Fatalf("stdout does not contain %q:\n%s", tt.want, stdout)
			}
			manual := "opencode mcp add webtile-scrape --global -- " + f.exe + " mcp"
			if !strings.Contains(stdout, manual) {
				t.Fatalf("skipped opencode does not give the manual command %q:\n%s", manual, stdout)
			}
		})
	}
}

func TestSetupNotInstalledToolIsSkipped(t *testing.T) {
	f := newSetupFixture(t, "claude")
	code, stdout, _ := f.run(f.env(), "--harness", "codex", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout, "Codex CLI (codex): skipped, codex is not on PATH") {
		t.Fatalf("stdout does not skip codex:\n%s", stdout)
	}
	if calls := f.calls(); calls != nil {
		t.Fatalf("a skipped tool ran commands: %q", calls)
	}
}

func TestSetupCommandRegistration(t *testing.T) {
	t.Run("bare name when PATH resolves to this binary", func(t *testing.T) {
		f := newSetupFixture(t)
		onPath := filepath.Join(f.bin, "webtile-scrape")
		if err := os.Symlink(f.exe, onPath); err != nil {
			t.Fatal(err)
		}
		env := f.env()
		got, err := setupCommand(env)
		if err != nil {
			t.Fatal(err)
		}
		if got != "webtile-scrape" {
			t.Fatalf("setupCommand() = %q, want the bare name webtile-scrape", got)
		}
	})

	t.Run("symlink started outside PATH keeps the link path", func(t *testing.T) {
		f := newSetupFixture(t)
		link := filepath.Join(f.dir, "links", "webtile-scrape")
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.exe, link); err != nil {
			t.Fatal(err)
		}
		env := f.env()
		env.argv0 = link
		got, err := setupCommand(env)
		if err != nil {
			t.Fatal(err)
		}
		if got != link {
			t.Fatalf("setupCommand() = %q, want the unresolved link %q", got, link)
		}
	})

	t.Run("relative argv0 becomes absolute", func(t *testing.T) {
		f := newSetupFixture(t)
		t.Chdir(filepath.Dir(f.exe))
		env := f.env()
		env.argv0 = "./" + filepath.Base(f.exe)
		got, err := setupCommand(env)
		if err != nil {
			t.Fatal(err)
		}
		if got != f.exe {
			t.Fatalf("setupCommand() = %q, want %q", got, f.exe)
		}
	})

	t.Run("unrelated argv0 falls back to the executable", func(t *testing.T) {
		f := newSetupFixture(t)
		env := f.env()
		env.argv0 = filepath.Join(f.dir, "elsewhere", "other")
		got, err := setupCommand(env)
		if err != nil {
			t.Fatal(err)
		}
		if got != f.exe {
			t.Fatalf("setupCommand() = %q, want the executable %q", got, f.exe)
		}
	})
}

func TestSetupBrowserStatusReportsFoundBrowser(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()
	env.findBrowser = func(explicit string) (string, error) {
		if explicit != "" {
			return "", fmt.Errorf("unexpected explicit path %q", explicit)
		}
		return "/usr/bin/chromium", nil
	}
	if got := setupBrowserStatus(env); got != "found /usr/bin/chromium" {
		t.Fatalf("setupBrowserStatus() = %q", got)
	}
}

// setupUserConfigPath returns the file that setup reads for the user-scope entry of the named tool.
func setupUserConfigPath(f setupFixture, name string) string {
	switch name {
	case "claude":
		return filepath.Join(f.home, ".claude.json")
	case "codex":
		return filepath.Join(f.home, ".codex", "config.toml")
	case "grok":
		return filepath.Join(f.home, ".grok", "config.toml")
	case "pi":
		return filepath.Join(f.home, ".pi", "agent", "mcp.json")
	default:
		return filepath.Join(f.home, ".config", "opencode", "opencode.json")
	}
}

// setupEntryFor returns the configuration text of the named tool with a webtile-scrape entry that runs command.
func setupEntryFor(name, command string) string {
	switch name {
	case "codex":
		return "[mcp_servers.webtile-scrape]\ncommand = \"" + command + "\"\nargs = [\"mcp\"]\nenv_vars = [\"XDG_RUNTIME_DIR\", \"XDG_DATA_HOME\", \"XDG_CACHE_HOME\", \"XDG_CONFIG_HOME\"]\n"
	case "grok":
		return "[mcp_servers.webtile-scrape]\ncommand = \"" + command + "\"\nargs = [\"mcp\"]\n"
	case "opencode":
		return `{"mcp":{"servers":{"webtile-scrape":{"type":"local","command":["` + command + `","mcp"]}}}}`
	default:
		return `{"mcpServers":{"webtile-scrape":{"command":"` + command + `","args":["mcp"]}}}`
	}
}

// setupWriteFile writes content at path and creates its folders.
func setupWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// setupWriteState sets the registration of the named tool: 1 writes a webtile-scrape entry that runs the fixture binary into
// the configuration file that setup reads, 0 removes the file, and corrupt writes a file that is not valid. The state file
// that the fake tool reads is set to match, so that its add and remove answer as the real tool would.
func setupWriteState(t *testing.T, f setupFixture, name, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "state-"+name), []byte(state+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := setupUserConfigPath(f, name)
	switch state {
	case "1":
		setupWriteFile(t, path, setupEntryFor(name, f.exe))
	case "corrupt":
		setupWriteFile(t, path, "{ this is [ not valid = SECRET-TOKEN\n")
	default:
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// setupWriteFolder makes the named tool hold a webtile-scrape entry in the caller's folder, as a project entry does. Claude Code
// keeps it in .mcp.json, Codex in .codex/config.toml, and Pi in .pi/mcp.json.
func setupWriteFolder(t *testing.T, f setupFixture, name string) {
	t.Helper()
	switch name {
	case "claude":
		setupWriteFile(t, filepath.Join(f.project, ".mcp.json"), setupEntryFor(name, f.exe))
	case "codex":
		setupWriteFile(t, filepath.Join(f.project, ".codex", "config.toml"), setupEntryFor(name, f.exe))
	case "pi":
		setupWriteFile(t, filepath.Join(f.project, ".pi", "mcp.json"), setupEntryFor(name, f.exe))
	default:
		t.Fatalf("no project entry for %s", name)
	}
}

// setupSetFlag creates the flag file that the named fake tool reads: "exists" makes its add report that the server already
// exists, and "gone" makes its remove report that the server is missing.
func setupSetFlag(t *testing.T, f setupFixture, name, flag string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, flag+"-"+name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeCallPattern matches the folder record that the fake tools append to each call.
var fakeCallPattern = regexp.MustCompile(`\[cwd:([^\]]*)\] \[folder:([^\]]*)\]$`)

// isolatedCallDirs returns every distinct working directory recorded by the fake tools other than the caller's folder.
func (f setupFixture) isolatedCallDirs() []string {
	f.t.Helper()
	seen := make(map[string]bool)
	var dirs []string
	for _, line := range f.calls() {
		m := fakeCallPattern.FindStringSubmatch(line)
		if m == nil {
			f.t.Fatalf("call has no folder record: %q", line)
		}
		cwd := m[1]
		if cwd == f.project || seen[cwd] {
			continue
		}
		seen[cwd] = true
		dirs = append(dirs, cwd)
	}
	return dirs
}

// assertManagedCallsRanInEmptyFolder fails the test unless every add, remove and check ran in an empty setup folder under
// the fixture's cache directory. The one check that runs in the caller's folder is the look for a server in another scope:
// it may run there, but an add or a remove may not.
func (f setupFixture) assertManagedCallsRanInEmptyFolder() {
	f.t.Helper()
	wantParent := filepath.Join(f.cache, "webtile", "scrape")
	for _, line := range f.calls() {
		m := fakeCallPattern.FindStringSubmatch(line)
		if m == nil {
			f.t.Fatalf("call has no folder record: %q", line)
		}
		cwd, where := m[1], m[2]
		if cwd == f.project {
			if strings.Contains(line, "[add]") || strings.Contains(line, "[remove]") {
				f.t.Fatalf("an add or remove ran in the caller's folder: %q", line)
			}
			continue
		}
		if filepath.Dir(cwd) != wantParent || !strings.HasPrefix(filepath.Base(cwd), "setup-") || where != "empty" {
			f.t.Fatalf("call ran in %q (%s), want an empty setup-* folder under %q: %q", cwd, where, wantParent, line)
		}
	}
}

// setupScopeCase describes one tool that can hold a webtile-scrape entry in the caller's folder. folderScope is the scope
// that the note names for such an entry.
type setupScopeCase struct {
	tool        string
	label       string
	folderScope string
}

// setupScopeCases are the tools that can hold a webtile-scrape entry in the caller's folder.
var setupScopeCases = []setupScopeCase{
	{tool: "claude", label: "Claude Code (claude)", folderScope: "project"},
	{tool: "pi", label: "Pi (pi)", folderScope: "project"},
	{tool: "codex", label: "Codex CLI (codex)", folderScope: "project"},
}

// TestSetupScopeEntries covers a webtile-scrape server in the managed scope only, in the caller's folder only, and in both.
// Setup adds only when the managed scope is empty, undo removes only the managed entry, a re-run changes nothing, and
// every add and remove runs in an empty setup folder.
func TestSetupScopeEntries(t *testing.T) {
	for _, c := range setupScopeCases {
		t.Run(c.tool+"/managed scope only", func(t *testing.T) {
			f := newSetupFixture(t, c.tool)
			setupWriteState(t, f, c.tool, "1")
			env := f.env()

			code, stdout, stderr := f.run(env, "--harness", c.tool, "--yes")
			if code != 0 {
				t.Fatalf("setup exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[add]"); len(got) != 0 {
				t.Fatalf("setup added although the managed scope has the server: %q", got)
			}
			if !strings.Contains(stdout, c.label+": already added, not touched\n") {
				t.Fatalf("stdout does not report already added:\n%s", stdout)
			}

			code, stdout, stderr = f.run(env, "--harness", c.tool, "--undo", "--yes")
			if code != 0 {
				t.Fatalf("undo exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[remove]"); len(got) != 1 {
				t.Fatalf("remove calls = %q, want one", got)
			}
			if !strings.Contains(stdout, c.label+": removed\n") {
				t.Fatalf("undo stdout does not report the removal:\n%s", stdout)
			}

			code, stdout, _ = f.run(env, "--harness", c.tool, "--undo", "--yes")
			if code != 0 {
				t.Fatalf("second undo exit code = %d", code)
			}
			if got := f.callsContaining("[remove]"); len(got) != 1 {
				t.Fatalf("second undo ran remove again: %q", got)
			}
			if !strings.Contains(stdout, c.label+": not added, nothing to remove\n") {
				t.Fatalf("second undo stdout:\n%s", stdout)
			}
			f.assertManagedCallsRanInEmptyFolder()
		})

		t.Run(c.tool+"/caller folder only", func(t *testing.T) {
			f := newSetupFixture(t, c.tool)
			setupWriteFolder(t, f, c.tool)
			note := scopeNote([]string{c.folderScope})
			env := f.env()

			code, stdout, stderr := f.run(env, "--harness", c.tool, "--yes")
			if code != 0 {
				t.Fatalf("setup exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[add]"); len(got) != 1 {
				t.Fatalf("add calls = %q, want one", got)
			}
			if !strings.Contains(stdout, c.label+": add ("+note+")\n") || !strings.Contains(stdout, c.label+": added\n") {
				t.Fatalf("setup stdout does not add with the scope note:\n%s", stdout)
			}

			undoNote := note
			code, stdout, stderr = f.run(env, "--harness", c.tool, "--undo", "--yes")
			if code != 0 {
				t.Fatalf("undo exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[remove]"); len(got) != 1 {
				t.Fatalf("remove calls = %q, want one", got)
			}
			undoPlan := c.label + ": remove"
			if undoNote != "" {
				undoPlan += " (" + undoNote + ")"
			}
			if !strings.Contains(stdout, undoPlan+"\n") || !strings.Contains(stdout, c.label+": removed\n") {
				t.Fatalf("undo stdout does not remove the managed entry:\n%s", stdout)
			}

			code, stdout, _ = f.run(env, "--harness", c.tool, "--undo", "--yes")
			if code != 0 {
				t.Fatalf("second undo exit code = %d", code)
			}
			if got := f.callsContaining("[remove]"); len(got) != 1 {
				t.Fatalf("second undo ran remove again: %q", got)
			}
			if !strings.Contains(stdout, c.label+": not added, nothing to remove; "+note+"\n") {
				t.Fatalf("second undo does not keep the folder entry in view:\n%s", stdout)
			}
			f.assertManagedCallsRanInEmptyFolder()
		})

		t.Run(c.tool+"/both scopes", func(t *testing.T) {
			f := newSetupFixture(t, c.tool)
			setupWriteState(t, f, c.tool, "1")
			setupWriteFolder(t, f, c.tool)
			note := scopeNote([]string{c.folderScope})
			env := f.env()

			bothLine := c.label + ": already added, not touched; " + note
			code, stdout, stderr := f.run(env, "--harness", c.tool, "--yes")
			if code != 0 {
				t.Fatalf("setup exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[add]"); len(got) != 0 {
				t.Fatalf("setup added a second entry: %q", got)
			}
			if !strings.Contains(stdout, bothLine+"\n") {
				t.Fatalf("stdout does not report already added:\n%s", stdout)
			}

			// A re-run after the first setup is a no-op with exit 0.
			code, stdout, stderr = f.run(env, "--harness", c.tool, "--yes")
			if code != 0 {
				t.Fatalf("re-run exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[add]"); len(got) != 0 {
				t.Fatalf("re-run added an entry: %q", got)
			}
			if !strings.Contains(stdout, "nothing to change\n") {
				t.Fatalf("re-run stdout does not say nothing to change:\n%s", stdout)
			}

			undoPlan := c.label + ": remove (" + note + ")"
			code, stdout, stderr = f.run(env, "--harness", c.tool, "--undo", "--yes")
			if code != 0 {
				t.Fatalf("undo exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[remove]"); len(got) != 1 {
				t.Fatalf("remove calls = %q, want one", got)
			}
			if !strings.Contains(stdout, undoPlan+"\n") || !strings.Contains(stdout, c.label+": removed\n") {
				t.Fatalf("undo stdout does not remove the managed entry:\n%s", stdout)
			}

			code, stdout, _ = f.run(env, "--harness", c.tool, "--undo", "--yes")
			if code != 0 {
				t.Fatalf("second undo exit code = %d", code)
			}
			if got := f.callsContaining("[remove]"); len(got) != 1 {
				t.Fatalf("second undo removed the folder entry: %q", got)
			}
			if !strings.Contains(stdout, c.label+": not added, nothing to remove; "+note+"\n") {
				t.Fatalf("second undo does not keep the folder entry in view:\n%s", stdout)
			}
			f.assertManagedCallsRanInEmptyFolder()
		})
	}
}

// TestSetupAddOfExistingEntryIsAlreadyAdded covers a tool whose add says the server already exists in the managed scope,
// although setup's check found none: the add counts as already added, not as a failure.
func TestSetupAddOfExistingEntryIsAlreadyAdded(t *testing.T) {
	f := newSetupFixture(t, "claude")
	setupSetFlag(t, f, "claude", "exists")

	code, stdout, stderr := f.run(f.env(), "--harness", "claude", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if got := f.callsContaining("[add]"); len(got) != 1 {
		t.Fatalf("add calls = %q, want one", got)
	}
	if !strings.Contains(stdout, "Claude Code (claude): already added, not touched\n") {
		t.Fatalf("stdout does not report already added:\n%s", stdout)
	}
	if strings.Contains(stdout, "Claude Code (claude): added\n") {
		t.Fatalf("stdout reports an add that did not happen:\n%s", stdout)
	}
}

// TestSetupRemoveOfMissingEntryIsNotRemoved covers a tool whose remove says the server is not in the managed scope,
// although setup's check found it: the remove counts as not added and undo does not print removed.
func TestSetupRemoveOfMissingEntryIsNotRemoved(t *testing.T) {
	for _, c := range setupScopeCases {
		t.Run(c.tool, func(t *testing.T) {
			f := newSetupFixture(t, c.tool)
			setupWriteState(t, f, c.tool, "1")
			setupSetFlag(t, f, c.tool, "gone")

			code, stdout, stderr := f.run(f.env(), "--harness", c.tool, "--undo", "--yes")
			if code != 0 {
				t.Fatalf("undo exit code = %d (stderr %q)", code, stderr)
			}
			if got := f.callsContaining("[remove]"); len(got) != 1 {
				t.Fatalf("remove calls = %q, want one", got)
			}
			if !strings.Contains(stdout, c.label+": not added, nothing to remove\n") {
				t.Fatalf("stdout does not report not added:\n%s", stdout)
			}
			if strings.Contains(stdout, c.label+": removed") {
				t.Fatalf("undo printed removed for a server that was not there:\n%s", stdout)
			}
		})
	}
}

func TestSetupPiUnreadableConfigIsNotAddedBlind(t *testing.T) {
	f := newSetupFixture(t, "pi")
	setupWriteState(t, f, "pi", "corrupt")

	code, stdout, _ := f.run(f.env(), "--harness", "pi", "--yes")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if got := f.callsContaining("[add]"); len(got) != 0 {
		t.Fatalf("pi was changed on an unreadable configuration: %q", got)
	}
	if !strings.Contains(stdout, "Pi (pi): failed, could not read pi's configuration: ") || !strings.Contains(stdout, "is not valid JSON") {
		t.Fatalf("stdout does not refuse the unreadable file:\n%s", stdout)
	}
	if strings.Contains(stdout, "SECRET-TOKEN") {
		t.Fatalf("stdout quotes the file:\n%s", stdout)
	}
}

func TestSetupGrokUnreadableConfigIsNotAddedBlind(t *testing.T) {
	f := newSetupFixture(t, "grok")
	setupWriteState(t, f, "grok", "corrupt")

	code, stdout, _ := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if got := f.callsContaining("[add]"); len(got) != 0 {
		t.Fatalf("grok was changed on an unreadable configuration: %q", got)
	}
	if !strings.Contains(stdout, "Grok Build (grok): failed, could not read grok's configuration: ") || !strings.Contains(stdout, "is not valid TOML") {
		t.Fatalf("stdout does not say the configuration is unreadable:\n%s", stdout)
	}
}

func TestSetupInterruptIsNotATimeout(t *testing.T) {
	f := newSetupFixture(t, "claude")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout, stderr bytes.Buffer
	code := executeSetup(ctx, []string{"--harness", "claude", "--yes"}, f.env(), &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "claude was interrupted") {
		t.Fatalf("stderr does not report the interrupt:\n%s", stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "did not answer") {
		t.Fatalf("an interrupt was reported as a timeout:\n%s%s", stdout.String(), stderr.String())
	}
	if got := f.callsContaining("[add]"); len(got) != 0 {
		t.Fatalf("setup ran an add after the interrupt: %q", got)
	}
}

func TestSetupNoTerminalHintIsRunnable(t *testing.T) {
	t.Run("absolute path without harness omits --harness", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		code, stdout, _ := f.run(f.env())
		if code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		want := "No terminal to answer on, so nothing was changed. Run: '" + f.exe + "' setup --yes\n"
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout does not contain %q:\n%s", want, stdout)
		}
	})

	t.Run("bare name without harness omits --harness", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		if err := os.Symlink(f.exe, filepath.Join(f.bin, "webtile-scrape")); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := f.run(f.env())
		if code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		want := "No terminal to answer on, so nothing was changed. Run: webtile-scrape setup --yes\n"
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout does not contain %q:\n%s", want, stdout)
		}
	})

	t.Run("absolute path repeats --harness pi", func(t *testing.T) {
		f := newSetupFixture(t, "pi")
		code, stdout, _ := f.run(f.env(), "--harness", "pi")
		if code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		want := "No terminal to answer on, so nothing was changed. Run: '" + f.exe + "' setup --harness 'pi' --yes\n"
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout does not contain %q:\n%s", want, stdout)
		}
	})

	t.Run("bare name repeats --harness pi", func(t *testing.T) {
		f := newSetupFixture(t, "pi")
		if err := os.Symlink(f.exe, filepath.Join(f.bin, "webtile-scrape")); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := f.run(f.env(), "--harness", "pi")
		if code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		want := "No terminal to answer on, so nothing was changed. Run: webtile-scrape setup --harness 'pi' --yes\n"
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout does not contain %q:\n%s", want, stdout)
		}
	})

	t.Run("undo hint keeps the absolute path and --harness list", func(t *testing.T) {
		f := newSetupFixture(t, "claude", "pi")
		setupWriteState(t, f, "claude", "1")
		setupWriteState(t, f, "pi", "1")
		code, stdout, _ := f.run(f.env(), "--undo", "--harness", "claude,pi")
		if code != 0 {
			t.Fatalf("exit code = %d", code)
		}
		want := "No terminal to answer on, so nothing was changed. Run: '" + f.exe + "' setup --undo --harness 'claude,pi' --yes\n"
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout does not contain %q:\n%s", want, stdout)
		}
	})
}

// setupShellPaths are paths that a POSIX shell would expand, split or end early if they were quoted wrongly.
var setupShellPaths = []struct {
	name string
	path string
}{
	{name: "space", path: "/opt/my tools/webtile-scrape"},
	{name: "dollar", path: "/opt/$HOME/webtile-scrape"},
	{name: "backtick", path: "/opt/`id`/webtile-scrape"},
	{name: "single quote", path: "/opt/o'brien/webtile-scrape"},
	{name: "double quote and backslash", path: `/opt/"x"\y/webtile-scrape`},
}

func TestSetupRerunHintTable(t *testing.T) {
	tests := []struct {
		name    string
		command string
		undo    bool
		harness string
		skill   string
		goos    string
		want    string
		wantOK  bool
	}{
		// --skill is repeated only when it is not the default user scope.
		{name: "linux bare user skill", command: setupBareCommand, skill: skillScopeUser, goos: "linux", want: "webtile-scrape setup --yes", wantOK: true},
		{name: "linux bare project skill undo harness", command: setupBareCommand, undo: true, harness: "claude", skill: skillScopeProject, goos: "linux", want: "webtile-scrape setup --undo --harness 'claude' --skill project --yes", wantOK: true},
		{name: "windows path skill off", command: `C:\Program Files\webtile-scrape\webtile-scrape.exe`, skill: skillScopeOff, goos: "windows", want: `& "C:\Program Files\webtile-scrape\webtile-scrape.exe" setup --skill off --yes`, wantOK: true},

		// POSIX bare command
		{name: "linux bare setup", command: setupBareCommand, goos: "linux", want: "webtile-scrape setup --yes", wantOK: true},
		{name: "linux bare undo", command: setupBareCommand, undo: true, goos: "linux", want: "webtile-scrape setup --undo --yes", wantOK: true},
		{name: "linux bare single harness", command: setupBareCommand, harness: "pi", goos: "linux", want: "webtile-scrape setup --harness 'pi' --yes", wantOK: true},
		{name: "linux bare multi harness", command: setupBareCommand, harness: "claude,pi", goos: "linux", want: "webtile-scrape setup --harness 'claude,pi' --yes", wantOK: true},
		{name: "linux bare undo multi harness", command: setupBareCommand, undo: true, harness: "claude,pi", goos: "linux", want: "webtile-scrape setup --undo --harness 'claude,pi' --yes", wantOK: true},
		{name: "darwin bare harness with space", command: setupBareCommand, harness: "claude, codex", goos: "darwin", want: "webtile-scrape setup --harness 'claude, codex' --yes", wantOK: true},

		// POSIX absolute paths and special characters
		{name: "linux path space", command: "/opt/my tools/webtile-scrape", goos: "linux", want: "'/opt/my tools/webtile-scrape' setup --yes", wantOK: true},
		{name: "linux path dollar", command: "/opt/$HOME/webtile-scrape", goos: "linux", want: "'/opt/$HOME/webtile-scrape' setup --yes", wantOK: true},
		{name: "linux path backtick", command: "/opt/`id`/webtile-scrape", goos: "linux", want: "'/opt/`id`/webtile-scrape' setup --yes", wantOK: true},
		{name: "linux path single quote", command: "/opt/o'brien/webtile-scrape", goos: "linux", want: `'/opt/o'\''brien/webtile-scrape' setup --yes`, wantOK: true},
		{name: "linux path double quote and backslash", command: `/opt/"x"\y/webtile-scrape`, goos: "linux", want: `'/opt/"x"\y/webtile-scrape' setup --yes`, wantOK: true},
		{name: "darwin path with space and harness", command: "/Applications/My Tools/webtile-scrape", harness: "claude,pi", goos: "darwin", want: "'/Applications/My Tools/webtile-scrape' setup --harness 'claude,pi' --yes", wantOK: true},
		{name: "linux path single quote undo harness", command: "/opt/o'brien/webtile-scrape", undo: true, harness: "claude,pi", goos: "linux", want: `'/opt/o'\''brien/webtile-scrape' setup --undo --harness 'claude,pi' --yes`, wantOK: true},
		{name: "linux synthetic harness special chars", command: "/opt/webtile-scrape", harness: "a'b $HOME `id` \"x\"", goos: "linux", want: `'/opt/webtile-scrape' setup --harness 'a'\''b $HOME ` + "`id`" + ` "x"' --yes`, wantOK: true},

		// Windows bare command
		{name: "windows bare setup", command: setupBareCommand, goos: "windows", want: "webtile-scrape setup --yes", wantOK: true},
		{name: "windows bare undo", command: setupBareCommand, undo: true, goos: "windows", want: "webtile-scrape setup --undo --yes", wantOK: true},
		{name: "windows bare single harness", command: setupBareCommand, harness: "pi", goos: "windows", want: `webtile-scrape setup --harness "pi" --yes`, wantOK: true},
		{name: "windows bare multi harness", command: setupBareCommand, harness: "claude,pi", goos: "windows", want: `webtile-scrape setup --harness "claude,pi" --yes`, wantOK: true},
		{name: "windows bare undo multi harness", command: setupBareCommand, undo: true, harness: "claude,pi", goos: "windows", want: `webtile-scrape setup --undo --harness "claude,pi" --yes`, wantOK: true},
		{name: "windows bare harness with space", command: setupBareCommand, harness: "claude, codex", goos: "windows", want: `webtile-scrape setup --harness "claude, codex" --yes`, wantOK: true},

		// Windows absolute paths (PowerShell call form)
		{name: "windows local programs setup", command: `C:\Users\me\AppData\Local\Programs\webtile-scrape\webtile-scrape.exe`, goos: "windows", want: `& "C:\Users\me\AppData\Local\Programs\webtile-scrape\webtile-scrape.exe" setup --yes`, wantOK: true},
		{name: "windows local programs undo", command: `C:\Users\me\AppData\Local\Programs\webtile-scrape\webtile-scrape.exe`, undo: true, goos: "windows", want: `& "C:\Users\me\AppData\Local\Programs\webtile-scrape\webtile-scrape.exe" setup --undo --yes`, wantOK: true},
		{name: "windows path with spaces", command: `C:\Program Files\webtile-scrape\webtile-scrape.exe`, goos: "windows", want: `& "C:\Program Files\webtile-scrape\webtile-scrape.exe" setup --yes`, wantOK: true},
		{name: "windows path with spaces single harness", command: `C:\Program Files\webtile-scrape\webtile-scrape.exe`, harness: "pi", goos: "windows", want: `& "C:\Program Files\webtile-scrape\webtile-scrape.exe" setup --harness "pi" --yes`, wantOK: true},
		{name: "windows path with spaces multi harness", command: `C:\Program Files\webtile-scrape\webtile-scrape.exe`, harness: "claude,pi", goos: "windows", want: `& "C:\Program Files\webtile-scrape\webtile-scrape.exe" setup --harness "claude,pi" --yes`, wantOK: true},
		{name: "windows path with spaces undo multi harness", command: `C:\Program Files\webtile-scrape\webtile-scrape.exe`, undo: true, harness: "claude,pi", goos: "windows", want: `& "C:\Program Files\webtile-scrape\webtile-scrape.exe" setup --undo --harness "claude,pi" --yes`, wantOK: true},
		{name: "windows path with single quote", command: `C:\Users\O'Brien\webtile-scrape.exe`, harness: "claude,pi", goos: "windows", want: `& "C:\Users\O'Brien\webtile-scrape.exe" setup --harness "claude,pi" --yes`, wantOK: true},
		{name: "windows path with double quote refused", command: `C:\a"b\webtile-scrape.exe`, goos: "windows", want: "", wantOK: false},
		{name: "windows path with double quote and harness refused", command: `C:\a"b\webtile-scrape.exe`, undo: true, harness: "claude,pi", goos: "windows", want: "", wantOK: false},
		{name: "windows harness with double quote refused", command: `C:\Program Files\webtile-scrape\webtile-scrape.exe`, harness: `clau"de`, goos: "windows", want: "", wantOK: false},
		{name: "windows bare with double quote harness refused", command: setupBareCommand, harness: `clau"de`, goos: "windows", want: "", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := setupRerunHint(tt.command, tt.undo, tt.harness, tt.skill, tt.goos)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("setupRerunHint(%q, undo=%v, harness=%q, skill=%q, %q) = %q, %v; want %q, %v",
					tt.command, tt.undo, tt.harness, tt.skill, tt.goos, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestSetupNoTerminalHintWindowsFallback(t *testing.T) {
	t.Run("path with double quote keeps setup --yes", func(t *testing.T) {
		msg := setupNoTerminalHint(`C:\a"b\webtile-scrape.exe`, false, "", "", "windows")
		if !strings.Contains(msg, "cannot quote") || !strings.Contains(msg, "setup --yes") {
			t.Fatalf("no-hint message = %q", msg)
		}
	})

	t.Run("path with double quote repeats --undo and --harness", func(t *testing.T) {
		msg := setupNoTerminalHint(`C:\a"b\webtile-scrape.exe`, true, "claude,pi", "", "windows")
		wantArgs := `setup --undo --harness "claude,pi" --yes`
		if !strings.Contains(msg, "cannot quote") || !strings.Contains(msg, wantArgs) {
			t.Fatalf("no-hint message = %q, want %q", msg, wantArgs)
		}
	})

	t.Run("harness with double quote falls back cleanly", func(t *testing.T) {
		msg := setupNoTerminalHint(`C:\Program Files\webtile-scrape\webtile-scrape.exe`, false, `clau"de`, "", "windows")
		if !strings.Contains(msg, "cannot quote") || !strings.Contains(msg, "--yes") || strings.Contains(msg, `clau"de`) {
			t.Fatalf("no-hint message = %q", msg)
		}
	})
}

// TestSetupRerunHintRoundTripsThroughSh runs the full POSIX hint through sh and checks that the shell reads back the
// command path and every argument (including --harness) unchanged.
func TestSetupRerunHintRoundTripsThroughSh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the POSIX shell round trip needs sh")
	}
	harnesses := []struct {
		name  string
		value string
	}{
		{name: "no harness", value: ""},
		{name: "multi harness", value: "claude,pi"},
		{name: "special harness", value: "claude, $HOME `id` o'brien"},
	}
	for _, tt := range setupShellPaths {
		for _, h := range harnesses {
			t.Run(tt.name+"/"+h.name, func(t *testing.T) {
				hint, ok := setupRerunHint(tt.path, true, h.value, "", "linux")
				if !ok {
					t.Fatalf("setupRerunHint(%q, %q) has no hint", tt.path, h.value)
				}
				// The hint goes into a script file, and sh runs that file, so that no command string is built for a shell.
				script := filepath.Join(t.TempDir(), "hint.sh")
				body := "set -- " + hint + "\nprintf '%s\\0' \"$@\"\n"
				if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				out, err := exec.Command("sh", script).Output() //nolint:gosec // G204: script is a file that this test wrote under t.TempDir; sh runs it and no input reaches a command line.
				if err != nil {
					t.Fatalf("sh could not read %q: %v", hint, err)
				}
				gotArgs := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
				wantArgs := []string{tt.path, "setup", "--undo"}
				if h.value != "" {
					wantArgs = append(wantArgs, "--harness", h.value)
				}
				wantArgs = append(wantArgs, "--yes")
				if !slices.Equal(gotArgs, wantArgs) {
					t.Fatalf("sh parsed %q into %q, want %q", hint, gotArgs, wantArgs)
				}
			})
		}
	}
}

func TestSetupIsolatedFolderUnderCacheDirNotTmpdir(t *testing.T) {
	t.Run("isolated folder sits under userCacheDir/webtile-scrape even when TMPDIR differs", func(t *testing.T) {
		f := newSetupFixture(t, "claude", "codex")
		otherTmp := filepath.Join(f.dir, "other-tmp")
		if err := os.MkdirAll(otherTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		otherTmp, err := filepath.EvalSymlinks(otherTmp)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", otherTmp)

		code, _, stderr := f.run(f.env(), "--harness", "claude,codex", "--yes")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}

		wantParent := filepath.Join(f.cache, "webtile", "scrape")
		dirs := f.isolatedCallDirs()
		if len(dirs) == 0 {
			t.Fatalf("fake tools recorded no isolated folder call; calls = %q", f.calls())
		}
		for _, cwd := range dirs {
			if filepath.Dir(cwd) != wantParent {
				t.Fatalf("isolated folder %q has parent %q, want %q (TMPDIR was %q)", cwd, filepath.Dir(cwd), wantParent, otherTmp)
			}
			if !strings.HasPrefix(filepath.Base(cwd), "setup-") {
				t.Fatalf("isolated folder %q does not start with setup-", cwd)
			}
			if strings.HasPrefix(cwd, otherTmp+string(os.PathSeparator)) {
				t.Fatalf("isolated folder %q was created under TMPDIR %q", cwd, otherTmp)
			}
		}

		tmpEntries, err := os.ReadDir(otherTmp)
		if err != nil {
			t.Fatal(err)
		}
		if len(tmpEntries) != 0 {
			t.Fatalf("TMPDIR %q was written to: %v", otherTmp, tmpEntries)
		}

		info, err := os.Stat(wantParent)
		if err != nil {
			t.Fatalf("cache parent %q does not exist: %v", wantParent, err)
		}
		if !info.IsDir() {
			t.Fatalf("cache parent %q is not a directory", wantParent)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("cache parent %q permissions = %o, want 700", wantParent, info.Mode().Perm())
		}
	})

	t.Run("userCacheDir error fails setup", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		env := f.env()
		env.userCacheDir = func() (string, error) {
			return "", errors.New("cache dir unavailable")
		}
		code, _, stderr := f.run(env, "--harness", "claude", "--yes")
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr, "cannot create an empty folder") || !strings.Contains(stderr, "cache dir unavailable") {
			t.Fatalf("stderr = %q", stderr)
		}
	})

	t.Run("nil userCacheDir falls back to os.UserCacheDir", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		cache := filepath.Join(base, "cache")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cache, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("XDG_CACHE_HOME", cache)
		t.Setenv("LOCALAPPDATA", cache)

		wantCache, err := os.UserCacheDir()
		if err != nil {
			t.Fatalf("os.UserCacheDir(): %v", err)
		}
		isolated, err := createSetupFolder(setupEnv{})
		if err != nil {
			t.Fatalf("createSetupFolder(): %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(isolated) })

		wantParent := filepath.Join(wantCache, "webtile", "scrape")
		if filepath.Dir(isolated) != wantParent {
			t.Fatalf("createSetupFolder() = %q, parent = %q, want %q", isolated, filepath.Dir(isolated), wantParent)
		}
		if !strings.HasPrefix(filepath.Base(isolated), "setup-") {
			t.Fatalf("createSetupFolder() base = %q, want setup- prefix", filepath.Base(isolated))
		}
	})
}

func TestSetupRemovesIsolatedFolderAfterRun(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		failAdd  bool
		noCalls  bool
		wantCode int
	}{
		{name: "yes run", args: []string{"--harness", "claude", "--yes"}, wantCode: 0},
		{name: "no terminal", args: []string{"--harness", "claude"}, noCalls: true, wantCode: 0},
		{name: "failed tool", args: []string{"--harness", "claude", "--yes"}, failAdd: true, wantCode: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t, "claude")
			if tt.failAdd {
				f.failOn("claude", "mcp add")
			}

			code, _, stderr := f.run(f.env(), tt.args...)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, stderr)
			}
			if strings.Contains(stderr, "could not remove the folder") {
				t.Fatalf("stderr reported folder removal failure: %q", stderr)
			}

			dirs := f.isolatedCallDirs()
			if len(dirs) == 0 && !tt.noCalls {
				t.Fatalf("fake tool recorded no isolated folder call; calls = %q", f.calls())
			}
			if len(dirs) != 0 && tt.noCalls {
				t.Fatalf("a run that only plans ran tool commands: %q", f.calls())
			}
			for _, dir := range dirs {
				if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("isolated folder %q still exists after setup returned (stat err = %v)", dir, err)
				}
			}

			parent := filepath.Join(f.cache, "webtile", "scrape")
			entries, err := os.ReadDir(parent)
			if err != nil {
				t.Fatalf("ReadDir(%q): %v", parent, err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "setup-") {
					t.Fatalf("leftover setup folder %q remains in %q", e.Name(), parent)
				}
			}
			if len(entries) != 0 {
				t.Fatalf("unexpected leftover entries in %q: %v", parent, entries)
			}
		})
	}
}

// TestSetupOpencodeDualInstallContract verifies the shared opencode dual-install registration contract:
// active 2.x is a hard gate (restoring snapshotted configs on failure), legacy/failing secondary copies
// emit non-fatal ANSI-free notes without rolling back, active 1.x skips cleanly, and snapshot/restore
// covers .opencode/opencode.json{,c} while ignoring relative XDG_CONFIG_HOME.
func TestSetupOpencodeDualInstallContract(t *testing.T) {
	t.Run("active 2.x with stale secondary 1.x succeeds and warns without running debug config on 1.x", func(t *testing.T) {
		f := newSetupFixture(t, "opencode")
		t.Setenv("FAKE_OPENCODE_VERSION", "opencode v2.5.1")
		cfg := filepath.Join(f.home, ".config", "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte(`{"provider":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_OPENCODE_CONFIG", cfg)

		staleLog := filepath.Join(f.dir, "stale-calls.log")
		staleCopy := filepath.Join(f.home, ".bun", "bin", "opencode")
		if err := os.MkdirAll(filepath.Dir(staleCopy), 0o750); err != nil {
			t.Fatal(err)
		}
		staleScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\ncase \"$1\" in --version) echo 1.14.28; exit 0 ;; esac\necho 'should not run debug config on 1.x' >&2\nexit 99\n", staleLog)
		if err := os.WriteFile(staleCopy, []byte(staleScript), 0o755); err != nil { //nolint:gosec // G306: a fake tool must be executable.
			t.Fatal(err)
		}

		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "opencode")
		if code != 0 {
			t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, "\x1b") {
			t.Fatalf("output contains ANSI escapes:\nstdout=%q\nstderr=%q", stdout, stderr)
		}
		gotCfg, err := os.ReadFile(cfg) //nolint:gosec // G304: the test's own file.
		if err != nil || !strings.Contains(string(gotCfg), `"webtile-scrape"`) {
			t.Fatalf("opencode config was rolled back or missing server: %q (err=%v)", gotCfg, err)
		}
		staleCalls, err := os.ReadFile(staleLog) //nolint:gosec // G304: the test's own file.
		if err != nil {
			t.Fatalf("read stale log: %v", err)
		}
		if strings.TrimSpace(string(staleCalls)) != "--version" {
			t.Fatalf("stale 1.x calls = %q, want only --version (never debug config)", string(staleCalls))
		}
		for _, want := range []string{
			"opencode (opencode): added\n",
			"    note: older opencode 1.14.28 at " + staleCopy + " cannot read opencode 2.x config (opencode v2.5.1 at ",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("stdout missing %q:\n%s", want, stdout)
			}
		}
		if strings.Contains(stdout, "opencode opencode ") {
			t.Fatalf("stdout duplicated opencode prefix:\n%s", stdout)
		}
	})

	t.Run("active 1.x with secondary 2.x skips cleanly and leaves config untouched", func(t *testing.T) {
		f := newSetupFixture(t, "opencode")
		t.Setenv("FAKE_OPENCODE_VERSION", "1.14.28")
		cfg := filepath.Join(f.home, ".config", "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		const original = `{"mcp":{"existing":{"type":"local","command":["echo"]}}}`
		if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		secCopy := filepath.Join(f.home, ".opencode", "bin", "opencode")
		if err := os.MkdirAll(filepath.Dir(secCopy), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(secCopy, []byte("#!/bin/sh\necho 'opencode v2.5.1'\nexit 0\n"), 0o755); err != nil { //nolint:gosec // G306: a fake tool must be executable.
			t.Fatal(err)
		}

		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "opencode")
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if strings.Contains(stdout, "opencode (opencode): added") {
			t.Fatalf("active 1.x must never report added:\n%s", stdout)
		}
		if !strings.Contains(stdout, "opencode (opencode): skipped, opencode 1.14.28 is older than 2.3") {
			t.Fatalf("stdout missing skip message:\n%s", stdout)
		}
		if got, err := os.ReadFile(cfg); err != nil || string(got) != original { //nolint:gosec // G304: the test's own file.
			t.Fatalf("config modified when active 1.x skipped: got=%q err=%v", got, err)
		}
	})

	t.Run("active 2.x verification failure with ANSI stderr or omitted server restores config and exits 1", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			envKey   string
			envVal   string
			wantText string
		}{
			{
				name:     "ANSI debug config error",
				envKey:   "FAKE_OPENCODE_REJECT",
				envVal:   "\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid\n\x1b[33mBad schema\x1b[0m",
				wantText: "Error: Config file is invalid; Bad schema",
			},
			{
				name:     "server omitted from debug config",
				envKey:   "FAKE_OPENCODE_OMIT",
				envVal:   "1",
				wantText: "does not see webtile-scrape in the opencode config",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newSetupFixture(t, "opencode")
				t.Setenv("FAKE_OPENCODE_VERSION", "opencode v2.5.1")
				t.Setenv(tc.envKey, tc.envVal)
				cfg := filepath.Join(f.home, ".config", "opencode", "opencode.json")
				if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
					t.Fatal(err)
				}
				const original = `{"provider":{}}`
				if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("FAKE_OPENCODE_CONFIG", cfg)

				code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "opencode")
				if code != 1 {
					t.Fatalf("exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
				}
				if strings.Contains(stdout, "opencode (opencode): added") {
					t.Fatalf("failed active opencode must never report added:\n%s", stdout)
				}
				if strings.Contains(stdout+stderr, "\x1b") {
					t.Fatalf("output contains ANSI escapes:\nstdout=%q\nstderr=%q", stdout, stderr)
				}
				if !strings.Contains(stderr, tc.wantText) || !strings.Contains(stderr, "restored the previous opencode config") {
					t.Fatalf("stderr missing %q or restore note: %q", tc.wantText, stderr)
				}
				if got, err := os.ReadFile(cfg); err != nil || string(got) != original { //nolint:gosec // G304: the test's own file.
					t.Fatalf("config after rollback = %q, %v; want %q", got, err, original)
				}
			})
		}
	})

	t.Run("dual 2.x binaries emit zero warnings when both pass and non-fatal note when secondary fails", func(t *testing.T) {
		t.Run("both pass", func(t *testing.T) {
			f := newSetupFixture(t, "opencode")
			t.Setenv("FAKE_OPENCODE_VERSION", "opencode v2.5.1")
			secDir := filepath.Join(f.dir, "extra-bin")
			if err := os.MkdirAll(secDir, 0o750); err != nil {
				t.Fatal(err)
			}
			secCopy := filepath.Join(secDir, "opencode")
			secScript := "#!/bin/sh\ncase \"$1\" in --version) echo 'opencode v2.5.0'; exit 0 ;; debug) echo '[{\"type\":\"document\",\"path\":\"x\",\"info\":{\"mcp\":{\"servers\":{\"webtile-scrape\":{\"type\":\"local\"}}}}}]'; exit 0 ;; esac\nexit 2\n"
			if err := os.WriteFile(secCopy, []byte(secScript), 0o755); err != nil { //nolint:gosec // G306: a fake tool must be executable.
				t.Fatal(err)
			}
			t.Setenv("PATH", f.bin+string(os.PathListSeparator)+secDir)

			code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "opencode")
			if code != 0 {
				t.Fatalf("exit = %d, want 0 (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
			}
			_, afterAdded, ok := strings.Cut(stdout, "opencode (opencode): added\n")
			if !ok {
				t.Fatalf("stdout missing added line:\n%s", stdout)
			}
			if strings.Contains(afterAdded, "    note:") {
				t.Fatalf("unexpected secondary warning when both 2.x copies passed:\n%s", afterAdded)
			}
		})

		t.Run("secondary 2.x fails without rollback", func(t *testing.T) {
			f := newSetupFixture(t, "opencode")
			t.Setenv("FAKE_OPENCODE_VERSION", "opencode v2.5.1")
			cfg := filepath.Join(f.home, ".config", "opencode", "opencode.json")
			t.Setenv("FAKE_OPENCODE_CONFIG", cfg)
			secDir := filepath.Join(f.dir, "extra-bin")
			if err := os.MkdirAll(secDir, 0o750); err != nil {
				t.Fatal(err)
			}
			secCopy := filepath.Join(secDir, "opencode")
			secScript := "#!/bin/sh\ncase \"$1\" in --version) echo 'opencode v2.5.0'; exit 0 ;; debug) printf '\\033[91m\\033[1mError: \\033[0msecondary boom\\n' >&2; exit 1 ;; esac\nexit 2\n"
			if err := os.WriteFile(secCopy, []byte(secScript), 0o755); err != nil { //nolint:gosec // G306: a fake tool must be executable.
				t.Fatal(err)
			}
			t.Setenv("PATH", f.bin+string(os.PathListSeparator)+secDir)

			code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "opencode")
			if code != 0 {
				t.Fatalf("exit = %d, want 0 (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
			}
			if strings.Contains(stdout+stderr, "\x1b") {
				t.Fatalf("output contains ANSI escapes:\nstdout=%q\nstderr=%q", stdout, stderr)
			}
			_, afterAdded, ok := strings.Cut(stdout, "opencode (opencode): added\n")
			if !ok {
				t.Fatalf("stdout missing added line:\n%s", stdout)
			}
			wantNote := "    note: secondary opencode v2.5.0 at " + secCopy + " cannot read the opencode config (Error: secondary boom)"
			if !strings.Contains(afterAdded, wantNote) {
				t.Fatalf("post-apply output missing %q:\n%s", wantNote, afterAdded)
			}
			if got, err := os.ReadFile(cfg); err != nil || !strings.Contains(string(got), `"webtile-scrape"`) { //nolint:gosec // G304: the test's own file.
				t.Fatalf("config was rolled back on secondary 2.x warning: %q (err=%v)", got, err)
			}
		})
	})

	t.Run("snapshot and restore cover .opencode/opencode.json{,c} and ignore relative XDG_CONFIG_HOME", func(t *testing.T) {
		for _, rel := range []string{".opencode/opencode.json", ".opencode/opencode.jsonc"} {
			t.Run(rel, func(t *testing.T) {
				f := newSetupFixture(t, "opencode")
				xdg := filepath.Join(f.dir, "xdg-cfg")
				t.Setenv("XDG_CONFIG_HOME", xdg)
				t.Setenv("FAKE_OPENCODE_REJECT", "active verification failed")
				cfg := filepath.Join(xdg, "opencode", filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
					t.Fatal(err)
				}
				const original = `{"mcp":{}}`
				if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("FAKE_OPENCODE_CONFIG", cfg)

				env := f.env()
				env.getenv = os.Getenv
				code, _, stderr := f.run(env, "--yes", "--harness", "opencode")
				if code != 1 {
					t.Fatalf("exit = %d, want 1 (stderr=%q)", code, stderr)
				}
				if got, err := os.ReadFile(cfg); err != nil || string(got) != original { //nolint:gosec // G304: the test's own file.
					t.Fatalf("%s not restored: got=%q err=%v", rel, got, err)
				}
			})
		}

		home := filepath.Join(t.TempDir(), "home")
		files := opencodeConfigFiles(setupEnv{
			home:   home,
			getenv: func(k string) string { return map[string]string{"XDG_CONFIG_HOME": "relative/xdg"}[k] },
		})
		wantDir := filepath.Join(home, ".config", "opencode")
		want := []string{
			filepath.Join(wantDir, "opencode.json"),
			filepath.Join(wantDir, "opencode.jsonc"),
			filepath.Join(wantDir, ".opencode", "opencode.json"),
			filepath.Join(wantDir, ".opencode", "opencode.jsonc"),
			filepath.Join(wantDir, "config.json"),
		}
		if !slices.Equal(files, want) {
			t.Fatalf("opencodeConfigFiles(relative XDG) = %v, want %v", files, want)
		}
	})
}

func TestOpencodeLabel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want string
	}{
		{in: "opencode v2.5.1", want: "opencode v2.5.1"},
		{in: "opencode 2.4.0", want: "opencode 2.4.0"},
		{in: "1.14.28", want: "opencode 1.14.28"},
		{in: "\x1b[1mopencode v2.5.1\x1b[0m", want: "opencode v2.5.1"},
		{in: "", want: "opencode"},
	}
	for _, tt := range tests {
		if got := opencodeLabel(tt.in); got != tt.want {
			t.Errorf("opencodeLabel(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
