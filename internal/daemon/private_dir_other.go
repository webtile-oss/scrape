//go:build !unix

package daemon

import "io/fs"

// checkPrivateDir accepts every directory on systems without owner-only mode bits to check.
func checkPrivateDir(_ string, _ fs.FileInfo) error {
	return nil
}
