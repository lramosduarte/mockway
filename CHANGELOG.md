# Changelog

All notable changes to **mockway** are documented in this file.

## [0.4.0] - 2026-12-20

### Added
- **Multi-directory layered `--mocks` overlays**: repeat `--mocks` (or pass a path-list via `MOCKWAY_MOCKS_DIR` separated by `:` / `;`) across `serve`, `validate`, `list`, `export openapi`, and `export hurl` to compose base platform mocks with squad/service overrides (later directories override earlier ones by route `id`; duplicate IDs within the same directory remain validation errors). Multi-directory `--watch` hot-reload (`watcher.WatchDirs`) watches all local directories with unified debouncing.
- **Git Repository Sync (`internal/gitsync`)**: pure-Go (`github.com/go-git/go-git/v5`, `CGO_ENABLED=0` distroless-compatible) Git source synced as the base layer beneath local `--mocks` overlays and runtime overrides:
  - Supports public and private repositories via **HTTPS Token/Deploy Token** (`--git-token`, `--git-token-file`, `--git-username`) or **SSH Deploy Key** (`--git-ssh-key`, `--git-ssh-key-file`, `--git-ssh-passphrase`, `--git-ssh-known-hosts`, `--git-ssh-insecure-ignore-host-key`), plus `--git-ref`, `--git-path` (monorepo subdirectory), and `--git-cache-dir`.
  - Fast `ls-remote` change detection + shallow clone (`Depth: 1`) into atomic slot swaps, plus automatic **GitHub/GitLab HTTP Archive `.tar.gz` fallback with `ETag`/`304 Not Modified`** (supporting SHA-256 repositories) with zip-slip and 100 MB decompression guards.
  - Periodic polling (`--git-poll`), manual sync (`POST /_admin/git/sync` & `POST /_admin/reload`), and dedicated push webhook receiver (`POST /_admin/webhooks/git` with GitHub `X-Hub-Signature-256` HMAC, GitLab `X-Gitlab-Token`, and `--git-ref` branch filtering, independent of `--admin-token`).
  - `GET /_admin/status` exposes `mocks_dirs` and sanitized `git_sync` status; embedded Web UI shows a live `Git: <ref>@<sha>` badge and updates the reload button to `Sync & Reload`.
- **Documentation & Web UI UX upgrades**:
  - Dedicated cookbook [Mock Language Guide](./docs/mock-language.md), visual [Embedded Web UI Guide](./docs/web-ui.md) with real screenshots, [Examples Walkthrough](./examples/README.md), and Section 13 in [CLI, Admin API & Deployment Guide](./docs/usage.md) covering layered `--mocks`, Git Sync, and corporate Docker Compose.
  - Web UI starter templates in `+ New Route`, live Markdown preview (`POST /_admin/routes/preview-markdown`), offline `? DSL Help` drawer, `Copy curl`, pure-runtime onboarding card, and URL hash deep-links.
- **Benchmark suite (`internal/bench`)**: added CPU, memory, allocation, and parallel throughput benchmarks for route matching (50 & 500 routes), strict contract validation, JSON template rendering, layered store resolution, and full `DataPlane.ServeHTTP` pipelines.

### Performance
- **Layered `Store.Resolve` `RLock` fast-path**: switched hot-path resolution from exclusive `Mutex.Lock` + per-request `CloneRoute` to lock-scalable `RLock` with zero-allocation slice scanning (write-lock fallback only when evicting TTL-expired routes or decrementing `times`) — **39.3× faster** parallel store resolution (~602k ops/s).
- **Zero-allocation path matcher & cached regex/`when` compilation**: eliminated per-route `strings.Split` and premature map allocations in `matcher.matchPath` (0 B/op per non-matching route), cached compiled `*regexp.Regexp` in `matcher` and `validator`, and cached compiled `expr` `*Program`s (bounded `sync.Map`).
- **Eliminated per-request `os.Environ()` scan**: removed unconditional `currentEnvMap()` allocation from `DataPlane.ServeHTTP` (templates fall back to `os.Getenv`, `when` loads lazily only if referencing `env`).
- **O(1) Inspector ring buffer & idle zero-alloc broadcast**: skipped `json.Marshal` and locks when there are 0 SSE subscribers or no JSONL sink, and replaced slice shifting with a fixed circular ring buffer.
- **Faster JSON template rendering**: single-token fast-path, direct formatting for safe strings/primitives, and single `crypto/rand.Read` stack buffer for `random_id`.
- **Net end-to-end impact**: `DataPlane_SimpleMock_Parallel` **4.1× faster** (~191k req/s), `DataPlane_500Routes_StrictContract_Parallel` **15.7× faster** (~54k req/s) with **-87.9% memory allocations**, and static binary RSS of **~19.4 MB idle / ~28.5 MB peak** under 20k concurrent TCP requests.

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
