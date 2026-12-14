//go:build linux || darwin

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClassifyVersion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		daemon, binary string
		want           VersionAction
	}{
		{"0.1.0", "0.1.0", VersionMatch},
		{"v0.1.0", "0.1.0", VersionMatch},
		{"47a8c87", "0.1.0", VersionOutdated},
		{"dev", "0.1.0", VersionOutdated},
		{"0.1.0", "0.1.1", VersionOutdated},
		{"0.2.0", "0.1.1", VersionNewerDaemon},
		{"0.1.0", "dev", VersionTolerate},
		{"0.1.0", "03d0eb59", VersionTolerate},
	}
	for _, tc := range cases {
		if got := ClassifyVersion(tc.daemon, tc.binary); got != tc.want {
			t.Errorf("ClassifyVersion(%q, %q) = %v, want %v", tc.daemon, tc.binary, got, tc.want)
		}
	}
}

func TestIsAutoStartedArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"/bin/webtile-scrape", "serve", "--auto-started", "--socket", "/run/d.sock", "--listen", "off"}, true},
		{[]string{"/bin/webtile-scrape", "serve", "--listen=127.0.0.1:4242", "--auto-started=true"}, true},
		{[]string{"/bin/webtile-scrape", "serve"}, false},
		{[]string{"/bin/webtile-scrape", "serve", "--socket", "/run/d.sock", "--listen", "off"}, false},
		{[]string{"/bin/webtile-scrape", "mcp", "--auto-started"}, false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := isAutoStartedArgs(tc.args); got != tc.want {
			t.Errorf("isAutoStartedArgs(%q) = %t, want %t", tc.args, got, tc.want)
		}
	}
}

func TestProcessArgsOfSelf(t *testing.T) {
	t.Parallel()
	got, err := processArgs(os.Getpid())
	if err != nil {
		t.Fatalf("processArgs: %v", err)
	}
	if len(got) != len(os.Args) || got[len(got)-1] != os.Args[len(os.Args)-1] {
		t.Fatalf("processArgs = %q, want %q", got, os.Args)
	}
}

// helperProc is a helper daemon started by a test. exited closes once the process has been reaped.
type helperProc struct {
	pid    int
	exited chan struct{}
}

func (h *helperProc) hasExited(wait time.Duration) bool {
	select {
	case <-h.exited:
		return true
	case <-time.After(wait):
		return false
	}
}

// startHelper starts the test binary as a helper daemon with args that reports version; old makes it a 0.1.0
// daemon without the shutdown route.
func startHelper(t *testing.T, sock, version string, old bool, args ...string) *helperProc {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := privateTempDir(t)
	cmd := exec.Command(exe, args...) //nolint:gosec // G204: the test binary.
	cmd.Env = append(os.Environ(), daemonHelperEnv+"="+dir, daemonHelperVersionEnv+"="+version)
	if old {
		cmd.Env = append(cmd.Env, daemonHelperOldEnv+"=1")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helperProc{pid: cmd.Process.Pid, exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(h.exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-h.exited
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if live, ok := probeLive(t.Context(), Endpoint{SocketPath: sock}, ""); ok && live.Version == version {
			return h
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper daemon at %s did not answer", sock)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// replaceOptions returns EnsureOptions that spawn the test binary as a helper daemon reporting newVersion.
func replaceOptions(t *testing.T, sock, newVersion string) EnsureOptions {
	t.Helper()
	dir := privateTempDir(t)
	t.Setenv(daemonHelperEnv, dir)
	t.Setenv(daemonHelperVersionEnv, newVersion)
	t.Setenv(daemonHelperOldEnv, "")
	return EnsureOptions{
		SocketPath:  sock,
		ListenAddr:  "127.0.0.1:0",
		LockPath:    filepath.Join(dir, "daemon.lock"),
		LogPath:     filepath.Join(dir, "daemon.log"),
		Version:     newVersion,
		WaitTimeout: 10 * time.Second,
		Logger:      quietLogger(),
	}
}

func TestEnsureRunningReplacesOutdatedAutoStartedDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("starts daemon processes; skipped in short mode")
	}
	for _, tc := range []struct {
		name string
		old  bool
	}{
		{"shutdown request", false},
		{"sigterm for earlier builds", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCache(t)
			sock := shortSocketPath(t)
			old := startHelper(t, sock, "0.1.0", tc.old, "serve", "--auto-started", "--socket", sock, "--listen", "off")
			opts := replaceOptions(t, sock, "0.1.1")
			t.Cleanup(func() { _, _ = StopDaemon(t.Context(), opts) })

			ep, err := EnsureRunning(t.Context(), opts)
			if err != nil {
				t.Fatalf("EnsureRunning should replace the outdated daemon: %v", err)
			}
			if !ep.Started || ep.Version != "0.1.1" {
				t.Fatalf("endpoint = %+v, want a started 0.1.1 daemon", ep)
			}
			if !old.hasExited(5 * time.Second) {
				t.Fatalf("the outdated daemon is still running")
			}
			res, err := StopDaemon(t.Context(), opts)
			if err != nil || !res.Running || res.Method != "request" || res.Version != "0.1.1" {
				t.Fatalf("StopDaemon = %+v, %v", res, err)
			}
			if st := Inspect(t.Context(), opts, "0.1.1"); st.Running {
				t.Fatalf("Inspect after stop = %+v, want not running", st)
			}
		})
	}
}

func TestEnsureRunningKeepsExplicitAndNewerDaemons(t *testing.T) {
	if testing.Short() {
		t.Skip("starts daemon processes; skipped in short mode")
	}
	for _, tc := range []struct {
		name       string
		version    string
		args       func(sock string) []string
		wantAction Action
		wantInWarn string
	}{
		{"explicitly started outdated daemon", "0.1.0", func(sock string) []string {
			return []string{"serve", "--socket", sock, "--listen", "off"}
		}, ActionKeepExplicit, "started explicitly"},
		{"newer auto-started daemon", "0.2.0", func(sock string) []string {
			return []string{"serve", "--auto-started", "--socket", sock, "--listen", "off"}
		}, ActionKeepNewer, "newer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCache(t)
			sock := shortSocketPath(t)
			running := startHelper(t, sock, tc.version, false, tc.args(sock)...)
			opts := replaceOptions(t, sock, "0.1.1")
			ep, err := EnsureRunning(t.Context(), opts)
			if err != nil || ep.Started || ep.Version != tc.version {
				t.Fatalf("EnsureRunning = %+v, %v; want the running %s daemon", ep, err, tc.version)
			}
			if running.hasExited(200 * time.Millisecond) {
				t.Fatalf("a %s must not be stopped", tc.name)
			}
			st := Inspect(t.Context(), opts, "0.1.1")
			if !st.Running || st.Action != tc.wantAction || !strings.Contains(st.Warning, tc.wantInWarn) {
				t.Fatalf("Inspect = %+v", st)
			}
		})
	}
}

func TestStopDaemonMethods(t *testing.T) {
	if testing.Short() {
		t.Skip("starts daemon processes; skipped in short mode")
	}
	for _, tc := range []struct {
		name       string
		old        bool
		wantMethod string
	}{
		{"request", false, "request"},
		{"signal", true, "signal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCache(t)
			sock := shortSocketPath(t)
			h := startHelper(t, sock, "0.1.0", tc.old, "serve", "--socket", sock, "--listen", "off")
			opts := EnsureOptions{SocketPath: sock, ListenAddr: "127.0.0.1:0", Logger: quietLogger()}
			res, err := StopDaemon(t.Context(), opts)
			if err != nil || res.Method != tc.wantMethod || res.PID != h.pid {
				t.Fatalf("StopDaemon = %+v, %v; want method %s pid %d", res, err, tc.wantMethod, h.pid)
			}
			if !h.hasExited(2 * time.Second) {
				t.Fatalf("daemon still running after StopDaemon returned")
			}
			if again, err := StopDaemon(t.Context(), opts); err != nil || again.Running {
				t.Fatalf("second StopDaemon = %+v, %v", again, err)
			}
		})
	}
}
