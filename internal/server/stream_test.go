package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
)

func newStreamTestServer(t *testing.T, routes []*domain.Route) (*httptest.Server, *DataPlane, *inspector.Inspector, context.CancelFunc) {
	t.Helper()
	cfg := domain.DefaultConfig()
	cfg.Inspector.MaxBodyBytes = 1024
	st := store.New(cfg, routes, nil)
	ins, err := inspector.New(100, cfg.Inspector.MaxBodyBytes, "")
	if err != nil {
		t.Fatal(err)
	}
	lg := logging.New(cfg.Logging, true, io.Discard)
	tel, err := telemetry.Init(context.Background(), cfg.Telemetry)
	if err != nil {
		t.Fatal(err)
	}
	dp := NewDataPlane(st, nil, ins, lg, tel)
	shCtx, cancel := context.WithCancel(context.Background())
	dp.SetShutdownContext(shCtx)

	ts := httptest.NewServer(dp)
	t.Cleanup(func() {
		cancel()
		dp.WaitStreams(2 * time.Second)
		ts.Close()
		_ = ins.Close()
		_ = tel.Shutdown(context.Background())
	})
	return ts, dp, ins, cancel
}

func TestDataPlane_SSEEventsAndStrictValidation(t *testing.T) {
	routes := []*domain.Route{
		{
			ID:   "sse-payments",
			Mode: domain.ModeSSE,
			Match: domain.MatchConfig{
				Method: "GET",
				Path:   "/v1/payments/:id/events",
			},
			Request: &domain.RequestSpec{
				Validate:    "strict",
				ErrorStatus: 422,
				Headers: map[string]domain.FieldRule{
					"x-api-key": {Type: "string", Required: true},
				},
			},
			Stream: &domain.StreamSpec{
				Events: []domain.StreamEvent{
					{
						Event: "payment.pending",
						ID:    "evt-1",
						Retry: 2000,
						Type:  "json",
						Data:  map[string]any{"id": "{{req.params.id}}", "status": "PENDING"},
					},
					{
						Event: "payment.skipped",
						When:  `req.query.include_skip == "true"`,
						Type:  "text",
						Data:  "skip-me",
					},
					{
						Event: "payment.approved",
						Delay: "15ms",
						Type:  "json",
						Data:  map[string]any{"id": "{{req.params.id}}", "status": "APPROVED"},
					},
				},
			},
		},
	}

	ts, _, ins, _ := newStreamTestServer(t, routes)

	// 1. Missing required header in strict mode must return 422 JSON BEFORE opening SSE.
	respBad, err := http.Get(ts.URL + "/v1/payments/pay_1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer respBad.Body.Close()
	if respBad.StatusCode != 422 {
		t.Fatalf("expected 422 on strict violation before SSE, got %d", respBad.StatusCode)
	}
	if respBad.Header.Get("X-Mockway-Validation") != "failed" {
		t.Fatalf("expected X-Mockway-Validation=failed, got %q", respBad.Header.Get("X-Mockway-Validation"))
	}

	// 2. Valid SSE request receives both events and records transcript on close.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/payments/pay_42/events", nil)
	req.Header.Set("X-Api-Key", "valid-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected 200 text/event-stream, got %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Mockway-Validation") != "passed" {
		t.Fatalf("expected X-Mockway-Validation=passed, got %q", resp.Header.Get("X-Mockway-Validation"))
	}
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if !strings.Contains(body, "event: payment.pending") ||
		!strings.Contains(body, `"id":"pay_42"`) ||
		!strings.Contains(body, "event: payment.approved") ||
		strings.Contains(body, "payment.skipped") {
		t.Fatalf("unexpected SSE body:\n%s", body)
	}

	// Verify Inspector recorded SSE event on completion.
	events, _ := ins.ListEvents(inspector.EventFilter{Type: "traffic", RouteID: "sse-payments", Limit: 10})
	foundSSE := false
	for _, item := range events {
		if tev, ok := item.(*domain.TrafficEvent); ok && tev.Mode == "sse" && tev.Response.Status == 200 {
			foundSSE = true
			if !strings.Contains(tev.Response.Body, "payment.approved") {
				t.Fatalf("expected SSE transcript in Inspector, got %q", tev.Response.Body)
			}
		}
	}
	if !foundSSE {
		t.Fatalf("expected recorded sse TrafficEvent in Inspector")
	}
}

func TestDataPlane_WebSocketConnectOnMessageEchoAndShutdown(t *testing.T) {
	routes := []*domain.Route{
		{
			ID:   "ws-chat",
			Mode: domain.ModeWS,
			Match: domain.MatchConfig{
				Method: "GET",
				Path:   "/v1/ws/:room",
			},
			Request: &domain.RequestSpec{
				Validate:    "strict",
				ErrorStatus: 400,
				Query: map[string]domain.FieldRule{
					"token": {Type: "string", Required: true},
				},
			},
			Stream: &domain.StreamSpec{
				Heartbeat: "100ms",
				OnConnect: []domain.WSMessageSpec{
					{
						Type: "json",
						Data: map[string]any{"event": "joined", "room": "{{req.params.room}}"},
					},
				},
				OnMessage: []domain.WSMessageRule{
					{
						When: `msg.body.type == "ping"`,
						Type: "json",
						Data: map[string]any{"type": "pong", "room": "{{req.params.room}}"},
					},
					{
						When: `msg.raw startsWith "echo:"`,
						Echo: true,
					},
				},
			},
		},
	}

	ts, dp, ins, shutdown := newStreamTestServer(t, routes)
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	// 1. Strict validation blocks WebSocket upgrade when query token is missing.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, badResp, err := websocket.Dial(ctx, wsBase+"/v1/ws/lobby", nil)
	if err == nil {
		t.Fatalf("expected dial failure when strict contract fails")
	}
	if badResp == nil || badResp.StatusCode != 400 {
		t.Fatalf("expected HTTP 400 before upgrade, got %+v", badResp)
	}

	// 2. Valid WebSocket upgrade receives on_connect, responds to ping & echo, and gets 1001 on shutdown.
	conn, resp, err := websocket.Dial(ctx, wsBase+"/v1/ws/lobby?token=abc", nil)
	if err != nil {
		t.Fatalf("websocket.Dial failed: %v", err)
	}
	if resp.Header.Get("X-Mockway-Validation") != "passed" {
		t.Fatalf("expected X-Mockway-Validation=passed on upgrade, got %q", resp.Header.Get("X-Mockway-Validation"))
	}

	// Read on_connect
	_, welcome, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(welcome), `"room":"lobby"`) {
		t.Fatalf("unexpected on_connect frame: err=%v body=%q", err, string(welcome))
	}

	// Send JSON ping -> expect pong
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	_, pong, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(pong), `"type":"pong"`) {
		t.Fatalf("unexpected pong frame: err=%v body=%q", err, string(pong))
	}

	// Send echo:hello -> expect exact echo
	if err := conn.Write(ctx, websocket.MessageText, []byte("echo:hello")); err != nil {
		t.Fatal(err)
	}
	_, echoed, err := conn.Read(ctx)
	if err != nil || string(echoed) != "echo:hello" {
		t.Fatalf("unexpected echo frame: err=%v body=%q", err, string(echoed))
	}

	// Trigger graceful shutdown -> client must observe StatusGoingAway (1001).
	shutdown()
	_, _, closeErr := conn.Read(ctx)
	if status := websocket.CloseStatus(closeErr); status != websocket.StatusGoingAway {
		t.Fatalf("expected StatusGoingAway (1001) on shutdown, got status=%v err=%v", status, closeErr)
	}

	if !dp.WaitStreams(2 * time.Second) {
		t.Fatalf("WaitStreams timed out")
	}

	// Verify Inspector recorded the closed WebSocket session with transcript.
	events, _ := ins.ListEvents(inspector.EventFilter{Type: "traffic", RouteID: "ws-chat", Limit: 10})
	foundWS := false
	for _, item := range events {
		if tev, ok := item.(*domain.TrafficEvent); ok && tev.Mode == "ws" && tev.Response.Status == 101 {
			foundWS = true
			if !strings.Contains(tev.Response.Body, "echo:hello") {
				t.Fatalf("expected WS transcript in Inspector, got %q", tev.Response.Body)
			}
		}
	}
	if !foundWS {
		t.Fatalf("expected recorded ws TrafficEvent in Inspector")
	}
}
