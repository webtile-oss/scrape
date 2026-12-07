//go:build unix

package cli

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestServeSignalsIncludeHangup checks the signal list of the serve command on Unix: SIGHUP drains like SIGINT and
// SIGTERM.
func TestServeSignalsIncludeHangup(t *testing.T) {
	t.Parallel()

	want := []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
	if got := serveSignals(); !slices.Equal(got, want) {
		t.Fatalf("serveSignals() = %v, want %v", got, want)
	}
}

// TestServeDrainsOnSIGHUP checks that SIGHUP drains the serve command like SIGTERM: a request in flight completes, and the
// command exits with exitOK. The test sends the signal to its own process, with the signal context that the serve command
// uses, so that the drain starts from a real signal.
func TestServeDrainsOnSIGHUP(t *testing.T) {
	isolateRuntime(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		_, _ = io.WriteString(w, "done")
	})
	withServeFactory(t, okHandler("tcp"), slow)
	sock := wiringSocketPath(t)

	// The guard receives SIGHUP when the serve context does not, so the test fails instead of ending the test binary.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(guard) })
	ctx, stop := signal.NotifyContext(context.Background(), serveSignals()...)
	t.Cleanup(stop)
	t.Cleanup(releaseOnce)

	stderr := &logBuffer{}
	exitCode := make(chan int, 1)
	go func() {
		exitCode <- executeServe(ctx, []string{"--listen", "127.0.0.1:0", "--socket", sock}, mapEnv(nil), stderr)
	}()
	for deadline := time.Now().Add(10 * time.Second); ; {
		conn, err := net.Dial("unix", sock)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s never accepted connections: %v; stderr: %s", sock, err, stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	inFlight := make(chan string, 1)
	go func() {
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 30 * time.Second}
		resp, err := client.Get("http://daemon/")
		if err != nil {
			inFlight <- "error: " + err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			inFlight <- "read error: " + err.Error()
			return
		}
		inFlight <- string(body)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("request in flight never started")
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("kill(self, SIGHUP): %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP did not end the serve context")
	}
	// The shutdown closes the listener first, which removes the socket file while the request still runs.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Lstat(sock); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s still exists after SIGHUP", sock)
		}
		time.Sleep(10 * time.Millisecond)
	}
	releaseOnce()

	select {
	case code := <-exitCode:
		if code != exitOK {
			t.Fatalf("exit code = %d, want %d after SIGHUP; stderr: %s", code, exitOK, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not exit after SIGHUP")
	}
	select {
	case body := <-inFlight:
		if body != "done" {
			t.Fatalf("in-flight request = %q, want %q", body, "done")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
}
