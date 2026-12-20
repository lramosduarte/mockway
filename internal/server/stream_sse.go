package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/expr"
	"github.com/lramosduarte/mockway/internal/matcher"
	"github.com/lramosduarte/mockway/internal/template"
)

type boundedTranscript struct {
	maxBytes   int
	buf        strings.Builder
	totalBytes int
	truncated  bool
}

func (b *boundedTranscript) WriteString(s string) {
	b.totalBytes += len(s)
	if b.maxBytes <= 0 {
		b.buf.WriteString(s)
		return
	}
	rem := b.maxBytes - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return
	}
	if len(s) > rem {
		b.buf.WriteString(s[:rem])
		b.truncated = true
		return
	}
	b.buf.WriteString(s)
}

func (b *boundedTranscript) String() string { return b.buf.String() }

func (dp *DataPlane) handleSSE(
	w http.ResponseWriter,
	r *http.Request,
	route *domain.Route,
	reqData *matcher.RequestData,
	params map[string]string,
	traceID, spanID string,
	extraRespHeaders map[string]string,
	ev *domain.TrafficEvent,
	start time.Time,
	span trace.Span,
) {
	dp.activeStreams.Add(1)
	defer dp.activeStreams.Done()

	ctx := r.Context()
	ev.Mode = "sse"

	flusher, ok := w.(http.Flusher)
	if !ok {
		ev.Error = "streaming unsupported by response writer"
		dp.writeJSON(ctx, w, http.StatusInternalServerError, map[string]any{
			"error":   "sse_unsupported",
			"message": "response writer does not support flushing",
		}, extraRespHeaders, ev, start, span)
		return
	}

	// Optional initial delay before opening the SSE stream.
	if route.Response.Delay != "" {
		if d, err := domain.SampleDuration(route.Response.Delay); err == nil && d > 0 {
			timer := time.NewTimer(d)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				ev.Error = "client disconnected during delay"
				ev.LatencyMs = time.Since(start).Milliseconds()
				dp.finalize(ctx, ev, span)
				return
			case <-dp.getShutdownContext().Done():
				timer.Stop()
				ev.Error = "server shutting down during delay"
				ev.LatencyMs = time.Since(start).Milliseconds()
				dp.finalize(ctx, ev, span)
				return
			}
		}
	}

	reqEnv := matcher.BuildExprEnv(reqData, params)
	reqObj, _ := reqEnv["req"].(map[string]any)
	tplCtx := &template.Context{
		Req:   reqObj,
		Trace: map[string]any{"id": traceID, "span_id": spanID},
		Env:   reqData.Env,
	}

	respHeaders := map[string]string{}
	for k, v := range route.Response.Headers {
		rendered := template.Render(v, tplCtx)
		w.Header().Set(k, rendered)
		respHeaders[strings.ToLower(k)] = rendered
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	respHeaders["content-type"] = "text/event-stream"
	respHeaders["cache-control"] = "no-cache"
	respHeaders["connection"] = "keep-alive"
	respHeaders["x-accel-buffering"] = "no"

	for k, v := range extraRespHeaders {
		w.Header().Set(k, v)
		respHeaders[strings.ToLower(k)] = v
	}

	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	if dp.log != nil {
		dp.log.Slog().InfoContext(ctx, "stream open",
			"component", "traffic",
			"event_id", ev.ID,
			"trace_id", traceID,
			"span_id", spanID,
			"mode", "sse",
			"route_id", route.ID,
			"path", r.URL.Path,
		)
	}

	spec := route.Stream
	if spec == nil {
		spec = &domain.StreamSpec{}
	}

	// Derive stream context tied to request, shutdownCtx, and optional close_after.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	var closeAfterTimer *time.Timer
	var closeAfterCh <-chan time.Time
	if spec.CloseAfter != "" {
		if d, err := domain.SampleDuration(spec.CloseAfter); err == nil && d > 0 {
			closeAfterTimer = time.NewTimer(d)
			defer closeAfterTimer.Stop()
			closeAfterCh = closeAfterTimer.C
		}
	}

	shutdownCh := dp.getShutdownContext().Done()
	rc := http.NewResponseController(w)
	writeChunk := func(chunk string) error {
		if err := rc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			// Ignore unsupported deadline errors (e.g. httptest.ResponseRecorder).
		}
		if _, err := w.Write([]byte(chunk)); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	var hbTicker *time.Ticker
	var hbCh <-chan time.Time
	if spec.Heartbeat != "" {
		if d, err := domain.SampleDuration(spec.Heartbeat); err == nil && d > 0 {
			hbTicker = time.NewTicker(d)
			defer hbTicker.Stop()
			hbCh = hbTicker.C
		}
	}

	maxCap := 0
	if dp.ins != nil {
		maxCap = dp.ins.MaxBodyBytes()
	}
	transcript := &boundedTranscript{maxBytes: maxCap}
	eventsSent := 0
	disconnectReason := "completed"

	// waitDelay sleeps for d while still servicing heartbeats, client disconnect, close_after, and shutdown.
	waitDelay := func(d time.Duration) bool {
		if d <= 0 {
			select {
			case <-streamCtx.Done():
				disconnectReason = "client_disconnect"
				return false
			case <-shutdownCh:
				disconnectReason = "server_shutdown"
				return false
			case <-closeAfterCh:
				disconnectReason = "close_after"
				return false
			default:
				return true
			}
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				return true
			case <-hbCh:
				hb := ": keep-alive\n\n"
				if err := writeChunk(hb); err != nil {
					disconnectReason = "write_error"
					return false
				}
				transcript.WriteString(hb)
			case <-closeAfterCh:
				disconnectReason = "close_after"
				return false
			case <-shutdownCh:
				disconnectReason = "server_shutdown"
				return false
			case <-streamCtx.Done():
				disconnectReason = "client_disconnect"
				return false
			}
		}
	}

	exprEnv := map[string]any{
		"req":   reqObj,
		"trace": map[string]any{"id": traceID, "span_id": spanID},
		"env":   reqData.Env,
	}

	if len(spec.Events) == 0 {
		// Keep stream open (with optional heartbeat) until close_after, disconnect, or shutdown.
		for {
			select {
			case <-hbCh:
				hb := ": keep-alive\n\n"
				if err := writeChunk(hb); err != nil {
					disconnectReason = "write_error"
					goto done
				}
				transcript.WriteString(hb)
			case <-closeAfterCh:
				disconnectReason = "close_after"
				goto done
			case <-shutdownCh:
				disconnectReason = "server_shutdown"
				goto done
			case <-streamCtx.Done():
				disconnectReason = "client_disconnect"
				goto done
			}
		}
	}

	for {
		for _, item := range spec.Events {
			if strings.TrimSpace(item.When) != "" {
				matched, err := expr.EvalString(item.When, exprEnv)
				if err != nil || !matched {
					continue
				}
			}
			var delay time.Duration
			if item.Delay != "" {
				delay, _ = domain.SampleDuration(item.Delay)
			}
			if !waitDelay(delay) {
				goto done
			}

			frame := formatSSEFrame(item, tplCtx)
			if err := writeChunk(frame); err != nil {
				disconnectReason = "write_error"
				goto done
			}
			transcript.WriteString(frame)
			eventsSent++
		}
		if !spec.Loop {
			break
		}
		// Prevent tight busy-loop if a looping stream has zero delays.
		if !waitDelay(time.Millisecond) {
			break
		}
	}

done:
	span.SetAttributes(
		attribute.Int("mockway.sse.events_sent", eventsSent),
		attribute.String("mockway.sse.disconnect_reason", disconnectReason),
	)
	ev.Response = domain.HTTPMessage{
		Status:    http.StatusOK,
		Headers:   respHeaders,
		Body:      transcript.String(),
		BodyBytes: transcript.totalBytes,
		Truncated: transcript.truncated,
	}
	ev.LatencyMs = time.Since(start).Milliseconds()
	dp.finalize(ctx, ev, span)
}

func formatSSEFrame(item domain.StreamEvent, tplCtx *template.Context) string {
	var b strings.Builder
	if item.ID != "" {
		b.WriteString("id: " + template.Render(item.ID, tplCtx) + "\n")
	}
	if item.Event != "" {
		b.WriteString("event: " + template.Render(item.Event, tplCtx) + "\n")
	}
	if item.Retry > 0 {
		b.WriteString(fmt.Sprintf("retry: %d\n", item.Retry))
	}
	renderedData := renderStreamPayload(item.Data, item.Type, tplCtx)
	for _, line := range strings.Split(renderedData, "\n") {
		b.WriteString("data: " + line + "\n")
	}
	b.WriteString("\n")
	return b.String()
}

func renderStreamPayload(data any, explicitType string, tplCtx *template.Context) string {
	if data == nil {
		return ""
	}
	typ := strings.ToLower(strings.TrimSpace(explicitType))
	if s, ok := data.(string); ok {
		if typ == "json" {
			return template.RenderJSON(s, tplCtx)
		}
		return template.Render(s, tplCtx)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return template.Render(fmt.Sprintf("%v", data), tplCtx)
	}
	return template.RenderJSON(string(raw), tplCtx)
}
