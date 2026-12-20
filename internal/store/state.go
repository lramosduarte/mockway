package store

import (
	"context"
	"time"

	"github.com/lramosduarte/mockway/internal/domain"
)

// PersistedRuntimeRoute holds a runtime route snapshot along with its monotonic revision.
type PersistedRuntimeRoute struct {
	Route          *domain.Route
	Rev            uint64
	RemainingTimes int
	ExpiresAt      *time.Time
}

// PersistedState represents all runtime state loaded from a StateBackend at boot.
type PersistedState struct {
	RuntimeRoutes    []PersistedRuntimeRoute
	RuntimeScenarios []*domain.Scenario
	ActiveScenario   string
	FallbackProxy    *domain.ProxyConfig // nil if never overridden at runtime
}

// StateBackend persists runtime Store state across process restarts.
type StateBackend interface {
	Path() string
	Load(ctx context.Context) (PersistedState, error)
	UpsertRuntimeRoute(ctx context.Context, r *domain.Route, rev uint64) error
	// UpdateRuntimeRouteTimes updates remaining_times (or deletes if remaining <= 0) only when rev matches.
	UpdateRuntimeRouteTimes(ctx context.Context, id string, remaining int, rev uint64) error
	DeleteRuntimeRoute(ctx context.Context, id string) error
	DeleteRuntimeRoutesByRev(ctx context.Context, items []RouteRevRef) error
	ResetRuntime(ctx context.Context, deactivateScenario, includeRuntimeScenarios bool) error
	UpsertRuntimeScenario(ctx context.Context, sc *domain.Scenario) error
	DeleteRuntimeScenario(ctx context.Context, name string) error
	SetActiveScenario(ctx context.Context, name string) error
	SetFallbackProxy(ctx context.Context, p *domain.ProxyConfig) error
	Close() error
}

// RouteRevRef identifies a specific revision of a runtime route for conditional deletion.
type RouteRevRef struct {
	ID  string
	Rev uint64
}
