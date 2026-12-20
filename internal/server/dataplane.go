package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/matcher"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/proxy"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/template"
	"github.com/lramosduarte/mockway/internal/validator"
)

// DataPlane handles incoming mocked and proxied HTTP traffic.
type DataPlane struct {
	store         *store.Store
	chain         *chain.Engine
	ins           *inspector.Inspector
	log           *logging.Logger
	tel           *telemetry.Provider
	shutdownMu    sync.RWMutex
	shutdownCtx   context.Context
	activeStreams sync.WaitGroup
}

// NewDataPlane creates a new DataPlane HTTP handler.
func NewDataPlane(st *store.Store, ch *chain.Engine, ins *inspector.Inspector, lg *logging.Logger, tel *telemetry.Provider) *DataPlane {
	return &DataPlane{
		store:       st,
		chain:       ch,
		ins:         ins,
		log:         lg,
		tel:         tel,
		shutdownCtx: context.Background(),
	}
}

// SetShutdownContext attaches a process-wide shutdown context observed by active SSE/WS streams.
func (dp *DataPlane) SetShutdownContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	dp.shutdownMu.Lock()
	dp.shutdownCtx = ctx
	dp.shutdownMu.Unlock()
}

func (dp *DataPlane) getShutdownContext() context.Context {
	dp.shutdownMu.RLock()
	ctx := dp.shutdownCtx
	dp.shutdownMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// WaitStreams waits up to timeout for all active SSE/WebSocket stream handlers to exit cleanly.
func (dp *DataPlane) WaitStreams(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		dp.activeStreams.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (dp *DataPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	cfg := dp.store.Config()

	// Extract OTEL W3C traceparent / tracestate / baggage
	inCtx := dp.tel.Extract(r.Context(), r.Header)
	parentSC := trace.SpanContextFromContext(inCtx)
	parentSpanID := ""
	if parentSC.HasSpanID() {
		parentSpanID = parentSC.SpanID().String()
	}

	ctx, span := dp.tel.Tracer().Start(inCtx, "mockway.http",
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String("http.request.method", r.Method),
			attribute.String("url.path", r.URL.Path),
		),
	)
	defer span.End()

	r = r.WithContext(ctx)
	traceID, spanID := telemetry.TraceIDs(ctx)

	eventID := domain.NewID("evt")
	requestID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
	if requestID == "" {
		requestID = domain.NewID("req")
	}

	// Read request body
	var bodyBytes []byte
	if r.Body != nil {
		bodyBytes, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}

	flatHeaders := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		flatHeaders[strings.ToLower(k)] = strings.Join(vals, ", ")
	}
	flatQuery := make(map[string]string, len(r.URL.Query()))
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			flatQuery[k] = vals[0]
		}
	}

	var decodedBody map[string]any
	if len(bodyBytes) > 0 {
		var tmp any
		if json.Unmarshal(bodyBytes, &tmp) == nil {
			if m, ok := tmp.(map[string]any); ok {
				decodedBody = m
			}
		}
	}

	reqData := &matcher.RequestData{
		Method:   r.Method,
		Path:     r.URL.Path,
		Query:    flatQuery,
		Headers:  flatHeaders,
		BodyJSON: decodedBody,
		BodyRaw:  string(bodyBytes),
		Env:      currentEnvMap(),
	}

	// Capture bounded request body for Inspector
	reqCapBody := string(bodyBytes)
	reqTruncated := false
	if maxCap := dp.ins.MaxBodyBytes(); maxCap > 0 && len(bodyBytes) > maxCap {
		reqCapBody = string(bodyBytes[:maxCap])
		reqTruncated = true
	}

	ev := &domain.TrafficEvent{
		ID:           eventID,
		Type:         "traffic",
		Timestamp:    start.UTC(),
		RequestID:    requestID,
		TraceID:      traceID,
		SpanID:       spanID,
		ParentSpanID: parentSpanID,
		Request: domain.HTTPMessage{
			Method:     r.Method,
			Path:       r.URL.Path,
			Query:      r.URL.RawQuery,
			RemoteAddr: r.RemoteAddr,
			Headers:    flatHeaders,
			Body:       reqCapBody,
			BodyBytes:  len(bodyBytes),
			Truncated:  reqTruncated,
		},
	}

	extraRespHeaders := map[string]string{
		"X-Mockway-Event-Id": eventID,
	}
	if cfg.Telemetry.ShouldIncludeResponseTraceHeader() && traceID != "" {
		extraRespHeaders["X-Trace-Id"] = traceID
	}

	// 1. Check per-request bypass header (X-Mock-Bypass: true)
	bypassHeader := strings.ToLower(strings.TrimSpace(cfg.Bypass.Header))
	if bypassHeader == "" {
		bypassHeader = "x-mock-bypass" // #nosec G101 -- HTTP header name, not a credential
	}
	if strings.EqualFold(strings.TrimSpace(flatHeaders[bypassHeader]), "true") {
		proxyCfg := cfg.FallbackProxy
		params := map[string]string{}
		if res, err := dp.store.ResolveWithCheck(reqData, strings.TrimSpace(r.Header.Get(cfg.ScenarioHeader)), func(*domain.Route) bool { return false }); err == nil && res.Matched {
			params = res.Params
			ev.RouteID = res.Route.ID
			ev.RouteName = res.Route.Name
			if res.Route.Proxy != nil && res.Route.Proxy.Target != "" {
				proxyCfg = *res.Route.Proxy
			}
		}
		ev.Mode = "bypass"
		ev.Layer = string(domain.LayerFallbackProxy)
		extraRespHeaders["X-Mockway-Layer"] = ev.Layer
		dp.handleProxy(w, r, bodyBytes, proxyCfg, reqData, params, traceID, spanID, cfg, extraRespHeaders, ev, start, span)
		return
	}

	// 2. Layered route resolution (strict contract validation runs before consuming `times`)
	scenarioHeaderName := cfg.ScenarioHeader
	if scenarioHeaderName == "" {
		scenarioHeaderName = "X-Mock-Scenario"
	}
	headerScenario := strings.TrimSpace(r.Header.Get(scenarioHeaderName))
	var preValidated *domain.RequestValidationResult
	var preValidatedRouteID string
	res, err := dp.store.ResolveWithCheck(reqData, headerScenario, func(rt *domain.Route) bool {
		if rt == nil || rt.Request == nil {
			return true
		}
		vr := validator.ValidateRequest(rt.Request, flatHeaders, flatQuery, bodyBytes)
		preValidated = vr
		preValidatedRouteID = rt.ID
		if vr != nil && !vr.Valid && vr.Mode == "strict" {
			return false
		}
		return true
	})
	if err != nil {
		if errors.Is(err, store.ErrScenarioNotFound) {
			ev.Mode = "unmatched"
			ev.Layer = string(domain.LayerNone)
			ev.Scenario = headerScenario
			ev.Error = err.Error()
			dp.writeJSON(ctx, w, http.StatusNotFound, map[string]any{
				"error":   "scenario_not_found",
				"message": err.Error(),
			}, extraRespHeaders, ev, start, span)
			return
		}
		ev.Mode = "unmatched"
		ev.Layer = string(domain.LayerNone)
		ev.Error = err.Error()
		dp.writeJSON(ctx, w, http.StatusInternalServerError, map[string]any{
			"error":   "resolution_error",
			"message": err.Error(),
		}, extraRespHeaders, ev, start, span)
		return
	}

	// 3. No route matched -> global fallback proxy or 404
	if !res.Matched {
		if cfg.FallbackProxy.Enabled {
			ev.Mode = "proxy"
			ev.Layer = string(domain.LayerFallbackProxy)
			extraRespHeaders["X-Mockway-Layer"] = ev.Layer
			dp.handleProxy(w, r, bodyBytes, cfg.FallbackProxy, reqData, nil, traceID, spanID, cfg, extraRespHeaders, ev, start, span)
			return
		}
		ev.Mode = "unmatched"
		ev.Layer = string(domain.LayerNone)
		extraRespHeaders["X-Mockway-Layer"] = ev.Layer
		dp.writeJSON(ctx, w, http.StatusNotFound, map[string]any{
			"error":   "route_not_matched",
			"message": "no mock route matched " + r.Method + " " + r.URL.Path,
		}, extraRespHeaders, ev, start, span)
		return
	}

	ev.RouteID = res.Route.ID
	ev.RouteName = res.Route.Name
	ev.Layer = string(res.Layer)
	ev.Scenario = res.Scenario
	extraRespHeaders["X-Mockway-Layer"] = ev.Layer

	// 3.5. Request contract validation (## Request)
	var vr *domain.RequestValidationResult
	if preValidatedRouteID == res.Route.ID && preValidated != nil {
		vr = preValidated
	} else if res.Route.Request != nil {
		vr = validator.ValidateRequest(res.Route.Request, flatHeaders, flatQuery, bodyBytes)
	}
	if vr != nil {
		ev.Validation = vr
		if vr.Valid {
			extraRespHeaders["X-Mockway-Validation"] = "passed"
		} else if vr.Mode == "strict" {
			extraRespHeaders["X-Mockway-Validation"] = "failed"
			ev.Mode = string(res.Route.Mode)
			errStatus := res.Route.Request.EffectiveErrorStatus()
			dp.writeJSON(ctx, w, errStatus, map[string]any{
				"error":      "request_validation_failed",
				"message":    "request violated ## Request contract",
				"violations": vr.Violations,
			}, extraRespHeaders, ev, start, span)
			return
		} else {
			extraRespHeaders["X-Mockway-Validation"] = "warn"
		}
	}

	// 4. Matched route in proxy mode
	if res.Route.Mode == domain.ModeProxy {
		ev.Mode = "proxy"
		proxyCfg := cfg.FallbackProxy
		if res.Route.Proxy != nil {
			proxyCfg = *res.Route.Proxy
			if proxyCfg.Target == "" {
				proxyCfg.Target = cfg.FallbackProxy.Target
			}
			if proxyCfg.Timeout == "" {
				proxyCfg.Timeout = cfg.FallbackProxy.Timeout
			}
		}
		dp.handleProxy(w, r, bodyBytes, proxyCfg, reqData, res.Params, traceID, spanID, cfg, extraRespHeaders, ev, start, span)
		return
	}

	// 4.5. Matched route in SSE or WebSocket streaming mode
	if res.Route.Mode == domain.ModeSSE {
		dp.handleSSE(w, r, res.Route, reqData, res.Params, traceID, spanID, extraRespHeaders, ev, start, span)
		return
	}
	if res.Route.Mode == domain.ModeWS {
		dp.handleWS(w, r, res.Route, reqData, res.Params, traceID, spanID, extraRespHeaders, ev, start, span)
		return
	}

	// 5. Matched route in mock mode
	ev.Mode = "mock"
	route := res.Route

	// Apply optional response delay (cancelable on client disconnect)
	if route.Response.Delay != "" {
		if d, err := domain.SampleDuration(route.Response.Delay); err == nil && d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				ev.Error = "client disconnected during delay"
				ev.LatencyMs = time.Since(start).Milliseconds()
				dp.finalize(ctx, ev, span)
				return
			}
		}
	}

	reqEnv := matcher.BuildExprEnv(reqData, res.Params)
	reqObj, _ := reqEnv["req"].(map[string]any)
	tplCtx := &template.Context{
		Req:   reqObj,
		Trace: map[string]any{"id": traceID, "span_id": spanID},
		Env:   reqData.Env,
	}

	// Render response body
	var renderedBody string
	if route.Response.Body != "" {
		switch strings.ToLower(route.Response.BodyType) {
		case "json":
			renderedBody = template.RenderJSON(route.Response.Body, tplCtx)
		case "raw":
			renderedBody = route.Response.Body
		default:
			renderedBody = template.Render(route.Response.Body, tplCtx)
		}
	}

	status := route.Response.Status
	if status == 0 {
		status = http.StatusOK
	}

	respHeaders := map[string]string{}
	hasContentType := false
	for k, v := range route.Response.Headers {
		rendered := template.Render(v, tplCtx)
		w.Header().Set(k, rendered)
		lk := strings.ToLower(k)
		respHeaders[lk] = rendered
		if lk == "content-type" {
			hasContentType = true
		}
	}
	if !hasContentType && renderedBody != "" {
		ct := parser.DefaultContentType(route.Response.BodyType)
		w.Header().Set("Content-Type", ct)
		respHeaders["content-type"] = ct
	}
	for k, v := range extraRespHeaders {
		w.Header().Set(k, v)
		respHeaders[strings.ToLower(k)] = v
	}

	w.WriteHeader(status)
	if renderedBody != "" {
		_, _ = w.Write([]byte(renderedBody))
	}

	// Cap captured response body for inspector
	capResBody := renderedBody
	resTruncated := false
	if maxCap := dp.ins.MaxBodyBytes(); maxCap > 0 && len(renderedBody) > maxCap {
		capResBody = renderedBody[:maxCap]
		resTruncated = true
	}

	ev.Response = domain.HTTPMessage{
		Status:    status,
		Headers:   respHeaders,
		Body:      capResBody,
		BodyBytes: len(renderedBody),
		Truncated: resTruncated,
	}
	ev.LatencyMs = time.Since(start).Milliseconds()

	// Dispatch async webhook chain AFTER flushing response
	if len(route.Chain) > 0 && dp.chain != nil {
		var decodedResBody any = map[string]any{}
		if strings.TrimSpace(renderedBody) != "" {
			var parsed any
			if json.Unmarshal([]byte(renderedBody), &parsed) == nil {
				decodedResBody = parsed
			}
		}
		resObj := map[string]any{
			"status":  status,
			"headers": respHeaders,
			"body":    decodedResBody,
		}
		run := dp.chain.Dispatch(ctx, eventID, route, reqObj, resObj, "")
		ev.ChainRunID = run.ID
	}

	dp.finalize(ctx, ev, span)
}

func (dp *DataPlane) handleProxy(
	w http.ResponseWriter,
	r *http.Request,
	bodyBytes []byte,
	proxyCfg domain.ProxyConfig,
	reqData *matcher.RequestData,
	params map[string]string,
	traceID, spanID string,
	cfg domain.Config,
	extraRespHeaders map[string]string,
	ev *domain.TrafficEvent,
	start time.Time,
	span trace.Span,
) {
	reqEnv := matcher.BuildExprEnv(reqData, params)
	reqObj, _ := reqEnv["req"].(map[string]any)
	tplCtx := &template.Context{
		Req:   reqObj,
		Trace: map[string]any{"id": traceID, "span_id": spanID},
		Env:   reqData.Env,
	}

	pRes := proxy.Forward(
		w,
		r,
		bodyBytes,
		proxyCfg,
		tplCtx,
		dp.tel,
		cfg.Telemetry.ShouldPropagateTrace(),
		dp.ins.MaxBodyBytes(),
		extraRespHeaders,
	)

	ev.UpstreamURL = pRes.UpstreamURL
	ev.Response = domain.HTTPMessage{
		Status:    pRes.Status,
		Headers:   pRes.Headers,
		Body:      pRes.Body,
		BodyBytes: pRes.BodyBytes,
		Truncated: pRes.Truncated,
	}
	ev.Error = pRes.Error
	ev.LatencyMs = time.Since(start).Milliseconds()
	dp.finalize(r.Context(), ev, span)
}

func (dp *DataPlane) writeJSON(
	ctx context.Context,
	w http.ResponseWriter,
	status int,
	payload any,
	extraRespHeaders map[string]string,
	ev *domain.TrafficEvent,
	start time.Time,
	span trace.Span,
) {
	b, _ := json.Marshal(payload)
	respHeaders := map[string]string{"content-type": "application/json; charset=utf-8"}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	for k, v := range extraRespHeaders {
		w.Header().Set(k, v)
		respHeaders[strings.ToLower(k)] = v
	}
	w.WriteHeader(status)
	_, _ = w.Write(b)

	ev.Response = domain.HTTPMessage{
		Status:    status,
		Headers:   respHeaders,
		Body:      string(b),
		BodyBytes: len(b),
	}
	ev.LatencyMs = time.Since(start).Milliseconds()
	dp.finalize(ctx, ev, span)
}

func (dp *DataPlane) finalize(ctx context.Context, ev *domain.TrafficEvent, span trace.Span) {
	span.SetAttributes(
		attribute.Int("http.response.status_code", ev.Response.Status),
		attribute.String("mockway.mode", ev.Mode),
		attribute.String("mockway.layer", ev.Layer),
		attribute.String("mockway.route_id", ev.RouteID),
		attribute.String("mockway.scenario", ev.Scenario),
		attribute.String("mockway.event_id", ev.ID),
	)
	if ev.Validation != nil {
		span.SetAttributes(
			attribute.String("mockway.validation.mode", ev.Validation.Mode),
			attribute.Bool("mockway.validation.valid", ev.Validation.Valid),
			attribute.Int("mockway.validation.violations_count", len(ev.Validation.Violations)),
		)
	}
	if ev.Error != "" || ev.Response.Status >= 500 {
		span.SetStatus(codes.Error, ev.Error)
	}
	if dp.ins != nil {
		dp.ins.RecordTraffic(ev)
	}
	if dp.log != nil {
		dp.log.LogTraffic(ctx, ev)
	}
}

func currentEnvMap() map[string]string {
	entries := os.Environ()
	out := make(map[string]string, len(entries))
	for _, kv := range entries {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			out[kv[:idx]] = kv[idx+1:]
		}
	}
	return out
}
