# Changelog

All notable changes to **mockway** are documented in this file.

## [0.3.0] - 2026-12-19

### Added
- **`## Request` contract validation (`internal/validator`)**: validate incoming `headers`, `query`, and dot-notation JSON `body` fields (`type`, `required`, `nullable`, `enum`, `default`, `min`/`max`, `min_length`/`max_length`, `pattern`, `format`: `uuid`, `email`, `uri`, `date`, `date-time`, `min_items`/`max_items`) with `warn` (default), `strict` (flat error JSON, configurable `error_status`, skips `## Chain`/`proxy`/`stream` and does not consume `times`), and `off` modes, plus `X-Mockway-Validation` header, `WARN` logs, and OTEL span attributes.
- **OpenAPI 3.x & Redoc importer (`internal/openapi`)**: `mockway import openapi` and `mockway import redoc` supporting local files and HTTP/HTTPS URLs, local `$ref` resolution, 3.0/3.1 normalization, realistic example synthesis, `## Request` + `## Response` generation, and optional `--with-error-scenarios` (`scenarios/error-<status>/`).
- **OpenAPI 3.1 exporter**: `mockway export openapi` CLI and `GET /_admin/export/openapi` endpoint (YAML/JSON) with `## Request` JSON Schema 2020-12 reconstruction and template-safe examples.
- **Hurl (`.hurl`) single-file importer & exporter (`internal/hurl`)**: `mockway import hurl` (`--mode chain` maps entry #1 to route + entries #2..N to `## Chain` with automatic `[Captures]` → `{{res.body.*}}`/`{{steps.<id>.body.*}}` rewriting; `--mode routes` creates standalone routes), `mockway export hurl`, `GET /_admin/export/hurl`, and one-click **Copy .hurl** in the Web UI.
- **Optional SQLite runtime persistence (`--state-db` / `MOCKWAY_STATE_DB`)**: pure-Go `modernc.org/sqlite` (`CGO_ENABLED=0`, WAL mode) persisting runtime routes/overrides (including `remaining_times` and absolute `expires_at`), runtime scenarios, active scenario, and runtime fallback proxy overrides across restarts, with monotonic revision guards and graceful shutdown drain.
- **Mocked SSE & WebSocket endpoints (`mode: sse` / `mode: ws` + `## Stream`)**: Data Plane streaming powered by stdlib SSE and pure-Go `github.com/coder/websocket`, supporting delays, `when` expressions, `loop`, `on_connect`, `on_message`, `echo`, `{{msg.*}}` templates, heartbeats, bounded Inspector transcripts, and graceful shutdown (`1001 Going Away`).
- **Runtime scenario upload**: `POST /_admin/scenarios` Markdown support (`text/markdown` and JSON `files`/`markdown`), `POST /_admin/scenarios/import` (`multipart/form-data` `.md`/`.zip` and raw `application/zip` with multi-scenario `scenarios/<name>/*.md` support), and **Upload .md / .zip** modal in the Web UI.
- **Embedded Web UI updates**: `sse`/`ws` mode filters and badges, contract validation badges and Inspector violation views, Stream Transcript rendering, collapsible Request Contract & Stream editors, Visual Flow Preview updates, SQLite indicator, and OpenAPI 3.1 download button.
- **Examples, Licensing & CI/CD**:
  - New strict-validated examples (`examples/mocks/default/payments/events-sse.md`, `examples/mocks/default/realtime/chat-ws.md`).
  - MIT `LICENSE` and `specs/07-planned-features.md` (`WIP — Under Review` proposal for Visual Scenario Request Graph & Flow Preview).
  - Build tag `//go:build integration` separating unit and integration suites.
  - Parallel GitHub Actions CI (`golangci-lint`, `gosec`, `unit-tests`, `integration-tests`, `build-and-validate`, `docker-build`) and automated GitHub Release + GHCR multi-arch Docker publishing (`release.yml`) + `install.sh`.

### Security
- Added `ReadHeaderTimeout: 10s` on Data Plane and Control Plane `http.Server` instances (`G112`).
- Added `http.MaxBytesReader` body capping on scenario multipart/ZIP uploads (`G120`).
- Hardened JSONL inspector log file permissions to `0600` (`G302`).
- Added `X-Content-Type-Options: nosniff` on Markdown/Hurl text export responses (`G705`).

## [0.2.0] - 2026-12-19

### Added
- Local file hot-reload watcher (`--watch`) using SHA-256 polling.
- Optional Admin API & Web UI authentication (`--admin-token` / `MOCKWAY_ADMIN_TOKEN`) with Bearer, header, and `HttpOnly` session cookie login/logout.
- Scenario ZIP bundle export (`GET /_admin/scenarios/:name/export?format=zip`).
- Partial chain replay starting from a specific step (`from_step` / `from_step_index` / `skip_delay`).

## [0.1.0] - 2026-12-19

### Added
- Initial MVP: layered Markdown mock server, async webhook chains, selective reverse proxy/bypass + Record → Mock, W3C OpenTelemetry tracing + structured `slog` logging + JSONL sink + live SSE Inspector, Admin API, and embedded zero-build browser Web UI.

## [0.0.0] - 2026-12-19

### Added
- Initial normative specifications (`specs/`), practical usage guide (`docs/usage.md`), and working mock examples (`examples/mocks/`).
