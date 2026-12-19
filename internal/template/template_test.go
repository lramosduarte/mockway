package template

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRenderJSONAware(t *testing.T) {
	fixedTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ctx := &Context{
		Req: map[string]any{
			"method": "POST",
			"path":   "/v1/payments/merchant-42",
			"params": map[string]string{"merchantId": "merchant-42"},
			"headers": map[string]string{
				"x-api-key": "dev-key",
			},
			"body": map[string]any{
				"amount": float64(19990),
				"note":   "line1\n\"quoted\"",
				"items":  []any{map[string]any{"sku": "SKU-1"}},
			},
		},
		Trace: map[string]any{
			"id":      "4bf92f3577b34da6a3ce929d0e0e4736",
			"span_id": "00f067aa0ba902b7",
		},
		Now: func() time.Time { return fixedTime },
	}

	raw := `{
  "merchant": "{{req.params.merchantId}}",
  "amount": {{req.body.amount}},
  "missing_num": {{req.body.unknown}},
  "missing_str": "{{req.body.unknown}}",
  "note": "{{req.body.note}}",
  "sku": "{{req.body.items.0.sku}}",
  "currency": "{{default req.body.currency \"USD\"}}",
  "trace_id": "{{trace.id}}",
  "now": "{{now}}",
  "later": "{{now_offset \"+5m\"}}",
  "literal": "\{{keep_me}}"
}`

	if err := Validate(raw); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}

	got := RenderJSON(raw, ctx)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("rendered output is not valid JSON: %v\noutput:\n%s", err, got)
	}

	if parsed["merchant"] != "merchant-42" {
		t.Fatalf("merchant = %v, want merchant-42", parsed["merchant"])
	}
	if parsed["amount"] != float64(19990) {
		t.Fatalf("amount = %v, want 19990", parsed["amount"])
	}
	if parsed["missing_num"] != nil {
		t.Fatalf("missing_num = %v, want nil", parsed["missing_num"])
	}
	if parsed["missing_str"] != "" {
		t.Fatalf("missing_str = %v, want empty string", parsed["missing_str"])
	}
	if parsed["note"] != "line1\n\"quoted\"" {
		t.Fatalf("note = %q, want escaped round-trip", parsed["note"])
	}
	if parsed["sku"] != "SKU-1" {
		t.Fatalf("sku = %v, want SKU-1", parsed["sku"])
	}
	if parsed["currency"] != "USD" {
		t.Fatalf("currency = %v, want USD", parsed["currency"])
	}
	if parsed["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace_id = %v", parsed["trace_id"])
	}
	if parsed["now"] != "2026-12-19T12:00:00Z" {
		t.Fatalf("now = %v", parsed["now"])
	}
	if parsed["later"] != "2026-12-19T12:05:00Z" {
		t.Fatalf("later = %v", parsed["later"])
	}
	if parsed["literal"] != "{{keep_me}}" {
		t.Fatalf("literal = %q, want {{keep_me}}", parsed["literal"])
	}
}

func TestValidateErrors(t *testing.T) {
	bad := []string{
		"{{unclosed",
		"{{}}",
		"{{unknown_helper foo}}",
		"{{random_int 1}}",
		`{{now_offset "not-a-duration"}}`,
	}
	for _, s := range bad {
		if err := Validate(s); err == nil {
			t.Errorf("expected Validate(%q) to fail", s)
		}
	}
}
