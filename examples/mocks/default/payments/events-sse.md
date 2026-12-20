---
id: payments-events-sse
name: Payment lifecycle SSE stream
mode: sse
tags: [payments, sse, streaming]
match:
  method: GET
  path: /v1/payments/:paymentId/events
---

Streams synthetic payment status transitions over Server-Sent Events (SSE).

## Request

```yaml
validate: warn
error_status: 400
headers:
  x-api-key:
    type: string
    required: true
    min_length: 4
```

## Stream

```yaml
heartbeat: 15s
loop: false
events:
  - event: payment.pending
    id: "{{uuid}}"
    retry: 3000
    delay: 50ms
    type: json
    data:
      payment_id: "{{req.params.paymentId}}"
      status: PENDING
      trace_id: "{{trace.id}}"
  - event: payment.approved
    id: "{{uuid}}"
    delay: 150ms
    type: json
    data:
      payment_id: "{{req.params.paymentId}}"
      status: APPROVED
      approved_at: "{{now}}"
```
