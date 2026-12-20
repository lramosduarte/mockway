# 02 — Precedence Layers, Matching, and Scenarios

> Defines how **mockway** organizes routes in memory, resolves conflicts across repository defaults (`default/`), **Scenarios**, and **Runtime Overrides**, and guarantees deterministic, concurrency-safe matching.

---

## 1. Repository `mocks/` Directory Layout

```text
mocks/
├── _config.yaml                    # Optional global configuration (fallback proxy, headers, presets, logging, OTEL)
├── default/                        # Baseline always active at boot (immutable on disk)
│   ├── payments/
│   │   ├── create.md
│   │   ├── create-high-value.md
│   │   └── get.md
│   └── customers/
│       └── get.md
└── scenarios/                      # Each immediate subdirectory is a named scenario
    ├── insufficient-funds/
    │   └── create-payment.md       # Contains only the diff over default/
    ├── gateway-outage/
    │   └── all-payments.md
    └── fraud-review/
        ├── create-payment.md
        └── get-payment.md
```

### Discovery Rules
- Every `.md` file under `default/` (at any nesting depth) is loaded into the **Default** layer.
- Each immediate subdirectory under `scenarios/<name>/` defines a **Scenario** named `<name>` (regex `^[a-zA-Z0-9][a-zA-Z0-9._-]*$`). All `.md` files inside it (including nested subfolders) belong to that scenario.
- Files or directories starting with `.` or `_` are ignored by the loader (except `_config.yaml` at the root).
- When `id` is omitted in frontmatter, it defaults to the relative path inside its root (`default/` or `scenarios/<name>/`) without the `.md` extension (e.g., `payments/create`).

### Multi-Directory Overlays & Git Source Composition
- `--mocks` may be supplied multiple times (or as a path-list string in `MOCKWAY_MOCKS_DIR`), and may be combined with `--git-repo` (which acts as the lowest-precedence base directory before local `--mocks` overlays).
- Directories are merged left-to-right:
  - Duplicate `id`s **within the same directory** remain a validation error.
  - A route in a **later directory** sharing the same `id` overrides the earlier directory's definition (both in `default/` and inside matching `scenarios/<name>/`).
  - `_config.yaml` is merged incrementally (`auth_presets` merged by key; non-empty scalar fields from later directories take precedence).

---

## 2. Layered Resolution (Precedence Order)

Every HTTP request arriving at the Data Plane is resolved top-to-bottom; the **first layer** with a matching active route handles the request:

```text
1. Runtime Layer            (new routes or overrides created via Admin API / Web UI)
        ▼
2. Per-Request Scenario     (if request carries X-Mock-Scenario: <name>)
        ▼
3. Global Active Scenario   (if a scenario is globally activated on the server)
        ▼
4. Default Layer            (.md files loaded from mocks/default/)
        ▼
5. Global Fallback Proxy    (if fallback_proxy.enabled == true)
        ▼
6. Unmatched (404 JSON)     (no layer matched)
```

### Cross-Layer Rules
1. **`X-Mock-Scenario` overrides the Global Scenario**:
   - If the server has global scenario `gateway-outage` active, a request sending `X-Mock-Scenario: default` bypasses the global scenario and resolves against `Default` (still honoring `Runtime` overrides).
   - If a request specifies an unknown scenario (`X-Mock-Scenario: typo-name`), the server logs a `WARN` and returns `404 Not Found` with a clear JSON error (`"scenario not found: typo-name"`) so test typos are never silently masked.
2. **Route suppression via `mode: off`**:
   - If a route in a higher layer (Runtime or Scenario) shares the same `id` as a route in `Default` and has `mode: off`, that `Default` route is **suppressed** during resolution (it will not be matched as a fallback).
   - Other distinct routes in the same or lower layers may still match normally.
3. **Immutability of disk defaults**:
   - Admin API and Web UI operations **never** mutate `.md` files in `default/` or `scenarios/` on disk.
   - Editing a `default` route at runtime writes a modified copy with the same `id` into the **Runtime** layer, surfaced as `layer: "overridden"` in the API and UI.
   - Reverting (`POST /_admin/routes/:id/revert`) or resetting (`POST /_admin/runtime/reset`) removes the Runtime entry, immediately restoring the Git baseline.

---

## 3. Matching Engine and Tie-Breaking

### 3.1 Route Match Criteria
A candidate route matches when **all** declared criteria in `match` hold:

1. **HTTP Method**: `match.method == "ANY"` or equals the request method.
2. **Path**:
   - Normalizes an optional trailing slash except for root `/` (`/v1/users/` == `/v1/users`).
   - Static segments require exact string equality.
   - Named parameters `:name` match any non-empty segment and populate `req.params.<name>`.
   - Wildcard `*` (permitted only in the final segment) matches zero or more trailing segments and populates `req.params["*"]`.
3. **Headers** (`match.headers`): every rule (`exact`, `"*"`, `"!value"`, `"~/regex/"`) must match incoming headers (case-insensitive keys).
4. **Query** (`match.query`): every rule must match incoming query parameters.
5. **JSON Body** (`match.body_json`): incoming body must be valid JSON and every dot-notation path must equal the expected value.
6. **Conditional Expression** (`match.when`): precompiled boolean expression evaluated against `req` and `env`; must evaluate to `true`.

### 3.2 Intra-Layer Tie-Breaking
When multiple routes within the same layer match (standard in **Style A**, e.g., `create-high-value.md` vs `create.md`), the winner is chosen by lexicographical comparison of:

1. **Explicit `priority`** (higher wins; default `0`).
2. **Path specificity**:
   - Non-wildcard path > wildcard path;
   - Greater number of static segments;
   - Greater total number of segments.
3. **Extra matcher count**: `len(headers) + len(query) + len(body_json) + (1 if match.when != "")`.
4. **Deterministic final tie-breaker**:
   - In the `Runtime` layer: most recent `updated_at` wins.
   - In disk layers (`Default` / `Scenario`): lexicographically smallest `id` wins.

---

## 4. Ephemeral Runtime Overrides (`times` and `ttl`)

Routes in the **Runtime** layer support automatic expiration:

### 4.1 Execution Counter (`times`)
- `times: 0` → unlimited.
- `times: N` (`N > 0`) → tracks `remaining_times` initialized to `N`.
- Upon matching, the store performs an **atomic decrement** under a brief write lock:
  - When `remaining_times` transitions from `1` to `0`, the route still serves **this** request and is immediately evicted from the Runtime layer (emitting audit event `route.expired` with reason `times_exhausted`).
  - If two concurrent requests arrive when `remaining_times == 1`, strictly **one** consumes the override; the other falls through to the next matching route/layer.

### 4.2 Time-To-Live (`ttl`)
- `ttl: "30m"` → sets `expires_at = now + ttl`.
- During resolution, entries with `now >= expires_at` are immediately ignored.
- A lightweight background ticker (e.g., every 5s) reaps expired entries and emits audit event `route.expired` with reason `ttl_expired`.

---

## 5. Scenarios (Disk + Runtime)

### 5.1 Disk Scenarios (`mocks/scenarios/<name>/`)
- Loaded at startup (and reloaded via `POST /_admin/reload` or `--watch`).
- Read-only at source (`source: "disk"`). Cannot be deleted via the Admin API.

### 5.2 Runtime Scenarios
- Created via `POST /_admin/scenarios` in two ways:
  1. **Snapshot of current runtime overrides**: `{"name": "installment-12x-bug", "from_runtime": true}` copies all routes currently in the Runtime layer into a named scenario (`source: "runtime"`).
  2. **Explicit definition**: passing a list of routes (JSON or Markdown) directly in the payload.
- Runtime scenarios can be activated globally, scoped via `X-Mock-Scenario: installment-12x-bug`, exported as `.md`, and deleted via `DELETE /_admin/scenarios/:name`.
- Deleting the currently active global scenario automatically returns the server to `Default`.

---

## 6. Effective Routes View (`GET /_admin/routes`)

To keep active behavior transparent in the API and UI, the store computes the consolidated **effective routes** list with a `layer` origin badge:

| `layer` | Meaning |
| --- | --- |
| `default` | Route from `mocks/default/`, untouched |
| `scenario` | Route from the active global scenario (overriding a default or adding a new route) |
| `overridden` | Route that exists in `default/` (or the active scenario) but is currently overridden in the Runtime layer |
| `runtime` | Brand-new route created only in the Runtime layer |

For `layer == "overridden"`, `GET /_admin/routes/:id` returns both the active definition and `original` (the underlying route), enabling side-by-side comparison and one-click **Revert**.

---

## 7. Concurrency Model

- `internal/store` protects shared structures using `sync.RWMutex`.
- Traffic reads acquire `RLock`, upgrading to `Lock` only when decrementing `times` or evicting expired entries.
- `POST /_admin/reload` and `--watch` parse and validate **all** files into a new in-memory snapshot before atomically swapping the disk layers (`default` + disk `scenarios`): if any `.md` has a syntax error, reload fails safely while keeping the previous valid snapshot serving traffic without interruption.
