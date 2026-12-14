package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// maxUnixPathBytes is the longest socket path that the kernel accepts, less the terminating byte.
const maxUnixPathBytes = 100

// privateTempDir returns a fresh temporary directory with mode 0700, which the daemon requires of the directories that hold
// its socket and lock. t.TempDir creates its subdirectories with the umask applied (0777 &^ umask), so the mode is set
// explicitly here whatever the umask of the process.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the owner execute bit; 0700 is the private mode.
		t.Fatalf("restrict temporary directory %s: %v", dir, err)
	}
	return dir
}

// shortSocketPath returns a socket path that the kernel accepts. The path under a private temporary directory is used when
// it is short enough; otherwise a short directory under GOTMPDIR is created. The directory is removed only if it is empty
// when the test ends, because the daemon removes its socket file on shutdown.
func shortSocketPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(privateTempDir(t), "d.sock")
	if len(path) <= maxUnixPathBytes {
		return path
	}
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "s")
	if err != nil {
		t.Fatalf("create short socket directory: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) }) //nolint:gosec // G703: dir is the directory that MkdirTemp just created for this test.
	return filepath.Join(dir, "d.sock")
}

// isolateCache points the user cache and runtime directories at fresh temporary directories, so the code under test never
// resolves the real ones. The test must not run in parallel.
func isolateCache(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", privateTempDir(t))
	t.Setenv("XDG_RUNTIME_DIR", privateTempDir(t))
}

// livenessHandler answers every request with a 200 liveness document that reports version.
func livenessHandler(version string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"ok","version":%q}`, version)
	})
}

// startFakeDaemon runs Run on a loopback TCP ephemeral port and on socketPath, answering with a liveness document that
// reports version. The daemon stops when parent ends or when the test ends. It returns the bound TCP address once both
// listeners are up. It is safe to call from a goroutine that the test waits for, because it reports failure through its error.
func startFakeDaemon(parent context.Context, t *testing.T, socketPath, version string) (string, error) {
	t.Helper()
	runCtx, cancel := context.WithCancel(parent)
	listening := make(chan string, 1)
	runDone := make(chan struct{})
	var runErr error
	handler := livenessHandler(version)
	opts := Options{
		Listen:      "127.0.0.1:0",
		SocketPath:  socketPath,
		SpillRoot:   filepath.Join(privateTempDir(t), "spill"),
		Logger:      quietLogger(),
		OnListening: func(tcpAddr, _ string) { listening <- tcpAddr },
	}
	go func() {
		defer close(runDone)
		runErr = Run(runCtx, opts, handler, handler)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(30 * time.Second):
			t.Error("fake daemon did not stop")
		}
	})
	select {
	case addr := <-listening:
		return addr, nil
	case <-runDone:
		return "", fmt.Errorf("fake daemon returned before listening: %w", runErr)
	case <-time.After(10 * time.Second):
		return "", errors.New("fake daemon did not listen")
	}
}

// spawnRecorder is a Spawn function that counts its calls and keeps the arguments and environment of the last one. start,
// when set, runs inside each call; its error becomes the error of the spawn.
type spawnRecorder struct {
	mu      sync.Mutex
	calls   int
	exe     string
	args    []string
	env     []string
	logPath string
	start   func(ctx context.Context) error
}

// Spawn records the call and runs start.
func (r *spawnRecorder) Spawn(ctx context.Context, exe string, args, env []string, logPath string) error {
	r.mu.Lock()
	r.calls++
	r.exe = exe
	r.args = append([]string(nil), args...)
	r.env = append([]string(nil), env...)
	r.logPath = logPath
	start := r.start
	r.mu.Unlock()
	if start == nil {
		return nil
	}
	return start(ctx)
}

// count returns how many spawns were made.
func (r *spawnRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// TestEnsureRunningNeverSpawnsOverLiveDaemon checks that a daemon that answers is returned with its version, and that
// nothing is spawned.
func TestEnsureRunningNeverSpawnsOverLiveDaemon(t *testing.T) {
	isolateCache(t)
	sock := shortSocketPath(t)
	if _, err := startFakeDaemon(t.Context(), t, sock, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	var rec spawnRecorder
	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath: sock,
		ListenAddr: "127.0.0.1:0",
		Version:    "1.0.0",
		Spawn:      rec.Spawn,
		Logger:     quietLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if rec.count() != 0 {
		t.Errorf("spawns = %d, want 0 when a daemon already answers", rec.count())
	}
	if ep.SocketPath != sock || ep.BaseURL != "" || ep.Version != "1.0.0" {
		t.Errorf("endpoint = %+v, want the socket %s and version 1.0.0", ep, sock)
	}
	if ep.Started {
		t.Errorf("endpoint Started = true, want false for a daemon that was already running")
	}
}

// TestEnsureRunningProbesTCPWhenNoSocket checks that a daemon that answers on TCP is found when no socket is configured.
func TestEnsureRunningProbesTCPWhenNoSocket(t *testing.T) {
	isolateCache(t)
	addr, err := startFakeDaemon(t.Context(), t, shortSocketPath(t), "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	var rec spawnRecorder
	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		ListenAddr: addr,
		Version:    "1.0.0",
		Spawn:      rec.Spawn,
		Logger:     quietLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if rec.count() != 0 {
		t.Errorf("spawns = %d, want 0 when the TCP listener answers", rec.count())
	}
	if ep.BaseURL != "http://"+addr || ep.SocketPath != "" {
		t.Errorf("endpoint = %+v, want BaseURL http://%s", ep, addr)
	}
}

// TestEnsureRunningVersionMismatchOnlyWarns checks that a live daemon with another version is kept and reported at warn
// level.
func TestEnsureRunningVersionMismatchOnlyWarns(t *testing.T) {
	isolateCache(t)
	sock := shortSocketPath(t)
	if _, err := startFakeDaemon(t.Context(), t, sock, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	var rec spawnRecorder
	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath: sock,
		ListenAddr: "127.0.0.1:0",
		Version:    "2.0.0",
		Spawn:      rec.Spawn,
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if rec.count() != 0 {
		t.Errorf("spawns = %d, want 0: a daemon with another version is never restarted", rec.count())
	}
	if ep.Version != "1.0.0" {
		t.Errorf("endpoint version = %q, want the daemon's 1.0.0", ep.Version)
	}
	if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "started explicitly") {
		t.Errorf("log = %q, want a warn record about the version difference", got)
	}
}

// TestEnsureRunningSpawnsExactArguments checks the spawned command line, the environment, the executable, the log file and
// the endpoint.
func TestEnsureRunningSpawnsExactArguments(t *testing.T) {
	isolateCache(t)
	sock := shortSocketPath(t)
	dir := privateTempDir(t)
	var rec spawnRecorder
	rec.start = func(ctx context.Context) error {
		_, err := startFakeDaemon(ctx, t, sock, "1.0.0")
		return err
	}
	logPath := filepath.Join(dir, "daemon.log")
	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		ExtraArgs:   []string{"--log-level", "debug"},
		Env:         []string{"WEBTILE_SCRAPE_AUTH_TOKEN=s3cret-token"},
		Exe:         "/opt/webtile/scrape/bin/webtile-scrape",
		LockPath:    filepath.Join(dir, "daemon.lock"),
		LogPath:     logPath,
		Version:     "1.0.0",
		WaitTimeout: 5 * time.Second,
		Spawn:       rec.Spawn,
		Logger:      quietLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("spawns = %d, want 1", rec.count())
	}
	if rec.exe != "/opt/webtile/scrape/bin/webtile-scrape" {
		t.Errorf("exe = %q, want the configured binary", rec.exe)
	}
	want := []string{"serve", "--auto-started", "--socket", sock, "--listen", "off", "--log-level", "debug"}
	if !reflect.DeepEqual(rec.args, want) {
		t.Errorf("args = %q\nwant %q", rec.args, want)
	}
	if wantEnv := []string{"WEBTILE_SCRAPE_AUTH_TOKEN=s3cret-token"}; !reflect.DeepEqual(rec.env, wantEnv) {
		t.Errorf("env = %q, want %q", rec.env, wantEnv)
	}
	if rec.logPath != logPath {
		t.Errorf("log path = %q, want %q", rec.logPath, logPath)
	}
	if ep.SocketPath != sock || ep.Version != "1.0.0" {
		t.Errorf("endpoint = %+v", ep)
	}
	if !ep.Started {
		t.Errorf("endpoint Started = false, want true for the daemon that this call spawned")
	}
}

// TestDaemonCommandEnvironment checks that the environment entries reach the command as added to this process's
// environment, that without entries the command keeps the inherited environment (a nil Env), and that Dir is preserved.
func TestDaemonCommandEnvironment(t *testing.T) {
	t.Parallel()

	withEnv := daemonCommand("/opt/webtile/scrape/bin/webtile-scrape", []string{"serve"}, []string{"WEBTILE_SCRAPE_AUTH_TOKEN=s3cret-token"}, "/var/cache/webtile-scrape")
	if len(withEnv.Env) == 0 || withEnv.Env[len(withEnv.Env)-1] != "WEBTILE_SCRAPE_AUTH_TOKEN=s3cret-token" {
		t.Fatalf("Env = %q, want the entry after the inherited environment", withEnv.Env)
	}
	if !reflect.DeepEqual(withEnv.Args, []string{"/opt/webtile/scrape/bin/webtile-scrape", "serve"}) {
		t.Errorf("Args = %q, want the executable and the arguments only", withEnv.Args)
	}
	for _, arg := range withEnv.Args {
		if strings.Contains(arg, "s3cret-token") {
			t.Errorf("argument %q carries the environment entry", arg)
		}
	}
	if withEnv.Dir != "/var/cache/webtile-scrape" {
		t.Errorf("Dir = %q, want /var/cache/webtile-scrape", withEnv.Dir)
	}

	without := daemonCommand("/opt/webtile/scrape/bin/webtile-scrape", []string{"serve"}, nil, "")
	if without.Env != nil {
		t.Errorf("Env = %q without entries, want nil (the inherited environment)", without.Env)
	}
	if without.Dir != "" {
		t.Errorf("Dir = %q when unset, want empty", without.Dir)
	}
}

// TestResolveDaemonWorkDir checks that the daemon working directory prefers <user cache>/webtile-scrape (creating it with mode
// 0700 when missing), falls back to the user's home directory when the cache directory is unavailable or unusable, and
// returns "" when neither resolves to an existing directory.
func TestResolveDaemonWorkDir(t *testing.T) {
	t.Parallel()

	t.Run("creates webtile/scrape under cache dir", func(t *testing.T) {
		t.Parallel()
		cache := privateTempDir(t)
		home := privateTempDir(t)
		want := filepath.Join(cache, "webtile", "scrape")

		got := resolveDaemonWorkDir(
			func() (string, error) { return cache, nil },
			func() (string, error) { return home, nil },
		)
		if got != want {
			t.Fatalf("resolveDaemonWorkDir() = %q, want %q", got, want)
		}
		info, err := os.Stat(want)
		if err != nil {
			t.Fatalf("stat %s: %v", want, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", want)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
			t.Errorf("mode(%s) = %04o, want 0700", want, info.Mode().Perm())
		}
	})

	t.Run("reuses existing cache dir", func(t *testing.T) {
		t.Parallel()
		cache := privateTempDir(t)
		home := privateTempDir(t)
		existing := filepath.Join(cache, "webtile", "scrape")
		if err := os.MkdirAll(existing, 0o755); err != nil { //nolint:gosec // G301: deliberately test that a pre-existing 0755 directory is accepted.
			t.Fatalf("mkdir %s: %v", existing, err)
		}

		got := resolveDaemonWorkDir(
			func() (string, error) { return cache, nil },
			func() (string, error) { return home, nil },
		)
		if got != existing {
			t.Fatalf("resolveDaemonWorkDir() = %q, want %q", got, existing)
		}
	})

	t.Run("falls back to home when cache dir fails", func(t *testing.T) {
		t.Parallel()
		home := privateTempDir(t)

		got := resolveDaemonWorkDir(
			func() (string, error) { return "", errors.New("no cache dir") },
			func() (string, error) { return home, nil },
		)
		if got != home {
			t.Fatalf("resolveDaemonWorkDir() = %q, want %q", got, home)
		}
	})

	t.Run("falls back to home when cache dir is empty or relative", func(t *testing.T) {
		t.Parallel()
		home := privateTempDir(t)
		for _, cache := range []string{"", "relative/cache"} {
			got := resolveDaemonWorkDir(
				func() (string, error) { return cache, nil },
				func() (string, error) { return home, nil },
			)
			if got != home {
				t.Fatalf("cache=%q: resolveDaemonWorkDir() = %q, want %q", cache, got, home)
			}
		}
	})

	t.Run("falls back to home when cache dir cannot be created", func(t *testing.T) {
		t.Parallel()
		cache := privateTempDir(t)
		home := privateTempDir(t)
		blocker := filepath.Join(cache, "webtile")
		if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
			t.Fatalf("create blocker file: %v", err)
		}

		got := resolveDaemonWorkDir(
			func() (string, error) { return cache, nil },
			func() (string, error) { return home, nil },
		)
		if got != home {
			t.Fatalf("resolveDaemonWorkDir() = %q, want %q", got, home)
		}
	})

	t.Run("returns empty when cache and home are unknown", func(t *testing.T) {
		t.Parallel()
		got := resolveDaemonWorkDir(
			func() (string, error) { return "", errors.New("no cache") },
			func() (string, error) { return "", errors.New("no home") },
		)
		if got != "" {
			t.Fatalf("resolveDaemonWorkDir() = %q, want empty", got)
		}
	})

	t.Run("returns empty when home fallback is missing or not a directory", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(privateTempDir(t), "missing")
		got := resolveDaemonWorkDir(
			func() (string, error) { return "", errors.New("no cache") },
			func() (string, error) { return missing, nil },
		)
		if got != "" {
			t.Fatalf("missing home: resolveDaemonWorkDir() = %q, want empty", got)
		}

		notDir := filepath.Join(privateTempDir(t), "file")
		if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
			t.Fatalf("create file: %v", err)
		}
		got = resolveDaemonWorkDir(
			func() (string, error) { return "", errors.New("no cache") },
			func() (string, error) { return notDir, nil },
		)
		if got != "" {
			t.Fatalf("non-dir home: resolveDaemonWorkDir() = %q, want empty", got)
		}
	})
}

// TestDaemonWorkDirUsesEnv checks that daemonWorkDir uses the process's user cache directory and creates webtile-scrape under it.
func TestDaemonWorkDirUsesEnv(t *testing.T) {
	home := privateTempDir(t)
	cache := privateTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LocalAppData", cache)
	t.Setenv("USERPROFILE", home)

	wantBase, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("os.UserCacheDir: %v", err)
	}
	want := filepath.Join(wantBase, "webtile", "scrape")
	if got := daemonWorkDir(); got != want {
		t.Fatalf("daemonWorkDir() = %q, want %q", got, want)
	}
	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("stat %s: %v", want, err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", want)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Errorf("mode(%s) = %04o, want 0700", want, info.Mode().Perm())
	}
}

// TestSpawnArgs checks the command line of the spawned daemon: a socket path selects the socket only (--listen off), and
// no socket selects the listen address. ExtraArgs follow in both cases.
func TestSpawnArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts EnsureOptions
		want []string
	}{
		{
			name: "socket only",
			opts: EnsureOptions{SocketPath: "/run/u/webtile/scrape/daemon.sock", ListenAddr: "127.0.0.1:4242"},
			want: []string{"serve", "--auto-started", "--socket", "/run/u/webtile/scrape/daemon.sock", "--listen", "off"},
		},
		{
			name: "socket only with extra arguments",
			opts: EnsureOptions{SocketPath: "/run/s.sock", ListenAddr: "127.0.0.1:4242", ExtraArgs: []string{"--max-http=1"}},
			want: []string{"serve", "--auto-started", "--socket", "/run/s.sock", "--listen", "off", "--max-http=1"},
		},
		{
			name: "tcp when no socket",
			opts: EnsureOptions{ListenAddr: "127.0.0.1:4343", ExtraArgs: []string{"--allow-private=true"}},
			want: []string{"serve", "--auto-started", "--listen", "127.0.0.1:4343", "--allow-private=true"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.opts.spawnArgs(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("spawnArgs() = %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestEnsureRunningProbesAgainAfterTakingTheLock checks that a caller whose first probe found no daemon, and that takes the
// lock after the daemon came up, finds the daemon alive and spawns nothing. The fake daemon answers the first liveness
// request with 503, as if it had not come up yet, and answers 200 to every later one.
func TestEnsureRunningProbesAgainAfterTakingTheLock(t *testing.T) {
	isolateCache(t)
	dir := privateTempDir(t)
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if probes.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"ok","version":"1.0.0"}`)
	}))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")

	var rec spawnRecorder
	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		ListenAddr: addr,
		LockPath:   filepath.Join(dir, "daemon.lock"),
		LogPath:    filepath.Join(dir, "daemon.log"),
		Version:    "1.0.0",
		Spawn:      rec.Spawn,
		Logger:     quietLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if rec.count() != 0 {
		t.Errorf("spawns = %d, want 0: the daemon answered the probe taken after the lock", rec.count())
	}
	if ep.BaseURL != "http://"+addr || ep.Started {
		t.Errorf("endpoint = %+v, want the running daemon at %s, not started", ep, addr)
	}
	if got := probes.Load(); got != 2 {
		t.Errorf("liveness probes = %d, want 2: the first before the lock and one after it", got)
	}
}

// TestEnsureRunningWaitsForLockHolder checks that a caller that finds the lock held waits for the daemon that the other
// process starts, and does not spawn its own.
func TestEnsureRunningWaitsForLockHolder(t *testing.T) {
	isolateCache(t)
	sock := shortSocketPath(t)
	dir := privateTempDir(t)
	lockPath := filepath.Join(dir, "daemon.lock")
	release, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("hold the lock: %v", err)
	}
	started := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, err := startFakeDaemon(t.Context(), t, sock, "1.0.0")
		started <- err
	}()

	var rec spawnRecorder
	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		LockPath:    lockPath,
		LogPath:     filepath.Join(dir, "daemon.log"),
		Version:     "1.0.0",
		WaitTimeout: 5 * time.Second,
		Spawn:       rec.Spawn,
		Logger:      quietLogger(),
	})
	if err := <-started; err != nil {
		t.Fatalf("start the other process's daemon: %v", err)
	}
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if rec.count() != 0 {
		t.Errorf("spawns = %d, want 0 while another process holds the lock", rec.count())
	}
	if ep.SocketPath != sock {
		t.Errorf("endpoint = %+v, want the socket %s", ep, sock)
	}
	if err := release(); err != nil {
		t.Fatalf("release the lock: %v", err)
	}
}

// TestEnsureRunningTimeoutNamesLogAndStandalone checks that a daemon that never answers fails after WaitTimeout with an
// error that names the log file and the standalone command, and that the lock is released.
func TestEnsureRunningTimeoutNamesLogAndStandalone(t *testing.T) {
	isolateCache(t)
	sock := shortSocketPath(t)
	dir := privateTempDir(t)
	lockPath := filepath.Join(dir, "daemon.lock")
	logPath := filepath.Join(dir, "daemon.log")
	var rec spawnRecorder
	_, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		LockPath:    lockPath,
		LogPath:     logPath,
		Exe:         "/opt/webtile/scrape/bin/webtile-scrape",
		WaitTimeout: 200 * time.Millisecond,
		Spawn:       rec.Spawn,
		Logger:      quietLogger(),
	})
	if err == nil {
		t.Fatal("EnsureRunning returned no error for a daemon that never answered")
	}
	if rec.count() != 1 {
		t.Errorf("spawns = %d, want 1", rec.count())
	}
	for _, want := range []string{logPath, `webtile-scrape mcp --standalone`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	release, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("the lock was not released after the timeout: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

// TestEnsureRunningRefusesNonLoopback checks that no auto-start is attempted for a listen address that is not loopback.
func TestEnsureRunningRefusesNonLoopback(t *testing.T) {
	isolateCache(t)
	for _, listen := range []string{"0.0.0.0:4242", ":4242", "192.168.1.5:4242", "[::]:4242"} {
		t.Run(listen, func(t *testing.T) {
			var rec spawnRecorder
			_, err := EnsureRunning(t.Context(), EnsureOptions{
				ListenAddr: listen,
				Spawn:      rec.Spawn,
				Logger:     quietLogger(),
			})
			if err == nil || !strings.Contains(err.Error(), "refusing to auto-start a daemon for a non-loopback address") {
				t.Fatalf("error = %v, want the non-loopback refusal", err)
			}
			if rec.count() != 0 {
				t.Errorf("spawns = %d, want 0", rec.count())
			}
		})
	}
}

// TestEnsureRunningReportsSpawnFailure checks that a failed spawn is returned with its cause.
func TestEnsureRunningReportsSpawnFailure(t *testing.T) {
	isolateCache(t)
	dir := privateTempDir(t)
	rec := spawnRecorder{start: func(context.Context) error { return errors.New("no such binary") }}
	_, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath: shortSocketPath(t),
		ListenAddr: "127.0.0.1:0",
		LockPath:   filepath.Join(dir, "daemon.lock"),
		LogPath:    filepath.Join(dir, "daemon.log"),
		Exe:        "/opt/webtile/scrape/bin/webtile-scrape",
		Spawn:      rec.Spawn,
		Logger:     quietLogger(),
	})
	if err == nil || !strings.Contains(err.Error(), "no such binary") {
		t.Fatalf("error = %v, want the spawn failure", err)
	}
}

// TestEnsureRunningStopsWaitingWhenCancelled checks that a cancelled context ends the wait for a daemon at once.
func TestEnsureRunningStopsWaitingWhenCancelled(t *testing.T) {
	isolateCache(t)
	dir := privateTempDir(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	begin := time.Now()
	var rec spawnRecorder
	_, err := EnsureRunning(ctx, EnsureOptions{
		SocketPath:  shortSocketPath(t),
		ListenAddr:  "127.0.0.1:0",
		LockPath:    filepath.Join(dir, "daemon.lock"),
		LogPath:     filepath.Join(dir, "daemon.log"),
		Exe:         "/opt/webtile/scrape/bin/webtile-scrape",
		WaitTimeout: time.Minute,
		Spawn:       rec.Spawn,
		Logger:      quietLogger(),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want one that matches context.Canceled", err)
	}
	if elapsed := time.Since(begin); elapsed > 10*time.Second {
		t.Errorf("the wait lasted %s after cancel", elapsed)
	}
}

// TestOpenDaemonLogAppendsAndTruncatesLargeFiles checks that the daemon log keeps earlier content and is truncated once it
// exceeds 1 MiB.
func TestOpenDaemonLogAppendsAndTruncatesLargeFiles(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "logs", "daemon.log")
	for _, line := range []string{"first\n", "second\n"} {
		f, err := openDaemonLog(path)
		if err != nil {
			t.Fatalf("openDaemonLog: %v", err)
		}
		if _, err := f.WriteString(line); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "first\nsecond\n" { //nolint:gosec // G304: path is inside this test's temporary directory.
		t.Fatalf("log = %q, %v; want both writes appended", got, err)
	}

	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), maxDaemonLogBytes+1), 0o600); err != nil {
		t.Fatalf("grow log: %v", err)
	}
	f, err := openDaemonLog(path)
	if err != nil {
		t.Fatalf("openDaemonLog: %v", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("size after reopen = %d, want the large log truncated to 0", info.Size())
	}
}

// TestEnsureRunningSpawnsOneDaemonForConcurrentCallers checks that two callers that start at once spawn exactly one
// daemon: the lock serializes them, and the second caller finds the daemon that the first one started.
func TestEnsureRunningSpawnsOneDaemonForConcurrentCallers(t *testing.T) {
	isolateCache(t)
	sock := shortSocketPath(t)
	dir := privateTempDir(t)
	var rec spawnRecorder
	rec.start = func(ctx context.Context) error {
		// The daemon starts late, so a caller that does not hold the lock sees no daemon and spawns its own.
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		_, err := startFakeDaemon(ctx, t, sock, "1.0.0")
		return err
	}
	opts := EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		LockPath:    filepath.Join(dir, "daemon.lock"),
		LogPath:     filepath.Join(dir, "daemon.log"),
		Exe:         "/opt/webtile/scrape/bin/webtile-scrape",
		Version:     "1.0.0",
		WaitTimeout: 5 * time.Second,
		Spawn:       rec.Spawn,
		Logger:      quietLogger(),
	}

	const callers = 2
	// outcome is the answer of one caller. Each goroutine sends exactly one outcome, so no goroutine shares memory with
	// the test except through the channel.
	type outcome struct {
		endpoint Endpoint
		err      error
	}
	outcomes := make(chan outcome, callers)
	for range callers {
		go func() {
			ep, err := EnsureRunning(t.Context(), opts)
			outcomes <- outcome{endpoint: ep, err: err}
		}()
	}

	for range callers {
		got := <-outcomes
		if got.err != nil {
			t.Fatalf("EnsureRunning: %v", got.err)
		}
		if got.endpoint.SocketPath != sock {
			t.Errorf("endpoint = %+v, want the socket %s", got.endpoint, sock)
		}
	}
	if got := rec.count(); got != 1 {
		t.Errorf("spawns = %d, want exactly 1 for %d concurrent callers", got, callers)
	}
}
