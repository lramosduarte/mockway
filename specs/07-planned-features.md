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

## 2. Backlog Queue (`WIP — Under Review`)

Future standalone feature proposals can be added below as independent sections (with problem statement, API/DSL impact, and acceptance checklist) before moving into the normative specs (`01`–`06`):

- *(Proposed)* **Visual Scenario Request Graph & Flow Preview** — Section 1 above (`WIP — Under Review`).
- *(Idea)* **Live Trace Replay & Diff in Graph View** — overlay captured Inspector traces onto the scenario graph to compare expected vs actual path/status/chain execution.
