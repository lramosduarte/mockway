---
id: payments-create-high-value
name: Create payment — high value (> $100)
mode: mock
priority: 10
tags: [payments, webhooks, conditional]
match:
  method: POST
  path: /v1/payments/:merchantId
  headers:
    x-api-key: "*"
  when: req.body.amount > 10000
---

Conditional route example (Style A): carries `priority: 10` and `match.when` checking
the incoming amount. Payments above $100 (`amount > 10000` in cents) match here;
smaller amounts fall through to `payments-create` (`priority: 0`).

## Response

```yaml
status: 202
delay: 100ms
headers:
  content-type: application/json
  x-request-id: "{{uuid}}"
```

```json
{
  "payment_id": "pay_hv_{{random_id}}",
  "merchant_id": "{{req.params.merchantId}}",
  "amount": {{req.body.amount}},
  "status": "UNDER_REVIEW",
  "trace_id": "{{trace.id}}",
  "created_at": "{{now}}"
}
```

## Chain

### 1. Fetch auth token
```yaml
id: auth
delay: 500ms
when: req.body.callback_url != nil && req.body.callback_url != ""
method: POST
url: "{{env.APP_BASE_URL}}/oauth/token"
timeout: 5s
continue_on_error: true
headers:
  content-type: application/json
```

```json
{
  "grant_type": "client_credentials",
  "client_id": "{{env.WEBHOOK_CLIENT_ID}}",
  "client_secret": "{{env.WEBHOOK_CLIENT_SECRET}}"
}
```

### 2. Auth succeeded → send reviewed webhook after 2s
```yaml
id: webhook_ok
delay: 2s
when: steps.auth.status == 200
method: POST
url: "{{req.body.callback_url}}"
auth:
  type: bearer
  token: "{{steps.auth.body.access_token}}"
headers:
  content-type: application/json
  x-event-type: payment.reviewed
```

```json
{
  "event": "payment.reviewed",
  "payment_id": "{{res.body.payment_id}}",
  "merchant_id": "{{req.params.merchantId}}",
  "amount": {{req.body.amount}},
  "approved": true,
  "reviewed_at": "{{now}}"
}
```

### 3. Auth failed → notify failure/DLQ endpoint after 1s
```yaml
id: webhook_err
delay: 1s
when: steps.auth.status >= 400 || steps.auth.error != ""
method: POST
url: "{{env.APP_BASE_URL}}/webhooks/failures"
headers:
  content-type: application/json
```

```json
{
  "event": "webhook.auth_failed",
  "payment_id": "{{res.body.payment_id}}",
  "auth_status": {{steps.auth.status}},
  "error": "{{steps.auth.error}}"
}
```
