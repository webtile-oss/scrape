package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/browser"
	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/harnesscan"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/scheduler"
	"github.com/webtile-oss/scrape/internal/service"
	"github.com/webtile-oss/scrape/internal/updatecheck"
	"github.com/webtile-oss/scrape/internal/version"
)

// checkStatus is the outcome of one doctor check, printed as the first word of its line.
type checkStatus string

// Doctor check outcomes. Only a FAIL makes the command exit 1.
const (
	statusOK   checkStatus = "OK"
	statusWarn checkStatus = "WARN"
	statusFail checkStatus = "FAIL"
)

// checkResult is one line of doctor output.
type checkResult struct {
	status checkStatus
	label  string
	detail string
}

// doctorHost supplies the host facts that the doctor checks read. defaultDoctorHost returns the real host.
type doctorHost struct {
	goVersion  string
	goos       string
	goarch     string
	gomaxprocs int
	// euid is the effective user ID of the process, as os.Geteuid reports it. Zero is root.
	euid int
	// getenv reads an environment variable, as os.Getenv does.
	getenv func(string) string
	// memoryLimit returns the current soft Go memory limit in bytes, as debug.SetMemoryLimit(-1) reports it. The doctor
	// reads it only when GOMEMLIMIT is set, because the runtime has then applied that value.
	memoryLimit func() int64
	// memory returns the host available-memory reading in bytes and whether it is known.
	memory func() (uint64, bool)
	// findBrowser resolves the Chrome or Chromium binary for the explicit path, as browser.FindBinary does.
	findBrowser func(explicit string) (string, error)
	// browserVersion runs the binary at path with --version and returns the engine version it reports.
	browserVersion func(path string) (string, error)
	// browserInstallVersion returns the version that the install folder of the browser at path names, without running it.
	// It is consulted on Windows only. Tests replace it.
	browserInstallVersion func(path string) (string, bool)
	// lookPath resolves a command name on PATH.
	lookPath func(file string) (string, error)
	// isBlockedIP reports whether an address is rejected by the SSRF guard.
	isBlockedIP func(netip.Addr) bool
	// daemonProbe returns the daemon that answers on the default Unix socket or TCP address, as probeDaemon does. Tests
	// replace it, so the daemon check does not depend on what runs on the machine.
	daemonProbe func() (daemonAnswer, bool)
	// egressProbe probes the configured outbound egress route. Defaults to probeEgress.
	egressProbe func(context.Context, config.Config) egressProbeResult
	// daemonInspect reports the running daemon's version decision. Nil skips that part of the daemon check.
	daemonInspect func() daemon.Status
	// mcpStart starts "<binary> mcp" as a harness does and calls a tool that needs the daemon. Nil skips the mcp check.
	mcpStart func() (int, error)
	// harnessScan reads the configuration of the agent tools, with no subprocess and no write. Nil skips the harness lines.
	harnessScan func() harnesscan.Result
}

// defaultDoctorHost returns a doctorHost backed by the real host.
func defaultDoctorHost() doctorHost {
	env := browser.DefaultEnv()
	return doctorHost{
		goVersion:  runtime.Version(),
		goos:       runtime.GOOS,
		goarch:     runtime.GOARCH,
		gomaxprocs: runtime.GOMAXPROCS(0),
		euid:       os.Geteuid(),
		getenv:     os.Getenv,
		memoryLimit: func() int64 {
			return debug.SetMemoryLimit(-1)
		},
		memory: scheduler.MemoryReading,
		findBrowser: func(explicit string) (string, error) {
			return browser.FindBinary(explicit, env)
		},
		browserVersion:        queryBrowserVersion,
		browserInstallVersion: installedBrowserVersion,
		lookPath:              exec.LookPath,
		isBlockedIP:           netutil.IsBlockedIP,
		daemonProbe:           probeDaemon,
		egressProbe:           probeEgress,
		daemonInspect:         inspectDefaultDaemon,
		mcpStart:              checkMCPStart,
		harnessScan: func() harnesscan.Result {
			return harnesscan.Scan(setupProduct(), harnesscan.DefaultEnv())
		},
	}
}

// Doctor check messages that name a missing dependency and the consequence of its absence.
const (
	browserMissingDetail = "not found: JavaScript-rendered pages cannot be rendered; install Chrome/Chromium or set --browser-bin"
	pdftotextMissing     = "not found: PDF extraction uses a best-effort pure-Go fallback; install poppler-utils for hostile input"
)

// Daemon check's message for a daemon that is not running, and runtime memory limit env var.
const (
	daemonNotRunning  = "not running (webtile-scrape mcp starts one on demand)"
	gomemlimitEnvName = "GOMEMLIMIT"
)

// Daemon check settings. The check only connects to the daemon; it never starts one.
const (
	// daemonProbeTimeout bounds one liveness probe, so a listener that accepts and never answers cannot stall doctor.
	daemonProbeTimeout = 500 * time.Millisecond
	// daemonTCPAddress is the loopback address of the daemon's TCP listener by default.
	daemonTCPAddress = "127.0.0.1:4242"
	// daemonLivenessPath is the route that every daemon probe calls.
	daemonLivenessPath = "/health/liveness"
	// daemonReadinessPath is the route queried after liveness to inspect the running daemon's egress mode.
	daemonReadinessPath = "/health/readiness"
	// daemonProbeBodyBytes caps the liveness body that the probe reads for the version.
	daemonProbeBodyBytes = 4 << 10
	// daemonProbeHost is the request host of a probe over the Unix socket. A socket has no host name, so the URL carries
	// this one.
	daemonProbeHost = "webtile-scrape"
)

// daemonAnswer is a running daemon: the version that it reports, the socket path or TCP address that answered,
// and its reported egress mode when readiness answered 200.
type daemonAnswer struct {
	version    string
	where      string
	egressMode string
}

// browserVersionTimeout bounds the "<binary> --version" run that reads the browser engine version.
const browserVersionTimeout = 5 * time.Second

// browserVersionWaitDelay bounds how long the run waits for its output pipe after the process is killed at the timeout,
// so a helper process that inherited the pipe cannot extend the check.
const browserVersionWaitDelay = time.Second

// errEmptyVersion reports that a browser binary ran but printed no version line.
var errEmptyVersion = errors.New("printed no version")

// ssrfBlockedAddrs must be rejected by the SSRF guard. ssrfAllowedAddrs must pass it.
var (
	ssrfBlockedAddrs = []string{"127.0.0.1", "169.254.169.254", "::1", "::ffff:10.0.0.1"}
	ssrfAllowedAddrs = []string{"8.8.8.8"}
)

// runDoctor implements "webtile-scrape doctor [flags]" and returns the process exit code.
func runDoctor(args []string, stdout, stderr io.Writer) int {
	return runDoctorWith(args, defaultDoctorHost(), stdout, stderr)
}

// runDoctorWith runs the doctor checks against host and returns the process exit code: 0 when no check fails, 1 when
// one does, and 2 for invalid arguments or configuration.
//
// Settings resolve as flags over WEBTILE_SCRAPE_* environment variables over built-in defaults.
func runDoctorWith(args []string, host doctorHost, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webtile-scrape doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage:")
		_, _ = fmt.Fprintln(stderr, "  webtile-scrape doctor [flags]")
		_, _ = fmt.Fprintln(stderr)
		_, _ = fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}
	shared := bindGlobalFlags(fs)
	skipMCP := fs.Bool("skip-mcp", false, "do not start \"webtile-scrape mcp\" to check that it serves tools (that check can start or replace the daemon)")
	asJSON := fs.Bool("json", false, "print the checks and the harness scan as JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: doctor takes no positional arguments")
		return exitUsage
	}

	cfg, err := shared.resolve(fs, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}

	if *skipMCP {
		host.mcpStart = nil
	}
	results := doctorChecks(cfg, host)
	var scan *harnesscan.Result
	if host.harnessScan != nil {
		res := host.harnessScan()
		scan = &res
		results = append(results, harnessChecks(res)...)
	}
	failed := false
	for _, r := range results {
		if r.status == statusFail {
			failed = true
		}
	}
	if *asJSON {
		if err := writeDoctorJSON(stdout, results, scan); err != nil {
			_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
			return exitFailure
		}
	} else {
		for _, r := range results {
			_, _ = fmt.Fprintf(stdout, "%s %s: %s\n", r.status, r.label, r.detail)
		}
	}
	if failed {
		return exitFailure
	}
	return exitOK
}

// doctorChecks runs every doctor check for cfg against host, in output order.
func doctorChecks(cfg config.Config, host doctorHost) []checkResult {
	daemonAns, daemonUp := host.daemonProbe()
	results := []checkResult{
		checkGoRuntime(cfg, host),
		checkHostMemory(cfg, host),
		checkBrowserBinary(cfg, host),
		checkPDFTotext(host),
		checkSSRFGuard(host),
		checkAllowPrivate(cfg),
		checkEgress(cfg, host, daemonAns, daemonUp),
	}
	if root, ok := checkBrowserRoot(cfg, host); ok {
		results = append(results, root)
	}
	daemonResult, mcpResult := checkDaemonAndMCP(daemonAns, daemonUp, host)
	results = append(results, daemonResult)
	if mcpResult != nil {
		results = append(results, *mcpResult)
	}
	return append(results, checkUpdateCheck(cfg))
}

// checkDaemonAndMCP reports the running daemon, including the version decision when host can inspect it, and then the mcp
// start check. An outdated auto-started daemon fails until the mcp check replaces it; a kept daemon only warns.
func checkDaemonAndMCP(answer daemonAnswer, up bool, host doctorHost) (checkResult, *checkResult) {
	result := checkDaemon(answer, up)
	var before daemon.Status
	if up && host.daemonInspect != nil {
		before = host.daemonInspect()
		result = checkDaemonStatus(before, result)
	}
	if host.mcpStart == nil {
		return result, nil
	}
	tools, err := host.mcpStart()
	if err != nil {
		mcpResult := checkResult{status: statusFail, label: "mcp", detail: fmt.Sprintf("\"webtile-scrape mcp\" did not serve tools: %v", err)}
		return result, &mcpResult
	}
	mcpResult := checkResult{status: statusOK, label: "mcp", detail: fmt.Sprintf("\"webtile-scrape mcp\" started and served %d tools", tools)}
	if before.Action == daemon.ActionReplace && host.daemonInspect != nil {
		if after := host.daemonInspect(); after.Running && after.Action != daemon.ActionReplace && after.Version != before.Version {
			result = checkResult{status: statusOK, label: "daemon", detail: fmt.Sprintf("replaced outdated version %s; now running version %s at %s", before.Version, after.Version, after.Endpoint)}
		}
	}
	return result, &mcpResult
}

// checkDaemonStatus turns the version decision for a running daemon into a check result; fallback is used when the
// daemon has no version difference.
func checkDaemonStatus(st daemon.Status, fallback checkResult) checkResult {
	switch {
	case !st.Running || st.Warning == "":
		return fallback
	case st.Action == daemon.ActionReplace:
		return checkResult{status: statusFail, label: "daemon", detail: fmt.Sprintf("%s (%s)", st.Warning, st.Endpoint)}
	default:
		return checkResult{status: statusWarn, label: "daemon", detail: fmt.Sprintf("%s (%s)", st.Warning, st.Endpoint)}
	}
}

// checkUpdateCheck reports whether the daily release check is on and where that is set, and when it last checked. It never
// fails, because the check is optional. Only a setting file that cannot be read is a WARN.
func checkUpdateCheck(cfg config.Config) checkResult {
	const label = "update check"
	paths, err := releaseCheckPaths()
	if err != nil {
		return checkResult{status: statusWarn, label: label, detail: "the user directories are unknown: " + err.Error()}
	}
	state, err := updatecheck.Resolve(cfg.UpdateCheck, paths.Setting)
	if err != nil {
		return checkResult{status: statusWarn, label: label, detail: err.Error()}
	}
	onOff := "off"
	if state.On {
		onOff = "on"
	}
	last := "never checked"
	cache, found, err := updatecheck.ReadCache(paths.Cache)
	switch {
	case err != nil:
		last = "the cache cannot be read: " + err.Error()
	case found:
		last = fmt.Sprintf("last checked %s, latest %s", cache.CheckedAt.UTC().Format(time.RFC3339), strings.TrimPrefix(cache.Latest, "v"))
	}
	result := checkResult{status: statusOK, label: label, detail: onOff + ", " + describeUpdateCheckSource(state) + "; " + last}
	if found && updatecheck.UpdateAvailable(doctorVersion, cache.Latest) {
		result.status = statusWarn
		result.detail += "; an update with bug fixes and new features is available: run webtile-scrape update"
	}
	return result
}

// doctorVersion is the version that checkUpdateCheck compares with the latest release. A test replaces it.
var doctorVersion = version.Version

// describeUpdateCheckSource names where the update check state is set.
func describeUpdateCheckSource(state updatecheck.State) string {
	switch state.Source {
	case updatecheck.EnvVar:
		return "set by " + updatecheck.EnvVar
	case updatecheck.SourceFile:
		return "set in the setting file"
	default:
		return "not set (default)"
	}
}

// effectiveMemoryLimit returns the soft Go memory limit that a scrape run applies for cfg, following
// app.ApplyRuntimeLimits: an explicit limit wins, then a non-empty GOMEMLIMIT, which the runtime has already applied, and
// otherwise the configured default.
func effectiveMemoryLimit(cfg config.Config, host doctorHost) int64 {
	if !cfg.GoMemLimitExplicit && host.getenv(gomemlimitEnvName) != "" {
		return host.memoryLimit()
	}
	return cfg.GoMemLimit
}

// checkGoRuntime reports the Go version, platform, scheduler parallelism, and the effective soft memory limit. The limit
// is "none" only when GOMEMLIMIT is set and the runtime reports no limit.
func checkGoRuntime(cfg config.Config, host doctorHost) checkResult {
	limit := "none"
	if n := effectiveMemoryLimit(cfg, host); n != math.MaxInt64 {
		limit = strconv.FormatInt(n, 10)
	}
	return checkResult{
		status: statusOK,
		label:  "go runtime",
		detail: fmt.Sprintf("%s %s/%s, GOMAXPROCS %d, memory limit %s", host.goVersion, host.goos, host.goarch, host.gomaxprocs, limit),
	}
}

// checkHostMemory reports the host available memory. It warns when the reading is unknown or below the configured floor.
func checkHostMemory(cfg config.Config, host doctorHost) checkResult {
	const label = "host memory"
	bytes, ok := host.memory()
	if !ok {
		return checkResult{
			status: statusWarn,
			label:  label,
			detail: "unknown; browser tabs are not gated by available memory",
		}
	}
	floor := uint64(cfg.MinFreeRAMMB) << 20 //nolint:gosec // G115: Validate bounds MinFreeRAMMB to 0..65536.
	if bytes < floor {
		return checkResult{
			status: statusWarn,
			label:  label,
			detail: fmt.Sprintf("%d MiB available, below the %d MiB floor (--min-free-ram-mb)", bytes>>20, cfg.MinFreeRAMMB),
		}
	}
	return checkResult{status: statusOK, label: label, detail: fmt.Sprintf("%d MiB available", bytes>>20)}
}

// checkBrowserBinary reports the Chrome or Chromium binary that browser tabs would launch, and the engine version it
// reports. A binary that is found but cannot report a version is a WARN, except on Windows, where Chrome and Edge print no
// version to the console: there the version comes from the install folder, and when that names none, the check is OK
// without a version.
func checkBrowserBinary(cfg config.Config, host doctorHost) checkResult {
	const label = "browser binary"
	path, err := host.findBrowser(cfg.BrowserBin)
	if err != nil {
		return checkResult{status: statusWarn, label: label, detail: browserMissingDetail}
	}
	version, found := "", false
	if host.goos == "windows" {
		version, found = host.browserInstallVersion(path)
	}
	if !found {
		version, err = host.browserVersion(path)
		if err != nil {
			if host.goos != "windows" {
				return checkResult{status: statusWarn, label: label, detail: fmt.Sprintf("%s exists but could not be queried for its version: %v", path, err)}
			}
			version = "version not reported on Windows"
		}
	}
	detail := fmt.Sprintf("%s at %s", version, path)
	if !browser.IsHeadlessShell(path) {
		detail += " (desktop browser; chrome-headless-shell uses less RAM)"
	}
	return checkResult{status: statusOK, label: label, detail: detail}
}

// checkBrowserRoot returns a WARN on Linux when the process runs as root and no-sandbox is not configured: Chromium refuses
// to start as root without --no-sandbox, so every browser render would fail. It reports false on other systems and when the
// sandbox is configured.
func checkBrowserRoot(cfg config.Config, host doctorHost) (checkResult, bool) {
	const label = "browser sandbox"
	if host.goos != "linux" || host.euid != 0 || cfg.BrowserNoSandbox {
		return checkResult{}, false
	}
	return checkResult{status: statusWarn, label: label, detail: "running as root: Chromium refuses to start as root without --browser-no-sandbox (set it only in an isolated container)"}, true
}

// queryBrowserVersion runs path with --version, waits at most browserVersionTimeout, and returns the first line of the
// output. It fails when the run fails or times out, and when the output is empty.
func queryBrowserVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), browserVersionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.WaitDelay = browserVersionWaitDelay
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("no answer within %s: %w", browserVersionTimeout, ctx.Err())
		}
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return "", errEmptyVersion
	}
	return line, nil
}

// checkPDFTotext reports the pdftotext binary that PDF extraction prefers.
func checkPDFTotext(host doctorHost) checkResult {
	const label = "pdftotext"
	path, err := host.lookPath("pdftotext")
	if err != nil {
		return checkResult{status: statusWarn, label: label, detail: pdftotextMissing}
	}
	return checkResult{status: statusOK, label: label, detail: path}
}

// checkSSRFGuard runs the SSRF guard against fixed addresses. It fails when a blocked address passes or a public
// address is rejected.
func checkSSRFGuard(host doctorHost) checkResult {
	const label = "SSRF guard"
	for _, s := range ssrfBlockedAddrs {
		if !host.isBlockedIP(netip.MustParseAddr(s)) {
			return checkResult{status: statusFail, label: label, detail: s + " must be blocked"}
		}
	}
	for _, s := range ssrfAllowedAddrs {
		if host.isBlockedIP(netip.MustParseAddr(s)) {
			return checkResult{status: statusFail, label: label, detail: s + " must be allowed"}
		}
	}
	return checkResult{status: statusOK, label: label, detail: "self-test passed: private, loopback, and link-local targets are blocked"}
}

// checkDaemon formats the result of probing the default Unix socket or TCP address. A daemon that
// is not running is OK: webtile-scrape mcp starts one on demand. The check never changes the exit code.
func checkDaemon(answer daemonAnswer, ok bool) checkResult {
	const label = "daemon"
	if !ok {
		return checkResult{status: statusOK, label: label, detail: daemonNotRunning}
	}
	return checkResult{status: statusOK, label: label, detail: fmt.Sprintf("running, version %s at %s", answer.version, answer.where)}
}

// probeDaemon returns the daemon that answers GET /health/liveness (and optionally GET /health/readiness) on the
// default Unix socket or, failing that, on the default TCP address. It only connects to them: it never starts a
// daemon, and it reads or writes no file.
func probeDaemon() (daemonAnswer, bool) {
	if socket := daemon.DefaultSocketPath(); socket != "" {
		if version, egressMode, ok := probeDaemonAt(socket, ""); ok {
			return daemonAnswer{version: version, where: socket, egressMode: egressMode}, true
		}
	}
	if version, egressMode, ok := probeDaemonAt("", daemonTCPAddress); ok {
		return daemonAnswer{version: version, where: daemonTCPAddress, egressMode: egressMode}, true
	}
	return daemonAnswer{}, false
}

// probeDaemonAt returns the version in the liveness answer of a daemon, the egressMode from /health/readiness
// when it answers 200 (empty otherwise, e.g. 401 on an auth-protected listener), and whether liveness answered 200
// within daemonProbeTimeout. The request goes to the Unix socket at socket when socket is not empty, and to addr
// otherwise. The connection is closed when the probe returns, and the transport uses no proxy from the environment.
func probeDaemonAt(socket, addr string) (string, string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), daemonProbeTimeout)
	defer cancel()
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	target := "http://" + addr
	if socket != "" {
		target = "http://" + daemonProbeHost
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		}
	}
	httpClient := &http.Client{Transport: transport}
	var answer service.Health
	status, err := probeDaemonJSON(ctx, httpClient, target+daemonLivenessPath, &answer)
	if err != nil || status != http.StatusOK {
		return "", "", false
	}
	var ready struct {
		EgressMode string `json:"egressMode"`
	}
	var egressMode string
	if rStatus, rErr := probeDaemonJSON(ctx, httpClient, target+daemonReadinessPath, &ready); rErr == nil && rStatus == http.StatusOK {
		egressMode = ready.EgressMode
	}
	return answer.Version, egressMode, true
}

func probeDaemonJSON(ctx context.Context, c *http.Client, target string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	// A 200 answer with an unreadable body still means a running daemon; only its fields stay empty.
	_ = json.NewDecoder(io.LimitReader(resp.Body, daemonProbeBodyBytes)).Decode(out)
	return resp.StatusCode, nil
}

// checkAllowPrivate warns when --allow-private (or WEBTILE_SCRAPE_ALLOW_PRIVATE) lets private targets through.
func checkAllowPrivate(cfg config.Config) checkResult {
	const label = "allow-private"
	if cfg.AllowPrivate {
		return checkResult{status: statusWarn, label: label, detail: "private targets are allowed"}
	}
	return checkResult{status: statusOK, label: label, detail: "private targets are blocked"}
}

// checkEgress checks the configured egress mode using the running daemon's readiness when available,
// or the shared egress probe helper otherwise. When a daemon already holds a WireGuard tunnel, doctor
// avoids opening a duplicate tunnel with the same key.
func checkEgress(cfg config.Config, host doctorHost, daemonAns daemonAnswer, daemonUp bool) checkResult {
	const label = "egress"
	if daemonUp {
		switch {
		case daemonAns.egressMode == config.EgressWireGuard:
			return checkResult{status: statusOK, label: label, detail: "wireguard (served by the running daemon)"}
		case daemonAns.egressMode == config.EgressDirect && cfg.Egress == config.EgressWireGuard:
			return checkResult{status: statusWarn, label: label, detail: "the running daemon uses direct, this configuration says wireguard"}
		}
	}
	probe := host.egressProbe
	if probe == nil {
		probe = probeEgress
	}
	res := probe(context.Background(), cfg)
	if res.Mode != config.EgressWireGuard {
		return checkResult{status: statusOK, label: label, detail: "direct (host network)"}
	}
	if res.OK {
		detail := "wireguard handshake " + res.Handshake
		if res.Endpoint != "" {
			detail += " via " + res.Endpoint
		}
		return checkResult{status: statusOK, label: label, detail: detail}
	}
	if res.TimedOut {
		detail := "wireguard handshake timed out (handshake: none)"
		if res.Endpoint != "" {
			detail = fmt.Sprintf("wireguard handshake timed out for %s (handshake: none)", res.Endpoint)
		}
		return checkResult{status: statusWarn, label: label, detail: detail}
	}
	reason := res.Error
	if reason == "" {
		reason = strings.TrimPrefix(res.Permissions, "fail ")
		reason = strings.TrimPrefix(reason, "(")
		reason = strings.TrimSuffix(reason, ")")
	}
	if reason == "" {
		reason = "tunnel probe failed"
	}
	return checkResult{status: statusFail, label: label, detail: "wireguard: " + reason}
}
