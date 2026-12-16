package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// setupTool describes how setup connects one agent tool. setup runs the tool's own commands and does not edit the
// tool's configuration, except for the Cursor file that Grok Build reads when the grok command is not installed.
type setupTool struct {
	// name is the --harness value that selects the tool.
	name string
	// aliases lists additional accepted --harness names that map to this tool.
	aliases []string
	// label is the name that setup prints for the tool.
	label string
	// bin is the executable that the tool puts on PATH.
	bin string
	// addArgs returns the arguments that register the webtile-scrape server, with command as the server command.
	addArgs func(command string) []string
	// removeArgs remove the webtile-scrape server. Nil means the tool has no remove command.
	removeArgs []string
	// manualRemove is the instruction printed when the tool has no remove command.
	manualRemove string
	// gate returns why the tool at bin cannot take the server yet, or "" when it can. It runs in the empty folder dir with
	// the environment environ, and only before an add: inspecting the tool's state never runs it. Nil means no gate.
	gate func(ctx context.Context, dir, bin string, environ []string) (string, error)
	// addedText is a line of the add command's output that says the server is already in the managed scope, such as
	// Claude Code's "already exists in user config". The add then counts as already added. "" means the tool's add never
	// fails for an existing server: the tool replaces it.
	addedText string
	// missingText is a line of the remove command's output that says the server is not in the managed scope. The remove
	// then counts as not added. "" means the tool's output does not say so in a form that setup can match.
	missingText string
	// repair marks a tool whose add replaces an existing entry in place, or whose entry setup can remove and add again. A
	// registered entry whose command cannot be started is then registered again, instead of being left as "already added".
	repair bool
	// removeFirst marks a tool whose add fails for an existing entry, so a repair removes the entry first.
	removeFirst bool
	// forwardEnv marks a tool that starts MCP servers with a scrubbed environment unless the entry lists the variables to
	// pass on (Codex's env_vars). setup adds the runtime and data folder variables to the entry.
	forwardEnv bool
	// cursorFallback connects the tool through the Cursor configuration file when bin is not installed.
	cursorFallback bool
	// next is the step that the user takes after the tool is connected.
	next string
	// verifiedAdd snapshots the tool's global config files before "add", checks the result afterwards with every copy
	// of the tool on the machine, and restores the files when the add fails or one of them cannot read the result.
	verifiedAdd bool
}

// scopeNote says what setup does about an existing server in scopes. It is "" when scopes is empty.
func scopeNote(scopes []string) string {
	if len(scopes) == 0 {
		return ""
	}
	return setupServerName + " is also in " + strings.Join(scopes, " and ") + " scope, which setup leaves alone"
}

// matches reports whether name matches t's canonical name or one of its aliases.
func (t setupTool) matches(name string) bool {
	return t.name == name || slices.Contains(t.aliases, name)
}

// piMCPDescription is the one-line server summary registered with Pi so codemode and deferred
// modes describe webtile-scrape on Turn 1 before the server finishes connecting.
const piMCPDescription = "Fetch, render, and extract clean Markdown from known URLs or map site pages."

// setupTools lists the agent tools in the order that setup handles them. Each entry uses the command syntax that the
// tool's own help and documentation give; the verification is recorded in the change report.
var setupTools = []setupTool{
	{
		name:  "claude",
		label: "Claude Code (claude)",
		bin:   "claude",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", "--scope", "user", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", "--scope", "user", setupServerName},
		addedText:   "already exists in user config",
		missingText: fmt.Sprintf(`No MCP server named %q in user scope`, setupServerName),
		repair:      true,
		removeFirst: true,
		next:        "restart Claude Code",
	},
	{
		name:    "agy",
		aliases: []string{"antigravity"},
		label:   "Antigravity (agy)",
		bin:     "agy",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`MCP server %q not found`, setupServerName),
		repair:      true,
		next:        "start a new Antigravity session",
	},
	{
		name:  "codex",
		label: "Codex CLI (codex)",
		bin:   "codex",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf("No MCP server named '%s' found", setupServerName),
		repair:      true,
		forwardEnv:  true,
		next:        "start a new Codex session",
	},
	{
		name:    "grok",
		aliases: []string{"cursor"},
		label:   "Grok Build (grok)",
		bin:     "grok",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:     []string{"mcp", "remove", setupServerName},
		cursorFallback: true,
		next:           "restart Grok Build",
	},
	{
		name:  "pi",
		label: "Pi (pi)",
		bin:   "pi",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--description", piMCPDescription, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`No global MCP server named %q`, setupServerName),
		repair:      true,
		next:        "run /reload in each open Pi session",
	},
	{
		name:  "opencode",
		label: "opencode (opencode)",
		bin:   "opencode",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--global", "--", command, setupMCPArg}
		},
		manualRemove: fmt.Sprintf("delete the %q key from the \"servers\" object under \"mcp\" in ~/.config/opencode/opencode.json (or opencode.jsonc, whichever holds it); opencode has no remove command", setupServerName),
		gate:         opencodeGate,
		next:         "restart opencode",
		verifiedAdd:  true,
	},
}

// piAddArgsWithExposure returns the "pi mcp add" arguments with --description and an optional --exposure mode.
func piAddArgsWithExposure(command, exposure string) []string {
	args := []string{"mcp", "add", setupServerName, "--description", piMCPDescription}
	if exposure != "" {
		args = append(args, "--exposure", exposure)
	}
	return append(args, "--", command, setupMCPArg)
}

// setupResult is what one tool command printed and how it exited.
type setupResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// ansiEscapePattern matches ANSI terminal escape sequences (CSI color/cursor codes, OSC
// hyperlink/title sequences, and short ESC sequences) so relayed CLI output stays plain text.
var ansiEscapePattern = regexp.MustCompile(`\x1b(?:\[[0-9:;<=>?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[ -/]+[@-~]|[@-Z\\^_])`)

// stripANSI removes ANSI terminal escape sequences from s.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return ansiEscapePattern.ReplaceAllString(s, "")
}

// describe returns an error that names reason and carries the tool's own error text, stderr first and stdout after,
// with ANSI terminal escape sequences removed.
func (r setupResult) describe(reason string) error {
	text := strings.TrimSpace(stripANSI(r.stderr))
	if text == "" {
		text = strings.TrimSpace(stripANSI(r.stdout))
	}
	if text == "" {
		return errors.New(reason)
	}
	return fmt.Errorf("%s: %s", reason, text)
}

// runSetupTool runs bin with args in dir with the environment environ, never through a shell, with stdin closed so that a
// tool cannot prompt. dir must be set, so that the caller's folder never changes what the tool reads. A nil environ
// inherits the environment of this process. It returns the output and the exit code. An error means the tool could not
// start, or ran past setupToolTimeout.
func runSetupTool(ctx context.Context, dir, bin string, args []string, environ []string) (setupResult, error) {
	if dir == "" {
		return setupResult{}, errors.New("no folder to run " + bin + " in")
	}
	runCtx, cancel := context.WithTimeout(ctx, setupToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // G204: bin is a tool that exec.LookPath found on PATH, and args are fixed or built from the validated setup command.
	cmd.Dir = dir
	cmd.Env = environ
	cmd.WaitDelay = setupWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := setupResult{stdout: stdout.String(), stderr: stderr.String()}
	// The user's interrupt cancels ctx, and only the timeout cancels runCtx alone. Only the timeout means that the tool
	// did not answer in time.
	if ctx.Err() != nil {
		return res, fmt.Errorf("%s was interrupted", bin)
	}
	if runCtx.Err() != nil {
		return res, fmt.Errorf("%s did not answer within %s", bin, setupToolTimeout)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.exitCode = exitErr.ExitCode()
		return res, nil
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

// opencodeMinMajor and opencodeMinMinor name the first opencode release whose mcp add takes --global and a command after
// --. Older releases use an interactive mcp add, so setup does not guess their syntax.
const (
	opencodeMinMajor = 2
	opencodeMinMinor = 3
)

// versionPattern matches the first MAJOR.MINOR pair in a version string.
var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)`)

// opencodeGate returns why opencode at bin cannot take the server, or "" when its version can. It runs
// "opencode --version". A version that cannot be read is a reason too.
func opencodeGate(ctx context.Context, dir, bin string, environ []string) (string, error) {
	res, err := runSetupTool(ctx, dir, bin, []string{"--version"}, environ)
	if err != nil {
		return "", err
	}
	if res.exitCode != 0 {
		return "", res.describe("opencode --version failed")
	}
	version := strings.TrimSpace(stripANSI(res.stdout))
	match := versionPattern.FindStringSubmatch(version)
	if match == nil {
		return fmt.Sprintf("could not read the opencode version from %q", version), nil
	}
	major, errMajor := strconv.Atoi(match[1])
	minor, errMinor := strconv.Atoi(match[2])
	if errMajor != nil || errMinor != nil {
		return fmt.Sprintf("could not read the opencode version from %q", version), nil
	}
	if major < opencodeMinMajor || (major == opencodeMinMajor && minor < opencodeMinMinor) {
		return fmt.Sprintf("opencode %s is older than %d.%d; upgrade it with opencode upgrade and run webtile-scrape setup again", version, opencodeMinMajor, opencodeMinMinor), nil
	}
	return "", nil
}
