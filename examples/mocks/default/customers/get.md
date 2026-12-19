---
id: customers-get
name: Get customer
mode: mock
tags: [customers]
proxy:
  target: "https://api-dev.customers.local"
  preserve_host: false
match:
  method: GET
  path: /v1/customers/:customerId
---

Customer lookup mock with `proxy.target` preconfigured so you can flip
between `mock` and `proxy` in one click in the UI or via `PATCH /_admin/routes/customers-get/mode`.

## Response

```yaml
status: 200
headers:
  content-type: application/json
```

```json
{
  "customer_id": "{{req.params.customerId}}",
  "name": "Test Customer",
  "tier": "STANDARD",
  "active": true
}
```
