//go:build !windows

package cli

// installedBrowserVersion reports no install-folder version outside Windows, where the doctor runs the browser instead.
func installedBrowserVersion(string) (string, bool) {
	return "", false
}
