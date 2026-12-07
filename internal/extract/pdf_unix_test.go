//go:build unix

package extract

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writePDFToTextStub writes a POSIX shell stand-in for pdftotext with the given body and returns its path.
func writePDFToTextStub(t *testing.T, body string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "pdftotext")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil { //nolint:gosec // test stand-in executable.
		t.Fatalf("write stand-in: %v", err)
	}
	return bin
}

// grandchildPID reads the process id that a stand-in wrote to pidFile. It kills that process at cleanup, so a
// failing run does not leave it running.
func grandchildPID(t *testing.T, pidFile string) int {
	t.Helper()
	raw, err := os.ReadFile(pidFile) //nolint:gosec // pidFile is a test-owned temporary path.
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse grandchild pid %q: %v", raw, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// processGone polls until pid no longer exists and reports whether it disappeared within the wait.
func processGone(pid int, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestPDFToTextCancelKillsGrandchildren checks that canceling a run returns promptly and kills a background
// grandchild that holds the stdout pipe, including when the main process ignores SIGTERM.
func TestPDFToTextCancelKillsGrandchildren(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{
			name: "background grandchild inherits stdout",
			body: `sleep 20 & echo $! > '%[1]s'; sleep 20`,
		},
		{
			name: "main process ignores SIGTERM",
			body: `trap '' TERM; sleep 20 & echo $! > '%[1]s'; while :; do sleep 1; done`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
			bin := writePDFToTextStub(t, strings.ReplaceAll(tt.body, "%[1]s", pidFile))

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			start := time.Now()
			_, err := runPDFToText(ctx, bin, []byte("%PDF"), 1)
			elapsed := time.Since(start)

			if err == nil {
				t.Fatal("runPDFToText error = nil, want a canceled run")
			}
			if elapsed > 8*time.Second {
				t.Fatalf("runPDFToText returned after %s, want within 8s of cancellation", elapsed)
			}
			pid := grandchildPID(t, pidFile)
			if !processGone(pid, 3*time.Second) {
				t.Fatalf("grandchild %d still running after the canceled run", pid)
			}
		})
	}
}

// TestPDFToTextWaitDelayBoundsOpenPipes checks that a pdftotext that exits while a background grandchild still
// holds its stdout pipe returns after pdfWaitDelay instead of waiting for the grandchild.
func TestPDFToTextWaitDelayBoundsOpenPipes(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	bin := writePDFToTextStub(t, `sleep 20 & echo $! > '`+pidFile+`'; exit 0`)

	start := time.Now()
	_, err := runPDFToText(t.Context(), bin, []byte("%PDF"), 1)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("runPDFToText error = nil, want the WaitDelay error")
	}
	if limit := pdfWaitDelay + 5*time.Second; elapsed > limit {
		t.Fatalf("runPDFToText returned after %s, want within %s of the pipe holder", elapsed, limit)
	}
	pid := grandchildPID(t, pidFile)
	if processGone(pid, 0) {
		t.Fatalf("grandchild %d is gone, want it still running: WaitDelay does not signal processes", pid)
	}
}
