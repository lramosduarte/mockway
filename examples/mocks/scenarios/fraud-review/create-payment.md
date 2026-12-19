---
id: payments-create
name: Create payment — fraud review rejection flow
mode: mock
tags: [payments, fraud, webhooks]
match:
  method: POST
  path: /v1/payments/:merchantId
  headers:
    x-api-key: "*"
---

Accepts payment as `PENDING`, sends a `payment.under_review` webhook after 500ms,
and 2 seconds later sends a `payment.rejected` webhook signed with the HMAC-SHA256 preset.

## Response

```yaml
status: 202
delay: 100ms
headers:
  content-type: application/json
```

```json
{
  "payment_id": "pay_fr_{{random_id}}",
  "merchant_id": "{{req.params.merchantId}}",
  "amount": {{req.body.amount}},
  "status": "PENDING",
  "created_at": "{{now}}"
}
```

## Chain

### 1. Notify payment entered fraud review
```yaml
delay: 500ms
method: POST
url: "{{req.body.callback_url}}"
auth:
  type: preset
  name: default_webhook
headers:
  content-type: application/json
  x-event-type: payment.under_review
```

```json
{
  "event": "payment.under_review",
  "payment_id": "{{res.body.payment_id}}",
  "status": "UNDER_REVIEW",
  "timestamp": "{{now}}"
}
```

### 2. Notify payment rejected by fraud review
```yaml
delay: 2s
method: POST
url: "{{req.body.callback_url}}"
auth:
  type: preset
  name: default_webhook
headers:
  content-type: application/json
  x-event-type: payment.rejected
```

```json
{
  "event": "payment.rejected",
  "payment_id": "{{res.body.payment_id}}",
  "status": "REJECTED",
  "reason": "HIGH_RISK_SCORE",
  "timestamp": "{{now}}"
}
```
