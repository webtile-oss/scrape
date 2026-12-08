# webtile-scrape System Architecture

This document specifies the internal architecture, package boundaries, concurrency model, and resource budgets of `webtile-scrape`.

---

## 1. Design Goals and Non-Goals

### Goals
1. **Single static Go binary (`CGO_ENABLED=0`):** Easy to install on Linux, macOS, and Windows with no Docker daemon, no Redis, no PostgreSQL, and no Node.js runtime.
2. **Low storage and low idle RAM:** ~15–25 MB binary, 0 MB extra browser disk when reusing system Chrome/Chromium (or ~280 MB for standalone `chrome-headless-shell`), and ≤ 25 MiB idle RSS when no browser jobs are active.
3. **Resilient under agent scrape storms:** Handle bursts of 20–100 distinct mixed URLs (static HTML, SSR apps, JS-heavy SPAs, XML/RSS/Atom feeds, JSON, PDFs) cleanly on modest 4–8 core, 8 GB RAM laptops without timeout cascades, OOM kills, DNS floods, or semaphore deadlocks.
4. **Native MCP + standalone HTTP REST API:** Provide first-class, low-latency MCP tools (`webtile-scrape mcp` stdio and `/mcp` Streamable HTTP) including single-call batch scraping, alongside a clean JSON REST API (`POST /v1/scrape`, `POST /v1/batch`, `POST /v1/map`).
5. **Zero persistent scrape caching:** Never retain scraped page contents on disk or in long-lived RAM caches.
6. **Honest degradation:** Never disguise a WAF challenge page, empty SPA shell, or truncated page as a clean scrape; expose explicit diagnostic metadata on every response.
7. **Original MIT codebase:** Written from scratch in Go with permissive dependencies only.

### Explicit Non-Goals (v1)
- **No web search engine or search API integration** (search discovery is out of scope for v1).
- **No recursive site crawler (`crawl`) or persistent job queues.**
- **No built-in LLM extraction** (`json` schema extraction, `summary`, `query`, `highlights` are left to the calling AI agent).
- **No Office document parsers** (`.docx`, `.xlsx`, `.pptx`) in v1; focus is HTML, XML/RSS/Atom, JSON, Markdown, plain text, and PDF.
- **No external paid stealth proxy integration** (hard interactive CAPTCHAs, login walls, and paywalls are detected and reported honestly rather than bypassed via third-party services).

---

## 2. High-Level System Diagram

```text
┌────────────────────────────────────────────────────────────────────────────┐
│                               Callers                                      │
│  • AI Agent (stdio MCP via `webtile-scrape mcp`)                                 │
│  • AI Agent / IDE (Streamable HTTP MCP via `POST /mcp`)                    │
│  • HTTP API client / curl (`POST /v1/scrape`, `/v1/batch`, `/v1/map`)      │
│  • Terminal user (`webtile-scrape scrape`, `webtile-scrape map`, `webtile-scrape doctor`)    │
└───────────────────┬────────────────────────────────────┬───────────────────┘
                    │ Unix socket (0600) or              │ HTTP 127.0.0.1:4242
                    │ auto-started local daemon          │
                    ▼                                    ▼
┌────────────────────────────────────────────────────────────────────────────┐
│                        webtile-scrape Daemon (`internal/daemon`)                 │
│  ┌──────────────────────────────┐   ┌───────────────────────────────────┐  │
│  │ Native MCP Server            │   │ HTTP REST Server                  │  │
│  │ (`internal/mcpserver`)       │   │ (`internal/httpapi`)              │  │
│  │ • scrape                     │   │ • POST /v1/scrape                 │  │
│  │ • scrape_batch               │   │ • POST /v1/batch, /v1/map         │  │
│  │ • map (+ ExtraFeatures)      │   │ • GET /health/liveness, /readiness│  │
│  └──────────────┬───────────────┘   │ • GET /metrics, POST /mcp         │  │
│                 └─────────┬─────────┴─────────────────┬─────────────────┘  │
│                           ▼                           ▼                    │
│  ┌──────────────────────────────────────────────────────────────────────┐  │
│  │              Scrape Pipeline (`internal/pipeline`)                   │  │
│  │  Normalize URL → In-flight Singleflight → Storm Scheduler → Route    │  │
│  └───────────┬─────────────────────────────────────────┬────────────────┘  │
│              │                                         │                   │
│              ▼                                         ▼                   │
│  ┌─────────────────────────────────┐     ┌──────────────────────────────┐  │
│  │ Storm Scheduler                 │     │ Escalation & Block Detector  │  │
│  │ (`internal/scheduler`)          │     │ (`internal/escalate`)        │  │
│  │ • HTTP semaphore (default 32)   │     │ • Content-Type short-circuit │  │
│  │ • Browser semaphore (default 3 to 6) │     │ • SPA shell heuristics       │  │
│  │ • Per-host cap (default 4)      │     │ • WAF/CAPTCHA signatures     │  │
│  │ • RAM admission guard           │     │ • Explicit render overrides  │  │
│  └───────────┬─────────────────────┘     └──────────────┬───────────────┘  │
│              │                                          │                  │
│     Tier 1 (Default First)                    Tier 2 (On Demand Only)      │
│              ▼                                          ▼                  │
│  ┌─────────────────────────────────┐     ┌──────────────────────────────┐  │
│  │ Native HTTP/2 + TLS Client      │     │ Direct-CDP Browser Pool      │  │
│  │ (`internal/fetcher`)            │     │ (`internal/browser`)         │  │
│  │ • utls/fhttp browser profiles   │     │ • Lazy Chromium launch       │  │
│  │ • Manual SSRF-checked redirects │     │ • Idle auto-reap (90 s)      │  │
│  │ • gzip/deflate/br/zstd + cap    │     │ • Per-req incognito context  │  │
│  │ • Charset sniff → UTF-8         │     │ • Media/font/ad blocking     │  │
│  └───────────┬─────────────────────┘     │ • DOM/network settle wait    │  │
│              │                           │ • Open Shadow DOM flattening │  │
│              │                           │ • In-process SSRF proxy      │  │
│              │                           └──────────────┬───────────────┘  │
│              └────────────────────┬─────────────────────┘                  │
│                                   ▼                                        │
│  ┌──────────────────────────────────────────────────────────────────────┐  │
│  │        Single-Pass Extractor & Converter (`internal/extract`)        │  │
│  │  HTML (Readability + html-to-markdown/v2) │ RSS/Atom │ XML │ JSON │  │
│  │  Plain Text/Markdown │ PDF (pdftotext or pure-Go pdf)                │  │
│  └──────────────────────────────────────────────────────────────────────┘  │
│                                   │                                        │
│  ┌────────────────────────────────┴─────────────────────────────────────┐  │
│  │ Network & Egress Layer (`internal/netutil`, `internal/egress`)       │  │
│  │ • Atomic single-resolve SSRF-pinned DialContext                      │  │
│  │ • Optional bounded short-TTL storm DNS cache (default 512 entries)   │  │
│  │ • Direct host dialer OR optional rootless wireguard-go netstack      │  │
│  └──────────────────────────────────────────────────────────────────────┘  │
└────────────────────────────────────────────────────────────────────────────┘
```

---

## 3. Package Layout

`webtile-scrape` uses Go's standard `cmd/` + `internal/` layout with explicit constructor injection (no DI framework, no global mutable singletons):

```text
cmd/
  webtile-scrape/              # Thin CLI entry point and unified command registry (`cmd/webtile-scrape/cli`)
internal/
  brand/                 # Brand and standalone product identity (Webtile, Webtile Scrape, webtile-scrape, webtile-oss/scrape, WEBTILE_SCRAPE_*, webtile/scrape dirs)
  config/                # Layered configuration (CLI flags > env vars > config file > defaults)
  netutil/               # SSRF IP validator, single-resolve pinned DialContext, bounded DNS cache, URL normalization
  egress/                # Dialer abstraction: Direct dialer + optional rootless wireguard-go netstack dialer
  scheduler/             # Split HTTP/browser semaphores, ref-counted per-host limiter, RAM gate, cancel-safe in-flight group
  fetcher/               # Tier 1 HTTP/2 + TLS client (utls/fhttp + stdlib fallback), redirect loop, decompression, charset
  escalate/              # Deterministic Tier 1 → Tier 2 SPA/empty-shell classifier and WAF/CAPTCHA detector
  browser/               # Tier 2 direct-CDP pool (chromedp), lazy launcher, idle reaper, crash supervisor, in-process SSRF proxy
  extract/               # Single-pass extractors: HTML/Readability/Markdown, RSS/Atom, XML, JSON, text, PDF, links, metadata
  pipeline/              # End-to-end single-URL and batch scrape orchestrator
  mapcrawl/              # Fast Tier-1 sitemap.xml + robots.txt + HTML link discovery for map
  daemon/                # Local daemon lifecycle, Unix socket/TCP auto-start, lockfile, graceful drain
  httpapi/               # REST API: core platform routes (/health/*, /metrics, /mcp), Webtile Scrape routes (/v1/scrape, /v1/batch, /v1/map), plus Config.ExtraRoutes
  mcpserver/             # Native MCP server ("webtile-scrape", stdio + Streamable HTTP) with pluggable Feature / ToolSpec modules; ships ScrapeFeature
  metrics/               # Lock-free atomic counters and runtime telemetry snapshot
  app/                   # Wiring: builds fetcher, scheduler, browser pool and pipeline from config (shared by CLI, daemon and MCP)
  service/               # The Service interface used by httpapi and mcpserver, its local implementation over app, and batch shaping with spill-to-files
  client/                # Service implementation that talks to a running daemon over the Unix socket or TCP
  rcerr/                 # Typed error codes shared by every package (INVALID_URL, SSRF_BLOCKED, ...)
  version/               # Build version, commit, and Go version info
  update/                # `webtile-scrape update` self-update (Phase 6)
  updatecheck/           # Opt-in daily release check: setting file, cache file, and MCP session notifier
```

---

## 4. Subsystem Design Details

### 4.1 Storm Scheduler (`internal/scheduler`)

The scheduler isolates cheap HTTP fetches from expensive browser renders and prevents a 100-URL storm from exhausting laptop RAM, file descriptors, or remote origin rate limits.

1. **Split concurrency pools:**
   - **Tier 1 HTTP pool:** Default `32` concurrent in-flight fetches (`WEBTILE_SCRAPE_MAX_HTTP`). Each in-flight fetch uses a bounded buffer (~100 KB typical, capped at `WEBTILE_SCRAPE_MAX_BODY_MB`, default 15 MiB, allowed range 1 to 1024).
   - **Resident bodies:** a downloaded body is never parked outside a slot (rule 5 of section 4.8), and the bytes that slots hold are budgeted: a resident-body budget (default `128 MiB`, `WEBTILE_SCRAPE_BODY_BUDGET_MB`, range 16 to 4096) is charged while a body is downloaded and until it has been extracted. The charge is the `Content-Length` for an identity-encoded response and an initial 2 MiB otherwise, growing as bytes are read; the charge never grows past the body size limit, so an oversize body fails at once with `BODY_TOO_LARGE` even while the budget is busy. Waiting for the budget is bounded: a reservation that is not granted within 15 s, and a growth that is not granted within 5 s, fail that request with `QUEUE_TIMEOUT` and release its charge. Bodies of unknown length (chunked, or compressed) would wait on each other once their partial charges fill the budget, so the order is fixed: a growth of a body that is already admitted is served before every queued reservation; the growth of the oldest live reservation (the smallest admission sequence number) is granted at once even above the cap; every other growth and reservation waits inside the cap in first-come order. One body can therefore always finish, and the total exceeds the cap by at most the growth of the oldest body (bounded by the maximum body size). Measured before this rule: 60 pages of 14 MiB served chunked gave 38 `QUEUE_TIMEOUT`, served gzip-compressed 53, and the same pages with a `Content-Length` 0. A Tier 1 body that is handed to the browser is released before the render. At most `min(GOMAXPROCS, 4)` extractions run at once (`WEBTILE_SCRAPE_MAX_EXTRACT`).
   - **Tier 2 Browser pool:** Default `min(6, max(3, runtime.NumCPU()/2))` concurrent tabs (`WEBTILE_SCRAPE_MAX_BROWSER`), configurable up to `16`. The default comes from a tab sweep on a browser-heavy storm (60 same-host pages, 30 at once, half of them forced into the browser): with 2 tabs 28% of the requests timed out in the queue, with 4 tabs about 7%, from 6 tabs none; the storm took about 19 s with 2 or 4 tabs, 14-17 s with 6, 10-12 s with 12 and 7-10 s with 16, and the peak memory (webtile-scrape plus browser tree, cgroup counter) was 221, 290, 328, 387, 443 and 556 MiB for 2, 4, 6, 8, 12 and 16 tabs. Six tabs is the smallest count without failures; the floor of 3 keeps weak laptops from starving, and the RAM gate protects them.
2. **Per-host concurrency limiter:**
   - Default `4` concurrent requests per normalized `(scheme, host, port)` (`WEBTILE_SCRAPE_MAX_PER_HOST`); a trailing dot on the hostname is stripped so one origin has one entry.
   - Implemented as a mutex-protected map of entries with a ref count and a **FIFO waiter queue**; entries are deleted as soon as `refs == 0`, guaranteeing **O(active hosts)** memory with zero leak over millions of distinct domains.
   - Class (HTTP or browser) admission also uses one **FIFO waiter queue per class**; a release wakes exactly one eligible waiter (no broadcast wakeups), so waiters cannot be starved behind newer arrivals and a release costs O(1).
   - A request acquires its per-host slot first and its class slot second, so waiters for a saturated host never occupy class slots that other hosts need.
   - Escalation from Tier 1 to Tier 2 keeps the per-host slot and **swaps only the class slot** (`Slot.SwitchClass`): it releases the HTTP class slot and queues for a browser slot, so a burst of escalations can never deadlock on the per-host limit.
3. **Separate queue budget vs. execution budget:**
   - Waiting to acquire a slot uses a bounded queue timeout: `min(25 s, max(40% of the request timeout, timeout - 10 s))`, so a request keeps at least 10 s for its own work (5 s timeout: 2 s; 10 s: 4 s; 30 s: 20 s; 60 s or more: 25 s) so requests waiting behind a slow Tier 2 burst fail cleanly with `QUEUE_TIMEOUT` instead of entering Chromium with 1 second left and timing out mid-render.
   - All waits select on `ctx.Done()`; if the caller disconnects, the waiter exits immediately and never acquires a slot.
4. **Adaptive memory-pressure admission guard:**
   - Before admitting a new Tier 2 browser tab, the scheduler consults a cached memory reading refreshed at most every 250 ms by **one** sampler that runs only while browser waiters exist (reads are never made while holding the scheduler mutex and never per waiter).
   - The reading is the smaller of host `MemAvailable` (`/proc/meminfo`, Linux) and, when the process runs in a cgroup v2 with a finite `memory.max`, the headroom of every cgroup from the process's own up to the root that has a finite `memory.max` (the minimum wins), where headroom = `memory.max - (memory.current - inactive_file)` clamped at 0 (the working-set definition used by kubelet and cAdvisor, so reclaimable page cache does not trigger false pressure; if `memory.stat` is unreadable the plain `memory.max - memory.current` is used), so a `MemoryMax=` systemd limit is respected. On platforms without a reading, the gate admits.
   - If the reading falls below a configurable floor (default `512 MiB`), new Tier 2 admissions wait for it to recover. If the queue timeout elapses while memory is still below the floor, the request fails with `MEMORY_PRESSURE` (with a zero queue timeout, the wait fails once the reading has stayed below the floor continuously for 15 s) instead of triggering the OS OOM killer. The process heap is governed separately by `WEBTILE_SCRAPE_GO_MEM_LIMIT`.
5. **Zero-retention in-flight coalescing:**
   - Simultaneous identical requests share one in-flight execution. The key covers **every request field that changes the output**: canonical URL, render mode, `onlyMainContent`, `removeBase64Images`, `skipTlsVerification`, `mobile`, `waitFor`, `maxChars`, `maxPdfPages`, `screenshotFullPage`, `timeoutMs`, the sorted de-duplicated format set, the sorted de-duplicated include/exclude selectors, and a SHA-256 of the sorted custom headers. The shared execution runs with the first caller's context values (never its cancellation) and `timeoutMs` is part of the key, so a joiner never inherits a shorter deadline than it asked for. Requests that differ in any of these never share a result.
   - Sharing uses a cancel-safe in-flight group (not `x/sync/singleflight`, which cannot cancel when all waiters leave).
   - The shared execution is canceled only when **all** subscribed callers cancel.
   - Immediately upon completion, the entry is removed—**zero scraped bytes are retained after the response is sent**.

### 4.2 Tier 1: Native HTTP/2 + TLS Fast Path (`internal/fetcher`)

Tier 1 handles ~70–85% of real-world agent scrapes without launching a browser.

1. **TLS and HTTP/2 client:**
   - Default profile uses `github.com/bogdanfinn/tls-client` (`fhttp` + `utls`) configured with a current Chrome TLS/HTTP2 profile (`ClientHello` + HTTP/2 `SETTINGS` + pseudo-header order) and a matching Chrome `User-Agent` and `Sec-CH-UA` header set.
   - A `--tls-profile=std` flag switches to standard library `net/http` (HTTP/2 enabled) for environments or tests preferring pure stdlib networking.
   - Connection pooling reuses HTTP/2 streams across requests to the same origin; idle connections expire after 30 s. Because `tls-client` holds a global lock across the TCP dial and TLS handshake, `fetcher` keeps one client per origin (scheme + host) in a bounded pool (512 origins, idle eviction after 30 s) so a stalled handshake on one origin cannot delay fetches to other origins.
2. **Manual SSRF-checked redirect loop:**
   - Automatic redirects are disabled on the HTTP client. `fetcher` follows up to 10 `301`/`302`/`303`/`307`/`308` hops manually:
     - Re-validates the resolved URL scheme (`http`/`https` only) and SSRF IP policy on every hop.
     - Strips `Authorization`, `Cookie`, and `Proxy-Authorization` headers when crossing to an unrelated registrable domain (different eTLD+1), while preserving cookies across same-site subdomains (for authenticated redirects).
3. **Streaming decompression and body caps:**
   - Supports `gzip`, `deflate`, `br` (Brotli), and `zstd` (`Accept-Encoding: gzip, deflate, br, zstd`).
   - Wraps the **decompressed** reader in `io.LimitReader(r, maxBytes+1)` (default `15 MiB` for HTML/XML/JSON/text, `32 MiB` for PDF) so a malicious compressed payload (zip bomb) cannot exhaust RAM. Decoder memory is bounded as well: the zstd decoder window is capped at 8 MiB, and a response listing more than 3 non-identity `Content-Encoding` codings is rejected with `FETCH_FAILED` before any decoder is built (stacked decoders would otherwise multiply memory). If exceeded, returns `BODY_TOO_LARGE` (or truncates cleanly if configured).
4. **Charset decoding:**
   - Detects encoding in order: BOM → HTTP `Content-Type` `charset=` → HTML `<meta charset>` sniff (`golang.org/x/net/html/charset.DetermineEncoding`) → `windows-1252` (the WHATWG default). Because `DetermineEncoding` reports `windows-1252` for undeclared UTF-8 pages whose only non-ASCII byte is near the end of its 1024-byte window, `fetcher` applies one correction on the full body: when the library result is `windows-1252`, not certain, and the body contains non-ASCII bytes that together form valid UTF-8, the body is treated as UTF-8. This deliberately also overrides a `<meta>` declaration of `windows-1252` or `ISO-8859-1` (mislabeled UTF-8 pages are far more common than Latin-1 text that happens to be valid UTF-8). A charset declared in the HTTP `Content-Type` header is certain and is never overridden.

### 4.3 Escalation & Block Detection (`internal/escalate`)

After Tier 1 completes (when `render == "auto"`), `escalate.Classify()` inspects HTTP status, headers, `Content-Type`, and a fast single-pass scan of the raw HTML:

| Condition | Decision | Reason Tag |
| --- | --- | --- |
| Caller set `render == "http"` | Accept Tier 1 | `forced_http` |
| Caller set `render == "browser"`, `waitFor > 0`, `screenshot`, `mobile`, or `actions` | Bypass Tier 1 → Tier 2 | `browser_option_required` |
| `Content-Type` is XML/RSS/Atom, JSON, Markdown, plain text, or PDF | Accept Tier 1 (never browser) | `non_html_content` |
| Strong markers at any status 200-599: header `cf-mitigated: challenge` or a `<title>` of exactly `Just a moment...` (Cloudflare); Reddit's script check (a first `<title>` of exactly `Reddit` with a form carrying both `name="js_challenge"` and `name="jsc_token"`) or its CAPTCHA page (a first `<title>` of exactly `Reddit - Prove your humanity`), vendor `reddit`; vendor markers only at status `403`/`429`/`503`: Cloudflare `/cdn-cgi/challenge-platform` path (ordinary 200 pages inject it for JavaScript Detections, so it is not strong), DataDome, PerimeterX, or Akamai markers | Escalate to Tier 2 once; if Tier 2 still matches, flag `blocked: true` | `challenge_detected` |
| HTML contains `<meta http-equiv="refresh">` whose content has a non-empty target, either `<delay>; url=<target>` or the spec form `<delay>; <target>`; `,` is accepted as the separator as well as `;` (per the HTML specification) | Escalate to Tier 2 | `meta_refresh` |
| Content text < 250 chars AND (an empty SPA root (element with id `root`/`app`/`__next`/`__nuxt`, or an `<app-root>` element, with no element children and no text) OR an empty main landmark (a visible `<main>` or `[role="main"]` outside page chrome with no content text)) AND (at least one external `<script src>` OR inline script bytes > 10 KB), OR content text < 40 chars AND a `<noscript>` JS-required message (a noscript widget message on a page with real content never escalates) | Escalate to Tier 2 | `spa_shell` |
| HTTP `200` and either no visible text at all (`0` non-whitespace chars), or no content text while the page carries an external or inline script (all of its text is page chrome or hidden) | Escalate to Tier 2 | `empty_content` |
| Content text < 250 chars AND inline scripts (without `src`, not structured data such as `application/ld+json`, `importmap` or `speculationrules`) hold at least 2,048 bytes; OR content text < 40 chars AND at least one external script AND at least 512 bytes of such inline script (a small bootstrap loader next to a library); in both cases the scan was not truncated: the page builds its content from script data | Escalate to Tier 2 | `script_data` |
| Otherwise | Accept Tier 1 | `static_sufficient` |

*Content text* is the visible text (non-whitespace runes) outside page chrome: text inside `<header>` (except a `<header>` inside the main landmark, which is article content), `<nav>`, `<footer>`, `<aside>`, `<dialog>`, elements with the ARIA role `navigation`, `banner`, `contentinfo`, `dialog` or `alertdialog`, hidden subtrees (`hidden`, `aria-hidden="true"`, an inline `display:none` or `visibility:hidden`) and `<select>`/`<datalist>` option lists does not count, so a large navbar or footer cannot hide an empty application shell. The scanner tracks only the outermost open chrome element, so an unclosed tag inside it cannot leak past its end tag.

A `Content-Type` that fails to parse is treated as HTML when its leading token is `text/html` or `application/xhtml+xml`, otherwise as non-HTML. The classifier's tokenizer buffer is capped at 256 KiB per token. If a token exceeds the cap the scan stops and the result is marked truncated: a truncated scan never yields `empty_content` or an empty-root `spa_shell` from an element still open at the cut (the classifier does not guess from content it never saw). External scripts hosted on the known analytics/ad suffixes (the proxy block list) do not count toward the SPA-shell script test, and `id` attributes on void elements or inside `<template>` never make an SPA root. A `Content-Type` is cut at the first of `;`, `,`, space or tab before parsing.

If Tier 2 is unavailable (no Chromium installed on the machine), `webtile-scrape` does **not** silently drop the reason: it returns the Tier 1 content (if any) with `metadata.warning = "browser escalation recommended (spa_shell) but no Chromium binary found"` or an explicit `BROWSER_UNAVAILABLE` error when `render == "browser"`.

### 4.4 Tier 2: On-Demand Direct-CDP Browser Pool (`internal/browser`)

Tier 2 drives Chromium directly via `github.com/chromedp/chromedp` over `--remote-debugging-pipe` (no external WebDriver, no Node.js, no Playwright, no exposed TCP debug port).

1. **Binary discovery order:**
   1. Explicit `--browser-bin` / `WEBTILE_SCRAPE_BROWSER_BIN`.
   2. `chrome-headless-shell` / `chromium-headless-shell` on `PATH` or `~/.cache/webtile/scrape/browser/`.
   3. System `chromium`, `chromium-browser`, `google-chrome`, `google-chrome-stable`, `brave-browser`, `microsoft-edge` (plus standard macOS `.app` and Windows Program Files paths).
2. **Lazy startup and idle auto-reap:**
   - The browser process is **not** launched at daemon startup.
   - First Tier 2 request acquires the pool lifecycle mutex, creates an ephemeral temp `--user-data-dir` (mode `0700`), starts the in-process SSRF proxy, and launches Chromium.
   - An idle timer resets whenever active tabs drop to `0`. After `WEBTILE_SCRAPE_BROWSER_IDLE` (default `90s`) with zero active tabs, the pool shuts down Chromium and deletes the temp profile directory. Idle RAM drops back to roughly 20–40 MiB (20–22 MiB before the first use; 33–39 MiB after a storm of small pages and about 50 MiB one minute after a storm of 160 pages of 2 and 14 MiB with a 355 MiB peak, because the Go heap and the mapped binary are not fully returned to the OS; the 25 MiB target after a storm is not met; measured in the wave 2 and fix round 3 audits).
3. **Crash supervision:**
   - A goroutine monitors the browser allocator context/process. If Chromium crashes or exits unexpectedly, the pool increments its generation ID, cancels dependent tab contexts, cleans up the dead temp dir, and transparently starts a fresh browser on the next Tier 2 request.
4. **Per-request isolation and leak-proof cleanup:**
   - Every scrape creates an isolated incognito browser context (`target.CreateBrowserContext`), opens one tab, runs navigation + extraction, and closes the tab and browser context inside `defer` blocks **before** releasing the scheduler's browser semaphore permit (which is also in its own top-level `defer`, so a tab-close error can never leak a permit).
5. **Low-resource Chromium flags:**
   - Keeps Chromium's native OS sandbox **enabled** on host laptops (only passes `--no-sandbox` when explicitly configured via `--browser-no-sandbox` for unprivileged containers).
   - Passes `--headless=new` (or uses `chrome-headless-shell`), `--disable-gpu`, `--disk-cache-size=1`, `--media-cache-size=1`, `--disable-background-networking`, `--disable-dev-shm-usage`, `--mute-audio`, `--no-first-run`, `--disable-sync`, `--disable-extensions`, `--disable-blink-features=AutomationControlled`, `--force-webrtc-ip-handling-policy=disable_non_proxied_udp`, `--proxy-server=http://127.0.0.1:<ephemeralPort>`, and `--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1`.
   - `--disable-software-rasterizer` is **not** passed: flags are per browser process while screenshots are per request, so the software rasterizer must stay available for screenshots.
   - Sets the browser `User-Agent` to match the real detected Chromium major version (preventing UA/engine version mismatches).
6. **In-process SSRF & resource-blocking CONNECT proxy:**
   - Listens on `127.0.0.1:0`. Every render registers its own random credential (at most 64 at once; a render that cannot register one fails closed), answers the proxy's `Fetch.authRequired` challenge with it, and revokes it when the tab closes, so local untrusted processes cannot use the proxy and a closed tab can no longer reach an origin.
   - Every HTTP request and HTTPS `CONNECT` tunnel passes through `internal/netutil`'s single-resolve SSRF-pinned dialer (and optional WireGuard egress dialer)—**one DNS lookup per host, zero double lookups**.
   - Blocks common ad/analytics tracker domains at the proxy/CDP layer.
   - When `screenshot` is **not** requested (the common Markdown/HTML case), refuses `image`, `media` and `font` requests and the favicon via CDP `Fetch` interception, and answers every `stylesheet` request that is not on an ad host with an empty `200 text/css` response (`Fetch.fulfillRequest`), so no stylesheet is fetched over the network while the CSS-chunk preloaders of Vite, SvelteKit, Vue and Webpack applications still resolve; refusing them made such applications abort client-side rendering (configurable via `blockMedia`, default `true` for text formats).
7. **Smart SPA settle wait and open Shadow DOM flattening:**
   - Navigates and waits for `DOMContentLoaded`.
   - Tracks pending XHR, Fetch and script requests via CDP `Network` events plus a lightweight DOM text-length probe until either:
     - Zero pending XHR, Fetch or script requests and DOM text length stable for `500 ms`, OR
     - Explicit `waitFor` duration elapses (if caller specified `waitFor > 0`), OR
     - Hard settle cap (default `5 s` within overall scrape timeout) is reached.
   - Optionally performs one viewport scroll if `scroll: true` is requested.
   - Captures final HTML via a compact read-only `Runtime.evaluate` script that imports the document into an **inert** document (so no resource is fetched a second time) and flattens open Shadow Roots (`el.shadowRoot`) into serialized HTML, ensuring Web Component pages are captured faithfully. The script truncates the serialized document in the page at the configured maximum body size, so a hostile DOM cannot exhaust webtile-scrape's memory.
   - Known limits (accepted for v1): the text-length probe treats a DOM that changes without changing its text length as stable; a hung parser-blocking script means `DOMContentLoaded` never fires and the render ends in `UPSTREAM_TIMEOUT` without partial content; a document nested several thousand levels deep can stall the browser's DOM tracking until the timeout; `Render` may return up to about 3 s after its deadline while the browser context is disposed (the CDP cleanup of a tab that has already ended is skipped).

### 4.5 Single-Pass Extractor & Converter (`internal/extract`)

**Phase 1 limits and rules (decided after review):**
- `links` and `images` are collected from the whole cleaned document (scripts and styles removed) **before** `includeTags`/`excludeTags` and readability run, so navigation links stay available for site exploration; `markdown` and `html` reflect the main-content selection.
- HTML larger than **2 MiB** (decoded) is truncated to its first 2 MiB for parsing, with `metadata.warning` set; `rawHtml` still carries the full body. Measured cost is roughly 60-100x the input size in transient allocations, so this cap alone does not bound a storm: Phase 2 adds a memory-weighted extraction admission gate (see `IMPLEMENTATION_PLAN.md`). Both numbers are initial values that Phase 5 benchmarks will tune.
- A fetched page whose HTTP status is 400 or higher (and that is not a challenge page) is still returned, but with `metadata.warning` set to `HTTP status <code>` so it is never mistaken for a healthy page.
- A malformed CSS selector returns `INVALID_REQUEST`; an HTML/Markdown conversion failure or a recovered panic returns `EXTRACT_FAILED`; an unsupported content type or an unparseable RSS/Atom feed returns `UNSUPPORTED_FORMAT`. If `includeTags`/`excludeTags` are given and the resulting Markdown is whitespace-only although the cleaned whole document had visible text, the result is returned empty with a `metadata.warning` ("includeTags/excludeTags matched nothing usable; result is empty").
- When readability drops the page headline, the `<h1>` whose text best matches `<title>` is restored (otherwise the first `<h1>` inside `<main>`/`<article>`); a header `<h1>` is promoted only when its text matches the document title and no matching `<h1>` exists outside `<header>`/`<nav>`/`<footer>`. When several `<h1>` match the title, one outside `<header>`/`<nav>`/`<footer>` wins, then the longer text.
- PDF via `pdftotext` runs in its own process group (Unix) with, on Linux only, a best-effort 2 GiB address-space limit (`ulimit -v`; a failure to set it is not fatal), a 20 s timeout, a 2 s `WaitDelay`, a 4 MiB stdout cap and a 512-byte stderr cap. The pure-Go PDF fallback refuses PDFs over 8 MiB and is best-effort only: a small PDF can still expand inside one page, so installing `pdftotext` (poppler-utils) is recommended for untrusted input.
- **Extraction admission gate:** the default budget is **256 MiB** against a weight of `64 x min(len(body), 2 MiB) + len(body)` per extraction (the HTML parser reads at most 2 MiB) (a body whose weight exceeds the budget runs alone), matched to the default Go memory limit of 512 MiB (section 4.7). With this weight a body of 2 MiB or more weighs about 130 MiB, so such pages are extracted one at a time (measured: 60 pages of 14 MiB at concurrency 30 finished in 13 s with no timeout and 417 MiB peak RSS, one extraction at a time); the transient cost that was measured for a 2 MiB page is about 72 MiB, so the weight is conservative and the Phase 5 benchmark decides whether to lower it. The first defaults (768 MiB against a 128 MiB limit) made the GC run about 980 cycles for a 60 x 2 MiB storm; both numbers are initial values that Phase 5 benchmarks will tune.
- **Main-content guard:** `onlyMainContent` runs readability, which can silently keep a tiny block (a banner or a menu) on index and list pages. The extractor therefore compares the text of the extracted main content with the text of the cleaned whole body (visible text, runes, whitespace collapsed; text is not visible when the element or an ancestor has the `hidden` attribute, `aria-hidden="true"` (trimmed, case-insensitive), an inline style with `display:none` or `visibility:hidden`, or is a `select`, `option`, `optgroup` or `datalist`, so a hidden mega menu or a long option list never counts toward the page; the same rule drops those subtrees from the article side). `metadata.mainContentRatio` reports the ratio (0 to 1). A body with fewer than 200 runes of visible text has ratio 1 (nothing to compare). Below `0.15` the cleaned whole body is returned instead (`mainContentFallback: true`, `metadata.warning` says so); this applies from 200 runes of visible text on, so a short discussion or index page whose article is one comment or one card returns the whole (still short) page. Between `0.15` and `0.35`, when the cleaned body has at least 3,000 runes of visible text the main content is kept and the warning tells the caller that only a small part of the page was kept and that `onlyMainContent: false` returns the whole page. When readability returns no article the whole cleaned body is returned and the ratio is 1. The ratio is measured before the headline is restored, so a restored headline does not count. Before readability runs, an `<a>` element without an `href` becomes a `<span>` (it links nowhere, and readability would treat a list of them, such as tags, as navigation), and readability is given an author placeholder in the document metadata for the duration of the call, so it does not remove the first `class="author"` element of a list page as the article byline. On a 105-page calibration set the ratio had a median of 0.84, 8 pages were below 0.07 (all of them index or list pages that lost their content) and 23 below 0.5 (a mix of lost content and docs pages with very large sidebars, where trimming is correct).
- **Main landmark preference:** readability scores one candidate container and drops sibling intros, portal panels and manual sections, even inside an explicit main landmark. Before the guard runs, the extractor therefore looks for a unique visible main landmark outside `<header>`, `<nav>` and `<footer>`: one `<main>` or `[role="main"]`, otherwise one element with `id="main"` (two or more of the chosen kind count as none). It clones the landmark without chrome (`<nav>`, `<aside>`, `<footer>`, `<dialog>`, the ARIA roles `navigation`, `complementary`, `contentinfo`, `dialog`, `alertdialog`, `banner` and `search`, hidden subtrees) and without link menus (an element with at least 5 links of which at least 80% carry `hreflang`, a language switcher; or a `ul`, `ol` or `menu` of at least 8 items whose text is at least 90% link text with links averaging at most 40 runes; an element holding a heading is never a menu). A clone with fewer than 200 runes of visible text is never used. When readability found no article, the clone is the article. Otherwise, with *gain* the visible runes the clone adds to readability's article (the article counted with the headline that would be restored) and *dropped prose* the non-link runes of the clone's prose blocks (at least 40 non-link runes, link share under one half, headings excluded) whose opening text the article lacks: the article is kept when the gain is under 50 runes, or when the landmark is an `id="main"` element of which the article keeps at least 85%; the clone replaces the article when the article keeps under 15% of it, when the article keeps under 60% and the dropped prose is at least a tenth of the gain, or when the dropped prose is at least 50 runes and the rest of the gain is at most the larger of the dropped prose and 500 runes. The guard then measures the chosen article like any other.
- Content types `application/*+json` and `application/*+xml` route to the JSON and XML pipelines; malformed media-type parameters do not cause `UNSUPPORTED_FORMAT`.

Unlike multi-pass pipelines that parse HTML and run Markdown conversion twice, `extract` performs **one** parse per document:

| Detected Media Type | Pipeline | Output Behavior |
| --- | --- | --- |
| `text/html`, `application/xhtml+xml` | 1. Parse once (`golang.org/x/net/html`) → extract `<title>`, `<meta>`, canonical URL, OpenGraph/Twitter tags, links, images.<br>2. Apply optional `includeTags` / `excludeTags` CSS selectors (`github.com/andybalholm/cascadia`).<br>3. If `onlyMainContent` (default `true`): run `codeberg.org/readeck/go-readability/v2`, then apply the main landmark preference (section 4.5); if empty, automatically fall back to cleaned full `<body>` (recording `mainContentFallback: true`).<br>4. Convert once to GFM Markdown via `github.com/JohannesKaufmann/html-to-markdown/v2` with absolute link resolution and optional `removeBase64Images` (default `true`). | Clean GFM Markdown, processed HTML, raw HTML, links, images, metadata |
| `application/rss+xml`, `application/atom+xml` | Parse incrementally with `github.com/mmcdole/gofeed` → render structured Markdown (feed title, link, items with dates, links, and cleaned summaries) while preserving raw XML in `rawHtml`. | Structured Markdown + raw XML |
| `application/xml`, `text/xml` | Validate/format cleanly without HTML stripping; wrap in fenced ` ```xml ` block for `markdown`, verbatim in `rawHtml`. | Lossless XML |
| `application/json` | Pretty or verbatim JSON wrapped in fenced ` ```json ` for `markdown`, verbatim in `rawHtml`. | Lossless JSON |
| `text/plain`, `text/markdown` | Pass through verbatim without HTML-to-Markdown escaping (preserving underscores, URLs, and formatting in `llms.txt` and raw docs). | Lossless text/Markdown |
| `application/pdf` | Check for host `pdftotext` binary first (bounded timeout + page range `-f 1 -l maxPages`); fall back to pure-Go `github.com/ledongthuc/pdf`. Emit warning if extracted text is empty (e.g., scanned image-only PDF). | Plain text / Markdown + page count metadata |

### 4.6 Shared Daemon + Native MCP (`internal/daemon`, `internal/mcpserver`, `internal/httpapi`)

- **Why a shared daemon matters for agents:** Modern coding agents frequently run multiple concurrent sessions or subagents. If each `webtile-scrape mcp` stdio process ran its own Chromium instance, 5 agents would spawn 5 browsers and bypass per-host rate limits.
- **How auto-start works:**
  1. `webtile-scrape mcp` checks for a live daemon at `$XDG_RUNTIME_DIR/webtile/scrape/daemon.sock` (mode `0600`, or `127.0.0.1:4242` on Windows / when `--tcp` is set).
  2. If no daemon answers `GET /health/liveness` within 500 ms, `webtile-scrape mcp` takes an exclusive advisory lock on `daemon.lock` (same directory as the socket, or `<user cache>/webtile/scrape/run/daemon.lock` without a socket path), probes again (another client may have started it), and spawns a detached `webtile-scrape serve --auto-started --socket <path> --listen off` child (`--listen <addr>` instead when there is no socket path) (new session on Unix, `DETACHED_PROCESS` on Windows, no stdin, working directory `<user cache>/webtile/scrape` (the home folder when the cache folder is unknown) so the daemon never holds the caller's folder open, output appended to `<user cache>/webtile/scrape/daemon.log`, truncated first when above 1 MiB). It polls liveness every 25 ms for up to 2 s and releases the lock. A client that finds the lock held waits for the other starter instead of spawning a second daemon. On timeout the error names the log file and suggests `webtile-scrape mcp --standalone`. Only loopback addresses and socket paths are auto-started; a daemon whose version differs from the client's only produces a warning and is never restarted. When a socket path is used the spawned daemon serves the Unix socket only (`--listen off`), so no TCP port is opened for it. `webtile-scrape mcp` passes the runtime flags that were set explicitly (`--allow-private`, `--browser-bin`, `--max-http`, ...) on the `serve` command line when it starts the daemon, and logs a warning that they cannot take effect when a daemon was already running. The spawned child is reaped (no zombie), and a stdio session whose daemon went away (idle exit, crash, upgrade) runs the auto-start again once and retries the call when the daemon was unreachable before any request bytes were sent.
  3. All `webtile-scrape mcp` calls forward over the local Unix socket (sub-millisecond latency) to the shared daemon. With `--tcp --auth-token`, the spawned daemon receives the token through its environment (`WEBTILE_SCRAPE_AUTH_TOKEN`, `daemon.EnsureOptions.Env`), never on its command line; a Unix-socket daemon gets none because the socket needs no token. The same user can read the daemon's environment through `/proc/<pid>/environ`. When a TCP daemon was already running (not started by this command), `webtile-scrape mcp` logs a warning that its listener may not require the token.
  4. An auto-started daemon can optionally exit after an extended idle period (15 minutes without any open connection or in-flight request; a running request counts as activity), while an explicitly started `webtile-scrape serve` (or systemd unit) stays alive until `SIGINT`/`SIGTERM`.
  5. `--standalone` flag lets `webtile-scrape mcp --standalone` run fully in-process for single-shot CI/testing without spawning a background daemon.
- **Opt-in daily release check and update notice (`internal/updatecheck`):**
  - Runs in `webtile-scrape mcp` (both daemon-backed and `--standalone`), never in `webtile-scrape serve` (`POST /mcp`).
  - At startup, `newReleaseNotifier` resolves the effective setting from `WEBTILE_SCRAPE_UPDATE_CHECK` (`on`/`off`) over `<user config dir>/webtile/scrape/update-check.json` (`{"enabled":true|false}`, mode `0600`, atomic write; missing file and unset variable mean off; an unreadable setting file logs a `warn` on `stderr` and keeps the check off). If enabled on a `vMAJOR.MINOR.PATCH` release build, `updatecheck.NewNotifier` reads `<user cache dir>/webtile/scrape/release-check.json` (mode `0600`, atomic write; `checked_at`, `latest`, `url`); if the cache already names a newer release, it populates both `Notifier.Instructions()` (passed as `mcpserver.Options.Instructions` for the MCP `initialize` result) and `Notifier.Notice()`.
  - `serveMCP` starts `notifier.Run(checkCtx)` in a background goroutine (cancelled and waited on when the stdio session exits, so it never delays `initialize`, tool calls, or clean shutdown). When the cache is missing, unreadable, at least 24 hours old, or timestamped in the future, `Run` makes at most one `update.Client.Latest` call (`GET https://api.github.com/repos/webtile-oss/scrape/releases/latest` via `netutil.PinnedDialer`) under a 3 s timeout, writes the cache atomically on success, and updates `Notifier.Notice()` if the latest stable release is newer (leaving `Instructions()` unchanged). Failures are logged at `debug` level on `stderr` and retried at the next start.
  - Inside `internal/mcpserver`, `toolHandler` queries `sessionNotice.take()` (guarded by an `atomic.Bool` `CompareAndSwap`) on every non-error (`!result.IsError`) tool call; when notice text is available, it appends one extra `mcp.TextContent` item once per session without altering tool schemas or `structuredContent`. `webtile-scrape update` also refreshes `release-check.json` via `updatecheck.Record` whenever a standalone run reaches the release API.

### 4.8 Pipeline Orchestration Rules (`internal/pipeline`)

One `Scrape` call does, in order:

1. Normalize the URL; build the coalescing key (`scheduler.KeyParts`) and run the rest inside `scheduler.Group.Do` so identical in-flight requests share one execution (each caller gets its own copy of the result with its own `elapsedMs`; the shared `Result` is read-only).
2. Decide the first tier with `escalate.Classify` on the request options alone: `render: "browser"`, `waitFor > 0`, `screenshot` or `mobile` go straight to Tier 2 (`browser_option_required`); otherwise Tier 1.
3. `Tier 1`: `scheduler.Acquire(ClassHTTP, hostKey, queueTimeout)`, fetch, then classify the response. If it says `UseBrowser` and a renderer is available, `Slot.SwitchClass(ClassBrowser, queueTimeout)` keeps the host slot and renders; `metadata.escalated = true` with the reason tag. If it says `UseBrowser` but no browser is available and `render` is `auto`, the Tier 1 content is returned with `metadata.warning = "browser escalation recommended (<reason>) but no Chromium binary found"`. A forced `render: "browser"` with no browser is `BROWSER_UNAVAILABLE`.
4. `Tier 2`: render with the browser pool (one tab, one isolated context), then run `escalate.DetectChallenge` on the rendered HTML; a persisting challenge is the error `CHALLENGE_BLOCKED` (no content is returned and `blocked` is counted). With `render: "http"` a challenge page is returned as fetched with `metadata.blocked = true`, `blockReason` set to the vendor, and a warning.
5. The network slot (the HTTP and per-host slot of a Tier 1 fetch, or the browser slot of a render) is kept until the extraction weight of the body has been acquired with `scheduler.AcquireExtract`; the slot is then released, the body is extracted, and the weight is released. A storm of large pages therefore backs up in front of the fetch instead of parking downloaded bodies in memory. The wait for the weight is bounded by the remaining request deadline (not by the queue timeout, because the body is already downloaded) and ends in `QUEUE_TIMEOUT` when it expires. A Tier 1 body that is handed to the browser is not extracted and takes no weight; the rendered document does.
6. `queueTimeout` for every wait is `min(25 s, max(40% of the request timeout, timeout - 10 s))`. Counters: scrapes per call, escalations, blocked, errors.

Option conflicts and honesty rules (decided after the wave-2 review):
- `render: "http"` combined with `waitFor > 0`, `mobile` or a `screenshot` format is `INVALID_REQUEST` (the options contradict each other; a screenshot is never silently dropped).
- `skipTlsVerification` cannot be honoured by the browser: a request that must use the browser (forced render, `waitFor`, `mobile`, `screenshot`) is `INVALID_REQUEST`; an automatic escalation falls back to the Tier 1 content with a warning that browser rendering was skipped for that reason.
- Whenever the content that is returned is a challenge page (forced `http`, no browser available, or the `skipTlsVerification` fallback) the result carries `metadata.blocked = true`, `blockReason` (vendor) and a warning; it is never presented as a clean scrape.
- The escalation counter counts every browser render that was attempted, once per execution (coalesced callers do not multiply it), including one that ends in `CHALLENGE_BLOCKED` and one whose callers all left.
- Per-caller results share the `Links`/`Images` slices of the coalesced `Result`; consumers must treat results as read-only.

`ScrapeBatch` runs every request concurrently (the scheduler bounds the real work), delivers each outcome to the caller through a serialized callback as it completes, and never lets one failure stop the others.

### 4.9 Browser Pool Contract (`internal/browser`)

`Pool.Render(ctx, RenderRequest)` implements section 4.4: lazy launch, idle reap (default 90 s, deleting only the temp profile directory the pool itself created), crash supervision with a generation counter, one incognito browser context and one tab per call closed before return, the low-resource flags, the authenticated SSRF-pinned proxy, request blocking (`image`, `media`, `font` and the favicon refused, `stylesheet` answered with an empty `200 text/css`, unless a screenshot is requested; ad hosts always refused), the settle algorithm and open shadow-DOM flattening. `mobile` is viewport emulation only (390x844, device scale factor 3, touch, mobile flag); the user agent is not rewritten. The user agent always uses the real engine major version and the platform token of the host OS (`X11; Linux x86_64`, `Macintosh; Intel Mac OS X 10_15_7` or `Windows NT 10.0; Win64; x64`), never `HeadlessChrome`. Chromium is launched with `--proxy-bypass-list=<-loopback>` so loopback targets also go through the pinned proxy. The proxy credentials are answered only to proxy authentication challenges, never to an origin server. A crash is detected through browser process exit; running as root without `--browser-no-sandbox` fails to launch instead of silently disabling the sandbox; the launch itself has a 30 s limit and a failed or hung launch is `BROWSER_UNAVAILABLE`; removal of the temp profile directory is retried for up to 5 s. Navigation failures map to `FETCH_FAILED`, deadlines to `UPSTREAM_TIMEOUT`, launch failures to `BROWSER_UNAVAILABLE`, and a top-level navigation blocked by the proxy to `SSRF_BLOCKED` (the proxy reports blocks to the pool, which attributes them by host for the request).

Rules decided after the wave 2c audit:
- **Caller headers are same-site only.** `RenderRequest.Headers` (other than `Cookie`) are added in the request interception (never with `Network.setExtraHTTPHeaders`, which applies to every request of the tab) and only to requests whose registrable domain (eTLD+1, IDN hosts compared in their ASCII form) equals that of the requested URL. Hosts without a registrable domain (IP literals, `localhost`) must match host and port exactly, and credentials are never sent over `http` after an `https` origin. Once the main frame of the render has left the site, no later request of the render receives them, not even a same-site request or a return to the site: a main-frame document request or a main-frame commit for a URL that is not same-site with the requested URL taints the render for good, whether the hop is a redirect, a script (`location.href`) or a meta refresh. Sub-frame and sub-resource requests never taint (a page embeds third-party frames and images all the time), the initial `about:blank` commit does not count, and a redirect chain of a sub-resource (tracked through the interception `networkId`) still loses the headers once it has left the site. A third-party subresource receives none. `Cookie` is not sent as a header: it is parsed into host-only cookies for the requested host (`Network.setCookies`, `Secure` for https) so that the browser merges it with the cookies the site sets itself. A cookie follows the browser's own jar rules: it is sent to its host whenever the browser requests that host, including a return to the site after an off-site hop (the first request already carried it, so this exposes nothing new), and cookies are not port-scoped. For that reason a caller `Cookie` is refused in the browser tier (`INVALID_REQUEST`) for hosts without a registrable domain (IP literals, `localhost`, single-label names); an automatic escalation falls back to the Tier 1 content with a warning, like the `skipTlsVerification` case, and a forced browser request is `INVALID_REQUEST`. The same rule covers every header the browser refuses (below): a request that forces the browser (`render: browser`, or `waitFor`) is `INVALID_REQUEST` before any fetch, and an automatic escalation keeps the Tier 1 content with the warning `browser escalation recommended (<reason>) but the request headers cannot be used in the browser: <message>`, so the outcome of an `auto` request never depends on the page content. The pipeline asks the renderer through the optional `HeaderChecker` interface (`browser.CheckHeaders`, no I/O). Header names and values are validated before rendering (`INVALID_REQUEST`, never echoing the value): `Host`, `Content-Length`, `Transfer-Encoding`, `Connection`, `Upgrade`, `Proxy-Connection`, `Keep-Alive`, `TE`, `Trailer` and every `Proxy-*` header are refused, as are bytes above 0x7F, invalid names and case-insensitive duplicates, and a cookie pair of the `Cookie` header whose name plus value exceeds 4096 bytes (Chromium's limit; refused before the browser is launched). The same scheme and port rule applies to Tier 1 redirects.
- **SSRF attribution covers every main-frame document hop.** The host of every main-frame document request of the tab (the navigation, its redirect hops and client-side navigations of the main frame) is checked against the proxy's block log; a blocked hop is `SSRF_BLOCKED` naming the host. A blocked sub-frame or sub-resource stays silently refused and the page still renders. A proxy-side connection failure (DNS failure, refused connection) on a main-frame document hop is recorded the same way and is `FETCH_FAILED`, never page content. Because the record is per host, a connection failure fails the render only when the main frame shows the browser's error page, committed no document, or committed the proxy's `502` error reply; a same-host sub-resource that fails to connect (another port, or `https` next to an `http` page) after the document committed no longer aborts the page. `SSRF_BLOCKED` and `EGRESS_UNAVAILABLE` records always fail the render. The status code and content type of the result are those of the last committed main-frame document, not of the first navigation. Known limits (accepted): attribution is per host and the block log is shared per browser for 2 minutes, so a changed DNS answer of a host can fail a concurrent render that loads the same host, and a connection failure of that host can fail a concurrent render whose main frame did not commit a normal document; a same-host response that takes more than 60 s fails the render; the settle step does not wait for a main-frame navigation that a script starts late. A navigation that never commits (for example a `204`) supplies no status.
- **Capture caps.** The serialized DOM stays in the page and is read out in chunks of 256 Ki UTF-16 units (at most 768 KiB of UTF-8), cut at the maximum body size counted in UTF-8 bytes, doctype included (default 15 MiB), so webtile-scrape never retains more than that plus one chunk; a cut capture sets `metadata.truncated` and a warning. The transient allocation is about 16 times the cap for CJK text (chromedp copies every CDP message several times), and it depends on the cap, not on the size of the page; a transport that streams the string (for example `IO.read` on a stream handle) could reduce it and is a possible future change. A full-page screenshot is clipped to at most 16384 CSS px high and 12,000,000 device pixels (warning when clipped); an encoded PNG above 24 MiB is dropped with a warning.
- **Blocking is leak-proof.** Every render gets its own proxy credential, which is revoked at the very start of closing the tab, so a request that is paused or released while the tab closes is refused by the proxy (`407`) and never reaches the origin; loading is also stopped first. Revoking a credential also closes every connection that it authenticated: the proxy records the client side of each `CONNECT` tunnel and of each forwarded keep-alive connection under the credential that opened it, so an HTTPS or HTTP/2 request that Chromium releases while the tab closes cannot ride a tunnel that is already open (measured before this rule: 100 renders at concurrency 4 leaked 150 blocked requests to an HTTPS origin; after it, 0). The loading stop and the closing flag stay as defence in depth that the tests cannot tell apart from the revocation. Closing skips the CDP cleanup when the tab context is already done (timeout, cancellation), so a timed-out render returns promptly instead of after an extra 5 s wait. `/favicon.ico` counts as media when media is blocked. Known limits (accepted): `<object>` and `<embed>` loads are not classified as media and are not blocked; requests of a cross-site iframe (Chromium runs it as its own target, and the interception is enabled on the page target only) are not intercepted, so media blocking does not apply inside such a frame. Those requests still go through the SSRF proxy, and the caller headers never reach them. `Pool.Render` refuses every scheme except http and https (`INVALID_URL`).
- **User agent.** `Accept-Language` is sent as `en-US,en;q=0.9` (Chromium adds the q value itself) and the user agent override carries client-hint metadata (brands, platform, architecture) derived from the real engine version.
- Chromium runs in its own process group; on a crash or stop the whole group is killed before the profile directory is removed (retried for up to 5 s). The pool never sweeps profile directories that it did not create in this process (another webtile-scrape process may share the same temp directory). Chromium also creates `<temp dir>/org.chromium.Chromium.XXXXXX/` for its `SingletonSocket` and leaves it behind after a crash; the profile's `SingletonSocket` symlink names it. After the process group is dead, and before the profile is removed, the pool removes exactly that one directory's `SingletonSocket` and `SingletonCookie` entries (never a directory, never followed) and then the directory if it is empty, and only when the link target is named `SingletonSocket` inside a real directory named `org.chromium.Chromium.<alphanumerics>` directly under the browser's temp dir. It never removes any other directory of that name (a browser of another user or process may own it).
- **Long `TMPDIR`.** The socket path `<TMPDIR>/org.chromium.Chromium.XXXXXX/SingletonSocket` is `len(TMPDIR) + 45` bytes and a Unix socket path may be at most 107 bytes, so Chromium refuses to start with a `TMPDIR` of more than 62 bytes (`Socket path too long`; measured: 58 bytes works, 64 fails). A daemon that is auto-started from an agent session inherits that session's temp directory, which is often longer. The pool therefore chooses the temp directory of each browser launch: a `TMPDIR` of at most 57 bytes is used as it is. A longer one is replaced by a fresh private directory `<XDG_RUNTIME_DIR>/webtile/scrape/b/b<digits>` (mode `0700`, one per launch, passed to the browser as `TMPDIR`, `TMP` and `TEMP`, removed non-recursively after the browser has stopped) when the runtime directory is absolute and the base `<runtime>/webtile/scrape/b` is at most 45 bytes; the base must be a real directory owned by the current user with mode `0700`, otherwise the launch fails with `BROWSER_UNAVAILABLE` (`the runtime directory is not private: it must be a real directory owned by the current user with mode 0700`). Without such a runtime directory a `TMPDIR` of at most 62 bytes is used as it is, and a longer one fails with `BROWSER_UNAVAILABLE` and the message `TMPDIR is <n> bytes, longer than the 62 bytes that Chromium allows for its temporary directory, and no short runtime directory is available; set TMPDIR to a shorter path` (the message holds the length, never the path). The behaviour is Unix-only; Windows and macOS named-pipe and path rules do not use this code.
- An origin `401` Basic challenge is answered with `CancelAuth`, so the 401 page is returned like Tier 1 returns it.

### 4.7 Memory Budgets & Zero-Cache Policy

- **No persistent scrape cache:** No SQLite/Badger/Redis cache of fetched HTML or Markdown. Every call hits the live web (except simultaneous identical requests coalesced in-flight via the cancel-safe in-flight group (`scheduler.Group`)).
- **Go runtime memory tuning:** At startup, `webtile-scrape` configures `debug.SetMemoryLimit()` (default `512 MiB` for the Go process itself, sized above the worst case that the resident-body and extraction budgets admit; precedence: the `--go-mem-limit` flag or `WEBTILE_SCRAPE_GO_MEM_LIMIT` when set, otherwise a non-empty `GOMEMLIMIT`, otherwise the default; the limit is soft and does not raise idle RAM) and `GOGC=50`, keeping the Go heap compact on 8 GB laptops. After 5 s without any in-flight scrape the process returns free memory to the OS once (`debug.FreeOSMemory`), so idle RSS falls back after a storm.
- **DNS cache policy:** Optional bounded in-memory DNS cache solely to prevent duplicate resolver calls during a storm (default: max `512` entries, flat `30 s` TTL because `net.Resolver` does not expose record TTLs, concurrent lookups for the same host coalesced into one; allowed size 0 to 65536, where `0` disables caching (`--dns-cache=0`); one cache is shared by Tier 1 and the browser proxy). Never persisted to disk.
- **Zero Chromium disk cache:** `--disk-cache-size=1`, `--media-cache-size=1`, incognito per-request contexts, and full deletion of the temporary profile directory on idle shutdown.

### 4.10 Brand Identity & Modular Capability Seams

`webtile-oss/scrape` ships as a standalone binary (`webtile-scrape`) under the Webtile brand (`webtile.sh`), keeping brand metadata and transport plumbing cleanly separated from scrape-specific handlers:

- **Centralized brand & binary identity (`internal/brand`):** Defines `BrandName = "Webtile"`, `BrandSlug = "webtile"`, `BrandSiteURL = "https://webtile.sh"`, `SiteURL = "https://webtile.sh/scrape/"`, `BinaryName = "webtile-scrape"`, `Repo = "webtile-oss/scrape"`, `EnvPrefix() = "WEBTILE_SCRAPE_"`, `ScrubEnvPrefix() = "WEBTILE_"`, `DirPath(base, ...)` (`<base>/webtile/scrape/...`), `MCPServerName() = "webtile-scrape"`, and `MCPServerTitle() = "Webtile Scrape"`. Harness registration (`webtile-scrape setup`), MCP `serverInfo`, tool titles, sockets, cache/config paths, self-updates, and Chromium env scrubbing all read from `internal/brand`.
- **Pluggable MCP features (`internal/mcpserver`):** Tools are grouped into `Feature` implementations (`Name() string`, `Tools() []ToolSpec`), where each `ToolSpec` pairs an `*mcp.Tool` with a `ToolFunc`. `NewServerWithOptions` always registers `ScrapeFeature(backend)` (`scrape`, `scrape_batch`, `map`) and appends any `Options.ExtraFeatures` in deterministic order while ignoring invalid or duplicate tool names (protecting built-in tools from collision). Every tool from every feature automatically inherits unescaped minified JSON encoding, `rcerr` error mapping, internal error masking, panic recovery, and one-shot `sessionNotice` delivery.
- **Extensible HTTP routes (`internal/httpapi`):** `NewHandler` mounts `coreRoutes()` (`/health/liveness`, `/health/readiness`, `/metrics`, alongside `/mcp`), then `scrapeRoutes()` (`/v1/scrape`, `/v1/batch`, `/v1/map`), then any `Config.ExtraRoutes` (`Route{Path, Method, Handler}`). Extra routes automatically inherit panic recovery, Host header validation, Bearer token authentication, and `405 Method Not Allowed` handling, while invalid entries and collisions with built-in routes (including `/mcp`) or earlier extra routes are ignored.
- **Unified CLI command registry (`cmd/webtile-scrape/cli`):** Subcommands are defined once in the `commands` slice (`name`, `group`, `summary`, `run`), which drives both `Usage:` rendering and command dispatch with no duplicate `switch` table.
