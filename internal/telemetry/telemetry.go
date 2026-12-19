package telemetry

import (
	"context"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
)

const InstrumentationName = "github.com/lramosduarte/mockway"

// Provider wraps an OpenTelemetry TracerProvider and W3C propagator.
type Provider struct {
	tp         *sdktrace.TracerProvider
	propagator propagation.TextMapPropagator
	tracer     trace.Tracer
	enabled    bool
}

// Init configures OpenTelemetry with W3C TraceContext + Baggage propagation.
// Even when OTLPEndpoint is empty, a local TracerProvider is created so valid
// trace_id/span_id generation and W3C header propagation always work.
func Init(ctx context.Context, cfg domain.TelemetryConfig) (*Provider, error) {
	serviceName := cfg.ServiceName
	if serviceName == "" {
		serviceName = "mockway"
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(semconv.ServiceName(serviceName)),
		resource.WithFromEnv(),
		resource.WithProcessRuntimeDescription(),
	)
	if err != nil {
		res = resource.Default()
	}

	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	}

	exportEnabled := false
	endpoint := strings.TrimSpace(cfg.OTLPEndpoint)
	if endpoint != "" {
		var exp sdktrace.SpanExporter
		switch strings.ToLower(strings.TrimSpace(cfg.OTLPProtocol)) {
		case "grpc":
			exp, err = otlptracegrpc.New(ctx, otlptracegrpc.WithEndpoint(endpoint))
		default:
			if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
				exp, err = otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint))
			} else {
				exp, err = otlptracehttp.New(ctx, otlptracehttp.WithEndpoint(endpoint))
			}
		}
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdktrace.WithBatcher(exp))
		exportEnabled = true
	}

	tp := sdktrace.NewTracerProvider(opts...)
	prop := propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(prop)

	return &Provider{
		tp:         tp,
		propagator: prop,
		tracer:     tp.Tracer(InstrumentationName),
		enabled:    exportEnabled,
	}, nil
}

// Tracer returns the mockway OTEL tracer.
func (p *Provider) Tracer() trace.Tracer {
	if p == nil || p.tracer == nil {
		return otel.Tracer(InstrumentationName)
	}
	return p.tracer
}

// OTLPEnabled reports whether an external OTLP exporter is configured.
func (p *Provider) OTLPEnabled() bool {
	return p != nil && p.enabled
}

// Extract extracts W3C traceparent, tracestate, and baggage from incoming HTTP headers.
func (p *Provider) Extract(ctx context.Context, h http.Header) context.Context {
	prop := p.getPropagator()
	return prop.Extract(ctx, propagation.HeaderCarrier(h))
}

// Inject injects W3C traceparent, tracestate, and baggage into outgoing HTTP headers.
func (p *Provider) Inject(ctx context.Context, h http.Header) {
	prop := p.getPropagator()
	prop.Inject(ctx, propagation.HeaderCarrier(h))
}

// Shutdown flushes and shuts down the underlying TracerProvider.
func (p *Provider) Shutdown(ctx context.Context) error {
	if p == nil || p.tp == nil {
		return nil
	}
	return p.tp.Shutdown(ctx)
}

func (p *Provider) getPropagator() propagation.TextMapPropagator {
	if p != nil && p.propagator != nil {
		return p.propagator
	}
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}

// TraceIDs extracts trace_id and span_id hex strings from ctx (empty if invalid).
func TraceIDs(ctx context.Context) (traceID, spanID string) {
	sc := trace.SpanContextFromContext(ctx)
	if sc.HasTraceID() {
		traceID = sc.TraceID().String()
	}
	if sc.HasSpanID() {
		spanID = sc.SpanID().String()
	}
	return traceID, spanID
}

// DetachWithTrace creates a child context of baseCtx (e.g. server shutdown context)
// carrying the OTEL SpanContext and Baggage from reqCtx without inheriting reqCtx cancellation.
func DetachWithTrace(baseCtx, reqCtx context.Context) context.Context {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	out := trace.ContextWithSpanContext(baseCtx, trace.SpanContextFromContext(reqCtx))
	if bag := baggage.FromContext(reqCtx); bag.Len() > 0 {
		out = baggage.ContextWithBaggage(out, bag)
	}
	return out
}
