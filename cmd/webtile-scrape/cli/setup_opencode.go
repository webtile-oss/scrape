package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/harnesscan"
)

// opencode 2 reads MCP servers from mcp.servers, while opencode 1 releases before 1.18 accept only server names
// directly under mcp and reject the whole file otherwise; opencode 2 also migrates opencode.db so older 1.x
// copies crash before reading opencode.json. Setup therefore verifies the active PATH binary as a hard gate
// (restoring snapshotted configs on failure) and reports stale or failing secondary installs as non-fatal notes.

// opencodeConfigFiles returns the global opencode config files that "opencode mcp add --global" may write.
func opencodeConfigFiles(env setupEnv) []string {
	base := ""
	if env.getenv != nil {
		base = strings.TrimSpace(env.getenv("XDG_CONFIG_HOME"))
	}
	if base == "" || !filepath.IsAbs(base) {
		if env.home == "" {
			return nil
		}
		base = filepath.Join(env.home, ".config")
	}
	dir := filepath.Join(base, "opencode")
	return []string{
		filepath.Join(dir, "opencode.json"),
		filepath.Join(dir, "opencode.jsonc"),
		filepath.Join(dir, ".opencode", "opencode.json"),
		filepath.Join(dir, ".opencode", "opencode.jsonc"),
		filepath.Join(dir, "config.json"),
	}
}

// fileSnapshot is the state of one file before setup changed it.
type fileSnapshot struct {
	path   string
	data   []byte
	mode   fs.FileMode
	exists bool
}

func snapshotFiles(paths []string) ([]fileSnapshot, error) {
	snaps := make([]fileSnapshot, 0, len(paths))
	for _, p := range paths {
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			snaps = append(snaps, fileSnapshot{path: p})
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", p)
		}
		data, err := os.ReadFile(p) //nolint:gosec // G304: the user's own opencode config file.
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, fileSnapshot{path: p, data: data, mode: info.Mode().Perm(), exists: true})
	}
	return snaps, nil
}

// restoreFiles puts every snapshotted file back as it was: rewritten when it existed, removed when it did not.
func restoreFiles(snaps []fileSnapshot) error {
	var errs []error
	for _, s := range snaps {
		if !s.exists {
			if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		current, err := os.ReadFile(s.path)
		if err == nil && string(current) == string(s.data) {
			continue
		}
		if err := os.WriteFile(s.path, s.data, s.mode); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// opencodeInstallPaths are the places opencode installers put the binary besides PATH.
func opencodeInstallPaths(env setupEnv) []string {
	paths := []string{
		"/opt/homebrew/bin/opencode",
		"/usr/local/bin/opencode",
		"/usr/bin/opencode",
	}
	if env.home != "" {
		paths = append(paths,
			filepath.Join(env.home, ".opencode", "bin", "opencode"),
			filepath.Join(env.home, ".bun", "bin", "opencode"),
			filepath.Join(env.home, ".local", "bin", "opencode"),
			filepath.Join(env.home, ".npm-global", "bin", "opencode"),
		)
	}
	return paths
}

// opencodeBinaries returns activeBin first, followed by every other distinct opencode executable
// found by the harness scan or installed in the usual locations.
func opencodeBinaries(env setupEnv, activeBin string, scanned []harnesscan.Binary) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		key := p
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			key = resolved
		}
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}
	add(activeBin)
	for _, b := range scanned {
		add(b.Path)
	}
	for _, p := range opencodeInstallPaths(env) {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			add(p)
		}
	}
	return out
}

// opencodeSupportsAdd reports whether major.minor supports opencode 2.x non-interactive mcp add and config.
func opencodeSupportsAdd(major, minor int) bool {
	return major > opencodeMinMajor || (major == opencodeMinMajor && minor >= opencodeMinMinor)
}

// opencodeLabel formats a clean human-readable label for an opencode --version string without
// duplicating the "opencode" prefix when the version output already starts with it.
func opencodeLabel(ver string) string {
	ver = strings.TrimSpace(stripANSI(ver))
	if ver == "" {
		return "opencode"
	}
	lower := strings.ToLower(ver)
	if lower == "opencode" || strings.HasPrefix(lower, "opencode ") {
		return ver
	}
	return "opencode " + ver
}

// opencodeVersion parses the major and minor version and raw ANSI-stripped version text from
// "<bin> --version". ok is false when --version fails or contains no MAJOR.MINOR pair.
func opencodeVersion(ctx context.Context, dir, bin string, environ []string) (major, minor int, raw string, ok bool) {
	res, err := runSetupTool(ctx, dir, bin, []string{"--version"}, environ)
	if err != nil || res.exitCode != 0 {
		return 0, 0, "", false
	}
	ver := strings.TrimSpace(stripANSI(res.stdout))
	match := versionPattern.FindStringSubmatch(ver)
	if match == nil {
		return 0, 0, ver, false
	}
	maj, errMajor := strconv.Atoi(match[1])
	minVer, errMinor := strconv.Atoi(match[2])
	if errMajor != nil || errMinor != nil {
		return 0, 0, ver, false
	}
	return maj, minVer, ver, true
}

// opencodeConfigArgs returns the command that prints bin's parsed config without starting MCP servers. opencode 2
// needs --standalone so a running background service with an older view of the file is not asked.
func opencodeConfigArgs(major int) []string {
	if major >= 2 {
		return []string{"debug", "config", "--standalone"}
	}
	return []string{"debug", "config"}
}

// verifyOpencodeReaders verifies that the active opencode binary (bins[0]) parses the global config
// and sees the registered server; any failure on bins[0] returns an error so the caller restores
// the snapshotted config. Secondary binaries (bins[1:]) are probed safely and yield non-fatal
// ANSI-free warnings without rolling back a verified active binary.
func verifyOpencodeReaders(ctx context.Context, dir string, bins []string, environ []string) ([]string, error) {
	if len(bins) == 0 {
		return nil, nil
	}
	activeBin := bins[0]
	activeMajor, _, activeVer, _ := opencodeVersion(ctx, dir, activeBin, environ)
	activeLabel := opencodeLabel(activeVer)

	res, err := runSetupTool(ctx, dir, activeBin, opencodeConfigArgs(activeMajor), environ)
	if err != nil {
		return nil, fmt.Errorf("could not check the config with opencode at %s: %w", activeBin, err)
	}
	if res.exitCode != 0 {
		return nil, fmt.Errorf("%s at %s cannot read the opencode config (%s); upgrade or remove that opencode and run %s setup again",
			activeLabel, activeBin, firstLines(res.stdout+"\n"+res.stderr, 2), brand.BinaryName)
	}
	found, err := opencodeListsServer(res)
	if err != nil {
		return nil, fmt.Errorf("%s at %s printed a config setup cannot read: %w", activeLabel, activeBin, err)
	}
	if !found {
		return nil, fmt.Errorf("%s at %s does not see %s in the opencode config", activeLabel, activeBin, setupServerName)
	}

	var warnings []string
	for _, secBin := range bins[1:] {
		secMajor, secMinor, secVer, ok := opencodeVersion(ctx, dir, secBin, environ)
		secLabel := opencodeLabel(secVer)
		if !ok {
			warnings = append(warnings, stripANSI(fmt.Sprintf(
				"could not read version of secondary %s at %s (%s at %s is verified); upgrade or remove the secondary copy",
				secLabel, secBin, activeLabel, activeBin)))
			continue
		}
		if !opencodeSupportsAdd(secMajor, secMinor) {
			warnings = append(warnings, stripANSI(fmt.Sprintf(
				"older %s at %s cannot read opencode 2.x config (%s at %s is verified); upgrade or remove the older copy",
				secLabel, secBin, activeLabel, activeBin)))
			continue
		}
		secRes, secErr := runSetupTool(ctx, dir, secBin, opencodeConfigArgs(secMajor), environ)
		if secErr != nil {
			warnings = append(warnings, stripANSI(fmt.Sprintf(
				"could not check the config with secondary %s at %s (%s); %s at %s is verified",
				secLabel, secBin, stripANSI(secErr.Error()), activeLabel, activeBin)))
			continue
		}
		if secRes.exitCode != 0 {
			warnings = append(warnings, stripANSI(fmt.Sprintf(
				"secondary %s at %s cannot read the opencode config (%s); %s at %s is verified",
				secLabel, secBin, firstLines(secRes.stdout+"\n"+secRes.stderr, 2), activeLabel, activeBin)))
			continue
		}
		secFound, parseErr := opencodeListsServer(secRes)
		if parseErr != nil {
			warnings = append(warnings, stripANSI(fmt.Sprintf(
				"secondary %s at %s printed a config setup cannot read (%s); %s at %s is verified",
				secLabel, secBin, stripANSI(parseErr.Error()), activeLabel, activeBin)))
			continue
		}
		if !secFound {
			warnings = append(warnings, stripANSI(fmt.Sprintf(
				"secondary %s at %s does not see %s in the opencode config (%s at %s is verified)",
				secLabel, secBin, setupServerName, activeLabel, activeBin)))
		}
	}
	return warnings, nil
}

// opencodeListsServer reports whether "opencode debug config" output lists the server, under mcp.servers (opencode 2)
// or directly under mcp (opencode 1). opencode 1 prints one config object; opencode 2 prints a list of sources. Setup
// runs it only to check the result of its own add, never to inspect the state before a plan.
func opencodeListsServer(res setupResult) (bool, error) {
	if res.exitCode != 0 {
		return false, res.describe("opencode debug config failed")
	}
	type mcpHolder struct {
		MCP map[string]json.RawMessage `json:"mcp"`
	}
	has := func(h mcpHolder) bool {
		if _, ok := h.MCP[setupServerName]; ok {
			return true
		}
		var servers map[string]json.RawMessage
		if raw, ok := h.MCP["servers"]; ok && json.Unmarshal(raw, &servers) == nil {
			_, ok := servers[setupServerName]
			return ok
		}
		return false
	}
	out := strings.TrimSpace(stripANSI(res.stdout))
	if strings.HasPrefix(out, "[") {
		var sources []struct {
			Info mcpHolder `json:"info"`
		}
		if err := json.Unmarshal([]byte(out), &sources); err != nil {
			return false, fmt.Errorf("parse opencode debug config: %w", err)
		}
		for _, s := range sources {
			if has(s.Info) {
				return true, nil
			}
		}
		return false, nil
	}
	var cfg mcpHolder
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return false, fmt.Errorf("parse opencode debug config: %w", err)
	}
	return has(cfg), nil
}

// firstLines returns the first n non-empty lines of s with ANSI escape sequences removed, joined with "; ".
func firstLines(s string, n int) string {
	s = stripANSI(s)
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if len(lines) == n {
			break
		}
	}
	return strings.Join(lines, "; ")
}
