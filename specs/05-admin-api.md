# 05 — Admin API Contract (`/_admin/*`)

> Defines all Control Plane HTTP endpoints of **mockway**, their JSON and Markdown payloads, status codes, and error conventions. The embedded Web UI (`06-web-ui.md`) consumes exclusively this API.

---

## 1. General Conventions

- **Base URL**:
  - Dual-port mode (default): `http://<host>:4001/_admin`
  - Single-port mode (`--single-port`): `http://<host>:<port><admin-prefix>/api` (default `/_mockway/api`)
- **Default `Content-Type`**: `application/json; charset=utf-8`.
- **Markdown input**: `POST /_admin/routes` and `PUT /_admin/routes/:id` accept both `application/json` and `text/markdown` (following `03-markdown-dsl.md`).
- **Audit logging**: every mutating call (`POST`, `PUT`, `PATCH`, `DELETE`) automatically writes a structured `slog` record (`component=audit`) and publishes an `audit` event to the Inspector. Callers may pass an optional `X-Actor: <identity>` header (e.g., developer name or CI job ID).
- **Standard Error Envelope**:

```json
{
  "error": {
    "code": "validation_error",
    "message": "match.path must start with '/'",
    "details": [
      { "field": "match.path", "message": "invalid value 'v1/users'" }
    ]
  }
}
```

| HTTP Status | Typical `error.code` | When Returned |
| --- | --- | --- |
| `400` | `invalid_payload` / `validation_error` | Malformed JSON/Markdown or validation rule violation |
| `401` | `unauthorized` | Missing or invalid token when `--admin-token` is enabled |
| `404` | `not_found` | Route, scenario, event, or chain run does not exist |
| `409` | `conflict` | Invalid state transition (e.g., attempting to delete a disk scenario) |
| `500` | `internal_error` | Unexpected internal error |

### Authentication (`--admin-token` / `MOCKWAY_ADMIN_TOKEN`)
When `--admin-token` is non-empty, all Admin API endpoints require authentication (validated in constant time) via any of:
1. `Authorization: Bearer <token>` header (recommended for API/CI clients)
2. `X-Admin-Token: <token>` header
3. `HttpOnly; SameSite=Strict` session cookie (`mockway_admin_token`), obtained via `POST /_admin/auth/login` (used automatically by the embedded Web UI, SSE stream, and browser `.zip` downloads)
4. Query parameter `?token=<token>` on `GET /_admin/events/stream` (for non-cookie SSE clients)

Unauthenticated requests receive `401 Unauthorized` with `WWW-Authenticate: Bearer` and the standard `unauthorized` error envelope.

The probe endpoints `GET /_admin/health` and `GET /_admin/ready` are intentionally **unauthenticated** so container orchestrators, CI services, and `mockway healthcheck` / `mockway wait` can check liveness and readiness without holding the admin token.

#### `POST /_admin/auth/login`
Validates `{"token": "..."}` against the configured admin token and sets an `HttpOnly; SameSite=Strict` cookie scoped to the Admin API prefix. Returns `200 OK` (`{"authenticated": true}`) or `401 Unauthorized`.

#### `POST /_admin/auth/logout`
Clears the `mockway_admin_token` cookie and returns `200 OK` (`{"authenticated": false}`).

---

## 2. Status, Probes, Configuration, and Global Controls

### `GET /_admin/health` (Unauthenticated Liveness Probe)
Returns `200 OK` whenever the Control Plane HTTP listener is alive (does not require `--admin-token`).

**Response `200 OK`:**
```json
{
  "status": "ok",
  "version": "0.6.0"
}
```

### `GET /_admin/ready` (Unauthenticated Readiness Probe)
Returns `200 OK` once mocks and any initial scenario are loaded and the server is accepting traffic. Immediately transitions to `503 Service Unavailable` when graceful shutdown (`SIGINT`/`SIGTERM`) begins. Does not require `--admin-token`.

**Response `200 OK`:**
```json
{
  "status": "ready",
  "version": "0.6.0",
  "active_scenario": "fraud-review"
}
```

**Response `503 Service Unavailable` (during shutdown drain):**
```json
{
  "status": "shutting_down",
  "version": "0.6.0"
}
```

### `GET /_admin/status`
Returns an operational summary of the running server.

**Response `200 OK`:**
```json
{
  "version": "0.6.0",
  "uptime_seconds": 1432,
  "mocks_dir": "./examples/mocks",
  "mocks_dirs": ["./examples/mocks"],
  "auth_enabled": false,
  "git_sync": {
    "enabled": false,
    "repo": "",
    "ref": "",
    "sub_path": "",
    "commit": "",
    "transport": "",
    "last_synced_at": null,
    "last_error": ""
  },
  "state_db": {
    "enabled": false,
    "path": ""
  },
  "active_scenario": "",
  "routes": {
    "default": 4,
    "scenario": 0,
    "overridden": 1,
    "runtime": 1,
    "total_effective": 5
  },
  "scenarios_count": 3,
  "fallback_proxy": {
    "enabled": false,
    "target": "https://api-dev.example.local"
  },
  "inspector": {
    "events_stored": 47,
    "max_events": 500,
    "active_chains": 1
  }
}
```

### `PATCH /_admin/config/fallback-proxy`
Enables, disables, or updates the global fallback proxy target at runtime.

**Request:**
```json
{
  "enabled": true,
  "target": "https://api-dev.example.local",
  "preserve_host": false,
  "timeout": "15s"
}
```
**Response:** `200 OK` with updated configuration. Emits audit event `config.fallback_updated`.

### `POST /_admin/runtime/reset`
Clears **all** routes and overrides in the Runtime layer (leaving `default/`, disk `scenarios/`, and optionally runtime scenarios intact).

**Request (optional):**
```json
{
  "deactivate_scenario": true,
  "include_runtime_scenarios": false
}
```
**Response `200 OK`:**
```json
{
  "removed_routes": 2,
  "scenario_deactivated": true
}
```

### `POST /_admin/reload`
Atomically syncs `--git-repo` (if enabled) and reloads `_config.yaml`, `default/`, and `scenarios/` across all configured mock directories. If any file fails validation, the previous valid snapshot remains active and the endpoint returns `400` with per-file diagnostics.

### `POST /_admin/git/sync`
Protected by `--admin-token` (when enabled). Explicitly triggers a Git repository sync + atomic store reload and returns sync metadata (`changed`, `commit`, `default_routes`, `scenarios`).

### `POST /_admin/webhooks/git`
Push webhook endpoint for GitHub / GitLab instant sync. Authenticated via its dedicated `--git-webhook-secret` (independent of `--admin-token`) using `X-Hub-Signature-256` (GitHub HMAC-SHA256), `X-Gitlab-Token` (GitLab), or `X-Webhook-Secret`. Returns `404` when `--git-webhook-secret` is not configured, `401` on invalid signature, and `200 OK` (either `{"ignored": true}` on branch mismatch or `{"synced": true, ...}`).

**Response `200 OK`:**
```json
{
  "reloaded": true,
  "default_routes": 4,
  "scenarios": ["insufficient-funds", "gateway-outage", "fraud-review"],
  "warnings": []
}
```

---

## 3. Routes (Mocks & Proxies)

### `GET /_admin/routes`
Lists all effective routes.

**Optional query params:**
- `layer`: `default` | `scenario` | `overridden` | `runtime`
- `mode`: `mock` | `proxy` | `off` | `sse` | `ws`
- `tag`: filter by tag
- `q`: substring search across `id`, `name`, and `match.path`

**Response `200 OK`:**
```json
{
  "active_scenario": "",
  "routes": [
    {
      "id": "payments-create",
      "name": "Create payment (happy path + webhook)",
      "layer": "default",
      "mode": "mock",
      "priority": 0,
      "tags": ["payments", "webhooks"],
      "match": {
        "method": "POST",
        "path": "/v1/payments/:merchantId",
        "headers": { "x-api-key": "*" },
        "when": ""
      },
      "response_status": 202,
      "has_request_contract": true,
      "validate_mode": "warn",
      "has_stream": false,
      "has_chain": true,
      "chain_steps": 2,
      "has_proxy": true,
      "remaining_times": 0,
      "expires_at": null,
      "source_file": "default/payments/create.md"
    }
  ]
}
```

### `GET /_admin/routes/:id`
Returns the full route definition (including `request`, `response`, `stream`, `chain`, `proxy`, `description`, serialized `markdown`, and — when `layer == "overridden"` — the underlying `original` route).

### `POST /_admin/routes`
Creates a route in the **Runtime** layer (or overrides an existing `default`/scenario route with the same `id`).

- **With `Content-Type: application/json`:**
```json
{
  "id": "refund-runtime",
  "name": "Quick refund",
  "mode": "mock",
  "priority": 0,
  "times": 0,
  "ttl": "1h",
  "tags": ["refunds"],
  "match": {
    "method": "POST",
    "path": "/v1/refunds",
    "headers": { "x-api-key": "*" },
    "when": "req.body.amount > 0"
  },
  "response": {
    "status": 202,
    "delay": "100ms",
    "headers": { "content-type": "application/json" },
    "body_type": "json",
    "body": "{\"refund_id\":\"ref_{{random_id}}\",\"status\":\"PROCESSING\"}"
  },
  "chain": [
    {
      "id": "notify",
      "name": "Notify refund completed",
      "delay": "1s",
      "method": "POST",
      "url": "{{req.body.callback_url}}",
      "auth": { "type": "preset", "name": "default_webhook" },
      "body_type": "json",
      "body": "{\"event\":\"refund.completed\",\"refund_id\":\"{{res.body.refund_id}}\"}"
    }
  ]
}
```
> **Ergonomic shortcut**: if `response.body` (or `chain[].body`) is supplied as a **JSON object or array** rather than an escaped string, the server automatically serializes it to a JSON string and sets `body_type: "json"`.

- **With `Content-Type: text/markdown`**: submits a raw `.md` document following `03-markdown-dsl.md`.

**Response:** `201 Created` (or `200 OK` if overriding an existing route) with the full route object.

### `PUT /_admin/routes/:id`
Updates or creates a Runtime override specifically for `:id` (accepts `application/json` or `text/markdown`).

### `PATCH /_admin/routes/:id/mode`
Quickly toggles a route's execution mode at runtime (`mock`, `proxy`, `off`, `sse`, or `ws`; if the route is `default`, creates a minimal Runtime override changing only `mode` and optionally `proxy.target`).

**Request:**
```json
{
  "mode": "proxy",
  "proxy_target": "https://api-dev.customers.local"
}
```
**Response:** `200 OK` with updated route.

### `POST /_admin/routes/:id/revert`
Removes the Runtime override for a route defined in `default/` or the active scenario, restoring the underlying definition.
- Returns `200 OK` with the restored route (or `404` if no Runtime override exists).

### `DELETE /_admin/routes/:id`
Removes `:id` from the Runtime layer.
- For `layer: "runtime"` routes, removes the route (`200 OK`).
- For `layer: "overridden"` routes, behaves like `revert` (`200 OK`, with `"reverted_to": "default"`).
- For untouched disk routes, returns `409 Conflict` advising `PATCH /:id/mode` with `{"mode": "off"}`.

### `GET /_admin/routes/:id/export`
Returns the route serialized as **Markdown** (`Content-Type: text/markdown; charset=utf-8`), ready to commit into `mocks/default/` or `mocks/scenarios/`.

### `POST /_admin/routes/preview-markdown`
Converts a route JSON payload into canonical **Markdown** (`{"markdown": "...", "errors": [...], "warnings": [...]}`) without mutating runtime state — used by the Web UI to keep the Form and Raw Markdown tabs synchronized.

### `POST /_admin/routes/:id/trigger-chain`
Manually triggers the `Chain` of route `:id` without invoking the Data Plane.

**Request (optional):**
```json
{
  "req": {
    "params": { "merchantId": "merchant-42" },
    "headers": { "x-api-key": "dev-key" },
    "body": { "amount": 25000, "callback_url": "http://localhost:8080/webhooks" }
  },
  "res": {
    "status": 202,
    "body": { "payment_id": "pay_manual_123" }
  }
}
```
**Response `202 Accepted`:**
```json
{
  "chain_run_id": "chn_01JXYZ9C00112233",
  "route_id": "payments-create",
  "status": "running"
}
```

---

## 4. Scenarios

### `GET /_admin/scenarios`
Lists all available scenarios (disk and runtime).

**Response `200 OK`:**
```json
{
  "active": "insufficient-funds",
  "scenarios": [
    {
      "name": "insufficient-funds",
      "source": "disk",
      "active": true,
      "routes_count": 1,
      "route_ids": ["payments-create"]
    },
    {
      "name": "installment-12x-bug",
      "source": "runtime",
      "active": false,
      "routes_count": 2,
      "route_ids": ["payments-create", "payments-get"]
    }
  ]
}
```

### `GET /_admin/scenarios/:name`
Returns details and routes belonging to scenario `:name`.

### `POST /_admin/scenarios`
Creates a runtime scenario by snapshotting the current Runtime layer, supplying explicit JSON routes, supplying Markdown files (`files: {"a.md": "---\n..."}` or `markdown: "---\n..."`), or posting `Content-Type: text/markdown` directly with `?name=<scenario>`.

**Request (snapshot current overrides):**
```json
{
  "name": "installment-12x-bug",
  "from_runtime": true,
  "clear_runtime": false
}
```
**Request (inline Markdown files):**
```json
{
  "name": "checkout-timeout",
  "files": {
    "create.md": "---\nid: payments-create\nmatch:\n  method: POST\n  path: /v1/payments/:merchantId\n---\n## Response\n```yaml\nstatus: 504\n```"
  }
}
```
**Response:** `201 Created`.

### `POST /_admin/scenarios/import`
Imports one or more runtime scenarios directly from uploaded `.md` route files or a `.zip` bundle (symmetrical to `GET /_admin/scenarios/:name/export?format=zip`).

- **`Content-Type: multipart/form-data`**: accepts `files` (or `file`) containing one or more `.md` or `.zip` files, plus optional form fields `name` (scenario name override) and `activate=true`.
- **`Content-Type: application/zip`**: accepts a raw `.zip` archive directly (with optional `?name=<scenario>&activate=true`).
- Archives structured as `scenarios/<scenario-name>/*.md` automatically import all contained scenarios in one atomic request (validated before mutating state).

**Response `201 Created`:**
```json
{
  "imported": [
    {
      "name": "checkout-timeout",
      "source": "runtime",
      "routes_count": 2,
      "route_ids": ["payments-create", "payments-get"]
    }
  ],
  "active": ""
}
```

### `POST /_admin/scenarios/:name/activate`
Activates scenario `:name` globally. Returns `200 OK` (or `404` if not found).

### `POST /_admin/scenarios/deactivate`
Deactivates the global scenario (returns to `default`). Returns `200 OK`.

### `DELETE /_admin/scenarios/:name`
Deletes a runtime scenario (`source: "runtime"`). Returns `409 Conflict` for disk scenarios.

### `GET /_admin/scenarios/:name/export`
Exports all routes in the scenario as Markdown.

- **Default (`format=json` or omitted):** returns JSON (`{"scenario": "...", "files": {"create-payment.md": "---\n..."}}`).
- **ZIP bundle (`?format=zip` or `Accept: application/zip`):** returns `Content-Type: application/zip` with `Content-Disposition: attachment; filename="<name>.zip"` containing `scenarios/<name>/<file>.md` files ready to extract directly into a repository `mocks/` folder.

### `GET /_admin/export/openapi`
Exports the current routes (defaults + optional scenarios) as an **OpenAPI 3.1.0** specification ready for Redoc or Swagger UI.

**Optional query params:**
- `format`: `yaml` (default) | `json`
- `include_scenarios`: `true` | `false` (default `true`)
- `scenario`: export a specific scenario name (optional)
- `title`: OpenAPI `info.title` override (optional)

**Response `200 OK`:**
- `Content-Type: application/yaml; charset=utf-8` (or `application/json; charset=utf-8` when `format=json`).

### `GET /_admin/export/hurl`
Exports a single route (or all active effective routes) into a single **Hurl (`.hurl`)** file, including `## Request` sample payloads, response expectations, automatic `[Captures]`, and sequential `## Chain` entries.

**Optional query params:**
- `route`: export a single route ID (optional; omits to export all non-`off` routes)
- `base_url`: base URL used for Data Plane requests (default `http://localhost:4000`, or `{{base_url}}` when omitted)
- `scenario`: export routes from a specific scenario (optional)
- `include_chains`: `true` (default) | `false`

**Response `200 OK`:**
- `Content-Type: text/plain; charset=utf-8` with `Content-Disposition: attachment; filename="<name>.hurl"`.

---

## 5. Inspector, Events, Audit Logs, and Chains

### `GET /_admin/events`
Lists events stored in the ring buffer (newest first).

**Optional query params:**
- `type`: `traffic` | `audit` (empty returns both)
- `method`: `GET`, `POST`, ...
- `path`: path substring
- `layer`: `default` | `scenario` | `runtime` | `fallback_proxy` | `none`
- `mode`: `mock` | `proxy` | `bypass` | `unmatched`
- `route_id`: filter by route ID
- `trace_id`: filter by OTEL `trace_id` (returns all correlated events for that trace)
- `status`: exact status code or class (`2xx`, `4xx`, `5xx`)
- `limit`: max items returned (default `100`)

**Response `200 OK`:**
```json
{
  "total": 47,
  "events": [ /* event objects matching schemas in 04-chain-and-proxy.md */ ]
}
```

### `GET /_admin/events/:eventId`
Returns the full event detail (including the attached `chain_run` object if a chain was triggered).

### `GET /_admin/events/stream`
Live **SSE** stream (`text/event-stream`) with optional `?types=traffic,chain,audit` filter.

### `DELETE /_admin/events`
Clears the in-memory Inspector ring buffer (does not truncate any `--log-file` on disk).

### `POST /_admin/events/:eventId/promote`
Converts a captured `traffic` event (Record → Mock) into a new Runtime mock route.

**Request (optional — defaults are inferred from the event):**
```json
{
  "id": "customers-recorded",
  "name": "Recorded customer from proxy",
  "path": "/v1/customers/:customerId",
  "tags": ["recorded"]
}
```
**Response `201 Created`:** returns the created Runtime route.

### `GET /_admin/chains/:runId`
Returns the full state and step-by-step history of a `ChainRun`.

### `POST /_admin/chains/:runId/replay`
Replays a prior `ChainRun` using its original captured `req` and `res` context. Supports both full replay (empty body) and partial replay starting from a specific step (reusing prior step outputs from `:runId`).

**Request (optional):**
```json
{
  "from_step": "notify",
  "from_step_index": 2,
  "skip_delay": false
}
```
- `from_step`: step `id` (or 1-based index string) to start from.
- `from_step_index`: 1-based step index to start from (alternative to `from_step`).
- `skip_delay`: when `true`, skips configured delays on replayed steps.

**Response `202 Accepted`:**
```json
{
  "chain_run_id": "chn_01JXYZ9C00112233",
  "replayed_from": "chn_01JXYZ9A5Z6Y7X8W",
  "replayed_from_step": "notify",
  "route_id": "payments-create",
  "status": "running"
}
```

### `POST /_admin/chains/wait`
Blocks until active asynchronous webhook chains complete (or `timeout` expires). Useful in automated tests and CI scripts to assert webhook side effects deterministically without arbitrary sleeps.

**Optional query parameters or JSON body:**
- `timeout`: Go duration string (default `10s`, maximum `5m`)
- `chain_id`: wait for a specific `ChainRun` ID to complete
- `event_id`: wait for all active chains triggered by a specific `event_id` to complete
- When neither `chain_id` nor `event_id` is specified, waits until all active chains drain to zero.

**Response `200 OK` (all targeted chains drained):**
```json
{
  "drained": true,
  "active_chains": 0,
  "elapsed_ms": 412
}
```

**Response `408 Request Timeout` (timeout expired before completion):**
```json
{
  "drained": false,
  "active_chains": 1,
  "elapsed_ms": 5000
}
```
