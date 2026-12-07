package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setupCursorBackup is the backup name that setup writes in the fixture: the fixture clock is 2026-12-06 12:00:00 UTC.
const setupCursorBackup = "mcp.json.webtile-scrape-backup-20261206T120000Z"

// setupCursorOriginal is a Cursor configuration with keys that setup does not own: a large number, a URL with an
// ampersand and angle brackets, and another MCP server.
const setupCursorOriginal = `{
  "theme": "dark",
  "fontSize": 12345678901234567890,
  "url": "https://example.com/?a=1&b=<2>",
  "mcpServers": {
    "linear": {"command": "npx", "args": ["-y", "linear-mcp"]}
  }
}
`

// setupCursorPath returns the Cursor configuration file of the fixture HOME.
func setupCursorPath(f setupFixture) string {
	return filepath.Join(f.home, ".cursor", "mcp.json")
}

// setupWriteCursor creates the Cursor directory of the fixture and writes content to mcp.json with mode perm.
func setupWriteCursor(t *testing.T, f setupFixture, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(f.home, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	path := setupCursorPath(f)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// Chmod, not the WriteFile mode: the umask would otherwise narrow the permission bits.
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

// setupReadCursorDoc decodes the Cursor file with the standard decoder, so the check does not depend on setup's own
// reader.
func setupReadCursorDoc(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // G304: the test reads a file inside its own temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("written file is not JSON: %v\n%s", err, data)
	}
	return doc
}

// setupBackupCount returns how many backup files sit next to the Cursor file.
func setupBackupCount(t *testing.T, f setupFixture) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.home, ".cursor"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if strings.Contains(e.Name(), ".webtile-scrape-backup-") {
			n++
		}
	}
	return n
}

func TestSetupCursorMergeKeepsOtherKeysAndBacksUp(t *testing.T) {
	f := newSetupFixture(t, "claude")
	setupWriteCursor(t, f, setupCursorOriginal, 0o640)

	code, stdout, stderr := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "Grok Build (grok): added") {
		t.Fatalf("stdout does not report the merge:\n%s", stdout)
	}

	raw, err := os.ReadFile(setupCursorPath(f))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"url": "https://example.com/?a=1&b=<2>"`) {
		t.Fatalf("URL text was escaped or lost:\n%s", raw)
	}
	if !strings.Contains(string(raw), "12345678901234567890") {
		t.Fatalf("large number was rewritten:\n%s", raw)
	}

	doc := setupReadCursorDoc(t, setupCursorPath(f))
	if doc["theme"] != "dark" {
		t.Fatalf("theme = %v, want dark", doc["theme"])
	}
	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("mcpServers is %T, want an object", doc["mcpServers"])
	}
	if _, ok := servers["linear"]; !ok {
		t.Fatalf("other MCP server linear was dropped: %v", servers)
	}
	entry, ok := servers["webtile-scrape"].(map[string]any)
	if !ok {
		t.Fatalf("webtile-scrape entry is %T", servers["webtile-scrape"])
	}
	if entry["command"] != f.exe || len(entry["args"].([]any)) != 1 || entry["args"].([]any)[0] != "mcp" {
		t.Fatalf("webtile-scrape entry = %v, want command %q with args [mcp]", entry, f.exe)
	}

	backup := filepath.Join(f.home, ".cursor", setupCursorBackup)
	backupData, err := os.ReadFile(backup) //nolint:gosec // G304: the test reads a backup inside its own temporary directory.
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if string(backupData) != setupCursorOriginal {
		t.Fatalf("backup does not hold the original bytes:\n%s", backupData)
	}
	info, err := os.Stat(setupCursorPath(f))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode after merge = %v, want 0640", info.Mode().Perm())
	}
}

func TestSetupCursorAlreadyRegisteredIsUntouched(t *testing.T) {
	f := newSetupFixture(t, "claude")
	existing := `{"mcpServers":{"webtile-scrape":{"command":"/old/webtile-scrape","args":["mcp"]}}}` + "\n"
	setupWriteCursor(t, f, existing, 0o600)

	code, stdout, stderr := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "already added to "+setupCursorPath(f)+", not touched") {
		t.Fatalf("stdout does not report the existing entry:\n%s", stdout)
	}
	data, err := os.ReadFile(setupCursorPath(f))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != existing {
		t.Fatalf("file changed although webtile-scrape was registered:\n%s", data)
	}
	if n := setupBackupCount(t, f); n != 0 {
		t.Fatalf("backups written = %d, want 0", n)
	}
}

func TestSetupCursorRefusesInvalidJSON(t *testing.T) {
	f := newSetupFixture(t, "claude")
	broken := "{not json"
	setupWriteCursor(t, f, broken, 0o600)

	code, stdout, _ := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout, "Grok Build (grok): failed,") || !strings.Contains(stdout, "is not a JSON object") {
		t.Fatalf("stdout does not refuse the file:\n%s", stdout)
	}
	data, err := os.ReadFile(setupCursorPath(f))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != broken {
		t.Fatalf("invalid file was changed: %q", data)
	}
	if n := setupBackupCount(t, f); n != 0 {
		t.Fatalf("backups written = %d, want 0", n)
	}
}

func TestSetupCursorRefusesServersThatAreNotAnObject(t *testing.T) {
	f := newSetupFixture(t, "claude")
	setupWriteCursor(t, f, `{"mcpServers": []}`, 0o600)

	code, stdout, _ := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout, "mcpServers is not a JSON object") {
		t.Fatalf("stdout does not explain the refusal:\n%s", stdout)
	}
}

func TestSetupCursorUndoRemovesOnlyWebtileScrape(t *testing.T) {
	f := newSetupFixture(t, "claude")
	setupWriteCursor(t, f, `{"mcpServers":{"linear":{"command":"npx"},"webtile-scrape":{"command":"/x/webtile-scrape","args":["mcp"]}}}`, 0o600)

	code, stdout, stderr := f.run(f.env(), "--harness", "grok", "--undo", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "Grok Build (grok): removed") {
		t.Fatalf("stdout does not report the removal:\n%s", stdout)
	}
	doc := setupReadCursorDoc(t, setupCursorPath(f))
	servers := doc["mcpServers"].(map[string]any)
	if _, ok := servers["webtile-scrape"]; ok {
		t.Fatalf("webtile-scrape entry is still present: %v", servers)
	}
	if _, ok := servers["linear"]; !ok {
		t.Fatalf("linear entry was removed: %v", servers)
	}
	if n := setupBackupCount(t, f); n != 1 {
		t.Fatalf("backups written = %d, want 1", n)
	}
}

func TestSetupCursorDryRunWritesNothing(t *testing.T) {
	f := newSetupFixture(t, "claude")
	setupWriteCursor(t, f, setupCursorOriginal, 0o600)

	code, stdout, stderr := f.run(f.env(), "--harness", "grok", "--dry-run")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "back up "+setupCursorPath(f)) {
		t.Fatalf("dry run does not show the backup step:\n%s", stdout)
	}
	data, err := os.ReadFile(setupCursorPath(f))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != setupCursorOriginal {
		t.Fatalf("dry run changed the file:\n%s", data)
	}
	if n := setupBackupCount(t, f); n != 0 {
		t.Fatalf("dry run wrote %d backups", n)
	}
}

func TestSetupCursorCreatesMissingFile(t *testing.T) {
	f := newSetupFixture(t, "claude")
	if err := os.MkdirAll(filepath.Join(f.home, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "create "+setupCursorPath(f)+" with mcpServers.webtile") {
		t.Fatalf("stdout does not show the file creation:\n%s", stdout)
	}
	doc := setupReadCursorDoc(t, setupCursorPath(f))
	if _, ok := doc["mcpServers"].(map[string]any)["webtile-scrape"]; !ok {
		t.Fatalf("created file lacks the webtile-scrape entry: %v", doc)
	}
	if n := setupBackupCount(t, f); n != 0 {
		t.Fatalf("backups written for a new file = %d, want 0", n)
	}
}

func TestSetupCursorSkippedWithoutCursorDirectory(t *testing.T) {
	f := newSetupFixture(t, "claude")

	code, stdout, _ := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout, "Grok Build (grok): skipped, grok is not on PATH and "+filepath.Join(f.home, ".cursor")+" does not exist") {
		t.Fatalf("stdout does not skip grok:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".cursor")); !os.IsNotExist(err) {
		t.Fatalf(".cursor was created: %v", err)
	}
}

func TestDecodeCursorMCPShapes(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		wantLen int
	}{
		{name: "object", input: `{"a":1}` + "\n", wantLen: 1},
		{name: "empty input is an empty object", input: "  \n", wantLen: 0},
		{name: "byte order mark is skipped", input: "\xef\xbb\xbf{\"a\":1}", wantLen: 1},
		{name: "trailing data is refused", input: `{"a":1} {"b":2}`, wantErr: true},
		{name: "array is refused", input: `[]`, wantErr: true},
		{name: "null is refused", input: `null`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := decodeCursorMCP([]byte(tt.input))
			if (err != nil) != tt.wantErr {
				t.Fatalf("decodeCursorMCP(%q) error = %v, want error %v", tt.input, err, tt.wantErr)
			}
			if err == nil && len(doc) != tt.wantLen {
				t.Fatalf("decodeCursorMCP(%q) has %d keys, want %d", tt.input, len(doc), tt.wantLen)
			}
		})
	}
}

func TestEncodeCursorMCPKeepsTextAndNumbers(t *testing.T) {
	doc, err := decodeCursorMCP([]byte(`{"u":"a&b<c>","n":12345678901234567890}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := encodeCursorMCP(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"u": "a&b<c>"`, "12345678901234567890"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("encoded output lacks %q:\n%s", want, out)
		}
	}
	if !strings.HasSuffix(string(out), "}\n") {
		t.Fatalf("encoded output lacks the trailing newline: %q", out)
	}
}

func TestSetupCursorSymlinkKeepsLinkAndWritesTarget(t *testing.T) {
	f := newSetupFixture(t, "claude")
	dotfiles := filepath.Join(f.dir, "dotfiles")
	if err := os.MkdirAll(dotfiles, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dotfiles, "mcp.json")
	if err := os.WriteFile(target, []byte(setupCursorOriginal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.home, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	link := setupCursorPath(f)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := f.run(f.env(), "--harness", "grok", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "Grok Build (grok): added") {
		t.Fatalf("stdout does not report the merge:\n%s", stdout)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced by a regular file")
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("link points to %q (%v), want %q", got, err, target)
	}

	doc := setupReadCursorDoc(t, target)
	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("target mcpServers is %T", doc["mcpServers"])
	}
	if _, ok := servers["webtile-scrape"]; !ok {
		t.Fatalf("target lacks the webtile-scrape entry: %v", servers)
	}
	if _, ok := servers["linear"]; !ok {
		t.Fatalf("target lost the linear entry: %v", servers)
	}

	backup := filepath.Join(dotfiles, "mcp.json.webtile-scrape-backup-20261206T120000Z")
	backupData, err := os.ReadFile(backup) //nolint:gosec // G304: the test reads a backup inside its own temporary directory.
	if err != nil {
		t.Fatalf("backup of the target missing: %v", err)
	}
	if string(backupData) != setupCursorOriginal {
		t.Fatalf("backup does not hold the original target bytes:\n%s", backupData)
	}
	if n := setupBackupCount(t, f); n != 0 {
		t.Fatalf("backups written next to the link = %d, want 0", n)
	}
}

func TestSetupCursorSkippedWithoutHomeDirectory(t *testing.T) {
	f := newSetupFixture(t, "claude")
	workdir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workdir, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workdir)
	env := f.env()
	env.home = ""

	code, stdout, _ := f.run(env, "--harness", "grok", "--yes")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	want := "Grok Build (grok): skipped, grok is not on PATH and the home directory is unknown"
	if !strings.Contains(stdout, want) {
		t.Fatalf("stdout does not skip grok with the reason:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(workdir, ".cursor", "mcp.json")); !os.IsNotExist(err) {
		t.Fatalf("a relative .cursor/mcp.json was written: %v", err)
	}
}
