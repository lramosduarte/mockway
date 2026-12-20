# Mock Language Guide (`.md` Cookbook)

Every route in **mockway** is a plain, Git-friendly **Markdown (`.md`)** file. You don't need to read the formal parser specification to start writing mocks — this guide teaches the entire language through copy-paste recipes, from a 10-line static endpoint to contract validation, async webhook chains, reverse proxies, and SSE/WebSocket streams.

> Looking for the formal parser grammar & validation contract? See [`specs/03-markdown-dsl.md`](../specs/03-markdown-dsl.md).

---

## 1. Anatomy of a Mock File

A `.md` mock file lives under `mocks/default/` (always active at startup) or `mocks/scenarios/<scenario-name>/` (activated on demand). It has up to **5 sections**:

```text
---
# 1. Frontmatter (YAML): route ID, mode, priority, match rule, proxy config
---

2. Description (optional): regular Markdown docs shown in the Web UI

## Request    (optional): runtime contract validation (headers, query, JSON body)
## Response   (optional): HTTP status, delay, headers, and payload block
## Stream     (optional): SSE events or WebSocket hooks (mode: sse / mode: ws)
## Chain      (optional): sequential async webhooks fired after ## Response
```

> Files starting with `_` or `.` (like `_README.md`) are ignored by the loader. Only `mocks/_config.yaml` is special.

---

## 2. Copy-Paste Recipes

### Recipe 1 — Minimal Static Mock

````markdown
---
id: health
match:
  method: GET
  path: /health
---

## Response
```json
{ "status": "ok" }
```
````

Test it:
```bash
curl http://localhost:4000/health
```

---

### Recipe 2 — Path Params, Headers, Query & Templates (`{{...}}`)

Use `:param` in `match.path`, `*` as a trailing wildcard, and `{{...}}` templates inside headers and payloads. Inside ```` ```json ```` blocks, templates are **JSON-aware** (quoted values are escaped safely; unquoted values serialize as native JSON numbers/booleans/objects).

````markdown
---
id: orders-create
name: Create order
tags: [orders]
match:
  method: POST
  path: /v1/orders/:customerId
  headers:
    x-api-key: "*"               # required, any non-empty value
    x-env: "!prod"               # must not equal "prod"
    x-trace: "~/^[a-f0-9-]+$/"   # Go RE2 regex match
  query:
    currency: "*"
---

Creates a mock order echoing back path, query, and request body fields.

## Response
```yaml
status: 201
delay: 50ms..150ms               # uniform random latency between 50ms and 150ms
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
````

Test it:
```bash
curl -X POST "http://localhost:4000/v1/orders/cus_42?currency=BRL" \
  -H "Content-Type: application/json" \
  -H "X-Api-Key: dev-secret" \
  -H "X-Trace: abc-123" \
  -d '{"amount": 19900}'
```

---

### Recipe 3 — Multiple Behaviors on the Same Endpoint (`when` + `priority`)

Create two `.md` files for the same `METHOD + path` and give the more specific rule a higher `priority` + a boolean `match.when` expression (no `{{ }}` inside `when`):

````markdown
---
id: payments-high-value
name: Payments above $100 require review
priority: 10
match:
  method: POST
  path: /v1/payments/:merchantId
  when: 'req.body.amount > 10000 && req.headers["x-tenant"] in ["store-a", "store-b"]'
---

## Response
```yaml
status: 202
```
```json
{
  "payment_id": "pay_{{random_id}}",
  "status": "UNDER_REVIEW",
  "amount": {{req.body.amount}}
}
```
````

---

### Recipe 4 — Request Contract Validation (`## Request`)

Validate incoming `headers`, `query`, and dot-notation JSON `body` fields at runtime:
- `validate: warn` *(default)* — adds `X-Mockway-Validation: warn`, logs at `WARN`, flags violations in the Inspector, and still returns the mock response.
- `validate: strict` — returns `error_status` (default `400`) with a flat JSON error envelope, sets `X-Mockway-Validation: failed`, skips `## Chain`/`proxy`/`stream`, and **does not consume `times`**.
- `validate: off` — keeps rules for documentation and OpenAPI export without enforcing at runtime.

````markdown
---
id: payments-strict
match:
  method: POST
  path: /v1/payments
---

## Request
```yaml
validate: strict
error_status: 422
headers:
  x-api-key: { type: string, required: true, min_length: 8 }
query:
  currency: { type: string, enum: [USD, BRL, EUR], default: USD }
body:
  amount: { type: integer, required: true, min: 1, max: 1000000 }
  customer.email: { type: string, required: true, format: email }
  customer.note: { type: string, nullable: true, max_length: 120 }
  callback_url: { type: string, format: uri }
  items: { type: array, min_items: 1, max_items: 50 }
```

## Response
```yaml
status: 201
```
```json
{ "status": "ACCEPTED", "amount": {{req.body.amount}} }
```
````

Test a violation:
```bash
curl -i -X POST http://localhost:4000/v1/payments \
  -H "Content-Type: application/json" \
  -d '{"amount": 0, "customer": {"email": "invalid"}}'
# -> HTTP 422 + X-Mockway-Validation: failed + JSON violations array
```

---

### Recipe 5 — Async Webhook Chains (`## Chain`)

Respond immediately to the caller (`202 Accepted`) and fire sequential background HTTP calls with delays, retries, auth (`bearer`, `basic`, `api-key`, `hmac-sha256`, or named `preset`), conditional branches (`when`), and W3C OpenTelemetry trace propagation:

````markdown
---
id: payments-with-webhook
match:
  method: POST
  path: /v1/payments/:merchantId
---

## Response
```yaml
status: 202
```
```json
{
  "payment_id": "pay_{{random_id}}",
  "status": "PENDING"
}
```

## Chain

### 1. Fetch callback OAuth token
```yaml
id: auth
delay: 300ms
method: POST
url: "{{env.APP_BASE_URL}}/oauth/token"
timeout: 5s
retries: 1
continue_on_error: true
headers:
  content-type: application/json
```
```json
{ "grant_type": "client_credentials" }
```

### 2. Send approval webhook (only if auth succeeded)
```yaml
id: notify_ok
delay: 1s
when: "steps.auth.status == 200"
method: POST
url: "{{req.body.callback_url}}"
auth:
  type: bearer
  token: "{{steps.auth.body.access_token}}"
headers:
  content-type: application/json
```
```json
{
  "event": "payment.approved",
  "payment_id": "{{res.body.payment_id}}",
  "trace_id": "{{trace.id}}"
}
```
````

---

### Recipe 6 — Selective Reverse Proxy & Path Rewrite

Forward specific paths to a real upstream while keeping everything else mocked:

````markdown
---
id: legacy-proxy
mode: proxy
proxy:
  target: "https://api-dev.example.local"
  strip_prefix: "/legacy"          # /legacy/v1/users -> /v1/users
  preserve_host: false
  timeout: 15s
  set_headers:
    x-forwarded-by: "mockway"
  drop_headers: [x-internal-debug]
match:
  method: ANY
  path: /legacy/*
---
````

> Tip: Even on `mode: mock` routes, send `X-Mock-Bypass: true` on any single request to bypass the mock and forward to `proxy.target` (or the global fallback proxy).

---

### Recipe 7 — Ephemeral Overrides (`times` & `ttl`)

Useful in runtime overrides (via Web UI or Admin API) to test retries or temporary outages without manual cleanup:

````markdown
---
id: payments-create
mode: mock
times: 2                           # fail next 2 calls, then auto-revert to default
ttl: 15m                           # or expire after 15 minutes
match:
  method: POST
  path: /v1/payments/:merchantId
---

## Response
```yaml
status: 503
```
```json
{ "error": "temporary_unavailable" }
```
````

---

### Recipe 8 — Mocked Server-Sent Events (`mode: sse` + `## Stream`)

````markdown
---
id: payments-events-sse
mode: sse
match:
  method: GET
  path: /v1/payments/:paymentId/events
---

## Stream
```yaml
heartbeat: 15s
loop: false
events:
  - event: payment.pending
    id: "{{uuid}}"
    retry: 3000
    delay: 50ms
    type: json
    data:
      payment_id: "{{req.params.paymentId}}"
      status: PENDING
  - event: payment.approved
    id: "{{uuid}}"
    delay: 200ms
    type: json
    data:
      payment_id: "{{req.params.paymentId}}"
      status: APPROVED
      at: "{{now}}"
```
````

Test it:
```bash
curl -N http://localhost:4000/v1/payments/pay_42/events
```

---

### Recipe 9 — Mocked WebSocket Endpoint (`mode: ws` + `## Stream`)

````markdown
---
id: realtime-chat-ws
mode: ws
match:
  method: GET
  path: /v1/ws/rooms/:roomId
---

## Stream
```yaml
heartbeat: 20s
close_code: 1000
on_connect:
  - delay: 20ms
    type: json
    data:
      event: joined
      room_id: "{{req.params.roomId}}"
on_message:
  - when: 'msg.body.type == "ping"'
    type: json
    data:
      type: pong
      at: "{{now}}"
  - when: 'msg.raw startsWith "echo:"'
    echo: true
```
````

---

### Recipe 10 — Scenarios (`mocks/scenarios/<name>/`)

Any `.md` placed in `mocks/scenarios/<name>/` overrides the `default/` route sharing the same `id` (or adds a new route) when that scenario is activated globally or requested via header:

```bash
# Scoped to a single request (zero impact on other callers)
curl -X POST http://localhost:4000/v1/payments/merchant-42 \
  -H "X-Api-Key: dev-key" \
  -H "X-Mock-Scenario: insufficient-funds" \
  -d '{"amount": 5000}'

# Force default even when a global scenario is active
curl -H "X-Mock-Scenario: default" http://localhost:4000/v1/payments/pay_1
```

> Don't want to write `.md` files by hand? Scaffold them automatically from OpenAPI, Redoc, or Hurl:
> `mockway import openapi --input ./api.yaml --out ./mocks` or `mockway import hurl --input ./flow.hurl --out ./mocks`.

---

## 3. One-Page Quick Reference (Cheat Sheet)

### Precedence Order (Highest → Lowest)
1. **Runtime Override / Route** (Web UI / Admin API)
2. **Per-Request Scenario** (`X-Mock-Scenario: <name>`)
3. **Global Active Scenario**
4. **Repository `default/`**
5. **Global Fallback Proxy** (when enabled) → otherwise `404`

### Template Variables (`{{ ... }}`)
| Variable | Description |
| --- | --- |
| `{{req.method}}`, `{{req.path}}` | Incoming HTTP method and path |
| `{{req.params.<name>}}` | Named path segment (`:id`) or trailing wildcard (`*`) |
| `{{req.query.<name>}}` | Query parameter |
| `{{req.headers.<name>}}` | Incoming header (case-insensitive) |
| `{{req.body.<path>}}` | JSON body field via dot-notation (`customer.email`, `items.0.sku`) |
| `{{req.body_raw}}` | Raw request body string |
| `{{res.status}}`, `{{res.headers.<h>}}`, `{{res.body.<path>}}` | Rendered mock response (available in `## Chain`) |
| `{{steps.<id>.status}}`, `{{steps.<id>.body.<path>}}`, `{{steps.<id>.error}}` | Output from earlier `## Chain` steps |
| `{{msg.raw}}`, `{{msg.type}}`, `{{msg.body.<path>}}` | Incoming WebSocket frame (available in `on_message`) |
| `{{trace.id}}`, `{{trace.span_id}}` | Active W3C OpenTelemetry trace and span IDs |
| `{{env.<VAR>}}` | Process environment variable |

### Built-in Helpers
- `{{uuid}}` · `{{random_id}}` · `{{random_int 1 100}}`
- `{{now}}` · `{{now_unix}}` · `{{now_offset "+5m"}}`
- `{{default req.body.currency "USD"}}` · `{{url_encode req.query.q}}` · `{{base64 req.body.raw}}`

### `## Request` Field Keywords
- `type`: `string`, `integer`, `number`, `boolean`, `array`, `object`
- `required`, `nullable`, `enum`, `default`, `description`
- `min` / `max` (numbers) · `min_length` / `max_length` (UTF-8 runes) · `min_items` / `max_items` (arrays)
- `pattern` (Go RE2 regex) · `format`: `uuid`, `email`, `uri`, `date`, `date-time`
