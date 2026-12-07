package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/service"
)

// mapEnv returns a getenv function that reads values. A missing key reads as empty.
func mapEnv(values map[string]string) func(string) string {
	return func(key string) string {
		return values[key]
	}
}

// isolateRuntime points the runtime and cache directories at fresh temporary directories, so the serve tests never touch
// the real socket, lock or spill directories.
func isolateRuntime(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
}

// okHandler answers every request with status 200 and body.
func okHandler(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	})
}

// withServeFactory replaces the handler factory with one that returns tcp and unix, and restores the default at cleanup.
func withServeFactory(t *testing.T, tcp, unix http.Handler) {
	t.Helper()
	prev := serveHandlersFactory
	t.Cleanup(func() { serveHandlersFactory = prev })
	serveHandlersFactory = func(_ service.Service, _ string, _ ServeHandlerConfig) (http.Handler, http.Handler, error) {
		return tcp, unix, nil
	}
}

// captureServeConfig replaces the handler factory with one that records its ServeHandlerConfig and then fails, so
// executeServe returns before any listener is built. The returned config is valid after executeServe returns.
func captureServeConfig(t *testing.T) *ServeHandlerConfig {
	t.Helper()
	captured := &ServeHandlerConfig{}
	prev := serveHandlersFactory
	t.Cleanup(func() { serveHandlersFactory = prev })
	serveHandlersFactory = func(_ service.Service, _ string, cfg ServeHandlerConfig) (http.Handler, http.Handler, error) {
		*captured = cfg
		return nil, nil, errors.New("stop before listening")
	}
	return captured
}

// serveRun is an executeServe call running in its own goroutine. code is set before done is closed, and stderr is read
// only after done is closed.
type serveRun struct {
	done   chan struct{}
	code   int
	stderr *bytes.Buffer
	cancel context.CancelFunc
}

// startServe runs executeServe with args and getenv in a goroutine. Cleanup cancels it and waits for it to return.
func startServe(t *testing.T, args []string, getenv func(string) string) *serveRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRun{done: make(chan struct{}), stderr: &bytes.Buffer{}, cancel: cancel}
	go func() {
		r.code = executeServe(ctx, args, getenv, r.stderr)
		close(r.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(30 * time.Second):
			t.Error("serve did not return after cancel")
		}
	})
	return r
}

// waitForExit waits until executeServe returns and returns its exit code, or fails the test after timeout.
func (r *serveRun) waitForExit(t *testing.T, timeout time.Duration) int {
	t.Helper()
	select {
	case <-r.done:
		return r.code
	case <-time.After(timeout):
		t.Fatalf("serve did not return within %s", timeout)
		return 0
	}
}

// waitForSocket polls until a client connects to the Unix socket at path. It fails the test when serve returns first,
// because the daemon then did not start.
func waitForSocket(t *testing.T, path string, r *serveRun) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-r.done:
			t.Fatalf("serve returned early with exit code %d; stderr: %s", r.code, r.stderr.String())
		default:
		}
		conn, err := net.Dial("unix", path)
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s never accepted connections: %v", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// getUnix GETs the root of the daemon behind the Unix socket at path and returns the body.
func getUnix(t *testing.T, path string) string {
	t.Helper()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	resp, err := client.Get("http://daemon/")
	if err != nil {
		t.Fatalf("GET over unix socket: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read unix body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unix GET status = %d, want 200", resp.StatusCode)
	}
	return string(body)
}

func TestServeUnix(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))
	sock := wiringSocketPath(t)

	r := startServe(t, []string{"--listen", "127.0.0.1:0", "--socket", sock}, mapEnv(nil))
	waitForSocket(t, sock, r)
	if got := getUnix(t, sock); got != "unix" {
		t.Fatalf("unix body = %q, want %q", got, "unix")
	}
	r.cancel()
	if code := r.waitForExit(t, 15*time.Second); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, r.stderr.String())
	}
}

func TestServeNonLoopbackNeedsToken(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))
	sock := filepath.Join(t.TempDir(), "s.sock")

	var stderr bytes.Buffer
	code := executeServe(context.Background(), []string{"--listen", "0.0.0.0:0", "--socket", sock}, mapEnv(nil), &stderr)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--auth-token") {
		t.Fatalf("stderr %q does not tell to set --auth-token", stderr.String())
	}
	if _, err := os.Lstat(sock); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("socket was created for a refused configuration: %v", err)
	}
}

func TestServeEnvListenInvalid(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))
	sock := filepath.Join(t.TempDir(), "s.sock")

	var stderr bytes.Buffer
	code := executeServe(context.Background(), []string{"--socket", sock}, mapEnv(map[string]string{envListen: "garbage"}), &stderr)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d for an unparseable WEBTILE_SCRAPE_LISTEN; stderr: %s", code, exitUsage, stderr.String())
	}
}

func TestServeFlagIgnoresInvalidEnv(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))
	sock := wiringSocketPath(t)

	env := mapEnv(map[string]string{envListen: "garbage"})
	r := startServe(t, []string{"--listen", "127.0.0.1:0", "--socket", sock}, env)
	waitForSocket(t, sock, r)
	r.cancel()
	if code := r.waitForExit(t, 15*time.Second); code != exitOK {
		t.Fatalf("exit code = %d, want %d when --listen overrides a bad WEBTILE_SCRAPE_LISTEN; stderr: %s", code, exitOK, r.stderr.String())
	}
}

func TestServeEnvSocket(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))
	sock := wiringSocketPath(t)

	env := mapEnv(map[string]string{envSocket: sock})
	r := startServe(t, []string{"--listen", "127.0.0.1:0"}, env)
	waitForSocket(t, sock, r)
	r.cancel()
	if code := r.waitForExit(t, 15*time.Second); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, r.stderr.String())
	}
}

func TestServeFlagSocketOverEnv(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))
	flagSock := wiringSocketPath(t)
	envSock := filepath.Join(filepath.Dir(flagSock), "e.sock")

	env := mapEnv(map[string]string{envSocket: envSock})
	r := startServe(t, []string{"--listen", "127.0.0.1:0", "--socket", flagSock}, env)
	waitForSocket(t, flagSock, r)
	if _, err := os.Lstat(envSock); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WEBTILE_SCRAPE_SOCKET was used although --socket was set: %v", err)
	}
	r.cancel()
	if code := r.waitForExit(t, 15*time.Second); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, r.stderr.String())
	}
}

// TestServeListenOffServesSocketOnly checks that --listen off starts the daemon with the Unix socket only.
func TestServeListenOffServesSocketOnly(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))
	sock := wiringSocketPath(t)

	r := startServe(t, []string{"--listen", "off", "--socket", sock}, mapEnv(nil))
	waitForSocket(t, sock, r)
	if got := getUnix(t, sock); got != "unix" {
		t.Fatalf("unix body = %q, want %q", got, "unix")
	}
	r.cancel()
	if code := r.waitForExit(t, 15*time.Second); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, r.stderr.String())
	}
}

func TestServeAuthTokenAndHosts(t *testing.T) {
	isolateRuntime(t)

	tests := []struct {
		name      string
		args      []string
		env       map[string]string
		wantToken string
	}{
		{name: "none", wantToken: ""},
		{name: "env", env: map[string]string{envAuthToken: "env-token"}, wantToken: "env-token"},
		{name: "flag wins", args: []string{"--auth-token", "flag-token"}, env: map[string]string{envAuthToken: "env-token"}, wantToken: "flag-token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captured := captureServeConfig(t)
			args := append([]string{"--listen", "127.0.0.1:0", "--allowed-host", "a.example", "--allowed-host", "b.example"}, tt.args...)
			var stderr bytes.Buffer
			code := executeServe(context.Background(), args, mapEnv(tt.env), &stderr)
			if code != exitFailure || !strings.Contains(stderr.String(), "stop before listening") {
				t.Fatalf("exit code = %d, stderr %q; want the factory failure", code, stderr.String())
			}
			if captured.AuthToken != tt.wantToken {
				t.Fatalf("AuthToken = %q, want %q", captured.AuthToken, tt.wantToken)
			}
			if want := []string{"a.example", "b.example"}; !reflect.DeepEqual(captured.AllowedHosts, want) {
				t.Fatalf("AllowedHosts = %v, want %v", captured.AllowedHosts, want)
			}
		})
	}
}

func TestServeRejectsPositionalArgs(t *testing.T) {
	isolateRuntime(t)

	var stderr bytes.Buffer
	code := executeServe(context.Background(), []string{"extra"}, mapEnv(nil), &stderr)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(stderr.String(), "serve takes no positional arguments") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestServeHelpHidesAutoStarted(t *testing.T) {
	var stderr bytes.Buffer
	code := executeServe(context.Background(), []string{"-h"}, mapEnv(nil), &stderr)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d", code, exitOK)
	}
	if !strings.Contains(stderr.String(), "--listen") {
		t.Fatalf("usage %q does not list --listen", stderr.String())
	}
	if strings.Contains(stderr.String(), "auto-started") {
		t.Fatalf("usage %q lists the hidden --auto-started flag", stderr.String())
	}
}

func TestResolveServeSettings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		env  map[string]string
		want serveSettings
	}{
		{
			name: "defaults",
			want: serveSettings{listen: serveDefaultListen},
		},
		{
			name: "env over defaults",
			env:  map[string]string{envListen: "127.0.0.1:5555", envSocket: "/run/s.sock", envAuthToken: "tok"},
			want: serveSettings{listen: "127.0.0.1:5555", socket: "/run/s.sock", authToken: "tok"},
		},
		{
			name: "flags over env",
			args: []string{"--listen", "127.0.0.1:6666", "--socket", "/run/f.sock", "--auth-token", "flag"},
			env:  map[string]string{envListen: "127.0.0.1:5555", envSocket: "/run/s.sock", envAuthToken: "tok"},
			want: serveSettings{listen: "127.0.0.1:6666", socket: "/run/f.sock", authToken: "flag"},
		},
		{
			name: "invalid env ignored when its flag is set",
			args: []string{"--listen", "127.0.0.1:6666"},
			env:  map[string]string{envListen: "garbage"},
			want: serveSettings{listen: "127.0.0.1:6666"},
		},
		{
			name: "empty env counts as unset",
			env:  map[string]string{envListen: "", envSocket: ""},
			want: serveSettings{listen: serveDefaultListen},
		},
		{
			name: "explicit empty flag overrides env",
			args: []string{"--socket", ""},
			env:  map[string]string{envSocket: "/run/s.sock"},
			want: serveSettings{listen: serveDefaultListen},
		},
		{
			name: "allowed hosts repeat",
			args: []string{"--allowed-host", "a.example", "--allowed-host", "b.example"},
			want: serveSettings{listen: serveDefaultListen, allowedHosts: []string{"a.example", "b.example"}},
		},
		{
			name: "auto-started is accepted",
			args: []string{"--auto-started"},
			want: serveSettings{listen: serveDefaultListen, autoStarted: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			s := bindServeFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%q) error = %v", tt.args, err)
			}
			got := s.resolve(fs, mapEnv(tt.env))
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("resolve() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestServeBadWGConfigExits2WithoutSecrets(t *testing.T) {
	isolateRuntime(t)
	withServeFactory(t, okHandler("tcp"), okHandler("unix"))

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)

	cases := []struct {
		name    string
		skipWin bool
		wgPath  string
	}{
		{name: "missing wg config", wgPath: filepath.Join(t.TempDir(), "missing.conf")},
		{name: "loose 0644 permissions", skipWin: true, wgPath: writeCLITestWGConfig(t, 0o644, clientKeys, peerKeys, pskKeys, "127.0.0.1:51820")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipWin && runtime.GOOS == "windows" {
				t.Skip("POSIX file permissions are not enforced on windows")
			}
			sock := filepath.Join(t.TempDir(), "s.sock")
			var stderr bytes.Buffer
			code := executeServe(context.Background(), []string{"--listen", "127.0.0.1:0", "--socket", sock, "--egress", "wireguard", "--wg-config", tc.wgPath}, mapEnv(nil), &stderr)
			if code != exitUsage {
				t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
			}
			if _, err := os.Lstat(sock); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("socket created on config failure: %v", err)
			}
			assertNoWGSecrets(t, stderr.String(), clientKeys, peerKeys, pskKeys)
		})
	}
}

func TestServeReadinessReportsWireGuardEgressMode(t *testing.T) {
	isolateRuntime(t)
	sock := wiringSocketPath(t)

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)
	wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, "127.0.0.1:51820")

	r := startServe(t, []string{"--listen", "127.0.0.1:0", "--socket", sock, "--egress", "wireguard", "--wg-config", wgPath}, mapEnv(nil))
	waitForSocket(t, sock, r)

	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get("http://daemon/health/readiness")
	if err != nil {
		t.Fatalf("GET /health/readiness: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read readiness body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readiness status = %d, want 200; body: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"egressMode":"wireguard"`) || !strings.Contains(string(body), `"status":"ready"`) {
		t.Fatalf("readiness body = %s, want status=ready and egressMode=wireguard", body)
	}
	r.cancel()
	if code := r.waitForExit(t, 15*time.Second); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, r.stderr.String())
	}
}
