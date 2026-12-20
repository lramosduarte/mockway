package bench

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/matcher"
	"github.com/lramosduarte/mockway/internal/server"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/template"
	"github.com/lramosduarte/mockway/internal/validator"
)

func buildRouteCatalog(n int) []*domain.Route {
	routes := make([]*domain.Route, 0, n)
	for i := 0; i < n-1; i++ {
		routes = append(routes, &domain.Route{
			ID:       fmt.Sprintf("svc-%03d-route", i),
			Name:     fmt.Sprintf("Service %d route", i),
			Mode:     domain.ModeMock,
			Priority: 10,
			Match: domain.MatchConfig{
				Method: "POST",
				Path:   fmt.Sprintf("/v1/services/svc-%03d/items/:itemId", i),
				Headers: map[string]string{
					"x-api-key": "*",
				},
			},
			Response: domain.ResponseSpec{
				Status:   200,
				BodyType: "json",
				Body:     `{"ok":true,"id":"{{req.params.itemId}}"}`,
			},
		})
	}
	// Target route placed at the end (worst-case scan position) with regex header + when expression
	minAmount := float64(1)
	maxAmount := float64(1000000)
	routes = append(routes, &domain.Route{
		ID:       "orders-create-target",
		Name:     "Create order (target)",
		Mode:     domain.ModeMock,
		Priority: 20,
		Match: domain.MatchConfig{
			Method: "POST",
			Path:   "/v1/orders/:customerId/items/:sku",
			Headers: map[string]string{
				"x-api-key": `~/^sk_(test|live)_[a-zA-Z0-9]{8,}$/`,
			},
			When: `req.body.amount >= 100 && req.body.currency == "BRL"`,
		},
		Request: &domain.RequestSpec{
			Validate:    "strict",
			ErrorStatus: 422,
			Headers: map[string]domain.FieldRule{
				"x-idempotency-key": {Type: "string", Required: true, Format: "uuid"},
			},
			Query: map[string]domain.FieldRule{
				"source": {Type: "string", Enum: []any{"web", "mobile", "api"}},
			},
			Body: map[string]domain.FieldRule{
				"amount":         {Type: "integer", Required: true, Min: &minAmount, Max: &maxAmount},
				"currency":       {Type: "string", Required: true, Enum: []any{"BRL", "USD", "EUR"}},
				"customer.email": {Type: "string", Required: true, Format: "email"},
				"customer.code":  {Type: "string", Required: true, Pattern: `^CUS-[0-9]{4,8}$`},
			},
		},
		Response: domain.ResponseSpec{
			Status:   201,
			BodyType: "json",
			Headers: map[string]string{
				"X-Order-Source": "{{req.query.source}}",
			},
			Body: `{"order_id":"ord_{{random_id}}","customer":"{{req.params.customerId}}","sku":"{{req.params.sku}}","amount":{{req.body.amount}},"email":"{{req.body.customer.email}}","created_at":"{{now}}"}`,
		},
	})
	return routes
}

const sampleOrderJSON = `{"amount":19900,"currency":"BRL","customer":{"email":"alice@example.com","code":"CUS-123456"}}`

func sampleRequestData() *matcher.RequestData {
	return &matcher.RequestData{
		Method: "POST",
		Path:   "/v1/orders/cus_42/items/SKU-900",
		Query:  map[string]string{"source": "api"},
		Headers: map[string]string{
			"content-type":      "application/json",
			"x-api-key":         "sk_live_abcdef1234",
			"x-idempotency-key": "550e8400-e29b-41d4-a716-446655440000",
		},
		BodyJSON: map[string]any{
			"amount":   float64(19900),
			"currency": "BRL",
			"customer": map[string]any{
				"email": "alice@example.com",
				"code":  "CUS-123456",
			},
		},
		BodyRaw: sampleOrderJSON,
	}
}

func newBenchDataPlane(b *testing.B, routes []*domain.Route) (*server.DataPlane, func()) {
	b.Helper()
	ctx := context.Background()
	cfg := domain.DefaultConfig()
	cfg.Logging.Level = "error"
	tel, err := telemetry.Init(ctx, cfg.Telemetry)
	if err != nil {
		b.Fatalf("telemetry.Init: %v", err)
	}
	ins, err := inspector.New(500, 16384, "")
	if err != nil {
		b.Fatalf("inspector.New: %v", err)
	}
	lg := logging.New(cfg.Logging, true, io.Discard)
	st := store.New(cfg, routes, nil)
	dp := server.NewDataPlane(st, nil, ins, lg, tel)
	return dp, func() {
		_ = ins.Close()
		_ = tel.Shutdown(ctx)
	}
}

func BenchmarkMatcher_50Routes(b *testing.B) {
	routes := buildRouteCatalog(50)
	req := sampleRequestData()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var matched bool
		for _, rt := range routes {
			if _, ok := matcher.MatchRoute(rt, req, false); ok {
				matched = true
			}
		}
		if !matched {
			b.Fatal("expected route match")
		}
	}
}

func BenchmarkMatcher_500Routes(b *testing.B) {
	routes := buildRouteCatalog(500)
	req := sampleRequestData()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var matched bool
		for _, rt := range routes {
			if _, ok := matcher.MatchRoute(rt, req, false); ok {
				matched = true
			}
		}
		if !matched {
			b.Fatal("expected route match")
		}
	}
}

func BenchmarkValidator_StrictContract(b *testing.B) {
	routes := buildRouteCatalog(1)
	spec := routes[0].Request
	headers := map[string]string{
		"x-idempotency-key": "550e8400-e29b-41d4-a716-446655440000",
		"content-type":      "application/json",
	}
	query := map[string]string{"source": "api"}
	body := []byte(sampleOrderJSON)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := validator.ValidateRequest(spec, headers, query, body)
		if res == nil || !res.Valid {
			b.Fatalf("expected valid contract, got %+v", res)
		}
	}
}

func BenchmarkTemplate_RenderJSON(b *testing.B) {
	tpl := `{"order_id":"ord_{{random_id}}","customer":"{{req.params.customerId}}","sku":"{{req.params.sku}}","amount":{{req.body.amount}},"email":"{{req.body.customer.email}}","created_at":"{{now}}"}`
	req := sampleRequestData()
	env := matcher.BuildExprEnv(req, map[string]string{"customerId": "cus_42", "sku": "SKU-900"})
	ctx := &template.Context{
		Req:   env["req"].(map[string]any),
		Trace: map[string]any{"id": "4bf92f3577b34da6a3ce929d0e0e4736", "span_id": "00f067aa0ba902b7"},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := template.RenderJSON(tpl, ctx)
		if len(out) == 0 {
			b.Fatal("empty render")
		}
	}
}

func BenchmarkStore_Resolve_50Routes_Parallel(b *testing.B) {
	routes := buildRouteCatalog(50)
	st := store.New(domain.DefaultConfig(), routes, nil)
	req := sampleRequestData()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			res, err := st.Resolve(req, "")
			if err != nil || !res.Matched {
				b.Fatalf("resolve failed: err=%v res=%+v", err, res)
			}
		}
	})
}

func BenchmarkDataPlane_SimpleMock_Seq(b *testing.B) {
	routes := []*domain.Route{{
		ID:   "simple-health",
		Mode: domain.ModeMock,
		Match: domain.MatchConfig{
			Method: "GET",
			Path:   "/v1/items/:id",
		},
		Response: domain.ResponseSpec{
			Status:   200,
			BodyType: "json",
			Body:     `{"id":"{{req.params.id}}","status":"ok"}`,
		},
	}}
	dp, cleanup := newBenchDataPlane(b, routes)
	defer cleanup()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/v1/items/42", nil)
		rec := httptest.NewRecorder()
		dp.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkDataPlane_SimpleMock_Parallel(b *testing.B) {
	routes := []*domain.Route{{
		ID:   "simple-health",
		Mode: domain.ModeMock,
		Match: domain.MatchConfig{
			Method: "GET",
			Path:   "/v1/items/:id",
		},
		Response: domain.ResponseSpec{
			Status:   200,
			BodyType: "json",
			Body:     `{"id":"{{req.params.id}}","status":"ok"}`,
		},
	}}
	dp, cleanup := newBenchDataPlane(b, routes)
	defer cleanup()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodGet, "/v1/items/42", nil)
			rec := httptest.NewRecorder()
			dp.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d", rec.Code)
			}
		}
	})
}

func BenchmarkDataPlane_50Routes_StrictContract_Parallel(b *testing.B) {
	routes := buildRouteCatalog(50)
	dp, cleanup := newBenchDataPlane(b, routes)
	defer cleanup()

	bodyBytes := []byte(sampleOrderJSON)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, "/v1/orders/cus_42/items/SKU-900?source=api", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "sk_live_abcdef1234")
			req.Header.Set("X-Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
			rec := httptest.NewRecorder()
			dp.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		}
	})
}

func BenchmarkDataPlane_500Routes_StrictContract_Parallel(b *testing.B) {
	routes := buildRouteCatalog(500)
	dp, cleanup := newBenchDataPlane(b, routes)
	defer cleanup()

	bodyBytes := []byte(sampleOrderJSON)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, "/v1/orders/cus_42/items/SKU-900?source=api", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "sk_live_abcdef1234")
			req.Header.Set("X-Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
			rec := httptest.NewRecorder()
			dp.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"cus_42"`) {
				b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		}
	})
}
