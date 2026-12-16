package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/harnesscan"
)

// TestSetupInspectionRunsNoToolCommand checks that a plan, a dry run and an undo read the state of every tool from its
// configuration files: the fake tools understand no command that only asks, so any such command would fail the run.
func TestSetupInspectionRunsNoToolCommand(t *testing.T) {
	t.Run("plan without a terminal", func(t *testing.T) {
		f := newSetupFixture(t, setupFakeNames...)
		setupWriteState(t, f, "claude", "1")
		if code, _, stderr := f.run(f.env()); code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		if calls := f.calls(); calls != nil {
			t.Fatalf("the plan ran tool commands: %q", calls)
		}
	})
	t.Run("dry run and dry undo", func(t *testing.T) {
		f := newSetupFixture(t, setupFakeNames...)
		for _, args := range [][]string{{"--dry-run"}, {"--dry-run", "--undo"}} {
			if code, _, stderr := f.run(f.env(), args...); code != 0 {
				t.Fatalf("%v: exit code = %d (stderr %q)", args, code, stderr)
			}
		}
		if calls := f.calls(); calls != nil {
			t.Fatalf("a dry run ran tool commands: %q", calls)
		}
	})
	t.Run("undo of tools that were never set up", func(t *testing.T) {
		f := newSetupFixture(t, setupFakeNames...)
		code, stdout, stderr := f.run(f.env(), "--undo", "--yes")
		if code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		if calls := f.calls(); calls != nil {
			t.Fatalf("an undo with nothing to remove ran tool commands: %q", calls)
		}
		if !strings.Contains(stdout, "nothing to change") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("undo runs only the remove command", func(t *testing.T) {
		f := newSetupFixture(t, "claude", "codex", "pi")
		for _, name := range []string{"claude", "codex", "pi"} {
			setupWriteState(t, f, name, "1")
		}
		if code, _, stderr := f.run(f.env(), "--undo", "--yes"); code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		calls := f.calls()
		if len(calls) != 3 {
			t.Fatalf("calls = %q, want one remove for each tool", calls)
		}
		for _, c := range calls {
			if !strings.Contains(c, "[mcp] [remove]") {
				t.Fatalf("call %q is not a remove", c)
			}
		}
	})
}

// TestSetupUndoWithOpencodeOneDoesNotFail covers an opencode 1 release, which has no "debug config --standalone": undo reads
// the configuration files, runs no opencode command, and exits 0 whether or not the server was ever registered.
func TestSetupUndoWithOpencodeOneDoesNotFail(t *testing.T) {
	for _, registered := range []bool{false, true} {
		name := "never registered"
		if registered {
			name = "registered in the opencode 1 format"
		}
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t, "opencode")
			t.Setenv("FAKE_OPENCODE_VERSION", "1.3.17")
			if registered {
				setupWriteFile(t, setupUserConfigPath(f, "opencode"), `{"mcp":{"webtile-scrape":{"type":"local","command":["`+f.exe+`","mcp"]}}}`)
			}
			for _, args := range [][]string{{"--undo", "--yes", "--harness", "opencode"}, {"--undo", "--yes", "--harness", "all"}, {"--undo", "--dry-run"}} {
				code, stdout, stderr := f.run(f.env(), args...)
				if code != 0 {
					t.Fatalf("%v: exit code = %d (stdout %q, stderr %q)", args, code, stdout, stderr)
				}
				if registered && !strings.Contains(stdout, "opencode (opencode): by hand, delete the") && !strings.Contains(args[1], "dry") && args[0] != "--undo" {
					t.Fatalf("%v: stdout does not give the manual removal:\n%s", args, stdout)
				}
			}
			if calls := f.calls(); calls != nil {
				t.Fatalf("undo ran opencode commands: %q", calls)
			}
		})
	}
	t.Run("registered entry in the opencode 1 format is manual", func(t *testing.T) {
		f := newSetupFixture(t, "opencode")
		t.Setenv("FAKE_OPENCODE_VERSION", "1.3.17")
		setupWriteFile(t, setupUserConfigPath(f, "opencode"), `{"mcp":{"webtile-scrape":{"type":"local","command":["`+f.exe+`","mcp"]}}}`)
		_, stdout, _ := f.run(f.env(), "--undo", "--yes", "--harness", "opencode")
		if !strings.Contains(stdout, "opencode (opencode): by hand, delete the") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
}

func TestSetupOpencodeVersionIsReadOnlyBeforeAnAdd(t *testing.T) {
	f := newSetupFixture(t, "opencode")
	setupWriteState(t, f, "opencode", "1")
	code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "opencode")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if calls := f.calls(); calls != nil {
		t.Fatalf("an already registered opencode ran commands: %q", calls)
	}
	if !strings.Contains(stdout, "opencode (opencode): already added, not touched") {
		t.Fatalf("stdout:\n%s", stdout)
	}
}

func TestSetupChildEnvironmentDropsWebtileVariables(t *testing.T) {
	f := newSetupFixture(t, "claude")
	t.Setenv("WEBTILE_SCRAPE_AUTH_TOKEN", "SENTINEL-SECRET-TOKEN")
	t.Setenv("WEBTILE_SCRAPE_ALLOW_PRIVATE", "true")
	t.Setenv("webtile_search_key", "SENTINEL-LOWER")
	t.Setenv("KEEP_ME", "kept")

	if code, _, stderr := f.run(f.env(), "--yes", "--harness", "claude"); code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, "env-claude.txt")) //nolint:gosec // G304: the fake tool's own record.
	if err != nil {
		t.Fatal(err)
	}
	dump := string(data)
	for _, leaked := range []string{"WEBTILE_SCRAPE_AUTH_TOKEN", "SENTINEL-SECRET-TOKEN", "WEBTILE_SCRAPE_ALLOW_PRIVATE", "SENTINEL-LOWER"} {
		if strings.Contains(dump, leaked) {
			t.Fatalf("the tool received %q:\n%s", leaked, dump)
		}
	}
	if !strings.Contains(dump, "KEEP_ME=kept") || !strings.Contains(dump, "HOME="+f.home) {
		t.Fatalf("the tool lost its ordinary environment:\n%s", dump)
	}
}

func TestSetupChildEnv(t *testing.T) {
	t.Parallel()
	const cwd = "/work/project"
	tests := []struct {
		name    string
		environ []string
		goos    string
		want    []string
	}{
		{
			name:    "drops every WEBTILE variable whatever its case",
			environ: []string{"HOME=/h", "WEBTILE_SCRAPE_AUTH_TOKEN=x", "Webtile_Focus_Key=y", "WEBTILE_=z", "WEBTILEX=keep"},
			goos:    "linux",
			want:    []string{"HOME=/h", "WEBTILEX=keep"},
		},
		{
			name:    "resolves relative configuration folders against the caller's folder",
			environ: []string{"CLAUDE_CONFIG_DIR=./cfg", "PI_CODING_AGENT_DIR=pi", "CODEX_HOME=../codex"},
			goos:    "linux",
			want:    []string{"CLAUDE_CONFIG_DIR=/work/project/cfg", "PI_CODING_AGENT_DIR=/work/project/pi", "CODEX_HOME=/work/codex"},
		},
		{
			name:    "leaves absolute and empty configuration folders",
			environ: []string{"CLAUDE_CONFIG_DIR=/abs/cfg", "CODEX_HOME="},
			goos:    "linux",
			want:    []string{"CLAUDE_CONFIG_DIR=/abs/cfg", "CODEX_HOME="},
		},
		{
			name:    "macOS appends the usual tool folders behind the caller's PATH",
			environ: []string{"PATH=/usr/bin:/bin"},
			goos:    "darwin",
			want:    []string{"PATH=/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin:/home/u/.local/bin"},
		},
		{
			name:    "macOS does not repeat a folder that PATH holds",
			environ: []string{"PATH=/opt/homebrew/bin:/usr/bin"},
			goos:    "darwin",
			want:    []string{"PATH=/opt/homebrew/bin:/usr/bin:/usr/local/bin:/home/u/.local/bin"},
		},
		{
			name:    "macOS without PATH gets a minimal one",
			environ: []string{"HOME=/home/u"},
			goos:    "darwin",
			want:    []string{"HOME=/home/u", "PATH=/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin:/home/u/.local/bin"},
		},
		{
			name:    "Linux leaves PATH alone",
			environ: []string{"PATH=/usr/bin"},
			goos:    "linux",
			want:    []string{"PATH=/usr/bin"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := setupChildEnv(tt.environ, cwd, "/home/u", tt.goos)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("setupChildEnv() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSetupChildEnvKeepsARelativeValueWhenTheFolderIsUnknown(t *testing.T) {
	t.Parallel()
	got := setupChildEnv([]string{"CODEX_HOME=rel"}, "", "", "linux")
	if !slices.Equal(got, []string{"CODEX_HOME=rel"}) {
		t.Fatalf("got %q", got)
	}
}

func TestSetupCommandsOnMacOSRegisterAnAbsoluteLink(t *testing.T) {
	t.Run("PATH resolves the bare name: register the link, keep the bare name in the skill", func(t *testing.T) {
		f := newSetupFixture(t)
		link := filepath.Join(f.bin, "webtile-scrape")
		if err := os.Symlink(f.exe, link); err != nil {
			t.Fatal(err)
		}
		env := f.env()
		env.goos = "darwin"
		env.argv0 = "webtile-scrape"
		registered, skill, err := setupCommands(env)
		if err != nil {
			t.Fatal(err)
		}
		if registered != link || skill != setupBareCommand {
			t.Fatalf("setupCommands() = %q, %q; want the link %q and the bare name", registered, skill, link)
		}
	})
	t.Run("Linux registers the bare name", func(t *testing.T) {
		f := newSetupFixture(t)
		if err := os.Symlink(f.exe, filepath.Join(f.bin, "webtile-scrape")); err != nil {
			t.Fatal(err)
		}
		env := f.env()
		env.argv0 = "webtile-scrape"
		registered, skill, err := setupCommands(env)
		if err != nil || registered != setupBareCommand || skill != setupBareCommand {
			t.Fatalf("setupCommands() = %q, %q, %v", registered, skill, err)
		}
	})
	t.Run("a Homebrew link is found even when the binary was started by its real path", func(t *testing.T) {
		f := newSetupFixture(t)
		link := filepath.Join(f.home, ".local", "bin", "webtile-scrape")
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.exe, link); err != nil {
			t.Fatal(err)
		}
		env := f.env()
		env.goos = "darwin"
		env.argv0 = filepath.Join(f.dir, "Cellar", "webtile-scrape", "0.1.2", "bin", "webtile-scrape")
		registered, _, err := setupCommands(env)
		if err != nil || registered != link {
			t.Fatalf("setupCommands() = %q, %v; want the link %q, not the real path %q", registered, err, link, f.exe)
		}
	})
	t.Run("a real run on macOS registers the absolute path and says why", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		link := filepath.Join(f.bin, "webtile-scrape")
		if err := os.Symlink(f.exe, link); err != nil {
			t.Fatal(err)
		}
		env := f.env()
		env.goos = "darwin"
		env.argv0 = "webtile-scrape"
		code, stdout, stderr := f.run(env, "--yes", "--harness", "claude")
		if code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		for _, want := range []string{
			"command: " + link + " (absolute path: a tool started from the macOS desktop has no shell PATH",
			"claude mcp add --scope user webtile-scrape -- " + link + " mcp",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("stdout lacks %q:\n%s", want, stdout)
			}
		}
		// The skill still names the bare command, which an agent resolves through its shell's PATH.
		if skill := string(readSkill(t, claudeSkill(f.home))); strings.Contains(skill, "On this machine, run it as") {
			t.Fatalf("the skill names the absolute path although PATH resolves the bare name:\n%s", skill)
		}
	})
}

func TestSetupReplacesARegisteredEntryThatCannotStart(t *testing.T) {
	t.Run("claude removes then adds", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		setupWriteFile(t, setupUserConfigPath(f, "claude"), setupEntryFor("claude", "/nonexistent/webtile-scrape"))
		setupWriteState(t, f, "claude", "1")
		setupWriteFile(t, setupUserConfigPath(f, "claude"), setupEntryFor("claude", "/nonexistent/webtile-scrape"))

		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "claude")
		if code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		calls := f.calls()
		if len(calls) != 2 || !strings.Contains(calls[0], "[mcp] [remove]") || !strings.Contains(calls[1], "[mcp] [add]") {
			t.Fatalf("calls = %q, want a remove and then an add", calls)
		}
		for _, want := range []string{"Claude Code (claude): update (the registered entry is replaced: its command /nonexistent/webtile-scrape does not exist)", "Claude Code (claude): updated", "does not exist (ENOENT)"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("stdout lacks %q:\n%s", want, stdout)
			}
		}
	})
	t.Run("pi adds in place", func(t *testing.T) {
		f := newSetupFixture(t, "pi")
		setupWriteFile(t, setupUserConfigPath(f, "pi"), setupEntryFor("pi", "/nonexistent/webtile-scrape"))
		code, _, stderr := f.run(f.env(), "--yes", "--harness", "pi")
		if code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		if calls := f.calls(); len(calls) != 1 || !strings.Contains(calls[0], "[mcp] [add]") {
			t.Fatalf("calls = %q, want one add", calls)
		}
	})
	t.Run("a bare name on macOS is replaced by the absolute path", func(t *testing.T) {
		f := newSetupFixture(t, "agy")
		if err := os.Symlink(f.exe, filepath.Join(f.bin, "webtile-scrape")); err != nil {
			t.Fatal(err)
		}
		setupWriteFile(t, filepath.Join(f.home, ".gemini", "config", "mcp_config.json"), `{"mcpServers":{"webtile-scrape":{"command":"webtile-scrape","args":["mcp"]}}}`)
		env := f.env()
		env.goos = "darwin"
		env.argv0 = "webtile-scrape"
		_, stdout, _ := f.run(env, "--harness", "agy")
		if !strings.Contains(stdout, "Antigravity (agy): update (the registered entry is replaced: its command webtile-scrape is a bare name, which a tool started from the macOS desktop cannot resolve)") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("an entry that works is left alone", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		setupWriteState(t, f, "claude", "1")
		_, stdout, _ := f.run(f.env(), "--yes", "--harness", "claude")
		if calls := f.calls(); calls != nil {
			t.Fatalf("calls = %q", calls)
		}
		if !strings.Contains(stdout, "Claude Code (claude): already added, not touched") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("an entry that the user switched off stays off", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		setupWriteFile(t, setupUserConfigPath(f, "claude"), `{"mcpServers":{"webtile-scrape":{"command":"/nonexistent/webtile-scrape","disabled":true}}}`)
		_, stdout, _ := f.run(f.env(), "--yes", "--harness", "claude")
		if calls := f.calls(); calls != nil {
			t.Fatalf("setup changed a switched-off entry: %q", calls)
		}
		if !strings.Contains(stdout, "Claude Code (claude): already added, not touched") || !strings.Contains(stdout, "is switched off") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
}

func TestSetupMakesCodexPassTheRuntimeFoldersOn(t *testing.T) {
	t.Run("a fresh add", func(t *testing.T) {
		f := newSetupFixture(t, "codex")
		code, _, stderr := f.run(f.env(), "--yes", "--harness", "codex")
		if code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		data, err := os.ReadFile(setupUserConfigPath(f, "codex")) //nolint:gosec // G304: the test's own file.
		if err != nil {
			t.Fatal(err)
		}
		want := "[mcp_servers.webtile-scrape]\ncommand = \"" + f.exe + "\"\nargs = [\"mcp\"]\nenv_vars = [\"XDG_RUNTIME_DIR\", \"XDG_DATA_HOME\", \"XDG_CACHE_HOME\", \"XDG_CONFIG_HOME\"]\n"
		if string(data) != want {
			t.Fatalf("config.toml =\n%s\nwant\n%s", data, want)
		}
		h := scanOf(f).Harness("codex")
		if h == nil || h.User() == nil || !slices.Equal(h.User().ForwardedEnv, codexForwardedEnv) {
			t.Fatalf("the scan does not see the forwarded names: %+v", h)
		}
	})
	t.Run("an entry that lacks them is updated and a second run changes nothing", func(t *testing.T) {
		f := newSetupFixture(t, "codex")
		setupWriteFile(t, setupUserConfigPath(f, "codex"), "model = \"x\"\n# keep this comment\n[mcp_servers.webtile-scrape]\ncommand = \""+f.exe+"\"\nargs = [\"mcp\"]\n\n[mcp_servers.webtile-scrape.env]\nFOO = \"bar\"\n\n[other]\nkey = 1\n")
		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "codex")
		if code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		if calls := f.calls(); calls != nil {
			t.Fatalf("calls = %q, want only the file edit", calls)
		}
		if !strings.Contains(stdout, "Codex CLI (codex): updated") {
			t.Fatalf("stdout:\n%s", stdout)
		}
		data, err := os.ReadFile(setupUserConfigPath(f, "codex")) //nolint:gosec // G304: the test's own file.
		if err != nil {
			t.Fatal(err)
		}
		want := "model = \"x\"\n# keep this comment\n[mcp_servers.webtile-scrape]\ncommand = \"" + f.exe + "\"\nargs = [\"mcp\"]\nenv_vars = [\"XDG_RUNTIME_DIR\", \"XDG_DATA_HOME\", \"XDG_CACHE_HOME\", \"XDG_CONFIG_HOME\"]\n\n[mcp_servers.webtile-scrape.env]\nFOO = \"bar\"\n\n[other]\nkey = 1\n"
		if string(data) != want {
			t.Fatalf("config.toml =\n%s\nwant\n%s", data, want)
		}
		_, stdout, _ = f.run(f.env(), "--yes", "--harness", "codex")
		if !strings.Contains(stdout, "Codex CLI (codex): already added, not touched") {
			t.Fatalf("a second run:\n%s", stdout)
		}
	})
	t.Run("a mode of 0600 is kept", func(t *testing.T) {
		f := newSetupFixture(t, "codex")
		path := setupUserConfigPath(f, "codex")
		setupWriteFile(t, path, "[mcp_servers.webtile-scrape]\ncommand = \""+f.exe+"\"\n")
		if code, _, stderr := f.run(f.env(), "--yes", "--harness", "codex"); code != 0 {
			t.Fatalf("exit code = %d (stderr %q)", code, stderr)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, %v; want 0600", info.Mode(), err)
		}
	})
}

func TestWithCodexEnvVars(t *testing.T) {
	t.Parallel()
	names := []string{"A", "B"}
	const line = `env_vars = ["A", "B"]`
	tests := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{name: "after args", in: "[mcp_servers.k]\ncommand = \"x\"\nargs = [\"mcp\"]\n", want: "[mcp_servers.k]\ncommand = \"x\"\nargs = [\"mcp\"]\n" + line + "\n", wantOK: true},
		{name: "replaces a one-line list", in: "[mcp_servers.k]\ncommand = \"x\"\nenv_vars = [\"OLD\"] # keep\nargs = []\n", want: "[mcp_servers.k]\ncommand = \"x\"\n" + line + "\nargs = []\n", wantOK: true},
		{name: "before the sub-table and the next table", in: "[a]\nx = 1\n[mcp_servers.k]\ncommand = \"x\"\n\n[mcp_servers.k.env]\nF = \"1\"\n[b]\ny = 2\n", want: "[a]\nx = 1\n[mcp_servers.k]\ncommand = \"x\"\n" + line + "\n\n[mcp_servers.k.env]\nF = \"1\"\n[b]\ny = 2\n", wantOK: true},
		{name: "quoted key", in: "[mcp_servers.\"k\"]\ncommand = \"x\"\n", want: "[mcp_servers.\"k\"]\ncommand = \"x\"\n" + line + "\n", wantOK: true},
		{name: "header with a comment", in: "[mcp_servers.k] # mine\ncommand = \"x\"\n", want: "[mcp_servers.k] # mine\ncommand = \"x\"\n" + line + "\n", wantOK: true},
		{name: "table without keys", in: "[mcp_servers.k]\n", want: "[mcp_servers.k]\n" + line + "\n", wantOK: true},
		{name: "comments after the last key stay after it", in: "[mcp_servers.k]\ncommand = \"x\"\n# note\n", want: "[mcp_servers.k]\ncommand = \"x\"\n" + line + "\n# note\n", wantOK: true},
		{name: "other servers are not touched", in: "[mcp_servers.other]\ncommand = \"o\"\n[mcp_servers.k]\ncommand = \"x\"\n", want: "[mcp_servers.other]\ncommand = \"o\"\n[mcp_servers.k]\ncommand = \"x\"\n" + line + "\n", wantOK: true},
		{name: "missing table", in: "[mcp_servers.other]\ncommand = \"o\"\n", want: "[mcp_servers.other]\ncommand = \"o\"\n"},
		{name: "a list that spans lines is not rewritten", in: "[mcp_servers.k]\nenv_vars = [\n  \"OLD\",\n]\n", want: "[mcp_servers.k]\nenv_vars = [\n  \"OLD\",\n]\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := withCodexEnvVars(tt.in, "k", names)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("withCodexEnvVars() = %q, %v\nwant %q, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestEditCodexEnvVarsRefusesWhatItCannotEdit(t *testing.T) {
	f := newSetupFixture(t)
	path := filepath.Join(f.dir, "config.toml")
	const content = "[mcp_servers.webtile-scrape]\nenv_vars = [\n  \"OLD\",\n]\n"
	setupWriteFile(t, path, content)
	err := editCodexEnvVars(path, codexForwardedEnv, f.env().scanEnv())
	if err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Fatalf("editCodexEnvVars() = %v, want an error that says to edit by hand", err)
	}
	if got, _ := os.ReadFile(path); string(got) != content { //nolint:gosec // G304: the test's own file.
		t.Fatalf("the file was changed: %q", got)
	}
	if err := editCodexEnvVars(filepath.Join(f.dir, "missing.toml"), codexForwardedEnv, f.env().scanEnv()); err == nil {
		t.Fatal("editCodexEnvVars() on a missing file succeeded")
	}
}

func TestSetupNotesReportWhatTheScanFound(t *testing.T) {
	f := newSetupFixture(t, "pi")
	setupWriteFile(t, filepath.Join(f.home, ".pi", "agent", "mcp.json"), `{"mcpServers":{"webtile-scrape":{"command":"`+f.exe+`","args":["mcp"],"exposure":"direct"}}}`)
	setupWriteFile(t, filepath.Join(f.home, ".pi", "agent", "settings.json"), `{"packages":["npm:pi-mcp-adapter@3.2.0"]}`)
	_, stdout, _ := f.run(f.env(), "--harness", "pi")
	if !strings.Contains(stdout, "Pi (pi): already added, not touched\n    note: the pi-mcp-adapter package is installed") {
		t.Fatalf("stdout does not carry the pi-mcp-adapter warning under the plan line:\n%s", stdout)
	}
}

func TestSetupPiOptionB1a(t *testing.T) {
	t.Run("adapter present defaults to direct without touching mcp-adapter.json and stays idempotent", func(t *testing.T) {
		f := newSetupFixture(t, "pi")
		setupWriteFile(t, filepath.Join(f.home, ".pi", "agent", "settings.json"), `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)

		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "pi", "--skill", "off")
		if code != 0 {
			t.Fatalf("exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		calls := f.calls()
		if len(calls) != 1 || !strings.Contains(calls[0], "[--exposure] [direct]") {
			t.Fatalf("calls = %q, want pi mcp add with --exposure direct", calls)
		}
		adapterPath := filepath.Join(f.home, ".pi", "agent", "mcp-adapter.json")
		if _, err := os.Stat(adapterPath); !os.IsNotExist(err) {
			t.Fatalf("setup must never create %s (err=%v)", adapterPath, err)
		}
		// Second run is a clean no-op and produces no false shadowing warning on 7.0.1.
		code, stdout, stderr = f.run(f.env(), "--yes", "--harness", "pi", "--skill", "off")
		if code != 0 {
			t.Fatalf("rerun exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if len(f.calls()) != 1 {
			t.Fatalf("rerun invoked pi unexpectedly: %q", f.calls())
		}
		if !strings.Contains(stdout, "Pi (pi): already added, not touched") {
			t.Fatalf("rerun stdout:\n%s", stdout)
		}
		if strings.Contains(stdout, "pi-mcp-adapter") {
			t.Fatalf("unexpected false adapter warning after exposure=direct on 7.0.1:\n%s", stdout)
		}
	})

	t.Run("adapter absent omits exposure", func(t *testing.T) {
		f := newSetupFixture(t, "pi")
		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "pi", "--skill", "off")
		if code != 0 {
			t.Fatalf("exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		calls := f.calls()
		if len(calls) != 1 || strings.Contains(calls[0], "--exposure") {
			t.Fatalf("calls = %q, want no --exposure when pi-mcp-adapter is absent", calls)
		}
	})

	t.Run("explicit --pi-exposure overrides adapter default and is preserved on rerun", func(t *testing.T) {
		f := newSetupFixture(t, "pi")
		setupWriteFile(t, filepath.Join(f.home, ".pi", "agent", "settings.json"), `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)

		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "pi", "--pi-exposure", "codemode", "--skill", "off")
		if code != 0 {
			t.Fatalf("exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if calls := f.calls(); len(calls) != 1 || !strings.Contains(calls[0], "[--exposure] [codemode]") {
			t.Fatalf("calls = %q, want explicit --exposure codemode", calls)
		}

		// Subsequent plain rerun must respect the explicit codemode choice in mcp.json.
		code, stdout, stderr = f.run(f.env(), "--yes", "--harness", "pi", "--skill", "off")
		if code != 0 {
			t.Fatalf("rerun exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if len(f.calls()) != 1 || !strings.Contains(stdout, "Pi (pi): already added, not touched") {
			t.Fatalf("plain rerun overwrote explicit exposure: calls=%q stdout:\n%s", f.calls(), stdout)
		}

		// Explicit --pi-exposure deferred updates codemode -> deferred.
		code, stdout, stderr = f.run(f.env(), "--yes", "--harness", "pi", "--pi-exposure", "deferred", "--skill", "off")
		if code != 0 {
			t.Fatalf("update exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if calls := f.calls(); len(calls) != 2 || !strings.Contains(calls[1], "[--exposure] [deferred]") {
			t.Fatalf("calls = %q, want second call with --exposure deferred", calls)
		}
		if !strings.Contains(stdout, "changing Pi exposure from codemode to deferred") || !strings.Contains(stdout, "Pi (pi): updated") {
			t.Fatalf("stdout missing update detail:\n%s", stdout)
		}
	})

	t.Run("existing omitted exposure upgrades to direct when adapter is present and undo preserves mcp-adapter.json", func(t *testing.T) {
		f := newSetupFixture(t, "pi")
		setupWriteState(t, f, "pi", "1")
		setupWriteFile(t, filepath.Join(f.home, ".pi", "agent", "settings.json"), `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)
		adapterPath := filepath.Join(f.home, ".pi", "agent", "mcp-adapter.json")
		const userAdapter = `{"settings":{"toolPrefix":"server"},"mcpServers":{"other":{"command":"echo"}}}`
		setupWriteFile(t, adapterPath, userAdapter)

		code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "pi", "--skill", "off")
		if code != 0 {
			t.Fatalf("upgrade exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if !strings.Contains(stdout, "setting Pi exposure to direct for pi-mcp-adapter") || !strings.Contains(stdout, "Pi (pi): updated") {
			t.Fatalf("stdout missing adapter upgrade detail:\n%s", stdout)
		}
		if calls := f.calls(); len(calls) != 1 || !strings.Contains(calls[0], "[--exposure] [direct]") {
			t.Fatalf("calls = %q, want --exposure direct", calls)
		}

		code, stdout, stderr = f.run(f.env(), "--yes", "--undo", "--harness", "pi", "--skill", "off")
		if code != 0 {
			t.Fatalf("undo exit = %d (stderr=%q)\nstdout:\n%s", code, stderr, stdout)
		}
		if !strings.Contains(stdout, "Pi (pi): removed") {
			t.Fatalf("undo stdout missing removed:\n%s", stdout)
		}
		if got, err := os.ReadFile(adapterPath); err != nil || string(got) != userAdapter { //nolint:gosec // G304: test file.
			t.Fatalf("undo touched user mcp-adapter.json: got=%q err=%v", got, err)
		}
	})
}

func TestSetupSeesAToolOutsidePATHOnMacOS(t *testing.T) {
	f := newSetupFixture(t)
	// claude is installed in a folder that PATH lacks, as Homebrew's is for a desktop-launched process.
	bin := filepath.Join(f.home, ".local", "bin", "claude")
	if err := os.MkdirAll(filepath.Dir(bin), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // G306: a fake tool must be executable.
		t.Fatal(err)
	}
	env := f.env()
	env.goos = "darwin"
	res := harnesscan.Scan(setupProduct(), env.scanEnv())
	h := res.Harness("claude")
	if h == nil || !h.Installed || toolBinary(h) != bin {
		t.Fatalf("claude = %+v, want it found at %s", h, bin)
	}
}
