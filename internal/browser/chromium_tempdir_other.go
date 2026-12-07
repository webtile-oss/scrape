//go:build !unix

package browser

// removeChromiumTempDir does nothing on this system. The helper follows the singleton socket link that Chromium creates on
// unix systems, and this build leaves the browser's temporary directory to the browser itself.
func removeChromiumTempDir(string, string) error {
	return nil
}
