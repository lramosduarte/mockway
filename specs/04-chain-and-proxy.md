# 04 — Async Chain Engine, Proxy/Bypass, OTEL Propagation, and Inspector

> Specifies the runtime behavior of three core subsystems: the asynchronous **Chain (webhook)** executor, the **Reverse Proxy / Bypass** engine, and the **Inspector** (ring buffer, audit trail, JSONL sink, and SSE stream).

---

## 1. Async Chain Engine (`internal/chain`)

### 1.1 Dispatch & Context Isolation
- When a matched `mode: mock` route defines `len(route.Chain) > 0`, the Data Plane:
  1. Renders and flushes the full `Response` to the HTTP caller.
  2. Records the initial `traffic` event linked to `chain_run_id`, `trace_id`, and `span_id`.
  3. Launches the Chain in a goroutine tracked by the engine's mutex + closed-channel tracker (race-free under concurrent dispatches and waits), deriving its context from **`shutdownCtx`** **with the OTEL `SpanContext` and `Baggage` copied from the triggering request** (decoupled from client disconnect cancellation while preserving `trace_id`, `tracestate`, and `baggage`).
  4. Starts a `mockway.chain` span (`SpanKindInternal`) as a child of the triggering HTTP server span.
- Concurrency is bounded via a semaphore (default: `100` concurrent chain runs) to protect memory and file descriptors under load.

### 1.2 State Machine

**`ChainRun` statuses:**
- `running` — in progress
- `succeeded` — all steps finished (`succeeded`, `skipped`, or failed with `continue_on_error: true`)
- `failed` — a step failed with `continue_on_error: false`
- `cancelled` — aborted due to server shutdown

**`StepRun` statuses:**
- `pending` → `waiting_delay` → `running` → `succeeded` | `failed` | `skipped` | `cancelled`
- `reused` — step output carried forward from a prior run during a partial replay (`from_step`)

### 1.3 Step Execution Order
For each step `i` (`1..N`) in declared order:

1. **Evaluate `when` (before `delay`)**:
   - Evaluates against `{req, res, steps, env}`.
   - If `when != ""` evaluates to `false`:
     - Marks `StepRun.Status = "skipped"`, populates `steps.<id>.skipped = true` (and `steps.<i_str>.skipped = true`).
     - Emits SSE `chain.step` event and structured `slog` record (`component=chain`).
     - Advances immediately to step `i+1` (skipping `delay`).
2. **Wait `delay`**:
   - If `delay > 0` (fixed or randomly sampled from `min..max`):
     - Marks `StepRun.Status = "waiting_delay"` and emits SSE update.
     - Waits using `select` on `time.NewTimer(d)` and `<-ctx.Done()`. If cancelled, marks `cancelled` and terminates the chain.
3. **Render, OTEL Child Span, and Auth**:
   - Opens child span `mockway.chain.step` (`SpanKindClient`) under `mockway.chain`.
   - Renders `url`, `query`, `headers`, and `body` via the template engine (`03-markdown-dsl.md`, Section 6), exposing `{{trace.id}}` and `{{trace.span_id}}`.
   - When `propagate_trace` is enabled (default `true`), injects W3C `traceparent`, `tracestate`, and `baggage` headers into the outgoing request (without overwriting explicit user-defined headers).
   - Applies `auth`:
     - `bearer`: `Authorization: Bearer <token>`
     - `basic`: `Authorization: Basic <base64(user:pass)>`
     - `api-key`: injects into configured `header` or `query`
     - `hmac-sha256`: computes `HMAC-SHA256(secret, rendered_body_bytes)`, encodes as `hex` (default) or `base64`, prepends `prefix`, and sets the configured header
     - `preset`: resolves named preset from `_config.yaml` (`auth_presets`)
4. **HTTP Execution + Retries**:
   - Executes `attempt = 1 .. (1 + retries)` with `http.Client{Timeout: step.Timeout}`.
   - Caps response body capture to `inspector.max_body_bytes` (flagging `truncated: true` if exceeded).
   - Evaluates `retry_on` (default `["network", "5xx"]`):
     - `"network"`: connection/DNS/EOF failure
     - `"timeout"`: `context.DeadlineExceeded` / `net.Error.Timeout()`
     - `"5xx"`: `status >= 500 && status <= 599`
     - `"429"` or exact status code string (e.g., `"502"`): exact match
   - Waits `retry_backoff` (context-cancellable) before each retry and logs each attempt (`attempt=1`, `attempt=2`, ...).
5. **Record Result**:
   - Stores `{status, headers, body, body_raw, error, skipped}` under both `steps.<id>` and `steps.<index>`.
   - Ends the `mockway.chain.step` span, emits SSE `chain.step`, and writes structured `slog` record (`trace_id`, `span_id`).
6. **Continuation Decision**:
   - Treated as **success** when `error == ""` and `status < 400`.
   - On **failure** (`error != ""` or `status >= 400`):
     - `continue_on_error: true` → advances to step `i+1`.
     - `continue_on_error: false` → marks `ChainRun.Status = "failed"` and halts the chain.

### 1.4 Manual Trigger & Replay (Full and Partial)
- **Manual trigger (`POST /_admin/routes/:id/trigger-chain`)**: runs a route's chain directly with optional simulated `req` and `res` objects — ideal for testing webhook consumers in isolation.
- **Full replay (`POST /_admin/chains/:runId/replay`)**: starts a new `ChainRun` from step 1 using the captured `req`/`res` snapshot of a previous run (tagged with `replayed_from: runId`).
- **Partial replay (`POST /_admin/chains/:runId/replay` with `from_step` / `from_step_index`)**:
  - Starts execution from a specific step (identified by step `id` or 1-based index), tagging the new run with `replayed_from` and `replayed_from_step`.
  - Steps before the start step are **not** re-executed; instead, their recorded outputs (`status`, `headers`, `body`, `body_raw`, `error`, `skipped`) from the source run are seeded into `steps.<id>` and `steps.<index>` and preserved in `ChainRun.Steps` with `status: "reused"`, so downstream templates (`{{steps.auth.body.access_token}}`) and `when` expressions evaluate identically.
  - Optional `skip_delay: true` bypasses configured step delays during replay for faster debugging.

### 1.5 Deterministic Chain Synchronization (`WaitIdle`, `WaitRun`, `WaitEvent`)
- The Chain engine tracks active runs under a `sync.Mutex` using closed-channel broadcasts (`idleCh`, per-`chain_run_id` done channels, and per-`event_id` channel slices) rather than a bare `sync.WaitGroup`.
- Callers (`POST /_admin/chains/wait` and graceful shutdown `Engine.WaitIdle`) select directly on the completion channel and `ctx.Done()`, guaranteeing zero concurrent `WaitGroup` races under `go test -race` and zero goroutine leaks when a timeout or client cancellation fires.

---

## 2. Reverse Proxy / Bypass Engine (`internal/proxy`)

Built on `net/http/httputil.ReverseProxy`, supporting three activation paths:

| Path | Trigger Condition | Upstream Target Resolution |
| --- | --- | --- |
| **Per-route proxy** | Matched route has `mode: proxy` | `route.proxy.target` → `config.fallback_proxy.target` |
| **Header bypass** | Request carries `<bypass.header>: true` (default `X-Mock-Bypass: true`) | Matched route's `proxy.target` (if any) → `config.fallback_proxy.target` |
| **Global fallback proxy** | No route matched and `config.fallback_proxy.enabled == true` | `config.fallback_proxy.target` |

If proxy mode is triggered with no target available, responds `502 Bad Gateway` with `{"error": "proxy_target_missing", "message": "..."}`.

### 2.1 Request Transformation, Loop Protection & OTEL
1. **Loop protection**: increments `X-Mockway-Proxy-Hop`; if an incoming request has hop `>= 3`, aborts with `508 Loop Detected` and logs `ERROR`.
2. **Path rewriting**:
   - `strip_prefix`: removes matching prefix (preserving a leading `/`).
   - `rewrite_path`: renders template (`{{req.params.*}}`, etc.) and replaces the forwarded path.
   - Original query string is preserved.
3. **Headers & OTEL propagation**:
   - Strips RFC 7230 hop-by-hop headers (`Connection`, `Keep-Alive`, `Proxy-Authenticate`, `Proxy-Authorization`, `TE`, `Trailers`, `Transfer-Encoding`, `Upgrade`).
   - Opens child span `mockway.proxy` (`SpanKindClient`) under `mockway.http` and injects updated W3C `traceparent`, `tracestate`, and `baggage` headers into the upstream request (unless explicitly listed in `drop_headers` or `telemetry.propagate_trace: false`).
   - Applies `drop_headers` (case-insensitive) and `set_headers` (template-rendered).
   - When `preserve_host == false` (default), rewrites `req.Host = target.Host`.
4. **Timeouts & upstream failures**:
   - Applies route or global fallback timeout (default `15s`).
   - Connection/timeout failures return `502 Bad Gateway` / `504 Gateway Timeout` and record full diagnostics in the Inspector, span, and `slog`.

### 2.2 Bounded Traffic Capture
- Request and response bodies are tapped up to `inspector.max_body_bytes` (default `256 KB`).
- Larger payloads still stream intact to/from the client/upstream; the Inspector stores the first `max_body_bytes` with `"truncated": true`.

---

## 3. Inspector, Audit Events, JSONL Sink, and SSE (`internal/inspector`)

The Inspector stores all observable events in a thread-safe ring buffer (default `500` events, configurable via `inspector.max_events`), broadcasts live updates over SSE, and optionally appends every event to a JSONL file (`--log-file`).

### 3.1 Event Schemas

#### A) Traffic Event (`type: "traffic"`)
Emitted for **100% of Data Plane requests** (`mock`, `proxy`, `bypass`, `sse`, `ws`, or `unmatched`).

When `## Request` validation runs on the matched route (`validate: strict` or `warn`), `TrafficEvent` includes an optional `validation` object:
```json
"validation": {
  "mode": "warn",
  "valid": false,
  "violations": [
    { "in": "body", "field": "amount", "rule": "min", "message": "must be >= 1" }
  ]
}
```
OTEL spans on the Data Plane also record `mockway.validation.mode`, `mockway.validation.valid`, and `mockway.validation.violations_count`.

### 2.3 Mocked SSE & WebSocket Streams (`mode: sse` / `mode: ws`)
- **Validation first**: `## Request` contract validation executes before writing SSE headers or accepting a WebSocket upgrade; in `strict` mode, invalid requests receive the configured HTTP error status (`400`/`422`) instead of `200 text/event-stream` or `101 Switching Protocols`.
- **SSE (`mode: sse`)**: sets `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `Connection: keep-alive`, `X-Accel-Buffering: no`, route response headers, and `X-Mockway-*` headers; uses per-write deadlines via `http.ResponseController` to avoid hanging goroutines; supports `events`, `delay`, `when`, `loop`, `heartbeat` (`: keep-alive\n\n`), and `close_after`.
- **WebSocket (`mode: ws`)**: negotiates upgrade via `github.com/coder/websocket` (pure-Go, `CGO_ENABLED=0`), enforces `SetReadLimit(inspector.max_body_bytes)`, runs `on_connect`, evaluates `on_message` rules sequentially on incoming frames, and sends periodic `Ping` heartbeats when configured.
- **Graceful shutdown**: active streams are tracked in a `DataPlane` `sync.WaitGroup` and observe `shutdownCtx`; SSE streams exit cleanly and WebSocket connections send `1001 Going Away` before closing.
- **Observability & Inspector**: stream open is logged via `slog` (`stream_open`); on stream close, a single `TrafficEvent` (`mode: "sse"` or `"ws"`, status `200` or `101`) is recorded in the Inspector with a bounded transcript capped at `inspector.max_body_bytes` (`truncated: true` if exceeded). OTEL spans attach `mockway.sse.events_sent`, `mockway.sse.disconnect_reason` (SSE) or `mockway.ws.frames_in`, `mockway.ws.frames_out`, `mockway.ws.close_code` (WS).

```json
{
  "id": "evt_01JXYZ9A2B3C4D5E",
  "type": "traffic",
  "timestamp": "2026-12-19T11:05:12.340Z",
  "request_id": "req_9f8e7d6c",
  "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
  "span_id": "00f067aa0ba902b7",
  "parent_span_id": "b7ad6b7169203331",
  "mode": "mock",
  "layer": "default",
  "scenario": "",
  "route_id": "payments-create",
  "route_name": "Create payment (happy path + webhook)",
  "upstream_url": "",
  "latency_ms": 124,
  "request": {
    "method": "POST",
    "path": "/v1/payments/merchant-42",
    "query": "currency=USD",
    "remote_addr": "127.0.0.1:54312",
    "headers": {
      "content-type": "application/json",
      "x-api-key": "dev-key"
    },
    "body": "{\"amount\":19990,\"callback_url\":\"http://localhost:8080/webhooks\"}",
    "body_bytes": 62,
    "truncated": false
  },
  "response": {
    "status": 202,
    "headers": {
      "content-type": "application/json; charset=utf-8",
      "x-request-id": "550e8400-e29b-41d4-a716-446655440000"
    },
    "body": "{\"payment_id\":\"pay_k8f3m2p9x1ab\",\"status\":\"PENDING\"}",
    "body_bytes": 52,
    "truncated": false
  },
  "chain_run_id": "chn_01JXYZ9A5Z6Y7X8W"
}
```

#### B) Chain Execution (`type: "chain.run"` / `type: "chain.step"`)
Correlated to the triggering request via `event_id`, `chain_run_id`, and `trace_id`:

```json
{
  "id": "chn_01JXYZ9A5Z6Y7X8W",
  "type": "chain.run",
  "event_id": "evt_01JXYZ9A2B3C4D5E",
  "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
  "span_id": "a1b2c3d4e5f60718",
  "route_id": "payments-create",
  "status": "succeeded",
  "started_at": "2026-12-19T11:05:12.345Z",
  "finished_at": "2026-12-19T11:05:13.710Z",
  "replayed_from": "",
  "steps": [
    {
      "index": 1,
      "id": "auth",
      "span_id": "1122334455667788",
      "name": "Fetch callback OAuth token",
      "status": "succeeded",
      "delay_ms": 300,
      "attempts": 1,
      "latency_ms": 42,
      "request": {
        "method": "POST",
        "url": "http://localhost:8080/oauth/token",
        "headers": { "content-type": "application/json" },
        "body": "{\"grant_type\":\"client_credentials\"}"
      },
      "response": {
        "status": 200,
        "headers": { "content-type": "application/json" },
        "body": "{\"access_token\":\"tok_123\"}"
      },
      "error": ""
    },
    {
      "index": 2,
      "id": "notify",
      "span_id": "9988776655443322",
      "name": "Send payment approved webhook",
      "status": "succeeded",
      "delay_ms": 1000,
      "attempts": 1,
      "latency_ms": 23,
      "request": {
        "method": "POST",
        "url": "http://localhost:8080/webhooks",
        "headers": {
          "authorization": "Bearer tok_123",
          "content-type": "application/json",
          "x-event-type": "payment.approved"
        },
        "body": "{\"event\":\"payment.approved\",\"payment_id\":\"pay_k8f3m2p9x1ab\"}"
      },
      "response": { "status": 200, "headers": {}, "body": "{\"ok\":true}" },
      "error": ""
    }
  ]
}
```

#### C) Audit Event (`type: "audit"`)
Recorded for every control-plane mutation, disk reload, or automatic override expiration:

```json
{
  "id": "aud_01JXYZ9B1C2D3E4F",
  "type": "audit",
  "timestamp": "2026-12-19T11:06:00.120Z",
  "trace_id": "9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4d",
  "span_id": "8877665544332211",
  "action": "route.mode_changed",
  "target_id": "customers-get",
  "actor": "127.0.0.1",
  "summary": "Mode changed from 'mock' to 'proxy'",
  "details": {
    "previous_mode": "mock",
    "new_mode": "proxy",
    "proxy_target": "https://api-dev.customers.local"
  }
}
```

### 3.2 SSE Protocol (`GET /_admin/events/stream`)
- Responds with `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `Connection: keep-alive`.
- Named events:
  - `event: traffic` — new Data Plane request
  - `event: chain.step` — live update for any executing chain step
  - `event: chain.run` — chain completion summary
  - `event: audit` — administrative change / reload / expiration
  - `event: ping` — keep-alive heartbeat every `25s`
- Optional query filter: `?types=traffic,chain,audit`.
- Per-subscriber bounded channel (e.g., 64 items); slow consumers drop oldest buffered messages rather than blocking the Data Plane.

### 3.3 Record → Mock (`POST /_admin/events/:eventId/promote`)
Promoting a captured `traffic` event (typically from `proxy` or `bypass`):
1. Extracts `method` and `path` from `event.request` (allowing optional overrides for `id`, `name`, parameterized `path`, and `tags` in the request body).
2. Copies `status` and `body` from `event.response`.
3. Strips volatile/hop-by-hop response headers (`content-length`, `date`, `transfer-encoding`, `connection`, `keep-alive`, `server`, `x-mockway-*`), preserving `content-type` and domain headers.
4. Registers the route in the **Runtime** layer with `mode: mock`, records audit event `route.promoted`, and returns the new route ready for editing or Markdown export.
