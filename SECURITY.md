# Security Policy

## Security Model Overview

`webtile-scrape` fetches and parses untrusted content from the public web on behalf of local AI agents and developers. Because prompt-injected web pages can instruct an AI agent to fetch internal URLs, `webtile-scrape` treats every input URL, redirect target, HTML document, and browser subresource as untrusted.

Core security invariants (detailed in [`docs/SECURITY_AND_EGRESS.md`](docs/SECURITY_AND_EGRESS.md)):

1. **Loopback-only by default:** `webtile-scrape serve` binds exclusively to `127.0.0.1` (or a user-owned Unix domain socket with mode `0600`). Binding to a non-loopback address requires an explicit bearer authentication token and refuses to start without one.
2. **SSRF defense-in-depth:** Private, loopback, link-local, cloud-metadata (`169.254.169.254`), CGNAT (`100.64.0.0/10`), multicast, and IPv4-mapped IPv6 equivalents are blocked by default via atomic single-resolve IP pinning on every initial request, HTTP redirect hop, and browser subresource request.
3. **Browser OS sandbox stays enabled:** Unlike container-only workarounds that disable Chromium's sandbox (`--no-sandbox`), `webtile-scrape` keeps Chromium's native OS sandbox enabled by default on host laptops.
4. **Strict resource caps:** Response body sizes, redirect counts, concurrency slots, and timeouts are strictly bounded to prevent memory exhaustion or denial-of-service from hostile target pages.
5. **Fail-closed optional VPN egress:** When WireGuard egress mode is enabled, requests fail closed if the tunnel is unreachable rather than silently falling back to the host IP.

---

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

Once the public repository is published on GitHub:

1. Use **GitHub Private Vulnerability Reporting** under the repository's **Security → Advisories → Report a vulnerability** tab, or email `hello@webtile.sh`.
2. Include a clear description of the vulnerability, reproduction steps or a minimal proof of concept, affected version/commit, and potential impact.

Expected response targets:
- Acknowledgment within 72 hours.
- Triage and remediation timeline within 7 days for confirmed high/critical issues (such as SSRF bypasses, sandbox escapes, auth bypasses, or egress leaks).

---

## Supported Versions

During pre-1.0 development, security fixes are applied to the `main` branch and the latest tagged release.
