package state

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/matcher"
	"github.com/lramosduarte/mockway/internal/store"
)

func TestSQLiteStatePersistenceAcrossRestarts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	ctx := context.Background()

	// Session 1: populate runtime route (with times + ttl), runtime scenario, active scenario, fallback proxy.
	b1, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite #1 failed: %v", err)
	}
	cfg := domain.DefaultConfig()
	defRoute := &domain.Route{
		ID:       "base-health",
		Mode:     domain.ModeMock,
		Match:    domain.MatchConfig{Method: "GET", Path: "/health"},
		Response: domain.ResponseSpec{Status: 200, Body: "ok"},
	}
	st1 := store.New(cfg, []*domain.Route{defRoute}, nil)
	if _, err := st1.AttachBackend(ctx, b1); err != nil {
		t.Fatalf("AttachBackend #1 failed: %v", err)
	}

	// Create runtime route with times=3 and ttl=10m
	rt := &domain.Route{
		ID:       "ephemeral",
		Name:     "Ephemeral",
		Mode:     domain.ModeMock,
		Times:    3,
		TTL:      "10m",
		Match:    domain.MatchConfig{Method: "GET", Path: "/ephemeral"},
		Response: domain.ResponseSpec{Status: 201, Body: "v1"},
	}
	if _, _, err := st1.UpsertRuntimeRoute(rt); err != nil {
		t.Fatalf("UpsertRuntimeRoute failed: %v", err)
	}
	// Consume 1 hit via Resolve -> remaining_times should persist as 2.
	res, err := st1.Resolve(&matcher.RequestData{Method: "GET", Path: "/ephemeral"}, "")
	if err != nil || !res.Matched || res.Route.RemainingTimes != 2 {
		t.Fatalf("expected remaining_times=2, got matched=%v rem=%d err=%v", res.Matched, res.Route.RemainingTimes, err)
	}

	// Create runtime scenario and activate it
	scRoute := &domain.Route{
		ID:       "base-health",
		Mode:     domain.ModeMock,
		Match:    domain.MatchConfig{Method: "GET", Path: "/health"},
		Response: domain.ResponseSpec{Status: 503, Body: "degraded"},
	}
	if _, err := st1.CreateRuntimeScenario("degraded", false, false, []*domain.Route{scRoute}); err != nil {
		t.Fatalf("CreateRuntimeScenario failed: %v", err)
	}
	if err := st1.ActivateScenario("degraded"); err != nil {
		t.Fatalf("ActivateScenario failed: %v", err)
	}
	st1.UpdateFallbackProxy(domain.ProxyConfig{Enabled: true, Target: "http://upstream.local"})

	// CloseBackend drains async times updates and closes SQLite cleanly.
	if err := st1.CloseBackend(); err != nil {
		t.Fatalf("CloseBackend #1 failed: %v", err)
	}

	// Session 2: reopen SQLite with fresh Store and verify full restoration.
	b2, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite #2 failed: %v", err)
	}
	st2 := store.New(cfg, []*domain.Route{defRoute}, nil)
	warnings, err := st2.AttachBackend(ctx, b2)
	if err != nil {
		t.Fatalf("AttachBackend #2 failed: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
	defer func() { _ = st2.CloseBackend() }()

	if got := st2.ActiveScenario(); got != "degraded" {
		t.Fatalf("expected active scenario 'degraded', got %q", got)
	}
	if fp := st2.Config().FallbackProxy; !fp.Enabled || fp.Target != "http://upstream.local" {
		t.Fatalf("expected persisted fallback proxy, got %+v", fp)
	}
	restored, _, ok := st2.GetRoute("ephemeral")
	if !ok || restored.RemainingTimes != 2 || restored.ExpiresAt == nil {
		t.Fatalf("expected restored ephemeral route with remaining_times=2 and expires_at, got ok=%v rt=%+v", ok, restored)
	}

	// Disk reload must preserve runtime state in SQLite.
	st2.SwapDiskSnapshot(cfg, []*domain.Route{defRoute}, nil)
	if _, _, ok := st2.GetRoute("ephemeral"); !ok {
		t.Fatalf("expected ephemeral route to survive SwapDiskSnapshot")
	}

	// ResetRuntime must clear persisted routes as well.
	st2.ResetRuntime(true, true)
	if err := st2.CloseBackend(); err != nil {
		t.Fatalf("CloseBackend #2 failed: %v", err)
	}

	b3, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite #3 failed: %v", err)
	}
	st3 := store.New(cfg, []*domain.Route{defRoute}, nil)
	if _, err := st3.AttachBackend(ctx, b3); err != nil {
		t.Fatalf("AttachBackend #3 failed: %v", err)
	}
	defer func() { _ = st3.CloseBackend() }()

	if _, _, ok := st3.GetRoute("ephemeral"); ok {
		t.Fatalf("expected ephemeral route to be cleared after ResetRuntime")
	}
	if st3.ActiveScenario() != "" {
		t.Fatalf("expected active scenario to be cleared after ResetRuntime")
	}
}

func TestSQLiteRevisionGuardsAgainstStaleTimesUpdate(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "rev.db")
	ctx := context.Background()

	b, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	defer func() { _ = b.Close() }()

	r1 := &domain.Route{
		ID:             "r1",
		Mode:           domain.ModeMock,
		Times:          1,
		RemainingTimes: 1,
		Match:          domain.MatchConfig{Method: "GET", Path: "/r1"},
		Response:       domain.ResponseSpec{Status: 200, Body: "v1"},
	}
	if err := b.UpsertRuntimeRoute(ctx, r1, 1); err != nil {
		t.Fatal(err)
	}
	// Newer revision replaces r1 before stale rev=1 deletion arrives.
	r2 := domain.CloneRoute(r1)
	r2.Times = 5
	r2.RemainingTimes = 5
	r2.Response.Body = "v2"
	if err := b.UpsertRuntimeRoute(ctx, r2, 2); err != nil {
		t.Fatal(err)
	}
	// Stale exhaustion for rev=1 must NOT delete rev=2!
	if err := b.UpdateRuntimeRouteTimes(ctx, "r1", 0, 1); err != nil {
		t.Fatal(err)
	}

	ps, err := b.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps.RuntimeRoutes) != 1 || ps.RuntimeRoutes[0].Rev != 2 || ps.RuntimeRoutes[0].RemainingTimes != 5 {
		t.Fatalf("stale rev=1 update corrupted rev=2 row: %+v", ps.RuntimeRoutes)
	}
}

func TestSQLiteConcurrentResolveAndUpsertRace(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "race.db")
	ctx := context.Background()

	b, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	st := store.New(domain.DefaultConfig(), nil, nil)
	if _, err := st.AttachBackend(ctx, b); err != nil {
		t.Fatalf("AttachBackend failed: %v", err)
	}

	_, _, err = st.UpsertRuntimeRoute(&domain.Route{
		ID:       "hot",
		Mode:     domain.ModeMock,
		Times:    20,
		Match:    domain.MatchConfig{Method: "GET", Path: "/hot"},
		Response: domain.ResponseSpec{Status: 200, Body: "ok"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_, _ = st.Resolve(&matcher.RequestData{Method: "GET", Path: "/hot"}, "")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		_, _, _ = st.UpsertRuntimeRoute(&domain.Route{
			ID:       "hot",
			Mode:     domain.ModeMock,
			Times:    10,
			Match:    domain.MatchConfig{Method: "GET", Path: "/hot"},
			Response: domain.ResponseSpec{Status: 200, Body: "v2"},
		})
	}()
	wg.Wait()

	if err := st.CloseBackend(); err != nil {
		t.Fatalf("CloseBackend failed: %v", err)
	}
}
