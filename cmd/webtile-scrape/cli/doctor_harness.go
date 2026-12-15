package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/webtile-oss/scrape/internal/harnesscan"
)

// harnessChecks turns the harness scan into doctor lines. Each tool that is installed, or that holds a webtile-scrape entry,
// gets one summary line, then one line for each warning or error that the scan found about it. The scan only reads
// configuration files, so these lines start no tool, no MCP server and no daemon.
func harnessChecks(res harnesscan.Result) []checkResult {
	var results []checkResult
	for i := range res.Harnesses {
		h := &res.Harnesses[i]
		if worst := h.Worst(); !h.Installed && len(h.Servers) == 0 && worst != harnesscan.SeverityWarn && worst != harnesscan.SeverityError {
			continue
		}
		label := "harness " + h.Name
		results = append(results, checkResult{status: statusOK, label: label, detail: harnessSummary(h)})
		for _, f := range h.Findings {
			switch f.Severity {
			case harnesscan.SeverityError:
				results = append(results, checkResult{status: statusFail, label: label, detail: f.Message})
			case harnesscan.SeverityWarn:
				results = append(results, checkResult{status: statusWarn, label: label, detail: f.Message})
			}
		}
	}
	return results
}

// harnessSummary describes where the tool is installed and whether it holds a webtile-scrape entry.
func harnessSummary(h *harnesscan.Harness) string {
	var parts []string
	switch {
	case len(h.Binaries) > 0:
		parts = append(parts, "installed at "+h.Binaries[0].Path)
	case h.Installed:
		parts = append(parts, "installed")
	default:
		parts = append(parts, "not installed")
	}
	if user := h.User(); user != nil {
		entry := setupServerName + " registered in " + user.Source
		if user.Disabled {
			entry = setupServerName + " is registered in " + user.Source + " but switched off"
		}
		parts = append(parts, entry)
	} else if h.Installed {
		parts = append(parts, setupServerName+" is not registered; run "+setupBareCommand+" setup")
	}
	if scopes := plannedScopes(h); len(scopes) > 0 {
		parts = append(parts, "also in "+strings.Join(scopes, " and ")+" scope")
	}
	if len(h.Competing) > 0 {
		names := make([]string, 0, len(h.Competing))
		for _, c := range h.Competing {
			names = append(names, c.Name)
		}
		parts = append(parts, "overlaps with "+strings.Join(names, ", "))
	}
	return strings.Join(parts, "; ")
}

// doctorJSON is the output of "doctor --json".
type doctorJSON struct {
	// OK is false when any check failed, which is also when the exit status is 1.
	OK     bool              `json:"ok"`
	Checks []doctorJSONCheck `json:"checks"`
	// Scan is what the read-only harness scan found. It is omitted when the host does not scan.
	Scan *harnesscan.Result `json:"scan,omitempty"`
}

// doctorJSONCheck is one check of "doctor --json": the same status, label and detail as a line of the text output.
type doctorJSONCheck struct {
	Status string `json:"status"`
	Label  string `json:"label"`
	Detail string `json:"detail"`
}

// writeDoctorJSON writes the checks and the scan as one indented JSON document.
func writeDoctorJSON(w io.Writer, results []checkResult, scan *harnesscan.Result) error {
	out := doctorJSON{OK: true, Checks: make([]doctorJSONCheck, 0, len(results)), Scan: scan}
	for _, r := range results {
		out.Checks = append(out.Checks, doctorJSONCheck{Status: string(r.status), Label: r.label, Detail: r.detail})
		if r.status == statusFail {
			out.OK = false
		}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return fmt.Errorf("encode doctor json: %w", err)
	}
	return nil
}
