package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lramosduarte/mockway/internal/admin"
	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/server"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/ui"
)

type testStack struct {
	dataSrv   *httptest.Server
	adminSrv  *httptest.Server
	store     *store.Store
	chainEng  *chain.Engine
	ins       *inspector.Inspector
	tel       *telemetry.Provider
	jsonlPath string
	logBuf    *bytes.Buffer
	cleanup   func()
}

func newTestStack(t *testing.T) *testStack {
	t.Helper()
	mocksDir := filepath.Join("..", "..", "examples", "mocks")
	loaded, err := parser.LoadDirectory(mocksDir)
	if err != nil {
		t.Fatalf("LoadDirectory: %v", err)
	}
	if loaded.Result.HasErrors() {
		t.Fatalf("examples validation errors: %+v", loaded.Result.Errors)
	}

	jsonlPath := filepath.Join(t.TempDir(), "events.jsonl")
	cfg := loaded.Config
	cfg.Logging.Format = "json"
	cfg.Logging.JSONLFile = jsonlPath

	var logBuf bytes.Buffer
	lg := logging.New(cfg.Logging, true, &logBuf)

	ctx, cancel := context.WithCancel(context.Background())
	tel, err := telemetry.Init(ctx, cfg.Telemetry)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	ins, err := inspector.New(cfg.Inspector.MaxEvents, cfg.Inspector.MaxBodyBytes, jsonlPath)
	if err != nil {
		t.Fatalf("inspector.New: %v", err)
	}

	st := store.New(cfg, loaded.Defaults, loaded.Scenarios)
	st.SetAuditCallback(func(ev domain.AuditEvent) {
		ins.RecordAudit(&ev)
		lg.LogAudit(context.Background(), &ev)
	})
	ch := chain.New(ctx, 50, tel, lg, ins, st.Config)

	dp := server.NewDataPlane(st, ch, ins, lg, tel)
	adm := admin.New(ctx, "/_admin", mocksDir, st, ch, ins, lg, tel, func() (*parser.LoadedMocks, error) {
		fresh, err := parser.LoadDirectory(mocksDir)
		if err != nil || fresh.Result.HasErrors() {
			return fresh, err
		}
		st.SwapDiskSnapshot(fresh.Config, fresh.Defaults, fresh.Scenarios)
		return fresh, nil
	})
	uiH := ui.Handler("", "/_admin")
	adminMux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_admin") {
			adm.ServeHTTP(w, r)
			return
		}
		uiH.ServeHTTP(w, r)
	})

	dataSrv := httptest.NewServer(dp)
	adminSrv := httptest.NewServer(adminMux)

	return &testStack{
		dataSrv:   dataSrv,
		adminSrv:  adminSrv,
		store:     st,
		chainEng:  ch,
		ins:       ins,
		tel:       tel,
		jsonlPath: jsonlPath,
		logBuf:    &logBuf,
		cleanup: func() {
			dataSrv.Close()
			adminSrv.Close()
			cancel()
			ch.Wait(2 * time.Second)
			_ = ins.Close()
			_ = tel.Shutdown(context.Background())
		},
	}
}

func TestEndToEndMockChainOTELAndConditional(t *testing.T) {
	var mu sync.Mutex
	var webhookCalls []map[string]string
	var webhookBodies []string

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/oauth/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok_e2e_123"}`))
			return
		}
		mu.Lock()
		webhookCalls = append(webhookCalls, map[string]string{
			"path":        r.URL.Path,
			"auth":        r.Header.Get("Authorization"),
			"traceparent": r.Header.Get("Traceparent"),
			"event":       r.Header.Get("X-Event-Type"),
		})
		webhookBodies = append(webhookBodies, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer receiver.Close()

	t.Setenv("APP_BASE_URL", receiver.URL)
	t.Setenv("WEBHOOK_CLIENT_ID", "cid")
	t.Setenv("WEBHOOK_CLIENT_SECRET", "csec")

	ts := newTestStack(t)
	defer ts.cleanup()

	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"

	// 1. Default route (amount <= 10000) -> PENDING + approval webhook
	req, _ := http.NewRequest(http.MethodPost, ts.dataSrv.URL+"/v1/payments/merchant-42",
		strings.NewReader(`{"amount":5000,"callback_url":"`+receiver.URL+`/cb"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "dev-key")
	req.Header.Set("traceparent", "00-"+incomingTraceID+"-00f067aa0ba902b7-01")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/payments: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body=%s)", resp.StatusCode, raw)
	}
	if resp.Header.Get("X-Trace-Id") != incomingTraceID {
		t.Fatalf("X-Trace-Id = %q, want %q", resp.Header.Get("X-Trace-Id"), incomingTraceID)
	}
	if resp.Header.Get("X-Mockway-Layer") != "default" {
		t.Fatalf("X-Mockway-Layer = %q, want default", resp.Header.Get("X-Mockway-Layer"))
	}

	var payResp map[string]any
	if err := json.Unmarshal(raw, &payResp); err != nil {
		t.Fatalf("invalid JSON response: %v (%s)", err, raw)
	}
	if payResp["status"] != "PENDING" {
		t.Fatalf("status = %v, want PENDING", payResp["status"])
	}

	// 2. Conditional high-value route (amount > 10000) -> UNDER_REVIEW
	req2, _ := http.NewRequest(http.MethodPost, ts.dataSrv.URL+"/v1/payments/merchant-42",
		strings.NewReader(`{"amount":25000,"callback_url":"`+receiver.URL+`/cb-hv"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Api-Key", "dev-key")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("POST high-value: %v", err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusAccepted || !strings.Contains(string(raw2), `"UNDER_REVIEW"`) {
		t.Fatalf("expected 202 UNDER_REVIEW, got %d %s", resp2.StatusCode, raw2)
	}

	// Wait for async chains (payments-create has 300ms+1s, high-value has 500ms+2s)
	if !ts.chainEng.Wait(5 * time.Second) {
		t.Fatalf("chains did not finish within 5s")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(webhookCalls) != 2 {
		t.Fatalf("expected 2 webhook deliveries, got %d: %+v", len(webhookCalls), webhookCalls)
	}
	// Verify first webhook carried Bearer token and preserved W3C trace_id!
	foundMain := false
	for _, c := range webhookCalls {
		if c["path"] == "/cb" {
			foundMain = true
			if c["auth"] != "Bearer tok_e2e_123" {
				t.Fatalf("webhook auth = %q, want Bearer tok_e2e_123", c["auth"])
			}
			if !strings.HasPrefix(c["traceparent"], "00-"+incomingTraceID+"-") {
				t.Fatalf("webhook traceparent = %q, want trace_id %s", c["traceparent"], incomingTraceID)
			}
		}
	}
	if !foundMain {
		t.Fatalf("did not receive /cb webhook: %+v", webhookCalls)
	}

	// Verify Inspector can filter by trace_id via Admin API
	evResp, err := http.Get(ts.adminSrv.URL + "/_admin/events?trace_id=" + incomingTraceID)
	if err != nil {
		t.Fatalf("GET events by trace_id: %v", err)
	}
	defer func() { _ = evResp.Body.Close() }()
	var evPayload struct {
		Total int `json:"total"`
	}
	_ = json.NewDecoder(evResp.Body).Decode(&evPayload)
	if evPayload.Total < 1 {
		t.Fatalf("expected at least 1 event for trace_id %s, got 0", incomingTraceID)
	}

	// Verify JSONL file was written on disk
	jsonlBytes, err := os.ReadFile(ts.jsonlPath)
	if err != nil || len(bytes.TrimSpace(jsonlBytes)) == 0 {
		t.Fatalf("expected non-empty JSONL log file, err=%v", err)
	}
}

func TestRuntimeOverridesScenariosProxyPromoteAndUI(t *testing.T) {
	ts := newTestStack(t)
	defer ts.cleanup()

	// 1. Runtime override with times: 2 via JSON object body shortcut
	overrideBody := `{
		"mode": "mock",
		"times": 2,
		"match": { "method": "GET", "path": "/v1/customers/:customerId" },
		"response": { "status": 500, "body": { "error": "flaky" } }
	}`
	req, _ := http.NewRequest(http.MethodPut, ts.adminSrv.URL+"/_admin/routes/customers-get", strings.NewReader(overrideBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Actor", "integration-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT override failed: status=%v err=%v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()

	// Calls 1 & 2 -> 500; Call 3 -> automatically back to default 200!
	for i, want := range []int{500, 500, 200} {
		r, err := http.Get(ts.dataSrv.URL + "/v1/customers/cus_1")
		if err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("call %d: status = %d, want %d", i+1, r.StatusCode, want)
		}
	}

	// 2. Create brand-new route via text/markdown + export back to markdown
	mdRoute := "---\nid: runtime-health\nmatch:\n  method: GET\n  path: /runtime-ping\n---\n\n## Response\n```json\n{\"pong\":true}\n```\n"
	mdResp, err := http.Post(ts.adminSrv.URL+"/_admin/routes", "text/markdown", strings.NewReader(mdRoute))
	if err != nil || mdResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST markdown route failed: %v", err)
	}
	_ = mdResp.Body.Close()

	pingResp, err := http.Get(ts.dataSrv.URL + "/runtime-ping")
	if err != nil || pingResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /runtime-ping failed: %v", err)
	}
	_ = pingResp.Body.Close()

	expResp, err := http.Get(ts.adminSrv.URL + "/_admin/routes/runtime-health/export")
	if err != nil || expResp.StatusCode != http.StatusOK {
		t.Fatalf("export route failed: %v", err)
	}
	expBytes, _ := io.ReadAll(expResp.Body)
	_ = expResp.Body.Close()
	if !strings.Contains(string(expBytes), "id: runtime-health") {
		t.Fatalf("unexpected exported markdown:\n%s", expBytes)
	}

	// 3. Per-request scenario header vs global scenario
	scReq, _ := http.NewRequest(http.MethodPost, ts.dataSrv.URL+"/v1/payments/m1", strings.NewReader(`{"amount":100}`))
	scReq.Header.Set("X-Mock-Scenario", "insufficient-funds")
	scResp, err := http.DefaultClient.Do(scReq)
	if err != nil || scResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 from X-Mock-Scenario: insufficient-funds, got %v err=%v", scResp.StatusCode, err)
	}
	_ = scResp.Body.Close()

	// Unknown scenario returns 404
	badScReq, _ := http.NewRequest(http.MethodGet, ts.dataSrv.URL+"/v1/customers/c1", nil)
	badScReq.Header.Set("X-Mock-Scenario", "nope-missing")
	badScResp, _ := http.DefaultClient.Do(badScReq)
	if badScResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown scenario, got %d", badScResp.StatusCode)
	}
	_ = badScResp.Body.Close()

	// 4. Proxy mode + Record -> Mock (promote)
	var upstreamTrace string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamTrace = r.Header.Get("Traceparent")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"customer_id":"real_42","from":"upstream"}`))
	}))

	modePatch, _ := http.NewRequest(http.MethodPatch, ts.adminSrv.URL+"/_admin/routes/customers-get/mode",
		strings.NewReader(`{"mode":"proxy","proxy_target":"`+upstream.URL+`"}`))
	modePatch.Header.Set("Content-Type", "application/json")
	mpResp, err := http.DefaultClient.Do(modePatch)
	if err != nil || mpResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH mode=proxy failed: %v", err)
	}
	_ = mpResp.Body.Close()

	proxiedReq, _ := http.NewRequest(http.MethodGet, ts.dataSrv.URL+"/v1/customers/real_42", nil)
	proxiedReq.Header.Set("traceparent", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1111111111111111-01")
	proxiedResp, err := http.DefaultClient.Do(proxiedReq)
	if err != nil || proxiedResp.StatusCode != http.StatusOK {
		t.Fatalf("proxied GET failed: %v", err)
	}
	proxiedBody, _ := io.ReadAll(proxiedResp.Body)
	eventID := proxiedResp.Header.Get("X-Mockway-Event-Id")
	_ = proxiedResp.Body.Close()

	if !strings.Contains(string(proxiedBody), `"upstream"`) {
		t.Fatalf("expected upstream body, got %s", proxiedBody)
	}
	if !strings.HasPrefix(upstreamTrace, "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-") {
		t.Fatalf("expected W3C traceparent forwarded to upstream, got %q", upstreamTrace)
	}

	// Promote recorded proxy event to a runtime mock, then shut down upstream and call again!
	promResp, err := http.Post(ts.adminSrv.URL+"/_admin/events/"+eventID+"/promote", "application/json",
		strings.NewReader(`{"id":"customers-recorded","path":"/v1/customers/real_42"}`))
	if err != nil || promResp.StatusCode != http.StatusCreated {
		t.Fatalf("promote failed: status=%v err=%v", promResp.StatusCode, err)
	}
	_ = promResp.Body.Close()
	upstream.Close()

	mockedResp, err := http.Get(ts.dataSrv.URL + "/v1/customers/real_42")
	if err != nil || mockedResp.StatusCode != http.StatusOK {
		t.Fatalf("promoted mock failed after upstream closed: %v", err)
	}
	mockedBody, _ := io.ReadAll(mockedResp.Body)
	_ = mockedResp.Body.Close()
	if !strings.Contains(string(mockedBody), `"upstream"`) {
		t.Fatalf("expected promoted mock body, got %s", mockedBody)
	}

	// 5. Embedded Web UI serves HTML, CSS, JS
	uiResp, err := http.Get(ts.adminSrv.URL + "/")
	if err != nil || uiResp.StatusCode != http.StatusOK {
		t.Fatalf("GET UI / failed: %v", err)
	}
	uiHTML, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	if !strings.Contains(string(uiHTML), `content="/_admin"`) {
		t.Fatalf("expected injected mockway-api-base meta tag in index.html")
	}

	// 6. Audit events recorded
	audResp, err := http.Get(ts.adminSrv.URL + "/_admin/events?type=audit")
	if err != nil || audResp.StatusCode != http.StatusOK {
		t.Fatalf("GET audit events failed: %v", err)
	}
	var audData struct {
		Total int `json:"total"`
	}
	_ = json.NewDecoder(audResp.Body).Decode(&audData)
	_ = audResp.Body.Close()
	if audData.Total < 4 {
		t.Fatalf("expected >= 4 audit events, got %d", audData.Total)
	}
}

func TestGracefulShutdownWithActiveSSE(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := domain.DefaultConfig()
	tel, _ := telemetry.Init(ctx, cfg.Telemetry)
	defer func() { _ = tel.Shutdown(context.Background()) }()
	ins, _ := inspector.New(50, 1024, "")
	defer func() { _ = ins.Close() }()
	st := store.New(cfg, nil, nil)
	ch := chain.New(ctx, 10, tel, nil, ins, st.Config)
	adm := admin.New(ctx, "/_admin", "", st, ch, ins, nil, tel, nil)

	srv := httptest.NewServer(adm)

	// Open a long-lived SSE stream just like the browser Web UI does
	sseResp, err := http.Get(srv.URL + "/_admin/events/stream")
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	// Read initial ping so we know the SSE handler is active
	buf := make([]byte, 64)
	_, _ = sseResp.Body.Read(buf)

	// Trigger graceful shutdown via shutdownCtx cancellation
	start := time.Now()
	cancel()

	shCtx, shCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shCancel()
	if err := srv.Config.Shutdown(shCtx); err != nil {
		t.Fatalf("expected fast graceful shutdown with active SSE, got err: %v", err)
	}
	_ = sseResp.Body.Close()

	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("graceful shutdown took too long with active SSE: %v", elapsed)
	}
}
