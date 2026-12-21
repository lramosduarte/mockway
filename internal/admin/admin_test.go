package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/gitsync"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
)

func newTestAPI(t *testing.T, token string, routes []*domain.Route, scenarios map[string]*domain.Scenario) (*API, *inspector.Inspector, *chain.Engine, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cfg := domain.DefaultConfig()
	tel, err := telemetry.Init(ctx, cfg.Telemetry)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	ins, err := inspector.New(100, 10240, "")
	if err != nil {
		t.Fatalf("inspector.New: %v", err)
	}
	st := store.New(cfg, routes, scenarios)
	ch := chain.New(ctx, 20, tel, nil, ins, st.Config)
	adm := New(ctx, "/_admin", "", st, ch, ins, nil, tel, nil)
	if token != "" {
		adm.SetAdminToken(token)
	}
	return adm, ins, ch, func() {
		cancel()
		ch.Wait(2 * time.Second)
		_ = ins.Close()
		_ = tel.Shutdown(context.Background())
	}
}

func TestAdminTokenAuth(t *testing.T) {
	adm, _, _, cleanup := newTestAPI(t, "s3cr3t-token", nil, nil)
	defer cleanup()

	// 1. Missing token -> 401
	rec := httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: got %d, want 401", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("expected WWW-Authenticate: Bearer, got %q", rec.Header().Get("WWW-Authenticate"))
	}

	// 2. Wrong Bearer token -> 401
	req := httptest.NewRequest(http.MethodGet, "/_admin/status", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: got %d, want 401", rec.Code)
	}

	// 3. Query param token must NOT work on regular endpoints
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/status?token=s3cr3t-token", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("query token on /status: got %d, want 401", rec.Code)
	}

	// 4. Valid Bearer token -> 200 with auth_enabled: true
	req = httptest.NewRequest(http.MethodGet, "/_admin/status", nil)
	req.Header.Set("Authorization", "Bearer s3cr3t-token")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid bearer: got %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var statusPayload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &statusPayload)
	if statusPayload["auth_enabled"] != true {
		t.Fatalf("expected auth_enabled=true, got %v", statusPayload["auth_enabled"])
	}

	// 5. Valid X-Admin-Token header -> 200
	req = httptest.NewRequest(http.MethodGet, "/_admin/routes", nil)
	req.Header.Set("X-Admin-Token", "s3cr3t-token")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid X-Admin-Token: got %d, want 200", rec.Code)
	}

	// 6. Login with bad token -> 401
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/auth/login", strings.NewReader(`{"token":"nope"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login: got %d, want 401", rec.Code)
	}

	// 7. Login with valid token -> 200 + HttpOnly cookie -> cookie authorizes /status
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/auth/login", strings.NewReader(`{"token":"s3cr3t-token"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("good login: got %d, want 200", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != adminCookieName || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly SameSite=Strict admin cookie, got %+v", cookies)
	}

	req = httptest.NewRequest(http.MethodGet, "/_admin/status", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cookie auth: got %d, want 200", rec.Code)
	}

	// 8. Logout clears cookie
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/auth/logout", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("logout: got %d, want 200", rec.Code)
	}
	cleared := rec.Result().Cookies()
	if len(cleared) == 0 || cleared[0].MaxAge >= 0 {
		t.Fatalf("expected expired cookie on logout, got %+v", cleared)
	}

	// 9. SSE stream accepts ?token= for non-cookie clients
	srv := httptest.NewServer(adm)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/_admin/events/stream?token=s3cr3t-token")
	if err != nil {
		t.Fatalf("SSE with query token: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

func TestScenarioExportZIPAndJSON(t *testing.T) {
	sc := &domain.Scenario{
		Name:   "fraud-review",
		Source: "disk",
		Routes: []*domain.Route{
			{
				ID:         "payments-create",
				Name:       "Create payment (fraud review)",
				Mode:       domain.ModeMock,
				SourceFile: "scenarios/fraud-review/payments/create.md",
				Match:      domain.MatchConfig{Method: "POST", Path: "/v1/payments"},
				Response:   domain.ResponseSpec{Status: 202, BodyType: "json", Body: `{"status":"FRAUD_REVIEW"}`},
			},
			{
				ID:       "payments/get",
				Name:     "Get payment (fraud review)",
				Mode:     domain.ModeMock,
				Match:    domain.MatchConfig{Method: "GET", Path: "/v1/payments/:id"},
				Response: domain.ResponseSpec{Status: 200, BodyType: "json", Body: `{"status":"FRAUD_REVIEW"}`},
			},
		},
	}

	adm, _, _, cleanup := newTestAPI(t, "", nil, map[string]*domain.Scenario{"fraud-review": sc})
	defer cleanup()

	// 1. Default JSON export remains backward compatible
	rec := httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/scenarios/fraud-review/export", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON export: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var jsonOut struct {
		Scenario string            `json:"scenario"`
		Files    map[string]string `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &jsonOut); err != nil {
		t.Fatalf("unmarshal JSON export: %v", err)
	}
	if jsonOut.Scenario != "fraud-review" || len(jsonOut.Files) != 2 {
		t.Fatalf("unexpected JSON export: %+v", jsonOut)
	}

	// 2. ZIP export via ?format=zip
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/scenarios/fraud-review/export?format=zip", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ZIP export: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type = %q, want application/zip", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, `filename="fraud-review.zip"`) {
		t.Fatalf("Content-Disposition = %q", cd)
	}

	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("expected 2 zip entries, got %d", len(zr.File))
	}

	gotEntries := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		raw, _ := io.ReadAll(rc)
		_ = rc.Close()
		gotEntries[f.Name] = string(raw)

		// Each exported .md file must parse back cleanly with parser.ParseMarkdown!
		parsed, err := parser.ParseMarkdown(raw, "fallback")
		if err != nil {
			t.Fatalf("ParseMarkdown(%s): %v", f.Name, err)
		}
		if parsed.Match.Path == "" {
			t.Fatalf("parsed route from %s has empty path", f.Name)
		}
	}

	if _, ok := gotEntries["scenarios/fraud-review/payments/create.md"]; !ok {
		t.Fatalf("missing scenarios/fraud-review/payments/create.md in zip: %v", gotEntries)
	}
	if _, ok := gotEntries["scenarios/fraud-review/payments-get.md"]; !ok {
		t.Fatalf("missing scenarios/fraud-review/payments-get.md in zip: %v", gotEntries)
	}

	// 3. Accept: application/zip also returns ZIP
	req := httptest.NewRequest(http.MethodGet, "/_admin/scenarios/fraud-review/export", nil)
	req.Header.Set("Accept", "application/zip")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("Accept zip failed: status=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// 4. Unsupported format -> 400
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/scenarios/fraud-review/export?format=tar", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unsupported format: got %d, want 400", rec.Code)
	}
}

func TestPartialChainReplayEndpoint(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/step1" {
			_, _ = w.Write([]byte(`{"tok":"abc"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer target.Close()

	rt := &domain.Route{
		ID:       "chain-rt",
		Mode:     domain.ModeMock,
		Match:    domain.MatchConfig{Method: "POST", Path: "/pay"},
		Response: domain.ResponseSpec{Status: 202, BodyType: "json", Body: `{}`},
		Chain: []domain.ChainStep{
			{ID: "auth", Method: "POST", URL: target.URL + "/step1"},
			{ID: "notify", Method: "POST", URL: target.URL + "/step2", Auth: &domain.AuthConfig{Type: "bearer", Token: "{{steps.auth.body.tok}}"}},
		},
	}

	adm, ins, ch, cleanup := newTestAPI(t, "", []*domain.Route{rt}, nil)
	defer cleanup()

	first := ch.Dispatch(context.Background(), "evt_1", rt, map[string]any{}, map[string]any{"status": 202}, "")
	if !ch.Wait(2 * time.Second) {
		t.Fatal("first run timed out")
	}

	// 1. Invalid step -> 400 validation_error
	rec := httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/chains/"+first.ID+"/replay", strings.NewReader(`{"from_step":"nope"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid from_step: got %d, want 400", rec.Code)
	}

	// 2. Partial replay from "notify" -> 202 with replayed_from_step
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/chains/"+first.ID+"/replay", strings.NewReader(`{"from_step":"notify","skip_delay":true}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("partial replay: got %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	if payload["replayed_from_step"] != "notify" {
		t.Fatalf("expected replayed_from_step=notify, got %+v", payload)
	}
	newID, _ := payload["chain_run_id"].(string)
	if !ch.Wait(2 * time.Second) {
		t.Fatal("partial replay timed out")
	}

	got, ok := ins.GetChainRun(newID)
	if !ok || got.Status != "succeeded" || got.Steps[0].Status != "reused" || got.Steps[1].Status != "succeeded" {
		t.Fatalf("unexpected replayed run: ok=%v run=%+v", ok, got)
	}
}

func TestPreviewRouteMarkdownEndpoint(t *testing.T) {
	adm, _, _, cleanup := newTestAPI(t, "", nil, nil)
	defer cleanup()

	body := `{"id":"preview-demo","mode":"mock","match":{"method":"POST","path":"/v1/demo"},"request":{"validate":"strict","error_status":422,"body":{"amount":{"type":"integer","required":true}}},"response":{"status":201,"body_type":"json","body":"{\"ok\":true}"}}`
	rec := httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/routes/preview-markdown", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview-markdown: got %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var res struct {
		Markdown string `json:"markdown"`
		Errors   []any  `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !strings.Contains(res.Markdown, "## Request") || !strings.Contains(res.Markdown, "## Response") || len(res.Errors) != 0 {
		t.Fatalf("unexpected preview result: errors=%+v md=\n%s", res.Errors, res.Markdown)
	}
}

func TestGitSyncAndWebhookEndpoints(t *testing.T) {
	adm, _, _, cleanup := newTestAPI(t, "admin-secret", nil, nil)
	defer cleanup()

	// 1. Before Git sync is configured, /git/sync returns 400 and /webhooks/git returns 404 (even without admin token)
	req := httptest.NewRequest(http.MethodPost, "/_admin/git/sync", nil)
	req.Header.Set("Authorization", "Bearer admin-secret")
	rec := httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured /git/sync: got %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/webhooks/git", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured /webhooks/git: got %d, want 404", rec.Code)
	}

	// 2. Wire a Syncer + webhook secret + sync callback + multi mocks dirs
	syncer, err := gitsync.New(gitsync.Config{
		RepoURL:  "https://github.com/org/platform-mocks.git",
		Ref:      "main",
		CacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("gitsync.New: %v", err)
	}
	defer func() { _ = syncer.Close() }()

	syncCalls := 0
	adm.SetMocksDirs([]string{"/mocks/platform", "/mocks/squad"})
	adm.SetGitSync(syncer, "wh-secret-123", func(ctx context.Context) (bool, string, *parser.LoadedMocks, error) {
		syncCalls++
		return true, "abc123456789", &parser.LoadedMocks{
			Defaults:  []*domain.Route{{ID: "r1"}},
			Scenarios: map[string]*domain.Scenario{"sc1": {Name: "sc1"}},
		}, nil
	})

	// 3. GET /_admin/status reports mocks_dirs and git_sync
	req = httptest.NewRequest(http.MethodGet, "/_admin/status", nil)
	req.Header.Set("Authorization", "Bearer admin-secret")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", rec.Code)
	}
	var stPayload struct {
		MocksDirs []string       `json:"mocks_dirs"`
		GitSync   gitsync.Status `json:"git_sync"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stPayload); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if len(stPayload.MocksDirs) != 2 || !stPayload.GitSync.Enabled || stPayload.GitSync.Ref != "main" {
		t.Fatalf("unexpected status payload: %+v", stPayload)
	}

	// 4. POST /_admin/git/sync triggers sync
	req = httptest.NewRequest(http.MethodPost, "/_admin/git/sync", nil)
	req.Header.Set("Authorization", "Bearer admin-secret")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || syncCalls != 1 {
		t.Fatalf("manual git sync failed: status=%d calls=%d body=%s", rec.Code, syncCalls, rec.Body.String())
	}

	// 5. POST /_admin/webhooks/git does NOT require --admin-token, but enforces HMAC signature
	rec = httptest.NewRecorder()
	whBad := httptest.NewRequest(http.MethodPost, "/_admin/webhooks/git", strings.NewReader(`{"ref":"refs/heads/main"}`))
	whBad.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	adm.ServeHTTP(rec, whBad)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad webhook signature: got %d, want 401", rec.Code)
	}

	sign := func(payload string) string {
		mac := hmac.New(sha256.New, []byte("wh-secret-123"))
		_, _ = mac.Write([]byte(payload))
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	// 6. Valid HMAC for a different branch -> 200 ignored, does not increment syncCalls
	otherBranch := `{"ref":"refs/heads/feature/x"}`
	whIgnore := httptest.NewRequest(http.MethodPost, "/_admin/webhooks/git", strings.NewReader(otherBranch))
	whIgnore.Header.Set("X-Hub-Signature-256", sign(otherBranch))
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, whIgnore)
	if rec.Code != http.StatusOK || syncCalls != 1 || !strings.Contains(rec.Body.String(), `"ignored":true`) {
		t.Fatalf("branch-ignored webhook failed: status=%d calls=%d body=%s", rec.Code, syncCalls, rec.Body.String())
	}

	// 7. Valid HMAC for refs/heads/main -> 200 synced, increments syncCalls
	mainPush := `{"ref":"refs/heads/main"}`
	whOK := httptest.NewRequest(http.MethodPost, "/_admin/webhooks/git", strings.NewReader(mainPush))
	whOK.Header.Set("X-Hub-Signature-256", sign(mainPush))
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, whOK)
	if rec.Code != http.StatusOK || syncCalls != 2 || !strings.Contains(rec.Body.String(), `"synced":true`) {
		t.Fatalf("valid webhook failed: status=%d calls=%d body=%s", rec.Code, syncCalls, rec.Body.String())
	}
}

func TestHealthReadyProbesAndChainsWait(t *testing.T) {
	cfg := domain.DefaultConfig()
	st := store.New(cfg, nil, map[string]*domain.Scenario{
		"fraud-review": {Name: "fraud-review", Source: "disk"},
	})
	if err := st.ActivateScenario("fraud-review"); err != nil {
		t.Fatalf("ActivateScenario: %v", err)
	}
	tel, err := telemetry.Init(context.Background(), cfg.Telemetry)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()
	ins, err := inspector.New(50, 10240, "")
	if err != nil {
		t.Fatalf("inspector.New: %v", err)
	}
	defer func() { _ = ins.Close() }()
	lg := logging.New(cfg.Logging, true, io.Discard)
	ch := chain.New(context.Background(), 10, tel, lg, ins, st.Config)

	adm := New(context.Background(), "/_admin", "", st, ch, ins, lg, tel, nil)
	adm.SetAdminToken("secret-token")

	// 1. /health and /ready succeed WITHOUT admin token
	rec := httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("GET /health: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/ready", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"fraud-review"`) {
		t.Fatalf("GET /ready: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Draining transitions /ready to 503 while /health stays 200
	adm.SetDraining(true)
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/ready", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"shutting_down"`) {
		t.Fatalf("GET /ready while draining: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_admin/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health while draining: status=%d, want 200", rec.Code)
	}
	adm.SetDraining(false)

	// 3. POST /_admin/chains/wait requires auth and returns 200 when idle
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_admin/chains/wait", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /chains/wait unauth: status=%d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/_admin/chains/wait?timeout=1s", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"drained":true`) {
		t.Fatalf("POST /chains/wait idle: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Active blocking chain returns 408 on timeout, then 200 once released
	gate := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-gate
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	run := ch.Dispatch(context.Background(), "evt_block", &domain.Route{
		ID:    "r-chain",
		Chain: []domain.ChainStep{{ID: "s1", Method: "POST", URL: upstream.URL}},
	}, nil, nil, "")

	req = httptest.NewRequest(http.MethodPost, "/_admin/chains/wait", strings.NewReader(`{"chain_id":"`+run.ID+`","timeout":"40ms"}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestTimeout || !strings.Contains(rec.Body.String(), `"drained":false`) {
		t.Fatalf("POST /chains/wait timeout: status=%d body=%s", rec.Code, rec.Body.String())
	}

	close(gate)
	req = httptest.NewRequest(http.MethodPost, "/_admin/chains/wait?event_id=evt_block&timeout=2s", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	rec = httptest.NewRecorder()
	adm.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"drained":true`) {
		t.Fatalf("POST /chains/wait drained: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
