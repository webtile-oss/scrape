# ADR 0003: Zero Persistent Scrape Cache and Split Storm Scheduler

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

AI research agents typically request **many distinct live URLs in parallel bursts** ("request storms") rather than repeatedly fetching the same URL over hours or days. Persistent caches (Redis, SQLite/disk caches, Chromium HTTP disk caches) consume storage and memory, introduce staleness hazards, and add background maintenance overhead without speeding up distinct-URL storms.

Meanwhile, a single global FIFO concurrency semaphore causes fast static scrapes to stall behind slow JavaScript renders, allows burst storms against one origin to trigger HTTP 429 rate limits, and risks OOM kills on 8 GB laptops.

## Decision

1. **Eliminate all persistent scrape caches:**
   - No Redis, no external database, and no on-disk HTML/Markdown response cache.
   - Disable Chromium disk and media caches (`--disk-cache-size=1`, `--media-cache-size=1`) and destroy temporary browser profiles on idle shutdown.
   - Permit only **zero-retention in-flight coalescing (`singleflight`)** for simultaneous identical requests, removing the entry immediately upon completion, plus an optional tiny bounded in-storm DNS cache (default 512 entries, max 30 s TTL, disableable with `--dns-cache=0`).
2. **Introduce a split Storm Scheduler (`internal/scheduler`):**
   - Separate concurrency pools for Tier 1 HTTP (default `32`) and Tier 2 Browser tabs (default `min(6, max(3, NumCPU/2))`).
   - Ref-counted per-host concurrency cap (default `4` per origin) whose map entries are deleted immediately when active references reach zero.
   - Separate queue-wait timeout and scrape-execution timeout.
   - Adaptive memory-pressure admission gate for Tier 2 browser tabs based on host available RAM and process heap limits.
   - End-to-end `context.Context` cancellation so disconnected clients immediately release slots and close browser tabs.

## Consequences

### Positive
- Zero disk growth over time and predictable bounded memory during 100-URL storms.
- Fresh live web content on every scrape by construction.
- Fast static pages are never blocked behind slow browser renders.
- Per-host caps reduce accidental 429 bans when a storm includes multiple pages from the same domain.

### Negative
- Two sequential calls to the same URL 5 seconds apart will fetch it twice. Callers that want cross-turn caching can store outputs in their own workspace or session layer.
