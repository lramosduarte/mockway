package parser

import (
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
	if len(loaded.Defaults) != 4 {
		t.Fatalf("expected 4 default routes, got %d", len(loaded.Defaults))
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
