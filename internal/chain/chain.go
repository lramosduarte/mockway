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
	sem         chan struct{}
	tel         *telemetry.Provider
	log         *logging.Logger
	ins         *inspector.Inspector
	getConfig   func() domain.Config

	mu            sync.Mutex
	active        int
	idleCh        chan struct{}
	activeByRun   map[string]chan struct{}
	activeByEvent map[string][]chan struct{}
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
	idleCh := make(chan struct{})
	close(idleCh)
	return &Engine{
		shutdownCtx:   shutdownCtx,
		sem:           make(chan struct{}, maxConcurrent),
		tel:           tel,
		log:           log,
		ins:           ins,
		getConfig:     getConfig,
		idleCh:        idleCh,
		activeByRun:   make(map[string]chan struct{}),
		activeByEvent: make(map[string][]chan struct{}),
	}
}

// ReplayOptions configures full or partial replay of a previous ChainRun.
type ReplayOptions struct {
	FromStep      string
	FromStepIndex int
	SkipDelay     bool
}

// ResolveStartStep resolves opts to a 0-based start index and effective step ID in steps.
func ResolveStartStep(steps []domain.ChainStep, opts ReplayOptions) (int, string, error) {
	if len(steps) == 0 {
		return 0, "", fmt.Errorf("route has no chain steps")
	}

	effectiveID := func(i int) string {
		if steps[i].ID != "" {
			return steps[i].ID
		}
		return strconv.Itoa(i + 1)
	}

	idxFromNum := -1
	if opts.FromStepIndex != 0 {
		if opts.FromStepIndex < 1 || opts.FromStepIndex > len(steps) {
			return 0, "", fmt.Errorf("from_step_index %d out of range (1..%d)", opts.FromStepIndex, len(steps))
		}
		idxFromNum = opts.FromStepIndex - 1
	}

	idxFromID := -1
	if raw := strings.TrimSpace(opts.FromStep); raw != "" {
		for i := range steps {
			if effectiveID(i) == raw {
				idxFromID = i
				break
			}
		}
		if idxFromID == -1 {
			if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= len(steps) {
				idxFromID = n - 1
			}
		}
		if idxFromID == -1 {
			valid := make([]string, len(steps))
			for i := range steps {
				valid[i] = effectiveID(i)
			}
			return 0, "", fmt.Errorf("step %q not found in chain (valid steps: %s)", raw, strings.Join(valid, ", "))
		}
	}

	if idxFromNum >= 0 && idxFromID >= 0 && idxFromNum != idxFromID {
		return 0, "", fmt.Errorf("from_step %q (index %d) conflicts with from_step_index %d", opts.FromStep, idxFromID+1, opts.FromStepIndex)
	}

	startIdx := 0
	if idxFromID >= 0 {
		startIdx = idxFromID
	} else if idxFromNum >= 0 {
		startIdx = idxFromNum
	}
	return startIdx, effectiveID(startIdx), nil
}

// Dispatch starts an asynchronous ChainRun from step 1 and returns its initial snapshot immediately.
func (e *Engine) Dispatch(
	reqCtx context.Context,
	eventID string,
	route *domain.Route,
	reqData map[string]any,
	resData map[string]any,
	replayedFrom string,
) *domain.ChainRun {
	return e.dispatchInternal(reqCtx, eventID, route, reqData, resData, replayedFrom, "", 0, nil, nil, false)
}

// DispatchReplay starts a full or partial replay of oldRun on route.
// When starting past step 1, prior step outputs from oldRun are seeded into `steps.*`
// and preserved in the new ChainRun with status "reused".
func (e *Engine) DispatchReplay(
	reqCtx context.Context,
	oldRun *domain.ChainRun,
	route *domain.Route,
	opts ReplayOptions,
) (*domain.ChainRun, error) {
	if oldRun == nil {
		return nil, fmt.Errorf("source chain run is required")
	}
	if route == nil {
		return nil, fmt.Errorf("route is required")
	}
	startIdx, startStepID, err := ResolveStartStep(route.Chain, opts)
	if err != nil {
		return nil, err
	}

	replayedFromStep := ""
	if startIdx > 0 || strings.TrimSpace(opts.FromStep) != "" || opts.FromStepIndex > 0 {
		replayedFromStep = startStepID
	}

	reusedSteps, seededResults := seedPriorSteps(oldRun, route.Chain, startIdx)
	run := e.dispatchInternal(
		reqCtx,
		oldRun.EventID,
		route,
		oldRun.TriggerReq,
		oldRun.TriggerRes,
		oldRun.ID,
		replayedFromStep,
		startIdx,
		reusedSteps,
		seededResults,
		opts.SkipDelay,
	)
	return run, nil
}

func (e *Engine) dispatchInternal(
	reqCtx context.Context,
	eventID string,
	route *domain.Route,
	reqData map[string]any,
	resData map[string]any,
	replayedFrom string,
	replayedFromStep string,
	startIdx int,
	reusedSteps []domain.StepRun,
	seededResults map[string]any,
	skipDelay bool,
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
		if i < startIdx && i < len(reusedSteps) {
			steps[i] = reusedSteps[i]
			continue
		}
		steps[i] = domain.StepRun{
			Index:  i + 1,
			ID:     id,
			Name:   name,
			Status: "pending",
		}
	}

	run := &domain.ChainRun{
		ID:               domain.NewID("chn"),
		Type:             "chain.run",
		EventID:          eventID,
		TraceID:          traceID,
		RouteID:          route.ID,
		Status:           "running",
		StartedAt:        time.Now().UTC(),
		ReplayedFrom:     replayedFrom,
		ReplayedFromStep: replayedFromStep,
		Steps:            steps,
		TriggerReq:       reqData,
		TriggerRes:       resData,
	}

	routeCopy := domain.CloneRoute(route)
	if e.ins != nil {
		e.ins.UpsertChainRun(run, "chain.step")
	}

	// Return an immutable snapshot so callers never race with the background goroutine mutating run.
	initialSnapshot := *run
	initialSnapshot.Steps = append([]domain.StepRun(nil), run.Steps...)

	doneCh := make(chan struct{})
	e.mu.Lock()
	if e.active == 0 {
		e.idleCh = make(chan struct{})
	}
	e.active++
	e.activeByRun[run.ID] = doneCh
	if eventID != "" {
		e.activeByEvent[eventID] = append(e.activeByEvent[eventID], doneCh)
	}
	e.mu.Unlock()

	go func() {
		defer func() {
			e.mu.Lock()
			close(doneCh)
			delete(e.activeByRun, run.ID)
			if eventID != "" {
				list := e.activeByEvent[eventID]
				for i, ch := range list {
					if ch == doneCh {
						list = append(list[:i], list[i+1:]...)
						break
					}
				}
				if len(list) == 0 {
					delete(e.activeByEvent, eventID)
				} else {
					e.activeByEvent[eventID] = list
				}
			}
			e.active--
			if e.active == 0 {
				close(e.idleCh)
			}
			e.mu.Unlock()
		}()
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
		e.execute(detached, run, routeCopy, startIdx, seededResults, skipDelay)
	}()

	return &initialSnapshot
}

func seedPriorSteps(oldRun *domain.ChainRun, chainSteps []domain.ChainStep, startIdx int) ([]domain.StepRun, map[string]any) {
	if startIdx <= 0 {
		return nil, nil
	}
	reused := make([]domain.StepRun, startIdx)
	results := make(map[string]any, startIdx*2)

	for i := 0; i < startIdx; i++ {
		stepID := chainSteps[i].ID
		if stepID == "" {
			stepID = strconv.Itoa(i + 1)
		}
		stepName := chainSteps[i].Name
		if stepName == "" {
			stepName = stepID
		}
		indexKey := strconv.Itoa(i + 1)

		var prev *domain.StepRun
		if i < len(oldRun.Steps) {
			prev = &oldRun.Steps[i]
		} else {
			for j := range oldRun.Steps {
				if oldRun.Steps[j].ID == stepID {
					prev = &oldRun.Steps[j]
					break
				}
			}
		}

		if prev == nil {
			reused[i] = domain.StepRun{
				Index:  i + 1,
				ID:     stepID,
				Name:   stepName,
				Status: "reused",
			}
			emptyObj := map[string]any{
				"status":   0,
				"headers":  map[string]string{},
				"body":     map[string]any{},
				"body_raw": "",
				"error":    "",
				"skipped":  true,
			}
			results[indexKey] = emptyObj
			results[stepID] = emptyObj
			continue
		}

		cp := *prev
		cp.Index = i + 1
		cp.ID = stepID
		cp.Name = stepName
		cp.Status = "reused"
		if prev.Request != nil {
			rq := *prev.Request
			cp.Request = &rq
		}
		if prev.Response != nil {
			rs := *prev.Response
			cp.Response = &rs
		}
		reused[i] = cp

		var obj map[string]any
		if prev.Status == "skipped" {
			obj = map[string]any{
				"status":   0,
				"headers":  map[string]string{},
				"body":     map[string]any{},
				"body_raw": "",
				"error":    "",
				"skipped":  true,
			}
		} else {
			respStatus := 0
			respHeaders := map[string]string{}
			respBodyRaw := ""
			var decodedBody any = map[string]any{}
			if prev.Response != nil {
				respStatus = prev.Response.Status
				for k, v := range prev.Response.Headers {
					respHeaders[k] = v
				}
				respBodyRaw = prev.Response.Body
				if strings.TrimSpace(respBodyRaw) != "" {
					var parsed any
					if json.Unmarshal([]byte(respBodyRaw), &parsed) == nil {
						decodedBody = parsed
					}
				}
			}
			obj = map[string]any{
				"status":   respStatus,
				"headers":  respHeaders,
				"body":     decodedBody,
				"body_raw": respBodyRaw,
				"error":    prev.Error,
				"skipped":  false,
			}
		}
		results[indexKey] = obj
		results[stepID] = obj
		if prev.ID != "" && prev.ID != stepID {
			results[prev.ID] = obj
		}
	}
	return reused, results
}

// ActiveCount returns the number of currently executing chain runs.
func (e *Engine) ActiveCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active
}

// WaitIdle blocks until all currently active chains complete or ctx is done.
// Returns true if idle was reached before ctx expired.
func (e *Engine) WaitIdle(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	if e.active == 0 {
		e.mu.Unlock()
		return true
	}
	ch := e.idleCh
	e.mu.Unlock()

	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	}
}

// WaitRun blocks until the specified chain run completes or ctx is done.
// If the run is already finished or not active, returns true immediately.
func (e *Engine) WaitRun(ctx context.Context, runID string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	ch, ok := e.activeByRun[runID]
	e.mu.Unlock()
	if !ok {
		return true
	}
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	}
}

// WaitEvent blocks until all currently active chains triggered by eventID complete or ctx is done.
func (e *Engine) WaitEvent(ctx context.Context, eventID string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		e.mu.Lock()
		list := e.activeByEvent[eventID]
		if len(list) == 0 {
			e.mu.Unlock()
			return true
		}
		ch := list[0]
		e.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// Wait blocks until all running chains complete or timeout expires.
func (e *Engine) Wait(timeout time.Duration) bool {
	if timeout <= 0 {
		return e.WaitIdle(context.Background())
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return e.WaitIdle(ctx)
}

func (e *Engine) execute(baseCtx context.Context, run *domain.ChainRun, route *domain.Route, startIdx int, seededResults map[string]any, skipDelay bool) {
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
	for k, v := range seededResults {
		stepResults[k] = v
	}

	finalStatus := "succeeded"

	for i := startIdx; i < len(route.Chain); i++ {
		step := route.Chain[i]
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
		if step.Delay != "" && !skipDelay {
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
