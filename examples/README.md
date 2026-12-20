# Example Mocks Walkthrough

The [`examples/mocks/`](./mocks/) directory is a working, CI-validated (`mockway validate --mocks ./examples/mocks --strict`) mock suite covering mocks, conditional matching, async webhook chains, reverse proxy, SSE, WebSockets, and scenarios.

## Start the Examples Locally

```bash
# Using the binary
mockway serve --mocks ./examples/mocks --port 4000 --admin-port 4001 --watch

# Or using Docker (GHCR)
docker run --rm -p 4000:4000 -p 4001:4001 \
  -v "$PWD/examples/mocks:/mocks:ro" \
  ghcr.io/lramosduarte/mockway:latest \
  serve --mocks /mocks --watch
```

- **Data Plane:** `http://localhost:4000`
- **Web UI:** `http://localhost:4001`

---

## Default Routes (`examples/mocks/default/`)

| File | Route | Highlights |
| --- | --- | --- |
| [`payments/create.md`](./mocks/default/payments/create.md) | `POST /v1/payments/:merchantId` | `202 Accepted`, `120ms` delay, JSON templates, 2-step `## Chain` (OAuth token → Bearer webhook) |
| [`payments/create-high-value.md`](./mocks/default/payments/create-high-value.md) | `POST /v1/payments/:merchantId` | `priority: 10` + `when: req.body.amount > 10000`, 3-step branching `## Chain` (`continue_on_error: true`) |
| [`payments/get.md`](./mocks/default/payments/get.md) | `GET /v1/payments/:paymentId` | Path parameter templating + `40ms` delay |
| [`payments/events-sse.md`](./mocks/default/payments/events-sse.md) | `GET /v1/payments/:paymentId/events` | `mode: sse`, `## Request` (`warn` contract for `x-api-key`), `## Stream` with 2 templated SSE events |
| [`customers/get.md`](./mocks/default/customers/get.md) | `GET /v1/customers/:customerId` | Mock with pre-configured `proxy.target` (ready to flip to `Proxy` or use `X-Mock-Bypass: true`) |
| [`realtime/chat-ws.md`](./mocks/default/realtime/chat-ws.md) | `GET /v1/ws/rooms/:roomId` | `mode: ws`, `## Request` query validation (`token`), `## Stream` with `on_connect`, JSON `ping`→`pong`, and `echo:` |

### Try Them Right Away

```bash
# 1. Happy-path payment (triggers 2-step async webhook chain)
curl -i -X POST http://localhost:4000/v1/payments/merchant-42 \
  -H "Content-Type: application/json" \
  -H "X-Api-Key: dev-key" \
  -d '{"amount": 5000, "currency": "USD", "callback_url": "http://localhost:8080/webhooks"}'

# 2. High-value payment (matches priority 10 rule because amount > 10000)
curl -i -X POST http://localhost:4000/v1/payments/merchant-42 \
  -H "Content-Type: application/json" \
  -H "X-Api-Key: dev-key" \
  -d '{"amount": 25000, "currency": "BRL", "callback_url": "http://localhost:8080/webhooks"}'

# 3. SSE payment lifecycle stream (valid contract -> X-Mockway-Validation: passed)
curl -i -N -H "X-Api-Key: dev-key" http://localhost:4000/v1/payments/pay_123/events

# 4. SSE without required header (warn mode -> X-Mockway-Validation: warn + logged in Inspector)
curl -i -N http://localhost:4000/v1/payments/pay_123/events

# 5. Get customer
curl -i http://localhost:4000/v1/customers/cus_42

# 6. WebSocket room (using websocat, wscat, or any WS client)
# ws://localhost:4000/v1/ws/rooms/general?token=demo
# Send: {"type":"ping"}  -> receives {"type":"pong", ...}
# Send: echo:hello       -> receives echo:hello
```

---

## Scenarios (`examples/mocks/scenarios/`)

| Scenario | Files | Behavior |
| --- | --- | --- |
| `insufficient-funds` | [`create-payment.md`](./mocks/scenarios/insufficient-funds/create-payment.md) | Overrides `payments-create` to return `422 Unprocessable Entity` |
| `fraud-review` | [`create-payment.md`](./mocks/scenarios/fraud-review/create-payment.md), [`get-payment.md`](./mocks/scenarios/fraud-review/get-payment.md) | Forces manual review status across both payment creation and lookup |
| `gateway-outage` | [`all-payments.md`](./mocks/scenarios/gateway-outage/all-payments.md) | Wildcard `/v1/payments/*` returning `503 Service Unavailable` |

```bash
# Test a scenario for a single request without changing global state
curl -i -X POST http://localhost:4000/v1/payments/merchant-42 \
  -H "Content-Type: application/json" \
  -H "X-Api-Key: dev-key" \
  -H "X-Mock-Scenario: insufficient-funds" \
  -d '{"amount": 5000}'

# Export examples to OpenAPI 3.1 or a single Hurl chain file
mockway export openapi --mocks ./examples/mocks --include-scenarios --out /tmp/payments-api.yaml
mockway export hurl --mocks ./examples/mocks --route payments-create --base-url http://localhost:4000 --out /tmp/payments.hurl
```
