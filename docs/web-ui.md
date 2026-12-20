# Embedded Web UI Guide

**mockway** ships a zero-build browser UI embedded directly inside the Go binary (default: `http://localhost:4001`, or `http://localhost:<port>/_mockway/` in `--single-port` mode). Every button in the UI calls the Admin API (`/_admin/*`).

---

## 1. Routes Tab — Search, Filter, Toggle & Copy Commands

![Routes Tab](./images/ui-routes.png)

### Persistent Topbar
- **`SSE Live` indicator**: green when connected to `/_admin/events/stream`; auto-reconnects if the server restarts.
- **Scenario selector**: switch the global active scenario (`Default` or any repo/runtime scenario) in one click.
- **Fallback Proxy (`OFF`/`ON` + URL)**: toggle forwarding of unmatched requests to a real upstream without restarting.
- **`SQLite` badge**: appears automatically when `--state-db` persistence is enabled (hover to see the DB path).
- **`OpenAPI 3.1`**: downloads the live OpenAPI 3.1 YAML generated from your active mocks and scenarios.
- **`? DSL Help`**: opens the built-in offline cheat sheet (Section 6).
- **`Reset Runtime`** / **`Reload .md`**: revert all runtime changes or reload files from disk immediately.

### Per-Route Quick Actions
- **Inline `Mock | Proxy | Off` switch**: flip any route between mocked, proxied, or disabled in a single click.
- **`Edit`** / **`Flow`**: open the Route Editor Drawer on the Form or Visual Flow Preview tab.
- **`Trigger`**: manually fire a route's `## Chain` webhooks without sending a Data Plane request.
- **`Copy curl`**: copies a ready-to-run `curl` command (with path params, headers, query params, and synthesized JSON body from `## Request`) to test the route right away.
- **`Copy .md`** / **`Copy .hurl`**: copy the canonical Markdown file (ready to commit to Git) or a single-file `.hurl` flow including its `## Chain`.
- **`Revert`** (on `overridden` routes) / **`Delete`** (on `runtime` routes).

---

## 2. Creating Routes from Starter Templates (`+ New Route`)

![New Route with Starter Templates](./images/ui-new-route-templates.png)

You don't need to memorize the `.md` syntax to create mocks in runtime:
1. Click **`+ New Route`** in the top-right corner.
2. Pick one of the **Start from template** chips at the top of the drawer:
   - **`JSON Mock`** · **`Strict Contract`** · **`Webhook Chain`** · **`Reverse Proxy`** · **`SSE Stream`** · **`WebSocket`**
3. Customize the fields in **Form**, or switch to **Raw Markdown** — edits made in the Form sync automatically into canonical Markdown via `POST /_admin/routes/preview-markdown` so you can learn or copy the `.md` syntax as you go.
4. Click **`Apply to Runtime`**.

> Tip: When starting in **pure runtime mode** (no `--mocks` folder), the empty Routes view displays quick-start onboarding buttons directly on screen.

---

## 3. Visual Flow Preview

![Visual Flow Preview](./images/ui-editor-flow.png)

Click **`Flow`** on any route (or switch to the **Visual Flow Preview** sub-tab inside the Editor Drawer) to inspect the full lifecycle at a glance:
- Incoming `REQUEST` match rules (`method`, `path`, `headers`, `when`, `priority`)
- `CONTRACT` validation gate when `## Request` is defined
- `RESPONSE` (status, delay, body preview), `UPSTREAM PROXY`, or `SSE / WEBSOCKET STREAM`
- Sequential and branching `## Chain` webhook steps with delays, `when` conditions, and auth badges.

---

## 4. Scenarios Tab — Activate, Upload `.md`/`.zip` & Export

![Scenarios Tab](./images/ui-scenarios.png)

Each scenario card shows whether it comes from `repo` (disk) or `runtime`, lists the affected route IDs, and provides:
- **`Activate Globally`** / **`Deactivate`**
- Copyable **`X-Mock-Scenario: <name>`** header for isolated per-request testing
- **`Download .zip`** — exports the scenario as a ready-to-extract `scenarios/<name>/*.md` bundle
- **`Copy .md`** — copies all scenario Markdown files as JSON

### Uploading Scenarios at Runtime
Click **`Upload .md / .zip`** to load new scenarios without touching disk or restarting:
- Upload one or more `.md` route files (optionally providing a scenario name), **or**
- Upload a `.zip` archive (including multi-scenario `scenarios/<name>/*.md` bundles — symmetrical to **`Download .zip`**)
- Optionally check **"Activate globally after upload"** to switch to it immediately.

Click **`Save Runtime Overrides as Scenario`** to snapshot all current runtime edits into a named reusable scenario.

---

## 5. Live Inspector & Logs — Traffic, Validation, Chains & Record → Mock

![Inspector and Logs Tab](./images/ui-inspector.png)

The split Master–Detail Inspector updates live via SSE:
- **Filter bar**: filter by `All | Traffic | Audit`, free text (`path`, `route_id`, `action`, or `trace_id`), and status class (`2xx`, `4xx`, `5xx`), plus **Pause** and **Clear**.
- **Contract validation visibility**: traffic rows display `valid`, `warn:<N>`, or `strict:<N>` badges; the detail pane shows the full **Contract Validation** violations list.
- **Distributed tracing**: click any **`trace_id`** to filter every correlated traffic, chain, and audit event sharing that W3C trace.
- **Stream transcripts**: closed `mode: sse` and `mode: ws` sessions record their bounded frame transcript in the detail pane.
- **Chain timeline & partial replay**: inspect each webhook step's request/response payloads and click **`Replay Chain`** or **`Replay from here`** on any step to re-run from that point reusing earlier outputs.
- **Record → Mock (`Save as Mock`)**: turn any captured proxy or bypass call into an editable runtime mock in one click.

---

## 6. Built-in Offline `? DSL Help` Cheat Sheet

![DSL Cheat Sheet Modal](./images/ui-cheatsheet.png)

Click **`? DSL Help`** in the topbar at any time to open the offline 4-panel cheat sheet covering `.md` sections, matcher operators, `when` expressions, `{{...}}` templates/helpers, `## Request` keywords, and runtime control headers (`X-Mock-Scenario`, `X-Mock-Bypass`).

---

## 7. Deep Links (Shareable UI URLs)

You can bookmark or share direct URLs to specific UI views:
- `http://localhost:4001/#tab=scenarios` — open directly on **Scenarios**
- `http://localhost:4001/#tab=inspector` — open directly on **Inspector & Logs**
- `http://localhost:4001/#flow=payments-create` — open **Visual Flow Preview** for a route
- `http://localhost:4001/#edit=payments-create` — open **Route Editor** for a route
- `http://localhost:4001/#new=contract` — open **New Route** pre-loaded with a template (`json`, `contract`, `chain`, `proxy`, `sse`, `ws`)
- `http://localhost:4001/#help=1` — open the **DSL Cheat Sheet** modal
