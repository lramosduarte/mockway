//go:build integration

package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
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
	"github.com/lramosduarte/mockway/internal/watcher"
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

func TestPhase2AdminTokenAuthAndSinglePort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := domain.DefaultConfig()
	tel, _ := telemetry.Init(ctx, cfg.Telemetry)
	defer func() { _ = tel.Shutdown(context.Background()) }()
	ins, _ := inspector.New(50, 1024, "")
	defer func() { _ = ins.Close() }()

	rt := &domain.Route{
		ID:       "health",
		Mode:     domain.ModeMock,
		Match:    domain.MatchConfig{Method: "GET", Path: "/health"},
		Response: domain.ResponseSpec{Status: 200, BodyType: "json", Body: `{"ok":true}`},
	}
	st := store.New(cfg, []*domain.Route{rt}, nil)
	ch := chain.New(ctx, 10, tel, nil, ins, st.Config)
	dp := server.NewDataPlane(st, ch, ins, nil, tel)

	prefix := "/_mockway"
	apiPrefix := prefix + "/api"
	adm := admin.New(ctx, apiPrefix, "", st, ch, ins, nil, tel, nil)
	adm.SetAdminToken("qa-secret-token")
	uiH := ui.Handler(prefix, apiPrefix)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, apiPrefix+"/") || r.URL.Path == apiPrefix {
			adm.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
			uiH.ServeHTTP(w, r)
			return
		}
		dp.ServeHTTP(w, r)
	}))
	defer srv.Close()

	// 1. Data Plane remains publicly accessible for mock traffic
	resp, err := http.Get(srv.URL + "/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("Data Plane /health failed: status=%v err=%v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()

	// 2. Web UI shell loads without auth so the browser can render the login modal
	uiResp, err := http.Get(srv.URL + "/_mockway/")
	if err != nil || uiResp.StatusCode != http.StatusOK {
		t.Fatalf("UI /_mockway/ failed: status=%v err=%v", uiResp.StatusCode, err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	if !strings.Contains(string(uiBody), `content="/_mockway/api"`) {
		t.Fatalf("expected single-port api base injected in UI HTML")
	}

	// 3. Admin API rejects unauthenticated calls
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	unauthResp, err := client.Get(srv.URL + "/_mockway/api/status")
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got status=%v err=%v", unauthResp.StatusCode, err)
	}
	_ = unauthResp.Body.Close()

	// 4. Login via cookie jar -> subsequent API calls succeed
	loginResp, err := client.Post(srv.URL+"/_mockway/api/auth/login", "application/json", strings.NewReader(`{"token":"qa-secret-token"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: status=%v err=%v", loginResp.StatusCode, err)
	}
	_ = loginResp.Body.Close()

	authResp, err := client.Get(srv.URL + "/_mockway/api/status")
	if err != nil || authResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /status failed: status=%v err=%v", authResp.StatusCode, err)
	}
	_ = authResp.Body.Close()

	// 5. Logout revokes cookie session
	logoutResp, err := client.Post(srv.URL+"/_mockway/api/auth/logout", "application/json", nil)
	if err != nil || logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout failed: status=%v err=%v", logoutResp.StatusCode, err)
	}
	_ = logoutResp.Body.Close()

	afterLogout, err := client.Get(srv.URL + "/_mockway/api/status")
	if err != nil || afterLogout.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got status=%v err=%v", afterLogout.StatusCode, err)
	}
	_ = afterLogout.Body.Close()
}

func TestPhase2ScenarioZIPRoundTrip(t *testing.T) {
	ts := newTestStack(t)
	defer ts.cleanup()

	// Create a runtime route and snapshot it into a runtime scenario
	createReq := `{
		"id": "promo-discount",
		"name": "Promo discount override",
		"mode": "mock",
		"match": { "method": "GET", "path": "/v1/discounts/:code" },
		"response": { "status": 200, "body": { "percent": 50 } }
	}`
	resp, err := http.Post(ts.adminSrv.URL+"/_admin/routes", "application/json", strings.NewReader(createReq))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create runtime route failed: %v", err)
	}
	_ = resp.Body.Close()

	scResp, err := http.Post(ts.adminSrv.URL+"/_admin/scenarios", "application/json",
		strings.NewReader(`{"name":"black-friday","from_runtime":true}`))
	if err != nil || scResp.StatusCode != http.StatusCreated {
		t.Fatalf("create runtime scenario failed: status=%v err=%v", scResp.StatusCode, err)
	}
	_ = scResp.Body.Close()

	// Export scenario as ZIP bundle
	zipResp, err := http.Get(ts.adminSrv.URL + "/_admin/scenarios/black-friday/export?format=zip")
	if err != nil || zipResp.StatusCode != http.StatusOK {
		t.Fatalf("ZIP export failed: status=%v err=%v", zipResp.StatusCode, err)
	}
	zipBytes, _ := io.ReadAll(zipResp.Body)
	_ = zipResp.Body.Close()

	// Extract ZIP into a fresh mocks directory and verify parser.LoadDirectory loads it with zero errors!
	extractDir := t.TempDir()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("invalid zip archive: %v", err)
	}
	for _, f := range zr.File {
		dest := filepath.Join(extractDir, filepath.FromSlash(f.Name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			t.Fatal(err)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	loaded, err := parser.LoadDirectory(extractDir)
	if err != nil {
		t.Fatalf("LoadDirectory(extracted zip): %v", err)
	}
	if loaded.Result.HasErrors() {
		t.Fatalf("extracted zip failed validation: %+v", loaded.Result.Errors)
	}
	sc, ok := loaded.Scenarios["black-friday"]
	if !ok || len(sc.Routes) != 1 || sc.Routes[0].ID != "promo-discount" {
		t.Fatalf("unexpected reloaded scenario from zip: ok=%v sc=%+v", ok, sc)
	}
}

func TestPhase2PartialChainReplayEndToEnd(t *testing.T) {
	var mu sync.Mutex
	authHits := 0
	webhookHits := 0
	failWebhook := true
	var gotAuth string

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/oauth/token" {
			authHits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok_once_999"}`))
			return
		}
		webhookHits++
		gotAuth = r.Header.Get("Authorization")
		if failWebhook {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"down"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer receiver.Close()

	t.Setenv("APP_BASE_URL", receiver.URL)
	t.Setenv("WEBHOOK_CLIENT_ID", "cid")
	t.Setenv("WEBHOOK_CLIENT_SECRET", "csec")

	ts := newTestStack(t)
	defer ts.cleanup()

	// 1. Trigger Data Plane mock -> step 1 (auth) succeeds, step 2 (notify) fails
	req, _ := http.NewRequest(http.MethodPost, ts.dataSrv.URL+"/v1/payments/m-partial",
		strings.NewReader(`{"amount":5000,"callback_url":"`+receiver.URL+`/cb"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "dev-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /v1/payments failed: status=%v err=%v", resp.StatusCode, err)
	}
	eventID := resp.Header.Get("X-Mockway-Event-Id")
	_ = resp.Body.Close()

	if !ts.chainEng.Wait(5 * time.Second) {
		t.Fatal("initial chain did not finish")
	}

	ev, ok := ts.ins.GetEvent(eventID)
	if !ok || ev.ChainRun == nil || ev.ChainRun.Status != "failed" {
		t.Fatalf("expected failed initial chain run on event %s: %+v", eventID, ev)
	}
	firstChainID := ev.ChainRun.ID

	// 2. Fix webhook receiver and partially replay from step "notify" with skip_delay=true
	mu.Lock()
	failWebhook = false
	mu.Unlock()

	replayResp, err := http.Post(ts.adminSrv.URL+"/_admin/chains/"+firstChainID+"/replay",
		"application/json", strings.NewReader(`{"from_step":"notify","skip_delay":true}`))
	if err != nil || replayResp.StatusCode != http.StatusAccepted {
		t.Fatalf("partial replay failed: status=%v err=%v", replayResp.StatusCode, err)
	}
	var replayOut map[string]any
	_ = json.NewDecoder(replayResp.Body).Decode(&replayOut)
	_ = replayResp.Body.Close()

	if !ts.chainEng.Wait(3 * time.Second) {
		t.Fatal("replayed chain did not finish")
	}

	newChainID, _ := replayOut["chain_run_id"].(string)
	runResp, err := http.Get(ts.adminSrv.URL + "/_admin/chains/" + newChainID)
	if err != nil || runResp.StatusCode != http.StatusOK {
		t.Fatalf("GET replayed chain failed: %v", err)
	}
	var replayed domain.ChainRun
	_ = json.NewDecoder(runResp.Body).Decode(&replayed)
	_ = runResp.Body.Close()

	if replayed.Status != "succeeded" {
		t.Fatalf("replayed status = %q, want succeeded", replayed.Status)
	}
	if replayed.Steps[0].Status != "reused" || replayed.Steps[1].Status != "succeeded" {
		t.Fatalf("unexpected step statuses: %+v", replayed.Steps)
	}

	mu.Lock()
	defer mu.Unlock()
	if authHits != 1 {
		t.Fatalf("expected /oauth/token to be called once, got %d", authHits)
	}
	if gotAuth != "Bearer tok_once_999" {
		t.Fatalf("replayed webhook Authorization = %q, want Bearer tok_once_999", gotAuth)
	}
}

func TestPhase2WatcherHotReload(t *testing.T) {
	mocksDir := t.TempDir()
	defDir := filepath.Join(mocksDir, "default")
	if err := os.MkdirAll(defDir, 0o755); err != nil {
		t.Fatal(err)
	}
	routeFile := filepath.Join(defDir, "hello.md")
	writeRoute := func(msg string) {
		md := "---\nid: hello\nmatch:\n  method: GET\n  path: /hello\n---\n\n## Response\n```json\n{\"msg\":\"" + msg + "\"}\n```\n"
		if err := os.WriteFile(routeFile, []byte(md), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRoute("v1")

	loaded, err := parser.LoadDirectory(mocksDir)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := loaded.Config
	tel, _ := telemetry.Init(ctx, cfg.Telemetry)
	defer func() { _ = tel.Shutdown(context.Background()) }()
	ins, _ := inspector.New(50, 1024, "")
	defer func() { _ = ins.Close() }()
	st := store.New(cfg, loaded.Defaults, loaded.Scenarios)
	ch := chain.New(ctx, 10, tel, nil, ins, st.Config)
	dp := server.NewDataPlane(st, ch, ins, nil, tel)
	srv := httptest.NewServer(dp)
	defer srv.Close()

	reloadedCh := make(chan struct{}, 4)
	watcher.WatchWithOptions(ctx, mocksDir, watcher.Options{
		Interval: 25 * time.Millisecond,
		Debounce: 40 * time.Millisecond,
	}, func(_ watcher.ChangeSet) {
		fresh, err := parser.LoadDirectory(mocksDir)
		if err == nil && !fresh.Result.HasErrors() {
			st.SwapDiskSnapshot(fresh.Config, fresh.Defaults, fresh.Scenarios)
			reloadedCh <- struct{}{}
		}
	})

	// Initial request serves v1
	r1, err := http.Get(srv.URL + "/hello")
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	if !strings.Contains(string(b1), `"v1"`) {
		t.Fatalf("expected v1, got %s", b1)
	}

	// Edit file on disk -> watcher hot-reloads automatically
	writeRoute("v2")
	select {
	case <-reloadedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hot-reload")
	}

	r2, err := http.Get(srv.URL + "/hello")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if !strings.Contains(string(b2), `"v2"`) {
		t.Fatalf("expected v2 after hot-reload, got %s", b2)
	}
}
