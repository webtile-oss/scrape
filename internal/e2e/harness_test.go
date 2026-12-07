//go:build e2e && linux

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// envBinary names the webtile-scrape binary under test. The suite skips when it is unset.
	envBinary = "WEBTILE_SCRAPE_E2E_BIN"
	// envBrowserTest enables the subtests that need Chromium. make test-e2e sets it to 1.
	envBrowserTest = "WEBTILE_SCRAPE_TEST_BROWSER"
	// envBrowserBin names the Chromium binary that the daemons launch in the browser subtests.
	envBrowserBin = "WEBTILE_SCRAPE_BROWSER_BIN"
	// envScratchRoot names an optional base directory for the scratch root. Unset, the root goes under TMPDIR.
	envScratchRoot = "WEBTILE_SCRAPE_E2E_ROOT"
	// browserIdle is the WEBTILE_SCRAPE_BROWSER_IDLE of every process of the suite, short enough to observe the reap.
	browserIdle = "20s"
	// maxSocketPath is the limit on the length of a sandbox's Unix socket path: it must stay under 100 bytes.
	maxSocketPath = 100
	// chromiumSocketLimit is the length limit of the SingletonSocket path that Chromium builds under the TMPDIR of its
	// daemon. browserSocketReserve is what Chromium adds to that TMPDIR (its directory name and the socket name).
	chromiumSocketLimit  = 107
	browserSocketReserve = 50
	// maxBrowserTmpDir is the longest TMPDIR kept as-is without a short XDG_RUNTIME_DIR. The browser tier works with
	// TMPDIR up to 62 bytes as-is, prefers a private directory under $XDG_RUNTIME_DIR/webtile/scrape/b above 57 bytes, and
	// fails with BROWSER_UNAVAILABLE above 62 bytes without a short runtime directory.
	maxBrowserTmpDir = chromiumSocketLimit - browserSocketReserve

	startTimeout       = 15 * time.Second
	callTimeout        = 90 * time.Second
	requestTimeout     = 90 * time.Second
	cliTimeout         = 120 * time.Second
	terminateGrace     = 10 * time.Second
	daemonStopTimeout  = 30 * time.Second
	browserReapTimeout = 60 * time.Second
	pollInterval       = 50 * time.Millisecond
	logTailBytes       = 4096

	// unixLivenessURL is the liveness route on the Unix socket. A socket has no host name, so the URL names a placeholder.
	unixLivenessURL = "http://webtile-scrape/health/liveness"
	// tcpLivenessPath is the liveness route on a TCP listener, appended to "http://<addr>".
	tcpLivenessPath = "/health/liveness"
)

// browserTestsEnabled reports whether the subtests that need a real browser run.
func browserTestsEnabled() bool {
	return os.Getenv(envBrowserTest) == "1"
}

// requireBrowser skips the calling subtest unless the browser subtests are enabled and the sandbox TMPDIR fits
// maxBrowserTmpDir (keeping the skip cut at 57 bytes, even though the browser tier works up to 62 bytes as-is or with
// a short XDG_RUNTIME_DIR). The skip message names the setting that decides each condition.
func (s *sandbox) requireBrowser(t testing.TB) {
	t.Helper()
	if !browserTestsEnabled() {
		t.Skipf("needs a real browser: skipped because %s is not 1 (make test-e2e sets it)", envBrowserTest)
	}
	if n := len(s.tmpDir); n > maxBrowserTmpDir {
		t.Skipf("skipped because the sandbox TMPDIR is %d bytes; the browser tier needs at most 62 bytes, or a short XDG_RUNTIME_DIR; set %s to a short directory",
			n, envScratchRoot)
	}
}

// sandbox is the isolated environment of one top-level test or subtest. Its scratch root holds the runtime, cache,
// configuration, home and temporary directories of every process that the suite starts. The root is created with
// os.MkdirTemp under WEBTILE_SCRAPE_E2E_ROOT, or under TMPDIR when that is unset, so the paths stay short.
type sandbox struct {
	bin      string
	root     string
	runDir   string // XDG_RUNTIME_DIR
	cacheDir string // XDG_CACHE_HOME
	homeDir  string
	confDir  string // XDG_CONFIG_HOME
	tmpDir   string // TMPDIR and GOTMPDIR
	procs    []*proc
	// listenAddrs are the TCP addresses of the daemons this suite started, including those that webtile-scrape mcp started.
	listenAddrs []string
}

// newSandbox creates the scratch root of one test and registers its cleanup. Cleanup stops the processes that the
// sandbox started, reports a browser of the root that is still running (browser runs only), kills the detached
// processes that name the root, and removes the root. It skips the test when the binary, the base directory or the socket
// path does not allow a run.
func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	bin := os.Getenv(envBinary)
	if bin == "" {
		t.Skipf("%s is not set: run make test-e2e, which builds the binary and sets it", envBinary)
	}
	if _, err := os.Stat(bin); err != nil { //nolint:gosec // G703: the binary that make test-e2e built, named by the environment.
		t.Fatalf("%s: %v", envBinary, err)
	}
	base := os.Getenv(envScratchRoot)
	if base == "" {
		base = os.Getenv("TMPDIR")
	}
	if base == "" {
		t.Skipf("TMPDIR is not set and %s is empty: the suite keeps its files under one of them, never under /tmp", envScratchRoot)
	}
	root, err := os.MkdirTemp(base, "rc")
	if err != nil {
		t.Fatalf("create the scratch root under %s: %v", base, err)
	}
	s := &sandbox{
		bin:      bin,
		root:     root,
		runDir:   filepath.Join(root, "r"),
		cacheDir: filepath.Join(root, "cache"),
		homeDir:  filepath.Join(root, "home"),
		confDir:  filepath.Join(root, "config"),
		tmpDir:   filepath.Join(root, "tmp"),
	}
	// Cleanups run last in first-registered order, so the root is removed after everything else.
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil { //nolint:gosec // G703: the scratch root this test created itself.
			t.Errorf("remove the scratch root: %v", err)
		}
	})
	t.Cleanup(func() { s.killStrays(t) })
	if browserTestsEnabled() {
		t.Cleanup(func() { s.assertNoBrowserLeft(t) })
	}
	t.Cleanup(func() { s.stopProcs(t) })

	if n := len(s.socketPath()); n >= maxSocketPath {
		t.Skipf("the Unix socket path would be %d bytes, the suite needs under %d: set TMPDIR to a shorter directory", n, maxSocketPath)
	}
	for _, dir := range []string{s.runDir, s.cacheDir, s.homeDir, s.confDir, s.tmpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	return s
}

// socketPath returns the Unix socket of the daemon that uses this sandbox's runtime directory.
func (s *sandbox) socketPath() string {
	return filepath.Join(s.runDir, "webtile", "scrape", "daemon.sock")
}

// env returns the environment of a process of the suite. It is the inherited environment without any WEBTILE_SCRAPE_*
// variable, with HOME, the XDG directories and TMPDIR pointing into the sandbox. allowPrivate sets
// WEBTILE_SCRAPE_ALLOW_PRIVATE=true, and WEBTILE_SCRAPE_BROWSER_BIN is passed through when the caller set it.
func (s *sandbox) env(allowPrivate bool) []string {
	sandboxed := map[string]bool{
		"HOME": true, "XDG_RUNTIME_DIR": true, "XDG_CACHE_HOME": true, "XDG_CONFIG_HOME": true,
		"TMPDIR": true, "GOTMPDIR": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "WEBTILE_SCRAPE_") || sandboxed[name] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+s.homeDir,
		"XDG_RUNTIME_DIR="+s.runDir,
		"XDG_CACHE_HOME="+s.cacheDir,
		"XDG_CONFIG_HOME="+s.confDir,
		"TMPDIR="+s.tmpDir,
		"GOTMPDIR="+s.tmpDir,
		"WEBTILE_SCRAPE_BROWSER_IDLE="+browserIdle,
	)
	if allowPrivate {
		env = append(env, "WEBTILE_SCRAPE_ALLOW_PRIVATE=true")
	}
	if bin := os.Getenv(envBrowserBin); bin != "" {
		env = append(env, envBrowserBin+"="+bin)
	}
	return env
}

// proc is a process that the suite started. A goroutine waits for it, so done is closed once it has exited.
type proc struct {
	name    string
	logPath string
	cmd     *exec.Cmd
	done    chan struct{}
}

// exited reports whether the process has exited.
func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// exitDescription describes how an exited process ended.
func (p *proc) exitDescription() string {
	return fmt.Sprintf("exit code %d", p.cmd.ProcessState.ExitCode())
}

// stop sends SIGTERM and waits for the process to exit. A process that is still running after terminateGrace is killed.
func (p *proc) stop() {
	if p.exited() {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(terminateGrace):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// launch starts cmd as a process of the suite. Its standard error goes to a log file in the root, and so does its
// standard output unless cmd sets one.
func (s *sandbox) launch(t testing.TB, name string, cmd *exec.Cmd) *proc {
	t.Helper()
	logPath := filepath.Join(s.root, fmt.Sprintf("%02d-%s.log", len(s.procs), name))
	logFile, err := os.Create(logPath) //nolint:gosec // G304: a log file in the scratch root that this suite names.
	if err != nil {
		t.Fatalf("create the log of %s: %v", name, err)
	}
	cmd.Stderr = logFile
	if cmd.Stdout == nil {
		cmd.Stdout = logFile
	}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start %s: %v", name, err)
	}
	_ = logFile.Close()
	p := &proc{name: name, logPath: logPath, cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	s.procs = append(s.procs, p)
	return p
}

// startServe starts "webtile-scrape serve" with args. allowPrivate sets WEBTILE_SCRAPE_ALLOW_PRIVATE=true for the daemon.
func (s *sandbox) startServe(t testing.TB, allowPrivate bool, args ...string) *proc {
	t.Helper()
	cmd := exec.Command(s.bin, append([]string{"serve"}, args...)...) //nolint:gosec // G204: the binary is the one that make test-e2e built.
	cmd.Env = s.env(allowPrivate)
	return s.launch(t, "serve", cmd)
}

// startTCPServe starts "webtile-scrape serve --listen <addr>" on a free loopback port and waits until its TCP liveness route
// answers. A daemon that exits at once, most likely because its port was taken between the probe and the bind, is
// started once more on another port.
func (s *sandbox) startTCPServe(t testing.TB, allowPrivate bool, extra ...string) (*proc, string) {
	t.Helper()
	client := tcpClient()
	for attempt := 1; ; attempt++ {
		addr := freeAddr(t)
		s.listenAddrs = append(s.listenAddrs, addr)
		p := s.startServe(t, allowPrivate, append([]string{"--listen", addr}, extra...)...)
		answered := eventually(startTimeout, func() bool {
			if p.exited() {
				return true
			}
			r, err := doRequest(t.Context(), client, http.MethodGet, "http://"+addr+tcpLivenessPath, nil, nil)
			return err == nil && r.status == http.StatusOK
		})
		if !p.exited() && answered {
			return p, addr
		}
		if !p.exited() {
			p.stop()
			t.Fatalf("serve on %s did not answer liveness within %s; log tail:\n%s", addr, startTimeout, tail(p.logPath))
		}
		if attempt == 2 {
			t.Fatalf("serve on %s exited twice (%s); log tail:\n%s", addr, p.exitDescription(), tail(p.logPath))
		}
	}
}

// awaitLive waits until the daemon p answers 200 on target through client. It fails the test when p exits first or
// when startTimeout passes.
func awaitLive(t testing.TB, p *proc, client *http.Client, target string) {
	t.Helper()
	answered := eventually(startTimeout, func() bool {
		if p.exited() {
			return true
		}
		r, err := doRequest(t.Context(), client, http.MethodGet, target, nil, nil)
		return err == nil && r.status == http.StatusOK
	})
	if p.exited() {
		t.Fatalf("%s exited before it answered (%s); log tail:\n%s", p.name, p.exitDescription(), tail(p.logPath))
	}
	if !answered {
		t.Fatalf("%s did not answer %s within %s; log tail:\n%s", p.name, target, startTimeout, tail(p.logPath))
	}
}

// cliResult is what one synchronous run of the binary printed and how it ended.
type cliResult struct {
	stdout string
	stderr string
	code   int
}

// runCLI runs the binary with args and env, waits for it, and returns its output and exit code. Each run is bounded by
// cliTimeout.
func (s *sandbox) runCLI(t testing.TB, env []string, args ...string) cliResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), cliTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, s.bin, args...) //nolint:gosec // G204: the binary is the one that make test-e2e built.
	cmd.Env = env
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = terminateGrace
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return cliResult{stdout: stdout.String(), stderr: stderr.String(), code: 0}
	case errors.As(err, &exitErr):
		return cliResult{stdout: stdout.String(), stderr: stderr.String(), code: exitErr.ExitCode()}
	default:
		t.Fatalf("run webtile-scrape %v: %v", args, err)
		return cliResult{}
	}
}

// mcpClient is one "webtile-scrape mcp" process, spoken to over its stdio pipes as JSON-RPC lines.
type mcpClient struct {
	proc  *proc
	stdin *os.File
	// lines carries the stdout lines of the process; readLines closes it at end of output.
	lines chan string
	// received holds every stdout line that this client has taken from lines, in order.
	received []string
	nextID   int
}

// startMCP starts "webtile-scrape mcp" with args and returns a client of its stdio.
func (s *sandbox) startMCP(t testing.TB, name string, env []string, args ...string) *mcpClient {
	t.Helper()
	inRead, inWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd := exec.Command(s.bin, append([]string{"mcp"}, args...)...) //nolint:gosec // G204: the binary is the one that make test-e2e built.
	cmd.Env = env
	cmd.Stdin = inRead
	cmd.Stdout = outWrite
	p := s.launch(t, name, cmd)
	// The child holds its own copies of the pipe ends now.
	_ = inRead.Close()
	_ = outWrite.Close()
	c := &mcpClient{proc: p, stdin: inWrite, lines: make(chan string, 1024)}
	go c.readLines(outRead)
	return c
}

// readLines forwards the lines that r delivers, then closes lines at end of output.
func (c *mcpClient) readLines(r *os.File) {
	defer close(c.lines)
	defer func() { _ = r.Close() }()
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			c.lines <- strings.TrimSuffix(line, "\n")
		}
		if err != nil {
			return
		}
	}
}

// write sends one JSON-RPC message, one line.
func (c *mcpClient) write(msg map[string]any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("encode %v: %w", msg["method"], err)
	}
	if _, err := c.stdin.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write to %s: %w", c.proc.name, err)
	}
	return nil
}

// call sends one JSON-RPC request and returns the response that carries its id. Lines that arrive before it are recorded.
func (c *mcpClient) call(method string, params any) (rpcMessage, error) {
	c.nextID++
	id := c.nextID
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return rpcMessage{}, err
	}
	timeout := time.NewTimer(callTimeout)
	defer timeout.Stop()
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				return rpcMessage{}, fmt.Errorf("%s closed its stdout before answering %s", c.proc.name, method)
			}
			c.received = append(c.received, line)
			var msg rpcMessage
			if json.Unmarshal([]byte(line), &msg) == nil && msg.ID != nil && *msg.ID == id {
				return msg, nil
			}
		case <-timeout.C:
			return rpcMessage{}, fmt.Errorf("%s gave no answer to %s within %s", c.proc.name, method, callTimeout)
		}
	}
}

// notify sends a JSON-RPC notification, which has no id and no answer.
func (c *mcpClient) notify(method string) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method})
}

// initialize performs the MCP handshake with protocol version 2025-06-18 and returns the initialize answer.
func (c *mcpClient) initialize() (rpcMessage, error) {
	msg, err := c.call("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "e2e", "version": "0"},
	})
	if err != nil {
		return rpcMessage{}, err
	}
	return msg, c.notify("notifications/initialized")
}

// finish ends the client's input and waits for its process. It returns the exit code, or -1 after the process had to
// be stopped. The stdout lines that were not read yet are recorded, so the JSON-RPC check sees all of them.
func (c *mcpClient) finish(t testing.TB) int {
	t.Helper()
	_ = c.stdin.Close()
	select {
	case <-c.proc.done:
	case <-time.After(terminateGrace):
		t.Errorf("%s did not exit within %s of its input ending", c.proc.name, terminateGrace)
		c.proc.stop()
		return -1
	}
	timeout := time.After(terminateGrace)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				return c.proc.cmd.ProcessState.ExitCode()
			}
			c.received = append(c.received, line)
		case <-timeout:
			t.Errorf("%s stdout did not end after the process exited", c.proc.name)
			return c.proc.cmd.ProcessState.ExitCode()
		}
	}
}

// rpcMessage is one JSON-RPC message from a server.
type rpcMessage struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// rpcError is the error object of a failed JSON-RPC request.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// contentItem is one item of the content of a tool result.
type contentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// toolReply is the result of one tools/call request. keys holds the top-level keys of the result object.
type toolReply struct {
	isError bool
	content []contentItem
	keys    map[string]json.RawMessage
}

// text returns the text of the first content item, or "" when there is none.
func (r toolReply) text() string {
	if len(r.content) == 0 {
		return ""
	}
	return r.content[0].Text
}

// callTool calls the tool name with args and returns its result.
func callTool(c *mcpClient, name string, args any) (toolReply, error) {
	msg, err := c.call("tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return toolReply{}, err
	}
	if msg.Error != nil {
		return toolReply{}, fmt.Errorf("%s: json-rpc error %d: %s", name, msg.Error.Code, msg.Error.Message)
	}
	var result struct {
		IsError bool          `json:"isError"`
		Content []contentItem `json:"content"`
	}
	if err := json.Unmarshal(msg.Result, &result); err != nil {
		return toolReply{}, fmt.Errorf("decode the %s result: %w", name, err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(msg.Result, &keys); err != nil {
		return toolReply{}, fmt.Errorf("decode the keys of the %s result: %w", name, err)
	}
	return toolReply{isError: result.IsError, content: result.Content, keys: keys}, nil
}

// unixClient returns an HTTP client that reaches the daemon through the sandbox socket.
func (s *sandbox) unixClient() *http.Client {
	socket := s.socketPath()
	return newHTTPClient(func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	})
}

// tcpClient returns an HTTP client that uses ordinary TCP.
func tcpClient() *http.Client {
	return newHTTPClient(nil)
}

// newHTTPClient returns a client that opens a new connection per request and dials with dial when it is not nil. It
// never uses a proxy from the environment.
func newHTTPClient(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	tr := &http.Transport{DisableKeepAlives: true}
	if dial != nil {
		tr.DialContext = dial
	}
	return &http.Client{Transport: tr}
}

// reply is one HTTP answer: its status, its header and its whole body.
type reply struct {
	status int
	header http.Header
	body   []byte
}

// doRequest sends one request and returns the answer. A body that is not nil is encoded as JSON. A Host entry of headers
// sets the request's Host field, and the other entries set header fields.
func doRequest(ctx context.Context, client *http.Client, method, target string, body any, headers map[string]string) (reply, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return reply{}, fmt.Errorf("encode the body of %s %s: %w", method, target, err)
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return reply{}, fmt.Errorf("build %s %s: %w", method, target, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		if name == "Host" {
			req.Host = value
			continue
		}
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return reply{}, fmt.Errorf("%s %s: %w", method, target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, fmt.Errorf("read the answer of %s %s: %w", method, target, err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: data}, nil
}

// request is doRequest for the test goroutine: a transport failure fails the test.
func request(t testing.TB, client *http.Client, method, target string, body any, headers map[string]string) reply {
	t.Helper()
	r, err := doRequest(t.Context(), client, method, target, body, headers)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return r
}

// expectStatus reports an unexpected HTTP status.
func expectStatus(t testing.TB, r reply, want int) {
	t.Helper()
	if r.status != want {
		t.Errorf("status %d, want %d; body: %s", r.status, want, clip(r.body))
	}
}

// expectError checks the status and the code of a failed REST answer, whose body is the error object.
func expectError(t testing.TB, r reply, status int, code string) {
	t.Helper()
	expectStatus(t, r, status)
	var e wireError
	if !decodeJSON(t, r.body, &e) {
		return
	}
	if e.Code != code {
		t.Errorf("error code %q, want %q; body: %s", e.Code, code, clip(r.body))
	}
}

// decodeJSON decodes body into v and reports whether that worked. A failure is reported on t.
func decodeJSON(t testing.TB, body []byte, v any) bool {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Errorf("decode %T from %s: %v", v, clip(body), err)
		return false
	}
	return true
}

// clip shortens a body for a failure message.
func clip(body []byte) string {
	const limit = 300
	if len(body) > limit {
		return string(body[:limit]) + "..."
	}
	return string(body)
}

// wireError is the error body of every failed REST request.
type wireError struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// wireHealth is the liveness answer.
type wireHealth struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// wireScrape is the success answer of POST /v1/scrape.
type wireScrape struct {
	Success bool `json:"success"`
	Data    struct {
		Markdown string `json:"markdown"`
		Metadata struct {
			Engine    string `json:"engine"`
			Escalated bool   `json:"escalated"`
		} `json:"metadata"`
	} `json:"data"`
}

// wireBatch is the answer of POST /v1/batch and of the scrape_batch tool.
type wireBatch struct {
	Summary struct {
		Total     int `json:"total"`
		Succeeded int `json:"succeeded"`
		Blocked   int `json:"blocked"`
		Failed    int `json:"failed"`
	} `json:"summary"`
	Results []struct {
		URL       string `json:"url"`
		Success   bool   `json:"success"`
		ErrorCode string `json:"errorCode"`
	} `json:"results"`
}

// freeAddr returns a loopback address whose port nothing listens on: it binds 127.0.0.1:0, reads the port and closes
// the listener.
func freeAddr(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick a free port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release the free port: %v", err)
	}
	return addr
}

// eventually polls cond until it returns true or timeout passes, and reports whether cond became true.
func eventually(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(pollInterval)
	}
}

// tail returns the last logTailBytes of the file at path, for a failure message.
func tail(path string) string {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the log file is one that this suite created in its scratch root.
	if err != nil {
		return fmt.Sprintf("(unreadable: %v)", err)
	}
	if len(data) > logTailBytes {
		data = data[len(data)-logTailBytes:]
	}
	return string(data)
}

// processEntry is one line of ps: the process id and its command line.
type processEntry struct {
	pid  int
	args string
}

// listProcesses returns the running processes from ps.
func listProcesses(t testing.TB) []processEntry {
	t.Helper()
	out, err := exec.Command("ps", "-eo", "pid,args").Output()
	if err != nil {
		t.Fatalf("list processes with ps: %v", err)
	}
	var procs []processEntry
	for _, line := range strings.Split(string(out), "\n") {
		pidText, args, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found {
			continue
		}
		pid, err := strconv.Atoi(pidText)
		if err != nil {
			continue // the header line
		}
		procs = append(procs, processEntry{pid: pid, args: strings.TrimSpace(args)})
	}
	return procs
}

// processesMatching returns the ids of the processes whose command line match accepts.
func processesMatching(t testing.TB, match func(args string) bool) []int {
	t.Helper()
	var pids []int
	for _, p := range listProcesses(t) {
		if match(p.args) {
			pids = append(pids, p.pid)
		}
	}
	return pids
}

// autoStartedDaemons returns the daemons that webtile-scrape mcp started on this sandbox's Unix socket.
func (s *sandbox) autoStartedDaemons(t testing.TB) []int {
	t.Helper()
	return processesMatching(t, func(args string) bool {
		return strings.Contains(args, "serve --auto-started") && strings.Contains(args, s.socketPath())
	})
}

// daemonsOnListen returns the auto-started daemons whose command line has "--listen <addr>" as separate arguments.
func daemonsOnListen(t testing.TB, addr string) []int {
	t.Helper()
	return processesMatching(t, func(args string) bool {
		if !strings.Contains(args, "serve --auto-started") {
			return false
		}
		fields := strings.Fields(args)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "--listen" && fields[i+1] == addr {
				return true
			}
		}
		return false
	})
}

// browsers returns the main Chromium processes of this sandbox: a command line that names the root and the
// remote-debugging pipe, without a --type= helper and without the bash wrapper of the browser binary.
func (s *sandbox) browsers(t testing.TB) []int {
	t.Helper()
	return processesMatching(t, func(args string) bool {
		return strings.Contains(args, s.root+"/") &&
			strings.Contains(args, "--remote-debugging-pipe") &&
			!strings.Contains(args, "--type=") &&
			!strings.Contains(args, "/bin/bash")
	})
}

// strayPIDs returns the processes that belong to this sandbox without being its children: every process whose command
// line names the root, and the daemons that webtile-scrape mcp started on the TCP addresses of this sandbox.
func (s *sandbox) strayPIDs(t testing.TB) []int {
	t.Helper()
	pids := processesMatching(t, func(args string) bool { return strings.Contains(args, s.root+"/") })
	for _, addr := range s.listenAddrs {
		pids = append(pids, daemonsOnListen(t, addr)...)
	}
	return pids
}

// stopProcs stops the processes that the sandbox started, last started first. When the test failed, it reports the
// tail of each log.
func (s *sandbox) stopProcs(t testing.TB) {
	t.Helper()
	for i := len(s.procs) - 1; i >= 0; i-- {
		p := s.procs[i]
		p.stop()
		if t.Failed() {
			t.Logf("%s log tail:\n%s", p.name, tail(p.logPath))
		}
	}
}

// killStrays ends the stray processes of the sandbox (see strayPIDs) with SIGTERM, and with SIGKILL when they are still
// running after terminateGrace.
func (s *sandbox) killStrays(t testing.TB) {
	t.Helper()
	for _, pid := range s.strayPIDs(t) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	if eventually(terminateGrace, func() bool { return len(s.strayPIDs(t)) == 0 }) {
		return
	}
	for _, pid := range s.strayPIDs(t) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if !eventually(terminateGrace, func() bool { return len(s.strayPIDs(t)) == 0 }) {
		t.Errorf("processes of the scratch root survived SIGKILL: %v", s.strayPIDs(t))
	}
}

// assertNoBrowserLeft reports a browser of the scratch root that is still running after the suite's processes stopped.
func (s *sandbox) assertNoBrowserLeft(t testing.TB) {
	t.Helper()
	if eventually(terminateGrace, func() bool { return len(s.browsers(t)) == 0 }) {
		return
	}
	t.Errorf("a browser of the scratch root is still running: pids %v", s.browsers(t))
}

// fixture is the loopback web server that the suite scrapes.
type fixture struct {
	// base is the URL of the server, "http://127.0.0.1:<port>".
	base string
	// port is the server's port.
	port string
}

// Fixture pages. The static page links to the other page, the spa page renders with app.js after 200 ms, and the sitemap
// names the static page with the port of the server.
const (
	fixtureHTML = "text/html; charset=utf-8"
	staticPage  = "<html><head><title>Static Page</title></head><body><main><h1>Static heading</h1><p>Hello from the static fixture, with enough words to look like a real article body for readability.</p><a href='/other.html'>other</a></main></body></html>"
	otherPage   = "<html><head><title>Other</title></head><body><h1>Other</h1><p>Other page.</p></body></html>"
	spaPage     = "<html><head><title>SPA</title></head><body><div id='root'></div><script src='/app.js'></script></body></html>"
	appScript   = "setTimeout(function(){document.getElementById('root').innerHTML='<main><h1>Rendered by script</h1><p>This paragraph only exists after JavaScript ran in the browser tier, and it is long enough to count as content.</p></main>';},200);"
	sitemapXML  = "<urlset xmlns='http://www.sitemaps.org/schemas/sitemap/0.9'><url><loc>%s/static.html</loc></url></urlset>"
)

// newFixture starts the fixture server on 127.0.0.1 and registers its shutdown.
func newFixture(t testing.TB) fixture {
	t.Helper()
	var base string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType, body, ok := fixturePage(base, r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	base = "http://" + srv.Listener.Addr().String()
	srv.Start()
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("fixture address: %v", err)
	}
	return fixture{base: base, port: port}
}

// fixturePage returns the content type and body of the fixture page at path, and whether there is one.
func fixturePage(base, path string) (contentType, body string, ok bool) {
	switch path {
	case "/static.html":
		return fixtureHTML, staticPage, true
	case "/other.html":
		return fixtureHTML, otherPage, true
	case "/spa.html":
		return fixtureHTML, spaPage, true
	case "/app.js":
		return "text/javascript; charset=utf-8", appScript, true
	case "/sitemap.xml":
		return "application/xml; charset=utf-8", fmt.Sprintf(sitemapXML, base), true
	}
	return "", "", false
}
