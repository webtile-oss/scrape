// Package daemon runs the shared webtile-scrape daemon. It listens on one TCP address and on one Unix domain socket, serves the
// handlers that the caller passes in, and shuts down gracefully. An auto-started daemon also exits after a quiet period,
// and the daemon removes expired batch spill directories while it runs.
//
// The package takes its handlers as plain http.Handler values, so it does not depend on the HTTP API or the MCP server.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/service"
)

// Defaults that Run applies to Options fields left at their zero value.
const (
	defaultListen        = "127.0.0.1:4242"
	defaultDrainTimeout  = 15 * time.Second
	defaultIdleExit      = 15 * time.Minute
	defaultSpillMaxAge   = 24 * time.Hour
	defaultSpillInterval = time.Hour
)

// listenOff is the Listen value that serves the Unix socket only.
const listenOff = "off"

// HTTP server limits from docs/API_AND_MCP_SPEC.md section 3b. No write timeout is set, so a long scrape can finish.
const (
	readHeaderTimeout = 10 * time.Second
	serverIdleTimeout = 120 * time.Second
	maxHeaderBytes    = 64 << 10
)

// Options configures Run. The zero value serves 127.0.0.1:4242 and the default Unix socket, and runs until its context
// is done.
type Options struct {
	// Listen is the TCP address to serve, as host:port, or "off" to serve only the Unix socket (compared without regard to
	// case). It defaults to 127.0.0.1:4242. A non-loopback address requires AuthToken.
	Listen string
	// SocketPath is the Unix socket path. It defaults to DefaultSocketPath. Only TCP is served on Windows.
	SocketPath string
	// AuthToken is the Bearer token for the TCP listener when it is set. Run never logs it.
	AuthToken string
	// AutoStarted marks a daemon that another webtile-scrape process started. It exits once IdleExit passes without a request
	// or an open connection.
	AutoStarted bool
	// IdleExit is the quiet period after which an auto-started daemon exits. It defaults to 15 minutes and is unused
	// otherwise.
	IdleExit time.Duration
	// DrainTimeout bounds the wait for requests in flight during shutdown. It defaults to 15 seconds.
	DrainTimeout time.Duration
	// SpillRoot is the directory of batch spill directories that Run removes when they expire. It defaults to
	// service.SpillRoot.
	SpillRoot string
	// SpillMaxAge is the age after which a spill directory is removed. It defaults to 24 hours.
	SpillMaxAge time.Duration
	// SpillInterval is how often spill cleanup runs after its first sweep. It defaults to one hour.
	SpillInterval time.Duration
	// Logger receives the daemon's structured logs. It defaults to slog.Default.
	Logger *slog.Logger
	// OnListening is called once, after the listeners are up, with the bound TCP address (empty when Listen is "off")
	// and the Unix socket path (empty when no socket is served). It must not block.
	OnListening func(tcpAddr, unixPath string)
}

// ConfigError reports a daemon configuration that must not run, such as a non-loopback listen address without an auth
// token. The CLI exits with code 2 for it.
type ConfigError struct {
	// Message describes the problem and the setting that fixes it.
	Message string
}

// Error returns Message.
func (e *ConfigError) Error() string {
	return e.Message
}

// AlreadyRunningError reports that a live daemon already answers on the Unix socket path.
type AlreadyRunningError struct {
	// Path is the socket path that the live daemon answers on.
	Path string
}

// Error names the path of the live daemon.
func (e *AlreadyRunningError) Error() string {
	return "daemon already running at " + e.Path
}

// IsLoopback reports whether the host of listen, a host:port address, is loopback: an IP in 127.0.0.0/8 or ::1, or the
// name localhost. An empty host, 0.0.0.0 and :: are not loopback. The value "off" reports true, because it opens no TCP
// listener. It returns an error when listen has no port.
func IsLoopback(listen string) (bool, error) {
	if isListenOff(listen) {
		return true, nil
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false, fmt.Errorf("daemon: listen address %q: %w", listen, err)
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false, nil
	}
	return addr.Unmap().WithZone("").IsLoopback(), nil
}

// Run serves tcp on the Listen address and unix on SocketPath until ctx is done, an auto-started daemon goes idle, or a
// server fails. It validates the configuration first, then listens, serves, and shuts down gracefully: it stops accepting
// connections, waits up to DrainTimeout for requests in flight, and closes what remains. The Unix socket file is removed
// by its listener when the listener closes, so a successor that bound the same path meanwhile keeps its socket. Run
// returns nil after a clean or drained shutdown.
//
// Run returns a *ConfigError when Listen cannot be parsed, is not loopback while AuthToken is empty, or is "off" while no
// Unix socket path is available. It returns an *AlreadyRunningError when a live daemon answers on SocketPath.
func Run(ctx context.Context, opts Options, tcp http.Handler, unix http.Handler) error {
	opts = opts.withDefaults()
	loopback, err := IsLoopback(opts.Listen)
	if err != nil {
		return &ConfigError{Message: err.Error()}
	}
	if !loopback && opts.AuthToken == "" {
		return &ConfigError{Message: fmt.Sprintf("daemon: listen address %s is not loopback; set --auth-token or WEBTILE_SCRAPE_AUTH_TOKEN to serve it", opts.Listen)}
	}
	logger := opts.Logger
	listenTCP := !isListenOff(opts.Listen)

	unixPath := ""
	switch {
	case runtime.GOOS == "windows":
		if opts.SocketPath != "" {
			logger.Warn("unix sockets are not served on this OS; serving TCP only", "socket", opts.SocketPath)
		}
	case opts.SocketPath == "":
		logger.Warn("no unix socket path could be determined; serving TCP only")
	default:
		unixPath = opts.SocketPath
		if err := CheckSocketPath(unixPath); err != nil {
			return &ConfigError{Message: "daemon: " + err.Error()}
		}
	}
	if !listenTCP && unixPath == "" {
		return &ConfigError{Message: "daemon: nothing to listen on: --listen is off and no unix socket path is available"}
	}
	if listenTCP && tcp == nil {
		return errors.New("daemon: nil TCP handler")
	}
	if unixPath != "" && unix == nil {
		return errors.New("daemon: nil unix socket handler")
	}

	if opts.SpillRoot == "" {
		root, err := service.SpillRoot()
		if err != nil {
			return fmt.Errorf("daemon: spill root: %w", err)
		}
		opts.SpillRoot = root
	}

	if unixPath != "" {
		if err := ensurePrivateDir(filepath.Dir(unixPath)); err != nil {
			return err
		}
		if err := claimSocketPath(unixPath); err != nil {
			return err
		}
	}
	var tcpLn net.Listener
	tcpAddr := ""
	if listenTCP {
		tcpLn, err = net.Listen("tcp", opts.Listen)
		if err != nil {
			return fmt.Errorf("daemon: listen on %s: %w", opts.Listen, err)
		}
		tcpAddr = tcpLn.Addr().String()
	}
	var unixLn net.Listener
	if unixPath != "" {
		unixLn, err = listenUnix(unixPath)
		if err != nil {
			if tcpLn != nil {
				_ = tcpLn.Close()
			}
			return err
		}
	}

	act := newActivity()
	var endpoints []endpoint
	if tcpLn != nil {
		endpoints = append(endpoints, endpoint{server: newServer(tcp, logger, act), listener: tcpLn})
	}
	if unixLn != nil {
		endpoints = append(endpoints, endpoint{server: newServer(unix, logger, act), listener: unixLn})
	}

	runCtx, stopBackground := context.WithCancel(ctx)
	defer stopBackground()
	var background sync.WaitGroup
	background.Add(1)
	go func() {
		defer background.Done()
		runSpillCleanup(runCtx, logger, opts.SpillRoot, orDefault(opts.SpillMaxAge, defaultSpillMaxAge), orDefault(opts.SpillInterval, defaultSpillInterval))
	}()

	serveErrs := make(chan error, len(endpoints))
	for _, ep := range endpoints {
		go func() { serveErrs <- ep.server.Serve(ep.listener) }()
	}
	pending := len(endpoints)

	logger.Info("daemon listening", "tcp", tcpAddr, "unix", unixPath)
	if opts.OnListening != nil {
		opts.OnListening(tcpAddr, unixPath)
	}

	var idleTick <-chan time.Time
	if opts.AutoStarted {
		ticker := time.NewTicker(idleCheckInterval(opts.IdleExit))
		defer ticker.Stop()
		idleTick = ticker.C
	}
	var runErr error
stop:
	for {
		select {
		case <-ctx.Done():
			break stop
		case <-idleTick:
			if act.idleFor() >= opts.IdleExit {
				logger.Info("auto-started daemon is idle; exiting", "idleExit", opts.IdleExit)
				break stop
			}
		case err := <-serveErrs:
			pending--
			runErr = fmt.Errorf("daemon: serve: %w", err)
			break stop
		}
	}

	logger.Info("daemon shutting down", "drainTimeout", opts.DrainTimeout)
	stopBackground()
	shutdownErr := shutdownEndpoints(ctx, endpoints, opts.DrainTimeout, logger)
	for ; pending > 0; pending-- {
		<-serveErrs
	}
	background.Wait()
	if runErr != nil {
		return runErr
	}
	return shutdownErr
}

// endpoint pairs a listener with the server that serves it.
type endpoint struct {
	server   *http.Server
	listener net.Listener
}

// withDefaults fills the Options fields left at their zero value, except SpillRoot, which Run resolves after validation.
func (o Options) withDefaults() Options {
	if o.Listen == "" {
		o.Listen = defaultListen
	}
	if o.SocketPath == "" {
		o.SocketPath = socketPathDefault()
	}
	o.IdleExit = orDefault(o.IdleExit, defaultIdleExit)
	o.DrainTimeout = orDefault(o.DrainTimeout, defaultDrainTimeout)
	o.SpillMaxAge = orDefault(o.SpillMaxAge, defaultSpillMaxAge)
	o.SpillInterval = orDefault(o.SpillInterval, defaultSpillInterval)
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// orDefault returns d when value is zero, and value otherwise.
func orDefault(value, d time.Duration) time.Duration {
	if value == 0 {
		return d
	}
	return value
}

// newServer returns the server for one listener. Its handler counts activity, and its errors go to logger at warn.
func newServer(h http.Handler, logger *slog.Logger, act *activity) *http.Server {
	return &http.Server{
		Handler:           act.wrap(h),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ConnState:         act.connState,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

// shutdownEndpoints stops every server from accepting connections and waits up to drain for requests in flight. Servers
// still busy after drain are closed, and a warning is logged. The drain timeout itself is not an error. The drain is
// bounded by drain alone: ctx supplies its values, and its cancellation (which starts the shutdown) does not cut it short.
func shutdownEndpoints(ctx context.Context, endpoints []endpoint, drain time.Duration, logger *slog.Logger) error {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drain)
	defer cancel()
	results := make(chan error, len(endpoints))
	for _, ep := range endpoints {
		go func() { results <- ep.server.Shutdown(drainCtx) }()
	}

	var shutdownErr error
	forced := false
	for range endpoints {
		err := <-results
		switch {
		case err == nil:
		case errors.Is(err, context.DeadlineExceeded):
			forced = true
		default:
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("daemon: shutdown: %w", err))
		}
	}
	if forced {
		logger.Warn("drain timeout reached; closing remaining connections", "drainTimeout", drain)
		for _, ep := range endpoints {
			_ = ep.server.Close()
		}
	}
	return shutdownErr
}

// isListenOff reports whether listen is the value "off", which disables the TCP listener. The comparison ignores case.
func isListenOff(listen string) bool {
	return strings.EqualFold(listen, listenOff)
}

// idleCheckInterval returns how often an auto-started daemon checks for idleness: a tenth of idleExit, between 10 ms and
// one second.
func idleCheckInterval(idleExit time.Duration) time.Duration {
	return min(max(idleExit/10, 10*time.Millisecond), time.Second)
}
