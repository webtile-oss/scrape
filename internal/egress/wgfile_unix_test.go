//go:build unix

package egress

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeFileInfo is an os.FileInfo whose Sys value is set by the test.
type fakeFileInfo struct {
	sys any
}

// Name returns a fixed file name.
func (fakeFileInfo) Name() string { return "wg.conf" }

// Size returns 0.
func (fakeFileInfo) Size() int64 { return 0 }

// Mode returns 0600.
func (fakeFileInfo) Mode() os.FileMode { return 0o600 }

// ModTime returns the zero time.
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }

// IsDir returns false.
func (fakeFileInfo) IsDir() bool { return false }

// Sys returns the value that the test set.
func (f fakeFileInfo) Sys() any { return f.sys }

func TestCheckWGFileOwner(t *testing.T) {
	t.Parallel()

	currentUID := uint32(os.Getuid()) //nolint:gosec // os.Getuid returns a valid uid on Unix; the test only derives a different uid from it.
	tests := []struct {
		name    string
		sys     any
		wantErr string
	}{
		{name: "owned by the current user", sys: &syscall.Stat_t{Uid: currentUID}},
		{name: "owned by another user", sys: &syscall.Stat_t{Uid: currentUID + 1}, wantErr: "owned by the current user"},
		// On Unix a Sys value that is not a *syscall.Stat_t is rejected, because the owner cannot be verified.
		// This covers a nil Sys and a FileInfo from a platform that reports no stat record.
		{name: "sys is nil", sys: nil, wantErr: "owner of the file is unknown"},
		{name: "sys is not a stat record", sys: "not a stat record", wantErr: "owner of the file is unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkWGFileOwner(fakeFileInfo{sys: tt.sys})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkWGFileOwner: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("checkWGFileOwner error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
