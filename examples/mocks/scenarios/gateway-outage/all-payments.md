---
id: payments-outage
name: Payments gateway unavailable
mode: mock
priority: 100
tags: [payments, chaos]
match:
  method: ANY
  path: /v1/payments/*
---

Simulates a complete payments gateway outage using a high-priority wildcard route.

## Response

```yaml
status: 503
delay: 500ms..1500ms
headers:
  content-type: application/json
  retry-after: "30"
```

```json
{
  "error": "SERVICE_UNAVAILABLE",
  "message": "Payments gateway temporarily unavailable."
}
```
