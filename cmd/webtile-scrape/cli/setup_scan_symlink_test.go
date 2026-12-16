package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// linkedCodexConfig makes <home>/.codex/config.toml a symbolic link to a file in another folder, as a dotfile manager
// does, and returns the link, the target and the folder of the target. The target has mode 0640 so that a test can tell a
// kept mode from a default one.
func linkedCodexConfig(t *testing.T, f setupFixture, content string) (link, target, targetDir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	targetDir = filepath.Join(f.dir, "dotfiles", "codex")
	target = filepath.Join(targetDir, "config.toml")
	setupWriteFile(t, target, content)
	if err := os.Chmod(target, 0o640); err != nil { //nolint:gosec // G302: the test needs a mode that is not the default.
		t.Fatal(err)
	}
	link = filepath.Join(f.home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link, target, targetDir
}

// requireStillALink fails unless link is a symbolic link that names target.
func requireStillALink(t *testing.T, link, target string) {
	t.Helper()
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is no longer a symbolic link (mode %v): the edit replaced the link with a regular file", link, info.Mode())
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("Readlink(%s) = %q, %v; want %q", link, got, err, target)
	}
}

// requireNoTemporaryFiles fails when dir holds anything but the named files.
func requireNoTemporaryFiles(t *testing.T, dir string, keep ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		kept := false
		for _, k := range keep {
			kept = kept || e.Name() == k
		}
		if !kept {
			t.Errorf("%s holds the unexpected entry %q", dir, e.Name())
		}
	}
}

const linkedCodexEntry = "model = \"x\"\n[mcp_servers.webtile-scrape]\ncommand = \"/opt/webtile-scrape\"\nargs = [\"mcp\"]\n"

func TestEditCodexEnvVarsKeepsASymlinkedConfigAndEditsItsTarget(t *testing.T) {
	f := newSetupFixture(t)
	link, target, targetDir := linkedCodexConfig(t, f, linkedCodexEntry)

	if err := editCodexEnvVars(link, codexForwardedEnv, f.env().scanEnv()); err != nil {
		t.Fatalf("editCodexEnvVars() = %v", err)
	}

	requireStillALink(t, link, target)
	want := "model = \"x\"\n[mcp_servers.webtile-scrape]\ncommand = \"/opt/webtile-scrape\"\nargs = [\"mcp\"]\nenv_vars = [\"XDG_RUNTIME_DIR\", \"XDG_DATA_HOME\", \"XDG_CACHE_HOME\", \"XDG_CONFIG_HOME\"]\n"
	if got, err := os.ReadFile(target); err != nil || string(got) != want { //nolint:gosec // G304: the test's own file.
		t.Fatalf("target = %q, %v\nwant %q", got, err, want)
	}
	if got, err := os.ReadFile(link); err != nil || string(got) != want { //nolint:gosec // G304: the test's own file.
		t.Fatalf("content read through the link = %q, %v", got, err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("target mode = %v, %v; want 0640 kept", info.Mode(), err)
	}
	// The temporary file sits next to the target and is gone, and nothing was left next to the link.
	requireNoTemporaryFiles(t, targetDir, "config.toml")
	requireNoTemporaryFiles(t, filepath.Dir(link), "config.toml")
}

func TestEditCodexEnvVarsFollowsAChainOfLinks(t *testing.T) {
	f := newSetupFixture(t)
	link, target, targetDir := linkedCodexConfig(t, f, linkedCodexEntry)
	// A second link in a third folder points at the first one.
	outer := filepath.Join(f.dir, "profile", "codex.toml")
	if err := os.MkdirAll(filepath.Dir(outer), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, outer); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outer, link); err != nil {
		t.Fatal(err)
	}

	if err := editCodexEnvVars(link, codexForwardedEnv, f.env().scanEnv()); err != nil {
		t.Fatalf("editCodexEnvVars() = %v", err)
	}
	requireStillALink(t, link, outer)
	requireStillALink(t, outer, target)
	if got, _ := os.ReadFile(target); !strings.Contains(string(got), "env_vars = [") { //nolint:gosec // G304: the test's own file.
		t.Fatalf("target = %q, want env_vars set", got)
	}
	requireNoTemporaryFiles(t, targetDir, "config.toml")
}

// TestEditCodexEnvVarsRestoresThroughTheLink covers the failure path: an edit that the configuration scan cannot read
// back is undone in the target file, and the link stays a link. The file below is valid TOML with env_vars as a table, so
// the added env_vars line makes the file invalid.
func TestEditCodexEnvVarsRestoresThroughTheLink(t *testing.T) {
	f := newSetupFixture(t)
	const original = "[mcp_servers.webtile-scrape]\ncommand = \"/opt/webtile-scrape\"\n\n[mcp_servers.webtile-scrape.env_vars]\nA = \"1\"\n"
	link, target, targetDir := linkedCodexConfig(t, f, original)

	err := editCodexEnvVars(link, codexForwardedEnv, f.env().scanEnv())
	if err == nil || !strings.Contains(err.Error(), "restored the previous file") {
		t.Fatalf("editCodexEnvVars() = %v, want an error that says the previous file was restored", err)
	}
	requireStillALink(t, link, target)
	if got, _ := os.ReadFile(target); string(got) != original { //nolint:gosec // G304: the test's own file.
		t.Fatalf("target = %q, want the original %q", got, original)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("target mode = %v, %v; want 0640 kept", info.Mode(), err)
	}
	requireNoTemporaryFiles(t, targetDir, "config.toml")
}

func TestEditCodexEnvVarsRefusesALinkThatLeadsNowhere(t *testing.T) {
	f := newSetupFixture(t)
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	link := filepath.Join(f.home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(f.dir, "gone", "config.toml")
	if err := os.Symlink(missing, link); err != nil {
		t.Fatal(err)
	}
	if err := editCodexEnvVars(link, codexForwardedEnv, f.env().scanEnv()); err == nil {
		t.Fatal("editCodexEnvVars() on a dangling link succeeded")
	}
	requireStillALink(t, link, missing)
	if _, err := os.Lstat(filepath.Dir(missing)); err == nil {
		t.Fatalf("the edit created %s", filepath.Dir(missing))
	}
}

// TestSetupUpdatesASymlinkedCodexConfigInPlace runs the whole setup step for a Codex entry that lacks env_vars while the
// configuration is a dotfile link: the plan, the edit, and a second run that finds nothing to do.
func TestSetupUpdatesASymlinkedCodexConfigInPlace(t *testing.T) {
	f := newSetupFixture(t, "codex")
	link, target, targetDir := linkedCodexConfig(t, f, "[mcp_servers.webtile-scrape]\ncommand = \""+f.exe+"\"\nargs = [\"mcp\"]\n")

	code, stdout, stderr := f.run(f.env(), "--yes", "--harness", "codex")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)\n%s", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "Codex CLI (codex): updated") {
		t.Fatalf("stdout:\n%s", stdout)
	}
	if calls := f.calls(); calls != nil {
		t.Fatalf("calls = %q, want only the file edit", calls)
	}
	requireStillALink(t, link, target)
	if got, _ := os.ReadFile(target); !strings.Contains(string(got), `env_vars = ["XDG_RUNTIME_DIR", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"]`) { //nolint:gosec // G304: the test's own file.
		t.Fatalf("target = %q", got)
	}
	requireNoTemporaryFiles(t, targetDir, "config.toml")

	_, stdout, _ = f.run(f.env(), "--yes", "--harness", "codex")
	if !strings.Contains(stdout, "Codex CLI (codex): already added, not touched") {
		t.Fatalf("a second run:\n%s", stdout)
	}
	requireStillALink(t, link, target)
}

func TestReplaceFileAtomicallyWritesNextToTheResolvedTarget(t *testing.T) {
	f := newSetupFixture(t)
	link, target, targetDir := linkedCodexConfig(t, f, "old\n")
	if err := replaceFileAtomically(link, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireStillALink(t, link, target)
	if got, _ := os.ReadFile(target); string(got) != "new\n" { //nolint:gosec // G304: the test's own file.
		t.Fatalf("target = %q", got)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("target mode = %v, %v; want the mode that was asked for", info.Mode(), err)
	}
	requireNoTemporaryFiles(t, targetDir, "config.toml")

	// A plain file is replaced as before, and a missing folder is an error that leaves nothing behind.
	plain := filepath.Join(f.dir, "plain.toml")
	setupWriteFile(t, plain, "old\n")
	if err := replaceFileAtomically(plain, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(plain); string(got) != "new\n" { //nolint:gosec // G304: the test's own file.
		t.Fatalf("plain = %q", got)
	}
	if err := replaceFileAtomically(filepath.Join(f.dir, "nowhere", "x.toml"), []byte("x"), 0o600); err == nil {
		t.Fatal("replaceFileAtomically() into a missing folder succeeded")
	}
}
