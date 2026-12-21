package parser

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/lramosduarte/mockway/internal/domain"
)

func TestLoadExamplesDirectoryStrict(t *testing.T) {
	mocksDir := filepath.Join("..", "..", "examples", "mocks")
	loaded, err := LoadDirectory(mocksDir)
	if err != nil {
		t.Fatalf("LoadDirectory failed: %v", err)
	}
	if loaded.Result.HasErrors() {
		for _, e := range loaded.Result.Errors {
			t.Errorf("validation error: %s", e.Error())
		}
	}
	if loaded.Result.HasWarnings() {
		for _, w := range loaded.Result.Warnings {
			t.Errorf("validation warning: %s", w.Error())
		}
	}
	if len(loaded.Defaults) != 6 {
		t.Fatalf("expected 6 default routes, got %d", len(loaded.Defaults))
	}
	if len(loaded.Scenarios) != 3 {
		t.Fatalf("expected 3 scenarios, got %d", len(loaded.Scenarios))
	}
}

func TestParseAndSerializeRoundTrip(t *testing.T) {
	src := `---
id: demo-route
name: Demo route
mode: mock
priority: 5
tags: [demo, test]
match:
  method: POST
  path: /v1/demo/:id
  headers:
    x-api-key: "*"
  when: req.body.amount > 100
---

Human documentation paragraph.

## Response

` + "```yaml" + `
status: 201
delay: 50ms
headers:
  content-type: application/json
` + "```" + `

` + "```json" + `
{"ok": true, "id": "{{req.params.id}}"}
` + "```" + `

## Chain

### 1. Send webhook
` + "```yaml" + `
id: hook
delay: 200ms
method: POST
url: "http://localhost:9999/hook"
` + "```" + `

` + "```json" + `
{"event": "demo.created"}
` + "```" + `
`

	route, err := ParseMarkdown([]byte(src), "fallback")
	if err != nil {
		t.Fatalf("ParseMarkdown error: %v", err)
	}
	if route.ID != "demo-route" || route.Priority != 5 || route.Response.Status != 201 {
		t.Fatalf("unexpected route: %+v", route)
	}
	if len(route.Chain) != 1 || route.Chain[0].ID != "hook" {
		t.Fatalf("unexpected chain: %+v", route.Chain)
	}

	md, err := SerializeMarkdown(route)
	if err != nil {
		t.Fatalf("SerializeMarkdown error: %v", err)
	}
	route2, err := ParseMarkdown([]byte(md), "fallback")
	if err != nil {
		t.Fatalf("re-parse serialized markdown failed: %v\nmarkdown:\n%s", err, md)
	}
	if route2.ID != route.ID || route2.Match.When != route.Match.When || route2.Response.Body != route.Response.Body {
		t.Fatalf("round-trip mismatch:\nwant: %+v\ngot:  %+v", route, route2)
	}
}

func TestValidateRouteErrors(t *testing.T) {
	cfg := domain.DefaultConfig()
	bad := &domain.Route{
		ID:   "bad route id!",
		Mode: domain.ModeProxy,
		Match: domain.MatchConfig{
			Method: "BOGUS",
			Path:   "no-leading-slash/*/more",
			Headers: map[string]string{
				"x-re": "~/[unclosed/",
			},
			When: "1 + 1",
		},
		Proxy: &domain.ProxyConfig{
			StripPrefix: "/a",
			RewritePath: "/b",
		},
		Response: domain.ResponseSpec{
			Status: 999,
			Delay:  "500ms..100ms",
		},
		Chain: []domain.ChainStep{
			{
				Method: "INVALID",
				URL:    "",
				Auth:   &domain.AuthConfig{Type: "preset", Name: "missing_preset"},
			},
		},
	}

	var res ValidationResult
	ValidateRoute(bad, &cfg, false, &res)
	if len(res.Errors) < 8 {
		t.Fatalf("expected many validation errors, got %d: %+v", len(res.Errors), res.Errors)
	}
}

func TestParseAndValidateRequestContract(t *testing.T) {
	src := `---
id: contract-route
match:
  method: POST
  path: /v1/orders
---

## Request

` + "```yaml" + `
validate: strict
error_status: 422
headers:
  x-api-key:
    type: string
    required: true
    min_length: 8
query:
  currency:
    type: string
    enum: [USD, BRL]
    default: USD
body:
  amount:
    type: integer
    required: true
    min: 1
    max: 1000
  customer.email:
    type: string
    format: email
` + "```" + `

## Response

` + "```yaml" + `
status: 201
` + "```" + `

` + "```json" + `
{"ok": true}
` + "```" + `
`
	route, err := ParseMarkdown([]byte(src), "fallback")
	if err != nil {
		t.Fatalf("ParseMarkdown failed: %v", err)
	}
	if !route.HasRequest || route.Request == nil {
		t.Fatalf("expected parsed RequestSpec")
	}
	if route.Request.Validate != "strict" || route.Request.ErrorStatus != 422 {
		t.Fatalf("unexpected request spec header: %+v", route.Request)
	}
	if _, ok := route.Request.Body["customer.email"]; !ok {
		t.Fatalf("expected customer.email in body rules")
	}

	cfg := domain.DefaultConfig()
	var vr ValidationResult
	ValidateRoute(route, &cfg, false, &vr)
	if vr.HasErrors() || vr.HasWarnings() {
		t.Fatalf("expected clean validation, got errors=%+v warnings=%+v", vr.Errors, vr.Warnings)
	}

	// Round-trip serialization
	md, err := SerializeMarkdown(route)
	if err != nil {
		t.Fatalf("SerializeMarkdown failed: %v", err)
	}
	route2, err := ParseMarkdown([]byte(md), "fallback")
	if err != nil {
		t.Fatalf("re-parse failed: %v\n%s", err, md)
	}
	if route2.Request == nil || route2.Request.ErrorStatus != 422 || len(route2.Request.Body) != 2 {
		t.Fatalf("round-trip RequestSpec mismatch: %+v", route2.Request)
	}

	// Invalid request contract rules
	minV, maxV := 10.0, 5.0
	minL := 3
	badReq := &domain.Route{
		ID:   "bad-req",
		Mode: domain.ModeMock,
		Match: domain.MatchConfig{
			Method: "POST",
			Path:   "/v1/bad",
		},
		HasResponse: true,
		Response:    domain.ResponseSpec{Status: 200},
		Request: &domain.RequestSpec{
			Validate:    "invalid-mode",
			ErrorStatus: 200,
			Body: map[string]domain.FieldRule{
				"a": {Type: "bogus", Format: "unknown", Pattern: "[unclosed"},
				"b": {Type: "integer", Min: &minV, Max: &maxV, MinLength: &minL},
			},
		},
	}
	var vrBad ValidationResult
	ValidateRoute(badReq, &cfg, false, &vrBad)
	if len(vrBad.Errors) < 6 {
		t.Fatalf("expected >= 6 errors for bad RequestSpec, got %d: %+v", len(vrBad.Errors), vrBad.Errors)
	}
	if len(vrBad.Warnings) == 0 {
		t.Fatalf("expected warning for min_length on integer field")
	}
}

func TestParseAndValidateStreamSSEAndWS(t *testing.T) {
	sseDoc := `---
id: payments-stream
mode: sse
match:
  method: GET
  path: /v1/payments/:id/events
---

## Stream

` + "```yaml" + `
heartbeat: 15s
loop: false
events:
  - event: payment.pending
    delay: 100ms
    type: json
    data:
      payment_id: "{{req.params.id}}"
      status: PENDING
` + "```" + `
`
	r, err := ParseMarkdown([]byte(sseDoc), "fallback")
	if err != nil {
		t.Fatalf("ParseMarkdown SSE failed: %v", err)
	}
	if r.Mode != domain.ModeSSE || r.Stream == nil || len(r.Stream.Events) != 1 {
		t.Fatalf("unexpected parsed SSE route: %+v", r)
	}
	cfg := domain.DefaultConfig()
	var vr ValidationResult
	ValidateRoute(r, &cfg, false, &vr)
	if vr.HasErrors() || vr.HasWarnings() {
		t.Fatalf("expected clean SSE validation, got errors=%+v warnings=%+v", vr.Errors, vr.Warnings)
	}
	md, err := SerializeMarkdown(r)
	if err != nil {
		t.Fatalf("SerializeMarkdown SSE failed: %v", err)
	}
	r2, err := ParseMarkdown([]byte(md), "fallback")
	if err != nil || r2.Stream == nil || len(r2.Stream.Events) != 1 {
		t.Fatalf("round-trip SSE failed: err=%v r2=%+v", err, r2)
	}

	wsDoc := `---
id: chat-ws
mode: ws
match:
  method: GET
  path: /v1/ws/:room
---

## Stream

` + "```yaml" + `
heartbeat: 20s
close_code: 1000
on_connect:
  - type: json
    data:
      event: connected
on_message:
  - when: 'msg.raw startsWith "echo:"'
    echo: true
` + "```" + `
`
	rw, err := ParseMarkdown([]byte(wsDoc), "fallback")
	if err != nil {
		t.Fatalf("ParseMarkdown WS failed: %v", err)
	}
	var vrW ValidationResult
	ValidateRoute(rw, &cfg, false, &vrW)
	if vrW.HasErrors() || vrW.HasWarnings() {
		t.Fatalf("expected clean WS validation, got errors=%+v warnings=%+v", vrW.Errors, vrW.Warnings)
	}
}

func TestLoadDirectoriesLayeredMerge(t *testing.T) {
	baseDir := t.TempDir()
	squadDir := t.TempDir()

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(filepath.Join(baseDir, "_config.yaml"), "scenario_header: X-Base-Scenario\nauth_presets:\n  base_preset:\n    type: bearer\n    token: base\n")
	writeFile(filepath.Join(baseDir, "default", "orders.md"), "---\nid: orders-get\nmatch:\n  method: GET\n  path: /v1/orders\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n{\"source\":\"base\"}\n```\n")
	writeFile(filepath.Join(baseDir, "default", "users.md"), "---\nid: users-get\nmatch:\n  method: GET\n  path: /v1/users\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n{\"source\":\"base\"}\n```\n")
	writeFile(filepath.Join(baseDir, "scenarios", "outage", "orders.md"), "---\nid: orders-get\nmatch:\n  method: GET\n  path: /v1/orders\n---\n## Response\n```yaml\nstatus: 503\n```\n")

	// Squad overrides orders-get, adds squad-only route, extends outage scenario, and adds its own scenario.
	writeFile(filepath.Join(squadDir, "_config.yaml"), "auth_presets:\n  squad_preset:\n    type: bearer\n    token: squad\n")
	writeFile(filepath.Join(squadDir, "default", "orders.md"), "---\nid: orders-get\nmatch:\n  method: GET\n  path: /v1/orders\n---\n## Response\n```yaml\nstatus: 201\n```\n```json\n{\"source\":\"squad\"}\n```\n")
	writeFile(filepath.Join(squadDir, "default", "checkout.md"), "---\nid: checkout-post\nmatch:\n  method: POST\n  path: /v1/checkout\n---\n## Response\n```yaml\nstatus: 202\n```\n")
	writeFile(filepath.Join(squadDir, "scenarios", "outage", "checkout.md"), "---\nid: checkout-post\nmatch:\n  method: POST\n  path: /v1/checkout\n---\n## Response\n```yaml\nstatus: 502\n```\n")

	loaded, err := LoadDirectories([]string{baseDir, squadDir})
	if err != nil {
		t.Fatalf("LoadDirectories failed: %v", err)
	}
	if loaded.Result.HasErrors() {
		t.Fatalf("unexpected validation errors: %+v", loaded.Result.Errors)
	}
	if loaded.Config.ScenarioHeader != "X-Base-Scenario" {
		t.Fatalf("expected preserved base scenario_header, got %q", loaded.Config.ScenarioHeader)
	}
	if _, ok := loaded.Config.AuthPresets["base_preset"]; !ok {
		t.Fatalf("expected base_preset to be preserved in merged auth_presets")
	}
	if _, ok := loaded.Config.AuthPresets["squad_preset"]; !ok {
		t.Fatalf("expected squad_preset in merged auth_presets")
	}
	if len(loaded.Defaults) != 3 {
		t.Fatalf("expected 3 merged default routes, got %d", len(loaded.Defaults))
	}
	for _, r := range loaded.Defaults {
		if r.ID == "orders-get" && r.Response.Status != 201 {
			t.Fatalf("expected squad to override orders-get status=201, got %d", r.Response.Status)
		}
	}
	outage := loaded.Scenarios["outage"]
	if outage == nil || len(outage.Routes) != 2 {
		t.Fatalf("expected merged outage scenario with 2 routes, got %+v", outage)
	}
}

func TestLoadSourcesFlatSingleFileZipAndScenarioFiles(t *testing.T) {
	tmp := t.TempDir()

	writeZip := func(zipPath string, files map[string]string) {
		t.Helper()
		f, err := os.Create(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		for name, content := range files {
			w, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Flat directory passed to --mocks (no default/ or scenarios/ subdirs)
	flatDir := filepath.Join(tmp, "flat-mocks")
	if err := os.MkdirAll(flatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flatDir, "ping.md"), []byte("---\nid: ping\nmatch:\n  method: GET\n  path: /ping\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n{\"ok\":true}\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	loadedFlat, err := LoadDirectory(flatDir)
	if err != nil || loadedFlat.Result.HasErrors() {
		t.Fatalf("LoadDirectory(flat) failed: err=%v errs=%+v", err, loadedFlat.Result.Errors)
	}
	if len(loadedFlat.Defaults) != 1 || loadedFlat.Defaults[0].ID != "ping" {
		t.Fatalf("expected 1 default route 'ping', got %+v", loadedFlat.Defaults)
	}

	// 2. Single .md file passed to --mocks
	singleFile := filepath.Join(tmp, "solo.md")
	if err := os.WriteFile(singleFile, []byte("---\nid: solo\nmatch:\n  method: GET\n  path: /solo\n---\n## Response\n```yaml\nstatus: 204\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	loadedSolo, err := LoadDirectory(singleFile)
	if err != nil || loadedSolo.Result.HasErrors() {
		t.Fatalf("LoadDirectory(single.md) failed: err=%v errs=%+v", err, loadedSolo.Result.Errors)
	}
	if len(loadedSolo.Defaults) != 1 || loadedSolo.Defaults[0].ID != "solo" {
		t.Fatalf("expected 1 default route 'solo', got %+v", loadedSolo.Defaults)
	}

	// 3. Multi-scenario .zip passed via --scenario-file on top of flat base defaults
	multiZip := filepath.Join(tmp, "bundle.zip")
	writeZip(multiZip, map[string]string{
		"scenarios/outage/ping.md":   "---\nid: ping\nmatch:\n  method: GET\n  path: /ping\n---\n## Response\n```yaml\nstatus: 503\n```\n",
		"scenarios/degraded/ping.md": "---\nid: ping\nmatch:\n  method: GET\n  path: /ping\n---\n## Response\n```yaml\nstatus: 429\n```\n",
	})
	loadedMulti, scNames, err := LoadSources([]string{flatDir}, []string{multiZip})
	if err != nil || loadedMulti.Result.HasErrors() {
		t.Fatalf("LoadSources(multiZip) failed: err=%v errs=%+v", err, loadedMulti.Result.Errors)
	}
	if len(scNames) != 2 || scNames[0] != "degraded" || scNames[1] != "outage" {
		t.Fatalf("expected scenario names [degraded outage], got %+v", scNames)
	}
	if loadedMulti.Scenarios["outage"] == nil || loadedMulti.Scenarios["degraded"] == nil {
		t.Fatalf("expected both scenarios loaded, got %+v", loadedMulti.Scenarios)
	}

	// 4. Flat .zip passed via --scenario-file derives scenario name from zip filename
	flatZip := filepath.Join(tmp, "checkout-timeout.zip")
	writeZip(flatZip, map[string]string{
		"timeout.md": "---\nid: ping\nmatch:\n  method: GET\n  path: /ping\n---\n## Response\n```yaml\nstatus: 504\n```\n",
	})
	loadedSingleSc, singleScNames, err := LoadSources([]string{flatDir}, []string{flatZip})
	if err != nil || loadedSingleSc.Result.HasErrors() {
		t.Fatalf("LoadSources(flatZip) failed: err=%v errs=%+v", err, loadedSingleSc.Result.Errors)
	}
	if len(singleScNames) != 1 || singleScNames[0] != "checkout-timeout" {
		t.Fatalf("expected [checkout-timeout], got %+v", singleScNames)
	}

	// 5. Duplicate route ID inside the same scenario in a zip must fail validation
	dupZip := filepath.Join(tmp, "dup.zip")
	writeZip(dupZip, map[string]string{
		"scenarios/conflict/a.md": "---\nid: dup-id\nmatch:\n  method: GET\n  path: /a\n---\n## Response\n```yaml\nstatus: 200\n```\n",
		"scenarios/conflict/b.md": "---\nid: dup-id\nmatch:\n  method: GET\n  path: /b\n---\n## Response\n```yaml\nstatus: 200\n```\n",
	})
	loadedDup, _, err := LoadSources(nil, []string{dupZip})
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if !loadedDup.Result.HasErrors() {
		t.Fatalf("expected validation error for duplicate route id inside same scenario")
	}
}
