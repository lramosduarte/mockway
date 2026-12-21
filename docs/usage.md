# Practical Usage Guide — mockway

This guide covers CLI commands, Admin API workflows, OpenAPI/Redoc/Hurl import & export, SQLite `--state-db`, proxy/bypass, and production container deployment.

> **New to writing `.md` mocks or using the browser UI?**
> - Start with the [**Mock Language Guide (`.md` Cookbook)**](./mock-language.md) for copy-paste `.md` recipes and a 1-page cheat sheet.
> - See the [**Embedded Web UI Guide**](./web-ui.md) for a visual walkthrough with screenshots.
> - Browse the [**Examples Walkthrough**](../examples/README.md) to try the sample suite right away.

---

## 1. Starting with Repository Default Mocks

Given a `mocks/` folder containing `default/` and `scenarios/` (see [`examples/mocks/`](../examples/mocks/)):

```bash
mockway serve \
  --mocks ./examples/mocks \
  --port 4000 \
  --admin-port 4001 \
  --watch
```

Immediately on startup:
- All `.md` files under `mocks/default/` are **active automatically**.
- Scenarios under `mocks/scenarios/` are **loaded and ready** to activate.
- **Data Plane (Application traffic)**: `http://localhost:4000`
- **Web UI (Browser)**: `http://localhost:4001`
- **Admin API**: `http://localhost:4001/_admin/...`

Calling a `default` route right away (with a W3C `traceparent` header):

```bash
curl -X POST http://localhost:4000/v1/payments/merchant-42 \
  -H "Content-Type: application/json" \
  -H "X-Api-Key: dev-key" \
  -H "traceparent: 00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" \
  -d '{
    "amount": 5000,
    "currency": "USD",
    "callback_url": "http://localhost:8080/webhooks/payments"
  }'
```

The server responds `202 Accepted` using `default/payments/create.md` and asynchronously executes its `## Chain` (fetching an OAuth token, then sending the approval webhook while propagating the same OTEL `trace_id` with new child spans).

---

## 2. Overriding a Default Mock at Runtime

When the server is already running (locally or in QA) and you want to override `POST /v1/payments/:merchantId` without editing files or redeploying:

### Option A — Via Admin API with JSON

```bash
curl -X PUT http://localhost:4001/_admin/routes/payments-create \
  -H "Content-Type: application/json" \
  -H "X-Actor: dev-local" \
  -d '{
    "name": "Create payment (manual override)",
    "mode": "mock",
    "match": {
      "method": "POST",
      "path": "/v1/payments/:merchantId"
    },
    "response": {
      "status": 202,
      "delay": "50ms",
      "headers": { "content-type": "application/json" },
      "body": {
        "payment_id": "pay_custom_999",
        "status": "MANUAL_OVERRIDE",
        "merchant_id": "{{req.params.merchantId}}"
      }
    }
  }'
```

In the browser UI, the route immediately shows the **`overridden`** badge.

### Option B — Via Admin API with Raw Markdown

```bash
curl -X POST http://localhost:4001/_admin/routes \
  -H "Content-Type: text/markdown" \
  --data-binary @- <<'EOF'
---
id: payments-create
name: Instant approval override
mode: mock
match:
  method: POST
  path: /v1/payments/:merchantId
---

## Response
```yaml
status: 201
```
```json
{
  "payment_id": "pay_{{random_id}}",
  "status": "APPROVED_INSTANT",
  "fee": 0
}
```
EOF
```

### Option C — In the Browser Web UI
1. Open `http://localhost:4001`.
2. Click **Edit / Override** on `POST /v1/payments/:merchantId` (`default`).
3. Edit the JSON (or switch to the **Raw Markdown** tab) and save to runtime.

### Reverting Back to Repository Defaults

```bash
# Revert a single overridden route
curl -X POST http://localhost:4001/_admin/routes/payments-create/revert

# Or reset ALL runtime overrides and runtime-only routes
curl -X POST http://localhost:4001/_admin/runtime/reset
```

---

## 3. Adding a Brand-New Route & Webhook at Runtime

Add an endpoint that does not exist in `default/` yet:

```bash
curl -X POST http://localhost:4001/_admin/routes \
  -H "Content-Type: text/markdown" \
  --data-binary @- <<'EOF'
---
id: refund-runtime
name: Quick refund (runtime)
mode: mock
match:
  method: POST
  path: /v1/refunds
---

## Response
```yaml
status: 202
```
```json
{
  "refund_id": "ref_{{random_id}}",
  "payment_id": "{{req.body.payment_id}}",
  "status": "PROCESSING"
}
```

## Chain

### 1. Notify refund completed
```yaml
delay: 1s
method: POST
url: "{{req.body.callback_url}}"
auth:
  type: preset
  name: default_webhook
headers:
  content-type: application/json
```
```json
{
  "event": "refund.completed",
  "refund_id": "{{res.body.refund_id}}",
  "payment_id": "{{req.body.payment_id}}"
}
```
EOF
```

Promote it to Git whenever you are happy with it:

```bash
curl http://localhost:4001/_admin/routes/refund-runtime/export > mocks/default/payments/refund.md
```

---

## 4. Conditional Routes & Chain Branching (Style A)

When the same endpoint must respond differently depending on request data (e.g., high-value payments enter manual review and trigger a different webhook chain), define a route with higher `priority` and a `match.when` expression (see [`examples/mocks/default/payments/create-high-value.md`](../examples/mocks/default/payments/create-high-value.md)):

- `amount: 5000` ($50.00) → matches `payments-create` (`priority: 0`) → responds `PENDING` and sends the approval webhook.
- `amount: 25000` ($250.00) → matches `payments-create-high-value` (`priority: 10`, `when: req.body.amount > 10000`) → responds `UNDER_REVIEW`, waits `500ms` to call `/oauth/token`, and:
  - if `steps.auth.status == 200`, waits `2s` and sends the reviewed webhook;
  - if `steps.auth.status >= 400 || steps.auth.error != ""`, waits `1s` and alerts `/webhooks/failures`.

In the **Web UI**, open the route and click **Flow** to inspect the full visual diagram (Match → Response → Chain steps, delays, and branches).

---

## 5. Testing Retries with Ephemeral Overrides (`times` and `ttl`)

To verify that your client retries twice and succeeds on the 3rd attempt, create a runtime override with `times: 2`:

```bash
curl -X PUT http://localhost:4001/_admin/routes/payments-create \
  -H "Content-Type: application/json" \
  -d '{
    "mode": "mock",
    "times": 2,
    "match": { "method": "POST", "path": "/v1/payments/:merchantId" },
    "response": {
      "status": 500,
      "body": { "error": "temporary_gateway_error" }
    }
  }'
```

- **1st call**: returns `500` (`remaining_times: 1`)
- **2nd call**: returns `500` (`remaining_times: 0` → override automatically evicted)
- **3rd call**: automatically falls back to `default` (`202` + webhook chain).

Add `"ttl": "30m"` on shared QA environments so temporary overrides clean themselves up automatically.

---

## 6. Working with Scenarios

Scenarios live in `mocks/scenarios/<name>/` and contain only the diff over `default/`.

### Activate Globally (UI or API)

```bash
# List available scenarios
curl http://localhost:4001/_admin/scenarios

# Activate "insufficient-funds" globally
curl -X POST http://localhost:4001/_admin/scenarios/insufficient-funds/activate

# Return to defaults
curl -X POST http://localhost:4001/_admin/scenarios/deactivate
```

### Scope Per Request (Shared QA / Parallel CI)

```bash
# Uses "fraud-review" only for this request
curl -X POST http://localhost:4000/v1/payments/merchant-42 \
  -H "X-Mock-Scenario: fraud-review" \
  -H "X-Api-Key: dev-key" \
  -H "Content-Type: application/json" \
  -d '{"amount": 500000, "callback_url": "http://localhost:8080/webhooks/payments"}'

# Concurrent requests without the header keep receiving default behavior
```

### Snapshot Current Runtime Overrides as a Reusable Scenario

```bash
curl -X POST http://localhost:4001/_admin/scenarios \
  -H "Content-Type: application/json" \
  -d '{
    "name": "installment-12x-bug",
    "from_runtime": true
  }'

# Download the full scenario as a ready-to-unzip Markdown bundle (scenarios/<name>/*.md)
curl -o installment-12x-bug.zip \
  "http://localhost:4001/_admin/scenarios/installment-12x-bug/export?format=zip"

# Upload .md files or a .zip bundle back into runtime (or use "Upload .md / .zip" in the Web UI)
curl -X POST http://localhost:4001/_admin/scenarios/import \
  -F "name=checkout-timeout" \
  -F "activate=true" \
  -F "files=@./checkout-timeout.md"

curl -X POST "http://localhost:4001/_admin/scenarios/import" \
  -H "Content-Type: application/zip" \
  --data-binary @installment-12x-bug.zip
```

### Partial Chain Replay (Starting from a Specific Step)

If step 1 (`auth`) succeeded but step 2 (`notify`) failed while debugging a webhook consumer, replay from step 2 without re-running step 1 (prior step outputs like `{{steps.auth.body.access_token}}` are reused automatically):

```bash
curl -X POST http://localhost:4001/_admin/chains/chn_01JXYZ.../replay \
  -H "Content-Type: application/json" \
  -d '{
    "from_step": "notify",
    "skip_delay": true
  }'
```

---

## 7. Proxy / Bypass Mode & Record → Mock

### Toggle a Single Route to Proxy at Runtime

`GET /v1/customers/:customerId` already defines `proxy.target`. Forward only that route to the real upstream while keeping payments mocked:

```bash
curl -X PATCH http://localhost:4001/_admin/routes/customers-get/mode \
  -H "Content-Type: application/json" \
  -d '{"mode": "proxy"}'
```

Or click the inline **`Proxy`** toggle in the Web UI.

### Bypass Mock for a Single Request

```bash
curl http://localhost:4000/v1/customers/cus_123 \
  -H "X-Mock-Bypass: true"
```

### Enable Global Fallback Proxy

```bash
curl -X PATCH http://localhost:4001/_admin/config/fallback-proxy \
  -H "Content-Type: application/json" \
  -d '{
    "enabled": true,
    "target": "https://api-dev.example.local"
  }'
```

### Promote a Real Proxied Call to a Mock (Record → Mock)

1. Trigger the request through the proxy.
2. In the browser **Inspector & Logs** tab (`http://localhost:4001`), select the event and click **Save as Mock** — or via API:

```bash
curl -X POST http://localhost:4001/_admin/events/evt_01JXYZ.../promote
```

---

## 8. Deploying with Mocks, Structured Logs, and OpenTelemetry

In Docker, Kubernetes, or Cloud Run (single HTTP port + JSON logs + OTEL):

```bash
mockway serve \
  --mocks /app/mocks \
  --port 8080 \
  --single-port \
  --admin-prefix /_mockway \
  --admin-token "$MOCKWAY_ADMIN_TOKEN" \
  --log-format json \
  --log-file /var/log/mockway/events.jsonl \
  --otel-endpoint http://otel-collector:4318 \
  --otel-service-name payments-mock
```

When `--admin-token` is set, API clients authenticate with `Authorization: Bearer <token>` (or `X-Admin-Token: <token>`), and browser users sign in via the Web UI modal (`POST /_admin/auth/login`).

- **Data Plane**: `https://mocks.dev.internal/v1/...`
- **Web UI**: `https://mocks.dev.internal/_mockway/`
- **Admin API**: `https://mocks.dev.internal/_mockway/api/routes`
- **Observability**: every request (`traffic`), webhook step (`chain`), and admin mutation (`audit`) is logged with `trace_id` and `span_id` on `stdout`, optionally persisted to JSONL, and streamed live to the browser Inspector (filterable by `?trace_id=`).

Validate all repository `.md` files in CI before deploying:

```bash
mockway validate --mocks ./mocks --strict
```

---

## 9. Request Contract Validation (`## Request`)

Add a `## Request` YAML section to any route to validate incoming headers, query parameters, and JSON body fields (including dot-notation like `customer.email`) at runtime:

- `validate: warn` (default when `## Request` is present): adds `X-Mockway-Validation: warn`, logs at `WARN` level, records violations in the Inspector, and proceeds normally.
- `validate: strict`: returns `error_status` (default `400`) with a flat JSON envelope (`{"error":"request_validation_failed","violations":[...]}`), sets `X-Mockway-Validation: failed`, does **not** trigger `## Chain`, does **not** forward proxy traffic or open streams, and does **not** consume `times`.
- `validate: off`: keeps the contract for documentation and OpenAPI export without enforcing at runtime.
- `X-Mock-Bypass: true` skips contract validation.

---

## 10. OpenAPI 3.x & Redoc Import / Export

Generate Markdown routes (including `## Request` contracts and `## Response` examples) from an existing OpenAPI 3.0/3.1 file, URL, or Redoc HTML page:

```bash
# Import OpenAPI 3.x (YAML/JSON file or http/https URL) + optional 4xx/5xx error scenarios
mockway import openapi \
  --input ./openapi.yaml \
  --out ./mocks \
  --validate warn \
  --with-error-scenarios

# Import directly from a Redoc HTML page (embedded state, Redoc.init, or <redoc spec-url>)
mockway import redoc \
  --input ./docs.html \
  --out ./mocks

# Export mocks/ to OpenAPI 3.1 (YAML or JSON) for Redoc / Swagger UI
mockway export openapi \
  --mocks ./mocks \
  --out ./openapi-3.1.yaml \
  --format yaml \
  --include-scenarios
```

You can also download the live OpenAPI 3.1 spec from a running server via the Admin API (or the **OpenAPI 3.1** button in the Web UI):

```bash
curl "http://localhost:4001/_admin/export/openapi?format=yaml&include_scenarios=true"
```

### Hurl (`.hurl`) Single-File Import & Export (with `## Chain`)

Hurl files naturally describe sequential HTTP requests, captures, and assertions. Mockway supports importing and exporting single `.hurl` files:

```bash
# Import a .hurl file: entry #1 becomes the route (## Request + ## Response),
# entries #2..N become ## Chain steps (translating [Captures] into {{res.body.*}} / {{steps.<id>.body.*}})
mockway import hurl \
  --input ./payments-flow.hurl \
  --out ./mocks \
  --mode chain \
  --route-id payments-flow

# Or generate one standalone .md route per Hurl entry
mockway import hurl --input ./collection.hurl --out ./mocks --mode routes

# Export a single route (with its ## Chain) or the entire mocks/ folder to one .hurl file
mockway export hurl \
  --mocks ./examples/mocks \
  --route payments-create \
  --base-url http://localhost:4000 \
  --out ./payments-create.hurl

# Or export via Admin API (also available via "Copy .hurl" in the Web UI)
curl "http://localhost:4001/_admin/export/hurl?route=payments-create&base_url=http://localhost:4000"
```

---

## 11. Optional SQLite Runtime Persistence (`--state-db`)

By default, runtime routes, runtime scenarios, and active scenario selection live in memory. Pass `--state-db` (or `MOCKWAY_STATE_DB`) to persist runtime state across restarts in a pure-Go SQLite database (`CGO_ENABLED=0`, WAL mode):

```bash
mockway serve \
  --mocks ./examples/mocks \
  --state-db ./data/mockway-state.db
```

- Preserves runtime routes/overrides (including `remaining_times` and absolute `expires_at`), runtime scenarios, active scenario, and runtime fallback proxy overrides across restarts and `--watch` reloads.
- Explicit `--scenario` or `--fallback-proxy` CLI flags take precedence on startup and synchronize the database.
- `POST /_admin/runtime/reset` clears persisted runtime state as well.

---

## 12. Mocked SSE & WebSocket Endpoints (`mode: sse` / `mode: ws`)

Define streaming routes using `mode: sse` or `mode: ws` with a `## Stream` YAML section (see [`examples/mocks/default/payments/events-sse.md`](../examples/mocks/default/payments/events-sse.md) and [`examples/mocks/default/realtime/chat-ws.md`](../examples/mocks/default/realtime/chat-ws.md)):

```bash
# Consume the example SSE payment lifecycle stream
curl -N -H "X-Api-Key: demo-key" http://localhost:4000/v1/payments/pay_123/events
```

- Both SSE and WebSocket routes run `## Request` contract validation **before** sending SSE headers or upgrading to HTTP `101`.
- Graceful shutdown closes active SSE connections cleanly and sends WebSocket `1001 Going Away`.
- A bounded transcript (capped at `inspector.max_body_bytes`) is recorded into the Inspector upon stream closure.

---

## 13. Multi-Directory `--mocks` Overlays & Git Repository Sync

### Layer Multiple Mock Directories (Platform Base + Squad Overrides)

Pass `--mocks` multiple times (or colon-separated in `MOCKWAY_MOCKS_DIR`) so later directories override earlier ones by route `id`, while merging `scenarios/` and `_config.yaml`:

```bash
mockway serve \
  --mocks /mocks-platform \
  --mocks /mocks-squad \
  --watch
```

### Sync Directly from a Public or Private Git Repository

Works 100% in pure Go (`CGO_ENABLED=0`) inside the `distroless` container — no `git` or `ssh` binary needed:

```bash
# Public repository (HTTPS) + 60s polling
mockway serve \
  --git-repo https://github.com/org/platform-mocks \
  --git-ref main \
  --git-path mocks \
  --git-poll 60s

# Private repository with HTTPS Token (PAT / GitLab Deploy Token) + local squad overlay
mockway serve \
  --git-repo https://github.com/org/private-mocks.git \
  --git-ref main \
  --git-path mocks \
  --git-token-file /run/secrets/git_token \
  --git-poll 60s \
  --git-webhook-secret "$MOCKWAY_GIT_WEBHOOK_SECRET" \
  --mocks ./squad-overrides \
  --watch \
  --state-db /data/state.db

# Private repository with SSH Deploy Key (read-only)
mockway serve \
  --git-repo git@github.com:org/private-mocks.git \
  --git-ref main \
  --git-path mocks \
  --git-ssh-key-file /run/secrets/deploy_key \
  --git-ssh-known-hosts /run/secrets/known_hosts \
  --git-poll 60s
```

- **Instant push updates (webhook)**: point a GitHub (`X-Hub-Signature-256`) or GitLab (`X-Gitlab-Token`) push webhook at `POST /_admin/webhooks/git` with `--git-webhook-secret` (isolated from `--admin-token`).
- **Safe reloads**: if a newly pushed commit contains an invalid `.md`, mockway rejects the reload, keeps the previous valid snapshot active, records a `git.sync_failed` audit event, and surfaces `git_sync.last_error` in `GET /_admin/status` and the Web UI topbar.
- **Manual sync**: call `POST /_admin/git/sync` or click **Sync & Reload** in the Web UI.

### Corporate Docker Compose Example (Custom Volume + SQLite)

```yaml
services:
  mockway:
    image: ghcr.io/lramosduarte/mockway:latest
    ports:
      - "4000:4000"
      - "4001:4001"
    environment:
      MOCKWAY_MOCKS_DIR: /mocks-platform:/mocks-squad
      MOCKWAY_STATE_DB: /data/state.db
      MOCKWAY_WATCH: "true"
      MOCKWAY_ADMIN_TOKEN: "${MOCKWAY_ADMIN_TOKEN}"
    volumes:
      - ./platform-mocks:/mocks-platform:ro
      - ./squad-mocks:/mocks-squad:ro
      - mockway_state:/data

volumes:
  mockway_state:
```

---

## 14. Local Testing, GitHub Actions & Ephemeral Environments

### One-Shot Ephemeral Test Runner (`mockway run`)

Start **mockway** for the exact lifetime of a test command with zero shell boilerplate. It binds free ephemeral ports (`--port 0`, `--admin-port 0` via `net.Listen`), injects `MOCKWAY_URL`, `MOCKWAY_PORT`, `MOCKWAY_ADMIN_URL`, and `MOCKWAY_ADMIN_PORT` into the child process, propagates the exact exit code, and shuts down cleanly:

```bash
mockway run \
  --mocks ./examples/mocks \
  --scenario fraud-review \
  --dump-events-on-fail ./artifacts/mockway-events.jsonl \
  -- go test -v ./e2e/...
```

- Use `--no-admin` if you want a pure Data Plane instance with no Control Plane port (`MOCKWAY_ADMIN_URL` is omitted, while `--dump-events-on-fail` still dumps captured events from the in-memory Inspector).
- Operational CI flags (`--ephemeral` / `--ci`, `--no-ui`, `--no-admin`) **never** disable or alter scenario-defined behavior such as `delay` or `## Request` validation rules.

### Flexible Fixtures (`--mocks` & `--scenario-file`)

For isolated test suites you do not need to create a full `default/` + `scenarios/` directory tree:
- `--mocks` accepts a structured directory, a **flat directory** of `.md` files, a **single `.md` file**, or a **`.zip` bundle**.
- `--scenario-file` loads a standalone `.md` file, flat directory, or exported `.zip` scenario bundle on top of base defaults. If it introduces a single scenario and `--scenario` is omitted, that scenario is activated automatically; if a `.zip` contains multiple scenarios, all are loaded (pass `--scenario <name>` to activate one globally or use `X-Mock-Scenario`).

```bash
mockway run \
  --mocks ./testdata/base-routes \
  --scenario-file ./testdata/checkout-timeout.zip \
  -- hurl --test --variable base_url=$MOCKWAY_URL ./testdata/checkout.hurl
```

### Deterministic Webhook Synchronization (`POST /_admin/chains/wait`)

Avoid `sleep` in tests asserting asynchronous `## Chain` deliveries:

```bash
# Wait up to 5s for all active webhook chains (or filter by chain_id / event_id)
curl -f -X POST "$MOCKWAY_ADMIN_URL/chains/wait?timeout=5s"
# Returns 200 OK {"drained": true, ...} or 408 Request Timeout {"drained": false, ...}
```

### `distroless`-Friendly Health & Readiness Probes (`healthcheck` / `wait`)

`GET /_admin/health` (liveness) and `GET /_admin/ready` (readiness; returns `503` during graceful shutdown) are unauthenticated. Because the container image is `distroless` (no `curl`/`sh`), use the built-in subcommands:

```yaml
services:
  mockway:
    image: ghcr.io/lramosduarte/mockway:latest
    ports:
      - 4000:4000
      - 4001:4001
    env:
      MOCKWAY_MOCKS_DIR: /mocks
      MOCKWAY_SCENARIO: gateway-outage
      MOCKWAY_EPHEMERAL: "true"
    options: >-
      --health-cmd "/usr/local/bin/mockway healthcheck --url http://127.0.0.1:4001/_admin/ready"
      --health-interval 2s
      --health-timeout 2s
      --health-retries 10
```

When running with `--no-admin`, probe the Data Plane TCP socket directly:

```bash
mockway wait --tcp 127.0.0.1:4000 --timeout 15s
```

### Ephemeral Ports & `--addr-file`

Pass `--port 0 --addr-file /tmp/mockway-addrs.json` to let the OS assign free ports and atomically write the resolved `data_url`, `admin_url`, `health_url`, and `ready_url` JSON file (automatically removed on graceful shutdown).

---

## 15. AI Agents: Offline Embedded Docs, Agent Skill & `llms.txt`

Every **mockway** binary embeds its canonical operational documentation and Agent Skill (`SKILL.md`) via `//go:embed`, so AI coding agents (Claude Code, Antigravity/Gemini, Codex, Cursor, etc.) working in *other* repositories can learn the exact syntax for the installed version completely offline:

```bash
# Print the concise AI Agent Skill / quick reference (default topic)
mockway docs

# Print a specific offline reference
mockway docs dsl       # Mock Language Cookbook & Cheat Sheet
mockway docs cli       # CLI, Admin API & Deployment Guide
mockway docs api       # Complete /_admin/* HTTP contract
mockway docs llms      # Curated llms.txt index
mockway docs all       # Combined skill + dsl + cli + api
mockway docs --list    # List all embedded topics

# Install the open Agent Skill (SKILL.md) into a project or user home directory
mockway skill install                          # writes .agents/skills/mockway/SKILL.md
mockway skill install --target claude,gemini   # targets specific agents
mockway skill install --target all --global    # installs globally for all supported agents
mockway skill install --out ./my-skills/mockway --force
```

For web-enabled agents, Context7, or IDE `@Docs`, the repository root also ships [`llms.txt`](../llms.txt), indexing only stable DSL, CLI, and Admin API references (excluding WIP proposals).
