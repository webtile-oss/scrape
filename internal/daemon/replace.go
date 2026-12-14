package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/update"
)

// shutdownPath is the route that asks a daemon to exit gracefully; earlier builds do not have it.
const shutdownPath = "/v1/daemon/shutdown"

// Timeouts for stopping a daemon. stopGraceTimeout covers the daemon's 15 second drain plus margin.
var (
	stopGraceTimeout = defaultDrainTimeout + 5*time.Second
	stopKillTimeout  = 3 * time.Second
	stopPollInterval = 25 * time.Millisecond
	// requestTimeout bounds the shutdown request itself.
	requestTimeout = 2 * time.Second
)

// Live is what a daemon reports on its liveness route.
type Live struct {
	Version string `json:"version"`
	// AutoStarted is reported by daemons that know it; earlier builds leave it false.
	AutoStarted bool `json:"autoStarted"`
}

// VersionAction classifies a running daemon's version against this binary's.
type VersionAction int

const (
	// VersionMatch means the daemon runs the same version as this binary.
	VersionMatch VersionAction = iota
	// VersionTolerate means this binary is a development build, so it accepts whatever runs.
	VersionTolerate
	// VersionOutdated means the daemon runs an older release or an unreleased build.
	VersionOutdated
	// VersionNewerDaemon means the daemon runs a newer release than this binary.
	VersionNewerDaemon
)

// ClassifyVersion compares a daemon reporting daemonVersion with a binary at binaryVersion. Only a release
// binary (MAJOR.MINOR.PATCH) ever considers a daemon outdated.
func ClassifyVersion(daemonVersion, binaryVersion string) VersionAction {
	d := strings.TrimPrefix(strings.TrimSpace(daemonVersion), "v")
	b := strings.TrimPrefix(strings.TrimSpace(binaryVersion), "v")
	if d == b {
		return VersionMatch
	}
	if _, ok := update.CompareVersions(b, b); !ok {
		return VersionTolerate
	}
	if cmp, ok := update.CompareVersions(d, b); ok && cmp > 0 {
		return VersionNewerDaemon
	}
	return VersionOutdated
}

// Action is what a client does with a running daemon.
type Action string

const (
	// ActionAttach uses the daemon: same version, or this binary is a development build.
	ActionAttach Action = "attach"
	// ActionReplace stops an outdated auto-started daemon and starts this binary's version.
	ActionReplace Action = "replace"
	// ActionKeepExplicit uses an outdated daemon that was started explicitly (serve by hand or the systemd
	// unit); a client never stops it.
	ActionKeepExplicit Action = "keep-explicit"
	// ActionKeepNewer uses a daemon that runs a newer release than this binary.
	ActionKeepNewer Action = "keep-newer"
)

// Decision is the outcome of Decide.
type Decision struct {
	Action        Action `json:"action"`
	DaemonVersion string `json:"daemonVersion"`
	BinaryVersion string `json:"binaryVersion"`
	AutoStarted   bool   `json:"autoStarted"`
}

// Decide chooses what a binary at binaryVersion does with a daemon reporting live on socketPath (empty for
// TCP). A daemon counts as auto-started when it says so, or, for earlier builds that do not report it, when
// its command line (read through the Unix socket peer credentials) carries --auto-started.
func Decide(live Live, socketPath, binaryVersion string) Decision {
	d := Decision{Action: ActionAttach, DaemonVersion: live.Version, BinaryVersion: binaryVersion}
	switch ClassifyVersion(live.Version, binaryVersion) {
	case VersionOutdated:
		d.AutoStarted = live.AutoStarted || peerAutoStarted(socketPath)
		if d.AutoStarted {
			d.Action = ActionReplace
		} else {
			d.Action = ActionKeepExplicit
		}
	case VersionNewerDaemon:
		d.Action = ActionKeepNewer
	}
	return d
}

// Warning explains a version difference, or returns "" when there is none worth reporting.
func (d Decision) Warning() string {
	switch d.Action {
	case ActionReplace:
		return fmt.Sprintf("the running daemon (version %q) is older than this binary (version %q); the next start replaces it", d.DaemonVersion, d.BinaryVersion)
	case ActionKeepExplicit:
		return fmt.Sprintf("the running daemon (version %q) is older than this binary (version %q) and was started explicitly, so it is left running; restart it (systemctl --user restart %s, or restart the serve process), or run %q",
			d.DaemonVersion, d.BinaryVersion, brand.BinaryName, brand.BinaryName+" daemon stop")
	case ActionKeepNewer:
		return fmt.Sprintf("the running daemon (version %q) is newer than this binary (version %q); update this binary", d.DaemonVersion, d.BinaryVersion)
	default:
		return ""
	}
}

// peerAutoStarted reports whether the process listening on socketPath was started by a client.
func peerAutoStarted(socketPath string) bool {
	if socketPath == "" {
		return false
	}
	pid, uid, err := socketPeer(socketPath)
	if err != nil || uid != os.Getuid() || pid <= 0 {
		return false
	}
	args, err := processArgs(pid)
	if err != nil {
		return false
	}
	return isAutoStartedArgs(args)
}

// isAutoStartedArgs reports whether args (argv including argv[0]) is a client-spawned "serve --auto-started".
func isAutoStartedArgs(args []string) bool {
	if len(args) < 2 || args[1] != "serve" {
		return false
	}
	for _, a := range args[2:] {
		if a == "--auto-started" || a == "--auto-started=true" {
			return true
		}
	}
	return false
}

// Status describes the daemon at an endpoint, without starting or stopping it.
type Status struct {
	Running     bool   `json:"running"`
	Version     string `json:"version,omitempty"`
	AutoStarted bool   `json:"autoStarted,omitempty"`
	// Action is what this binary does with the running daemon (see Action).
	Action Action `json:"action,omitempty"`
	// Warning explains a version difference.
	Warning string `json:"warning,omitempty"`
	// Endpoint is the socket path or base URL that was probed.
	Endpoint string `json:"endpoint"`
}

// Inspect probes the daemon that opts name and reports its version and what binaryVersion would do with it.
// It never starts, stops or replaces a daemon.
func Inspect(ctx context.Context, opts EnsureOptions, binaryVersion string) Status {
	opts = opts.withDefaults()
	target := opts.target()
	st := Status{Endpoint: target.where()}
	live, ok := probeLive(ctx, target, opts.AuthToken)
	if !ok {
		return st
	}
	d := Decide(live, target.SocketPath, binaryVersion)
	st.Running = true
	st.Version = live.Version
	st.AutoStarted = d.AutoStarted
	st.Action = d.Action
	st.Warning = d.Warning()
	return st
}

// StopResult describes what StopDaemon did.
type StopResult struct {
	// Running reports whether a daemon answered before the stop.
	Running bool `json:"running"`
	// Version is the version the daemon reported.
	Version string `json:"version,omitempty"`
	// Method is "request" when the daemon accepted a shutdown request, "signal" when it was sent SIGTERM,
	// or "kill" when it had to be killed.
	Method string `json:"method,omitempty"`
	// PID is the daemon process id, when it was known.
	PID int `json:"pid,omitempty"`
}

// StopDaemon stops the daemon that opts name and waits until its process has exited. It first sends a shutdown
// request; a daemon without that route (an earlier build) is sent SIGTERM through the Unix socket peer credentials (same user
// only), and SIGKILL when it does not exit in time. A daemon that does not answer is reported as not running.
func StopDaemon(ctx context.Context, opts EnsureOptions) (StopResult, error) {
	opts = opts.withDefaults()
	target := opts.target()
	live, ok := probeLive(ctx, target, opts.AuthToken)
	if !ok {
		return StopResult{}, nil
	}
	return stopRunning(ctx, target, opts.AuthToken, StopResult{Running: true, Version: live.Version})
}

func stopRunning(ctx context.Context, target Endpoint, token string, res StopResult) (StopResult, error) {
	pid := 0
	if target.SocketPath != "" {
		if p, uid, err := socketPeer(target.SocketPath); err == nil && uid == os.Getuid() && p > 0 && p != os.Getpid() {
			pid = p
			res.PID = p
		}
	}

	reqErr := requestShutdown(ctx, target, token)
	switch {
	case reqErr == nil:
		res.Method = "request"
	case pid > 0:
		if err := terminateProcess(pid); err != nil {
			return res, fmt.Errorf("daemon: send SIGTERM to pid %d: %w", pid, err)
		}
		res.Method = "signal"
	default:
		return res, fmt.Errorf("daemon: shutdown request refused (%w) and the daemon process id is unknown here; stop the %s serve process by hand", reqErr, brand.BinaryName)
	}

	if waitExited(ctx, target, token, pid, stopGraceTimeout) {
		return res, nil
	}
	if pid <= 0 {
		return res, fmt.Errorf("daemon: still running %s after the shutdown request", stopGraceTimeout)
	}
	if err := killProcess(pid); err != nil {
		return res, fmt.Errorf("daemon: kill pid %d: %w", pid, err)
	}
	res.Method = "kill"
	if waitExited(ctx, target, token, pid, stopKillTimeout) {
		return res, nil
	}
	return res, fmt.Errorf("daemon: pid %d still running after SIGKILL", pid)
}

// requestShutdown sends POST /v1/daemon/shutdown with a JSON body and reports an error unless the daemon accepts it.
func requestShutdown(ctx context.Context, target Endpoint, token string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	if path := target.SocketPath; path != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.requestURL(shutdownPath), bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, probeBodyBytes))
	// Only 202 means the route exists: a daemon without it may answer anything else, including 200.
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// waitExited polls until the daemon has exited: its process is gone when pid is known, which matters because the
// old process removes its socket file while it exits; otherwise its listener no longer answers.
func waitExited(ctx context.Context, target Endpoint, token string, pid int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		if pid > 0 {
			if !processAlive(pid) {
				return true
			}
		} else if _, ok := probeLive(ctx, target, token); !ok {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		t := time.NewTimer(stopPollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

// probeLive reports whether a daemon answers 200 on the liveness route of ep, and what it reports. The probe is
// bounded by probeTimeout and closes its connection when it returns.
func probeLive(ctx context.Context, ep Endpoint, token string) (Live, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	if path := ep.SocketPath; path != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.requestURL(livenessPath), nil)
	if err != nil {
		return Live{}, false
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return Live{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Live{}, false
	}
	var live Live
	// A 200 answer with an unreadable body still means a live daemon; only its fields stay empty.
	_ = json.NewDecoder(io.LimitReader(resp.Body, probeBodyBytes)).Decode(&live)
	return live, true
}

// where returns the socket path or base URL of e, for messages.
func (e Endpoint) where() string {
	if e.SocketPath != "" {
		return e.SocketPath
	}
	return e.BaseURL
}

// ReplaceError reports an outdated auto-started daemon that could not be stopped.
type ReplaceError struct {
	Decision Decision
	Err      error
}

func (e *ReplaceError) Error() string {
	return fmt.Sprintf("daemon version %q does not match binary version %q and the old daemon could not be stopped (%v); run %q and retry",
		e.Decision.DaemonVersion, e.Decision.BinaryVersion, e.Err, brand.BinaryName+" daemon stop")
}

func (e *ReplaceError) Unwrap() error { return e.Err }
