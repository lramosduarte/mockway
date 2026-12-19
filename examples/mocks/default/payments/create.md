---
id: payments-create
name: Create payment (happy path + webhook)
mode: mock
tags: [payments, webhooks]
proxy:
  target: "https://api-dev.gateway.local"
match:
  method: POST
  path: /v1/payments/:merchantId
  headers:
    x-api-key: "*"
---

Default payment creation mock. Immediately responds `202 Accepted` and triggers
a 2-step async chain simulating OAuth token retrieval followed by an approval webhook.

## Response

```yaml
status: 202
delay: 120ms
headers:
  content-type: application/json
  x-request-id: "{{uuid}}"
```

```json
{
  "payment_id": "pay_{{random_id}}",
  "merchant_id": "{{req.params.merchantId}}",
  "amount": {{req.body.amount}},
  "currency": "{{default req.body.currency \"USD\"}}",
  "status": "PENDING",
  "trace_id": "{{trace.id}}",
  "created_at": "{{now}}"
}
```

## Chain

### 1. Fetch callback OAuth token
```yaml
id: auth
delay: 300ms
method: POST
url: "{{env.APP_BASE_URL}}/oauth/token"
timeout: 5s
retries: 1
continue_on_error: false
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

### 2. Send payment approved webhook
```yaml
id: notify
delay: 1s
method: POST
url: "{{req.body.callback_url}}"
timeout: 10s
retries: 2
retry_backoff: 1s
when: steps.auth.status == 200
auth:
  type: bearer
  token: "{{steps.auth.body.access_token}}"
headers:
  content-type: application/json
  x-event-type: payment.approved
```

```json
{
  "event": "payment.approved",
  "payment_id": "{{res.body.payment_id}}",
  "merchant_id": "{{req.params.merchantId}}",
  "amount": {{req.body.amount}},
  "status": "APPROVED",
  "approved_at": "{{now}}"
}
```
