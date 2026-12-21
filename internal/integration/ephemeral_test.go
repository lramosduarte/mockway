//go:build integration

package integration

import (
	"archive/zip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lramosduarte/mockway/internal/admin"
	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/server"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
)

func TestEphemeralScenarioBundleProbesAndChainsWaitEndToEnd(t *testing.T) {
	tmp := t.TempDir()

	var webhookHits atomic.Int32
	webhookGate := make(chan struct{})
	webhookReceiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-webhookGate
		webhookHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookReceiver.Close()

	// Flat base fixture directory + multi-scenario ZIP bundle via LoadSources
	baseDir := filepath.Join(tmp, "base")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseRoute := `---
id: order-create
match:
  method: POST
  path: /v1/orders
---
## Response
` + "```yaml" + `
status: 202
` + "```" + `
` + "```json" + `
{"status":"ACCEPTED"}
` + "```" + `
## Chain
### 1. Notify webhook
` + "```yaml" + `
id: notify
method: POST
url: "` + webhookReceiver.URL + `/hook"
` + "```" + `
` + "```json" + `
{"event":"order.accepted"}
` + "```" + `
`
	if err := os.WriteFile(filepath.Join(baseDir, "order-create.md"), []byte(baseRoute), 0o644); err != nil {
		t.Fatal(err)
	}

	scZip := filepath.Join(tmp, "scenarios.zip")
	f, err := os.Create(scZip)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, status := range map[string]string{
		"scenarios/outage/order-create.md":   "---\nid: order-create\nmatch:\n  method: POST\n  path: /v1/orders\n---\n## Response\n```yaml\nstatus: 503\n```\n",
		"scenarios/degraded/order-create.md": "---\nid: order-create\nmatch:\n  method: POST\n  path: /v1/orders\n---\n## Response\n```yaml\nstatus: 429\n```\n",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(status)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	loaded, scNames, err := parser.LoadSources([]string{baseDir}, []string{scZip})
	if err != nil || loaded.Result.HasErrors() {
		t.Fatalf("LoadSources: err=%v errs=%+v", err, loaded.Result.Errors)
	}
	if len(scNames) != 2 {
		t.Fatalf("expected 2 scenario names, got %+v", scNames)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tel, err := telemetry.Init(ctx, loaded.Config.Telemetry)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()
	ins, err := inspector.New(100, 10240, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ins.Close() }()
	lg := logging.New(loaded.Config.Logging, true, io.Discard)
	st := store.New(loaded.Config, loaded.Defaults, loaded.Scenarios)
	ch := chain.New(ctx, 20, tel, lg, ins, st.Config)
	dp := server.NewDataPlane(st, ch, ins, lg, tel)
	adm := admin.New(ctx, "/_admin", baseDir, st, ch, ins, lg, tel, nil)
	adm.SetAdminToken("ci-secret")

	dpSrv := httptest.NewServer(dp)
	defer dpSrv.Close()
	admSrv := httptest.NewServer(adm)
	defer admSrv.Close()

	// 1. Unauthenticated /_admin/health and /_admin/ready succeed
	rReady, err := http.Get(admSrv.URL + "/_admin/ready")
	if err != nil || rReady.StatusCode != http.StatusOK {
		t.Fatalf("GET /_admin/ready: err=%v resp=%v", err, rReady)
	}
	_ = rReady.Body.Close()

	// 2. Per-request scenario from the multi-scenario zip works
	reqSc, _ := http.NewRequest(http.MethodPost, dpSrv.URL+"/v1/orders", strings.NewReader(`{}`))
	reqSc.Header.Set("X-Mock-Scenario", "outage")
	respSc, err := http.DefaultClient.Do(reqSc)
	if err != nil || respSc.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected outage 503 via X-Mock-Scenario, err=%v resp=%v", err, respSc)
	}
	_ = respSc.Body.Close()

	// 3. Default route triggers async chain; POST /_admin/chains/wait returns 408 while blocked, 200 after release
	respDef, err := http.Post(dpSrv.URL+"/v1/orders", "application/json", strings.NewReader(`{}`))
	if err != nil || respDef.StatusCode != http.StatusAccepted {
		t.Fatalf("expected default 202, err=%v resp=%v", err, respDef)
	}
	eventID := respDef.Header.Get("X-Mockway-Event-Id")
	_ = respDef.Body.Close()
	if eventID == "" {
		t.Fatal("missing X-Mockway-Event-Id header")
	}

	waitTimeoutReq, _ := http.NewRequest(http.MethodPost, admSrv.URL+"/_admin/chains/wait?timeout=50ms&event_id="+eventID, nil)
	waitTimeoutReq.Header.Set("Authorization", "Bearer ci-secret")
	waitTimeoutResp, err := http.DefaultClient.Do(waitTimeoutReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = waitTimeoutResp.Body.Close()
	if waitTimeoutResp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("expected 408 while webhook blocked, got %d", waitTimeoutResp.StatusCode)
	}

	close(webhookGate)

	waitOKReq, _ := http.NewRequest(http.MethodPost, admSrv.URL+"/_admin/chains/wait?timeout=2s&event_id="+eventID, nil)
	waitOKReq.Header.Set("Authorization", "Bearer ci-secret")
	waitOKResp, err := http.DefaultClient.Do(waitOKReq)
	if err != nil {
		t.Fatal(err)
	}
	var waitPayload struct {
		Drained      bool `json:"drained"`
		ActiveChains int  `json:"active_chains"`
	}
	_ = json.NewDecoder(waitOKResp.Body).Decode(&waitPayload)
	_ = waitOKResp.Body.Close()
	if waitOKResp.StatusCode != http.StatusOK || !waitPayload.Drained || waitPayload.ActiveChains != 0 {
		t.Fatalf("expected drained 200, got status=%d payload=%+v", waitOKResp.StatusCode, waitPayload)
	}
	if webhookHits.Load() != 1 {
		t.Fatalf("expected 1 webhook delivery after chains/wait, got %d", webhookHits.Load())
	}

	// 4. Draining transitions /_admin/ready to 503
	adm.SetDraining(true)
	rDrain, err := http.Get(admSrv.URL + "/_admin/ready")
	if err != nil || rDrain.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 during drain, err=%v resp=%v", err, rDrain)
	}
	_ = rDrain.Body.Close()
}
