# Security Model and Egress Design

`webtile-scrape` executes outbound network requests and optional headless browser rendering for URLs supplied by AI agents. Because an agent reading an untrusted page can be prompt-injected into requesting internal services, cloud metadata endpoints, or local files, security controls must hold by default without extra user configuration.

---

## 1. Threat Model

| Threat | Mitigation in `webtile-scrape` |
| --- | --- |
| **Prompt-injected SSRF** (agent tricked into scraping `127.0.0.1`, LAN router, `169.254.169.254`, or internal Docker/Tailscale services) | Atomic single-resolve SSRF-pinned dialer blocks all non-public IP ranges on initial URLs, redirects, and browser subresources by default. |
| **DNS rebinding SSRF** (hostname resolves to a public IP during pre-check, then `127.0.0.1` on connect) | Zero TOCTOU gap: `internal/netutil` resolves DNS once inside `DialContext`, rejects the entire response if **any** returned IP is non-public, and dials the validated IP literal directly. |
| **Browser subresource / WebRTC / DNS leaks** | Chromium runs with `--proxy-server=http://127.0.0.1:<port>`, `--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1`, and `--force-webrtc-ip-handling-policy=disable_non_proxied_udp`; all requests pass through `webtile-scrape`'s authenticated in-process SSRF proxy. |
| **Localhost DNS rebinding from user's regular browser** (malicious tab in Chrome trying to call `http://127.0.0.1:4242/v1/scrape`) | `httpapi` validates the HTTP `Host` header (allowing only `127.0.0.1`, `[::1]`, `localhost`, or explicit configured host), rejects non-JSON `Content-Type` on POST routes, and emits no wildcard CORS headers by default. |
| **Accidental network exposure of unauthenticated daemon** | Default bind is `127.0.0.1:4242` + Unix socket `0600`. Binding any non-loopback address without `WEBTILE_SCRAPE_AUTH_TOKEN` refuses to start (exit code `2`). |
| **Hostile web page memory exhaustion / zip bomb** | Strict `io.LimitReader` cap on decompressed streams (15 MiB default HTML/XML/JSON, 32 MiB PDF), 8 MiB zstd decoder window cap, at most 3 stacked `Content-Encoding` codings, redirect limit (10), per-request deadlines, and Tier 2 memory-pressure admission gate; the browser capture is read from the page in chunks and cut at the same body cap, full-page screenshots are clipped to 12 MP, and downloaded bodies hold their network slot until the extraction budget admits them. |
| **Hostile page markup** (malformed or adversarial HTML, feeds, sitemaps, robots.txt, JSON, PDF, compressed streams or charsets crafted to crash or stall a parser) | Every scraped page is untrusted input. Each parser that reads page bytes has a fuzz target that checks it never panics and keeps its caps: `FuzzClassify` and `FuzzDetectRateLimit` (escalation), `FuzzExtract` (every non-PDF media type, varied hosts and include/exclude selectors), `FuzzRedditThread`, `FuzzYouTubeWatch`, `FuzzExtractPDFGo` (the pure-Go PDF fallback, bounded by its timeout, output cap, and concurrency semaphore), `FuzzReadBody` (decoders and the decoded-size cap), `FuzzDecodeCharset` (output is valid UTF-8 within the limit), `FuzzParseSitemap` (location and nesting caps), `FuzzRobotsSitemaps` (line and directive caps), and `FuzzMapCollector` (link collection and filtering). Extraction recovers a panic as `EXTRACT_FAILED`. See section 1a for the per-parser audit and input-cap inventory. |
| **Credential leakage across cross-origin redirects** | `Authorization`, `Cookie`, and `Proxy-Authorization` headers are stripped automatically when a redirect changes the registrable domain (eTLD+1). In the browser tier, caller headers go only to same-site requests and stop for the rest of the render once the main frame has left the site, including a client-side bounce back (ARCHITECTURE 4.9). |
| **Compromised Chromium renderer process** | Chromium's native OS sandbox stays **enabled** by default (no `--no-sandbox` on host laptops), incognito contexts isolate per-request storage, and temp profiles are deleted on idle shutdown. |
| **VPN egress leak when WireGuard mode is active** | Fail-closed egress: in `wireguard` mode, the direct host dialer is never wired; if the tunnel is down, scrapes fail with `EGRESS_UNAVAILABLE`. |

### 1a. Page-Facing Parser Audit & Input Caps

Every code path that parses untrusted response bytes enforces explicit byte, depth, item, or concurrency caps and is backed by a deterministic Go fuzz target:

| Parser / Path | Package | Input, Output & Structural Caps | Fuzz Target | Audit Findings & Fixes |
| --- | --- | --- | --- | --- |
| Content decompression (`readBody` / `decodeContent`) | `internal/fetcher` | Decompressed stream capped via `io.LimitReader(limit+1)` (15 MiB default, 32 MiB PDF); zstd window cap 8 MiB; at most 3 non-identity `Content-Encoding` layers (`maxContentCodings`); resident-body budget charged as bytes grow. | `FuzzReadBody` | Verified stacked-decoder limit and zstd window cap hold under fuzzing. |
| Charset sniff & UTF-8 decode (`decodeCharset`) | `internal/fetcher` | Sniff window 1,024 bytes; decoded UTF-8 capped at `limit` (`BODY_TOO_LARGE`); leading UTF-8 BOM stripped. | `FuzzDecodeCharset` | Fixed `windows-1252` sniff fallback returning raw UTF-8 without enforcing `limit` or BOM strip; now falls through to the `utf-8` branch uniformly. |
| HTML escalation & wait/throttle scanner (`scanHTML`, `Classify`, `DetectChallenge`, `DetectRateLimit`) | `internal/escalate` | Tokenizer buffer capped at 256 KiB per token (`maxTokenBytes`, sets `truncated`); challenge scan capped at 256 KiB (`challengeScanLimit`); plain-text throttle body capped at 64 KiB; accumulated decoded content buffer capped at 512 bytes (`contentTextMaxBytes`); `Retry-After` capped at 24 h. | `FuzzClassify`, `FuzzDetectRateLimit` | Fixed entity/split-tag misses by accumulating decoded whitespace-collapsed content text; word-boundary `"loading"` match; gated wait interstitial on 2xx/3xx and inline scripts; case-insensitive Akamai reference ID; `parseRetryAfter` `ErrRange` overflow now caps at 24 h instead of `0`; `StripChallengeQuery` no longer bails on unrelated `;`/bad `%` params. |
| HTML extraction, readability, main-content guard & Markdown (`extractHTML`) | `internal/extract` | Input truncated to 2 MiB before `x/net/html.Parse` (parser rejects nesting > 512); memory-weighted extraction admission gate (256 MiB budget); `MaxChars` rune cap on output. | `FuzzExtract` | Exposed resolved `IsHTML` and `VisibleTextRunes` on `extract.Metadata`; aligned `mediaTypeOf` leading-token cutting (`;, \t`) with `escalate.LeadingMediaType`; expanded `FuzzExtract` across YouTube/Reddit hosts and include/exclude selectors. |
| Reddit thread & listing extractors (`redditThread`, `redditListing`) | `internal/extract` | Operates on the 2 MiB-capped parsed HTML DOM; bounded nesting attaches orphan comment depths to the deepest existing level; only `http(s)` links resolved. | `FuzzRedditThread`, `FuzzExtract` | Added `a[slot="title"], h1[slot="title"]` fallback in `redditListing`; removed blank-line whitespace padding with `<br>` inside a single `<p>`; merged synthesized links into `res.Links`. |
| YouTube watch player response (`youTubeWatch`) | `internal/extract` | Scans at most 8 occurrences of `ytInitialPlayerResponse` (`ytMaxPlayerMatches`); each JSON decode wrapped in `io.LimitReader(..., 4 MiB)` (`ytMaxPlayerJSONBytes`); `encoding/json` bounds nesting; text never parsed as HTML. | `FuzzYouTubeWatch`, `FuzzExtract` | Replaced single exact-spacing scan with multi-match flexible syntax scanner + 4 MiB decode cap; respected `excludeTags`; added `/live/` and `/embed/`; handled non-OK `playabilityStatus` with warning instead of footer links; merged video/channel links into `res.Links`. |
| RSS / Atom feed parser (`extractFeed`) | `internal/extract` | Rejects bodies > 4 MiB (`feedParseMaxBytes`) with `BODY_TOO_LARGE`; renders at most 500 items (`maxFeedItems`, with warning); checks `ctx.Err()` per item; caps skipped-summary warnings to 3 + summary count; links restricted to `http(s)`. | `FuzzExtract` | `FuzzExtract` found non-`http(s)` feed links (`javascript:`) written to Markdown/Links — fixed with `resolveHTTP`; added 4 MiB body cap, 500-item cap, `ctx` cancellation, `feed.Description` HTML conversion, and warning cap. |
| PDF extraction (`extractPDF` / `extractPDFGo`) | `internal/extract` | `pdftotext`: 20 s timeout, 2 s `WaitDelay`, 4 MiB stdout cap, 512 B stderr cap, best-effort 2 GiB `ulimit -v` (Linux). Pure-Go fallback: 8 MiB input cap (`pdfGoMaxBodyBytes`), 4 MiB accumulated text cap (`pdfMaxTextBytes`), 20 s timeout, capacity-2 concurrency semaphore (`pdfGoSem`) honoring `ctx.Done()`. | `FuzzExtractPDFGo` | Added 4 MiB output cap (`errPDFGoOutputTooLarge`) inside `parsePDFGo` and a capacity-2 concurrency semaphore so hostile PDFs cannot stack unbounded parser goroutines. |
| JSON & XML extractors (`extractJSON`, `extractFenced`) | `internal/extract` | Bounded by fetcher body cap (15 MiB default) and `MaxChars` output truncation; `encoding/json` bounds nesting. | `FuzzExtract` | Verified invalid JSON falls back to verbatim fenced output with warning without panicking. |
| `robots.txt` Sitemap directive parser (`parseRobotsSitemaps`) | `internal/mapcrawl` | Input capped at 500 KiB (`maxRobotsBytes`); single line capped at 64 KiB (`maxRobotsLineBytes`, overlong lines skipped); at most 10 directives (`maxRobotsSitemaps`); `http(s)` URLs only. | `FuzzRobotsSitemaps` | Replaced `bufio.NewScanner` (which silently aborted after a >64 KiB line) with a `bufio.Reader` draining overlong lines cleanly; fixed `BodyBudget` leak by releasing every `fetcher.Response` (including non-200). |
| Sitemap XML & HTML link collector (`parseSitemap`, `collectPage`, `collector`) | `internal/mapcrawl` | Structural `markupGuard`: 64 KiB max per XML tag/comment/CDATA/PI/text run, `<!DOCTYPE`/entity declarations rejected; max nesting 16; max decompressed sitemap 32 MiB; max 20 sitemap fetches; max 5,000 candidate URLs; HTML page capped at 2 MiB; `http(s)` only. | `FuzzParseSitemap`, `FuzzMapCollector` | Fixed `BodyBudget` leak across `Map`, `fetchSitemap`, and `fetchOK`; added `FuzzMapCollector`. |
| Browser DOM capture (`captureHTMLFunction`, `readCapturedPage`) | `internal/browser` | Chunked remote-object reads (256 KiB UTF-16 slices) capped at `MaxBodyBytes` (default 15 MiB) on a UTF-8 rune boundary; remote handle always released; full-page screenshots clipped to 12 MP. | Unit & `WEBTILE_SCRAPE_TEST_BROWSER=1` tests | Made `{url, title, hasBody, loading, s}` capture atomic with null `documentElement` guard, XML/SVG `XMLSerializer` support, single retry on navigation context destruction, preserved warnings, and `settle` mid-navigation error/pendingMainDoc handling. |

---

## 2. SSRF Defense-in-Depth (`internal/netutil`)

### Scheme Allowlist
Only `http://` and `https://` are accepted, and URLs that carry userinfo (`user:pass@host`) are rejected with `INVALID_URL` so credentials are never embedded in a target. The same rule applies to every redirect `Location`. `file://`, `ftp://`, `gopher://`, `data://`, `javascript://`, and custom schemes are rejected immediately with `INVALID_URL`.

### Blocked IP Ranges (Default: `--allow-private=false`)
Every resolved IP is converted using `net/netip.Addr.Unmap()` first—unwrapping IPv4-mapped IPv6 addresses (`::ffff:127.0.0.1`, `::ffff:169.254.169.254`, `::ffff:10.0.0.1`) before checking. A target is rejected with `SSRF_BLOCKED` if **any** returned IP falls into:

| Family | Blocked Prefixes / Classes |
| --- | --- |
| IPv4 | `0.0.0.0/8` (this network), `10.0.0.0/8` (RFC 1918), `100.64.0.0/10` (CGNAT / Tailscale), `127.0.0.0/8` (loopback), `169.254.0.0/16` (link-local / cloud metadata), `172.16.0.0/12` (RFC 1918), `192.0.0.0/24` (IETF protocol), `192.0.2.0/24` / `198.51.100.0/24` / `203.0.113.0/24` (TEST-NET), `192.168.0.0/16` (RFC 1918), `198.18.0.0/15` (benchmarking), `224.0.0.0/4` (multicast), `240.0.0.0/4` (reserved/broadcast) |
| IPv6 | `::/128` (unspecified), `::1/128` (loopback), `::ffff:0:0/96` (unmapped and checked against IPv4 rules), `64:ff9b::/96` & `64:ff9b:1::/48` (NAT64), `100::/64` (discard), `2001:db8::/32` (documentation), `fc00::/7` (unique local), `fe80::/10` (link-local), `ff00::/8` (multicast) |

Additionally, hostnames matching `localhost`, `*.localhost`, or empty hostnames are rejected prior to DNS lookup.

### Atomic Single-Resolve Pinning
1. `PinnedDialer.DialContext(ctx, network, addr)` splits `host, port`.
2. If `host` is an IP literal, validate it directly.
3. Otherwise resolve `host` via the configured DNS resolver (through the WireGuard tunnel if WireGuard egress is active, or bounded in-storm cache / system resolver in direct mode).
4. Validate **every** returned IP address; if **any** address is non-public, reject the entire connection with `SSRF_BLOCKED`.
5. Dial the first valid IP (with ordered fallback across the remaining validated IPs, using a generous 2000 ms per-attempt timeout so slow/VPN links do not falsely time out; parallel Happy Eyeballs racing is not implemented in v1).
6. TLS SNI (`ServerName`) remains the original requested hostname, never the IP literal.

### In-Process Browser Proxy Security
- Bound exclusively on `127.0.0.1:0` (OS-assigned ephemeral port).
- Protected with a randomly generated 256-bit credential per render (at most 64 registered at once; overflow fails closed), revoked when the tab closes, so other local users/processes cannot relay traffic through it and a closed tab cannot reach an origin.
- Enforces the exact same `PinnedDialer` on every plain HTTP request and HTTPS `CONNECT` tunnel made by Chromium (including redirects, scripts, XHRs, and WebSockets). No request ever dials any other way.
- Authentication: username `webtile-scrape`, password from 32 `crypto/rand` bytes (hex) per render, `Proxy-Authorization: Basic` compared in constant time against every registered credential; anything else gets `407` with no upstream activity.
- Reply mapping: blocked ad/analytics host `403`; `SSRF_BLOCKED` `403` with that body; `EGRESS_UNAVAILABLE` `502` with that body; other dial failures `502`; more than `MaxConns` (default 256) simultaneous authenticated requests `503`; non-absolute-URI direct requests `400`.
- Idle handling: tunnels and forwarded requests are closed after 60 s without traffic; the request header read deadline is 10 s and the total number of accepted connections (including unauthenticated ones) is capped at `MaxConns + 64`, so half-open clients cannot exhaust goroutines. `Close` waits for every connection goroutine to finish.
- Credentials and URLs with query strings are never logged.
- **What the browser reports as SSRF:** a refused top-level navigation (the main-frame request, its redirect hops and client-side navigations of the main frame) is reported as `SSRF_BLOCKED` naming the host; a final location of `chrome-error://` or a failed main-frame navigation is never a success. A refused sub-frame or sub-resource request stays silently refused, so a public page that embeds a private address still renders without it. Proxy credentials are answered only to proxy authentication challenges; an origin's `401` challenge is cancelled and its page is returned like Tier 1 returns it. Caller headers (`Authorization` and custom headers) are added only to requests on the requested URL's registrable domain (host and port exactly for IP literals and `localhost`), never over `http` after an `https` origin, and never after a redirect chain has left the site; a caller `Cookie` becomes a host-only cookie for the requested host and then follows the browser's jar rules (it is also sent when a redirect chain returns to that host, and cookies are not port-scoped, so the browser tier refuses a caller `Cookie` for hosts without a registrable domain). Each render has its own proxy credential that is revoked when the tab closes, so no request of a closed tab reaches an origin.

---

## 3. Daemon Exposure, IPC, and Authentication

### Local Mode (Default)
- **Unix socket (Linux/macOS):** `$XDG_RUNTIME_DIR/webtile/scrape/daemon.sock` created inside a `0700` directory with socket permissions `0600` (accessible only by the owning user).
- **Loopback TCP:** `127.0.0.1:4242` with `Host`-header verification (blocks browser DNS-rebinding attacks). A TCP port is reachable by every local user, unlike the `0600` socket: on a multi-user host set `--auth-token` (enforced on TCP even on loopback) or start with `--listen off`. A daemon that `webtile-scrape mcp` starts on Unix serves the socket only.
- **No wildcard CORS:** Does not set `Access-Control-Allow-Origin: *` unless explicitly configured.
- **Where Host and auth are enforced:** the REST handler (`internal/httpapi`) enforces the `Host` allowlist and the Bearer token on the TCP listener, and the same handler fronts `POST /mcp`. The MCP transport handler itself performs no `Host` or authentication check (the SDK's own localhost protection is switched off so that `--allowed-host` names work), so it must only ever be mounted behind that handler.
- **Socket directory and files:** the daemon refuses a socket directory that is not owned by the user or is group/other accessible, removes an existing socket path only when it is a socket that nobody answers on, never touches a regular file at that path, and removes the socket it created on shutdown. The auto-start lock file and the daemon log are created `0600` in `0700` directories.

### Remote / LAN Mode (Opt-In)
- If `--listen` binds any non-loopback interface (such as `0.0.0.0:4242` or a LAN/Tailscale IP):
  - `WEBTILE_SCRAPE_AUTH_TOKEN` (minimum 24 bytes recommended) is **mandatory**; startup aborts with exit code `2` if unset.
  - Every endpoint except `GET /health/liveness` requires `Authorization: Bearer <token>`, verified with `crypto/subtle.ConstantTimeCompare`.
  - Users exposing `webtile-scrape` beyond localhost should terminate TLS via a reverse proxy (Caddy/nginx/Tailscale Serve).

### Secrets in the Process Environment
- **The browser never inherits `WEBTILE_*` variables.** `webtile-scrape` starts Chromium with this process's environment minus every variable whose name starts with `WEBTILE_` (in any letter case, covering `WEBTILE_SCRAPE_*` and any sibling Webtile tool variables), and with the temporary-directory variables set for that launch. `WEBTILE_SCRAPE_AUTH_TOKEN` and `WEBTILE_SCRAPE_WG_CONFIG` therefore never appear in `/proc/<pid>/environ` of the browser or of its renderer processes. A page cannot read them, and neither can a compromised renderer.
- **An auto-started TCP daemon receives the auth token through its environment, never through its command line.** The environment of a process is readable by the same user through `/proc/<pid>/environ`, so the token protects against other users and against the network, not against other processes of the same user.

---

## 4. Process Isolation Options

### Host-Native Execution (Default for Laptops)
- Runs as an unprivileged regular user with **Chromium's native OS sandbox enabled**.
- Optional Linux `systemd` user unit template (`deploy/webtile-scrape.service`) adds defense-in-depth without Docker:
  - `MemoryMax=768M` / `MemoryHigh=512M`
  - `TasksMax=256`
  - `ProtectSystem=strict`
  - `ProtectHome=read-only` (with `ReadWritePaths=` for `~/.cache/webtile/scrape` and `~/.config/webtile/scrape`; `ProtectSystem=strict` alone does not protect `$HOME`). User units need unprivileged user namespaces for these sandboxing directives; where unavailable systemd ignores them, so treat them as defense in depth.
  - `PrivateTmp=yes`
  - `NoNewPrivileges=yes`

### Optional Minimal Container Mode
- For servers or users who want full container/namespace isolation, `deploy/Dockerfile` builds a multi-stage image: a static `CGO_ENABLED=0` `webtile-scrape` binary on a Debian slim base with the Debian `chromium` package (pin its version with `--build-arg CHROMIUM_VERSION=<version>`), `poppler-utils` for PDF text, and a non-root user (uid 10001). The image listens on `0.0.0.0:4242`, so `WEBTILE_SCRAPE_AUTH_TOKEN` is mandatory and the daemon exits with code `2` without it (section 3). The health check calls `GET /health/liveness`, which needs no token. Recommended run flags are `--read-only --cap-drop=ALL`, tmpfs mounts for `/tmp` and `/run`, `--shm-size=256m` and `-e WEBTILE_SCRAPE_AUTH_TOKEN=...`. Chromium keeps its own sandbox by default; if the container has no unprivileged user namespaces and no Chromium seccomp profile, pass `--browser-no-sandbox` or `WEBTILE_SCRAPE_BROWSER_NO_SANDBOX=true`, and accept that this removes the browser sandbox layer. This Dockerfile is not built by `make check` or by CI, and no image size is claimed.

---

## 4b. Self-Update (`webtile-scrape update`)

- Talks only to the GitHub Releases API for `webtile-oss/scrape`. Asset URLs and every redirect must be `https`. API responses are capped at 4 MiB and use a 30 s deadline; downloads (archive at most 200 MiB, `checksums.txt` at most 1 MiB) use a 10 minute deadline.
- The archive SHA-256 must match exactly one line of `checksums.txt`; the only archive entry extracted is the binary at the archive root (`webtile-scrape` or `webtile-scrape.exe`, optionally prefixed `./`; a binary inside a subdirectory is not accepted); path traversal, links and oversized entries are rejected, and the running executable is replaced atomically (Windows: renamed to `.old` first).
- The HTTP client dials through `netutil.PinnedDialer` (public addresses only) and ignores `HTTPS_PROXY`/`HTTP_PROXY`. Installs owned by a package manager are refused with the matching upgrade command.
- **Opt-in daily release check (`webtile-scrape mcp` only):** Off by default (no network traffic unless opted in via `<user config dir>/webtile/scrape/update-check.json` with `{"enabled":true}` or `WEBTILE_SCRAPE_UPDATE_CHECK=on`; `WEBTILE_SCRAPE_UPDATE_CHECK=off` overrides the file and silences both requests and notices). When enabled on a `vMAJOR.MINOR.PATCH` release build and `<user cache dir>/webtile/scrape/release-check.json` is missing, unreadable, at least 24 hours old, or timestamped in the future, `webtile-scrape mcp` performs at most one unauthenticated background `GET https://api.github.com/repos/webtile-oss/scrape/releases/latest` per start through the same `netutil.PinnedDialer` client (public addresses only, ignores `HTTPS_PROXY`/`HTTP_PROXY`, at most 5 `https`-only redirects, 4 MiB response cap, not routed through the WireGuard scrape tunnel) with a 3 s timeout, cancelled on session shutdown. The request sends only `User-Agent: webtile-scrape-update` (plus standard HTTP framing) — no credentials, installed version, OS/architecture, machine identifier, cookies, or usage data. Drafts, prereleases, and releases missing the platform archive or `checksums.txt` are ignored; the release page URL stored in the cache is constructed from the repository (`https://github.com/webtile-oss/scrape/releases/tag/<tag>`), not taken from the API response. Failures are logged at `debug` level on `stderr` and retried at the next start. Both files (`<user config dir>/webtile/scrape/update-check.json` and `<user cache dir>/webtile/scrape/release-check.json`) are written atomically with mode `0600` inside `0700` directories; both parsers reject unknown fields, missing or invalid required fields (including non-release versions or any `url` outside `https://github.com/webtile-oss/scrape/releases/tag/<release>`), and trailing data.

## 4c. Install Scripts and Agent Setup (`scripts/install.sh`, `scripts/install.ps1`, `webtile-scrape setup`)

- The installers fetch release assets over `https` only (curl `--proto '=https'`, wget refuses other schemes; a `BASE_URL` override for tests may be plain `http`), check the archive's SHA-256 against exactly one line of `checksums.txt` before extracting, and install into a user-owned folder. Root and Administrator runs are refused unless `ALLOW_ROOT=1`; an existing binary owned by a package manager, or a file that is not a `webtile-scrape` binary, is never overwritten unless `FORCE=1`.
- `PATH` changes are offered, never forced: `install.sh` adds one line to the shell profile only after a yes (or `--add-to-path`); `install.ps1` appends the folder to the user `Path` value in the registry as a raw `REG_EXPAND_SZ`, keeping `%VAR%` entries unexpanded. `install.ps1` runs in its own script block, so `irm … | iex` leaves the caller's session unchanged.
- `webtile-scrape setup` prints its plan and changes agent configuration only after a yes. It writes user-level entries through each tool's own CLI (or `~/.cursor/mcp.json`, atomically and with a backup), never reads or prints tokens, and runs those CLIs in an empty folder under `<user cache>/webtile/scrape/setup-*` so project files in the caller's folder are not read as trusted configuration. `--undo` removes only the entries setup manages.

## 5. Optional Rootless WireGuard Egress (`internal/egress`, Phase 6)

Many self-hosters want scrapes to leave through a WireGuard VPN peer without requiring Docker, a separate VPN sidecar container, root privileges, or kernel WireGuard modules.

### Egress Modes and Per-Process Configuration
- **`direct` (default):** Standard host TCP/DNS dialer (`DirectDialer`) wrapped by `netutil.PinnedDialer`.
- **`wireguard` (opt-in):** Activated per process via `--egress wireguard` or `WEBTILE_SCRAPE_EGRESS=wireguard`, with `--wg-config` / `WEBTILE_SCRAPE_WG_CONFIG` selecting the config file (default `<os.UserConfigDir()>/webtile/scrape/wg.conf`, i.e. `$XDG_CONFIG_HOME/webtile/scrape/wg.conf` on Linux).
- **No persistent mode setting:** `webtile-scrape` has no persistent config file yet; CLI flags and `webtile-scrape egress <status|direct|wireguard>` do not write or persist an egress mode across processes. An already-running daemon keeps whatever egress mode it was started with until stopped or restarted.

### Design and Config File Hygiene
1. **`WireGuardDialer`** embeds `golang.zx2c4.com/wireguard` (`wireguard-go` + `tun/netstack`, MIT-licensed) completely in userspace:
   - **Config file rules:** Opened once with `O_NONBLOCK` and checked via `f.Stat()` on the open descriptor to avoid symlink swaps and FIFO hangs. The path must be a regular file of at most 1 MiB, owned by the current user on Unix, with permissions `0600` (no group or other bits set on Unix). `[Interface] DNS` is required (names are resolved through the tunnel); `MTU` must be `576..65455` (`1280+` with an IPv6 address); repeated `Address`, `DNS`, and `AllowedIPs` lines merge; a UTF-8 BOM is ignored.
   - **Key redaction:** Keys are redacted (`(redacted)`) from `fmt`, `slog`, CLI output, JSON output, and errors.
   - Creates an in-memory `netstack` network device (`tun/netstack.CreateNetTUN`) with **no `/dev/net/tun`**, **no `CAP_NET_ADMIN`**, and **no root**.
   - Routes **both** DNS queries (directly to the tunnel's configured DNS server over `tnet.DialContext`) and TCP connections (Tier 1 HTTP/2 fetches and Tier 2 browser proxy tunnels) exclusively through `tnet.DialContext`.
   - **Startup vs. self-update exceptions (direct by design):** A hostname in peer `Endpoint` is resolved once at startup via the host resolver (10 s timeout, IPv4 preferred) to reach the WireGuard peer; use an IP literal `Endpoint` if even that single startup lookup must not leave on the host network. `webtile-scrape update` (and the opt-in daily release check in `webtile-scrape mcp`, when enabled) also talks directly to GitHub Releases via `netutil.PinnedDialer` and is not routed through the scrape tunnel.

### Fail-Closed Guarantees, Readiness, and Daemon Coordination
- **Never falls back to host network:** In `wireguard` mode, `DirectDialer` is never constructed. Startup failures (missing file, loose permissions, wrong owner, malformed WireGuard config) exit immediately with code `2` on `scrape`, `map`, `serve`, and `mcp --standalone` without printing key material.
- **Per-request failure (`EGRESS_UNAVAILABLE`):** If the WireGuard peer is unreachable, has never completed a handshake, or the last handshake is older than `180s` (or the tunnel is closed), Tier 1 fetches and Tier 2 browser proxy `CONNECT`/HTTP requests fail with `EGRESS_UNAVAILABLE` rather than leaking over the host network. Once a tunnel has a live handshake, destination errors (connection refused, deadline exceeded) are reported as `FETCH_FAILED` or `UPSTREAM_TIMEOUT`. `netutil.PinnedDialer` passes any `rcerr` error from the dialer or resolver through unchanged so `EGRESS_UNAVAILABLE` is never masked.
- **Wiring guard:** `fetcher.Options.Egress` sets the dialer and resolver together; providing a custom `BaseDialer` without a `Resolver` is rejected so DNS cannot silently bypass the tunnel.
- **`GET /health/readiness` (`egressMode`):** Reports `{"status":"ready","browserAvailable":...,"egressMode":"direct"|"wireguard"}` (`200 OK`). In `wireguard` mode, `status` remains `"ready"` independently of whether a handshake has occurred yet—an idle daemon sends no packets and has no handshake until the first scrape or probe, while any outage fails per request with `EGRESS_UNAVAILABLE`.
- **`webtile-scrape mcp` daemon mismatch refusal:** When `webtile-scrape mcp` attaches to an already-running local daemon or a remote `--listen` daemon (and `--egress wireguard` or `WEBTILE_SCRAPE_EGRESS=wireguard` is set), it queries `GET /health/readiness`. If readiness fails or reports another mode (such as `"direct"`), `mcp` fails closed with exit code `1` and:
  `webtile-scrape: the running daemon uses egress "direct" but this command requires "wireguard"; stop it (systemctl --user stop webtile-scrape, or kill the serve process) or start it with --egress wireguard`
  Attaching in default `direct` mode to an already-running `wireguard` daemon succeeds and uses the daemon's configured egress.
- **`doctor` and `egress` second-tunnel behavior:**
  - `webtile-scrape doctor` probes the running daemon first. If a `wireguard` daemon is already running, `doctor` reports `OK egress: wireguard (served by the running daemon)` without opening a second tunnel on the same key/port. If a `direct` daemon is running while the invocation resolves to `wireguard`, `doctor` reports `WARN egress: the running daemon uses direct, this configuration says wireguard` and also skips opening a second tunnel.
  - `webtile-scrape egress wireguard` (and `webtile-scrape egress status` when resolved mode is `wireguard`) still runs a temporary tunnel probe and reports the current state (`exit 0` on handshake, `exit 1` otherwise); if a `wireguard` daemon is already running, it writes `webtile-scrape: note: a daemon already holds a tunnel with this key; the probe can disturb it for one handshake interval` to `stderr` without altering stdout or `--json` output.

### Honest Security Boundary Comparison (Bare-Metal vs. Network Namespace)
- **Tier 1 HTTP scrapes and normal Tier 2 browser traffic** are strictly tunnel-only under `WireGuardDialer` (including DNS and WebRTC suppression).
- **Threat boundary to document clearly for users:** In bare-metal mode, Chromium is a separate OS process routed through `webtile-scrape`'s in-process proxy (`--proxy-server` + `--host-resolver-rules`). While this prevents all normal HTTP/HTTPS/DNS/WebRTC leaks, it is **not** a kernel firewall against a theoretical Chromium zero-day renderer-plus-sandbox escape attempting raw host sockets. Users requiring a kernel-enforced kill-switch against compromised browser processes should run `webtile-scrape` inside a dedicated Linux network namespace or container.
