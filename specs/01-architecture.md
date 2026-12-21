# 01 — Architecture, CLI, Logging, OpenTelemetry, and Deployment

> Defines the high-level design of **mockway**, Data Plane vs Control Plane separation, Go package structure, **full observability/logging and OpenTelemetry (OTEL)**, CLI interface, container deployment, and incremental roadmap.

---

## 1. Overview and Design Principles

**mockway** is a single-binary **Go** runtime HTTP mock server combining:
- **Git-versioned Markdown mocks** (`default/` and `scenarios/`) loaded at startup;
- **Runtime overrides and new routes** managed via the Admin API or embedded browser UI;
- **Async webhook chains** (sequential HTTP callbacks with delays, authentication, and conditional branches);
- **Selective reverse proxy / bypass** (per route, per header, or global fallback, plus Record → Mock);
- **Complete observability** (structured `stdout` logs with `trace_id`/`span_id`, W3C Trace Context propagation, admin audit log, live SSE Inspector, optional JSONL file sink, and optional OTLP span export).

### Architectural Constraints
- **Single binary**: the Web UI is embedded via `//go:embed` — no desktop UI, no Node runtime in production.
- **API-first**: every UI capability is backed by the Admin API (`/_admin/*`).
- **Zero mandatory external dependencies**: starts with just a `mocks/` directory (or no directory at all in pure runtime mode). Optional persistence (`--state-db`), WebSocket mocking, and Git repository sync use pure-Go libraries (`modernc.org/sqlite`, `github.com/coder/websocket`, `github.com/go-git/go-git/v5`) to keep `CGO_ENABLED=0` static builds intact.
- **Graceful shutdown**: on `SIGINT`/`SIGTERM`, stops accepting new connections, drains in-flight HTTP requests, closes active SSE/WebSocket streams (sending WebSocket `1001 Going Away`), flushes optional SQLite state writes, and cancels/drains active webhook chains within `--shutdown-timeout` (default `10s`).

---

## 2. Data Plane vs Control Plane (Port Modes)

| Mode | Data Plane (Mock/Proxy Traffic) | Control Plane (Web UI + Admin API) | Best For |
| --- | --- | --- | --- |
| **Dual-port (default)** | `:4000` (`/*`) | `:4001` (`/` UI, `/_admin/*` API) | Local dev, Docker Compose, private VPC (zero path collision) |
| **Single-port (`--single-port`)** | `:8080` (`/*` except `/_mockway/*`) | `:8080/_mockway/` (UI) and `:8080/_mockway/api/*` (API) | PaaS, Cloud Run, Kubernetes Ingress exposing 1 HTTP port |

The single-port admin prefix is configurable via `--admin-prefix` (default `/_mockway`).

```text
                       ┌─────────────────────────────────────────────────┐
                       │                 mockway (Go binary)             │
                       │                                                 │
Client / App ──:4000──▶│  Data Plane ──▶ Matcher ──▶ Layered Store       │
                       │    (OTEL)           │             │             │
                       │                     │     ┌───────┴───────┐     │
                       │                     │     ▼               ▼     │
                       │                     │  Mock Resp      Rev Proxy │──▶ Upstream
                       │                     │     │               │     │    (+ traceparent)
                       │                     │     ▼               │     │
                       │                     │  Async Chain ──▶ Webhooks │    (+ traceparent)
                       │                     │     │               │     │
                       │                     ▼     ▼               ▼     │
                       │                  Logger (slog) + Event Bus      │
                       │                     │            │              │
                       │                     ▼            ▼              │
                       │               stdout / JSONL  Inspector + SSE   │
                       │                                  ▲              │
Browser / CI ──:4001──▶│  Embedded Web UI ──▶ Admin API ──┴──▶ Audit Log │
                       └─────────────────────────────────────────────────┘
```

---

## 3. Logging, Audit, and OpenTelemetry Observability

**mockway** logs **all operational activity** across two complementary layers fed by a central event/telemetry pipeline:

### 3.1 Structured Logs (`stdout` via `log/slog`)
Designed for local terminals (`--log-format text`) and log aggregation platforms in deployment (`--log-format json`, compatible with Loki, Datadog, CloudWatch, ELK).

| Category (`component`) | Level | Minimum Structured Fields |
| --- | --- | --- |
| **`traffic`** (Data Plane) | `INFO` | `trace_id`, `span_id`, `parent_span_id`, `event_id`, `request_id`, `method`, `path`, `query`, `status`, `latency_ms`, `mode` (`mock`/`proxy`/`bypass`/`unmatched`), `layer` (`runtime`/`scenario:<name>`/`default`/`fallback_proxy`/`none`), `route_id`, `scenario`, `upstream_url` (if proxy), `remote_addr`, `bytes_in`, `bytes_out` |
| **`chain`** (Webhooks) | `INFO` / `WARN` / `ERROR` | `trace_id`, `span_id`, `parent_span_id`, `chain_run_id`, `event_id`, `route_id`, `step_index`, `step_id`, `step_status` (`waiting_delay`/`running`/`succeeded`/`failed`/`skipped`/`cancelled`), `attempt`, `method`, `url`, `http_status`, `latency_ms`, `delay_ms`, `error` |
| **`audit`** (Admin API) | `INFO` | `trace_id`, `span_id`, `audit_id`, `action` (e.g., `route.created`, `route.overridden`, `route.mode_changed`, `route.reverted`, `route.deleted`, `route.expired`, `route.promoted`, `scenario.activated`, `scenario.deactivated`, `scenario.created`, `runtime.reset`, `config.fallback_updated`, `mocks.reloaded`), `target_id`, `actor` (IP / optional `X-Actor`), `summary` |
| **`loader`** (Boot / Watch) | `INFO` / `WARN` / `ERROR` | `mocks_dir`, `default_routes`, `scenarios_count`, `file`, `warnings`, `error` |
| **`lifecycle`** | `INFO` | `event` (`startup`/`shutdown`), `data_addr`, `admin_addr`, `single_port`, `otel_enabled`, `active_chains_drained` |

### 3.2 Detail Control, Redaction, and JSONL Persistence
- **Bodies in `stdout`**: disabled by default (`--log-bodies=false`) to keep container logs concise; when enabled (`--log-bodies=true` or `logging.include_bodies: true`), appends `req_body` and `res_body` capped at `inspector.max_body_bytes`.
- **Sensitive Header Redaction**: in `stdout` logs, headers listed in `logging.redact_headers` (default: `authorization`, `proxy-authorization`, `cookie`, `set-cookie`, `x-api-key`) are masked as `"[REDACTED]"`. Redaction **never** mutates actual HTTP traffic; it can be disabled locally via `--log-redact=false`.
- **Optional JSONL File Sink (`--log-file ./mockway-events.jsonl`)**: when set, appends every complete event (`traffic`, `chain`, `audit`) as a newline-delimited JSON record on disk (concurrency-safe), preserving full history beyond the in-memory ring buffer.

### 3.3 In-Memory Full-Payload Inspector + SSE
For interactive debugging, all events (including full headers, bodies, and step-by-step Chain timelines) are retained in an in-memory ring buffer and streamed live via `GET /_admin/events` and `GET /_admin/events/stream` (specified in [`04-chain-and-proxy.md`](./04-chain-and-proxy.md)).

### 3.4 Request Correlation (`X-Request-Id` / `event_id`)
- If an incoming request carries `X-Request-Id`, **mockway** preserves it as `request_id`; otherwise it generates a UUID/ULID.
- Data Plane responses include `X-Mockway-Event-Id: <event_id>`, `X-Mockway-Layer: <layer>`, and (when enabled) `X-Trace-Id: <trace_id>` for instant lookup in logs and the Inspector.

### 3.5 OpenTelemetry (OTEL) — W3C Trace Context, Spans, and OTLP Export

**mockway** is natively compatible with **OpenTelemetry** (`go.opentelemetry.io/otel`) and **W3C Trace Context / Baggage**:

1. **Always-on extraction & ID generation**:
   - Extracts `traceparent`, `tracestate`, and `baggage` on every incoming HTTP request (Data Plane and Control Plane) via official W3C propagators (`propagation.TraceContext` + `propagation.Baggage`).
   - If `traceparent` is absent, generates a valid W3C `trace_id` (32 lowercase hex) and `span_id` (16 lowercase hex).
   - Every `log/slog` record, Inspector event, and JSONL entry emitted within the request context automatically includes `trace_id` and `span_id` (plus `parent_span_id` when applicable).
2. **Forward propagation (Proxy & Chains)**:
   - **Proxy / Bypass**: opens a child client span (`mockway.proxy`, `SpanKindClient`) and injects updated `traceparent`, `tracestate`, and `baggage` headers into the upstream request.
   - **Chains (Webhooks)**: preserves `trace_id`, `tracestate`, and `baggage` from the triggering request, creating an async `mockway.chain` span (`SpanKindInternal`) and a child `mockway.chain.step` span (`SpanKindClient`) per step, injecting W3C headers into every outgoing webhook call. This preserves end-to-end distributed traces across async callbacks (`App → mockway → Step 1 → Webhook back to App`).
3. **Spans & Semantic Conventions**:
   - `mockway.http` (`SpanKindServer`): `http.request.method`, `url.path`, `http.response.status_code`, `mockway.mode`, `mockway.layer`, `mockway.route_id`, `mockway.scenario`, `mockway.event_id`.
   - `mockway.proxy` (`SpanKindClient`): `http.request.method`, `url.full`, `server.address`, `http.response.status_code`.
   - `mockway.chain` (`SpanKindInternal`): `mockway.chain_run_id`, `mockway.route_id`, `mockway.event_id`.
   - `mockway.chain.step` (`SpanKindClient`): `mockway.step.index`, `mockway.step.id`, `mockway.step.status`, `http.request.method`, `url.full`, `http.response.status_code`.
4. **Optional OTLP export**:
   - When `OTEL_EXPORTER_OTLP_ENDPOINT` (or `--otel-endpoint`) is set, exports spans via OTLP (`http/protobuf` default or `grpc`), honoring standard OTEL environment variables (`OTEL_SERVICE_NAME`, `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_TRACES_SAMPLER`).
   - When **no** OTLP collector is configured, the TracerProvider operates locally with zero network export — preserving **100% of W3C header propagation and `trace_id`/`span_id` log correlation**.

---

## 4. Go Package Layout

```text
mockway/
├── cmd/
│   └── mockway/
│       └── main.go              # CLI subcommands (serve, run, healthcheck, wait, validate, list, import, export, docs, skill, version), flags, wiring, graceful shutdown
├── docs_embed.go                # Root //go:embed FS bundling llms.txt, SKILL.md, docs, and Admin API spec into the binary
├── internal/
│   ├── docs/                    # Offline embedded docs catalog (`mockway docs`) & Agent Skill installer (`mockway skill`)
│   ├── domain/                  # Pure models (Route, Match, RequestSpec, Response, StreamSpec, ChainStep, Scenario, Event, AuditEvent, Config)
│   ├── parser/                  # .md parser & serializer ↔ domain.Route + _config.yaml loader
│   ├── validator/               # Runtime ## Request contract validator (strict/warn/off)
│   ├── openapi/                 # OpenAPI 3.x & Redoc importer + OpenAPI 3.1 exporter
│   ├── hurl/                    # Hurl (.hurl) importer & single-file exporter (with ## Chain mapping)
│   ├── template/                # {{...}} template engine + JSON-aware interpolation + helpers
│   ├── expr/                    # Safe compilation & evaluation of boolean `when` expressions
│   ├── store/                   # Thread-safe layered store (default, scenarios, runtime, TTL/times) + StateBackend hook
│   ├── state/                   # Optional pure-Go SQLite StateBackend (--state-db, modernc.org/sqlite)
│   ├── matcher/                 # Route matching (params, wildcards, headers/query/body_json/when) & tie-breaking
│   ├── proxy/                   # httputil.ReverseProxy, path rewrite, conditional bypass & traffic capture
│   ├── chain/                   # Async webhook executor, delays, retries, auth presets/HMAC & OTEL child spans
│   ├── inspector/               # Ring buffer (traffic, chain, audit), SSE pub/sub & optional JSONL sink
│   ├── logging/                 # log/slog setup, trace_id/span_id enrichment & header redaction
│   ├── telemetry/               # OTEL TracerProvider, W3C TraceContext/Baggage propagators & OTLP exporter
│   ├── server/                  # Data Plane HTTP handler (mock, proxy, validation, SSE & WebSocket streams, chain dispatch)
│   ├── admin/                   # Admin API handlers, OpenAPI export, SSE stream & audit recording
│   ├── watcher/                 # Optional file watcher (--watch) for local multi-dir hot-reload
│   ├── gitsync/                 # Optional pure-Go Git repository sync (--git-repo, HTTPS/SSH, polling, HTTP archive fallback)
│   └── ui/                      # Embedded HTML/CSS/JS assets via //go:embed
├── specs/                       # Normative specifications (this directory)
├── docs/                        # Practical user guide
├── skills/mockway/SKILL.md      # Open Agent Skill (also embedded in the binary via docs_embed.go)
├── examples/mocks/              # Working examples validated in CI
├── llms.txt                     # Curated AI documentation index (stable docs only)
├── AGENTS.md
└── README.md
```

---

## 5. CLI Interface and Environment Variables

### Subcommands

```bash
# 1. Start server (default dual-port mode)
mockway serve \
  --mocks ./mocks \
  --port 4000 \
  --admin-port 4001 \
  --watch

# 2. Start in single-port mode (ideal for containers / PaaS)
mockway serve \
  --mocks /app/mocks \
  --port 8080 \
  --single-port \
  --admin-prefix /_mockway \
  --log-format json

# 2b. Run a test command against an ephemeral mockway instance (one-shot CI/local)
mockway run \
  --mocks ./mocks \
  --scenario fraud-review \
  --dump-events-on-fail ./mockway-events.jsonl \
  -- go test ./e2e/...

# 2c. distroless-friendly readiness probes (for Docker HEALTHCHECK & CI)
mockway healthcheck --url http://127.0.0.1:4001/_admin/ready [--tcp 127.0.0.1:4000] [--timeout 2s]
mockway wait --url http://127.0.0.1:4001/_admin/ready [--tcp 127.0.0.1:4000] [--timeout 15s] [--interval 100ms]

# 3. Validate all .md files and _config.yaml (CI / pre-commit)
mockway validate --mocks ./mocks [--strict]

# 4. List discovered default routes and scenarios
mockway list --mocks ./mocks [--format table|json]

# 5. Import OpenAPI 3.x, Redoc HTML, or Hurl (.hurl) into Markdown mocks
mockway import openapi --input ./openapi.yaml --out ./mocks [--validate warn|strict|off] [--with-error-scenarios] [--overwrite] [--dry-run]
mockway import redoc --input ./docs.html --out ./mocks [--validate warn|strict|off] [--with-error-scenarios] [--overwrite] [--dry-run]
mockway import hurl --input ./flow.hurl --out ./mocks [--mode chain|routes] [--route-id my-flow] [--validate warn|strict|off] [--overwrite] [--dry-run]

# 6. Export Markdown mocks into an OpenAPI 3.1 document or a single Hurl (.hurl) file
mockway export openapi --mocks ./mocks [--out ./openapi.yaml] [--format yaml|json] [--include-scenarios] [--title "Mockway API"]
mockway export hurl --mocks ./mocks [--route <id>] [--out ./flow.hurl] [--base-url http://localhost:4000] [--scenario <name>]

# 7. Print offline embedded docs or install the AI Agent Skill (SKILL.md)
mockway docs [skill|dsl|cli|api|llms|all] [--list]
mockway skill [print]
mockway skill install [--target agents|claude|gemini|codex|cursor|all] [--global] [--dir .] [--out <path>] [--force] [--dry-run]
```

### Flags & Environment Variables (`serve`)

| CLI Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--mocks` | `MOCKWAY_MOCKS_DIR` | `""` | Path(s) to mocks sources: structured directory (`default/`, `scenarios/`, `_config.yaml`), flat directory of `.md` files, single `.md` file, or `.zip` bundle. Repeatable flag (`--mocks /base --mocks /squad`) or OS path-list separated env (`:`); later entries override earlier ones by route `id`. Empty = pure runtime mode. |
| `--scenario-file` | `MOCKWAY_SCENARIO_FILE` | `""` | Optional standalone scenario source(s) (`.md` file, flat directory of `.md` files, or `.zip` bundle; repeatable). Loads all contained scenario(s) into memory; auto-activates when a single scenario is loaded and `--scenario` is not set. |
| `--git-repo` | `MOCKWAY_GIT_REPO` | `""` | Optional Git repository URL (`https://...` or `git@...`) synced as the base mocks source (works with public and private repos, pure-Go in `distroless`). |
| `--git-ref` | `MOCKWAY_GIT_REF` | `""` | Optional Git branch or tag to track (empty = repository default branch). |
| `--git-path` | `MOCKWAY_GIT_PATH` | `""` | Optional subdirectory inside the Git repository containing `default/` and `scenarios/` (e.g., `mocks`). |
| `--git-cache-dir` | `MOCKWAY_GIT_CACHE_DIR` | `""` | Optional local cache directory for Git sync working tree (defaults to a managed temporary directory). |
| `--git-token` | `MOCKWAY_GIT_TOKEN` | `""` | Optional HTTPS token (PAT / Fine-Grained Token / GitLab Deploy Token) for private Git repositories. |
| `--git-token-file` | `MOCKWAY_GIT_TOKEN_FILE` | `""` | Optional path to a file containing the HTTPS Git token (for K8s Secrets / Vault). |
| `--git-username` | `MOCKWAY_GIT_USERNAME` | `x-access-token` | HTTPS username paired with `--git-token` (e.g., `oauth2` for GitLab). |
| `--git-ssh-key-file` | `MOCKWAY_GIT_SSH_KEY_FILE` | `""` | Optional path to an SSH private key (Deploy Key) for private `git@` repositories. |
| `--git-ssh-key` | `MOCKWAY_GIT_SSH_KEY` | `""` | Optional inline PEM SSH private key for private `git@` repositories. |
| `--git-ssh-passphrase` | `MOCKWAY_GIT_SSH_PASSPHRASE` | `""` | Optional passphrase for encrypted SSH private keys. |
| `--git-ssh-known-hosts` | `MOCKWAY_GIT_SSH_KNOWN_HOSTS` | `""` | Optional `known_hosts` file path for strict SSH host key verification. |
| `--git-ssh-insecure-ignore-host-key` | `MOCKWAY_GIT_SSH_INSECURE_IGNORE_HOST_KEY` | `false` | Skip SSH host key verification when `known_hosts` is not provided. |
| `--git-poll` | `MOCKWAY_GIT_POLL` | `0s` | Periodic remote check interval (e.g., `60s`; `0s` = sync at boot + manual/webhook only). |
| `--git-webhook-secret` | `MOCKWAY_GIT_WEBHOOK_SECRET` | `""` | Dedicated secret enabling `POST /_admin/webhooks/git` (GitHub `X-Hub-Signature-256`, GitLab `X-Gitlab-Token`, or `X-Webhook-Secret`). |
| `--state-db` | `MOCKWAY_STATE_DB` | `""` | Optional SQLite file path to persist runtime routes, runtime scenarios, active scenario, and runtime fallback proxy overrides across restarts. |
| `--host` | `MOCKWAY_HOST` | `0.0.0.0` | HTTP bind interface |
| `--port` | `MOCKWAY_PORT` | `4000` | Data Plane port (`0` = OS-assigned ephemeral port via `net.Listen`; unified port when `--single-port` is enabled) |
| `--admin-port` | `MOCKWAY_ADMIN_PORT` | `4001` | Control Plane port (`0` = OS-assigned ephemeral port; ignored when `--single-port` or `--no-admin` is enabled) |
| `--single-port` | `MOCKWAY_SINGLE_PORT` | `false` | Serve Data Plane + Web UI/Admin API on a single port |
| `--admin-prefix` | `MOCKWAY_ADMIN_PREFIX` | `/_mockway` | UI/Admin API URL prefix in single-port mode |
| `--admin-token` | `MOCKWAY_ADMIN_TOKEN` | `""` | Optional bearer/cookie token to protect the Admin API & Web UI |
| `--no-ui` | `MOCKWAY_NO_UI` | `false` | Disable the embedded Web UI (`404` on UI routes) while keeping the Admin API active |
| `--no-admin` | `MOCKWAY_NO_ADMIN` | `false` | Disable the entire Control Plane (implies `--no-ui`; does not bind `--admin-port` or reserve `--admin-prefix`) |
| `--ephemeral` / `--ci` | `MOCKWAY_EPHEMERAL` | `false` | Operational CI/ephemeral profile: defaults to `--no-ui`, `--log-level warn`, `--watch=false`, and in-memory state (never alters scenario semantics such as delays or contract validation) |
| `--addr-file` | `MOCKWAY_ADDR_FILE` | `""` | Optional file path where bound addresses (`data_addr`, `data_url`, `admin_addr`, `admin_url`, `health_url`, `ready_url`) are written atomically as JSON once `net.Listen` succeeds (removed on clean shutdown) |
| `--scenario` | `MOCKWAY_SCENARIO` | `""` | Global scenario activated at boot |
| `--fallback-proxy` | `MOCKWAY_FALLBACK_PROXY` | `""` | Enables and sets global fallback proxy URL (overrides `_config.yaml`) |
| `--watch` | `MOCKWAY_WATCH` | `false` | Watch `.md` files and hot-reload changes automatically |
| `--log-level` | `MOCKWAY_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `--log-format` | `MOCKWAY_LOG_FORMAT` | `text` | `text` or `json` |
| `--log-bodies` | `MOCKWAY_LOG_BODIES` | `false` | Include request/response bodies in `stdout` logs |
| `--log-redact` | `MOCKWAY_LOG_REDACT` | `true` | Redact sensitive headers in `stdout` logs |
| `--log-file` | `MOCKWAY_LOG_FILE` | `""` | Optional file path to persist all events as JSONL |
| `--otel-endpoint` | `OTEL_EXPORTER_OTLP_ENDPOINT` | `""` | Optional OTLP collector endpoint (empty = W3C propagation & trace IDs in logs without span export) |
| `--otel-protocol` | `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | OTLP protocol (`http/protobuf` or `grpc`) |
| `--otel-service-name` | `OTEL_SERVICE_NAME` | `mockway` | OTEL `service.name` resource attribute |
| `--shutdown-timeout` | `MOCKWAY_SHUTDOWN_TIMEOUT` | `10s` | Maximum graceful shutdown drain timeout |

---

## 6. Container Deployment (Example)

```dockerfile
# Build single binary
FROM golang:1.24-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/mockway ./cmd/mockway

# Minimal final image
FROM gcr.io/distroless/static-debian12
COPY --from=builder /out/mockway /usr/local/bin/mockway
ENTRYPOINT ["/usr/local/bin/mockway"]
CMD ["serve"]
```

Packaging a service repository's own `mocks/` directory for QA/staging:

```dockerfile
FROM mockway:latest
COPY ./mocks /mocks
ENV MOCKWAY_MOCKS_DIR=/mocks
ENV MOCKWAY_PORT=8080
ENV MOCKWAY_SINGLE_PORT=true
ENV MOCKWAY_LOG_FORMAT=json
ENV OTEL_SERVICE_NAME=payments-mock
EXPOSE 8080
```

---

## 7. Incremental Roadmap

### Phase 1 — Core MVP (`v0.1`)
- [x] `internal/domain`, `internal/parser` (`.md` + `_config.yaml`), and `mockway validate` / `mockway list`.
- [x] `internal/template` (variables, helpers, JSON-aware mode) + `internal/expr` (safe boolean `when`).
- [x] `internal/store` + `internal/matcher` (layers, tie-breaking, `times`, `ttl`, global & per-request scenarios).
- [x] `internal/proxy` (per-route, header bypass, global fallback) + `internal/server` (Data Plane).
- [x] `internal/chain` (sequential steps, delays, `when`, retries, `bearer`/`basic`/`api-key`/`hmac-sha256`/`preset`).
- [x] `internal/logging` (`slog` + `trace_id`/`span_id` + redaction) + `internal/telemetry` (OTEL W3C TraceContext/Baggage + optional OTLP) + `internal/inspector` (ring buffer, SSE, audit, optional JSONL).
- [x] `internal/admin` (complete Admin API) + `internal/ui` (embedded Web UI with Routes, Form/Markdown Editor, Visual Flow Diagram, Scenarios, and Live Inspector).

### Phase 2 — Ergonomics & Shared Environments (`v0.2`)
- [x] `internal/watcher` (`--watch` local hot-reload).
- [x] Optional Admin API/UI authentication (`--admin-token`).
- [x] Zip/bundle Markdown export for full scenarios.
- [x] Partial chain replay (starting from a specific step).

### Phase 3 — Contract Validation, OpenAPI/Redoc & Extensions (`v0.3`)
- [x] `## Request` contract validation (`type`, `required`, `min`/`max`, `min_length`/`max_length`, `enum`, `format`, `pattern`) with `strict`, `warn`, and `off` runtime modes.
- [x] OpenAPI 3.x & Redoc importer (`mockway import openapi` / `mockway import redoc`) generating `default/` `.md` routes (including `## Request` schemas and `## Response` examples) and optional error `scenarios/`.
- [x] OpenAPI 3.1 exporter (`mockway export openapi` and `GET /_admin/export/openapi`) generating specs directly from `mocks/` for Redoc/Swagger viewing.
- [x] Hurl (`.hurl`) single-file importer & exporter (`mockway import hurl`, `mockway export hurl`, and `GET /_admin/export/hurl`) preserving request contracts, captures, and sequential `## Chain` steps.
- [x] Optional SQLite persistence for runtime state (`--state-db`).
- [x] Mocked SSE / WebSocket endpoints on the Data Plane.
- [x] Runtime scenario upload/import via Admin API (`POST /_admin/scenarios` Markdown + `POST /_admin/scenarios/import` `.md`/`.zip`) and embedded Web UI.

### Next Planned Features (`WIP — Under Review`)
Instead of numbered phases, upcoming capabilities are tracked as standalone design proposals in [`07-planned-features.md`](./07-planned-features.md):
- [ ] **Visual Scenario Request Graph & Flow Preview** (`WIP — Under Review`) — scenario-wide & effective topology graph (Mermaid / interactive SVG) showing overrides, `## Request` gates, `proxy`/`sse`/`ws`, and `## Chain` branches.
- [x] **Ephemeral, Local Testing & CI Execution Mode** (`v0.5`) — `--no-ui`/`--no-admin`, `net.Listen` + `--port 0`/`--addr-file`, `mockway run`, `distroless`-friendly `healthcheck`/`wait` + `/_admin/health` & `/_admin/ready`, flat/single-file/ZIP fixture & `--scenario-file` loading, race-free `POST /_admin/chains/wait`, and `--ephemeral`/`--ci` operational defaults.
- [x] **AI Agent Discoverability — `llms.txt` Index** (`v0.6`) — curated [`llms.txt`](../llms.txt) at the repository root indexing stable DSL, CLI, and Admin API documentation (explicitly excluding WIP specs) for web-enabled agents, Context7, and IDE `@Docs`.
- [x] **AI Agent Discoverability — Agent Skill (`SKILL.md`) & Embedded Offline Docs (`mockway docs` / `mockway skill`)** (`v0.6`) — open Agent Skills package ([`skills/mockway/SKILL.md`](../skills/mockway/SKILL.md)) embedded into the Go binary via `//go:embed` (`docs_embed.go` + `internal/docs`), exposing offline version-matched `mockway docs` and `mockway skill` CLI commands advertised in `mockway --help`.
- [ ] **AI Agent Runtime Control — MCP Server (`mockway mcp`)** (`Deferred — Future Next Step`) — optional stdio Model Context Protocol server wrapping the Admin API (`/_admin/*`) for live route overrides, scenario switching, Inspector debugging, chain replay, and Record → Mock on local or remote instances (deferred; not scheduled for immediate implementation).
