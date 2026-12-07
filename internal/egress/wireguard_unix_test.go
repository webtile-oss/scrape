//go:build unix

package egress

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLoadWireGuardConfigRejectsFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "wg.conf")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := LoadWireGuardConfig(path)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("LoadWireGuardConfig(FIFO) error = %v, want regular file error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LoadWireGuardConfig blocked on a FIFO")
	}
}

func TestLoadWireGuardConfigRejectsOtherOwner(t *testing.T) {
	t.Parallel()

	// Making a file owned by another user needs root. Without root this test is skipped, so the
	// wrong-owner rejection is only exercised when the suite runs as root.
	if os.Getuid() != 0 {
		t.Skip("chown to another uid needs root; wrong-owner rejection is not exercised when not root")
	}

	keys := newWGTestKeys(t)
	path := filepath.Join(t.TempDir(), "wg.conf")
	if err := os.WriteFile(path, []byte(validWGConfigText(keys)), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.Chown(path, 65534, -1); err != nil {
		t.Fatalf("chown config: %v", err)
	}

	_, err := LoadWireGuardConfig(path)
	if err == nil || !strings.Contains(err.Error(), "owned by the current user") {
		t.Fatalf("LoadWireGuardConfig(other owner) error = %v, want owner error", err)
	}
}
