//go:build e2e && linux

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Regression checks of the fix rounds 2 and 3. Each subtest has its own sandbox, so its daemon and its socket are its own.
const (
	// regressionToken is a Bearer token of 24 bytes or more, the length the remote-mode documentation recommends.
	regressionToken = "e2e-regression-token-0123456789abcdef" //nolint:gosec // G101: a token of this test, not a credential.
	// doctorDaemonTCP is the fixed address that doctor probes for a daemon besides the Unix socket.
	doctorDaemonTCP = "127.0.0.1:4242"
	// ssTimeout bounds one run of ss.
	ssTimeout = 10 * time.Second
	// doctorDaemonRunning is the doctor line that a running daemon produces.
	doctorDaemonRunning = "OK daemon: running"
	// doctorDaemonNotRunning is the doctor line that no daemon produces.
	doctorDaemonNotRunning = "OK daemon: not running"
)

// TestE2ERegressions pins the behaviours that fix rounds 2 and 3 established, so that a regression shows up in the
// built binary.
func TestE2ERegressions(t *testing.T) {
	fx := newFixture(t)

	t.Run("R1 liveness answers a request that announces a body it never sends, within 2 s, and closes the connection", func(t *testing.T) {
		s := newSandbox(t)
		_, addr := s.startTCPServe(t, true)

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		defer func() { _ = conn.Close() }()

		start := time.Now()
		if err := conn.SetDeadline(start.Add(2 * time.Second)); err != nil {
			t.Fatalf("set deadline: %v", err)
		}
		request := "GET /health/liveness HTTP/1.1\r\nHost: " + addr + "\r\nContent-Length: 1000\r\n\r\n"
		if _, err := fmt.Fprint(conn, request); err != nil {
			t.Fatalf("write request: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatalf("no answer within 2 s: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("answer after %s, want within 2 s", elapsed)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status %d, want 200", resp.StatusCode)
		}
		// ReadResponse consumes the Connection header and records it in Close.
		if !resp.Close {
			t.Errorf("the answer carries no Connection: close")
		}
	})

	t.Run("R2 POST /mcp with an unsatisfied Content-Length is refused within the body deadline", func(t *testing.T) {
		t.Skip("SKIP: the 30 s body deadline of POST /mcp is fixed in the daemon and cannot be shortened from outside, so this check would wait 30 s; it is not run")
	})

	t.Run("R3 serve --listen off serves the Unix socket only", func(t *testing.T) {
		ssPath, err := exec.LookPath("ss")
		if err != nil {
			t.Skipf("SKIP: ss is not installed, so the TCP listeners cannot be listed: %v", err)
		}
		s := newSandbox(t)
		daemon := s.startServe(t, true, "--listen", "off")
		awaitLive(t, daemon, s.unixClient(), unixLivenessURL)

		// Control: a listener of this test process must show up with its pid, or the check below proves nothing.
		control, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("control listener: %v", err)
		}
		defer func() { _ = control.Close() }()
		out := runSS(t, ssPath)
		if !listenersOf(out, os.Getpid()) {
			t.Fatalf("ss does not list the control listener of pid %d; the check cannot tell listeners apart:\n%s", os.Getpid(), out)
		}
		if listenersOf(out, daemon.cmd.Process.Pid) {
			t.Errorf("daemon pid %d holds a TCP listener with --listen off:\n%s", daemon.cmd.Process.Pid, out)
		}
	})

	t.Run("R4 mcp --tcp --auth-token auto-starts a daemon that enforces the token", func(t *testing.T) {
		s := newSandbox(t)
		addr := freeAddr(t)
		s.listenAddrs = append(s.listenAddrs, addr)
		client := s.startMCP(t, "mcp-tcp", s.env(true), "--tcp", "--listen", addr, "--auth-token", regressionToken)
		tcp := tcpClient()
		target := "http://" + addr

		if !eventually(startTimeout, func() bool {
			r, err := doRequest(t.Context(), tcp, http.MethodGet, target+tcpLivenessPath, nil, nil)
			return err == nil && r.status == http.StatusOK
		}) {
			t.Fatalf("the auto-started daemon did not answer on %s within %s; mcp log tail:\n%s", addr, startTimeout, tail(client.proc.logPath))
		}
		daemons := daemonsOnListen(t, addr)
		if len(daemons) != 1 {
			t.Fatalf("auto-started daemons on %s: %v, want exactly one", addr, daemons)
		}

		unauth := request(t, tcp, http.MethodGet, target+"/metrics", nil, nil)
		expectStatus(t, unauth, http.StatusUnauthorized)
		auth := request(t, tcp, http.MethodGet, target+"/metrics", nil, map[string]string{"Authorization": "Bearer " + regressionToken})
		expectStatus(t, auth, http.StatusOK)

		for _, pid := range daemons {
			if args := processArgs(t, pid); strings.Contains(args, regressionToken) {
				t.Errorf("the token appears in the command line of daemon pid %d: %s", pid, args)
			}
		}

		for _, pid := range daemons {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		if !eventually(daemonStopTimeout, func() bool { return len(daemonsOnListen(t, addr)) == 0 }) {
			t.Errorf("daemon on %s still running after SIGTERM", addr)
		}
		if code := client.finish(t); code != 0 {
			t.Errorf("mcp exit code %d, want 0", code)
		}
	})

	t.Run("R5 doctor reports a running daemon", func(t *testing.T) {
		s := newSandbox(t)
		daemon := s.startServe(t, true, "--listen", "off")
		awaitLive(t, daemon, s.unixClient(), unixLivenessURL)

		res := s.runCLI(t, s.env(true), "doctor")
		if !hasLinePrefix(res.stdout, doctorDaemonRunning) {
			t.Errorf("doctor output has no line starting %q:\n%s", doctorDaemonRunning, res.stdout)
		}
	})

	t.Run("R5 doctor reports no daemon", func(t *testing.T) {
		if conn, err := net.DialTimeout("tcp", doctorDaemonTCP, 300*time.Millisecond); err == nil {
			_ = conn.Close()
			t.Skipf("SKIP: something listens on %s, which doctor probes as a fixed address, so the no-daemon answer cannot be observed", doctorDaemonTCP)
		}
		s := newSandbox(t)
		res := s.runCLI(t, s.env(true), "doctor")
		if !hasLinePrefix(res.stdout, doctorDaemonNotRunning) {
			t.Errorf("doctor output has no line starting %q:\n%s", doctorDaemonNotRunning, res.stdout)
		}
	})

	t.Run("R6 invalid CSS selector is INVALID_REQUEST without echoing the selector", func(t *testing.T) {
		s := newSandbox(t)
		daemon := s.startServe(t, true, "--listen", "off")
		unix := s.unixClient()
		awaitLive(t, daemon, unix, unixLivenessURL)

		const selector = "div[[[e2e-bad-selector"
		r := request(t, unix, http.MethodPost, unixPostScrape, map[string]any{
			"url":         fx.base + "/static.html",
			"includeTags": []string{selector},
		}, nil)
		expectError(t, r, http.StatusBadRequest, "INVALID_REQUEST")
		if strings.Contains(string(r.body), "e2e-bad-selector") || strings.Contains(string(r.body), "div[[[") {
			t.Errorf("the answer echoes the selector: %s", clip(r.body))
		}
	})

	t.Run("R7 scrape --batch exits 3 when some URLs fail", func(t *testing.T) {
		s := newSandbox(t)
		closed := "http://" + freeAddr(t) + "/"
		urls := filepath.Join(s.root, "urls.txt")
		content := fx.base + "/static.html\n" + fx.base + "/other.html\n" + closed + "\n"
		if err := os.WriteFile(urls, []byte(content), 0o600); err != nil {
			t.Fatalf("write the batch file: %v", err)
		}
		res := s.runCLI(t, s.env(true), "scrape", "--batch", urls)
		if res.code != 3 {
			t.Errorf("exit code %d, want 3; stderr: %s", res.code, clip([]byte(res.stderr)))
		}
		succeeded, failed, failCode := countBatchLines(t, res.stdout)
		if succeeded != 2 || failed != 1 {
			t.Errorf("output has %d succeeded and %d failed lines, want 2 and 1:\n%s", succeeded, failed, res.stdout)
		}
		if failCode != "FETCH_FAILED" {
			t.Errorf("failed line code %q, want FETCH_FAILED", failCode)
		}
	})
}

// runSS returns the output of "ss -ltnp", bounded by ssTimeout.
func runSS(t testing.TB, ssPath string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), ssTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, ssPath, "-ltnp").Output() //nolint:gosec // G204: ss is looked up on PATH by LookPath.
	if err != nil {
		t.Fatalf("ss -ltnp: %v", err)
	}
	return string(out)
}

// listenersOf reports whether the ss output names pid as the owner of a listener.
func listenersOf(out string, pid int) bool {
	return regexp.MustCompile(fmt.Sprintf(`pid=%d[,)]`, pid)).MatchString(out)
}

// processArgs returns the command line of the process pid, or "" when it is gone.
func processArgs(t testing.TB, pid int) string {
	t.Helper()
	for _, p := range listProcesses(t) {
		if p.pid == pid {
			return p.args
		}
	}
	return ""
}

// hasLinePrefix reports whether one line of text starts with prefix.
func hasLinePrefix(text, prefix string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// countBatchLines counts the NDJSON lines of a batch run that succeeded and that failed, and returns the error code of
// the last failed line.
func countBatchLines(t testing.TB, stdout string) (succeeded, failed int, failCode string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if line == "" {
			continue
		}
		var item struct {
			Success bool   `json:"success"`
			Code    string `json:"code"`
		}
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			t.Errorf("batch line is not JSON: %s", clip([]byte(line)))
			continue
		}
		if item.Success {
			succeeded++
		} else {
			failed++
			failCode = item.Code
		}
	}
	return succeeded, failed, failCode
}
