package chain

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/telemetry"
)

func TestChainConditionalBranchingAuthHMACAndOTEL(t *testing.T) {
	var mu sync.Mutex
	var gotWebhookAuth, gotWebhookTrace, gotHMAC, gotWebhookBody string
	var dlqCalled bool

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_token":"tok_xyz"}`))
		case "/webhook":
			gotWebhookAuth = r.Header.Get("Authorization")
			gotWebhookTrace = r.Header.Get("Traceparent")
			gotWebhookBody = string(body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"received":true}`))
		case "/signed":
			gotHMAC = r.Header.Get("X-Webhook-Signature")
			w.WriteHeader(http.StatusOK)
		case "/dlq":
			dlqCalled = true
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer target.Close()

	cfg := domain.DefaultConfig()
	cfg.AuthPresets["my_hmac"] = domain.AuthConfig{
		Type:   "hmac-sha256",
		Header: "X-Webhook-Signature",
		Prefix: "sha256=",
		Secret: "super-secret",
	}

	prov, _ := telemetry.Init(context.Background(), cfg.Telemetry)
	defer func() { _ = prov.Shutdown(context.Background()) }()

	ins, _ := inspector.New(50, 10240, "")
	defer func() { _ = ins.Close() }()

	eng := New(context.Background(), 10, prov, nil, ins, func() domain.Config { return cfg })

	route := &domain.Route{
		ID: "payments-create",
		Chain: []domain.ChainStep{
			{
				ID:              "auth",
				Name:            "Get Token",
				Delay:           "10ms",
				Method:          "POST",
				URL:             target.URL + "/oauth/token",
				ContinueOnError: true,
			},
			{
				ID:       "ok_hook",
				Name:     "Send Webhook",
				Delay:    "10ms",
				When:     "steps.auth.status == 200",
				Method:   "POST",
				URL:      target.URL + "/webhook",
				Auth:     &domain.AuthConfig{Type: "bearer", Token: "{{steps.auth.body.access_token}}"},
				BodyType: "json",
				Body:     `{"payment_id":"{{res.body.payment_id}}"}`,
			},
			{
				ID:     "err_dlq",
				Name:   "Send DLQ (should skip)",
				Delay:  "5s", // must be skipped BEFORE delay!
				When:   "steps.auth.status >= 400",
				Method: "POST",
				URL:    target.URL + "/dlq",
			},
			{
				ID:       "signed_hook",
				Name:     "HMAC signed",
				Method:   "POST",
				URL:      target.URL + "/signed",
				Auth:     &domain.AuthConfig{Type: "preset", Name: "my_hmac"},
				BodyType: "json",
				Body:     `{"signed":true}`,
			},
		},
	}

	// Simulate incoming request with W3C traceparent
	hdr := http.Header{}
	hdr.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	reqCtx := prov.Extract(context.Background(), hdr)
	reqCtx, span := prov.Tracer().Start(reqCtx, "mockway.http", trace.WithSpanKind(trace.SpanKindServer))
	span.End()

	run := eng.Dispatch(
		reqCtx,
		"evt_test",
		route,
		map[string]any{"body": map[string]any{"amount": 1000}},
		map[string]any{"status": 202, "body": map[string]any{"payment_id": "pay_999"}},
		"",
	)

	if !eng.Wait(3 * time.Second) {
		t.Fatalf("chain did not finish within timeout (did skipped step wait on delay?)")
	}

	gotRun, ok := ins.GetChainRun(run.ID)
	if !ok {
		t.Fatalf("chain run not stored in inspector")
	}
	if gotRun.Status != "succeeded" {
		t.Fatalf("chain status = %q, want succeeded (steps=%+v)", gotRun.Status, gotRun.Steps)
	}
	if gotRun.Steps[2].Status != "skipped" {
		t.Fatalf("expected step 3 (dlq) to be skipped, got %q", gotRun.Steps[2].Status)
	}

	mu.Lock()
	defer mu.Unlock()
	if dlqCalled {
		t.Fatalf("DLQ endpoint should not have been called")
	}
	if gotWebhookAuth != "Bearer tok_xyz" {
		t.Fatalf("Authorization = %q, want Bearer tok_xyz", gotWebhookAuth)
	}
	if !strings.HasPrefix(gotWebhookTrace, "00-4bf92f3577b34da6a3ce929d0e0e4736-") {
		t.Fatalf("expected W3C traceparent propagated to webhook, got %q", gotWebhookTrace)
	}
	if gotWebhookBody != `{"payment_id":"pay_999"}` {
		t.Fatalf("webhook body = %q", gotWebhookBody)
	}

	// Verify HMAC-SHA256 signature
	mac := hmac.New(sha256.New, []byte("super-secret"))
	mac.Write([]byte(`{"signed":true}`))
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotHMAC != wantSig {
		t.Fatalf("HMAC = %q, want %q", gotHMAC, wantSig)
	}
}

func TestResolveStartStep(t *testing.T) {
	steps := []domain.ChainStep{
		{ID: "auth"},
		{ID: "notify"},
		{ID: ""}, // effective ID "3"
	}

	cases := []struct {
		name    string
		opts    ReplayOptions
		wantIdx int
		wantID  string
		wantErr bool
	}{
		{name: "default full replay", opts: ReplayOptions{}, wantIdx: 0, wantID: "auth"},
		{name: "by step id", opts: ReplayOptions{FromStep: "notify"}, wantIdx: 1, wantID: "notify"},
		{name: "by numeric string", opts: ReplayOptions{FromStep: "3"}, wantIdx: 2, wantID: "3"},
		{name: "by 1-based index", opts: ReplayOptions{FromStepIndex: 2}, wantIdx: 1, wantID: "notify"},
		{name: "matching both", opts: ReplayOptions{FromStep: "notify", FromStepIndex: 2}, wantIdx: 1, wantID: "notify"},
		{name: "conflicting both", opts: ReplayOptions{FromStep: "auth", FromStepIndex: 2}, wantErr: true},
		{name: "unknown id", opts: ReplayOptions{FromStep: "missing"}, wantErr: true},
		{name: "index out of range", opts: ReplayOptions{FromStepIndex: 9}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, id, err := ResolveStartStep(steps, tc.opts)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got idx=%d id=%q", idx, id)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if idx != tc.wantIdx || id != tc.wantID {
				t.Fatalf("got (%d, %q), want (%d, %q)", idx, id, tc.wantIdx, tc.wantID)
			}
		})
	}
}

func TestPartialChainReplayReusesPriorStepOutputsAndSkipsDelay(t *testing.T) {
	var mu sync.Mutex
	authCalls := 0
	webhookCalls := 0
	failWebhook := true
	var lastAuthHeader, lastBody string

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/oauth/token":
			authCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok_reused_42"}`))
		case "/webhook":
			webhookCalls++
			lastAuthHeader = r.Header.Get("Authorization")
			lastBody = string(body)
			if failWebhook {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":"downstream_down"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer target.Close()

	cfg := domain.DefaultConfig()
	prov, _ := telemetry.Init(context.Background(), cfg.Telemetry)
	defer func() { _ = prov.Shutdown(context.Background()) }()
	ins, _ := inspector.New(50, 10240, "")
	defer func() { _ = ins.Close() }()

	eng := New(context.Background(), 10, prov, nil, ins, func() domain.Config { return cfg })

	route := &domain.Route{
		ID: "payments-create",
		Chain: []domain.ChainStep{
			{
				ID:     "auth",
				Name:   "Get Token",
				Method: "POST",
				URL:    target.URL + "/oauth/token",
			},
			{
				ID:       "notify",
				Name:     "Send Webhook",
				Delay:    "2s", // will be skipped when SkipDelay: true
				When:     "steps.auth.status == 200",
				Method:   "POST",
				URL:      target.URL + "/webhook",
				Auth:     &domain.AuthConfig{Type: "bearer", Token: "{{steps.auth.body.access_token}}"},
				BodyType: "json",
				Body:     `{"payment_id":"{{res.body.payment_id}}"}`,
			},
		},
	}

	// 1. Initial run: auth succeeds, notify fails with 502 (use SkipDelay=false on initial run -> override delay temporarily via route copy)
	initialRoute := domain.CloneRoute(route)
	initialRoute.Chain[1].Delay = "5ms"
	firstRun := eng.Dispatch(
		context.Background(),
		"evt_partial",
		initialRoute,
		map[string]any{"body": map[string]any{"amount": 500}},
		map[string]any{"status": 202, "body": map[string]any{"payment_id": "pay_partial_1"}},
		"",
	)
	if !eng.Wait(3 * time.Second) {
		t.Fatal("initial run timed out")
	}

	storedFirst, ok := ins.GetChainRun(firstRun.ID)
	if !ok || storedFirst.Status != "failed" {
		t.Fatalf("expected failed initial run, got ok=%v status=%q", ok, storedFirst.Status)
	}

	// Fix downstream receiver and partially replay from step "notify" with SkipDelay=true!
	mu.Lock()
	failWebhook = false
	mu.Unlock()

	start := time.Now()
	replayRun, err := eng.DispatchReplay(context.Background(), storedFirst, route, ReplayOptions{
		FromStep:  "notify",
		SkipDelay: true,
	})
	if err != nil {
		t.Fatalf("DispatchReplay: %v", err)
	}
	if !eng.Wait(3 * time.Second) {
		t.Fatal("partial replay timed out")
	}
	elapsed := time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("expected SkipDelay to bypass 2s delay, took %v", elapsed)
	}

	storedReplay, ok := ins.GetChainRun(replayRun.ID)
	if !ok {
		t.Fatal("replayed run not found in inspector")
	}
	if storedReplay.Status != "succeeded" {
		t.Fatalf("replay status = %q, want succeeded (steps=%+v)", storedReplay.Status, storedReplay.Steps)
	}
	if storedReplay.ReplayedFrom != firstRun.ID || storedReplay.ReplayedFromStep != "notify" {
		t.Fatalf("unexpected replay metadata: from=%q step=%q", storedReplay.ReplayedFrom, storedReplay.ReplayedFromStep)
	}
	if storedReplay.Steps[0].Status != "reused" {
		t.Fatalf("step 1 status = %q, want reused", storedReplay.Steps[0].Status)
	}
	if storedReplay.Steps[1].Status != "succeeded" {
		t.Fatalf("step 2 status = %q, want succeeded", storedReplay.Steps[1].Status)
	}

	mu.Lock()
	defer mu.Unlock()
	if authCalls != 1 {
		t.Fatalf("auth endpoint called %d times, want 1 (should NOT re-run on partial replay)", authCalls)
	}
	if webhookCalls != 2 {
		t.Fatalf("webhook endpoint called %d times, want 2", webhookCalls)
	}
	if lastAuthHeader != "Bearer tok_reused_42" {
		t.Fatalf("replayed webhook auth = %q, want Bearer tok_reused_42", lastAuthHeader)
	}
	if lastBody != `{"payment_id":"pay_partial_1"}` {
		t.Fatalf("replayed webhook body = %q", lastBody)
	}
}

func TestChainWaitIdleRunEventAndConcurrentDispatch(t *testing.T) {
	gate := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-gate
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	cfg := domain.DefaultConfig()
	prov, _ := telemetry.Init(context.Background(), cfg.Telemetry)
	defer func() { _ = prov.Shutdown(context.Background()) }()
	ins, _ := inspector.New(50, 10240, "")
	defer func() { _ = ins.Close() }()

	eng := New(context.Background(), 10, prov, nil, ins, func() domain.Config { return cfg })

	// Idle immediately when nothing is running
	if !eng.WaitIdle(context.Background()) {
		t.Fatal("expected WaitIdle to return true when idle")
	}

	slowRoute := &domain.Route{
		ID: "slow-route",
		Chain: []domain.ChainStep{
			{ID: "s1", Method: "POST", URL: target.URL + "/slow"},
		},
	}
	fastRoute := &domain.Route{
		ID: "fast-route",
		Chain: []domain.ChainStep{
			{ID: "f1", Method: "POST", URL: target.URL + "/fast"},
		},
	}

	slowRun := eng.Dispatch(context.Background(), "evt_slow", slowRoute, nil, nil, "")

	// WaitRun times out cleanly while slow chain is blocked
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if eng.WaitRun(shortCtx, slowRun.ID) {
		t.Fatal("expected WaitRun to time out while gate is closed")
	}
	if eng.ActiveCount() != 1 {
		t.Fatalf("ActiveCount = %d, want 1", eng.ActiveCount())
	}

	// Concurrent WaitIdle + Dispatch must be race-free under -race
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		if !eng.WaitIdle(ctx) {
			t.Errorf("WaitIdle timed out")
		}
	}()
	go func() {
		defer wg.Done()
		fastRun := eng.Dispatch(context.Background(), "evt_fast", fastRoute, nil, nil, "")
		ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		if !eng.WaitRun(ctx, fastRun.ID) {
			t.Errorf("WaitRun(fast) timed out")
		}
		if !eng.WaitEvent(ctx, "evt_fast") {
			t.Errorf("WaitEvent(evt_fast) timed out")
		}
	}()

	time.Sleep(30 * time.Millisecond)
	close(gate)

	ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
	defer c()
	if !eng.WaitEvent(ctx, "evt_slow") {
		t.Fatal("WaitEvent(evt_slow) timed out after releasing gate")
	}
	wg.Wait()

	if eng.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d, want 0 after drain", eng.ActiveCount())
	}
}
