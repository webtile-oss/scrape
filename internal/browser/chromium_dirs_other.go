//go:build !unix

package browser

// dirAccessWritable reports true for every existing directory on systems without access(2). Chromium reads the XDG
// directories only on Unix systems other than macOS, so on these systems the answer does not change where it writes, and
// a probe that writes into the user's directory is not worth its risk.
func dirAccessWritable(string) bool {
	return true
}
