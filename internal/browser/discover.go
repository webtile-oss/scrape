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
	// HomeDir is the user's home directory that holds the webtile-scrape browser cache. Empty skips the cache.
	HomeDir string
	// LookPath resolves a command name on PATH.
	LookPath func(string) (string, error)
	// Stat reports the file information of a path.
	Stat func(string) (os.FileInfo, error)
	// Getenv reads an environment variable.
	Getenv func(string) string
}

// DefaultEnv returns an Env backed by the real host.
func DefaultEnv() Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return Env{
		GOOS:     runtime.GOOS,
		HomeDir:  home,
		LookPath: exec.LookPath,
		Stat:     os.Stat,
		Getenv:   os.Getenv,
	}
}

// systemCommands are the PATH names probed after the headless-shell candidates, in order.
var systemCommands = []string{
	"chromium",
	"chromium-browser",
	"google-chrome",
	"google-chrome-stable",
	"brave-browser",
	"microsoft-edge",
}

// darwinApps are the macOS application binaries probed when GOOS is darwin, in order.
var darwinApps = []string{
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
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
// browser: Chrome in Program Files, Program Files (x86), and the per-user LOCALAPPDATA install, then Edge, then Brave.
var windowsApps = []windowsApp{
	{root: "ProgramFiles", path: `Google\Chrome\Application\chrome.exe`},
	{root: "ProgramFiles(x86)", path: `Google\Chrome\Application\chrome.exe`},
	{root: "LOCALAPPDATA", path: `Google\Chrome\Application\chrome.exe`},
	{root: "ProgramFiles", path: `Microsoft\Edge\Application\msedge.exe`},
	{root: "ProgramFiles(x86)", path: `Microsoft\Edge\Application\msedge.exe`},
	{root: "ProgramFiles", path: `BraveSoftware\Brave-Browser\Application\brave.exe`},
	{root: "ProgramFiles(x86)", path: `BraveSoftware\Brave-Browser\Application\brave.exe`},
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

// cachedHeadlessShell returns the first executable headless shell in the webtile-scrape cache directory, in headlessShellNames order.
func cachedHeadlessShell(env Env) (string, bool) {
	if env.HomeDir == "" {
		return "", false
	}
	for _, name := range headlessShellNames {
		if env.GOOS == "windows" {
			name += ".exe"
		}
		path := brand.DirPath(filepath.Join(env.HomeDir, ".cache"), "browser", name)
		if isExecutable(path, env) {
			return path, true
		}
	}
	return "", false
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
