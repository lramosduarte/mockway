---
id: payments-create
name: Create payment — insufficient funds
mode: mock
tags: [payments, errors]
match:
  method: POST
  path: /v1/payments/:merchantId
---

Overrides `payments-create` to return `422 Unprocessable Entity` with no webhook chain.
All other routes continue serving from `default/`.

## Response

```yaml
status: 422
delay: 80ms
headers:
  content-type: application/json
```

```json
{
  "error": "INSUFFICIENT_FUNDS",
  "message": "Insufficient funds to complete this transaction.",
  "merchant_id": "{{req.params.merchantId}}",
  "request_id": "{{uuid}}"
}
```
