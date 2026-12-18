package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/daemon"
)

// healthyHost returns a doctorHost whose every check passes: 4 GiB available, a browser at /usr/bin/chromium that reports
// Chromium 150.0.0.0, pdftotext at /usr/bin/pdftotext, a guard that blocks private addresses and passes public ones, no
// GOMEMLIMIT in the environment, and no daemon that answers.
func healthyHost() doctorHost {
	return doctorHost{
		goVersion:  "go1.27.4",
		goos:       "linux",
		goarch:     "amd64",
		gomaxprocs: 8,
		euid:       1000,
		getenv:     func(string) string { return "" },
		memoryLimit: func() int64 {
			return math.MaxInt64
		},
		memory: func() (uint64, bool) {
			return 4 << 30, true
		},
		findBrowser: func(string) (string, error) {
			return "/usr/bin/chromium", nil
		},
		browserVersion: func(string) (string, error) {
			return "Chromium 150.0.0.0", nil
		},
		browserInstallVersion: func(string) (string, bool) {
			return "", false
		},
		lookPath: func(string) (string, error) {
			return "/usr/bin/pdftotext", nil
		},
		isBlockedIP: func(a netip.Addr) bool {
			return a.String() != "8.8.8.8"
		},
		daemonProbe: func() (daemonAnswer, bool) {
			return daemonAnswer{}, false
		},
		egressProbe: probeEgress,
	}
}

// runDoctorTest runs the doctor command with args against host and returns the exit code and stdout.
func runDoctorTest(t *testing.T, args []string, host doctorHost) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runDoctorWith(args, host, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestDoctorAllChecksPass(t *testing.T) {
	t.Parallel()

	code, stdout, stderr := runDoctorTest(t, nil, healthyHost())
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	want := strings.Join([]string{
		"OK go runtime: go1.27.4 linux/amd64, GOMAXPROCS 8, memory limit 536870912",
		"OK host memory: 4096 MiB available",
		"OK browser binary: Chromium 150.0.0.0 at /usr/bin/chromium (desktop browser; chrome-headless-shell uses less RAM)",
		"OK pdftotext: /usr/bin/pdftotext",
		"OK SSRF guard: self-test passed: private, loopback, and link-local targets are blocked",
		"OK allow-private: private targets are blocked",
		"OK egress: direct (host network)",
		"OK daemon: " + daemonNotRunning,
		"OK update check: off, not set (default); never checked",
	}, "\n") + "\n"
	if stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
}

func TestDoctorLineFormat(t *testing.T) {
	t.Parallel()

	host := healthyHost()
	host.findBrowser = func(string) (string, error) { return "", errors.New("missing") }
	host.lookPath = func(string) (string, error) { return "", errors.New("missing") }
	_, stdout, _ := runDoctorTest(t, nil, host)
	for line := range strings.SplitSeq(strings.TrimSuffix(stdout, "\n"), "\n") {
		status, rest, ok := strings.Cut(line, " ")
		if !ok || (status != "OK" && status != "WARN" && status != "FAIL") {
			t.Fatalf("line %q does not start with OK, WARN, or FAIL", line)
		}
		if !strings.Contains(rest, ": ") {
			t.Fatalf("line %q has no \"label: detail\" separator", line)
		}
	}
}

// TestDoctorGoRuntimeMemoryLimit checks that the memory limit line reports the limit a scrape run applies: an explicit
// limit wins, then a non-empty GOMEMLIMIT (which the runtime reports), then the built-in default.
func TestDoctorGoRuntimeMemoryLimit(t *testing.T) {
	t.Parallel()

	gomemlimit := func(value string) func(string) string {
		return func(key string) string {
			if key == "GOMEMLIMIT" {
				return value
			}
			return ""
		}
	}
	tests := []struct {
		name     string
		args     []string
		getenv   func(string) string
		runtime  int64
		wantLine string
	}{
		{name: "nothing set prints the built-in default", runtime: math.MaxInt64, wantLine: "memory limit 536870912"},
		{name: "explicit flag prints the flag value", args: []string{"--go-mem-limit", "64MiB"}, runtime: math.MaxInt64, wantLine: "memory limit 67108864"},
		{name: "GOMEMLIMIT prints the limit the runtime applies", getenv: gomemlimit("300MiB"), runtime: 314572800, wantLine: "memory limit 314572800"},
		{name: "GOMEMLIMIT the runtime ignores prints none", getenv: gomemlimit("bogus"), runtime: math.MaxInt64, wantLine: "memory limit none"},
		{name: "explicit flag beats GOMEMLIMIT", args: []string{"--go-mem-limit", "64MiB"}, getenv: gomemlimit("300MiB"), runtime: 314572800, wantLine: "memory limit 67108864"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			host.memoryLimit = func() int64 { return tt.runtime }
			if tt.getenv != nil {
				host.getenv = tt.getenv
			}
			_, stdout, stderr := runDoctorTest(t, tt.args, host)
			if !strings.Contains(stdout, tt.wantLine+"\n") {
				t.Fatalf("stdout = %q, want line %q (stderr %q)", stdout, tt.wantLine, stderr)
			}
		})
	}
}

func TestDoctorHostMemory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		memory func() (uint64, bool)
		floor  string
		want   string
	}{
		{
			name:   "unknown reading warns",
			memory: func() (uint64, bool) { return 0, false },
			want:   "WARN host memory: unknown; browser tabs are not gated by available memory",
		},
		{
			name:   "reading below the floor warns",
			memory: func() (uint64, bool) { return 300 << 20, true },
			floor:  "--min-free-ram-mb 512",
			want:   "WARN host memory: 300 MiB available, below the 512 MiB floor (--min-free-ram-mb)",
		},
		{
			name:   "reading at the floor passes",
			memory: func() (uint64, bool) { return 512 << 20, true },
			want:   "OK host memory: 512 MiB available",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			host.memory = tt.memory
			args := []string(nil)
			if tt.floor != "" {
				args = strings.Fields(tt.floor)
			}
			code, stdout, stderr := runDoctorTest(t, args, host)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if !strings.Contains(stdout, tt.want) {
				t.Fatalf("stdout = %q, want line %q", stdout, tt.want)
			}
		})
	}
}

func TestDoctorBrowserBinary(t *testing.T) {
	t.Parallel()

	const wantWarn = "WARN browser binary: not found: JavaScript-rendered pages cannot be rendered; install Chrome/Chromium or set --browser-bin"
	host := healthyHost()
	host.findBrowser = func(string) (string, error) { return "", errors.New("no binary") }
	code, stdout, _ := runDoctorTest(t, nil, host)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0: a missing browser is a WARN", code)
	}
	if !strings.Contains(stdout, wantWarn+"\n") {
		t.Fatalf("stdout = %q, want line %q", stdout, wantWarn)
	}
}

func TestDoctorBrowserBinaryExplicitPathIsPassed(t *testing.T) {
	t.Parallel()

	var got string
	host := healthyHost()
	host.findBrowser = func(explicit string) (string, error) {
		got = explicit
		return explicit, nil
	}
	_, stdout, _ := runDoctorTest(t, []string{"--browser-bin", "/opt/chrome/chrome"}, host)
	if got != "/opt/chrome/chrome" {
		t.Fatalf("findBrowser explicit = %q, want /opt/chrome/chrome", got)
	}
	if !strings.Contains(stdout, "OK browser binary: Chromium 150.0.0.0 at /opt/chrome/chrome (desktop browser; chrome-headless-shell uses less RAM)\n") {
		t.Fatalf("stdout = %q, want the engine version and the explicit browser path", stdout)
	}
}

func TestDoctorBrowserBinaryHeadlessShellHasNoDesktopHint(t *testing.T) {
	t.Parallel()

	host := healthyHost()
	host.findBrowser = func(string) (string, error) {
		return "/home/tester/.cache/ms-playwright/chromium_headless_shell-1255/chrome-headless-shell-linux64/chrome-headless-shell", nil
	}
	host.browserVersion = func(string) (string, error) {
		return "Google Chrome for Testing 159.0.8154.6", nil
	}
	_, stdout, _ := runDoctorTest(t, nil, host)
	want := "OK browser binary: Google Chrome for Testing 159.0.8154.6 at /home/tester/.cache/ms-playwright/chromium_headless_shell-1255/chrome-headless-shell-linux64/chrome-headless-shell\n"
	if !strings.Contains(stdout, want) {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}
}

// TestDoctorBrowserVersionFailureWarns checks that a binary that is found but cannot report its version is a WARN, and
// that the exit code stays 0.
func TestDoctorBrowserVersionFailureWarns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		version func(string) (string, error)
	}{
		{name: "run failure", version: func(string) (string, error) { return "", errors.New("exec format error") }},
		{name: "empty output", version: func(string) (string, error) { return "", errEmptyVersion }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			host.browserVersion = tt.version
			code, stdout, _ := runDoctorTest(t, nil, host)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0: an unqueryable browser is a WARN", code)
			}
			if !strings.Contains(stdout, "WARN browser binary: /usr/bin/chromium exists but could not be queried for its version: ") {
				t.Fatalf("stdout = %q, want the browser WARN line", stdout)
			}
			if strings.Contains(stdout, "OK browser binary:") {
				t.Fatalf("stdout = %q, want no OK browser line", stdout)
			}
		})
	}
}

// writeFakeBrowser writes an executable shell script with body into a temporary directory and returns its path. It
// skips the test on Windows, which cannot run shell scripts.
func writeFakeBrowser(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake browser scripts need a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), "chromium")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // G306: the test runs its own fixture.
		t.Fatalf("write fake browser: %v", err)
	}
	return path
}

// queryFakeBrowser runs queryBrowserVersion on a script that writeFakeBrowser has just written. While this test writes
// the script, a parallel test of the same process can fork: the child holds a copy of the write descriptor until it
// execs, and executing the script in that window fails with ETXTBSY ("text file busy"). The failure is transient, so
// only that error is retried, a bounded number of times; every other result is returned as it is.
func queryFakeBrowser(path string) (string, error) {
	const (
		attempts = 40
		pause    = 25 * time.Millisecond
	)
	var (
		version string
		err     error
	)
	for range attempts {
		version, err = queryBrowserVersion(path)
		if err == nil || !strings.Contains(err.Error(), "text file busy") {
			return version, err
		}
		time.Sleep(pause)
	}
	return version, err
}

// TestQueryBrowserVersion runs fake browser scripts through queryBrowserVersion.
func TestQueryBrowserVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		want    string
		wantErr bool
	}{
		{name: "reports an engine version", body: "echo 'Chromium 150.0.0.0'", want: "Chromium 150.0.0.0"},
		{name: "keeps only the first line", body: "printf 'Chromium 150.0.0.0\\nsecond line\\n'", want: "Chromium 150.0.0.0"},
		{name: "empty output is an error", body: "exit 0", wantErr: true},
		{name: "blank output is an error", body: "echo '   '", wantErr: true},
		{name: "non-zero exit is an error", body: "echo 'Chromium 150.0.0.0'; exit 3", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := writeFakeBrowser(t, tt.body)
			got, err := queryFakeBrowser(path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("queryBrowserVersion() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("queryBrowserVersion() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("queryBrowserVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestQueryBrowserVersionMissingBinary checks that a path that does not exist is an error, not an empty version.
func TestQueryBrowserVersionMissingBinary(t *testing.T) {
	t.Parallel()

	if _, err := queryBrowserVersion(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("queryBrowserVersion(missing) error = nil, want error")
	}
}

// TestQueryBrowserVersionTimesOut checks that a binary that never answers is stopped after the timeout. The script
// replaces itself with sleep, so the killed process is the one holding the output pipe. It takes about five seconds.
func TestQueryBrowserVersionTimesOut(t *testing.T) {
	t.Parallel()

	path := writeFakeBrowser(t, "exec sleep 30")
	if _, err := queryFakeBrowser(path); err == nil {
		t.Fatal("queryBrowserVersion(hanging binary) error = nil, want a timeout error")
	} else if !strings.Contains(err.Error(), "no answer within") {
		t.Fatalf("queryBrowserVersion(hanging binary) error = %v, want the timeout message", err)
	}
}

// TestDoctorReportsFakeBrowserVersion runs the doctor with a fake browser script and the real version query. It checks
// that the reported engine version reaches the browser binary line.
func TestDoctorReportsFakeBrowserVersion(t *testing.T) {
	t.Parallel()

	path := writeFakeBrowser(t, "echo 'Chromium 150.0.0.0'")
	host := healthyHost()
	host.findBrowser = func(string) (string, error) { return path, nil }
	host.browserVersion = queryFakeBrowser
	code, stdout, stderr := runDoctorTest(t, nil, host)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	if want := "OK browser binary: Chromium 150.0.0.0 at " + path + " (desktop browser; chrome-headless-shell uses less RAM)\n"; !strings.Contains(stdout, want) {
		t.Fatalf("stdout = %q, want line %q", stdout, want)
	}
}

func TestDoctorPDFTotext(t *testing.T) {
	t.Parallel()

	const wantWarn = "WARN pdftotext: not found: PDF extraction uses a best-effort pure-Go fallback; install poppler-utils for hostile input"
	host := healthyHost()
	host.lookPath = func(file string) (string, error) {
		if file != "pdftotext" {
			t.Errorf("lookPath(%q), want pdftotext", file)
		}
		return "", errors.New("not on PATH")
	}
	code, stdout, _ := runDoctorTest(t, nil, host)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0: a missing pdftotext is a WARN", code)
	}
	if !strings.Contains(stdout, wantWarn+"\n") {
		t.Fatalf("stdout = %q, want line %q", stdout, wantWarn)
	}
}

func TestDoctorSSRFGuardSelfTest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		isBlocked   func(netip.Addr) bool
		wantCode    int
		wantFailure string
	}{
		{
			name:      "guard that blocks private addresses and passes public ones passes",
			isBlocked: func(a netip.Addr) bool { return a.String() != "8.8.8.8" },
			wantCode:  0,
		},
		{
			name:        "guard that lets loopback through fails",
			isBlocked:   func(a netip.Addr) bool { return a.String() != "127.0.0.1" },
			wantCode:    1,
			wantFailure: "FAIL SSRF guard: 127.0.0.1 must be blocked",
		},
		{
			name:        "guard that lets the metadata address through fails",
			isBlocked:   func(a netip.Addr) bool { return a.String() != "169.254.169.254" },
			wantCode:    1,
			wantFailure: "FAIL SSRF guard: 169.254.169.254 must be blocked",
		},
		{
			name:        "guard that blocks IPv6 loopback fails when it lets it through",
			isBlocked:   func(a netip.Addr) bool { return a.String() != "::1" },
			wantCode:    1,
			wantFailure: "FAIL SSRF guard: ::1 must be blocked",
		},
		{
			name:        "guard that lets the mapped private address through fails",
			isBlocked:   func(a netip.Addr) bool { return a.String() != "::ffff:10.0.0.1" },
			wantCode:    1,
			wantFailure: "FAIL SSRF guard: ::ffff:10.0.0.1 must be blocked",
		},
		{
			name:        "guard that blocks a public address fails",
			isBlocked:   func(netip.Addr) bool { return true },
			wantCode:    1,
			wantFailure: "FAIL SSRF guard: 8.8.8.8 must be allowed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			host.isBlockedIP = tt.isBlocked
			code, stdout, _ := runDoctorTest(t, nil, host)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stdout %q)", code, tt.wantCode, stdout)
			}
			if tt.wantFailure == "" {
				if !strings.Contains(stdout, "OK SSRF guard:") {
					t.Fatalf("stdout = %q, want an OK SSRF guard line", stdout)
				}
				return
			}
			if !strings.Contains(stdout, tt.wantFailure+"\n") {
				t.Fatalf("stdout = %q, want line %q", stdout, tt.wantFailure)
			}
		})
	}
}

func TestDoctorAllowPrivate(t *testing.T) {
	t.Parallel()

	code, stdout, _ := runDoctorTest(t, []string{"--allow-private"}, healthyHost())
	if code != 0 {
		t.Fatalf("exit code = %d, want 0: allowing private targets is a WARN", code)
	}
	if !strings.Contains(stdout, "WARN allow-private: private targets are allowed\n") {
		t.Fatalf("stdout = %q, want the allow-private WARN line", stdout)
	}
}

func TestDoctorExitCodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		mutate   func(*doctorHost)
		wantCode int
	}{
		{name: "all checks pass exits 0", wantCode: 0},
		{name: "a WARN alone exits 0", mutate: func(h *doctorHost) { h.findBrowser = func(string) (string, error) { return "", errors.New("none") } }, wantCode: 0},
		{name: "a FAIL exits 1", mutate: func(h *doctorHost) { h.isBlockedIP = func(netip.Addr) bool { return false } }, wantCode: 1},
		{name: "a positional argument exits 2", args: []string{"extra"}, wantCode: 2},
		{name: "an unknown flag exits 2", args: []string{"--bogus"}, wantCode: 2},
		{name: "a non-numeric shared flag exits 2", args: []string{"--max-http", "many"}, wantCode: 2},
		{name: "an invalid final config exits 2", args: []string{"--browser-idle", "1s"}, wantCode: 2},
		{name: "an out-of-range min free RAM exits 2", args: []string{"--min-free-ram-mb", "65537"}, wantCode: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			if tt.mutate != nil {
				tt.mutate(&host)
			}
			code, stdout, stderr := runDoctorTest(t, tt.args, host)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stdout %q, stderr %q)", code, tt.wantCode, stdout, stderr)
			}
			if tt.wantCode == 2 && stderr == "" {
				t.Fatalf("stderr empty for exit code 2")
			}
		})
	}
}

func TestDoctorHelpExitsZero(t *testing.T) {
	t.Parallel()

	code, stdout, stderr := runDoctorTest(t, []string{"-h"}, healthyHost())
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty for help", stdout)
	}
}

// TestDoctorEnvironment checks that a WEBTILE_SCRAPE_* variable reaches doctor and that a flag replaces it. It is not
// parallel: it sets process environment variables.
func TestDoctorEnvironment(t *testing.T) {
	t.Setenv("WEBTILE_SCRAPE_ALLOW_PRIVATE", "true")
	code, stdout, _ := runDoctorTest(t, nil, healthyHost())
	if code != 0 || !strings.Contains(stdout, "WARN allow-private: private targets are allowed") {
		t.Fatalf("exit code = %d with WEBTILE_SCRAPE_ALLOW_PRIVATE=true, stdout %q; want 0 and the allow-private WARN", code, stdout)
	}

	t.Setenv("WEBTILE_SCRAPE_MIN_FREE_RAM_MB", "nope")
	if code, _, _ = runDoctorTest(t, nil, healthyHost()); code != 2 {
		t.Fatalf("exit code = %d with unparseable WEBTILE_SCRAPE_MIN_FREE_RAM_MB, want 2", code)
	}
	if code, _, _ = runDoctorTest(t, []string{"--min-free-ram-mb", "512"}, healthyHost()); code != 0 {
		t.Fatalf("exit code = %d with --min-free-ram-mb replacing the env value, want 0", code)
	}
}

// TestDoctorDaemonCheck checks the two daemon outputs: the version and address of a daemon that answers, and the not
// running line otherwise. Neither changes the exit code, which stays 0 on a healthy host.
func TestDoctorDaemonCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		probe   func() (daemonAnswer, bool)
		wantOut string
	}{
		{
			name: "socket answers",
			probe: func() (daemonAnswer, bool) {
				return daemonAnswer{version: "1.2.3", where: "/run/user/1000/webtile/scrape/daemon.sock"}, true
			},
			wantOut: "OK daemon: running, version 1.2.3 at /run/user/1000/webtile/scrape/daemon.sock\n",
		},
		{
			name:    "TCP address answers",
			probe:   func() (daemonAnswer, bool) { return daemonAnswer{version: "dev", where: "127.0.0.1:4242"}, true },
			wantOut: "OK daemon: running, version dev at 127.0.0.1:4242\n",
		},
		{
			name:    "nothing answers",
			probe:   func() (daemonAnswer, bool) { return daemonAnswer{}, false },
			wantOut: "OK daemon: not running (webtile-scrape mcp starts one on demand)\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			host.daemonProbe = tt.probe
			code, stdout, stderr := runDoctorTest(t, nil, host)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if !strings.Contains(stdout, "\n"+tt.wantOut) {
				t.Fatalf("stdout = %q, want the line %q", stdout, tt.wantOut)
			}
		})
	}
}

// TestDoctorDaemonDoesNotChangeExitCode checks that a running daemon leaves a failing doctor at exit 1, and that a doctor
// with no daemon keeps its exit code of 0.
func TestDoctorDaemonDoesNotChangeExitCode(t *testing.T) {
	t.Parallel()

	for _, running := range []bool{true, false} {
		host := healthyHost()
		host.daemonProbe = func() (daemonAnswer, bool) {
			return daemonAnswer{version: "1.2.3", where: "127.0.0.1:4242"}, running
		}
		host.isBlockedIP = func(netip.Addr) bool { return false }
		code, stdout, _ := runDoctorTest(t, nil, host)
		if code != 1 {
			t.Fatalf("running=%v: exit code = %d, want 1 from the failing SSRF guard (stdout %q)", running, code, stdout)
		}
		if strings.Contains(stdout, "FAIL daemon") {
			t.Fatalf("running=%v: stdout = %q, the daemon line must not FAIL", running, stdout)
		}
	}
}

// TestProbeDaemonAt checks the liveness probe against servers on a Unix socket and on TCP. Only a 200 answer counts as a
// running daemon, and the version comes from the answer.
func TestProbeDaemonAt(t *testing.T) {
	t.Parallel()

	live := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health/liveness":
			_, _ = w.Write([]byte(`{"status":"ok","version":"v9.9.9"}`))
		case "/health/readiness":
			_, _ = w.Write([]byte(`{"status":"ready","browserAvailable":true,"egressMode":"wireguard"}`))
		default:
			http.NotFound(w, r)
		}
	}
	authReadiness := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health/liveness":
			_, _ = w.Write([]byte(`{"status":"ok","version":"v9.9.9"}`))
		case "/health/readiness":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}
	unhealthy := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}

	tests := []struct {
		name        string
		handler     http.HandlerFunc
		wantVersion string
		wantEgress  string
		wantOK      bool
	}{
		{name: "200 with version and readiness answers", handler: live, wantVersion: "v9.9.9", wantEgress: "wireguard", wantOK: true},
		{name: "readiness 401 still answers with empty egressMode", handler: authReadiness, wantVersion: "v9.9.9", wantEgress: "", wantOK: true},
		{name: "non-200 does not answer", handler: unhealthy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(tt.handler)
			t.Cleanup(srv.Close)
			got, gotEgress, ok := probeDaemonAt("", strings.TrimPrefix(srv.URL, "http://"))
			if ok != tt.wantOK || got != tt.wantVersion || gotEgress != tt.wantEgress {
				t.Fatalf("probeDaemonAt(TCP) = (%q, %q, %v), want (%q, %q, %v)", got, gotEgress, ok, tt.wantVersion, tt.wantEgress, tt.wantOK)
			}
		})
	}

	t.Run("socket answers", func(t *testing.T) {
		t.Parallel()

		socket := listenTestSocket(t, http.HandlerFunc(live))
		got, gotEgress, ok := probeDaemonAt(socket, "")
		if !ok || got != "v9.9.9" || gotEgress != "wireguard" {
			t.Fatalf("probeDaemonAt(socket) = (%q, %q, %v), want (\"v9.9.9\", \"wireguard\", true)", got, gotEgress, ok)
		}
	})

	t.Run("socket that is not listening does not answer and is left alone", func(t *testing.T) {
		t.Parallel()

		socket := filepath.Join(t.TempDir(), "daemon.sock")
		if got, _, ok := probeDaemonAt(socket, ""); ok {
			t.Fatalf("probeDaemonAt(missing socket) = (%q, true), want no answer", got)
		}
		if _, err := os.Lstat(socket); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Lstat(%s) = %v, want the probe to create nothing", socket, err)
		}
	})

	t.Run("regular file at the socket path is left in place", func(t *testing.T) {
		t.Parallel()

		socket := filepath.Join(t.TempDir(), "daemon.sock")
		if err := os.WriteFile(socket, []byte("stale"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, _, ok := probeDaemonAt(socket, ""); ok {
			t.Fatal("probeDaemonAt(regular file) answered, want no answer")
		}
		data, err := os.ReadFile(socket) //nolint:gosec // G304: the test wrote this file in its own temporary directory.
		if err != nil || string(data) != "stale" {
			t.Fatalf("socket path after the probe = %q, %v; want the file untouched", data, err)
		}
	})
}

// listenTestSocket serves handler on a Unix socket and returns its path. wiringSocketPath keeps the socket path within the
// kernel limit and inside TMPDIR. The server stops when the test ends, and its listener removes the socket file.
func listenTestSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	socket := wiringSocketPath(t)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen on %s: %v", socket, err)
	}
	srv := httptest.NewUnstartedServer(handler)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return socket
}

// TestRunDoctorUsesRealHost runs the doctor against the real host, except for the daemon probe, which is faked so that the
// test never contacts a daemon on this machine or port 4242. The SSRF self-test is host-independent, so the command must
// exit 0 and print the daemon line that the fake probe answers.
func TestRunDoctorUsesRealHost(t *testing.T) {
	t.Parallel()

	host := defaultDoctorHost()
	host.daemonProbe = func() (daemonAnswer, bool) {
		return daemonAnswer{version: "fake-version", where: "fake-socket"}, true
	}
	host.daemonInspect = nil
	host.mcpStart = func() (int, error) { return 3, nil }
	// The browser is pinned to a path that does not exist, so the real host never runs a browser binary here.
	var stdout, stderr bytes.Buffer
	code := runDoctorWith([]string{"--browser-bin", filepath.Join(t.TempDir(), "missing")}, host, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "OK daemon: running, version fake-version at fake-socket") {
		t.Fatalf("stdout = %q, want the daemon OK line of the fake probe", stdout.String())
	}
	if !strings.Contains(stdout.String(), "OK go runtime: ") {
		t.Fatalf("stdout = %q, want the go runtime line", stdout.String())
	}
}

func TestDoctorEgress(t *testing.T) {
	t.Run("direct OK", func(t *testing.T) {
		code, stdout, _ := runDoctorTest(t, []string{"--egress", "direct"}, healthyHost())
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stdout %q)", code, stdout)
		}
		if !strings.Contains(stdout, "OK egress: direct (host network)\n") {
			t.Fatalf("stdout = %q, want OK egress direct line", stdout)
		}
	})

	t.Run("wireguard handshake OK", func(t *testing.T) {
		clientKeys := newCLITestWGKeys(t)
		peerKeys := newCLITestWGKeys(t)
		pskKeys := newCLITestWGKeys(t)
		portB := startPeerBDialer(t, clientKeys, peerKeys, pskKeys)
		wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, fmt.Sprintf("127.0.0.1:%d", portB))

		code, stdout, stderr := runDoctorTest(t, []string{"--egress", "wireguard", "--wg-config", wgPath}, healthyHost())
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stdout %q, stderr %q)", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "OK egress: wireguard handshake ok (") {
			t.Fatalf("stdout = %q, want OK wireguard handshake line", stdout)
		}
		assertNoWGSecrets(t, stdout+stderr, clientKeys, peerKeys, pskKeys)
	})

	t.Run("wireguard loose permissions FAIL", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file permissions are not enforced on windows")
		}
		clientKeys := newCLITestWGKeys(t)
		peerKeys := newCLITestWGKeys(t)
		pskKeys := newCLITestWGKeys(t)
		wgPath := writeCLITestWGConfig(t, 0o644, clientKeys, peerKeys, pskKeys, "127.0.0.1:51820")

		code, stdout, stderr := runDoctorTest(t, []string{"--egress", "wireguard", "--wg-config", wgPath}, healthyHost())
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stdout %q, stderr %q)", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "FAIL egress: wireguard: ") || !strings.Contains(stdout, "chmod 600") {
			t.Fatalf("stdout = %q, want FAIL egress line mentioning chmod 600", stdout)
		}
		assertNoWGSecrets(t, stdout+stderr, clientKeys, peerKeys, pskKeys)
	})

	t.Run("wireguard missing config FAIL", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.conf")
		code, stdout, _ := runDoctorTest(t, []string{"--egress", "wireguard", "--wg-config", missing}, healthyHost())
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stdout %q)", code, stdout)
		}
		if !strings.Contains(stdout, "FAIL egress: wireguard: ") {
			t.Fatalf("stdout = %q, want FAIL egress line", stdout)
		}
	})

	t.Run("wireguard probe timeout WARN", func(t *testing.T) {
		prev := egressProbeTimeout
		egressProbeTimeout = 150 * time.Millisecond
		t.Cleanup(func() { egressProbeTimeout = prev })

		clientKeys := newCLITestWGKeys(t)
		peerKeys := newCLITestWGKeys(t)
		pskKeys := newCLITestWGKeys(t)
		wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, unusedLoopbackEndpoint(t))

		code, stdout, stderr := runDoctorTest(t, []string{"--egress", "wireguard", "--wg-config", wgPath}, healthyHost())
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 for WARN (stdout %q, stderr %q)", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "WARN egress: wireguard handshake timed out") {
			t.Fatalf("stdout = %q, want WARN egress timeout line", stdout)
		}
		assertNoWGSecrets(t, stdout+stderr, clientKeys, peerKeys, pskKeys)
	})

	t.Run("custom egressProbe injection", func(t *testing.T) {
		host := healthyHost()
		host.egressProbe = func(context.Context, config.Config) egressProbeResult {
			return egressProbeResult{
				Mode:     config.EgressWireGuard,
				Endpoint: "vpn.example.com",
				TimedOut: true,
			}
		}
		code, stdout, _ := runDoctorTest(t, []string{"--egress", "wireguard", "--wg-config", "/custom/wg.conf"}, host)
		if code != 0 || !strings.Contains(stdout, "WARN egress: wireguard handshake timed out for vpn.example.com") {
			t.Fatalf("code=%d stdout=%q, want 0 and WARN egress for vpn.example.com", code, stdout)
		}
	})

	t.Run("daemon holds wireguard skips egressProbe", func(t *testing.T) {
		var daemonCalls, egressCalls int
		host := healthyHost()
		host.daemonProbe = func() (daemonAnswer, bool) {
			daemonCalls++
			return daemonAnswer{version: "1.0", where: "fake.sock", egressMode: config.EgressWireGuard}, true
		}
		host.egressProbe = func(context.Context, config.Config) egressProbeResult {
			egressCalls++
			t.Fatal("egressProbe must not be called when running daemon holds wireguard")
			return egressProbeResult{}
		}
		for _, args := range [][]string{
			{"--egress", "wireguard", "--wg-config", "/custom/wg.conf"},
			{"--egress", "direct"},
		} {
			daemonCalls = 0
			code, stdout, _ := runDoctorTest(t, args, host)
			if code != 0 || !strings.Contains(stdout, "OK egress: wireguard (served by the running daemon)\n") {
				t.Fatalf("%v: code=%d stdout=%q, want OK egress served by running daemon", args, code, stdout)
			}
			if daemonCalls != 1 || egressCalls != 0 {
				t.Fatalf("%v: daemonCalls=%d egressCalls=%d, want 1 and 0", args, daemonCalls, egressCalls)
			}
		}
	})

	t.Run("daemon uses direct while config wants wireguard warns without egressProbe", func(t *testing.T) {
		host := healthyHost()
		host.daemonProbe = func() (daemonAnswer, bool) {
			return daemonAnswer{version: "1.0", where: "fake.sock", egressMode: config.EgressDirect}, true
		}
		host.egressProbe = func(context.Context, config.Config) egressProbeResult {
			t.Fatal("egressProbe must not be called when running daemon uses direct and config wants wireguard")
			return egressProbeResult{}
		}
		code, stdout, _ := runDoctorTest(t, []string{"--egress", "wireguard", "--wg-config", "/custom/wg.conf"}, host)
		if code != 0 || !strings.Contains(stdout, "WARN egress: the running daemon uses direct, this configuration says wireguard\n") {
			t.Fatalf("code=%d stdout=%q, want WARN egress mismatch", code, stdout)
		}
	})

	t.Run("daemon readiness unknown falls back to egressProbe", func(t *testing.T) {
		var called bool
		host := healthyHost()
		host.daemonProbe = func() (daemonAnswer, bool) {
			return daemonAnswer{version: "1.0", where: "127.0.0.1:4242", egressMode: ""}, true
		}
		host.egressProbe = func(context.Context, config.Config) egressProbeResult {
			called = true
			return egressProbeResult{Mode: config.EgressWireGuard, Endpoint: "vpn.example.com", Handshake: "ok (2ms)", OK: true}
		}
		code, stdout, _ := runDoctorTest(t, []string{"--egress", "wireguard", "--wg-config", "/custom/wg.conf"}, host)
		if code != 0 || !called || !strings.Contains(stdout, "OK egress: wireguard handshake ok (2ms) via vpn.example.com\n") {
			t.Fatalf("code=%d called=%v stdout=%q, want fallback to egressProbe", code, called, stdout)
		}
	})
}

// TestDoctorDaemonVersionAndMCPChecks checks the daemon line for each version decision and the mcp line.
func TestDoctorDaemonVersionAndMCPChecks(t *testing.T) {
	t.Parallel()
	up := daemonAnswer{version: "0.1.0", where: "/run/d.sock"}
	replace := daemon.Status{Running: true, Version: "0.1.0", Endpoint: "/run/d.sock", Action: daemon.ActionReplace, Warning: "older; the next start replaces it"}

	t.Run("outdated daemon replaced by the mcp check", func(t *testing.T) {
		t.Parallel()
		calls := 0
		host := doctorHost{daemonInspect: func() daemon.Status {
			calls++
			if calls == 1 {
				return replace
			}
			return daemon.Status{Running: true, Version: "0.1.1", Endpoint: "/run/d.sock", Action: daemon.ActionAttach}
		}, mcpStart: func() (int, error) { return 3, nil }}
		d, m := checkDaemonAndMCP(up, true, host)
		if d.status != statusOK || d.detail != "replaced outdated version 0.1.0; now running version 0.1.1 at /run/d.sock" {
			t.Fatalf("daemon = %+v", d)
		}
		if m == nil || m.status != statusOK || !strings.Contains(m.detail, "served 3 tools") {
			t.Fatalf("mcp = %+v", m)
		}
	})
	t.Run("outdated daemon with --skip-mcp fails", func(t *testing.T) {
		t.Parallel()
		host := doctorHost{daemonInspect: func() daemon.Status { return replace }}
		d, m := checkDaemonAndMCP(up, true, host)
		if d.status != statusFail || m != nil {
			t.Fatalf("daemon = %+v, mcp = %+v", d, m)
		}
	})
	t.Run("kept daemon warns", func(t *testing.T) {
		t.Parallel()
		host := doctorHost{daemonInspect: func() daemon.Status {
			return daemon.Status{Running: true, Version: "0.1.0", Endpoint: "/run/d.sock", Action: daemon.ActionKeepExplicit, Warning: "started explicitly"}
		}}
		if d, _ := checkDaemonAndMCP(up, true, host); d.status != statusWarn || !strings.Contains(d.detail, "started explicitly") {
			t.Fatalf("daemon = %+v", d)
		}
	})
	t.Run("mcp start failure fails", func(t *testing.T) {
		t.Parallel()
		host := doctorHost{mcpStart: func() (int, error) { return 0, errors.New("cannot reach the shared webtile-scrape daemon: boom") }}
		_, m := checkDaemonAndMCP(daemonAnswer{}, false, host)
		if m == nil || m.status != statusFail || !strings.Contains(m.detail, "boom") {
			t.Fatalf("mcp = %+v", m)
		}
	})
}

// TestDoctorBrowserVersionOnWindows checks the Windows reading of the browser version: the install folder first, without
// running the browser, then the run, and an OK line without a version when neither answers.
func TestDoctorBrowserVersionOnWindows(t *testing.T) {
	t.Parallel()

	const exe = `C:\Program Files\Google\Chrome\Application\chrome.exe`
	tests := []struct {
		name     string
		install  func(string) (string, bool)
		run      func(string) (string, error)
		wantLine string
		wantRun  bool
	}{
		{
			name:     "install folder names the version and the browser is not run",
			install:  func(string) (string, bool) { return "Chrome 131.0.6778.85", true },
			run:      func(string) (string, error) { return "", errors.New("must not run") },
			wantLine: "OK browser binary: Chrome 131.0.6778.85 at " + exe,
		},
		{
			name:     "no install folder and the run answers",
			install:  func(string) (string, bool) { return "", false },
			run:      func(string) (string, error) { return "Chrome 159.0.8154.6", nil },
			wantLine: "OK browser binary: Chrome 159.0.8154.6 at " + exe,
			wantRun:  true,
		},
		{
			name:     "no install folder and no answer is OK without a version",
			install:  func(string) (string, bool) { return "", false },
			run:      func(string) (string, error) { return "", errEmptyVersion },
			wantLine: "OK browser binary: version not reported on Windows at " + exe,
			wantRun:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			host.goos = "windows"
			host.findBrowser = func(string) (string, error) { return exe, nil }
			host.browserInstallVersion = tt.install
			ran := false
			host.browserVersion = func(path string) (string, error) {
				ran = true
				return tt.run(path)
			}
			code, stdout, _ := runDoctorTest(t, nil, host)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0", code)
			}
			if !strings.Contains(stdout, tt.wantLine) {
				t.Fatalf("stdout = %q, want %q", stdout, tt.wantLine)
			}
			if ran != tt.wantRun {
				t.Fatalf("browser run = %v, want %v", ran, tt.wantRun)
			}
		})
	}
}

// TestDoctorWarnsWhenRootWithoutNoSandbox checks that a root process on Linux without no-sandbox gets the sandbox WARN, and
// that the WARN is absent for a non-root user, for the configured sandbox flag, and on other systems.
func TestDoctorWarnsWhenRootWithoutNoSandbox(t *testing.T) {
	t.Parallel()

	const wantWarn = "WARN browser sandbox: running as root: Chromium refuses to start as root without --browser-no-sandbox"
	tests := []struct {
		name     string
		goos     string
		euid     int
		args     []string
		wantWarn bool
	}{
		{name: "root on linux", goos: "linux", euid: 0, wantWarn: true},
		{name: "root with the flag", goos: "linux", euid: 0, args: []string{"--browser-no-sandbox"}},
		{name: "non-root on linux", goos: "linux", euid: 1000},
		{name: "root on darwin", goos: "darwin", euid: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			host := healthyHost()
			host.goos = tt.goos
			host.euid = tt.euid
			code, stdout, _ := runDoctorTest(t, tt.args, host)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0: the sandbox WARN is not a failure", code)
			}
			if got := strings.Contains(stdout, wantWarn); got != tt.wantWarn {
				t.Fatalf("stdout contains the root WARN = %v, want %v; stdout %q", got, tt.wantWarn, stdout)
			}
		})
	}
}
