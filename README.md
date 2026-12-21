<a href="https://webtile.sh/scrape/">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/banner-dark.gif">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/banner-light.gif">
    <img alt="Webtile Scrape: web pages to clean Markdown for AI agents. A Bayer-dithered open hand holds a single yellow river stone with slow concentric ripples." src="docs/assets/banner-light.gif" width="100%">
  </picture>
</a>

Webtile Scrape fetches web pages for AI agents and hands back clean Markdown. It is one static Go binary that works as a command, a local daemon, an HTTP API and an MCP server.

Most pages never touch a browser: they finish on its own HTTP/2 client. Pages that need JavaScript go to your installed Chrome or Chromium, which starts on demand and shuts down after 90 seconds without work. Nothing is cached on disk.

## Install

macOS and Linux:

```sh
curl -fsSL https://webtile.sh/install | sh
```

Windows, in PowerShell 5.1 or 7:

```powershell
irm https://webtile.sh/install.ps1 | iex
```

One installer covers every Webtile tool, so it asks which ones you want: Scrape, Focus or Track. It checks each release archive against `checksums.txt`, installs into your user folder (`~/.local/bin`, or `%LOCALAPPDATA%\Programs\webtile`) and then runs setup, which shows its plan and asks once before it changes anything.

Scripts and agents can skip the questions with `curl -fsSL https://webtile.sh/install | sh -s -- --products scrape --yes`, or on Windows `& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products scrape -Yes`.

Or build from source:

```sh
go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest
webtile-scrape setup
```

<details>
<summary>Other ways to install, and how to update</summary>

| Method | Install | Update |
| --- | --- | --- |
| Homebrew (macOS, Linux) | `brew install webtile-oss/tap/webtile-scrape` | `brew upgrade webtile-scrape` |
| Scoop (Windows) | `scoop bucket add webtile-oss https://github.com/webtile-oss/scoop-bucket`<br>`scoop install webtile-oss/webtile-scrape` | `scoop update webtile-scrape` |
| Linux packages | `.deb`, `.rpm` or `.apk` from [Releases](https://github.com/webtile-oss/scrape/releases) | install the newer package |
| Go 1.27 or later | `go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest` | the same command |
| Scrape-only installer | `curl -fsSL https://raw.githubusercontent.com/webtile-oss/scrape/main/scripts/install.sh \| sh`<br>`irm https://raw.githubusercontent.com/webtile-oss/scrape/main/scripts/install.ps1 \| iex` | `webtile-scrape update` |
| Standalone binary | an archive from [Releases](https://github.com/webtile-oss/scrape/releases) | `webtile-scrape update` |

After a package manager install, run `webtile-scrape setup` to connect your agents.

The Scrape-only installers put the binary in `~/.local/bin`, or `%LOCALAPPDATA%\Programs\webtile-scrape` on Windows. Their options: `VERSION`, `INSTALL_DIR` and `NO_SETUP=1` change the defaults, and `sh -s -- --no-setup` skips setup from the pipe. The installers refuse to run as root or Administrator unless `ALLOW_ROOT=1`. They do not overwrite a binary owned by a package manager, or a file that is not a `webtile-scrape` binary, unless `FORCE=1`. Windows on ARM64 gets the amd64 build, which runs under emulation.

</details>

## Connect your agents

```sh
webtile-scrape setup
```

Setup registers the `webtile-scrape` MCP server at user scope in Claude Code, Codex CLI, Grok Build, Pi and opencode (on macOS it registers the absolute path of the binary, because an app started from the desktop has no shell `PATH`), and installs the `webtile-scrape` agent skill (`SKILL.md`) so agents know how to call it; Codex gets it under `$CODEX_HOME/skills`. It reads each tool's configuration files to see what is registered, so `webtile-scrape setup --undo` and `webtile-scrape doctor` start no agent tool. When `grok` is not installed, it writes Cursor's `~/.cursor/mcp.json` instead. Run it again at any time. `--harness claude,codex` limits it to some agents, `--skill project` writes the skill into the current folder (`--skill off` skips it), `--dry-run` prints the plan only, `--yes` skips the question and `--undo` removes what it added.

<details>
<summary>Register by hand</summary>

```sh
claude mcp add --scope user webtile-scrape -- webtile-scrape mcp
codex mcp add webtile-scrape -- webtile-scrape mcp
grok mcp add webtile-scrape -- webtile-scrape mcp
pi mcp add webtile-scrape -- webtile-scrape mcp
opencode mcp add webtile-scrape --global -- webtile-scrape mcp
```

Any other MCP client takes the same command in its JSON configuration:

```json
{
  "mcpServers": {
    "webtile-scrape": { "command": "webtile-scrape", "args": ["mcp"] }
  }
}
```

</details>

Once a day, `webtile-scrape mcp` asks GitHub Releases whether a newer version is out. When one is, your agent offers you the update, and brings it up again later if you put it off. Nothing is installed unless you agree. Turn the check off with `webtile-scrape setup --update-check=off` or `WEBTILE_SCRAPE_UPDATE_CHECK=off`.

## What your agent gets

The MCP server is named `webtile-scrape` (title Webtile Scrape) and has three tools:

- **`scrape`** fetches one URL and returns Markdown, or the formats you ask for. `render` chooses `auto`, `http` or `browser`, `onlyMainContent` (on by default) keeps the article and drops the page around it, and `maxChars` cuts the result to fit the context. Every result says which engine fetched it and whether it was blocked or truncated.
- **`scrape_batch`** scrapes up to 100 URLs in one call. When the batch passes 80,000 characters, full pages go to files and the agent gets excerpts and file paths.
- **`map`** lists a site's URLs from `sitemap.xml`, `robots.txt` and same-origin links. It never starts Chromium.

Web search is not included. Use it next to the search tool you already have.

## From the terminal

```sh
webtile-scrape scrape https://example.com                # one page to Markdown
webtile-scrape scrape --batch urls.txt --format markdown # up to 100 URLs from a file
webtile-scrape map https://example.com                   # a site's URLs, no browser
webtile-scrape serve                                     # daemon on 127.0.0.1:4242
webtile-scrape doctor                                    # browser, memory budget, egress, health, agent tool configuration (--json for the full scan)
webtile-scrape daemon status                             # the shared daemon; daemon stop stops it
```

The daemon serves `POST /v1/scrape`, `POST /v1/batch`, `POST /v1/map` and Streamable HTTP MCP on `/mcp`:

```sh
curl -sS http://127.0.0.1:4242/v1/scrape \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://example.com","formats":["markdown"],"render":"auto"}'
```

## Measured

Measured in-house on Linux with 20 CPUs, Brave as the browser, a `CGO_ENABLED=0` build and default flags. Binary sizes are `stat` byte counts of `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w"` (matching `make build`, Go 1.27.5) at commit `8ec83df` (`v0.1.0` baseline), cross-compiled for the other targets. Figures marked bench come from a repeatable cgroup v2 benchmark: memory is the scope's `memory.peak`, including the browser process tree, and CPU seconds come from the scope's counters under a background load of about 3. Several memory figures grow with CPU count because extractions run in parallel.

| Workload | Result |
| --- | --- |
| Binary size, stripped, `CGO_ENABLED=0` | 22.1 MB on linux/amd64 (22,130,848 bytes, 21.1 MiB), 20.8 MB on linux/arm64, 21.4 MB on macOS arm64, 22.7 MB on macOS amd64, 22.6 MB on Windows amd64 |
| MCP stdio start to `initialize`, `mcp --standalone`, 15 runs | 4.9 ms median, 5.7 ms max (bench) |
| Idle, before the browser is first used | 24–26 MiB RSS, or 12–14 MiB by cgroup accounting (bench) |
| Idle one minute after a storm of 160 pages of 2 and 14 MiB (355 MiB peak) | about 50 MiB, browser shut down |
| 45 live pages on 16 hosts, 30 at once | 0.7–1.9 s, 68–91 MiB peak (bench) |
| One live page, 18 requests | 0.3 s median, 0.9 s p95 |
| 60 static pages of 15–90 KB | 66–68 MiB peak on 4 cores, 115–131 MiB on 20 cores |
| 60 static pages of 100–300 KB | 168–222 MiB peak |
| 60 static pages of 2 MiB | 266 MiB peak |
| 60 static pages of 14 MiB, 30 at once | 417 MiB peak |
| 100 static pages of 5 MiB | 400 MiB peak, held by the 512 MiB Go memory limit and the 128 MiB body budget |
| 60 pages of one site, half waiting 800 ms in the browser, 6 tabs, 4 per host | 29 s, peak 261–270 MiB (bench) |
| The same, 30 per host | 15 s, peak 323–328 MiB (bench) |
| The same, 10 tabs | 10 s, peak 403 MiB (bench) |
| Extra disk for the browser, using the system Chrome or Chromium | 0 MB (about 280 MB to install `chrome-headless-shell` instead) |
| Scrape cache on disk | 0 bytes |

Head-to-head results against Firecrawl, Crawl4AI and Jina Reader on 100 mirrored pages are in [`docs/benchmarks/METHOD.md`](docs/benchmarks/METHOD.md) and [`docs/benchmarks/results-2026-12-06.json`](docs/benchmarks/results-2026-12-06.json).

## How it works

```text
agent, CLI or HTTP client
  ├─ stdio MCP: webtile-scrape mcp ─┐   starts or joins the shared local daemon
  └─ HTTP 127.0.0.1:4242 ───────────┤
                                    ▼
  scheduler     32 HTTP slots, 3–6 browser tabs gated by free RAM, 4 per host,
                identical in-flight requests fetched once
  HTTP/2        browser-consistent TLS, one DNS lookup pinned for the whole request,
                HTML, XML and feeds, JSON, Markdown, text and PDF extracted natively
  Chromium      direct CDP, launched on demand, closed after 90 s idle,
                images, fonts, media and ads blocked for text formats
  extractor     Readability main content to GitHub-flavoured Markdown
```

A page moves to Chromium when it is an empty single-page-app shell, shows a challenge, asks for a screenshot or `waitFor`, or when you pass `render: "browser"`.

## Security

- Every fetch, redirect hop and browser subresource resolves DNS once and pins the address. Private, loopback, link-local, CGNAT, multicast and cloud metadata addresses are refused. `--allow-private` opens the private ranges for a LAN or loopback service, but cloud metadata addresses stay refused.
- The daemon listens on `127.0.0.1:4242` and a `0600` Unix socket. It refuses to bind any other address unless `WEBTILE_SCRAPE_AUTH_TOKEN` or `--auth-token` is set.
- Chromium keeps its own OS sandbox and never inherits a `WEBTILE_*` environment variable, so a page cannot read your token or WireGuard configuration. In a container that runs as root, Chromium's sandbox cannot start: pass `--browser-no-sandbox` there, and only there. `webtile-scrape doctor` warns when root runs without it.
- `--egress wireguard` sends every scrape through a WireGuard peer in user space, with no root, kernel module or Docker. If the tunnel is down, scrapes fail instead of leaving by the host network. `webtile-scrape egress status` shows the route.

A hardened systemd user unit is in [`deploy/webtile-scrape.service`](deploy/webtile-scrape.service) and a non-root container build in [`deploy/Dockerfile`](deploy/Dockerfile). Report vulnerabilities as described in [`SECURITY.md`](SECURITY.md).

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md): packages, the two-tier pipeline, scheduler, browser pool, daemon sharing and memory budgets
- [`docs/API_AND_MCP_SPEC.md`](docs/API_AND_MCP_SPEC.md): commands, MCP tool schemas, the `/v1` HTTP API and error envelopes
- [`docs/SECURITY_AND_EGRESS.md`](docs/SECURITY_AND_EGRESS.md): SSRF pinning, browser sandboxing, authentication and WireGuard egress
- [`docs/adr/`](docs/adr/): architecture decision records
- [`CONTRIBUTING.md`](CONTRIBUTING.md): licensing rules, Go standards and offline tests

## License

MIT. Webtile Scrape is written from scratch by [Webtile Studios](https://webtile.sh) and depends only on MIT, BSD and Apache-2.0 licensed modules. See [LICENSE](LICENSE).

<p>
  <a href="https://webtile.sh">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="docs/assets/studio-mark-dark.svg">
      <source media="(prefers-color-scheme: light)" srcset="docs/assets/studio-mark-light.svg">
      <img alt="Webtile Studios" src="docs/assets/studio-mark-light.svg" height="16" align="absmiddle">
    </picture>
    &nbsp;<strong>Webtile Studios</strong>
  </a>
</p>
