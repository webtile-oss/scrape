package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
)

// Defaults and limits of EnsureRunning.
const (
	defaultAutoListen  = "127.0.0.1:4242"
	defaultWaitTimeout = 2 * time.Second
	// probeTimeout bounds one liveness probe, so a hanging listener cannot stall the start.
	probeTimeout = 500 * time.Millisecond
	// startPollInterval is the pause between liveness probes while a daemon starts.
	startPollInterval = 25 * time.Millisecond
	// maxDaemonLogBytes is the size above which the daemon log is truncated before a new daemon writes to it.
	maxDaemonLogBytes = 1 << 20
	// probeBodyBytes caps the liveness body that the probe reads for the version.
	probeBodyBytes = 4 << 10

	// livenessPath is the route that every probe calls.
	livenessPath = "/health/liveness"
	// unixHost is the request host of a probe over the Unix socket. A socket has no host name, so the URL carries this one.
	unixHost = brand.BinaryName

	lockFileName = "daemon.lock"
	logFileName  = "daemon.log"
)

// EnsureOptions configures EnsureRunning. The zero value serves the default TCP listener and starts the binary of the
// current process.
type EnsureOptions struct {
	// SocketPath is the Unix socket of the daemon. Empty means TCP only, and on systems without Unix sockets it is
	// always ignored.
	SocketPath string
	// ListenAddr is the loopback TCP address of the daemon, as host:port. It defaults to 127.0.0.1:4242. Only loopback
	// addresses are auto-started.
	ListenAddr string
	// AuthToken is sent as a Bearer token with the liveness probes when it is not empty.
	AuthToken string
	// Exe is the binary to spawn. Empty means os.Executable.
	Exe string
	// ExtraArgs are appended to the arguments of the spawned "serve" command.
	ExtraArgs []string
	// Env holds "NAME=value" entries that are added to the environment of the spawned daemon, after its inherited
	// environment. They never reach the command line, so a secret in them is not shown in the argument list of the process.
	Env []string
	// LockPath is the lock file that serializes concurrent starts. Empty means daemon.lock next to SocketPath, or
	// <user cache>/webtile/scrape/run/daemon.lock when there is no socket path.
	LockPath string
	// Version is the version of this binary. It is compared with the version the daemon reports: an auto-started daemon
	// of an older release or an unreleased build is replaced, and any other difference is logged (see Decide).
	Version string
	// WaitTimeout bounds the wait for a daemon to answer after it is spawned, or after another process started it. It
	// defaults to 2 seconds.
	WaitTimeout time.Duration
	// LogPath is the file that receives the spawned daemon's stdout and stderr. Empty means <user cache>/webtile/scrape/daemon.log.
	LogPath string
	// Spawn starts the daemon detached with the arguments in args, the environment entries in env and the log file
	// logPath. Nil means the real detached spawn. Tests inject a fake.
	Spawn func(ctx context.Context, exe string, args []string, env []string, logPath string) error
	// Logger receives the start and version records. It defaults to slog.Default.
	Logger *slog.Logger
}

// Endpoint is a running daemon. Exactly one of SocketPath and BaseURL is set: SocketPath when clients reach the daemon
// over its Unix socket, and BaseURL ("http://<listen address>") when they use TCP. Version is the version that the daemon
// reports. Started reports whether the EnsureRunning call that returned the endpoint spawned the daemon.
type Endpoint struct {
	SocketPath string
	BaseURL    string
	Version    string
	Started    bool
}

// EnsureRunning returns the endpoint of a live daemon, starting one when none answers. It probes the liveness route
// first. When no daemon answers, it takes the lock, probes again because another process may have won, spawns
// "<exe> serve --auto-started" detached, and polls until the daemon answers or WaitTimeout passes.
//
// An auto-started daemon that runs an older release or an unreleased build is stopped under the lock and replaced, so an
// update takes effect on the next start. An explicitly started daemon (serve by hand or the systemd unit) and a newer
// daemon are kept with a warning (see Decide).
//
// It refuses a non-loopback ListenAddr. When another process holds the lock, EnsureRunning waits for that process's
// daemon instead of spawning one. The lock is released before EnsureRunning returns.
func EnsureRunning(ctx context.Context, opts EnsureOptions) (Endpoint, error) {
	opts = opts.withDefaults()
	if err := CheckSocketPath(opts.SocketPath); err != nil {
		return Endpoint{}, fmt.Errorf("daemon: %w", err)
	}
	loopback, err := IsLoopback(opts.ListenAddr)
	if err != nil {
		return Endpoint{}, err
	}
	if !loopback {
		return Endpoint{}, fmt.Errorf("daemon: refusing to auto-start a daemon for a non-loopback address %s", opts.ListenAddr)
	}

	target := opts.target()
	if live, ok := probeLive(ctx, target, opts.AuthToken); ok {
		if d := Decide(live, target.SocketPath, opts.Version); d.Action != ActionReplace {
			return opts.ready(target, live, d), nil
		}
	}
	lockPath, err := opts.lockPath()
	if err != nil {
		return Endpoint{}, err
	}
	logPath, err := opts.logPath()
	if err != nil {
		return Endpoint{}, err
	}

	release, err := AcquireLock(lockPath)
	if errors.Is(err, ErrLocked) {
		opts.Logger.Info("another process is starting the daemon; waiting for it", "lock", lockPath)
		return opts.awaitDaemon(ctx, target, logPath)
	}
	if err != nil {
		return Endpoint{}, err
	}
	defer func() {
		if err := release(); err != nil {
			opts.Logger.Warn("release daemon lock", "path", lockPath, "error", err)
		}
	}()

	if live, ok := probeLive(ctx, target, opts.AuthToken); ok {
		d := Decide(live, target.SocketPath, opts.Version)
		if d.Action != ActionReplace {
			return opts.ready(target, live, d), nil
		}
		opts.Logger.Info("replacing the auto-started daemon with this binary's version",
			"daemon_version", live.Version, "binary_version", opts.Version)
		if _, err := stopRunning(ctx, target, opts.AuthToken, StopResult{Running: true, Version: live.Version}); err != nil {
			return Endpoint{}, &ReplaceError{Decision: d, Err: err}
		}
	}
	exe, err := opts.executable()
	if err != nil {
		return Endpoint{}, err
	}
	opts.Logger.Info("starting the "+brand.BinaryName+" daemon", "exe", exe, "log", logPath)
	if err := opts.Spawn(ctx, exe, opts.spawnArgs(), opts.Env, logPath); err != nil {
		return Endpoint{}, fmt.Errorf("daemon: start %s: %w", exe, err)
	}
	ep, err := opts.awaitDaemon(ctx, target, logPath)
	if err != nil {
		return Endpoint{}, err
	}
	ep.Started = true
	return ep, nil
}

// withDefaults returns a copy of o with the defaults filled in. The socket path is dropped on systems without Unix
// sockets. Paths that depend on the user cache directory are resolved later, so a daemon that is already running needs
// no cache directory.
func (o EnsureOptions) withDefaults() EnsureOptions {
	o.SocketPath = usableSocketPath(o.SocketPath)
	if o.ListenAddr == "" {
		o.ListenAddr = defaultAutoListen
	}
	if o.WaitTimeout == 0 {
		o.WaitTimeout = defaultWaitTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Spawn == nil {
		o.Spawn = startDetached
	}
	return o
}

// target returns the endpoint that clients and probes reach: the socket when one is set, otherwise the TCP listener.
func (o EnsureOptions) target() Endpoint {
	if o.SocketPath != "" {
		return Endpoint{SocketPath: o.SocketPath}
	}
	return Endpoint{BaseURL: "http://" + o.ListenAddr}
}

// lockPath returns LockPath, or the default lock file location.
func (o EnsureOptions) lockPath() (string, error) {
	switch {
	case o.LockPath != "":
		return o.LockPath, nil
	case o.SocketPath != "":
		return filepath.Join(filepath.Dir(o.SocketPath), lockFileName), nil
	default:
		return cacheFile("run", lockFileName)
	}
}

// logPath returns LogPath, or the default daemon log location.
func (o EnsureOptions) logPath() (string, error) {
	if o.LogPath != "" {
		return o.LogPath, nil
	}
	return cacheFile(logFileName)
}

// executable returns Exe, or the path of the running binary.
func (o EnsureOptions) executable() (string, error) {
	if o.Exe != "" {
		return o.Exe, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("daemon: find the %s binary: %w", brand.BinaryName, err)
	}
	return exe, nil
}

// spawnArgs returns the arguments of the daemon command: serve with --auto-started, then either the socket with
// --listen off, so that no TCP port is opened, or the listen address when no socket is set, and then ExtraArgs.
func (o EnsureOptions) spawnArgs() []string {
	args := []string{"serve", "--auto-started"}
	if o.SocketPath != "" {
		args = append(args, "--socket", o.SocketPath, "--listen", "off")
	} else {
		args = append(args, "--listen", o.ListenAddr)
	}
	return append(args, o.ExtraArgs...)
}

// ready returns the endpoint of a live daemon that reports live. A version difference that d keeps is logged at warn level.
func (o EnsureOptions) ready(ep Endpoint, live Live, d Decision) Endpoint {
	if w := d.Warning(); w != "" {
		o.Logger.Warn(w, "daemon_version", live.Version, "binary_version", o.Version)
	}
	ep.Version = live.Version
	return ep
}

// awaitDaemon polls the liveness route of target every startPollInterval until a daemon answers. It fails after
// WaitTimeout, and the error names logPath.
func (o EnsureOptions) awaitDaemon(ctx context.Context, target Endpoint, logPath string) (Endpoint, error) {
	deadline := time.NewTimer(o.WaitTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(startPollInterval)
	defer ticker.Stop()
	extended := false
	for {
		if live, ok := probeLive(ctx, target, o.AuthToken); ok {
			d := Decide(live, target.SocketPath, o.Version)
			if d.Action != ActionReplace {
				return o.ready(target, live, d), nil
			}
			// Another process holds the lock and is replacing this outdated daemon; give it time to stop it.
			if !extended {
				extended = true
				deadline.Reset(o.WaitTimeout + stopGraceTimeout + stopKillTimeout)
			}
		}
		select {
		case <-ctx.Done():
			return Endpoint{}, fmt.Errorf("daemon: wait for the daemon: %w", ctx.Err())
		case <-deadline.C:
			return Endpoint{}, fmt.Errorf("daemon: not answering within %s; see the daemon log %s, or run %q to serve without the daemon",
				o.WaitTimeout, logPath, brand.BinaryName+" mcp --standalone")
		case <-ticker.C:
		}
	}
}

// probeEndpoint reports whether a daemon answers 200 on the liveness route of ep, and the version in its answer.
func probeEndpoint(ctx context.Context, ep Endpoint, token string) (string, bool) {
	live, ok := probeLive(ctx, ep, token)
	return live.Version, ok
}

// requestURL returns the URL of path on ep.
func (e Endpoint) requestURL(path string) string {
	if e.SocketPath != "" {
		return "http://" + unixHost + path
	}
	return e.BaseURL + path
}

// cacheFile returns the path of elem below <user cache>/webtile/scrape.
func cacheFile(elem ...string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("daemon: find the user cache directory: %w", err)
	}
	return brand.DirPath(cache, elem...), nil
}

// startDetached starts exe with args as a daemon that outlives this process, with the environment entries in env added to
// its inherited environment. Its stdin is the null device, its stdout and stderr are appended to logPath, and its working
// directory is set to a stable directory from daemonWorkDir so it never pins the caller's working directory open. A
// goroutine waits for the child, so the child is reaped when it exits while this process lives. The caller holds the start
// lock.
func startDetached(ctx context.Context, exe string, args []string, env []string, logPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	logFile, err := openDaemonLog(logPath)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()

	workDir := daemonWorkDir()
	// os/exec evaluates a relative Path containing a separator against cmd.Dir, so resolve it against the caller's
	// working directory before setting cmd.Dir.
	if workDir != "" && exe != "" && !filepath.IsAbs(exe) && filepath.Base(exe) != exe {
		if abs, err := filepath.Abs(exe); err == nil {
			exe = abs
		}
	}

	cmd := daemonCommand(exe, args, env, workDir)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detachedAttrs()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("daemon: start %s: %w", exe, err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// daemonCommand returns the command that runs exe with args in working directory dir. Each env entry is added to the
// environment of this process. A nil or empty env leaves the command's environment nil, so the child inherits this
// process's environment unchanged.
func daemonCommand(exe string, args, env []string, dir string) *exec.Cmd {
	cmd := exec.Command(exe, args...) //nolint:gosec // G204: exe is this binary and args are built by EnsureRunning.
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	return cmd
}

// daemonWorkDir returns a stable working directory for a spawned daemon: <user cache>/webtile/scrape (created with mode 0700
// when missing), falling back to the user's home directory when the cache directory is unknown or cannot be created, or ""
// when neither resolves to a usable directory.
func daemonWorkDir() string {
	return resolveDaemonWorkDir(os.UserCacheDir, os.UserHomeDir)
}

// resolveDaemonWorkDir resolves the working directory for a spawned daemon using userCacheDir and userHomeDir. Only
// absolute directories are accepted so a relative environment override cannot place the daemon inside a transient folder.
func resolveDaemonWorkDir(userCacheDir, userHomeDir func() (string, error)) string {
	if cache, err := userCacheDir(); err == nil && filepath.IsAbs(cache) {
		dir := brand.DirPath(cache)
		if err := os.MkdirAll(dir, 0o700); err == nil {
			return dir
		}
	}
	if home, err := userHomeDir(); err == nil && filepath.IsAbs(home) {
		if info, err := os.Stat(home); err == nil && info.IsDir() {
			return home
		}
	}
	return ""
}

// openDaemonLog opens path for appending in a private directory. A file larger than maxDaemonLogBytes is truncated
// first, so the log cannot grow without bound across restarts.
func openDaemonLog(path string) (*os.File, error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if info, err := os.Stat(path); err == nil && info.Size() > maxDaemonLogBytes {
		if err := os.Truncate(path, 0); err != nil {
			return nil, fmt.Errorf("daemon: truncate log %s: %w", path, err)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: the log path comes from the configuration.
	if err != nil {
		return nil, fmt.Errorf("daemon: open log %s: %w", path, err)
	}
	return f, nil
}
