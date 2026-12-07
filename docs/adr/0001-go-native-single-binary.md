# ADR 0001: Single Native Static Go Binary

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

`webtile-scrape` is designed to run locally on laptops with modest CPUs, 8 GB RAM, and limited SSD storage, as well as on lightweight Linux servers. Multi-container stacks built on dynamic runtimes (Node.js or Python plus separate browser wrapper services and external message brokers) incur multi-gigabyte disk footprints, hundreds of megabytes of idle memory, slow startup, and operational complexity.

We evaluated Go and Rust as native compiled language choices.

## Decision

Implement `webtile-scrape` as a **single static Go binary (`CGO_ENABLED=0`, Go 1.27+)** using explicit constructor wiring (`cmd/webtile-scrape` + `internal/*`).

## Rationale

- **Mature permissive ecosystem for every subsystem:**
  - `github.com/JohannesKaufmann/html-to-markdown/v2` (MIT) and `codeberg.org/readeck/go-readability/v2` (MIT) provide high-fidelity HTML cleaning and GFM Markdown conversion.
  - `github.com/chromedp/chromedp` (MIT) drives Chromium directly over `--remote-debugging-pipe` with native `context.Context` cancellation and no Node.js or WebDriver dependency.
  - `github.com/bogdanfinn/tls-client` + `utls` (BSD-3-Clause) delivers pure-Go browser TLS/HTTP2 fingerprint profiles with zero C/C++ build dependencies.
  - `github.com/modelcontextprotocol/go-sdk` (MIT / Apache-2.0) provides official Go MCP support.
  - `golang.zx2c4.com/wireguard` (MIT) enables optional rootless, Docker-free userspace WireGuard egress (`tun/netstack`).
- **Predictable low memory and fast iteration:** Idle RSS targets ≤ 25 MiB with `debug.SetMemoryLimit()` (`GOMEMLIMIT`) enforcing soft ceilings during storms, while local `CGO_ENABLED=0` builds finish in seconds with a small disk footprint.
- **First-class concurrency and cancellation:** Goroutines, channels, `context.Context`, and `defer` make leak-proof semaphore handling and immediate request-abort propagation straightforward.

## Trade-Offs

- **Higher idle floor than Rust:** Go's runtime adds roughly 10–15 MiB over a minimal Rust binary, and garbage collection requires tuning (`GOMEMLIMIT`, `GOGC`) under heavy allocation bursts. Once an on-demand Chromium instance is active (~150–350 MiB), this difference is negligible.
- **Pure-Go PDF extraction limits:** Complex multi-column or CID-font PDFs are better parsed by `pdftotext` when installed on the host, with `github.com/ledongthuc/pdf` serving as the zero-dependency fallback.
