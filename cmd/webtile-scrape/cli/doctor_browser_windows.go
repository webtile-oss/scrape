//go:build windows

package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// versionFolder matches the folder that Chrome and Edge name after their engine version, such as 131.0.6778.85.
var versionFolder = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)

// installedBrowserVersion returns the newest version folder that Chrome or Edge keeps next to the executable at path
// (Application\a.b.c.d\), with the product name, so that the doctor need not run the browser. It reports false when no such
// folder exists.
func installedBrowserVersion(path string) (string, bool) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return "", false
	}
	newest := ""
	for _, entry := range entries {
		if !entry.IsDir() || !versionFolder.MatchString(entry.Name()) {
			continue
		}
		if newest == "" || newerVersion(entry.Name(), newest) {
			newest = entry.Name()
		}
	}
	if newest == "" {
		return "", false
	}
	product := "Chrome"
	if strings.EqualFold(filepath.Base(path), "msedge.exe") {
		product = "Microsoft Edge"
	}
	return product + " " + newest, true
}

// newerVersion reports whether the dotted version a is newer than b. Both have four numeric parts, as versionFolder requires.
func newerVersion(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range as {
		x, errA := strconv.Atoi(as[i])
		y, errB := strconv.Atoi(bs[i])
		if errA != nil || errB != nil {
			return false
		}
		if x != y {
			return x > y
		}
	}
	return false
}
