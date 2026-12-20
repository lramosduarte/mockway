package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/telemetry"
)

// Logger wraps slog.Logger with OTEL trace/span correlation and header redaction.
type Logger struct {
	base          *slog.Logger
	includeBodies bool
	redactEnabled bool
	redactSet     map[string]bool
}

// New creates a configured Logger writing to out (defaults to os.Stdout).
func New(cfg domain.LoggingConfig, redactEnabled bool, out io.Writer) *Logger {
	if out == nil {
		out = os.Stdout
	}
	level := parseLevel(cfg.Level)
	opts := &slog.HandlerOptions{Level: level}

	var handler slog.Handler
	if strings.EqualFold(cfg.Format, "json") {
		handler = slog.NewJSONHandler(out, opts)
	} else {
		handler = slog.NewTextHandler(out, opts)
	}

	redactSet := make(map[string]bool, len(cfg.RedactHeaders))
	for _, h := range cfg.RedactHeaders {
		redactSet[strings.ToLower(strings.TrimSpace(h))] = true
	}

	return &Logger{
		base:          slog.New(handler),
		includeBodies: cfg.IncludeBodies,
		redactEnabled: redactEnabled,
		redactSet:     redactSet,
	}
}

// Slog returns the underlying slog.Logger.
func (l *Logger) Slog() *slog.Logger {
	if l == nil || l.base == nil {
		return slog.Default()
	}
	return l.base
}

// WithContext returns a slog.Logger enriched with OTEL trace_id and span_id.
func (l *Logger) WithContext(ctx context.Context) *slog.Logger {
	s := l.Slog()
	tid, sid := telemetry.TraceIDs(ctx)
	var attrs []any
	if tid != "" {
		attrs = append(attrs, "trace_id", tid)
	}
	if sid != "" {
		attrs = append(attrs, "span_id", sid)
	}
	if len(attrs) == 0 {
		return s
	}
	return s.With(attrs...)
}

// RedactHeaders returns a copy of headers with sensitive values masked when enabled.
func (l *Logger) RedactHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if l != nil && l.redactEnabled && l.redactSet[strings.ToLower(k)] {
			out[k] = "[REDACTED]"
		} else {
			out[k] = v
		}
	}
	return out
}

// LogTraffic emits a structured traffic log line for a Data Plane request.
func (l *Logger) LogTraffic(ctx context.Context, ev *domain.TrafficEvent) {
	if l == nil || ev == nil {
		return
	}
	attrs := []any{
		"component", "traffic",
		"event_id", ev.ID,
		"request_id", ev.RequestID,
		"trace_id", ev.TraceID,
		"span_id", ev.SpanID,
		"method", ev.Request.Method,
		"path", ev.Request.Path,
		"status", ev.Response.Status,
		"latency_ms", ev.LatencyMs,
		"mode", ev.Mode,
		"layer", ev.Layer,
		"route_id", ev.RouteID,
		"remote_addr", ev.Request.RemoteAddr,
		"bytes_in", ev.Request.BodyBytes,
		"bytes_out", ev.Response.BodyBytes,
	}
	if ev.ParentSpanID != "" {
		attrs = append(attrs, "parent_span_id", ev.ParentSpanID)
	}
	if ev.Request.Query != "" {
		attrs = append(attrs, "query", ev.Request.Query)
	}
	if ev.Scenario != "" {
		attrs = append(attrs, "scenario", ev.Scenario)
	}
	if ev.UpstreamURL != "" {
		attrs = append(attrs, "upstream_url", ev.UpstreamURL)
	}
	if ev.ChainRunID != "" {
		attrs = append(attrs, "chain_run_id", ev.ChainRunID)
	}
	if ev.Validation != nil {
		attrs = append(attrs,
			"validation_mode", ev.Validation.Mode,
			"validation_valid", ev.Validation.Valid,
			"validation_errors", len(ev.Validation.Violations),
		)
	}
	if l.includeBodies {
		attrs = append(attrs,
			"req_headers", l.RedactHeaders(ev.Request.Headers),
			"req_body", ev.Request.Body,
			"res_body", ev.Response.Body,
		)
	}
	if ev.Error != "" {
		attrs = append(attrs, "error", ev.Error)
		l.Slog().ErrorContext(ctx, "http request", attrs...)
		return
	}
	if ev.Validation != nil && !ev.Validation.Valid {
		l.Slog().WarnContext(ctx, "http request", attrs...)
		return
	}
	l.Slog().InfoContext(ctx, "http request", attrs...)
}

// LogChainStep emits a structured log line for a Chain step transition or attempt.
func (l *Logger) LogChainStep(ctx context.Context, run *domain.ChainRun, step *domain.StepRun, parentSpanID string) {
	if l == nil || run == nil || step == nil {
		return
	}
	attrs := []any{
		"component", "chain",
		"trace_id", run.TraceID,
		"span_id", step.SpanID,
		"parent_span_id", parentSpanID,
		"chain_run_id", run.ID,
		"event_id", run.EventID,
		"route_id", run.RouteID,
		"step_index", step.Index,
		"step_id", step.ID,
		"step_status", step.Status,
		"attempt", step.Attempts,
		"delay_ms", step.DelayMs,
		"latency_ms", step.LatencyMs,
	}
	if step.Request != nil {
		attrs = append(attrs, "method", step.Request.Method, "url", step.Request.URL)
	}
	if step.Response != nil {
		attrs = append(attrs, "http_status", step.Response.Status)
	}
	if step.Error != "" {
		attrs = append(attrs, "error", step.Error)
		l.Slog().WarnContext(ctx, "chain step", attrs...)
		return
	}
	l.Slog().InfoContext(ctx, "chain step", attrs...)
}

// LogAudit emits a structured audit log line for control-plane mutations.
func (l *Logger) LogAudit(ctx context.Context, ev *domain.AuditEvent) {
	if l == nil || ev == nil {
		return
	}
	attrs := []any{
		"component", "audit",
		"audit_id", ev.ID,
		"trace_id", ev.TraceID,
		"span_id", ev.SpanID,
		"action", ev.Action,
		"target_id", ev.TargetID,
		"actor", ev.Actor,
		"summary", ev.Summary,
	}
	l.Slog().InfoContext(ctx, "admin audit", attrs...)
}

func parseLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
