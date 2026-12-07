//go:build unix

package daemon

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestEnsureRunningStartsRealDaemon starts a daemon through the real detached spawn, using this test binary as the daemon
// (see TestMain), and checks that the started daemon answers. It then stops the child by the process ID that the child
// wrote to a file, and waits for its socket to disappear.
func TestEnsureRunningStartsRealDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a daemon process; skipped in short mode")
	}
	isolateCache(t)
	dir := privateTempDir(t)
	t.Setenv(daemonHelperEnv, dir)
	sock := shortSocketPath(t)
	t.Cleanup(func() { stopRealDaemon(t, dir, sock) })

	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		LockPath:    filepath.Join(dir, "daemon.lock"),
		LogPath:     filepath.Join(dir, "daemon.log"),
		Version:     "helper",
		WaitTimeout: 10 * time.Second,
		Logger:      quietLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if ep.SocketPath != sock || ep.Version != "helper" {
		t.Fatalf("endpoint = %+v, want the socket %s and version helper", ep, sock)
	}
	if version, ok := probeEndpoint(t.Context(), ep, ""); !ok || version != "helper" {
		t.Fatalf("probe of the started daemon = %q, %v; want it alive", version, ok)
	}

	pid := readHelperPID(t, dir)
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM to the daemon process %d that it recorded: %v", pid, err)
	}
	waitGone(t, sock, 10*time.Second)
}

// TestEnsureRunningReapsExitedDaemon starts a daemon through the real detached spawn, stops it, and checks that the child is
// reaped: /proc/<pid>/stat must not show a zombie, and within 2 seconds the process must be gone. It runs on Linux only,
// because it reads the process table from /proc.
func TestEnsureRunningReapsExitedDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a daemon process; skipped in short mode")
	}
	if runtime.GOOS != "linux" {
		t.Skip("reads the process state from /proc, which only Linux provides")
	}
	isolateCache(t)
	dir := privateTempDir(t)
	t.Setenv(daemonHelperEnv, dir)
	sock := shortSocketPath(t)
	t.Cleanup(func() { stopRealDaemon(t, dir, sock) })

	if _, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		LockPath:    filepath.Join(dir, "daemon.lock"),
		LogPath:     filepath.Join(dir, "daemon.log"),
		Version:     "helper",
		WaitTimeout: 10 * time.Second,
		Logger:      quietLogger(),
	}); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	pid := readHelperPID(t, dir)
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM to the daemon process %d: %v", pid, err)
	}
	waitGone(t, sock, 10*time.Second)
	requireNotZombie(t, pid, 2*time.Second)
}

// TestEnsureRunningDaemonUsesCacheWorkDir starts a daemon through the real detached spawn while the caller's working
// directory is a fresh temporary folder, and checks that the spawned daemon runs in <user cache>/webtile-scrape (created with
// mode 0700 if missing) rather than holding the caller's folder open.
func TestEnsureRunningDaemonUsesCacheWorkDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a daemon process; skipped in short mode")
	}
	fakeHome := privateTempDir(t)
	fakeCache := privateTempDir(t)
	t.Setenv("HOME", fakeHome)
	t.Setenv("XDG_CACHE_HOME", fakeCache)
	t.Setenv("XDG_RUNTIME_DIR", privateTempDir(t))

	cacheBase, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("os.UserCacheDir: %v", err)
	}
	wantDir := filepath.Join(cacheBase, "webtile", "scrape")
	if _, err := os.Stat(wantDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %s to not exist before EnsureRunning, stat err = %v", wantDir, err)
	}

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	callerDir := filepath.Join(privateTempDir(t), "caller")
	if err := os.Mkdir(callerDir, 0o700); err != nil {
		t.Fatalf("mkdir callerDir: %v", err)
	}
	if err := os.Chdir(callerDir); err != nil {
		t.Fatalf("chdir callerDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	dir := privateTempDir(t)
	t.Setenv(daemonHelperEnv, dir)
	sock := shortSocketPath(t)
	t.Cleanup(func() { stopRealDaemon(t, dir, sock) })

	ep, err := EnsureRunning(t.Context(), EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		LockPath:    filepath.Join(dir, "daemon.lock"),
		LogPath:     filepath.Join(dir, "daemon.log"),
		Version:     "helper",
		WaitTimeout: 10 * time.Second,
		Logger:      quietLogger(),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}

	// Leave callerDir in the parent before removing it so only an accidental inheritance in the daemon could pin it.
	if err := os.Chdir(origDir); err != nil {
		t.Fatalf("restore cwd: %v", err)
	}
	if err := os.Remove(callerDir); err != nil {
		t.Fatalf("remove callerDir while daemon is running: %v", err)
	}
	if version, ok := probeEndpoint(t.Context(), ep, ""); !ok || version != "helper" {
		t.Fatalf("probe of the started daemon = %q, %v; want it alive", version, ok)
	}

	info, err := os.Stat(wantDir)
	if err != nil {
		t.Fatalf("stat %s: %v", wantDir, err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("work dir %s: isDir=%v mode=%04o, want dir with mode 0700", wantDir, info.IsDir(), info.Mode().Perm())
	}

	gotCwd := readHelperCwd(t, dir)
	wantReal, err := filepath.EvalSymlinks(wantDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", wantDir, err)
	}
	gotReal, err := filepath.EvalSymlinks(gotCwd)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", gotCwd, err)
	}
	if gotReal != wantReal {
		t.Errorf("daemon cwd = %q (resolved %q), want %q (resolved %q); must not inherit callerDir %q", gotCwd, gotReal, wantDir, wantReal, callerDir)
	}

	pid := readHelperPID(t, dir)
	if runtime.GOOS == "linux" {
		procCwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
		if err != nil {
			t.Fatalf("readlink /proc/%d/cwd: %v", pid, err)
		}
		if procCwd != wantReal {
			t.Errorf("/proc/%d/cwd = %q, want %q", pid, procCwd, wantReal)
		}
	}

	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM to the daemon process %d: %v", pid, err)
	}
	waitGone(t, sock, 10*time.Second)
}

// readHelperCwd returns the working directory that the helper daemon wrote to dir.
func readHelperCwd(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "cwd")) //nolint:gosec // G304: the cwd file is in a directory that this test created.
	if err != nil {
		t.Fatalf("read the daemon cwd file: %v", err)
	}
	return strings.TrimSpace(string(raw))
}

// requireNotZombie waits until process pid is gone, and fails the test when it is still there after limit. A child that has
// just exited is a zombie until its parent reaps it, so the state Z is tolerated while the wait lasts; only a process that
// is still a zombie at the deadline, which means it was never reaped, fails the test.
func requireNotZombie(t *testing.T, pid int, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		state, err := processState(pid)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			t.Fatalf("read the state of process %d: %v", pid, err)
		}
		if time.Now().After(deadline) {
			if state == "Z" {
				t.Fatalf("process %d is still a zombie after %s: the spawned daemon was not reaped", pid, limit)
			}
			t.Fatalf("process %d is still in state %s after %s", pid, state, limit)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// processState returns the state letter of process pid from /proc/<pid>/stat. The command name is in parentheses and may
// contain spaces, so the state is the first field after the last closing parenthesis.
func processState(pid int) (string, error) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", err
	}
	end := bytes.LastIndexByte(raw, ')')
	fields := strings.Fields(string(raw[end+1:]))
	if end < 0 || len(fields) == 0 {
		return "", errors.New("malformed /proc stat line")
	}
	return fields[0], nil
}

// readHelperPID returns the process ID that the helper daemon wrote to dir.
func readHelperPID(t *testing.T, dir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "pid")) //nolint:gosec // G304: the pid file is in a directory that this test created.
	if err != nil {
		t.Fatalf("read the daemon pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse the daemon pid %q: %v", raw, err)
	}
	return pid
}

// stopRealDaemon stops the helper daemon of sock when it still runs, by the process ID that the helper recorded in dir.
// It sends SIGTERM to that one process only and waits for the socket file to disappear.
func stopRealDaemon(t *testing.T, dir, sock string) {
	t.Helper()
	if _, err := os.Lstat(sock); errors.Is(err, fs.ErrNotExist) {
		return
	}
	pid := readHelperPID(t, dir)
	_ = syscall.Kill(pid, syscall.SIGTERM)
	waitGone(t, sock, 10*time.Second)
}
