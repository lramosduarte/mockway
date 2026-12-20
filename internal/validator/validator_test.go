package validator

import (
	"testing"

	"github.com/lramosduarte/mockway/internal/domain"
)

func f64p(v float64) *float64 { return &v }
func intp(v int) *int         { return &v }

func TestValidateRequest_ModesAndNil(t *testing.T) {
	if got := ValidateRequest(nil, nil, nil, nil); got != nil {
		t.Fatalf("expected nil result for nil spec, got %+v", got)
	}
	off := &domain.RequestSpec{
		Validate: "off",
		Body:     map[string]domain.FieldRule{"amount": {Type: "integer", Required: true}},
	}
	if got := ValidateRequest(off, nil, nil, nil); got != nil {
		t.Fatalf("expected nil result for validate=off, got %+v", got)
	}

	// Default validate mode when omitted is "warn"
	def := &domain.RequestSpec{
		Body: map[string]domain.FieldRule{"amount": {Type: "integer", Required: true}},
	}
	got := ValidateRequest(def, nil, nil, []byte(`{}`))
	if got == nil || got.Mode != "warn" || got.Valid || len(got.Violations) != 1 {
		t.Fatalf("expected default warn violation, got %+v", got)
	}
}

func TestValidateRequest_FullContract(t *testing.T) {
	spec := &domain.RequestSpec{
		Validate:    "strict",
		ErrorStatus: 422,
		Headers: map[string]domain.FieldRule{
			"X-Api-Key": {Type: "string", Required: true, MinLength: intp(8)},
			"X-Retry":   {Type: "integer", Min: f64p(0), Max: f64p(5)},
		},
		Query: map[string]domain.FieldRule{
			"currency": {Type: "string", Enum: []any{"USD", "BRL", "EUR"}},
			"dry_run":  {Type: "boolean"},
		},
		Body: map[string]domain.FieldRule{
			"amount":         {Type: "integer", Required: true, Min: f64p(1), Max: f64p(1000000)},
			"rate":           {Type: "number", Min: f64p(0.1)},
			"currency":       {Type: "string", Required: true, Enum: []any{"USD", "BRL", "EUR"}},
			"customer.email": {Type: "string", Required: true, Format: "email"},
			"customer.note":  {Type: "string", Nullable: true, MaxLength: intp(5)},
			"request_id":     {Type: "string", Format: "uuid"},
			"callback_url":   {Type: "string", Format: "uri"},
			"birth_date":     {Type: "string", Format: "date"},
			"created_at":     {Type: "string", Format: "date-time"},
			"code":           {Type: "string", Pattern: `^[A-Z]{3}-\d{2}$`},
			"items":          {Type: "array", MinItems: intp(1), MaxItems: intp(3)},
			"items.0.sku":    {Type: "string", Required: true},
			"meta":           {Type: "object"},
		},
	}

	validBody := []byte(`{
		"amount": 5000,
		"rate": 1.25,
		"currency": "BRL",
		"customer": {"email": "alice@example.com", "note": null},
		"request_id": "550e8400-e29b-41d4-a716-446655440000",
		"callback_url": "https://hooks.example.com/pay",
		"birth_date": "1995-05-20",
		"created_at": "2026-12-19T18:30:00Z",
		"code": "ABC-12",
		"items": [{"sku": "SKU-1"}],
		"meta": {"source": "web"}
	}`)

	res := ValidateRequest(
		spec,
		map[string]string{"x-api-key": "secret-key-123", "x-retry": "2"},
		map[string]string{"currency": "USD", "dry_run": "true"},
		validBody,
	)
	if res == nil || !res.Valid || len(res.Violations) != 0 {
		t.Fatalf("expected valid request, got %+v", res)
	}

	// UTF-8 rune length check (5 runes: "áéíóú" -> valid for max_length=5, even though 10 bytes)
	utf8Body := []byte(`{
		"amount": 100,
		"currency": "USD",
		"customer": {"email": "bob@example.com", "note": "áéíóú"},
		"items": [{"sku": "S1"}]
	}`)
	resUTF8 := ValidateRequest(spec, map[string]string{"x-api-key": "12345678"}, nil, utf8Body)
	if resUTF8 == nil || !resUTF8.Valid {
		t.Fatalf("expected valid UTF-8 rune length, got %+v", resUTF8)
	}
}

func TestValidateRequest_ViolationsAndIntegerStrictness(t *testing.T) {
	spec := &domain.RequestSpec{
		Validate: "strict",
		Headers: map[string]domain.FieldRule{
			"x-api-key": {Type: "string", Required: true, MinLength: intp(4)},
		},
		Query: map[string]domain.FieldRule{
			"limit": {Type: "integer", Min: f64p(1)},
		},
		Body: map[string]domain.FieldRule{
			"count":    {Type: "integer", Required: true},
			"name":     {Type: "string", Nullable: false},
			"email":    {Type: "string", Format: "email"},
			"callback": {Type: "string", Format: "uri"},
			"id":       {Type: "string", Format: "uuid"},
			"day":      {Type: "string", Format: "date"},
			"ts":       {Type: "string", Format: "date-time"},
			"tags":     {Type: "array", MinItems: intp(2)},
		},
	}

	// 1.0 must fail integer check (UseNumber strictness)
	body := []byte(`{
		"count": 1.0,
		"name": null,
		"email": "not-an-email",
		"callback": "not-a-uri",
		"id": "not-a-uuid",
		"day": "2026-99-99",
		"ts": "yesterday",
		"tags": ["only-one"]
	}`)

	res := ValidateRequest(
		spec,
		map[string]string{"x-api-key": "ab"},
		map[string]string{"limit": "1.5"},
		body,
	)
	if res == nil || res.Valid {
		t.Fatalf("expected violations, got %+v", res)
	}

	rulesByField := map[string]string{}
	for _, v := range res.Violations {
		rulesByField[v.In+"."+v.Field] = v.Rule
	}

	expected := map[string]string{
		"headers.x-api-key": "min_length",
		"query.limit":       "type",
		"body.count":        "type",
		"body.name":         "nullable",
		"body.email":        "format",
		"body.callback":     "format",
		"body.id":           "format",
		"body.day":          "format",
		"body.ts":           "format",
		"body.tags":         "min_items",
	}
	for k, wantRule := range expected {
		if gotRule := rulesByField[k]; gotRule != wantRule {
			t.Errorf("field %s: want rule %q, got %q (all: %+v)", k, wantRule, gotRule, res.Violations)
		}
	}
}

func TestValidateRequest_InvalidJSONAndEmptyBody(t *testing.T) {
	spec := &domain.RequestSpec{
		Validate: "strict",
		Body: map[string]domain.FieldRule{
			"amount": {Type: "integer", Required: true},
		},
	}

	emptyRes := ValidateRequest(spec, nil, nil, nil)
	if emptyRes == nil || emptyRes.Valid || len(emptyRes.Violations) != 1 || emptyRes.Violations[0].Rule != "required" {
		t.Fatalf("expected required violation on empty body, got %+v", emptyRes)
	}

	badJSON := ValidateRequest(spec, nil, nil, []byte(`{invalid`))
	if badJSON == nil || badJSON.Valid || len(badJSON.Violations) != 1 || badJSON.Violations[0].Rule != "json" {
		t.Fatalf("expected json violation on invalid JSON, got %+v", badJSON)
	}
}
