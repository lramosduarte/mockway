# 06 — Embedded Browser Web UI Specification

> Defines the lightweight browser interface served directly by the **mockway** Go binary (`internal/ui` via `//go:embed`), with no desktop app and no Node build pipeline required.

---

## 1. Design & Implementation Principles

1. **Zero build friction**: implemented in **plain HTML + CSS + ES Module JavaScript** embedded via `//go:embed` (`internal/ui/assets/*`). A single `go build` produces the full binary + UI.
2. **100% Admin API client**: the UI holds no hidden business logic — every operation calls [`05-admin-api.md`](./05-admin-api.md) (`/_admin/*` or `<admin-prefix>/api/*`).
3. **Dual-port & single-port aware**: the server injects the API base path (`<meta name="mockway-api-base">`), so the exact same assets work at `http://localhost:4001/` and `https://host/_mockway/`.
4. **Fast dev/QA workflow**: minimal clicks to flip `Mock ↔ Proxy`, override a response JSON at runtime, switch scenarios, preview a chain flow diagram, and watch live traffic/OTEL traces.

---

## 2. Layout & Persistent Topbar

Three primary tabs (**`Routes`**, **`Scenarios`**, **`Inspector & Logs`**) beneath a persistent control header:

```text
┌───────────────────────────────────────────────────────────────────────────────────────┐
│ mockway  [● SSE Live]   Scenario: [ Default ▾ ]   Fallback Proxy: [OFF] https://...  │
│                         Runtime: 2 overrides [Reset]   [Reload .md]   [+ New Route]  │
├───────────────────────────────────────────────────────────────────────────────────────┤
│  [ Routes (5) ]   [ Scenarios (3) ]   [ Inspector & Logs (47) ]                      │
└───────────────────────────────────────────────────────────────────────────────────────┘
```

### Header Controls
- **SSE Indicator**: green (`Live`) when connected to `/_admin/events/stream`; amber (`Reconnecting...`) with exponential backoff on disconnect.
- **Global Scenario Selector**: dropdown listing `Default` + all disk and runtime scenarios (`POST /_admin/scenarios/:name/activate` or `deactivate`).
- **Global Fallback Proxy**: quick `ON/OFF` switch + editable target URL (`PATCH /_admin/config/fallback-proxy`).
- **Runtime Counter + Reset**: displays count of active runtime routes/overrides and resets back to repo defaults (`POST /_admin/runtime/reset`, with confirmation).
- **Reload `.md`**: calls `POST /_admin/reload` and surfaces success toast or per-file validation errors.
- **`OpenAPI 3.1`**: downloads live OpenAPI 3.1 YAML via `GET /_admin/export/openapi?format=yaml&include_scenarios=true`.
- **`? DSL Help`**: opens an offline 4-panel **Mockway DSL & UI Cheat Sheet** modal covering `.md` sections, matcher operators, `when` expressions, `{{...}}` templates/helpers, `## Request` keywords, and runtime headers.
- **`SQLite` badge**: shown when `--state-db` persistence is active.
- **`Git` badge**: shown when `--git-repo` sync is active (`Git: <ref>@<short-sha>`, amber if `last_error` is non-empty); topbar **Reload .md** becomes **Sync & Reload**.
- **Admin Token Authentication (when `--admin-token` is enabled)**: if the Admin API returns `401 unauthorized`, the UI displays a login modal that authenticates via `POST /_admin/auth/login` (setting an `HttpOnly` cookie used automatically by fetch, SSE, and `.zip` downloads) and shows a **Sign Out** button in the topbar.

---

## 3. Tab 1 — Routes

### Search & Filters
- Instant search across `id`, `name`, `match.path`, and `tags`.
- Quick filter chips by origin (`All`, `default`, `scenario`, `overridden`, `runtime`) and mode (`mock`, `proxy`, `sse`, `ws`, `off`).

### Route List
Each row displays:
1. **HTTP Method Badge** (`GET`, `POST`, `PUT`, `PATCH`, `DELETE`, `ANY`).
2. **Path + Name** (plus compact subtitle if `match.when` or `priority != 0`, e.g., `prio 10 · when: req.body.amount > 10000`).
3. **Origin Badge (`layer`)**:
   - `default` (neutral)
   - `scenario` (blue — with scenario name)
   - `overridden` (amber — indicates an underlying default exists)
   - `runtime` (purple — runtime-only route)
4. **Behavior Badges**:
   - Response status (e.g., `202`) + delay (`120ms`), or `SSE` / `WS` stream badges.
   - Contract validation badge (`strict` / `warn`) when `## Request` is defined.
   - `Chain (2 steps)` when webhooks are configured.
   - `times: 2` or `TTL: 14m` when ephemeral.
5. **Inline `Mock | Proxy | Off` Switch** (single click calls `PATCH /_admin/routes/:id/mode`).
6. **Quick Actions**:
   - **Edit / Override** (opens Editor Drawer)
   - **Flow** (opens directly on the Visual Flow Preview tab)
   - **Trigger Chain** (if `has_chain`, opens quick modal to test the chain manually)
   - **Revert** (if `overridden`) / **Delete** (if `runtime`)
   - **Copy `curl`** (ready-to-run `curl` command with path params, headers, query, and sample body)
   - **Copy `.md`** (`GET /_admin/routes/:id/export` → clipboard or download)
   - **Copy `.hurl`** (`GET /_admin/export/hurl?route=:id` → clipboard)
- **Empty State Onboarding (pure-runtime mode)**: when zero routes exist, displays quick-start CTAs (*Create JSON Mock*, *Create Webhook Chain*, *Upload Scenario*, *Open DSL Cheat Sheet*).

---

## 4. Drawer / Modal — Route Editor & Visual Flow Diagram

Clicking **"+ New Route"** or **"Edit / Override"** opens a wide drawer with **3 synchronized sub-tabs** (and, when creating a new route, a **Start from template** chip bar offering `JSON Mock`, `Strict Contract`, `Webhook Chain`, `Reverse Proxy`, `SSE Stream`, and `WebSocket` presets):

### Sub-tab A: Form Editor
- **General**: `id`, `name`, `mode` (`mock`/`proxy`/`sse`/`ws`/`off`), `priority`, `tags`, `times`, `ttl`.
- **Match**: `method`, `path`, key/value rows for `headers`, `query`, `body_json`, and `when` expression input with quick operator hints.
- **Request Contract** (collapsible): `validate` (`warn`/`strict`/`off`), `error_status`, and JSON field rule editors for `headers`, `query`, and `body`.
- **Proxy** (collapsible): `target`, `strip_prefix` / `rewrite_path`, `preserve_host`, `set_headers`.
- **Response**: `status`, `delay`, `headers`, `body_type` selector (`json`/`xml`/`text`/`html`/`raw`), and payload editor with **"Format JSON"** button and template-tolerant JSON lint indicator.
- **Stream** (shown for `sse`/`ws` or collapsible): JSON/YAML configuration for `heartbeat`, `close_after`, `loop`, `events`, `on_connect`, and `on_message`.
- **Chain Builder**: reorderable step cards (`+ Add Step`) with `id`, `name`, `delay`, `when`, `method`, `url`, `auth` (dropdown `none`/`bearer`/`basic`/`api-key`/`hmac-sha256`/`preset` showing relevant inputs), `propagate_trace`, `continue_on_error`, `retries`, and body editor.
- For `overridden` routes, includes **"View original (default)"** toggle for quick diffing.

### Sub-tab B: Raw Markdown
- Monospace editor showing the route in `.md` format (`03-markdown-dsl.md`), automatically synchronized from the Form via `POST /_admin/routes/preview-markdown` when switching tabs (plus a manual **Sync from Form** button).
- Allows pasting a `.md` file directly and saving via `Content-Type: text/markdown` to `POST /_admin/routes` or `PUT /_admin/routes/:id`.
- Renders backend validation errors inline above the editor.

### Sub-tab C: Visual Flow Preview (Diagram)
Rendered directly in the browser using lightweight **inline SVG/HTML** (no heavy external graph dependencies) from the route definition:

```text
┌──────────────────────────────────────────────┐
│  REQUEST                                     │
│  POST /v1/payments/:merchantId               │
│  headers: x-api-key: *                       │
│  when: req.body.amount > 10000    [prio 10]  │
└──────────────────────┬───────────────────────┘
                       │
                       ▼  delay: 100ms
┌──────────────────────────────────────────────┐
│  RESPONSE   202 Accepted   (application/json)│
│  status: "UNDER_REVIEW"                      │
└──────────────────────┬───────────────────────┘
                       │  async · delay: 500ms
                       │  when: req.body.callback_url != ""
                       ▼
┌──────────────────────────────────────────────┐
│  STEP 1 · auth                               │
│  POST {{env.APP_BASE_URL}}/oauth/token       │
│  continue_on_error: true                     │
└──────────┬───────────────────────┬───────────┘
           │                       │
  delay 2s │                       │ delay 1s
  when:    │                       │ when:
  status   │                       │ status >= 400
  == 200   │                       │ || error != ""
           ▼                       ▼
┌─────────────────────┐ ┌─────────────────────┐
│ STEP 2 · webhook_ok │ │ STEP 3 · webhook_err│
│ POST callback_url   │ │ POST /webhooks/fail │
│ auth: Bearer        │ │ auth: none          │
└─────────────────────┘ └─────────────────────┘
```

**Visual branching heuristic:**
- Consecutive steps whose `when` expressions reference the same upstream step (e.g., `steps.auth.*`) render side-by-side as conditional branches from that node; otherwise steps flow sequentially with `delay` and `when` labels on the connecting edges.
- In `proxy` mode, renders `REQUEST → PROXY (rewrite/headers + OTEL) → UPSTREAM TARGET`.
- When `## Request` is defined, displays a `CONTRACT VALIDATION (strict/warn)` node between `REQUEST` and `RESPONSE`/`PROXY`/`STREAM`.
- In `sse` / `ws` mode, renders `REQUEST → SSE/WS STREAM` with event count / hook summary.

---

## 5. Tab 2 — Scenarios

- Card grid listing all scenarios (`source: disk` and `source: runtime`).
- Each card shows:
  - Name, `repo` (disk) or `runtime` badge, and **`ACTIVE`** indicator if globally enabled.
  - Summary list of routes overridden or added by the scenario.
  - **"Activate Globally"** (or **"Deactivate"**) button.
  - Copyable header snippet: `X-Mock-Scenario: <name>` for per-request isolation.
  - **"Download `.zip`"** (`GET /_admin/scenarios/:name/export?format=zip`), **"Copy `.md`"** (`GET /_admin/scenarios/:name/export`), and (for runtime scenarios) **"Delete"**.
- Top-right CTAs: **"Upload .md / .zip"** (`POST /_admin/scenarios/import`, supporting single/multiple `.md` files or multi-scenario `.zip` bundles with optional immediate activation) and **"Save current overrides as Scenario"** (`POST /_admin/scenarios` with `from_runtime: true`).

---

## 6. Tab 3 — Live Inspector & Logs

Split Master–Detail workspace fed live by SSE (`/_admin/events/stream`):

### Left Pane — Live Feed
- **Controls**: Pause/Resume auto-scroll, Clear buffer (`DELETE /_admin/events`), type filter (**`All` | `Traffic` | `Audit`**), text filter (path/route/action/`trace_id`), and status filter (`2xx`, `4xx`, `5xx`, `proxy`).
- **Traffic Row (`traffic`)**: timestamp (`HH:MM:SS.mmm`), method, path, color-coded status, latency (`ms`), origin badge (`default`, `scenario: X`, `runtime`, `proxy`, `bypass`, `sse`, `ws`, `404`), validation status badge (when contract validation ran), and live Chain indicator dot (pulsing while `running`, green `succeeded`, red `failed`).
- **Audit Row (`audit`)**: timestamp, `AUDIT` badge, action (`route.mode_changed`, `scenario.activated`, `route.expired`, etc.), summary, and `actor`.

### Right Pane — Event Detail
For `traffic` events:
- **Header**: `event_id`, `request_id`, **`trace_id` / `span_id` (clickable to filter all events sharing that trace, with Copy button)**, matched layer/route, latency, upstream URL (if proxy), and **"Save as Mock"** button (`POST /_admin/events/:id/promote` — opens the editor pre-populated with the promoted route).
- **Sub-tabs**:
  1. **Request**: method, full URL, headers, pretty-printed JSON body with Copy button, and **Contract Validation** violation table when `validation` is present.
  2. **Response**: status, headers, pretty-printed body (or formatted SSE/WebSocket frame transcript for streaming events), and visual badge if `truncated: true`.
  3. **Chain Timeline** (when `chain_run_id` is present): live step-by-step view showing status (`reused`, `waiting_delay`, `running`, `succeeded`, `failed`, `skipped`), `span_id`, delay, attempts, latency, expandable request/response payloads, **"Replay Chain"** button (`POST /_admin/chains/:runId/replay`), and per-step **"Replay from here"** button (`{"from_step": "<step_id>"}`).

For `audit` events:
- Displays `timestamp`, `trace_id`, `action`, `actor`, `target_id`, `summary`, and full `details` JSON.
