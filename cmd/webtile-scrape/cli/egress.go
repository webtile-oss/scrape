package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/egress"
)

// egressProbeTimeout bounds how long the WireGuard probe waits for a peer handshake.
// Tests shorten this variable to exercise timeout behavior without waiting 10 seconds.
var egressProbeTimeout = 10 * time.Second

// egressDaemonProbe checks whether a running daemon already holds a tunnel. Tests replace it.
var egressDaemonProbe = probeDaemon

// egressProbeResult holds the outcome of probing the configured egress route.
// Both "webtile-scrape egress" and "webtile-scrape doctor" share this result.
type egressProbeResult struct {
	Mode        string
	Route       string
	Config      string
	Permissions string
	Endpoint    string
	Handshake   string
	Error       string
	OK          bool
	TimedOut    bool
}

// egressStatusReport is the JSON representation of egressProbeResult printed by "webtile-scrape egress --json".
type egressStatusReport struct {
	Mode        string `json:"mode"`
	Route       string `json:"route,omitempty"`
	Config      string `json:"config,omitempty"`
	Permissions string `json:"permissions,omitempty"`
	Endpoint    string `json:"endpoint,omitempty"`
	Handshake   string `json:"handshake,omitempty"`
	Error       string `json:"error,omitempty"`
}

func (r egressProbeResult) report() egressStatusReport {
	return egressStatusReport{
		Mode:        r.Mode,
		Route:       r.Route,
		Config:      r.Config,
		Permissions: r.Permissions,
		Endpoint:    r.Endpoint,
		Handshake:   r.Handshake,
		Error:       r.Error,
	}
}

// runEgress implements "webtile-scrape egress <status|direct|wireguard> [flags]" and returns the process exit code.
func runEgress(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return executeEgress(ctx, args, os.Getenv, stdout, stderr)
}

// executeEgress runs the egress command with ctx and returns the process exit code:
// 0 when the selected mode works, 1 when wireguard is selected and the config is bad or no handshake completes,
// and 2 for usage or flag validation errors. Nothing is persisted.
func executeEgress(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webtile-scrape egress", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage:")
		_, _ = fmt.Fprintln(stderr, "  webtile-scrape egress <status|direct|wireguard> [flags]")
		_, _ = fmt.Fprintln(stderr)
		_, _ = fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}
	asJSON := fs.Bool("json", false, "print one JSON object instead of key: value lines")
	shared := bindGlobalFlags(fs)

	positional, err := parseArgs(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}
	if len(positional) != 1 {
		_, _ = fmt.Fprintln(stderr, "webtile-scrape: egress requires a subcommand: status, direct, or wireguard")
		return exitUsage
	}

	sub := positional[0]
	switch sub {
	case "status", "direct", "wireguard":
	default:
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: unknown egress subcommand %q (expected status, direct, or wireguard)\n", sub)
		return exitUsage
	}

	cfg, err := shared.resolve(fs, getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	switch sub {
	case "direct":
		cfg.Egress = config.EgressDirect
	case "wireguard":
		cfg.Egress = config.EgressWireGuard
		if err := cfg.Validate(); err != nil {
			_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
			return exitUsage
		}
	}

	if cfg.Egress == config.EgressWireGuard {
		if ans, ok := egressDaemonProbe(); ok && ans.egressMode == config.EgressWireGuard {
			_, _ = fmt.Fprintln(stderr, "webtile-scrape: note: a daemon already holds a tunnel with this key; the probe can disturb it for one handshake interval")
		}
	}

	res := probeEgress(ctx, cfg)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		_ = enc.Encode(res.report())
	} else {
		writeEgressText(stdout, res)
	}
	if !res.OK {
		return exitFailure
	}
	return exitOK
}

// probeEgress checks the configured egress mode without persisting any configuration.
// In direct mode it reports the host network route. In wireguard mode it validates the
// configuration file permissions and syntax, brings up a temporary userspace tunnel, and
// waits up to egressProbeTimeout for a peer handshake. Output fields never contain key material.
func probeEgress(ctx context.Context, cfg config.Config) egressProbeResult {
	if cfg.Egress != config.EgressWireGuard {
		return egressProbeResult{
			Mode:   config.EgressDirect,
			Route:  "host network (no tunnel)",
			Config: cfg.WGConfig,
			OK:     true,
		}
	}

	res := egressProbeResult{
		Mode:      config.EgressWireGuard,
		Config:    cfg.WGConfig,
		Handshake: "none",
	}
	if strings.TrimSpace(cfg.WGConfig) == "" {
		res.Permissions = "fail (config path is required)"
		res.Error = "wireguard config path is required"
		return res
	}

	wgCfg, mode, err := egress.LoadWireGuardConfigMode(cfg.WGConfig)
	if err != nil {
		var permErr *egress.ConfigPermissionError
		switch {
		case errors.As(err, &permErr), errors.Is(err, os.ErrNotExist),
			strings.HasPrefix(err.Error(), "open wireguard config:"),
			strings.HasPrefix(err.Error(), "stat wireguard config:"):
			res.Permissions = "fail (" + err.Error() + ")"
		default:
			res.Permissions = permOKLabel(mode)
			res.Error = err.Error()
		}
		return res
	}

	res.Permissions = permOKLabel(mode)
	res.Endpoint = strings.Join(wgCfg.EndpointHosts(), ", ")

	probeCtx, cancel := context.WithTimeout(ctx, egressProbeTimeout)
	defer cancel()

	dialer, err := egress.NewWireGuardDialer(probeCtx, wgCfg, slog.New(slog.DiscardHandler))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer func() { _ = dialer.Close() }()

	age, err := dialer.ProbeHandshake(probeCtx)
	if err != nil {
		res.TimedOut = errors.Is(err, context.DeadlineExceeded)
		if !res.TimedOut {
			res.Error = err.Error()
		}
		return res
	}

	res.Handshake = fmt.Sprintf("ok (%s)", age.Round(time.Millisecond))
	res.OK = true
	return res
}

func permOKLabel(mode os.FileMode) string {
	if runtime.GOOS == "windows" {
		return "ok"
	}
	return fmt.Sprintf("ok (%04o)", mode.Perm())
}

func writeEgressText(w io.Writer, res egressProbeResult) {
	_, _ = fmt.Fprintf(w, "mode: %s\n", res.Mode)
	if res.Route != "" {
		_, _ = fmt.Fprintf(w, "route: %s\n", res.Route)
	}
	if res.Config != "" {
		_, _ = fmt.Fprintf(w, "config: %s\n", res.Config)
	}
	if res.Permissions != "" {
		_, _ = fmt.Fprintf(w, "permissions: %s\n", res.Permissions)
	}
	if res.Endpoint != "" {
		_, _ = fmt.Fprintf(w, "endpoint: %s\n", res.Endpoint)
	}
	if res.Error != "" {
		_, _ = fmt.Fprintf(w, "error: %s\n", res.Error)
	}
	if res.Handshake != "" {
		_, _ = fmt.Fprintf(w, "handshake: %s\n", res.Handshake)
	}
}
