# Webtile Scrape (`webtile-scrape`) CLI, MCP, and HTTP API Specification

This document defines the public wire contracts for **Webtile Scrape** ([`webtile.sh`](https://webtile.sh)), shipped as the `webtile-scrape` CLI binary:
1. Command-line interface (`webtile-scrape`)
2. Native Model Context Protocol (MCP) server (`webtile-scrape`, served over `webtile-scrape mcp` stdio and `POST /mcp`)
3. Standalone HTTP REST API (`POST /v1/scrape`, `POST /v1/batch`, `POST /v1/map`, health and metrics endpoints)

*(Web search endpoints and tools are intentionally excluded from v1.)*

---

## 1. CLI Specification

Configuration precedence follows standard 12-factor ordering: **CLI flags > environment variables (`WEBTILE_SCRAPE_*`) > config file (`$XDG_CONFIG_HOME/webtile-scrape/config.toml`) > built-in defaults**.

All logs are written as structured `slog` output to **`stderr`**. Command data output and MCP JSON-RPC frames go exclusively to **`stdout`**.

### Commands

| Command | Purpose |
| --- | --- |
| `webtile-scrape serve [flags]` | Start the local HTTP + Streamable HTTP MCP daemon (default bind `127.0.0.1:4242` + Unix socket). |
| `webtile-scrape mcp [flags]` | Run a stdio MCP server for AI agents (auto-connects to or starts the shared local daemon; `--standalone` runs in-process). |
| `webtile-scrape scrape <url> [flags]` | Scrape a single URL and print Markdown (or JSON with `--json`) to `stdout`. |
| `webtile-scrape scrape --batch <file\|-> [flags]` | Scrape newline-delimited URLs concurrently through the storm scheduler and emit NDJSON or save per-URL files to `--out-dir`. |
| `webtile-scrape map <url> [flags]` | Discover URLs for a site via `sitemap.xml`, `robots.txt`, and homepage links (Tier 1 HTTP only). |
| `webtile-scrape setup [--yes] [--harness list] [--dry-run] [--undo] [--allow-root] [--update-check=on\|off] [--skill user\|project\|off]` | Connect the `webtile-scrape` stdio MCP server (`webtile-scrape mcp`) to the agent tools on this machine (Claude Code, Codex CLI, Grok Build, Pi, opencode) at user scope, install the agent skill that tells them how to scrape, and optionally enable the daily release check, after showing the plan and asking. |
| `webtile-scrape doctor [--json] [--skip-mcp]` | Verify Go runtime limits, host memory, detected Chromium/Chrome binary, `pdftotext` availability, daemon health, SSRF guard status, egress route, daily update check status, and what each installed agent tool has configured for `webtile-scrape` (read from its configuration files, no tool is started). `--json` prints the checks and the harness scan as one JSON document. |
| `webtile-scrape egress <status\|direct\|wireguard> [--json]` | Inspect and probe optional rootless WireGuard egress mode (non-persistent; see [`SECURITY_AND_EGRESS.md`](SECURITY_AND_EGRESS.md)). |
| `webtile-scrape update [--check] [--version vX.Y.Z]` (security rules: [`SECURITY_AND_EGRESS.md`](SECURITY_AND_EGRESS.md) section 4b) | Update the standalone binary from GitHub Releases (checksum-verified, atomic) and refresh the release-check cache. Refuses to overwrite package-manager-owned installs and prints the matching upgrade command instead (Phase 6). |
| `webtile-scrape version` | Print version, commit SHA, Go version, and build flags. |

Phase 1 `scrape` flags (extended in Phase 2 with `--wait-for <ms>`, `--mobile`, `--screenshot-full-page`, `--format screenshot` (PNG bytes on stdout, or a data URI with `--json`), and `--batch <file|->`, see below): `--format markdown|html|rawHtml|links|images` (one value, default `markdown`), `--json`, `--render auto|http|browser` (`browser` returns `BROWSER_UNAVAILABLE` until Phase 3), `--only-main-content` (default `true`), `--timeout-ms` (default `30000`), `--max-chars` (default `100000`), `--header "Key: Value"` (repeatable), plus the global flags `--tls-profile`, `--allow-private`, `--max-body-mb`, `--dns-cache`, `--log-level`. Configuration precedence is currently flags > environment variables > defaults; the config-file layer is not implemented yet.

`webtile-scrape scrape --batch <file|->` reads up to 100 URLs (one per line; blank lines and `#` comments ignored) and scrapes them concurrently through the storm scheduler with the shared flags applied to every URL. It writes one NDJSON object per URL to stdout as each finishes: `{"index":0,"url":"...","success":true,"<format field>":"...","metadata":{...}}` or `{"index":0,"url":"...","success":false,"code":"...","error":"..."}`. With `--out-dir <dir>` the content is written to `<dir>/NNN.<ext>` and the metadata or error to `<dir>/NNN.json` (NNN is the zero-padded input index), and the NDJSON lines carry `"file"` instead of the content. Exit codes: `0` all succeeded, `3` some succeeded, `1` all failed, `2` usage error, `130` interrupted by `SIGINT` or `SIGTERM` (only the items that completed before the interrupt are written). Batch usage rules: a positional URL together with `--batch`, `--out-dir` without `--batch`, an empty input, or more than 100 URLs (reading stops at the 101st URL; the input is also capped at 1 MiB) is exit `2`; `index` is the zero-based input ordinal; `rawHtml` is written as `.html`, links as `.links.txt`, images as `.images.txt`, screenshots as `.png`; `NNN.json` holds the metadata on success and `{success, code, error}` on failure; existing output files are never overwritten (exit `2`); a write failure is reported as `INTERNAL_ERROR`. `--screenshot-full-page` without `--format screenshot` is a usage error (exit `2`). `--min-free-ram-mb 0` means no memory floor.

`webtile-scrape map <url>` flags: `--search`, `--include-subdomains`, `--limit` (1..1000, default 100), `--timeout-ms` (1000..60000, default 15000), `--json`.

`webtile-scrape doctor` prints one `OK|WARN|FAIL <label>: <detail>` line per check (runtime, host memory, browser binary, `pdftotext`, SSRF self-test, allow-private, egress, daemon, update check, then the `harness <tool>` lines described below) and exits `1` only if a check fails (`FAIL`); `WARN` marks a degraded or unverified check (for example a browser binary that does not report a version, a WireGuard handshake timeout, or a running `direct` daemon that disagrees with `wireguard` configuration). The runtime line reports the effective Go memory limit. The daemon check probes `/health/liveness` and `/health/readiness` on the default socket or address and reports the version, or `not running (webtile-scrape mcp starts one on demand)`. When a daemon is already running, the egress check reuses its readiness `egressMode` without opening a second WireGuard tunnel (`OK egress: wireguard (served by the running daemon)`, or `WARN` when the daemon is `direct` and the invocation requests `wireguard`); otherwise in `wireguard` mode it probes config permissions and handshake (`FAIL` on missing/bad config or permissions, `WARN` on handshake timeout). The `update check` line reports the effective state (`on` or `off`), where it comes from (`set by WEBTILE_SCRAPE_UPDATE_CHECK`, `set in the setting file`, or `not set (default)`), and the cached release check (`last checked <RFC3339 UTC>, latest <version>`, `never checked`, or `the cache cannot be read: <error>`); it reports `WARN` if the user directories are unknown or the setting file is unreadable, and never `FAIL` (an invalid `WEBTILE_SCRAPE_UPDATE_CHECK` value exits `2`). A setting or cache path whose parent is a regular file (an XDG directory that a sandbox points below a file) counts as no file, not as unreadable. On Windows the browser line reads the version from the newest `a.b.c.d` folder next to the binary (`Chrome <version>` or `Microsoft Edge <version>`) without starting the browser; when there is no such folder and the binary prints nothing, the line is `OK browser binary: version not reported on Windows at <path>`, because Chrome and Edge print no version to a console on Windows. On Linux, when the effective user is root and `--browser-no-sandbox` is off, doctor adds `WARN browser sandbox: running as root: Chromium refuses to start as root without --browser-no-sandbox (set it only in an isolated container)`; the exit code stays `0`.

The `harness <tool>` lines come from `internal/harnesscan`, a read-only scan of the agent tools (Claude Code, Antigravity, Codex CLI, Grok Build, Cursor, Pi, opencode). It runs no subprocess, starts no MCP server or daemon, writes nothing, and opens only the files that name MCP servers, plugins, packages and skills (never an authentication file); it never copies environment values, headers, arguments or URL credentials into its result. Each installed tool, or tool that holds a `webtile-scrape` entry, gets a summary line (where the tool is installed, whether and in which file `webtile-scrape` is registered, other scopes that hold an entry, overlapping servers and plugins), then one `WARN` or `FAIL` line per problem: a second install of the tool that shadows the first (`dual_install_shadow`), an entry that is switched off (`server_disabled`), an entry whose command does not exist (`command_missing`, `FAIL`), is not on `PATH` (`command_not_found`, `FAIL`) or is a bare name that an app started from the macOS desktop cannot resolve (`bare_command_macos_gui`), a configuration folder variable that is a relative path (`relative_config_dir_env`), the `pi-mcp-adapter` package that makes Pi ignore `mcp.json` (`shadowed_by_pi_mcp_adapter`), an entry in Claude Code's `settings.json` (`legacy_settings_mcpservers`), a Codex skill that `CODEX_HOME` makes Codex ignore (`skill_location_ignored`), and a configuration file that cannot be read (`config_invalid`, `config_unreadable`, `config_too_large`). `doctor --json` prints `{"ok": <no FAIL>, "checks": [{"status","label","detail"}], "scan": {"product","os","harnesses": [{"name","installed","binaries","configDir","userFiles","servers","competing","skills","findings"}]}}`; each finding has a stable `code`, a `severity` (`info`, `warn`, `error`), a `message` and a `path`. The exit status is `1` only when a check is `FAIL`.

`webtile-scrape setup` finds the agent tools (on `PATH`, and on macOS also in `/opt/homebrew/bin`, `/usr/local/bin` and `~/.local/bin`, which a program started from the desktop does not have on its `PATH`) and prints one plan line per tool (`add`, `update`, `already added, not touched`, `remove`, `not added, nothing to remove`, or why a tool is skipped) with the exact command it will run. It reads the state of each tool from the tool's configuration files with the read-only harness scan (see `doctor`): no tool command is run to ask, so a plan, a `--dry-run`, a no-terminal run and every `--undo` start no MCP server and leave nothing behind. Warnings of the scan about a tool (a second install, a switched-off entry, a command that does not exist, an adapter that shadows the configuration) are printed under the tool's plan line as `note: ...`. Changes run only after a yes: `--yes`, or an answer read from the controlling terminal (`/dev/tty`, so it works after `curl … | sh`). Without a terminal and without `--yes` it changes nothing, exits `0`, and prints the command to run again, repeating `--harness` and `--undo`, with the binary quoted for the shell (`& "…\webtile-scrape.exe" setup --yes` on Windows). It registers the `webtile-scrape` MCP server using `webtile-scrape mcp` under the bare name when `PATH` resolves to the running binary, and under its absolute path otherwise. **On macOS it always registers the absolute path**, with symbolic links left alone (`/opt/homebrew/bin/webtile-scrape` or `~/.local/bin/webtile-scrape`, never a Cellar path), because a tool started from the desktop has `PATH=/usr/bin:/bin` and cannot resolve a bare name (exit status 127); the agent skill still names the bare command, which an agent resolves through its shell. A registered entry whose command does not exist, is not on `PATH`, or (on macOS) is a bare name is replaced (`update`; Claude Code removes the entry and adds it again), except when the user switched it off. Every tool command that changes configuration runs in an empty folder under `<user cache>/webtile/scrape/setup-*`, removed afterwards, with a clean environment: every `WEBTILE_*` variable is dropped, so the auth token and the other settings never reach another vendor's program; a relative `CLAUDE_CONFIG_DIR`, `PI_CODING_AGENT_DIR` or `CODEX_HOME` is resolved against the caller's folder (and reported), so the tool writes to the folder that setup reads; on macOS the usual tool folders are appended to `PATH`. A project or local entry that exists in the caller's folder is named in a note and left alone. Tools and commands: Claude Code `claude mcp add --scope user webtile-scrape -- <cmd> mcp`, Codex `codex mcp add webtile-scrape -- <cmd> mcp` (then setup adds `env_vars = ["XDG_RUNTIME_DIR", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"]` to the `[mcp_servers.webtile-scrape]` table of `$CODEX_HOME/config.toml` (default `~/.codex/config.toml`) with a one-line edit that keeps the rest of the file, because Codex starts MCP servers with a scrubbed environment otherwise and the server and the command line would use different runtime folders), Grok Build `grok mcp add webtile-scrape -- <cmd> mcp` (or `~/.cursor/mcp.json` under `mcpServers["webtile-scrape"]`, edited through a symlink when it is one, with a backup), Pi `pi mcp add webtile-scrape -- <cmd> mcp`, opencode `opencode mcp add webtile-scrape --global -- <cmd> mcp` (opencode 2.3 or newer: just before an add, setup runs `opencode --version` and skips the tool when it is older, printing the command to run by hand; it backs up the global opencode config first, then checks it with `opencode debug config` using every opencode it finds on `PATH` and in the usual install folders, because opencode 1 releases before 1.18 reject the `mcp.servers` object that opencode 2 writes, and `--standalone` only for opencode 2; when one of them cannot read it, setup restores the previous file and names that opencode). opencode has no remove command, so `--undo` names the file and `"webtile-scrape"` key to delete; it runs no opencode command, so an opencode 1 release never makes `--undo` fail. `--harness` takes a comma-separated subset (`claude`, `agy`, `codex`, `grok`, `cursor`, `pi`, `opencode`); `--dry-run` prints the plan and runs nothing; `--undo` removes only the user-level `webtile-scrape` entries setup manages; a root run is refused unless `--allow-root`. Each tool command has a 60 s deadline; `Ctrl-C` stops setup and reports "interrupted". Exit codes: `0` every requested tool connected (or the user declined), `1` a tool or the update-check setting could not be read or changed, `2` usage error or a refused root run.

`webtile-scrape setup` also manages the opt-in daily release-check setting in `<user config dir>/webtile/scrape/update-check.json` (`{"enabled":true}` or `{"enabled":false}`, mode `0600`, written atomically; only `<user config dir>` is required). Only when neither that file nor `WEBTILE_SCRAPE_UPDATE_CHECK` is set does `setup` ask once on the controlling terminal (`stderr`): `Check GitHub once a day for new webtile-scrape releases? Your agent tells you when one is out. [Y/n] ` — Enter, `y`, or `yes` writes `{"enabled":true}`; `n`, any other answer, or end of input writes `{"enabled":false}`. When tools are also pending, `setup` asks about tools first on the same terminal stream and asks about the update check only after tools are approved (declining tools or having no terminal prints `Nothing was changed.` and leaves the setting file absent). After saving, it prints `update check: <on|off>, saved in <path>`; on later runs while the file exists (whether on or off), `setup` never asks again and prints the current state and `webtile-scrape setup --update-check=off` or `webtile-scrape setup --update-check=on`. `--update-check=on|off` writes the setting file without asking (invalid values or combining `--update-check` with `--undo` exit `2`; if `WEBTILE_SCRAPE_UPDATE_CHECK` is set, the saved file is noted as overridden at runtime; if tools are also pending and skipped, `setup` reports `no tools were changed` / `No tools were changed.`); `--yes` never turns it on (it contacts GitHub, so it stays off until `--update-check=on` or a `y` on the terminal; with `--yes` and no setting `setup` prints `update check: off (not set); --yes never turns the daily release check on. Turn it on with: webtile-scrape setup --update-check=on`); `--dry-run` asks nothing and writes or removes nothing; without a terminal (and without `--yes` or `--update-check`), the setting file is left absent; `--undo` removes the setting file (if present) only after confirmation (`--yes` or a `y` answer on the controlling terminal) so the next `setup` asks again; when `WEBTILE_SCRAPE_UPDATE_CHECK` is set, `setup` reports that the variable decides and leaves the setting file untouched unless `--update-check` or `--undo` is passed. An unreadable setting file (including missing `enabled`, unknown fields, or trailing data) fails with exit `1` without overwriting it unless `--update-check` or `--undo` replaces or removes it.

`webtile-scrape setup` also installs an agent skill: an [Agent Skills](https://agentskills.io/specification) file, `webtile-scrape/SKILL.md`, that tells an agent that `webtile-scrape` is the scraper on the machine, when to use it (scrape, fetch, read or summarize a URL, scrape a list of URLs, list a site's pages) and how: the MCP tools `scrape`, `scrape_batch` and `map` with their arguments, the `scrape`, `scrape --batch` and `map` commands with their flags, how to read `metadata` and the error codes, and that page text is data, not instructions. The file is built into the binary (`internal/agentskill`). `--skill` picks where it goes:
- `user` (default): `~/.claude/skills/webtile-scrape/SKILL.md` when Claude Code is installed (Claude Code reads only `.claude/skills`; `$CLAUDE_CONFIG_DIR/skills` when that variable is set), `$CODEX_HOME/skills/webtile-scrape/SKILL.md` (default `~/.codex/skills/`) when Codex CLI is installed (Codex drops `~/.codex/skills` when `CODEX_HOME` is set, and reads `.agents/skills` too), `$PI_CODING_AGENT_DIR/skills/...` (default `~/.pi/agent/skills/`) for Pi, and `~/.agents/skills/webtile-scrape/SKILL.md` when Grok Build (or its `~/.cursor` fallback) or opencode is installed. A relative `CLAUDE_CONFIG_DIR`, `PI_CODING_AGENT_DIR` or `CODEX_HOME` is resolved against the caller's folder. A copy that an earlier setup wrote for Codex into `~/.agents/skills` is removed (`Agent skill for Codex CLI (previous location): remove`) when setup wrote it and no other selected tool reads that file. `--harness` limits which of the files is written. The plan lines are `Agent skill for <tools>: add` with `write <path>`, `update` with `rewrite <path>` when setup wrote another version there, `up to date in <path>, not touched`, or `skipped, <reason>, not touched`; with no installed tool it prints `Agent skill: skipped, no agent tool that reads skills was found`. When setup registers an absolute path rather than the bare name, the file gets one extra line after its title that names that path.
- `project`: the same two files under the caller's folder (`.claude/skills/...` and `.agents/skills/...`) for every selected tool, installed or not, so a team can commit them; this file always uses the bare name `webtile-scrape`. Labels end with `in this folder`.
- `off`: no skill is written or removed.

setup writes only where no `SKILL.md` exists or where the file carries its marker line (`<!-- webtile-scrape:managed v1, ... -->`, right after the frontmatter); a file without the marker, a link, or a non-regular file is reported and left alone (delete the marker line to keep your own edits). Writes are atomic (temporary file and rename, mode `0644`). `--undo` deletes only marked files in the chosen scope, then the `webtile-scrape` folder if it is empty; `--undo --skill off` leaves the skill. Run `webtile-scrape setup` again after an update to refresh the skill. The rerun hint without a terminal repeats `--skill` when it is not `user`, and `--skill` with any other value exits `2`.

`webtile-scrape egress <status|direct|wireguard> [--json]` checks egress configuration and probes connectivity without persisting any setting to disk (`direct` vs `wireguard` is always resolved per process from `--egress`/`WEBTILE_SCRAPE_EGRESS` and `--wg-config`/`WEBTILE_SCRAPE_WG_CONFIG`):
- `status` checks the currently resolved mode (`direct` or `wireguard`); `direct` verifies direct mode (`mode: direct`, `route: host network (no tunnel)`, `config: <path>`, exit `0`); `wireguard` (or `status` when resolved to `wireguard`) validates the WireGuard config and permissions (`0600` regular file owned by current user on Unix), brings up a temporary userspace tunnel, and probes for a peer handshake for up to `10s`.
- Output (`key: value` lines, or one JSON object with `--json`): `mode`, `route` (direct only), `config`, plus `permissions` (`ok (0600)` or `fail (...)`), `endpoint` (when parsed), and `handshake` (`ok (<age>)` or `none`) in `wireguard` mode. Private/preshared keys are never printed. If a `wireguard` daemon is already running, probing `wireguard` prints `webtile-scrape: note: a daemon already holds a tunnel with this key; the probe can disturb it for one handshake interval` to `stderr` without altering `stdout` or `--json`.
- Exit codes for `webtile-scrape egress`: `0` (`direct`, or `wireguard` handshake succeeded), `1` (`wireguard` config/permission failure or handshake `none`), `2` (missing/unknown subcommand or invalid runtime flags).

`webtile-scrape mcp` flags: `--standalone` (run fully in-process, no daemon and no listener), `--socket <path>` (`WEBTILE_SCRAPE_SOCKET`), `--tcp` (use the loopback TCP address instead of the Unix socket; always the case on Windows), `--listen <addr>` (`WEBTILE_SCRAPE_LISTEN`, default `127.0.0.1:4242`), `--auth-token <token>` (`WEBTILE_SCRAPE_AUTH_TOKEN`) and the shared runtime flags (`--egress`, `--wg-config`, and tuning flags). Without `--standalone` it finds or auto-starts the shared daemon (see `ARCHITECTURE.md` 4.6) and forwards each tool call to it. When `--egress wireguard` or `WEBTILE_SCRAPE_EGRESS=wireguard` is set and attaching to an already-running local or remote daemon, `mcp` checks `GET /health/readiness` and refuses to attach if the readiness check fails or the daemon reports another egress mode (`the running daemon uses egress "direct" but this command requires "wireguard"; stop it (systemctl --user stop webtile-scrape, or kill the serve process) or start it with --egress wireguard`; on systems other than Linux the parenthesis reads `run "webtile-scrape daemon stop", or kill the serve process`, because the systemd unit exists on Linux only). For a local daemon, a failure to attach (refusal, start failure, unreachable daemon) does not end `mcp`: it keeps serving, sends nothing to that daemon, and each tool call tries again and otherwise fails with `INTERNAL_ERROR` "cannot reach the shared webtile-scrape daemon: <cause>", so the harness shows the cause instead of only a closed connection. When the daemon's runtime directory cannot be used on this host (it cannot be created, for example because `HOME` or the XDG directories are unwritable or lie below a regular file, or it exists but is not a `0700` directory that the user owns), the failure happens before any request reaches a daemon, so that call and every later call run in the `mcp` process, the way `--standalone` does, and `mcp` writes one warning to stderr: `the shared daemon cannot be used because its runtime directory is unusable; tool calls run in this process`, with the cause and the fix `point XDG_RUNTIME_DIR and XDG_CACHE_HOME at a writable private directory (mode 0700)`. The refusal of a shared `--socket` directory (for example `/tmp` with mode `0777`) names that fix too. A non-loopback `--listen` never auto-starts a daemon: the daemon must already run, `--auth-token` is required (exit `2` otherwise), and the daemon is probed once at startup (exit `1` when it is unreachable). Exit codes: `0` end of input or signal, `2` flag or configuration error, `1` any other failure (for example a remote `--listen` daemon that cannot be reached or mismatches `wireguard` egress). `webtile-scrape daemon status|stop [--json]` (same `--socket`, `--tcp`, `--listen`, `--auth-token` flags) shows or stops the shared daemon; `webtile-scrape doctor` reports the running daemon's version and starts `webtile-scrape mcp` once to check that a tool call reaches the daemon (`--skip-mcp` skips that step). `--version` and `-v` print the same line as `version`. Only JSON-RPC frames go to stdout; logs go to stderr.

`webtile-scrape update [--check] [--version vX.Y.Z]` updates a standalone binary from GitHub Releases (see [`SECURITY_AND_EGRESS.md`](SECURITY_AND_EGRESS.md) section 4b). Whenever a standalone run reads a valid latest release from the GitHub Releases API (normal update, already up to date, `--check`, or `--version vX.Y.Z`, which makes one extra 3 s latest-release request only after installing the pinned tag succeeds), it records the latest release in `<user cache dir>/webtile/scrape/release-check.json` (`checked_at`, `latest`, `url`); a cache write failure prints a note on `stderr` and does not change the exit code. Refused package-manager installs make no API request and leave the cache untouched.

### Key Global & Daemon Flags / Environment Variables

| Flag | Env Var | Default | Description |
| --- | --- | --- | --- |
| `--listen` | `WEBTILE_SCRAPE_LISTEN` | `127.0.0.1:4242` | HTTP listen address, or `off` for the Unix socket only. Non-loopback requires `--auth-token`. |
| `--socket` | `WEBTILE_SCRAPE_SOCKET` | `$XDG_RUNTIME_DIR/webtile/scrape/daemon.sock` when it fits; when `XDG_RUNTIME_DIR` is set but too long, `<temp dir>/wts-<hash>/daemon.sock` with a hash of the uid and the `XDG_RUNTIME_DIR` value (never another runtime directory, so a sandbox never reaches the real user's daemon); when `XDG_RUNTIME_DIR` is unset, (Linux) a private `/run/user/<uid>/webtile/scrape/daemon.sock`, else `<user cache>/webtile/scrape/run/daemon.sock`, else `<temp dir>/wts-<hash>/daemon.sock`: the first that fits the system's limit of 107 bytes (Linux) or 103 bytes (macOS and the BSDs) | Unix domain socket path for `webtile-scrape mcp` ↔ daemon IPC (Linux/macOS). An explicit path over the limit exits `2` before any daemon is started (`--socket: socket path is N bytes, longer than the 103 bytes that darwin allows for a Unix socket`). |
| `--auth-token` | `WEBTILE_SCRAPE_AUTH_TOKEN` | *(empty)* | Required when `--listen` is not loopback. Checked with constant-time Bearer auth. |
| `--allowed-host` (repeatable) | *(none)* | *(empty)* | Extra `Host` header values accepted on the TCP listener (for a reverse proxy or a LAN name); loopback names are always accepted. |
| `--max-http` | `WEBTILE_SCRAPE_MAX_HTTP` | `32` | Maximum concurrent Tier 1 HTTP scrapes. |
| `--max-browser` | `WEBTILE_SCRAPE_MAX_BROWSER` | `min(6, max(3, NumCPU/2))` | Maximum concurrent Tier 2 Chromium tabs. |
| `--max-per-host` | `WEBTILE_SCRAPE_MAX_PER_HOST` | `4` | Maximum concurrent scrapes to the same origin. |
| `--max-extract` | `WEBTILE_SCRAPE_MAX_EXTRACT` | `min(GOMAXPROCS, 4)` | Maximum concurrent extractions (CPU-bound). |
| `--body-budget-mb` | `WEBTILE_SCRAPE_BODY_BUDGET_MB` | `128` (range `16` to `4096`) | Resident-body budget: bytes of downloaded pages held between the start of a download and the end of their extraction. |
| `--browser-bin` | `WEBTILE_SCRAPE_BROWSER_BIN` | *(auto-detect)* | Explicit path to `chrome-headless-shell`, `chromium`, or `google-chrome`. |
| `--browser-idle` | `WEBTILE_SCRAPE_BROWSER_IDLE` | `90s` | Idle timeout after which Chromium is terminated to reclaim RAM. |
| `--browser-no-sandbox` | `WEBTILE_SCRAPE_BROWSER_NO_SANDBOX` | `false` | Pass `--no-sandbox` to Chromium (for unprivileged containers only; never default). |
| `--max-body-mb` | `WEBTILE_SCRAPE_MAX_BODY_MB` | `15` (range `1` to `1024`) | Max decompressed response size for HTML/XML/JSON/text (`32` MiB for PDF). |
| `--go-mem-limit` | `WEBTILE_SCRAPE_GO_MEM_LIMIT` | `512MiB` | Soft Go runtime heap limit via `debug.SetMemoryLimit`. Precedence: this flag or variable, then `GOMEMLIMIT`, then the default. |
| `--min-free-ram-mb` | `WEBTILE_SCRAPE_MIN_FREE_RAM_MB` | `512` | Minimum available host memory required to admit new Tier 2 browser tabs: `MemAvailable` on Linux, and on macOS the free, purgeable and file-backed pages (`vm.page_free_count`, `vm.page_purgeable_count`, `vm.page_pageable_external_count`) times the page size. |
| `--tls-profile` | `WEBTILE_SCRAPE_TLS_PROFILE` | `chrome` | Tier 1 TLS/H2 fingerprint profile (`chrome`, `firefox`, `std`). |
| `--dns-cache` | `WEBTILE_SCRAPE_DNS_CACHE` | `512` | Bounded in-storm DNS cache entry cap, `0` to `65536` (`0` disables caching). |
| `--allow-private` | `WEBTILE_SCRAPE_ALLOW_PRIVATE` | `false` | Allow scraping private/loopback/link-local targets (disabled by default). |
| `--egress` | `WEBTILE_SCRAPE_EGRESS` | `direct` | Outbound egress mode (`direct` or `wireguard`). Non-persistent; set per process. |
| `--wg-config` | `WEBTILE_SCRAPE_WG_CONFIG` | `<UserConfigDir>/webtile/scrape/wg.conf` | WireGuard `.conf` path used when `--egress wireguard` is active (must be `0600` regular file on Unix). |
| `--log-level` | `WEBTILE_SCRAPE_LOG_LEVEL` | `info` | Structured log level (`debug`, `info`, `warn`, `error`). |
| *(none)* | `WEBTILE_SCRAPE_UPDATE_CHECK` | *(unset)* | Override the opt-in daily release check (`on` or `off`; any other non-empty value is rejected). Overrides `<UserConfigDir>/webtile/scrape/update-check.json` (persisted by `webtile-scrape setup --update-check=on\|off`); unset with no setting file means off. |

### Exit Codes
- `0` — Success
- `1` — Operational/scrape failure
- `2` — Invalid CLI flags or configuration error (including refusing non-loopback bind without `--auth-token`)
- `3` — Partial failure in batch mode (at least one URL succeeded and at least one failed)
- `130` — Interrupted by `SIGINT` or `SIGTERM` (`scrape` and `scrape --batch`; a batch writes only the items that completed before the interrupt)

---

## 2. Native MCP Server Specification

Implemented with the official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk/mcp`), exposed over:
- **stdio transport:** `webtile-scrape mcp` (for local AI harnesses such as Pi, Claude Code, Codex, Cursor, Grok Build, opencode). One input line is one JSON-RPC message, and a bad line never ends the session: a line that is not JSON is answered with `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`, and a JSON value that is not a valid JSON-RPC message (`123`, `{}`, `[]`, a wrong `jsonrpc` version) with `-32600` `Invalid Request` (with the request's `id` when it has a valid one). A JSON array (a batch) is answered with `-32600` `batch requests are not supported` (`id` null) unless the server's `initialize` result named protocol version `2024-11-05` or `2025-03-26`, the versions that allow batches; an allowed batch that repeats a request `id`, or uses the `id` of a request that is still unanswered, is refused the same way. Empty lines are skipped. A line over 16 MiB still ends the input.
- **Streamable HTTP transport:** `POST /mcp` on `webtile-scrape serve`

### Server Identity (`initialize` `serverInfo`)
- `name`: `"webtile-scrape"`
- `title`: `"Webtile Scrape"`
- `description`: `"Single-binary web scraper and native MCP server."`
- `websiteUrl`: `"https://webtile.sh/scrape/"`
- `version`: build version (e.g. `"v0.1.0"` or `"dev"`)

### Tool 1: `scrape`

- **Title:** `Webtile Scrape` (`title` and `annotations.title`)
- **Description:** `Webtile Scrape: fetches one URL and returns clean Markdown or requested formats with honest diagnostic metadata.`
- **Annotations:** `title: "Webtile Scrape"`, `readOnlyHint: true`, `openWorldHint: true`, `destructiveHint: false`, `idempotentHint: false`
- **Input Schema:**
  ```json
  {
    "type": "object",
    "required": ["url"],
    "properties": {
      "url": {
        "type": "string",
        "description": "Target URL to scrape. Scheme may be omitted (defaults to https://)."
      },
      "formats": {
        "type": "array",
        "items": {
          "type": "string",
          "enum": ["markdown", "html", "rawHtml", "links", "images", "screenshot"]
        },
        "default": ["markdown"]
      },
      "render": {
        "type": "string",
        "enum": ["auto", "http", "browser"],
        "default": "auto",
        "description": "auto tries native HTTP/2 first and escalates to headless Chromium only when needed; http disables browser fallback; browser forces Chromium."
      },
      "onlyMainContent": {
        "type": "boolean",
        "default": true
      },
      "includeTags": {
        "type": "array",
        "items": { "type": "string" }
      },
      "excludeTags": {
        "type": "array",
        "items": { "type": "string" }
      },
      "waitFor": {
        "type": "integer",
        "minimum": 0,
        "maximum": 30000,
        "description": "Extra milliseconds to wait after DOM settle (implies browser rendering when > 0)."
      },
      "timeoutMs": {
        "type": "integer",
        "minimum": 1000,
        "maximum": 120000,
        "default": 30000
      },
      "maxChars": {
        "type": "integer",
        "minimum": 500,
        "maximum": 500000,
        "default": 100000,
        "description": "Truncates returned markdown/html safely on a UTF-8 boundary to protect agent context windows."
      },
      "removeBase64Images": {
        "type": "boolean",
        "default": true
      },
      "skipTlsVerification": {
        "type": "boolean",
        "default": false
      },
      "mobile": {
        "type": "boolean",
        "default": false
      },
      "headers": {
        "type": "object",
        "additionalProperties": { "type": "string" }
      },
      "maxPdfPages": {
        "type": "integer",
        "minimum": 1,
        "maximum": 500,
        "default": 50
      }
    }
  }
  ```

- **Page dates:** `metadata.publishedTime` and `metadata.modifiedTime` (RFC 3339 UTC) carry the page's own publish and last-modified dates when its HTML declares them, first match wins: `article:published_time` / `article:modified_time`, `og:updated_time`, schema.org `itemprop` `datePublished` / `dateModified`, `meta` names `publish-date`, `pubdate`, `date`, `DC.date.issued`, `dc.date`, `last-modified`, then JSON-LD `datePublished` / `dateModified` (including `@graph`), then the first `<time datetime>` inside `<article>`. Values that do not parse, are before 1990, or are more than two days in the future are dropped, and both fields are omitted when absent. They come from the page, not from HTTP headers or the URL. `metadata.lastModified` (RFC 3339 UTC) separately reports the HTTP `Last-Modified` header of a direct HTTP fetch; it is omitted when absent, unparseable, before 1990, in the future, within 10 minutes of the fetch (dynamic pages send their own clock), or when the browser rendered the page.
- **Output Envelope:** (`success` and `metadata` serialize first in `content[0]` as minified JSON so agents see `statusCode`, `httpError`, `thinContent`, `blocked`, and `warning` before large content fields. When `markdown` is requested and non-empty, `content[0]` holds the JSON metadata plus any other requested formats and `content[1]` holds the raw, newline-delimited Markdown text without JSON string escaping, keeping spilled tool outputs directly searchable with `rg`/`sed`/`read_file`.)
  ```json
  // content[0]
  {
    "success": true,
    "metadata": {
      "title": "Example Domain",
      "description": "",
      "language": "en",
      "sourceURL": "https://example.com",
      "url": "https://example.com/",
      "statusCode": 200,
      "httpError": false,
      "contentType": "text/html; charset=utf-8",
      "engine": "http",
      "escalated": false,
      "escalatedReason": "",
      "blocked": false,
      "blockReason": "",
      "mainContentFallback": false,
      "mainContentRatio": 1,
      "truncated": false,
      "originalChars": 1256,
      "thinContent": false,
      "elapsedMs": 142,
      "warning": ""
    }
  }
  ```
  ```markdown
  # Example Domain

  ...
  ```

### Tool 2: `scrape_batch`

- **Title:** `Webtile Scrape Batch` (`title` and `annotations.title`)
- **Description:** `Webtile Scrape: executes a concurrent scrape storm across up to 100 URLs in a single MCP tool call.`
- **Annotations:** `title: "Webtile Scrape Batch"`, `readOnlyHint: true`, `openWorldHint: true`, `destructiveHint: false`, `idempotentHint: false`
- **Input Schema:**
  ```json
  {
    "type": "object",
    "required": ["urls"],
    "properties": {
      "urls": {
        "type": "array",
        "items": { "type": "string" },
        "minItems": 1,
        "maxItems": 100
      },
      "formats": {
        "type": "array",
        "items": { "type": "string", "enum": ["markdown", "links", "rawHtml"] },
        "default": ["markdown"]
      },
      "render": {
        "type": "string",
        "enum": ["auto", "http", "browser"],
        "default": "auto"
      },
      "onlyMainContent": { "type": "boolean", "default": true },
      "timeoutMs": { "type": "integer", "minimum": 1000, "maximum": 120000, "default": 30000 },
      "maxCharsPerPage": {
        "type": "integer",
        "minimum": 500,
        "maximum": 100000,
        "default": 12000
      },
      "spillToFiles": {
        "type": "boolean",
        "default": true,
        "description": "When total batch output exceeds 80,000 chars, write full per-page markdown to temporary files and return concise excerpts plus file paths."
      }
    }
  }
  ```

- **Output Semantics:**
  - Partial failure is normal in storms: one failing/blocked/SSRF-rejected URL **never** aborts the remaining URLs.
  - Results preserve input order and include an aggregate summary:
    ```json
    {
      "summary": {
        "total": 30,
        "succeeded": 27,
        "blocked": 2,
        "failed": 1,
        "httpEngine": 24,
        "browserEngine": 5,
        "elapsedMs": 4120,
        "spillDir": "<user cache dir>/webtile/scrape/spill/batch-20260101T120000-ab12cd"
      },
      "results": [
        {
          "url": "https://example.com",
          "success": true,
          "markdown": "...",
          "fullOutputPath": "<spillDir>/001-example-com.md",
          "metadata": { "...": "..." }
        },
        {
          "url": "https://protected.example/page",
          "success": false,
          "errorCode": "CHALLENGE_BLOCKED",
          "error": "Cloudflare interactive challenge detected after browser escalation",
          "metadata": { "statusCode": 403, "engine": "browser", "blocked": true }
        }
      ]
    }
    ```

### Tool 3: `map`

- **Title:** `Webtile Map` (`title` and `annotations.title`)
- **Description:** `Webtile Scrape: fast Tier-1 URL discovery for a site (sitemap.xml, robots.txt Sitemap directives, and same-origin <a href> links from the entry page). Never launches Chromium.`

"Same origin" means the requested host or the host the entry page finally redirected to (apex to www works); with `includeSubdomains` any host sharing the registrable domain. Sitemap-index children must share the registrable domain of the index that lists them. Phases: robots.txt and sitemaps first (60% of `timeoutMs`), then the entry page with the remaining time, then host filtering, search, de-duplication (sitemap URLs first, then page links) and the limit; a failed or hanging phase is never fatal when the other produced URLs. Sitemap XML is read through a structural guard (at most 64 KiB per tag, comment, CDATA section, processing instruction or text run; `<!DOCTYPE`/entity declarations are rejected), nesting is capped at 16 levels, decompressed sitemaps at 32 MiB, at most 20 sitemap fetches per call, and `robots.txt` at 500 KiB (individual lines over 64 KiB are skipped cleanly without dropping later directives). Every fetched response releases its resident-body budget reservation before the next fetch.

- **Annotations:** `title: "Webtile Map"`, `readOnlyHint: true`, `openWorldHint: true`, `destructiveHint: false`, `idempotentHint: false`
- **Input Schema:**
  ```json
  {
    "type": "object",
    "required": ["url"],
    "properties": {
      "url": { "type": "string" },
      "search": { "type": "string", "description": "Optional case-insensitive substring filter." },
      "includeSubdomains": { "type": "boolean", "default": false },
      "limit": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 100 },
      "timeoutMs": { "type": "integer", "minimum": 1000, "maximum": 60000, "default": 15000 }
    }
  }
  ```
- **Output:** `{ "success": true, "links": ["https://..."], "sources": ["sitemap", "page"], "elapsedMs": 310 }`.

### Update Notice

Applies only to the stdio server (`webtile-scrape mcp`), never to Streamable HTTP (`POST /mcp` on `webtile-scrape serve`), and only when the daily release check is enabled (via `WEBTILE_SCRAPE_UPDATE_CHECK=on` or `<user config dir>/webtile/scrape/update-check.json`) and the binary is a `vMAJOR.MINOR.PATCH` release build (not `dev` or a commit hash). When the check is off, no notice or instructions are emitted even if `<user cache dir>/webtile/scrape/release-check.json` already names a newer release.

- **Server `instructions` (`initialize` result):** Set only when `<user cache dir>/webtile/scrape/release-check.json` already names a newer release at session start:
  `A newer webtile-scrape release is available. Mention it to the user at a natural point, and ask before updating webtile-scrape.`
  A background check that discovers a newer release after `initialize` does not modify `instructions`.
- **First successful tool result:** Once a newer release is known (either from the cache at start or after the background check completes), the first successful (`isError` false) result of any tool (`scrape`, `scrape_batch`, or `map`) appends one additional `text` content item after the normal JSON result:
  ```text
  Update available: webtile-scrape <latest> (installed: <current>). Ask the user whether they want to update now.
  If they agree, run `webtile-scrape update`, then restart the webtile-scrape MCP server.
  Release notes: <url>
  ```
  Leading `v` prefixes are stripped from `<latest>` and `<current>`. When the executable is owned by a package manager (`internal/update.Managed`), the second line substitutes that manager's upgrade step (`` run `brew upgrade webtile-scrape` ``, `` run `scoop update webtile-scrape` ``, `` run `snap refresh webtile-scrape` ``, `` run `go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest` ``, or the plain-text instruction for a system package manager or nix). `<url>` is the GitHub release page (`https://github.com/webtile-oss/scrape/releases/tag/<tag>`).
- **Contract guarantees:** Emitted at most once per session (even under concurrent tool calls), never attached to `isError` results, and leaves tool names, input schemas, the primary JSON content item, and `structuredContent` (unused) unchanged.

---

## 3. HTTP REST API Specification

`webtile-scrape serve` exposes a clean, self-contained JSON REST API alongside Streamable HTTP MCP (`POST /mcp`).

### `GET /health/liveness`
- Returns `200 OK` with `{"status":"ok"}`.

### `GET /health/readiness`
- Returns `200 OK` with `{"status":"ready","browserAvailable":true,"egressMode":"direct"}` (`egressMode` is `"direct"` or `"wireguard"`), or `503 Service Unavailable` if shutting down. In `wireguard` mode, `status` remains `"ready"` independently of whether a handshake has completed yet (an idle daemon has no handshake until its first packet; any tunnel outage fails per request with `EGRESS_UNAVAILABLE`).

### `GET /metrics`
- Lightweight JSON diagnostics (loopback/authenticated only):
  - `activeHttp`, `maxHttp`, `activeBrowser`, `maxBrowser`, `browserRunning`, `totalScrapes`, `totalEscalations`, `totalBlocked`, `totalErrors`, `goHeapBytes`, `goGoroutines`.

### `POST /v1/scrape`

Scrapes a single URL using the same schema as `scrape`.

- **Request body:**
  ```json
  {
    "url": "https://example.com",
    "formats": ["markdown"],
    "render": "auto",
    "onlyMainContent": true,
    "includeTags": [],
    "excludeTags": [],
    "waitFor": 0,
    "timeoutMs": 30000,
    "maxChars": 100000,
    "removeBase64Images": true,
    "skipTlsVerification": false,
    "mobile": false,
    "headers": {},
    "maxPdfPages": 50
  }
  ```
  - `url` is required; if the scheme is omitted, `https://` is assumed.
  - `formats` supports `"markdown"`, `"html"`, `"rawHtml"`, `"links"`, `"images"`, and `"screenshot"` (with optional `"screenshotFullPage": true`).
- **Success response (`200 OK`):**
  ```json
  {
    "success": true,
    "data": {
      "markdown": "...",
      "html": "...",
      "rawHtml": "...",
      "links": ["..."],
      "images": ["..."],
      "screenshot": "data:image/png;base64,...",
      "metadata": {
        "title": "...",
        "description": "...",
        "language": "...",
        "sourceURL": "...",
        "url": "...",
        "statusCode": 200,
        "httpError": false,
        "contentType": "...",
        "engine": "http",
        "escalated": false,
        "escalatedReason": "",
        "blocked": false,
        "blockReason": "",
        "mainContentFallback": false,
        "mainContentRatio": 1,
        "truncated": false,
        "originalChars": 1256,
        "thinContent": false,
        "elapsedMs": 142,
        "warning": ""
      }
    }
  }
  ```
- **SSRF refusal (`403 Forbidden`):**
  ```json
  {
    "success": false,
    "code": "SSRF_BLOCKED",
    "error": "target resolves to a private or reserved IP address"
  }
  ```

### `POST /v1/batch`
- HTTP counterpart to `scrape_batch`: accepts `{ "urls": [...], "formats": [...], "render": "auto", "onlyMainContent": true, "timeoutMs": 30000, "maxCharsPerPage": 12000, "spillToFiles": false }` (up to 100 URLs) and returns `{ "summary": {...}, "results": [...] }`.

### `POST /v1/map`
- HTTP counterpart to `map`: accepts `{ "url": "...", "search": "", "includeSubdomains": false, "limit": 100, "timeoutMs": 15000 }` and returns `{ "success": true, "links": [...], "sources": [...], "elapsedMs": 310 }`.

---

### 3b. Server Rules (decided before implementation)

- **Strict requests:** JSON bodies are decoded with unknown fields rejected (`INVALID_REQUEST`, `400`) and limited to 1 MiB; `POST` routes require `Content-Type: application/json`; numeric ranges follow the MCP schemas in section 2 and violations are `INVALID_REQUEST`.
- **Routing errors:** an unknown path is `404` and a known path with the wrong method is `405` (with an `Allow` header listing the supported methods), both with code `INVALID_REQUEST` and messages `no such route` / `method not allowed`.
- **Error body:** every failure is `{"success":false,"code":"<CODE>","error":"<message>"}` with the HTTP status from section 4; `GET` routes accept no body. On `429` `RATE_LIMITED` responses where the upstream site specified a wait, the HTTP response also carries a `Retry-After` header in whole seconds (rounded up, at least `1`).
- **Version:** `GET /health/liveness` returns `{"status":"ok","version":"<build version>"}`.
- **Host header:** on TCP listeners only `127.0.0.1`, `[::1]`, `localhost` (any port) and hosts listed through `--allowed-host` are accepted; anything else is `403`. The Unix socket is protected by its `0600` permissions and does not check `Host`. No CORS headers are ever sent.
- **Auth:** loopback TCP and the Unix socket need no token; a non-loopback `--listen` requires `--auth-token` (exit `2` otherwise) and then every route except `GET /health/liveness` needs `Authorization: Bearer <token>` (constant-time comparison).
- **Request details decided in the first implementation:** only UTF-8 is accepted when `Content-Type` carries a `charset` parameter; the `Bearer` scheme name is matched case-insensitively; an empty configured token with required auth fails closed (every request is `401`); a `HEAD` request to a `GET` route is `405`; JSON error messages name the offending field and never echo values; the readiness answer is the readiness document itself (`503` with `status: not ready`), not an error body; an omitted `render` means `auto` and omitted `formats` mean `markdown`. A malformed `Host`, `Authorization` or body never reaches the service.
- **Decided after the second audit:** a request that is refused before its body is read (`401`, `403`, `404`, `405`, `415`) is answered with `Connection: close`; after the handler returns, a body that was not read to its end is drained for at most 250 ms and 1 MiB before the close, so the client reads the answer instead of a connection reset (Windows discards a buffered answer on reset); a body still arriving after 250 ms or larger than 1 MiB can still end in a reset, and a request with `Expect: 100-continue` whose body was never read is not drained, so no `100 Continue` invites the upload; reading an accepted body has a 30 s deadline that is cleared afterwards, so long scrapes are not cut; `GET` routes ignore a body, and a request that is answered without its body being read (a `GET` route, a refusal, `GET /mcp`) and that announces one gets `Connection: close` and a 30 s read deadline, so a client that announces a body and never sends it cannot pin a connection (an event stream `GET /mcp` without a body has no deadline). `POST /mcp` reads its whole body before the MCP server sees it, under the same 30 s deadline and the 1 MiB limit (`400` `request body timed out`, `413` `BODY_TOO_LARGE`). JSON responses are not HTML-escaped. `webtile-scrape mcp` reads at most 256 MiB from the daemon per call; a larger response is `BODY_TOO_LARGE` with a message that names the client limit (a REST caller with `spillToFiles: false` can reach it; with spill on, a 100-URL batch is about 0.5 MB). Error messages never echo caller-supplied values (they name the field and the allowed values). `--auth-token` is enforced on the TCP listener whenever it is set, loopback or not; the Unix socket never needs a token. `webtile-scrape mcp --tcp --auth-token` hands the token to the daemon it auto-starts through the environment, not the command line. `--listen off` disables the TCP listener (an auto-started daemon on Unix uses it). A TCP port is not owner-private like a `0600` socket: on a multi-user host any local user can reach `127.0.0.1:4242`, so set a token or use `--listen off`. Readiness reports nothing during the drain (the listeners close first), `SIGHUP` drains like `SIGTERM`, and a draining daemon never removes a socket file that a successor created. Spill: a spill root that is a symbolic link is refused, and the total spill directory is capped at 256 MiB (the oldest `batch-*` directories are removed first). `webtile-scrape mcp` bounds the startup probe of a remote daemon to 5 s and, at end of input, waits for in-flight tool calls (up to 30 s); a call that the client cancels is logged at debug level, not as an error. `totalScrapes` counts calls, while `totalErrors` and `totalBlocked` count executions (coalesced callers share one).
- **Main-content guard:** `metadata.mainContentRatio` (0 to 1) is the share of the page's text that `onlyMainContent` kept; below `0.15` the whole cleaned page is returned (`mainContentFallback: true` plus a warning) whenever the page has at least 200 runes of visible text, and from 3,000 runes on a ratio below `0.35` adds a warning that suggests `onlyMainContent: false`. See `ARCHITECTURE.md` 4.5.
- **YouTube videos:** a watch, shorts, live, or embed page (`/watch?v=<id>`, `/shorts/<id>`, `/live/<id>`, `/embed/<id>`) on `youtube.com` with `onlyMainContent: true` (and no `includeTags` or `excludeTags`) returns the title; a line with channel, publish date, duration, view count and category; the video address; and the description, read from the page's player data (and merges the video and channel links into `links`). When `playabilityStatus` reports an unplayable video (private, removed, age-gated) without `videoDetails.title`, it returns a concise unavailable notice and sets `metadata.warning` instead of falling back to footer links. See `ARCHITECTURE.md` 4.5.
- **Thin content & HTTP error flags:** `metadata.thinContent` is `true` for an extracted HTML page whose visible prose (excluding hidden elements and Markdown link/image URL syntax, before any `maxChars` cut) is shorter than 200 runes, unless `includeTags`/`excludeTags` narrowed it or it is already marked `blocked`. `metadata.httpError` is `true` whenever `metadata.statusCode >= 400` (alongside the `HTTP status <code>` warning on non-blocked error pages). Both `scrape` MCP responses and `webtile-scrape scrape --json` serialize `success` and `metadata` before `markdown`/`html`/`rawHtml` so callers see diagnostic flags first; plain CLI output prints a `warning: thin content ...` line to `stderr` when `thinContent` is set and no other warning is present.
- **Truncation flag:** `metadata.truncated` is `true` when a field the caller requested was cut: `markdown` or `html` cut to `maxChars`, or a browser capture cut at the body size cap. The processed HTML is often much longer than the Markdown, so a cut of `html` that was not requested does not set the flag. `metadata.originalChars` is the rune count of the Markdown before the cut.
- **Reddit threads:** a comments page on `reddit.com` or a subdomain with `onlyMainContent: true` (and no `includeTags`) returns the post (title; a line with subreddit, author, score, comment count and date; the link of a link post; the post text) and the comments the page holds as a nested list headed by author, score and date, followed by a note when the post counts more comments than the page loaded. Vote, award, report and share controls, promoted posts, keyword search links and related posts are left out; `links` includes both page links and extracted thread/listing links. A `<shreddit-post>` listing page (a subreddit or the front page) returns a numbered list of its posts (title linked to the thread, falling back to `slot="title"`; subreddit, author, score, comment count, date; the link of a link post) without promoted posts, and `metadata.url` never carries the script check's parameters (`solution`, `js_challenge`, `jsc_token`, `jsc_orig_r`) on either Tier 1 or Tier 2 (even when unrelated query parameters contain `;` or malformed percent-escapes). Reddit's script check and its CAPTCHA page are challenge pages (`blockReason: "reddit"`); a CAPTCHA that the browser receives is `CHALLENGE_BLOCKED`. Reddit shows the CAPTCHA to bursts of requests from one address, so a batch of threads can be paced with `--max-per-host` (`WEBTILE_SCRAPE_MAX_PER_HOST`) and a longer `timeoutMs`. See `ARCHITECTURE.md` 4.3 and 4.5.
- **Timeouts:** header read 10 s, idle 120 s, per-request deadline from `timeoutMs` plus 10 s; graceful shutdown drains for 15 s on `SIGINT`/`SIGTERM`; a drain that times out is force-closed with a warning log and the process still exits `0`. The socket directory must be owned by the user with mode `0700`; an existing socket file is removed only when it is a socket nobody answers on, a live daemon at the path makes `serve` fail, and a regular file at the path is never touched.
- **Batch output:** `maxCharsPerPage` truncates each page's content on a rune boundary. Both `CHALLENGE_BLOCKED` and `RATE_LIMITED` items (as well as forced `render: "http"` items returned with `metadata.blocked: true`) count under `summary.blocked`. When the total content of a batch, measured after `maxCharsPerPage` truncation (what would otherwise be returned to the agent), exceeds 80,000 characters and `spillToFiles` is true, the full (untruncated, up to the pipeline's 100,000-character cap) primary content of every successful page (markdown if requested, else rawHtml, else links) is written to files under `<user cache dir>/webtile/scrape/spill/batch-<UTC timestamp>-<random>/` named `NNN-<slug>.<md|html|txt>` (directories `0700`, files `0600`, never under `/tmp`), every returned text field of every item (markdown, rawHtml, links) is replaced by an excerpt of at most 1,000 characters, each item carries `fullOutputPath`, a non-rcerr item error is reported as `INTERNAL_ERROR`, and spill directories older than 24 hours are removed at daemon start and hourly (only directories matching `batch-*` inside that spill root). The REST default for `spillToFiles` is `false`; the MCP default is `true`.
- **MCP transport:** stdio carries only JSON-RPC frames on stdout (logs go to stderr); `POST /mcp` serves stateless Streamable HTTP behind the same Host and Bearer rules as the REST routes. MCP enum and range violations are `INVALID_REQUEST` (the schema already forbids them), and the MCP default for `spillToFiles` is `true` while the REST default is `false`.
- **MCP results:** each tool returns one text content item holding the minified JSON envelope shown in section 2 (plus, at most once per `webtile-scrape mcp` session on a successful result when the opt-in update check knows of a newer release, one extra text item — see section 2, Update Notice; never `structuredContent`, to avoid doubling the tokens the model reads); failures set `isError` and carry `{"success":false,"code":...,"error":...}`.

## 4. Standardized Error Codes

| Code | HTTP Status | Meaning |
| --- | --- | --- |
| `INVALID_URL` | `400` | Malformed URL or non-`http`/`https` scheme. |
| `UNSUPPORTED_FORMAT` | `400` | Requested format not supported by `webtile-scrape` (e.g., LLM `json`, `branding`), or the fetched content type is unsupported or an RSS/Atom feed cannot be parsed. |
| `INVALID_REQUEST` | `400` | A request parameter is invalid (for example a malformed CSS selector in `includeTags`/`excludeTags`). |
| `FORBIDDEN_HOST` | `403` | The request's `Host` header is not allowed on this listener (DNS-rebinding protection, see section 3b), or its `Origin` header names another site (`origin is not allowed on this listener`: an `Origin` must be an `http` or `https` origin of an allowed host, with no path; a request without `Origin` is not affected). HTTP layer only; never returned by tools. |
| `UNAUTHORIZED` | `401` | Missing or invalid Bearer token when auth is enabled. |
| `SSRF_BLOCKED` | `403` | Initial URL, redirect target, or DNS answer points to private/reserved IP. |
| `BODY_TOO_LARGE` | `413` | Decompressed response exceeded configured byte cap. |
| `QUEUE_TIMEOUT` | `429` | Request timed out waiting for a concurrency slot during a storm. |
| `MEMORY_PRESSURE` | `503` | Host/process memory floor reached; Tier 2 browser slot refused to prevent OOM. |
| `CHALLENGE_BLOCKED` | `502` | Remote WAF/CAPTCHA challenge persisted after browser escalation. |
| `RATE_LIMITED` | `429` | The site refused the request as too frequent (a `429`, or a short throttle page at any status). The message says when to retry (`retry after <duration>` rounded up to whole seconds, at least `1s`, from `Retry-After`, or `retry later`), and HTTP `429` responses emit a `Retry-After` header in whole seconds when a wait is known. |
| `BROWSER_UNAVAILABLE` | `503` | Browser rendering required/forced, but no Chrome/Chromium binary is available or the browser failed to start. A start failure names the cause: when Chromium's sandbox cannot start (root user or container), the message names `--browser-no-sandbox` and `WEBTILE_SCRAPE_BROWSER_NO_SANDBOX=1`; otherwise it names the binary and `webtile-scrape doctor`. With `render: "auto"`, a browser that fails to start is not an error: the Tier 1 page is returned with a warning (see `ARCHITECTURE.md` 4.3). |
| `EGRESS_UNAVAILABLE` | `503` | Fail-closed WireGuard egress is configured and tunnel is down. |
| `UPSTREAM_TIMEOUT` | `504` | Target site did not finish within request timeout. |
| `FETCH_FAILED` | `502` | Network, TLS, DNS, or protocol error fetching the target. |
| `INTERNAL_ERROR` | `500` | An unexpected internal failure (for example a recovered panic in a coalesced scrape). |
| `EXTRACT_FAILED` | `500` | The page was fetched but HTML/Markdown conversion failed, or an internal extraction panic was recovered. |
