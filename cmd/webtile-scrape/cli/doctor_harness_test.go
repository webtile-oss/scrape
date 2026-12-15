package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/harnesscan"
)

// scanOf runs the harness scan over the fixture's home, the way doctor does.
func scanOf(f setupFixture) harnesscan.Result {
	return harnesscan.Scan(setupProduct(), f.env().scanEnv())
}

func TestDoctorHarnessLinesDescribeEachInstalledTool(t *testing.T) {
	f := newSetupFixture(t, "claude", "pi", "codex")
	setupWriteState(t, f, "claude", "1")
	setupWriteFolder(t, f, "claude")
	setupWriteFile(t, setupUserConfigPath(f, "codex"), "[mcp_servers.webtile-scrape]\ncommand = \"/nonexistent/webtile-scrape\"\nenabled = false\n")
	if err := os.WriteFile(filepath.Join(f.bin, "webtile-scrape-other"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	got := harnessChecks(scanOf(f))
	byLabel := map[string][]checkResult{}
	for _, r := range got {
		byLabel[r.label] = append(byLabel[r.label], r)
	}
	if _, ok := byLabel["harness agy"]; ok {
		t.Fatalf("a tool that is not installed has a line: %+v", byLabel["harness agy"])
	}
	claude := byLabel["harness claude"]
	if len(claude) != 1 || claude[0].status != statusOK ||
		!strings.Contains(claude[0].detail, "installed at "+filepath.Join(f.bin, "claude")) ||
		!strings.Contains(claude[0].detail, "webtile-scrape registered in "+filepath.Join(f.home, ".claude.json")) ||
		!strings.Contains(claude[0].detail, "also in project scope") {
		t.Fatalf("claude lines = %+v", claude)
	}
	pi := byLabel["harness pi"]
	if len(pi) != 1 || !strings.Contains(pi[0].detail, "webtile-scrape is not registered; run webtile-scrape setup") {
		t.Fatalf("pi lines = %+v", pi)
	}
	codex := byLabel["harness codex"]
	if len(codex) != 3 {
		t.Fatalf("codex lines = %+v, want a summary, a switched-off warning and an ENOENT failure", codex)
	}
	statuses := map[checkStatus]bool{}
	for _, r := range codex {
		statuses[r.status] = true
	}
	if !statuses[statusOK] || !statuses[statusWarn] || !statuses[statusFail] {
		t.Fatalf("codex statuses = %+v, want OK, WARN and FAIL", codex)
	}
	if !strings.Contains(codex[0].detail, "switched off") {
		t.Fatalf("codex summary %q does not say the entry is switched off", codex[0].detail)
	}
}

func TestDoctorJSONCarriesTheChecksAndTheScan(t *testing.T) {
	f := newSetupFixture(t, "claude")
	setupWriteFile(t, setupUserConfigPath(f, "claude"), `{"mcpServers":{"webtile-scrape":{"command":"/nonexistent/webtile-scrape","args":["mcp","--token","ARG-SECRET"],"env":{"K":"ENV-SECRET"}}}}`)
	host := healthyHost()
	host.harnessScan = func() harnesscan.Result { return scanOf(f) }

	code, stdout, stderr := runDoctorTest(t, []string{"--json", "--skip-mcp"}, host)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 for a registered command that does not exist (stderr %q)", code, stderr)
	}
	var doc struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Status, Label, Detail string
		} `json:"checks"`
		Scan struct {
			Product   string `json:"product"`
			OS        string `json:"os"`
			Harnesses []struct {
				Name      string `json:"name"`
				Installed bool   `json:"installed"`
				Servers   []struct {
					Scope        string `json:"scope"`
					CommandState string `json:"commandState"`
				} `json:"servers"`
				Findings []struct {
					Code string `json:"code"`
				} `json:"findings"`
			} `json:"harnesses"`
		} `json:"scan"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if doc.OK || len(doc.Checks) < 8 || doc.Scan.Product != "webtile-scrape" || len(doc.Scan.Harnesses) != 7 {
		t.Fatalf("document = %+v", doc)
	}
	var claudeFound bool
	for _, h := range doc.Scan.Harnesses {
		if h.Name != "claude" {
			continue
		}
		claudeFound = true
		if !h.Installed || len(h.Servers) != 1 || h.Servers[0].Scope != "user" || h.Servers[0].CommandState != "missing" || len(h.Findings) != 1 || h.Findings[0].Code != "command_missing" {
			t.Fatalf("claude = %+v", h)
		}
	}
	if !claudeFound {
		t.Fatal("no claude in the scan")
	}
	for _, secret := range []string{"ARG-SECRET", "ENV-SECRET"} {
		if strings.Contains(stdout, secret) {
			t.Fatalf("doctor --json prints %q", secret)
		}
	}
	if strings.Contains(stdout, "\x1b") || !strings.HasSuffix(stdout, "}\n") {
		t.Fatalf("stdout is not one JSON document:\n%s", stdout)
	}
}

func TestDoctorJSONWithoutAScanOmitsIt(t *testing.T) {
	code, stdout, _ := runDoctorTest(t, []string{"--json", "--skip-mcp"}, healthyHost())
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["scan"]; ok {
		t.Fatalf("a host that does not scan has a scan: %s", stdout)
	}
	if string(doc["ok"]) != "true" {
		t.Fatalf("ok = %s", doc["ok"])
	}
}

func TestDoctorTextKeepsItsLinesAndAddsTheHarnessLines(t *testing.T) {
	f := newSetupFixture(t, "claude")
	setupWriteState(t, f, "claude", "1")
	host := healthyHost()
	host.harnessScan = func() harnesscan.Result { return scanOf(f) }

	code, stdout, stderr := runDoctorTest(t, []string{"--skip-mcp"}, host)
	if code != 0 {
		t.Fatalf("exit code = %d (stderr %q)\n%s", code, stderr, stdout)
	}
	for _, want := range []string{"OK go runtime:", "OK update check:", "OK harness claude: installed at "} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

func TestDoctorHarnessScanStartsNoTool(t *testing.T) {
	f := newSetupFixture(t, "claude", "codex", "pi", "agy", "grok", "opencode")
	setupWriteState(t, f, "claude", "1")
	host := healthyHost()
	host.harnessScan = func() harnesscan.Result { return scanOf(f) }
	if code, _, stderr := runDoctorTest(t, []string{"--skip-mcp"}, host); code != 0 {
		t.Fatalf("exit code = %d (%s)", code, stderr)
	}
	if calls := f.calls(); calls != nil {
		t.Fatalf("doctor ran tool commands: %q", calls)
	}
}
