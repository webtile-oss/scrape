package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/updatecheck"
)

// updateCheckSettingFile returns the setting file of the fixture, which newSetupFixture points the release check at.
func updateCheckSettingFile(t *testing.T) string {
	t.Helper()
	path, err := releaseCheckSettingPath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// requireUpdateCheckSetting fails the test unless the setting file holds want (with exact JSON), or holds no setting
// when want is nil.
func requireUpdateCheckSetting(t *testing.T, path string, want *bool) {
	t.Helper()
	on, found, err := updatecheck.ReadSetting(path)
	if err != nil {
		t.Fatalf("ReadSetting: %v", err)
	}
	if want == nil {
		if found {
			t.Fatalf("setting file exists with on=%t, want none", on)
		}
		return
	}
	if !found || on != *want {
		t.Fatalf("setting = (on %t, found %t), want on %t", on, found, *want)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: path is the test fixture setting file in t.TempDir().
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	wantJSON := fmt.Sprintf("{\"enabled\":%t}\n", *want)
	if string(raw) != wantJSON {
		t.Fatalf("setting file bytes = %q, want %q", string(raw), wantJSON)
	}
}

// failTerminal returns an openTerminal function that fails the test if called, proving no terminal input was read.
func failTerminal(t *testing.T, reason string) func() (io.ReadCloser, error) {
	t.Helper()
	return func() (io.ReadCloser, error) {
		t.Fatal(reason)
		return nil, errors.New("unreachable")
	}
}

// boolPtr returns a pointer to b.
func boolPtr(b bool) *bool { return &b }

func TestSetupUpdateCheckQuestionAnswers(t *testing.T) {
	tests := []struct {
		name      string
		answer    string
		wantState *bool
	}{
		{name: "enter means on", answer: "\n", wantState: boolPtr(true)},
		{name: "y means on", answer: "y\n", wantState: boolPtr(true)},
		{name: "n means off", answer: "n\n", wantState: boolPtr(false)},
		{name: "end of input means off", answer: "", wantState: boolPtr(false)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			env := f.env()
			env.openTerminal = setupTerminal(tt.answer)

			code, stdout, stderr := f.run(env)
			if code != 0 {
				t.Fatalf("exit code = %d (stderr %q)", code, stderr)
			}
			if !strings.Contains(stderr, setupUpdateCheckQuestion+" [Y/n] ") {
				t.Fatalf("question missing from stderr: %q", stderr)
			}
			requireUpdateCheckSetting(t, updateCheckSettingFile(t), tt.wantState)
			if !strings.Contains(stdout, "update check: ") {
				t.Fatalf("stdout does not report the update check:\n%s", stdout)
			}
		})
	}
}

func TestSetupUpdateCheckAsksOnceAndNotOnRerun(t *testing.T) {
	tests := []struct {
		name      string
		answer    string
		wantOn    bool
		wantRerun string
	}{
		{
			name:      "no writes false and second run does not ask",
			answer:    "n\n",
			wantOn:    false,
			wantRerun: "update check: off, set in the setting file. Turn it on with: webtile-scrape setup --update-check=on",
		},
		{
			name:      "end of input writes false and second run does not ask",
			answer:    "",
			wantOn:    false,
			wantRerun: "update check: off, set in the setting file. Turn it on with: webtile-scrape setup --update-check=on",
		},
		{
			name:      "yes writes true and second run does not ask",
			answer:    "y\n",
			wantOn:    true,
			wantRerun: "update check: on, set in the setting file. Turn it off with: webtile-scrape setup --update-check=off",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			path := updateCheckSettingFile(t)

			firstEnv := f.env()
			firstEnv.openTerminal = setupTerminal(tt.answer)
			code, _, stderr := f.run(firstEnv)
			if code != 0 {
				t.Fatalf("first run exit code = %d (stderr %q)", code, stderr)
			}
			if !strings.Contains(stderr, setupUpdateCheckQuestion+" [Y/n] ") {
				t.Fatalf("first run did not ask the question: %q", stderr)
			}
			requireUpdateCheckSetting(t, path, boolPtr(tt.wantOn))

			secondEnv := f.env()
			secondEnv.openTerminal = failTerminal(t, "re-run with an existing setting file must not open the terminal")
			code, stdout, stderr := f.run(secondEnv)
			if code != 0 {
				t.Fatalf("second run exit code = %d (stderr %q)", code, stderr)
			}
			if strings.Contains(stderr, setupUpdateCheckQuestion) || strings.Contains(stderr, "[Y/n]") {
				t.Fatalf("second run asked a question: %q", stderr)
			}
			if !strings.Contains(stdout, tt.wantRerun) {
				t.Fatalf("second run stdout does not contain %q:\n%s", tt.wantRerun, stdout)
			}
			requireUpdateCheckSetting(t, path, boolPtr(tt.wantOn))
		})
	}
}

func TestSetupUpdateCheckRerunWithPendingToolDoesNotAskUpdateCheck(t *testing.T) {
	f := newSetupFixture(t, "claude")
	path := updateCheckSettingFile(t)
	if err := updatecheck.WriteSetting(path, false); err != nil {
		t.Fatal(err)
	}
	opens := 0
	env := f.env()
	env.openTerminal = func() (io.ReadCloser, error) {
		opens++
		return io.NopCloser(strings.NewReader("n\n")), nil
	}

	code, stdout, stderr := f.run(env)
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if opens != 1 {
		t.Fatalf("openTerminal called %d times, want 1 (only for the pending tool question)", opens)
	}
	if strings.Contains(stderr, setupUpdateCheckQuestion) {
		t.Fatalf("update-check question appeared on stderr with setting file present: %q", stderr)
	}
	if !strings.Contains(stderr, "Add webtile-scrape to these tools? [Y/n] ") {
		t.Fatalf("tool question missing from stderr: %q", stderr)
	}
	wantLine := "update check: off, set in the setting file. Turn it on with: webtile-scrape setup --update-check=on"
	if !strings.Contains(stdout, wantLine) {
		t.Fatalf("stdout does not contain %q:\n%s", wantLine, stdout)
	}
	requireUpdateCheckSetting(t, path, boolPtr(false))
}

// TestSetupUpdateCheckYesFlagLeavesItOff checks that --yes never turns the daily release check on: it contacts GitHub, so
// only --update-check=on or an answer of yes on the terminal enables it.
func TestSetupUpdateCheckYesFlagLeavesItOff(t *testing.T) {
	f := newSetupFixture(t, "claude")
	env := f.env()
	env.openTerminal = failTerminal(t, "--yes must not open the terminal")

	code, stdout, stderr := f.run(env, "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if strings.Contains(stderr, "[Y/n]") {
		t.Fatalf("--yes asked a question: %q", stderr)
	}
	requireUpdateCheckSetting(t, updateCheckSettingFile(t), nil)
	for _, want := range []string{
		"update check: off (not set); --yes never turns the daily release check on. Turn it on with: webtile-scrape setup --update-check=on",
		"Claude Code (claude): added",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout does not contain %q:\n%s", want, stdout)
		}
	}

	// A resolved on-state still comes from the file or the variable, never from --yes.
	code, stdout, _ = f.run(env, "--yes", "--update-check=on")
	if code != 0 || !strings.Contains(stdout, "update check: on, saved in ") {
		t.Fatalf("--update-check=on with --yes: code %d, stdout:\n%s", code, stdout)
	}
	requireUpdateCheckSetting(t, updateCheckSettingFile(t), boolPtr(true))
}

func TestSetupUpdateCheckYesFlagRespectsExistingFile(t *testing.T) {
	tests := []struct {
		name     string
		existing bool
		wantLine string
	}{
		{
			name:     "keeps off when file says off",
			existing: false,
			wantLine: "update check: off, set in the setting file. Turn it on with: webtile-scrape setup --update-check=on",
		},
		{
			name:     "keeps on when file says on",
			existing: true,
			wantLine: "update check: on, set in the setting file. Turn it off with: webtile-scrape setup --update-check=off",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			path := updateCheckSettingFile(t)
			if err := updatecheck.WriteSetting(path, tt.existing); err != nil {
				t.Fatal(err)
			}
			env := f.env()
			env.openTerminal = failTerminal(t, "--yes with an existing setting file must not open the terminal")

			code, stdout, stderr := f.run(env, "--yes")
			if code != 0 {
				t.Fatalf("exit code = %d (stderr %q)", code, stderr)
			}
			if strings.Contains(stderr, setupUpdateCheckQuestion) || strings.Contains(stderr, "[Y/n]") {
				t.Fatalf("--yes asked a question: %q", stderr)
			}
			if !strings.Contains(stdout, tt.wantLine) {
				t.Fatalf("stdout does not contain %q:\n%s", tt.wantLine, stdout)
			}
			requireUpdateCheckSetting(t, path, boolPtr(tt.existing))
		})
	}
}

func TestSetupUpdateCheckFlagSetsWithoutAsking(t *testing.T) {
	tests := []struct {
		name     string
		existing *bool
		value    string
		want     bool
	}{
		{name: "on from absent", value: "on", want: true},
		{name: "off from absent", value: "off", want: false},
		{name: "on flips existing off", existing: boolPtr(false), value: "on", want: true},
		{name: "off flips existing on", existing: boolPtr(true), value: "off", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			path := updateCheckSettingFile(t)
			if tt.existing != nil {
				if err := updatecheck.WriteSetting(path, *tt.existing); err != nil {
					t.Fatal(err)
				}
			}
			env := f.env()
			env.openTerminal = failTerminal(t, "--update-check must not open the terminal")

			code, _, stderr := f.run(env, "--update-check="+tt.value)
			if code != 0 {
				t.Fatalf("exit code = %d (stderr %q)", code, stderr)
			}
			if strings.Contains(stderr, "[Y/n]") {
				t.Fatalf("--update-check asked a question: %q", stderr)
			}
			requireUpdateCheckSetting(t, path, &tt.want)
		})
	}
}

func TestSetupUpdateCheckFlagRejectsOtherValues(t *testing.T) {
	f := newSetupFixture(t)
	code, stdout, stderr := f.run(f.env(), "--update-check=maybe")
	if code != 2 {
		t.Fatalf("exit code = %d, want 2 (stdout %q)", code, stdout)
	}
	if !strings.Contains(stderr, "--update-check must be on or off") {
		t.Fatalf("stderr = %q, want the value error", stderr)
	}
	requireUpdateCheckSetting(t, updateCheckSettingFile(t), nil)
}

func TestSetupUpdateCheckWithoutTerminalLeavesSettingAlone(t *testing.T) {
	f := newSetupFixture(t)
	code, stdout, stderr := f.run(f.env())
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if strings.Contains(stderr, setupUpdateCheckQuestion) || strings.Contains(stderr, "[Y/n]") {
		t.Fatalf("setup without a terminal printed a prompt: %q", stderr)
	}
	if !strings.Contains(stdout, "update check: off, not asked: no terminal to answer on. Turn it on with: webtile-scrape setup --update-check=on") {
		t.Fatalf("stdout does not say the check was not asked:\n%s", stdout)
	}
	requireUpdateCheckSetting(t, updateCheckSettingFile(t), nil)
}

func TestSetupUpdateCheckDryRunWritesNothingAndAsksNothing(t *testing.T) {
	tests := []struct {
		name     string
		existing *bool
		args     []string
		wantOut  string
	}{
		{
			name:    "absent without yes shows ask plan",
			args:    []string{"--dry-run"},
			wantOut: "update check: off; a real run asks about it, or turns it on with --update-check=on",
		},
		{
			name:    "absent with yes stays off",
			args:    []string{"--dry-run", "--yes"},
			wantOut: "update check: off (not set); --yes never turns the daily release check on",
		},
		{
			name:    "absent with explicit off shows planned off",
			args:    []string{"--dry-run", "--update-check=off"},
			wantOut: "update check: would be set to off",
		},
		{
			name:     "existing off reports file state without yes",
			existing: boolPtr(false),
			args:     []string{"--dry-run"},
			wantOut:  "update check: off, set in the setting file. Turn it on with: webtile-scrape setup --update-check=on",
		},
		{
			name:     "existing off reports file state even with yes",
			existing: boolPtr(false),
			args:     []string{"--dry-run", "--yes"},
			wantOut:  "update check: off, set in the setting file. Turn it on with: webtile-scrape setup --update-check=on",
		},
		{
			name:     "existing on reports file state",
			existing: boolPtr(true),
			args:     []string{"--dry-run"},
			wantOut:  "update check: on, set in the setting file. Turn it off with: webtile-scrape setup --update-check=off",
		},
		{
			name:     "existing on with undo shows planned removal",
			existing: boolPtr(true),
			args:     []string{"--dry-run", "--undo"},
			wantOut:  "update check: would remove the setting",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			path := updateCheckSettingFile(t)
			if tt.existing != nil {
				if err := updatecheck.WriteSetting(path, *tt.existing); err != nil {
					t.Fatal(err)
				}
			}
			env := f.env()
			env.openTerminal = failTerminal(t, "a dry run must not open the terminal")

			code, stdout, stderr := f.run(env, tt.args...)
			if code != 0 {
				t.Fatalf("exit code = %d (stderr %q)", code, stderr)
			}
			if strings.Contains(stderr, setupUpdateCheckQuestion) || strings.Contains(stderr, "[Y/n]") {
				t.Fatalf("dry run printed a prompt: %q", stderr)
			}
			if !strings.Contains(stdout, tt.wantOut) {
				t.Fatalf("dry run stdout does not contain %q:\n%s", tt.wantOut, stdout)
			}
			requireUpdateCheckSetting(t, path, tt.existing)
		})
	}
}

func TestSetupUpdateCheckUndoRemovesTheSettingAndNextRunAsksAgain(t *testing.T) {
	f := newSetupFixture(t)
	path := updateCheckSettingFile(t)

	// First run: user declines, which persists enabled:false.
	env := f.env()
	env.openTerminal = setupTerminal("n\n")
	if code, _, stderr := f.run(env); code != 0 {
		t.Fatalf("first setup exit code = %d (stderr %q)", code, stderr)
	}
	requireUpdateCheckSetting(t, path, boolPtr(false))

	// Undo with --yes removes the setting file without needing a terminal.
	code, stdout, stderr := f.run(f.env(), "--undo", "--yes")
	if code != 0 {
		t.Fatalf("undo exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "update check: setting removed from "+path) {
		t.Fatalf("stdout does not report the removal:\n%s", stdout)
	}
	requireUpdateCheckSetting(t, path, nil)

	// Second undo reports nothing to remove and never opens a terminal.
	secondUndoEnv := f.env()
	secondUndoEnv.openTerminal = failTerminal(t, "undo with nothing to remove must not open the terminal")
	_, stdout, _ = f.run(secondUndoEnv, "--undo")
	if !strings.Contains(stdout, "update check: not set, nothing to remove") {
		t.Fatalf("second undo stdout = %q, want nothing to remove", stdout)
	}
	if !strings.Contains(stdout, "nothing to change") {
		t.Fatalf("second undo stdout = %q, want nothing to change", stdout)
	}

	// Next setup run asks again because the setting file was removed.
	againEnv := f.env()
	againEnv.openTerminal = setupTerminal("y\n")
	code, stdout, stderr = f.run(againEnv)
	if code != 0 {
		t.Fatalf("setup after undo exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, setupUpdateCheckQuestion+" [Y/n] ") {
		t.Fatalf("setup after undo did not ask again: %q", stderr)
	}
	if !strings.Contains(stdout, "update check: on, saved in "+path) {
		t.Fatalf("setup after undo stdout does not report saving:\n%s", stdout)
	}
	requireUpdateCheckSetting(t, path, boolPtr(true))
}

func TestSetupUpdateCheckEnvironmentDecides(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		existing *bool
		args     []string
		wantLine string
		wantCode int
	}{
		{
			name:     "env off is not asked about",
			envValue: "off",
			wantLine: "update check: off, set by WEBTILE_SCRAPE_UPDATE_CHECK, so the setting file is not asked about",
			wantCode: 0,
		},
		{
			name:     "env on is reported as on and not asked about",
			envValue: "on",
			wantLine: "update check: on, set by WEBTILE_SCRAPE_UPDATE_CHECK, so the setting file is not asked about",
			wantCode: 0,
		},
		{
			name:     "env on with yes does not create setting file",
			envValue: "on",
			args:     []string{"--yes"},
			wantLine: "update check: on, set by WEBTILE_SCRAPE_UPDATE_CHECK, so the setting file is not asked about",
			wantCode: 0,
		},
		{
			name:     "env off leaves existing on file untouched",
			envValue: "off",
			existing: boolPtr(true),
			wantLine: "update check: off, set by WEBTILE_SCRAPE_UPDATE_CHECK, so the setting file is not asked about",
			wantCode: 0,
		},
		{
			name:     "env on leaves existing off file untouched",
			envValue: "on",
			existing: boolPtr(false),
			wantLine: "update check: on, set by WEBTILE_SCRAPE_UPDATE_CHECK, so the setting file is not asked about",
			wantCode: 0,
		},
		{
			name:     "invalid env is an error",
			envValue: "yes",
			wantLine: "WEBTILE_SCRAPE_UPDATE_CHECK must be on or off, got \"yes\"",
			wantCode: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			path := updateCheckSettingFile(t)
			if tt.existing != nil {
				if err := updatecheck.WriteSetting(path, *tt.existing); err != nil {
					t.Fatal(err)
				}
			}
			env := f.env()
			env.getenv = func(key string) string {
				if key == updatecheck.EnvVar {
					return tt.envValue
				}
				return ""
			}
			env.openTerminal = failTerminal(t, "setup must not open the terminal while WEBTILE_SCRAPE_UPDATE_CHECK decides")

			code, stdout, stderr := f.run(env, tt.args...)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, stderr)
			}
			if strings.Contains(stderr, setupUpdateCheckQuestion) || strings.Contains(stderr, "[Y/n]") {
				t.Fatalf("setup asked a question while the environment decides: %q", stderr)
			}
			if !strings.Contains(stdout, tt.wantLine) {
				t.Fatalf("stdout does not contain %q:\n%s", tt.wantLine, stdout)
			}
			requireUpdateCheckSetting(t, path, tt.existing)
		})
	}
}

func TestSetupUpdateCheckReplacesOrRemovesUnreadableSetting(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantOn  *bool
		wantOut string
	}{
		{name: "explicit on replaces it", args: []string{"--update-check=on"}, wantOn: boolPtr(true), wantOut: "update check: on, saved in "},
		{name: "explicit off replaces it", args: []string{"--update-check=off"}, wantOn: boolPtr(false), wantOut: "update check: off, saved in "},
		{name: "undo with yes removes it", args: []string{"--undo", "--yes"}, wantOut: "update check: setting removed from "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			path := updateCheckSettingFile(t)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := f.env()
			env.openTerminal = failTerminal(t, "--update-check and --undo --yes must not open the terminal")

			code, stdout, stderr := f.run(env, tt.args...)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if !strings.Contains(stdout, tt.wantOut) {
				t.Fatalf("stdout does not contain %q:\n%s", tt.wantOut, stdout)
			}
			requireUpdateCheckSetting(t, path, tt.wantOn)
		})
	}
}

func TestSetupUpdateCheckUnreadableSettingFailsWithoutOverwriting(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "interactive run fails without asking"},
		{name: "yes flag fails without overwriting", args: []string{"--yes"}},
		{name: "dry run fails without asking", args: []string{"--dry-run"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t)
			path := updateCheckSettingFile(t)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := f.env()
			env.openTerminal = failTerminal(t, "an unreadable setting file must not trigger the prompt")

			code, stdout, stderr := f.run(env, tt.args...)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1 (stderr %q)", code, stderr)
			}
			if strings.Contains(stderr, setupUpdateCheckQuestion) || strings.Contains(stderr, "[Y/n]") {
				t.Fatalf("unreadable setting prompted on stderr: %q", stderr)
			}
			if !strings.Contains(stdout, "update check: not changed") {
				t.Fatalf("stdout does not report the unreadable setting:\n%s", stdout)
			}
			raw, err := os.ReadFile(path) //nolint:gosec // G304: path is the test fixture setting file in t.TempDir().
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", path, err)
			}
			if string(raw) != "{" {
				t.Fatalf("unreadable setting was modified to %q, want untouched \"{\"", string(raw))
			}
		})
	}
}

func TestSetupUpdateCheckRejectsConflictWithUndo(t *testing.T) {
	tests := []struct {
		name     string
		existing *bool
		args     []string
	}{
		{name: "undo with update-check=on keeps existing off", existing: boolPtr(false), args: []string{"--undo", "--update-check=on"}},
		{name: "undo with update-check=off keeps existing on", existing: boolPtr(true), args: []string{"--undo", "--update-check=off"}},
		{name: "undo yes with update-check=on keeps absent", args: []string{"--undo", "--yes", "--update-check=on"}},
		{name: "undo dry-run with update-check=off keeps existing true", existing: boolPtr(true), args: []string{"--undo", "--dry-run", "--update-check=off"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSetupFixture(t, "claude")
			setupWriteState(t, f, "claude", "1")
			path := updateCheckSettingFile(t)
			if tt.existing != nil {
				if err := updatecheck.WriteSetting(path, *tt.existing); err != nil {
					t.Fatal(err)
				}
			}
			env := f.env()
			env.openTerminal = failTerminal(t, "conflicting flags must exit before opening the terminal")

			code, stdout, stderr := f.run(env, tt.args...)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stdout %q, stderr %q)", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "webtile-scrape: --update-check cannot be used with --undo") {
				t.Fatalf("stderr = %q, want conflict message", stderr)
			}
			requireUpdateCheckSetting(t, path, tt.existing)
			if got := f.calls(); len(got) != 0 {
				t.Fatalf("conflicting flags ran tool commands: %q", got)
			}
		})
	}
}

func TestSetupUpdateCheckUndoRequiresConfirmation(t *testing.T) {
	t.Run("registered tool and setting without terminal keeps both", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		setupWriteState(t, f, "claude", "1")
		path := updateCheckSettingFile(t)
		if err := updatecheck.WriteSetting(path, false); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := f.run(f.env(), "--undo")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if !strings.Contains(stdout, "update check: remove setting "+path) {
			t.Fatalf("stdout does not show planned setting removal:\n%s", stdout)
		}
		if !strings.Contains(stdout, "No terminal to answer on, so nothing was changed.") {
			t.Fatalf("stdout does not report no terminal:\n%s", stdout)
		}
		if got := f.callsContaining("[remove]"); len(got) != 0 {
			t.Fatalf("remove calls without terminal = %q, want none", got)
		}
		requireUpdateCheckSetting(t, path, boolPtr(false))
	})

	t.Run("registered tool and setting declined interactively keeps both", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		setupWriteState(t, f, "claude", "1")
		path := updateCheckSettingFile(t)
		if err := updatecheck.WriteSetting(path, false); err != nil {
			t.Fatal(err)
		}
		opens := 0
		env := f.env()
		env.openTerminal = func() (io.ReadCloser, error) {
			opens++
			return io.NopCloser(strings.NewReader("n\n")), nil
		}

		code, stdout, stderr := f.run(env, "--undo")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if opens != 1 {
			t.Fatalf("openTerminal called %d times, want 1", opens)
		}
		if !strings.Contains(stderr, "Remove webtile-scrape from these tools? [Y/n] ") {
			t.Fatalf("stderr missing tool undo confirmation: %q", stderr)
		}
		if !strings.Contains(stdout, "update check: remove setting "+path) {
			t.Fatalf("stdout does not show planned setting removal:\n%s", stdout)
		}
		if !strings.Contains(stdout, "Nothing was changed.") {
			t.Fatalf("stdout does not say Nothing was changed.:\n%s", stdout)
		}
		if got := f.callsContaining("[remove]"); len(got) != 0 {
			t.Fatalf("declined undo ran remove: %q", got)
		}
		requireUpdateCheckSetting(t, path, boolPtr(false))
	})

	t.Run("registered tool and setting confirmed interactively removes both", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		setupWriteState(t, f, "claude", "1")
		path := updateCheckSettingFile(t)
		if err := updatecheck.WriteSetting(path, true); err != nil {
			t.Fatal(err)
		}
		opens := 0
		env := f.env()
		env.openTerminal = func() (io.ReadCloser, error) {
			opens++
			return io.NopCloser(strings.NewReader("y\n")), nil
		}

		code, stdout, stderr := f.run(env, "--undo")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if opens != 1 {
			t.Fatalf("openTerminal called %d times, want 1", opens)
		}
		if !strings.Contains(stdout, "Claude Code (claude): removed") {
			t.Fatalf("stdout does not report tool removal:\n%s", stdout)
		}
		if !strings.Contains(stdout, "update check: setting removed from "+path) {
			t.Fatalf("stdout does not report setting removal:\n%s", stdout)
		}
		requireUpdateCheckSetting(t, path, nil)
	})

	t.Run("setting only without terminal keeps setting", func(t *testing.T) {
		f := newSetupFixture(t)
		path := updateCheckSettingFile(t)
		if err := updatecheck.WriteSetting(path, false); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := f.run(f.env(), "--undo")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if !strings.Contains(stdout, "update check: remove setting "+path) {
			t.Fatalf("stdout does not show planned setting removal:\n%s", stdout)
		}
		if !strings.Contains(stdout, "No terminal to answer on, so nothing was changed.") {
			t.Fatalf("stdout does not report no terminal:\n%s", stdout)
		}
		requireUpdateCheckSetting(t, path, boolPtr(false))
	})

	t.Run("setting only declined or EOF keeps setting", func(t *testing.T) {
		for _, tt := range []struct {
			name   string
			answer string
		}{
			{name: "n", answer: "n\n"},
			{name: "EOF", answer: ""},
		} {
			t.Run(tt.name, func(t *testing.T) {
				f := newSetupFixture(t)
				path := updateCheckSettingFile(t)
				if err := updatecheck.WriteSetting(path, false); err != nil {
					t.Fatal(err)
				}
				opens := 0
				env := f.env()
				env.openTerminal = func() (io.ReadCloser, error) {
					opens++
					return io.NopCloser(strings.NewReader(tt.answer)), nil
				}

				code, stdout, stderr := f.run(env, "--undo")
				if code != 0 {
					t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
				}
				if opens != 1 {
					t.Fatalf("openTerminal called %d times, want 1", opens)
				}
				if !strings.Contains(stderr, "Remove the webtile-scrape update-check setting? [Y/n] ") {
					t.Fatalf("stderr missing setting undo confirmation: %q", stderr)
				}
				if !strings.Contains(stdout, "Nothing was changed.") {
					t.Fatalf("stdout does not say Nothing was changed.:\n%s", stdout)
				}
				requireUpdateCheckSetting(t, path, boolPtr(false))
			})
		}
	})

	t.Run("setting only confirmed interactively removes setting", func(t *testing.T) {
		f := newSetupFixture(t)
		path := updateCheckSettingFile(t)
		if err := updatecheck.WriteSetting(path, false); err != nil {
			t.Fatal(err)
		}
		opens := 0
		env := f.env()
		env.openTerminal = func() (io.ReadCloser, error) {
			opens++
			return io.NopCloser(strings.NewReader("y\n")), nil
		}

		code, stdout, stderr := f.run(env, "--undo")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if opens != 1 {
			t.Fatalf("openTerminal called %d times, want 1", opens)
		}
		if !strings.Contains(stderr, "Remove the webtile-scrape update-check setting? [Y/n] ") {
			t.Fatalf("stderr missing setting undo confirmation: %q", stderr)
		}
		if !strings.Contains(stdout, "update check: setting removed from "+path) {
			t.Fatalf("stdout does not report removal:\n%s", stdout)
		}
		requireUpdateCheckSetting(t, path, nil)
	})

	t.Run("undo yes removes unreadable perm 0000 setting without parsing", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read mode 0000 files")
		}
		f := newSetupFixture(t)
		path := updateCheckSettingFile(t)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"enabled":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		// Without --yes and without terminal, the unreadable file stays intact.
		code, stdout, stderr := f.run(f.env(), "--undo")
		if code != 0 {
			t.Fatalf("undo without terminal exit code = %d (stderr %q)", code, stderr)
		}
		if !strings.Contains(stdout, "No terminal to answer on, so nothing was changed.") {
			t.Fatalf("stdout does not report no terminal:\n%s", stdout)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("unreadable file was removed without confirmation: %v", err)
		}

		// With --yes, undo removes the unreadable file without opening it or opening a terminal.
		yesEnv := f.env()
		yesEnv.openTerminal = failTerminal(t, "--undo --yes must not open the terminal")
		code, stdout, stderr = f.run(yesEnv, "--undo", "--yes")
		if code != 0 {
			t.Fatalf("undo --yes exit code = %d (stderr %q)", code, stderr)
		}
		if !strings.Contains(stdout, "update check: setting removed from "+path) {
			t.Fatalf("stdout does not report removal:\n%s", stdout)
		}
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unreadable file still exists after --undo --yes: err=%v", err)
		}
	})
}

func TestSetupUpdateCheckInteractiveOrderingAndSingleTerminal(t *testing.T) {
	t.Run("declining pending tool never asks or writes update-check", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		path := updateCheckSettingFile(t)
		opens := 0
		env := f.env()
		env.openTerminal = func() (io.ReadCloser, error) {
			opens++
			return io.NopCloser(strings.NewReader("n\n")), nil
		}

		code, stdout, stderr := f.run(env)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if opens != 1 {
			t.Fatalf("openTerminal called %d times, want 1", opens)
		}
		if !strings.Contains(stderr, "Add webtile-scrape to these tools? [Y/n] ") {
			t.Fatalf("stderr missing tool prompt: %q", stderr)
		}
		if strings.Contains(stderr, setupUpdateCheckQuestion) {
			t.Fatalf("update-check question was asked after declining tools: %q", stderr)
		}
		if !strings.Contains(stdout, "Nothing was changed.") {
			t.Fatalf("stdout does not say Nothing was changed.:\n%s", stdout)
		}
		if got := f.callsContaining("[add]"); len(got) != 0 {
			t.Fatalf("declined setup ran add: %q", got)
		}
		requireUpdateCheckSetting(t, path, nil)
	})

	t.Run("type-ahead y then n on one stream adds tool and saves off", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		path := updateCheckSettingFile(t)
		opens := 0
		env := f.env()
		env.openTerminal = func() (io.ReadCloser, error) {
			opens++
			return io.NopCloser(strings.NewReader("y\nn\n")), nil
		}

		code, stdout, stderr := f.run(env)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if opens != 1 {
			t.Fatalf("openTerminal called %d times, want 1", opens)
		}
		toolPromptIdx := strings.Index(stderr, "Add webtile-scrape to these tools? [Y/n] ")
		ucPromptIdx := strings.Index(stderr, setupUpdateCheckQuestion+" [Y/n] ")
		if toolPromptIdx < 0 || ucPromptIdx < 0 || toolPromptIdx >= ucPromptIdx {
			t.Fatalf("prompts out of order in stderr: %q", stderr)
		}
		if got := f.callsContaining(f.addCall("claude")); len(got) != 1 {
			t.Fatalf("claude add calls = %q, want 1", got)
		}
		if !strings.Contains(stdout, "update check: off, saved in "+path) {
			t.Fatalf("stdout does not report saving off:\n%s", stdout)
		}
		requireUpdateCheckSetting(t, path, boolPtr(false))
	})

	t.Run("type-ahead y then y on one stream adds tool and saves on", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		path := updateCheckSettingFile(t)
		opens := 0
		env := f.env()
		env.openTerminal = func() (io.ReadCloser, error) {
			opens++
			return io.NopCloser(strings.NewReader("y\ny\n")), nil
		}

		code, stdout, stderr := f.run(env)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if opens != 1 {
			t.Fatalf("openTerminal called %d times, want 1", opens)
		}
		if got := f.callsContaining(f.addCall("claude")); len(got) != 1 {
			t.Fatalf("claude add calls = %q, want 1", got)
		}
		if !strings.Contains(stdout, "update check: on, saved in "+path) {
			t.Fatalf("stdout does not report saving on:\n%s", stdout)
		}
		requireUpdateCheckSetting(t, path, boolPtr(true))
	})
}

func TestSetupUpdateCheckExplicitFlagWithPendingToolReportsNoToolsChanged(t *testing.T) {
	t.Run("no terminal saves setting and says no tools were changed", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		path := updateCheckSettingFile(t)

		code, stdout, stderr := f.run(f.env(), "--update-check=off")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if !strings.Contains(stdout, "update check: off, saved in "+path) {
			t.Fatalf("stdout does not report saving off:\n%s", stdout)
		}
		if !strings.Contains(stdout, "No terminal to answer on, so no tools were changed.") {
			t.Fatalf("stdout does not say no tools were changed:\n%s", stdout)
		}
		if strings.Contains(stdout, "nothing was changed") {
			t.Fatalf("stdout falsely claims nothing was changed after writing setting:\n%s", stdout)
		}
		if got := f.callsContaining("[add]"); len(got) != 0 {
			t.Fatalf("add calls without terminal = %q, want none", got)
		}
		requireUpdateCheckSetting(t, path, boolPtr(false))
	})

	t.Run("declining pending tool saves setting and says No tools were changed", func(t *testing.T) {
		f := newSetupFixture(t, "claude")
		path := updateCheckSettingFile(t)
		opens := 0
		env := f.env()
		env.openTerminal = func() (io.ReadCloser, error) {
			opens++
			return io.NopCloser(strings.NewReader("n\n")), nil
		}

		code, stdout, stderr := f.run(env, "--update-check=off")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		if opens != 1 {
			t.Fatalf("openTerminal called %d times, want 1", opens)
		}
		if !strings.Contains(stdout, "No tools were changed.") {
			t.Fatalf("stdout does not say No tools were changed.:\n%s", stdout)
		}
		if strings.Contains(stdout, "Nothing was changed.") {
			t.Fatalf("stdout falsely claims Nothing was changed. after writing setting:\n%s", stdout)
		}
		if got := f.callsContaining("[add]"); len(got) != 0 {
			t.Fatalf("declined setup ran add: %q", got)
		}
		requireUpdateCheckSetting(t, path, boolPtr(false))
	})
}

func TestSetupUpdateCheckUsesSettingPathWithoutUserCacheDir(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("XDG_CONFIG_HOME/XDG_CACHE_HOME independence test is Linux-specific")
	}
	f := newSetupFixture(t)
	cfgDir := filepath.Join(t.TempDir(), "xdg-config")
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")

	if _, err := os.UserCacheDir(); err == nil {
		t.Fatal("expected os.UserCacheDir to fail when XDG_CACHE_HOME and HOME are unset")
	}

	previous := releaseCheckSettingPath
	releaseCheckSettingPath = updatecheck.SettingPath
	t.Cleanup(func() { releaseCheckSettingPath = previous })

	wantPath := filepath.Join(cfgDir, "webtile", "scrape", "update-check.json")
	code, stdout, stderr := f.run(f.env(), "--dry-run", "--update-check=on")
	if code != 0 {
		t.Fatalf("dry-run exit code = %d, want 0 (stderr %q, stdout %q)", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "update check: would be set to on in "+wantPath) {
		t.Fatalf("dry-run stdout does not use SettingPath %q:\n%s", wantPath, stdout)
	}

	code, stdout, stderr = f.run(f.env(), "--update-check=on")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q, stdout %q)", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "update check: on, saved in "+wantPath) {
		t.Fatalf("stdout does not report saving to %q:\n%s", wantPath, stdout)
	}
	requireUpdateCheckSetting(t, wantPath, boolPtr(true))
}
