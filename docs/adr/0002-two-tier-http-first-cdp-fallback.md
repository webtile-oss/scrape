# ADR 0002: Two-Tier HTTP-First Scraping With On-Demand Direct-CDP Fallback

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Web scraping tools face a fundamental trade-off:
- **Browser-first scraping** renders JavaScript unconditionally, but wastes CPU, RAM, bandwidth, and wall time on static HTML, documentation sites, blogs, JSON APIs, PDFs, and XML/RSS feeds, causing severe queue starvation during 20–100 URL agent request storms.
- **HTTP-only scraping** is fast and tiny, but fails on client-rendered SPAs, `<meta refresh>` redirects, and soft JS bot challenges.

Additionally, delegating browser control through an external Node.js automation wrapper introduces extra runtime overhead, redundant network hops, and higher idle memory.

## Decision

Adopt a **two-tier scrape pipeline** inside `webtile-scrape`:

1. **Tier 1 (Default First):** Fetch over native HTTP/2 with browser-consistent TLS/HTTP2 fingerprints (`utls`/`fhttp`), atomic single-resolve SSRF pinning, streaming decompression with byte caps, and direct extractors for HTML, XML/RSS/Atom, JSON, plain text/Markdown, and PDF.
2. **Escalation Classifier:** Automatically escalate from Tier 1 to Tier 2 **only** when the caller requests browser-only features (`render: "browser"`, `waitFor > 0`, `screenshot`, `mobile`), or when Tier 1 detects a soft WAF/JS challenge, `<meta refresh>`, or an empty/thin SPA shell. Non-HTML content types (XML, RSS, JSON, plain text, PDF) never escalate to Chromium.
3. **Tier 2 (On-Demand Direct CDP):** Launch the host's Chromium/Chrome (or standalone `chrome-headless-shell`) lazily over `--remote-debugging-pipe` via `chromedp`, block images/media/fonts/ads for text formats, wait for DOM/network settle, flatten open Shadow DOM, and terminate the browser automatically after an idle timeout (default `90s`).

## Consequences

### Positive
- 65–85% of typical research storms finish in Tier 1 in seconds at a fraction of browser memory.
- Browser RAM drops to zero during idle periods.
- XML/RSS/Atom/JSON/plain-text responses are parsed cleanly rather than passed through a browser DOM viewer.
- Every response includes `metadata.engine`, `metadata.escalated`, `metadata.escalatedReason`, and `metadata.blocked` so callers never mistake a challenge page or fallback for clean content.

### Negative / Mitigations
- **Heuristic under-escalation risk:** A hybrid page with substantial SSR text plus client-loaded dynamic widgets may appear complete to Tier 1 and skip Chromium. Callers can override with `render: "browser"` or `waitFor > 0` whenever full client-side hydration is required.
- **Cold-start latency on first Tier 2 hit:** Launching Chromium lazily adds ~0.5–1.5 s to the first JS-heavy page after an idle period; subsequent Tier 2 pages reuse the warm browser until the idle reaper triggers.
