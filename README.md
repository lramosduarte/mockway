# mockway

A single-binary **Go** runtime HTTP mock server with **Markdown-defined defaults & scenarios**, **request contract validation**, **async webhook chains**, **selective reverse proxy/bypass**, **SSE/WebSocket mocking**, **OpenAPI/Redoc/Hurl import-export**, **OpenTelemetry tracing**, and an **embedded browser Web UI** — controllable via **Admin API** or directly from your browser.

![mockway Web UI](./docs/images/ui-routes.png)

## 2-Minute Quickstart

### 1. Install or Run via Docker

```bash
# Install static binary (Linux / macOS)
curl -fsSL https://raw.githubusercontent.com/lramosduarte/mockway/main/install.sh | sh

# Or run directly via GitHub Container Registry (GHCR, ~36 MB distroless image)
docker run --rm -p 4000:4000 -p 4001:4001 \
  -v "$PWD/examples/mocks:/mocks:ro" \
  ghcr.io/lramosduarte/mockway:latest \
  serve --mocks /mocks --watch
```

- **Data Plane (Mock/Proxy/SSE/WS traffic):** `http://localhost:4000`
- **Embedded Web UI (Browser):** `http://localhost:4001`
- **Admin API:** `http://localhost:4001/_admin/...`

### 2. Write Your First Mock (`.md`)

Create `mocks/default/orders/create.md`:

````markdown
---
id: orders-create
name: Create order
match:
  method: POST
  path: /v1/orders/:customerId
  headers:
    x-api-key: "*"
---

## Request
```yaml
validate: strict
error_status: 422
body:
  amount: { type: integer, required: true, min: 1 }
  customer.email: { type: string, required: true, format: email }
```

## Response
```yaml
status: 201
delay: 50ms
```
```json
{
  "order_id": "ord_{{random_id}}",
  "customer_id": "{{req.params.customerId}}",
  "amount": {{req.body.amount}},
  "created_at": "{{now}}"
}
```
````

Start `mockway serve --mocks ./mocks --watch` and call it:

```bash
curl -X POST http://localhost:4000/v1/orders/cus_42 \
  -H "Content-Type: application/json" \
  -H "X-Api-Key: dev-secret" \
  -d '{"amount": 19900, "customer": {"email": "alice@example.com"}}'
```

## Key Features

- **Layered multi-directory `--mocks` & Git Repository Sync**: compose shared platform mocks with squad-specific overlays (`--mocks /platform --mocks /squad`) or sync directly from a **public or private Git repository** (`--git-repo` via HTTPS PAT/Deploy Token or SSH Deploy Key, with polling `--git-poll` and GitHub/GitLab push webhooks) inside the distroless static image — plus runtime UI/API overrides and optional `--state-db` (pure-Go SQLite).
- **Scenarios (`scenarios/`)**: switch full behavioral presets globally, scope per request with `X-Mock-Scenario: <name>`, or upload `.md`/`.zip` scenarios directly in the Web UI.
- **Request contract validation (`## Request`)**: validate headers, query params, and dot-notation JSON bodies (`type`, `required`, `nullable`, `min`/`max`, `min_length`/`max_length`, `enum`, `pattern`, `format`, `min_items`/`max_items`) in `warn`, `strict`, or `off` mode.
- **OpenAPI 3.x, Redoc & Hurl import/export**: scaffold Markdown mocks from OpenAPI 3.0/3.1, Redoc HTML, or single-file Hurl chains (`mockway import openapi|redoc|hurl`), and export back to OpenAPI 3.1 or `.hurl`.
- **Chained webhooks (`## Chain`)**: respond immediately and execute sequential async HTTP callbacks with delays, conditional `when` branches, retries, auth (`bearer`, `basic`, `api-key`, `hmac-sha256`, named presets), and data chaining (`{{steps.auth.body.access_token}}`).
- **Mocked SSE & WebSocket streams (`mode: sse` / `mode: ws`)**: stream templated Server-Sent Events and interactive WebSocket hooks (`on_connect`, `on_message`, `echo`, heartbeats) with graceful shutdown and Inspector transcripts.
- **Selective proxy / bypass & Record → Mock**: flip any route between `mock`, `proxy`, or `off`, bypass per request with `X-Mock-Bypass: true`, or promote real proxied calls into mocks in one click.
- **Ephemeral, local testing & CI execution mode**: run tests against a zero-boilerplate in-process mock (`mockway run --mocks ./mocks --scenario <name> --dump-events-on-fail events.jsonl -- go test ./...`), disable UI/Admin at runtime (`--no-ui`, `--no-admin`, `--ephemeral`/`--ci`), load flat `.md` dirs / single files / `.zip` bundles (`--scenario-file`), probe `distroless` containers natively (`mockway healthcheck`/`wait`, `/_admin/health`, `/_admin/ready`), and synchronize async webhooks deterministically (`POST /_admin/chains/wait`).
- **Full observability + OpenTelemetry (OTEL)**: native W3C Trace Context/Baggage propagation across proxy and async chains, structured `log/slog` logs with `trace_id`/`span_id`, live SSE Inspector, optional JSONL sink, and optional OTLP export.
- **AI Agent friendly (`llms.txt`, Agent Skill & offline `mockway docs`)**: ships a curated [`llms.txt`](./llms.txt) index, an open Agent Skill ([`skills/mockway/SKILL.md`](./skills/mockway/SKILL.md)), and version-matched offline documentation embedded right inside the binary (`mockway docs`, `mockway skill install`).

## AI Agents (Skill & Offline Docs)

Using Claude Code, Antigravity/Gemini, Codex, or Cursor in another project? Install the open **Agent Skill** or read version-matched docs directly from the binary — no internet required:

```bash
# Install the Agent Skill into your project (.agents/skills/mockway/SKILL.md)
mockway skill install

# Or install globally for specific / all supported agents
mockway skill install --target claude,gemini --global
mockway skill install --target all --global

# Print offline embedded docs directly from the installed binary
mockway docs          # concise Agent Skill / quick reference (default)
mockway docs dsl      # .md Mock Language Cookbook & Cheat Sheet
mockway docs cli      # CLI, Admin API & Deployment Guide
mockway docs api      # Complete /_admin/* HTTP contract
```

Web-enabled agents, Context7, and IDE `@Docs` can also ingest [`llms.txt`](./llms.txt) directly.

## Documentation

### User Guides
| Guide | What You'll Learn |
| --- | --- |
| [**Mock Language Guide (`.md` Cookbook)**](./docs/mock-language.md) | Copy-paste recipes for writing `.md` mocks: matching, `when`, `{{...}}` templates, `## Request`, `## Response`, `## Stream`, `## Chain`, and a 1-page cheat sheet |
| [**Embedded Web UI Guide**](./docs/web-ui.md) | Visual walkthrough (with screenshots) of Routes, starter templates, Visual Flow Preview, Scenario `.md`/`.zip` uploads, Live Inspector, and `? DSL Help` |
| [**Examples Walkthrough**](./examples/README.md) | Every ready-to-run file in `examples/mocks/` paired with exact `curl` / `hurl` / WebSocket commands |
| [**CLI, Admin API & Deployment Guide**](./docs/usage.md) | CLI subcommands (`serve`, `run`, `healthcheck`, `wait`, `validate`, `import`/`export`, `docs`, `skill`), Admin API workflows, `--state-db` SQLite, CI/GitHub Actions, Docker/K8s single-port deployment, auth, and OTEL |

### Technical Specifications & Project Info
| Document | Contents |
| --- | --- |
| [`skills/mockway/SKILL.md`](./skills/mockway/SKILL.md) | Open Agent Skill for Claude Code, Antigravity/Gemini, Codex, and Cursor (also offline via `mockway docs` & `mockway skill install`) |
| [`llms.txt`](./llms.txt) | Curated AI documentation index pointing exclusively to stable DSL, CLI, and Admin API references |
| [`specs/README.md`](./specs/README.md) | Normative specifications (`01-architecture` through `06-web-ui`) + WIP planned features (`07-planned-features.md`) |
| [`CHANGELOG.md`](./CHANGELOG.md) | Release history (`0.0.0` → `0.6.0`) |
| [`AGENTS.md`](./AGENTS.md) | Architecture invariants and contribution guidelines |

## License

Released under the [MIT License](./LICENSE).
