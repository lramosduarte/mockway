package telemetry

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
)

func TestW3CTracePropagationWithoutCollector(t *testing.T) {
	ctx := context.Background()
	prov, err := Init(ctx, domain.DefaultConfig().Telemetry)
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = prov.Shutdown(ctx) }()

	inHeaders := http.Header{}
	inHeaders.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	inHeaders.Set("tracestate", "vendor=value")
	inHeaders.Set("baggage", "env=qa")

	reqCtx := prov.Extract(ctx, inHeaders)
	serverCtx, serverSpan := prov.Tracer().Start(reqCtx, "mockway.http", trace.WithSpanKind(trace.SpanKindServer))
	defer serverSpan.End()

	tid, sid := TraceIDs(serverCtx)
	if tid != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace_id = %q, want incoming trace_id", tid)
	}
	if sid == "" || sid == "00f067aa0ba902b7" {
		t.Fatalf("expected new child span_id, got %q", sid)
	}

	// Detach for async chain and inject into outgoing webhook headers
	asyncCtx := DetachWithTrace(context.Background(), serverCtx)
	chainCtx, chainSpan := prov.Tracer().Start(asyncCtx, "mockway.chain.step", trace.WithSpanKind(trace.SpanKindClient))
	defer chainSpan.End()

	outHeaders := http.Header{}
	prov.Inject(chainCtx, outHeaders)

	tp := outHeaders.Get("Traceparent")
	if !strings.HasPrefix(tp, "00-4bf92f3577b34da6a3ce929d0e0e4736-") {
		t.Fatalf("expected propagated traceparent preserving trace_id, got %q", tp)
	}
	if outHeaders.Get("Tracestate") != "vendor=value" {
		t.Fatalf("expected propagated tracestate, got %q", outHeaders.Get("Tracestate"))
	}
	if !strings.Contains(outHeaders.Get("Baggage"), "env=qa") {
		t.Fatalf("expected propagated baggage, got %q", outHeaders.Get("Baggage"))
	}
}
