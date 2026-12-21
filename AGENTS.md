# AGENTS.md

General guidelines for AI agents and human contributors working on this repository.

## Project Overview

**mockway** is a single-binary **Go** runtime HTTP mock server combining:

1. **Layered mock server**: Git-versioned baseline mocks in Markdown (`.md`) + selectable **Scenarios** + **runtime** overrides and routes managed via HTTP API or browser UI.
2. **Async webhook chain engine**: sequential background HTTP calls triggered after a route match, with delays, conditional `when` expressions, templates (`{{...}}`), retries, and auth presets.
3. **Selective reverse proxy / bypass**: transparent upstream forwarding per route, per request header, or as a global fallback, with traffic inspection and one-click Record → Mock.
4. **API-first + minimal embedded Web UI**: every feature is exposed via the HTTP Admin API; the Web UI is a lightweight browser interface embedded into the Go binary via `embed.FS` (no desktop UI).
5. **Full observability + OpenTelemetry**: structured logging (`log/slog`) with `trace_id`/`span_id`, W3C Trace Context/Baggage propagation across proxy and async chains, live SSE Inspector, audit logging, and optional OTLP export.

## Reference Documentation (Source of Truth)

Before proposing changes or writing code, consult [`specs/README.md`](./specs/README.md) and the relevant domain specification:

- [`specs/01-architecture.md`](./specs/01-architecture.md) — architecture, Data/Control Plane (dual-port vs `--single-port`), Go package layout, CLI, structured logging, OTEL, deploy, and roadmap.
- [`specs/02-layers-and-scenarios.md`](./specs/02-layers-and-scenarios.md) — layered resolution, matching & tie-breaking, runtime overrides (`times`/`ttl`), and scenarios (global vs header).
- [`specs/03-markdown-dsl.md`](./specs/03-markdown-dsl.md) — **formal `.md` DSL specification** (grammar, frontmatter, `## Response`, `## Chain`, `{{...}}` templates, `when` expressions, `_config.yaml`, and `mockway validate`).
- [`specs/04-chain-and-proxy.md`](./specs/04-chain-and-proxy.md) — async Chain engine, Proxy/Bypass, Inspector, Audit events, Record → Mock, and SSE schema.
- [`specs/05-admin-api.md`](./specs/05-admin-api.md) — complete HTTP contract for the Admin API (`/_admin/*`).
- [`specs/06-web-ui.md`](./specs/06-web-ui.md) — embedded Web UI (`embed.FS`), Form/Markdown editor, Visual Flow Diagram, and Live Inspector.
- [`docs/usage.md`](./docs/usage.md) — practical usage guide (CLI, API, browser UI, scenarios, deploy).
- [`skills/mockway/SKILL.md`](./skills/mockway/SKILL.md) — open Agent Skill for AI agents *using* `mockway` (also embedded into the binary via `docs_embed.go` for `mockway docs` and `mockway skill`).
- [`llms.txt`](./llms.txt) — curated AI documentation index pointing only to stable docs (**must never reference WIP specs** such as `specs/07-planned-features.md`).
- [`examples/mocks/`](./examples/mocks/) — real mock and scenario examples. **Every file here must remain valid according to `specs/03-markdown-dsl.md`.**

## Architectural Invariants

Preserve these invariants across all changes:

1. **Deterministic layered resolution**:
   - Fixed precedence order: `Runtime Override/Route` → `Per-Request Scenario (X-Mock-Scenario)` → `Global Active Scenario` → `Repo Default` → `Fallback Proxy` → `404`.
   - Within the same layer, tie-break by: explicit `priority` (higher wins) → path specificity (exact > `:param` > `*` wildcard) → count of extra matchers (`headers`, `query`, `body_json`, `when`) → most recent runtime update / alphabetical `id`.
2. **Repo defaults are immutable on disk**:
   - Runtime overrides and Admin API mutations must never overwrite files in `default/` or `scenarios/` on disk.
   - Reverting an overridden route or resetting runtime state must cleanly restore the repository baseline.
3. **Concurrency safety**:
   - The in-memory store experiences concurrent reads (Data Plane) and concurrent writes (Admin API, file watcher, atomic `times` decrement, `ttl` expiration).
   - Guard shared state properly (`sync.RWMutex` / atomic updates / atomic reload snapshots) and always verify with `go test -race ./...`.
4. **Chains never block mock HTTP responses**:
   - `## Response` is flushed to the client first; `## Chain` executes in a managed goroutine tied to `shutdownCtx` (not `r.Context()`), copying the OTEL `SpanContext` and `Baggage` from the triggering request.
5. **Safe, transparent reverse proxy**:
   - Built on `net/http/httputil.ReverseProxy`.
   - Strip RFC 7230 hop-by-hop headers, prevent proxy loops (`X-Mockway-Proxy-Hop`), and cap captured inspector bodies to `inspector.max_body_bytes` so long-running deployments never leak memory.
6. **Lightweight, decoupled Web UI**:
   - The UI must consume exclusively the Admin API (`/_admin/*`). Never implement business logic only in the UI.
   - Keep the UI pure HTML/CSS/ES Modules embedded via `//go:embed` so `go build` requires no Node toolchain.
7. **Zero mandatory external dependencies**:
   - The binary must start with only a mocks directory (or no directory at all in pure runtime mode).
8. **Complete observability & OpenTelemetry (OTEL)**:
   - Every Data Plane request, every Chain step/attempt, and every Admin API mutation must emit structured `log/slog` logs with `trace_id` and `span_id` and publish Inspector events (with configurable header redaction on `stdout` and optional JSONL file sink).
   - W3C Trace Context & Baggage extraction and propagation (`traceparent`, `tracestate`, `baggage`) must always remain active across Proxy and Chain calls even when no OTLP collector is configured.

## Go Coding Conventions

- **Stdlib first**: prefer `net/http` (Go 1.22+ ServeMux patterns), `encoding/json`, `log/slog`, `embed`. Keep third-party dependencies minimal and well-justified (e.g., YAML parser, `expr-lang/expr`, OpenTelemetry Go SDK, file watcher).
- **Package responsibilities**:
  - `cmd/mockway/` — CLI (`serve`, `run`, `healthcheck`, `wait`, `validate`, `list`, `import`, `export`, `docs`, `skill`, `version`), flags/env wiring, graceful shutdown.
  - `docs_embed.go` (root `package mockway`) — `//go:embed` filesystem bundling `llms.txt`, `skills/mockway/SKILL.md`, `docs/mock-language.md`, `docs/usage.md`, and `specs/05-admin-api.md` into the static binary.
  - `internal/docs/` — offline embedded docs catalog (`mockway docs`) and Agent Skill installer (`mockway skill`).
  - `internal/domain/` — pure domain types (`Route`, `Scenario`, `ChainStep`, `Event`, `AuditEvent`, `Config`).
  - `internal/parser/` — `.md` parser & serializer ↔ `domain.Route`, plus `_config.yaml` loader.
  - `internal/template/` — `{{...}}` template engine (JSON-aware interpolation + helpers).
  - `internal/expr/` — safe compilation & evaluation of boolean `when` expressions.
  - `internal/store/` — thread-safe layered store (`default`, `scenarios`, `runtime`, `times`/`ttl`).
  - `internal/matcher/` — route matching and deterministic tie-breaking.
  - `internal/proxy/` — reverse proxy, path rewrite, conditional bypass, and traffic capture.
  - `internal/chain/` — async webhook executor, delays, retries, and auth presets (including HMAC-SHA256).
  - `internal/inspector/` — ring buffer (`traffic`, `chain`, `audit`), SSE pub/sub, and optional JSONL sink.
  - `internal/logging/` — `log/slog` configuration, `trace_id`/`span_id` enrichment, and header redaction.
  - `internal/telemetry/` — OpenTelemetry `TracerProvider`, W3C TraceContext/Baggage propagators, and optional OTLP exporter.
  - `internal/server/` — Data Plane HTTP handler.
  - `internal/admin/` — Admin API handlers, SSE stream, and audit recording.
  - `internal/watcher/` — optional `--watch` file watcher for local hot-reload.
  - `internal/ui/` — embedded browser UI assets via `//go:embed`.
- **Testing**:
  - Write table-driven unit tests for parser, matcher, template engine, `when` expressions, layered store, and chain executor.
  - Write end-to-end integration tests with `httptest.Server` under `internal/integration/` gated by `//go:build integration` covering mock → async webhook chain, `times: N` overrides, `X-Mock-Scenario` header isolation, proxy bypass, and W3C `traceparent` propagation.
  - Run `go test -race ./...`, `go test -race -tags=integration ./internal/integration/...`, and `go vet -tags=integration ./...` before completing any code change.

## Contribution Workflow

1. All repository documentation, code, comments, identifiers, and examples must be written in **English**.
2. If a change alters the `.md` DSL, CLI commands/flags, Admin API contract, logging/OTEL schema, or layer/scenario semantics, update the corresponding document in **`specs/` first** (plus `docs/usage.md`, `skills/mockway/SKILL.md`, `llms.txt`, and `examples/mocks/` as applicable so embedded binary docs stay in sync).
3. Keep commits focused by package/feature.
4. Never commit real credentials, tokens, or private internal hostnames in examples or tests.
