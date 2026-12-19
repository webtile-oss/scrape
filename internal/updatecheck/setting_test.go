package updatecheck

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// settingPath returns a setting file path in a fresh temporary folder that does not exist yet.
func settingPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "webtile", "scrape", "update-check.json")
}

func TestReadSettingStates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		content   *string
		wantOn    bool
		wantFound bool
		wantErr   bool
	}{
		{name: "absent file is not found", content: nil},
		{name: "on is found and on", content: strPtr(`{"enabled":true,"version":2}`), wantOn: true, wantFound: true},
		{name: "off is found and off", content: strPtr(`{"enabled":false,"version":2}`), wantFound: true},
		{name: "trailing whitespace is valid", content: strPtr("{\"enabled\":false,\"version\":2} \n"), wantFound: true},
		{name: "empty file is an error", content: strPtr(``), wantErr: true},
		{name: "missing enabled field is an error", content: strPtr(`{}`), wantErr: true},
		{name: "null document is an error", content: strPtr(`null`), wantErr: true},
		{name: "null enabled field is an error", content: strPtr(`{"enabled":null}`), wantErr: true},
		{name: "non-boolean enabled field is an error", content: strPtr(`{"enabled":"true"}`), wantErr: true},
		{name: "malformed JSON is an error", content: strPtr(`{"enabled":`), wantErr: true},
		{name: "unknown field is an error", content: strPtr(`{"enabled":true,"extra":1}`), wantErr: true},
		{name: "trailing garbage is an error", content: strPtr(`{"enabled":true,"version":2} trailing`), wantErr: true},
		{name: "second JSON object is an error", content: strPtr(`{"enabled":true,"version":2}{"enabled":false,"version":2}`), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := settingPath(t)
			if tt.content != nil {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(*tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			on, found, err := ReadSetting(path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReadSetting error = %v, wantErr %t", err, tt.wantErr)
			}
			if on != tt.wantOn || found != tt.wantFound {
				t.Fatalf("ReadSetting = (on %t, found %t), want (on %t, found %t)", on, found, tt.wantOn, tt.wantFound)
			}
		})
	}
}

func TestReadSettingEmptyPathHasNoFile(t *testing.T) {
	t.Parallel()

	on, found, err := ReadSetting("")
	if err != nil || on || found {
		t.Fatalf("ReadSetting(\"\") = (%t, %t, %v), want (false, false, nil)", on, found, err)
	}
}

func TestWriteSettingRoundTripsAndReplacesAtomically(t *testing.T) {
	t.Parallel()

	path := settingPath(t)
	for _, tc := range []struct {
		on      bool
		wantRaw string
	}{
		{on: true, wantRaw: "{\"enabled\":true,\"version\":2}\n"},
		{on: false, wantRaw: "{\"enabled\":false,\"version\":2}\n"},
		{on: true, wantRaw: "{\"enabled\":true,\"version\":2}\n"},
	} {
		if err := WriteSetting(path, tc.on); err != nil {
			t.Fatalf("WriteSetting(%t): %v", tc.on, err)
		}
		raw, err := os.ReadFile(path) //nolint:gosec // G304: path is a test setting file in t.TempDir().
		if err != nil {
			t.Fatalf("ReadFile after WriteSetting(%t): %v", tc.on, err)
		}
		if string(raw) != tc.wantRaw {
			t.Fatalf("raw setting = %q, want %q", string(raw), tc.wantRaw)
		}
		got, found, err := ReadSetting(path)
		if err != nil || !found || got != tc.on {
			t.Fatalf("ReadSetting after WriteSetting(%t) = (%t, %t, %v)", tc.on, got, found, err)
		}
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "update-check.json" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("setting folder holds %v, want only update-check.json (no temporary files left)", names)
	}
}

func TestWriteSettingFileMode(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not POSIX permissions on Windows")
	}

	path := settingPath(t)
	if err := WriteSetting(path, true); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("setting mode = %o, want 0600", mode)
	}
}

func TestWriteSettingFailsWhenFolderIsAFile(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "webtile-scrape")
	if err := os.WriteFile(blocker, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := WriteSetting(filepath.Join(blocker, "update-check.json"), true)
	if err == nil || !strings.Contains(err.Error(), "update-check.json") {
		t.Fatalf("WriteSetting error = %v, want an error naming the setting file", err)
	}
}

func TestRemoveSetting(t *testing.T) {
	t.Parallel()

	path := settingPath(t)
	removed, err := RemoveSetting(path)
	if err != nil || removed {
		t.Fatalf("RemoveSetting of a missing file = (%t, %v), want (false, nil)", removed, err)
	}
	if err := WriteSetting(path, true); err != nil {
		t.Fatal(err)
	}
	removed, err = RemoveSetting(path)
	if err != nil || !removed {
		t.Fatalf("RemoveSetting = (%t, %v), want (true, nil)", removed, err)
	}
	if _, found, _ := ReadSetting(path); found {
		t.Fatal("setting file still exists after RemoveSetting")
	}
}

func TestResolve(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		envValue   string
		fileOn     *bool
		wantOn     bool
		wantSource string
		wantErr    bool
	}{
		{name: "nothing set is on by default", wantOn: true, wantSource: SourceDefault},
		{name: "file on turns the check on", fileOn: boolPtr(true), wantOn: true, wantSource: SourceFile},
		{name: "file off turns the check off", fileOn: boolPtr(false), wantSource: SourceFile},
		{name: "env on overrides a file that says off", envValue: "on", fileOn: boolPtr(false), wantOn: true, wantSource: EnvVar},
		{name: "env on without a file is on", envValue: "on", wantOn: true, wantSource: EnvVar},
		{name: "env off overrides a file that says on", envValue: "off", fileOn: boolPtr(true), wantSource: EnvVar},
		{name: "env off without a file is off", envValue: "off", wantSource: EnvVar},
		{name: "invalid env value is an error", envValue: "yes", fileOn: boolPtr(true), wantErr: true, wantSource: SourceDefault},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := settingPath(t)
			if tt.fileOn != nil {
				if err := WriteSetting(path, *tt.fileOn); err != nil {
					t.Fatal(err)
				}
			}
			state, err := Resolve(tt.envValue, path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Resolve error = %v, wantErr %t", err, tt.wantErr)
			}
			if state.On != tt.wantOn || state.Source != tt.wantSource {
				t.Fatalf("Resolve = %+v, want On %t Source %q", state, tt.wantOn, tt.wantSource)
			}
		})
	}
}

func TestResolveUnreadableFileIsOff(t *testing.T) {
	t.Parallel()

	path := settingPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := Resolve("", path)
	if err == nil {
		t.Fatal("Resolve of a malformed setting file returned no error")
	}
	if state.On {
		t.Fatal("Resolve of a malformed setting file turned the check on")
	}
}

func TestSettingPathDoesNotRequireCacheDir(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" || runtime.GOOS == "plan9" {
		t.Skip("XDG_CONFIG_HOME / XDG_CACHE_HOME apply only on XDG Unix platforms")
	}

	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")

	got, err := SettingPath()
	if err != nil {
		t.Fatalf("SettingPath() = %v, want nil when XDG_CONFIG_HOME is set", err)
	}
	want := filepath.Join(cfgDir, "webtile", "scrape", settingFileName)
	if got != want {
		t.Fatalf("SettingPath() = %q, want %q", got, want)
	}
	if _, err := DefaultPaths(); err == nil {
		t.Fatal("DefaultPaths() returned nil without HOME or XDG_CACHE_HOME, want an error")
	}
}

func TestDefaultPathsUsesConfigAndCacheDirs(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" || runtime.GOOS == "plan9" {
		t.Skip("XDG_CONFIG_HOME / XDG_CACHE_HOME apply only on XDG Unix platforms")
	}

	cfgDir := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("HOME", "")

	got, err := DefaultPaths()
	if err != nil {
		t.Fatalf("DefaultPaths() = %v, want nil", err)
	}
	want := Paths{
		Setting: filepath.Join(cfgDir, "webtile", "scrape", settingFileName),
		Cache:   filepath.Join(cacheDir, "webtile", "scrape", cacheFileName),
	}
	if got != want {
		t.Fatalf("DefaultPaths() = %+v, want %+v", got, want)
	}
}

func strPtr(s string) *string { return &s }

func boolPtr(b bool) *bool { return &b }
