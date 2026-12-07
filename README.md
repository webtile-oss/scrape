# Webtile Scrape (`webtile-scrape`)

**A fast, single-binary, MIT-licensed web scraper and native MCP server in Go—part of [Webtile](https://webtile.sh) ([webtile.sh/scrape](https://webtile.sh/scrape/)). Built for AI agent scrape storms on modest laptops.**

> **Project status:** pre-release (`v0.1.0` not published yet). The `webtile-scrape` binary delivers Tier 1 native HTTP/2 scraping, on-demand Tier 2 Chromium rendering, shared daemon + REST API (`/v1/scrape`, `/v1/batch`, `/v1/map`), native MCP server (`webtile-scrape` over stdio and Streamable HTTP `/mcp`), `setup`, `doctor`, `egress`, and `update`. See [`docs/IMPLEMENTATION_PLAN.md`](docs/IMPLEMENTATION_PLAN.md).

---

## Why Webtile Scrape?

Self-hosted scraping stacks for AI agents commonly require multiple Docker containers, Node.js or Python runtimes, Redis queues, and an always-on headless browser—consuming 2–5 GB of disk space and hundreds of megabytes of RAM at idle. Under parallel agent "scrape storms" (20–100 distinct pages at once), browser-first architectures queue-starve, duplicate DNS lookups, waste bandwidth on images and trackers, and thrash memory on laptops with 8 GB RAM and limited SSD space.

`webtile-scrape` takes a different approach:

- **One static Go binary (~15–25 MB):** Zero Docker, zero Redis, zero Node.js/Playwright wrapper, zero persistent scrape cache.
- **Native HTTP/2 first, browser only when needed:** ~70–85% of agent research URLs (documentation, articles, blogs, XML/RSS/Atom feeds, JSON APIs, plain text, PDFs) finish on the fast native HTTP/2 path in milliseconds without ever launching Chromium.
- **On-demand direct CDP browser pool:** When a page requires JavaScript (SPA shells, explicit `waitFor`, screenshots, or JS challenges), `webtile-scrape` talks directly over Chrome DevTools Protocol (`chromedp`) to your system Chrome/Chromium (or a standalone `chrome-headless-shell`), blocks media/fonts/ads for text formats, flattens open Shadow DOM, and **shuts the browser down after idle timeout** so idle RAM drops back to roughly 20–40 MiB.
- **Built-in native MCP server + clean HTTP REST API:** Agents connect directly over fast stdio MCP (`webtile-scrape mcp`, registered as `webtile-scrape`) or Streamable HTTP (`/mcp`), with a dedicated **`scrape_batch`** tool for scraping up to 100 URLs in a single tool call—plus a lightweight JSON REST API (`POST /v1/scrape`, `POST /v1/batch`, `POST /v1/map`).
- **Storm-grade resource control:** Separate HTTP and browser concurrency pools, per-host concurrency caps, memory-pressure admission control, strict response-body size caps, single-resolve SSRF IP pinning, and immediate cancellation on client disconnect.
- **Optional rootless WireGuard egress:** Built-in userspace WireGuard (`wireguard-go` + `tun/netstack`) via `--egress wireguard` (checked with `webtile-scrape egress status`) to route scrapes through any WireGuard peer fail-closed without Docker, root privileges, or kernel modules.
- **Permissive MIT license:** Built from scratch in Go using only MIT, BSD, and Apache-2.0 dependencies.

---

## Measured Performance

In-house measurements on Linux (20 CPUs, Brave as the Tier 2 browser, `CGO_ENABLED=0`, default flags). Rows marked *(bench)* were measured with the repeatable cgroup v2 benchmark where memory is the scope's `memory.peak` (including the browser process tree) and CPU seconds come from the scope's counters under a background load of ~3. Several memory figures scale with CPU count because extractions run in parallel.

| Metric | Measured |
| --- | --- |
| Binary size (stripped, `CGO_ENABLED=0`) | 20.7 MB *(bench)* |
| Extra browser disk (reusing system Chrome/Chromium) | 0 MB (~280 MB if installing standalone `chrome-headless-shell`) |
| Idle RAM (browser unloaded, before first use) | 24–26 MiB RSS (12–14 MiB by cgroup accounting, *bench*) |
| Idle RAM after a storm (browser reaped) | ~50 MiB one minute after a storm of 160 pages of 2 and 14 MiB (355 MiB peak) |
| Peak RAM — 60-page static/docs storm | 15–90 KB pages: 66–68 MiB on 4 cores, 115–131 MiB on 20 cores; 100–300 KB pages: 168–222 MiB; 2 MiB pages: 266 MiB; 14 MiB pages (60, concurrency 30): 417 MiB; 5 MiB pages (100): 400 MiB (bounded by 512 MiB Go limit and 128 MiB body budget) |
| Peak RAM — mixed storm with Tier 2 browser (default tabs) | *(bench)* 261–270 MiB for 60 pages of one site where half wait 800 ms in the browser (6 default tabs on 20 CPUs, per-host cap 4); 323–328 MiB at per-host cap 30; 403 MiB with 10 tabs |
| Wall time — storms & single requests | 45 live pages across 16 hosts at 30 concurrent: 0.7–1.9 s, 68–91 MiB peak *(bench)*; 60 same-site mixed pages (half browser): 29 s default, 15 s at per-host cap 30, 10 s with 10 tabs; single request: median 0.3 s, p95 0.9 s (18 requests) |
| Persistent scrape cache on disk | 0 bytes |
| MCP stdio startup latency | *(bench)* median 4.9 ms, max 5.7 ms from process start to `initialize` (`mcp --standalone`, 15 runs) |

---

## Architecture Overview

```text
AI Agent / MCP Client / HTTP Client
  │
  ├── stdio JSON-RPC (webtile-scrape mcp) ──► auto-connects to shared local daemon
  └── HTTP 127.0.0.1:4242 (POST /v1/scrape, /v1/batch, /v1/map, /mcp)
                │
                ▼
       [ webtile-scrape daemon (Go) ]
          │
          ├─ Storm Scheduler
          │    • Tier 1 HTTP semaphore (default 32)
          │    • Tier 2 Browser semaphore (default 3 to 6, RAM-gated)
          │    • Per-host concurrency cap (default 4)
          │    • In-flight singleflight coalescing (0 post-request retention)
          │
          ├─ Tier 1: Native HTTP/2 + TLS Client
          │    • Browser-consistent TLS/H2 profiles (utls/fhttp)
          │    • Atomic single-resolve SSRF-pinned dialer
          │    • Native extractors: HTML, XML/RSS/Atom, JSON, Markdown, text, PDF
          │    • SPA / WAF / empty-content escalation detector
          │
          ├─ Tier 2: On-Demand Direct-CDP Browser Pool (chromedp)
          │    • Lazy launch + idle auto-reap (default 90 s)
          │    • In-process SSRF CONNECT proxy (single DNS resolve)
          │    • Blocks images/fonts/media/ads for text formats
          │    • DOM/network-settle wait + open Shadow DOM flattening
          │
          └─ Single-Pass Extractor & Converter
               • Readability main-content extraction + HTML → GFM Markdown
               • Honest metadata envelope (engine, status, blocked, truncated)
```

---

## CLI & MCP Surface

```sh
# Start the local scrape daemon (loopback only by default)
webtile-scrape serve

# Run as a native stdio MCP server (server name "webtile-scrape"; auto-starts/shares the local daemon)
webtile-scrape mcp

# Connect the "webtile-scrape" MCP server to Claude Code, Codex CLI, Grok Build, Pi, and opencode
webtile-scrape setup

# Scrape one or many URLs directly from the terminal
webtile-scrape scrape https://example.com
webtile-scrape scrape --batch urls.txt --format markdown

# Discover URLs for a site without launching Chromium
webtile-scrape map https://example.com

# Inspect environment (browser binary, RAM budget, egress route, health)
webtile-scrape doctor
```

**MCP server & tools (`serverInfo.name: "webtile-scrape"`, `title: "Webtile Scrape"`):**
- `scrape` (*Webtile Scrape*) — Fetches one URL and returns clean Markdown or requested formats (`render: "auto" | "http" | "browser"`, `onlyMainContent`, context-safe `maxChars` truncation) with honest diagnostic metadata.
- `scrape_batch` (*Webtile Scrape Batch*) — Executes a concurrent scrape storm across up to 100 URLs in a single tool call with bounded context output and optional spill-to-file for large payloads.
- `map` (*Webtile Map*) — Fast Tier-1 `sitemap.xml`, `robots.txt`, and same-origin link discovery for a site (never launches Chromium).

**Manual harness registration examples** (automated by `webtile-scrape setup`):
```sh
claude mcp add --scope user webtile-scrape -- webtile-scrape mcp
codex mcp add webtile-scrape -- webtile-scrape mcp
pi mcp add webtile-scrape -- webtile-scrape mcp
opencode mcp add webtile-scrape --global -- webtile-scrape mcp
```

*(Web search is intentionally out of scope for v1; pair `webtile-scrape` with your preferred search tool.)*

---

## Install & Update

> Pre-release: packaging ships with `v0.1.0` (Phase 6). Until then, build from source with `go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest`.

| Method | Install | Update |
| --- | --- | --- |
| Homebrew (macOS/Linux) | `brew install webtile-oss/tap/webtile-scrape` | `brew upgrade webtile-scrape` |
| Scoop (Windows) | `scoop install webtile-scrape` | `scoop update webtile-scrape` |
| Linux packages | `.deb` / `.rpm` / `.apk` from GitHub Releases | install the newer package |
| Go | `go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest` | same command |
| Standalone binary | download from GitHub Releases | `webtile-scrape update` |

Background release checks are off by default. `webtile-scrape setup` asks once whether `webtile-scrape mcp` may check GitHub Releases once a day; unless you say yes (or pass `--yes` with no setting file yet, or `--update-check=on`), nothing is sent. When enabled and a newer release is out, your agent tells you once per session and asks before updating; turn it off at any time with `webtile-scrape setup --update-check=off` or `WEBTILE_SCRAPE_UPDATE_CHECK=off`.

One command installs `webtile-scrape` for the current user and connects it to your agents:

```sh
# macOS and Linux
curl -fsSL https://raw.githubusercontent.com/webtile-oss/scrape/main/scripts/install.sh | sh
```

```powershell
# Windows (PowerShell 5.1 or 7)
irm https://raw.githubusercontent.com/webtile-oss/scrape/main/scripts/install.ps1 | iex
```

Both installers check the release archive against `checksums.txt`, install into a user folder (`~/.local/bin`, or `%LOCALAPPDATA%\Programs\webtile-scrape`), offer to add it to `PATH`, and then run `webtile-scrape setup`, which shows its plan and asks once before it changes anything. Root and Administrator runs are refused unless `ALLOW_ROOT=1`; a binary owned by a package manager, or a file that is not a `webtile-scrape` binary, is not overwritten unless `FORCE=1`. `VERSION`, `INSTALL_DIR` and `NO_SETUP=1` change the defaults; `sh -s -- --no-setup` skips setup from the pipe. Windows on ARM64 installs the amd64 build, which runs under emulation.

`webtile-scrape setup` registers the `webtile-scrape` MCP server (`webtile-scrape mcp`) in Claude Code, Codex CLI, Grok Build (or Cursor's `~/.cursor/mcp.json` under `mcpServers["webtile-scrape"]` when `grok` is not installed), Pi and opencode, at user scope. Run it again at any time; `--harness claude,codex` limits it to some tools, `--dry-run` prints the plan only, `--yes` skips the question, and `--undo` removes what it added. On Windows with Scoop: `scoop bucket add webtile-oss https://github.com/webtile-oss/scoop-bucket`, then `scoop install webtile-scrape` and `webtile-scrape setup`.

---

## Documentation

| Document | Contents |
| --- | --- |
| [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) | Complete system design: packages, two-tier pipeline, storm scheduler, CDP pool, extractors, daemon/MCP sharing, and memory budgets |
| [`docs/API_AND_MCP_SPEC.md`](docs/API_AND_MCP_SPEC.md) | CLI commands, MCP tool schemas, `/v1` HTTP REST endpoints, and response/error envelopes |
| [`docs/SECURITY_AND_EGRESS.md`](docs/SECURITY_AND_EGRESS.md) | SSRF defense-in-depth, browser sandboxing, loopback/auth defaults, and optional rootless WireGuard egress design |
| [`docs/IMPLEMENTATION_PLAN.md`](docs/IMPLEMENTATION_PLAN.md) | Phased engineering roadmap (Phases 0–6), Go package tree, verified permissive dependencies, test matrix, and release checklist |
| [`docs/adr/`](docs/adr/) | Architecture Decision Records explaining key trade-offs |
| [`CONTRIBUTING.md`](CONTRIBUTING.md) | MIT licensing rules, Go coding standards, and contribution workflow |
| [`SECURITY.md`](SECURITY.md) | Threat model and vulnerability disclosure policy |

---

## License

Webtile Scrape (`webtile-scrape`) is original open-source software by [Webtile](https://webtile.sh), licensed under the [MIT License](LICENSE).
