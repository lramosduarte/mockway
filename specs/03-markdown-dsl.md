# 03 — Markdown DSL Specification (`.md`)

> **Normative specification (v0.3)** for **mockway** `.md` route definition files.
> Serves simultaneously as the **Go parser & validator contract** (`internal/parser`, `mockway validate`) and as the **official authoring reference** for generating user documentation.

---

## 1. Overview and Principles

Each `.md` file in **mockway** defines **exactly one route** (`Route`) — including its matching rule, optional proxy settings, HTTP response, and optional async webhook `Chain`.

### Language Principles
1. **Valid Markdown**: every mock file renders cleanly on GitHub, GitLab, or any Markdown viewer as living API documentation.
2. **Descriptive and readable**: structured metadata lives in YAML; HTTP payloads live in fenced code blocks (```` ```json ````, ```` ```xml ````, etc.) without escaping quotes.
3. **One route = one behavior (Style A)**: conditional variations of the same endpoint are expressed as distinct routes using `priority` + `match.when`.
4. **Deterministic and safe**: templates (`{{...}}`) and `when` expressions are pure, side-effect-free, and disallow arbitrary code execution.

### Encoding and Files
- **Extension**: `.md` (files starting with `_` or `.`, such as `_README.md`, are ignored by the loader; only `_config.yaml` at the root of `mocks/` is special).
- **Encoding**: UTF-8 (BOM not required).
- **Line endings**: LF (`\n`) and CRLF (`\r\n`) are both accepted and normalized to LF.

---

## 2. Document Structure (Formal Grammar)

Every `.md` file consists of up to **5 zones**, in order:

```text
Document   := Frontmatter
              Description?
              RequestSection?
              ResponseSection?
              StreamSection?
              ChainSection?

Frontmatter     := "---\n" YAMLContent "---\n"
Description     := Free-form Markdown text before the first reserved section ("## Request", "## Response", "## Stream", or "## Chain")
RequestSection  := "## Request" "\n" YamlBlock                     # optional contract validation
ResponseSection := "## Response" "\n" (YamlBlock)? (PayloadBlock)?
StreamSection   := "## Stream" "\n" YamlBlock                      # used when mode is "sse" or "ws"
ChainSection    := "## Chain" "\n" StepSection+
StepSection     := "### " StepTitle "\n" YamlBlock (PayloadBlock)?
```

### Structural Parsing Rules
1. **Mandatory Frontmatter**: the file **must** begin on line 1 with `---`, followed by valid YAML, closed by `---`.
2. **Reserved Level-2 Headings (`##`)**:
   - Only `## Request`, `## Response`, `## Stream`, and `## Chain` carry executable semantics (matched *case-insensitively*, ignoring surrounding whitespace).
   - Any other Markdown content or headings outside those reserved sections are treated as **human documentation** and stored in `route.description` (displayed in the Web UI).
3. **Fenced Code Blocks**:
   - Delimited by 3 or more backticks (```` ``` ````) or tildes (`~~~`). If a payload itself contains ```` ``` ````, wrap it in 4 backticks (````` ```` `````).
   - Inside `## Response`:
     - The first `yaml` or `yml` block defines response metadata (`status`, `delay`, `headers`, `body_file`).
     - The first non-YAML block (`json`, `xml`, `html`, `text`, `txt`, `form`, `raw`, or untagged) defines the response body.
     - Free-form text outside fenced blocks inside `## Response` is ignored by the engine.
   - Inside `## Chain`:
     - Each `### <title>` heading starts a sequential **Step** (`1`, `2`, `3`, ...).
     - `<title>` is stored as `step.name` (shown in the UI and flow diagram).
     - Each step **must** include a `yaml`/`yml` config block, optionally followed by a payload block.

---

## 3. Frontmatter Reference (YAML Schema)

```yaml
---
id: payments-create              # string (optional)
name: Create payment             # string (optional)
mode: mock                       # "mock" | "proxy" | "off" | "sse" | "ws" (default: "mock")
priority: 0                      # int (default: 0; higher wins)
tags: [payments, webhooks]       # []string (optional)
times: 0                         # int >= 0 (default: 0 = unlimited; runtime use)
ttl: ""                          # Go duration (optional; runtime use, e.g., "30m")

proxy:                           # object (required if mode == "proxy" and no global fallback)
  target: "https://api.example.local"
  strip_prefix: ""
  rewrite_path: ""
  preserve_host: false
  timeout: "15s"
  set_headers: {}
  drop_headers: []

match:                           # object (required)
  method: POST
  path: /v1/payments/:merchantId
  headers: {}
  query: {}
  body_json: {}
  when: ""
---
```

### 3.1 Root Fields

| Field | Type | Required | Default | Rules |
| --- | --- | --- | --- | --- |
| `id` | `string` | No | Relative path without `.md` (e.g., `payments/create`) | Regex `^[a-zA-Z0-9][a-zA-Z0-9._/-]*$`. Unique within the same layer/scenario. Used as override key across `default/`, `scenarios/`, and runtime. |
| `name` | `string` | No | Value of `id` | Human-readable display name for UI and Inspector. |
| `mode` | `enum` | No | `mock` | Allowed values: `mock`, `proxy`, `off`, `sse`, `ws`. |
| `priority` | `int` | No | `0` | Explicit tie-breaker within the same layer; higher wins. |
| `tags` | `[]string` | No | `[]` | Free-form labels for filtering in UI and API. |
| `times` | `int` | No | `0` | `0` = unlimited. If `> 0` (in runtime), decrements atomically per match and evicts at `0`. |
| `ttl` | `duration` | No | `""` | Valid Go duration (`30s`, `15m`, `2h`). Evicts runtime route after expiration. |

### 3.2 `match` Object (Required)

| Field | Type | Required | Rules |
| --- | --- | --- | --- |
| `method` | `string` | **Yes** | `GET`, `POST`, `PUT`, `PATCH`, `DELETE`, `HEAD`, `OPTIONS`, or `ANY` (case-insensitive, normalized uppercase). |
| `path` | `string` | **Yes** | Must start with `/`. Supports static segments (`/v1/users`), named params (`:id` → `req.params.id`), and wildcard (`*`) **only as the final segment** (`/v1/payments/*` → `req.params["*"]`). |
| `headers` | `map[string]string` | No | Keys matched *case-insensitively*. Supports matcher operators below. |
| `query` | `map[string]string` | No | Keys matched *case-sensitively*. Supports matcher operators below. |
| `body_json` | `map[string]any` | No | Shorthand for exact equality on JSON body fields using dot-notation (e.g., `customer.type: "BUSINESS"`). Non-JSON bodies fail match silently (`false`). |
| `when` | `string` | No | Boolean expression evaluated on incoming request (Section 7). |

#### Matcher Operators for `headers` and `query`

| Value Syntax | Meaning | Example |
| --- | --- | --- |
| `"value"` | Exact equality | `x-tenant: "store-a"` |
| `"*"` | Presence required (key exists and value is non-empty) | `x-api-key: "*"` |
| `"!value"` | Not equal to `value` (or absent) | `x-env: "!prod"` |
| `"~/regex/"` | Matches Go regular expression (RE2) | `x-trace-id: "~/^[a-f0-9-]+$/"` |

### 3.3 `proxy` Object (Optional)

Used when `mode: proxy` or when a request carries the bypass header (`X-Mock-Bypass: true`).

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `target` | `string` | Global fallback | Base upstream URL (`http://` or `https://`). |
| `strip_prefix` | `string` | `""` | Strips this prefix from the incoming path before forwarding (e.g., `/gw/v1/x` with `strip_prefix: /gw` → `/v1/x`). |
| `rewrite_path` | `string` | `""` | Replaces the forwarded path (supports `{{req.params.*}}` templates). Mutually exclusive with `strip_prefix`. |
| `preserve_host` | `bool` | `false` | When `false`, sets `Host` to `target.Host`; when `true`, preserves the incoming `Host`. |
| `timeout` | `duration` | `"15s"` | Upstream request timeout. |
| `set_headers` | `map[string]string` | `{}` | Headers added/overwritten before forwarding (supports `{{...}}`). |
| `drop_headers` | `[]string` | `[]` | Headers removed before forwarding (case-insensitive). |

---

## 3.5 `## Request` Section Reference — Contract Validation

An optional `## Request` section declares expected field types, numeric/length ranges, enums, and formats for incoming `headers`, `query`, and JSON `body` fields. This maps 1-to-1 to OpenAPI 3.x / Redoc schemas so specs can be imported automatically and contracts enforced at runtime.

```yaml
validate: strict          # strict (return error_status) | warn (log + flag in Inspector; default) | off (docs only)
error_status: 422         # HTTP status on strict violation (400..599; default: 400)
headers:
  x-api-key: { type: string, required: true, min_length: 8 }
query:
  currency: { type: string, enum: [USD, BRL, EUR], default: USD }
body:
  amount: { type: integer, required: true, min: 1, max: 1000000 }
  currency: { type: string, required: true, enum: [USD, BRL, EUR] }
  payment_method: { type: string, enum: [CARD, PIX, BOLETO] }
  customer.email: { type: string, format: email }
  callback_url: { type: string, format: uri }
  items: { type: array, min_items: 1, max_items: 50 }
```

### Supported Field Constraints

| Keyword | Applies To | Description |
| --- | --- | --- |
| `type` | All | `string`, `integer`, `number`, `boolean`, `array`, `object` |
| `required` | All | Fails validation when field is absent (`default: false`) |
| `nullable` | All | Permits explicit JSON `null` (`default: false`) |
| `enum` | All | Allowed set of literal values |
| `default` | All | Documentation / OpenAPI export metadata (never mutates incoming requests) |
| `min` / `max` | `integer`, `number` | Inclusive numeric bounds |
| `min_length` / `max_length` | `string` | Inclusive UTF-8 rune length bounds |
| `pattern` | `string` | Go RE2 regular expression |
| `format` | `string` | `uuid`, `email`, `uri`, `date`, `date-time` |
| `min_items` / `max_items` | `array` | Inclusive array length bounds |
| `description` | All | Optional field documentation preserved for OpenAPI export |

### Runtime Contract Validation Semantics
- **Default mode**: when `## Request` is present and omits `validate`, defaults to `warn`.
- **Bypass**: skipped completely when the request triggers bypass (`X-Mock-Bypass: true`).
- **Execution point**: runs after route matching for `mock`, `proxy`, `sse`, and `ws` routes, before forwarding proxy traffic, upgrading/opening a stream, rendering a response, or dispatching `## Chain`.
- **Body integer checking**: JSON decoding uses `UseNumber()` inside the validator so `1` passes `integer` while `1.0` and `1.5` fail.
- **Header & query coercion**: `headers` are looked up case-insensitively and `query` case-sensitively; string values are coerced when validating `integer`, `number`, or `boolean`.
- **Outcomes**:
  - `validate: off`: validation is skipped (metadata preserved for docs and OpenAPI export).
  - Valid request: adds response header `X-Mockway-Validation: passed`.
  - Violations in `warn` mode: adds `X-Mockway-Validation: warn`, logs the traffic event at `WARN` level, attaches `validation` to the Inspector `TrafficEvent`, and continues normal execution (including `proxy`, `sse`/`ws`, and `## Chain`).
  - Violations in `strict` mode: adds `X-Mockway-Validation: failed`, responds immediately with `error_status` (default `400`) and flat JSON body `{"error":"request_validation_failed","message":"...","violations":[{"in":"body","field":"amount","rule":"min","message":"..."}]}`, does **not** forward proxy traffic, does **not** open SSE/WS streams, does **not** trigger `## Chain`, and does **not** consume `times`.

---

## 4. `## Response` Section Reference

Expected when `mode: mock` (omitting it in `mode: mock` emits a *warning* and defaults to `200 OK` with an empty body). Optional when `mode: proxy` or `mode: off`.

### 4.1 Metadata Block (` ```yaml `)

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `status` | `int` | `200` | HTTP status code (`100`–`599`). |
| `delay` | `duration \| range` | `"0s"` | Latency before responding. Supports fixed (`"150ms"`) or uniform random range (`"100ms..400ms"`). |
| `headers` | `map[string]string` | `{}` | Response HTTP headers (supports `{{...}}`). |
| `body_file` | `string` | `""` | Path relative to the `.md` file to load body bytes from disk (useful for large or binary payloads). Mutually exclusive with an inline payload block. |

### 4.2 Payload Block (Optional)

The fenced code block's language tag determines the default `Content-Type` when `content-type` is not explicitly declared in `headers`:

| Language Tag | Default `Content-Type` | `{{...}}` Interpolation |
| --- | --- | --- |
| `json` | `application/json; charset=utf-8` | Yes (JSON-aware mode — Section 6.3) |
| `xml` | `application/xml; charset=utf-8` | Yes (text) |
| `html` | `text/html; charset=utf-8` | Yes (text) |
| `text` / `txt` / untagged | `text/plain; charset=utf-8` | Yes (text) |
| `form` | `application/x-www-form-urlencoded` | Yes (text) |
| `raw` | `application/octet-stream` | **No** (sent verbatim without interpolating `{{...}}`) |

---

## 4.5 `## Stream` Section Reference (`mode: sse` and `mode: ws`)

Used by routes with `mode: sse` (Server-Sent Events) or `mode: ws` (WebSocket). Configured via a single `yaml` code block under `## Stream`.

### Common Fields

| Field | Type | Applies To | Description |
| --- | --- | --- | --- |
| `heartbeat` | `duration` | `sse`, `ws` | Periodic keep-alive (`: keep-alive\n\n` for SSE; WebSocket `Ping` frame for WS). |
| `close_after` | `duration` | `sse`, `ws` | Optional maximum lifetime after which the server closes the stream cleanly. |
| `loop` | `bool` | `sse` | When `true`, replays `events` cyclically until client disconnect, `close_after`, or server shutdown. |
| `subprotocols` | `[]string` | `ws` | Accepted WebSocket subprotocols negotiated during upgrade. |
| `close_code` | `int` | `ws` | WebSocket close status code (`1000`–`4999`, default `1000`) when server initiates close (shutdown always uses `1001`). |
| `close_reason` | `string` | `ws` | Optional close reason text. |

### SSE Events (`mode: sse`)

```yaml
heartbeat: 15s
loop: false
close_after: 30s
events:
  - event: payment.pending
    id: "{{uuid}}"
    retry: 3000
    delay: 100ms
    type: json
    data:
      payment_id: "{{req.params.id}}"
      status: "PENDING"
  - event: payment.approved
    delay: 500ms
    when: 'req.query.fail != "true"'
    type: json
    data:
      payment_id: "{{req.params.id}}"
      status: "APPROVED"
```

- Each item in `events` supports `event`, `id`, `retry` (ms), `delay` (fixed or range), `when` (boolean expression over `{req, trace, env}`), `type` (`json` default if `data` is map/slice, or `text`), and `data` (rendered with `{{...}}` templates).
- Optional `## Response` headers and `delay` are applied before writing `Content-Type: text/event-stream`.

### WebSocket Hooks (`mode: ws`)

```yaml
heartbeat: 20s
close_after: 2m
subprotocols: ["chat.v1"]
on_connect:
  - delay: 50ms
    type: json
    data:
      event: "connected"
      room: "{{req.params.room}}"
on_message:
  - when: 'msg.body.type == "ping"'
    type: json
    data:
      type: "pong"
      at: "{{now}}"
  - when: 'msg.raw startsWith "echo:"'
    echo: true
```

- `on_connect`: ordered messages sent right after upgrade (`delay`, `type: text|json|binary`, `data`).
- `on_message`: rules evaluated in order for each incoming client frame with `expr` scope `{req, msg: {raw, type, body}, trace, env}`; the first matching rule executes (sending `data` or echoing the received frame when `echo: true`).

---

## 5. `## Chain` Section Reference

Defines an ordered sequence of HTTP requests executed **asynchronously** after the mock response is sent to the caller. Runtime execution, retry, OTEL, and cancellation semantics are specified in [`04-chain-and-proxy.md`](./04-chain-and-proxy.md).

### 5.1 Step Configuration Block (` ```yaml `)

Each `### <title>` subsection must contain a `yaml` block:

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `id` | `string` | No | 1-based index (`"1"`, `"2"`, ...) | Alphanumeric identifier (`^[a-zA-Z_][a-zA-Z0-9_]*$`) for referencing via `steps.<id>.*`. Unique within the chain. |
| `delay` | `duration \| range` | No | `"0s"` | Wait duration before executing this step (fixed `"500ms"` or range `"200ms..800ms"`). |
| `when` | `string` | No | `""` (`true`) | Boolean expression evaluated before delay/execution. If `false`, step is marked `skipped`. |
| `method` | `string` | **Yes** | — | `GET`, `POST`, `PUT`, `PATCH`, `DELETE`, `HEAD`. |
| `url` | `string` | **Yes** | — | Absolute URL (`http://` or `https://`). Supports `{{...}}` templates. |
| `timeout` | `duration` | No | `"10s"` | Per-attempt HTTP timeout. |
| `retries` | `int` | No | `0` | Retry count on failure (`>= 0`). |
| `retry_backoff` | `duration` | No | `"500ms"` | Wait duration between retries. |
| `retry_on` | `[]string` | No | `["network", "5xx"]` | Retry conditions: `"network"`, `"timeout"`, `"5xx"`, `"429"`, or exact status code (e.g., `"502"`). |
| `continue_on_error` | `bool` | No | `false` | When `false`, final failure halts the chain; when `true`, execution continues so subsequent steps can branch on errors via `when`. |
| `auth` | `object` | No | `type: none` | Authentication config (Section 5.2). |
| `headers` | `map[string]string` | No | `{}` | Request headers (supports `{{...}}`). |
| `query` | `map[string]string` | No | `{}` | Query params appended to `url` (supports `{{...}}`). |
| `propagate_trace` | `bool` | No | `true` | Injects OTEL W3C `traceparent`, `tracestate`, and `baggage` headers derived from the triggering request. |

### 5.2 Authentication Presets (`auth`)

```yaml
# 1. Bearer Token
auth:
  type: bearer
  token: "{{steps.auth.body.access_token}}"

# 2. Basic Auth
auth:
  type: basic
  username: "{{env.WEBHOOK_USER}}"
  password: "{{env.WEBHOOK_PASS}}"

# 3. API Key (header OR query)
auth:
  type: api-key
  header: "X-Api-Key"            # or query: "api_key"
  value: "{{env.WEBHOOK_API_KEY}}"

# 4. HMAC-SHA256 signature computed over final rendered body bytes
auth:
  type: hmac-sha256
  header: "X-Webhook-Signature"
  secret: "{{env.WEBHOOK_SECRET}}"
  prefix: "sha256="              # optional (default: "")
  encoding: "hex"                # "hex" (default) | "base64"

# 5. Reusable named preset defined in _config.yaml (auth_presets)
auth:
  type: preset
  name: "default_webhook"
```

---

## 6. Template Language (`{{ ... }}`)

Templates inject dynamic values into **headers**, **URLs**, **query params**, **`auth` fields**, and **payloads** across `## Response`, `## Chain`, and `proxy.set_headers` / `proxy.rewrite_path`.

> **Note:** `when` expressions do **not** use `{{ ... }}` — they reference variables directly (`req.body.amount > 10000`).

### 6.1 Variable Catalog

| Expression | Available In | Type / Example |
| --- | --- | --- |
| `{{req.method}}` | Proxy, Response, Chain | `"POST"` |
| `{{req.path}}` | Proxy, Response, Chain | `"/v1/payments/merchant-42"` |
| `{{req.params.<name>}}` | Proxy, Response, Chain | `"merchant-42"` |
| `{{req.query.<name>}}` | Proxy, Response, Chain | `"USD"` |
| `{{req.headers.<name>}}` | Proxy, Response, Chain | Incoming header value (case-insensitive key) |
| `{{req.body.<path>}}` | Proxy, Response, Chain | JSON field via dot-notation and array index (`items.0.sku`) |
| `{{req.body_raw}}` | Response, Chain | Raw incoming body string |
| `{{res.status}}` | Chain | `202` |
| `{{res.headers.<name>}}` | Chain | Rendered mock response header |
| `{{res.body.<path>}}` | Chain | JSON field from the rendered mock response |
| `{{steps.<id\|n>.status}}` | Chain (later steps) | `200` (or `0` on network error) |
| `{{steps.<id\|n>.headers.<name>}}` | Chain (later steps) | Response header from a prior step |
| `{{steps.<id\|n>.body.<path>}}` | Chain (later steps) | JSON field returned by a prior step |
| `{{steps.<id\|n>.error}}` | Chain (later steps) | Error string or `""` |
| `{{trace.id}}` | Proxy, Response, Chain | Active OTEL W3C `trace_id` (32 hex) |
| `{{trace.span_id}}` | Proxy, Response, Chain | Active OTEL W3C `span_id` (16 hex) |
| `{{env.<VAR>}}` | Proxy, Response, Chain | Process environment variable (or `""` if unset) |

### 6.2 Built-in Helpers

| Expression | Output |
| --- | --- |
| `{{uuid}}` | Random UUID v4 (`550e8400-e29b-41d4-a716-446655440000`) |
| `{{random_id}}` | Short 12-character alphanumeric ID (`k8f3m2p9x1ab`) |
| `{{random_int 1 100}}` | Random integer in inclusive range `[min, max]` |
| `{{now}}` | Current UTC timestamp in RFC3339 (`2026-12-19T11:30:00Z`) |
| `{{now_unix}}` | Current Unix timestamp in seconds (`1797679800`) |
| `{{now_offset "+5m"}}` | Current UTC time offset by a Go duration, in RFC3339 |
| `{{default req.body.currency "USD"}}` | First non-empty/non-nil value, otherwise fallback |
| `{{url_encode req.query.q}}` | URL-encoded string |
| `{{base64 req.body.payload}}` | Standard Base64-encoded string |

### 6.3 JSON-Aware Interpolation (` ```json ` Blocks)

To prevent malformed JSON when interpolating values from incoming requests or prior steps, blocks tagged `json` apply two rules:

1. **Inside double quotes** (`"{{req.body.name}}"`):
   - Converted to string and **JSON-escaped** (quotes, newlines, backslashes).
   - Missing (`nil`) values render as an empty string `""`.
2. **Outside quotes** (`"amount": {{req.body.amount}}`):
   - Serialized as a **JSON literal** (number `19990`, boolean `true`, object `{"a":1}`, array `[1,2]`, or quoted string).
   - Missing (`nil`) values render as `null`.

### 6.4 Escaping Literal `{{`
Prefix with a backslash to emit literal braces without interpolation: `\{{text}}` → `{{text}}`.

---

## 7. Conditional Expression Language (`when`)

Used in `match.when` (deciding whether a route matches) and `chain[].when` (deciding whether to execute or skip a step).

### 7.1 Available Scope
- **`match.when`**: `req` (`method`, `path`, `params`, `query`, `headers`, `body`, `body_raw`) and `env`.
- **`chain[].when`**: `req`, `res` (`status`, `headers`, `body`), `steps` (`steps.<id>` and `steps["1"]`), and `env`.

> All header keys in `req.headers`, `res.headers`, and `steps.<id>.headers` are normalized to **lowercase** (`req.headers["x-api-key"]`).

### 7.2 Supported Operators

| Category | Operators | Example |
| --- | --- | --- |
| Comparison | `==`, `!=`, `>`, `>=`, `<`, `<=` | `req.body.amount >= 10000` |
| Logical | `&&`, `\|\|`, `!` | `req.body.amount > 0 && !req.body.dry_run` |
| Membership | `in`, `not in` | `req.headers["x-tenant"] in ["store-a", "store-b"]` |
| Strings | `contains`, `startsWith`, `endsWith`, `matches` | `req.body.email endsWith "@example.local"` |
| Grouping | `( ... )` | `(steps.auth.status >= 400 \|\| steps.auth.error != "")` |

### 7.3 Safety and Missing Fields
- Every `when` expression must evaluate to a **boolean** (verified by `mockway validate`).
- Accessing missing fields in `req.body` or `steps.<id>.body` never panics (evaluates safely to `nil`, allowing checks like `req.body.callback_url != nil && req.body.callback_url != ""`).
- Expressions are compiled once when routes are loaded or created via the Admin API.

---

## 8. Global Configuration Schema (`_config.yaml`)

Optionally placed at the root of the `mocks/` directory (`mocks/_config.yaml`):

```yaml
fallback_proxy:
  enabled: false                    # bool (default: false)
  target: ""                        # string (upstream base URL)
  preserve_host: false              # bool (default: false)
  timeout: "15s"                    # duration (default: "15s")
  set_headers: {}                   # map[string]string
  drop_headers: []                  # []string

bypass:
  header: "X-Mock-Bypass"           # string (default: "X-Mock-Bypass"; value "true" triggers bypass)

scenario_header: "X-Mock-Scenario"  # string (default: "X-Mock-Scenario")

auth_presets:                       # named auth configs reusable across chains
  <preset_name>:
    type: "hmac-sha256"             # bearer | basic | api-key | hmac-sha256
    header: "X-Webhook-Signature"
    secret: "{{env.WEBHOOK_SECRET}}"
    prefix: "sha256="
    encoding: "hex"

inspector:
  max_events: 500                   # int (default: 500)
  max_body_bytes: 262144            # int in bytes (default: 256 KB)

logging:
  level: "info"                     # debug | info | warn | error (default: "info")
  format: "text"                    # text | json (default: "text")
  include_bodies: false             # include bodies in stdout logs (default: false)
  redact_headers:                   # masked in stdout logs (does not alter actual HTTP headers)
    - authorization
    - proxy-authorization
    - cookie
    - set-cookie
    - x-api-key
  jsonl_file: ""                    # optional path to append full JSONL events on disk

telemetry:
  service_name: "mockway"           # overridden by OTEL_SERVICE_NAME / --otel-service-name
  propagate_trace: true             # extract & forward traceparent/tracestate/baggage (default: true)
  response_trace_header: true       # include X-Trace-Id on Data Plane responses (default: true)
  otlp_endpoint: ""                 # optional; overridden by OTEL_EXPORTER_OTLP_ENDPOINT
  otlp_protocol: "http/protobuf"    # http/protobuf | grpc
```

---

## 9. Validation Rules (`mockway validate`)

`mockway validate --mocks ./mocks` validates all files prior to startup or in CI pipelines, reporting **Errors** (exit code `1`) and **Warnings** (exit code `0`, or `1` with `--strict`).

### Errors (Blocking)
1. Missing frontmatter, unclosed `---`, or invalid YAML.
2. Missing or unsupported `match.method`.
3. Missing `match.path`, missing leading `/`, or `*` wildcard outside the final segment.
4. `mode` outside `mock | proxy | off | sse | ws`.
5. Invalid `id` format or **duplicate `id` within the same layer/scenario**.
6. `mode: proxy` with neither `proxy.target` nor `fallback_proxy.target` configured.
7. Both `proxy.strip_prefix` and `proxy.rewrite_path` set simultaneously.
8. `response.status` outside `100..599`, or `response.body_file` combined with an inline payload block.
9. Invalid duration or range (`min > max`) in `delay`, `timeout`, `retry_backoff`, or `ttl`.
10. Syntax error or non-boolean return type in `match.when` or `chain[].when`.
11. Chain step missing `method` or `url`, duplicate step `id` within the same chain, or `auth.type: preset` referencing an undefined preset in `_config.yaml`.
12. Malformed `{{...}}` template syntax or unknown helper name.
13. Invalid regular expression in `match.headers`, `match.query` (`~/.../`), or `## Request` `pattern`.
14. Invalid `## Request` specification (`validate` outside `strict|warn|off`, `error_status` outside `400..599`, unknown `type`/`format`, inverted numeric/length/items bounds).
15. Invalid `## Stream` specification (invalid `heartbeat`/`close_after`/`delay` duration, invalid `when` expression or template syntax, unsupported `type`, or `close_code` outside `1000..4999`).

### Warnings
1. `mode: mock` without a `## Response` section (defaults to `200 OK` with empty body).
2. `times > 0` or `ttl` set in a static `default/` file (intended primarily for runtime overrides).
3. A `## Chain` step referencing `steps.<id>` that was not declared in an earlier step.
4. `## Request` field constraint incompatible with declared `type` (e.g., `min_items` on a `string` field).
5. `mode: sse` or `mode: ws` without a `## Stream` section, or combined with `## Chain` (chains are not dispatched for streaming routes in v0.3).

---

## 10. Cheat Sheet (Minimal Examples)

### 10.1 Minimal Mock (10 lines)
````markdown
---
match:
  method: GET
  path: /health
---

## Response
```json
{ "status": "ok" }
```
````

### 10.2 Empty Response (`204 No Content`)
````markdown
---
id: sessions-delete
match:
  method: DELETE
  path: /v1/sessions/:id
---

## Response
```yaml
status: 204
```
````

### 10.3 Proxy with Path Rewrite
````markdown
---
id: legacy-proxy
mode: proxy
proxy:
  target: "https://legacy-api.internal"
  strip_prefix: "/legacy"
  set_headers:
    x-source: "mockway"
match:
  method: ANY
  path: /legacy/*
---
````

### 10.4 XML Response with Templates
````markdown
---
id: soap-status
match:
  method: GET
  path: /xml/orders/:id
---

## Response
```yaml
status: 200
```
```xml
<order id="{{req.params.id}}">
  <status>CONFIRMED</status>
  <traceId>{{trace.id}}</traceId>
  <timestamp>{{now}}</timestamp>
</order>
```
````
