# Contributing to Webtile Scrape (`webtile-scrape`)

Thank you for your interest in contributing to `webtile-scrape` (part of [Webtile](https://webtile.sh)). This project is designed to stay small, fast, predictable on resource-constrained laptops, and permissively licensed under the MIT License.

---

## MIT Licensing Policy

`webtile-scrape` is licensed under the **MIT License**. To keep the codebase original and permissively reusable in any open-source or commercial workflow:

1. **Original code only:** All contributions must be original work. Do **not** copy, translate, or adapt source code from copyleft (`GPL`, `AGPL`, `LGPL`) or proprietary repositories.
2. **Permissive dependencies only:** Every Go module added to `go.mod` must use a permissive license (`MIT`, `BSD-2-Clause`, `BSD-3-Clause`, `Apache-2.0`, `ISC`, or `Unlicense`). Do not add `GPL`, `AGPL`, `LGPL`, or `SSPL` dependencies.
3. **External binaries:** Invoking optional user-installed system binaries at runtime (such as Chromium/Chrome or `pdftotext`) as independent OS subprocesses is acceptable; never link copyleft C libraries into the `webtile-scrape` binary.

---

## Engineering Principles

- **Zero unnecessary bloat:** Every dependency must earn its weight in binary size, RAM, and maintenance cost. Prefer the Go standard library (`net/http`, `context`, `log/slog`, `encoding/xml`, `net/netip`) whenever practical.
- **Zero persistent scrape caching:** Never add a database, Redis dependency, or unbounded disk/RAM response cache. In-flight coalescing (`singleflight`) must retain zero bytes after requests complete.
- **Cancel everything cleanly:** Every network dial, HTTP read, browser navigation, and semaphore wait must accept and honor `context.Context`. Leaked goroutines, leaked semaphore permits, and orphaned Chromium tabs are release-blocking bugs.
- **Fail closed on SSRF:** Never bypass private/loopback/link-local IP checks by default. Every redirect hop and browser subresource must be validated.
- **Honest metadata over silent degradation:** Never return a WAF challenge page or an unrendered SPA fallback silently disguised as a clean scrape. Surface engine choice, escalations, truncation, and suspected blocks in response metadata.

---

## Go Standards

- **Go version:** Go 1.27+ (required by the `tls-client` dependency; released binaries need no Go toolchain).
- **Formatting:** All code must pass `gofmt -s` and `go vet ./...`.
- **Linting:** Must pass `golangci-lint run` using the repository `.golangci.yml` once Phase 0 scaffolding is added.
- **Race detection:** All unit and integration tests must pass with `go test -race ./...`.
- **No `CGO` requirement:** Default release builds must succeed with `CGO_ENABLED=0`.
- **Structured logging:** Use `log/slog` writing to `stderr` (never `stdout`, because `webtile-scrape mcp` uses `stdout` exclusively for JSON-RPC frames).

---

## Development Workflow

1. Check [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md), [`docs/IMPLEMENTATION_PLAN.md`](docs/IMPLEMENTATION_PLAN.md), and [`docs/adr/`](docs/adr/) before proposing large design changes.
2. For significant architectural changes, open an issue or add a short ADR under `docs/adr/`.
3. Keep pull requests focused on one logical change with unit tests (co-located `*_test.go` files and local fixtures under `testdata/`—never make unit tests depend on live external websites).
4. Run the full verification suite before opening a PR:
   ```sh
   gofmt -s -w .
   go vet ./...
   go test -race ./...
   # end-to-end suite against the built binary (Linux; needs a browser for the browser checks)
   make test-e2e
   # browser checks need a short scratch path: the browser tier cannot start when TMPDIR is longer than 62 bytes
   WEBTILE_SCRAPE_E2E_ROOT=<short writable dir, at most 13 bytes> make test-e2e
   # opt-in live web accuracy suite against real public origins (needs the network; never part of CI or `make check`)
   WEBTILE_SCRAPE_TEST_BROWSER=1 WEBTILE_SCRAPE_BROWSER_BIN=<chromium binary> make test-live
   # offline test of scripts/install.sh against a local fake release (needs TMPDIR, never part of `make check`)
   make check-install
   # real-browser unit and integration tests
   WEBTILE_SCRAPE_TEST_BROWSER=1 WEBTILE_SCRAPE_BROWSER_BIN=<chromium binary> WEBTILE_SCRAPE_TEST_SHORT_DIR=<short dir, at most 15 bytes> go test -race -run TestIntegration ./internal/browser
   ```
5. Update relevant documentation in `docs/` whenever CLI flags, HTTP schemas, MCP tool inputs/outputs, or security boundaries change.
