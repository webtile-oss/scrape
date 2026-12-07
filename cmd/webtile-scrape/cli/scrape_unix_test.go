//go:build unix

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestScrapeBatchFIFOWithoutWriterIsInterrupted checks that a --batch named pipe that has no writer does not hold the
// interrupt. Opening such a pipe blocks until a writer opens it, so the run must return with exitInterrupted within a second
// of the cancellation, while the open is still blocked.
func TestScrapeBatchFIFOWithoutWriterIsInterrupted(t *testing.T) {
	t.Parallel()

	fifo := filepath.Join(t.TempDir(), "urls.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	// Opening the write end releases the reader that the cancelled run leaves blocked in open, so its goroutine ends. The
	// write end is opened without blocking, so this does nothing when no reader is waiting.
	t.Cleanup(func() {
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // G304: fifo is a named pipe that this test created in its temporary directory.
			_ = w.Close()
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		code   int
		stderr string
	}
	done := make(chan outcome, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code := executeScrape(ctx, []string{"--batch", fifo}, nil, &stdout, &stderr)
		done <- outcome{code: code, stderr: stderr.String()}
	}()

	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case got := <-done:
		if got.code != exitInterrupted {
			t.Fatalf("exit code = %d, want %d (stderr %q)", got.code, exitInterrupted, got.stderr)
		}
		if got.stderr != "webtile-scrape: interrupted\n" {
			t.Fatalf("stderr = %q, want the interrupt notice", got.stderr)
		}
	case <-time.After(time.Second):
		t.Fatal("the batch run did not return within 1s of the interrupt while the FIFO had no writer")
	}
}
