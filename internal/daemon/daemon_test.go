package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/service"
)

// syncBuffer is a bytes.Buffer that the daemon and the test can write and read concurrently.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns everything written so far.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// quietLogger returns a logger that discards its output.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testOptions returns Options that touch only temporary directories: a loopback TCP listener on an ephemeral port, a
// socket file in a short socket directory, and a spill root named spill in t.TempDir.
func testOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		Listen:     "127.0.0.1:0",
		SocketPath: filepath.Join(shortSocketDir(t), "d.sock"),
		SpillRoot:  filepath.Join(t.TempDir(), "spill"),
		Logger:     quietLogger(),
	}
}

// testRun is a Run started in its own goroutine. Its result is available once done is closed.
type testRun struct {
	tcpAddr  string
	unixPath string
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
}

// startRun starts Run and waits until both listeners are up. Cleanup cancels Run and waits for it to return.
func startRun(t *testing.T, opts Options, tcp, unix http.Handler) *testRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &testRun{cancel: cancel, done: make(chan struct{})}
	listening := make(chan struct{})
	opts.OnListening = func(tcpAddr, unixPath string) {
		r.tcpAddr, r.unixPath = tcpAddr, unixPath
		close(listening)
	}
	go func() {
		r.err = Run(ctx, opts, tcp, unix)
		close(r.done)
	}()
	select {
	case <-listening:
	case <-r.done:
		cancel()
		t.Fatalf("Run returned before listening: %v", r.err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("daemon did not start listening")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(30 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	return r
}

// wait returns the error that Run returned, or fails the test when Run has not returned within timeout.
func (r *testRun) wait(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-r.done:
		return r.err
	case <-time.After(timeout):
		t.Fatalf("Run did not return within %s", timeout)
		return nil
	}
}

// textHandler answers every request with status 200 and body.
func textHandler(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	})
}

// tcpClient returns an HTTP client for TCP daemons whose idle connections close when the test ends.
func tcpClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

// unixClient returns an HTTP client that dials the Unix socket at path.
func unixClient(t *testing.T, path string) *http.Client {
	t.Helper()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

// fetch GETs url and returns the body. It fails the test on a transport error or a status other than 200.
func fetch(t *testing.T, client *http.Client, url string) string {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body of GET %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, want 200", url, resp.StatusCode)
	}
	return string(body)
}

// waitGone polls until path no longer exists and fails the test after timeout.
func waitGone(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still exists after %s", path, timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// makeOldDir creates the directory path with a modification time age before now.
func makeOldDir(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("Mkdir(%s): %v", path, err)
	}
	past := time.Now().Add(-age)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatalf("Chtimes(%s): %v", path, err)
	}
}

func TestIsLoopback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		listen  string
		want    bool
		wantErr bool
	}{
		{listen: "127.0.0.1:1", want: true},
		{listen: "[::1]:1", want: true},
		{listen: "localhost:1", want: true},
		{listen: "127.1.2.3:1", want: true},
		{listen: "[::ffff:127.0.0.1]:1", want: true},
		{listen: ":4242", want: false},
		{listen: "0.0.0.0:1", want: false},
		{listen: "[::]:1", want: false},
		{listen: "192.168.1.5:1", want: false},
		{listen: "example.com:1", want: false},
		{listen: "off", want: true},
		{listen: "OFF", want: true},
		{listen: "garbage", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.listen, func(t *testing.T) {
			t.Parallel()

			got, err := IsLoopback(tt.listen)
			if (err != nil) != tt.wantErr {
				t.Fatalf("IsLoopback(%q) error = %v, wantErr %v", tt.listen, err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("IsLoopback(%q) = %v, want %v", tt.listen, got, tt.want)
			}
		})
	}
}

func TestRunNeedsTokenOffLoopback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		listen    string
		wantToken bool
	}{
		{listen: "0.0.0.0:0", wantToken: true},
		{listen: "[::]:0", wantToken: true},
		{listen: ":0", wantToken: true},
		{listen: "garbage"},
	}
	for _, tt := range tests {
		t.Run(tt.listen, func(t *testing.T) {
			t.Parallel()

			opts := testOptions(t)
			opts.Listen = tt.listen
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := Run(ctx, opts, textHandler("tcp"), textHandler("unix"))
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("Run(%q) error = %v, want *ConfigError", tt.listen, err)
			}
			if tt.wantToken && !strings.Contains(err.Error(), "--auth-token") {
				t.Fatalf("Run(%q) error %q does not tell to set --auth-token", tt.listen, err)
			}
			if _, statErr := os.Lstat(opts.SocketPath); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("Run(%q) created a socket before validating: %v", tt.listen, statErr)
			}
		})
	}
}

func TestRunStartsWithToken(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	opts.Listen = "0.0.0.0:0"
	opts.AuthToken = "a-token-of-at-least-24-bytes"
	r := startRun(t, opts, textHandler("tcp"), textHandler("unix"))

	_, port, err := net.SplitHostPort(r.tcpAddr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", r.tcpAddr, err)
	}
	if got := fetch(t, tcpClient(t), "http://127.0.0.1:"+port+"/"); got != "tcp" {
		t.Fatalf("TCP body = %q, want %q", got, "tcp")
	}
}

func TestRunServesBothListeners(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	r := startRun(t, opts, textHandler("tcp"), textHandler("unix"))

	if got := fetch(t, tcpClient(t), "http://"+r.tcpAddr+"/"); got != "tcp" {
		t.Fatalf("TCP body = %q, want %q", got, "tcp")
	}
	if r.unixPath != opts.SocketPath {
		t.Fatalf("unixPath = %q, want %q", r.unixPath, opts.SocketPath)
	}
	if got := fetch(t, unixClient(t, opts.SocketPath), "http://daemon/"); got != "unix" {
		t.Fatalf("unix body = %q, want %q", got, "unix")
	}
}

func TestRunSocketModes(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(shortSocketDir(t), "rc")
	cleanupSocketDir(t, dir)
	opts := testOptions(t)
	opts.SocketPath = filepath.Join(dir, "d.sock")
	startRun(t, opts, textHandler("tcp"), textHandler("unix"))

	info, err := os.Lstat(opts.SocketPath)
	if err != nil {
		t.Fatalf("Lstat(socket): %v", err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		t.Fatalf("socket file type = %v, want a socket", info.Mode().Type())
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %04o, want 0600", perm)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat(dir): %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("socket directory mode = %04o, want 0700", perm)
	}
}

func TestRunRefusesSharedDir(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(shortSocketDir(t), "rc")
	cleanupSocketDir(t, dir)
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // G301: the test makes a shared directory on purpose.
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: the test makes a shared directory on purpose.
		t.Fatalf("Chmod: %v", err)
	}
	opts := testOptions(t)
	opts.SocketPath = filepath.Join(dir, "d.sock")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, opts, textHandler("tcp"), textHandler("unix"))
	if err == nil {
		t.Fatal("Run served from a 0755 socket directory; want an error")
	}
	dirInfo, statErr := os.Stat(dir)
	if statErr != nil {
		t.Fatalf("Stat(dir): %v", statErr)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o755 {
		t.Fatalf("refused directory mode = %04o, want it left at 0755", perm)
	}
}

func TestRunReplacesStaleSocket(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(shortSocketDir(t), "d.sock")
	stale, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("Listen(unix): %v", err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	opts := testOptions(t)
	opts.SocketPath = sock
	startRun(t, opts, textHandler("tcp"), textHandler("unix"))
	if got := fetch(t, unixClient(t, sock), "http://daemon/"); got != "unix" {
		t.Fatalf("unix body = %q, want %q", got, "unix")
	}
}

func TestRunLiveDaemon(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(shortSocketDir(t), "d.sock")
	live, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("Listen(unix): %v", err)
	}
	t.Cleanup(func() { _ = live.Close() })

	opts := testOptions(t)
	opts.SocketPath = sock
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = Run(ctx, opts, textHandler("tcp"), textHandler("unix"))
	var running *AlreadyRunningError
	if !errors.As(err, &running) {
		t.Fatalf("Run error = %v, want *AlreadyRunningError", err)
	}
	if running.Path != sock {
		t.Fatalf("AlreadyRunningError.Path = %q, want %q", running.Path, sock)
	}
	if _, statErr := os.Lstat(sock); statErr != nil {
		t.Fatalf("live daemon's socket was removed: %v", statErr)
	}
}

// TestRunListenOffServesSocketOnly checks that Listen "off" opens no TCP listener: OnListening reports an empty TCP address
// and the Unix socket serves requests.
func TestRunListenOffServesSocketOnly(t *testing.T) {
	t.Parallel()

	for _, listen := range []string{"off", "OFF"} {
		t.Run(listen, func(t *testing.T) {
			t.Parallel()

			opts := testOptions(t)
			opts.Listen = listen
			r := startRun(t, opts, textHandler("tcp"), textHandler("unix"))
			if r.tcpAddr != "" {
				t.Fatalf("tcpAddr = %q, want empty when Listen is %q", r.tcpAddr, listen)
			}
			if r.unixPath != opts.SocketPath {
				t.Fatalf("unixPath = %q, want %q", r.unixPath, opts.SocketPath)
			}
			if got := fetch(t, unixClient(t, opts.SocketPath), "http://daemon/"); got != "unix" {
				t.Fatalf("unix body = %q, want %q", got, "unix")
			}
		})
	}
}

// TestRunListenOffNeedsSocketPath checks that Listen "off" without any Unix socket path is a ConfigError, because there
// is nothing to listen on. The default socket path is replaced by an empty one, which is what a host without any room for a
// socket path gives.
func TestRunListenOffNeedsSocketPath(t *testing.T) {
	previous := socketPathDefault
	socketPathDefault = func() string { return "" }
	t.Cleanup(func() { socketPathDefault = previous })

	opts := testOptions(t)
	opts.Listen = "off"
	opts.SocketPath = ""
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, opts, textHandler("tcp"), textHandler("unix"))
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("Run error = %v, want *ConfigError", err)
	}
	if !strings.Contains(err.Error(), "nothing to listen on") {
		t.Fatalf("Run error %q does not say nothing to listen on", err)
	}
}

// TestRunSuccessorSocketSurvivesDrain checks that a draining daemon does not remove the socket of a successor. Daemon A
// drains a slow request; once its socket file is gone, daemon B binds the same path on another TCP port; when A has
// finished, B's socket file must still exist and B must still answer over it.
func TestRunSuccessorSocketSurvivesDrain(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(shortSocketDir(t), "d.sock")
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		_, _ = io.WriteString(w, "done")
	})
	optsA := testOptions(t)
	optsA.SocketPath = sock
	optsA.DrainTimeout = 10 * time.Second
	a := startRun(t, optsA, slow, textHandler("unix-a"))

	client := tcpClient(t)
	inFlight := make(chan error, 1)
	go func() {
		resp, err := client.Get("http://" + a.tcpAddr + "/")
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		inFlight <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow request never started")
	}

	a.cancel()
	// The drain closes the listener, which removes the socket file. Only then does the successor bind the path.
	waitGone(t, sock, 5*time.Second)
	optsB := testOptions(t)
	optsB.SocketPath = sock
	startRun(t, optsB, textHandler("tcp-b"), textHandler("unix-b"))

	close(release)
	if err := a.wait(t, 15*time.Second); err != nil {
		t.Fatalf("daemon A Run error = %v, want nil after a drained shutdown", err)
	}
	select {
	case err := <-inFlight:
		if err != nil {
			t.Fatalf("in-flight request of A: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request of A did not finish")
	}

	info, err := os.Lstat(sock)
	if err != nil {
		t.Fatalf("successor socket file after A's drain: %v", err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		t.Fatalf("successor socket file type = %v, want a socket", info.Mode().Type())
	}
	if got := fetch(t, unixClient(t, sock), "http://daemon/"); got != "unix-b" {
		t.Fatalf("successor unix body = %q, want %q", got, "unix-b")
	}
}

func TestRunKeepsRegularFile(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(shortSocketDir(t), "d.sock")
	if err := os.WriteFile(sock, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	opts := testOptions(t)
	opts.SocketPath = sock
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, opts, textHandler("tcp"), textHandler("unix"))
	if err == nil {
		t.Fatal("Run took over a regular file at the socket path; want an error")
	}
	var running *AlreadyRunningError
	if errors.As(err, &running) {
		t.Fatalf("Run reported a live daemon for a regular file: %v", err)
	}
	data, readErr := os.ReadFile(sock) //nolint:gosec // G304: sock is a path inside t.TempDir.
	if readErr != nil || string(data) != "keep" {
		t.Fatalf("regular file was changed: content %q, err %v", data, readErr)
	}
}

func TestRunTCPFailureNoSocket(t *testing.T) {
	t.Parallel()

	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen(tcp): %v", err)
	}
	t.Cleanup(func() { _ = occupied.Close() })

	opts := testOptions(t)
	opts.Listen = occupied.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Run(ctx, opts, textHandler("tcp"), textHandler("unix")); err == nil {
		t.Fatal("Run bound an occupied TCP address; want an error")
	}
	if _, statErr := os.Lstat(opts.SocketPath); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("socket file left behind after TCP failure: %v", statErr)
	}
}

func TestRunDrainsInFlight(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, "done")
	})
	opts := testOptions(t)
	opts.DrainTimeout = 10 * time.Second
	r := startRun(t, opts, slow, textHandler("unix"))

	client := tcpClient(t)
	type result struct {
		body string
		err  error
	}
	results := make(chan result, 1)
	go func() {
		resp, err := client.Get("http://" + r.tcpAddr + "/")
		if err != nil {
			results <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		results <- result{body: string(body), err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow request never started")
	}
	r.cancel()
	if err := r.wait(t, 15*time.Second); err != nil {
		t.Fatalf("Run error = %v, want nil after a drained shutdown", err)
	}
	select {
	case res := <-results:
		if res.err != nil || res.body != "done" {
			t.Fatalf("in-flight request = (%q, %v), want (\"done\", nil)", res.body, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
}

func TestRunForcesAfterDrain(t *testing.T) {
	t.Parallel()

	hung := make(chan struct{}, 1)
	block := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		select {
		case hung <- struct{}{}:
		default:
		}
		<-req.Context().Done()
	})
	opts := testOptions(t)
	opts.DrainTimeout = 300 * time.Millisecond
	r := startRun(t, opts, block, textHandler("unix"))

	client := tcpClient(t)
	requestErr := make(chan error, 1)
	go func() {
		resp, err := client.Get("http://" + r.tcpAddr + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
		requestErr <- err
	}()

	select {
	case <-hung:
	case <-time.After(5 * time.Second):
		t.Fatal("hung request never started")
	}
	cancelled := time.Now()
	r.cancel()
	if err := r.wait(t, 10*time.Second); err != nil {
		t.Fatalf("Run error = %v, want nil after a forced close", err)
	}
	if elapsed := time.Since(cancelled); elapsed < opts.DrainTimeout {
		t.Fatalf("Run returned after %s, before the %s drain timeout", elapsed, opts.DrainTimeout)
	}
	select {
	case err := <-requestErr:
		if err == nil {
			t.Fatal("hung request completed; want its connection closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hung request did not return after the forced close")
	}
}

func TestRunRemovesSocketOnShutdown(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	r := startRun(t, opts, textHandler("tcp"), textHandler("unix"))
	r.cancel()
	if err := r.wait(t, 15*time.Second); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if _, err := os.Lstat(opts.SocketPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("socket file after shutdown: err = %v, want it removed", err)
	}
}

func TestRunIdleExit(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	opts.AutoStarted = true
	opts.IdleExit = 300 * time.Millisecond
	start := time.Now()
	r := startRun(t, opts, textHandler("tcp"), textHandler("unix"))
	if err := r.wait(t, 10*time.Second); err != nil {
		t.Fatalf("Run error = %v, want nil after idle exit", err)
	}
	if elapsed := time.Since(start); elapsed < opts.IdleExit {
		t.Fatalf("idle exit after %s, before IdleExit %s", elapsed, opts.IdleExit)
	}
}

func TestRunNoIdleExit(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	opts.IdleExit = 100 * time.Millisecond
	r := startRun(t, opts, textHandler("tcp"), textHandler("unix"))
	select {
	case <-r.done:
		t.Fatal("daemon that was not auto-started exited when idle")
	case <-time.After(500 * time.Millisecond):
	}
	r.cancel()
	if err := r.wait(t, 15*time.Second); err != nil {
		t.Fatalf("Run error = %v", err)
	}
}

func TestRunActivityPostponesIdleExit(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	opts.AutoStarted = true
	opts.IdleExit = 300 * time.Millisecond
	r := startRun(t, opts, textHandler("tcp"), textHandler("unix"))

	client := unixClient(t, opts.SocketPath)
	for range 10 {
		fetch(t, client, "http://daemon/")
		select {
		case <-r.done:
			t.Fatal("idle exit while requests kept arriving")
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The last keep-alive connection stays open, and an open connection counts as activity.
	time.Sleep(3 * opts.IdleExit)
	select {
	case <-r.done:
		t.Fatal("idle exit with an open connection")
	default:
	}
	client.CloseIdleConnections()
	if err := r.wait(t, 10*time.Second); err != nil {
		t.Fatalf("Run error = %v, want nil after idle exit", err)
	}
}

func TestRunSpillAtStart(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	root := opts.SpillRoot
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("Mkdir(root): %v", err)
	}
	old := filepath.Join(root, "batch-old")
	makeOldDir(t, old, 48*time.Hour)
	keep := filepath.Join(root, "keep-old")
	makeOldDir(t, keep, 48*time.Hour)
	fresh := filepath.Join(root, "batch-fresh")
	if err := os.Mkdir(fresh, 0o700); err != nil {
		t.Fatalf("Mkdir(fresh): %v", err)
	}
	opts.SpillInterval = time.Hour

	startRun(t, opts, textHandler("tcp"), textHandler("unix"))
	waitGone(t, old, 5*time.Second)
	for _, path := range []string{keep, fresh} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s was removed: %v", path, err)
		}
	}
}

// TestRunSpillCapAtStart checks that the first spill sweep removes the oldest batch directories above
// service.SpillMaxBytes. The old directory holds a sparse file just over the cap, so it uses no disk space.
func TestRunSpillCapAtStart(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	root := opts.SpillRoot
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("Mkdir(root): %v", err)
	}
	over := filepath.Join(root, "batch-over")
	makeOldDir(t, over, time.Hour)
	sparse, err := os.Create(filepath.Join(over, "page.md")) //nolint:gosec // G304: the path is a file inside a directory that this test created.
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := sparse.Truncate(service.SpillMaxBytes + 1); err != nil {
		_ = sparse.Close()
		t.Fatalf("Truncate sparse file: %v", err)
	}
	if err := sparse.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(over, past, past); err != nil {
		t.Fatalf("Chtimes(over): %v", err)
	}
	opts.SpillInterval = time.Hour

	startRun(t, opts, textHandler("tcp"), textHandler("unix"))
	waitGone(t, over, 5*time.Second)
}

func TestRunSpillOnInterval(t *testing.T) {
	t.Parallel()

	opts := testOptions(t)
	root := opts.SpillRoot
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("Mkdir(root): %v", err)
	}
	logs := &syncBuffer{}
	opts.Logger = slog.New(slog.NewTextHandler(logs, nil))
	opts.SpillInterval = 50 * time.Millisecond
	startRun(t, opts, textHandler("tcp"), textHandler("unix"))

	// The first sweep runs at start. Wait for its log line, so the directory created next can only be removed by a later
	// sweep on the interval.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "spill cleanup") {
		if time.Now().After(deadline) {
			t.Fatal("first spill sweep never logged")
		}
		time.Sleep(5 * time.Millisecond)
	}
	late := filepath.Join(root, "batch-late")
	makeOldDir(t, late, 48*time.Hour)
	waitGone(t, late, 5*time.Second)
}

func TestDefaultSocketPath(t *testing.T) {
	// The directories are short, because a default socket path that does not fit the system limit moves elsewhere.
	runtimeDir := shortSocketDir(t)
	if want := len(runtimeDir) + len("/webtile/scrape/daemon.sock"); runtime.GOOS != "windows" && want > MaxSocketPath(runtime.GOOS) {
		t.Skipf("the temporary directory is too long for a default socket path on this system (%d bytes, limit %d); the table tests cover the fallback", want, MaxSocketPath(runtime.GOOS))
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	if runtime.GOOS == "windows" {
		if got := DefaultSocketPath(); got != "" {
			t.Fatalf("DefaultSocketPath() = %q on Windows, want empty", got)
		}
		return
	}
	if got, want := DefaultSocketPath(), filepath.Join(runtimeDir, "webtile", "scrape", "daemon.sock"); got != want {
		t.Fatalf("DefaultSocketPath() with XDG_RUNTIME_DIR = %q, want %q", got, want)
	}

	t.Setenv("XDG_RUNTIME_DIR", "")
	cacheHome := shortSocketDir(t)
	if want := len(cacheHome) + len("/webtile/scrape/run/daemon.sock"); want > MaxSocketPath(runtime.GOOS) {
		t.Skipf("the temporary directory is too long for a cache socket path on this system (%d bytes, limit %d)", want, MaxSocketPath(runtime.GOOS))
	}
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir(): %v", err)
	}
	// Linux prefers a private /run/user/<uid> to the cache directory, when the host has one.
	want := []string{filepath.Join(cache, "webtile", "scrape", "run", "daemon.sock")}
	if runtime.GOOS == "linux" {
		want = append(want, filepath.Join("/run/user", strconv.Itoa(os.Getuid()), "webtile", "scrape", "daemon.sock"))
	}
	if got := DefaultSocketPath(); !slices.Contains(want, got) {
		t.Fatalf("DefaultSocketPath() without XDG_RUNTIME_DIR = %q, want one of %q", got, want)
	}
}
