# 07 — Planned Features & Design Proposals (WIP)

> **Status:** `WIP — Under Review`
>
> Starting after `v0.3`, **mockway** evolves through focused, independent feature specifications rather than numbered phases. Every feature listed here is a **work-in-progress design proposal** kept under review until approved for implementation.

---

## 1. Visual Scenario Request Graph & Flow Preview (`WIP — Under Review`)

### 1.1 Problem & Motivation
As a mock suite grows across `default/`, `scenarios/`, runtime overrides, `## Request` contracts, proxies, streams (`sse`/`ws`), and async `## Chain` callbacks, reading individual `.md` files or flat route lists makes it hard to answer at a glance:
- *"When I activate scenario `fraud-review` or `gateway-outage`, what exact request/response flow will happen across all endpoints?"*
- *"Which routes are overridden vs inherited from `default/` vs disabled (`mode: off`)?"*
- *"Which endpoints trigger async webhook chains, conditional branches (`when`), or forward traffic to an upstream proxy?"*

Today, **mockway** already renders a single-route **Visual Flow Preview** inside the Route Editor Drawer (`06-web-ui.md`, Section 4). This feature extends that concept to a **scenario-wide and topology-wide interactive request graph**.

---

### 1.2 Proposed User Experience (Web UI)

1. **Entry points**:
   - **Scenarios tab**: each scenario card gets a **"Graph Preview"** button (opening a full-width Scenario Graph modal/drawer or dedicated sub-view).
   - **Routes tab**: a **`List | Graph`** view toggle showing the currently active effective topology (`default` + active scenario + runtime overrides).
2. **Scope controls**:
   - **Diff only** (default in Scenarios tab): highlights only routes added, overridden, or disabled by the selected scenario.
   - **Full effective view**: renders all effective routes, showing inherited `default/` routes muted and scenario/runtime overrides visually emphasized.
   - **Tag / path filter**: filter the graph by tag (e.g., `payments`) or path prefix (`/v1/payments`).
3. **Interactive inspection**:
   - Clicking a **Route / Request node** opens a side summary card with match rules (`headers`, `query`, `when`), `## Request` contract, sample payload, quick **"Edit Route"**, **"Copy .hurl"**, and **"Copy .md"**.
   - Clicking a **Chain Step node** displays URL, `delay`, `when`, auth mode, and retries.
   - **Export actions**: **"Copy Mermaid (`.mmd`)"** (ready to paste in GitHub PRs, Linear, Notion, or docs) and **"Download SVG"**.
4. **Optional Phase-2 enhancement (Live Trace Overlay)**:
   - When the Inspector SSE stream is active, highlight the actual edges traversed by the most recent request or a selected `trace_id` (including strict contract failures and active chain step states).

---

### 1.3 Graph Anatomy & Example Preview (Mermaid)

Every route inside a scenario expands into a deterministic left-to-right flow showing entry conditions, contract gate, execution mode, and downstream webhooks/upstreams:

```mermaid
flowchart LR
  subgraph Scenario["Scenario: fraud-review (effective diff)"]
    direction LR
    REQ_PAY["POST /v1/payments/:merchantId<br/>prio 10 · when: amount &gt; 10000<br/>[scenario override]"]
    VAL_PAY{"## Request<br/>validate: strict"}
    ERR_PAY["HTTP 422<br/>request_validation_failed"]
    RES_PAY["HTTP 202 Accepted<br/>delay: 100ms<br/>status: UNDER_REVIEW"]
    STEP_1["Chain #1 · auth<br/>POST /oauth/token<br/>delay: 500ms"]
    STEP_2["Chain #2 · notify_ok<br/>when: steps.auth.status == 200<br/>Bearer token"]
    STEP_3["Chain #3 · notify_err<br/>when: steps.auth.status &gt;= 400"]

    REQ_PAY --> VAL_PAY
    VAL_PAY -->|invalid| ERR_PAY
    VAL_PAY -->|valid| RES_PAY
    RES_PAY -.->|async| STEP_1
    STEP_1 -->|status == 200| STEP_2
    STEP_1 -->|status >= 400| STEP_3

    REQ_CUS["GET /v1/customers/:customerId<br/>[inherited: default]"]
    PRX_CUS["Reverse Proxy<br/>https://api-dev.customers.local"]
    REQ_CUS -->|mode: proxy| PRX_CUS

    REQ_SSE["GET /v1/payments/:id/events<br/>[inherited: default]"]
    STR_SSE["SSE Stream<br/>2 events · hb 15s"]
    REQ_SSE -->|mode: sse| STR_SSE
  end
```

#### Visual Encoding Legend
| Element | Meaning |
| --- | --- |
| Solid edge (`-->`) | Synchronous HTTP request / response / proxy path |
| Dashed edge (`-.->`) | Asynchronous `## Chain` webhook dispatch |
| Diamond node (`{...}`) | `## Request` contract validation gate (`strict` / `warn`) |
| Badge `override` / `added` / `off` / `inherited` | Layer delta of the selected scenario vs `default/` |

---

### 1.4 Proposed API & CLI Contract (API-First)

To keep the Web UI thin and enable CI/documentation automation, graph construction lives in a pure Go package (`internal/graph`) exposed via Admin API and CLI:

#### `GET /_admin/scenarios/:name/graph` (and `GET /_admin/graph` for active effective state)
**Query parameters:**
- `format`: `json` (default) | `mermaid` (`text/plain; charset=utf-8`)
- `scope`: `diff` (default for `/scenarios/:name/graph`) | `effective`
- `direction`: `LR` (default) | `TD`
- `tag`: optional tag filter

**JSON response (`format=json`):**
```json
{
  "scenario": "fraud-review",
  "scope": "diff",
  "summary": {
    "overridden": 1,
    "added": 0,
    "disabled": 0,
    "inherited": 5,
    "chains": 1
  },
  "nodes": [
    {
      "id": "route:payments-create",
      "kind": "request",
      "route_id": "payments-create",
      "layer_delta": "overridden",
      "label": "POST /v1/payments/:merchantId",
      "meta": { "mode": "mock", "priority": 10, "when": "req.body.amount > 10000" }
    }
  ],
  "edges": [
    {
      "from": "route:payments-create",
      "to": "resp:payments-create",
      "kind": "sync",
      "label": "delay 100ms"
    }
  ],
  "mermaid": "flowchart LR\n..."
}
```

#### Optional CLI Command
```bash
# Emit a Mermaid diagram for documentation or PR comments directly from mocks/
mockway export mermaid --mocks ./mocks [--scenario fraud-review] [--scope diff|effective] [--out ./flow.mmd]
```

---

### 1.5 Rendering Stack Trade-offs (Open Decision for Review)

Because **mockway** ships as a single static binary (`CGO_ENABLED=0`, zero Node build step, works offline / air-gapped):

| Option | Approach | Pros | Trade-offs |
| --- | --- | --- | --- |
| **Option A (Recommended)** | **Backend generates JSON + Mermaid** (`internal/graph`) + **vendored `mermaid.min.js`** embedded via `//go:embed` (loaded lazily only when opening Graph Preview) | Automatic graph layout (subgraphs, multi-branch chains, upstream grouping); WYSIWYG parity with "Copy Mermaid" for GitHub/PRs; works 100% offline with no CDN | Adds ~2–3 MB uncompressed (~700 KB gzipped) to the embedded binary; node click interactivity requires attaching handlers to rendered SVG IDs |
| **Option B** | **Backend generates JSON + Mermaid** + **zero-dependency custom SVG/HTML graph renderer** in vanilla JS | Zero binary size overhead; rich native hover/click/edit/live-SSE highlighting directly on DOM/SVG nodes | Requires maintaining custom layout logic for complex multi-route / multi-branch topologies |
| **Option C** | **Dual-mode**: custom interactive SVG cards by default + **"Mermaid Source / Preview"** tab | Keeps binary tiny while still offering copyable Mermaid diagrams for docs | Two visual layouts to keep conceptually aligned |

---

### 1.6 Open Questions / Acceptance Checklist Before Implementation
- [ ] Decide rendering option for the embedded Web UI (**Option A: vendored Mermaid offline** vs **Option B: custom zero-dep SVG** vs **Option C: hybrid**).
- [ ] Confirm whether `mockway export mermaid` CLI should ship alongside `GET /_admin/scenarios/:name/graph`.
- [ ] Confirm whether **Live Trace Overlay** (pulsing traversed edges from SSE events) should be part of the initial scope or a follow-up PR.
- [ ] Define node/edge cap for very large suites (e.g., auto-group by path prefix or tag when `routes > 30`).

---

## 2. Ephemeral, Local Testing & CI Execution Mode (`Implemented`)

### 2.1 Problem & Motivation
Today **mockway** already loads `default/` and activates a target scenario at startup (`mockway serve --mocks ./mocks --scenario <name>` or via `--git-repo`) and supports parallel scenario isolation via `X-Mock-Scenario`. However, running **mockway** inside local automated tests, GitHub Actions pipelines, Docker Compose test stacks, or short-lived ephemeral environments still involves unnecessary friction:
- The embedded Web UI and Admin API always start, binding `:4001` (dual-port) or reserving `/_mockway` (single-port) even when no human is inspecting via browser.
- The container image (`gcr.io/distroless/static-debian12`) intentionally ships without `curl`, `wget`, or `sh`, making Docker `HEALTHCHECK` and GitHub Actions `services:` readiness checks awkward — especially when `--admin-token` is enabled or the Control Plane is disabled.
- Calling `http.Server.ListenAndServe()` directly prevents usable ephemeral port allocation (`--port 0`) and introduces a startup readiness race before the socket is listening.
- Running a test suite against an ephemeral mock requires brittle shell boilerplate (`mockway serve &`, `curl` polling loop, `trap kill`, exit-code forwarding).
- Small test suites with isolated fixtures must still build a full `default/` + `scenarios/<name>/` directory tree instead of pointing directly to a flat fixture directory, single `.md` file, or exported `.zip` scenario bundle.
- Tests asserting asynchronous `## Chain` webhooks have no deterministic synchronization endpoint, forcing arbitrary `sleep` calls or manual polling loops.

### Core Design Invariant — Scenario Fidelity
Ephemeral/CI flags are **strictly operational** (controlling UI/Admin exposure, ports, lifecycle, and logging verbosity). **No flag may disable or alter behavior explicitly declared inside a scenario or route** (such as `delay`, `## Request` validation mode, `retries`, or `when` expressions). If a scenario specifies a delay or contract rule, it must execute faithfully so tests validate the exact scenario contract.

---

### 2.2 Proposed Capabilities & Contracts

#### 2.2.1 Runtime Control Plane Toggles (`--no-ui`, `--no-admin`)
Keep the single-binary architecture intact (`embed.FS` remains compiled in; no separate build flavors) and control exposure at runtime:

| CLI Flag | Environment Variable | Default | Behavior |
| --- | --- | --- | --- |
| `--no-ui` | `MOCKWAY_NO_UI` | `false` | Disables serving the embedded Web UI (UI paths return `404`), while keeping the Admin API (`/_admin/*` or `<admin-prefix>/api/*`) active for programmatic test assertions, scenario switching, and `runtime/reset`. |
| `--no-admin` | `MOCKWAY_NO_ADMIN` | `false` | Disables the entire Control Plane (implies `--no-ui`). In dual-port mode, `--admin-port` is not bound at all. In `--single-port` mode, `--admin-prefix` is not reserved and the Data Plane owns `/*`. Best for immutable ephemeral environments. |

#### 2.2.2 Explicit `net.Listen`, Real `--port 0`, and `--addr-file`
Switch server startup from `srv.ListenAndServe()` to explicit `net.Listen("tcp", ...)` followed by `go srv.Serve(ln)`:
- **Immediate bind validation**: port conflicts fail synchronously before launching background loops or child processes.
- **Zero startup readiness race**: the kernel socket is already in `LISTEN` state before the startup log is emitted or a child test command is spawned.
- **Real `--port 0` / `--admin-port 0` support**: the OS assigns free ephemeral ports (safe for parallel test runs), and `ln.Addr()` is logged and exposed as the actual bound address.
- **Optional `--addr-file <path>` (`MOCKWAY_ADDR_FILE`)**: once listeners are bound, atomically writes a JSON file with resolved addresses (removed on graceful shutdown):

```json
{
  "data_addr": "127.0.0.1:49312",
  "data_url": "http://127.0.0.1:49312",
  "admin_addr": "127.0.0.1:49313",
  "admin_url": "http://127.0.0.1:49313/_admin",
  "health_url": "http://127.0.0.1:49313/_admin/health"
}
```

#### 2.2.3 Readiness Endpoint & `distroless`-Friendly `healthcheck` / `wait` Commands
- **Unauthenticated readiness endpoint**: `GET /_admin/health` (or `<admin-prefix>/api/health` in `--single-port`) returns `200 OK` without requiring `--admin-token`:
  ```json
  {
    "status": "ok",
    "version": "0.4.0",
    "active_scenario": "fraud-review"
  }
  ```
- **CLI subcommands** (work natively inside `gcr.io/distroless/static-debian12` and CI runners with zero external binaries):
  - `mockway healthcheck --url <http-url> [--timeout 2s]` — performs a single HTTP `GET` check (expects `2xx`) or `--tcp <host:port>` TCP dial check (works even when `--no-admin` is set), exiting `0` if healthy or `1` otherwise.
  - `mockway wait --url <http-url> [--tcp <host:port>] [--timeout 15s] [--interval 100ms]` — polls until the endpoint/port becomes ready or timeout expires.

#### 2.2.4 One-Shot Ephemeral Test Runner (`mockway run`)
Runs **mockway** in-process for the exact lifetime of a test command:

```bash
mockway run \
  --mocks ./mocks \
  --scenario fraud-review \
  --dump-events-on-fail ./artifacts/mockway-events.jsonl \
  -- go test ./e2e/...
```

**Lifecycle:**
1. Starts the server with ephemeral-friendly defaults unless explicitly overridden: `--host 127.0.0.1`, `--port 0`, `--admin-port 0`, `--no-ui=true`, `--log-level warn`.
2. Because `net.Listen` runs synchronously before spawning the child process, the mock is immediately accepting connections with zero polling delay.
3. Launches `<command> [args...]` inheriting `stdin`/`stdout`/`stderr`, forwarding `SIGINT`/`SIGTERM`, and injecting environment variables:
   - `MOCKWAY_URL` (e.g. `http://127.0.0.1:49312`)
   - `MOCKWAY_PORT` (e.g. `49312`)
   - `MOCKWAY_ADMIN_URL` (e.g. `http://127.0.0.1:49313/_admin`, omitted when `--no-admin`)
   - `MOCKWAY_ADMIN_PORT` (omitted when `--no-admin`)
4. Upon child exit:
   - If `--dump-events <file>` is set, or `--dump-events-on-fail <file>` is set and the child exited non-zero, writes captured Inspector events (`traffic`, `chain`, `audit`) as JSONL to `<file>` for CI artifact inspection.
   - Performs graceful shutdown (draining active streams and chains within `--shutdown-timeout`).
   - Exits with the **exact exit code** of `<command>`.

#### 2.2.5 Simplified Fixture & Scenario Loading (Flat Dir / Single `.md` / `.zip`)
Keep full backward compatibility with structured `mocks/` (`default/` + `scenarios/<name>/` + `_config.yaml`) while removing boilerplate for test-local fixtures:
- **`--mocks <path>` auto-detection**:
  - Directory with `default/` or `scenarios/` → standard structured layout (unchanged).
  - Flat directory containing `.md` files (and optional `_config.yaml`) with no `default/` or `scenarios/` subdirs → loads all `.md` files into `default`.
  - Single `.md` file → loads that route into `default`.
  - `.zip` bundle → loads routes from the archive (`default/` / `scenarios/` if present, or flat `.md` entries into `default`).
- **`--scenario-file <path>`** (`MOCKWAY_SCENARIO_FILE`):
  - Accepts a `.md` file, a `.zip` scenario bundle (such as one exported from the Web UI/Admin API), or a flat directory of `.md` files.
  - Loads its routes as a scenario in memory (deriving the scenario name from the filename/dirname unless `--scenario <name>` specifies it) and activates it immediately at boot — composing cleanly on top of `--mocks ./base-mocks` defaults.

#### 2.2.6 Deterministic Async Chain Synchronization (`POST /_admin/chains/wait`)
Replace the `sync.WaitGroup`-only wait in `internal/chain` with a race-free, leak-free **mutex + closed-channel broadcast** tracker:
- Under `sync.Mutex`, `chain.Engine` tracks:
  - `active int` and `idleCh chan struct{}` (closed whenever `active` transitions back to `0`, recreated when transitioning `0 → 1`);
  - `activeByRunID map[string]chan struct{}` (closed when a specific `ChainRun` finishes);
  - `activeByEventID map[string][]chan struct{}` (all active runs triggered by a given `event_id`).
- Waiting callers select directly on `<-waitCh` and `<-ctx.Done()` — **zero extra goroutines**, **zero goroutine leaks on timeout/client cancel**, and **zero `WaitGroup.Add`/`Wait` concurrent races** under `go test -race`.
- Graceful shutdown reuses the exact same `Engine.WaitIdle(ctx)` primitive.

**Admin API Contract — `POST /_admin/chains/wait`:**
- Accepts optional query parameters or JSON body:
  - `timeout`: duration string (default `10s`, capped at `5m`)
  - `chain_id`: wait for a specific `ChainRun` ID
  - `event_id`: wait for all chains triggered by a specific `event_id`
  - (if neither `chain_id` nor `event_id` is provided, waits until all currently active chains drain to idle)
- **Response `200 OK`** (drained before timeout):
  ```json
  {
    "drained": true,
    "active_chains": 0,
    "elapsed_ms": 412
  }
  ```
- **Response `408 Request Timeout`** (timeout expired with chains still running):
  ```json
  {
    "drained": false,
    "active_chains": 1,
    "elapsed_ms": 5000
  }
  ```

#### 2.2.7 Operational Ephemeral Profile (`--ephemeral` / `--ci`)
A convenience shorthand (`--ephemeral`, alias `--ci`, env `MOCKWAY_EPHEMERAL=false`) that sets **operational defaults only** (any explicit flag overrides it):
- `--no-ui=true`
- `--log-level=warn`
- `--watch=false`
- `--state-db=""` (pure in-memory)

It **never** alters scenario semantics (delays, validation modes, retries, or matchers).

---

### 2.3 Usage Examples (Local & GitHub Actions)

#### GitHub Actions — One-Shot `mockway run` with Failure Artifacts
```yaml
- name: Run integration tests against fraud-review scenario
  run: |
    mockway run \
      --mocks ./mocks \
      --scenario fraud-review \
      --dump-events-on-fail ./mockway-events.jsonl \
      -- go test -v ./e2e/...

- name: Upload mockway events on failure
  if: failure()
  uses: actions/upload-artifact@v4
  with:
    name: mockway-events
    path: ./mockway-events.jsonl
```

#### GitHub Actions `services:` / Docker Compose (`distroless` + `healthcheck`)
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
      --health-cmd "/usr/local/bin/mockway healthcheck --url http://127.0.0.1:4001/_admin/health"
      --health-interval 2s
      --health-timeout 2s
      --health-retries 10
```

#### Local Test — Flat Fixture + Deterministic Webhook Synchronization
```bash
mockway run \
  --mocks ./mocks \
  --scenario-file ./testdata/checkout-timeout.zip \
  -- hurl --test --variable base_url=$MOCKWAY_URL ./testdata/checkout.hurl
```

---

### 2.4 Affected Specs & Packages (When Approved)
- **Normative specs**: `specs/01-architecture.md` (CLI flags, `run`/`healthcheck`/`wait` subcommands, `--addr-file`, `--ephemeral`), `specs/04-chain-and-proxy.md` (mutex/channel wait model), `specs/05-admin-api.md` (`GET /_admin/health`, `POST /_admin/chains/wait`), `docs/usage.md` (CI & local testing section).
- **Packages**: `cmd/mockway`, `internal/chain`, `internal/admin`, `internal/parser`, `internal/inspector`, `internal/integration`.

---

### 2.5 Accepted Decisions
- [x] **Health & readiness probes**: unauthenticated `GET /_admin/health` (liveness, always `200`) and `GET /_admin/ready` (readiness, `200` when ready / `503` during graceful shutdown), plus `mockway healthcheck --tcp <host:port>` for `--no-admin` mode (zero Data Plane path collision).
- [x] **`POST /_admin/chains/wait` timeout status**: returns `408 Request Timeout` with `{"drained": false, "active_chains": N, "elapsed_ms": ...}` so `curl -f` and CI scripts fail fast on hung chains.
- [x] **`mockway run` with `--no-admin`**: omits `MOCKWAY_ADMIN_URL`/`MOCKWAY_ADMIN_PORT` while keeping the in-memory `Inspector` active so `--dump-events` / `--dump-events-on-fail` and `--log-file` still work.
- [x] **`--scenario-file` multi-scenario `.zip`**: loads all scenarios from the bundle (raising validation errors only on real conflicts such as duplicate route IDs within the same scenario); auto-activates when a single scenario is loaded and `--scenario` is not set.

---

## 3. AI Agent Discoverability & Tooling (`llms.txt`, Agent Skill + Embedded Docs, and Deferred MCP)

### 3.1 Problem & Motivation
**mockway** already ships rich contributor documentation (`AGENTS.md`, `specs/`, `docs/`, `examples/`), which works well for AI agents operating *inside* the `mockway` repository. However, when an AI coding agent (Claude Code, Antigravity/Gemini CLI, Codex, Cursor, etc.) is asked to **use `mockway` from another project**—where only the compiled `mockway` binary, a Docker container, or web search is available—several discoverability gaps appear:
- `AGENTS.md` targets Go contributors rather than `.md` DSL / CLI / Admin API users, and is not shipped with the binary.
- `mockway --help` lists subcommands only, without exposing the `.md` mock language syntax or Admin API contract offline.
- Web crawlers and documentation indexers lack a curated entry point (`llms.txt`) and risk indexing WIP proposals (`specs/07-planned-features.md`), causing agents to hallucinate unimplemented flags or DSL fields.

This proposal splits AI agent ergonomics into **two immediate deliverables** (`llms.txt` + Agent Skill & embedded binary docs) and **one deferred future next step** (`mockway mcp`).

---

### 3.2 Implemented Discoverability Deliverables

#### 3.2.1 Curated `llms.txt` Index (`Implemented`)
Add a concise, curated `llms.txt` at the repository root following the `llms.txt` convention:
- Summarizes what **mockway** is and its core concepts in a few lines.
- Links directly to stable, user-facing reference documents (`docs/mock-language.md`, `docs/usage.md`, `docs/web-ui.md`, `examples/README.md`, `specs/03-markdown-dsl.md`, `specs/05-admin-api.md`, and `skills/mockway/SKILL.md`).
- **Explicitly excludes WIP specs** (such as `specs/07-planned-features.md`) so external agents, Context7, and IDE `@Docs` never suggest unimplemented features.

#### 3.2.2 Agent Skill (`SKILL.md`) & Embedded Binary Docs (`mockway docs` / `mockway skill`) (`Implemented`)
Provide a single source of truth for **using** `mockway` that works both from the repository and offline from any installed binary:
1. **Open Agent Skill (`skills/mockway/SKILL.md`)**:
   - Compatible with Claude Code, Antigravity/Gemini CLI, Codex, Cursor, and `npx skills add`.
   - Focused strictly on **practical usage**: `.md` frontmatter and sections (`## Request`, `## Response`, `## Stream`, `## Chain`), `{{...}}` templates, `when` expressions, layered precedence, scenarios, CLI workflows (`serve`, `run`, `validate`, `import`/`export`), Admin API essentials, and the golden rule of always running `mockway validate --strict` after writing or editing mocks.
2. **Embedded into the single binary via `//go:embed`**:
   - Keeps `CGO_ENABLED=0` and zero external dependencies intact while guaranteeing documentation always matches the exact installed binary version, even in air-gapped or container environments.
   - **`mockway docs [topic]`**: prints Markdown reference docs (`dsl`, `cli`, `api`, `skill`, or `all`) to `stdout`.
   - **`mockway skill [print|install]`**: prints the embedded `SKILL.md` or installs it directly into standard project/user skill paths (e.g., `.agents/skills/mockway/`, `.claude/skills/mockway/`, `~/.gemini/config/skills/mockway/`) without requiring Node/npm.
   - **Self-discovery via `mockway --help`**: prominently mentions `mockway docs` and `mockway skill` in top-level CLI help so even an agent without the skill installed discovers them on its first `--help` call.

---

### 3.3 Deferred Future Next Step — Live Runtime MCP Server (`mockway mcp`)
> **Status:** `Deferred — Future Next Step` (intentionally not implemented in the initial sequence)

While `llms.txt` + Agent Skill + `mockway docs` cover authoring `.md` files, running `mockway validate`, and CI/local workflows with minimal context overhead, a future **`mockway mcp`** subcommand (stdio Model Context Protocol server backed by the Admin API) can unlock **live runtime operation** on local or remote instances (`--admin-url`, `--admin-token`):
- **Live Inspector debugging**: query `traffic`, `chain`, and `audit` events by `trace_id` / route / status without shelling out to `curl` + `jq`.
- **Typed runtime mutations**: create ephemeral overrides (`times`/`ttl`), toggle route modes (`mock`/`proxy`/`off`), switch active scenarios, and reset runtime state with JSON Schema validation.
- **Chain replay & Record → Mock**: replay failed webhook steps (`from_step`, `skip_delay`) and promote captured proxy traffic directly into exportable Markdown routes.
- **Remote / shell-less environments**: safely operate shared QA instances from MCP-capable clients (including optional read-only mode).

---

### 3.4 Affected Specs & Packages (When Approved)
- **Immediate sequence (`llms.txt` + Skill/Docs)**: `llms.txt`, `skills/mockway/SKILL.md`, `internal/docs/` (or embedded assets package), `cmd/mockway/main.go`, `specs/01-architecture.md`, `README.md`, `docs/usage.md`.
- **Deferred (`mockway mcp`)**: `internal/mcp/`, `cmd/mockway/main.go`, `specs/01-architecture.md`, `specs/05-admin-api.md`.

---

## 4. Backlog Queue (`WIP — Under Review`)

Future standalone feature proposals can be added below as independent sections (with problem statement, API/DSL impact, and acceptance checklist) before moving into the normative specs (`01`–`06`):

- *(Proposed)* **Visual Scenario Request Graph & Flow Preview** — Section 1 above (`WIP — Under Review`).
- *(Implemented)* **Ephemeral, Local Testing & CI Execution Mode** — Section 2 above (promoted to `01-architecture.md`, `04-chain-and-proxy.md`, and `05-admin-api.md`).
- *(Implemented)* **AI Agent Discoverability: `llms.txt` + Agent Skill (`SKILL.md`) & Embedded Docs (`mockway docs` / `mockway skill`)** — Section 3.2 above (promoted to `01-architecture.md`, `llms.txt`, `skills/mockway/SKILL.md`, `docs_embed.go`, `internal/docs`, and `docs/usage.md`).
- *(Deferred — Future Next Step)* **AI Agent Runtime Control: MCP Server (`mockway mcp`)** — Section 3.3 above.
- *(Idea)* **Live Trace Replay & Diff in Graph View** — overlay captured Inspector traces onto the scenario graph to compare expected vs actual path/status/chain execution.
