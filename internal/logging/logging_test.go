package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/lramosduarte/mockway/internal/domain"
)

func TestLogTrafficJSONWithTraceAndRedaction(t *testing.T) {
	var buf bytes.Buffer
	cfg := domain.DefaultConfig().Logging
	cfg.Format = "json"
	cfg.IncludeBodies = true

	lg := New(cfg, true, &buf)
	lg.LogTraffic(context.Background(), &domain.TrafficEvent{
		ID:        "evt_1",
		RequestID: "req_1",
		TraceID:   "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanID:    "00f067aa0ba902b7",
		Mode:      "mock",
		Layer:     "default",
		RouteID:   "payments-create",
		Request: domain.HTTPMessage{
			Method: "POST",
			Path:   "/v1/payments",
			Headers: map[string]string{
				"authorization": "Bearer top-secret",
				"x-tenant":      "store-a",
			},
			Body: `{"amount":100}`,
		},
		Response: domain.HTTPMessage{
			Status: 202,
			Body:   `{"ok":true}`,
		},
	})

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("expected valid JSON log line: %v\nraw: %s", err, buf.String())
	}
	if entry["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || entry["span_id"] != "00f067aa0ba902b7" {
		t.Fatalf("missing OTEL ids in log: %+v", entry)
	}
	hdrs, _ := entry["req_headers"].(map[string]any)
	if hdrs["authorization"] != "[REDACTED]" {
		t.Fatalf("expected authorization to be redacted, got %v", hdrs["authorization"])
	}
	if hdrs["x-tenant"] != "store-a" {
		t.Fatalf("expected x-tenant preserved, got %v", hdrs["x-tenant"])
	}
}
