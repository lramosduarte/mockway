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
