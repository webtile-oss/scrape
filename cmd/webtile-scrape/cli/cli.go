// Package cli implements the webtile-scrape command-line dispatch.
//
// Command data goes to stdout and diagnostics go to stderr.
package cli

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/update"
	"github.com/webtile-oss/scrape/internal/version"
)

const (
	exitOK          = 0
	exitFailure     = 1
	exitUsage       = 2
	exitInterrupted = 130
)

const (
	groupPlatform = "platform"
	groupScrape   = "scrape"
)

// command is one registered subcommand: its metadata for usage output and the handler that executes it.
type command struct {
	name    string
	group   string
	summary string
	run     func(args []string, stdout, stderr io.Writer) int
}

// commands is the single registry of CLI subcommands from docs/API_AND_MCP_SPEC.md section 1. Adding a command for a
// new Webtile capability requires adding one entry here without updating a separate switch.
var commands = []command{
	{
		name:    "serve",
		group:   groupPlatform,
		summary: "Start the local HTTP + Streamable HTTP MCP daemon.",
		run:     func(args []string, _, stderr io.Writer) int { return runServe(args, stderr) },
	},
	{
		name:    "mcp",
		group:   groupPlatform,
		summary: "Run a stdio MCP server for AI agents.",
		run:     func(args []string, stdout, stderr io.Writer) int { return runMCP(args, os.Stdin, stdout, stderr) },
	},
	{
		name:    "daemon",
		group:   groupPlatform,
		summary: "Show or stop the shared local daemon (status, stop).",
		run:     runDaemon,
	},
	{
		name:    "setup",
		group:   groupPlatform,
		summary: "Connect the Webtile Scrape MCP server (webtile-scrape) to agent tools: Claude Code, Codex, Grok Build, Pi, opencode.",
		run:     runSetup,
	},
	{
		name:    "scrape",
		group:   groupScrape,
		summary: "Scrape one URL, or a batch file with --batch, and print Markdown or JSON.",
		run:     runScrape,
	},
	{
		name:    "map",
		group:   groupScrape,
		summary: "Discover URLs for a site via sitemap.xml, robots.txt, and homepage links.",
		run:     runMap,
	},
	{
		name:    "doctor",
		group:   groupPlatform,
		summary: "Verify runtime limits, browser binary, daemon health, SSRF guard, and egress route.",
		run:     runDoctor,
	},
	{
		name:    "egress",
		group:   groupPlatform,
		summary: "Manage optional rootless WireGuard egress: status, direct, or wireguard.",
		run:     runEgress,
	},
	{
		name:    "update",
		group:   groupPlatform,
		summary: "Update the standalone binary from GitHub Releases.",
		run: func(args []string, stdout, stderr io.Writer) int {
			return runUpdate(args, version.Version, stdout, stderr, &update.Client{})
		},
	},
	{
		name:    "version",
		group:   groupPlatform,
		summary: "Print version, commit SHA, Go version, and build flags.",
		run:     runVersion,
	},
}

// Execute runs the webtile-scrape command named by args and returns the process exit code.
func Execute(args []string, stdout, stderr io.Writer) int {
	global := flag.NewFlagSet(brand.BinaryName, flag.ContinueOnError)
	global.SetOutput(io.Discard)
	helpShort := global.Bool("h", false, "show usage")
	helpLong := global.Bool("help", false, "show usage")
	versionShort := global.Bool("v", false, "print version")
	versionLong := global.Bool("version", false, "print version")

	if err := global.Parse(args); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}
	if *helpShort || *helpLong {
		printUsage(stdout)
		return exitOK
	}
	if *versionShort || *versionLong {
		return runVersion(global.Args(), stdout, stderr)
	}

	rest := global.Args()
	if len(rest) == 0 {
		printUsage(stdout)
		return exitUsage
	}
	return dispatch(rest[0], rest[1:], stdout, stderr)
}

// dispatch looks up name in commands and runs its handler.
func dispatch(name string, args []string, stdout, stderr io.Writer) int {
	for _, c := range commands {
		if c.name == name {
			return c.run(args, stdout, stderr)
		}
	}
	_, _ = fmt.Fprintf(stderr, "%s: unknown command %s\n", brand.BinaryName, name)
	return exitUsage
}

// runVersion implements "webtile-scrape version".
func runVersion(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: version takes no arguments\n", brand.BinaryName)
		return exitUsage
	}
	_, _ = fmt.Fprintln(stdout, version.Info())
	return exitOK
}

// printUsage writes the command overview to w.
func printUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%s (%s) — %s\n", brand.ProductScrape.Title, brand.BinaryName, brand.Tagline)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintf(w, "  %s <command> [flags]\n", brand.BinaryName)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Commands:")
	for _, c := range commands {
		_, _ = fmt.Fprintf(w, "  %-8s %s\n", c.name, c.summary)
	}
}
