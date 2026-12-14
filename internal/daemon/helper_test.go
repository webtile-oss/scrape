package daemon

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

// daemonHelperEnv names the environment variable that turns the test binary into a daemon. Its value is a directory: the
// daemon writes its process ID to <dir>/pid, its working directory to <dir>/cwd, and keeps its spill root in <dir>/spill. A
// test that sets it makes the detached child that EnsureRunning starts run as a daemon rather than run the tests. The child
// is started with the arguments of "webtile-scrape serve", which the test binary cannot receive through -test.run, so TestMain
// must check the variable first.
const daemonHelperEnv = "WEBTILE_SCRAPE_DAEMON_TEST_HELPER"

// daemonHelperVersionEnv overrides the version that the helper daemon reports ("helper" by default), and
// daemonHelperOldEnv=1 makes it behave like an earlier build: no shutdown route and no autoStarted field.
const (
	daemonHelperVersionEnv = "WEBTILE_SCRAPE_DAEMON_TEST_VERSION"
	daemonHelperOldEnv     = "WEBTILE_SCRAPE_DAEMON_TEST_OLD"
)

// TestMain runs the helper daemon when daemonHelperEnv is set, and the tests otherwise.
func TestMain(m *testing.M) {
	if dir := os.Getenv(daemonHelperEnv); dir != "" {
		os.Exit(runDaemonHelper(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runDaemonHelper runs the daemon that "webtile-scrape serve" would run with args, and answers every route with a liveness
// document that reports version "helper". It returns the process exit code.
func runDaemonHelper(dir string, args []string) int {
	if len(args) == 0 || args[0] != "serve" {
		_, _ = fmt.Fprintln(os.Stderr, "daemon test helper: the first argument must be serve")
		return 2
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	socket := fs.String("socket", "", "")
	listen := fs.String("listen", "", "")
	autoStarted := fs.Bool("auto-started", false, "")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil { //nolint:gosec // G703: dir is the test-owned directory that the parent passed in the environment.
		_, _ = fmt.Fprintln(os.Stderr, "daemon test helper:", err)
		return 1
	}
	cwd, err := os.Getwd()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "daemon test helper:", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(dir, "cwd"), []byte(cwd), 0o600); err != nil { //nolint:gosec // G703: dir is the test-owned directory that the parent passed in the environment.
		_, _ = fmt.Fprintln(os.Stderr, "daemon test helper:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	version := os.Getenv(daemonHelperVersionEnv)
	if version == "" {
		version = "helper"
	}
	old := os.Getenv(daemonHelperOldEnv) == "1"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !old && r.URL.Path == shutdownPath && r.Method == http.MethodPost && r.Header.Get("Content-Type") == "application/json" {
			w.WriteHeader(http.StatusAccepted)
			stop()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Live{Version: version, AutoStarted: *autoStarted && !old})
	})
	err = Run(ctx, Options{
		Listen:      *listen,
		SocketPath:  *socket,
		AutoStarted: *autoStarted,
		SpillRoot:   filepath.Join(dir, "spill"),
		Logger:      quietLogger(),
	}, handler, handler)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "daemon test helper:", err)
		return 1
	}
	return 0
}
