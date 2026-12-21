# Benchmark method: Webtile Scrape against Firecrawl, Crawl4AI and Jina Reader

Measured on 2026-12-06; summary results are in [`results-2026-12-06.json`](results-2026-12-06.json). This benchmark run took place immediately prior to the final rename to Webtile Scrape (`webtile-scrape`); all commit hashes, image digests, and measured figures are recorded unchanged.

## What is compared

Four self-hosted scrapers, each run alone on the same machine, each scraping the same 100 pages, each inside the same resource limits:

| Row | Tool | Version | How it was started |
|---|---|---|---|
| `webtile-scrape-auto` | Webtile Scrape | `d5ff271a13fda7007c79c3958453d423664a2c68` (main, which already contains the F1-F5 extraction fixes, merged in `ef0d599`; re-run at `bf5763a`, see below) | `webtile-scrape serve`, default settings (`render: auto`: HTTP first, browser only when a page needs it) |
| `webtile-scrape-browser` | Webtile Scrape | same | same daemon, every request sets `render: browser` |
| `firecrawl` | Firecrawl, stock self-hosted | pinned images, see `images.json` (in the private benchmark harness repository) | the full `docker compose` stack as shipped (api, Playwright service, Redis, RabbitMQ, Postgres, FoundationDB and its init job) |
| `crawl4ai` | Crawl4AI | 0.9.6 | the project's Docker image, stock `config.yml` |
| `jina` | Jina Reader, open-source branch | `oss` image, pinned by digest | the project's Docker image, stateless, no cache |

Every image is pulled by digest. `images.json` (in the private benchmark harness repository) lists them; each run records the image IDs and sizes that were actually used.

Nothing in the benchmark calls a hosted service. There are no API keys and no language-model calls.

## Machine and limits

- One machine: Intel Core i5-13500 (14 cores, 20 threads), 31 GiB RAM, Nobara Linux 44, kernel 7.3.6-200.nobara.fc44.x86_64, Docker 29.10.1, cgroup v2. The exact values are in `results-2026-12-06.json` under `machine`.
- One tool runs at a time. Nothing else from the benchmark runs on its cores.
- Each run gets a fresh cgroup slice nested under `bench.slice`: `MemoryMax=6G`, `MemorySwapMax=0` (no swap), and `AllowedCPUs=2,4` (two logical CPUs on two different performance cores, so their hyper-threading siblings stay idle). For Firecrawl the slice holds all of the stack's containers, so the six gigabytes and two threads are shared by the whole stack. Before a run starts, the harness checks that the slice carries these limits and records what it read.
- A second, smaller tier (`benchsmall.slice`: 1 GiB, one logical CPU) is supported by the harness with the same pages. It was not run.
- The load generator and the page mirror run on other cores (CPUs 8 to 11) in their own containers.
- Before each run the harness waits for the one-minute load average to fall below 1.0 and refuses to start if any container named `bench-*` exists. Other containers on the machine are stopped or paused for the whole window and restored afterwards (`window.sh`).
- If a tool cannot start, crashes, or is killed by the kernel inside these limits, that is recorded as its result (status `failed_to_start`, `crashed` or `oom`). The limits are not raised.

## The 100 pages

`urls.json` lists them: the live URL, the mirror URL, the group, the marker phrase, the size of the main HTML document and its SHA-256.

- 49 static pages (documentation, reference, articles that render fully without JavaScript), 15 large pages (main HTML document over 500 KB, and at least three of them over 2 MB), 26 JavaScript pages (the readable text is absent from the raw HTML and appears only after scripts run) and 10 hard layouts (table layouts, very short pages, portal front pages). 100 pages in total.
- The plan was 45 static, 15 large, 30 JavaScript and 10 hard. The JavaScript group holds 26, not 30: only 13 sites had client-rendered pages that pass every check below, at most three pages are taken from one site, and most JavaScript-looking sites turned out to render their text on the server. The four missing pages were replaced by four more static pages so that the total stays at 100.
- 73 sites; no site has more than three pages, in any group. The large group spans 13 sites (the three pages over 2 MB are the Wikipedia article on Kuwait, the ECMAScript specification and SQLite's SELECT documentation); the JavaScript group spans 13 sites.
- Pages were chosen by the benchmark author, not by any tool's results. Candidates that failed a check below were replaced by another candidate of the same group; the replacements and the group changes are in `selection.json`.

### How the pages were captured

Each candidate was opened once in a headless Brave started with a fresh, throwaway profile directory (never an existing user profile). Every same-site and CDN response the page loaded was saved, after one scroll to the bottom so that lazy-loaded content is included. Known tracker and advertising hosts were not saved. The captured content is third-party material: it stays on the benchmark machine and is not published. Only URLs, hashes and marker phrases are published.

### The mirror

A small replay server (`cmd/mirror`) answers each request from the saved responses. Each real host `a.b.com` is served as `a--b--com.bench.test`; references to captured hosts inside HTML, scripts and JSON are rewritten to the mirror names; `integrity=` attributes and `Content-Security-Policy` meta tags are removed so that rewritten files still load. Redirects point to mirror names. The mirror adds a delay of 50 ms (jitter 10 ms) to every packet it sends (`tc netem`). Bandwidth is not limited. The network the tools use for the mirror has no route to the internet.

**The mirror serves plain HTTP.** The tools therefore never negotiate TLS or HTTP/2 with it, which is a path real pages use and Webtile Scrape's usual HTTP/2 path is not exercised. The live-web run below does use TLS. (Serving the mirror over HTTPS would have needed a local certificate authority trusted inside four different browser and runtime setups; it was not done.)

### How every page was checked

Before any tool ran, every page was rendered again from the mirror, in a throwaway Brave profile, and had to pass all of:

1. its marker phrase appears in the rendered mirror page;
2. for JavaScript pages the marker is absent from the raw HTML text; for the other groups it is present;
3. at least 90% of the words of the live rendering also appear in the mirror rendering;
4. for large pages, the main document is over 500 KB.

### The marker phrase and the success rule

Each page has one phrase of four to eight plain words taken from a paragraph of the page's main body text: navigation, sidebars, tables of contents, infoboxes and cookie or consent banners are skipped, because a main-content extractor may legitimately drop them. When a page has no real paragraphs (lists, cards), shorter lines of the main area are used. The first rule chose some phrases from lists and menus; a validation pass showed that no tool could be expected to return them, so the rule was changed before any measured run, for every tool alike. A scrape counts as a success only if the returned markdown has at least 100 characters (the shortest page in the set, example.com, has about 150) and contains the phrase after lowercasing, removing markdown punctuation and link targets, and collapsing whitespace. Output quality beyond this is not scored.

## What is measured

The load generator (`bench load`) sends one single-URL request per page to the tool's own HTTP API, 16 requests in flight at a time, in an order shuffled with a fixed seed (the same order for every tool), with a 60 second timeout per request. A request that is not answered in time, or answers with an error, is a failure.

| Metric | Definition | Source |
|---|---|---|
| Pages per minute | successful pages divided by the wall time of the batch, times 60 | load generator clock |
| Success rate | successful pages divided by 100 | load generator |
| Latency p50 / p95 | nearest-rank percentiles over all 100 requests, failures included | load generator |
| Cold start | from the start command (images already pulled) to the first successful scrape of a probe page on the mirror | harness clock |
| Idle RAM after boot | median of `memory.current` of the run's slice, sampled every 250 ms for 30 s, starting 60 s after the first successful answer | cgroup |
| Idle RAM after work | the same, starting 120 s after the batch ends | cgroup |
| Idle anonymous RAM (boot, after work) | the same two sampling windows, but the median of `anon + kernel` instead of `memory.current`; `memory.current` includes page cache (for example the browser binary that was read earlier), which the kernel can reclaim and which differs between tools | cgroup |
| Peak RAM | largest `memory.current` of the run's slice among the 250 ms samples taken during the batch (includes page cache); the kernel's own `memory.peak` is kept as `peak_ram_kernel_mb` and agrees within a few percent when the slice is new | cgroup samples |
| Peak anonymous RAM | largest `anon + kernel` among the 250 ms samples taken during the batch | cgroup |
| CPU seconds | growth of `usage_usec` in the slice's `cpu.stat` over the batch | kernel |
| OOM kills | `oom_kill` in the slice's `memory.events` | kernel |
| Disk | sum of the sizes of the images the tool runs | Docker |

Each tool keeps its own shipped limits and queues; none is tuned, including Webtile Scrape. Browser processes are part of the tool and inside its slice, so they are counted in RAM, CPU and disk.

## Fairness and disclosures

- Webtile Scrape's default fetches pages over plain HTTP first and starts a browser only for pages that need one; Crawl4AI and Jina Reader render with a browser, and Firecrawl tries its Playwright browser engine first and falls back to a plain fetch (engine order read from the pinned image). The `webtile-scrape-browser` row shows Webtile Scrape with a browser on every page.
- All four tools refuse to fetch private addresses by default, and the mirror lives on a private network. For the mirror runs each tool was given its own documented switch: Webtile Scrape `--allow-private`, Crawl4AI `CRAWL4AI_ALLOW_INTERNAL_URLS=true`, Firecrawl `ALLOW_LOCAL_WEBHOOKS=true`. Jina Reader needed none (it fetched the mirror pages without one). The live-web run uses none of these.
- Webtile Scrape also needs `--allowed-host tool` so that its Host-header guard accepts the name the load generator uses. This is wiring for the harness and does not change its behaviour.
- Chromium runs without its sandbox inside the unprivileged containers (Webtile Scrape `--browser-no-sandbox`); the other tools ship that way in their images.
- Webtile Scrape closes its browser after 90 s of idleness (its default), so its "idle RAM after work" reflects that. The others keep their browsers running.
- Crawl4AI's own per-domain rate limiter (1 to 2 seconds between requests to one domain) stays on, as shipped.
- The pinned Firecrawl image serves only its `/v2` routes and rejects a `maxAge` option, so none is sent. The self-hosted stack has no page cache, and each run starts with fresh volumes.
- The Firecrawl compose file is the upstream file at commit `60e708c9588cdd027f24cd1b6de29abc0c6c3cb0`; the harness only replaces each service's `build:` with the pinned image and adds the cgroup parent and a network.
- Crawl4AI's output is its `fit_markdown` (the pruned, main-content version), with `raw_markdown` used when `fit_markdown` is empty; the number of pages that fell back is in the raw data.
- Webtile Scrape's default output cap is 100,000 characters per page (`--max-chars`). A page whose marker phrase lies beyond that point counts as a failure for Webtile Scrape; the other tools return the whole page. It was left at the default.
- Jina Reader's process is killed by the kernel when the slice reaches 6 GiB, which ended every batch early: requests still in flight then failed at once with connection errors. Its pages per minute is therefore not a speed figure. Its row reports what finished before the kill, the status `oom` and the kernel's count of kills.
- Third-party hosts that were not captured fail the same way for every tool.
- Stock settings render JavaScript pages only as far as each tool's defaults go: a tool that takes its snapshot before a single-page application has finished loading returns a shell, and that counts as a failure. No tool was given a longer wait. A second pass in which every tool gets the same wait of 2 seconds was not run.
- Pages per minute is measured at a fixed client concurrency of 16. A tool might do better or worse at another concurrency; other concurrencies were not run.

## Repeats and summary

Five cold runs per row on the mirror, in an order rotated by run number so that no row always runs first or last, and one live-web run per row, back to back, whose success rate alone is reported (live network noise dominates its speed). Every run starts from a new slice, new containers and new volumes. For each metric the summary gives the median, the minimum and the maximum over the runs that completed, and how many that was. Crashed and out-of-memory runs are counted and shown, not dropped.

## Files

- `urls.json`, `selection.json`, `verify.json`: the page set, how it was chosen, and the mirror check results (in the private benchmark harness repository).
- `images.json`, `firecrawl/docker-compose.yaml`, `docker/`: exactly what was run (in the private benchmark harness repository).
- `raw/<tier>/<row>/<run>/`: `run.json` (status, notes, image IDs, limits read from the slice, all metrics), `batch/requests.csv` (one line per request), the cgroup sample files, and the run log (in the private benchmark harness repository).
- `results-2026-12-06.json`: the published summary for the 2026-12-06 benchmark run (`schema: webtile-scrape-bench/1`).
- `cmd/`: the load generator, orchestrator, sampler, capture tool, mirror, checker and summariser, with their tests; `runall.sh` runs the whole matrix (in the private benchmark harness repository).

## Known limits of this benchmark

- One machine, one network, one day. The pages are a set of 100, not the web.
- The mirror is HTTP-only, replays GET requests only (a page whose data comes from a POST request could not be mirrored and was replaced), and was captured once.
- Quality of the markdown is checked only by the marker phrase.
- Memory figures include the kernel's page cache for `memory.peak`; the anonymous figure is given next to it for that reason.

## What was run

The measured window ran from 2026-12-06 00:34 to 03:40 UTC on one machine, with every other benchmark-unrelated container on it stopped or paused (unrelated containers on the host) and restored afterwards. Five cold runs of each of the five rows on the mirror, in rotated order, then one live-web run per row. All 30 runs finished; none was aborted. Webtile Scrape was built from `main` at `d5ff271a13fda7007c79c3958453d423664a2c68`; the harness is the commit recorded in `harness-commit.txt` (in the private benchmark harness repository) with the summariser change that adds idle anonymous RAM and keeps the measurements of out-of-memory runs.

## Re-run of the Webtile Scrape rows with the page-return fixes

On 2026-12-06 the two Webtile Scrape rows were measured again with the page-return fixes (commits `9742ca0`, `7209973`, `112507c`, `2b32724` and `bf5763a` on top of `d5ff271`, container image digest `sha256:fb661073f7a274360b1b3748dde5cf2d92ad6dd45d59f5791b58497761c9dc09`), with the same harness, pages, mirror, limits and procedure (five rotated rounds plus one live run per row). The competitor rows were not re-run; their figures come from the first window. The results are in [`results-2026-12-06.json`](results-2026-12-06.json).

The re-run reused the run ids of the first window, so its runs landed in the same cgroup slices. A slice's `memory.peak` is a high-water mark for the life of the slice, so the kernel peak of the re-run carried the first window's maximum (it reads exactly the same values). For that reason peak RAM is reported from the batch samples for every row in both windows, and the harness now refuses to reuse a slice and stamps run ids with the window time. Idle and anonymous memory figures are measured fresh in every run and were not affected.
