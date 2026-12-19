package chain

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/expr"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/template"
)

// Engine executes asynchronous webhook chains with bounded concurrency, delays, retries, auth, and OTEL spans.
type Engine struct {
	shutdownCtx context.Context
	wg          sync.WaitGroup
	sem         chan struct{}
	tel         *telemetry.Provider
	log         *logging.Logger
	ins         *inspector.Inspector
	getConfig   func() domain.Config
}

// New creates a Chain Engine tied to shutdownCtx for graceful draining.
func New(
	shutdownCtx context.Context,
	maxConcurrent int,
	tel *telemetry.Provider,
	log *logging.Logger,
	ins *inspector.Inspector,
	getConfig func() domain.Config,
) *Engine {
	if maxConcurrent <= 0 {
		maxConcurrent = 100
	}
	if shutdownCtx == nil {
		shutdownCtx = context.Background()
	}
	return &Engine{
		shutdownCtx: shutdownCtx,
		sem:         make(chan struct{}, maxConcurrent),
		tel:         tel,
		log:         log,
		ins:         ins,
		getConfig:   getConfig,
	}
}

// Dispatch starts an asynchronous ChainRun and returns its initial snapshot immediately.
func (e *Engine) Dispatch(
	reqCtx context.Context,
	eventID string,
	route *domain.Route,
	reqData map[string]any,
	resData map[string]any,
	replayedFrom string,
) *domain.ChainRun {
	detached := telemetry.DetachWithTrace(e.shutdownCtx, reqCtx)
	traceID, _ := telemetry.TraceIDs(detached)

	steps := make([]domain.StepRun, len(route.Chain))
	for i, st := range route.Chain {
		id := st.ID
		if id == "" {
			id = strconv.Itoa(i + 1)
		}
		name := st.Name
		if name == "" {
			name = id
		}
		steps[i] = domain.StepRun{
			Index:  i + 1,
			ID:     id,
			Name:   name,
			Status: "pending",
		}
	}

	run := &domain.ChainRun{
		ID:           domain.NewID("chn"),
		Type:         "chain.run",
		EventID:      eventID,
		TraceID:      traceID,
		RouteID:      route.ID,
		Status:       "running",
		StartedAt:    time.Now().UTC(),
		ReplayedFrom: replayedFrom,
		Steps:        steps,
		TriggerReq:   reqData,
		TriggerRes:   resData,
	}

	routeCopy := domain.CloneRoute(route)
	if e.ins != nil {
		e.ins.UpsertChainRun(run, "chain.step")
	}

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		select {
		case e.sem <- struct{}{}:
			defer func() { <-e.sem }()
		case <-detached.Done():
			now := time.Now().UTC()
			run.Status = "cancelled"
			run.FinishedAt = &now
			if e.ins != nil {
				e.ins.UpsertChainRun(run, "chain.run")
			}
			return
		}
		e.execute(detached, run, routeCopy)
	}()

	return run
}

// Wait blocks until all running chains complete or timeout expires.
func (e *Engine) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (e *Engine) execute(baseCtx context.Context, run *domain.ChainRun, route *domain.Route) {
	ctx, chainSpan := e.tel.Tracer().Start(baseCtx, "mockway.chain",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("mockway.chain_run_id", run.ID),
			attribute.String("mockway.route_id", route.ID),
			attribute.String("mockway.event_id", run.EventID),
		),
	)
	defer chainSpan.End()

	tid, chainSpanID := telemetry.TraceIDs(ctx)
	run.TraceID = tid
	run.SpanID = chainSpanID

	cfg := domain.DefaultConfig()
	if e.getConfig != nil {
		cfg = e.getConfig()
	}

	envMap := currentEnvMap()
	stepResults := map[string]any{}

	finalStatus := "succeeded"

	for i, step := range route.Chain {
		if ctx.Err() != nil {
			run.Steps[i].Status = "cancelled"
			finalStatus = "cancelled"
			break
		}

		stepID := run.Steps[i].ID
		indexKey := strconv.Itoa(i + 1)

		// 1. Evaluate `when` BEFORE delay
		if strings.TrimSpace(step.When) != "" {
			evalEnv := map[string]any{
				"req":   run.TriggerReq,
				"res":   run.TriggerRes,
				"steps": stepResults,
				"env":   envMap,
			}
			ok, err := expr.EvalString(step.When, evalEnv)
			if err != nil || !ok {
				run.Steps[i].Status = "skipped"
				if err != nil {
					run.Steps[i].Error = fmt.Sprintf("when eval error: %v", err)
				}
				skippedObj := map[string]any{
					"status":   0,
					"headers":  map[string]string{},
					"body":     map[string]any{},
					"body_raw": "",
					"error":    "",
					"skipped":  true,
				}
				stepResults[indexKey] = skippedObj
				stepResults[stepID] = skippedObj
				e.publishStep(ctx, run, &run.Steps[i], chainSpanID)
				continue
			}
		}

		// 2. Wait `delay`
		if step.Delay != "" {
			d, err := domain.SampleDuration(step.Delay)
			if err == nil && d > 0 {
				run.Steps[i].Status = "waiting_delay"
				run.Steps[i].DelayMs = d.Milliseconds()
				e.publishStep(ctx, run, &run.Steps[i], chainSpanID)

				timer := time.NewTimer(d)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					run.Steps[i].Status = "cancelled"
					finalStatus = "cancelled"
					e.publishStep(ctx, run, &run.Steps[i], chainSpanID)
					break
				}
				if finalStatus == "cancelled" {
					break
				}
			}
		}

		// 3. Open OTEL child span for this step
		stepCtx, stepSpan := e.tel.Tracer().Start(ctx, "mockway.chain.step",
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(
				attribute.Int("mockway.step.index", i+1),
				attribute.String("mockway.step.id", stepID),
				attribute.String("http.request.method", step.Method),
			),
		)
		stepTraceID, stepSpanID := telemetry.TraceIDs(stepCtx)
		run.Steps[i].SpanID = stepSpanID
		run.Steps[i].Status = "running"
		e.publishStep(stepCtx, run, &run.Steps[i], chainSpanID)

		tplCtx := &template.Context{
			Req:   run.TriggerReq,
			Res:   run.TriggerRes,
			Steps: stepResults,
			Trace: map[string]any{"id": stepTraceID, "span_id": stepSpanID},
			Env:   envMap,
		}

		targetURL := template.Render(step.URL, tplCtx)
		if len(step.Query) > 0 {
			if u, err := url.Parse(targetURL); err == nil {
				q := u.Query()
				for k, v := range step.Query {
					q.Set(k, template.Render(v, tplCtx))
				}
				u.RawQuery = q.Encode()
				targetURL = u.String()
			}
		}

		// Render body
		var bodyStr string
		if step.Body != "" {
			switch strings.ToLower(step.BodyType) {
			case "json":
				bodyStr = template.RenderJSON(step.Body, tplCtx)
			case "raw":
				bodyStr = step.Body
			default:
				bodyStr = template.Render(step.Body, tplCtx)
			}
		}
		bodyBytes := []byte(bodyStr)

		// Render headers
		reqHeaders := http.Header{}
		for k, v := range step.Headers {
			reqHeaders.Set(k, template.Render(v, tplCtx))
		}
		if len(bodyBytes) > 0 && reqHeaders.Get("Content-Type") == "" {
			reqHeaders.Set("Content-Type", parser.DefaultContentType(step.BodyType))
		}

		// Inject OTEL W3C trace headers if enabled (without overwriting explicit user headers)
		if step.ShouldPropagateTrace() && cfg.Telemetry.ShouldPropagateTrace() {
			injected := http.Header{}
			e.tel.Inject(stepCtx, injected)
			for k, vals := range injected {
				if reqHeaders.Get(k) == "" {
					for _, v := range vals {
						reqHeaders.Add(k, v)
					}
				}
			}
		}

		// Apply auth (HMAC computed over final rendered body bytes!)
		targetURL = applyAuth(step.Auth, cfg.AuthPresets, tplCtx, targetURL, reqHeaders, bodyBytes)

		stepSpan.SetAttributes(attribute.String("url.full", targetURL))

		// Execute HTTP with timeout and retries
		timeout := 10 * time.Second
		if step.Timeout != "" {
			if d, _, err := domain.ParseDurationRange(step.Timeout); err == nil && d > 0 {
				timeout = d
			}
		}
		backoff := 500 * time.Millisecond
		if step.RetryBackoff != "" {
			if d, _, err := domain.ParseDurationRange(step.RetryBackoff); err == nil && d >= 0 {
				backoff = d
			}
		}
		retryOn := step.RetryOn
		if len(retryOn) == 0 {
			retryOn = []string{"network", "5xx"}
		}

		client := &http.Client{Timeout: timeout}
		maxAttempts := 1 + step.Retries
		var respStatus int
		var respHeaders map[string]string
		var respBodyStr string
		var respBodyBytes int
		var respTruncated bool
		var stepErr string
		var totalLatency time.Duration

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			run.Steps[i].Attempts = attempt
			start := time.Now()
			httpReq, err := http.NewRequestWithContext(stepCtx, step.Method, targetURL, bytes.NewReader(bodyBytes))
			if err != nil {
				stepErr = err.Error()
				totalLatency = time.Since(start)
				break
			}
			httpReq.Header = reqHeaders.Clone()

			resp, err := client.Do(httpReq)
			totalLatency = time.Since(start)
			if err != nil {
				respStatus = 0
				stepErr = err.Error()
				if attempt < maxAttempts && shouldRetry(retryOn, 0, err) {
					if !sleepCtx(stepCtx, backoff) {
						stepErr = "cancelled"
						break
					}
					continue
				}
				break
			}

			respStatus = resp.StatusCode
			respHeaders = make(map[string]string, len(resp.Header))
			for k, vals := range resp.Header {
				respHeaders[strings.ToLower(k)] = strings.Join(vals, ", ")
			}
			rawResp, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				stepErr = readErr.Error()
			} else {
				stepErr = ""
				respBodyBytes = len(rawResp)
				maxCap := cfg.Inspector.MaxBodyBytes
				if maxCap <= 0 {
					maxCap = 262144
				}
				if len(rawResp) > maxCap {
					respBodyStr = string(rawResp[:maxCap])
					respTruncated = true
				} else {
					respBodyStr = string(rawResp)
				}
			}

			if attempt < maxAttempts && shouldRetry(retryOn, respStatus, readErr) {
				if !sleepCtx(stepCtx, backoff) {
					stepErr = "cancelled"
					break
				}
				continue
			}
			break
		}

		// Record captured request/response on StepRun
		flatReqHeaders := make(map[string]string, len(reqHeaders))
		for k, vals := range reqHeaders {
			flatReqHeaders[strings.ToLower(k)] = strings.Join(vals, ", ")
		}
		run.Steps[i].LatencyMs = totalLatency.Milliseconds()
		run.Steps[i].Request = &domain.HTTPMessage{
			Method:    step.Method,
			URL:       targetURL,
			Headers:   flatReqHeaders,
			Body:      bodyStr,
			BodyBytes: len(bodyBytes),
		}
		if respStatus > 0 {
			run.Steps[i].Response = &domain.HTTPMessage{
				Status:    respStatus,
				Headers:   respHeaders,
				Body:      respBodyStr,
				BodyBytes: respBodyBytes,
				Truncated: respTruncated,
			}
		}
		run.Steps[i].Error = stepErr

		succeeded := stepErr == "" && respStatus > 0 && respStatus < 400
		if stepCtx.Err() != nil && stepErr == "cancelled" {
			run.Steps[i].Status = "cancelled"
			finalStatus = "cancelled"
		} else if succeeded {
			run.Steps[i].Status = "succeeded"
		} else {
			run.Steps[i].Status = "failed"
		}

		stepSpan.SetAttributes(
			attribute.String("mockway.step.status", run.Steps[i].Status),
			attribute.Int("http.response.status_code", respStatus),
		)
		if !succeeded {
			stepSpan.SetStatus(codes.Error, stepErr)
		}
		stepSpan.End()

		// Expose step output to subsequent steps
		var decodedBody any = map[string]any{}
		if strings.TrimSpace(respBodyStr) != "" {
			var parsed any
			if json.Unmarshal([]byte(respBodyStr), &parsed) == nil {
				decodedBody = parsed
			}
		}
		if respHeaders == nil {
			respHeaders = map[string]string{}
		}
		stepObj := map[string]any{
			"status":   respStatus,
			"headers":  respHeaders,
			"body":     decodedBody,
			"body_raw": respBodyStr,
			"error":    stepErr,
			"skipped":  false,
		}
		stepResults[indexKey] = stepObj
		stepResults[stepID] = stepObj

		e.publishStep(stepCtx, run, &run.Steps[i], chainSpanID)

		if finalStatus == "cancelled" {
			break
		}
		if !succeeded && !step.ContinueOnError {
			finalStatus = "failed"
			break
		}
	}

	now := time.Now().UTC()
	run.Status = finalStatus
	run.FinishedAt = &now
	if finalStatus == "failed" {
		chainSpan.SetStatus(codes.Error, "chain failed")
	}
	if e.ins != nil {
		e.ins.UpsertChainRun(run, "chain.run")
	}
}

func (e *Engine) publishStep(ctx context.Context, run *domain.ChainRun, step *domain.StepRun, parentSpanID string) {
	if e.log != nil {
		e.log.LogChainStep(ctx, run, step, parentSpanID)
	}
	if e.ins != nil {
		e.ins.UpsertChainRun(run, "chain.step")
	}
}

func applyAuth(
	auth *domain.AuthConfig,
	presets map[string]domain.AuthConfig,
	tplCtx *template.Context,
	targetURL string,
	headers http.Header,
	bodyBytes []byte,
) string {
	if auth == nil || auth.Type == "" || strings.EqualFold(auth.Type, "none") {
		return targetURL
	}
	resolved := *auth
	if strings.EqualFold(resolved.Type, "preset") {
		if p, ok := presets[resolved.Name]; ok {
			resolved = p
		} else {
			return targetURL
		}
	}

	switch strings.ToLower(resolved.Type) {
	case "bearer":
		tok := template.Render(resolved.Token, tplCtx)
		headers.Set("Authorization", "Bearer "+tok)
	case "basic":
		user := template.Render(resolved.Username, tplCtx)
		pass := template.Render(resolved.Password, tplCtx)
		encoded := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		headers.Set("Authorization", "Basic "+encoded)
	case "api-key":
		val := template.Render(resolved.Value, tplCtx)
		if resolved.Header != "" {
			headers.Set(resolved.Header, val)
		} else if resolved.Query != "" {
			if u, err := url.Parse(targetURL); err == nil {
				q := u.Query()
				q.Set(resolved.Query, val)
				u.RawQuery = q.Encode()
				targetURL = u.String()
			}
		}
	case "hmac-sha256":
		secret := template.Render(resolved.Secret, tplCtx)
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(bodyBytes)
		sum := mac.Sum(nil)
		var sig string
		if strings.EqualFold(resolved.Encoding, "base64") {
			sig = base64.StdEncoding.EncodeToString(sum)
		} else {
			sig = hex.EncodeToString(sum)
		}
		if resolved.Header != "" {
			headers.Set(resolved.Header, resolved.Prefix+sig)
		}
	}
	return targetURL
}

func shouldRetry(rules []string, status int, err error) bool {
	for _, r := range rules {
		r = strings.ToLower(strings.TrimSpace(r))
		switch r {
		case "network":
			if err != nil {
				return true
			}
		case "timeout":
			var netErr net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
				return true
			}
		case "5xx":
			if status >= 500 && status <= 599 {
				return true
			}
		default:
			if code, convErr := strconv.Atoi(r); convErr == nil && status == code {
				return true
			}
		}
	}
	return false
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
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
