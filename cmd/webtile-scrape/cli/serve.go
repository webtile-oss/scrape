package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"

	"github.com/webtile-oss/scrape/internal/app"
	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/httpapi"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/service"
	"github.com/webtile-oss/scrape/internal/version"
)

// Serve defaults, flag names and environment variables. A flag that is set wins over its variable, and the variable wins
// over the built-in default.
const (
	serveDefaultListen = "127.0.0.1:4242"
	flagListen         = "listen"
	envListen          = "WEBTILE_SCRAPE_LISTEN"
	flagSocket         = "socket"
	envSocket          = "WEBTILE_SCRAPE_SOCKET"
	flagAuthToken      = "auth-token"
	envAuthToken       = "WEBTILE_SCRAPE_AUTH_TOKEN" //nolint:gosec // G101: the name of an environment variable, not a credential.
	flagAllowedHost    = "allowed-host"
	flagAutoStarted    = "auto-started"
)

// ServeHandlerConfig is what the serve command tells the HTTP and MCP wiring about the listeners.
type ServeHandlerConfig struct {
	// AuthToken is the Bearer token that the TCP listener requires when it is set. It is empty when none is configured.
	AuthToken string
	// AllowedHosts lists the Host header values, besides the loopback names, that the TCP listener accepts.
	AllowedHosts []string
	// Loopback reports whether the TCP listen address is loopback, or that no TCP listener is served ("off"). A
	// non-loopback listener requires AuthToken on every route except liveness, and so does any listener with a token.
	Loopback bool
	// Logger receives the panic records and the internal failure records of both handlers. Nil means slog.Default().
	Logger *slog.Logger
	// Shutdown, when set, serves POST /v1/daemon/shutdown on both handlers and is called after the answer.
	Shutdown func()
}

// serveHandlersFactory builds the TCP and Unix socket handlers that the serve command runs. Tests substitute a fake.
var serveHandlersFactory = buildServeHandlers

// buildServeHandlers returns the TCP handler and the Unix socket handler for svc. Both serve the HTTP API and the
// stateless Streamable HTTP MCP endpoint over one MCP server named webtile-scrape at serverVersion. The TCP handler checks the
// Host header, and it requires the Bearer token when the listener is not loopback or a token is configured. The Unix
// socket handler checks neither, because its 0600 permissions protect it.
func buildServeHandlers(svc service.Service, serverVersion string, cfg ServeHandlerConfig) (tcp http.Handler, unix http.Handler, err error) {
	mcpHandler := mcpserver.StreamableHTTPHandler(mcpserver.NewServer(svc, serverVersion))
	tcp = httpapi.NewHandler(httpapi.Config{
		Service:      svc,
		AuthToken:    cfg.AuthToken,
		RequireAuth:  !cfg.Loopback || cfg.AuthToken != "",
		CheckHost:    true,
		AllowedHosts: cfg.AllowedHosts,
		MCP:          mcpHandler,
		Logger:       cfg.Logger,
		Shutdown:     cfg.Shutdown,
	})
	unix = httpapi.NewHandler(httpapi.Config{
		Service:   svc,
		CheckHost: false,
		MCP:       mcpHandler,
		Logger:    cfg.Logger,
		Shutdown:  cfg.Shutdown,
	})
	return tcp, unix, nil
}

// stringList collects the values of a repeatable string flag.
type stringList []string

// String returns the values joined by commas, for flag's display.
func (l *stringList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(*l, ",")
}

// Set appends one value.
func (l *stringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// serveFlags holds the values of the serve-specific flags, bound to a flag.FlagSet by bindServeFlags.
type serveFlags struct {
	listen       string
	socket       string
	authToken    string
	allowedHosts stringList
	autoStarted  bool
}

// bindServeFlags registers the serve-specific flags on fs and returns the holder that resolve reads after fs is parsed.
func bindServeFlags(fs *flag.FlagSet) *serveFlags {
	s := &serveFlags{}
	fs.StringVar(&s.listen, flagListen, serveDefaultListen, "HTTP listen address, or off for the Unix socket only; a non-loopback address requires --auth-token")
	fs.StringVar(&s.socket, flagSocket, "", "Unix socket path; empty selects $XDG_RUNTIME_DIR/webtile/scrape/daemon.sock")
	fs.StringVar(&s.authToken, flagAuthToken, "", "Bearer token that every route except liveness requires on a non-loopback listener")
	fs.Var(&s.allowedHosts, flagAllowedHost, "extra Host header value accepted on the TCP listener (repeatable)")
	fs.BoolVar(&s.autoStarted, flagAutoStarted, false, "internal: set when webtile-scrape mcp starts the daemon")
	return s
}

// serveSettings is the resolved serve-specific configuration.
type serveSettings struct {
	listen       string
	socket       string
	authToken    string
	allowedHosts []string
	autoStarted  bool
}

// resolve returns the serve-specific settings: each flag that was set explicitly wins, then its WEBTILE_SCRAPE_* variable from
// getenv when that is not empty, then the built-in default. A variable whose flag was set is not read at all.
func (s *serveFlags) resolve(fs *flag.FlagSet, getenv func(string) string) serveSettings {
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	return serveSettings{
		listen:       flagOrEnv(explicit[flagListen], s.listen, getenv(envListen), serveDefaultListen),
		socket:       flagOrEnv(explicit[flagSocket], s.socket, getenv(envSocket), ""),
		authToken:    flagOrEnv(explicit[flagAuthToken], s.authToken, getenv(envAuthToken), ""),
		allowedHosts: s.allowedHosts,
		autoStarted:  s.autoStarted,
	}
}

// flagOrEnv returns flagValue when the flag was set explicitly, else envValue when it is not empty, else fallback.
func flagOrEnv(explicit bool, flagValue, envValue, fallback string) string {
	switch {
	case explicit:
		return flagValue
	case envValue != "":
		return envValue
	default:
		return fallback
	}
}

// runServe implements "webtile-scrape serve [flags]" and returns the process exit code. The signals of serveSignals drain the
// daemon and stop it.
func runServe(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), serveSignals()...)
	defer stop()
	return executeServe(ctx, args, os.Getenv, stderr)
}

// executeServe runs the serve command with ctx and returns the process exit code: 0 after a clean shutdown, 2 for usage
// and configuration errors, and 1 for other failures. It writes nothing to stdout.
//
// Settings resolve as flags over WEBTILE_SCRAPE_* environment variables over built-in defaults.
func executeServe(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := flag.NewFlagSet("webtile-scrape serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printServeUsage(stderr, fs) }
	serve := bindServeFlags(fs)
	shared := bindGlobalFlags(fs)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: serve takes no positional arguments")
		return exitUsage
	}
	cfg, err := shared.resolve(fs, getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	settings := serve.resolve(fs, getenv)
	loopback, err := daemon.IsLoopback(settings.listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	app.ApplyRuntimeLimits(cfg)
	application, err := app.NewContext(ctx, cfg, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		var cfgErr *app.ConfigError
		if errors.As(err, &cfgErr) {
			return exitUsage
		}
		return exitFailure
	}
	defer func() { _ = application.Close() }()

	// A newer binary asks this daemon to exit through POST /v1/daemon/shutdown when it replaces it.
	ctx, stopServe := context.WithCancel(ctx)
	defer stopServe()
	svc := service.NewLocal(application, version.Version)
	svc.SetAutoStarted(settings.autoStarted)
	tcp, unix, err := serveHandlersFactory(svc, version.Version, ServeHandlerConfig{
		AuthToken:    settings.authToken,
		AllowedHosts: settings.allowedHosts,
		Loopback:     loopback,
		Logger:       logger,
		Shutdown:     stopServe,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitFailure
	}

	err = daemon.Run(ctx, daemon.Options{
		Listen:      settings.listen,
		SocketPath:  settings.socket,
		AuthToken:   settings.authToken,
		AutoStarted: settings.autoStarted,
		Logger:      logger,
	}, tcp, unix)
	var configErr *daemon.ConfigError
	if errors.As(err, &configErr) {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// printServeUsage writes the serve usage and its visible flags to w. The auto-started flag is accepted but not listed.
func printServeUsage(w io.Writer, fs *flag.FlagSet) {
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintln(w, "  webtile-scrape serve [flags]")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	fs.VisitAll(func(f *flag.Flag) {
		if f.Name == flagAutoStarted {
			return
		}
		_, _ = fmt.Fprintf(w, "  --%s\n    \t%s (default %q)\n", f.Name, f.Usage, f.DefValue)
	})
}
