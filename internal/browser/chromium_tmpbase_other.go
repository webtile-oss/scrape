//go:build !unix || darwin

package browser

import "github.com/webtile-oss/scrape/internal/rcerr"

// chooseBrowserTmpBase returns tempDir on this system. Chromium's singleton socket is not a UNIX socket path here, so every
// browser launch keeps the temporary directory that it inherits.
func chooseBrowserTmpBase(tempDir, _ string) (string, error) {
	return tempDir, nil
}

// createBrowserTmpDir is never reached on this system, because chooseBrowserTmpBase returns the inherited directory. It
// refuses instead of creating a directory that no launch expects.
func createBrowserTmpDir(string) (string, error) {
	return "", rcerr.New(rcerr.CodeBrowserUnavailable, "a short browser temporary directory is not supported on this system")
}
