package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAcquireLock(t *testing.T) {
	t.Parallel()

	acquirers := map[string]func(string) (func() error, error){
		"AcquireLock":    AcquireLock,
		"createLockFile": createLockFile,
	}
	for name, acquire := range acquirers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "run", "daemon.lock")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			release, err := acquire(path)
			if err != nil {
				t.Fatalf("first acquire: %v", err)
			}
			if _, err := acquire(path); !errors.Is(err, ErrLocked) {
				t.Fatalf("second acquire error = %v, want ErrLocked while the first is held", err)
			}
			if err := release(); err != nil {
				t.Fatalf("release: %v", err)
			}
			release, err = acquire(path)
			if err != nil {
				t.Fatalf("acquire after release: %v", err)
			}
			if err := release(); err != nil {
				t.Fatalf("release after re-acquire: %v", err)
			}
		})
	}
}
