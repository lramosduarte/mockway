package proxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/template"
)

func TestForwardRewriteHeadersAndOTELPropagation(t *testing.T) {
	var gotPath, gotCustom, gotTraceparent, gotDropped string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotCustom = r.Header.Get("X-Forwarded-By")
		gotTraceparent = r.Header.Get("Traceparent")
		gotDropped = r.Header.Get("X-Secret-Drop")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"upstream":true}`))
	}))
	defer upstream.Close()

	prov, err := telemetry.Init(context.Background(), domain.DefaultConfig().Telemetry)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	defer func() { _ = prov.Shutdown(context.Background()) }()

	req := httptest.NewRequest(http.MethodPost, "/legacy/v1/orders", bytes.NewBufferString(`{"id":1}`))
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req.Header.Set("X-Secret-Drop", "remove-me")

	reqCtx := prov.Extract(req.Context(), req.Header)
	reqCtx, span := prov.Tracer().Start(reqCtx, "mockway.http", trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()
	req = req.WithContext(reqCtx)

	rw := httptest.NewRecorder()
	res := Forward(
		rw,
		req,
		[]byte(`{"id":1}`),
		domain.ProxyConfig{
			Target:      upstream.URL,
			StripPrefix: "/legacy",
			SetHeaders:  map[string]string{"X-Forwarded-By": "mockway"},
			DropHeaders: []string{"x-secret-drop"},
		},
		&template.Context{},
		prov,
		true,
		1024,
		map[string]string{"X-Mockway-Layer": "fallback_proxy"},
	)

	if res.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (err=%s)", res.Status, res.Error)
	}
	if gotPath != "/v1/orders" {
		t.Fatalf("upstream path = %q, want /v1/orders", gotPath)
	}
	if gotCustom != "mockway" {
		t.Fatalf("X-Forwarded-By = %q, want mockway", gotCustom)
	}
	if gotDropped != "" {
		t.Fatalf("expected X-Secret-Drop to be stripped, got %q", gotDropped)
	}
	if !strings.HasPrefix(gotTraceparent, "00-4bf92f3577b34da6a3ce929d0e0e4736-") {
		t.Fatalf("expected propagated W3C traceparent, got %q", gotTraceparent)
	}
	if rw.Body.String() != `{"upstream":true}` {
		t.Fatalf("unexpected body: %s", rw.Body.String())
	}
}

func TestForwardLoopProtection(t *testing.T) {
	prov, _ := telemetry.Init(context.Background(), domain.DefaultConfig().Telemetry)
	defer func() { _ = prov.Shutdown(context.Background()) }()

	req := httptest.NewRequest(http.MethodGet, "/loop", nil)
	req.Header.Set(proxyHopHeader, "3")
	rw := httptest.NewRecorder()

	res := Forward(rw, req, nil, domain.ProxyConfig{Target: "http://127.0.0.1:9"}, &template.Context{}, prov, true, 1024, nil)
	if res.Status != http.StatusLoopDetected {
		t.Fatalf("expected 508 Loop Detected, got %d", res.Status)
	}
}
