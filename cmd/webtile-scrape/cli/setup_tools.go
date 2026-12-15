package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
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
	// checkArgs read the registration: a server list, or the one server.
	checkArgs []string
	// present reads the output of checkArgs: whether the webtile-scrape server is registered in the scope that setup manages,
	// and which other scope holds it. It returns an error when the output cannot be read, so that setup never adds a
	// server on a guess.
	present func(res setupResult) (setupPresence, error)
	// listName names what present reads, in the error that setup prints when it cannot read the output.
	listName string
	// removeArgs remove the webtile-scrape server. Nil means the tool has no remove command.
	removeArgs []string
	// manualRemove is the instruction printed when the tool has no remove command.
	manualRemove string
	// gate returns why the tool at bin cannot take the server yet, or "" when it can. It runs in the empty folder dir.
	// Nil means no gate.
	gate func(ctx context.Context, dir, bin string) (string, error)
	// addedText is a line of the add command's output that says the server is already in the managed scope, such as
	// Claude Code's "already exists in user config". The add then counts as already added. "" means the tool's add never
	// fails for an existing server: the tool replaces it.
	addedText string
	// missingText is a line of the remove command's output that says the server is not in the managed scope. The remove
	// then counts as not added. "" means the tool's output does not say so in a form that setup can match.
	missingText string
	// folderScope names the scope of a server that only the caller's folder lists, for a tool whose list names no scope.
	// It is "project" for Codex, whose project configuration loads only in a trusted folder. "" means that the list names
	// the scope itself, or that setup does not know the folder scope of the tool.
	folderScope string
	// cursorFallback connects the tool through the Cursor configuration file when bin is not installed.
	cursorFallback bool
	// next is the step that the user takes after the tool is connected.
	next string
	// verifiedAdd snapshots the tool's global config files before "add", checks the result afterwards with every copy
	// of the tool on the machine, and restores the files when the add fails or one of them cannot read the result.
	verifiedAdd bool
}

// setupPresence is what the output of a tool's list or get command says about the webtile-scrape server.
type setupPresence struct {
	// registered reports whether the server is registered in the scope that setup adds to and removes from.
	registered bool
	// otherScope names another scope that holds a webtile-scrape server, such as Claude Code's local scope; "" when none does.
	otherScope string
}

// scopeNote says what setup does about an existing server in scope. It is "" when scope is "".
func scopeNote(scope string) string {
	if scope == "" {
		return ""
	}
	return setupServerName + " is also in " + scope + " scope, which setup leaves alone"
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
		checkArgs:   []string{"mcp", "get", setupServerName},
		present:     claudePresent,
		listName:    setupServerName + " entry",
		removeArgs:  []string{"mcp", "remove", "--scope", "user", setupServerName},
		addedText:   "already exists in user config",
		missingText: fmt.Sprintf(`No MCP server named %q in user scope`, setupServerName),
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
		checkArgs:   []string{"mcp", "list"},
		present:     agyPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`MCP server %q not found`, setupServerName),
		next:        "start a new Antigravity session",
	},
	{
		name:  "codex",
		label: "Codex CLI (codex)",
		bin:   "codex",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		checkArgs:   []string{"mcp", "list", "--json"},
		present:     jsonPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf("No MCP server named '%s' found", setupServerName),
		folderScope: "project",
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
		checkArgs:      []string{"mcp", "list", "--json"},
		present:        jsonPresent,
		listName:       "server list",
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
		checkArgs:   []string{"mcp", "list", "--json"},
		present:     piPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`No global MCP server named %q`, setupServerName),
		next:        "run /reload in each open Pi session",
	},
	{
		name:  "opencode",
		label: "opencode (opencode)",
		bin:   "opencode",
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--global", "--", command, setupMCPArg}
		},
		// "opencode mcp list" can miss a server that was just added; the parsed config is reliable.
		checkArgs:    opencodeConfigArgs(opencodeMinMajor),
		present:      opencodePresent,
		listName:     "config",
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

// agyPresent parses "agy mcp list" table output ("NAME TYPE STATUS COMMAND/URL" or "No MCP servers configured.").
func agyPresent(res setupResult) (setupPresence, error) {
	if res.exitCode != 0 {
		return setupPresence{}, res.describe("the server list failed")
	}
	for _, line := range strings.Split(res.stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "No MCP servers") || strings.HasPrefix(trimmed, "NAME") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) > 0 && fields[0] == setupServerName {
			return setupPresence{registered: true}, nil
		}
	}
	return setupPresence{}, nil
}

// setupResult is what one tool command printed and how it exited.
type setupResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// describe returns an error that names reason and carries the tool's own error text, stderr first and stdout after.
func (r setupResult) describe(reason string) error {
	text := strings.TrimSpace(r.stderr)
	if text == "" {
		text = strings.TrimSpace(r.stdout)
	}
	if text == "" {
		return errors.New(reason)
	}
	return fmt.Errorf("%s: %s", reason, text)
}

// runSetupTool runs bin with args in dir, never through a shell, with stdin closed so that a tool cannot prompt. dir must
// be set: a tool that runs in the caller's folder reads that folder's project entries. It returns the output and the exit
// code. An error means the tool could not start, or ran past setupToolTimeout.
func runSetupTool(ctx context.Context, dir, bin string, args []string) (setupResult, error) {
	if dir == "" {
		return setupResult{}, errors.New("no folder to run " + bin + " in")
	}
	runCtx, cancel := context.WithTimeout(ctx, setupToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // G204: bin is a tool that exec.LookPath found on PATH, and args are fixed or built from the validated setup command.
	cmd.Dir = dir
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

// jsonServer is one entry of a JSON server list. scope is the entry's scope value, or "" when the list has none.
type jsonServer struct {
	name  string
	scope string
}

// jsonServers returns the entries of a JSON server list. The list is an array of objects with a name, or an object whose
// servers key holds such an array, or an object keyed by server name. Any other shape is an error, so that setup never
// adds a server to a list it cannot read.
func jsonServers(data []byte) ([]jsonServer, error) {
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("output is not JSON: %w", err)
	}
	if obj, ok := doc.(map[string]any); ok {
		doc = obj["servers"]
	}
	switch servers := doc.(type) {
	case []any:
		entries := make([]jsonServer, 0, len(servers))
		for _, item := range servers {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("a server entry is not a JSON object")
			}
			name, _ := obj["name"].(string)
			scope, _ := obj["scope"].(string)
			entries = append(entries, jsonServer{name: name, scope: scope})
		}
		return entries, nil
	case map[string]any:
		entries := make([]jsonServer, 0, len(servers))
		for name := range servers {
			entries = append(entries, jsonServer{name: name})
		}
		return entries, nil
	default:
		return nil, errors.New("no server list in the output")
	}
}

// jsonPresent reports whether a JSON server list names the webtile-scrape server. A non-zero exit is not an error here when
// the list still parses, because a tool may exit non-zero for another server's failure. A tool without scopes reports
// the server in the one scope that setup manages.
func jsonPresent(res setupResult) (setupPresence, error) {
	servers, err := jsonServers([]byte(res.stdout))
	if err != nil {
		return setupPresence{}, res.describe(err.Error())
	}
	return setupPresence{registered: slices.ContainsFunc(servers, func(s jsonServer) bool {
		return s.name == setupServerName
	})}, nil
}

// piGlobalScope is the scope of the Pi server that setup adds with "pi mcp add" and removes with "pi mcp remove".
const piGlobalScope = "global"

// piPresent reads "pi mcp list --json". The webtile-scrape server counts as registered only in the global scope. An entry in
// another scope is reported as that scope, and an entry without a scope is an error, because setup cannot tell what it is.
func piPresent(res setupResult) (setupPresence, error) {
	servers, err := jsonServers([]byte(res.stdout))
	if err != nil {
		return setupPresence{}, res.describe(err.Error())
	}
	var presence setupPresence
	for _, s := range servers {
		if s.name != setupServerName {
			continue
		}
		switch s.scope {
		case "":
			return setupPresence{}, fmt.Errorf("the %s entry has no scope", setupServerName)
		case piGlobalScope:
			presence.registered = true
		default:
			presence.otherScope = s.scope
		}
	}
	return presence, nil
}

// claudeScopeLine matches the scope line of "claude mcp get", for example "  Scope: User config (available in all your
// projects)".
var claudeScopeLine = regexp.MustCompile(`(?m)^\s*Scope:\s*(\S+) config\b`)

// claudePresent reads "claude mcp get webtile-scrape". Exit status 1 with "No MCP server named" means the server is not
// registered. The server counts as registered only in the user scope, which is the scope that setup adds to and removes
// from; a local or project entry is reported as that scope.
func claudePresent(res setupResult) (setupPresence, error) {
	if res.exitCode != 0 {
		if strings.Contains(res.stdout+res.stderr, "No MCP server named") {
			return setupPresence{}, nil
		}
		return setupPresence{}, res.describe("claude mcp get failed")
	}
	match := claudeScopeLine.FindStringSubmatch(res.stdout)
	if match == nil {
		return setupPresence{}, res.describe("no scope in the output")
	}
	if match[1] == "User" {
		return setupPresence{registered: true}, nil
	}
	return setupPresence{otherScope: strings.ToLower(match[1])}, nil
}

// textServerListed reports whether a text server list has a line that starts with the webtile-scrape server name. Leading
// status marks such as a check or a cross are skipped. A non-zero exit is an error.
func textServerListed(res setupResult) (bool, error) {
	if res.exitCode != 0 {
		return false, res.describe("the server list failed")
	}
	for _, line := range strings.Split(res.stdout, "\n") {
		trimmed := strings.TrimLeftFunc(line, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		fields := strings.Fields(trimmed)
		if len(fields) > 0 && strings.TrimSuffix(fields[0], ":") == setupServerName {
			return true, nil
		}
	}
	return false, nil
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
func opencodeGate(ctx context.Context, dir, bin string) (string, error) {
	res, err := runSetupTool(ctx, dir, bin, []string{"--version"})
	if err != nil {
		return "", err
	}
	if res.exitCode != 0 {
		return "", res.describe("opencode --version failed")
	}
	version := strings.TrimSpace(res.stdout)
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
