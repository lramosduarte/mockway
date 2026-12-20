package openapi

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/lramosduarte/mockway/internal/parser"
)

const sampleOpenAPI30YAML = `
openapi: 3.0.3
info:
  title: Payments API
  version: 1.0.0
servers:
  - url: https://api.example.com/v1
paths:
  /payments/{merchantId}:
    post:
      operationId: createPayment
      summary: Create a payment
      tags: [payments]
      parameters:
        - name: merchantId
          in: path
          required: true
          schema:
            type: string
        - name: x-api-key
          in: header
          required: true
          schema:
            type: string
            minLength: 8
        - name: currency
          in: query
          schema:
            type: string
            enum: [USD, BRL]
            default: USD
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/CreatePaymentRequest'
      responses:
        '201':
          description: Created
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/PaymentResponse'
        '422':
          description: Validation error
          content:
            application/json:
              example:
                error: invalid_amount
components:
  schemas:
    CreatePaymentRequest:
      type: object
      required: [amount, customer]
      properties:
        amount:
          type: integer
          minimum: 1
          maximum: 100000
        customer:
          type: object
          required: [email]
          properties:
            email:
              type: string
              format: email
            note:
              type: string
              nullable: true
    PaymentResponse:
      type: object
      properties:
        payment_id:
          type: string
          format: uuid
        status:
          type: string
          enum: [PENDING, APPROVED]
`

const sampleOpenAPI31JSON = `{
  "openapi": "3.1.0",
  "info": { "title": "Graph API", "version": "2.0.0" },
  "paths": {
    "/nodes/{id}": {
      "get": {
        "operationId": "getNode",
        "summary": "Get cyclic node",
        "responses": {
          "200": {
            "description": "OK",
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/Node" }
              }
            }
          }
        }
      },
      "post": {
        "operationId": "createNode",
        "requestBody": {
          "content": {
            "application/json": {
              "schema": { "$ref": "#/components/schemas/Node" }
            }
          }
        },
        "responses": {
          "200": { "description": "OK" }
        }
      }
    }
  },
  "components": {
    "schemas": {
      "Node": {
        "type": "object",
        "required": ["id"],
        "properties": {
          "id": { "type": "string", "format": "uuid" },
          "label": { "type": ["string", "null"], "maxLength": 40 },
          "parent": { "$ref": "#/components/schemas/Node" }
        }
      }
    }
  }
}`

func TestImportOpenAPI30AndWriteStrictValid(t *testing.T) {
	outDir := t.TempDir()
	opts := ImportOptions{
		OutDir:             outDir,
		ValidateMode:       "warn",
		WithErrorScenarios: true,
		Overwrite:          true,
	}

	report, defaults, scenarios, err := ImportOpenAPI(context.Background(), []byte(sampleOpenAPI30YAML), opts)
	if err != nil {
		t.Fatalf("ImportOpenAPI failed: %v", err)
	}
	if len(defaults) != 1 {
		t.Fatalf("expected 1 default route, got %d", len(defaults))
	}
	r := defaults[0]
	if r.ID != "createPayment" || r.Match.Path != "/v1/payments/:merchantId" || r.Match.Method != "POST" {
		t.Fatalf("unexpected route metadata: %+v", r)
	}
	if r.Request == nil || r.Request.Validate != "warn" {
		t.Fatalf("expected RequestSpec with warn mode, got %+v", r.Request)
	}
	if _, ok := r.Request.Headers["x-api-key"]; !ok {
		t.Fatalf("expected x-api-key header rule")
	}
	if _, ok := r.Request.Body["customer.email"]; !ok {
		t.Fatalf("expected flattened customer.email body rule, got %+v", r.Request.Body)
	}
	if !r.Request.Body["customer.note"].Nullable {
		t.Fatalf("expected customer.note to be nullable")
	}
	if r.Response.Status != 201 || r.Response.BodyType != "json" || r.Response.Body == "" {
		t.Fatalf("unexpected response spec: %+v", r.Response)
	}
	if len(scenarios["error-422"]) != 1 || scenarios["error-422"][0].Response.Status != 422 {
		t.Fatalf("expected error-422 scenario, got %+v", scenarios)
	}

	if err := WriteImportedRoutes(report, defaults, scenarios, opts); err != nil {
		t.Fatalf("WriteImportedRoutes failed: %v", err)
	}
	if len(report.DefaultFiles) != 1 || len(report.ScenarioFiles) != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}

	// Generated directory must load cleanly with zero validation errors or warnings.
	loaded, err := parser.LoadDirectory(outDir)
	if err != nil {
		t.Fatalf("LoadDirectory failed: %v", err)
	}
	if loaded.Result.HasErrors() || loaded.Result.HasWarnings() {
		t.Fatalf("expected strict clean load, got errors=%+v warnings=%+v", loaded.Result.Errors, loaded.Result.Warnings)
	}

	// Overwrite=false should skip existing files without failing.
	optsNoOverwrite := opts
	optsNoOverwrite.Overwrite = false
	report2 := &ImportReport{}
	if err := WriteImportedRoutes(report2, defaults, scenarios, optsNoOverwrite); err != nil {
		t.Fatalf("WriteImportedRoutes overwrite=false failed: %v", err)
	}
	if len(report2.Skipped) != 2 {
		t.Fatalf("expected 2 skipped files, got %+v", report2.Skipped)
	}
}

func TestImportOpenAPI31CyclicRefAndNullableTypeArray(t *testing.T) {
	_, defaults, _, err := ImportOpenAPI(context.Background(), []byte(sampleOpenAPI31JSON), ImportOptions{ValidateMode: "strict"})
	if err != nil {
		t.Fatalf("ImportOpenAPI 3.1 failed: %v", err)
	}
	if len(defaults) != 2 {
		t.Fatalf("expected 2 routes, got %d", len(defaults))
	}
	var postRoute = defaults[1]
	if postRoute.Match.Method != "POST" {
		postRoute = defaults[0]
	}
	if postRoute.Request == nil {
		t.Fatalf("expected RequestSpec on POST /nodes/:id")
	}
	labelRule, ok := postRoute.Request.Body["label"]
	if !ok || labelRule.Type != "string" || !labelRule.Nullable {
		t.Fatalf("expected OpenAPI 3.1 nullable string for label, got %+v", labelRule)
	}
}

func TestExtractRedocSpec_AllModes(t *testing.T) {
	ctx := context.Background()

	// 1. __redoc_state embedded
	htmlState := `<html><script>const __redoc_state = {"spec":{"data":` + sampleOpenAPI31JSON + `}};</script></html>`
	spec1, err := ExtractRedocSpec(ctx, []byte(htmlState), "")
	if err != nil {
		t.Fatalf("ExtractRedocSpec __redoc_state failed: %v", err)
	}
	if _, routes, _, err := ImportOpenAPI(ctx, spec1, ImportOptions{}); err != nil || len(routes) != 2 {
		t.Fatalf("ImportOpenAPI from __redoc_state failed: err=%v routes=%d", err, len(routes))
	}

	// 2. Redoc.init(object)
	htmlInit := `<html><script>Redoc.init(` + sampleOpenAPI31JSON + `, {}, document.getElementById('redoc'));</script></html>`
	spec2, err := ExtractRedocSpec(ctx, []byte(htmlInit), "")
	if err != nil {
		t.Fatalf("ExtractRedocSpec Redoc.init failed: %v", err)
	}
	if _, routes, _, err := ImportOpenAPI(ctx, spec2, ImportOptions{}); err != nil || len(routes) != 2 {
		t.Fatalf("ImportOpenAPI from Redoc.init failed: err=%v routes=%d", err, len(routes))
	}

	// 3. <redoc spec-url="relative.yaml">
	tmpDir := t.TempDir()
	specPath := filepath.Join(tmpDir, "api.yaml")
	htmlPath := filepath.Join(tmpDir, "docs.html")
	if err := os.WriteFile(specPath, []byte(sampleOpenAPI30YAML), 0o644); err != nil {
		t.Fatal(err)
	}
	htmlSpecURL := `<html><body><redoc spec-url="api.yaml"></redoc></body></html>`
	spec3, err := ExtractRedocSpec(ctx, []byte(htmlSpecURL), htmlPath)
	if err != nil {
		t.Fatalf("ExtractRedocSpec spec-url failed: %v", err)
	}
	if _, routes, _, err := ImportOpenAPI(ctx, spec3, ImportOptions{}); err != nil || len(routes) != 1 {
		t.Fatalf("ImportOpenAPI from spec-url failed: err=%v routes=%d", err, len(routes))
	}

	// 4. <redoc spec-url="data:application/json;base64,...">
	b64 := base64.StdEncoding.EncodeToString([]byte(sampleOpenAPI31JSON))
	htmlDataURI := `<html><redoc spec-url="data:application/json;base64,` + b64 + `"></redoc></html>`
	spec4, err := ExtractRedocSpec(ctx, []byte(htmlDataURI), "")
	if err != nil {
		t.Fatalf("ExtractRedocSpec data URI failed: %v", err)
	}
	if _, routes, _, err := ImportOpenAPI(ctx, spec4, ImportOptions{}); err != nil || len(routes) != 2 {
		t.Fatalf("ImportOpenAPI from data URI failed: err=%v routes=%d", err, len(routes))
	}
}
