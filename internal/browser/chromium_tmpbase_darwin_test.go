//go:build darwin

package browser

import (
	"strings"
	"testing"
)

// TestChooseBrowserTmpBaseKeepsAnyLengthOnDarwin checks that a macOS browser launch keeps the inherited temporary
// directory whatever its length. The 62-byte limit comes from the Linux SingletonSocket path, and macOS Chromium does not
// put that socket under TMPDIR.
func TestChooseBrowserTmpBaseKeepsAnyLengthOnDarwin(t *testing.T) {
	t.Parallel()

	for _, n := range []int{10, 57, 58, 62, 63, 125, 300} {
		tempDir := "/" + strings.Repeat("t", n-1)
		for _, runtimeDir := range []string{"", "/run/user/1000", "relative"} {
			got, err := chooseBrowserTmpBase(tempDir, runtimeDir)
			if err != nil || got != tempDir {
				t.Errorf("chooseBrowserTmpBase(%d bytes, %q) = %q, %v; want the temporary directory unchanged", n, runtimeDir, got, err)
			}
		}
	}
}
