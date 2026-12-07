# AGENTS.md

Operating instructions for coding agents and contributors working in `webtile-oss/scrape` (**Webtile Scrape**, binary `webtile-scrape`).

## Project Identity & Scope

- **Project:** **Webtile Scrape** (`webtile-scrape`, `github.com/webtile-oss/scrape`) — a single-binary, MIT-licensed Go web scraper and native MCP server engineered for high-concurrency agent scrape storms on low-storage, low-RAM laptops.
- **Language & Toolchain:** Go 1.27+ (`CGO_ENABLED=0` static builds by default; required by the `tls-client` dependency).
- **Non-goals for v1:** No web search engine or search API integration, no Redis/PostgreSQL/RabbitMQ, no Docker requirement, no persistent scrape result cache, no LLM extraction inside the binary.

## Binding Rules

1. **Original MIT code & permissive dependencies:** All code must be original. Every Go dependency must use a permissive license (`MIT`, `BSD-2-Clause`, `BSD-3-Clause`, `Apache-2.0`, `ISC`, or `Unlicense`). Verify licenses before adding any module to `go.mod`.
2. **Never write logs to `stdout`:** `webtile-scrape mcp` communicates over `stdout` JSON-RPC. All logs (`log/slog`) must go to `stderr`.
3. **Context cancellation everywhere:** Every HTTP request, DNS lookup, semaphore acquisition, and CDP browser action must honor `context.Context`. Always release semaphore slots and close tabs via `defer`.
4. **SSRF protection is mandatory by default:** Use the single-resolve SSRF-pinned dialer in `internal/netutil` for all outbound HTTP requests and the in-process browser CONNECT proxy. Never use `http.DefaultClient` or `http.DefaultTransport` for scraping untrusted URLs.
5. **Tests must be deterministic and offline:** Unit and integration tests use `httptest.Server` and local fixtures under `testdata/`. Never rely on live external websites for `go test ./...`.
6. **Verify before claiming done:** Run `gofmt -s -w .`, `go vet ./...`, and `go test -race ./...` (or `make check`) after code changes.
7. **Keep docs synchronized:** When changing CLI flags, HTTP endpoints, MCP tool schemas, or security behavior, update `docs/API_AND_MCP_SPEC.md`, `docs/ARCHITECTURE.md`, or `docs/SECURITY_AND_EGRESS.md` in the same change.

## Architecture References

Read these before implementing new subsystems:

- `docs/ARCHITECTURE.md` — package boundaries, pipeline stages, storm scheduler, CDP pool, and memory limits.
- `docs/API_AND_MCP_SPEC.md` — CLI, MCP tool schemas, and `/v1` HTTP REST wire contracts.
- `docs/SECURITY_AND_EGRESS.md` — SSRF rules, sandboxing, bearer auth, and optional rootless WireGuard egress.
- `docs/IMPLEMENTATION_PLAN.md` — phased milestones and acceptance gates.
- `docs/adr/` — recorded architecture decisions.
