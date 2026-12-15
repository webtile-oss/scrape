// Package browser drives the Tier 2 Chromium pool and its in-process SSRF proxy.
//
// This file finds the Chrome or Chromium binary to launch. proxy.go provides the
// authenticated, SSRF-pinned loopback proxy that the browser routes its traffic through.
package browser

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// notFoundMessage is the BROWSER_UNAVAILABLE message when no candidate binary exists.
const notFoundMessage = "no Chrome/Chromium binary found; install one or set --browser-bin"

// headlessShellName is the preferred headless-shell binary name.
const headlessShellName = "chrome-headless-shell"

// headlessShellNames are the headless-shell binary names probed on PATH and in the webtile-scrape cache, in order.
var headlessShellNames = []string{headlessShellName, "chromium-headless-shell"}

// Env supplies the host facts that FindBinary reads. DefaultEnv reads the real host.
type Env struct {
	// GOOS selects the platform-specific candidate paths and the executable-bit rule.
	GOOS string
	// HomeDir is the user's home directory. It holds the Playwright browser caches and, when CacheDir is empty, the
	// webtile-scrape browser cache under .cache. Empty skips both.
	HomeDir string
	// CacheDir is the user's cache directory, as os.UserCacheDir reports it: $XDG_CACHE_HOME or ~/.cache on Linux and
	// ~/Library/Caches on macOS. The webtile-scrape browser cache is <CacheDir>/webtile/scrape/browser. Empty falls back
	// to <HomeDir>/.cache.
	CacheDir string
	// LookPath resolves a command name on PATH.
	LookPath func(string) (string, error)
	// Stat reports the file information of a path.
	Stat func(string) (os.FileInfo, error)
	// ReadDir reads a directory for cached browser discovery (e.g. Playwright headless shell). Optional.
	ReadDir func(string) ([]os.DirEntry, error)
	// Getenv reads an environment variable.
	Getenv func(string) string
}

// DefaultEnv returns an Env backed by the real host.
func DefaultEnv() Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		cacheDir = ""
	}
	return Env{
		GOOS:     runtime.GOOS,
		HomeDir:  home,
		CacheDir: cacheDir,
		LookPath: exec.LookPath,
		Stat:     os.Stat,
		ReadDir:  os.ReadDir,
		Getenv:   os.Getenv,
	}
}

// IsHeadlessShell reports whether path names a lightweight standalone headless-shell binary rather than a full
// desktop browser.
func IsHeadlessShell(path string) bool {
	base := path
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	base = strings.ToLower(strings.TrimSuffix(base, ".exe"))
	switch base {
	case "chrome-headless-shell", "chromium-headless-shell", "headless_shell":
		return true
	default:
		return false
	}
}

// systemCommands are the PATH names probed after headless-shell candidates, in order.
// Personal desktop browsers such as brave-browser are intentionally omitted from implicit auto-discovery;
// pass --browser-bin or WEBTILE_SCRAPE_BROWSER_BIN to opt in explicitly.
var systemCommands = []string{
	"chromium",
	"chromium-browser",
	"google-chrome",
	"google-chrome-stable",
	"microsoft-edge",
}

// darwinApps are the macOS application binaries probed when GOOS is darwin, in order.
var darwinApps = []string{
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
}

// windowsApp is a browser executable below a Windows directory named by an environment variable.
type windowsApp struct {
	// root is the environment variable that names the directory.
	root string
	// path is the executable path below root.
	path string
}

// windowsApps are the Windows browser locations in probe order. Each browser is tried in every root before the next
// browser: Chrome in Program Files, Program Files (x86), and the per-user LOCALAPPDATA install, then Edge.
var windowsApps = []windowsApp{
	{root: "ProgramFiles", path: `Google\Chrome\Application\chrome.exe`},
	{root: "ProgramFiles(x86)", path: `Google\Chrome\Application\chrome.exe`},
	{root: "LOCALAPPDATA", path: `Google\Chrome\Application\chrome.exe`},
	{root: "ProgramFiles", path: `Microsoft\Edge\Application\msedge.exe`},
	{root: "ProgramFiles(x86)", path: `Microsoft\Edge\Application\msedge.exe`},
}

// FindBinary returns the Chrome or Chromium binary to launch.
//
// An explicit path wins and must be a regular executable file. Without one, FindBinary tries
// chrome-headless-shell and chromium-headless-shell on PATH, then the webtile-scrape cache files, then
// the system browsers on PATH, then the platform's standard install locations. On Windows the
// install locations are ordered by browser first and install root second. It returns
// BROWSER_UNAVAILABLE when nothing usable exists.
func FindBinary(explicit string, env Env) (string, error) {
	if explicit != "" {
		if err := checkExplicit(explicit, env); err != nil {
			return "", err
		}
		return explicit, nil
	}

	for _, name := range headlessShellNames {
		if path, err := env.LookPath(name); err == nil {
			return path, nil
		}
	}

	if cached, ok := cachedHeadlessShell(env); ok {
		return cached, nil
	}

	if pw, ok := playwrightHeadlessShell(env); ok {
		return pw, nil
	}

	for _, name := range systemCommands {
		if path, err := env.LookPath(name); err == nil {
			return path, nil
		}
	}

	switch env.GOOS {
	case "darwin":
		for _, path := range darwinApps {
			if isExecutable(path, env) {
				return path, nil
			}
		}
	case "windows":
		for _, app := range windowsApps {
			root := env.Getenv(app.root)
			if root == "" {
				continue
			}
			path := strings.TrimRight(root, `\`) + `\` + app.path
			if isExecutable(path, env) {
				return path, nil
			}
		}
	}

	return "", rcerr.New(rcerr.CodeBrowserUnavailable, notFoundMessage)
}

// checkExplicit reports BROWSER_UNAVAILABLE unless path is a regular executable file.
func checkExplicit(path string, env Env) error {
	info, err := env.Stat(path)
	if err != nil {
		return rcerr.Wrap(rcerr.CodeBrowserUnavailable, fmt.Sprintf("browser binary %q is not a regular executable file", path), err)
	}
	if !isExecutableInfo(info, env.GOOS) {
		return rcerr.New(rcerr.CodeBrowserUnavailable, fmt.Sprintf("browser binary %q is not a regular executable file", path))
	}
	return nil
}

// cachedHeadlessShell returns the first executable headless shell in the webtile-scrape cache directory, in
// headlessShellNames order. The cache is <CacheDir>/webtile/scrape/browser, which is ~/Library/Caches on macOS. The older
// <HomeDir>/.cache location is still read, so a shell that was put there keeps working.
func cachedHeadlessShell(env Env) (string, bool) {
	for _, root := range cacheRoots(env) {
		for _, name := range headlessShellNames {
			if env.GOOS == "windows" {
				name += ".exe"
			}
			path := brand.DirPath(root, "browser", name)
			if isExecutable(path, env) {
				return path, true
			}
		}
	}
	return "", false
}

// cacheRoots returns the directories that may hold the webtile-scrape browser cache, in lookup order: the user cache
// directory, then <HomeDir>/.cache when that is another directory. It returns nil when neither is known.
func cacheRoots(env Env) []string {
	var roots []string
	if env.CacheDir != "" {
		roots = append(roots, env.CacheDir)
	}
	if env.HomeDir != "" {
		if legacy := filepath.Join(env.HomeDir, ".cache"); legacy != env.CacheDir {
			roots = append(roots, legacy)
		}
	}
	return roots
}

// playwrightHeadlessShell searches Playwright's browser cache for a cached chromium_headless_shell binary,
// preferring the highest numeric revision. This avoids launching a heavy desktop browser (~1.5 GiB RSS) when a
// lightweight headless shell (~200-350 MiB RSS) is already cached on the host.
func playwrightHeadlessShell(env Env) (string, bool) {
	if env.ReadDir == nil {
		return "", false
	}
	roots := playwrightCacheRoots(env)
	subpaths := playwrightShellSubpaths(env.GOOS)
	for _, root := range roots {
		entries, err := env.ReadDir(root)
		if err != nil {
			continue
		}
		type revDir struct {
			rev  int
			name string
		}
		var dirs []revDir
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			rest, ok := strings.CutPrefix(entry.Name(), "chromium_headless_shell-")
			if !ok {
				continue
			}
			rev, _ := strconv.Atoi(rest)
			dirs = append(dirs, revDir{rev: rev, name: entry.Name()})
		}
		sort.Slice(dirs, func(i, j int) bool {
			if dirs[i].rev != dirs[j].rev {
				return dirs[i].rev > dirs[j].rev
			}
			return dirs[i].name > dirs[j].name
		})
		for _, dir := range dirs {
			for _, rel := range subpaths {
				candidate := joinOSPath(env.GOOS, root, dir.name, rel)
				if isExecutable(candidate, env) {
					return candidate, true
				}
			}
		}
	}
	return "", false
}

func playwrightCacheRoots(env Env) []string {
	var roots []string
	if env.Getenv != nil {
		if custom := strings.TrimSpace(env.Getenv("PLAYWRIGHT_BROWSERS_PATH")); custom != "" && custom != "0" {
			roots = append(roots, custom)
		}
	}
	switch env.GOOS {
	case "darwin":
		if env.HomeDir != "" {
			roots = append(roots, filepath.Join(env.HomeDir, "Library", "Caches", "ms-playwright"))
		}
	case "windows":
		if env.Getenv != nil {
			if local := strings.TrimSpace(env.Getenv("LOCALAPPDATA")); local != "" {
				roots = append(roots, strings.TrimRight(local, `\`)+`\ms-playwright`)
			}
		}
	default:
		if env.Getenv != nil {
			if xdg := strings.TrimSpace(env.Getenv("XDG_CACHE_HOME")); xdg != "" {
				roots = append(roots, filepath.Join(xdg, "ms-playwright"))
			}
		}
		if env.HomeDir != "" {
			roots = append(roots, filepath.Join(env.HomeDir, ".cache", "ms-playwright"))
		}
	}
	return roots
}

func playwrightShellSubpaths(goos string) []string {
	switch goos {
	case "darwin":
		return []string{
			"chrome-headless-shell-mac-arm64/chrome-headless-shell",
			"chrome-headless-shell-mac-x64/chrome-headless-shell",
			"chrome-mac/headless_shell",
		}
	case "windows":
		return []string{
			`chrome-headless-shell-win64\chrome-headless-shell.exe`,
			`chrome-win\headless_shell.exe`,
		}
	default:
		return []string{
			"chrome-headless-shell-linux64/chrome-headless-shell",
			"chrome-headless-shell-linux-arm64/chrome-headless-shell",
			"chrome-linux/headless_shell",
		}
	}
}

func joinOSPath(goos string, parts ...string) string {
	if goos == "windows" {
		clean := make([]string, 0, len(parts))
		for _, p := range parts {
			clean = append(clean, strings.Trim(p, `\`))
		}
		return strings.Join(clean, `\`)
	}
	return filepath.Join(parts...)
}

// isExecutable reports whether path is a regular executable file on env's platform.
func isExecutable(path string, env Env) bool {
	info, err := env.Stat(path)
	if err != nil {
		return false
	}
	return isExecutableInfo(info, env.GOOS)
}

// isExecutableInfo reports whether info is a regular file that can run on goos.
// Windows has no executable bit, so any regular file qualifies there.
func isExecutableInfo(info os.FileInfo, goos string) bool {
	if !info.Mode().IsRegular() {
		return false
	}
	if goos == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}
