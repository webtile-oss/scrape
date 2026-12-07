package daemon

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// TestClaimSocketPathSymlinkIsNotFollowed checks that a symbolic link at the socket path is refused and that neither the
// link nor its target is removed or taken over, whether the target is a live socket or a stale one.
func TestClaimSocketPathSymlinkIsNotFollowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		live bool
	}{
		{name: "live socket target", live: true},
		{name: "stale socket target", live: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := shortSocketDir(t)
			target := filepath.Join(dir, "t.sock")
			link := filepath.Join(dir, "d.sock")
			ln, err := net.Listen("unix", target)
			if err != nil {
				t.Fatalf("Listen(unix): %v", err)
			}
			ln.(*net.UnixListener).SetUnlinkOnClose(false)
			if tt.live {
				t.Cleanup(func() { _ = ln.Close() })
			} else if err := ln.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			t.Cleanup(func() { removeIfPresent(t, target) })
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("Symlink: %v", err)
			}

			err = claimSocketPath(link)
			if err == nil {
				t.Fatal("claimSocketPath(symlink) = nil, want an error")
			}
			var running *AlreadyRunningError
			if errors.As(err, &running) {
				t.Fatalf("claimSocketPath(symlink) = %v, want a refusal that is not AlreadyRunningError", err)
			}
			if info, err := os.Lstat(link); err != nil || info.Mode().Type() != fs.ModeSymlink {
				t.Fatalf("symlink at the socket path was changed: Lstat = %v, err %v", info, err)
			}
			if info, err := os.Lstat(target); err != nil || info.Mode().Type() != fs.ModeSocket {
				t.Fatalf("link target was changed: Lstat = %v, err %v", info, err)
			}
		})
	}
}

// TestClaimSocketPathKeepsSocketWhenProbeFails checks that a socket file whose probe fails with an error other than
// ECONNREFUSED is left in place. The file is made unreachable with mode 000, so connect fails with EACCES.
func TestClaimSocketPathKeepsSocketWhenProbeFails(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("connect to a socket file with mode 000 succeeds for root and is not supported on Windows")
	}
	dir := shortSocketDir(t)
	sock := filepath.Join(dir, "d.sock")
	stale, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("Listen(unix): %v", err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := os.Chmod(sock, 0); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	err = claimSocketPath(sock)
	if err == nil {
		t.Fatal("claimSocketPath() = nil for a probe that fails with EACCES, want an error")
	}
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("claimSocketPath() error = %v, want the EACCES of the probe", err)
	}
	info, err := os.Lstat(sock)
	if err != nil {
		t.Fatalf("socket file was removed after a failed probe: %v", err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		t.Fatalf("socket file type = %v, want a socket", info.Mode().Type())
	}
}
