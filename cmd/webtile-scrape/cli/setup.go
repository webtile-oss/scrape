package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/browser"
	"github.com/webtile-oss/scrape/internal/harnesscan"
)

// setupServerName is the MCP server name that every tool gets. setupMCPArg is the argument that starts the stdio server
// after the command, and setupBareCommand is the command name that setup registers when PATH resolves it to this binary.
var (
	setupServerName    = brand.MCPServerName()
	setupBrowserBinEnv = brand.EnvVar("BROWSER_BIN")
)

const (
	setupMCPArg      = "mcp"
	setupBareCommand = brand.BinaryName
)

// setupToolTimeout bounds one tool command, so that a tool that hangs cannot stall setup. Tests shorten it.
var setupToolTimeout = 60 * time.Second

// setupWaitDelay bounds how long setup waits for the output pipes of a tool that was killed at the timeout.
const setupWaitDelay = time.Second

// setupEnv supplies the host facts that setup reads. defaultSetupEnv returns the real host.
type setupEnv struct {
	// home is the user's home directory, which holds the Cursor configuration that Grok Build falls back to. It is "" when
	// the home directory is unknown, and the fallback is then skipped.
	home string
	// userCacheDir returns the user's cache directory, as os.UserCacheDir does. setup creates its empty tool folder under
	// <cache>/webtile/scrape so a TMPDIR inside a project cannot leak project configuration into the tool commands.
	userCacheDir func() (string, error)
	// getenv reads an environment variable, as os.Getenv does.
	getenv func(string) string
	// environ returns the whole environment as KEY=value entries, as os.Environ does. It is the base of the environment
	// of the tool commands. Nil means os.Environ.
	environ func() []string
	// goos is the operating system, as runtime.GOOS reports it. Empty means linux.
	goos string
	// lookPath resolves a command name on PATH. setup uses it to find out whether PATH resolves this binary; the agent
	// tools are found by the harness scan.
	lookPath func(string) (string, error)
	// executable returns the path of the running binary, as os.Executable does.
	executable func() (string, error)
	// argv0 is the name that the binary was started with.
	argv0 string
	// cwd is the caller's working directory. setup looks there once more for a webtile-scrape server in another scope; "" skips
	// that look.
	cwd string
	// euid is the effective user ID, or -1 on a platform without one.
	euid int
	// openTerminal opens the controlling terminal that answers the setup question.
	openTerminal func() (io.ReadCloser, error)
	// findBrowser resolves the Chrome or Chromium binary for an explicit path, as browser.FindBinary does.
	findBrowser func(explicit string) (string, error)
	// now returns the current time, which names backup files.
	now func() time.Time
}

// defaultSetupEnv returns a setupEnv backed by the real host.
func defaultSetupEnv() setupEnv {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	argv0 := ""
	if len(os.Args) > 0 {
		argv0 = os.Args[0]
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	browserEnv := browser.DefaultEnv()
	return setupEnv{
		home:         home,
		userCacheDir: os.UserCacheDir,
		cwd:          cwd,
		getenv:       os.Getenv,
		environ:      os.Environ,
		goos:         runtime.GOOS,
		lookPath:     exec.LookPath,
		executable:   os.Executable,
		argv0:        argv0,
		euid:         effectiveUID(),
		openTerminal: openControllingTerminal,
		findBrowser: func(explicit string) (string, error) {
			return browser.FindBinary(explicit, browserEnv)
		},
		now: time.Now,
	}
}

// setupState is what setup found for one tool and what it does with it.
type setupState int

const (
	// setupChange means the tool's configuration changes: the webtile-scrape server is added or removed.
	setupChange setupState = iota
	// setupUnchanged means the tool is already in the requested state, so setup does not touch it.
	setupUnchanged
	// setupSkipped means the tool is not installed, or cannot take the server yet; the reason is printed.
	setupSkipped
	// setupManual means the change must be made by hand; the instruction is printed.
	setupManual
	// setupFailed means setup could not read the tool's state, so it changes nothing for that tool.
	setupFailed
)

// setupPlan is what setup does for one tool.
type setupPlan struct {
	label  string
	state  setupState
	verb   string
	detail string
	steps  []setupStep
	next   string
	// notes are warnings from the harness scan that the user should read next to the plan.
	notes []string
}

// setupStep is one command or file change of a plan. show is how the user reads it; run performs it.
// notes optionally collects non-fatal warnings emitted after a successful apply.
type setupStep struct {
	show  string
	run   func(ctx context.Context) error
	notes *[]string
}

// setupRun carries the settings of one setup invocation into planning and execution.
type setupRun struct {
	env     setupEnv
	command string
	// skillCommand is the command that the agent skill names. It is command, except that on macOS it stays the bare name
	// when PATH resolves it, because an agent runs shell commands with the user's PATH.
	skillCommand string
	// scan is what the read-only harness scan found. Every question about the state of a tool is answered from it, and no
	// tool command is run to ask.
	scan harnesscan.Result
	// childEnv is the environment of the tool commands that change configuration.
	childEnv   []string
	dry        bool
	undo       bool
	piExposure string
	// isolated is the empty folder that every tool command runs in, so that the caller's folder cannot change what the
	// tools report. It is "" on a dry run, which runs no tool command.
	isolated string
}

// piAdapterDefaultExposure is the Pi MCP exposure mode Scrape defaults to when pi-mcp-adapter is
// detected in Pi's settings.json and --pi-exposure was not explicitly passed. Direct maps to
// directTools: true with the adapter's default server prefix (webtile-scrape_<tool>).
const piAdapterDefaultExposure = "direct"

// effectivePiExposure returns the Pi --exposure value to pass to "pi mcp add": explicit
// --pi-exposure always wins; otherwise when pi-mcp-adapter is installed Scrape defaults to
// "direct"; otherwise empty (Pi built-in codemode default).
func (r setupRun) effectivePiExposure() string {
	if r.piExposure != "" {
		return r.piExposure
	}
	if h := r.scan.Harness("pi"); h != nil && h.PiMCPAdapterInstalled {
		return piAdapterDefaultExposure
	}
	return ""
}

func (r setupRun) toolAddArgs(tool setupTool) []string {
	if tool.name == "pi" {
		return piAddArgsWithExposure(r.command, r.effectivePiExposure())
	}
	return tool.addArgs(r.command)
}

// runSetup implements "webtile-scrape setup [flags]" and returns the process exit code.
func runSetup(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return executeSetup(ctx, args, defaultSetupEnv(), stdout, stderr)
}

// executeSetup connects webtile-scrape to the agent tools that env finds, and returns the process exit code: 0 when every
// tool that was asked for is connected, or the user declined, 1 when a tool could not be read or changed, and 2 for
// usage errors and for a refused root run.
//
// The plan is printed first. Changes run only after a yes: from --yes, or from the controlling terminal.
func executeSetup(ctx context.Context, args []string, env setupEnv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webtile-scrape setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage:")
		_, _ = fmt.Fprintln(stderr, "  webtile-scrape setup [flags]")
		_, _ = fmt.Fprintln(stderr)
		_, _ = fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}
	yes := fs.Bool("yes", false, "add or remove without asking")
	harness := fs.String("harness", "", "comma-separated tools to connect: claude, agy, codex, grok, cursor, pi, opencode, or all (default: all)")
	dry := fs.Bool("dry-run", false, "print the commands and file changes without running or changing anything")
	undo := fs.Bool("undo", false, "remove the "+setupServerName+" server from the tools that setup connects")
	allowRoot := fs.Bool("allow-root", false, "allow running as root, which configures the root user's agents")
	updateCheck := fs.String("update-check", "", "turn the daily release check on or off without asking: on or off")
	skill := fs.String("skill", skillScopeUser, "where to write the agent skill (SKILL.md) that tells agents how to scrape: user (every project), project (this folder), or off")
	piExposure := fs.String("pi-exposure", "", "Pi MCP exposure mode: codemode, deferred, direct, or hidden (empty uses Pi default)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: setup takes no positional arguments")
		return exitUsage
	}
	updateCheckSet := false
	fs.Visit(func(f *flag.Flag) { updateCheckSet = updateCheckSet || f.Name == "update-check" })
	updateCheckValue := ""
	if updateCheckSet {
		if *updateCheck != "on" && *updateCheck != "off" {
			_, _ = fmt.Fprintf(stderr, "webtile-scrape: --update-check must be on or off, got %q\n", *updateCheck)
			return exitUsage
		}
		updateCheckValue = *updateCheck
	}
	if updateCheckSet && *undo {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: --update-check cannot be used with --undo")
		return exitUsage
	}
	switch *skill {
	case skillScopeUser, skillScopeProject, skillScopeOff:
	default:
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --skill must be user, project or off, got %q\n", *skill)
		return exitUsage
	}
	piExp := strings.ToLower(strings.TrimSpace(*piExposure))
	switch piExp {
	case "", "codemode", "deferred", "direct", "hidden":
	default:
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: --pi-exposure must be codemode, deferred, direct, or hidden, got %q\n", *piExposure)
		return exitUsage
	}
	tools, err := selectSetupTools(*harness)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	if env.euid == 0 && !*allowRoot {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: setup refuses to run as root because it would configure root's agents; run it as your user, or pass --allow-root")
		return exitUsage
	}
	command, skillCommand, err := setupCommands(env)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitFailure
	}

	environ := os.Environ
	if env.environ != nil {
		environ = env.environ
	}
	run := setupRun{
		env:          env,
		command:      command,
		skillCommand: skillCommand,
		scan:         harnesscan.Scan(setupProduct(), env.scanEnv()),
		childEnv:     setupChildEnv(environ(), env.cwd, env.home, env.goos),
		dry:          *dry,
		undo:         *undo,
		piExposure:   piExp,
	}
	if !*dry {
		isolated, mkErr := createSetupFolder(env)
		if mkErr != nil {
			_, _ = fmt.Fprintf(stderr, "webtile-scrape: setup: cannot create an empty folder for the tool commands: %v\n", mkErr)
			return exitFailure
		}
		defer removeSetupFolder(stderr, isolated)
		run.isolated = isolated
	}
	plans := make([]setupPlan, 0, len(tools))
	for _, tool := range tools {
		plans = append(plans, run.planTool(tool))
	}
	plans = append(plans, run.planSkills(tools, *skill)...)
	writeSetupPlan(stdout, command, env.goos, plans)
	failures := countSetupState(plans, setupFailed)
	ucPlan := planUpdateCheck(env, updateCheckRequest{value: updateCheckValue, yes: *yes, undo: *undo, dry: *dry}, stdout)
	if ucPlan.failed {
		failures++
	}

	if *dry {
		_, _ = fmt.Fprintln(stdout, "dry run: no tool command was run and no file was changed. The opencode version check runs only on a real run, just before the opencode add.")
		return setupExit(failures)
	}

	changes := countSetupState(plans, setupChange)
	if *undo {
		settingExists := ucPlan.action == updateCheckRemove
		if changes == 0 && !settingExists {
			_, _ = fmt.Fprintln(stdout, "nothing to change")
			return finishSetup(stdout, env, plans, true, failures)
		}
		if !*yes {
			tty, err := env.openTerminal()
			if err != nil {
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so nothing was changed. %s\n", setupNoTerminalHint(command, true, *harness, *skill, runtime.GOOS))
				return setupExit(failures)
			}
			defer func() { _ = tty.Close() }()
			question := "Remove " + setupServerName + " from these tools?"
			if changes == 0 {
				question = "Remove the webtile-scrape update-check setting?"
			}
			if !askSetupReader(stderr, bufio.NewReader(tty), question) {
				_, _ = fmt.Fprintln(stdout, "Nothing was changed.")
				return setupExit(failures)
			}
		}
		failures += applySetupPlans(ctx, plans, true, stdout, stderr)
		if settingExists && removeUpdateCheck(ucPlan.path, stdout) {
			failures++
		}
		return finishSetup(stdout, env, plans, true, failures)
	}

	if changes == 0 {
		switch ucPlan.action {
		case updateCheckAsk:
			tty, err := env.openTerminal()
			if err != nil {
				_, _ = fmt.Fprintln(stdout, updateCheckNoTerminalLine)
				_, _ = fmt.Fprintln(stdout, "nothing to change")
			} else {
				defer func() { _ = tty.Close() }()
				if askAndWriteUpdateCheck(ucPlan, bufio.NewReader(tty), stdout, stderr) {
					failures++
				}
			}
		default:
			if !ucPlan.written {
				_, _ = fmt.Fprintln(stdout, "nothing to change")
			}
		}
		return finishSetup(stdout, env, plans, false, failures)
	}

	var ttyReader *bufio.Reader
	if !*yes {
		tty, err := env.openTerminal()
		if err != nil {
			if ucPlan.action == updateCheckAsk {
				_, _ = fmt.Fprintln(stdout, updateCheckNoTerminalLine)
			}
			hint := setupNoTerminalHint(command, false, *harness, *skill, runtime.GOOS)
			if ucPlan.written {
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so no tools were changed. %s\n", hint)
			} else {
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so nothing was changed. %s\n", hint)
			}
			return setupExit(failures)
		}
		defer func() { _ = tty.Close() }()
		ttyReader = bufio.NewReader(tty)
		if !askSetupReader(stderr, ttyReader, "Add "+setupServerName+" to these tools?") {
			if ucPlan.written {
				_, _ = fmt.Fprintln(stdout, "No tools were changed.")
			} else {
				_, _ = fmt.Fprintln(stdout, "Nothing was changed.")
			}
			return setupExit(failures)
		}
	}

	failures += applySetupPlans(ctx, plans, false, stdout, stderr)
	switch ucPlan.action {
	case updateCheckAsk:
		if askAndWriteUpdateCheck(ucPlan, ttyReader, stdout, stderr) {
			failures++
		}
	}
	return finishSetup(stdout, env, plans, false, failures)
}

// applySetupPlans runs the planned add or remove steps for each tool in setupChange state and returns how many tools failed.
func applySetupPlans(ctx context.Context, plans []setupPlan, undo bool, stdout, stderr io.Writer) int {
	failures := 0
	for i := range plans {
		p := plans[i]
		if p.state != setupChange {
			continue
		}
		err := runSetupSteps(ctx, p.steps)
		var skip *setupSkip
		switch {
		case errors.As(err, &skip):
			plans[i].state, plans[i].detail = setupSkipped, skip.reason
			_, _ = fmt.Fprintf(stdout, "%s: skipped, %s\n", p.label, skip.reason)
		case errors.Is(err, errAlreadyAdded):
			_, _ = fmt.Fprintf(stdout, "%s: already added, not touched\n", p.label)
		case errors.Is(err, errNotAdded):
			_, _ = fmt.Fprintf(stdout, "%s: not added, nothing to remove\n", p.label)
		case err != nil:
			failures++
			_, _ = fmt.Fprintf(stdout, "%s: failed\n", p.label)
			_, _ = fmt.Fprintf(stderr, "webtile-scrape: setup: %s: %v\n", p.label, err)
		case undo || p.verb == "remove":
			_, _ = fmt.Fprintf(stdout, "%s: removed\n", p.label)
			writeApplyNotes(stdout, p.steps)
		case p.verb == "update":
			_, _ = fmt.Fprintf(stdout, "%s: updated\n", p.label)
			writeApplyNotes(stdout, p.steps)
		default:
			_, _ = fmt.Fprintf(stdout, "%s: added\n", p.label)
			writeApplyNotes(stdout, p.steps)
		}
	}
	return failures
}

// writeApplyNotes prints non-fatal post-apply notes indented with four spaces so summary parsers
// treat them as advisory details attached to the preceding status line.
func writeApplyNotes(w io.Writer, steps []setupStep) {
	for _, step := range steps {
		if step.notes == nil {
			continue
		}
		for _, note := range *step.notes {
			_, _ = fmt.Fprintf(w, "    note: %s\n", stripANSI(note))
		}
	}
}

// finishSetup prints the browser check and the next steps for the tools that are connected, and returns the exit code.
// It prints nothing more after an undo.
func finishSetup(stdout io.Writer, env setupEnv, plans []setupPlan, undo bool, failures int) int {
	if undo {
		return setupExit(failures)
	}
	_, _ = fmt.Fprintf(stdout, "browser: %s\n", setupBrowserStatus(env))
	for _, p := range plans {
		connected := p.state == setupUnchanged || (p.state == setupChange && p.verb == "add")
		if connected && p.next != "" {
			_, _ = fmt.Fprintf(stdout, "Next: %s, then ask it to scrape a page.\n", p.next)
		}
	}
	return setupExit(failures)
}

// setupExit returns exitFailure when any tool failed, and exitOK otherwise.
func setupExit(failures int) int {
	if failures > 0 {
		return exitFailure
	}
	return exitOK
}

// setupQuoteShellArg quotes value as one argument for the shell on goos. On POSIX, single quotes hold every character,
// and each embedded single quote is written as '\”. On Windows, PowerShell double quotes are used, so a value with a
// double quote cannot be quoted and returns ok == false.
func setupQuoteShellArg(value, goos string) (string, bool) {
	if goos == "windows" {
		if strings.Contains(value, `"`) {
			return "", false
		}
		return `"` + value + `"`, true
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", true
}

// setupRerunArgs returns the arguments that repeat the setup run without a terminal: --undo when undo is set, --harness
// with the shell-quoted harness list when harness is non-empty, --skill when skill is not the default user scope, and
// --yes. ok is false when harness cannot be quoted on goos.
func setupRerunArgs(undo bool, harness, skill, goos string) (string, bool) {
	parts := []string{"setup"}
	if undo {
		parts = append(parts, "--undo")
	}
	if harness != "" {
		quoted, ok := setupQuoteShellArg(harness, goos)
		if !ok {
			return "", false
		}
		parts = append(parts, "--harness", quoted)
	}
	if skill != "" && skill != skillScopeUser {
		parts = append(parts, "--skill", skill)
	}
	parts = append(parts, "--yes")
	return strings.Join(parts, " "), true
}

// setupRerunHint is the command that makes setup apply the plan without a terminal, in the quoting of the shell on goos.
// It starts with the command that setup registers, so the hint runs as typed: the bare name when PATH resolves to this
// binary. Otherwise the absolute path is quoted. On POSIX, single quotes hold every character, and each embedded quote is
// written as '\”. On Windows, the installer runs in PowerShell, so an absolute path uses the PowerShell call form
// (& "..." ...); a path or harness with a double quote has no hint: ok is false.
func setupRerunHint(command string, undo bool, harness, skill, goos string) (hint string, ok bool) {
	args, ok := setupRerunArgs(undo, harness, skill, goos)
	if !ok {
		return "", false
	}
	if command == setupBareCommand {
		return setupBareCommand + " " + args, true
	}
	quoted, ok := setupQuoteShellArg(command, goos)
	if !ok {
		return "", false
	}
	if goos == "windows" {
		return "& " + quoted + " " + args, true
	}
	return quoted + " " + args, true
}

// setupNoTerminalHint says how to repeat setup without a terminal, for the shell on goos. When the path cannot be quoted,
// it names the folder to run setup from instead.
func setupNoTerminalHint(command string, undo bool, harness, skill, goos string) string {
	if hint, ok := setupRerunHint(command, undo, harness, skill, goos); ok {
		return "Run: " + hint
	}
	args, ok := setupRerunArgs(undo, harness, skill, goos)
	if !ok {
		return "This command has a double quote, which the hint cannot quote. Run setup again with --yes."
	}
	return "This binary's path has a double quote, which the hint cannot quote. Run setup from the folder " +
		filepath.Dir(command) + " instead, with: .\\" + filepath.Base(command) + " " + args
}

// selectSetupTools returns the tools named by the comma-separated list, in setupTools order. An empty list or "all" selects all.
func selectSetupTools(list string) ([]setupTool, error) {
	if list == "" {
		return setupTools, nil
	}
	wanted := make(map[string]bool)
	for raw := range strings.SplitSeq(list, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "all" {
			return setupTools, nil
		}
		idx := -1
		for i, tool := range setupTools {
			if tool.matches(name) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("unknown harness %q (expected claude, agy, codex, grok, cursor, pi, opencode, or all)", name)
		}
		wanted[setupTools[idx].name] = true
	}
	var selected []setupTool
	for _, tool := range setupTools {
		if wanted[tool.name] {
			selected = append(selected, tool)
		}
	}
	return selected, nil
}

// setupCommands returns the command that setup registers for the running binary, and the command that the agent skill
// names.
//
// Off macOS the command is the bare name when PATH resolves that name to this binary, so the registration survives
// updates. On macOS it is the stable absolute path instead: an app started from the desktop gets PATH=/usr/bin:/bin and
// cannot resolve a bare name (exit status 127). The path keeps symbolic links unresolved, so a Homebrew link such as
// /opt/homebrew/bin/webtile-scrape stays the link and never becomes a Cellar path that the next upgrade removes.
// Otherwise the command is the path that the binary was started from, or its executable path.
//
// The skill names the bare name whenever PATH resolves it, because an agent runs shell commands with the user's PATH.
func setupCommands(env setupEnv) (registered, skill string, err error) {
	exe, err := env.executable()
	if err != nil {
		return "", "", fmt.Errorf("cannot locate this binary: %w", err)
	}
	bareOnPath := false
	if found, lerr := env.lookPath(setupBareCommand); lerr == nil && sameFile(found, exe) {
		bareOnPath = true
	}
	registered, err = absoluteSetupCommand(env, exe)
	if err != nil {
		return "", "", err
	}
	if bareOnPath {
		skill = setupBareCommand
		if env.goos != "darwin" {
			registered = setupBareCommand
		}
	} else {
		skill = registered
	}
	return registered, skill, nil
}

// setupCommand returns the command that setup registers for the running binary.
func setupCommand(env setupEnv) (string, error) {
	registered, _, err := setupCommands(env)
	return registered, err
}

// absoluteSetupCommand returns the absolute path to register for the binary at exe, with symbolic links left alone: the
// path that the binary was started from when it names the same file, else, on macOS, the Homebrew or per-user link that
// names it, else exe itself.
func absoluteSetupCommand(env setupEnv, exe string) (string, error) {
	started := env.argv0
	if !strings.ContainsAny(started, `/\`) {
		resolved, err := env.lookPath(started)
		if err != nil {
			started = ""
		} else {
			started = resolved
		}
	}
	if started != "" {
		if abs, err := filepath.Abs(started); err == nil && sameFile(abs, exe) {
			return abs, nil
		}
	}
	if env.goos == "darwin" {
		for _, dir := range darwinToolDirs(env.home) {
			if link := filepath.Join(dir, setupBareCommand); sameFile(link, exe) {
				return link, nil
			}
		}
	}
	return filepath.Abs(exe)
}

// sameFile reports whether a and b name the same file, following symlinks.
func sameFile(a, b string) bool {
	infoA, err := os.Stat(a)
	if err != nil {
		return false
	}
	infoB, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

// planTool returns what setup does for tool. The state of the tool comes from the harness scan: no tool command runs to ask
// for it, so a plan, a dry run and an undo start no MCP server and leave no file behind. A dry run also runs nothing else;
// it shows the command that a real run runs.
func (r setupRun) planTool(tool setupTool) setupPlan {
	h := r.scan.Harness(tool.name)
	if h == nil || !h.Installed {
		if tool.cursorFallback {
			return r.planCursor(tool)
		}
		return setupPlan{label: tool.label, state: setupSkipped, detail: tool.bin + " is not on PATH"}
	}
	bin := toolBinary(h)
	if r.dry {
		return r.planDry(tool, h, bin)
	}

	p := setupPlan{label: tool.label, next: tool.next, notes: planNotes(h)}
	if problem := h.UserFileProblem(); problem != nil {
		return failedPlan(p, fmt.Sprintf("could not read %s's configuration: %s", tool.bin, problem.Message))
	}
	user := h.User()
	note := scopeNote(plannedScopes(h))
	if r.undo {
		if user == nil {
			p.state = setupUnchanged
			p.detail = withNote("not added, nothing to remove", note)
			return p
		}
		if tool.removeArgs == nil {
			p.state = setupManual
			p.detail = tool.manualRemove
			return p
		}
		p.state, p.verb = setupChange, "remove"
		p.detail = note
		p.steps = []setupStep{r.commandStep(tool, bin, "remove", tool.removeArgs)}
		return p
	}
	if user != nil {
		return r.planRegistered(tool, h, bin, user, p, note)
	}

	p.state, p.verb = setupChange, "add"
	p.detail = note
	p.steps = r.addSteps(tool, h, bin)
	if tool.gate != nil {
		p.steps = append([]setupStep{r.gateStep(tool, bin)}, p.steps...)
	}
	return p
}

// setupSkip is the result of a step that finds the tool unable to take the server yet. It is not a failure: setup prints
// the reason and the command to run by hand, and the exit status stays 0.
type setupSkip struct{ reason string }

func (e *setupSkip) Error() string { return e.reason }

// gateStep returns the step that checks, just before an add, that the tool can take the server (for opencode, its
// version). It runs only when the add runs, because reading a version starts the tool, and planning starts no tool.
func (r setupRun) gateStep(tool setupTool, bin string) setupStep {
	return setupStep{
		show: quoteCommand([]string{tool.bin, "--version"}) + " (checked before the add)",
		run: func(ctx context.Context) error {
			reason, err := tool.gate(ctx, r.isolated, bin, r.childEnv)
			if err != nil {
				return fmt.Errorf("could not check the version: %w", err)
			}
			if reason != "" {
				return &setupSkip{reason: reason + ", or add it by hand with: " + quoteCommand(append([]string{tool.bin}, r.toolAddArgs(tool)...))}
			}
			return nil
		},
	}
}

// planRegistered plans a tool that already holds the server in the user scope. The entry is left alone, unless it cannot
// start the server (its command does not exist, or is a bare name that a desktop-launched tool cannot resolve) or, for
// Codex, it does not pass the runtime and data folder variables on. A tool that the user switched off stays off.
func (r setupRun) planRegistered(tool setupTool, h *harnesscan.Harness, bin string, user *harnesscan.Server, p setupPlan, note string) setupPlan {
	if reason := brokenEntryReason(user, r.env.goos); reason != "" && tool.repair {
		p.state, p.verb = setupChange, "update"
		p.detail = withNote("the registered entry is replaced: "+reason, note)
		p.steps = r.repairSteps(tool, h, bin)
		return p
	}
	if tool.name == "pi" && !user.Disabled {
		targetExposure := r.piExposure
		if targetExposure == "" && h.PiMCPAdapterInstalled && user.Exposure == "" {
			targetExposure = piAdapterDefaultExposure
		}
		if targetExposure != "" && !strings.EqualFold(user.Exposure, targetExposure) {
			p.state, p.verb = setupChange, "update"
			detail := "setting Pi exposure to " + targetExposure
			if user.Exposure != "" {
				detail = fmt.Sprintf("changing Pi exposure from %s to %s", user.Exposure, targetExposure)
			} else if r.piExposure == "" && h.PiMCPAdapterInstalled {
				detail = "setting Pi exposure to " + targetExposure + " for pi-mcp-adapter"
			}
			p.detail = withNote(detail, note)
			p.steps = r.repairSteps(tool, h, bin)
			return p
		}
	}
	if missing := missingForwardedEnv(user); tool.forwardEnv && len(missing) > 0 && !user.Disabled {
		p.state, p.verb = setupChange, "update"
		p.detail = withNote("the entry does not pass "+strings.Join(missing, ", ")+" to the server, so the server and the command line can use different folders", note)
		p.steps = []setupStep{r.forwardEnvStep(h)}
		return p
	}
	p.state = setupUnchanged
	p.detail = withNote("already added, not touched", note)
	return p
}

// addSteps returns the steps that add the server with tool: its add command and, for a tool that needs it, the variables
// that the entry passes on to the server.
func (r setupRun) addSteps(tool setupTool, h *harnesscan.Harness, bin string) []setupStep {
	steps := []setupStep{r.commandStep(tool, bin, "add", r.toolAddArgs(tool))}
	if tool.forwardEnv {
		steps = append(steps, r.forwardEnvStep(h))
	}
	return steps
}

// repairSteps returns the steps that replace a registered entry. A tool whose add fails for an existing entry removes it
// first.
func (r setupRun) repairSteps(tool setupTool, h *harnesscan.Harness, bin string) []setupStep {
	steps := r.addSteps(tool, h, bin)
	if !tool.removeFirst || tool.removeArgs == nil {
		return steps
	}
	remove := r.commandStep(tool, bin, "remove", tool.removeArgs)
	return append([]setupStep{{
		show: remove.show,
		run: func(ctx context.Context) error {
			if err := remove.run(ctx); err != nil && !errors.Is(err, errNotAdded) {
				return err
			}
			return nil
		},
	}}, steps...)
}

// forwardEnvStep returns the step that makes the Codex entry pass the runtime and data folder variables on to the server.
func (r setupRun) forwardEnvStep(h *harnesscan.Harness) setupStep {
	path := ""
	if len(h.UserFiles) > 0 {
		path = h.UserFiles[0]
	}
	return setupStep{
		show: fmt.Sprintf("set env_vars = [%s] on [mcp_servers.%s] in %s", strings.Join(codexForwardedEnv, ", "), setupServerName, path),
		run: func(context.Context) error {
			if path == "" {
				return errors.New("the Codex configuration file is unknown")
			}
			return editCodexEnvVars(path, codexForwardedEnv, r.env.scanEnv())
		},
	}
}

// withNote appends note to detail after a semicolon, or returns detail alone when note is "".
func withNote(detail, note string) string {
	if note == "" {
		return detail
	}
	return detail + "; " + note
}

// planDry returns the plan of a dry run for a tool that is installed: the command that a real run would run.
func (r setupRun) planDry(tool setupTool, h *harnesscan.Harness, bin string) setupPlan {
	p := setupPlan{label: tool.label, state: setupChange, next: tool.next}
	args := r.toolAddArgs(tool)
	p.verb = "add"
	if r.undo {
		if tool.removeArgs == nil {
			p.state = setupManual
			p.detail = tool.manualRemove
			return p
		}
		args = tool.removeArgs
		p.verb = "remove"
	}
	p.detail = "whether " + setupServerName + " is already registered is checked on a real run"
	p.steps = []setupStep{r.commandStep(tool, bin, p.verb, args)}
	if tool.forwardEnv && !r.undo {
		p.steps = append(p.steps, r.forwardEnvStep(h))
	}
	return p
}

// planCursor returns the plan for a Grok Build install without the grok command: the Cursor configuration file is the
// place that Grok Build reads, so setup merges the server into it.
func (r setupRun) planCursor(tool setupTool) setupPlan {
	p := setupPlan{label: tool.label, next: tool.next}
	if r.env.home == "" {
		p.state = setupSkipped
		p.detail = tool.bin + " is not on PATH and the home directory is unknown, so the Cursor configuration cannot be found"
		return p
	}
	dir := filepath.Join(r.env.home, ".cursor")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		p.state = setupSkipped
		p.detail = tool.bin + " is not on PATH and " + dir + " does not exist"
		return p
	}
	path := filepath.Join(dir, "mcp.json")
	file, err := loadCursorMCP(path)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	registered, err := file.registered()
	if err != nil {
		return failedPlan(p, err.Error())
	}
	p.detail = tool.bin + " is not on PATH, so " + path + " is used"
	if r.undo {
		if !registered {
			p.state = setupUnchanged
			p.detail = "not added, nothing to remove"
			return p
		}
		p.state, p.verb = setupChange, "remove"
		p.steps = []setupStep{r.cursorStep(file, nil)}
		return p
	}
	if registered {
		p.state = setupUnchanged
		p.detail = "already added to " + path + ", not touched"
		return p
	}
	p.state, p.verb = setupChange, "add"
	p.steps = []setupStep{r.cursorStep(file, cursorEntry(r.command))}
	return p
}

// failedPlan marks p as failed with reason.
func failedPlan(p setupPlan, reason string) setupPlan {
	p.state = setupFailed
	p.detail = reason
	return p
}

// errAlreadyAdded and errNotAdded are the results of an add or a remove that the tool's output reports as a no-op. They are
// not failures: the server is already in the state that was asked for.
var (
	errAlreadyAdded = errors.New("the server is already added")
	errNotAdded     = errors.New("the server is not added")
)

// createSetupFolder creates an empty temporary folder under os.UserCacheDir()/webtile/scrape/ for the tool commands to run in.
// Keeping it under the user's cache directory rather than TMPDIR prevents tools that walk parent folders (such as Codex
// and Claude) from picking up project configuration when TMPDIR sits inside a project.
func createSetupFolder(env setupEnv) (string, error) {
	cacheDirFn := env.userCacheDir
	if cacheDirFn == nil {
		cacheDirFn = os.UserCacheDir
	}
	cacheDir, err := cacheDirFn()
	if err != nil {
		return "", err
	}
	if cacheDir == "" {
		return "", errors.New("user cache directory is empty")
	}
	parent := brand.DirPath(cacheDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "setup-")
}

// removeSetupFolder removes the empty folder that setup ran the tool commands in. It never removes a folder that has files
// in it: a failure is reported on stderr and the folder is left in place.
func removeSetupFolder(stderr io.Writer, dir string) {
	if err := os.Remove(dir); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: setup: could not remove the folder %s: %v\n", dir, err)
	}
}

// commandStep returns the step that runs args with the tool at bin, in the empty folder. verb is "add" or "remove". Its
// show text names the tool as the user types it.
func (r setupRun) commandStep(tool setupTool, bin, verb string, args []string) setupStep {
	if verb == "add" && tool.verifiedAdd {
		return r.verifiedAddStep(tool, bin, args)
	}
	return setupStep{
		show: quoteCommand(append([]string{tool.bin}, args...)),
		run: func(ctx context.Context) error {
			res, err := runSetupTool(ctx, r.isolated, bin, args, r.childEnv)
			if err != nil {
				return err
			}
			output := stripANSI(res.stdout + res.stderr)
			if verb == "add" && tool.addedText != "" && strings.Contains(output, tool.addedText) {
				return errAlreadyAdded
			}
			if verb == "remove" && tool.missingText != "" && strings.Contains(output, tool.missingText) {
				return errNotAdded
			}
			if res.exitCode != 0 {
				return res.describe(fmt.Sprintf("%s exited with status %d", tool.bin, res.exitCode))
			}
			return nil
		},
	}
}

// verifiedAddStep runs "add" for opencode, snapshotting global config files first, verifying the
// active binary can read the result (restoring the files on failure), and recording any stale or
// failing secondary opencode installs as non-fatal notes.
func (r setupRun) verifiedAddStep(tool setupTool, bin string, args []string) setupStep {
	var notes []string
	return setupStep{
		show:  quoteCommand(append([]string{tool.bin}, args...)),
		notes: &notes,
		run: func(ctx context.Context) error {
			snaps, err := snapshotFiles(opencodeConfigFiles(r.env))
			if err != nil {
				return fmt.Errorf("back up the %s config before adding: %w", tool.bin, err)
			}
			res, err := runSetupTool(ctx, r.isolated, bin, args, r.childEnv)
			if err == nil && res.exitCode != 0 {
				err = res.describe(fmt.Sprintf("%s exited with status %d", tool.bin, res.exitCode))
			}
			var warnings []string
			if err == nil {
				var scanned []harnesscan.Binary
				if h := r.scan.Harness(tool.name); h != nil {
					scanned = h.Binaries
				}
				warnings, err = verifyOpencodeReaders(ctx, r.isolated, opencodeBinaries(r.env, bin, scanned), r.childEnv)
			}
			if err == nil {
				notes = append(notes[:0], warnings...)
				return nil
			}
			if rerr := restoreFiles(snaps); rerr != nil {
				return errors.Join(err, fmt.Errorf("restoring the %s config also failed: %w", tool.bin, rerr))
			}
			return fmt.Errorf("%w (setup restored the previous %s config)", err, tool.bin)
		},
	}
}

// cursorStep returns the step that writes file: entry is set as mcpServers.<setupServerName>, or removed when entry is nil.
func (r setupRun) cursorStep(file cursorMCPFile, entry map[string]any) setupStep {
	now := r.env.now()
	backup := cursorBackupPath(file.path, now)
	var show string
	switch {
	case entry == nil:
		show = fmt.Sprintf("back up %s to %s, then remove mcpServers.%s from %s", file.path, backup, setupServerName, file.path)
	case file.exists:
		show = fmt.Sprintf("back up %s to %s, then add mcpServers.%s to %s", file.path, backup, setupServerName, file.path)
	default:
		show = fmt.Sprintf("create %s with mcpServers.%s", file.path, setupServerName)
	}
	return setupStep{
		show: show,
		run: func(context.Context) error {
			current, err := loadCursorMCP(file.path)
			if err != nil {
				return err
			}
			updated, err := current.withServer(entry)
			if err != nil {
				return err
			}
			_, err = updated.save(now)
			return err
		},
	}
}

// runSetupSteps runs steps in order and stops at the first failure.
func runSetupSteps(ctx context.Context, steps []setupStep) error {
	for _, step := range steps {
		if err := step.run(ctx); err != nil {
			return err
		}
	}
	return nil
}

// countSetupState returns how many plans are in state.
func countSetupState(plans []setupPlan, state setupState) int {
	n := 0
	for _, p := range plans {
		if p.state == state {
			n++
		}
	}
	return n
}

// writeSetupPlan prints the command that setup registers and, for each tool, what setup does, followed by the warnings of
// the harness scan about that tool.
func writeSetupPlan(w io.Writer, command, goos string, plans []setupPlan) {
	_, _ = fmt.Fprintf(w, "command: %s\n", describeSetupCommand(command, goos))
	for _, p := range plans {
		switch p.state {
		case setupChange:
			header := fmt.Sprintf("%s: %s", p.label, p.verb)
			if p.detail != "" {
				header += " (" + p.detail + ")"
			}
			_, _ = fmt.Fprintln(w, header)
			for _, step := range p.steps {
				_, _ = fmt.Fprintf(w, "    %s\n", step.show)
			}
		case setupUnchanged:
			_, _ = fmt.Fprintf(w, "%s: %s\n", p.label, p.detail)
		case setupSkipped:
			_, _ = fmt.Fprintf(w, "%s: skipped, %s\n", p.label, p.detail)
		case setupManual:
			_, _ = fmt.Fprintf(w, "%s: by hand, %s\n", p.label, p.detail)
		case setupFailed:
			_, _ = fmt.Fprintf(w, "%s: failed, %s\n", p.label, p.detail)
		}
		for _, note := range p.notes {
			_, _ = fmt.Fprintf(w, "    note: %s\n", note)
		}
	}
}

// describeSetupCommand explains which command setup registers.
func describeSetupCommand(command, goos string) string {
	switch {
	case command == setupBareCommand:
		return "webtile-scrape (PATH resolves it to this binary, so the name survives updates)"
	case goos == "darwin":
		return command + " (absolute path: a tool started from the macOS desktop has no shell PATH, so a bare name would fail)"
	default:
		return command + " (this binary; webtile-scrape is not on PATH as this binary)"
	}
}

// quoteCommand joins argv for display. An argument with a space is wrapped in double quotes.
func quoteCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		if strings.ContainsAny(arg, " \t") {
			parts[i] = `"` + arg + `"`
		} else {
			parts[i] = arg
		}
	}
	return strings.Join(parts, " ")
}

// setupBrowserStatus reports the browser that browser tabs would launch, or the doctor's hint when none is found. It
// downloads nothing and starts no browser.
func setupBrowserStatus(env setupEnv) string {
	path, err := env.findBrowser(env.getenv(setupBrowserBinEnv))
	if err != nil {
		return browserMissingDetail
	}
	return "found " + path
}

// askSetupReader prints question on stderr and reads one answer line from r. Reusing a single *bufio.Reader across
// multiple questions on the same terminal preserves buffered type-ahead. An empty answer, y, or yes is a yes; any other
// answer, or the end of input, is a no.
func askSetupReader(stderr io.Writer, r *bufio.Reader, question string) bool {
	_, _ = fmt.Fprintf(stderr, "%s [Y/n] ", question)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "y", "yes":
		return true
	default:
		return false
	}
}
