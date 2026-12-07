//go:build unix

package egress

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// checkWGFileOwner returns an error unless the file described by info is owned by the current user.
func checkWGFileOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("owner of the file is unknown")
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("must be owned by the current user (uid %d)", os.Getuid())
	}
	return nil
}
