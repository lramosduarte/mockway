package openapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/parser"
)

func TestExportOpenAPI31FromExamplesRoundTrip(t *testing.T) {
	mocksDir := filepath.Join("..", "..", "examples", "mocks")
	loaded, err := parser.LoadDirectory(mocksDir)
	if err != nil {
		t.Fatalf("LoadDirectory failed: %v", err)
	}

	// Export JSON
	jsonBytes, _, err := ExportOpenAPI(loaded, ExportOptions{
		Title:            "Payments Mock",
		Version:          "0.3.0",
		ServerURL:        "http://localhost:4000",
		Format:           "json",
		IncludeScenarios: true,
	})
	if err != nil {
		t.Fatalf("ExportOpenAPI JSON failed: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(jsonBytes, &doc); err != nil {
		t.Fatalf("exported JSON is invalid: %v\n%s", err, string(jsonBytes))
	}
	if doc["openapi"] != "3.1.0" {
		t.Fatalf("expected openapi 3.1.0, got %v", doc["openapi"])
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok || len(paths) < 3 {
		t.Fatalf("expected >= 3 paths in exported spec, got %+v", paths)
	}

	// Round-trip: import exported YAML back into mockway routes and validate them cleanly.
	yamlBytes, _, err := ExportOpenAPI(loaded, ExportOptions{
		Title:            "Payments Mock",
		Format:           "yaml",
		IncludeScenarios: true,
	})
	if err != nil {
		t.Fatalf("ExportOpenAPI YAML failed: %v", err)
	}
	_, importedRoutes, _, err := ImportOpenAPI(context.Background(), yamlBytes, ImportOptions{
		ValidateMode: "warn",
	})
	if err != nil {
		t.Fatalf("round-trip ImportOpenAPI failed: %v", err)
	}
	if len(importedRoutes) < 3 {
		t.Fatalf("expected >= 3 round-tripped routes, got %d", len(importedRoutes))
	}
	cfg := domain.DefaultConfig()
	for _, r := range importedRoutes {
		var vr parser.ValidationResult
		parser.ValidateRoute(r, &cfg, true, &vr)
		if vr.HasErrors() {
			t.Errorf("round-tripped route %s has validation errors: %+v", r.ID, vr.Errors)
		}
	}
}

func TestExportOpenAPI31RequestContractSchema(t *testing.T) {
	minV := 1.0
	r := &domain.Route{
		ID:   "orders-create",
		Name: "Create order",
		Mode: domain.ModeMock,
		Match: domain.MatchConfig{
			Method: "POST",
			Path:   "/v1/orders/:orgId",
		},
		Request: &domain.RequestSpec{
			Validate: "strict",
			Headers: map[string]domain.FieldRule{
				"x-api-key": {Type: "string", Required: true},
			},
			Body: map[string]domain.FieldRule{
				"amount":         {Type: "integer", Required: true, Min: &minV},
				"customer.email": {Type: "string", Required: true, Format: "email"},
				"customer.note":  {Type: "string", Nullable: true},
			},
		},
		Response: domain.ResponseSpec{
			Status:   201,
			BodyType: "json",
			Body:     `{"order_id":"ord_{{random_id}}","amount":{{req.body.amount}}}`,
		},
	}

	out, _, err := ExportOpenAPIFromRoutes([]*domain.Route{r}, nil, ExportOptions{Format: "json"})
	if err != nil {
		t.Fatalf("ExportOpenAPIFromRoutes failed: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("invalid exported JSON: %v", err)
	}
	paths := doc["paths"].(map[string]any)
	post := paths["/v1/orders/{orgId}"].(map[string]any)["post"].(map[string]any)
	rb := post["requestBody"].(map[string]any)
	schema := rb["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	custProps := props["customer"].(map[string]any)["properties"].(map[string]any)
	noteType := custProps["note"].(map[string]any)["type"].([]any)
	if len(noteType) != 2 || noteType[0] != "string" || noteType[1] != "null" {
		t.Fatalf("expected OpenAPI 3.1 nullable type array [string, null], got %+v", noteType)
	}
}
