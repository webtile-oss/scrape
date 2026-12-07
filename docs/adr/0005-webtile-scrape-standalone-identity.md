# ADR 0005: Standalone Repository & Identity for Webtile Scrape

- **Status:** Accepted
- **Date:** 2026-12-07

## Context

Webtile (`webtile.sh`) ships self-hosted developer tools under the `github.com/webtile-oss` GitHub organization. During early development, the scraper prototype lived under a working repository name and registered its MCP server under the generic brand key `webtile`.

As Webtile matures into a family of independent self-hosted tools, bundling every tool into one monolithic binary or registering standalone binaries under the same generic MCP harness key causes two problems:

1. **Binary & package collisions:** Unprefixed names like `scrape` collide with shell aliases and OS packages.
2. **MCP harness overwrites:** Registering multiple standalone binaries under the single harness key `webtile` causes each tool's `setup` command to overwrite the others in Claude Code, Codex CLI, Grok Build / Cursor, Pi, and opencode.

## Decision

Webtile Scrape is published as a standalone repository and single static Go binary under `github.com/webtile-oss`:

1. **Repository & Go module:** `github.com/webtile-oss/scrape`, with main package `cmd/webtile-scrape` so `go install github.com/webtile-oss/scrape/cmd/webtile-scrape@latest` installs the prefixed binary `webtile-scrape`.
2. **Single source of truth:** `internal/brand` centralizes the brand name (`Webtile`), product (`Webtile Scrape`), binary (`webtile-scrape`), repo (`webtile-oss/scrape`), environment prefix (`WEBTILE_SCRAPE_`), brand-wide browser scrub prefix (`WEBTILE_`), and nested runtime/config/cache directory (`webtile/scrape`).
3. **Product-scoped MCP registration:** The MCP server advertises `name: "webtile-scrape"`, `title: "Webtile Scrape"`, `websiteUrl: "https://webtile.sh/scrape/"`, and registers under harness key `webtile-scrape`, exposing `scrape`, `scrape_batch`, and `map`.
4. **Defense-in-depth browser env scrubbing:** Spawned Chromium processes scrub all `WEBTILE_*` environment variables (case-insensitively), preventing tokens from any Webtile tool from reaching a browser renderer.
5. **Shared distribution channels:** Homebrew and Scoop packages publish to shared `webtile-oss/homebrew-tap` and `webtile-oss/scoop-bucket` repositories.

## Consequences

- Each Webtile tool stays small, independently versioned, and zero-bloat for users who install only Webtile Scrape.
- Multiple standalone Webtile tools can coexist cleanly on the same laptop without colliding on `PATH`, Unix sockets, config/cache directories, environment variables, or MCP harness keys.
