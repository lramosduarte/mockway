# Technical Specifications — mockway

This directory is the **normative source of truth** for **mockway**, split into 6 normative specifications by domain plus a `WIP` planned-features spec. Each document defines the contracts implemented in Go and serves as the foundation for official user documentation.

## Reading Map & Package Ownership

| Spec | Domain | Go Packages |
| --- | --- | --- |
| [`01-architecture.md`](./01-architecture.md) | Overview, Data/Control Planes (dual-port vs single-port), Go package layout, CLI, env vars, **structured logging + OTEL**, deployment, and roadmap | `cmd/mockway`, `internal/server`, `internal/domain`, `internal/logging`, `internal/telemetry`, `internal/watcher` |
| [`02-layers-and-scenarios.md`](./02-layers-and-scenarios.md) | Precedence layers, route matching & tie-breaking, runtime overrides (`times`, `ttl`), `mocks/` layout, and scenarios (global vs per-request header) | `internal/store`, `internal/matcher` |
| [`03-markdown-dsl.md`](./03-markdown-dsl.md) | Formal `.md` DSL specification (grammar, frontmatter, `## Response`, `## Chain`, `{{...}}` templates, `when` expressions, `_config.yaml`, and `validate`) | `internal/parser`, `internal/template`, `internal/expr` |
| [`04-chain-and-proxy.md`](./04-chain-and-proxy.md) | Async Chain engine (delays, retries, auth/HMAC, cancellation), Proxy/Bypass, **Inspector & Audit events**, Record → Mock, OTEL propagation, and SSE schema | `internal/chain`, `internal/proxy`, `internal/inspector` |
| [`05-admin-api.md`](./05-admin-api.md) | Complete HTTP contract for the Admin API (`/_admin/*`) with JSON/Markdown examples, event/log filters, and error conventions | `internal/admin` |
| [`06-web-ui.md`](./06-web-ui.md) | Embedded browser Web UI (`embed.FS`), screens, Form/Markdown editor, **Visual Flow Diagram**, and Live Inspector & Logs | `internal/ui` |
| [`07-planned-features.md`](./07-planned-features.md) | **WIP / Under Review** — Next standalone features and design proposals (starting with **Visual Scenario Request Graph & Flow Preview**) | *(planned)* |

## Companion Documents
- [`../docs/usage.md`](../docs/usage.md) — practical usage guide (CLI, API, browser UI, and deployment recipes).
- [`../examples/mocks/`](../examples/mocks/) — working examples of `default/` and `scenarios/` that must stay valid against `03-markdown-dsl.md`.
- [`../AGENTS.md`](../AGENTS.md) — general guidelines for AI agents and contributors.
