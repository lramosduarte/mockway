# mockway

A single-binary **Go** runtime HTTP mock server with **Markdown-defined defaults & scenarios**, **async webhook chains**, **selective reverse proxy/bypass**, **OpenTelemetry tracing**, and an **embedded browser Web UI** — controllable via **Admin API** or directly from your browser.

> **Status:** Technical specifications ready for review (see [`specs/README.md`](./specs/README.md) and [`docs/usage.md`](./docs/usage.md)).

## Key Features

- **Git-versioned defaults + runtime overrides**: deploy with a `mocks/default/` folder of Markdown (`.md`) files active on boot, and override responses or add new routes at runtime without restarting or redeploying.
- **Scenarios (`scenarios/`)**: group behavioral variations (e.g., `insufficient-funds`, `gateway-outage`, `fraud-review`) and activate them globally (via UI/API) or scoped per request with the `X-Mock-Scenario` header.
- **Chained webhooks (`## Chain`)**: respond immediately to a request and asynchronously trigger one or more sequential HTTP calls with delays, conditional `when` branches, built-in auth (`bearer`, `basic`, `api-key`, `hmac-sha256`, named presets), and data chaining (`{{steps.auth.body.access_token}}`).
- **Selective proxy / bypass**: toggle any route between `mock`, `proxy`, or `off` at runtime, bypass per request with `X-Mock-Bypass: true`, or enable a global fallback proxy — plus one-click **Record → Mock** from live traffic.
- **Full observability + OpenTelemetry (OTEL)**: native W3C Trace Context & Baggage propagation (`traceparent`, `tracestate`, `baggage`) across proxy and async webhook chains, structured `log/slog` logs (`text`/`json`) with `trace_id` and `span_id`, optional OTLP export, live SSE Inspector, and optional JSONL log sink (`--log-file`).
- **Ephemeral overrides (`times` and `ttl`)**: return `500` for the next 2 calls (`times: 2`) to test retries, automatically falling back to `default` on the 3rd.
- **Single Go binary + embedded Web UI**: zero desktop app or Node runtime; ships an embedded browser UI (including a visual route & chain flow diagram) powered entirely by the Admin API.

## Documentation

| Document | Contents |
| --- | --- |
| [`specs/README.md`](./specs/README.md) | Index of the 6 normative technical specifications (`01-architecture` through `06-web-ui`) |
| [`specs/03-markdown-dsl.md`](./specs/03-markdown-dsl.md) | Formal specification and reference manual for the `.md` mock DSL |
| [`specs/05-admin-api.md`](./specs/05-admin-api.md) | Complete HTTP contract for the Admin API (`/_admin/*`) |
| [`docs/usage.md`](./docs/usage.md) | Hands-on usage guide with CLI, `curl`, browser UI, and deployment examples |
| [`AGENTS.md`](./AGENTS.md) | General guidelines for AI agents and contributors |
| [`examples/mocks/`](./examples/mocks/) | Working examples of `default/` mocks and `scenarios/` in Markdown |

## Quick Preview

```bash
# Run locally with repo defaults + hot-reload
mockway serve --mocks ./examples/mocks --port 4000 --admin-port 4001 --watch

# Run in 100% runtime mode (no mocks folder, global fallback proxy + API/UI)
mockway serve --port 4000 --admin-port 4001 --fallback-proxy https://api-dev.example.local
```

- **Data Plane (Mock/Proxy traffic):** `http://localhost:4000`
- **Embedded Web UI (Browser):** `http://localhost:4001`
- **Admin API:** `http://localhost:4001/_admin/...`
