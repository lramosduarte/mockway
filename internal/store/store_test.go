package store

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/matcher"
)

func TestLayeredResolutionAndScenarios(t *testing.T) {
	defRoute := &domain.Route{
		ID:       "payments-create",
		Mode:     domain.ModeMock,
		Match:    domain.MatchConfig{Method: "POST", Path: "/v1/payments"},
		Response: domain.ResponseSpec{Status: 202, Body: `{"source":"default"}`},
	}
	scRoute := &domain.Route{
		ID:       "payments-create",
		Mode:     domain.ModeMock,
		Match:    domain.MatchConfig{Method: "POST", Path: "/v1/payments"},
		Response: domain.ResponseSpec{Status: 422, Body: `{"source":"scenario"}`},
	}

	st := New(domain.DefaultConfig(), []*domain.Route{defRoute}, map[string]*domain.Scenario{
		"insufficient-funds": {Name: "insufficient-funds", Source: "disk", Routes: []*domain.Route{scRoute}},
	})

	req := &matcher.RequestData{Method: "POST", Path: "/v1/payments"}

	// 1. Default layer
	res, err := st.Resolve(req, "")
	if err != nil || !res.Matched || res.Layer != domain.LayerDefault || res.Route.Response.Status != 202 {
		t.Fatalf("expected default 202, got %+v err=%v", res, err)
	}

	// 2. Per-request scenario header
	res, err = st.Resolve(req, "insufficient-funds")
	if err != nil || !res.Matched || res.Layer != domain.LayerScenario || res.Route.Response.Status != 422 {
		t.Fatalf("expected scenario 422, got %+v err=%v", res, err)
	}

	// 3. Unknown scenario header returns ErrScenarioNotFound
	if _, err := st.Resolve(req, "does-not-exist"); !errors.Is(err, ErrScenarioNotFound) {
		t.Fatalf("expected ErrScenarioNotFound, got %v", err)
	}

	// 4. Global scenario + header override to default
	if err := st.ActivateScenario("insufficient-funds"); err != nil {
		t.Fatalf("ActivateScenario: %v", err)
	}
	res, err = st.Resolve(req, "")
	if err != nil || res.Route.Response.Status != 422 {
		t.Fatalf("expected global scenario 422, got %+v", res)
	}
	res, err = st.Resolve(req, "default")
	if err != nil || res.Route.Response.Status != 202 {
		t.Fatalf("expected X-Mock-Scenario: default to return 202, got %+v", res)
	}

	// 5. Runtime override with times: 2
	_, _, err = st.UpsertRuntimeRoute(&domain.Route{
		ID:       "payments-create",
		Mode:     domain.ModeMock,
		Times:    2,
		Match:    domain.MatchConfig{Method: "POST", Path: "/v1/payments"},
		Response: domain.ResponseSpec{Status: 500, Body: `{"source":"runtime"}`},
	})
	if err != nil {
		t.Fatalf("UpsertRuntimeRoute: %v", err)
	}

	for i := 0; i < 2; i++ {
		res, err = st.Resolve(req, "default")
		if err != nil || res.Route.Response.Status != 500 || res.Layer != domain.LayerOverridden {
			t.Fatalf("call %d: expected overridden 500, got %+v err=%v", i+1, res, err)
		}
	}
	// 3rd call must automatically fall back to default 202!
	res, err = st.Resolve(req, "default")
	if err != nil || res.Route.Response.Status != 202 || res.Layer != domain.LayerDefault {
		t.Fatalf("call 3: expected fallback to default 202, got %+v err=%v", res, err)
	}
}

func TestTimesAtomicConcurrency(t *testing.T) {
	defRoute := &domain.Route{
		ID:       "r1",
		Mode:     domain.ModeMock,
		Match:    domain.MatchConfig{Method: "GET", Path: "/ping"},
		Response: domain.ResponseSpec{Status: 200},
	}
	st := New(domain.DefaultConfig(), []*domain.Route{defRoute}, nil)
	_, _, _ = st.UpsertRuntimeRoute(&domain.Route{
		ID:       "r1",
		Mode:     domain.ModeMock,
		Times:    3,
		Match:    domain.MatchConfig{Method: "GET", Path: "/ping"},
		Response: domain.ResponseSpec{Status: 503},
	})

	const total = 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	count503, count200 := 0, 0
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := st.Resolve(&matcher.RequestData{Method: "GET", Path: "/ping"}, "")
			if err != nil {
				t.Errorf("Resolve error: %v", err)
				return
			}
			mu.Lock()
			if res.Route.Response.Status == 503 {
				count503++
			} else if res.Route.Response.Status == 200 {
				count200++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if count503 != 3 || count200 != total-3 {
		t.Fatalf("expected exactly 3x503 and %dx200, got 503=%d 200=%d", total-3, count503, count200)
	}
}

func TestTTLExpiration(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	st := New(domain.DefaultConfig(), nil, nil)
	st.now = func() time.Time { return now }

	_, _, err := st.UpsertRuntimeRoute(&domain.Route{
		ID:       "temp",
		Mode:     domain.ModeMock,
		TTL:      "10s",
		Match:    domain.MatchConfig{Method: "GET", Path: "/temp"},
		Response: domain.ResponseSpec{Status: 200},
	})
	if err != nil {
		t.Fatalf("UpsertRuntimeRoute: %v", err)
	}

	res, _ := st.Resolve(&matcher.RequestData{Method: "GET", Path: "/temp"}, "")
	if !res.Matched {
		t.Fatalf("expected match before TTL expires")
	}

	now = now.Add(11 * time.Second)
	res, _ = st.Resolve(&matcher.RequestData{Method: "GET", Path: "/temp"}, "")
	if res.Matched {
		t.Fatalf("expected no match after TTL expired")
	}
}
