package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/client"
	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
	"github.com/webtile-oss/scrape/internal/update"
	"github.com/webtile-oss/scrape/internal/updatecheck"
	"github.com/webtile-oss/scrape/internal/version"
)

// Flag names, environment variables and defaults of the mcp command. A flag that is set wins over its variable, and the
// variable wins over the built-in default.
const (
	mcpFlagStandalone = "standalone"
	mcpFlagSocket     = "socket"
	mcpEnvSocket      = "WEBTILE_SCRAPE_SOCKET"
	mcpFlagTCP        = "tcp"
	mcpFlagListen     = "listen"
	mcpEnvListen      = "WEBTILE_SCRAPE_LISTEN"
	mcpDefaultListen  = "127.0.0.1:4242"
	mcpFlagAuthToken  = "auth-token"
	mcpEnvAuthToken   = "WEBTILE_SCRAPE_AUTH_TOKEN" //nolint:gosec // G101: the name of an environment variable, not a credential.
)

// mcpOwnFlags are the flags that only the mcp command reads. The daemon never receives them.
var mcpOwnFlags = map[string]bool{
	mcpFlagStandalone: true,
	mcpFlagSocket:     true,
	mcpFlagTCP:        true,
	mcpFlagListen:     true,
	mcpFlagAuthToken:  true,
}

// remoteProbeTimeout bounds the startup probe of a daemon at a non-loopback address. It is a variable so that a test can
// shorten it.
var remoteProbeTimeout = 5 * time.Second

// mcpSpawn starts the daemon that EnsureRunning finds missing, with the environment entries env. Nil means the real
// detached spawn. Tests substitute a fake.
var mcpSpawn func(ctx context.Context, exe string, args []string, env []string, logPath string) error

// releaseCheckPaths returns the setting and cache files of the daily release check. A test replaces it, so that no run
// reads or writes the real user directories.
var releaseCheckPaths = updatecheck.DefaultPaths

// releaseCheckClient returns the client of the daily release check. A test replaces it, so that no run contacts GitHub.
var releaseCheckClient = func() *update.Client {
	return &update.Client{}
}

// newStandaloneBackend builds the in-process operations of --standalone and returns the function that releases them.
// Tests substitute a fake.
var newStandaloneBackend = func(ctx context.Context, cfg config.Config, logger *slog.Logger) (mcpserver.Backend, func() error, error) {
	application, err := app.NewContext(ctx, cfg, logger)
	if err != nil {
		return nil, nil, err
	}
	return service.NewLocal(application, version.Version), application.Close, nil
}

// mcpFlagValues holds the values of the mcp-specific flags, bound to a flag.FlagSet by bindMCPFlags.
type mcpFlagValues struct {
	standalone bool
	socket     string
	tcp        bool
	listen     string
	authToken  string
}

// bindMCPFlags registers the mcp-specific flags on fs and returns the holder that resolve reads after fs is parsed.
func bindMCPFlags(fs *flag.FlagSet) *mcpFlagValues {
	m := &mcpFlagValues{}
	fs.BoolVar(&m.standalone, mcpFlagStandalone, false, "serve the tools in this process, without a daemon")
	fs.StringVar(&m.socket, mcpFlagSocket, "", "daemon Unix socket path; empty selects $XDG_RUNTIME_DIR/webtile/scrape/daemon.sock")
	fs.BoolVar(&m.tcp, mcpFlagTCP, false, "reach the daemon over TCP at --listen instead of its Unix socket")
	fs.StringVar(&m.listen, mcpFlagListen, mcpDefaultListen, "daemon TCP address; a non-loopback address is never auto-started and needs --auth-token")
	fs.StringVar(&m.authToken, mcpFlagAuthToken, "", "Bearer token that a non-loopback daemon requires")
	return m
}

// mcpSettings is the resolved configuration of the mcp command.
type mcpSettings struct {
	standalone bool
	socket     string
	tcp        bool
	listen     string
	authToken  string
}

// resolve returns the mcp settings: each flag that was set explicitly wins, then its variable from getenv when that is not
// empty, then the built-in default. The default socket path is empty on systems without Unix sockets.
func (m *mcpFlagValues) resolve(fs *flag.FlagSet, getenv func(string) string) mcpSettings {
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	return mcpSettings{
		standalone: m.standalone,
		socket:     mcpValue(explicit[mcpFlagSocket], m.socket, getenv(mcpEnvSocket), daemon.DefaultSocketPath()),
		tcp:        m.tcp,
		listen:     mcpValue(explicit[mcpFlagListen], m.listen, getenv(mcpEnvListen), mcpDefaultListen),
		authToken:  mcpValue(explicit[mcpFlagAuthToken], m.authToken, getenv(mcpEnvAuthToken), ""),
	}
}

// mcpValue returns flagValue when the flag was set explicitly, else envValue when it is not empty, else fallback.
func mcpValue(explicit bool, flagValue, envValue, fallback string) string {
	switch {
	case explicit:
		return flagValue
	case envValue != "":
		return envValue
	default:
		return fallback
	}
}

// validate returns an error for settings that cannot run: an unparseable --listen, or a non-loopback --listen without an
// auth token. Standalone mode uses no listen address.
func (s mcpSettings) validate() error {
	if s.standalone {
		return nil
	}
	if err := s.validateSocket(); err != nil {
		return err
	}
	loopback, err := daemon.IsLoopback(s.listen)
	if err != nil {
		return fmt.Errorf("--listen: %w", err)
	}
	if !loopback && s.authToken == "" {
		return fmt.Errorf("a non-loopback --listen address needs --auth-token or %s", mcpEnvAuthToken)
	}
	return nil
}

// validateSocket returns an error when the Unix socket path is longer than this system allows, so that the command fails
// with the limit named before it starts a daemon that could not bind. It checks nothing when the daemon is reached over TCP.
func (s mcpSettings) validateSocket() error {
	if err := daemon.CheckSocketPath(s.socketPath()); err != nil {
		return fmt.Errorf("--socket: %w", err)
	}
	return nil
}

// daemonEnv returns the environment entries of a daemon that this command starts over TCP: the auth token, which the daemon
// reads from WEBTILE_SCRAPE_AUTH_TOKEN, so the token never appears on a command line. A daemon on a Unix socket listens on no TCP
// port and needs no token, so it gets no entries, and neither does a daemon started without a token.
func (s mcpSettings) daemonEnv() []string {
	if s.socketPath() != "" || s.authToken == "" {
		return nil
	}
	return []string{mcpEnvAuthToken + "=" + s.authToken}
}

// socketPath returns the Unix socket to reach the daemon over, or "" to use TCP. TCP is used when --tcp is set, on
// Windows, and when no socket path is known.
func (s mcpSettings) socketPath() string {
	if s.tcp || runtime.GOOS == "windows" {
		return ""
	}
	return s.socket
}

// runMCP implements "webtile-scrape mcp [flags]". It serves MCP frames on stdin and stdout, and SIGINT or SIGTERM ends it.
func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return executeMCP(ctx, args, os.Getenv, stdin, stdout, stderr)
}

// executeMCP runs the mcp command with ctx and returns the process exit code: 0 when the client closes stdin or ctx ends,
// 2 for usage and configuration errors, and 1 for any other failure, including a daemon that cannot be reached. Stdout
// carries only MCP frames, and diagnostics go to stderr.
//
// Settings resolve as flags over WEBTILE_SCRAPE_* environment variables over built-in defaults. The shared runtime flags that
// were set explicitly are passed to a daemon that this command starts.
func executeMCP(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webtile-scrape mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printMCPUsage(stderr, fs) }
	flagValues := bindMCPFlags(fs)
	shared := bindGlobalFlags(fs)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: mcp takes no positional arguments")
		return exitUsage
	}
	cfg, err := shared.resolve(fs, getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	settings := flagValues.resolve(fs, getenv)
	if err := settings.validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	notifier := newReleaseNotifier(cfg.UpdateCheck, logger)

	if settings.standalone {
		return runStandaloneMCP(ctx, cfg, logger, notifier, stdin, stdout, stderr)
	}
	return runDaemonMCP(ctx, settings, cfg.Egress, explicitRuntimeFlags(fs), localBackendFor(ctx, cfg, logger), logger, notifier, stdin, stdout, stderr)
}

// newReleaseNotifier returns the notifier of this mcp process. The daily release check is on when the environment value
// envValue or else the setting file says so. Without the user directories, only the environment value can turn it on, and
// the result is then kept in memory.
func newReleaseNotifier(envValue string, logger *slog.Logger) *updatecheck.Notifier {
	paths, err := releaseCheckPaths()
	if err != nil {
		logger.Debug("the user directories are unknown, so the release check keeps no files", "err", err)
	}
	state, err := updatecheck.Resolve(envValue, paths.Setting)
	if err != nil {
		logger.Warn("the release check setting cannot be read, so the check is off", "err", err)
	}
	return updatecheck.NewNotifier(updatecheck.Options{
		Enabled:   state.On,
		Current:   version.Version,
		Client:    releaseCheckClient(),
		CachePath: paths.Cache,
		Logger:    logger,
	})
}

// runStandaloneMCP serves the tools from this process, with no daemon and no listener.
func runStandaloneMCP(ctx context.Context, cfg config.Config, logger *slog.Logger, notifier *updatecheck.Notifier, stdin io.Reader, stdout, stderr io.Writer) int {
	app.ApplyRuntimeLimits(cfg)
	backend, release, err := newStandaloneBackend(ctx, cfg, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		var cfgErr *app.ConfigError
		if errors.As(err, &cfgErr) {
			return exitUsage
		}
		return exitFailure
	}
	defer func() { _ = release() }()
	return serveMCP(ctx, backend, logger, notifier, stdin, stdout, stderr)
}

// runDaemonMCP serves the tools through a client of the shared daemon. wantEgress is the resolved egress mode of this
// process, runtimeFlags are the shared runtime flags that were set explicitly, and local starts the in-process operations
// that serve the tools when the daemon's runtime directory is unusable.
func runDaemonMCP(ctx context.Context, settings mcpSettings, wantEgress string, runtimeFlags []*flag.Flag, local localBackend, logger *slog.Logger, notifier *updatecheck.Notifier, stdin io.Reader, stdout, stderr io.Writer) int {
	backend, err := connectDaemon(ctx, settings, wantEgress, runtimeFlags, local, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		if ctx.Err() != nil {
			return exitOK
		}
		return exitFailure
	}
	defer closeBackend(backend)
	return serveMCP(ctx, backend, logger, notifier, stdin, stdout, stderr)
}

// explicitRuntimeFlags returns the shared runtime flags that fs holds explicitly, in name order. The mcp-specific flags are
// left out, because the daemon never receives them.
func explicitRuntimeFlags(fs *flag.FlagSet) []*flag.Flag {
	var set []*flag.Flag
	fs.Visit(func(f *flag.Flag) {
		if !mcpOwnFlags[f.Name] {
			set = append(set, f)
		}
	})
	return set
}

// runtimeArgs returns the flags as "--name=value" arguments of the serve command. It returns nil for no flags.
func runtimeArgs(flags []*flag.Flag) []string {
	var args []string
	for _, f := range flags {
		args = append(args, "--"+f.Name+"="+f.Value.String())
	}
	return args
}

// flagNames returns the names of flags, comma-separated. The values are never included.
func flagNames(flags []*flag.Flag) string {
	names := make([]string, 0, len(flags))
	for _, f := range flags {
		names = append(names, f.Name)
	}
	return strings.Join(names, ",")
}

// connectDaemon returns the backend of the daemon that settings name. A loopback listen address may be auto-started:
// EnsureRunning starts the daemon when none answers, and a later call that finds it unreachable starts it again. A
// non-loopback address is never auto-started, so its daemon must already answer, and the connection carries the auth token.
func connectDaemon(ctx context.Context, s mcpSettings, wantEgress string, runtimeFlags []*flag.Flag, local localBackend, logger *slog.Logger) (mcpserver.Backend, error) {
	loopback, err := daemon.IsLoopback(s.listen)
	if err != nil {
		return nil, err
	}
	if !loopback {
		return connectRemoteDaemon(ctx, s, wantEgress, logger)
	}
	shared, err := connectLocalDaemon(ctx, s, wantEgress, runtimeFlags, logger)
	if err != nil {
		return nil, err
	}
	return newFallbackBackend(shared, local, logger), nil
}

// connectLocalDaemon returns the backend of the daemon on this host's Unix socket or loopback address.
func connectLocalDaemon(ctx context.Context, s mcpSettings, wantEgress string, runtimeFlags []*flag.Flag, logger *slog.Logger) (mcpserver.Backend, error) {
	opts := daemon.EnsureOptions{
		SocketPath: s.socketPath(),
		ListenAddr: s.listen,
		AuthToken:  s.authToken,
		ExtraArgs:  runtimeArgs(runtimeFlags),
		Env:        s.daemonEnv(),
		Version:    version.Version,
		Spawn:      mcpSpawn,
		Logger:     logger,
	}
	// Defer daemon startup until the first tool call when using default local MCP mode (Unix socket on
	// Unix, default loopback TCP on Windows) and no daemon is already running. Read-only health checks
	// like `pi mcp list --json` (initialize + tools/list inside a scrubbed environment) then finish
	// without booting a persistent daemon whose missing WEBTILE_SCRAPE_* env vars would poison later
	// sessions.
	if len(runtimeFlags) == 0 && !s.tcp && s.authToken == "" {
		if !probeLiveLocalDaemon(ctx, s.socketPath(), s.listen, logger) {
			return newDaemonBackend(nil, func(ctx context.Context) (*client.Client, error) {
				c, err := ensureClient(ctx, opts, wantEgress, runtimeFlags)
				if err != nil {
					return nil, attachError(err)
				}
				return c, nil
			}), nil
		}
	}
	// Attach now so the daemon starts with the MCP server, but keep serving when that fails: every tool call retries
	// and returns the cause, which the harness shows instead of only "MCP connection closed".
	first, err := ensureClient(ctx, opts, wantEgress, runtimeFlags)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		logger.Warn("serving MCP without the daemon; tool calls retry it and serve in this process when its runtime directory is unusable", "error", err)
		first = nil
	}
	return newDaemonBackend(first, func(ctx context.Context) (*client.Client, error) {
		c, err := ensureClient(ctx, opts, wantEgress, runtimeFlags)
		if err != nil {
			return nil, attachError(err)
		}
		return c, nil
	}), nil
}

// attachError reports a failed attach to the shared daemon as an rcerr error, whose message the MCP tool result shows.
func attachError(err error) error {
	return rcerr.Wrap(rcerr.CodeInternal, "cannot reach the shared webtile-scrape daemon: "+err.Error()+
		` (run "webtile-scrape doctor"; "webtile-scrape daemon stop" stops a stuck daemon)`, err)
}

// probeLiveLocalDaemon reports whether a local daemon is already answering on socketPath (Unix) or
// loopback listen address (Windows) without starting one.
func probeLiveLocalDaemon(ctx context.Context, socketPath, listen string, logger *slog.Logger) bool {
	if socketPath != "" {
		return probeLiveUnixDaemon(ctx, socketPath, logger)
	}
	return probeLiveTCPDaemon(ctx, listen, logger)
}

// probeLiveUnixDaemon reports whether a daemon is already answering on socketPath without starting one.
func probeLiveUnixDaemon(ctx context.Context, socketPath string, logger *slog.Logger) bool {
	if socketPath == "" {
		return false
	}
	if _, err := os.Stat(socketPath); err != nil {
		return false
	}
	c, err := client.New(client.Options{SocketPath: socketPath, Logger: logger})
	if err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, err = c.Health(probeCtx)
	return err == nil
}

// probeLiveTCPDaemon reports whether a local daemon is already answering on listen without starting one.
// The timeout stays short so unbound loopback ports on Windows do not stall MCP initialize.
func probeLiveTCPDaemon(ctx context.Context, listen string, logger *slog.Logger) bool {
	if listen == "" {
		return false
	}
	c, err := client.New(client.Options{BaseURL: "http://" + listen, Logger: logger})
	if err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, err = c.Health(probeCtx)
	return err == nil
}

// connectRemoteDaemon returns the backend of a daemon at a non-loopback address. The daemon must already answer within
// remoteProbeTimeout. A remote daemon is never started, so a call that finds it unreachable is not retried.
func connectRemoteDaemon(ctx context.Context, s mcpSettings, wantEgress string, logger *slog.Logger) (mcpserver.Backend, error) {
	remote, err := client.New(client.Options{BaseURL: "http://" + s.listen, AuthToken: s.authToken, Logger: logger})
	if err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	if _, err := remote.Health(probeCtx); err != nil {
		return nil, fmt.Errorf("daemon at %s: %w", s.listen, err)
	}
	if err := verifyDaemonEgress(probeCtx, remote, wantEgress); err != nil {
		return nil, err
	}
	return newDaemonBackend(remote, nil), nil
}

// ensureClient returns a client of the daemon that EnsureRunning finds or starts with opts. When attaching to an
// already-running daemon (!ep.Started) and wantEgress is wireguard, it verifies the daemon's readiness egress mode and
// refuses to attach on mismatch or readiness failure.
func ensureClient(ctx context.Context, opts daemon.EnsureOptions, wantEgress string, runtimeFlags []*flag.Flag) (*client.Client, error) {
	ep, err := daemon.EnsureRunning(ctx, opts)
	if err != nil {
		return nil, err
	}
	c, err := client.New(client.Options{
		SocketPath: ep.SocketPath,
		BaseURL:    ep.BaseURL,
		AuthToken:  opts.AuthToken,
		Logger:     opts.Logger,
	})
	if err != nil {
		return nil, err
	}
	if !ep.Started {
		if err := verifyDaemonEgress(ctx, c, wantEgress); err != nil {
			return nil, err
		}
	}
	if !ep.Started && len(runtimeFlags) > 0 {
		opts.Logger.Warn("a daemon is already running; these flags cannot take effect until it restarts", "flags", flagNames(runtimeFlags))
	}
	if !ep.Started {
		if overrides := activeRuntimeEnvOverrides(os.Getenv); len(overrides) > 0 {
			opts.Logger.Warn("a daemon is already running; environment overrides cannot take effect until it restarts (or pass --standalone / a dedicated --socket)", "env", strings.Join(overrides, ","))
		}
	}
	if !ep.Started && opts.SocketPath == "" && opts.AuthToken != "" {
		opts.Logger.Warn("a daemon is already running and this command did not start it, so its TCP listener may not require --auth-token",
			"flag", mcpFlagAuthToken)
	}
	return c, nil
}

// verifyDaemonEgress fails closed when wantEgress is wireguard and the attached daemon reports any other egress mode or
// fails its readiness check.
func verifyDaemonEgress(ctx context.Context, c *client.Client, wantEgress string) error {
	if wantEgress != config.EgressWireGuard {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	ready, err := c.Readiness(probeCtx)
	if err != nil {
		return fmt.Errorf("verify daemon egress mode: %w", err)
	}
	if ready.EgressMode != config.EgressWireGuard {
		return fmt.Errorf(
			"the running daemon uses egress %q but this command requires %q; stop it (%s) or start it with --egress wireguard",
			ready.EgressMode, config.EgressWireGuard, daemon.StopHint(runtime.GOOS),
		)
	}
	return nil
}

// daemonBackend is the mcpserver.Backend of webtile-scrape mcp when the tools run on the shared daemon. Each call goes to the
// client of the daemon. When a call finds the daemon unreachable, the daemon is started again and the call is retried once.
type daemonBackend struct {
	mu      sync.Mutex
	client  *client.Client
	restart func(ctx context.Context) (*client.Client, error) // nil when the daemon is not auto-started
}

var _ mcpserver.Backend = (*daemonBackend)(nil)

// newDaemonBackend returns a backend that calls first, and that starts the daemon again with restart when a call finds it
// unreachable. A nil restart never retries.
func newDaemonBackend(first *client.Client, restart func(ctx context.Context) (*client.Client, error)) *daemonBackend {
	return &daemonBackend{client: first, restart: restart}
}

// current returns the client that new calls use.
func (b *daemonBackend) current() *client.Client {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.client
}

// replace returns a client of a daemon that answers in place of stale. Calls that run at the same time share one restart:
// when the client was already replaced, replace returns the new one without starting the daemon again.
func (b *daemonBackend) replace(ctx context.Context, stale *client.Client) (*client.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != stale {
		return b.client, nil
	}
	fresh, err := b.restart(ctx)
	if err != nil {
		return nil, err
	}
	b.client = fresh
	return fresh, nil
}

// withDaemon runs op on the current client, lazily starting the daemon if not yet connected.
// When the daemon is unreachable, the daemon is started again and op runs once more on the new
// client. A second failure is returned as it is.
func withDaemon[T any](ctx context.Context, b *daemonBackend, op func(*client.Client) (T, error)) (T, error) {
	stale := b.current()
	if stale == nil {
		// Either lazy initial startup or a failed first attach; connect now.
		if b.restart == nil {
			var zero T
			return zero, client.ErrDaemonUnreachable
		}
		fresh, err := b.replace(ctx, nil)
		if err != nil {
			var zero T
			return zero, err
		}
		return op(fresh)
	}
	out, err := op(stale)
	if !errors.Is(err, client.ErrDaemonUnreachable) || b.restart == nil {
		return out, err
	}
	fresh, err := b.replace(ctx, stale)
	if err != nil {
		var zero T
		return zero, err
	}
	return op(fresh)
}

// Scrape runs req on the daemon.
func (b *daemonBackend) Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error) {
	return withDaemon(ctx, b, func(c *client.Client) (*pipeline.Result, error) {
		return c.Scrape(ctx, req)
	})
}

// Batch runs req on the daemon.
func (b *daemonBackend) Batch(ctx context.Context, req service.BatchRequest) (*service.BatchResult, error) {
	return withDaemon(ctx, b, func(c *client.Client) (*service.BatchResult, error) {
		return c.Batch(ctx, req)
	})
}

// Map runs req on the daemon.
func (b *daemonBackend) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	return withDaemon(ctx, b, func(c *client.Client) (*mapcrawl.Result, error) {
		return c.Map(ctx, req)
	})
}

// activeRuntimeEnvOverrides lists daemon-level WEBTILE_SCRAPE_* environment variables currently set
// that cannot alter an already-running warm daemon when attaching.
func activeRuntimeEnvOverrides(getenv func(string) string) []string {
	keys := []string{
		brand.EnvVar("ALLOW_PRIVATE"),
		brand.EnvVar("MAX_PER_HOST"),
		brand.EnvVar("BROWSER_BIN"),
		brand.EnvVar("BROWSER_IDLE"),
		brand.EnvVar("EGRESS"),
	}
	var set []string
	for _, k := range keys {
		if strings.TrimSpace(getenv(k)) != "" {
			set = append(set, k)
		}
	}
	return set
}

// serveMCP serves the tools of backend over stdin and stdout until the client closes stdin or ctx ends. The end of ctx is a
// clean exit. Records of the tools go to logger. The release check of notifier runs in the background while the server
// runs, and is cancelled and waited for when the server ends.
func serveMCP(ctx context.Context, backend mcpserver.Backend, logger *slog.Logger, notifier *updatecheck.Notifier, stdin io.Reader, stdout, stderr io.Writer) int {
	instructions := mcpserver.DefaultInstructions
	if extra := strings.TrimSpace(notifier.Instructions()); extra != "" {
		instructions = instructions + "\n" + extra
	}
	server := mcpserver.NewServerWithOptions(backend, version.Version, mcpserver.Options{
		Logger:       logger,
		Instructions: instructions,
		Notice:       notifier.Notice,
	})
	checkCtx, stopCheck := context.WithCancel(ctx)
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		notifier.Run(checkCtx)
	}()
	err := mcpserver.RunStdio(ctx, server, stdin, stdout)
	stopCheck()
	<-checked
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// printMCPUsage writes the mcp usage and its flags to w.
func printMCPUsage(w io.Writer, fs *flag.FlagSet) {
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintln(w, "  webtile-scrape mcp [flags]")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	fs.VisitAll(func(f *flag.Flag) {
		_, _ = fmt.Fprintf(w, "  --%s\n    \t%s (default %q)\n", f.Name, f.Usage, f.DefValue)
	})
}
