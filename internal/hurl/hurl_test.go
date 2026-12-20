package hurl

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/parser"
)

const sampleChainedHurl = `
# Create payment and deliver async webhook
# Exercises request contract, capture propagation, and chain step options.
POST https://api.example.com/v1/payments/merchant-42
X-Api-Key: secret-key-123
Content-Type: application/json
[QueryStringParams]
currency: USD
{
  "amount": 19990,
  "customer": {
    "email": "alice@example.com"
  },
  "callback_url": "https://hooks.example.com/payments"
}
HTTP 202
Content-Type: application/json
[Captures]
payment_id: jsonpath "$.payment_id"
[Asserts]
jsonpath "$.status" == "PENDING"
{
  "payment_id": "pay_12345",
  "status": "PENDING"
}

# Fetch OAuth token
POST https://auth.example.com/oauth/token
Content-Type: application/json
[Options]
delay: 200ms
retry: 2
retry-interval: 300ms
max-time: 5s
{
  "grant_type": "client_credentials"
}
HTTP 200
[Captures]
access_token: jsonpath "$.access_token"

# Notify payment approved
POST https://hooks.example.com/payments
Authorization: Bearer {{access_token}}
Content-Type: application/json
[Options]
delay: 500ms
{
  "event": "payment.approved",
  "payment_id": "{{payment_id}}",
  "tenant": "{{TENANT_ID}}"
}
HTTP 200
`

func TestImportHurlChainModeAndStrictLoad(t *testing.T) {
	outDir := t.TempDir()
	opts := ImportOptions{
		OutDir:       outDir,
		RouteID:      "payments-hurl-flow",
		Mode:         "chain",
		ValidateMode: "warn",
		Overwrite:    true,
	}

	report, routes, err := ImportHurl([]byte(sampleChainedHurl), opts)
	if err != nil {
		t.Fatalf("ImportHurl failed: %v", err)
	}
	if len(routes) != 1 {
		t.Fatalf("expected 1 chained route, got %d", len(routes))
	}
	rt := routes[0]
	if rt.ID != "payments-hurl-flow" || rt.Match.Method != "POST" || rt.Match.Path != "/v1/payments/merchant-42" {
		t.Fatalf("unexpected primary route match: %+v", rt.Match)
	}
	if rt.Request == nil {
		t.Fatalf("expected inferred ## Request contract")
	}
	if rt.Request.Headers["x-api-key"].Required != true {
		t.Fatalf("expected x-api-key required header rule, got %+v", rt.Request.Headers)
	}
	if rt.Request.Body["amount"].Type != "integer" || rt.Request.Body["customer.email"].Format != "email" || rt.Request.Body["callback_url"].Format != "uri" {
		t.Fatalf("unexpected inferred body rules: %+v", rt.Request.Body)
	}
	if rt.Response.Status != 202 || !strings.Contains(rt.Response.Body, "pay_12345") {
		t.Fatalf("unexpected response spec: %+v", rt.Response)
	}
	if len(rt.Chain) != 2 {
		t.Fatalf("expected 2 chain steps, got %d", len(rt.Chain))
	}

	step1 := rt.Chain[0]
	if step1.Delay != "200ms" || step1.Retries != 2 || step1.RetryBackoff != "300ms" || step1.Timeout != "5s" {
		t.Fatalf("unexpected step1 options: %+v", step1)
	}

	step2 := rt.Chain[1]
	if step2.Auth == nil || step2.Auth.Type != "bearer" || !strings.Contains(step2.Auth.Token, "{{steps."+step1.ID+".body.access_token}}") {
		t.Fatalf("expected bearer token wired to step1 capture, got %+v", step2.Auth)
	}
	if !strings.Contains(step2.Body, "{{res.body.payment_id}}") || !strings.Contains(step2.Body, "{{env.TENANT_ID}}") {
		t.Fatalf("expected payment_id->res.body and TENANT_ID->env rewrite in step2 body:\n%s", step2.Body)
	}

	if err := WriteImportedRoutes(report, routes, opts); err != nil {
		t.Fatalf("WriteImportedRoutes failed: %v", err)
	}

	// Generated .md must pass strict validation with 0 errors and 0 warnings.
	loaded, err := parser.LoadDirectory(outDir)
	if err != nil {
		t.Fatalf("LoadDirectory failed: %v", err)
	}
	if loaded.Result.HasErrors() || loaded.Result.HasWarnings() {
		t.Fatalf("expected strict clean load, got errors=%+v warnings=%+v", loaded.Result.Errors, loaded.Result.Warnings)
	}
}

func TestImportHurlRoutesMode(t *testing.T) {
	_, routes, err := ImportHurl([]byte(sampleChainedHurl), ImportOptions{Mode: "routes"})
	if err != nil {
		t.Fatalf("ImportHurl routes mode failed: %v", err)
	}
	if len(routes) != 3 {
		t.Fatalf("expected 3 standalone routes, got %d", len(routes))
	}
}

func TestExportHurlSingleRouteWithChainAndRoundTrip(t *testing.T) {
	mocksDir := filepath.Join("..", "..", "examples", "mocks")
	loaded, err := parser.LoadDirectory(mocksDir)
	if err != nil {
		t.Fatalf("LoadDirectory failed: %v", err)
	}

	hurlBytes, _, err := ExportHurl(loaded.Defaults, ExportOptions{
		BaseURL:       "http://localhost:4000",
		RouteID:       "payments-create",
		IncludeChains: true,
	})
	if err != nil {
		t.Fatalf("ExportHurl failed: %v", err)
	}
	out := string(hurlBytes)
	if !strings.Contains(out, "POST http://localhost:4000/v1/payments/merchantId-sample") {
		t.Fatalf("missing trigger request in exported hurl:\n%s", out)
	}
	if !strings.Contains(out, "HTTP 202") || !strings.Contains(out, "[Captures]") || !strings.Contains(out, `jsonpath "$.payment_id"`) {
		t.Fatalf("expected HTTP 202 and automatic payment_id capture:\n%s", out)
	}
	if !strings.Contains(out, `jsonpath "$.access_token"`) || !strings.Contains(out, "Authorization: Bearer {{step_auth_access_token}}") {
		t.Fatalf("expected auth capture and bearer propagation in exported hurl:\n%s", out)
	}

	// Exported .hurl must parse cleanly back via hurl.Parse and import back into valid Mockway route.
	parsed, err := Parse(hurlBytes)
	if err != nil {
		t.Fatalf("re-parse exported hurl failed: %v\n%s", err, out)
	}
	if len(parsed.Entries) != 3 {
		t.Fatalf("expected 3 entries (1 trigger + 2 chain steps), got %d", len(parsed.Entries))
	}

	_, reimported, err := ImportHurl(hurlBytes, ImportOptions{Mode: "chain", RouteID: "reimported-payments"})
	if err != nil || len(reimported) != 1 || len(reimported[0].Chain) != 2 {
		t.Fatalf("round-trip ImportHurl failed: err=%v routes=%+v", err, reimported)
	}
	cfg := domain.DefaultConfig()
	var vr parser.ValidationResult
	parser.ValidateRoute(reimported[0], &cfg, true, &vr)
	if vr.HasErrors() {
		t.Fatalf("round-tripped route has validation errors: %+v", vr.Errors)
	}
}
