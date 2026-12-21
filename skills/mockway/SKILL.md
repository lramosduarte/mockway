---
name: mockway
description: >-
  Author, validate, run, and control HTTP mocks, scenarios, request contract
  validations, async webhook chains, reverse proxies, SSE/WebSocket streams,
  and OpenAPI/Redoc/Hurl imports using mockway. Use whenever working with
  mockway .md mock files, mocks/ directories, mockway CLI commands (serve, run,
  validate, list, import, export, healthcheck, wait), or the mockway Admin API
  (/_admin/*).
---

# mockway — Operational Guide for AI Agents

Use this skill whenever creating or editing `mockway` `.md` mock routes, scenarios, `_config.yaml`, running tests against `mockway`, or calling the `mockway` Admin API.

For deeper offline reference directly from the installed binary, run:
- `mockway docs dsl` — full `.md` Mock Language Cookbook & Cheat Sheet
- `mockway docs cli` — CLI, Admin API, CI/ephemeral runner, Git sync & deployment guide
- `mockway docs api` — complete `/_admin/*` HTTP contract

---

## 1. Golden Rules

1. **Always validate after writing or editing mocks:**
   ```bash
   mockway validate --mocks <path> --strict
   ```
   Never assume a `.md` file is valid without running `validate`.
2. **Use `mockway run` for automated tests and CI** instead of backgrounding `mockway serve &` with `sleep` loops:
   ```bash
   mockway run --mocks ./mocks --scenario <name> --dump-events-on-fail ./events.jsonl -- <test-cmd>
   ```
   `mockway run` pre-binds ephemeral ports via `net.Listen` (zero startup race), injects `MOCKWAY_URL`, `MOCKWAY_PORT`, `MOCKWAY_ADMIN_URL`, and `MOCKWAY_ADMIN_PORT`, and forwards the exact exit code.
3. **Inspect existing routes in JSON** before adding/overriding:
   ```bash
   mockway list --mocks <path> --format json
   ```
4. **Never edit `default/` or `scenarios/` on disk for temporary test failures** — use runtime overrides (`times`/`ttl`) via Admin API or a dedicated scenario file (`--scenario-file`).
5. **Files starting with `_` or `.`** (like `_README.md`) are ignored by the loader; only `_config.yaml` is special.

---

## 2. Directory Layout & Precedence

### Supported `--mocks` Sources
- **Structured directory**: `mocks/default/**/*.md`, `mocks/scenarios/<name>/**/*.md`, optional `mocks/_config.yaml`.
- **Flat directory** of `.md` files (no `default/` or `scenarios/` subdirs) → loaded as `default`.
- **Single `.md` file** or **`.zip` bundle** → auto-detected.
- **Layered overlays**: pass `--mocks` multiple times (`--mocks /platform --mocks /squad`) — later entries override earlier ones by route `id`. Duplicate `id`s inside the *same* directory/scenario are a validation error.

### Layer Precedence (Highest → Lowest)
1. **Runtime override / runtime route** (Admin API / Web UI; supports `times` and `ttl`)
2. **Per-request scenario** via header `X-Mock-Scenario: <name>` (use `X-Mock-Scenario: default` to force defaults)
3. **Global active scenario** (`--scenario`, `--scenario-file`, or `POST /_admin/scenarios/:name/activate`)
4. **Repository `default/`**
5. **Global fallback proxy** (if enabled) → otherwise `404`

### Tie-Breaking Within the Same Layer
1. Higher explicit `priority` (default `0`)
2. Path specificity: exact segment > `:param` > `*` trailing wildcard
3. Higher count of extra matchers (`headers`, `query`, `body_json`, `when`)
4. Most recently updated runtime route / alphabetical `id`

---

## 3. Writing `.md` Mock Files

Every route is a Markdown file with YAML frontmatter and optional sections: `## Request`, `## Response`, `## Stream`, and `## Chain`.

### Full Example (Validation + Templated Response + Async Webhook Chain)

````markdown
---
id: orders-create
name: Create order
priority: 10
tags: [orders]
mode: mock                       # mock (default) | proxy | sse | ws | off
match:
  method: POST                   # GET | POST | PUT | PATCH | DELETE | OPTIONS | HEAD | *
  path: /v1/orders/:customerId   # supports :param and trailing *
  headers:
    x-api-key: "*"               # "*" = required non-empty; "!val" = negated; "~/regex/" = Go RE2
  query:
    currency: "*"
  body_json:                     # dot-notation exact/matcher checks on JSON body
    type: "instant"
  when: 'req.body.amount > 0'    # boolean expr (NO {{ }} inside when!)
---

Optional human-readable Markdown description shown in the Web UI.

## Request
```yaml
validate: strict                 # warn (default) | strict | off
error_status: 422                # default 400
headers:
  x-api-key: { type: string, required: true, min_length: 4 }
query:
  currency: { type: string, enum: [USD, BRL, EUR] }
body:
  amount: { type: integer, required: true, min: 1 }
  customer.email: { type: string, required: true, format: email }
```

## Response
```yaml
status: 201
delay: 50ms..150ms               # fixed (100ms) or uniform random range (50ms..150ms)
headers:
  content-type: application/json
  x-request-id: "{{uuid}}"
```
```json
{
  "order_id": "ord_{{random_id}}",
  "customer_id": "{{req.params.customerId}}",
  "amount": {{req.body.amount}},
  "currency": "{{default req.query.currency "USD"}}",
  "trace_id": "{{trace.id}}",
  "created_at": "{{now}}"
}
```

## Chain

### 1. auth
```yaml
delay: 100ms
method: POST
url: "http://localhost:8080/oauth/token"
headers:
  content-type: application/json
retries:
  max: 2
  backoff: 200ms
```
```json
{ "grant_type": "client_credentials" }
```

### 2. notify
```yaml
when: 'steps.auth.status == 200'
delay: 500ms
method: POST
url: "{{req.body.callback_url}}"
auth:
  type: bearer                   # bearer | basic | api-key | hmac-sha256 | preset
  token: "{{steps.auth.body.access_token}}"
headers:
  content-type: application/json
```
```json
{
  "event": "order.created",
  "order_id": "{{res.body.order_id}}",
  "amount": {{req.body.amount}}
}
```
````

### Proxy Route (`mode: proxy`)
````markdown
---
id: customers-get
mode: proxy
match:
  method: GET
  path: /v1/customers/:id
proxy:
  target: https://api-dev.example.com
  rewrite_path: /internal/customers/:id   # optional
  preserve_host: false                    # optional
  timeout: 10s                            # optional
---
````
Bypass any mock for a single request using header `X-Mock-Bypass: true`.

### SSE (`mode: sse`) & WebSocket (`mode: ws`) via `## Stream`
- **`mode: sse`**: `## Stream` YAML defines `heartbeat`, `loop`, and `events` (`event`, `id`, `retry`, `delay`, `type: json|text`, `data`).
- **`mode: ws`**: `## Stream` YAML defines `heartbeat`, `close_code`, `on_connect`, and `on_message` (supports `when` using `msg.raw` / `msg.body.<path>` and `echo: true`).

---

## 4. Templates (`{{...}}`) & `when` Expressions

### JSON-Aware Templating Rules
Inside ```` ```json ```` blocks:
- **Quoted** `"{{req.params.id}}"` → safely JSON-escaped string.
- **Unquoted** `{{req.body.amount}}` → native JSON number, boolean, array, or object (do **not** wrap numbers/booleans in quotes unless you want a string).

### Available Variables
- Request: `req.method`, `req.path`, `req.params.<name>`, `req.query.<name>`, `req.headers.<name>` (case-insensitive), `req.body.<dot.path>`, `req.body_raw`
- Response (in `## Chain`): `res.status`, `res.headers.<name>`, `res.body.<dot.path>`
- Prior chain steps (in `## Chain`): `steps.<step_id>.status`, `steps.<step_id>.body.<dot.path>`, `steps.<step_id>.error`
- WebSocket frames (in `on_message`): `msg.raw`, `msg.type`, `msg.body.<dot.path>`
- Telemetry & env: `trace.id`, `trace.span_id`, `env.<VAR>`

### Built-in Helpers
`{{uuid}}`, `{{random_id}}`, `{{random_int 1 100}}`, `{{now}}`, `{{now_unix}}`, `{{now_offset "+5m"}}`, `{{default req.query.currency "USD"}}`, `{{url_encode req.query.q}}`, `{{base64 req.body.raw}}`

### `## Request` Validation Keywords
`type` (`string`, `integer`, `number`, `boolean`, `array`, `object`), `required`, `nullable`, `enum`, `default`, `min`, `max`, `min_length`, `max_length`, `min_items`, `max_items`, `pattern` (Go RE2), `format` (`uuid`, `email`, `uri`, `date`, `date-time`).

### `when` Expressions
- Evaluated by `expr-lang/expr` — **never wrap variables in `{{ }}`** inside `when`.
- Examples: `req.body.amount > 10000`, `req.headers["x-tier"] == "vip"`, `steps.auth.status >= 400 || steps.auth.error != ""`, `msg.raw startsWith "echo:"`.

---

## 5. Essential CLI Commands

```bash
# Serve mocks (dual-port: :4000 Data Plane, :4001 Web UI + /_admin/*)
mockway serve --mocks ./mocks --watch

# Serve in single-port mode (containers/PaaS: :8080, UI/API at /_mockway)
mockway serve --mocks ./mocks --port 8080 --single-port --log-format json

# One-shot ephemeral test runner (auto ports, env injection, failure event dump)
mockway run --mocks ./mocks --scenario fraud-review --dump-events-on-fail ./events.jsonl -- go test ./...

# Load a standalone scenario .md / dir / .zip on top of defaults
mockway run --mocks ./mocks --scenario-file ./testdata/timeout.zip -- hurl --test --variable base_url=$MOCKWAY_URL ./test.hurl

# Distroless-friendly readiness probes
mockway healthcheck --url http://127.0.0.1:4001/_admin/ready
mockway wait --url http://127.0.0.1:4001/_admin/ready --timeout 15s

# Validate and inspect mocks
mockway validate --mocks ./mocks --strict
mockway list --mocks ./mocks --format json

# Scaffold from or export to OpenAPI 3.x / Redoc / Hurl
mockway import openapi --input ./openapi.yaml --out ./mocks --validate warn --with-error-scenarios
mockway import redoc --input ./docs.html --out ./mocks
mockway import hurl --input ./flow.hurl --out ./mocks --mode chain
mockway export openapi --mocks ./mocks --out ./openapi.yaml --include-scenarios
mockway export hurl --mocks ./mocks --route orders-create --base-url http://localhost:4000

# Offline embedded documentation & Agent Skill installer
mockway docs [dsl|cli|api|skill|all]
mockway skill print
mockway skill install [--target agents|claude|gemini|codex|cursor|all] [--global]
```

---

## 6. Essential Admin API (`/_admin/*`)

Base URL: `http://localhost:4001/_admin` (dual-port) or `http://localhost:8080/_mockway/api` (`--single-port`).
When `--admin-token` is set, pass `Authorization: Bearer <token>` or `X-Admin-Token: <token>`. Probes `/health` and `/ready` are always unauthenticated.

| Action | Request |
| --- | --- |
| Probes & status | `GET /_admin/health`, `GET /_admin/ready`, `GET /_admin/status` |
| List routes | `GET /_admin/routes` |
| Create / override route | `POST /_admin/routes` or `PUT /_admin/routes/:id` (`application/json` or `text/markdown`; JSON supports `"times": 2`, `"ttl": "15m"`) |
| Toggle route mode | `PATCH /_admin/routes/:id/mode` with `{"mode": "mock"|"proxy"|"off"}` |
| Revert / reset runtime | `POST /_admin/routes/:id/revert`, `POST /_admin/runtime/reset` |
| Export route as `.md` | `GET /_admin/routes/:id/export` |
| Activate / deactivate scenario | `POST /_admin/scenarios/:name/activate`, `POST /_admin/scenarios/deactivate` |
| Wait for async chains (tests!) | `POST /_admin/chains/wait` with `{"timeout":"10s","event_id":"..."}` (`200` drained / `408` timeout) |
| Replay chain from step | `POST /_admin/chains/:id/replay` with `{"from_step":"notify","skip_delay":true}` |
| Inspector events & Record → Mock | `GET /_admin/events?type=traffic&trace_id=...`, `POST /_admin/events/:id/promote` |

---

## 7. Common Pitfalls

- **Putting `{{ }}` inside `when:`** — `when` uses raw expression syntax (`req.body.amount > 100`), never template braces.
- **Duplicate `id` in the same layer** — every `.md` inside `default/` (or inside the same `scenarios/<name>/`) must have a unique `id`. Two routes matching the same `METHOD + path` must have distinct `id`s and different `priority` / `when` rules.
- **Async chain race in tests** — after calling an endpoint with `## Chain`, do not `sleep`; call `POST /_admin/chains/wait` with the `X-Mockway-Event-Id` response header for deterministic completion.
- **Skipping validation** — always finish by running `mockway validate --mocks <path> --strict`.
