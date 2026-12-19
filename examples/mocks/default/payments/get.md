---
id: payments-get
name: Get payment status
mode: mock
tags: [payments]
proxy:
  target: "https://api-dev.gateway.local"
match:
  method: GET
  path: /v1/payments/:paymentId
---

Returns the default state of an approved payment.

## Response

```yaml
status: 200
delay: 40ms
headers:
  content-type: application/json
```

```json
{
  "payment_id": "{{req.params.paymentId}}",
  "status": "APPROVED",
  "amount": 19990,
  "currency": "USD",
  "updated_at": "{{now}}"
}
```
