//go:build !unix

package egress

import "os"

// checkWGFileOwner accepts every file on platforms without POSIX ownership.
func checkWGFileOwner(os.FileInfo) error {
	return nil
}
