package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/webtile-oss/scrape/internal/updatecheck"
)

// setupUpdateCheckQuestion is the question that setup asks once about the daily release check.
const setupUpdateCheckQuestion = "Check GitHub once a day for new webtile-scrape releases? Your agent tells you when one is out."

// updateCheckNoTerminalLine is printed when setup cannot open a terminal to ask about the daily release check.
const updateCheckNoTerminalLine = "update check: off, not asked: no terminal to answer on. Turn it on with: webtile-scrape setup --update-check=on"

// releaseCheckSettingPath returns the setting file of the daily release check. A test replaces it, so that no setup run
// reads or writes the real user config directory.
var releaseCheckSettingPath = updatecheck.SettingPath

// updateCheckRequest is what the setup command line asks of the daily release check.
type updateCheckRequest struct {
	// value is "on" or "off" when --update-check names one, and "" otherwise.
	value string
	// yes answers the question with yes, as --yes does for the other questions of setup.
	yes bool
	// undo removes the setting file.
	undo bool
	// dry writes nothing and asks nothing.
	dry bool
}

// updateCheckAction is what remains for the daily release check after setup prints its plan.
type updateCheckAction int

const (
	// updateCheckDone means the status, dry-run plan, explicit flag write, or error was already handled.
	updateCheckDone updateCheckAction = iota
	// updateCheckAsk means no setting file exists and WEBTILE_SCRAPE_UPDATE_CHECK is unset, so setup should ask on the terminal.
	updateCheckAsk
	// updateCheckRemove means --undo found an existing setting file to remove after confirmation.
	updateCheckRemove
)

// updateCheckPlan is the planned update-check work for one setup run.
type updateCheckPlan struct {
	action   updateCheckAction
	path     string
	envValue string
	// written reports whether planning already wrote the setting file (from --update-check=on|off).
	written bool
	// failed reports whether planning failed to locate, inspect, read, or write the setting file.
	failed bool
}

// planUpdateCheck resolves what setup will do for the daily release check, printing the plan or status line on stdout.
// It never opens a terminal, and on --undo it never deletes the setting file (that waits for confirmation). Only an
// explicit --update-check=on|off on a non-dry run writes immediately.
func planUpdateCheck(env setupEnv, req updateCheckRequest, stdout io.Writer) updateCheckPlan {
	path, err := releaseCheckSettingPath()
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, the user config directory is unknown: %v\n", err)
		return updateCheckPlan{action: updateCheckDone, failed: true}
	}
	envValue := env.getenv(updatecheck.EnvVar)

	// --undo checks only whether a setting file exists (without parsing it, so an unreadable file is still removable) and
	// defers deletion until after confirmation.
	if req.undo {
		if req.dry {
			_, _ = fmt.Fprintf(stdout, "update check: would remove the setting %s\n", path)
			return updateCheckPlan{action: updateCheckDone}
		}
		if path == "" {
			_, _ = fmt.Fprintln(stdout, "update check: not set, nothing to remove")
			return updateCheckPlan{action: updateCheckDone}
		}
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			_, _ = fmt.Fprintln(stdout, "update check: not set, nothing to remove")
			return updateCheckPlan{action: updateCheckDone}
		}
		if err != nil {
			_, _ = fmt.Fprintf(stdout, "update check: not changed, check update check setting %s: %v\n", path, err)
			return updateCheckPlan{action: updateCheckDone, failed: true}
		}
		_, _ = fmt.Fprintf(stdout, "update check: remove setting %s\n", path)
		return updateCheckPlan{action: updateCheckRemove, path: path}
	}

	// --update-check replaces the setting file whatever it holds, so it never reads it.
	if req.value != "" {
		failed := writeUpdateCheck(path, req.value == "on", envValue, req.dry, stdout)
		return updateCheckPlan{
			action:  updateCheckDone,
			written: !req.dry && !failed,
			failed:  failed,
		}
	}

	state, err := updatecheck.Resolve(envValue, path)
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return updateCheckPlan{action: updateCheckDone, failed: true}
	}
	switch state.Source {
	case updatecheck.EnvVar:
		_, _ = fmt.Fprintf(stdout, "update check: %s, %s, so the setting file is not asked about. Unset %s to use the setting file.\n",
			updateCheckStateWord(state.On), describeUpdateCheckSource(state), updatecheck.EnvVar)
		return updateCheckPlan{action: updateCheckDone}
	case updatecheck.SourceFile:
		if state.On {
			_, _ = fmt.Fprintf(stdout, "update check: on, %s. Turn it off with: webtile-scrape setup --update-check=off\n", describeUpdateCheckSource(state))
			return updateCheckPlan{action: updateCheckDone}
		}
		_, _ = fmt.Fprintf(stdout, "update check: off, %s. Turn it on with: webtile-scrape setup --update-check=on\n", describeUpdateCheckSource(state))
		return updateCheckPlan{action: updateCheckDone}
	}

	// --yes answers the questions about the agent tools. It never answers this one: the daily release check contacts GitHub,
	// so it stays off until --update-check=on or a "y" on the terminal turns it on.
	if req.yes {
		_, _ = fmt.Fprintln(stdout, "update check: off (not set); --yes never turns the daily release check on. Turn it on with: webtile-scrape setup --update-check=on")
		return updateCheckPlan{action: updateCheckDone}
	}
	if req.dry {
		_, _ = fmt.Fprintln(stdout, "update check: off; a real run asks about it, or turns it on with --update-check=on")
		return updateCheckPlan{action: updateCheckDone}
	}
	return updateCheckPlan{action: updateCheckAsk, path: path, envValue: envValue}
}

// askAndWriteUpdateCheck asks the daily release check question on r and writes the answer to p.path.
func askAndWriteUpdateCheck(p updateCheckPlan, r *bufio.Reader, stdout, stderr io.Writer) (failed bool) {
	return writeUpdateCheck(p.path, askSetupReader(stderr, r, setupUpdateCheckQuestion), p.envValue, false, stdout)
}

// updateCheckStateWord returns "on" when on is true and "off" otherwise.
func updateCheckStateWord(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// writeUpdateCheck saves on in the setting file at path. envValue is the environment value, which overrides the setting
// file at run time. A dry run only reports what it would save.
func writeUpdateCheck(path string, on bool, envValue string, dry bool, stdout io.Writer) (failed bool) {
	want := updateCheckStateWord(on)
	if dry {
		_, _ = fmt.Fprintf(stdout, "update check: would be set to %s in %s\n", want, path)
		return false
	}
	if path == "" {
		_, _ = fmt.Fprintln(stdout, "update check: not changed, the update check setting path is empty")
		return true
	}
	if err := updatecheck.WriteSetting(path, on); err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return true
	}
	line := fmt.Sprintf("update check: %s, saved in %s", want, path)
	if envValue != "" {
		line += fmt.Sprintf("; %s=%s still decides when webtile-scrape runs", updatecheck.EnvVar, envValue)
	}
	_, _ = fmt.Fprintln(stdout, line)
	return false
}

// removeUpdateCheck removes the setting file at path.
func removeUpdateCheck(path string, stdout io.Writer) (failed bool) {
	removed, err := updatecheck.RemoveSetting(path)
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return true
	}
	if !removed {
		_, _ = fmt.Fprintln(stdout, "update check: not set, nothing to remove")
		return false
	}
	_, _ = fmt.Fprintf(stdout, "update check: setting removed from %s\n", path)
	return false
}
