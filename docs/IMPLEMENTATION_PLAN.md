# webtile-scrape Implementation Plan

This roadmap breaks `webtile-scrape` into seven concrete, independently verifiable phases (Phases 0–6), from repository scaffolding through open-source `v0.1.0` launch.

---

## 1. Verified Dependency Inventory (Permissive Licenses Only)

Every planned external Go dependency uses a permissive license suitable for an MIT-licensed open-source release. No GPL, AGPL, LGPL, or SSPL modules are used.

| Module | Purpose | License |
| --- | --- | --- |
| Go Standard Library (`net/http`, `net/netip`, `context`, `log/slog`, `encoding/xml`, `crypto/subtle`, `runtime/debug`) | HTTP server, SSRF IP math, logging, XML, lifecycle, memory limits | BSD-3-Clause |
| `golang.org/x/net` | WHATWG HTML5 parser, charset sniffing, public suffix (`publicsuffix`) | BSD-3-Clause |
| `golang.org/x/text` | Character encoding decoders → UTF-8 | BSD-3-Clause |
| `golang.org/x/sync` | `errgroup`, `singleflight`, weighted `semaphore` | BSD-3-Clause |
| `github.com/JohannesKaufmann/html-to-markdown/v2` | High-fidelity HTML → GFM Markdown conversion (tables, code fences, links) | MIT |
| `codeberg.org/readeck/go-readability/v2` | `onlyMainContent` boilerplate removal | MIT |
| `github.com/andybalholm/cascadia` | CSS selectors for `includeTags` and `excludeTags` | BSD-2-Clause |
| `github.com/klauspost/compress` | Fast `gzip`, `deflate`, and `zstd` decompression | BSD-3-Clause |
| `github.com/andybalholm/brotli` | Pure-Go Brotli (`br`) decompression | BSD-2-Clause |
| `github.com/mmcdole/gofeed` | Incremental RSS / Atom / JSON Feed parsing | MIT |
| `github.com/ledongthuc/pdf` | Pure-Go fallback PDF text extraction (when host `pdftotext` is absent) | BSD-3-Clause |
| `github.com/bogdanfinn/tls-client` (+ `fhttp`, `utls`) | Pure-Go Chrome/Firefox TLS JA3/JA4 + HTTP/2 fingerprint profiles | BSD-3-Clause (`tls-client`, `utls`); `fhttp` is a Go `net/http` fork under the Go Authors' BSD-3-Clause per its source headers but ships no `LICENSE` file, so attribution is carried in `THIRD_PARTY_NOTICES.md` |
| `github.com/chromedp/chromedp` | Direct Chrome DevTools Protocol (`--remote-debugging-pipe`, no Node/Playwright) | MIT |
| `github.com/modelcontextprotocol/go-sdk` | Official Go MCP SDK (stdio + Streamable HTTP transports) | MIT / Apache-2.0 |
| `golang.zx2c4.com/wireguard` *(Phase 6)* | Optional rootless in-process userspace WireGuard (`tun/netstack`) | MIT |

*(Dependency licenses will be enforced automatically in CI via a license audit check on `go.sum` / `go list -m`.)*

---

## 2. Target Repository Layout (After Implementation)

```text
webtile-scrape/
├── LICENSE
├── README.md
├── CONTRIBUTING.md
├── SECURITY.md
├── AGENTS.md
├── Makefile
├── .golangci.yml
├── .goreleaser.yaml
├── .gitignore
├── go.mod
├── go.sum
├── .github/
│   └── workflows/
│       ├── ci.yml                 # gofmt, go vet, golangci-lint, go test -race, govulncheck, license check
│       └── release.yml            # GoReleaser multi-platform static binaries
├── cmd/
│   └── webtile-scrape/
│       ├── main.go                # Entry point (calls cli.Execute)
│       └── cli/                   # Subcommands (stdlib `flag`, no CLI framework): serve, mcp, scrape, map, update, egress, doctor, version
├── internal/
│   ├── config/                    # Layered config loader + validation
│   ├── netutil/                   # URL normalization, SSRF IP classifier, single-resolve PinnedDialer, bounded DNS cache
│   ├── egress/                    # Dialer interface: DirectDialer + optional WireGuardDialer
│   ├── scheduler/                 # Split HTTP/browser pools, ref-counted per-host limiter, RAM guard, cancel-safe in-flight group
│   ├── fetcher/                   # Tier 1 HTTP/2 + TLS client, manual SSRF redirect loop, bounded decompression, charset
│   ├── escalate/                  # SPA shell & WAF/CAPTCHA challenge classifier
│   ├── browser/                   # Tier 2 chromedp pool, binary discovery, lazy launch, idle reaper, crash supervisor, SSRF proxy, Shadow DOM
│   ├── extract/                   # HTML/Readability/Markdown, RSS/Atom, XML, JSON, text, PDF, metadata, truncation
│   ├── pipeline/                  # Single-URL and batch storm orchestrator
│   ├── mapcrawl/                  # Tier-1 sitemap.xml + robots.txt + link discovery
│   ├── daemon/                    # Unix socket / TCP auto-start, lockfile, health check, graceful drain
│   ├── httpapi/                   # REST API: /v1/scrape, /v1/batch, /v1/map, /health/*, /metrics, Host/Bearer middleware
│   ├── mcpserver/                 # Native MCP tools: scrape, scrape_batch, map
│   ├── metrics/                   # Atomic telemetry counters and runtime memory snapshot
│   ├── rcerr/                     # Typed error codes shared by every package
│   ├── version/                   # Build version, commit, and Go version info
│   └── update/                    # `webtile-scrape update` self-update (Phase 6)
├── deploy/
│   ├── webtile-scrape.service           # Hardened Linux systemd user service template
│   └── Dockerfile                 # Optional minimal container (webtile-scrape + Debian chromium)
├── testdata/                      # Deterministic offline HTML/XML/RSS/SPA/PDF/WAF test fixtures
└── docs/
    ├── ARCHITECTURE.md
    ├── API_AND_MCP_SPEC.md
    ├── SECURITY_AND_EGRESS.md
    ├── IMPLEMENTATION_PLAN.md
    └── adr/
```

---

## 3. Phased Execution Roadmap

### Phase 0: Project Scaffolding & Quality Gates
**Goal:** Establish a clean Go module, linter configuration, build automation, and automated CI before writing feature code.

- **Deliverables:**
  - Set the module path `github.com/webtile-oss/scrape` (`go mod init github.com/webtile-oss/scrape`, `go 1.27`, raised from the originally planned 1.25 by the `tls-client` dependency).
  - `Makefile` targets: `build`, `test`, `test-race`, `bench`, `lint`, `vet`, `vuln`, `check-licenses`, `clean`.
  - `.golangci.yml` (enabling `errcheck`, `govet`, `staticcheck`, `ineffassign`, `unused`, `gosec`, `bodyclose`, `contextcheck`, `errorlint`, `misspell`, `revive`).
  - `.github/workflows/ci.yml` running formatting, `go vet`, `golangci-lint`, `go test -race ./...`, `CGO_ENABLED=0` cross-build (`linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`), `govulncheck`, and a permissive-license gate.
- **Exit gate:** `make check` passes cleanly with zero warnings on initial `cmd/webtile-scrape` skeleton (`webtile-scrape version`).

---

### Phase 1: SSRF-Safe Tier 1 HTTP/2 Fetcher, Extractors, and Single-URL CLI
**Goal:** Scrape any static HTML, XML, RSS/Atom, JSON, plain text, or PDF URL natively at full speed with airtight SSRF protection.

- **Packages:** `internal/config`, `internal/netutil`, `internal/egress` (`DirectDialer`), `internal/fetcher`, `internal/extract`, `cmd/webtile-scrape/cli` (`scrape`).
- **Deliverables:**
  - `internal/netutil`: URL canonicalization (default `https://`), full IPv4/IPv6/IPv4-mapped SSRF checker, atomic single-resolve `PinnedDialer`, optional bounded in-storm DNS cache.
  - `internal/fetcher`: `tls-client` Chrome/Firefox profile + `--tls-profile=std` stdlib transport, manual SSRF-validated redirect loop (max 10 hops, cross-origin credential stripping), bounded decompression (`gzip`, `deflate`, `br`, `zstd` with zip-bomb `io.LimitReader` cap), charset decoding.
  - `internal/extract`: Single-pass HTML5 parse + metadata extraction + `includeTags`/`excludeTags` (`cascadia`) + `onlyMainContent` (`go-readability/v2` with automatic full-body fallback) + `html-to-markdown/v2` GFM conversion + base64 image stripping; dedicated fast paths for RSS/Atom (`gofeed`), XML, JSON, plain text/Markdown, and PDF (`pdftotext` subprocess or `ledongthuc/pdf`); UTF-8-safe `maxChars` truncation.
  - CLI: `webtile-scrape scrape <url> [--format markdown|html|rawHtml|links] [--json] [--render http]`.
- **Exit gate (offline tests):**
  - SSRF suite blocks `127.0.0.1`, `localhost`, `[::1]`, `[::ffff:127.0.0.1]`, `169.254.169.254`, `10.0.0.1`, `100.64.0.1`, `0.0.0.0`, HTTP 302 redirect to `127.0.0.1`, and mock DNS rebinding returning `[publicIP, privateIP]`.
  - Zip-bomb test verifies rejection with `BODY_TOO_LARGE` without OOM.
  - Fixture tests verify clean Markdown for HTML articles/tables/code, verbatim XML/JSON/plain text, structured RSS/Atom, Shift-JIS/ISO-8859-1 charset decoding, and PDF text extraction.

---

### Phase 2: Storm Scheduler, Batch Engine, and Site Mapping
**Goal:** Sustain high-concurrency 100-URL storms with deterministic memory bounds, zero permit leaks, and fast cancellation.

- **Packages:** `internal/scheduler`, `internal/pipeline`, `internal/mapcrawl`, `internal/metrics`.
- **Added after Phase 1 review:** an extraction admission gate in `internal/scheduler`: a weighted semaphore charging `64 x min(len(body), 2 MiB) + len(body)` bytes per in-flight extraction against a 256 MiB budget (initial values, tuned in Phase 5; the first 768 MiB default thrashed the GC), so a storm of large pages queues instead of allocating several GB. Waiters honor the queue timeout and `ctx.Done()`.
- **Deliverables:**
  - `internal/scheduler`:
    - Split HTTP (`32`) and Browser (`min(6, max(3, NumCPU/2))`) semaphores.
    - Ref-counted per-host semaphore (`4` per origin, auto-deleted when `refs == 0`).
    - Separate queue wait timeout vs. scrape execution timeout.
    - Cached memory sampler (`MemAvailable` + cgroup v2 working-set headroom) as the admission gate for Tier 2.
    - Cancel-safe, zero-retention in-flight coalescing (`scheduler.Group`).
  - `internal/pipeline`: Single-URL and batch orchestrator (`webtile-scrape scrape --batch urls.txt`), partial-failure isolation, optional spill-to-temp-files when batch payload exceeds context budget.
  - `internal/mapcrawl`: Tier-1 `robots.txt` + `sitemap.xml` (including sitemap indexes and `.xml.gz`) + entry-page link discovery (`webtile-scrape map <url>`).
- **Exit gate (offline tests with `-race`):**
  - 100-URL concurrent storm test against local `httptest.Server` (mixed fast, slow, 429, 500, redirect, XML, HTML, SSRF-blocked endpoints): verifies per-host concurrency never exceeds cap, all slots return to `0`, per-host map size returns to `0`, and the coalescing group retains `0` entries post-completion.
  - Client cancellation test: canceling 50 mid-flight requests releases all slots within 100 ms and leaks zero goroutines.

---

### Phase 3: Escalation Classifier and Tier 2 Direct-CDP Browser Pool
**Goal:** Automatically escalate JS-heavy SPAs and soft-challenged pages to an on-demand, low-footprint headless Chromium pool without Node or Playwright.

- **Packages:** `internal/escalate`, `internal/browser`, `cmd/webtile-scrape/cli` (`doctor`).
- **Deliverables:**
  - `internal/escalate`: Deterministic classifier for SPA shells, `<noscript>` walls, `<meta refresh>`, empty HTML bodies, and Cloudflare/DataDome/PerimeterX/Akamai challenge signatures.
  - `internal/browser`:
    - Binary auto-discovery (`WEBTILE_SCRAPE_BROWSER_BIN` → `chrome-headless-shell` → system Chromium/Chrome/Brave/Edge).
    - `chromedp` allocator over `--remote-debugging-pipe` with native OS sandbox ON by default, `--disk-cache-size=1`, `--media-cache-size=1`, and SwiftShader disabled unless `screenshot` is requested.
    - Authenticated in-process SSRF CONNECT proxy on `127.0.0.1:0` sharing `netutil.PinnedDialer` (zero double DNS lookups) + tracker/ad domain filter + CDP media/font blocking for text formats (stylesheets answered locally with empty CSS so CSS-chunk preloaders resolve).
    - Lazy launch + idle auto-reaper (`90s`) + crash supervisor (automatic restart on unexpected browser exit).
    - Per-request incognito context with `defer` cleanup, DOM + network-quiet SPA settle wait, open Shadow DOM flattening script, optional full-page/viewport PNG screenshot capture.
  - `webtile-scrape doctor` command inspecting browser detection, `pdftotext`, memory limits, and SSRF status.
- **Exit gate:**
  - Offline `httptest.Server` SPA fixture (empty `#root` populated asynchronously after 300 ms XHR + open Shadow DOM component) automatically escalates from Tier 1 → Tier 2 and returns full Markdown.
  - Browser crash recovery test (killing Chromium mid-flight) verifies zero leaked semaphore permits and clean recovery on the next request.
  - Idle reaper test (short 2 s idle timeout) confirms Chromium process exits and temp profile directory is deleted.
  - Browser subresource SSRF test confirms `<img src="http://127.0.0.1:...">` and JS `fetch("http://127.0.0.1:...")` are blocked by the in-process proxy.

---

### Phase 4: Shared Daemon, HTTP REST API, and Native MCP Server
**Goal:** Deliver fast, shared-pool agent tool integration via native MCP and a clean JSON REST API.

- **Packages:** `internal/daemon`, `internal/httpapi`, `internal/mcpserver`, `cmd/webtile-scrape/cli` (`serve`, `mcp`).
- **Deliverables:**
  - `internal/daemon`: Lockfile + Unix socket (`0600`) auto-start lifecycle so multiple parallel `webtile-scrape mcp` processes share one daemon and browser pool; `--standalone` option; clean `SIGINT`/`SIGTERM` drain.
  - `internal/httpapi`:
    - `POST /v1/scrape`, `POST /v1/batch`, `POST /v1/map`.
    - `GET /health/liveness`, `GET /health/readiness`, `GET /metrics`.
    - `Host`-header DNS-rebinding guard and mandatory constant-time Bearer token middleware when listening on non-loopback addresses.
  - `internal/mcpserver`:
    - Built on `github.com/modelcontextprotocol/go-sdk/mcp` for both stdio (`webtile-scrape mcp`) and Streamable HTTP (`POST /mcp`).
    - Registers `scrape`, `scrape_batch`, and `map` with exact JSON schemas and read-only/open-world annotations from `docs/API_AND_MCP_SPEC.md`.
- **Exit gate:**
  - End-to-end stdio MCP test spawning `webtile-scrape mcp` and invoking `initialize`, `tools/list`, `scrape`, `scrape_batch`, and `map` against local fixtures.
  - Multi-client concurrency test: 4 concurrent `webtile-scrape mcp` processes share one auto-started daemon and never launch duplicate browsers.
  - REST API contract test: `POST /v1/scrape`, `POST /v1/batch`, and `POST /v1/map` match documented JSON envelopes and error codes.
  - Non-loopback bind without `--auth-token` exits with code `2`.

---

### Phase 5: Storm Benchmarks, Accuracy Suite, and Hardening
**Goal:** Measure real performance, memory ceilings, and extraction quality against our design targets before adding optional egress features.

- **Deliverables:**
  - Automated offline benchmark suite (`internal/pipeline/storm_bench_test.go` and `scripts/bench.sh`) measuring:
    1. Idle RSS (before and after browser idle reap).
    2. 60-page static HTML/XML/docs storm at 30 concurrent requests (wall time, peak RSS, allocs, CPU).
    3. 100-URL mixed storm (70 static/XML/JSON/PDF + 20 JS SPAs + 5 slow/timeouts + 5 SSRF/403 blocked) measuring completion rate, peak RSS, and post-storm memory reclamation.
    4. `go test -race` stress test verifying zero data races and zero goroutine/FD/temp-dir leaks.
  - Opt-in live web accuracy suite (`--tags=live`, never run in default CI) verifying real-world docs, RSS feeds, SPAs, and TLS fingerprint checks against `tls.peet.ws` / real origins. Implemented in `internal/livetest` (`make test-live`): 8 documentation pages of different shapes, an RSS and an Atom feed, one client-rendered page through the browser tier, the TLS and HTTP/2 fingerprint invariants, the SSRF guard on a real name that resolves to loopback, and a 20-URL batch; a case skips when its origin is unreachable, rate-limited or serves a challenge, and the batch passes when at least 90 percent of the reachable origins succeed (it skips below 10 reachable).
  - Update `README.md` with **actual measured numbers** (replacing projected targets).
- **Exit gate:** Measured numbers meet or improve on design targets (idle ≤ 25 MiB, 60-page static storm ≤ 90 MiB peak, 0 leaked permits/tabs/files).

---

### Phase 6: Optional Rootless WireGuard Egress, Packaging, and Open-Source Launch (`v0.1.0`)
**Goal:** Ship optional rootless VPN egress, Linux service/container templates, cross-platform binaries, and public open-source polish.

- **Deliverables:**
  - `internal/egress/wireguard.go`, `internal/app`, `internal/service`, and `cmd/webtile-scrape/cli` *(implemented)*: Userspace `wireguard-go` + `tun/netstack` dialer wired into `app.NewContext` (Tier 1 fetcher + Tier 2 browser proxy + `webtile-scrape map`), global `--egress` / `WEBTILE_SCRAPE_EGRESS` and `--wg-config` / `WEBTILE_SCRAPE_WG_CONFIG` flags, `webtile-scrape egress status|direct|wireguard [--json]`, active `webtile-scrape doctor` egress probe (avoiding a second tunnel when a daemon is running), `GET /health/readiness` `egressMode`, `webtile-scrape mcp` fail-closed mismatch refusal against running daemons, strict `0600`/owner/regular-file/`1 MiB` config checks, key redaction, and `EGRESS_UNAVAILABLE` failure on tunnel outage.
  - `deploy/webtile-scrape.service` (hardened systemd user unit) and `deploy/Dockerfile` (optional minimal container with `webtile-scrape` + the Debian `chromium` package, non-root, written and reviewed but not built by any check).
  - `.goreleaser.yaml` + `.github/workflows/release.yml` building checksummed static archives for `linux` (`amd64`, `arm64`), `darwin` (`amd64`, `arm64`), and `windows` (`amd64`), plus Homebrew tap (`webtile-oss/homebrew-tap`), Scoop bucket (`webtile-oss/scoop-bucket`), Linux `.deb`/`.rpm`/`.apk` packages (GoReleaser `nfpms`), `go install` instructions, and checksum-verified Scrape-only `install.sh`/`install.ps1`. The Homebrew cask clears `com.apple.quarantine` from the un-notarized binary with a GoReleaser v2.19+ `hooks.post.install_steps` step (`on_macos`, `/usr/bin/xattr -dr`). `README.md` leads with the unified Webtile installer (`curl -fsSL https://webtile.sh/install | sh`, `irm https://webtile.sh/install.ps1 | iex`), which covers Scrape, Focus, Search and Track; `--products scrape --yes` / `-Products scrape -Yes` is the non-interactive form, and the Scrape-only installers stay as a secondary path.
  - `webtile-scrape update` (`internal/update`, *implemented*): checks `github.com/webtile-oss/scrape` releases only on explicit invocation, verifies the SHA-256 from `checksums.txt`, atomically replaces the running binary, refuses to overwrite binaries owned by a package manager (prints the matching upgrade command instead), supports `--check` and `--version vX.Y.Z`, and prints a note that a running daemon must be restarted to pick up the new version. No automatic update checks on `scrape`, `mcp`, or `serve`; `WEBTILE_SCRAPE_NO_UPDATE_CHECK=1` disables the check in `doctor`.
  - Pre-launch checklist:
    - Confirm `github.com/webtile-oss/scrape` in `go.mod`, `README.md`, and `.goreleaser.yaml`.
    - Run full dependency license audit (`MIT`/`BSD`/`Apache-2.0` only).
    - Verify zero personal paths, tokens, or private infrastructure references in git history.
    - Enable GitHub Private Vulnerability Reporting and branch protection on `main`.
    - Tag `v0.1.0`.
