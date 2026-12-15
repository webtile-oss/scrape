package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/version"
)

// runDaemon implements "webtile-scrape daemon status|stop".
func runDaemon(args []string, stdout, stderr io.Writer) int {
	usage := func(w io.Writer) {
		_, _ = fmt.Fprintln(w, "Usage:")
		_, _ = fmt.Fprintln(w, "  webtile-scrape daemon <status|stop> [--json] [--socket <path>] [--tcp] [--listen <addr>] [--auth-token <token>]")
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "  status  Show whether the shared daemon runs, its version, and what this binary does with it.")
		_, _ = fmt.Fprintln(w, "  stop    Stop the shared daemon; the next MCP start launches a fresh one.")
	}
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	sub := args[0]
	switch sub {
	case "-h", "--help", "help":
		usage(stdout)
		return exitOK
	case "status", "stop":
	default:
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: unknown daemon command %q\n", sub)
		usage(stderr)
		return exitUsage
	}

	fs := flag.NewFlagSet("webtile-scrape daemon "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the result as JSON")
	m := bindMCPFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: daemon %s takes no positional arguments\n", sub)
		return exitUsage
	}
	s := m.resolve(fs, os.Getenv)
	if err := s.validateSocket(); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: %v\n", err)
		return exitUsage
	}
	opts := daemon.EnsureOptions{SocketPath: s.socketPath(), ListenAddr: s.listen, AuthToken: s.authToken}
	ctx := context.Background()

	if sub == "status" {
		st := daemon.Inspect(ctx, opts, version.Version)
		if *asJSON {
			return writeDaemonJSON(stdout, stderr, st)
		}
		switch {
		case !st.Running:
			_, _ = fmt.Fprintf(stdout, "daemon: not running (%s)\n", st.Endpoint)
		case st.Warning != "":
			_, _ = fmt.Fprintf(stdout, "daemon: running version %s at %s; %s\n", st.Version, st.Endpoint, st.Warning)
		default:
			_, _ = fmt.Fprintf(stdout, "daemon: running version %s at %s\n", st.Version, st.Endpoint)
		}
		return exitOK
	}

	res, err := daemon.StopDaemon(ctx, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: daemon stop: %v\n", err)
		return exitFailure
	}
	if *asJSON {
		return writeDaemonJSON(stdout, stderr, res)
	}
	if !res.Running {
		_, _ = fmt.Fprintln(stdout, "daemon: not running")
		return exitOK
	}
	pid := ""
	if res.PID > 0 {
		pid = fmt.Sprintf(", pid %d", res.PID)
	}
	_, _ = fmt.Fprintf(stdout, "daemon: stopped version %s (%s%s)\n", res.Version, res.Method, pid)
	return exitOK
}

func writeDaemonJSON(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		_, _ = fmt.Fprintf(stderr, "webtile-scrape: encode json: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// inspectDefaultDaemon reports the daemon on the default Unix socket, or on the default TCP address when no socket
// daemon answers. It never starts or stops one.
func inspectDefaultDaemon() daemon.Status {
	ctx := context.Background()
	if socket := daemon.DefaultSocketPath(); socket != "" {
		if st := daemon.Inspect(ctx, daemon.EnsureOptions{SocketPath: socket, ListenAddr: daemonTCPAddress}, version.Version); st.Running {
			return st
		}
	}
	return daemon.Inspect(ctx, daemon.EnsureOptions{ListenAddr: daemonTCPAddress}, version.Version)
}

// mcpCheckTimeout bounds the doctor MCP check, which may start or replace the daemon.
const mcpCheckTimeout = 45 * time.Second

// mcpCheckURL is a loopback URL. The daemon's SSRF guard refuses it (or, with --allow-private, the fetch fails at once),
// so the check proves that a tool call reaches the daemon without sending anything to the network.
const mcpCheckURL = "http://127.0.0.1:9/"

// checkMCPStart runs "<binary> mcp" as a harness does, completes the MCP handshake, lists the tools and calls the scrape
// tool with mcpCheckURL. Any answer from the daemon passes; a failure to reach the daemon fails with its message.
func checkMCPStart() (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), mcpCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "mcp") //nolint:gosec // G204: this binary with a fixed argument.
	cmd.Stderr = io.Discard
	client := mcp.NewClient(&mcp.Implementation{Name: brand.BinaryName + "-doctor", Version: version.Version}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return 0, fmt.Errorf("MCP handshake failed: %w", err)
	}
	defer func() { _ = session.Close() }()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("listing MCP tools failed: %w", err)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "scrape", Arguments: map[string]any{"url": mcpCheckURL}})
	if err != nil {
		return len(tools.Tools), fmt.Errorf("calling the scrape tool failed: %w", err)
	}
	if res.IsError {
		var text strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		if strings.Contains(text.String(), "cannot reach the shared") || strings.Contains(text.String(), "daemon unreachable") {
			return len(tools.Tools), errors.New(text.String())
		}
	}
	return len(tools.Tools), nil
}
