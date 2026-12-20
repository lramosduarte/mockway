//go:build integration

package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/lramosduarte/mockway/internal/admin"
	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/gitsync"
	"github.com/lramosduarte/mockway/internal/hurl"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/openapi"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/server"
	"github.com/lramosduarte/mockway/internal/state"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
)

func TestPhase3_RequestValidationStrictWarnBypassAndTimes(t *testing.T) {
	st := newTestStack(t)
	defer st.cleanup()

	var chainHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chainHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()

	var upstreamHits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"from":"upstream"}`))
	}))
	defer upstreamSrv.Close()

	// 1. Register a strict route with times=1 and a chain via Admin API.
	strictRoute := map[string]any{
		"id":    "strict-orders",
		"mode":  "mock",
		"times": 1,
		"proxy": map[string]any{"target": upstreamSrv.URL},
		"match": map[string]any{"method": "POST", "path": "/v1/strict-orders"},
		"request": map[string]any{
			"validate":     "strict",
			"error_status": 422,
			"headers": map[string]any{
				"x-api-key": map[string]any{"type": "string", "required": true, "min_length": 4},
			},
			"body": map[string]any{
				"amount":         map[string]any{"type": "integer", "required": true, "min": 10},
				"customer.email": map[string]any{"type": "string", "required": true, "format": "email"},
			},
		},
		"response": map[string]any{
			"status":    201,
			"body_type": "json",
			"body":      `{"created":true}`,
		},
		"chain": []map[string]any{
			{"id": "hook", "name": "Notify", "method": "POST", "url": webhookSrv.URL, "body": `{"ok":true}`},
		},
	}
	b, _ := json.Marshal(strictRoute)
	resp, err := http.Post(st.adminSrv.URL+"/_admin/routes", "application/json", bytes.NewReader(b))
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("create strict route failed: status=%d err=%v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()

	// 1a. Invalid request -> 422 flat JSON, X-Mockway-Validation: failed, NO chain, times NOT consumed.
	reqBad, _ := http.NewRequest(http.MethodPost, st.dataSrv.URL+"/v1/strict-orders", strings.NewReader(`{"amount":5,"customer":{"email":"bad"}}`))
	reqBad.Header.Set("Content-Type", "application/json")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	rawBad, _ := io.ReadAll(respBad.Body)
	_ = respBad.Body.Close()
	if respBad.StatusCode != 422 {
		t.Fatalf("expected 422, got %d (%s)", respBad.StatusCode, string(rawBad))
	}
	if respBad.Header.Get("X-Mockway-Validation") != "failed" {
		t.Fatalf("expected X-Mockway-Validation=failed, got %q", respBad.Header.Get("X-Mockway-Validation"))
	}
	var errEnv map[string]any
	if err := json.Unmarshal(rawBad, &errEnv); err != nil || errEnv["error"] != "request_validation_failed" {
		t.Fatalf("expected flat error envelope, got %s", string(rawBad))
	}
	time.Sleep(50 * time.Millisecond)
	if chainHits.Load() != 0 {
		t.Fatalf("chain must NOT fire on strict validation failure")
	}

	// 1b. X-Mock-Bypass: true skips validation AND does not consume times.
	reqBypass, _ := http.NewRequest(http.MethodPost, st.dataSrv.URL+"/v1/strict-orders", strings.NewReader(`{}`))
	reqBypass.Header.Set("X-Mock-Bypass", "true")
	respBypass, err := http.DefaultClient.Do(reqBypass)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBypass.Body.Close()
	if respBypass.StatusCode != 200 || upstreamHits.Load() != 1 {
		t.Fatalf("expected bypass to reach upstream without validation, status=%d hits=%d", respBypass.StatusCode, upstreamHits.Load())
	}

	// 1c. Valid request now succeeds (proving times=1 was NOT consumed by strict failure or bypass) and triggers chain.
	reqOK, _ := http.NewRequest(http.MethodPost, st.dataSrv.URL+"/v1/strict-orders", strings.NewReader(`{"amount":100,"customer":{"email":"alice@example.com"}}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("X-Api-Key", "abcd1234")
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != 201 || respOK.Header.Get("X-Mockway-Validation") != "passed" {
		t.Fatalf("expected 201 + passed, got %d %q", respOK.StatusCode, respOK.Header.Get("X-Mockway-Validation"))
	}
	st.chainEng.Wait(2 * time.Second)
	if chainHits.Load() != 1 {
		t.Fatalf("expected 1 chain hit after valid request, got %d", chainHits.Load())
	}

	// 1d. Next request must 404 because times=1 is now exhausted.
	reqAfter, _ := http.NewRequest(http.MethodPost, st.dataSrv.URL+"/v1/strict-orders", strings.NewReader(`{"amount":100,"customer":{"email":"alice@example.com"}}`))
	reqAfter.Header.Set("X-Api-Key", "abcd1234")
	respAfter, err := http.DefaultClient.Do(reqAfter)
	if err != nil {
		t.Fatal(err)
	}
	_ = respAfter.Body.Close()
	if respAfter.StatusCode != 404 {
		t.Fatalf("expected 404 after times=1 exhaustion, got %d", respAfter.StatusCode)
	}

	// 2. Warn mode logs WARN, adds X-Mockway-Validation: warn, and still responds 200.
	warnRoute := map[string]any{
		"id":    "warn-orders",
		"mode":  "mock",
		"match": map[string]any{"method": "POST", "path": "/v1/warn-orders"},
		"request": map[string]any{
			"body": map[string]any{"amount": map[string]any{"type": "integer", "required": true}},
		},
		"response": map[string]any{"status": 200, "body_type": "json", "body": `{"ok":true}`},
	}
	wb, _ := json.Marshal(warnRoute)
	wCreate, err := http.Post(st.adminSrv.URL+"/_admin/routes", "application/json", bytes.NewReader(wb))
	if err != nil || wCreate.StatusCode != 201 {
		t.Fatalf("create warn route failed: %v", err)
	}
	_ = wCreate.Body.Close()

	respWarn, err := http.Post(st.dataSrv.URL+"/v1/warn-orders", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = respWarn.Body.Close()
	if respWarn.StatusCode != 200 || respWarn.Header.Get("X-Mockway-Validation") != "warn" {
		t.Fatalf("expected 200 + X-Mockway-Validation=warn, got %d %q", respWarn.StatusCode, respWarn.Header.Get("X-Mockway-Validation"))
	}
	if !strings.Contains(st.logBuf.String(), `"level":"WARN"`) {
		t.Fatalf("expected WARN log entry for contract violation, got logs:\n%s", st.logBuf.String())
	}
}

func TestPhase3_OpenAPIExportAdminAndRedocRoundTrip(t *testing.T) {
	st := newTestStack(t)
	defer st.cleanup()

	resp, err := http.Get(st.adminSrv.URL + "/_admin/export/openapi?format=json&include_scenarios=true")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 from /_admin/export/openapi, got %d (%s)", resp.StatusCode, string(raw))
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("invalid OpenAPI JSON: %v", err)
	}
	if doc["openapi"] != "3.1.0" {
		t.Fatalf("expected openapi 3.1.0, got %v", doc["openapi"])
	}

	// Wrap exported OpenAPI JSON into a Redoc HTML page, extract via ExtractRedocSpec, import & validate!
	redocHTML := `<!doctype html><html><script>const __redoc_state = {"spec":{"data":` + string(raw) + `}};</script></html>`
	extracted, err := openapi.ExtractRedocSpec(context.Background(), []byte(redocHTML), "")
	if err != nil {
		t.Fatalf("ExtractRedocSpec failed: %v", err)
	}
	outDir := t.TempDir()
	opts := openapi.ImportOptions{
		OutDir:             outDir,
		ValidateMode:       "warn",
		WithErrorScenarios: true,
		Overwrite:          true,
	}
	report, defaults, scenarios, err := openapi.ImportOpenAPI(context.Background(), extracted, opts)
	if err != nil {
		t.Fatalf("ImportOpenAPI failed: %v", err)
	}
	if err := openapi.WriteImportedRoutes(report, defaults, scenarios, opts); err != nil {
		t.Fatalf("WriteImportedRoutes failed: %v", err)
	}
	loaded, err := parser.LoadDirectory(outDir)
	if err != nil {
		t.Fatalf("LoadDirectory on round-tripped mocks failed: %v", err)
	}
	if loaded.Result.HasErrors() {
		t.Fatalf("round-tripped mocks have validation errors: %+v", loaded.Result.Errors)
	}
}

func TestPhase3_SQLiteStateDBPersistenceAndAdminStatus(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mockway-e2e.db")
	ctx := context.Background()
	cfg := domain.DefaultConfig()

	newStackWithDB := func() (*httptest.Server, *httptest.Server, *store.Store, func()) {
		backend, err := state.OpenSQLite(dbPath)
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		st := store.New(cfg, nil, nil)
		if _, err := st.AttachBackend(ctx, backend); err != nil {
			t.Fatalf("AttachBackend: %v", err)
		}
		ins, err := inspector.New(100, 65536, "")
		if err != nil {
			t.Fatal(err)
		}
		lg := logging.New(cfg.Logging, true, io.Discard)
		tel, err := telemetry.Init(ctx, cfg.Telemetry)
		if err != nil {
			t.Fatal(err)
		}
		dp := server.NewDataPlane(st, nil, ins, lg, tel)
		adm := admin.New(ctx, "/_admin", "", st, nil, ins, lg, tel, nil)
		dataSrv := httptest.NewServer(dp)
		adminSrv := httptest.NewServer(adm)
		return dataSrv, adminSrv, st, func() {
			dataSrv.Close()
			adminSrv.Close()
			_ = st.CloseBackend()
			_ = ins.Close()
			_ = tel.Shutdown(ctx)
		}
	}

	// Boot #1: create runtime route (times=2), verify /_admin/status shows state_db.enabled=true, hit once.
	data1, admin1, _, close1 := newStackWithDB()

	statusResp, err := http.Get(admin1.URL + "/_admin/status")
	if err != nil {
		t.Fatal(err)
	}
	var statusBody map[string]any
	_ = json.NewDecoder(statusResp.Body).Decode(&statusBody)
	_ = statusResp.Body.Close()
	sdb := statusBody["state_db"].(map[string]any)
	if sdb["enabled"] != true || sdb["path"] != dbPath {
		t.Fatalf("unexpected state_db in /_admin/status: %+v", sdb)
	}

	createBody := `{"id":"persisted","mode":"mock","times":2,"match":{"method":"GET","path":"/persisted"},"response":{"status":200,"body":"v1"}}`
	cResp, err := http.Post(admin1.URL+"/_admin/routes", "application/json", strings.NewReader(createBody))
	if err != nil || cResp.StatusCode != 201 {
		t.Fatalf("create persisted route failed: %v", err)
	}
	_ = cResp.Body.Close()

	// Hit 1 of 2
	h1, err := http.Get(data1.URL + "/persisted")
	if err != nil || h1.StatusCode != 200 {
		t.Fatalf("hit 1 failed: %v", err)
	}
	_ = h1.Body.Close()

	// Shutdown Boot #1 (drains async times=1 update to SQLite).
	close1()

	// Boot #2: verify remaining_times=1 survived restart (hit 2 succeeds, hit 3 returns 404).
	data2, _, _, close2 := newStackWithDB()
	defer close2()

	h2, err := http.Get(data2.URL + "/persisted")
	if err != nil || h2.StatusCode != 200 {
		t.Fatalf("hit 2 after restart failed: status=%d err=%v", h2.StatusCode, err)
	}
	_ = h2.Body.Close()

	h3, err := http.Get(data2.URL + "/persisted")
	if err != nil {
		t.Fatal(err)
	}
	_ = h3.Body.Close()
	if h3.StatusCode != 404 {
		t.Fatalf("expected 404 on hit 3 after persisted times=2 exhausted, got %d", h3.StatusCode)
	}
}

func TestPhase3_ExamplesSSEAndWebSocketE2E(t *testing.T) {
	st := newTestStack(t)
	defer st.cleanup()

	// 1. SSE example: default/payments/events-sse.md
	req, _ := http.NewRequest(http.MethodGet, st.dataSrv.URL+"/v1/payments/pay_99/events", nil)
	req.Header.Set("X-Api-Key", "demo-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rawSSE, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected SSE 200, got %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Trace-Id") == "" || resp.Header.Get("X-Mockway-Validation") != "passed" {
		t.Fatalf("missing trace or validation headers on SSE response: %+v", resp.Header)
	}
	if !strings.Contains(string(rawSSE), "event: payment.pending") || !strings.Contains(string(rawSSE), "event: payment.approved") {
		t.Fatalf("unexpected SSE stream body:\n%s", string(rawSSE))
	}

	// 2. WebSocket example: default/realtime/chat-ws.md
	wsURL := "ws" + strings.TrimPrefix(st.dataSrv.URL, "http") + "/v1/ws/rooms/general?token=demo"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, wsResp, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial failed: %v", err)
	}
	if wsResp.Header.Get("X-Mockway-Validation") != "passed" {
		t.Fatalf("expected X-Mockway-Validation=passed, got %q", wsResp.Header.Get("X-Mockway-Validation"))
	}

	_, welcome, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(welcome), `"room_id":"general"`) {
		t.Fatalf("unexpected WS welcome: err=%v body=%q", err, string(welcome))
	}

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	_, pong, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(pong), `"type":"pong"`) {
		t.Fatalf("unexpected WS pong: err=%v body=%q", err, string(pong))
	}

	if err := conn.Write(ctx, websocket.MessageText, []byte("echo:phase3")); err != nil {
		t.Fatal(err)
	}
	_, echoed, err := conn.Read(ctx)
	if err != nil || string(echoed) != "echo:phase3" {
		t.Fatalf("unexpected WS echo: err=%v body=%q", err, string(echoed))
	}

	_ = conn.Close(websocket.StatusNormalClosure, "done")
	time.Sleep(50 * time.Millisecond)

	// Verify closed WS event is recorded in Inspector.
	evs, _ := st.ins.ListEvents(inspector.EventFilter{Type: "traffic", RouteID: "realtime-chat-ws", Limit: 5})
	if len(evs) == 0 {
		t.Fatalf("expected Inspector traffic event for realtime-chat-ws")
	}
}

func TestPhase3_HurlExportAdminAndImportRoundTrip(t *testing.T) {
	st := newTestStack(t)
	defer st.cleanup()

	resp, err := http.Get(st.adminSrv.URL + "/_admin/export/hurl?route=payments-create&base_url=http://localhost:4000")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 from /_admin/export/hurl, got %d (%s)", resp.StatusCode, string(raw))
	}
	text := string(raw)
	if !strings.Contains(text, "POST http://localhost:4000/v1/payments/merchantId-sample") || !strings.Contains(text, "[Captures]") {
		t.Fatalf("unexpected exported .hurl:\n%s", text)
	}

	outDir := t.TempDir()
	opts := hurl.ImportOptions{
		OutDir:    outDir,
		Mode:      "chain",
		RouteID:   "payments-from-hurl",
		Overwrite: true,
	}
	report, routes, err := hurl.ImportHurl(raw, opts)
	if err != nil {
		t.Fatalf("ImportHurl failed: %v", err)
	}
	if len(routes) != 1 || len(routes[0].Chain) != 2 {
		t.Fatalf("expected 1 route with 2 chain steps from exported .hurl, got %+v", routes)
	}
	if err := hurl.WriteImportedRoutes(report, routes, opts); err != nil {
		t.Fatalf("WriteImportedRoutes failed: %v", err)
	}
	loaded, err := parser.LoadDirectory(outDir)
	if err != nil {
		t.Fatalf("LoadDirectory on hurl-imported route failed: %v", err)
	}
	if loaded.Result.HasErrors() {
		t.Fatalf("hurl-imported route has validation errors: %+v", loaded.Result.Errors)
	}
}

func TestPhase3_RuntimeScenarioUploadMarkdownAndZIP(t *testing.T) {
	st := newTestStack(t)
	defer st.cleanup()

	mdRoute := `---
id: payments-create
name: Uploaded timeout override
match:
  method: POST
  path: /v1/payments/:merchantId
---

## Response
` + "```yaml" + `
status: 504
` + "```" + `
` + "```json" + `
{"error": "uploaded_timeout"}
` + "```" + `
`

	// 1. Multipart upload of a .md file into a new runtime scenario with activate=true
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("name", "uploaded-timeout")
	_ = mw.WriteField("activate", "true")
	fw, err := mw.CreateFormFile("files", "timeout.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(mdRoute))
	_ = mw.Close()

	resp, err := http.Post(st.adminSrv.URL+"/_admin/scenarios/import", mw.FormDataContentType(), &mpBuf)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("multipart .md upload failed: status=%d body=%s", resp.StatusCode, string(raw))
	}

	// Active scenario should now respond 504 on Data Plane!
	dpReq, _ := http.NewRequest(http.MethodPost, st.dataSrv.URL+"/v1/payments/m-1", strings.NewReader(`{"amount":100}`))
	dpReq.Header.Set("X-Api-Key", "k1")
	dpResp, err := http.DefaultClient.Do(dpReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = dpResp.Body.Close()
	if dpResp.StatusCode != 504 {
		t.Fatalf("expected 504 from uploaded active scenario, got %d", dpResp.StatusCode)
	}

	// 2. Raw application/zip upload containing TWO scenarios (scenarios/sc-alpha/... and scenarios/sc-beta/...)
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	addZip := func(name, content string) {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte(content))
	}
	addZip("scenarios/sc-alpha/pay.md", strings.ReplaceAll(mdRoute, "504", "418"))
	addZip("scenarios/sc-beta/pay.md", strings.ReplaceAll(mdRoute, "504", "429"))
	_ = zw.Close()

	zResp, err := http.Post(st.adminSrv.URL+"/_admin/scenarios/import", "application/zip", &zipBuf)
	if err != nil {
		t.Fatal(err)
	}
	zRaw, _ := io.ReadAll(zResp.Body)
	_ = zResp.Body.Close()
	if zResp.StatusCode != 201 {
		t.Fatalf("zip multi-scenario upload failed: status=%d body=%s", zResp.StatusCode, string(zRaw))
	}

	// Per-request X-Mock-Scenario header selects sc-alpha (418) and sc-beta (429) immediately.
	for scName, wantStatus := range map[string]int{"sc-alpha": 418, "sc-beta": 429} {
		r, _ := http.NewRequest(http.MethodPost, st.dataSrv.URL+"/v1/payments/m-1", strings.NewReader(`{"amount":100}`))
		r.Header.Set("X-Api-Key", "k1")
		r.Header.Set("X-Mock-Scenario", scName)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != wantStatus {
			t.Fatalf("scenario %s: expected %d, got %d", scName, wantStatus, res.StatusCode)
		}
	}

	// 3. Uploading a scenario colliding with an existing disk scenario ("gateway-outage") returns 409 Conflict.
	var conflictBuf bytes.Buffer
	cmw := multipart.NewWriter(&conflictBuf)
	_ = cmw.WriteField("name", "gateway-outage")
	cfw, _ := cmw.CreateFormFile("files", "pay.md")
	_, _ = cfw.Write([]byte(mdRoute))
	_ = cmw.Close()

	cResp, err := http.Post(st.adminSrv.URL+"/_admin/scenarios/import", cmw.FormDataContentType(), &conflictBuf)
	if err != nil {
		t.Fatal(err)
	}
	_ = cResp.Body.Close()
	if cResp.StatusCode != 409 {
		t.Fatalf("expected 409 conflict for disk scenario collision, got %d", cResp.StatusCode)
	}
}

func TestPhase3_MultiMocksOverlayAndGitSync(t *testing.T) {
	// 1. Create a local Git repository with two base routes
	repoDir := t.TempDir()
	repo, err := gogit.PlainInit(repoDir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}

	writeRepoFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(rel); err != nil {
			t.Fatal(err)
		}
	}

	writeRepoFile("mocks/default/shared.md", `---
id: shared-health
match:
  method: GET
  path: /v1/health
---

## Response
`+"```yaml"+`
status: 200
`+"```"+`
`+"```json"+`
{"source":"git-v1"}
`+"```"+`
`)
	writeRepoFile("mocks/default/override-me.md", `---
id: squad-route
match:
  method: GET
  path: /v1/squad
---

## Response
`+"```yaml"+`
status: 200
`+"```"+`
`+"```json"+`
{"source":"git-base"}
`+"```"+`
`)

	sig := &object.Signature{Name: "Test", Email: "test@example.com", When: time.Now()}
	if _, err := wt.Commit("initial mocks", &gogit.CommitOptions{Author: sig}); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	// 2. Create local squad overlay directory overriding squad-route
	overlayDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(overlayDir, "default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(overlayDir, "default", "squad.md"), []byte(`---
id: squad-route
match:
  method: GET
  path: /v1/squad
---

## Response
`+"```yaml"+`
status: 200
`+"```"+`
`+"```json"+`
{"source":"local-overlay"}
`+"```"+`
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Boot Syncer + Store + DataPlane + Admin API
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	syncer, err := gitsync.New(gitsync.Config{
		RepoURL:  repoDir,
		SubPath:  "mocks",
		CacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("gitsync.New: %v", err)
	}
	defer func() { _ = syncer.Close() }()

	if _, _, err := syncer.Sync(ctx); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	loadAll := func() (*parser.LoadedMocks, error) {
		return parser.LoadDirectories([]string{syncer.MocksDir(), overlayDir})
	}
	loaded, err := loadAll()
	if err != nil || loaded.Result.HasErrors() {
		t.Fatalf("LoadDirectories: err=%v errs=%+v", err, loaded.Result.Errors)
	}

	tel, _ := telemetry.Init(ctx, loaded.Config.Telemetry)
	defer func() { _ = tel.Shutdown(context.Background()) }()
	ins, _ := inspector.New(100, 10240, "")
	defer func() { _ = ins.Close() }()
	lg := logging.New(loaded.Config.Logging, true, io.Discard)
	st := store.New(loaded.Config, loaded.Defaults, loaded.Scenarios)
	ch := chain.New(ctx, 10, tel, lg, ins, st.Config)
	defer ch.Wait(2 * time.Second)

	reloadDisk := func() (*parser.LoadedMocks, error) {
		fresh, err := loadAll()
		if err != nil {
			return fresh, err
		}
		st.SwapDiskSnapshot(fresh.Config, fresh.Defaults, fresh.Scenarios)
		return fresh, nil
	}

	adm := admin.New(ctx, "/_admin", overlayDir, st, ch, ins, lg, tel, reloadDisk)
	adm.SetMocksDirs([]string{overlayDir})
	adm.SetGitSync(syncer, "", func(c context.Context) (bool, string, *parser.LoadedMocks, error) {
		changed, commit, err := syncer.Sync(c)
		if err != nil {
			return false, commit, nil, err
		}
		fresh, rErr := reloadDisk()
		return changed, commit, fresh, rErr
	})

	dp := server.NewDataPlane(st, ch, ins, lg, tel)
	dpSrv := httptest.NewServer(dp)
	defer dpSrv.Close()
	admSrv := httptest.NewServer(adm)
	defer admSrv.Close()

	getBody := func(url string) string {
		t.Helper()
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return string(b)
	}

	// Verify initial layered result: Git base + local overlay
	if got := getBody(dpSrv.URL + "/v1/health"); !strings.Contains(got, `"git-v1"`) {
		t.Fatalf("expected git-v1, got %s", got)
	}
	if got := getBody(dpSrv.URL + "/v1/squad"); !strings.Contains(got, `"local-overlay"`) {
		t.Fatalf("expected local-overlay to override git-base, got %s", got)
	}

	// Add a runtime route to ensure Git sync preserves runtime overrides
	rtResp, err := http.Post(admSrv.URL+"/_admin/routes", "application/json", strings.NewReader(`{"id":"runtime-extra","mode":"mock","match":{"method":"GET","path":"/v1/runtime"},"response":{"status":200,"body_type":"json","body":"{\"source\":\"runtime\"}"}}`))
	if err != nil || rtResp.StatusCode != 201 {
		t.Fatalf("create runtime route: err=%v resp=%v", err, rtResp)
	}
	_ = rtResp.Body.Close()

	// 4. Commit v2 in Git repo and trigger POST /_admin/git/sync
	writeRepoFile("mocks/default/shared.md", `---
id: shared-health
match:
  method: GET
  path: /v1/health
---

## Response
`+"```yaml"+`
status: 200
`+"```"+`
`+"```json"+`
{"source":"git-v2"}
`+"```"+`
`)
	if _, err := wt.Commit("update shared health to v2", &gogit.CommitOptions{Author: sig}); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	syncResp, err := http.Post(admSrv.URL+"/_admin/git/sync", "application/json", nil)
	if err != nil || syncResp.StatusCode != 200 {
		t.Fatalf("POST /_admin/git/sync: err=%v resp=%v", err, syncResp)
	}
	_ = syncResp.Body.Close()

	// Verify v2 is live, local overlay STILL wins, and runtime route STILL exists
	if got := getBody(dpSrv.URL + "/v1/health"); !strings.Contains(got, `"git-v2"`) {
		t.Fatalf("expected git-v2 after sync, got %s", got)
	}
	if got := getBody(dpSrv.URL + "/v1/squad"); !strings.Contains(got, `"local-overlay"`) {
		t.Fatalf("expected local-overlay after sync, got %s", got)
	}
	if got := getBody(dpSrv.URL + "/v1/runtime"); !strings.Contains(got, `"runtime"`) {
		t.Fatalf("expected runtime route preserved after git sync, got %s", got)
	}
}
