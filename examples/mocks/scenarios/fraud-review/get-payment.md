---
id: payments-get
name: Get payment — under fraud review
mode: mock
tags: [payments, fraud]
match:
  method: GET
  path: /v1/payments/:paymentId
---

Complements the `fraud-review` scenario so status lookups reflect `UNDER_REVIEW`.

## Response

```yaml
status: 200
headers:
  content-type: application/json
```

```json
{
  "payment_id": "{{req.params.paymentId}}",
  "status": "UNDER_REVIEW",
  "risk_score": 87,
  "updated_at": "{{now}}"
}
```
