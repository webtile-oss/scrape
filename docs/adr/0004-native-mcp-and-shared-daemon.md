# ADR 0004: Built-In Native MCP Server Backed by a Shared Local Daemon

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

AI coding harnesses commonly run multiple concurrent agent sessions or subagents, each spawning its own stdio MCP server process. Two failure modes arise in standard designs:
1. Wrapping a scraping API in a separate Node.js/Python MCP process adds extra runtime startup latency, duplicate packaging, and per-URL JSON-RPC overhead when an agent needs to scrape 30–100 pages.
2. Letting each stdio MCP process manage its own Chromium browser pool causes N concurrent agent sessions to spawn N independent Chromium instances, defeating memory limits and per-host rate caps.

## Decision

1. **Embed a native MCP server directly inside the `webtile-scrape` binary** (`github.com/modelcontextprotocol/go-sdk/mcp`), supporting both stdio (`webtile-scrape mcp`) and Streamable HTTP (`POST /mcp`).
2. **Use a shared local daemon architecture:**
   - `webtile-scrape mcp` connects over a user-owned Unix domain socket (`mode 0600`, or loopback TCP on Windows) to a single `webtile-scrape serve` daemon, auto-starting it behind a file lock if it is not yet running.
   - A `--standalone` flag remains available for single-shot, self-contained execution in tests or ephemeral environments.
3. **Expose a dedicated `scrape_batch` MCP tool** (up to 100 URLs in one tool call with bounded context output and optional spill-to-file) alongside `scrape` and `map`.

## Consequences

### Positive
- Sub-10 ms stdio MCP startup with zero external Node/Python/Docker dependencies.
- Multiple concurrent agent sessions automatically share one browser pool, one per-host rate limiter, and one memory-pressure gate.
- Agents can execute 30–100 URL research storms in a single MCP tool call without blowing up their context window.

### Negative
- Auto-starting a background daemon requires careful lockfile, socket-permission (`0600`), and idle-shutdown handling across Linux, macOS, and Windows, which must be covered by dedicated integration tests in Phase 4.
